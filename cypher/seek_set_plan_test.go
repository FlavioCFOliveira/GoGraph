package cypher_test

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// The cost gate's two thresholds, restated here so the fixture's sizes are
// visibly chosen against them rather than by coincidence: a label must hold at
// least 1024 nodes, and the merged posting count must stay within 10 % of the
// label population.
const (
	seekSetPopulation = 4000 // >> rangeSeekMinLabelPopulation, so the floor is cleared
	seekSetBudget     = 400  // 10 % of the population
)

// seekSetFixture builds a :P label of seekSetPopulation nodes with a unique
// string name and a hash index over it, so each key's posting list holds exactly
// one node and a key count converts directly into a posting count.
func seekSetFixture(t *testing.T) *cypher.Engine {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	run := func(q string) {
		t.Helper()
		res, err := eng.RunAny(context.Background(), q, nil)
		if err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
		for res.Next() {
		}
		if err := res.Err(); err != nil {
			t.Fatalf("setup %q: %v", q, err)
		}
		if err := res.Close(); err != nil {
			t.Fatalf("setup close %q: %v", q, err)
		}
	}
	run(fmt.Sprintf(
		`UNWIND range(1, %d) AS i CREATE (:P {id: i, name: 'name-' + toString(i)})`, seekSetPopulation))
	// A shared name on two nodes, so a single key can carry a posting list of two
	// and duplicate-suppression has something to suppress.
	run(`CREATE (:P {id: -1, name: 'shared'}), (:P {id: -2, name: 'shared'})`)
	run(`CREATE INDEX p_name FOR (n:P) ON (n.name)`)
	return eng
}

// keyList renders a Cypher list literal of n distinct existing keys.
func keyList(n int) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := 1; i <= n; i++ {
		if i > 1 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "'name-%d'", i)
	}
	b.WriteByte(']')
	return b.String()
}

// TestSeekSet_AccessPath is acceptance criterion (1): an UNWIND-bound key set
// reaches the index with ONE access path.
func TestSeekSet_AccessPath(t *testing.T) {
	t.Parallel()
	eng := seekSetFixture(t)

	cases := []struct {
		name    string
		query   string
		wantOp  string
		absentO string
	}{
		{
			name:   "two-key set seeks",
			query:  `UNWIND ['name-7','name-9'] AS k MATCH (a:P {name: k}) RETURN a`,
			wantOp: "NodeByIndexSeekSet",
		},
		{
			name:   "duplicate keys still seek: the set is deduplicated before probing",
			query:  `UNWIND ['name-7','name-7'] AS k MATCH (a:P {name: k}) RETURN a`,
			wantOp: "NodeByIndexSeekSet",
		},
		{
			// The string index does not hold a node whose name is the integer 7,
			// yet `a.name = 7` is true for it, so the seek alone would lose it
			// (rmp #2954): the set is declined and scanned.
			name:    "a non-string key declines the seek",
			query:   `UNWIND ['name-7', 7] AS k MATCH (a:P {name: k}) RETURN a`,
			wantOp:  "NodeByLabelScan",
			absentO: "NodeByIndexSeekSet",
		},
		{
			name:   "a NULL key does not prevent the seek",
			query:  `UNWIND ['name-7', null] AS k MATCH (a:P {name: k}) RETURN a`,
			wantOp: "NodeByIndexSeekSet",
		},
		{
			// A single key belongs to the ordinary seek: routing it through the set
			// operator would add a merge for no gain.
			name:    "a one-key set uses the single-key seek, not the set operator",
			query:   `UNWIND ['name-7'] AS k MATCH (a:P {name: k}) RETURN a`,
			wantOp:  "NodeByIndexSeek",
			absentO: "NodeByIndexSeekSet",
		},
		{
			// A runtime key set cannot be enumerated at plan time.
			name:    "a parameter key list is not served and scans",
			query:   `UNWIND $keys AS k MATCH (a:P {name: k}) RETURN a`,
			wantOp:  "NodeByLabelScan",
			absentO: "NodeByIndexSeek",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := eng.ExplainLogical(tc.query, nil)
			if err != nil {
				t.Fatalf("Explain: %v", err)
			}
			if !strings.Contains(plan, tc.wantOp) {
				t.Errorf("want %s in the plan\n%s", tc.wantOp, plan)
			}
			if tc.absentO != "" && strings.Contains(plan, tc.absentO) {
				t.Errorf("did not want %s in the plan\n%s", tc.absentO, plan)
			}
		})
	}
}

