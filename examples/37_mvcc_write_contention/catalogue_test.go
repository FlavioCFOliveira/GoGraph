package main

// catalogue_test.go — the regression gate for the deterministic MVCC scenario
// catalogue (rmp #2933). Layer: short.
//
// # Where the golden files live, and why
//
// The goldens are in internal/isolationtest/testdata, beside the harness's own.
// That is decided by the harness, not chosen here: isolationtest.Check hands the
// relative path testdata/<spec>.golden to goldens.Assert, which resolves it
// against the source directory of ITS caller — golden.go in
// internal/isolationtest — so every spec checked through Check reads and writes
// its golden there, whichever package runs it. The four rows that already had
// goldens there (WW01 lost-update, SK01 write-skew, SK06
// read-only-anomaly-named, SK09 bank-transfer) are mapped in README.md and not
// duplicated. Every catalogue golden is named <row id>-<scenario>, so the
// catalogue's files are told apart from the harness's own by prefix.

import (
	"bytes"
	"context"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/isolationtest"
)

// TestMain runs every test of this example under goleak: the catalogue starts one
// goroutine per session per permutation and one engine (with its vacuum) per
// permutation, so a missed close would leak thousands of goroutines.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// goldenDir is where isolationtest.Check keeps every golden (see the file
// comment), relative to this package.
const goldenDir = "../../internal/isolationtest/testdata"

// catalogueGolden matches the catalogue's golden names: a catalogue row ID
// prefix (ww01-, sk12-, mg02-, ix04-, dd01-, ...). The harness's own goldens carry no
// such prefix.
var catalogueGolden = regexp.MustCompile(`^(ww|sk|mg|ix|dd|ab|hz|ro|se|ri|gg|fp)\d{2}-.*\.golden$`)

// maxPermutations is the short-layer ceiling on one spec's interleavings. Every
// spec is checked against it rather than assumed to fit, because the multinomial
// grows fast enough that a spec which looks small can be six figures.
const maxPermutations = 128

// TestCatalogue runs every scenario over every interleaving it declares and
// diffs its transcript against its golden. A scenario that carries a
// property check must also report no violation, and no step of any scenario may
// block: GoGraph's DML takes no locks (F7), so a <waiting ...> line is a defect.
func TestCatalogue(t *testing.T) {
	t.Parallel()
	for _, sc := range catalogue() {
		w := &world{}
		spec := sc.build(w)
		t.Run(sc.ID+"/"+spec.Name, func(t *testing.T) {
			t.Parallel()
			if n := isolationtest.CountPermutations(spec); n.Cmp(big.NewInt(maxPermutations)) > 0 {
				t.Fatalf("spec %s enumerates %s permutations, above the short-layer ceiling %d",
					spec.Name, n, maxPermutations)
			}
			if len(isolationtest.Permutations(spec)) == 0 {
				t.Fatalf("spec %s runs no permutation: an adjacency filter or a named list removed all of them", spec.Name)
			}
			var check isolationtest.Observer
			if sc.check != nil {
				check = sc.check()
			}
			r := &isolationtest.Runner{NewEngine: w.engine, Observe: check}
			isolationtest.Check(t, spec, r)
			for _, v := range r.Violations() {
				t.Errorf("property violated: %s", v)
			}
		})
	}
}

// TestCatalogueNeverBlocks asserts, from the golden transcripts themselves,
// the blocking contract of D590 (F7 refined), and that every catalogue golden
// belongs to a scenario — a golden whose spec was renamed or removed would
// otherwise sit there asserting nothing.
//
// DML never blocks. DDL may wait for older snapshots (the paged engine's
// CREATE INDEX and CREATE CONSTRAINT wait until every snapshot older than the
// statement has ended), and only for them:
//
//  1. a waiting step is a DDL statement, and at least one other session held
//     a transaction open when it started (it waits only for transactions older
//     than itself);
//  2. it completes only after the last of those transactions ended, and in
//     the same permutation (the wait ends when they end);
//  3. no step never completes (no deadlock). A permutation the runner reports
//     invalid — its script hands a step to a session still waiting — is
//     accepted only when that session waits on such a DDL step: the
//     interleaving cannot happen, nothing is stuck.
func TestCatalogueNeverBlocks(t *testing.T) {
	t.Parallel()
	want := map[string]bool{}
	for _, sc := range catalogue() {
		spec := sc.build(&world{})
		name := spec.Name
		want[name+".golden"] = true
		// #nosec G304 -- a fixed fixture directory and a spec name from the catalogue.
		b, err := os.ReadFile(filepath.Join(goldenDir, name+".golden"))
		if err != nil {
			t.Errorf("scenario %s %s has no golden: %v", sc.ID, name, err)
			continue
		}
		for _, v := range ddlWaitViolations(spec, string(b)) {
			t.Errorf("golden %s: %s", name, v)
		}
	}
	entries, err := os.ReadDir(goldenDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if catalogueGolden.MatchString(e.Name()) && !want[e.Name()] {
			t.Errorf("%s/%s belongs to no catalogue scenario", goldenDir, e.Name())
		}
	}
}

// isDDL reports whether query is a schema statement.
var isDDL = regexp.MustCompile(`(?i)^\s*(CREATE|DROP)\s+(INDEX|CONSTRAINT)\b`)

