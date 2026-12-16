package storecsr_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func idInt64(w int64) int64        { return w }
func noWeight(int64) struct{}      { return struct{}{} }
func structToInt64(struct{}) int64 { return 0 }
func keepAll(uint64) bool          { return true }
func anyType(string) bool          { return true }

// allNodes returns the store ids of every created node.
func allNodes[W any](l *loaded[W]) []uint64 {
	out := make([]uint64, 0, len(l.ids))
	for _, id := range l.ids {
		out = append(out, id)
	}
	return out
}

// visibleMax returns the largest created node id, or -1 for an empty store.
func visibleMax[W any](l *loaded[W]) int64 {
	if len(l.ids) == 0 {
		return -1
	}
	return int64(l.maxID)
}

// buildOK runs storecsr.Build with an unbounded account and fails t on error.
func buildOK[W any](t testing.TB, src storecsr.Source[W], f storecsr.Filter) *csr.CSR[W] {
	t.Helper()
	c, err := storecsr.Build(context.Background(), src, f, newAccount(t, 0))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return c
}

// loadShape loads sh into an int64-weighted store of mode m.
func loadShape(t testing.TB, sh shapegen.Shape[int, int64], m mode) *loaded[int64] {
	t.Helper()
	lg, err := sh.Build(adjlist.Config{})
	lpgtest.Own(t, lg)
	if err != nil {
		t.Fatalf("%s: Build: %v", sh.Name(), err)
	}
	keys, edges := shapeContent(t, lg)
	return load(t, m, keys, edges, idInt64)
}

// pairRun is one arc of a run, in store ids, for the old-engine comparison.
type pairRun struct {
	dst uint64
	w   int64
}

// compareOld proves that c, the store projection, holds per node the same
// multiset of (neighbour, weight) as old, the adjacency-list projection
// (csr.BuildFromAdjList) of the same shape, mapping its node ids to store ids
// through the shape keys.
func compareOld[W any](t *testing.T, old *csr.CSR[int64], m *graph.Mapper[int], l *loaded[W], c *csr.CSR[W], weights bool, wOf func(W) int64) {
	t.Helper()
	if old.Size() != c.Size() {
		t.Fatalf("Size: store %d, old engine %d", c.Size(), old.Size())
	}
	if old.Order() != c.Order() {
		t.Fatalf("Order: store %d, old engine %d", c.Order(), old.Order())
	}
	for oid := graph.NodeID(0); oid < old.MaxNodeID(); oid++ {
		k, ok := m.Resolve(oid)
		if !ok {
			continue
		}
		var want, got []pairRun
		for d, w := range old.NeighboursByID(oid) {
			dk, ok := m.Resolve(d)
			if !ok {
				t.Fatalf("old neighbour %d unresolved", d)
			}
			p := pairRun{dst: l.ids[dk]}
			if weights {
				p.w = w
			}
			want = append(want, p)
		}
		for d, w := range c.NeighboursByID(graph.NodeID(l.ids[k])) {
			p := pairRun{dst: uint64(d)}
			if weights {
				p.w = wOf(w)
			}
			got = append(got, p)
		}
		byDW := func(a, b pairRun) int { return cmp.Or(cmp.Compare(a.dst, b.dst), cmp.Compare(a.w, b.w)) }
		slices.SortFunc(want, byDW)
		slices.SortFunc(got, byDW)
		if !slices.Equal(want, got) {
			t.Fatalf("key %d: store run %v, adjacency-list run %v", k, got, want)
		}
	}
}

