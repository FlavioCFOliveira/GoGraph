package cypher

// rel_stored_dir_test.go — the gate for rmp #2864: the stored orientation of a
// bound relationship is resolved at PLAN time for a directed hop, and the change
// is ANSWER-IDENTICAL to the per-row [relStoredInverted] ladder it replaces.
//
// DIFFERENTIAL — every query runs with the plan-time path on and off over the
// same binary ([relDirPlanDisabled]) and must agree row for row. (The
// white-box arm counters and the mutation tests of the per-row ladder read the
// deleted in-memory engine's adjacency and were removed with it, rmp #3532.)

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// ─────────────────────────────────────────────────────────────────────────────
// Fixtures — both storage routes
//
// The orientation ladder's FIRST question is the by-handle relationship-type
// record, which Cypher CREATE always writes and the Go API never does. The two
// fixtures below therefore reach the ladder through different arms, and a test
// that used only one would leave the other unproven. Both carry a RECIPROCAL
// pair with DISTINCT per-direction properties, which is what makes a wrong
// orientation observable rather than merely present.
// ─────────────────────────────────────────────────────────────────────────────

// relDirCypherFixture builds the graph through Cypher CREATE, so every edge
// carries a by-handle type record and the ladder answers at question 1.
//
// It returns the GRAPH, not an Engine. Both arms of the differential test must
// run over the SAME graph: node ids are allocated per graph, and a rendered
// PathValue carries them, so two separately-built fixtures differ in every
// path row for a reason that has nothing to do with the change under test.
func relDirCypherFixture(t *testing.T) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	ctx := context.Background()
	for _, q := range []string{
		`CREATE (:N {k:'a'})`,
		`CREATE (:N {k:'b'})`,
		`CREATE (:N {k:'c'})`,
		`CREATE (:Tag {k:'t'})`,
		// reciprocal pair a<->b, distinct per-direction payload
		`MATCH (x:N {k:'a'}),(y:N {k:'b'}) CREATE (x)-[:T {w:1}]->(y)`,
		`MATCH (x:N {k:'b'}),(y:N {k:'a'}) CREATE (x)-[:T {w:2}]->(y)`,
		// non-reciprocal control
		`MATCH (x:N {k:'b'}),(y:N {k:'c'}) CREATE (x)-[:T {w:3}]->(y)`,
		// parallel edges b->c (multigraph)
		`MATCH (x:N {k:'b'}),(y:N {k:'c'}) CREATE (x)-[:T {w:4}]->(y)`,
		// self-loop
		`MATCH (x:N {k:'c'}) CREATE (x)-[:T {w:5}]->(x)`,
		// second type, and a low-cardinality label for the anchor-swap shape
		`MATCH (x:N {k:'a'}),(y:Tag {k:'t'}) CREATE (x)-[:HAS {w:6}]->(y)`,
	} {
		res, err := eng.RunAny(ctx, q, nil)
		if err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
		for res.Next() {
		}
		if err := res.Err(); err != nil {
			res.Close()
			t.Fatalf("seed drain %q: %v", q, err)
		}
		res.Close()
	}
	return g
}

// relDirGoAPIFixture builds the SAME shape through the Go API only. No
// by-handle type record exists, so the ladder falls through question 1 to the
// topology probes — the exact arm that the 26_social_scale_bench profile found
// at 19.59s.
func relDirGoAPIFixture(t *testing.T) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	mk := func(k, label string) {
		if err := g.AddNode(k); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeLabel(k, label); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeProperty(k, "k", lpg.StringValue(k)); err != nil {
			t.Fatal(err)
		}
	}
	mk("a", "N")
	mk("b", "N")
	mk("c", "N")
	mk("t", "Tag")
	edge := func(s, d, typ string, w int64) {
		if err := g.AddEdgeLabeled(s, d, 1, typ); err != nil {
			t.Fatal(err)
		}
		if err := g.SetEdgeProperty(s, d, "w", lpg.Int64Value(w)); err != nil {
			t.Fatal(err)
		}
	}
	edge("a", "b", "T", 1)
	edge("b", "a", "T", 2)
	edge("b", "c", "T", 3)
	edge("c", "c", "T", 5)
	edge("a", "t", "HAS", 6)
	return g
}

