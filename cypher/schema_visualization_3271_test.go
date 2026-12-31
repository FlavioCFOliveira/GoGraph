package cypher

// schema_visualization_3271_test.go — db.schema.visualization() over a graph (rmp #3271).
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestSchemaVisualization pins the answer after each change of a graph, read through the
// functions a query applies to the virtual entities, which the store does not hold.
func TestSchemaVisualization(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := NewEngine(lpgtest.StringFloat64(t))
	const (
		nodes = `CALL db.schema.visualization() YIELD nodes RETURN [n IN nodes | [labels(n), n.name]] AS l`
		rels  = `CALL db.schema.visualization() YIELD nodes, relationships
			UNWIND relationships AS r
			RETURN [n IN nodes WHERE id(n) = id(startNode(r)) | n.name][0] + '-' + type(r) + '-' +
				[n IN nodes WHERE id(n) = id(endNode(r)) | n.name][0] AS s`
	)
	for _, step := range []struct {
		write, nodes string
		rels         []string
	}{
		{"", `[]`, nil},
		{`CREATE ({k: 1})-[:R]->()`, `[]`, nil}, // nothing has a label
		{`CREATE (:A)-[:R]->(:B), (:A)-[:R]->(:B)`, `[["A"], "A"], [["B"], "B"]`, []string{"A-R-B"}},
		{`MATCH (a:A), (b:B) CREATE (b)-[:S]->(b), (a)-[:S]->(a)`, `[["A"], "A"], [["B"], "B"]`, []string{"A-R-B", "A-S-A", "B-S-B"}},
		{`MATCH (b:B) SET b:C`, `[["A"], "A"], [["B"], "B"], [["C"], "C"]`,
			[]string{"A-R-B", "A-R-C", "A-S-A", "B-S-B", "B-S-C", "C-S-B", "C-S-C"}},
		{`MATCH (:B)-[s:S]->() DELETE s`, `[["A"], "A"], [["B"], "B"], [["C"], "C"]`, []string{"A-R-B", "A-R-C", "A-S-A"}},
		{`MATCH (b:B) DETACH DELETE b`, `[["A"], "A"]`, []string{"A-S-A"}},
		{`MATCH (n) DETACH DELETE n`, `[]`, nil},
	} {
		if step.write != "" {
			runWrite(t, e, step.write)
		}
		want := step.nodes
		if want != "[]" {
			want = "[" + want + "]"
		}
		want = "l=" + want
		if got := drainRows(t, e, nodes); len(got) != 1 || got[0] != want {
			t.Errorf("after %q: nodes %q, want one row %s", step.write, got, want)
		}
		got := sortedRows(t, e, rels)
		for i, w := range step.rels {
			step.rels[i] = fmt.Sprintf("s=%q", w)
		}
		if !slices.Equal(got, step.rels) {
			t.Errorf("after %q: relationships %q, want %q", step.write, got, step.rels)
		}
	}
	// The ids of the virtual entities are those of no stored one.
	runWrite(t, e, `CREATE (:A {name: 'stored'})-[:R]->(:B {name: 'stored'})`)
	const ids = `CALL db.schema.visualization() YIELD nodes, relationships RETURN [n IN nodes | id(n)] AS n, [r IN relationships | id(r)] AS r`
	if got, want := fmt.Sprint(drainRows(t, e, ids)), "[n=[-1, -2]|r=[-1]]"; got != want {
		t.Errorf("ids %s, want %s", got, want)
	}
}

// TestSchemaTriples_RandomWrites compares the triples of the procedure's reader with a naive scan, after each of
// several random writes, at the newest snapshot and at one older than the write.
func TestSchemaTriples_RandomWrites(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	g := randomPathGraph(t, r.IntN)
	e := NewEngine(g)
	p := pagedIntrospect{g: g, pg: pagedGraphOf(g)}
	labels, types := []string{"L", "M", "N"}, []string{"A", "B", "C"}
	total := 0
	check := func(when string, s mvcc.Snapshot) {
		t.Helper()
		ls, err := p.labelsAt(t.Context(), s)
		if err != nil {
			t.Fatal(err)
		}
		ts, err := p.relationshipTypesAt(t.Context(), s)
		if err != nil {
			t.Fatal(err)
		}
		got, err := p.triplesAt(t.Context(), s, ls, ts)
		if err != nil {
			t.Fatal(err)
		}
		want := naiveTriples(t, p, s)
		total += len(want)
		slices.SortFunc(got, func(a, b [3]string) int { return slices.Compare(a[:], b[:]) })
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", when, got, want)
		}
	}
	for i := range 25 {
		var q string
		switch l, x := labels[r.IntN(3)], types[r.IntN(3)]; r.IntN(5) {
		case 0:
			q = fmt.Sprintf(`MATCH (n {i: %d}) SET n:%s`, r.IntN(11), l)
		case 1:
			q = fmt.Sprintf(`MATCH (n {i: %d}) REMOVE n:%s`, r.IntN(11), l)
		case 2:
			q = fmt.Sprintf(`MATCH (a {i: %d}), (b {i: %d}) CREATE (a)-[:%s]->(b)`, r.IntN(11), r.IntN(11), x)
		case 3:
			q = fmt.Sprintf(`MATCH ()-[r:%s]->() WITH r LIMIT 2 DELETE r`, x)
		default:
			q = fmt.Sprintf(`CREATE (:%s {i: %d})-[:%s]->({i: %d})`, l, r.IntN(11), x, r.IntN(11))
		}
		snap := g.BeginRead()
		old := mvcc.Snapshot{StartTS: snap.StartTS()}
		runWrite(t, e, q)
		check(fmt.Sprintf("write %d, %s, before it", i, q), old)
		g.EndRead(snap)
		snap = g.BeginRead()
		check(fmt.Sprintf("write %d, %s", i, q), mvcc.Snapshot{StartTS: snap.StartTS()})
		g.EndRead(snap)
	}
	if total == 0 {
		t.Error("no graph had a triple: the comparison proves nothing")
	}
}