// TestSeekSet_AllAbsentKeysSeek pins rmp #3062: a key set none of whose keys is
// in the hash index seeks and returns zero rows, for literal keys and for
// parameter keys alike. Before the fix the gate declined an empty merged posting
// count and the plan scanned the whole label to return the same zero rows.
func TestSeekSet_AllAbsentKeysSeek(t *testing.T) {
	t.Parallel()
	eng := seekSetFixture(t)
	params, err := cypher.BindParams(map[string]any{"k1": "absent-1", "k2": "absent-2"})
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	for _, q := range []string{
		`UNWIND ['absent-1','absent-2'] AS k MATCH (a:P {name: k}) RETURN a.name AS nm`,
		`MATCH (a:P) WHERE a.name = 'absent-1' OR a.name = 'absent-2' RETURN a.name AS nm`,
		`MATCH (a:P) WHERE a.name = $k1 OR a.name = $k2 RETURN a.name AS nm`,
	} {
		prof, err := eng.Profile(context.Background(), q, params)
		if err != nil {
			t.Fatalf("Profile %q: %v", q, err)
		}
		if !strings.Contains(prof, "NodeByIndexSeekSet (rows=0,") {
			t.Errorf("%q: a key set with every key absent must seek the index and return "+
				"zero rows, not scan the label:\n%s", q, prof)
		}
	}
}

// TestSeekSet_CostGate is acceptance criterion (2): the gate declines when the key
// set covers a large fraction of the label, and the plan reverts to a scan.
//
// The spike measured why this is mandatory rather than tidy. The plan being
// replaced costs Θ(N + rows), not Θ(rows·N), because the Apply materialises the
// label scan once and joins the keys against it. The gain is therefore N/rows and
// vanishes as the key count approaches N — so an ungated rewrite would pay for one
// probe per key only to arrive at a posting list the size of the scan it replaced.
func TestSeekSet_CostGate(t *testing.T) {
	t.Parallel()
	eng := seekSetFixture(t)

	cases := []struct {
		name     string
		keys     int
		wantSeek bool
	}{
		{name: "well inside the budget", keys: 2, wantSeek: true},
		{name: "just inside the budget", keys: seekSetBudget, wantSeek: true},
		{name: "one key past the budget", keys: seekSetBudget + 1, wantSeek: false},
		{name: "far past the budget", keys: seekSetBudget * 3, wantSeek: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := `UNWIND ` + keyList(tc.keys) + ` AS k MATCH (a:P {name: k}) RETURN a`
			plan, err := eng.ExplainLogical(q, nil)
			if err != nil {
				t.Fatalf("Explain: %v", err)
			}
			gotSeek := strings.Contains(plan, "NodeByIndexSeekSet")
			if gotSeek != tc.wantSeek {
				t.Errorf("%d keys: seek = %v, want %v\n%s", tc.keys, gotSeek, tc.wantSeek, plan)
			}
			if !tc.wantSeek && !strings.Contains(plan, "NodeByLabelScan") {
				t.Errorf("%d keys: declining the seek must leave a scan\n%s", tc.keys, plan)
			}
		})
	}
}

// TestSeekSet_DeclinedHintIsDroppedNotEvaluated is the regression test for a
// defect this task introduced and then measured.
//
// The rewrite pushes the key set into the Apply's inner arm as a disjunction, so
// the seek can recognise it. When the cost gate declines, that disjunction is
// redundant — it is implied by the Selection retained above the Apply — but it is
// NOT free: evaluating a k-term disjunction over every node of the label costs
// Θ(k·N). Measured at N=20 000 with 2 001 keys, leaving it in place cost 2 952 ms
// against 19.4 ms with it dropped, and ~12 ms for the plan that existed before the
// rewrite. A gate that "declines" into a plan 150× slower than the one it was
// meant to preserve is not a gate.
//
// The fix drops an unclaimed hint at build time. This test pins it structurally
// rather than by timing: the declined plan must contain exactly ONE Selection —
// the retained one — so the hint is provably absent, which makes the declined plan
// identical in shape to the pre-rewrite plan.
func TestSeekSet_DeclinedHintIsDroppedNotEvaluated(t *testing.T) {
	t.Parallel()
	eng := seekSetFixture(t)

	declined := `UNWIND ` + keyList(seekSetBudget+1) + ` AS k MATCH (a:P {name: k}) RETURN a`
	plan, err := eng.ExplainLogical(declined, nil)
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if got := strings.Count(plan, "Selection"); got != 1 {
		t.Errorf("a declined key set must leave exactly 1 Selection (the retained one), got %d — "+
			"the pushed hint is still in the plan and will be evaluated per node\n%s", got, plan)
	}

	// The same query with a claimable key set keeps its retained Selection too, so
	// the count above is not merely counting the hint's absence everywhere.
	claimed := `UNWIND ['name-1','name-2'] AS k MATCH (a:P {name: k}) RETURN a`
	plan, err = eng.ExplainLogical(claimed, nil)
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if got := strings.Count(plan, "Selection"); got != 1 {
		t.Errorf("a claimed key set renders as the seek plus the retained Selection, got %d Selections\n%s", got, plan)
	}
	if !strings.Contains(plan, "NodeByIndexSeekSet") {
		t.Errorf("want the key-set seek\n%s", plan)
	}
}

