package cypherfuncs_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/sortseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// seamGraph is a random graph loaded through the paged store's own write path
// (paged.Tx, the store/txn create path whose relationships are typed by
// handle) and the expected data: node properties by node id, relationships
// by id.
type seamGraph struct {
	eng       *cypher.Engine
	nodeProps map[uint64]map[string]value.PropertyValue
	rels      map[uint64]seamRel
	nodes     []uint64
	types     []string
}

type seamRel struct {
	src, dst uint64
	typ      string
	props    map[string]value.PropertyValue
}

func loadSeamGraph(t *testing.T, env *testfw.Env) *seamGraph {
	t.Helper()
	ctx := context.Background()
	r := env.Rand()
	s := storetest.Open[string, float64](t, env)
	// Registered before the engines: cleanups run in reverse, so every
	// engine over the store is closed first, then the store, before the
	// storetest epilogue crashes, recovers and checks it.
	t.Cleanup(func() {
		if err := s.Close(context.Background()); err != nil {
			t.Errorf("store close: %v", err)
		}
	})
	data := cyphergen.DomainGraph(r, 12)
	g := &seamGraph{nodeProps: map[uint64]map[string]value.PropertyValue{}, rels: map[uint64]seamRel{}}
	for i := range data.Nodes {
		if r.IntN(3) == 0 {
			d := time.Date(1900+r.IntN(200), time.Month(1+r.IntN(12)), 1+r.IntN(28), 0, 0, 0, 0, time.UTC)
			data.Nodes[i].Props = append(data.Nodes[i].Props, paged.Property{Key: "d", Value: value.DateValue(d)})
		}
	}
	ids := make([]uint64, len(data.Nodes))
	err := s.Graph().Update(ctx, func(tx *paged.Tx[string, float64]) error {
		for i, n := range data.Nodes {
			id, err := tx.CreateNode(ctx, n.Labels, n.Props)
			if err != nil {
				return err
			}
			ids[i] = id
			props := map[string]value.PropertyValue{}
			for _, p := range n.Props {
				props[p.Key] = p.Value
			}
			g.nodeProps[id] = props
			g.nodes = append(g.nodes, id)
		}
		for _, rel := range data.Rels {
			id, err := tx.CreateRel(ctx, ids[rel.Src], ids[rel.Dst], rel.Type, 0, rel.Props)
			if err != nil {
				return err
			}
			props := map[string]value.PropertyValue{}
			for _, p := range rel.Props {
				props[p.Key] = p.Value
			}
			g.rels[id] = seamRel{src: ids[rel.Src], dst: ids[rel.Dst], typ: rel.Type, props: props}
			if !slices.Contains(g.types, rel.Type) {
				g.types = append(g.types, rel.Type)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	slices.Sort(g.types)
	g.eng = cypher.NewEngineWithOpened(s.Opened())
	t.Cleanup(func() {
		if err := g.eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	return g
}

func renderProp(v value.PropertyValue) string {
	return cyphergen.Render(cyphergen.FromEngine(cypher.PropertyToValue(v)))
}

func renderMap(m map[string]value.PropertyValue) string {
	parts := make([]string, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		parts = append(parts, fmt.Sprintf("%q: %s", k, renderProp(m[k])))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// bag runs a read and returns its rows rendered, sorted.
func bag(t *testing.T, eng *cypher.Engine, stmt string, params map[string]any) []string {
	t.Helper()
	res, err := eng.RunAny(context.Background(), stmt, params)
	if err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
	var out []string
	for res.Next() {
		parts := make([]string, len(res.Columns()))
		for i := range parts {
			parts[i] = render(res.ValueAt(i))
		}
		out = append(out, strings.Join(parts, " | "))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("%s: close: %v", stmt, err)
	}
	slices.Sort(out)
	return out
}

// TestSeamEdgeProperties asserts internal/edgepropseam's invariant: the
// streamed properties of one relationship are exactly its by-handle
// properties, parallel relationships included (`WITH r RETURN r.k` reads them
// through the stream).
func TestSeamEdgeProperties(t *testing.T) {
	env := testfw.Begin(t)
	g := loadSeamGraph(t, env)
	want := make([]string, 0, len(g.rels))
	var wantKeys []string
	keys := map[string]bool{}
	for id, rel := range g.rels {
		want = append(want, fmt.Sprintf("%d | %s", id, renderMap(rel.props)))
		for k := range rel.props {
			keys[k] = true
		}
	}
	slices.Sort(want)
	if got := bag(t, g.eng, "MATCH ()-[r]->() WITH r RETURN id(r), properties(r)", nil); !slices.Equal(got, want) {
		t.Fatalf("relationship properties:\n got %q\nwant %q", got, want)
	}
	for k := range keys {
		wantKeys = wantKeys[:0]
		for id, rel := range g.rels {
			v, ok := rel.props[k]
			text := "null"
			if ok {
				text = renderProp(v)
			}
			wantKeys = append(wantKeys, fmt.Sprintf("%d | %s", id, text))
		}
		slices.Sort(wantKeys)
		if got := bag(t, g.eng, "MATCH ()-[r]->() WITH r RETURN id(r), r."+q(k), nil); !slices.Equal(got, wantKeys) {
			t.Fatalf("r.%s:\n got %q\nwant %q", k, got, wantKeys)
		}
	}
}

// TestSeamRelationshipTypes asserts internal/reltypeseam's invariant: a
// pattern predicate's type gate agrees with MATCH, slot by slot, for
// relationships typed by handle alone.
func TestSeamRelationshipTypes(t *testing.T) {
	env := testfw.Begin(t)
	g := loadSeamGraph(t, env)
	for _, typ := range g.types {
		pred := bag(t, g.eng, "MATCH (a) WHERE (a)-[:"+q(typ)+"]->() RETURN id(a)", nil)
		match := bag(t, g.eng, "MATCH (a)-[:"+q(typ)+"]->() RETURN DISTINCT id(a)", nil)
		want := map[uint64]bool{}
		for _, rel := range g.rels {
			if rel.typ == typ {
				want[rel.src] = true
			}
		}
		wantRows := make([]string, 0, len(want))
		for id := range want {
			wantRows = append(wantRows, fmt.Sprint(id))
		}
		slices.Sort(wantRows)
		if !slices.Equal(pred, wantRows) || !slices.Equal(match, wantRows) {
			t.Fatalf(":%s sources: pattern predicate %q, MATCH %q, model %q", typ, pred, match, wantRows)
		}
		types := bag(t, g.eng, "MATCH ()-[r:"+q(typ)+"]->() RETURN type(r)", nil)
		for _, ty := range types {
			if ty != fmt.Sprintf("%q", typ) {
				t.Fatalf("type(r) of a :%s relationship = %s", typ, ty)
			}
		}
	}
}

// TestSeamScalarReads asserts internal/scalarseam's invariant: the box-free
// property reads (the Date day count included) return the stored values, in
// projections and in typed filters alike.
func TestSeamScalarReads(t *testing.T) {
	env := testfw.Begin(t)
	g := loadSeamGraph(t, env)
	keys := map[string]bool{}
	for _, props := range g.nodeProps {
		for k := range props {
			keys[k] = true
		}
	}
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		want := make([]string, 0, len(g.nodeProps))
		for id, props := range g.nodeProps {
			text := "null"
			if v, ok := props[k]; ok {
				text = renderProp(v)
			}
			want = append(want, fmt.Sprintf("%d | %s", id, text))
		}
		slices.Sort(want)
		if got := bag(t, g.eng, "MATCH (n) RETURN id(n), n."+q(k), nil); !slices.Equal(got, want) {
			t.Fatalf("n.%s:\n got %q\nwant %q", k, got, want)
		}
		// Two keys read together go through the memoised multi-key read.
		if got := bag(t, g.eng, "MATCH (n) RETURN id(n), n."+q(k)+", n."+q(k), nil); len(got) != len(want) {
			t.Fatalf("n.%s twice: %d rows, want %d", k, len(got), len(want))
		}
	}
	// Date ordering filter through the day count.
	pivot := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	var want []string
	for id, props := range g.nodeProps {
		if v, ok := props["d"]; ok && dateBefore(v, pivot) {
			want = append(want, fmt.Sprint(id))
		}
	}
	slices.Sort(want)
	if got := bag(t, g.eng, "MATCH (n) WHERE n.d < date('2000-01-01') RETURN id(n)", nil); !slices.Equal(got, want) {
		t.Fatalf("n.d < date('2000-01-01'): got %q, want %q", got, want)
	}
}

// dateBefore reports whether a stored Date precedes pivot: the dates are in
// years 1900–2099, where their ISO text orders chronologically.
func dateBefore(v value.PropertyValue, pivot time.Time) bool {
	ev := cypher.PropertyToValue(v)
	return ev.String() < pivot.Format("2006-01-02")
}

// TestSeamExpressionBinding asserts internal/exprseam's invariant: an
// expression bound to its plan's row layout evaluates exactly as the unbound
// expression. The same expressions are projected over rows whose layouts
// place the variables at different slots; every layout must give the same
// rows.
func TestSeamExpressionBinding(t *testing.T) {
	env := testfw.Begin(t)
	g := loadSeamGraph(t, env)
	r := env.Rand()
	keys := map[string]bool{}
	for _, props := range g.nodeProps {
		for k := range props {
			keys[k] = true
		}
	}
	kl := slices.Sorted(maps.Keys(keys))
	if len(kl) == 0 {
		return
	}
	for range 8 {
		k := q(testfw.Pick(r, kl))
		exprs := "coalesce(a." + k + ", b." + k + ") AS x, id(a) + id(b) AS y, [a." + k + ", type(rel)] AS z"
		base := bag(t, g.eng, "MATCH (a)-[rel]->(b) RETURN "+exprs, nil)
		layouts := []string{
			"MATCH (a)-[rel]->(b) WITH b, rel, a RETURN " + exprs,
			"MATCH (a)-[rel]->(b) WITH 1 AS p, rel, 2 AS q, b, a RETURN " + exprs,
			"MATCH (b)<-[rel]-(a) WITH a, 'pad' AS p, b, rel RETURN " + exprs,
		}
		for _, l := range layouts {
			if got := bag(t, g.eng, l, nil); !slices.Equal(got, base) {
				t.Fatalf("layout changes the result:\n%s\n got %q\nwant %q", l, got, base)
			}
		}
	}
}

// TestSeamSortKeyDecoration asserts internal/sortseam's invariant: the
// decorated sort returns byte-identical rows, in byte-identical tie order, to
// the legacy per-comparison sort. It switches a process-wide control, so it
// is not parallel and restores the control before returning.
func TestSeamSortKeyDecoration(t *testing.T) {
	env := testfw.Begin(t)
	g := loadSeamGraph(t, env)
	r := env.Rand()
	keys := map[string]bool{}
	for _, props := range g.nodeProps {
		for k := range props {
			keys[k] = true
		}
	}
	kl := slices.Sorted(maps.Keys(keys))
	if len(kl) == 0 {
		return
	}
	ordered := func(stmt string) string {
		res, err := g.eng.RunAny(context.Background(), stmt, nil)
		if err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
		var b strings.Builder
		for res.Next() {
			for i := range res.Columns() {
				b.WriteString(render(res.ValueAt(i)))
				b.WriteByte('|')
			}
			b.WriteByte('\n')
		}
		if err := res.Err(); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
		if err := res.Close(); err != nil {
			t.Fatalf("%s: close: %v", stmt, err)
		}
		return b.String()
	}
	for range 10 {
		k1, k2 := q(testfw.Pick(r, kl)), q(testfw.Pick(r, kl))
		dir := testfw.Pick(r, []string{"", " DESC"})
		stmt := "MATCH (n) RETURN id(n) AS i, n." + k1 + " AS a ORDER BY n." + k1 + dir + ", n." + k2
		if r.IntN(2) == 0 {
			stmt += fmt.Sprintf(" LIMIT %d", 1+r.IntN(5))
		}
		decorated := ordered(stmt)
		restore := sortseam.SetKeyDecorationDisabled(true)
		legacy := ordered(stmt)
		restore()
		if decorated != legacy {
			t.Fatalf("%s\ndecorated:\n%s\nlegacy:\n%s", stmt, decorated, legacy)
		}
	}
}
