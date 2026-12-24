package catalogue

// catalogue_test.go — self-tests of the catalogue's instruments, recovered
// from catalogue_test.go of example 37 (removed in commit 678ffd0e): the spec
// names map one-to-one onto goldens, the seek-versus-scan rows plan the access
// paths they compare, RO03 takes the count-store path, the read-skew property
// detects the defect it exists for, and the D590 checker rejects each breach.
// The scenarios themselves run in internal/testfw/battery/isolation.

import (
	"bytes"
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/isolationtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// TestCatalogueSpecNamesAreUnique guards the golden-file mapping: two scenarios
// with one spec name would share, and overwrite, one golden.
func TestCatalogueSpecNamesAreUnique(t *testing.T) {
	testfw.Begin(t).Parallel()
	seen := map[string]string{}
	for _, sc := range catalogue() {
		n := sc.specName()
		if prev, dup := seen[n]; dup {
			t.Errorf("spec name %s is used by %s and %s", n, prev, sc.ID)
		}
		seen[n] = sc.ID
		if !strings.HasPrefix(n, strings.ToLower(sc.ID)+"-") {
			t.Errorf("spec %s does not start with its row ID %s", n, sc.ID)
		}
		if sc.Driver == driverLPG && !strings.HasSuffix(n, "-lpg") {
			t.Errorf("lpg-driver spec %s lacks the -lpg suffix", n)
		}
	}
}

// TestSK10AccessPaths proves SK10 compares what it claims to compare: the seek
// arm of each spec is planned as an index seek, and the scan arm is not. Without
// this a planner change could turn both arms into scans and SK10's seek = scan
// check would compare a plan against itself.
func TestSK10AccessPaths(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, build := range []func(*world) *isolationtest.Spec{sk10Hash, sk10Btree} {
		w := &world{}
		spec := build(w)
		t.Run(spec.Name, func(t *testing.T) {
			env, err := w.engine()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { closeEngine(t, env) })
			for _, st := range spec.Setup {
				res, err := env.Eng.RunInTxAny(context.Background(), st.Query, nil)
				if err != nil {
					t.Fatalf("setup %s: %v", st.Name, err)
				}
				closeResult(t, st.Name, res)
			}
			// The statement the spec actually runs, not a reconstruction of it: the
			// planner sees both arms in one plan, and that plan is what must hold
			// one index access (the seek arm) and one label scan (the scan arm).
			read := spec.Sessions[0].Steps[0].Query
			plan, err := env.Eng.Explain(read, nil)
			if err != nil {
				t.Fatal(err)
			}
			if n := strings.Count(plan, "NodeByIndex"); n != 1 {
				t.Errorf("want exactly one index access (the seek arm) in the plan of %q, got %d:\n%s", read, n, plan)
			}
			if n := labelScans(plan); n != 1 {
				t.Errorf("want exactly one label scan (the scan arm) in the plan of %q, got %d:\n%s", read, n, plan)
			}
		})
	}
}