// TestBuildParityWithAdjList loads each shape into an adjacency list
// (lpgtest.ToAdjList of the shape generator's graph) and into a paged store
// and proves that storecsr.Build equals csr.BuildFromAdjList node by node
// (neighbours and weights, mapped through the shape keys), and equals the model exactly: offsets of length
// largest id + 2, runs ordered by (destination, relationship id), handles =
// relationship ids, weights decoded from the copy word or the record. Every
// weight mode is covered: D18 copy, no copy, no decoder, weightless store.
func TestBuildParityWithAdjList(t *testing.T) {
	for _, sh := range smallShapes() {
		lg, err := sh.Build(adjlist.Config{})
		lpgtest.Own(t, lg)
		if err != nil {
			t.Fatalf("%s: Build: %v", sh.Name(), err)
		}
		keys, edges := shapeContent(t, lg)
		oldAdj := lpgtest.ToAdjList(t, lg)
		old := csr.BuildFromAdjList(oldAdj)
		mapper := oldAdj.Mapper()

		for _, m := range modes {
			t.Run(sh.Name()+"/"+m.name, func(t *testing.T) {
				if m.weighted {
					l := load(t, m, keys, edges, idInt64)
					var dec storecsr.WeightDecoder[int64]
					if m.decode {
						dec = int64Decoder()
					}
					c := buildOK(t, pin(t, l.g, dec), storecsr.Filter{})
					defer c.Release()
					want := project(allNodes(l), l.arcs, visibleMax(l), keepAll, anyType, m.decode)
					checkCSR(t, c, &want, idInt64)
					compareOld(t, old, mapper, l, c, m.decode, idInt64)
					return
				}
				l := load(t, m, keys, edges, noWeight)
				c := buildOK(t, pin[struct{}](t, l.g, nil), storecsr.Filter{})
				defer c.Release()
				want := project(allNodes(l), l.arcs, visibleMax(l), keepAll, anyType, false)
				checkCSR(t, c, &want, structToInt64)
				compareOld(t, old, mapper, l, c, false, structToInt64)
			})
		}
	}
}

// filterCase is one label/type filter and its model predicate.
type filterCase struct {
	name   string
	labels []string
	types  []string
}

var filterCases = []filterCase{
	{name: "none"},
	{name: "label-even", labels: []string{labelEven}},
	{name: "label-even-or-three", labels: []string{labelEven, labelThree}},
	{name: "type-A", types: []string{typeA}},
	{name: "type-A-or-B", types: []string{typeA, typeB}},
	{name: "label-three-type-B", labels: []string{labelThree}, types: []string{typeB}},
	{name: "label-unknown", labels: []string{"Missing"}},
	{name: "type-unknown", types: []string{"Missing"}},
}

// keepFor returns the model's node predicate for fc over l.
func keepFor[W any](l *loaded[W], fc filterCase) func(uint64) bool {
	return func(id uint64) bool {
		if len(fc.labels) == 0 {
			return true
		}
		k := l.keys[id]
		for _, lb := range fc.labels {
			if (lb == labelEven && k%2 == 0) || (lb == labelThree && k%3 == 0) {
				return true
			}
		}
		return false
	}
}

// typeFor returns the model's relationship-type predicate for fc.
func typeFor(fc filterCase) func(string) bool {
	return func(typ string) bool { return len(fc.types) == 0 || slices.Contains(fc.types, typ) }
}

// filterOf returns the storecsr filter of fc in l's token ids.
func filterOf[W any](t testing.TB, l *loaded[W], fc filterCase) storecsr.Filter {
	var f storecsr.Filter
	if len(fc.labels) > 0 {
		f.Labels = tokenIDs(t, l.g, false, fc.labels...)
	}
	if len(fc.types) > 0 {
		f.Types = tokenIDs(t, l.g, true, fc.types...)
	}
	return f
}

// TestBuildFilter proves the label and type filters: a node is projected when
// it carries any listed label, a relationship when its type is listed and both
// endpoints are projected; unprojected nodes keep an empty slot; Order counts
// projected nodes; a filter matching no arc yields a nil weights column.
func TestBuildFilter(t *testing.T) {
	for _, m := range []mode{modes[0], modes[1]} {
		l := loadShape(t, shapegen.ErdosRenyiNM(40, 160, 11), m)
		for _, fc := range filterCases {
			t.Run(m.name+"/"+fc.name, func(t *testing.T) {
				c := buildOK(t, pin(t, l.g, int64Decoder()), filterOf(t, l, fc))
				defer c.Release()
				want := project(allNodes(l), l.arcs, visibleMax(l), keepFor(l, fc), typeFor(fc), true)
				checkCSR(t, c, &want, idInt64)
			})
		}
	}
}

