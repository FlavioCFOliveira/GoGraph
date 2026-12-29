package cypher_test

// index_raw_seed_test.go — rmp #2848.
//
// A secondary index is maintained by exactly one path: the engine's commit-time
// write-back (cypher/exec/index_writeback.go → index.Manager.ApplyBatch). The
// public lpg.Graph mutators write the graph directly and deliver no
// index.Change, so a node seeded through them after CREATE INDEX never reaches
// the index. Before #2848 the write succeeded, the index stayed empty, and an
// index seek returned zero rows while a label scan over the same nodes returned
// every one of them. Symmetrically, after a supported seed-then-index, a raw
// RemoveNode or DelNodeProperty left the index holding a node the scan no longer
// found.
//
// On the paged engine every raw lpg.Graph mutator is a store transaction that
// maintains every index (the old resolution, lpg.ErrIndexedRawWrite, went with
// the old engine, rmp #3532). These tests pin the property that matters: after
// raw writes on an indexed graph, the index seek and the label scan agree.
//
// Layer: short.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

const rawSeedNodes = 100

const rawSeedSeekQ = "MATCH (n:USER) WHERE n.id = $id RETURN n"

func rawSeedGraph(tb testing.TB) (*cypher.Engine, *lpg.Graph[string, float64]) {
	g := lpgtest.StringFloat64(tb)
	return cypher.NewEngine(g), g
}

func rawSeedCreateIndex(t *testing.T, eng *cypher.Engine) {
	t.Helper()
	res, err := eng.RunAny(context.Background(), "CREATE INDEX FOR (n:USER) ON (n.id)", nil)
	if err != nil {
		t.Fatalf("CREATE INDEX: %v", err)
	}
	_ = res.Close()
}

// rawSeedSupported seeds rawSeedNodes :USER nodes through the raw API on a
// graph with NO index yet — the supported ordering.
func rawSeedSupported(t *testing.T, g *lpg.Graph[string, float64]) {
	t.Helper()
	for i := range rawSeedNodes {
		k := fmt.Sprintf("u%d", i)
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode(%s): %v", k, err)
		}
		if err := g.SetNodeLabel(k, "USER"); err != nil {
			t.Fatalf("SetNodeLabel(%s): %v", k, err)
		}
		if err := g.SetNodeProperty(k, "id", lpg.StringValue(k)); err != nil {
			t.Fatalf("SetNodeProperty(%s): %v", k, err)
		}
	}
}

func rawSeedCount(t *testing.T, eng *cypher.Engine, q string, params map[string]expr.Value) int {
	t.Helper()
	res, err := eng.Run(context.Background(), q, params)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = res.Close() }()
	return len(collectRecords(t, res))
}

// rawSeedSeekAll sums the index-seek rows over every seeded id, after checking
// that the equality really is planned as an index seek.
func rawSeedSeekAll(t *testing.T, eng *cypher.Engine) int {
	t.Helper()
	plan, err := eng.Explain(rawSeedSeekQ, map[string]expr.Value{"id": expr.StringValue("u0")})
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	if !strings.Contains(plan, "NodeByIndexSeek") {
		t.Fatalf("premise: the equality must be served by an index seek; plan:\n%s", plan)
	}
	seek := 0
	for i := range rawSeedNodes {
		seek += rawSeedCount(t, eng, rawSeedSeekQ, map[string]expr.Value{"id": expr.StringValue(fmt.Sprintf("u%d", i))})
	}
	return seek
}

// TestRawSeedAfterIndexIsMaintained: a raw seed after CREATE INDEX is
// applied, and the index seek returns what the label scan returns.
func TestRawSeedAfterIndexIsMaintained(t *testing.T) {
	t.Parallel()
	eng, g := rawSeedGraph(t)
	rawSeedCreateIndex(t, eng)
	rawSeedSupported(t, g)

	scan := rawSeedCount(t, eng, "MATCH (n:USER) RETURN n", nil)
	if scan != rawSeedNodes {
		t.Fatalf("label scan after a raw seed returned %d :USER nodes, want %d", scan, rawSeedNodes)
	}
	if seek := rawSeedSeekAll(t, eng); seek != scan {
		t.Fatalf("index seek returned %d rows, label scan %d: the raw seed bypassed index maintenance", seek, scan)
	}
}

// TestRawSeedBeforeIndexBackfills pins the supported ordering: the raw API
// populates an UNINDEXED graph, and CREATE INDEX afterwards backfills from it.
func TestRawSeedBeforeIndexBackfills(t *testing.T) {
	t.Parallel()
	eng, g := rawSeedGraph(t)
	rawSeedSupported(t, g)
	rawSeedCreateIndex(t, eng)
	if seek := rawSeedSeekAll(t, eng); seek != rawSeedNodes {
		t.Fatalf("index seek after a pre-index raw seed returned %d rows, want %d", seek, rawSeedNodes)
	}
}

// TestRawRetireAfterIndexIsMaintained covers the other direction: after a
// supported seed-then-index, the raw mutators that retire indexed state — node
// removal, label removal, property deletion — are applied with index
// maintenance, so the seek still agrees with the scan.
func TestRawRetireAfterIndexIsMaintained(t *testing.T) {
	t.Parallel()
	eng, g := rawSeedGraph(t)
	rawSeedSupported(t, g)
	rawSeedCreateIndex(t, eng)

	if err := g.RemoveNode("u0"); err != nil {
		t.Fatalf("RemoveNode: %v", err)
	}
	if err := g.RemoveNodeLabel("u1", "USER"); err != nil {
		t.Fatalf("RemoveNodeLabel: %v", err)
	}
	if err := g.DelNodeProperty("u2", "id"); err != nil {
		t.Fatalf("DelNodeProperty: %v", err)
	}
	const retired = 3

	scan := rawSeedCount(t, eng, "MATCH (n:USER) WHERE n.id IS NOT NULL RETURN n", nil)
	if scan != rawSeedNodes-retired {
		t.Fatalf("label scan returned %d :USER nodes with an id after raw retirements, want %d",
			scan, rawSeedNodes-retired)
	}
	if seek := rawSeedSeekAll(t, eng); seek != scan {
		t.Fatalf("index seek returned %d rows, label scan %d, after raw retirements on an indexed graph", seek, scan)
	}

	// The engine's own write path is unaffected: it maintains the index.
	res, err := eng.RunAny(context.Background(), "MATCH (n:USER {id: 'u3'}) DETACH DELETE n", nil)
	if err != nil {
		t.Fatalf("DETACH DELETE through the engine on an indexed graph: %v", err)
	}
	_ = res.Close()
	if seek := rawSeedSeekAll(t, eng); seek != rawSeedNodes-retired-1 {
		t.Fatalf("index seek after an engine DETACH DELETE returned %d rows, want %d", seek, rawSeedNodes-retired-1)
	}
}
