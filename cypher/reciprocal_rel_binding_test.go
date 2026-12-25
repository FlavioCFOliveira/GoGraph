package cypher_test

// reciprocal_rel_binding_test.go — rmp #2504 regression: a RECIPROCAL pair
// (edges in BOTH directions between the same node pair) made every attribute
// read on a reverse or undirected hop resolve to the OTHER edge of the pair.
//
// id(r) was right throughout — it is the stable per-edge handle since
// ef633fe3 — while r.tag, startNode(r) and endNode(r) reported the reciprocal
// edge's data. Non-reciprocal edges were correct in every direction, which is
// why the whole TCK suite and every existing fixture missed it.

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// reciprocalSeed builds the #2504 fixture: three Persons A, B, C and three
// KNOWS edges created in this order —
//
//	A->B {tag:'AB'}
//	B->A {tag:'BA'}
//	B->C {tag:'BC'}
//
// A->B / B->A form the reciprocal pair that triggers the defect; B->C is the
// non-reciprocal control that was correct before the fix and must stay correct.
// The engine assigns the relationship ids, which are not deterministic (rmp
// FINDING 5763), so the expectations name each relationship by its tag and
// [expectRelRows] renders the id the graph actually assigned.
var reciprocalSeed = []string{
	`CREATE (:Person {name:'A'})`,
	`CREATE (:Person {name:'B'})`,
	`CREATE (:Person {name:'C'})`,
	`MATCH (a:Person {name:'A'}), (b:Person {name:'B'}) CREATE (a)-[:KNOWS {tag:'AB'}]->(b)`,
	`MATCH (a:Person {name:'B'}), (b:Person {name:'A'}) CREATE (a)-[:KNOWS {tag:'BA'}]->(b)`,
	`MATCH (a:Person {name:'B'}), (b:Person {name:'C'}) CREATE (a)-[:KNOWS {tag:'BC'}]->(b)`,
}

// runSeed executes every statement in seed against eng, failing the test on the
// first error.
func runSeed(t *testing.T, eng *cypher.Engine, seed []string) {
	t.Helper()
	ctx := context.Background()
	for _, q := range seed {
		res, err := eng.RunAny(ctx, q, nil)
		if err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
		for res.Next() { // drain the writer so the statement commits
		}
		if err := res.Err(); err != nil {
			res.Close()
			t.Fatalf("seed drain %q: %v", q, err)
		}
		res.Close()
	}
}

// collectRowStrings runs query and renders every row as the space-joined
// rendering of cols, in the order given, so a row can be compared as one string.
func collectRowStrings(t *testing.T, eng *cypher.Engine, query string, cols ...string) []string {
	t.Helper()
	res, err := eng.RunAny(context.Background(), query, nil)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer res.Close()
	var out []string
	for res.Next() {
		rec := res.Record()
		parts := make([]string, 0, len(cols))
		for _, c := range cols {
			if sv, ok := rec[c].(expr.StringValue); ok {
				parts = append(parts, string(sv))
				continue
			}
			parts = append(parts, fmt.Sprintf("%v", rec[c]))
		}
		out = append(out, strings.Join(parts, " "))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("iteration %q: %v", query, err)
	}
	return out
}

// assertRows compares got against want element-by-element, in order.
func assertRows(t *testing.T, label string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: row count = %d, want %d\n  got  = %v\n  want = %v", label, len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s: row %d = %q, want %q", label, i, got[i], want[i])
		}
	}
}

// relIDToken matches the {TAG} placeholder an expected row uses for the id of
// the relationship tagged TAG.
var relIDToken = regexp.MustCompile(`\{([A-Z]{2})\}`)

// reciprocalRelIDs reads back the id the graph assigned to every KNOWS
// relationship, keyed by its tag. The read is a forward hop, the orientation
// the #2504 defect never corrupted, and each tag must name exactly one
// relationship.
func reciprocalRelIDs(t *testing.T, eng *cypher.Engine) map[string]int64 {
	t.Helper()
	rows := collectRowStrings(t, eng, `MATCH ()-[r:KNOWS]->() RETURN r.tag AS tag, id(r) AS rid`, "tag", "rid")
	ids := make(map[string]int64, len(rows))
	for _, row := range rows {
		tag, rid, ok := strings.Cut(row, " ")
		if !ok {
			t.Fatalf("id read-back row %q is not \"tag id\"", row)
		}
		id, err := strconv.ParseInt(rid, 10, 64)
		if err != nil {
			t.Fatalf("id read-back row %q: %v", row, err)
		}
		if _, dup := ids[tag]; dup {
			t.Fatalf("id read-back: tag %q names more than one relationship", tag)
		}
		ids[tag] = id
	}
	return ids
}