// TestIXAccessPaths proves the index rows compare what they claim to compare:
// after each spec's fixture is built, the seek arm of every seek-vs-scan read the
// spec runs is planned as an index access, and the scan arm as a label scan.
// Without it a planner change could make both arms scans, and seek = scan would
// compare a plan with itself. The label-count read (countL) is excluded: its seek
// arm is the label store, not an index.
//
// A spec that creates its index or constraint in a step, not in its fixture (IX08,
// DD01, DD02, DD05, DD09), lists that DDL here; the test runs it first, so the read
// is checked in the state where the index exists.
func TestIXAccessPaths(t *testing.T) {
	testfw.Begin(t).Parallel()
	const ixK = "CREATE INDEX l_k FOR (n:L) ON (n.k)"
	builds := []struct {
		build func(*world) *isolationtest.Spec
		ddl   []string
	}{
		{build: ix01}, {build: ix02}, {build: ix03}, {build: ix04Hash}, {build: ix04Btree}, {build: ix05},
		{build: ix06}, {build: ix07}, {build: ix08, ddl: []string{ixHash}}, {build: ix09}, {build: ix10},
		{build: ix11Hash}, {build: ix11Btree},
		{build: dd01Commit, ddl: []string{ixHash}}, {build: dd01Rollback, ddl: []string{ixHash}},
		{build: dd02, ddl: []string{ixHash, ixK}}, {build: dd03}, {build: dd04},
		{build: dd05Commit, ddl: []string{uniqueK}}, {build: dd05Rollback, ddl: []string{uniqueK}},
		{build: dd09, ddl: []string{ixHash}}, {build: ab02},
	}
	for _, b := range builds {
		w := &world{}
		spec := b.build(w)
		t.Run(spec.Name, func(t *testing.T) {
			env, err := w.engine()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { closeEngine(t, env) })
			setup := slices.Clone(spec.Setup)
			for i, ddl := range b.ddl {
				setup = append(setup, isolationtest.Step{Name: "ddl" + strconv.Itoa(i), Query: ddl})
			}
			for _, st := range setup {
				res, err := env.Eng.RunInTxAny(context.Background(), st.Query, nil)
				if err != nil {
					t.Fatalf("setup %s: %v", st.Name, err)
				}
				closeResult(t, st.Name, res)
			}
			reads := seekStepQueries(spec)
			if len(reads) == 0 {
				t.Fatal("the spec runs no seek-vs-scan read")
			}
			for _, st := range reads {
				if st.Query == countL {
					continue
				}
				plan, err := env.Eng.Explain(st.Query, explainParams(t, st.Params))
				if err != nil {
					t.Fatalf("explain %s: %v", st.Name, err)
				}
				if n := strings.Count(plan, "NodeByIndex"); n < 1 {
					t.Errorf("step %s: the seek arm of %q is not planned as an index access:\n%s", st.Name, st.Query, plan)
				}
				if n := labelScans(plan); n < 1 {
					t.Errorf("step %s: the scan arm of %q is not planned as a label scan:\n%s", st.Name, st.Query, plan)
				}
			}
		})
	}
}

// TestRO03TakesTheCountStorePath proves RO03 compares what it claims to compare:
// with its fixture built and its threshold set, the bare count is planned as the
// O(1) count store and not as the morsel-parallel count (rmp #3192), and the
// filtered count is planned as neither.
func TestRO03TakesTheCountStorePath(t *testing.T) {
	testfw.Begin(t).Parallel()
	w := &world{}
	spec := ro03(w)
	env, err := w.engine()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeEngine(t, env) })
	for _, st := range spec.Setup {
		res, err := env.Eng.RunInTxAny(context.Background(), st.Query, nil)
		if err != nil {
			t.Fatalf("setup %s: %v", st.Name, err)
		}
		closeResult(t, st.Name, res)
	}
	steps := spec.Sessions[0].Steps
	fast, err := env.Eng.Explain(steps[0].Query, nil)
	if err != nil {
		t.Fatal(err)
	}
	// PagedNodeCount is the paged engine's count-store operator: it answers from
	// the durable count store when the counter is exact for the snapshot.
	if !strings.Contains(fast, "PagedNodeCount") || strings.Contains(fast, "Parallel") {
		t.Errorf("the fast arm %q is not planned as the count store:\n%s", steps[0].Query, fast)
	}
	scan, err := env.Eng.Explain(steps[1].Query, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(scan, "Parallel") {
		t.Errorf("the scan arm %q is planned as a parallel operator:\n%s", steps[1].Query, scan)
	}
}

// labelScans counts the label scans of a physical plan. The engine is paged
// (newGraph), where a label scan is a PagedNodeScan; the plan rendering does
// not name its label, so the count also admits the in-memory engine's
// NodeByLabelScan and every caller's scan arm reads a labelled pattern only.
func labelScans(plan string) int {
	return strings.Count(plan, "NodeByLabelScan") + strings.Count(plan, "PagedNodeScan")
}

// explainParams converts a step's parameters for Engine.Explain.
func explainParams(t *testing.T, in map[string]any) map[string]expr.Value {
	t.Helper()
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]expr.Value, len(in))
	for k, v := range in {
		switch v := v.(type) {
		case string:
			out[k] = expr.StringValue(v)
		case int:
			out[k] = expr.IntegerValue(int64(v))
		default:
			t.Fatalf("parameter $%s has unsupported type %T", k, v)
		}
	}
	return out
}

