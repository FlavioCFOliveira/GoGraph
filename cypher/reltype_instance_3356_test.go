package cypher

// reltype_instance_3356_test.go — regression gates for rmp #3356: every surface
// that reports a relationship's type reports THAT relationship's own type, not a
// type picked from the union over the parallel relationships of its pair.
//
// The defect reached relationships created through the Go API
// ([lpg.Graph.AddEdgeLabeled] and its relatives), which carry their type in
// their adjacency slot's label column and have no by-handle type record. The
// readers fell back to the pair's derived union and picked from it, so two
// parallel relationships of different types reported the same type, and a
// Cypher-created sibling added later changed the type an existing
// relationship reported.
//
// Layer: short.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// parallelTypedGraph3356 returns a graph built through the Go API: two
// parallel relationships a->b typed C (w=1) and A (w=2), and the reciprocal
// b->a typed B (w=3). Property w identifies each instance. The C relationship
// is created first, so a union pick by smallest name (A) differs from its own
// type.
func parallelTypedGraph3356(t *testing.T) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	for _, k := range []string{"a", "b"} {
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
		if err := g.SetNodeLabel(k, "V"); err != nil {
			t.Fatalf("SetNodeLabel: %v", err)
		}
		if err := g.SetNodeProperty(k, "k", lpg.StringValue(k)); err != nil {
			t.Fatalf("SetNodeProperty: %v", err)
		}
	}
	for _, e := range []struct {
		s, d, typ string
		w         int64
	}{{"a", "b", "C", 1}, {"a", "b", "A", 2}, {"b", "a", "B", 3}} {
		if err := g.AddEdgeLabeledWithProperty(e.s, e.d, 1, e.typ, "w", lpg.Int64Value(e.w)); err != nil {
			t.Fatalf("AddEdgeLabeledWithProperty: %v", err)
		}
	}
	return g
}

// sortedRows3356 runs q on e and returns its rows sorted, so a check does not
// depend on the emission order.
func sortedRows3356(t *testing.T, e *Engine, q string) []string {
	t.Helper()
	rows := orderedRows(t, e, q)
	slices.Sort(rows)
	return rows
}

// anyRows3356 runs the statement q, which may write, on e and returns its rows
// sorted.
func anyRows3356(t *testing.T, e *Engine, q string) []string {
	t.Helper()
	res, err := e.RunAny(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("RunAny(%q): %v", q, err)
	}
	defer func() { _ = res.Close() }()
	var rows []string
	for res.Next() {
		var b strings.Builder
		for i := range res.Columns() {
			fmt.Fprintf(&b, "%v|", res.ValueAt(i))
		}
		rows = append(rows, b.String())
	}
	if err := res.Err(); err != nil {
		t.Fatalf("RunAny(%q): %v", q, err)
	}
	slices.Sort(rows)
	return rows
}