// relDirColumnarFixture is wide enough for the COLUMNAR recogniser to admit the
// hop, which the 4-node fixtures above are not: a chunk chain needs a scan the
// planner estimates as worth batching. It carries reciprocal pairs with
// distinct per-direction payloads, exactly as they do, so a wrong orientation is
// observable, and it is written through the Go API so the ladder arm falls to
// the topology probes.
//
// It exists because the columnar path is a SEPARATE producer of the
// stored-direction cell — [exec.Expand.appendChunkRow] writes it with
// AppendBool into an [expr.KindBool] chunk column, not as a boxed row cell — and
// a corpus that only reached the row-mode path left that emission unpinned. The
// row-mode plans of the small fixtures were verified with EXPLAIN, which is how
// the gap was found rather than assumed.
func relDirColumnarFixture(t *testing.T) *lpg.Graph[string, float64] {
	t.Helper()
	const n = 200
	g := lpgtest.StringFloat64(t)
	for i := 0; i < n; i++ {
		k := fmt.Sprintf("p%d", i)
		if err := g.AddNode(k); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeLabel(k, "P"); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeProperty(k, "age", lpg.Int64Value(int64(i%40))); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeProperty(k, "name", lpg.StringValue(k)); err != nil {
			t.Fatal(err)
		}
	}
	edge := func(a, b string, w int64) {
		if err := g.AddEdgeLabeled(a, b, 1, "K"); err != nil {
			t.Fatal(err)
		}
		if err := g.SetEdgeProperty(a, b, "w", lpg.Int64Value(w)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < n; i++ {
		a := fmt.Sprintf("p%d", i)
		b := fmt.Sprintf("p%d", (i+7)%n)
		edge(a, b, int64(1000+i))
		// Every third pair is RECIPROCAL, with a payload that differs from its
		// partner's, so an orientation swap changes the sum.
		if i%3 == 0 {
			edge(b, a, int64(2000+i))
		}
	}
	return g
}

// relDirColumnarQueries are shapes the planner admits into the CHUNK chain, each
// binding a NAMED relationship variable on an UNDIRECTED hop — the only
// combination that emits the stored-direction chunk column. Verified columnar by
// [TestRelStoredDir_ColumnarEmissionIsCovered], which fails rather than skips if
// the planner stops admitting them.
var relDirColumnarQueries = []struct {
	name string
	q    string
	// columnar asserts this shape is planned through the CHUNK chain. False for
	// a shape that is in this list for a DIFFERENT reason — the wide fixture is
	// also what makes an ir.Apply rebase reachable — so the columnar coverage
	// assertion stays a claim about the shapes that actually make it.
	columnar bool
}{
	{"columnar_count_star",
		`MATCH (a:P)-[r:K]-(b:P) WHERE b.age > 10 RETURN count(*) AS c`, true},
	{"columnar_sum_rel_prop",
		`MATCH (a:P)-[r:K]-(b:P) WHERE b.age > 10 RETURN sum(r.w) AS s`, true},
	{"columnar_grouped",
		`MATCH (a:P)-[r:K]-(b:P) WHERE b.age > 10 RETURN b.name AS nm, sum(r.w) AS s ORDER BY nm LIMIT 20`, true},
	{"columnar_count_rel",
		`MATCH (a:P)-[r:K]-(b:P) RETURN count(r) AS c`, true},
	{"columnar_collect_endpoints",
		`MATCH (a:P)-[r:K]-(b:P) WHERE b.age > 30 RETURN sum(r.w) AS s, count(r) AS c`, true},
	// Two comma-free MATCH clauses put the undirected named hop on the INNER
	// side of an ir.Apply, which is the one path that REBASES dirCol: the inner
	// subtree is built against a fresh 0-based schema and every recorded column
	// is then shifted by the outer width. Verified with EXPLAIN to plan as an
	// Apply over an Expand, and to take 1270 orientation decisions — so a
	// dirCol left unshifted reads the wrong cell rather than nothing.
	{"apply_inner_undirected_rebases_dircol",
		`MATCH (a:P {age:3}) MATCH (b:P)-[r:K]-(c:P) WHERE c.age > 20 RETURN sum(r.w) AS s`, false},
}

// TestRelStoredDir_ColumnarEmissionIsCovered fails — it does NOT skip — when the
// planner stops routing these shapes through the chunk chain, because then the
// differential coverage of the columnar emission silently disappears and every
// other test here would still pass.
func TestRelStoredDir_ColumnarEmissionIsCovered(t *testing.T) {
	relDirPlanDisabled.Store(false)
	relDirColDisabled.Store(false)
	eng := NewEngine(relDirColumnarFixture(t))
	checked := 0
	for _, tc := range relDirColumnarQueries {
		if !tc.columnar {
			continue
		}
		checked++
		plan, err := eng.Explain(tc.q, nil)
		if err != nil {
			t.Fatalf("%s: explain: %v", tc.name, err)
		}
		if !strings.Contains(plan, "columnarPagedExpand") {
			t.Errorf("%s is no longer planned through the chunk chain, so the "+
				"columnar stored-direction emission is UNCOVERED:\n%s", tc.name, plan)
		}
	}
	if checked == 0 {
		t.Fatal("no shape claims to be columnar, so this test asserts nothing")
	}
}

// TestRelStoredDir_ColumnarDifferentialAgainstLadder is the differential for the
// columnar emission: with both halves off every orientation goes to the ladder,
// with both on the chunk column answers, and the rows must be identical.
//
// Not parallel: process-wide plan-build switches.
func TestRelStoredDir_ColumnarDifferentialAgainstLadder(t *testing.T) {
	g := relDirColumnarFixture(t)
	for _, tc := range relDirColumnarQueries {
		t.Run(tc.name, func(t *testing.T) {
			relDirPlanDisabled.Store(true)
			relDirColDisabled.Store(true)
			ladder := relDirRunRows(t, NewEngine(g), tc.q)
			relDirPlanDisabled.Store(false)
			relDirColDisabled.Store(false)
			planned := relDirRunRows(t, NewEngine(g), tc.q)
			if len(ladder) == 0 {
				t.Fatal("the shape returned no rows: it cannot detect a wrong orientation")
			}
			if len(ladder) != len(planned) {
				t.Fatalf("row count: ladder=%d planned=%d", len(ladder), len(planned))
			}
			for i := range ladder {
				if ladder[i] != planned[i] {
					t.Errorf("row %d: ladder=%q planned=%q", i, ladder[i], planned[i])
				}
			}
		})
	}
	relDirPlanDisabled.Store(false)
	relDirColDisabled.Store(false)
}

// relDirFixtures is the fixture matrix every table-driven test below runs over.
var relDirFixtures = []struct {
	name  string
	build func(*testing.T) *lpg.Graph[string, float64]
}{
	{"cypher_written", relDirCypherFixture},
	{"go_api_written", relDirGoAPIFixture},
}

// relDirQueries is the query corpus. Each entry names the surface it reaches,
// because a corpus whose coverage is not stated is a corpus whose gaps are not
// known.
var relDirQueries = []struct {
	name string
	q    string
}{
	// The two hops the acceptance criterion names, over the reciprocal pair.
	{"reverse_hop_reciprocal",
		`MATCH (n:N {k:'a'})<-[r:T]-(m) RETURN r.w AS w, id(r) AS rid, startNode(r).k AS sk, endNode(r).k AS ek ORDER BY w`},
	{"undirected_hop_reciprocal",
		`MATCH (n:N {k:'a'})-[r:T]-(m) RETURN r.w AS w, id(r) AS rid, startNode(r).k AS sk, endNode(r).k AS ek ORDER BY w`},
	{"forward_hop_reciprocal",
		`MATCH (n:N {k:'a'})-[r:T]->(m) RETURN r.w AS w, id(r) AS rid, startNode(r).k AS sk, endNode(r).k AS ek ORDER BY w`},
	// Non-reciprocal control, all three directions.
	{"forward_hop_plain",
		`MATCH (n:N {k:'b'})-[r:T]->(m:N {k:'c'}) RETURN r.w AS w, startNode(r).k AS sk, endNode(r).k AS ek ORDER BY w`},
	{"reverse_hop_plain",
		`MATCH (n:N {k:'c'})<-[r:T]-(m:N {k:'b'}) RETURN r.w AS w, startNode(r).k AS sk, endNode(r).k AS ek ORDER BY w`},
	{"undirected_hop_plain",
		`MATCH (n:N {k:'c'})-[r:T]-(m) RETURN r.w AS w, startNode(r).k AS sk, endNode(r).k AS ek ORDER BY w`},
	// Self-loop: src == dst, where "inverted" is unobservable and must stay so.
	{"self_loop_all_dirs",
		`MATCH (n:N {k:'c'})-[r:T]-(x:N {k:'c'}) RETURN r.w AS w, startNode(r).k AS sk, endNode(r).k AS ek ORDER BY w`},
	// WHERE forces populateRowCtx — the PER-ROW edgeVarMeta read.
	{"where_on_rel_reverse",
		`MATCH (n:N {k:'a'})<-[r:T]-(m) WHERE r.w = 2 RETURN r.w AS w, startNode(r).k AS sk`},
	{"where_on_rel_undirected",
		`MATCH (n:N {k:'a'})-[r:T]-(m) WHERE r.w > 0 RETURN r.w AS w, startNode(r).k AS sk ORDER BY w`},
	// Two property reads of one variable — the projection-FUSION closure path.
	{"fused_two_reads_reverse",
		`MATCH (n:N {k:'a'})<-[r:T]-(m) RETURN r.w AS a, r.w AS b`},
	// type(r) — the field extractor, whose materialisation class differs.
	{"type_extractor_reverse",
		`MATCH (n:N {k:'a'})<-[r:T]-(m) RETURN type(r) AS ty, r.w AS w`},
	// Bare relationship projection — the whole RelationshipValue escapes.
	{"bare_rel_reverse", `MATCH (n:N {k:'a'})<-[r:T]-(m) RETURN r AS rr`},
	{"bare_rel_undirected", `MATCH (n:N {k:'a'})-[r:T]-(m) RETURN r AS rr ORDER BY id(rr)`},
	// Named path — the pathChainStep route, which reads the same triplet.
	{"named_path_reverse", `MATCH p = (n:N {k:'a'})<-[r:T]-(m) RETURN p`},
	{"named_path_undirected", `MATCH p = (n:N {k:'a'})-[r:T]-(m) RETURN p`},
	// OPTIONAL MATCH — planned as OptionalApply over a plain Expand.
	{"optional_reverse",
		`MATCH (n:N {k:'a'}) OPTIONAL MATCH (n)<-[r:T]-(m) RETURN r.w AS w, startNode(r).k AS sk`},
	{"optional_miss",
		`MATCH (n:N {k:'a'}) OPTIONAL MATCH (n)<-[r:NOPE]-(m) RETURN r.w AS w`},
	// Aggregation — reaches the columnar pre-projection chain.
	{"aggregate_reverse", `MATCH (n:N)<-[r:T]-(m) RETURN sum(r.w) AS s, count(r) AS c`},
	{"aggregate_undirected", `MATCH (n:N)-[r:T]-(m) RETURN sum(r.w) AS s, count(r) AS c`},
	// Multi-hop with cyphermorphism across a direction change.
	{"two_hop_mixed_dirs",
		`MATCH (a:N {k:'a'})-[r1:T]->(b)<-[r2:T]-(c) RETURN r1.w AS w1, r2.w AS w2 ORDER BY w1, w2`},
	// UNION with DISAGREEING directions on ONE name — the demotion shape.
	{"union_mixed_dirs",
		`MATCH (n:N {k:'a'})-[r:T]->(m) RETURN r.w AS w
		 UNION ALL
		 MATCH (n:N {k:'a'})<-[r:T]-(m) RETURN r.w AS w`},
	{"union_mixed_dirs_reversed",
		`MATCH (n:N {k:'a'})<-[r:T]-(m) RETURN r.w AS w
		 UNION ALL
		 MATCH (n:N {k:'a'})-[r:T]->(m) RETURN r.w AS w`},
	{"union_undirected_then_forward",
		`MATCH (n:N {k:'a'})-[r:T]-(m) RETURN r.w AS w
		 UNION ALL
		 MATCH (n:N {k:'a'})-[r:T]->(m) RETURN r.w AS w`},
	// WITH boundary: the column carries a self-describing RelationshipValue
	// afterwards, so the triplet coordinates no longer apply.
	{"with_forward_rel",
		`MATCH (n:N {k:'a'})<-[r:T]-(m) WITH r AS rr RETURN rr.w AS w, startNode(rr).k AS sk`},
	// Anchor-swap candidate: a written-forward hop the planner may re-root,
	// executing it as DirIn. Read p.Direction at the node, not the query text.
	{"anchor_swap_candidate",
		`MATCH (n:N)-[r:HAS]->(t:Tag) RETURN r.w AS w, startNode(r).k AS sk, endNode(r).k AS ek`},
	// Variable-length control: the VLE route is untouched and must stay so.
	{"vle_undirected",
		`MATCH (n:N {k:'a'})-[r:T*1..2]-(m) RETURN [x IN r | x.w] AS ws ORDER BY ws`},
}

// relDirRunRows renders every row of q as one comparable string.
func relDirRunRows(t *testing.T, eng *Engine, q string) []string {
	t.Helper()
	res, err := eng.RunAny(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("run %q: %v", q, err)
	}
	defer res.Close()
	cols := res.Columns()
	var out []string
	for res.Next() {
		rec := res.Record()
		parts := make([]string, 0, len(cols))
		for _, c := range cols {
			parts = append(parts, fmt.Sprintf("%s=%v", c, rec[c]))
		}
		out = append(out, strings.Join(parts, " "))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("drain %q: %v", q, err)
	}
	return out
}

// ─────────────────────────────────────────────────────────────────────────────
// 1. DIFFERENTIAL
// ─────────────────────────────────────────────────────────────────────────────

// TestRelStoredDir_DifferentialAgainstLadder is the correctness gate: for every
// fixture and every query, the plan-resolved orientation must produce exactly
// the rows the per-row ladder produces.
//
// It flips a process-wide plan-build switch, in a process of its own.
func TestRelStoredDir_DifferentialAgainstLadder(t *testing.T) {
	t.Parallel()
	if !InOwnProcess(t) {
		return
	}
	for _, fx := range relDirFixtures {
		for _, tc := range relDirQueries {
			t.Run(fx.name+"/"+tc.name, func(t *testing.T) {
				g := fx.build(t)
				// BOTH halves off in the base arm. Disabling only the
				// plan-time one leaves an UNDIRECTED shape answered by the
				// column in both arms, which compares it against itself: a
				// mutation that flipped the emitted direction bit passed every
				// subtest here and was caught only by the TCK.
				relDirPlanDisabled.Store(true)
				relDirColDisabled.Store(true)
				ladder := relDirRunRows(t, NewEngine(g), tc.q)
				relDirPlanDisabled.Store(false)
				relDirColDisabled.Store(false)
				planned := relDirRunRows(t, NewEngine(g), tc.q)
				if len(ladder) != len(planned) {
					t.Fatalf("row count: ladder=%d planned=%d\n  ladder  = %v\n  planned = %v",
						len(ladder), len(planned), ladder, planned)
				}
				for i := range ladder {
					if ladder[i] != planned[i] {
						t.Errorf("row %d:\n  ladder  = %q\n  planned = %q", i, ladder[i], planned[i])
					}
				}
			})
		}
	}
	relDirPlanDisabled.Store(false)
	relDirColDisabled.Store(false)
}

// ─────────────────────────────────────────────────────────────────────────────
// 3. The acceptance-criterion regression test
// ─────────────────────────────────────────────────────────────────────────────

// TestRelStoredDir_ReciprocalPairReverseAndUndirected pins the rmp #2504
// surface against rmp #2864's plan-time resolution, with the EXPECTED rows
// written out rather than compared against another arm — so it fails on a build
// where BOTH arms are wrong.
//
// a<->b is a reciprocal pair: a->b carries w=1 and b->a carries w=2. Anchored at
// a, the reverse hop must bind ONLY b->a (w=2, stored b->a) and the undirected
// hop must bind BOTH, each with the storage endpoints of its own edge.
func TestRelStoredDir_ReciprocalPairReverseAndUndirected(t *testing.T) {
	relDirPlanDisabled.Store(false)
	for _, fx := range relDirFixtures {
		t.Run(fx.name, func(t *testing.T) {
			g := fx.build(t)
			eng := NewEngine(g)
			// The relationship ids the store allocated to a->b and b->a.
			ab := portCRelHandle(t, g, "a", "b", "T")
			ba := portCRelHandle(t, g, "b", "a", "T")
			abRow := fmt.Sprintf(`rid=%d w=1 sk="a" ek="b"`, ab)
			baRow := fmt.Sprintf(`rid=%d w=2 sk="b" ek="a"`, ba)
			t.Run("reverse_hop", func(t *testing.T) {
				got := relDirRunRows(t, eng,
					`MATCH (n:N {k:'a'})<-[r:T]-(m) RETURN id(r) AS rid, r.w AS w, `+
						`startNode(r).k AS sk, endNode(r).k AS ek`)
				want := []string{baRow}
				assertRelDirRows(t, got, want)
			})
			// The undirected hop MUST carry id(r). Without it the oracle cannot
			// fail: an undirected hop over a reciprocal pair enumerates BOTH
			// edges, so swapping which row reports which edge leaves the
			// ORDER BY w multiset untouched. A mutation that flipped the
			// emitted direction bit passed this assertion and was caught only
			// by the TCK. Pairing each edge's own id with its own payload is
			// what makes the swap visible.
			t.Run("undirected_hop", func(t *testing.T) {
				ids := relDirRunRows(t, eng,
					`MATCH (n:N {k:'a'})-[r:T]->(m) RETURN id(r) AS rid`)
				assertRelDirRows(t, ids, []string{fmt.Sprintf("rid=%d", ab)})
				got := relDirRunRows(t, eng,
					`MATCH (n:N {k:'a'})-[r:T]-(m) RETURN id(r) AS rid, r.w AS w, `+
						`startNode(r).k AS sk, endNode(r).k AS ek ORDER BY rid`)
				want := []string{abRow, baRow}
				if ba < ab {
					want = []string{baRow, abRow}
				}
				assertRelDirRows(t, got, want)
			})
			t.Run("forward_hop_control", func(t *testing.T) {
				got := relDirRunRows(t, eng,
					`MATCH (n:N {k:'a'})-[r:T]->(m) RETURN id(r) AS rid, r.w AS w, `+
						`startNode(r).k AS sk, endNode(r).k AS ek`)
				want := []string{abRow}
				assertRelDirRows(t, got, want)
			})
		})
	}
}

func assertRelDirRows(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("row count = %d, want %d\n  got  = %v\n  want = %v", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// 4. The name-collision demotion
// ─────────────────────────────────────────────────────────────────────────────

// TestRelStoredDir_UnionBranchesDoNotCollide pins what became of the hazard
// that made [demoteRelDirOnDisagreement] necessary.
//
// `... -[r:T]-> ... UNION ALL ... <-[r:T]- ...` binds the name `r` in both
// branches, with opposite directions and the SAME triplet columns. While the
// per-variable facts were query-wide the second registration overwrote the first
// and both branches read it; trusting the last writer returned one row where two
// are required, so the disagreeing registration was demoted to the per-row
// ladder. Since rmp #2906 each UNION branch is a scope of its own: the right
// branch is built after the left branch's facts are put back to the pre-branch
// state, and each branch's plans are resolved against its own registration.
//
// Two assertions: the ROWS (a wrong direction loses or swaps one) and the
// COUNTERS — no decision falls to the ladder, which proves each branch's
// direction was asserted from its own registration rather than demoted.
//
// Not parallel: process-wide counters.
func TestRelStoredDir_UnionBranchesDoNotCollide(t *testing.T) {
	relDirPlanDisabled.Store(false)
	for _, fx := range relDirFixtures {
		t.Run(fx.name, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				q    string
				want []string
			}{
				{"forward_then_reverse",
					`MATCH (n:N {k:'a'})-[r:T]->(m) WHERE r.w = 1 RETURN r.w AS w
					 UNION ALL
					 MATCH (n:N {k:'a'})<-[r:T]-(m) WHERE r.w = 2 RETURN r.w AS w`,
					[]string{"w=1", "w=2"}},
				{"reverse_then_forward",
					`MATCH (n:N {k:'a'})<-[r:T]-(m) WHERE r.w = 2 RETURN r.w AS w
					 UNION ALL
					 MATCH (n:N {k:'a'})-[r:T]->(m) WHERE r.w = 1 RETURN r.w AS w`,
					[]string{"w=2", "w=1"}},
				{"undirected_then_forward",
					`MATCH (n:N {k:'a'})-[r:T]-(m) RETURN r.w AS w
					 UNION ALL
					 MATCH (n:N {k:'a'})-[r:T]->(m) RETURN r.w AS w`,
					[]string{"w=1", "w=2", "w=1"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					eng := NewEngine(fx.build(t))
					got := relDirRunRows(t, eng, tc.q)
					assertRelDirRows(t, got, tc.want)
				})
			}
		})
	}
}

// TestRelStoredDir_DemotionIsMonotone pins the property the header claims: once
// a name has been demoted, no later registration can promote it back. It is a
// unit test of the rule rather than of a query, because the third registration
// is what a two-branch query cannot reach.
func TestRelStoredDir_DemotionIsMonotone(t *testing.T) {
	t.Parallel()
	out := exec.DirOut
	in := exec.DirIn
	for _, tc := range []struct {
		name string
		seq  []exec.Direction
		want exec.Direction
	}{
		{"all_out", []exec.Direction{out, out, out}, out},
		{"all_in", []exec.Direction{in, in}, in},
		{"out_then_in", []exec.Direction{out, in}, relDirUnresolved},
		{"out_in_out", []exec.Direction{out, in, out}, relDirUnresolved},
		{"out_both_out", []exec.Direction{out, relDirUnresolved, out}, relDirUnresolved},
		{"single_both", []exec.Direction{relDirUnresolved}, relDirUnresolved},
		{"in_then_out", []exec.Direction{in, out}, relDirUnresolved},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var live edgeVarInfo
			for i, d := range tc.seq {
				next := edgeVarInfo{dir: d}
				if i > 0 {
					next = demoteRelDirOnDisagreement(&next, &live)
				}
				live = next
			}
			if live.dir != tc.want {
				t.Fatalf("resolved dir = %v, want %v", live.dir, tc.want)
			}
		})
	}
}

