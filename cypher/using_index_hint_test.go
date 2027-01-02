package cypher_test

// using_index_hint_test.go — the USING planner hints (rmp #2165; T915 for the
// original gap, recorded resolved in docs/tck/DIVERGENCES.md).
//
// AC1: USING INDEX, USING INDEX SEEK, USING SCAN and USING JOIN ON parse and
//      change the chosen plan, proven through Engine.Explain against the
//      unhinted plan.
// AC2: an unsatisfiable hint behaves per design D9: a hint unusable by
//      construction is an error wrapping cypher.ErrInvalidHint; a missing index
//      or an unplannable join is a warning Notification, and an error wrapping
//      cypher.ErrHintedIndexNotFound or cypher.ErrJoinHintUnfulfillable under
//      EngineOptions.HintsError.
// AC3: the automatic index choice without a hint is unchanged.
// AC4: race-clean (t.Parallel) and goleak-clean (TestMain in testmain_test.go).

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// TestUsingIndexHint_AutomaticSelectionWithHashIndex verifies that, in the
// absence of an explicit hint, the planner automatically selects
// NodeByIndexSeek when a hash index on the queried property exists.
func TestUsingIndexHint_AutomaticSelectionWithHashIndex(t *testing.T) {
	t.Parallel()

	_, eng := newPersonGraph(t, 50, true /* withIndex */)

	plan, err := eng.Explain(`MATCH (n:Person {name: "Alice"}) RETURN n`, nil)
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if !strings.Contains(plan, "NodeByIndexSeek") {
		t.Errorf("expected NodeByIndexSeek in plan with hash index present; got:\n%s", plan)
	}
}

// TestUsingIndexHint_NoIndexFallsBackToScan verifies the complementary case:
// without an index the planner does NOT use NodeByIndexSeek.
func TestUsingIndexHint_NoIndexFallsBackToScan(t *testing.T) {
	t.Parallel()

	_, eng := newPersonGraph(t, 50, false /* withIndex */)

	plan, err := eng.Explain(`MATCH (n:Person {name: "Alice"}) RETURN n`, nil)
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if strings.Contains(plan, "NodeByIndexSeek") {
		t.Errorf("unexpected NodeByIndexSeek without hash index; got:\n%s", plan)
	}
}

// hintFixture is a graph where the unhinted planner keeps a scan or a fixed
// anchor for every hinted shape below: 1000 (:A)-[:R]->(:B)-[:S]->(:C) chains,
// a btree on A.p and B.p (every range below is unselective, so the gate
// declines it), a hash index on A.s and a btree relationship index on R.w.
func hintFixture(t *testing.T, opts *cypher.EngineOptions) *cypher.Engine {
	t.Helper()
	eng := cypher.NewEngineWithOptions(lpgtest.StringFloat64(t), *opts)
	for _, q := range []string{
		"UNWIND range(0, 999) AS i CREATE (:A {p: i, s: 'x' + toString(i)})-[:R {w: i % 100}]->(:B {p: i % 10})-[:S]->(:C {q: i})",
		"CREATE INDEX FOR (n:A) ON (n.p) OPTIONS {indexType: 'btree'}",
		"CREATE INDEX FOR (n:B) ON (n.p) OPTIONS {indexType: 'btree'}",
		"CREATE INDEX FOR (n:A) ON (n.s)",
		"CREATE INDEX FOR ()-[r:R]-() ON (r.w) OPTIONS {indexType: 'btree'}",
	} {
		hintExec(t, eng, q)
	}
	return eng
}

func hintExec(t *testing.T, eng *cypher.Engine, q string) {
	t.Helper()
	r, err := eng.RunInTxAny(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	for r.Next() {
	}
	if err := r.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	_ = r.Close()
}

// hintRows runs q and returns its rows (sorted) and notifications.
func hintRows(t *testing.T, eng *cypher.Engine, q string) ([]string, []cypher.Notification, error) {
	t.Helper()
	r, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = r.Close() }()
	var rows []string
	for r.Next() {
		var b strings.Builder
		for i := range r.Columns() {
			b.WriteString(r.ValueAt(i).String())
			b.WriteByte('|')
		}
		rows = append(rows, b.String())
	}
	sort.Strings(rows)
	return rows, r.Notifications(), r.Err()
}

