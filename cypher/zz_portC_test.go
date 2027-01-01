package cypher

// zz_portC_test.go — helpers shared by the tests ported to the paged engine
// (rmp #3532, lane C).

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// portCRelsFrom returns every relationship out of node key at g's newest
// committed state, read from the paged store: handle, endpoints and type.
func portCRelsFrom(t *testing.T, g *lpg.Graph[string, float64], key string) []paged.BackendRel {
	t.Helper()
	pg := pagedGraphOf(g)
	if pg == nil {
		t.Fatalf("graph backend %T is not the paged engine", g.Backend())
	}
	snap := pg.BeginRead()
	defer pg.EndRead(snap)
	v, ok := pg.PagedView(snap).(*paged.ReadView[string, float64])
	if !ok {
		t.Fatalf("PagedView %T", pg.PagedView(snap))
	}
	rels, err := v.RelsFrom(context.Background(), lpgtest.NodeID(t, g, key))
	if err != nil {
		t.Fatalf("RelsFrom(%q): %v", key, err)
	}
	return rels
}

// portCRelsTo returns every relationship into node key at snap (nil: g's
// newest committed state), read from the paged store.
func portCRelsTo(t *testing.T, g *lpg.Graph[string, float64], snap *lpg.Snapshot, key string) []paged.BackendRel {
	t.Helper()
	pg := pagedGraphOf(g)
	if pg == nil {
		t.Fatalf("graph backend %T is not the paged engine", g.Backend())
	}
	if snap == nil {
		snap = pg.BeginRead()
		defer pg.EndRead(snap)
	}
	v, ok := pg.PagedView(snap).(*paged.ReadView[string, float64])
	if !ok {
		t.Fatalf("PagedView %T", pg.PagedView(snap))
	}
	rels, err := v.RelsTo(context.Background(), lpgtest.NodeID(t, g, key))
	if err != nil {
		t.Fatalf("RelsTo(%q): %v", key, err)
	}
	return rels
}

// portCOpenedEngine returns an engine over a paged store opened on disk (the
// durable configuration: WAL and fsync on), closed at cleanup.
func portCOpenedEngine(t *testing.T) *Engine {
	t.Helper()
	o, err := store.OpenPaged(filepath.Join(t.TempDir(), "db"),
		store.Options[string, float64]{Codec: txn.NewStringCodec()}, &paged.Options{})
	if err != nil {
		t.Fatalf("store.OpenPaged: %v", err)
	}
	t.Cleanup(func() {
		if err := o.CloseCtx(context.Background()); err != nil {
			t.Errorf("close paged store: %v", err)
		}
		lpgtest.ForgetCleanups(t)
	})
	return NewEngineWithOpened(o)
}

// portCActiveReaders reports how many readers g's MVCC horizon holds: the
// paged engine's count of registered snapshots.
func portCActiveReaders(g *lpg.Graph[string, float64]) int {
	return pagedGraphOf(g).Components().Horizon.Active()
}

// portCSetRetention sets g's undo retention budget in bytes; see
// undo.Retention.SetBytes (0 restores the store's undo space limit).
func portCSetRetention(g *lpg.Graph[string, float64], n int64) {
	pagedGraphOf(g).Components().Retention.SetBytes(n)
}

// portCRevoked reports how many revocable snapshots g's retention budget has
// revoked.
func portCRevoked(g *lpg.Graph[string, float64]) uint64 {
	return pagedGraphOf(g).Components().Retention.Stats().Revoked
}

// portCRetentionStats returns g's retention budget statistics.
func portCRetentionStats(g *lpg.Graph[string, float64]) undo.RetentionStats {
	return pagedGraphOf(g).Components().Retention.Stats()
}

// portCLiveUndo reports g's live undo bytes, the retained history the
// retention budget is enforced against.
func portCLiveUndo(g *lpg.Graph[string, float64]) int64 {
	return pagedGraphOf(g).Components().Retention.Stats().LiveBytes
}

// portCView returns g's read view at a snapshot taken now and released at
// cleanup: the engine reads only through a registered snapshot, and a view of
// the nil snapshot carries no paged seam.
func portCView(tb testing.TB, g *lpg.Graph[string, float64]) *lpg.ReadView[string, float64] {
	tb.Helper()
	snap := g.BeginRead()
	tb.Cleanup(func() { g.EndRead(snap) })
	return g.ReadAt(snap)
}

// portCRelHandle returns the id of the one relationship of type typ from the
// node whose property k is src to the node whose property k is dst, at g's
// newest committed state, failing t when there is not exactly one.
func portCRelHandle(t *testing.T, g *lpg.Graph[string, float64], src, dst, typ string) uint64 {
	t.Helper()
	srcID, dstID := portCNodeByK(t, g, src), portCNodeByK(t, g, dst)
	proj := lpgtest.Project(t, g)
	srcKey, ok := proj.Resolve(srcID)
	if !ok {
		t.Fatalf("node %d has no key", srcID)
	}
	var out []uint64
	for _, r := range portCRelsFrom(t, g, srcKey) {
		if r.Target == dstID && r.Type == typ {
			out = append(out, r.Handle)
		}
	}
	if len(out) != 1 {
		t.Fatalf("%d relationships ({k:%q})-[:%s]->({k:%q}), want 1", len(out), src, typ, dst)
	}
	return out[0]
}

// portCNodeByK returns the id of the one node whose string property k is v.
func portCNodeByK(t *testing.T, g *lpg.Graph[string, float64], v string) graph.NodeID {
	t.Helper()
	var ids []graph.NodeID
	lpgtest.Project(t, g).Walk(func(id graph.NodeID, _ string) bool {
		if pv, ok := g.NodePropertyByID(id, "k"); ok {
			if s, isStr := pv.String(); isStr && s == v {
				ids = append(ids, id)
			}
		}
		return true
	})
	if len(ids) != 1 {
		t.Fatalf("%d nodes with k = %q, want 1", len(ids), v)
	}
	return ids[0]
}