// TestBuildVertexCount proves the vertex-count rule: the offsets array spans
// the largest node id visible at the snapshot plus two, not the allocator
// high-water, so deleting the highest ids shrinks it; a store with no node, or
// whose every node is deleted, projects one offset. The backing stays charged
// at its high-water size until Release.
func TestBuildVertexCount(t *testing.T) {
	ctx := context.Background()
	m := modes[0]

	t.Run("empty", func(t *testing.T) {
		g := openStore[int64](t, m)
		acct := newAccount(t, 0)
		c, err := storecsr.Build(ctx, pin(t, g, int64Decoder()), storecsr.Filter{}, acct)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		if got := c.VerticesSlice(); !slices.Equal(got, []uint64{0}) {
			t.Fatalf("vertices = %v, want [0]", got)
		}
		if c.MaxNodeID() != 0 || c.Order() != 0 || c.Size() != 0 || c.WeightsSlice() != nil {
			t.Fatalf("MaxNodeID %d Order %d Size %d weights %v", c.MaxNodeID(), c.Order(), c.Size(), c.WeightsSlice())
		}
		c.Release()
		if acct.Used() != 0 {
			t.Fatalf("Used after Release = %d", acct.Used())
		}
	})

	for _, tc := range []struct {
		name    string
		deleted []int // keys detach-deleted after the load
	}{
		{name: "tail-deleted", deleted: []int{4, 5}},
		{name: "hole", deleted: []int{1}},
		{name: "all-deleted", deleted: []int{0, 1, 2, 3, 4, 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys := []int{0, 1, 2, 3, 4, 5}
			edges := []shapeEdge{{0, 1, 3}, {1, 2, 4}, {2, 3, 5}, {3, 4, 6}, {4, 5, 7}, {5, 0, 8}, {0, 5, 9}}
			l := load(t, m, keys, edges, idInt64)
			hw := l.g.Kernel().NodeIDHighWater()
			err := l.g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
				for _, k := range tc.deleted {
					if err := tx.DetachDeleteNode(ctx, l.ids[k]); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				t.Fatalf("delete: %v", err)
			}
			gone := map[uint64]bool{}
			for _, k := range tc.deleted {
				gone[l.ids[k]] = true
			}
			var nodes []uint64
			vmax := int64(-1)
			for _, id := range allNodes(l) {
				if !gone[id] {
					nodes = append(nodes, id)
					vmax = max(vmax, int64(id))
				}
			}
			var arcs []arc
			for _, a := range l.arcs {
				if !gone[a.src] && !gone[a.dst] {
					arcs = append(arcs, a)
				}
			}
			acct := newAccount(t, 0)
			c, err := storecsr.Build(ctx, pin(t, l.g, int64Decoder()), storecsr.Filter{}, acct)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			want := project(nodes, arcs, vmax, keepAll, anyType, true)
			checkCSR(t, c, &want, idInt64)
			if hw2 := l.g.Kernel().NodeIDHighWater(); hw2 != hw {
				t.Fatalf("high-water moved from %d to %d", hw, hw2)
			}
			// Retained: offsets backing (hw+1 words) plus edges, handles and
			// weights per arc; the ordering scratch is released.
			wantUsed := int64(hw+1)*8 + int64(len(arcs))*24
			if len(arcs) == 0 {
				wantUsed = int64(hw+1) * 8
			}
			if got := acct.Used(); got != wantUsed {
				t.Fatalf("Used = %d, want %d", got, wantUsed)
			}
			c.Release()
			c.Release() // idempotent
			if acct.Used() != 0 {
				t.Fatalf("Used after Release = %d", acct.Used())
			}
		})
	}
}