func explainOf(t *testing.T, eng *cypher.Engine, q string) string {
	t.Helper()
	p, err := eng.Explain(q, nil)
	if err != nil {
		t.Fatalf("Explain(%q): %v", q, err)
	}
	return p
}

// TestUsingHints_ChangeThePlan: each hint form changes the physical plan
// against the unhinted query, returns the same rows, and raises no notification.
func TestUsingHints_ChangeThePlan(t *testing.T) {
	t.Parallel()
	eng := hintFixture(t, &cypher.EngineOptions{})
	cases := []struct {
		name, plain, hinted string
		want, notWant       string // in the hinted plan / absent from it
	}{
		{"index bypasses the selectivity gate",
			"MATCH (a:A) WHERE a.p > 5 RETURN a.p",
			"MATCH (a:A) USING INDEX a:A(p) WHERE a.p > 5 RETURN a.p",
			"NodeByIndexRangeScan", ""},
		// Without the arithmetic, which can fail, the planner starts at b by itself (rmp #4145).
		{"index seek on an interior node re-roots the edge",
			"MATCH (a:A)-[:R]->(b:B) WHERE b.p = 5 AND a.p + 0 >= 0 RETURN a.p",
			"MATCH (a:A)-[:R]->(b:B) USING INDEX SEEK b:B(p) WHERE b.p = 5 AND a.p + 0 >= 0 RETURN a.p",
			"NodeByIndexRangeScan", ""},
		{"index on the leaf moves its predicate down",
			"MATCH (a:A)-[:R]->(b:B) WHERE a.s = 'x5' RETURN b.p",
			"MATCH (a:A)-[:R]->(b:B) USING INDEX a:A(s) WHERE a.s = 'x5' RETURN b.p",
			"NodeByIndexSeek", ""},
		{"scan forbids the index",
			"MATCH (a:A {s: 'x5'}) RETURN a.p",
			"MATCH (a:A {s: 'x5'}) USING SCAN a:A RETURN a.p",
			"NodeByLabelScan", "NodeByIndexSeek"},
		{"relationship index bypasses the selectivity gate",
			"MATCH (a)-[r:R]->(b) WHERE r.w > 50 RETURN r.w",
			"MATCH (a)-[r:R]->(b) USING INDEX r:R(w) WHERE r.w > 50 RETURN r.w",
			"DirectedRelationshipIndexSeekByRange", ""},
		{"join on an interior node",
			"MATCH (a:A)-[:R]->(v:B)-[:S]->(c:C) WHERE c.q < 10 RETURN a.p, c.q",
			"MATCH (a:A)-[:R]->(v:B)-[:S]->(c:C) USING JOIN ON v WHERE c.q < 10 RETURN a.p, c.q",
			"NodeHashJoin", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plain, hinted := explainOf(t, eng, tc.plain), explainOf(t, eng, tc.hinted)
			if plain == hinted {
				t.Fatalf("the hint did not change the plan:\n%s", hinted)
			}
			if !strings.Contains(hinted, tc.want) || (tc.notWant != "" && strings.Contains(hinted, tc.notWant)) {
				t.Fatalf("hinted plan lacks %q or has %q:\n%s", tc.want, tc.notWant, hinted)
			}
			want, _, err := hintRows(t, eng, tc.plain)
			if err != nil {
				t.Fatal(err)
			}
			got, notes, err := hintRows(t, eng, tc.hinted)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("the hint changed the rows: %d vs %d", len(got), len(want))
			}
			if len(notes) != 0 {
				t.Fatalf("a fulfilled hint raised notifications: %v", notes)
			}
		})
	}
}