// expectRelRows renders the expected rows, replacing every {TAG} placeholder
// with the id of the relationship tagged TAG. With byID set, the rows are
// returned in the order of their first placeholder's id, the order an
// `ORDER BY id(r)` query yields; otherwise they keep the given order.
func expectRelRows(t *testing.T, ids map[string]int64, byID bool, rows ...string) []string {
	t.Helper()
	type keyed struct {
		id  int64
		row string
	}
	out := make([]keyed, 0, len(rows))
	for _, row := range rows {
		first := int64(-1)
		rendered := relIDToken.ReplaceAllStringFunc(row, func(tok string) string {
			tag := tok[1 : len(tok)-1]
			id, ok := ids[tag]
			if !ok {
				t.Fatalf("expected row %q names tag %q, which no relationship carries", row, tag)
			}
			if first < 0 {
				first = id
			}
			return strconv.FormatInt(id, 10)
		})
		out = append(out, keyed{first, rendered})
	}
	if byID {
		slices.SortStableFunc(out, func(a, b keyed) int { return cmp.Compare(a.id, b.id) })
	}
	want := make([]string, len(out))
	for i, k := range out {
		want[i] = k.row
	}
	return want
}

// newReciprocalEngine builds the in-memory multigraph fixture.
func newReciprocalEngine(t *testing.T) *cypher.Engine {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	runSeed(t, eng, reciprocalSeed)
	return eng
}

const reciprocalProjection = `RETURN a.name AS an, b.name AS bn, id(r) AS rid, r.tag AS tag, ` +
	`startNode(r).name AS sn, endNode(r).name AS en ORDER BY id(r)`

// TestReciprocalRelBinding_Forward is the CONTROL: the forward pattern was
// already correct at HEAD and must stay byte-identical after the fix.
func TestReciprocalRelBinding_Forward(t *testing.T) {
	t.Parallel()
	eng := newReciprocalEngine(t)
	got := collectRowStrings(t, eng,
		`MATCH (a:Person)-[r:KNOWS]->(b:Person) `+reciprocalProjection,
		"an", "bn", "rid", "tag", "sn", "en")
	assertRows(t, "forward", got, expectRelRows(t, reciprocalRelIDs(t, eng), true,
		"A B {AB} AB A B",
		"B A {BA} BA B A",
		"B C {BC} BC B C",
	))
}

// TestReciprocalRelBinding_Reverse is the RED case. The binding a=A,b=B selects
// edge A->B (tag AB); before the fix every attribute read reported B->A's data (tag BA, startNode B, endNode A) while id(r) stayed correct.
func TestReciprocalRelBinding_Reverse(t *testing.T) {
	t.Parallel()
	eng := newReciprocalEngine(t)
	got := collectRowStrings(t, eng,
		`MATCH (b:Person)<-[r:KNOWS]-(a:Person) `+reciprocalProjection,
		"an", "bn", "rid", "tag", "sn", "en")
	assertRows(t, "reverse", got, expectRelRows(t, reciprocalRelIDs(t, eng), true,
		"A B {AB} AB A B",
		"B A {BA} BA B A",
		"B C {BC} BC B C",
	))
}

// TestReciprocalRelBinding_Undirected is the second RED case: two rows with
// DISTINCT ids reported the SAME properties, so edge B->A (tag BA) came back
// tagged AB.
func TestReciprocalRelBinding_Undirected(t *testing.T) {
	t.Parallel()
	eng := newReciprocalEngine(t)
	got := collectRowStrings(t, eng,
		`MATCH (a:Person {name:'A'})-[r:KNOWS]-(b:Person) `+reciprocalProjection,
		"an", "bn", "rid", "tag", "sn", "en")
	assertRows(t, "undirected", got, expectRelRows(t, reciprocalRelIDs(t, eng), true,
		"A B {AB} AB A B",
		"A B {BA} BA B A",
	))
}