// TestBuildBudget proves reserve-before-allocate: with the budget one byte
// below the peak need at every reservation step (label bitmap, offsets,
// columns, ordering scratch) the build returns an error wrapping
// memtrack.ErrPoolExhausted and no CSR, and the account returns to zero; at
// exactly the peak need the build succeeds, holds only the retained arrays,
// and Release returns the account to zero.
func TestBuildBudget(t *testing.T) {
	ctx := context.Background()
	// A star whose centre run (299 arcs) exceeds both ordering cutoffs, so the
	// ordering scratch is charged, plus a label filter, so the bitmap is.
	l := loadShape(t, shapegen.Star(300, true), modes[1])
	hw := l.g.Kernel().NodeIDHighWater()
	for _, fc := range []filterCase{{name: "none"}, {name: "label-even", labels: []string{labelEven}}} {
		t.Run(fc.name, func(t *testing.T) {
			src := pin(t, l.g, int64Decoder())
			f := filterOf(t, l, fc)
			try := func(limit int64) (*csr.CSR[int64], *memtrack.Account, error) {
				acct := newAccount(t, limit)
				c, err := storecsr.Build(ctx, src, f, acct)
				return c, acct, err
			}
			// Peak need: the smallest limit that succeeds (binary search).
			lo, hi := int64(1), int64(1<<24)
			for lo < hi {
				mid := (lo + hi) / 2
				c, _, err := try(mid)
				if err == nil {
					c.Release()
					hi = mid
				} else {
					lo = mid + 1
				}
			}
			need := lo
			want := project(allNodes(l), l.arcs, visibleMax(l), keepFor(l, fc), anyType, true)
			arcs := int64(len(want.edges))
			var bitmap int64
			if len(fc.labels) > 0 {
				bitmap = int64((hw+63)/64) * 8
			}
			offsets := int64(hw+1) * 8
			columns := arcs * 24
			if need <= bitmap+offsets+columns {
				t.Fatalf("peak need %d does not exceed bitmap+offsets+columns %d: ordering scratch not charged", need, bitmap+offsets+columns)
			}
			limits := []int64{bitmap + offsets - 1, bitmap + offsets + columns - 1, need - 1}
			if bitmap > 0 {
				limits = append(limits, bitmap-1)
			}
			for _, lim := range limits {
				if lim <= 0 {
					continue
				}
				c, acct, err := try(lim)
				if !errors.Is(err, memtrack.ErrPoolExhausted) {
					t.Fatalf("limit %d: err = %v, want ErrPoolExhausted", lim, err)
				}
				if c != nil {
					t.Fatalf("limit %d: partial CSR returned", lim)
				}
				if acct.Used() != 0 {
					t.Fatalf("limit %d: Used = %d after refusal, want 0", lim, acct.Used())
				}
			}
			c, acct, err := try(need)
			if err != nil {
				t.Fatalf("limit = need %d: %v", need, err)
			}
			checkCSR(t, c, &want, idInt64)
			if got := acct.Used(); got != offsets+columns {
				t.Fatalf("Used = %d, want retained %d", got, offsets+columns)
			}
			c.Release()
			if acct.Used() != 0 {
				t.Fatalf("Used after Release = %d", acct.Used())
			}
		})
	}
}