// txEffect reports how step st changes its session's open-transaction state:
// +1 opens one, -1 ends it, 0 neither.
func txEffect(st isolationtest.Step) int {
	switch st.Ctl {
	case isolationtest.Begin, isolationtest.BeginRead:
		return 1
	case isolationtest.Commit, isolationtest.Rollback:
		return -1
	}
	switch {
	case strings.HasPrefix(st.Label, "lpg: Session.BeginVersionedTx"), strings.HasPrefix(st.Label, "lpg: Graph.BeginRead"):
		return 1
	case strings.HasPrefix(st.Label, "lpg: Session.EndVersionedTx"), strings.HasPrefix(st.Label, "lpg: Graph.EndRead"),
		strings.HasPrefix(st.Label, "lpg: WriteTx.Abandon"):
		return -1
	}
	return 0
}

// ddlWaitViolations checks golden, the transcript of spec, against the D590
// contract (see TestCatalogueNeverBlocks) and returns every violation.
func ddlWaitViolations(spec *isolationtest.Spec, golden string) []string {
	owner := map[string]int{}
	byName := map[string]isolationtest.Step{}
	initialOpen := map[int]bool{}
	for si, sess := range spec.Sessions {
		for _, st := range sess.Setup {
			if txEffect(st) > 0 {
				initialOpen[si] = true
			}
		}
		for _, st := range sess.Steps {
			owner[st.Name], byName[st.Name] = si, st
		}
	}
	var out []string
	var (
		perm    string
		open    map[int]bool
		waiting map[string]map[int]bool // waiting DDL step -> older open sessions not yet ended
	)
	reset := func(p string) {
		perm, open, waiting = p, map[int]bool{}, map[string]map[int]bool{}
		for si := range initialOpen {
			open[si] = true
		}
	}
	finish := func() {
		for st := range waiting {
			out = append(out, fmt.Sprintf("permutation %q: DDL step %s never completed", perm, st))
		}
	}
	for _, line := range strings.Split(golden, "\n") {
		if p, ok := strings.CutPrefix(line, "starting permutation: "); ok {
			finish()
			reset(p)
			continue
		}
		rest, ok := strings.CutPrefix(line, "step ")
		if !ok {
			continue
		}
		name, body, _ := strings.Cut(rest, ": ")
		switch {
		case strings.Contains(body, "INVALID PERMUTATION"):
			// The script hands a step to a session still waiting: the runner
			// abandons the interleaving as impossible (as PostgreSQL's
			// isolation tester does). Legitimate only when the wait is a DDL
			// waiting for an older transaction; the permutation ends here.
			_, blockedOn, _ := strings.Cut(body, "still blocked on ")
			if _, ok := waiting[strings.TrimSpace(blockedOn)]; !ok {
				out = append(out, fmt.Sprintf("permutation %q: step %s: %s", perm, name, body))
			}
			waiting = map[string]map[int]bool{}
		case strings.Contains(body, "NEVER COMPLETED"):
			out = append(out, fmt.Sprintf("permutation %q: step %s: %s", perm, name, body))
		case body == "<... completed>":
			if older := waiting[name]; len(older) != 0 {
				out = append(out, fmt.Sprintf("permutation %q: DDL step %s completed while an older transaction was open", perm, name))
			}
			delete(waiting, name)
		case strings.HasSuffix(body, "<waiting ...>"):
			st := byName[name]
			if !isDDL.MatchString(st.Query) {
				out = append(out, fmt.Sprintf("permutation %q: non-DDL step %s blocked", perm, name))
				continue
			}
			older := map[int]bool{}
			for si := range open {
				if si != owner[name] {
					older[si] = true
				}
			}
			if len(older) == 0 {
				out = append(out, fmt.Sprintf("permutation %q: DDL step %s waited with no older transaction open", perm, name))
			}
			waiting[name] = older
		default:
			st, known := byName[name]
			if !known {
				continue
			}
			si := owner[name]
			switch txEffect(st) {
			case 1:
				open[si] = true
			case -1:
				delete(open, si)
				for _, older := range waiting {
					delete(older, si)
				}
			}
		}
	}
	finish()
	return out
}

// TestCatalogueSpecNamesAreUnique guards the golden-file mapping: two scenarios
// with one spec name would share, and overwrite, one golden.
func TestCatalogueSpecNamesAreUnique(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	for _, build := range []func(*world) *isolationtest.Spec{sk10Hash, sk10Btree} {
		w := &world{}
		spec := build(w)
		t.Run(spec.Name, func(t *testing.T) {
			env, err := w.engine()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = env.Close() }()
			for _, st := range spec.Setup {
				res, err := env.Eng.RunInTxAny(context.Background(), st.Query, nil)
				if err != nil {
					t.Fatalf("setup %s: %v", st.Name, err)
				}
				_ = res.Close()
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
	t.Parallel()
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
			defer func() { _ = env.Close() }()
			setup := slices.Clone(spec.Setup)
			for i, ddl := range b.ddl {
				setup = append(setup, isolationtest.Step{Name: "ddl" + strconv.Itoa(i), Query: ddl})
			}
			for _, st := range setup {
				res, err := env.Eng.RunInTxAny(context.Background(), st.Query, nil)
				if err != nil {
					t.Fatalf("setup %s: %v", st.Name, err)
				}
				_ = res.Close()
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
	t.Parallel()
	w := &world{}
	spec := ro03(w)
	env, err := w.engine()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = env.Close() }()
	for _, st := range spec.Setup {
		res, err := env.Eng.RunInTxAny(context.Background(), st.Query, nil)
		if err != nil {
			t.Fatalf("setup %s: %v", st.Name, err)
		}
		_ = res.Close()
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
	t.Parallel()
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
	t.Parallel()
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
