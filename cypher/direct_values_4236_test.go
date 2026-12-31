package cypher

// direct_values_4236_test.go — a stored property becomes the value of an expression without a
// property value in between (rmp #4236), and an expression that names the properties it reads of
// a relationship has no others read (rmp #4235).
//
// Layer: short.

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// print4236 tells -0 from 0 and has one form for NaN.
func print4236(v expr.Value) string { return fmt.Sprintf("%T %#v", v, v) }

// TestDirectValuesMatchBoxed_4236 compares every way to a property value with what
// [lpgPropToExpr] makes of the stored one, for each kind: the lazy node, the whole node, the
// node with some properties, and the relationship.
func TestDirectValuesMatchBoxed_4236(t *testing.T) {
	testfw.Begin(t)
	values := storedValues3596()
	g := lpgtest.StringFloat64(t)
	for _, k := range []string{"a", "b"} {
		if err := g.AddNode(k); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.AddEdgeLabeled("a", "b", 1, "R"); err != nil {
		t.Fatal(err)
	}
	for i, v := range values {
		key := fmt.Sprintf("v%d", i)
		if err := g.SetNodeProperty("a", key, v); err != nil {
			t.Fatal(err)
		}
		if err := g.SetEdgeProperty("a", "b", key, v); err != nil {
			t.Fatal(err)
		}
	}
	ps := pagedOf(portAView(t, g))
	rd := pagedReader(ps)
	id := uint64(lpgtest.NodeID(t, g, "a"))
	rel := onlyRel4236(t, ps)
	keys := make([]string, len(values))
	for i := range values {
		keys[i] = fmt.Sprintf("v%d", i)
	}
	whole, _, err := rd.node(id, false, propsAll, nil)
	if err != nil {
		t.Fatal(err)
	}
	some, _, err := rd.node(id, false, propsKeys, keys)
	if err != nil {
		t.Fatal(err)
	}
	relWhole, _, err := rd.rel(rel, propsAll, nil)
	if err != nil {
		t.Fatal(err)
	}
	lazy := pagedNodeResolver{ps: ps, reads: newNodeReads(ps, 1)}
	for i, v := range values {
		want := print4236(lpgPropToExpr(v))
		if v.Kind() == lpg.PropTime && want != print4236(expr.Null) {
			t.Errorf("a stored time reads as %s, want null", want)
		}
		direct, found := lazy.NodeProperty(id, keys[i])
		if !found {
			t.Fatalf("%s: not found", keys[i])
		}
		for name, got := range map[string]expr.Value{
			"lazy": direct, "whole node": whole.Properties[keys[i]], "part of a node": some.Properties[keys[i]], "relationship": relWhole.Properties[keys[i]],
		} {
			if got == nil || print4236(got) != want {
				t.Errorf("%s of kind %v: %#v, want %s", name, v.Kind(), got, want)
			}
		}
	}
	if v, found := lazy.NodeProperty(id, "absent"); found || v != nil {
		t.Errorf("an absent property reads as %v", v)
	}
}

// onlyRel4236 returns the id of the one relationship of the store.
func onlyRel4236(t *testing.T, ps exec.PagedSource) uint64 {
	t.Helper()
	rc := ps.PagedKernel().RelCursor()
	defer rc.Close()
	rc.Scan(t.Context(), ps.PagedSnapshot(), 0, 0)
	if !rc.Next() {
		t.Fatalf("no relationship: %v", rc.Err())
	}
	return rc.ID()
}

// TestDirectValuesAllocate_4236: a number costs its own cell, and a string its bytes too.
func TestDirectValuesAllocate_4236(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	if err := g.AddNode("a"); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		key  string
		v    lpg.PropertyValue
		most float64
	}{
		{"i", lpg.Int64Value(1 << 40), 1}, {"f", lpg.Float64Value(2.5), 1}, {"b", lpg.BoolValue(true), 0}, {"s", lpg.StringValue("some text"), 2},
	}
	for _, tc := range cases {
		if err := g.SetNodeProperty("a", tc.key, tc.v); err != nil {
			t.Fatal(err)
		}
	}
	ps := pagedOf(portAView(t, g))
	id := uint64(lpgtest.NodeID(t, g, "a"))
	reads := newNodeReads(ps, 1)
	defer reads.ReleaseReads()
	pc := ps.PagedKernel().PropertyCursor()
	defer pc.Close()
	if ok, err := pc.InitNode(t.Context(), ps.PagedSnapshot(), id); err != nil || !ok {
		t.Fatalf("no node (%v)", err)
	}
	var kept expr.Value // a value that leaves the reader
	for _, tc := range cases {
		if n := testing.AllocsPerRun(100, func() { kept, _ = reads.NodeProperty(id, tc.key) }); n > tc.most {
			t.Errorf("%s in the lazy node: %v objects, want at most %v", tc.key, n, tc.most)
		}
		tok, _, err := pagedReader(ps).propKey(nil, tc.key)
		if err != nil {
			t.Fatal(err)
		}
		if found, err := pc.Find(tok); err != nil || !found {
			t.Fatalf("%s: not found (%v)", tc.key, err)
		}
		if n := testing.AllocsPerRun(100, func() { kept, _ = propertyValue(pc) }); n > tc.most {
			t.Errorf("%s in a node value: %v objects, want at most %v", tc.key, n, tc.most)
		}
	}
	_ = kept
}

