package audit352_test

// labelcount_gate_ab_test.go — forward regression instrument for the
// constant-time labelled count pushdown (rmp #2654), plus the per-row boxing
// finding from the sprint 352 audit.
//
// # What this file is now
//
// It began as an A/B harness that measured the cost of the size gate on
// tryBuildLabelCountScan. That gate is GONE, so the A/B is gone with it: the new
// disable seam (buildOpts.labelCountPushdownDisabled) is unexported and has no
// EngineOptions counterpart by design, so an external package can no longer build
// the slow arm at all, and both arms of the old sweep would now measure the same
// program. The behavioural inverses of the fix live in-package, where they can
// read labelCountScanBuildCount, in cypher/label_count_pushdown_gate_test.go.
//
// What is left here is what an external instrument can still do that the
// in-package tests do not: assert the PROPERTY the fix bought — that a bare
// labelled count is constant in time, in bytes and in allocations as the graph
// grows — and keep measuring the per-row boxing that the audit found underneath
// it.
//
// # Historical numbers (pre-fix, reproducible ONLY at commit a0e5a990)
//
// These coefficients were measured on the defective build: Apple M4, 10 cores,
// macOS 26.5.2, go1.27.0 darwin/arm64, 10 interleaved passes, benchstat n=10, on
// graphs of 1 000 / 10 000 / 50 000 / 60 000 / 100 000 nodes all carrying one
// label. They CANNOT be reproduced on the current tree, because the arm that
// produced them can no longer be constructed from outside package cypher.
//
//	SERIAL pipeline (the gate declining), a 100x range in n:
//	  time    ns     = 586.6   + 26.5631 * n     R2 = 0.999963
//	  allocs  allocs = -185.2  +  1.0000 * n     R2 = 1.000000   (one box per node)
//	  bytes   B      = 62675.2 +  8.2069 * n     R2 = 0.998890   (8 bytes per node)
//	  log-log exponent k = 0.9728 (R2 = 0.999881) — Theta(n)
//
//	LabelCountScan pushdown:
//	  time    ns     = 1420.8  +  0.0000 * n     R2 = 0.05 (no relationship)
//	  allocs  29 constant, B 2168 constant — ZERO variance over the whole range
//	  log-log exponent k = -0.0001 — Theta(1)
//
//	Headline at n = 50 000 (exactly AT the deleted gate's strict-> boundary):
//	  1 316 829 -> 1 418 ns/op   (929x)
//	    477 944 ->  2 168 B/op   (-99.55%)
//	     49 815 ->     29 allocs/op (-99.94%)
//	  The same query was 927x FASTER on a 20% BIGGER graph (50k -> 60k), because
//	  60 000 crossed the threshold and 50 000 did not.
//
//	EngineOptions.DisableParallelScan, which then also forfeited the O(1) count:
//	  n =  60 000: 1 117x slower;  n = 100 000: 1 872x slower.
//
//	Noise floor of this harness at the time: same-vs-same arms never significant
//	(p >= 0.564, largest point deviation 0.33%); cross-round, cross-binary worst
//	|delta| 0.73%; effective cross-arm floor ~2%.
//
// Reproduction of the historical A/B (at a0e5a990 ONLY):
//
//	git checkout a0e5a990
//	go test -c -o /tmp/a.test ./bench/audit352/
//	for i in $(seq 1 10); do
//	  /tmp/a.test -test.run='^$' -test.bench='BenchmarkLabelCountGate' \
//	    -test.count=1 -test.benchmem >> /tmp/gate.txt
//	done
//	benchstat -col /arm -row /n -filter '/arm:(before OR after OR off)' /tmp/gate.txt
//
// Reproduction of what THIS file measures (current tree):
//
//	go test ./bench/audit352/ -run 'LabelCount' -count=1 -v
//	go test -c -o /tmp/a.test ./bench/audit352/
//	for i in $(seq 1 10); do
//	  /tmp/a.test -test.run='^$' -test.bench='BenchmarkLabelCount' \
//	    -test.count=1 -test.benchmem >> /tmp/flat.txt
//	done
//	benchstat -row /n /tmp/flat.txt