// TestSeekSet_SizeGateDeclinesBeforeExtracting is the second regression test for
// the declined path, and covers the second way it was measured to regress.
//
// Extraction boxes one expr.Value per disjunct and builds a deduplication map over
// them, and it runs on every build — once per query execution. Rejecting a set
// only AFTER paying that cost left 20.2 ms and 6 021 surplus allocations at 2 001
// keys, against 15.7 ms and none for the same query before the rewrite existed. A
// size gate now declines first.
//
// The observable consequence asserted here is that a set far past the budget is
// declined just as a set one key past it is — the size gate must not be a
// different verdict from the posting-count gate, only a cheaper route to the same
// one — and that a set AT the budget still seeks, so the size gate has not
// swallowed the servable range.
func TestSeekSet_SizeGateDeclinesBeforeExtracting(t *testing.T) {
	t.Parallel()
	eng := seekSetFixture(t)

	cases := []struct {
		keys     int
		wantSeek bool
	}{
		{keys: seekSetBudget, wantSeek: true},      // at the budget: still served
		{keys: seekSetBudget + 1, wantSeek: false}, // one past: declined
		{keys: seekSetBudget * 8, wantSeek: false}, // far past: declined by size
	}
	for _, tc := range cases {
		q := `UNWIND ` + keyList(tc.keys) + ` AS k MATCH (a:P {name: k}) RETURN a`
		plan, err := eng.ExplainLogical(q, nil)
		if err != nil {
			t.Fatalf("%d keys: Explain: %v", tc.keys, err)
		}
		if got := strings.Contains(plan, "NodeByIndexSeekSet"); got != tc.wantSeek {
			t.Errorf("%d keys: seek = %v, want %v", tc.keys, got, tc.wantSeek)
		}
		// Whichever path is chosen, the rows must be the whole key set.
		rows := namesOf(t, eng, `UNWIND `+keyList(tc.keys)+` AS k MATCH (a:P {name: k}) RETURN a.name AS nm`, nil)
		if len(rows) != tc.keys {
			t.Errorf("%d keys: got %d rows, want %d", tc.keys, len(rows), tc.keys)
		}
	}
}

// TestSeekSet_PopulationFloor asserts the other half of the gate: below the
// population floor no seek is attempted, so a trivial label never pays an exact
// count to decide something it cannot win.
//
// The fixture was 500 nodes, chosen under the floor when the floor was 1024, and
// its premise was that "a scan of a few hundred nodes is a few microseconds and an
// index descent cannot win". MEASURED, that premise is false by a wide margin on
// this very shape: at 500 nodes the scan cost 6 484 allocations against 164 for
// the seek set, and at 1023 nodes 13 239 against 168 — 39.5x and 78.8x. #2367
// lowered the floor to 64 on that evidence, so the fixture moved below the new
// floor rather than the assertion being relaxed. What the floor buys is not speed
// at 500 nodes; it is not taking a count for a label too small to win.
func TestSeekSet_PopulationFloor(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	for _, q := range []string{
		// Under rangeSeekMinLabelPopulation, so the floor is what declines the seek.
		`UNWIND range(1, 32) AS i CREATE (:S {name: 'n-' + toString(i)})`,
		`CREATE INDEX s_name FOR (n:S) ON (n.name)`,
	} {
		res, err := eng.RunAny(context.Background(), q, nil)
		if err != nil {
			t.Fatalf("setup: %v", err)
		}
		for res.Next() {
		}
		_ = res.Close()
	}

	plan, err := eng.ExplainLogical(`UNWIND ['n-1','n-2'] AS k MATCH (a:S {name: k}) RETURN a`, nil)
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if strings.Contains(plan, "NodeByIndexSeekSet") {
		t.Errorf("a 32-node label is below the population floor; want a scan\n%s", plan)
	}
}

