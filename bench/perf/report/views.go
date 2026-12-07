// Package report turns the records of a benchmark run into views and files:
// text report views, a raw record stream, Go benchmark lines for benchstat,
// and a self-describing run header.
//
// Responsibility: present records; never measure. The engine (bench/perf)
// streams records to a Sink; the views are computed from those records
// (Lucene §11 #15, BT/tasks/Rep*Task.java), so a view can appear anywhere in a
// script and never perturbs what it reports. It does not aggregate across
// processes or compare runs.
//
// Two Lucene weaknesses are fixed here (study §12 #6, #12): a rate is the
// median of per-record rates, and the wall-clock rate divides the summed count
// by the length of the union of the enclosing records' measured intervals on
// the run timeline, never by summed elapsed times, so concurrent parents are
// counted once; and every run writes machine-readable outputs that benchstat
// reads, result values that are not timings (AddMetric) included.
package report

import (
	"cmp"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/stats"
)

// Kind selects a view. It is a plain value, safe for concurrent use.
type Kind uint8

// Views, after Lucene's report tasks of the same names.
const (
	// All shows every record (RepAll).
	All Kind = iota + 1
	// SumByName aggregates records by task name (RepSumByName).
	SumByName
	// SumByNameRound aggregates by task name and round (RepSumByNameRound).
	SumByNameRound
	// SumByPrefix aggregates the records whose name starts with the prefix,
	// by name (RepSumByPref).
	SumByPrefix
	// SumByPrefixRound aggregates them by name and round (RepSumByPrefRound).
	SumByPrefixRound
	// SelectByPrefix shows every record whose name starts with the prefix
	// (RepSelectByPref).
	SelectByPrefix
)

var kindTitles = map[Kind]string{
	All:              "RepAll",
	SumByName:        "RepSumByName",
	SumByNameRound:   "RepSumByNameRound",
	SumByPrefix:      "RepSumByPref",
	SumByPrefixRound: "RepSumByPrefRound",
	SelectByPrefix:   "RepSelectByPref",
}

// View is one report view. Prefix applies to the prefix views only.
//
// A View is a plain value, safe for concurrent use.
type View struct {
	Kind   Kind
	Prefix string
}

func (v View) title() string {
	t := kindTitles[v.Kind]
	if v.Kind == SumByPrefix || v.Kind == SumByPrefixRound || v.Kind == SelectByPrefix {
		t += "(" + strconv.Quote(v.Prefix) + ")"
	}
	return t
}

func (v View) byRound() bool { return v.Kind == SumByNameRound || v.Kind == SumByPrefixRound }

func (v View) perRecord() bool { return v.Kind == All || v.Kind == SelectByPrefix }

// AllocNote states what the fixture, allocation and latency columns hold: it
// is printed under every table.
const AllocNote = "note: fixture 'yes' marks the build of a fixture or long-lived state (perf.TaskType.Fixture): real GoGraph work, but a one-off build rate, not benchmark throughput; elapsed columns are per-record ElapsedNs; p50/p99/p999/max lat are the latency histogram of '>' sequences (quantiles within 0.78125 %, '-' without one); B/op, allocs/op and gc/op are exact runtime.ReadMemStats deltas, shown only when every record of the row measured them (alloc.exact = true, main worker, no concurrent benchmark goroutine), '-' otherwise; bg is the part of count done by background items."

// row is one line of a view.
type row struct {
	name     string
	round    int
	runs     int
	count    int64
	bg       int64
	expected int64
	unit     string
	rate     float64 // median of per-record rates
	wall     float64 // count / union of the enclosing records' intervals
	hasWall  bool
	elapsed  stats.Summary
	lat      *stats.Histogram
	alloc    bool
	bop      float64
	aop      float64
	gop      float64
	overlap  float64
	sweeps   []string
	fixture  string // "yes", "-", or "*" when the row's records disagree
}

// span is a measured interval on the run timeline.
type span struct{ start, end int64 }