// TestBuildConfig proves the configuration errors: a nil budget or kernel
// wraps csr.ErrProjectionConfig; a cancelled ctx returns its error.
func TestBuildConfig(t *testing.T) {
	g := openStore[int64](t, modes[0])
	src := pin(t, g, int64Decoder())
	if _, err := storecsr.Build(context.Background(), src, storecsr.Filter{}, nil); !errors.Is(err, csr.ErrProjectionConfig) {
		t.Fatalf("nil budget: %v", err)
	}
	noKernel := src
	noKernel.Kernel = nil
	if _, err := storecsr.Build(context.Background(), noKernel, storecsr.Filter{}, newAccount(t, 0)); !errors.Is(err, csr.ErrProjectionConfig) {
		t.Fatalf("nil kernel: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	acct := newAccount(t, 0)
	if _, err := storecsr.Build(ctx, src, storecsr.Filter{}, acct); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx: %v", err)
	}
	if acct.Used() != 0 {
		t.Fatalf("Used = %d", acct.Used())
	}
}

// TestBuildSnapshotIsolation proves the projection reflects exactly its
// snapshot: nodes, relationships and deletions committed after the pin are
// absent from a build at the pinned snapshot and present at a newer one.
//
// In "statement-per-write" every write of the later transaction is its own
// statement, so no record is written twice at one cid. "same-statement"
// writes the new node and its relationships in one statement (as
// paged.Graph.AddEdge does), so the pinned reader must walk a version chain
// holding several versions of one record at one (commit ts, cid): the
// regression test of FINDING 5097 on task 3503 (record.chainOrder rejected
// that chain as corrupt; decision 5105 orders such versions by their undo
// records' page sequence and offset).
func TestBuildSnapshotIsolation(t *testing.T) {
	for _, perWrite := range []bool{true, false} {
		name := "same-statement"
		if perWrite {
			name = "statement-per-write"
		}
		t.Run(name, func(t *testing.T) { testSnapshotIsolation(t, perWrite) })
	}
}

func testSnapshotIsolation(t *testing.T, perWrite bool) {
	ctx := context.Background()
	l := loadShape(t, shapegen.Cycle(6, true), modes[0])
	before := pin(t, l.g, int64Decoder())
	wantBefore := project(allNodes(l), l.arcs, visibleMax(l), keepAll, anyType, true)

	var newArcs []arc
	var newIDs []uint64
	err := l.g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		next := func() {
			if perWrite {
				tx.NextStatement()
			}
		}
		newArcs, newIDs = newArcs[:0], newIDs[:0]
		a, _, err := tx.CreateKeyedNode(ctx, 100, nil, nil)
		if err != nil {
			return err
		}
		next()
		b, _, err := tx.CreateKeyedNode(ctx, 101, nil, nil)
		if err != nil {
			return err
		}
		newIDs = append(newIDs, a, b)
		for _, e := range [][2]uint64{{a, b}, {l.ids[0], l.ids[3]}, {b, l.ids[3]}} {
			next()
			rel, err := tx.CreateRel(ctx, e[0], e[1], typeA, 42, nil)
			if err != nil {
				return err
			}
			newArcs = append(newArcs, arc{src: e[0], dst: e[1], rel: rel, w: 42, typ: typeA})
		}
		next()
		return tx.DeleteRel(ctx, l.arcs[0].rel)
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}

	c := buildOK(t, before, storecsr.Filter{})
	checkCSR(t, c, &wantBefore, idInt64)
	c.Release()

	after := pin(t, l.g, int64Decoder())
	arcs := append(slices.Clone(l.arcs[1:]), newArcs...)
	nodes := append(allNodes(l), newIDs...)
	vmax := int64(slices.Max(nodes))
	c = buildOK(t, after, storecsr.Filter{})
	wantAfter := project(nodes, arcs, vmax, keepAll, anyType, true)
	checkCSR(t, c, &wantAfter, idInt64)
	c.Release()
}

// countingRevoked returns a Revoked function that reports true from its
// from-th call on (never when from is 0) and the counter of its calls.
func countingRevoked(from int64) (func() bool, *atomic.Int64) {
	var n atomic.Int64
	return func() bool {
		c := n.Add(1)
		return from > 0 && c >= from
	}, &n
}

// TestBuildRevoked proves validate-after-read: a snapshot reported revoked at
// any of the build's polls — during each scan or after the last read — makes
// Build return an error wrapping mvcc.ErrSnapshotTooOld and no CSR, with every
// reservation released.
func TestBuildRevoked(t *testing.T) {
	l := loadShape(t, shapegen.Star(40, true), modes[0])
	for _, fc := range []filterCase{{name: "none"}, {name: "label-even", labels: []string{labelEven}}} {
		t.Run(fc.name, func(t *testing.T) {
			src := pin(t, l.g, int64Decoder())
			f := filterOf(t, l, fc)
			probe, calls := countingRevoked(0)
			src.Revoked = probe
			c := buildOK(t, src, f)
			c.Release()
			polls := calls.Load()
			if polls < 2 {
				t.Fatalf("Revoked polled %d times, want one per scan plus one after the last read", polls)
			}
			for from := int64(1); from <= polls; from++ {
				rv, _ := countingRevoked(from)
				src.Revoked = rv
				acct := newAccount(t, 0)
				c, err := storecsr.Build(context.Background(), src, f, acct)
				if !errors.Is(err, mvcc.ErrSnapshotTooOld) {
					t.Fatalf("revoked at poll %d: err = %v, want ErrSnapshotTooOld", from, err)
				}
				if c != nil || acct.Used() != 0 {
					t.Fatalf("revoked at poll %d: CSR %v, Used %d", from, c != nil, acct.Used())
				}
			}
		})
	}
}

