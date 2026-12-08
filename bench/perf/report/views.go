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
// by the exact length of the union of the row's own records' measured work on
// the run timeline (MeasuredUnion), never by summed elapsed times or by a
// parent's span, so concurrent records are counted once; and every run writes
// machine-readable outputs that benchstat reads, result values that are not
// timings (AddMetric) included. Rows are keyed by record path, so two items
// with the same name in different places are never merged.
package report

import (
	"cmp"
	"fmt"
	"io"
	"math"
	"math/big"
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
	// SumByName aggregates records by record path, one row per item of the
	// script (RepSumByName).
	SumByName
	// SumByNameRound aggregates by record path and round (RepSumByNameRound).
	SumByNameRound
	// SumByPrefix aggregates the records whose name starts with the prefix,
	// by record path (RepSumByPref).
	SumByPrefix
	// SumByPrefixRound aggregates them by record path and round
	// (RepSumByPrefRound).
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

// AllocNote states what the columns hold: it is printed under every table.
const AllocNote = "note: Operation is the record path; fixture 'yes' marks the build of a fixture or long-lived state (perf.TaskType.Fixture): real GoGraph work, but a one-off build rate, not benchmark throughput; " +
	"elapsed columns are per-record ElapsedNs, the exact union of the Do intervals the record contains (Setup, Teardown, Verify, controls and framework work are never included); " +
	"every value except stddev is exact: rate, wall rate, mean, B/op, allocs/op, gc/op and overlap are computed in exact rational arithmetic and printed digit for digit when their decimal expansion terminates, otherwise as the shortest decimal of their nearest float64, never with an exponent; durations are shown in h/m/s/ms/µs only when the value is a whole number of nanoseconds (an exact conversion), otherwise in ns; stddev is irrational in general and is the shortest decimal of its correctly rounded float64, in ns; " +
	"rate is the median of per-record count/elapsed over the records whose elapsed is above 0 ns: a record at 0 ns (work below the clock's resolution) has no rate, since count/0 is undefined, and is excluded, the cell then stating '(k of n records at 0 ns excluded)'; wall rate is count over the exact union of the row's own records' measured work, '-' when that union cannot be determined exactly, for a disabled ('-') item, a mixed-unit sequence (count '-') or an untimed record; " +
	"p50/p99/p999/max lat are exact nearest-rank quantiles of every latency sample of '>' sequences, and 'lat n' is the number of samples, '(1/k)' when latency.every = k sampled one execution in k ('-' without samples); " +
	"timing columns are '-' for records run with alloc.exact = true, whose stop-the-world reads perturb timings; " +
	"B/op, allocs/op and gc/op are exact runtime.ReadMemStats deltas around each Do, shown only when every record of the row measured them (alloc.exact = true, main worker, no concurrent benchmark goroutine), '-' otherwise; " +
	"bg is the part of count done by background items; late starts counts paced starts later than the pacer's slack ('-' when not paced)."

// row is one line of a view.
type row struct {
	name     string
	round    int
	runs     int
	count    int64
	bg       int64
	expected int64
	unit     string
	hasCount bool     // a single-unit row: count and bg are counts
	rate     *big.Rat // exact median of per-record rates
	rateN    int      // rate records of the row
	rateZero int      // rate records at 0 ns, excluded from rate (count/0 is undefined)
	wall     *big.Rat // count / exact union of the row's records' measured work
	mean     *big.Rat // exact mean of ElapsedNs
	minNs    int64
	maxNs    int64
	stddev   float64 // correctly rounded sample standard deviation of ElapsedNs
	timed    bool
	lat      *stats.Samples
	every    int64
	alloc    bool
	bop      *big.Rat
	aop      *big.Rat
	gop      *big.Rat
	overlap  *big.Rat
	paced    bool
	late     int64
	sweeps   []string
	fixture  string // "yes", "-", or "*" when the row's records disagree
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
			path  string
			round int
		}
		index := map[key]int{}
		for i := range sel {
			k := key{path: sel[i].Path, round: -1}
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
		rows = append(rows, makeRow(g, v, sweeps))
	}
	return writeTable(w, v, rows, sweeps, len(sel))
}