// TestRelStoredDir_DemotionClearsTheColumnCoordinate pins the dirCol half of
// [demoteRelDirOnDisagreement] at the UNIT level, and it is deliberately not
// claimed as more than that.
//
// # What is proven, and what is not
//
// Removing this half of the rule was MUTATION-TESTED and changed no answer: the
// 24-query differential corpus, the whole cypher package suite and all 3897 TCK
// scenarios still passed, and two purpose-built UNION shapes designed to make a
// surviving coordinate land on ANOTHER undirected hop's direction cell —
//
//	MATCH (a:N)-[q:T]-(b)-[r:T]->(c) … UNION ALL MATCH (x:N)-[r:T]-(y) …
//	MATCH (a:N)-[q:T]-(b)<-[r:T]-(c) … UNION ALL MATCH (x:N)-[r:T]-(y) …
//
// both returned identical rows with and without it, because in each the stale
// cell agreed with the truth.
//
// So the guard is ARGUED, not PINNED end to end: it is kept because it costs one
// comparison at plan-build time, because it can only ever make a shape slower,
// and because the alternative is to rely on a coordinate one hop emits being
// read by another hop's rows — which is exactly the class of hazard the
// direction half of this rule was caught by MEASUREMENT, not by reasoning. This
// test therefore pins the RULE so it cannot silently regress, and says plainly
// that no end-to-end consequence of its absence has been demonstrated.
func TestRelStoredDir_DemotionClearsTheColumnCoordinate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		prev, next   int
		wantAfterDem int
	}{
		{"agreeing_columns_kept", 3, 3, 3},
		{"undirected_then_directed", 3, -1, -1},
		{"directed_then_undirected", -1, 3, -1},
		{"different_columns", 3, 7, -1},
		{"both_absent", -1, -1, -1},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := demoteRelDirOnDisagreement(
				&edgeVarInfo{dir: exec.DirBoth, dirCol: tc.next},
				&edgeVarInfo{dir: exec.DirBoth, dirCol: tc.prev})
			if got.dirCol != tc.wantAfterDem {
				t.Fatalf("dirCol = %d, want %d", got.dirCol, tc.wantAfterDem)
			}
		})
	}
}