import (
	"context"
	"fmt"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

const pushdownLabel = "Item"

// pushdownQuery is the shape the pushdown serves: a bare, group-by-less,
// non-DISTINCT count over a bare single-label scan.
const pushdownQuery = `MATCH (n:` + pushdownLabel + `) RETURN count(n) AS c`

// scanQuery is the same label, made to SCAN. A WHERE wraps the scan in a Filter,
// which is exactly why tryBuildLabelCountScan declines it (a Selection between
// the scan and the aggregate would change which rows are counted), so this shape
// still walks every labelled node and is the vehicle for the boxing measurement.
// The predicate is true for every node, so the scan emits n rows and the
// aggregate consumes n rows.
//
// THE PREDICATE IS `IS NOT NULL`, NOT `p.v >= 0`, AND THE DIFFERENCE IS THE WHOLE
// POINT. Since rmp #2655 an aggregate whose WHERE is a comparison the columnar
// predicate builder recognises reaches the ColumnarFilter chain and reads the node id
// as a raw int64, so the per-row interface box this file exists to attribute NO
// LONGER HAPPENS on `p.v >= 0`. (Since rmp #2657 that chain no longer carries a
// ColumnarProject pre-projection — see [columnarScanPlanFor] — and it is still
// box-free: measured 90 allocs/op at n = 1 000 and 66 at n = 2 000, flat, against
// this shape's +1.0000 per scanned row.) IS NOT NULL is not a shape that builder
// recognises, so it keeps the row plan — the one that still writes
// expr.IntegerValue(id) once per scanned node — and the mechanism stays observable.
// It is equally true for every node, so the row counts are unchanged, and it reads
// the same property, so no second per-row mechanism is introduced.
// [TestLabelCountScanPredicateModes] pins both halves of that statement.
const scanQuery = `MATCH (p:` + pushdownLabel + `) WHERE p.v IS NOT NULL RETURN count(p) AS c`

// columnarScanQuery is the shape scanQuery USED to be, kept so the reason scanQuery
// changed is asserted rather than remembered. See [TestLabelCountScanPredicateModes].
const columnarScanQuery = `MATCH (p:` + pushdownLabel + `) WHERE p.v >= 0 RETURN count(p) AS c`

// The two physical plans this file asserts. Pinning the exact text means an
// unexpected third plan fails loudly instead of being measured under the wrong
// label. Kept in step with the same constants in
// cypher/label_count_pushdown_gate_test.go. The leaf's `(est. rows=1 exact)` arrived
// with rmp #2789: a count-store leaf emits one row by construction, so the estimate
// is the constant 1 at every n and can be pinned with the shape.
const planPushdown = "Project\n└─ LabelCountScan (est. rows=1 exact)"

// scanPlanFor renders the scanning plan for one label. Pinning the text at all
// is what makes an unexpected third plan fail loudly instead of being measured
// under the wrong name.
//
// # Rebased for rmp #2657 — the control is CHEAPER, not WEAKER
//
// The aggregate above the Filter is exec.CountRows, where before rmp #2657 it was
// GlobalAggregateAdapter -> EagerAggregation -> Project. `p` is bound by a
// NON-OPTIONAL NodeByLabelScan, so it cannot be null and count(p) is exactly
// count(*); rewriteCountVarToCountStar normalises the spelling before any recogniser
// runs, tryBuildCountRows then claims the shape, and the pre-projection goes with it.
//
// THIS PLAN'S JOB IS TO BE THE O(n) ARM, and it still is. CountRows pulls one row per
// labelled node through the Filter exactly as the old pipeline did — it merely stops
// building a throwaway single-column row per node on the way. So it remains the
// linear comparison that [TestLabelCountPushdownIsConstantTime]'s O(1)
// LabelCountScan is measured against. A control that had stopped visiting every
// node WOULD be a lost gate, and the constant-time ratchet would catch it; a
// control that visits every node for fewer allocations is just a cheaper control.
// The `(est. rows=N exact)` suffix on the scan leaf arrived with rmp #2765, which
// attached the planner's cardinality estimate to the PHYSICAL plan so PROFILE can
// print it beside the measured row count. Engine.Explain renders the same tree, so
// the annotation shows here too. It is not a measurement and cannot be read as one:
// `est.` marks it, and `exact` is its provenance — a maintained live label count,
// which for these fixtures is n by construction. The plan SHAPE is unchanged, which
// is what this gate is for; only the annotation is new (rmp #2768).
func scanPlanFor(label string, n int) string {
	return "Project\n" +
		"└─ CountRows\n" +
		"   └─ Filter\n" +
		"      └─ NodeByLabelScan [" + label + "] " + estRowsExact(n)
}

// estRowsExact renders the estimate annotation rmp #2765 attaches to a scan leaf
// whose cardinality is a maintained exact count. It is spelled once so a change to
// the annotation's format fails every arm of this file together rather than one.
func estRowsExact(n int) string {
	return "(est. rows=" + strconv.Itoa(n) + " exact)"
}

// planScanFor is scanPlanFor(pushdownLabel, n), kept in step with the same
// constants in cypher/label_count_pushdown_gate_test.go. It became a function of n
// when the estimate annotation arrived: the plan text now depends on the fixture
// size, so a package-level constant could no longer express it.
func planScanFor(n int) string { return scanPlanFor(pushdownLabel, n) }

// columnarScanPlanFor renders the COLUMNAR plan a recognised comparison predicate
// compiles to since rmp #2655 — the chain that reads the node id as a raw int64 and
// therefore does not box it per row.
//
// # Rebased for rmp #2657, and it was a LATENT failure
//
// This arm carries the same count(p) and is normalised to count(*) by the same
// rewrite, so exec.CountRows replaces GlobalAggregateAdapter -> EagerAggregation here
// too and the ColumnarProject pre-projection disappears with them. Nothing reported
// it: assertPlan uses t.Fatalf, so [TestLabelCountScanPredicateModes] aborted on the
// row arm one line earlier and never reached this one. Rebasing [scanPlanFor] alone
// would have left the test red on its second assertion.
//
// Dropping ColumnarProject cost this shape nothing, which was MEASURED rather than
// read off the plan text: allocs/op is 90 at n = 1 000 and 66 at n = 2 000 — flat,
// slope -0.02 per row — against the row arm's +1.0000 per row. ColumnarFilter is
// where the raw int64 read happens, and it is still here.
func columnarScanPlanFor(label string, n int) string {
	return "Project\n" +
		"└─ CountRows\n" +
		"   └─ ColumnarFilter\n" +
		"      └─ NodeByLabelScan [" + label + "] " + estRowsExact(n)
}

// TestLabelCountScanPredicateModes pins the fact that made this file change its
// predicate, so the change is evidence rather than a note.
//
// The two queries differ ONLY in how the WHERE is written, and both are true for
// every node — yet since rmp #2655 they compile to different physical plans, because
// a comparison the columnar predicate builder recognises reaches the ColumnarFilter
// chain from under an aggregate while IS NOT NULL does not. The boxing benchmark
// below needs the ROW plan; without this test, a later change that made IS NOT NULL
// columnar too would silently turn it into a measurement of nothing.
//
// STILL DIFFERENTIAL AFTER rmp #2657, which was checked and not assumed. Both arms
// now carry the same exec.CountRows aggregate — count(p) normalises to count(*) on
// either predicate — so the whole difference between the two plans has narrowed to
// one node, Filter against ColumnarFilter. That is precisely the load-bearing node:
// measured on this fixture, the row arm allocates +1.0000 per scanned row while the
// columnar arm is flat in n (90 allocs/op at n = 1 000, 66 at n = 2 000). Had the
// rewrite collapsed both arms onto ONE plan, this test would have become a
// measurement of nothing and the two constants below would have been a string to
// delete, not a string to update.
func TestLabelCountScanPredicateModes(t *testing.T) {
	const n = 1_000
	e := pushdownEngine(t, n)
	assertPlan(t, e, scanQuery, scanPlanFor(pushdownLabel, n), n)
	assertPlan(t, e, columnarScanQuery, columnarScanPlanFor(pushdownLabel, n), n)
	if got := runPushdownOnce(t, e, columnarScanQuery); got != int64(n) {
		t.Fatalf("%s returned %d, want %d — the two predicates must select the same rows",
			columnarScanQuery, got, n)
	}
}

// ratchetSizes spans a 100x range. 50_000 is kept deliberately: it was the
// largest graph the deleted gate refused (the gate was strict >), so it is where
// a reintroduced size gate would most likely land.
var ratchetSizes = []int{1_000, 10_000, 50_000, 60_000, 100_000}

// pushdownGraphs caches one graph per size, so no measurement pays construction.
var pushdownGraphs = map[int]*lpg.Graph[string, float64]{}

// pushdownEngines caches one warmed engine per size.
var pushdownEngines = map[int]*cypher.Engine{}

// vacuumQuiesceTimeout bounds the wait for a graph's background vacuum to exit.
// A sweep of a few hundred thousand versions takes milliseconds; a vacuum still
// running after this long is churning, and measuring through it would be wrong.
const vacuumQuiesceTimeout = 10 * time.Second

// quiescePushdownVacuums reclaims every cached pushdown graph's superseded
// versions synchronously and waits until no graph's background vacuum goroutine
// is alive, so testing.AllocsPerRun, which counts process-wide mallocs, measures
// the query alone.
//
// Without it the smallest graph is measured while its vacuum is still sweeping
// the 3n versions its construction left: the build is too short for the sweep to
// finish first. Measured under -coverpkg on a quiet host (rmp #2618): a fresh
// 1 000-node graph read 17.0, 23.0 and 28.0 allocs/op with the vacuum running and
// 17.0 every time once it had exited, while the 10 000- and 100 000-node graphs,
// whose builds outlast the sweep, read 17.0 either way. Under load the window
// stretches and the excess fails the constant-allocation assertion.
func quiescePushdownVacuums(tb testing.TB) {
	tb.Helper()
	for n, g := range pushdownGraphs {
		g.ReclaimNow()
		deadline := time.Now().Add(vacuumQuiesceTimeout)
		for g.VacuumStats().Running {
			if time.Now().After(deadline) {
				tb.Fatalf("n=%d: the graph's vacuum is still running after %v; allocs/op cannot be measured without its mallocs", n, vacuumQuiesceTimeout)
			}
			time.Sleep(time.Millisecond)
		}
	}
}

// buildPushdownGraph creates n nodes all carrying pushdownLabel, each with an
// integer property v = i%100.
//
// v is deliberately kept BELOW 256. The Go runtime serves interface conversions
// of integers under 256 from its static staticuint64s table, so reading p.v in
// scanQuery's predicate and projection allocates nothing, so the only per-row heap
// allocation left in that shape is the node id the scan boxes. Raising v above 255
// would add a second per-row allocation and make BenchmarkLabelCountScanBoxing
// measure two mechanisms at once.
func buildPushdownGraph(tb testing.TB, n int) *lpg.Graph[string, float64] {
	tb.Helper()
	if g, ok := pushdownGraphs[n]; ok {
		return g
	}
	g := lpg.New[string, float64](adjlist.Config{})
	for i := 0; i < n; i++ {
		k := fmt.Sprintf("i%d", i)
		if err := g.AddNode(k); err != nil {
			tb.Fatalf("buildPushdownGraph(%d) AddNode: %v", n, err)
		}
		if err := g.SetNodeLabel(k, pushdownLabel); err != nil {
			tb.Fatalf("buildPushdownGraph(%d) SetNodeLabel: %v", n, err)
		}
		if err := g.SetNodeProperty(k, "v", lpg.Int64Value(int64(i%100))); err != nil {
			tb.Fatalf("buildPushdownGraph(%d) SetNodeProperty: %v", n, err)
		}
	}
	pushdownGraphs[n] = g
	return g
}

// pushdownEngine returns a warmed engine over the size-n graph, having asserted
// that both shapes compile to the plans this file measures. A fixture that
// cannot prove its own plan is never handed to a measurement.
func pushdownEngine(tb testing.TB, n int) *cypher.Engine {
	tb.Helper()
	if e, ok := pushdownEngines[n]; ok {
		return e
	}
	e := cypher.NewEngineWithOptions(buildPushdownGraph(tb, n), cypher.EngineOptions{})
	assertPlan(tb, e, pushdownQuery, planPushdown, n)
	assertPlan(tb, e, scanQuery, planScanFor(n), n)
	if got := runPushdownOnce(tb, e, pushdownQuery); got != int64(n) {
		tb.Fatalf("n=%d: %s returned %d", n, pushdownQuery, got)
	}
	if got := runPushdownOnce(tb, e, scanQuery); got != int64(n) {
		tb.Fatalf("n=%d: %s returned %d, so the predicate is not passing every row", n, scanQuery, got)
	}
	pushdownEngines[n] = e
	return e
}

func assertPlan(tb testing.TB, e *cypher.Engine, query, want string, n int) {
	tb.Helper()
	p, err := e.Explain(query, nil)
	if err != nil {
		tb.Fatalf("n=%d Explain(%q): %v", n, query, err)
	}
	if got := strings.TrimSpace(p); got != want {
		tb.Fatalf("n=%d %q compiled to\n%s\nwant\n%s", n, query, got, want)
	}
}

// runPushdownOnce executes query once and returns its single integer column.
func runPushdownOnce(tb testing.TB, e *cypher.Engine, query string) int64 {
	tb.Helper()
	res, err := e.Run(context.Background(), query, nil)
	if err != nil {
		tb.Fatalf("Run(%q): %v", query, err)
	}
	rows, got := 0, int64(-1)
	for res.Next() {
		rows++
		iv, ok := res.ValueAt(0).(expr.IntegerValue)
		if !ok {
			tb.Fatalf("column 0 is %T, want expr.IntegerValue", res.ValueAt(0))
		}
		got = int64(iv)
	}
	if err := res.Err(); err != nil {
		tb.Fatalf("Err(%q): %v", query, err)
	}
	if err := res.Close(); err != nil {
		tb.Fatalf("Close(%q): %v", query, err)
	}
	if rows != 1 {
		tb.Fatalf("%q returned %d rows, want 1", query, rows)
	}
	return got
}

// drainQuery runs query to completion, discarding rows. It is the single
// primitive every measurement in this file uses, and it is named so an
// allocation profile can be attributed to it with `pprof -focus=drainQuery`,
// isolating the measured path from the package's unrelated TestMain fixture.
func drainQuery(tb testing.TB, e *cypher.Engine, query string) {
	res, err := e.Run(context.Background(), query, nil)
	if err != nil {
		tb.Fatalf("Run(%q): %v", query, err)
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		tb.Fatalf("Err(%q): %v", query, err)
	}
	if err := res.Close(); err != nil {
		tb.Fatalf("Close(%q): %v", query, err)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// The O(1) ratchet
// ─────────────────────────────────────────────────────────────────────────────

// Ratchet tolerances. Every one is an ABSOLUTE, STRUCTURAL bound, never a
// fraction of the measured value: a proportional tolerance on a quantity that is
// supposed to be constant grows with the very regression it is meant to catch.
//
//   - allocsSlack / bytesSlack are the deterministic gates and the sharp ones.
//     Pre-fix, allocs/op was exactly n-185.2 with R2 = 1.000000; post-fix it is a
//     flat 31 with zero variance across the whole size range — 29 until rmp #2657,
//     whose rewrite pays two allocations per query BUILD to copy the logical
//     aggregation rather than mutate the plan the cache shares, a fixed cost that is
//     flat in n and therefore leaves this gate's shape untouched. The
//     slack exists only to absorb a single stray allocation from another
//     goroutine, since testing.AllocsPerRun reads process-global counters. A
//     reintroduced size gate puts +49 786 allocations and +475 776 bytes on the
//     n = 50 000 point, i.e. 49 786x and 7 434x these bounds.
//
//   - the PROFILE arm is the structural gate on what the pushdown visits: at
//     every size the plan is Project over LabelCountScan and each operator
//     emits exactly one row, so the number of rows the plan produces is the
//     same constant at n = 1 000 and at n = 100 000. A reintroduced size gate,
//     or a pushdown that declines, puts a NodeByLabelScan emitting n rows in the
//     plan, n rows against a bound of one. It replaced a wall-clock ratio that
//     measured the machine's load rather than the pushdown (rmp #2959).
const (
	allocsSlack = 1
	bytesSlack  = 64
)

// TestLabelCountPushdownIsConstantTime is the forward regression gate for
// rmp #2654: a bare labelled count must cost the same on a 100 000-node graph as
// on a 1 000-node one.
//
// It replaces the A/B sweep this file used to carry. The A/B collapsed by design
// when the gate was removed — there is no longer a slow arm an external package
// can build — so the property, not the difference, is what can still be pinned.
//
// allocs/op is the instrument that actually matters. It is exactly deterministic,
// so a size gate reappearing anywhere in the range shows up as a slope no noise
// floor can hide, and it does so without depending on the machine being quiet.
//
// The rows each operator emits, read from PROFILE, are the structural half:
// exactly one per operator at every size, which only the constant-time
// LabelCountScan plan produces. Both are load-independent.
//
// # No wall-clock assertion (rmp #2959)
//
// The test used to assert max/min ns/op <= 1.5 over the extreme sizes. That
// ratio compared two wall-clock windows, so its subject was the machine's load:
// it failed twice on 2026-09-01 in opposite directions (the 1 000-node graph
// timed 1.63x SLOWER than the 100 000-node one in one run), and again at 1.645
// under parallel load, each time with the allocation arms flat at every size. A
// quiet-machine guard only moved where it could fail. The rows the plan visits
// carry the same proof without depending on the scheduler: a size gate puts a
// NodeByLabelScan emitting n rows in the plan, which the row arm refuses at any
// load. The time per query is still measured and logged, never asserted.
func TestLabelCountPushdownIsConstantTime(t *testing.T) {
	type point struct {
		n      int
		allocs float64
		bytes  uint64
	}
	pts := make([]point, 0, len(ratchetSizes))

	for _, n := range ratchetSizes {
		e := pushdownEngine(t, n)
		// Warm, then measure. AllocsPerRun does its own GC and warm-up run.
		drainQuery(t, e, pushdownQuery)
		// AllocsPerRun counts every malloc in the process, so no background sweep
		// may run inside the window (see quiescePushdownVacuums).
		quiescePushdownVacuums(t)
		allocs := testing.AllocsPerRun(100, func() { drainQuery(t, e, pushdownQuery) })

		// Bytes: bracket a fixed number of iterations with TotalAlloc. TotalAlloc
		// is process-global, so the bracket must be tight and nothing else may run
		// between the two reads.
		const iters = 200
		var m0, m1 runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m0)
		start := time.Now()
		for i := 0; i < iters; i++ {
			drainQuery(t, e, pushdownQuery)
		}
		elapsed := time.Since(start)
		runtime.ReadMemStats(&m1)
		bytes := (m1.TotalAlloc - m0.TotalAlloc) / iters

		assertPushdownVisitsConstantRows(t, e, n)

		pts = append(pts, point{n: n, allocs: allocs, bytes: bytes})
		// Logged, never asserted: wall-clock time measures the machine's load
		// as much as the code (rmp #2959).
		t.Logf("n=%6d  allocs/op=%6.1f  B/op=%7d  ns/op=%d (logged only)", n, allocs, bytes, elapsed.Nanoseconds()/iters)
	}

	base := pts[0]
	for _, p := range pts[1:] {
		if d := p.allocs - base.allocs; d < -allocsSlack || d > allocsSlack {
			t.Errorf("allocs/op is NOT constant in graph size: n=%d gives %.1f, n=%d gives %.1f "+
				"(delta %+.1f, tolerance +/-%d). A bare labelled count must read the label "+
				"index in O(1); a per-node term here means a size gate is back on "+
				"tryBuildLabelCountScan, or the pushdown is declining for this shape.",
				base.n, base.allocs, p.n, p.allocs, d, allocsSlack)
		}
		if d := int64(p.bytes) - int64(base.bytes); d < -bytesSlack || d > bytesSlack {
			t.Errorf("B/op is NOT constant in graph size: n=%d gives %d, n=%d gives %d "+
				"(delta %+d, tolerance +/-%d)", base.n, base.bytes, p.n, p.bytes, d, bytesSlack)
		}
	}

}

// profileRowsRe captures an operator's name and emitted row count from one line
// of a rendered PROFILE tree.
var profileRowsRe = regexp.MustCompile(`^[\s│├└─]*([A-Za-z]+)\b.*\brows=(\d+)`)

// assertPushdownVisitsConstantRows profiles pushdownQuery on the n-node graph
// and requires the constant-time plan's row profile: Project over
// LabelCountScan, one row each. The serial plan a declined pushdown builds
// emits n rows from its NodeByLabelScan.
func assertPushdownVisitsConstantRows(t *testing.T, e *cypher.Engine, n int) {
	t.Helper()
	prof, err := e.Profile(context.Background(), pushdownQuery, nil)
	if err != nil {
		t.Fatalf("n=%d Profile(%q): %v", n, pushdownQuery, err)
	}
	want := []string{"Project", "LabelCountScan"}
	lines := strings.Split(strings.TrimSpace(prof), "\n")
	ops := make([]string, 0, len(lines))
	for _, line := range lines {
		m := profileRowsRe.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("n=%d PROFILE line %q carries no row count:\n%s", n, line, prof)
		}
		ops = append(ops, m[1])
		if rows, _ := strconv.ParseInt(m[2], 10, 64); rows != 1 {
			t.Errorf("n=%d: %s emitted %d rows, want 1: a bare labelled count must read the "+
				"label's count, not visit its nodes; a per-node row count means a size gate is "+
				"back on tryBuildLabelCountScan, or the pushdown is declining for this shape:\n%s",
				n, m[1], rows, prof)
		}
	}
	if strings.Join(ops, ",") != strings.Join(want, ",") {
		t.Errorf("n=%d: PROFILE operators %v, want %v:\n%s", n, ops, want, prof)
	}
}

// BenchmarkLabelCountPushdown is the single-arm sweep behind the ratchet. It
// exists to produce the numbers (`benchstat -row /n`) that the ratchet only
// bounds, and it brackets its timed loop with a plan re-check so a plan that
// drifts mid-run fails the run instead of being averaged.
func BenchmarkLabelCountPushdown(b *testing.B) {
	for _, n := range ratchetSizes {
		_ = pushdownEngine(b, n)
	}
	runtime.GC()
	for _, n := range ratchetSizes {
		b.Run(fmt.Sprintf("n=%06d", n), func(b *testing.B) {
			e := pushdownEngine(b, n)
			assertPlan(b, e, pushdownQuery, planPushdown, n)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				drainQuery(b, e, pushdownQuery)
			}
			b.StopTimer()
			assertPlan(b, e, pushdownQuery, planPushdown, n)
		})
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// The per-row boxing finding
// ─────────────────────────────────────────────────────────────────────────────
//
// TestLabelCountBoxingAttribution, the differential that attributed one convT64
// box per scanned node id, was retired by user decision (rmp #3195): since
// bd22cf09 (rmp #2211) the scan allocates node ids in batches of 8/16/32/64, so
// its one-box-per-row model no longer holds. The per-row boxing contract is now
// pinned by TestScan_BatchBoxingAllocsPerRow in cypher/exec/idbox_test.go and by
// cypher/scan_batch_box_diff_test.go.

// BenchmarkLabelCountScanBoxing measures the SCANNING shape at sizes on both sides
// of the 256-id boundary, so the per-row allocation is read from -benchmem rather
// than from a number typed into a table.
func BenchmarkLabelCountScanBoxing(b *testing.B) {
	for _, n := range []int{200, 256, 300, 1_000, 2_000} {
		b.Run(fmt.Sprintf("n=%06d", n), func(b *testing.B) {
			e := pushdownEngine(b, n)
			assertPlan(b, e, scanQuery, planScanFor(n), n)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				drainQuery(b, e, scanQuery)
			}
		})
	}
}
