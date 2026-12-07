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
// by the elapsed time of the enclosing sequence's own record, never by summed
// elapsed times; and every run writes machine-readable outputs that benchstat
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

// AllocNote states the limitation of the allocation columns (#3232): it is
// printed under every table that shows them.
const AllocNote = "note: B/op and allocs/op are runtime/metrics /gc/heap/allocs deltas, which publish small allocations per cached span: exact over windows much larger than a span, near zero for a few small allocations (stats.RuntimeSample)."

// row is one line of a view.
type row struct {
	name    string
	round   int
	runs    int
	count   int64
	unit    string
	rate    float64 // median of per-record rates
	wall    float64 // count / enclosing-sequence elapsed
	elapsed stats.Summary
	p50     int64
	p99     int64
	p999    int64
	max     int64
	bop     float64
	aop     float64
	overlap float64
	sweeps  []string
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
	elapsedOf := make(map[int64]int64, len(recs))
	for i := range recs {
		elapsedOf[recs[i].RunNum] = recs[i].ElapsedNs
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
		rows = append(rows, makeRow(g, v, elapsedOf, sweeps))
	}
	return writeTable(w, v, rows, sweeps, len(sel))
}

func makeRow(g []perf.Record, v View, elapsedOf map[int64]int64, sweeps []perf.Property) row {
	r := row{name: g[0].Task, round: -1, runs: len(g), unit: g[0].Unit}
	if v.perRecord() {
		r.name = g[0].Path
	}
	if v.byRound() || v.perRecord() {
		r.round = g[0].Round
	}
	rates := make([]float64, 0, len(g))
	els := make([]float64, 0, len(g))
	var lat stats.Histogram
	var allocB, allocO uint64
	var overlap int64
	var wallNs int64
	parents := map[int64]bool{}
	for i := range g {
		rec := &g[i]
		r.count += rec.Count
		els = append(els, float64(rec.ElapsedNs))
		if rec.ElapsedNs > 0 {
			rates = append(rates, float64(rec.Count)/time.Duration(rec.ElapsedNs).Seconds())
		}
		if rec.Latency != nil {
			lat.Merge(rec.Latency)
		}
		allocB += rec.AllocBytes
		allocO += rec.AllocObjects
		overlap += rec.Overlap
		pe, ok := elapsedOf[rec.Parent]
		switch {
		case rec.Parent < 0 || !ok:
			wallNs += rec.ElapsedNs
		case !parents[rec.Parent]:
			parents[rec.Parent] = true
			wallNs += pe
		}
	}
	r.rate = stats.Summarize(rates).Median
	if wallNs > 0 {
		r.wall = float64(r.count) / time.Duration(wallNs).Seconds()
	}
	r.elapsed = stats.Summarize(els)
	if lat.Count() > 0 {
		r.p50, r.p99, r.p999, r.max = lat.Quantile(0.5), lat.Quantile(0.99), lat.Quantile(0.999), lat.Max()
	} else {
		r.p50, r.p99, r.p999 = int64(r.elapsed.Quantile(0.5)), int64(r.elapsed.Quantile(0.99)), int64(r.elapsed.Quantile(0.999))
		r.max = int64(r.elapsed.Max)
	}
	ops := float64(max(r.count, 1))
	r.bop, r.aop = float64(allocB)/ops, float64(allocO)/ops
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

func dur(ns float64) string {
	if math.IsNaN(ns) {
		return "-"
	}
	return time.Duration(int64(math.Round(ns))).String()
}

func num(f float64) string { return strconv.FormatFloat(f, 'f', 1, 64) }

func writeTable(w io.Writer, v View, rows []row, sweeps []perf.Property, nrec int) error {
	if _, err := fmt.Fprintf(w, "------------> %s (%d rows from %d records)\n", v.title(), len(rows), nrec); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	head := []string{"Operation", "round", "runs", "count", "rate", "wall rate", "mean", "min", "max", "stddev", "p50", "p99", "p999", "max lat", "B/op", "allocs/op", "overlap"}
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
		cells := []string{
			r.name, round, strconv.Itoa(r.runs), strconv.FormatInt(r.count, 10),
			num(r.rate) + " " + r.unit + "/s", num(r.wall) + " " + r.unit + "/s",
			dur(r.elapsed.Mean), dur(r.elapsed.Min), dur(r.elapsed.Max), dur(r.elapsed.StdDev),
			dur(float64(r.p50)), dur(float64(r.p99)), dur(float64(r.p999)), dur(float64(r.max)),
			num(r.bop), num(r.aop), num(r.overlap),
		}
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