// TestSeekSet_ResultIdentity is acceptance criterion (3): result-identity
// established DIFFERENTIALLY against the scan plan.
//
// Each case runs the same query twice — once where the seek fires and once on an
// engine whose label is too small for the gate to allow it, so the second run is
// the scan plan by construction — and requires identical rows. This is stronger
// than asserting expected rows: it cannot pass by both plans being wrong the same
// way only if the expectation is also checked, which it is.
func TestSeekSet_ResultIdentity(t *testing.T) {
	t.Parallel()
	seekEng := seekSetFixture(t)

	// The differential partner: the same data and index, but a label population
	// under the floor, so no seek can fire and every query takes the scan path.
	scanEng := func() *cypher.Engine {
		g := lpgtest.StringFloat64(t)
		e := cypher.NewEngine(g)
		for _, q := range []string{
			`UNWIND range(1, 20) AS i CREATE (:P {id: i, name: 'name-' + toString(i)})`,
			`CREATE (:P {id: -1, name: 'shared'}), (:P {id: -2, name: 'shared'})`,
			`CREATE INDEX p_name FOR (n:P) ON (n.name)`,
		} {
			res, err := e.RunAny(context.Background(), q, nil)
			if err != nil {
				t.Fatalf("scan-engine setup: %v", err)
			}
			for res.Next() {
			}
			_ = res.Close()
		}
		return e
	}()

	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{
			name:  "distinct keys",
			query: `UNWIND ['name-7','name-9'] AS k MATCH (a:P {name: k}) RETURN a.name AS nm`,
			want:  []string{"name-7", "name-9"},
		},
		{
			// One row per (input row, matched node) pair: the duplicate key must
			// NOT be collapsed even though the probe deduplicates it.
			name:  "duplicate row keys each emit a row",
			query: `UNWIND ['name-7','name-7'] AS k MATCH (a:P {name: k}) RETURN a.name AS nm`,
			want:  []string{"name-7", "name-7"},
		},
		{
			// Two nodes share this name, so one key yields two rows; with the key
			// twice, four.
			name:  "a multi-node posting list crosses with duplicate keys",
			query: `UNWIND ['shared','shared'] AS k MATCH (a:P {name: k}) RETURN a.name AS nm`,
			want:  []string{"shared", "shared", "shared", "shared"},
		},
		{
			name:  "type-mismatch key contributes nothing",
			query: `UNWIND ['name-7', 7] AS k MATCH (a:P {name: k}) RETURN a.name AS nm`,
			want:  []string{"name-7"},
		},
		{
			name:  "NULL key contributes nothing",
			query: `UNWIND ['name-7', null] AS k MATCH (a:P {name: k}) RETURN a.name AS nm`,
			want:  []string{"name-7"},
		},
		{
			// Cross-type numeric equality must not be served by the string-keyed
			// hash index: 7 and 7.0 are equal under openCypher, and a string index
			// cannot express that.
			name:  "cross-type numeric keys match nothing on a string index",
			query: `UNWIND [7, 7.0] AS k MATCH (a:P {name: k}) RETURN a.name AS nm`,
			want:  nil,
		},
		{
			name:  "a key with no match contributes nothing",
			query: `UNWIND ['name-7','absent'] AS k MATCH (a:P {name: k}) RETURN a.name AS nm`,
			want:  []string{"name-7"},
		},
		{
			name:  "every key absent yields no rows",
			query: `UNWIND ['absent-1','absent-2'] AS k MATCH (a:P {name: k}) RETURN a.name AS nm`,
			want:  nil,
		},
		{
			// The retained filter must still reject rows the seek admits.
			name:  "a conjoined non-key predicate still filters",
			query: `UNWIND ['name-7','name-9'] AS k MATCH (a:P) WHERE a.name = k AND a.id > 8 RETURN a.name AS nm`,
			want:  []string{"name-9"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seekRows := namesOf(t, seekEng, tc.query, nil)
			scanRows := namesOf(t, scanEng, tc.query, nil)

			if !equalStrings(seekRows, tc.want) {
				t.Errorf("seek plan: got %v, want %v", seekRows, tc.want)
			}
			if !equalStrings(scanRows, tc.want) {
				t.Errorf("scan plan: got %v, want %v", scanRows, tc.want)
			}
			if !equalStrings(seekRows, scanRows) {
				t.Errorf("seek and scan plans disagree: %v vs %v", seekRows, scanRows)
			}
		})
	}
}