func makeRow(g []perf.Record, v View, sweeps []perf.Property) row {
	r := row{name: g[0].Path, round: -1, runs: len(g), unit: g[0].Unit, alloc: true, hasCount: true, every: 1}
	if v.byRound() || v.perRecord() {
		r.round = g[0].Round
	}
	r.fixture = fixtureCell(g)
	rates := make([]*big.Rat, 0, len(g))
	els := make([]float64, 0, len(g))
	sumNs := new(big.Int)
	var allocB, allocO, gcs uint64
	var overlap int64
	allRate := true
	for i := range g {
		rec := &g[i]
		if rec.Unit == "" {
			r.hasCount = false
		}
		r.count += rec.Count
		r.bg += rec.Background
		r.expected += rec.Expected
		if !rec.Untimed {
			if !r.timed || rec.ElapsedNs < r.minNs {
				r.minNs = rec.ElapsedNs
			}
			if !r.timed || rec.ElapsedNs > r.maxNs {
				r.maxNs = rec.ElapsedNs
			}
			r.timed = true
			els = append(els, float64(rec.ElapsedNs)) // exact: ns below 2^53
			sumNs.Add(sumNs, big.NewInt(rec.ElapsedNs))
		}
		switch {
		case !rateRecord(rec):
			allRate = false
		case rec.ElapsedNs > 0:
			r.rateN++
			rates = append(rates, stats.RateRat(rec.Count, rec.ElapsedNs))
		default:
			r.rateN++
			r.rateZero++
		}
		if rec.Latency != nil && rec.Latency.Count() > 0 {
			if r.lat == nil {
				r.lat = new(stats.Samples)
			}
			r.lat.Merge(rec.Latency)
			r.every = max(r.every, rec.LatencyEvery)
		}
		if rec.AllocMeasured {
			allocB += rec.AllocBytes
			allocO += rec.AllocObjects
			gcs += rec.GCCycles
		} else {
			r.alloc = false
		}
		overlap += rec.Overlap
		if rec.PaceStarts > 0 {
			r.paced = true
			r.late += rec.PaceLateStarts
		}
	}
	if allRate && len(rates) > 0 {
		r.rate = stats.MedianRat(rates)
	}
	if !allRate {
		r.rateZero = 0 // the row shows no rate: nothing is excluded from one
	}
	if u, ok := MeasuredUnion(g); allRate && ok && u > 0 {
		r.wall = stats.RateRat(r.count, u)
	}
	if r.timed {
		r.mean = new(big.Rat).SetFrac(sumNs, big.NewInt(int64(len(els))))
		r.stddev = stats.Summarize(els).StdDev
	}
	if r.alloc && r.hasCount && r.count > 0 {
		c := big.NewInt(r.count)
		r.bop, r.aop, r.gop = perUnit(allocB, c), perUnit(allocO, c), perUnit(gcs, c)
	} else {
		r.alloc = false
	}
	r.overlap = big.NewRat(overlap, int64(len(g)))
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

// cells renders r as the cells of one table line.
func (r *row) cells() []string {
	round := "-"
	if r.round >= 0 {
		round = strconv.Itoa(r.round)
	}
	count, bg := "-", "-"
	if r.hasCount {
		count, bg = strconv.FormatInt(r.count, 10), strconv.FormatInt(r.bg, 10)
	}
	rate, wall := "-", "-"
	if r.rate != nil {
		rate = stats.DecimalString(r.rate) + " " + r.unit + "/s"
	}
	if r.rateZero > 0 {
		rate += " (" + strconv.Itoa(r.rateZero) + " of " + strconv.Itoa(r.rateN) + " records at 0 ns excluded)"
	}
	if r.wall != nil {
		wall = stats.DecimalString(r.wall) + " " + r.unit + "/s"
	}
	el := []string{"-", "-", "-", "-"}
	if r.timed {
		el = []string{durRat(r.mean), durNs(r.minNs), durNs(r.maxNs), floatNs(r.stddev)}
	}
	lat := []string{"-", "-", "-", "-", "-"}
	if h := r.lat; h != nil && h.Count() > 0 {
		n := strconv.FormatUint(h.Count(), 10)
		if r.every > 1 {
			n += " (1/" + strconv.FormatInt(r.every, 10) + ")"
		}
		lat = []string{durNs(h.P50()), durNs(h.P99()), durNs(h.P999()), durNs(h.Max()), n}
	}
	alloc := []string{"-", "-", "-"}
	if r.alloc {
		alloc = []string{stats.DecimalString(r.bop), stats.DecimalString(r.aop), stats.DecimalString(r.gop)}
	}
	late := "-"
	if r.paced {
		late = strconv.FormatInt(r.late, 10)
	}
	cells := make([]string, 0, 23+len(r.sweeps))
	cells = append(cells, r.name, r.fixture, round, strconv.Itoa(r.runs), count, bg, strconv.FormatInt(r.expected, 10), rate, wall)
	cells = append(cells, el...)
	cells = append(cells, lat...)
	cells = append(cells, alloc...)
	cells = append(cells, stats.DecimalString(r.overlap), late)
	return append(cells, r.sweeps...)
}

// perUnit is total/count exactly; count is positive.
func perUnit(total uint64, count *big.Int) *big.Rat {
	return new(big.Rat).SetFrac(new(big.Int).SetUint64(total), count)
}

// durNs writes a whole number of nanoseconds as a time.Duration: an exact
// conversion to h, m, s, ms or µs.
func durNs(ns int64) string { return time.Duration(ns).String() }

// durRat writes an exact duration in nanoseconds: as a time.Duration when it
// is a whole number of nanoseconds, otherwise as stats.DecimalString in ns
// (no unit conversion, no exponent).
func durRat(ns *big.Rat) string {
	if ns.IsInt() && ns.Num().IsInt64() {
		return durNs(ns.Num().Int64())
	}
	return stats.DecimalString(ns) + "ns"
}

// floatNs writes an irrational duration (a standard deviation) in ns as the
// shortest decimal of its float64, without exponent; NaN is "-".
func floatNs(ns float64) string {
	if math.IsNaN(ns) {
		return "-"
	}
	return strconv.FormatFloat(ns, 'f', -1, 64) + "ns"
}

func writeTable(w io.Writer, v View, rows []row, sweeps []perf.Property, nrec int) error {
	if _, err := fmt.Fprintf(w, "------------> %s (%d rows from %d records)\n", v.title(), len(rows), nrec); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	head := []string{"Operation", "fixture", "round", "runs", "count", "bg", "expected", "rate", "wall rate", "mean", "min", "max", "stddev", "p50 lat", "p99 lat", "p999 lat", "max lat", "lat n", "B/op", "allocs/op", "gc/op", "overlap", "late starts"}
	for _, p := range sweeps {
		head = append(head, p.Column)
	}
	if _, err := fmt.Fprintln(tw, strings.Join(head, "\t")+"\t"); err != nil {
		return err
	}
	for i := range rows {
		if _, err := fmt.Fprintln(tw, strings.Join(rows[i].cells(), "\t")+"\t"); err != nil {
			return err
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "%s\n\n", AllocNote)
	return err
}