// TestRelType3356_ParallelGoAPIRelationships pins every read surface of a
// relationship's type, and the per-instance surfaces beside it, on a pair of
// parallel relationships of different types.
func TestRelType3356_ParallelGoAPIRelationships(t *testing.T) {
	t.Parallel()
	e := NewEngine(parallelTypedGraph3356(t))
	cases := []struct {
		name, q string
		want    []string
	}{
		{"type outgoing",
			"MATCH (x:V {k:'a'})-[r]->(y:V {k:'b'}) RETURN r.w, type(r)",
			[]string{`1|"C"|`, `2|"A"|`}},
		{"type incoming",
			"MATCH (y:V {k:'b'})<-[r]-(x:V {k:'a'}) RETURN r.w, type(r)",
			[]string{`1|"C"|`, `2|"A"|`}},
		{"type undirected with endpoints",
			"MATCH (x:V {k:'a'})-[r]-(y:V) RETURN r.w, type(r), startNode(r).k, endNode(r).k",
			[]string{`1|"C"|"a"|"b"|`, `2|"A"|"a"|"b"|`, `3|"B"|"b"|"a"|`}},
		{"type in WHERE",
			"MATCH (x:V {k:'a'})-[r]->(y:V) WHERE type(r) IN ['C'] RETURN r.w",
			[]string{`1|`}},
		{"type agrees with typed pattern",
			"MATCH (x:V {k:'a'})-[r]->(y:V) WITH r, type(r) AS t MATCH (x:V {k:'a'})-[s:C]->(y:V) WHERE s = r RETURN r.w, t",
			[]string{`1|"C"|`}},
		{"properties(r)",
			"MATCH (x:V {k:'a'})-[r]->(y:V {k:'b'}) RETURN type(r), properties(r)",
			[]string{`"A"|{w: 2}|`, `"C"|{w: 1}|`}},
		{"collected relationship",
			"MATCH (x:V {k:'a'})-[r]->(y:V {k:'b'}) WITH collect(r) AS rs UNWIND rs AS r RETURN r.w, type(r)",
			[]string{`1|"C"|`, `2|"A"|`}},
		{"named path",
			"MATCH p = (x:V {k:'a'})-[]->(y:V {k:'b'}) RETURN [r IN relationships(p) | toString(r.w) + type(r)]",
			[]string{`["1C"]|`, `["2A"]|`}},
		{"named path reversed hop",
			"MATCH p = (y:V {k:'b'})<-[]-(x:V {k:'a'}) RETURN [r IN relationships(p) | toString(r.w) + type(r)]",
			[]string{`["1C"]|`, `["2A"]|`}},
		{"variable length",
			"MATCH (x:V {k:'a'})-[rs*1..1]->(y:V {k:'b'}) RETURN [r IN rs | toString(r.w) + type(r)]",
			[]string{`["1C"]|`, `["2A"]|`}},
		{"variable length two hops",
			"MATCH (x:V {k:'b'})-[rs*2..2]->(y:V {k:'b'}) RETURN [r IN rs | toString(r.w) + type(r)]",
			[]string{`["3B", "1C"]|`, `["3B", "2A"]|`}},
		{"pattern comprehension",
			"MATCH (x:V {k:'a'}) RETURN [(x)-[r]->(:V {k:'b'}) | toString(r.w) + type(r)] AS ts",
			[]string{`["1C", "2A"]|`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := sortedRows3356(t, e, c.q)
			if !slices.Equal(got, c.want) {
				t.Fatalf("%s\n got: %v\nwant: %v", c.q, got, c.want)
			}
		})
	}
	// The rendering carries each instance's own id and type. Relationship ids
	// are opaque and need not be dense (the paged engine hands them out in
	// per-page extents, store/pagefile/ids.go), so the expected ids are read
	// with id(r) rather than assumed.
	t.Run("RETURN r", func(t *testing.T) {
		ids := orderedRows(t, e, "MATCH (x:V {k:'a'})-[r]->(y:V {k:'b'}) RETURN r.w, id(r)")
		byW := map[string]string{}
		for _, row := range ids {
			w, id, ok := strings.Cut(strings.TrimSuffix(row, "|"), "|")
			if !ok {
				t.Fatalf("id row %q", row)
			}
			byW[w] = id
		}
		if byW["1"] == "" || byW["2"] == "" || byW["1"] == byW["2"] {
			t.Fatalf("ids by w = %v, want two distinct ids", byW)
		}
		const q = "MATCH (x:V {k:'a'})-[r]->(y:V {k:'b'}) RETURN r.w, r"
		want := []string{"1|-[rel#" + byW["1"] + ":C]->|", "2|-[rel#" + byW["2"] + ":A]->|"}
		if got := sortedRows3356(t, e, q); !slices.Equal(got, want) {
			t.Fatalf("%s\n got: %v\nwant: %v", q, got, want)
		}
	})
}

// TestRelType3356_ProfileMatchesRun pins that a PROFILEd statement reports the
// same per-instance types as the plain run.
func TestRelType3356_ProfileMatchesRun(t *testing.T) {
	t.Parallel()
	e := NewEngine(parallelTypedGraph3356(t))
	const q = "MATCH (x:V {k:'a'})-[r]->(y:V {k:'b'}) RETURN r.w, type(r)"
	want := []string{`1|"C"|`, `2|"A"|`}
	if got := sortedRows3356(t, e, "PROFILE "+q); !slices.Equal(got, want) {
		t.Fatalf("PROFILE rows %v, want %v", got, want)
	}
}