// TestSeekSet_DeclinedGateIsResultIdentical checks the boundary the cost gate
// creates: a key set one past the budget takes the scan, and must return exactly
// what the same set one under the budget would have returned by seeking.
//
// This is the gate's own correctness test. A gate that changed results as it
// switched paths would be worse than no gate.
func TestSeekSet_DeclinedGateIsResultIdentical(t *testing.T) {
	t.Parallel()
	eng := seekSetFixture(t)

	for _, keys := range []int{seekSetBudget, seekSetBudget + 1} {
		q := `UNWIND ` + keyList(keys) + ` AS k MATCH (a:P {name: k}) RETURN a.name AS nm`
		got := namesOf(t, eng, q, nil)
		if len(got) != keys {
			t.Fatalf("%d keys: got %d rows, want %d", keys, len(got), keys)
		}
		want := make([]string, 0, keys)
		for i := 1; i <= keys; i++ {
			want = append(want, fmt.Sprintf("name-%d", i))
		}
		sort.Strings(want)
		if !equalStrings(got, want) {
			t.Fatalf("%d keys: rows differ from the expected key set", keys)
		}
	}
}

// TestSeekSet_MultiLabelPatternIsServed pins the closure of the gap this test used
// to record (rmp #2207): a multi-label pattern with a property equality reaches the
// index, for a literal key and for a key set, and returns exactly the rows the
// unindexed plan returns.
//
// The fixture makes the label conjunction matter: every key exists on :A:B nodes,
// on :A-only nodes and on :B-only nodes, so a seek that dropped the second label
// would return the :A-only rows, and one seeking the wrong label the :B-only rows.
// The index covers :A for one property and :B for another, so both the scanned
// label and a re-checked label serve as the seek label.
func TestSeekSet_MultiLabelPatternIsServed(t *testing.T) {
	t.Parallel()
	const pop = 2000
	setup := []string{
		fmt.Sprintf(`UNWIND range(1, %d) AS i CREATE (:A:B {name: 'k-' + toString(i), code: 'c-' + toString(i)})`, pop),
		fmt.Sprintf(`UNWIND range(1, %d) AS i CREATE (:A {name: 'k-' + toString(i), code: 'c-' + toString(i)})`, pop),
		fmt.Sprintf(`UNWIND range(1, %d) AS i CREATE (:B {name: 'k-' + toString(i), code: 'c-' + toString(i)})`, pop),
	}
	newEng := func(indexed bool) *cypher.Engine {
		g := lpgtest.StringFloat64(t)
		eng := cypher.NewEngine(g)
		qs := setup
		if indexed {
			qs = append(append([]string{}, setup...),
				`CREATE INDEX a_name FOR (n:A) ON (n.name)`,
				`CREATE INDEX b_code FOR (n:B) ON (n.code)`)
		}
		for _, q := range qs {
			res, err := eng.RunAny(context.Background(), q, nil)
			if err != nil {
				t.Fatalf("setup %q: %v", q, err)
			}
			for res.Next() {
			}
			_ = res.Close()
		}
		return eng
	}
	indexed, plain := newEng(true), newEng(false)

	for _, tc := range []struct {
		name, query, wantOp string
		want                []string
	}{
		{"single literal key, scanned label indexed", `MATCH (a:A:B {name: 'k-7'}) RETURN a.name AS nm`,
			"NodeByIndexSeek", []string{"k-7"}},
		{"single literal key, re-checked label indexed", `MATCH (a:A:B {code: 'c-7'}) RETURN a.code AS nm`,
			"NodeByIndexSeek", []string{"c-7"}},
		{"labels written in the other order", `MATCH (a:B:A {name: 'k-9'}) RETURN a.name AS nm`,
			"NodeByIndexSeek", []string{"k-9"}},
		{"WHERE form", `MATCH (a:A:B) WHERE a.name = 'k-11' RETURN a.name AS nm`,
			"NodeByIndexSeek", []string{"k-11"}},
		{"key set", `UNWIND ['k-7','k-9','absent'] AS k MATCH (a:A:B {name: k}) RETURN a.name AS nm`,
			"NodeByIndexSeekSet", []string{"k-7", "k-9"}},
		{"absent key", `MATCH (a:A:B {name: 'absent'}) RETURN a.name AS nm`,
			"NodeByIndexSeek", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := indexed.ExplainLogical(tc.query, nil)
			if err != nil {
				t.Fatalf("Explain: %v", err)
			}
			if !strings.Contains(plan, tc.wantOp) {
				t.Fatalf("a multi-label pattern did not reach the index; want %s\n%s", tc.wantOp, plan)
			}
			got := namesOf(t, indexed, tc.query, nil)
			ref := namesOf(t, plain, tc.query, nil)
			if !equalStrings(got, ref) || !equalStrings(got, tc.want) {
				t.Fatalf("indexed %v, unindexed %v, want %v", got, ref, tc.want)
			}
		})
	}
}