// TestUsingHints_InvalidHintIsAnError: a hint unusable by construction is
// always an error wrapping ErrInvalidHint (Neo4j's InvalidHintException).
func TestUsingHints_InvalidHintIsAnError(t *testing.T) {
	t.Parallel()
	eng := hintFixture(t, &cypher.EngineOptions{})
	for _, q := range []string{
		"MATCH (a:A) USING INDEX z:A(p) WHERE a.p = 1 RETURN a",                                  // not bound by the MATCH
		"MATCH (a:A) WITH a MATCH (a)-->(b) USING INDEX a:A(p) WHERE a.p = 1 RETURN b",           // bound earlier
		"MATCH (a:A) WITH *, a AS c MATCH (c:A)-->(b) USING INDEX c:A(p) WHERE c.p = 1 RETURN b", // bound earlier, beside a star
		"MATCH (a:A) USING INDEX a:B(p) WHERE a.p = 1 RETURN a",                                  // label not on a
		"MATCH (a:A) USING INDEX a:A(p) WHERE a.s = 'x' RETURN a",                                // property unused
		"MATCH (a:A), (b:B) USING INDEX a:A(p) WHERE a.p = b.p RETURN a",                         // two properties
		"MATCH (a:A) USING INDEX SEEK a:A(p) WHERE a.p IS NOT NULL RETURN a",                     // SEEK on a scan
		"MATCH (a:A) USING INDEX a:A(p) USING SCAN a:A WHERE a.p = 1 RETURN a",                   // two leaf hints
		"MATCH (a:A)-[r:R]->(b) USING JOIN ON r RETURN a",                                        // relationship join
	} {
		_, _, err := hintRows(t, eng, q)
		if !errors.Is(err, cypher.ErrInvalidHint) {
			t.Errorf("%s: err = %v, want ErrInvalidHint", q, err)
		}
	}
	if _, _, err := hintRows(t, eng, "MATCH (a:A) USING RANGE INDEX a:A(p) WHERE a.p = 1 RETURN a"); err == nil ||
		!strings.Contains(err.Error(), "USING RANGE INDEX is not supported") {
		t.Errorf("a typed RANGE index hint was not refused: %v", err)
	}
}

// TestUsingHints_UnfulfilledIsAWarningOrAnError: a hint no path can honour is a
// warning Notification by default and an error under HintsError.
func TestUsingHints_UnfulfilledIsAWarningOrAnError(t *testing.T) {
	t.Parallel()
	warn := hintFixture(t, &cypher.EngineOptions{})
	strict := hintFixture(t, &cypher.EngineOptions{HintsError: true})
	cases := []struct {
		q, code string
		target  error
	}{
		{"MATCH (a:A) USING INDEX a:A(q) WHERE a.q = 1 RETURN a",
			"Neo.ClientNotification.Schema.HintedIndexNotFound", cypher.ErrHintedIndexNotFound},
		{"MATCH (a:A)-[:R]->(b:B) USING JOIN ON a RETURN b",
			"Neo.ClientNotification.Statement.JoinHintUnfulfillableWarning", cypher.ErrJoinHintUnfulfillable},
	}
	for _, tc := range cases {
		rows, notes, err := hintRows(t, warn, tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if len(notes) != 1 || notes[0].Code != tc.code {
			t.Fatalf("%s: notifications %v, want one %s", tc.q, notes, tc.code)
		}
		plain, _, _ := hintRows(t, warn, strings.NewReplacer(" USING INDEX a:A(q)", "", " USING JOIN ON a", "").Replace(tc.q))
		if !slices.Equal(rows, plain) {
			t.Fatalf("%s: an unfulfilled hint changed the rows", tc.q)
		}
		if _, _, err := hintRows(t, strict, tc.q); !errors.Is(err, tc.target) {
			t.Fatalf("%s under HintsError: err = %v, want %v", tc.q, err, tc.target)
		}
	}
	// Disable* switches win over hints: the disabled path leaves the hint
	// unfulfilled.
	off := hintFixture(t, &cypher.EngineOptions{DisableRangeIndexSeek: true})
	if _, notes, err := hintRows(t, off, "MATCH (a:A) USING INDEX a:A(p) WHERE a.p > 5 RETURN a.p"); err != nil || len(notes) != 1 {
		t.Fatalf("a disabled range seek: notes %v, err %v", notes, err)
	}
}

// TestUsingHints_IdentifiersSurviveTokenisation: the five hint keywords stay
// usable as variables, labels, property keys and relationship types.
func TestUsingHints_IdentifiersSurviveTokenisation(t *testing.T) {
	t.Parallel()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	hintExec(t, eng, "CREATE (:Index {using: 1})-[:JOIN {seek: 2}]->(:Scan {index: 3})")
	rows, _, err := hintRows(t, eng, "MATCH (index:Index)-[join:JOIN]->(scan:Scan) RETURN index.using, join.seek, scan.index")
	if err != nil || len(rows) != 1 || rows[0] != "1|2|3|" {
		t.Fatalf("rows %v, err %v", rows, err)
	}
}