// use4235 returns the use of r in the expression e.
func use4235(t *testing.T, e string) *nodeScalarUse {
	t.Helper()
	uses, bail := analyseNodeScalarUse(parseExpr(t, e))
	if bail || uses["r"] == nil {
		t.Fatalf("%s: no use of r", e)
	}
	return uses["r"]
}

// TestRelReadsNamedProperties_4235: the value that an expression gets holds the properties that
// the expression names, null for those that the relationship does not have, and refuses any
// other. The number of objects does not depend on the other properties.
func TestRelReadsNamedProperties_4235(t *testing.T) {
	testfw.Begin(t)
	value := func(t *testing.T, props int) (exec.PagedSource, uint64) {
		t.Helper()
		g := lpgtest.StringFloat64(t)
		if err := g.AddEdgeLabeled("a", "b", 1, "R"); err != nil {
			t.Fatal(err)
		}
		for i := range props {
			if err := g.SetEdgeProperty("a", "b", fmt.Sprintf("p%d", i), lpg.StringValue(fmt.Sprintf("value %d", i))); err != nil {
				t.Fatal(err)
			}
		}
		ps := pagedOf(portAView(t, g))
		return ps, onlyRel4236(t, ps)
	}
	one, oneID := value(t, 1)
	eight, eightID := value(t, 8)
	none, noneID := value(t, 0)
	for _, tc := range []struct {
		expr string
		keys []string // read by name; nil: all
	}{
		{"r.p0 = 'x'", []string{"p0"}},
		{"r.p0 = 'x' AND r['p3'] > r.p5", []string{"p0", "p3", "p5"}},
		{"r.p1 IS NOT NULL AND r.absent = 1", []string{"absent", "p1"}},
		{"r.p1 IS NULL OR r.p1 = 'x'", []string{"p1"}},
		{"type(r) = r.p2", []string{"p2"}},
		{"id(startNode(r)) = r.p2", []string{"p2"}},
		{"type(r) = 'R'", []string{}},
		{"properties(r).p0 = r.p1", nil},
		{"keys(r) = r.p1", nil},
		{"r.p1 = 'x' AND r[$k] = 'y'", nil},
	} {
		use := use4235(t, tc.expr)
		rv := pagedRelValue(eight, eightID, 0, 0, "R", use)
		if rv.Type != "R" {
			t.Errorf("%s: type %q", tc.expr, rv.Type)
		}
		if tc.keys == nil {
			if len(rv.Properties) != 8 {
				t.Errorf("%s: %d properties, want all", tc.expr, len(rv.Properties))
			}
			continue
		}
		if got := slices.Sorted(maps.Keys(rv.Properties)); !slices.Equal(got, tc.keys) && len(got)+len(tc.keys) > 0 {
			t.Errorf("%s: the value holds %v, want %v", tc.expr, got, tc.keys)
		}
		for _, k := range tc.keys {
			want := print4236(expr.StringValue("value " + strings.TrimPrefix(k, "p")))
			if k == "absent" {
				want = print4236(expr.Null)
			}
			if got := print4236(rv.Properties[k]); got != want {
				t.Errorf("%s: %s is %s, want %s", tc.expr, k, got, want)
			}
		}
		// A property that was not loaded is an error and not null (rmp #3831).
		if v, err := expr.Eval(parseExpr(t, "r.p7"), expr.RowContextOf(map[string]expr.Value{"r": rv}), nil, nil); err == nil {
			t.Errorf("%s: a property that was not loaded reads as %v", tc.expr, v)
		}
		// One that has no property at all gives null under each name.
		bare := pagedRelValue(none, noneID, 0, 0, "R", use)
		for _, k := range tc.keys {
			if v, ok := bare.Properties[k]; !ok || !expr.IsNull(v) {
				t.Errorf("%s: %s of a relationship without properties is %v (%v)", tc.expr, k, v, ok)
			}
		}
	}
	use := use4235(t, "r.p0 = 'x'")
	var kept expr.RelationshipValue
	small := testing.AllocsPerRun(100, func() { kept = pagedRelValue(one, oneID, 0, 0, "R", use) })
	large := testing.AllocsPerRun(100, func() { kept = pagedRelValue(eight, eightID, 0, 0, "R", use) })
	if large > small {
		t.Errorf("%v objects with one property and %v with eight", small, large)
	}
	_ = kept
}