// TestBuildRevokedByRetention proves the end-to-end revocation path: a
// revocable reader whose snapshot the undo retention budget revokes builds
// nothing and gets mvcc.ErrSnapshotTooOld.
func TestBuildRevokedByRetention(t *testing.T) {
	ctx := context.Background()
	m := modes[0]
	g, err := paged.OpenInMemory(ctx, paged.Config[int, int64]{Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec()},
		&paged.Options{WeightCopy: m.copyMode, PageCacheBytes: 4 << 20, UndoRetentionBytes: 1})
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	defer func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	var a, b uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		var err error
		if a, _, err = tx.CreateKeyedNode(ctx, 1, nil, nil); err != nil {
			return err
		}
		if b, _, err = tx.CreateKeyedNode(ctx, 2, nil, nil); err != nil {
			return err
		}
		_, err = tx.CreateRel(ctx, a, b, typeA, 1, nil)
		return err
	}); err != nil {
		t.Fatalf("load: %v", err)
	}
	s := g.BeginRead()
	defer g.EndRead(s)
	g.MarkRevocable(s)
	v := g.PagedView(s).(*paged.ReadView[int, int64])
	src := storecsr.Source[int64]{Kernel: g.Kernel(), Snapshot: v.PagedSnapshot(), Decode: int64Decoder(),
		Revoked: func() bool { return g.CheckSnapshot(s) != nil }}

	deadline := time.Now().Add(10 * time.Second)
	for i := 0; g.CheckSnapshot(s) == nil; i++ {
		if time.Now().After(deadline) {
			t.Fatal("the reader was never revoked")
		}
		if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			return tx.SetNodeProperty(ctx, a, "p", lpg.Int64Value(int64(i)))
		}); err != nil {
			t.Fatalf("update %d: %v", i, err)
		}
	}
	acct := newAccount(t, 0)
	c, err := storecsr.Build(ctx, src, storecsr.Filter{}, acct)
	if !errors.Is(err, mvcc.ErrSnapshotTooOld) || c != nil || acct.Used() != 0 {
		t.Fatalf("Build after revocation: CSR %v, err %v, Used %d", c != nil, err, acct.Used())
	}
}

// errCtx is a context whose Err reports cancellation from its from-th call on.
type errCtx struct {
	context.Context //nolint:containedctx // test wrapper: it overrides Err to inject cancellation at a chosen poll

	n, from int64
}

func (c *errCtx) Err() error {
	c.n++
	if c.from > 0 && c.n >= c.from {
		return context.Canceled
	}
	return nil
}

// TestBuildCancel proves cancellation at every point the build observes it:
// whichever ctx poll first reports cancellation, Build returns
// context.Canceled and no CSR, with every reservation released.
//
// The number of polls is not fixed: page faults and optimistic-read retries
// in the cursors poll ctx too, so two builds of one snapshot may differ by a
// few polls. A build that completed without reaching poll from never observed
// the cancellation and is not a failure; a build that reached it must fail.
func TestBuildCancel(t *testing.T) {
	l := loadShape(t, shapegen.Star(40, true), modes[1])
	src := pin(t, l.g, int64Decoder())
	f := filterOf(t, l, filterCase{labels: []string{labelEven}})
	probe := &errCtx{Context: context.Background()}
	c, err := storecsr.Build(probe, src, f, newAccount(t, 0))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	c.Release()
	polls := probe.n
	if polls < 3 {
		t.Fatalf("ctx polled %d times", polls)
	}
	for from := int64(1); from <= polls; from++ {
		acct := newAccount(t, 0)
		ec := &errCtx{Context: context.Background(), from: from}
		c, err := storecsr.Build(ec, src, f, acct)
		if err == nil && ec.n < from {
			// This build made fewer polls than the probe: poll from never happened.
			c.Release()
			if acct.Used() != 0 {
				t.Fatalf("released build at poll %d: Used %d", from, acct.Used())
			}
			continue
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled at poll %d of %d (this build polled %d times): err = %v", from, polls, ec.n, err)
		}
		if c != nil || acct.Used() != 0 {
			t.Fatalf("cancelled at poll %d: CSR %v, Used %d", from, c != nil, acct.Used())
		}
	}
}