// TestReciprocalRelBinding_DurableStore repeats the three directions over the
// WAL-backed engine. #2500-#2503 showed the durable adapter can diverge from
// the in-memory one on exactly this class of by-handle routing, so the durable
// write path is pinned separately rather than assumed equivalent.
func TestReciprocalRelBinding_DurableStore(t *testing.T) {
	t.Parallel()
	_, eng := portIOpenTemp(t, nil)
	for _, q := range reciprocalSeed {
		res, rerr := eng.RunInTx(context.Background(), q, nil)
		if rerr != nil {
			t.Fatalf("seed %q: %v", q, rerr)
		}
		for res.Next() { // drain before commit
		}
		if cerr := res.Close(); cerr != nil {
			t.Fatalf("seed commit %q: %v", q, cerr)
		}
	}
	ids := reciprocalRelIDs(t, eng)
	for _, tc := range []struct {
		name, pattern string
		want          []string
	}{
		{"forward", `MATCH (a:Person)-[r:KNOWS]->(b:Person) `, []string{"A B {AB} AB A B", "B A {BA} BA B A", "B C {BC} BC B C"}},
		{"reverse", `MATCH (b:Person)<-[r:KNOWS]-(a:Person) `, []string{"A B {AB} AB A B", "B A {BA} BA B A", "B C {BC} BC B C"}},
		{"undirected", `MATCH (a:Person {name:'A'})-[r:KNOWS]-(b:Person) `, []string{"A B {AB} AB A B", "A B {BA} BA B A"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := collectRowStrings(t, eng, tc.pattern+reciprocalProjection,
				"an", "bn", "rid", "tag", "sn", "en")
			assertRows(t, tc.name, got, expectRelRows(t, ids, true, tc.want...))
		})
	}
}

// relProjection reads the four attributes the defect corrupted off whichever
// relationship variable the query bound, ordered by the one attribute that was
// never wrong (the id).
const relProjection = `RETURN id(r) AS rid, r.tag AS tag, startNode(r).name AS sn, ` +
	`endNode(r).name AS en ORDER BY id(r)`

// TestReciprocalRelBinding_RelatedPaths covers the other operators that bind a
// relationship against storage direction, each over the same reciprocal pair:
// the expand-into hop, the variable-length legs, the named-path materialiser,
// and both shortest-path forms. Every one of them routes its attribute reads
// through the hydrator this fix corrected, so each is pinned rather than
// assumed to follow.
func TestReciprocalRelBinding_RelatedPaths(t *testing.T) {
	t.Parallel()
	eng := newReciprocalEngine(t)
	ids := reciprocalRelIDs(t, eng)
	const ab, ba, bc = "{AB} AB A B", "{BA} BA B A", "{BC} BC B C"
	for _, tc := range []struct {
		name, q string
		want    []string
	}{
		{
			"expand-into-reverse",
			`MATCH (a:Person {name:'A'}), (b:Person {name:'B'}) MATCH (b)<-[r:KNOWS]-(a) ` + relProjection,
			[]string{ab},
		},
		{
			"expand-into-undirected",
			`MATCH (a:Person {name:'A'}), (b:Person {name:'B'}) MATCH (a)-[r:KNOWS]-(b) ` + relProjection,
			[]string{ab, ba},
		},
		{
			"varlen-reverse",
			`MATCH (b:Person)<-[rs:KNOWS*1..1]-(a:Person) UNWIND rs AS r ` + relProjection,
			[]string{ab, ba, bc},
		},
		{
			"varlen-undirected",
			`MATCH (a:Person {name:'A'})-[rs:KNOWS*1..1]-(b:Person) UNWIND rs AS r ` + relProjection,
			[]string{ab, ba},
		},
		{
			"named-path-reverse",
			`MATCH p=(b:Person)<-[q:KNOWS]-(a:Person) UNWIND relationships(p) AS r ` + relProjection,
			[]string{ab, ba, bc},
		},
		{
			"shortest-path-undirected",
			`MATCH (a:Person {name:'A'}), (b:Person {name:'B'}) ` +
				`MATCH p=shortestPath((a)-[:KNOWS*1..3]-(b)) UNWIND relationships(p) AS r ` + relProjection,
			[]string{ab},
		},
		{
			"all-shortest-paths-undirected",
			`MATCH (a:Person {name:'A'}), (b:Person {name:'B'}) ` +
				`MATCH p=allShortestPaths((a)-[:KNOWS*1..3]-(b)) UNWIND relationships(p) AS r ` + relProjection,
			[]string{ab, ba},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := collectRowStrings(t, eng, tc.q, "rid", "tag", "sn", "en")
			assertRows(t, tc.name, got, expectRelRows(t, ids, true, tc.want...))
		})
	}
}