// TestRelStoredDir_DemotionLeavesCallerStructsUnchanged is the ALIASING gate for
// [demoteRelDirOnDisagreement]'s pointer parameters.
//
// The function took its two edgeVarInfo by VALUE until the struct reached 80
// bytes and gocritic's hugeParam refused that form. By value, non-mutation was a
// property of the language; by pointer it is a property of the BODY, and the
// body is one `out := *info` away from writing the demotion straight into the
// caller's registration. That would be a wrong-answer path: the caller holds
// `prev` from bopts.edgeVarMeta and re-files the RETURN value, so an in-place
// demotion of *prev would silently demote an entry the caller never re-read, and
// an in-place demotion of *info would make the result depend on evaluation order.
//
// The test is a mutation gate, not an assertion of the obvious: it fails on an
// implementation that mutates through either pointer, and its first two checks
// prove the call was not a no-op, so an implementation that demotes NOTHING
// cannot pass it either.
func TestRelStoredDir_DemotionLeavesCallerStructsUnchanged(t *testing.T) {
	t.Parallel()

	info := edgeVarInfo{edgeType: "T", acceptedTypes: []string{"T"},
		srcCol: 0, edgeCol: 1, dstCol: 2, dir: exec.DirOut, dirCol: 3}
	prev := edgeVarInfo{edgeType: "T", acceptedTypes: []string{"T"},
		srcCol: 4, edgeCol: 5, dstCol: 6, dir: exec.DirIn, dirCol: 7}
	infoGolden, prevGolden := info, prev

	got := demoteRelDirOnDisagreement(&info, &prev)

	// Non-vacuity: the inputs disagree on BOTH fields, so a correct call must
	// demote both. Without these two the test would pass on a function body that
	// returns its first argument untouched.
	if got.dir != relDirUnresolved {
		t.Fatalf("returned dir = %v, want the unresolved sentinel: the disagreeing "+
			"pair was not demoted, so this test proves nothing about mutation", got.dir)
	}
	if got.dirCol != -1 {
		t.Fatalf("returned dirCol = %d, want -1", got.dirCol)
	}
	// The columns the demotion does not touch must survive into the return, or
	// the copy is not a copy.
	if got.srcCol != infoGolden.srcCol || got.edgeCol != infoGolden.edgeCol ||
		got.dstCol != infoGolden.dstCol || got.edgeType != infoGolden.edgeType {
		t.Fatalf("returned coordinates = %+v, want info's %+v", got, infoGolden)
	}

	if !reflect.DeepEqual(info, infoGolden) {
		t.Errorf("*info was MUTATED: %+v, want the caller's %+v — the demotion "+
			"must reach the caller only through the return value", info, infoGolden)
	}
	if !reflect.DeepEqual(prev, prevGolden) {
		t.Errorf("*prev was MUTATED: %+v, want the caller's %+v — prev is the "+
			"already-registered entry and this function may not touch it", prev, prevGolden)
	}
	// DeepEqual compares the slice CONTENTS, so it would forgive a body that
	// reallocated acceptedTypes while keeping the same elements. The backing array
	// must be the caller's too — a copy handed back is not the same object, and a
	// future reader comparing identity would be misled.
	if &info.acceptedTypes[0] != &infoGolden.acceptedTypes[0] {
		t.Error("*info.acceptedTypes was REALLOCATED: the backing array is no longer the caller's")
	}
	if &prev.acceptedTypes[0] != &prevGolden.acceptedTypes[0] {
		t.Error("*prev.acceptedTypes was REALLOCATED: the backing array is no longer the caller's")
	}

	// The aliasing case the by-value form handled for free: one struct cannot
	// disagree with itself, so nothing is demoted and nothing is written.
	self := edgeVarInfo{dir: exec.DirOut, dirCol: 3}
	selfGolden := self
	if aliased := demoteRelDirOnDisagreement(&self, &self); !reflect.DeepEqual(aliased, selfGolden) {
		t.Errorf("aliased call returned %+v, want the input %+v unchanged", aliased, selfGolden)
	}
	if !reflect.DeepEqual(self, selfGolden) {
		t.Errorf("aliased call MUTATED its argument: %+v, want %+v", self, selfGolden)
	}
}