// naiveTriples returns the sorted triples of the graph at s: each relationship is read by its id.
func naiveTriples(t *testing.T, p pagedIntrospect, s mvcc.Snapshot) [][3]string {
	t.Helper()
	ctx := t.Context()
	k := p.pg.Kernel()
	names := func(kind record.TokenKind) map[uint32]string {
		toks, err := p.tokens(ctx, kind)
		if err != nil {
			t.Fatal(err)
		}
		m := map[uint32]string{}
		for _, x := range toks {
			m[x.ID] = x.Name
		}
		return m
	}
	labelName, typeName := names(record.TokenLabel), names(record.TokenRelType)
	nc, rc := k.NodeCursor(), k.RelCursor()
	defer nc.Close()
	defer rc.Close()
	labelsOf := func(id uint64) []uint32 {
		ok, err := nc.Single(ctx, s, id)
		if err != nil || !ok {
			t.Fatalf("node %d of a relationship: %v, %v", id, ok, err)
		}
		ls, err := nc.Labels(nil)
		if err != nil {
			t.Fatal(err)
		}
		return ls
	}
	seen := map[[3]string]bool{}
	for id := uint64(1); id < p.pg.Components().RelIDs.HighWater(); id++ {
		ok, err := rc.Single(ctx, s, id)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			continue
		}
		for _, a := range labelsOf(rc.Source()) {
			for _, b := range labelsOf(rc.Target()) {
				seen[[3]string{labelName[a], typeName[rc.Type()], labelName[b]}] = true
			}
		}
	}
	return slices.SortedFunc(maps.Keys(seen), func(a, b [3]string) int { return slices.Compare(a[:], b[:]) })
}

// TestSchemaTriples_Bounds: the scan ends with its context, and a statement whose memory the
// triples of nodes with many labels do not fit into is refused.
func TestSchemaTriples_Bounds(t *testing.T) {
	testfw.Begin(t).Parallel()
	g := lpgtest.StringFloat64(t)
	e := NewEngine(g)
	var many strings.Builder
	for i := range 300 {
		fmt.Fprintf(&many, ":L%03d", i)
	}
	runWrite(t, e, "CREATE (n"+many.String()+")-[:R]->(n)")
	runWrite(t, e, "UNWIND range(1, 3000) AS i CREATE (:A)-[:R]->(:B)")
	p := pagedIntrospect{g: g, pg: pagedGraphOf(g)}
	labels, rels, err := p.schemaGraph(t.Context())
	if err != nil || len(labels) != 302 || len(rels) != 300*300+1 {
		t.Fatalf("%d labels, %d triples, %v", len(labels), len(rels), err)
	}
	// Ended at each of its looks at the context, up to one it does not reach.
	looks := 0
	for ; ; looks += 1 + looks/4 {
		ctx := &endingCtx{Context: t.Context()}
		ctx.left.Store(int64(looks))
		_, _, err := p.schemaGraph(ctx)
		if err == nil {
			break
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("look %d: %v, want context.Canceled", looks, err)
		}
	}
	if looks < 300 {
		t.Errorf("the scan looked at its context %d times at most, want once for each label that it pairs", looks)
	}
	small := NewEngineWithOptions(g, EngineOptions{MaxStatementMemory: 2 << 20})
	res, err := small.Run(t.Context(), `CALL db.schema.visualization() YIELD relationships RETURN size(relationships)`, nil)
	if err == nil {
		for res.Next() { // to the error
		}
		err = res.Err()
		_ = res.Close() // the error is ruled on below
	}
	if !errors.Is(err, ErrStatementMemoryExceeded) {
		t.Errorf("a statement with 2 MiB: %v, want ErrStatementMemoryExceeded", err)
	}
}

// endingCtx is a context whose Err reports its end after left looks.
type endingCtx struct {
	context.Context //nolint:containedctx // the type is a context: it wraps its parent to override Err
	left            atomic.Int64
}

func (c *endingCtx) Err() error {
	if c.left.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}
