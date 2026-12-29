package cypher

// The label test of an expansion's far node reads each node once in a long statement, and gives the
// answer of a read of the node (rmp #4019).

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestFarLabelsOfManyRelationships_4019(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	if !InOwnProcess(t) { // it reads a counter of the process
		return
	}
	r := env.Rand()
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	t.Cleanup(func() { _ = eng.Close() })
	// Without the push the labels are tested by a filter above the expansion.
	plain := NewEngineWithOptions(g, EngineOptions{DisableExpandLabelPush: true})
	t.Cleanup(func() { _ = plain.Close() })
	const nodes, rels = 400, 6000 // more than labelMemoAfter tests
	rows4019(t, eng, "CREATE INDEX FOR (n:N) ON (n.i) OPTIONS {indexType: 'btree'}", nil)
	rows4019(t, eng, fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:N {i: i})", nodes-1), nil)
	rows4019(t, eng, "MATCH (n:N) WHERE n.i % 3 = 0 SET n:X", nil)
	rows4019(t, eng, "MATCH (n:N) WHERE n.i % 4 < 2 SET n:Y", nil)
	pairs := make([]any, rels)
	for i := range pairs {
		pairs[i] = []any{int64(r.IntN(nodes)), int64(r.IntN(nodes))}
	}
	rows4019(t, eng, "UNWIND $p AS p MATCH (a:N {i: p[0]}), (b:N {i: p[1]}) CREATE (a)-[:R]->(b)", map[string]any{"p": pairs})
	old, err := eng.BeginReadTx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Rollback() }()
	queries := []string{
		"MATCH (:N)-[r:R]->(:X) RETURN count(r)",
		"MATCH (:N)-[r:R]->(:X:Y) RETURN count(r)",
		"MATCH (:X)-[r]->(b:Y) RETURN b.i, count(*) ORDER BY b.i",
		"MATCH (:N)-[r:R]->(:Never) RETURN count(r)",
		"MATCH (:N)<-[r:R]-(:X) RETURN count(r)",
		"MATCH (a:Y)-[r:R]-(b:X) RETURN count(r)",
	}
	first := make([][]string, len(queries))
	read := func(q string) []string {
		res, err := old.ExecAny(q, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Close() }()
		var out []string
		for res.Next() {
			row := ""
			for i := range res.Columns() {
				row += fmt.Sprintf("%v|", res.ValueAt(i))
			}
			out = append(out, row)
		}
		if err := res.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	pushed := ExpandDstLabelPushCount()
	for round := range 3 {
		for i, q := range queries {
			got, want := rows4019(t, eng, q, nil), rows4019(t, plain, q, nil)
			if !slices.Equal(got, want) {
				t.Fatalf("round %d: %s\n got %v\nwant %v", round, q, got, want)
			}
			if round == 0 {
				first[i] = got
			}
			if got := read(q); !slices.Equal(got, first[i]) {
				t.Fatalf("round %d, old snapshot: %s\n got %v\nwant %v", round, q, got, first[i])
			}
		}
		// Labels that change between two statements, under the old reader.
		rows4019(t, eng, fmt.Sprintf("MATCH (n:N) WHERE n.i %% %d = 1 SET n:X REMOVE n:Y", 5+round), nil)
		rows4019(t, eng, fmt.Sprintf("MATCH (n:N) WHERE n.i %% %d = 2 REMOVE n:X SET n:Y", 5+round), nil)
	}
	if ExpandDstLabelPushCount() == pushed {
		t.Fatal("no label was tested in an expansion")
	}
	// A statement that writes labels and then follows relationships sees its own writes.
	got := rows4019(t, eng, "MATCH (n:N) SET n:Z WITH count(n) AS c MATCH (:N)-[r:R]->(:Z) RETURN c, count(r)", nil)
	if want := []string{fmt.Sprintf("%d|%d|", nodes, rels)}; !slices.Equal(got, want) {
		t.Errorf("after its own writes: %v, want %v", got, want)
	}

	// Each node is read once.
	pager := g.Backend().(*paged.Graph[string, float64]).Components().Pager
	fewest := ^uint64(0)
	for range 5 {
		before := pager.Stats()
		rows4019(t, eng, queries[0], nil)
		after := pager.Stats()
		fewest = min(fewest, after.Hits+after.Faults-before.Hits-before.Faults)
	}
	env.Logf("%d pages for %d relationships", fewest, rels)
	if fewest > 2*labelMemoAfter+10*nodes {
		t.Errorf("%d pages for %d relationships between %d nodes", fewest, rels, nodes)
	}
}

func TestLabelMemoConcurrent_4019(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	eng := NewEngine(g)
	t.Cleanup(func() { _ = eng.Close() })
	rows4019(t, eng, "UNWIND range(0, 299) AS i CREATE (n:N)", nil)
	rows4019(t, eng, "MATCH (n:N) WHERE id(n) % 3 = 0 SET n:X", nil)
	s := g.BeginRead()
	defer g.EndRead(s)
	ps := g.ReadAt(s).Paged().(exec.PagedSource)
	m := &nodeLabelMemo{ps: ps, labels: []string{"N", "X"}}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for i := range uint64(6000) {
				id := i % 400
				if got, want := m.holds(id), m.read(id); got != want {
					t.Errorf("node %d: %v, want %v", id, got, want)
					return
				}
			}
		})
	}
	wg.Wait()
	if m.tests <= labelMemoAfter || len(m.chunks) == 0 {
		t.Error("the memo remembered nothing")
	}
	if m.holds(labelMemoMaxID+1) || len(m.chunks) > labelMemoMaxID/labelMemoChunkIDs {
		t.Error("an id above the bound")
	}
}
