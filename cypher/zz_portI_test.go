package cypher_test

// zz_portI_test.go — helpers shared by the external test files ported to the
// paged engine in lane I of rmp #3532. Every identifier carries the portI
// prefix.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// portIWalk calls visit for every keyed node of g at its newest committed
// state, in ascending node-id order, until visit returns false. It replaces
// the old engine's Mapper().Walk. The nodes are collected before visit runs,
// so visit may read g.
func portIWalk(tb testing.TB, g *lpg.Graph[string, float64], visit func(id graph.NodeID, key string) bool) {
	tb.Helper()
	type node struct {
		id  graph.NodeID
		key string
	}
	v, err := g.View(context.Background())
	if err != nil {
		tb.Fatalf("lpg.Graph.View: %v", err)
	}
	var nodes []node
	for id, k := range v.Nodes(context.Background()) {
		nodes = append(nodes, node{id, k})
	}
	err = v.Err()
	v.Close()
	if err != nil {
		tb.Fatalf("graph.View.Nodes: %v", err)
	}
	for _, n := range nodes {
		if !visit(n.id, n.key) {
			return
		}
	}
}

// portIOpenTemp opens a fresh paged store in a temporary directory, with the
// seeded fsync latency sl when it is not nil, and the engine over it; both are
// closed when the test ends. It replaces the old engine's WAL-backed wiring
// (wal.Open + txn.NewStoreWithOptions + cypher.NewEngineWithStore).
func portIOpenTemp(tb testing.TB, sl *wal.SyncLatency) (*store.Opened[string, float64], *cypher.Engine) {
	tb.Helper()
	opts := portDOptions()
	opts.SyncLatency = sl
	o, err := store.OpenCtx(context.Background(), filepath.Join(tb.TempDir(), "store"), opts)
	if err != nil {
		tb.Fatalf("store.OpenCtx: %v", err)
	}
	eng := cypher.NewEngineWithOpened(o)
	portDCloser(tb, o, eng)
	return o, eng
}

// portIPaged returns g's paged engine, failing tb when g is backed by another.
func portIPaged(tb testing.TB, g *lpg.Graph[string, float64]) *paged.Graph[string, float64] {
	tb.Helper()
	pg, ok := g.Backend().(*paged.Graph[string, float64])
	if !ok {
		tb.Fatalf("backend is %T, want *paged.Graph[string, float64]", g.Backend())
	}
	return pg
}

// portIActiveSnapshots returns the number of read snapshots registered in g's
// reader horizon: the paged counterpart of the old engine's
// MVCCStats().ActiveSnapshots.
func portIActiveSnapshots(tb testing.TB, g *lpg.Graph[string, float64]) int {
	tb.Helper()
	return portIPaged(tb, g).Components().Horizon.Active()
}

// portIStore is a durable paged store in a directory of its own, with the
// engine over it, that a test can close and reopen to read what recovery
// returns. It replaces the old engine's wal.Writer + recovery.Open pairs.
type portIStore struct {
	tb    testing.TB
	dir   string
	opts  store.Options[string, float64]
	o     *store.Opened[string, float64]
	eng   *cypher.Engine
	close func()
}

// portINewStore opens a fresh durable paged store with opts (portDOptions when
// opts.Codec is nil); it is closed when the test ends.
func portINewStore(tb testing.TB, opts store.Options[string, float64]) *portIStore {
	tb.Helper()
	if opts.Codec == nil {
		sl := opts.SyncLatency
		opts = portDOptions()
		opts.SyncLatency = sl
	}
	s := &portIStore{tb: tb, dir: filepath.Join(tb.TempDir(), "store"), opts: opts}
	s.open()
	return s
}

func (s *portIStore) open() {
	s.tb.Helper()
	o, err := store.OpenCtx(context.Background(), s.dir, s.opts)
	if err != nil {
		s.tb.Fatalf("store.OpenCtx(%s): %v", s.dir, err)
	}
	s.o, s.eng = o, cypher.NewEngineWithOpened(o)
	s.close = portDCloser(s.tb, s.o, s.eng)
}

// Graph returns the graph of the store as currently open.
func (s *portIStore) Graph() *lpg.Graph[string, float64] { return s.o.Graph() }

// Close closes the engine and the store; a later Reopen recovers the store.
func (s *portIStore) Close() { s.close() }

// Reopen closes the store (when still open) and opens it again, so its graph
// and engine are what recovery returned.
func (s *portIStore) Reopen() {
	s.tb.Helper()
	s.close()
	s.open()
}

// portIHandles returns the relationship handles from the node keyed src to the
// node keyed dst at g's newest committed state, one per parallel
// relationship. It replaces the old engine's WalkEdgeHandles walk.
func portIHandles(tb testing.TB, g *lpg.Graph[string, float64], src, dst string) []uint64 {
	tb.Helper()
	p := lpgtest.Project(tb, g)
	srcID, ok1 := p.Lookup(src)
	dstID, ok2 := p.Lookup(dst)
	if !ok1 || !ok2 {
		return nil
	}
	r, ok := p.CSR.NeighbourRange(srcID)
	if !ok {
		return nil
	}
	edges, handles := p.CSR.EdgesSlice(), p.CSR.HandlesSlice()
	var out []uint64
	for pos := r.Start; pos < r.End; pos++ {
		if edges[pos] == dstID && handles != nil {
			out = append(out, handles[pos])
		}
	}
	return out
}