// TestReadSkewNegativeControl validates the INSTRUMENT: the read-skew row must be
// able to report the anomaly it exists for.
//
// The seam is world.perKeySnapshot, which makes every lpg-driver read take a
// fresh snapshot instead of reading at its transaction's — each key read at its
// own instant, the defect class read skew (A5A) names. With the seam the row's
// property check must report violations, and name the interleavings in which the
// transfer committed between the reads; without it, none. The seam lives only in
// this example's code and is set only here.
func TestReadSkewNegativeControl(t *testing.T) {
	testfw.Begin(t).Parallel()
	run := func(seam bool) []string {
		w := &world{perKeySnapshot: seam}
		spec := sk12ReadSkewLPG(w)
		r := &isolationtest.Runner{NewEngine: w.engine, Observe: readSkewFree()}
		var buf bytes.Buffer
		if err := r.Run(context.Background(), spec, &buf); err != nil {
			t.Fatalf("run (seam=%v): %v", seam, err)
		}
		return r.Violations()
	}
	broken := run(true)
	if len(broken) == 0 {
		t.Fatal("with the per-key-snapshot seam the read-skew row reported no anomaly: " +
			"the check cannot detect the defect it exists for")
	}
	for _, v := range broken {
		t.Logf("seam on, as expected: %s", v)
	}
	// The interleaving that defines read skew: x read, the whole transfer
	// committed, y read.
	const canonical = "s1x s2dx s2cy s2c s1y s1x2 s1c"
	if !slices.ContainsFunc(broken, func(v string) bool { return strings.Contains(v, canonical) }) {
		t.Errorf("the canonical read-skew interleaving %q was not reported; got %v", canonical, broken)
	}
	if healthy := run(false); len(healthy) != 0 {
		t.Errorf("without the seam the read-skew row reported %d violations: %v", len(healthy), healthy)
	}
}

// TestDDLWaitViolationsHasTeeth proves the D590 checker rejects each breach it
// guards: a DML step that waits, a DDL that waits with no older transaction
// open, a DDL that completes while the older transaction is still open, and a
// wait that never completes.
func TestDDLWaitViolationsHasTeeth(t *testing.T) {
	testfw.Begin(t).Parallel()
	spec := &isolationtest.Spec{Name: "teeth", Sessions: []*isolationtest.Session{
		{Name: "s1", Setup: steps(begin("s1b")), Steps: steps(q("s1w", "MATCH (n) SET n.v = 1"), commit("s1c"))},
		{Name: "s2", Steps: steps(q("s2ix", "CREATE INDEX i FOR (n:L) ON (n.s)"), q("s2w", "MATCH (n) SET n.v = 2"))},
	}}
	good := "starting permutation: s1w s2ix s1c s2w\nstep s1w: x\nstep s2ix: CREATE INDEX <waiting ...>\nstep s1c: COMMIT\nstep s2ix: <... completed>\nstep s2w: y\n"
	if v := ddlWaitViolations(spec, good); len(v) != 0 {
		t.Fatalf("a legitimate DDL wait was refused: %v", v)
	}
	for name, golden := range map[string]string{
		"dml waits":       "starting permutation: p\nstep s2w: MATCH <waiting ...>\nstep s2w: <... completed>\n",
		"no older open":   "starting permutation: p\nstep s1c: COMMIT\nstep s2ix: CREATE INDEX <waiting ...>\nstep s2ix: <... completed>\n",
		"early complete":  "starting permutation: p\nstep s2ix: CREATE INDEX <waiting ...>\nstep s2ix: <... completed>\nstep s1c: COMMIT\n",
		"never completes": "starting permutation: p\nstep s2ix: CREATE INDEX <waiting ...>\nstep s1c: COMMIT\n",
	} {
		if v := ddlWaitViolations(spec, golden); len(v) == 0 {
			t.Errorf("%s: no violation reported", name)
		}
	}
}

// closeEngine closes a permutation engine built outside a runner.
func closeEngine(t *testing.T, env *isolationtest.Engine) {
	t.Helper()
	if err := env.Close(); err != nil {
		t.Errorf("close the engine: %v", err)
	}
}

// closeResult closes the result of fixture step name.
func closeResult(t *testing.T, name string, res *cypher.Result) {
	t.Helper()
	if err := res.Close(); err != nil {
		t.Errorf("setup %s: close the result: %v", name, err)
	}
}
