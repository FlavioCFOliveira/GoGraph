package cypher

// schema_visualization_3271_test.go — db.schema.visualization() over a graph (rmp #3271).
//
// Layer: short.

import (
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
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

// TestSchemaTriples_ScanFindsWhatTheCountersDo compares the two ways to find the triples,
// over random graphs, at a snapshot older than the last writes.
func TestSchemaTriples_ScanFindsWhatTheCountersDo(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	g := randomPathGraph(t, env.Rand().IntN)
	e := NewEngine(g)
	p := pagedIntrospect{g: g, pg: pagedGraphOf(g)}
	_, err := p.withSnapshot(t.Context(), func(s mvcc.Snapshot) ([]string, error) {
		runWrite(t, e, `CREATE (:New)-[:NEW]->(:New)`)
		labels, err := p.labelsAt(t.Context(), s)
		if err != nil {
			return nil, err
		}
		types, err := p.relationshipTypesAt(t.Context(), s)
		if err != nil {
			return nil, err
		}
		counted, exact, err := countedTriples(t.Context(), p.pg.Kernel().Counts(s, nil), labels, types)
		if err != nil {
			return nil, err
		}
		scanned, err := p.scannedTriples(t.Context(), s, labels, types)
		if err != nil {
			return nil, err
		}
		if !exact || len(counted) == 0 {
			t.Errorf("%d triples counted, exact %v: the comparison proves nothing", len(counted), exact)
		}
		if !slices.Equal(counted, scanned) {
			t.Errorf("counted %v\nscanned %v", counted, scanned)
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