// portIEdgeWeight returns the weight of the first relationship from the node
// keyed src to the node keyed dst at g's newest committed state.
func portIEdgeWeight(tb testing.TB, g *lpg.Graph[string, float64], src, dst string) (float64, bool) {
	tb.Helper()
	for k, w := range lpgtest.Project(tb, g).Neighbours(src) {
		if k == dst {
			return w, true
		}
	}
	return 0, false
}

// portILabelled returns the keys of g's nodes that carry label at g's newest
// committed state, in ascending node-id order. It replaces the old engine's
// Registry().Lookup + NodeIndex().Intersect label-index read.
func portILabelled(tb testing.TB, g *lpg.Graph[string, float64], label string) []string {
	tb.Helper()
	var keys []string
	portIWalk(tb, g, func(_ graph.NodeID, k string) bool {
		if g.HasNodeLabel(k, label) {
			keys = append(keys, k)
		}
		return true
	})
	return keys
}

// portIExec runs q as one autocommit statement and drains it, failing tb on
// any error of the run, the drain or the commit.
func portIExec(tb testing.TB, eng *cypher.Engine, q string) {
	tb.Helper()
	res, err := eng.RunAny(context.Background(), q, nil)
	if err != nil {
		tb.Fatalf("%s: %v", q, err)
	}
	for res.Next() {
	}
	err = res.Err()
	if cerr := res.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		tb.Fatalf("%s: %v", q, err)
	}
}

// portIHasIndex reports whether eng's catalogue lists an index named name.
func portIHasIndex(eng *cypher.Engine, name string) bool {
	return slices.Contains(eng.ListIndexes(), name)
}

// portICatalogView answers the old engine's IndexManager questions through
// the engine: the index catalogue moved from lpg.Graph to the engine (DECISION
// 5758), and the paged store serves every seek.
type portICatalogView struct {
	tb  testing.TB
	eng *cypher.Engine
}

// portIIndexInfo is one catalogue entry: its kind as db.indexes() reports it
// ("" for an entry db.indexes() does not list, such as a UNIQUE backing index).
type portIIndexInfo struct{ kind string }

// Kind returns the index kind.
func (i portIIndexInfo) Kind() string { return i.kind }

// portICatalog returns the catalogue view of eng.
func portICatalog(tb testing.TB, eng *cypher.Engine) portICatalogView {
	return portICatalogView{tb: tb, eng: eng}
}

// ListIndexes returns the names in eng's catalogue.
func (c portICatalogView) ListIndexes() []string { return c.eng.ListIndexes() }

// GetIndex returns the entry named name, or an error wrapping
// index.ErrIndexNotFound when the catalogue holds none, as the in-memory
// index.Manager's GetIndex did.
func (c portICatalogView) GetIndex(name string) (portIIndexInfo, error) {
	c.tb.Helper()
	if !portIHasIndex(c.eng, name) {
		return portIIndexInfo{}, fmt.Errorf("%w: %q not in the catalogue %v", index.ErrIndexNotFound, name, c.eng.ListIndexes())
	}
	res, err := c.eng.Run(context.Background(), "CALL db.indexes() YIELD name, type RETURN name, type", nil)
	if err != nil {
		c.tb.Fatalf("db.indexes(): %v", err)
	}
	defer func() { _ = res.Close() }()
	info := portIIndexInfo{}
	for res.Next() {
		r := res.Record()
		if n, ok := r["name"].(expr.StringValue); ok && string(n) == name {
			if k, ok := r["type"].(expr.StringValue); ok {
				info.kind = string(k)
			}
		}
	}
	if err := res.Err(); err != nil {
		c.tb.Fatalf("db.indexes(): %v", err)
	}
	return info, nil
}

// DropIndex drops the index named name through the engine's DDL.
func (c portICatalogView) DropIndex(name string) error {
	res, err := c.eng.RunAny(context.Background(), "DROP INDEX "+name, nil)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	err = res.Err()
	if cerr := res.Close(); err == nil {
		err = cerr
	}
	return err
}

// portIOpenDir opens (creating or recovering) the paged store in dir and the
// engine over it, and returns them with an idempotent close that the test's
// cleanup also runs. A store directory admits one open at a time, so a caller
// that reopens dir closes first.
func portIOpenDir(tb testing.TB, dir string) (*store.Opened[string, float64], *cypher.Engine, func()) {
	tb.Helper()
	o, eng := portDOpen(tb, dir)
	return o, eng, portDCloser(tb, o, eng)
}

// portIEngineStoreCloser closes an engine and then its store, for the
// subprocess children that have no testing.TB.
type portIEngineStoreCloser struct {
	o   *store.Opened[string, float64]
	eng *cypher.Engine
}

// Close closes the engine and then the store, returning the first error.
func (c portIEngineStoreCloser) Close() error {
	return errors.Join(c.eng.Close(), c.o.Close())
}

// portIOldestSnapshotAge returns how many commit instants the oldest
// registered reader of g lags the newest visible one: the paged counterpart of
// the old engine's MVCCStats().OldestSnapshotAge (0 when no reader holds the
// horizon back).
func portIOldestSnapshotAge(tb testing.TB, g *lpg.Graph[string, float64]) uint64 {
	tb.Helper()
	c := portIPaged(tb, g).Components()
	now := c.Clock.ReadTS()
	if oldest := c.Horizon.Oldest(now); oldest < now {
		return now - oldest
	}
	return 0
}