// TestRelType3356_WritePathOwnType pins the write-path surfaces: a statement
// that writes resolves its relationship values through the mutator, and MERGE
// and DELETE ask the type of one bound instance.
func TestRelType3356_WritePathOwnType(t *testing.T) {
	t.Parallel()
	t.Run("SET reads type(r)", func(t *testing.T) {
		e := NewEngine(parallelTypedGraph3356(t))
		got := anyRows3356(t, e,
			"MATCH (x:V {k:'a'})-[r]->(y:V {k:'b'}) SET r.t = type(r) RETURN r.w, r.t, type(r)")
		if want := []string{`1|"C"|"C"|`, `2|"A"|"A"|`}; !slices.Equal(got, want) {
			t.Fatalf("rows %v, want %v", got, want)
		}
	})
	t.Run("MERGE matches only its own type", func(t *testing.T) {
		e := NewEngine(parallelTypedGraph3356(t))
		got := anyRows3356(t, e,
			"MATCH (x:V {k:'a'}), (y:V {k:'b'}) MERGE (x)-[r:C]->(y) RETURN r.w")
		if want := []string{`1|`}; !slices.Equal(got, want) {
			t.Fatalf("MERGE rows %v, want %v", got, want)
		}
		got = anyRows3356(t, e,
			"MATCH (x:V {k:'a'}), (y:V {k:'b'}) MERGE (x)-[r:A]->(y) RETURN r.w")
		if want := []string{`2|`}; !slices.Equal(got, want) {
			t.Fatalf("MERGE rows %v, want %v", got, want)
		}
	})
	t.Run("SET through an undirected match writes the bound instance", func(t *testing.T) {
		e := NewEngine(parallelTypedGraph3356(t))
		anyRows3356(t, e, "MATCH (x:V {k:'a'})-[r]-(y:V {k:'b'}) SET r.z = r.w")
		got := sortedRows3356(t, e, "MATCH (x:V)-[r]->(y:V) RETURN r.w, r.z, type(r)")
		if want := []string{`1|1|"C"|`, `2|2|"A"|`, `3|3|"B"|`}; !slices.Equal(got, want) {
			t.Fatalf("rows %v, want %v", got, want)
		}
	})
	t.Run("DELETE returns the deleted type", func(t *testing.T) {
		e := NewEngine(parallelTypedGraph3356(t))
		got := anyRows3356(t, e,
			"MATCH (x:V {k:'a'})-[r]->(y:V {k:'b'}) WITH r, r.w AS w DELETE r RETURN w, type(r)")
		if want := []string{`1|"C"|`, `2|"A"|`}; !slices.Equal(got, want) {
			t.Fatalf("rows %v, want %v", got, want)
		}
	})
}

// TestRelType3356_TypedHubReproduction is the reproduction recorded on rmp
// #3354: on typedHubGraph the pair (h0, n3) holds a C and an A relationship,
// and type(r) of each must be the type the typed pattern finds it under.
func TestRelType3356_TypedHubReproduction(t *testing.T) {
	t.Parallel()
	e := NewEngine(typedHubGraph(t))
	want := typedOracle3356(t, func(q string) []string { return orderedRows(t, e, q) },
		"MATCH (h:H {k:'h0'})-[r:%s]->(n) RETURN id(r), '%s'")
	got := orderedRows(t, e, "MATCH (h:H {k:'h0'})-[r]->(n) RETURN id(r), type(r)")
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("type(r)\n got: %v\nwant: %v", got, want)
	}
}

// TestRelType3356_WriteTransactionSibling is the second reproduction: inside a
// write transaction, a Cypher-created A relationship added to (h0, n5) must not
// change the type an existing relationship of that pair reports.
func TestRelType3356_WriteTransactionSibling(t *testing.T) {
	t.Parallel()
	e := NewEngine(typedHubGraph(t))
	tx, err := e.BeginTx(context.Background())
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	txRows3354(t, tx, "MATCH (h:H {k: 'h0'}), (n:N {k: 'n5'}) CREATE (h)-[:A]->(n)")
	want := typedOracle3356(t, func(q string) []string { return txRows3354(t, tx, q) },
		"MATCH (h:H {k:'h0'})-[r:%s]->(n:N {k:'n5'}) RETURN id(r), '%s'")
	if len(want) < 2 {
		t.Fatalf("oracle %v: want the pre-existing relationship and the new A one", want)
	}
	got := txRows3354(t, tx, "MATCH (h:H {k:'h0'})-[r]->(n:N {k:'n5'}) RETURN id(r), type(r)")
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("type(r) in the transaction\n got: %v\nwant: %v", got, want)
	}
}

// typedOracle3356 runs the typed form of a query once per relationship type of
// typedHubGraph (A, B, C) and returns the union of its rows, sorted. tmpl has
// two %s verbs, both replaced by the type name.
func typedOracle3356(t *testing.T, run func(string) []string, tmpl string) []string {
	t.Helper()
	out := make([]string, 0, 64) // typedHubGraph's h0 has 32 out-relationships
	for _, typ := range []string{"A", "B", "C"} {
		out = append(out, run(strings.ReplaceAll(tmpl, "%s", typ))...)
	}
	slices.Sort(out)
	if len(out) == 0 {
		t.Fatalf("oracle %q returned nothing", tmpl)
	}
	return out
}