func spanOf(r *perf.Record) span {
	s := r.OriginNs + r.StartNs
	return span{s, s + r.ElapsedNs}
}

// unionLen returns the total length of the union of spans; spans is sorted
// in place.
func unionLen(spans []span) int64 {
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.start, b.start) })
	var total int64
	var cur span
	for i, x := range spans {
		switch {
		case i == 0:
			cur = x
		case x.start <= cur.end:
			cur.end = max(cur.end, x.end)
		default:
			total += cur.end - cur.start
			cur = x
		}
	}
	if len(spans) > 0 {
		total += cur.end - cur.start
	}
	return total
}

// Render writes view v of recs to w. props are the plan's properties: their
// sweep columns are shown in declaration order. recs is not modified.
func Render(w io.Writer, recs []perf.Record, v View, props []perf.Property) error {
	sel := make([]perf.Record, 0, len(recs))
	for i := range recs {
		if v.Kind == All || v.Kind == SumByName || v.Kind == SumByNameRound || strings.HasPrefix(recs[i].Task, v.Prefix) {
			sel = append(sel, recs[i])
		}
	}
	slices.SortStableFunc(sel, func(a, b perf.Record) int { return cmp.Compare(a.RunNum, b.RunNum) })
	spanOfRun := make(map[int64]span, len(recs))
	for i := range recs {
		spanOfRun[recs[i].RunNum] = spanOf(&recs[i])
	}
	var sweeps []perf.Property
	for _, p := range props {
		if p.Column != "" {
			sweeps = append(sweeps, p)
		}
	}

	var groups [][]perf.Record
	if v.perRecord() {
		for i := range sel {
			groups = append(groups, sel[i:i+1])
		}
	} else {
		type key struct {
			name  string
			round int
		}
		index := map[key]int{}
		for i := range sel {
			k := key{name: sel[i].Task, round: -1}
			if v.byRound() {
				k.round = sel[i].Round
			}
			g, ok := index[k]
			if !ok {
				g = len(groups)
				index[k] = g
				groups = append(groups, nil)
			}
			groups[g] = append(groups[g], sel[i])
		}
	}
	rows := make([]row, 0, len(groups))
	for _, g := range groups {
		rows = append(rows, makeRow(g, v, spanOfRun, sweeps))
	}
	return writeTable(w, v, rows, sweeps, len(sel))
}

func makeRow(g []perf.Record, v View, spanOfRun map[int64]span, sweeps []perf.Property) row {
	r := row{name: g[0].Task, round: -1, runs: len(g), unit: g[0].Unit, alloc: true}
	if v.perRecord() {
		r.name = g[0].Path
	}
	if v.byRound() || v.perRecord() {
		r.round = g[0].Round
	}
	r.fixture = fixtureCell(g)
	rates := make([]float64, 0, len(g))
	els := make([]float64, 0, len(g))
	var allocB, allocO, gcs uint64
	var overlap int64
	var walls []span
	parents := map[int64]bool{}
	for i := range g {
		rec := &g[i]
		r.count += rec.Count
		r.bg += rec.Background
		r.expected += rec.Expected
		els = append(els, float64(rec.ElapsedNs))
		if rec.ElapsedNs > 0 {
			rates = append(rates, float64(rec.Count)*1e9/float64(rec.ElapsedNs))
		}
		if rec.Latency != nil {
			if r.lat == nil {
				r.lat = new(stats.Histogram)
			}
			r.lat.Merge(rec.Latency)
		}
		if rec.AllocMeasured {
			allocB += rec.AllocBytes
			allocO += rec.AllocObjects
			gcs += rec.GCCycles
		} else {
			r.alloc = false
		}
		overlap += rec.Overlap
		ps, ok := spanOfRun[rec.Parent]
		switch {
		case rec.Parent < 0 || !ok:
			walls = append(walls, spanOf(rec))
		case !parents[rec.Parent]:
			parents[rec.Parent] = true
			walls = append(walls, ps)
		}
	}
	r.rate = stats.Summarize(rates).Median
	if u := unionLen(walls); u > 0 {
		r.wall, r.hasWall = float64(r.count)*1e9/float64(u), true
	}
	r.elapsed = stats.Summarize(els)
	if r.alloc && r.count > 0 {
		c := float64(r.count)
		r.bop, r.aop, r.gop = float64(allocB)/c, float64(allocO)/c, float64(gcs)/c
	} else {
		r.alloc = false
	}
	r.overlap = float64(overlap) / float64(len(g))
	for _, p := range sweeps {
		val := ""
		for i := range g {
			x := p.Values[g[i].Round%len(p.Values)]
			if i > 0 && x != val {
				val = "*"
				break
			}
			val = x
		}
		r.sweeps = append(r.sweeps, val)
	}
	return r
}