// TestRelFiltersAgree_4235 compares filters that read a relationship in part with the same
// filters over the whole of it, in a statement that reads and in one that has written.
func TestRelFiltersAgree_4235(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	e := NewEngine(lpgtest.StringFloat64(t))
	kinds := []string{"1", "2.5", "'a'", "true", "date('2020-01-01')", "[1, 2]", "'" + strings.Repeat("long", 400) + "'", "null"}
	var q strings.Builder
	q.WriteString("CREATE (a:A), (b:B)")
	const rels = 60
	for i := range rels {
		fmt.Fprintf(&q, ", (a)-[:R%d {i: %d", i%2, i)
		for _, k := range []string{"p", "q", "s"} {
			fmt.Fprintf(&q, ", %s: %s", k, kinds[r.IntN(len(kinds))])
		}
		q.WriteString("}]->(b)")
	}
	if err := f1Exec(e, q.String()); err != nil {
		t.Fatal(err)
	}
	rows := 0
	for range testfw.AtLeast(r, 60) {
		term := func(v string) string {
			k := []string{"p", "q", "s", "none"}[r.IntN(4)]
			switch r.IntN(4) {
			case 0:
				return v + "." + k + " IS NULL"
			case 1:
				return v + "." + k + " IS NOT NULL"
			case 2:
				return "type(" + v + ") = 'R1'"
			}
			return v + "." + k + " = " + kinds[r.IntN(len(kinds)-1)]
		}
		where := term("r")
		for range r.IntN(3) {
			where += []string{" AND ", " OR "}[r.IntN(2)] + term("r")
		}
		part := "MATCH (:A)-[r]->(:B) WHERE " + where + " RETURN r.i, r.p, r.none"
		// size([r]) reads the relationship whole in the same predicate.
		whole := "MATCH (:A)-[r]->(:B) WHERE (" + where + ") AND size([r]) = 1 RETURN properties(r).i, properties(r).p, properties(r).none"
		for _, head := range []string{"", "CREATE (:C) WITH 1 AS one "} {
			got, err := rows4171(t.Context(), e, head+strings.Replace(part, "r.i, r.p, r.none", "r.i AS i, r.p AS p, r.none AS n", 1))
			want, werr := rows4171(t.Context(), e, strings.Replace(whole, "properties(r).i, properties(r).p, properties(r).none", "properties(r).i AS i, properties(r).p AS p, properties(r).none AS n", 1))
			if err != nil || werr != nil || !slices.Equal(got, want) {
				t.Fatalf("%s%s:\n %v (%v)\n %v (%v)", head, part, got, err, want, werr)
			}
			rows += len(got)
		}
	}
	if rows < 100 {
		t.Errorf("%d rows: the test shows little", rows)
	}
	// A deleted relationship keeps its identity and its type, and a returned one everything.
	got, err := rows4171(t.Context(), e, "MATCH (:A)-[r:R0 {i: 0}]->() DELETE r RETURN type(r) AS t")
	if err != nil || fmt.Sprint(got) != "[[expr.StringValue:R0]]" {
		t.Errorf("type of a deleted relationship: %v (%v)", got, err)
	}
}

// BenchmarkRelFilter_4235 filters relationships with 1 and with 8 properties by one of them.
func BenchmarkRelFilter_4235(b *testing.B) {
	for _, props := range []int{1, 8} {
		b.Run(fmt.Sprintf("properties=%d", props), func(b *testing.B) {
			g := lpgtest.StringFloat64(b)
			e := NewEngine(g)
			var bag strings.Builder
			for i := range props {
				fmt.Fprintf(&bag, "%sp%d: 'value ' + i", []string{"", ", "}[min(i, 1)], i)
			}
			const rels = 2000
			q := fmt.Sprintf("CREATE (a:A), (b:B) WITH a, b UNWIND range(1, %d) AS i CREATE (a)-[:R {%s}]->(b)", rels, bag.String())
			if err := f1Exec(e, q); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				rows, err := drain4171(e.Run(b.Context(), "MATCH (:A)-[r:R]->(:B) WHERE r.p0 = 'value 7' OR r.p0 = 'value 8' RETURN r.p0 AS v", nil))
				if err != nil || len(rows) != 2 {
					b.Fatalf("%d rows (%v)", len(rows), err)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/rels, "ns/rel")
		})
	}
}