// TestReciprocalRelBinding_GoAPIEdges pins the orientation ladder's third rung.
// A graph built through the Go API stamps a handle on the slot but records the
// type in the per-pair store only, so no by-handle type record exists on either
// orientation and the handle cannot be matched against one. The adjacency's own
// handle column is then the only thing that can tell the two edges of a
// reciprocal pair apart, and it does.
func TestReciprocalRelBinding_GoAPIEdges(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	for _, k := range []string{"A", "B"} {
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode(%q): %v", k, err)
		}
		if err := g.SetNodeLabel(k, "Person"); err != nil {
			t.Fatalf("SetNodeLabel(%q): %v", k, err)
		}
		if err := g.SetNodeProperty(k, "name", lpg.StringValue(k)); err != nil {
			t.Fatalf("SetNodeProperty(%q): %v", k, err)
		}
	}
	if err := g.AddEdgeLabeled("A", "B", 1, "KNOWS"); err != nil {
		t.Fatalf("AddEdgeLabeled(A,B): %v", err)
	}
	if err := g.AddEdgeLabeled("B", "A", 1, "KNOWS"); err != nil {
		t.Fatalf("AddEdgeLabeled(B,A): %v", err)
	}
	if err := g.SetEdgeProperty("A", "B", "tag", lpg.StringValue("AB")); err != nil {
		t.Fatalf("SetEdgeProperty(A,B): %v", err)
	}
	if err := g.SetEdgeProperty("B", "A", "tag", lpg.StringValue("BA")); err != nil {
		t.Fatalf("SetEdgeProperty(B,A): %v", err)
	}
	eng := cypher.NewEngine(g)
	got := collectRowStrings(t, eng,
		`MATCH (b:Person)<-[r:KNOWS]-(a:Person) `+
			`RETURN a.name AS an, b.name AS bn, id(r) AS rid, r.tag AS tag, `+
			`startNode(r).name AS ssn, endNode(r).name AS sen ORDER BY id(r)`,
		"an", "bn", "rid", "tag", "ssn", "sen")
	assertRows(t, "go-api reverse", got, expectRelRows(t, reciprocalRelIDs(t, eng), true,
		"A B {AB} AB A B", "B A {BA} BA B A"))
}

// TestReciprocalRelBinding_WithBarrier pins a SECOND materialiser. Projecting
// the relationship through a `WITH` barrier binds it as a whole entity, which
// is hydrated by the projection's own boxed-relationship path rather than by
// the row hydrator the patterns above exercise — and that path carried its own,
// older orientation probe ("the forward pair has no labels and no properties,
// so the edge must be stored the other way"), which a reciprocal pair passes
// trivially because the traversal pair really does hold an edge of its own.
//
// The barrier matters beyond the projection shape: after it only `r` is in
// scope where startNode(r) and endNode(r) are evaluated, so the endpoints come
// from the RELATIONSHIP and an implementation that echoed the pattern's own
// variables could not satisfy them.
func TestReciprocalRelBinding_WithBarrier(t *testing.T) {
	t.Parallel()
	eng := newReciprocalEngine(t)
	ids := reciprocalRelIDs(t, eng)
	const barrier = ` WITH a.name AS an, b.name AS bn, r AS r ` +
		`RETURN id(r) AS rid, r.tag AS tag, startNode(r).name AS sn, endNode(r).name AS en ORDER BY id(r)`
	for _, tc := range []struct {
		name, q string
		want    []string
	}{
		{"forward", `MATCH (a:Person)-[r:KNOWS]->(b:Person)` + barrier, []string{"{AB} AB A B", "{BA} BA B A", "{BC} BC B C"}},
		{"reverse", `MATCH (b:Person)<-[r:KNOWS]-(a:Person)` + barrier, []string{"{AB} AB A B", "{BA} BA B A", "{BC} BC B C"}},
		{"undirected", `MATCH (a:Person {name:'A'})-[r:KNOWS]-(b:Person)` + barrier, []string{"{AB} AB A B", "{BA} BA B A"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := collectRowStrings(t, eng, tc.q, "rid", "tag", "sn", "en")
			assertRows(t, tc.name, got, expectRelRows(t, ids, true, tc.want...))
		})
	}
}