// fixtureCell is the fixture column of a row: "yes" when every record is a
// fixture build (perf.Record.Fixture), "-" when none is, "*" otherwise.
func fixtureCell(g []perf.Record) string {
	n := 0
	for i := range g {
		if g[i].Fixture {
			n++
		}
	}
	switch n {
	case 0:
		return "-"
	case len(g):
		return "yes"
	}
	return "*"
}

// dur writes a duration in nanoseconds exactly: a whole number of
// nanoseconds as a time.Duration, anything else as its exact float64 in ns.
func dur(ns float64) string {
	if math.IsNaN(ns) {
		return "-"
	}
	if ns == math.Trunc(ns) && math.Abs(ns) < 1<<62 {
		return time.Duration(int64(ns)).String()
	}
	return num(ns) + "ns"
}

// num writes f exactly: the shortest decimal that reads back as the same
// float64.
func num(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

func writeTable(w io.Writer, v View, rows []row, sweeps []perf.Property, nrec int) error {
	if _, err := fmt.Fprintf(w, "------------> %s (%d rows from %d records)\n", v.title(), len(rows), nrec); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	head := []string{"Operation", "fixture", "round", "runs", "count", "bg", "expected", "rate", "wall rate", "mean", "min", "max", "stddev", "p50 lat", "p99 lat", "p999 lat", "max lat", "B/op", "allocs/op", "gc/op", "overlap"}
	for _, p := range sweeps {
		head = append(head, p.Column)
	}
	if _, err := fmt.Fprintln(tw, strings.Join(head, "\t")+"\t"); err != nil {
		return err
	}
	for i := range rows {
		r := &rows[i]
		round := "-"
		if r.round >= 0 {
			round = strconv.Itoa(r.round)
		}
		wall := "-"
		if r.hasWall {
			wall = num(r.wall) + " " + r.unit + "/s"
		}
		lat := []string{"-", "-", "-", "-"}
		if h := r.lat; h != nil && h.Count() > 0 {
			lat = []string{dur(float64(h.Quantile(0.5))), dur(float64(h.Quantile(0.99))), dur(float64(h.Quantile(0.999))), dur(float64(h.Max()))}
		}
		alloc := []string{"-", "-", "-"}
		if r.alloc {
			alloc = []string{num(r.bop), num(r.aop), num(r.gop)}
		}
		cells := []string{
			r.name, r.fixture, round, strconv.Itoa(r.runs), strconv.FormatInt(r.count, 10), strconv.FormatInt(r.bg, 10), strconv.FormatInt(r.expected, 10),
			num(r.rate) + " " + r.unit + "/s", wall,
			dur(r.elapsed.Mean), dur(r.elapsed.Min), dur(r.elapsed.Max), dur(r.elapsed.StdDev),
		}
		cells = append(cells, lat...)
		cells = append(cells, alloc...)
		cells = append(cells, num(r.overlap))
		cells = append(cells, r.sweeps...)
		if _, err := fmt.Fprintln(tw, strings.Join(cells, "\t")+"\t"); err != nil {
			return err
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "%s\n\n", AllocNote)
	return err
}
