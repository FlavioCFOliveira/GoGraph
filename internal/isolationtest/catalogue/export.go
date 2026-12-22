package catalogue

// export.go — the exported surface the isolation battery runs: every scenario,
// and the blocking-contract check of the goldens. Recovered from
// catalogue_test.go of example 37 (removed in commit 678ffd0e).

import (
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/isolationtest"
)

// MaxPermutations is the ceiling on one scenario's interleavings. Every spec
// is checked against it rather than assumed to fit, because the multinomial
// grows fast enough that a spec which looks small can be six figures.
const MaxPermutations = 128

// Scenario is one catalogue row driven through one driver (Cypher or lpg).
// It is a value; its methods are safe for concurrent use.
type Scenario struct {
	sc scenario
}

// Scenarios returns every scenario, in catalogue order.
func Scenarios() []Scenario {
	rows := catalogue()
	out := make([]Scenario, len(rows))
	for i, sc := range rows {
		out[i] = Scenario{sc: sc}
	}
	return out
}

// ID returns the catalogue row, for example "WW02".
func (s Scenario) ID() string { return s.sc.ID }

// Driver returns the surface the scenario drives: "cypher" or "lpg".
func (s Scenario) Driver() string { return s.sc.Driver }

// Name returns the spec name, which is also the golden's base name.
func (s Scenario) Name() string { return s.sc.specName() }

// Permutations returns how many interleavings the scenario runs.
func (s Scenario) Permutations() int {
	return len(isolationtest.Permutations(s.sc.build(&world{})))
}

// Run runs the scenario over every interleaving it declares, each on a fresh
// graph, and diffs the transcript against its golden (isolationtest.Check). It
// fails t when the spec enumerates more than [MaxPermutations] interleavings,
// runs none, or breaks the property the row declares.
func (s Scenario) Run(t *testing.T) {
	t.Helper()
	w := &world{}
	spec := s.sc.build(w)
	if n := isolationtest.CountPermutations(spec); n.Cmp(big.NewInt(MaxPermutations)) > 0 {
		t.Fatalf("spec %s enumerates %s permutations, above the ceiling %d", spec.Name, n, MaxPermutations)
	}
	if len(isolationtest.Permutations(spec)) == 0 {
		t.Fatalf("spec %s runs no permutation: an adjacency filter or a named list removed all of them", spec.Name)
	}
	var check isolationtest.Observer
	if s.sc.check != nil {
		check = s.sc.check()
	}
	r := &isolationtest.Runner{NewEngine: w.engine, Observe: check}
	isolationtest.Check(t, spec, r)
	for _, v := range r.Violations() {
		t.Errorf("property violated: %s", v)
	}
}

// goldenDir returns internal/isolationtest/testdata, where isolationtest.Check
// keeps every golden.
func goldenDir() string {
	dir := "."
	if _, self, _, ok := runtime.Caller(0); ok {
		dir = filepath.Dir(self)
	}
	return filepath.Join(dir, "..", "testdata")
}

// catalogueGolden matches the catalogue's golden names: a row ID prefix (ww01-,
// sk12-, mg02-, ix04-, dd01-, ...). The harness's own goldens carry no prefix.
var catalogueGolden = regexp.MustCompile(`^(ww|sk|mg|ix|dd|ab|hz|ro|se|ri|gg|fp)\d{2}-.*\.golden$`)

// CheckGoldens fails t for every scenario without a golden, for every golden
// transcript that breaks the blocking contract of D590, and for every golden
// with a catalogue name that belongs to no scenario (it would assert nothing).
//
// DML never blocks. DDL may wait for older snapshots (CREATE INDEX and CREATE
// CONSTRAINT wait until every snapshot older than the statement has ended),
// and only for them:
//
//  1. a waiting step is a DDL statement, and at least one other session held
//     a transaction open when it started;
//  2. it completes only after the last of those transactions ended, and in
//     the same permutation;
//  3. no step never completes (no deadlock). A permutation the runner reports
//     invalid — its script hands a step to a session still waiting — is
//     accepted only when that session waits on such a DDL step.
func CheckGoldens(t *testing.T) {
	t.Helper()
	dir := goldenDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := root.Close(); err != nil {
			t.Errorf("close %s: %v", dir, err)
		}
	}()
	want := map[string]bool{}
	for _, sc := range catalogue() {
		spec := sc.build(&world{})
		name := spec.Name
		want[name+".golden"] = true
		b, err := root.ReadFile(name + ".golden")
		if err != nil {
			t.Errorf("scenario %s %s has no golden: %v", sc.ID, name, err)
			continue
		}
		for _, v := range ddlWaitViolations(spec, string(b)) {
			t.Errorf("golden %s: %s", name, v)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if catalogueGolden.MatchString(e.Name()) && !want[e.Name()] {
			t.Errorf("%s/%s belongs to no catalogue scenario", dir, e.Name())
		}
	}
}

// isDDL reports whether query is a schema statement.
var isDDL = regexp.MustCompile(`(?i)^\s*(CREATE|DROP)\s+(INDEX|CONSTRAINT)\b`)

// txEffect reports how step st changes its session's open-transaction state:
// +1 opens one, -1 ends it, 0 neither.
func txEffect(st *isolationtest.Step) int {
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
// contract (see [CheckGoldens]) and returns every violation.
func ddlWaitViolations(spec *isolationtest.Spec, golden string) []string {
	owner := map[string]int{}
	byName := map[string]isolationtest.Step{}
	initialOpen := map[int]bool{}
	for si, sess := range spec.Sessions {
		for i := range sess.Setup {
			if txEffect(&sess.Setup[i]) > 0 {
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
			switch txEffect(&st) {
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
