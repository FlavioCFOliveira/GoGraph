package kernelconf

import (
	"context"
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Store is the store type the suite reads: string user keys, int64 weights.
type Store = storetest.Store[string, int64]

// Factory returns a fresh, empty store for one contract test, opened by
// storetest.Open on the subtest's t and Env with opts appended to the
// implementation's own options (the snapshots row passes
// storetest.WithModel). The suite closes it.
type Factory func(t *testing.T, env *testfw.Env, opts ...storetest.Option) *Store

// Workload sizes: the base step counts of the two workload phases (scaled by
// testfw.AtLeast) and the number of pinned snapshots. They are the smallest
// that still give every cursor kind inline and multi-type adjacency, deleted
// entities and several versions to check.
const (
	setupSteps   = 12
	pinnedSteps  = 24
	pinnedChunks = 4
	maxOps       = 8
	timeout      = 2 * time.Minute
)

// Run runs the kernel cursor conformance suite against the stores factory
// returns, one subtest per contract test:
//
//   - snapshots: a workload whose committed chunks are each pinned as a read
//     snapshot; after the last commit every snapshot is checked against its
//     model version (the package documentation lists the checks);
//   - misuse: the cursor state machine (store/kernel/invariants.go) under the
//     gograph_invariants tag, the documented answers without it;
//   - exhausted-next: Next after the end of every cursor kind keeps returning
//     false.
//
// Run must be called on the test goroutine.
func Run(t *testing.T, factory Factory) {
	t.Helper()
	t.Run("snapshots", func(t *testing.T) {
		env := testfw.Begin(t)
		// The storetest epilogue's offline check (storecheck level 3) reports,
		// in about half the runs, a token-index bit no version justifies after
		// this workload: a product or checker defect outside the cursors,
		// tracked as rmp #3755 (found on rmp #3654).
		testfw.AwaitsFix(t, "rmp #3755: stale token-index bit (storecheck L3) after the kernelconf workload")
		s := factory(t, env, storetest.WithModel())
		t.Cleanup(func() { closeStore(t, s) }) // after the row's snapshots end
		runSnapshots(t, env, s)
	})
	t.Run("misuse", func(t *testing.T) {
		env := testfw.Begin(t)
		s := factory(t, env)
		t.Cleanup(func() { closeStore(t, s) }) // after the row's snapshots end
		runMisuse(t, s)
	})
	t.Run("exhausted-next", func(t *testing.T) {
		env := testfw.Begin(t)
		s := factory(t, env)
		t.Cleanup(func() { closeStore(t, s) }) // after the row's snapshots end
		runExhausted(t, s)
	})
}

// closeStore closes s, as storetest requires of every test.
func closeStore(t *testing.T, s *Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := s.Close(ctx); err != nil {
		t.Errorf("kernelconf: close store: %v", err)
	}
}

// pinned is one read snapshot and the model version it must render.
type pinned struct {
	ps      *paged.Snapshot
	snap    mvcc.Snapshot
	version uint64
}

// runSnapshots is the snapshots row.
func runSnapshots(t *testing.T, env *testfw.Env, s *Store) {
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	r := env.Rand()
	g := s.Graph()
	d := storetest.Driver(s)
	spec := randgen.WorkloadSpec{MaxOps: maxOps, RollbackProb: 0.1, Labels: 3, RelTypes: 3, PropKeys: 3, Keys: 64, MaxValueBytes: 24}

	// Phase 1: data, then the property indexes, before any snapshot is pinned
	// (a schema change waits for every older snapshot).
	spec.Txs = testfw.AtLeast(r, setupSteps)
	if err := d.Run(ctx, randgen.Workload(r, spec)); err != nil {
		t.Fatalf("kernelconf: setup workload: %v", err)
	}
	m := s.Model()
	for i, ddl := range indexDDL(m, d.Acked()) {
		if err := d.Apply(ctx, &randgen.Tx{DDL: &randgen.DDL{Index: &ddl}}); err != nil {
			t.Fatalf("kernelconf: index %d: %v", i, err)
		}
	}

	// Phase 2: no schema change; a snapshot pinned after each chunk.
	spec.Txs = testfw.AtLeast(r, pinnedSteps)
	w := randgen.Workload(r, spec)
	var pins []pinned
	t.Cleanup(func() {
		for _, p := range pins {
			g.EndRead(p.ps)
		}
	})
	pin := func() {
		ps := g.BeginRead()
		rv, ok := g.PagedView(ps).(*paged.ReadView[string, int64])
		if !ok {
			g.EndRead(ps)
			t.Fatalf("kernelconf: PagedView is %T", g.PagedView(ps))
		}
		pins = append(pins, pinned{ps: ps, snap: rv.Snapshot(), version: d.Acked()})
	}
	pin()
	for c := range pinnedChunks {
		lo, hi := c*len(w)/pinnedChunks, (c+1)*len(w)/pinnedChunks
		// The workload's expectations assume serial application from empty:
		// a fresh generator would not continue phase 1, so phase 2 is one
		// workload cut into chunks.
		if err := d.Run(ctx, w[lo:hi]); err != nil {
			t.Fatalf("kernelconf: workload chunk %d: %v", c, err)
		}
		pin()
	}
	env.AddNote("kernelconf.snapshots=" + strconv.Itoa(len(pins)))
	for i, p := range pins {
		view, ok := m.At(p.version)
		if !ok {
			t.Fatalf("kernelconf: model has no version %d", p.version)
		}
		if !model.AssertEqual(ctx, t, m, p.version, g, p.ps) {
			t.Fatalf("kernelconf: snapshot %d (model version %d of %d) differs from the model (model.AssertEqual)", i, p.version, d.Acked())
		}
		c := newChecker(ctx, t, r, g, p.snap, view)
		c.nodeScans()
		c.traversals()
		c.labelScans()
		c.counts()
		c.seeks()
		if t.Failed() {
			t.Fatalf("kernelconf: snapshot %d (model version %d, newest %d) failed", i, p.version, d.Acked())
		}
	}
}

// indexDDL returns a property index on the most frequent (label, key) pair
// of the nodes of model version v and, when relationships hold properties,
// one on the most frequent (type, key) pair: the indexes whose range seeks
// the snapshots row checks.
func indexDDL(m *model.Graph[string, int64], v uint64) []paged.IndexSpec {
	view, _ := m.At(v)
	type pair struct{ tok, key string }
	nodes, rels := map[pair]int{}, map[pair]int{}
	for _, id := range view.NodeIDs() {
		n, _ := view.Node(id)
		for _, l := range n.Labels {
			for k := range n.Props {
				nodes[pair{l, k}]++
			}
		}
	}
	for _, id := range view.RelIDs() {
		rel, _ := view.Rel(id)
		for k := range rel.Props {
			rels[pair{rel.Type, k}]++
		}
	}
	best := func(c map[pair]int) (pair, bool) {
		var out pair
		n := 0
		for p, k := range c {
			if k > n || (k == n && (p.tok < out.tok || (p.tok == out.tok && p.key < out.key))) {
				out, n = p, k
			}
		}
		return out, n > 0
	}
	var out []paged.IndexSpec
	if p, ok := best(nodes); ok {
		out = append(out, paged.IndexSpec{Name: "kc_node", Token: p.tok, PropKey: p.key, Entity: record.SchemaNodes, Kind: 2})
	}
	if p, ok := best(rels); ok {
		out = append(out, paged.IndexSpec{Name: "kc_rel", Token: p.tok, PropKey: p.key, Entity: record.SchemaRelationships, Kind: 4})
	}
	return out
}

// checker holds one snapshot's comparison.
type checker struct {
	ctx  context.Context //nolint:containedctx // the context of one row, shared by its checks
	t    *testing.T
	r    *rand.Rand
	g    *paged.Graph[string, int64]
	k    *kernel.Kernel
	snap mvcc.Snapshot
	v    *model.View[string, int64]
}

func newChecker(ctx context.Context, t *testing.T, r *rand.Rand, g *paged.Graph[string, int64], snap mvcc.Snapshot, v *model.View[string, int64]) *checker {
	return &checker{ctx: ctx, t: t, r: r, g: g, k: g.Kernel(), snap: snap, v: v}
}

// token returns the token id of kind/name and whether it exists.
func (c *checker) token(kind record.TokenKind, name string) (uint32, bool) {
	id, ok, err := c.g.Tokens().Lookup(c.ctx, kind, name)
	if err != nil {
		c.t.Fatalf("kernelconf: token %q: %v", name, err)
	}
	return id, ok
}

// idRange draws a sub-range [from, to) of [0, hw], to = 0 meaning unbounded.
func (c *checker) idRange(hw uint64) (from, to uint64) {
	from = c.r.Uint64N(hw + 1)
	if c.r.IntN(3) == 0 {
		return from, 0
	}
	return from, from + c.r.Uint64N(hw-from+1)
}

// inRange reports whether id lies in [from, to), to = 0 unbounded.
func inRange(id, from, to uint64) bool { return id >= from && (to == 0 || id < to) }

// nodeScans checks NodeCursor scans of random id sub-ranges and Single of an
// absent id.
func (c *checker) nodeScans() {
	nc := c.k.NodeCursor()
	defer nc.Close()
	ids := c.v.NodeIDs()
	hw := c.k.NodeIDHighWater()
	for range 4 {
		from, to := c.idRange(hw)
		var want []uint64
		for _, id := range ids {
			if inRange(id, from, to) {
				want = append(want, id)
			}
		}
		var got []uint64
		nc.Scan(c.ctx, c.snap, from, to)
		for nc.Next() {
			got = append(got, nc.ID())
		}
		if err := nc.Err(); err != nil {
			c.t.Fatalf("kernelconf: NodeCursor.Scan [%d, %d): %v", from, to, err)
		}
		if !slices.Equal(got, want) {
			c.t.Errorf("kernelconf: NodeCursor.Scan [%d, %d) = %v, want %v (model ids in range, ascending)", from, to, got, want)
		}
	}
	for _, id := range []uint64{0, hw, hw + 1, c.r.Uint64N(hw + 2)} {
		_, live := c.v.Node(id)
		found, err := nc.Single(c.ctx, c.snap, id)
		if err != nil {
			c.t.Fatalf("kernelconf: NodeCursor.Single(%d): %v", id, err)
		}
		if found != live {
			c.t.Errorf("kernelconf: NodeCursor.Single(%d) = %t, want %t", id, found, live)
		}
		if found && nc.ID() != id {
			c.t.Errorf("kernelconf: NodeCursor.Single(%d) positioned on %d", id, nc.ID())
		}
	}
}

// labelScans checks LabelScanCursor scans of every model label and type over
// random id sub-ranges.
func (c *checker) labelScans() {
	lc := c.k.LabelScanCursor()
	defer lc.Close()
	labels, types := map[string][]uint64{}, map[string][]uint64{}
	for _, id := range c.v.NodeIDs() {
		n, _ := c.v.Node(id)
		for _, l := range n.Labels {
			labels[l] = append(labels[l], id)
		}
	}
	for _, id := range c.v.RelIDs() {
		rel, _ := c.v.Rel(id)
		types[rel.Type] = append(types[rel.Type], id)
	}
	check := func(what string, ids []uint64, hw uint64, init func(from, to uint64)) {
		from, to := c.idRange(hw)
		var want []uint64
		for _, id := range ids {
			if inRange(id, from, to) {
				want = append(want, id)
			}
		}
		init(from, to)
		var got []uint64
		for lc.Next() {
			got = append(got, lc.ID())
		}
		if err := lc.Err(); err != nil {
			c.t.Fatalf("kernelconf: LabelScanCursor %s [%d, %d): %v", what, from, to, err)
		}
		if !slices.Equal(got, want) {
			c.t.Errorf("kernelconf: LabelScanCursor %s [%d, %d) = %v, want %v", what, from, to, got, want)
		}
	}
	for _, l := range sortedKeys(labels) {
		tok, ok := c.token(record.TokenLabel, l)
		if !ok {
			c.t.Errorf("kernelconf: label %q of the model has no token", l)
			continue
		}
		check("label "+strconv.Quote(l), labels[l], c.k.NodeIDHighWater(), func(from, to uint64) {
			lc.InitLabel(c.ctx, c.snap, tok, from, to)
		})
	}
	for _, typ := range sortedKeys(types) {
		tok, ok := c.token(record.TokenRelType, typ)
		if !ok {
			c.t.Errorf("kernelconf: type %q of the model has no token", typ)
			continue
		}
		hw := slices.Max(types[typ]) + 1
		check("type "+strconv.Quote(typ), types[typ], hw, func(from, to uint64) {
			lc.InitRelType(c.ctx, c.snap, tok, from, to)
		})
	}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