// TestBuildConcurrent runs concurrent builds at their own snapshots while a
// writer commits: every build is repeatable at its snapshot (two builds are
// equal), holds exactly the snapshot's relationship count, and every account
// returns to zero. Run under -race.
func TestBuildConcurrent(t *testing.T) {
	ctx := context.Background()
	l := loadShape(t, shapegen.ErdosRenyiNM(30, 90, 5), modes[0])
	acct := newAccount(t, 0)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var werr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			err := l.g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
				_, err := tx.CreateRel(ctx, l.ids[i%30], l.ids[(i*7)%30], typeB, int64(i), nil)
				return err
			})
			if err != nil {
				werr = err
				return
			}
		}
	}()
	const readers, rounds = 4, 5
	errs := make(chan error, readers)
	var rg sync.WaitGroup
	for r := range readers {
		rg.Add(1)
		go func() {
			defer rg.Done()
			for range rounds {
				if err := buildTwice(ctx, l.g, acct); err != nil {
					errs <- fmt.Errorf("reader %d: %w", r, err)
					return
				}
			}
		}()
	}
	rg.Wait()
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if werr != nil {
		t.Fatalf("writer: %v", werr)
	}
	if acct.Used() != 0 {
		t.Fatalf("Used = %d after every Release", acct.Used())
	}
}

// buildTwice pins a snapshot, builds it twice and compares the builds with
// each other and with the snapshot's relationship count.
func buildTwice(ctx context.Context, g *paged.Graph[int, int64], acct *memtrack.Account) error {
	s := g.BeginRead()
	defer g.EndRead(s)
	v := g.PagedView(s).(*paged.ReadView[int, int64])
	src := storecsr.Source[int64]{Kernel: g.Kernel(), Snapshot: v.PagedSnapshot(), Decode: int64Decoder()}
	c1, err := storecsr.Build(ctx, src, storecsr.Filter{}, acct)
	if err != nil {
		return err
	}
	defer c1.Release()
	c2, err := storecsr.Build(ctx, src, storecsr.Filter{}, acct)
	if err != nil {
		return err
	}
	defer c2.Release()
	if !slices.Equal(c1.VerticesSlice(), c2.VerticesSlice()) || !slices.Equal(c1.EdgesSlice(), c2.EdgesSlice()) ||
		!slices.Equal(c1.HandlesSlice(), c2.HandlesSlice()) || !slices.Equal(c1.WeightsSlice(), c2.WeightsSlice()) {
		return errors.New("two builds at one snapshot differ")
	}
	size, err := v.Size(ctx)
	if err != nil {
		return err
	}
	if size != c1.Size() {
		return fmt.Errorf("CSR size %d, snapshot holds %d relationships", c1.Size(), size)
	}
	return c1.Validate()
}

// TestReleaseConcurrent proves Release is idempotent and safe for concurrent
// use: racing calls return the reservation exactly once.
func TestReleaseConcurrent(t *testing.T) {
	l := loadShape(t, shapegen.Complete(6, true), modes[0])
	acct := newAccount(t, 0)
	c, err := storecsr.Build(context.Background(), pin(t, l.g, int64Decoder()), storecsr.Filter{}, acct)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if acct.Used() == 0 {
		t.Fatal("nothing charged")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(c.Release)
	}
	wg.Wait()
	if acct.Used() != 0 {
		t.Fatalf("Used = %d", acct.Used())
	}
}