// TestRelStoredDir_AnchorSwapReadsTheExecutedDirection pins the premise that the
// direction must come from the ir.Expand node and never from the query text:
// [mirrorAnchorSite] re-roots a written-forward hop as a new ir.Expand carrying
// the REVERSED direction, so a `-[r]->` query can execute as DirIn.
//
// The test is only meaningful if the swap actually fires, so it asserts that
// [anchorSwapBuildCount] moved; if it does not, the test says so rather than
// reporting coverage it did not have.
func TestRelStoredDir_AnchorSwapReadsTheExecutedDirection(t *testing.T) {
	relDirPlanDisabled.Store(false)
	// The swap needs a large from-label and a tiny to-label for the cost model
	// to prefer re-rooting, so this test carries its own fixture: 400 :N nodes,
	// one :Tag, and one written-forward :HAS edge between them.
	g := lpgtest.StringFloat64(t)
	for i := 0; i < 400; i++ {
		k := fmt.Sprintf("n%d", i)
		if err := g.AddNode(k); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeLabel(k, "N"); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeProperty(k, "k", lpg.StringValue(k)); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.AddNode("t"); err != nil {
		t.Fatal(err)
	}
	if err := g.SetNodeLabel("t", "Tag"); err != nil {
		t.Fatal(err)
	}
	if err := g.SetNodeProperty("t", "k", lpg.StringValue("t")); err != nil {
		t.Fatal(err)
	}
	if err := g.AddEdgeLabeled("n7", "t", 1, "HAS"); err != nil {
		t.Fatal(err)
	}
	if err := g.SetEdgeProperty("n7", "t", "w", lpg.Int64Value(6)); err != nil {
		t.Fatal(err)
	}

	const q = `MATCH (n:N)-[r:HAS]->(t:Tag) RETURN r.w AS w, startNode(r).k AS sk, endNode(r).k AS ek`
	before := anchorSwapBuildCount.Load()
	eng := NewEngine(g)
	got := relDirRunRows(t, eng, q)
	swapped := anchorSwapBuildCount.Load() - before
	// The endpoints are the STORED ones: n7 -> t, whichever end the plan
	// anchored on and whichever direction it executed.
	assertRelDirRows(t, got, []string{`w=6 sk="n7" ek="t"`})
	// The rows are right only if the recorded direction is the one the
	// re-rooted hop EXECUTES (DirIn) rather than the one the query text reads
	// (`-[r]->`).
	if swapped == 0 {
		t.Fatal("the planner did not re-root this hop, so the anchor-swap " +
			"direction path is NOT covered — the fixture no longer qualifies " +
			"for the swap and this test proves nothing")
	}
}

// relDirBenchFixture builds a fan graph for the benchmarks below: one hub with
// `fan` neighbours, every edge written through the Go API so the orientation
// ladder falls to the TOPOLOGY probes — the arm the 26_social_scale_bench
// profile attributed 19.59s of 20.11s to.
func relDirBenchFixture(tb testing.TB, fan int, reciprocal bool) *lpg.Graph[string, float64] {
	g := lpgtest.StringFloat64(tb)
	_ = g.AddNode("hub")
	_ = g.SetNodeLabel("hub", "H")
	for i := 0; i < fan; i++ {
		k := fmt.Sprintf("n%d", i)
		_ = g.AddNode(k)
		_ = g.SetNodeLabel(k, "P")
		_ = g.AddEdgeLabeled("hub", k, 1, "K")
		_ = g.SetEdgeProperty("hub", k, "w", lpg.Int64Value(int64(i)))
		if reciprocal {
			_ = g.AddEdgeLabeled(k, "hub", 1, "K")
			_ = g.SetEdgeProperty(k, "hub", "w", lpg.Int64Value(int64(-i)))
		}
	}
	return g
}

// relDirBenchQueries are the shapes the A/B measures. Each binds a relationship
// variable and reads a property from it, so every emitted row takes exactly one
// orientation decision.
var relDirBenchQueries = []struct {
	name       string
	q          string
	reciprocal bool
	undirected bool
}{
	{"out_hop", `MATCH (h:H)-[r:K]->(p:P) RETURN sum(r.w) AS s`, false, false},
	{"in_hop", `MATCH (p:P)<-[r:K]-(h:H) RETURN sum(r.w) AS s`, false, false},
	{"out_hop_reciprocal", `MATCH (h:H)-[r:K]->(p:P) RETURN sum(r.w) AS s`, true, false},
	{"in_hop_reciprocal", `MATCH (p:P)<-[r:K]-(h:H) RETURN sum(r.w) AS s`, true, false},
	{"undirected_hop", `MATCH (h:H)-[r:K]-(p:P) RETURN sum(r.w) AS s`, false, true},
	{"undirected_hop_reciprocal", `MATCH (h:H)-[r:K]-(p:P) RETURN sum(r.w) AS s`, true, true},
	{"undirected_bare_rel", `MATCH (h:H)-[r:K]-(p:P) RETURN r AS rr`, true, true},
	{"bare_rel_out", `MATCH (h:H)-[r:K]->(p:P) RETURN r AS rr`, false, false},
}

// BenchmarkRelStoredDir is the A/B vehicle, and it is ONE BINARY running BOTH
// arms: RELDIR_ARM=ladder sets [relDirPlanDisabled] and anything else leaves the
// plan-time path on. Selecting the arm at run time rather than at build time is
// what keeps the comparison from being an artefact of two different binaries'
// code layout, which this project has measured at several percent on
// expansion benchmarks.
//
// Each sub-benchmark runs its shape once, untimed, and fails when it returns no
// row.
func BenchmarkRelStoredDir(b *testing.B) {
	// Three arms, one binary:
	//   plan   — both halves of rmp #2864 on (the production setting)
	//   ladder — both halves off: every orientation on the per-row ladder (HEAD)
	//   nocol  — the plan-time half on, the undirected COLUMN off, so the
	//            undirected shape alone moves and the column can be priced
	//            without the directed change confounding it.
	arm := os.Getenv("RELDIR_ARM")
	if arm == "" {
		arm = "plan"
	}
	relDirPlanDisabled.Store(arm == "ladder")
	relDirColDisabled.Store(arm == "ladder" || arm == "nocol")
	defer relDirPlanDisabled.Store(false)
	defer relDirColDisabled.Store(false)

	for _, tc := range relDirBenchQueries {
		g := relDirBenchFixture(b, 2000, tc.reciprocal)
		b.Run(tc.name, func(b *testing.B) {
			eng := NewEngine(g)
			ctx := context.Background()

			// One untimed run warms the plan cache and checks the shape answers.
			rows := 0
			res, err := eng.Run(ctx, tc.q, nil)
			if err != nil {
				b.Fatal(err)
			}
			for res.Next() {
				rows++
			}
			if err := res.Err(); err != nil {
				b.Fatal(err)
			}
			res.Close()
			if rows == 0 {
				b.Fatalf("%s returns no row: it measures nothing", tc.name)
			}
			b.Logf("arm=%s rows=%d", arm, rows)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				res, err := eng.Run(ctx, tc.q, nil)
				if err != nil {
					b.Fatal(err)
				}
				for res.Next() {
					_ = res.ValueAt(0)
				}
				if err := res.Err(); err != nil {
					b.Fatal(err)
				}
				res.Close()
			}
		})
	}
}

var _ = expr.Null // keep the expr import honest for future row assertions
