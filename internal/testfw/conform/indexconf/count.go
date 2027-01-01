package indexconf

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// CountsStore is the surface of the durable count store (count.Counts) the
// suite drives: the publication protocol and the snapshot read.
type CountsStore interface {
	Prepare(td *count.TxDeltas) error
	Apply(stream int, commitTS uint64, td *count.TxDeltas)
	Abandon(td *count.TxDeltas)
	Count(ctx context.Context, k count.Key, snapshotTS uint64, own *count.TxDeltas) (int64, bool, error)
}

// CountsFactory returns a fresh, empty durable count store owned by t.
type CountsFactory func(t *testing.T, env *testfw.Env) CountsStore

// cgraph is the count model: nodes with a label set fixed at creation, and
// typed relationships.
type cgraph struct {
	nodes map[uint64]uint8
	edges map[uint64]cedge
	next  uint64
}

type cedge struct {
	src, dst uint64
	rt       uint32
}

func newCGraph() *cgraph { return &cgraph{nodes: map[uint64]uint8{}, edges: map[uint64]cedge{}} }

func (g *cgraph) clone() *cgraph {
	return &cgraph{nodes: maps.Clone(g.nodes), edges: maps.Clone(g.edges), next: g.next}
}

func has(labels uint8, l uint32) bool { return labels&(1<<l) != 0 }

// step applies one random mutation and describes it.
func (g *cgraph) step(r *rand.Rand) string {
	ids := slices.Sorted(maps.Keys(g.nodes))
	switch k := r.IntN(10); {
	case len(ids) < 2 || k < 3:
		g.next++
		var ls uint8
		for _, l := range allLabels() {
			if r.IntN(2) == 0 {
				ls |= 1 << l
			}
		}
		g.nodes[g.next] = ls
		return fmt.Sprintf("CreateNode(%d, labels=%03b)", g.next, ls>>1)
	case k < 7:
		g.next++
		e := cedge{src: testfw.Pick(r, ids), dst: testfw.Pick(r, ids), rt: testfw.Pick(r, []uint32{typeR, typeS})}
		g.edges[g.next] = e
		return fmt.Sprintf("CreateEdge(%d: %d-[%d]->%d)", g.next, e.src, e.rt, e.dst)
	case k < 9 && len(g.edges) > 0:
		id := testfw.Pick(r, slices.Sorted(maps.Keys(g.edges)))
		delete(g.edges, id)
		return fmt.Sprintf("DeleteEdge(%d)", id)
	default:
		id := testfw.Pick(r, ids)
		for eid, e := range g.edges {
			if e.src == id || e.dst == id {
				delete(g.edges, eid)
			}
		}
		delete(g.nodes, id)
		return fmt.Sprintf("DetachDeleteNode(%d)", id)
	}
}

// countKeys lists every counter the suite checks.
func countKeys() []count.Key {
	ks := make([]count.Key, 0, 8)
	ks = append(ks, count.NodesKey(), count.EdgesKey(count.AnyType))
	for _, rt := range []uint32{typeR, typeS} {
		ks = append(ks, count.EdgesKey(rt))
	}
	for _, l := range allLabels() {
		ks = append(ks, count.NodesByLabelKey(l))
	}
	return ks
}

// recount evaluates every counter of countKeys over g from its definition.
func (g *cgraph) recount() map[count.Key]int64 {
	c := map[count.Key]int64{}
	for _, ls := range g.nodes {
		c[count.NodesKey()]++
		for _, l := range allLabels() {
			if has(ls, l) {
				c[count.NodesByLabelKey(l)]++
			}
		}
	}
	for _, e := range g.edges {
		c[count.EdgesKey(count.AnyType)]++
		c[count.EdgesKey(e.rt)]++
	}
	return c
}

// dkey is a D cell of the in-memory store.
type dkey struct {
	label, rt uint32
	dir       count.Direction
}

// recountPairs evaluates the D cells and the T cells (start label, type, end label), which
// only the in-memory store keeps, over g from their definition.
func (g *cgraph) recountPairs() (d map[dkey]int64, t map[[3]uint32]int64) {
	d, t = map[dkey]int64{}, map[[3]uint32]int64{}
	for _, e := range g.edges {
		sl, dl := g.nodes[e.src], g.nodes[e.dst]
		for _, l := range allLabels() {
			if has(sl, l) {
				d[dkey{l, e.rt, count.Out}]++
			}
			if has(dl, l) {
				d[dkey{l, e.rt, count.In}]++
			}
			for _, b := range allLabels() {
				if has(sl, l) && has(dl, b) {
					t[[3]uint32{l, e.rt, b}]++
				}
			}
		}
	}
	return d, t
}

// RunCounts runs the durable count-store contract: a transaction's deltas
// (the recount difference of its mutations) are visible to its own reads
// through TxDeltas, invisible to every snapshot until Apply at its commit,
// and never visible when it aborts (Abandon after Prepare, or never
// prepared); every counter read at every committed snapshot equals a recount
// of the model at that snapshot; concurrent readers at a fixed commit agree
// (stress.SameAsSerial); and concurrent publishers on hot counters lose no
// delta.
func RunCounts(t *testing.T, factory CountsFactory) {
	t.Helper()
	t.Run("snapshots", func(t *testing.T) {
		env := testfw.Begin(t)
		r := env.Rand()
		c := factory(t, env)
		ctx := context.Background()
		g := newCGraph()
		hist := []map[count.Key]int64{{}}
		var ts uint64 // the last commit timestamp; hist[ts] is its recount
		var h history
		read := func(k count.Key, s uint64, own *count.TxDeltas) int64 {
			n, ok, err := c.Count(ctx, k, s, own)
			if err != nil || !ok {
				t.Fatalf("indexconf: Count(%v, %d) = (%d, %v, %v), want an exact count\n%s", k, s, n, ok, err, &h)
			}
			return n
		}
		for range testfw.AtLeast(r, maintainTxs) {
			local := g.clone()
			var td count.TxDeltas
			ops := 1 + r.IntN(maxTxOps)
			descs := make([]string, 0, ops)
			for range ops {
				before := local.recount()
				descs = append(descs, local.step(r))
				after := local.recount()
				for _, k := range countKeys() {
					if d := after[k] - before[k]; d != 0 {
						td.Add(k, d)
					}
				}
			}
			own := local.recount()
			for _, k := range countKeys() {
				if got := read(k, ts, &td); got != own[k] {
					t.Fatalf("indexconf: Count(%v, %d, own) = %d, want %d: committed plus the transaction's own deltas\n%s", k, ts, got, own[k], &h)
				}
				if got := read(k, ts, nil); got != hist[ts][k] {
					t.Fatalf("indexconf: Count(%v, %d) = %d before the commit, want %d: uncommitted deltas leaked\n%s", k, ts, got, hist[ts][k], &h)
				}
			}
			switch r.IntN(5) {
			case 0: // abort after Prepare
				if err := c.Prepare(&td); err != nil {
					t.Fatalf("indexconf: Prepare: %v", err)
				}
				c.Abandon(&td)
				h.lines = append(h.lines, fmt.Sprintf("  aborted after Prepare: %v", descs))
			case 1: // abort before Prepare
				h.lines = append(h.lines, fmt.Sprintf("  aborted before Prepare: %v", descs))
			default:
				if err := c.Prepare(&td); err != nil {
					t.Fatalf("indexconf: Prepare: %v", err)
				}
				c.Apply(r.IntN(8), ts+1, &td)
				g = local
				hist = append(hist, own)
				ts++
				h.lines = append(h.lines, fmt.Sprintf("  commit %d: %v", ts+1, descs))
			}
			if len(h.lines) > tailOps {
				h.lines = h.lines[len(h.lines)-tailOps:]
			}
			for range 3 {
				s := r.Uint64N(ts + 1)
				for _, k := range countKeys() {
					if got := read(k, s, nil); got != hist[s][k] {
						t.Fatalf("indexconf: Count(%v, snapshot %d) = %d, want %d (recount at that snapshot)\n%s", k, s, got, hist[s][k], &h)
					}
				}
			}
		}
		last := ts
		stress.SameAsSerial(t, env, stress.MaxShortLevel, func(r *rand.Rand, _ int) string {
			for range 16 {
				s := r.Uint64N(last + 1)
				for _, k := range countKeys() {
					n, ok, err := c.Count(ctx, k, s, nil)
					if err != nil || !ok || n != hist[s][k] {
						return fmt.Sprintf("Count(%v, %d) = (%d, %v, %v), want %d", k, s, n, ok, err, hist[s][k])
					}
				}
			}
			return ""
		}, func(a, b string) bool { return a == b })
	})
	t.Run("concurrent-publication", func(t *testing.T) {
		env := testfw.Begin(t)
		for _, level := range stress.Levels(env) {
			c := factory(t, env)
			var ts atomic.Uint64
			const perWorker = 50
			hot := []count.Key{count.NodesKey(), count.EdgesKey(typeR)}
			stress.Run(t, env, stress.Config{
				Levels: []int{level},
				Ops:    level * perWorker,
				Workers: []stress.Worker{func(_ context.Context, gr *stress.Goroutine) error {
					for range gr.Ops {
						var td count.TxDeltas
						td.Add(hot[0], 1)
						td.Add(hot[1], 2)
						td.Add(hot[1], -1)
						if err := c.Prepare(&td); err != nil {
							return fmt.Errorf("count store refused Prepare: %w", err)
						}
						c.Apply(gr.Index, ts.Add(1), &td)
					}
					return nil
				}},
			})
			if t.Failed() {
				return
			}
			want := int64(level * perWorker)
			for _, k := range hot {
				n, ok, err := c.Count(context.Background(), k, ts.Load(), nil)
				if err != nil || !ok || n != want {
					t.Fatalf("indexconf: after %d concurrent commits at level %d, Count(%v) = (%d, %v, %v), want %d: a delta was lost", want, level, k, n, ok, err, want)
				}
			}
		}
	})
}

// CountStore is the surface of the in-memory relationship count store
// (count.Store) the suite drives.
type CountStore interface {
	Apply(d count.Delta)
	CountE(rt uint32) int64
	CountD(label, rt uint32, dir count.Direction) int64
	CountT(a, rt, b uint32) int64
	Snapshot() count.Snapshot
}

// CountStoreFactory returns a fresh, empty in-memory count store.
type CountStoreFactory func() CountStore

// RunCountStore runs the in-memory count-store contract: E, D and T counters
// fed by the buffered Delta values of committed transactions (aborted
// transactions apply nothing) equal a recount of the model after every
// commit, through the point reads and through Snapshot, which lists exactly
// the non-zero cells.
func RunCountStore(t *testing.T, factory CountStoreFactory) {
	t.Helper()
	t.Run("recount", func(t *testing.T) {
		env := testfw.Begin(t)
		r := env.Rand()
		s := factory()
		g := newCGraph()
		var h history
		for i := range testfw.AtLeast(r, maintainTxs) {
			local := g.clone()
			ops := 1 + r.IntN(maxTxOps)
			buf := make([]count.Delta, 0, 8*ops)
			descs := make([]string, 0, ops)
			for range ops {
				before := local.clone()
				descs = append(descs, local.step(r))
				buf = append(buf, edgeDeltas(before, local)...)
			}
			if r.IntN(5) == 0 {
				h.lines = append(h.lines, fmt.Sprintf("  aborted: %v", descs))
			} else {
				for _, d := range buf {
					s.Apply(d)
				}
				g = local
				h.lines = append(h.lines, fmt.Sprintf("  commit %d: %v", i, descs))
			}
			if len(h.lines) > tailOps {
				h.lines = h.lines[len(h.lines)-tailOps:]
			}
			if err := checkCountStore(s, g); err != nil {
				t.Fatalf("indexconf: count.Store after transaction %d: %v\n%s", i, err, &h)
			}
		}
	})
}

// edgeDeltas returns the Delta values of the relationships created and
// removed between before and after; node labels never change.
func edgeDeltas(before, after *cgraph) []count.Delta {
	var ds []count.Delta
	emit := func(e cedge, labels map[uint64]uint8, sign int64) {
		ds = append(ds, count.EDelta(e.rt, sign))
		sl, dl := labels[e.src], labels[e.dst]
		for _, l := range allLabels() {
			if has(sl, l) {
				ds = append(ds, count.DDelta(l, e.rt, count.Out, sign))
			}
			if has(dl, l) {
				ds = append(ds, count.DDelta(l, e.rt, count.In, sign))
			}
			for _, b := range allLabels() {
				if has(sl, l) && has(dl, b) {
					ds = append(ds, count.TDelta(l, e.rt, b, sign))
				}
			}
		}
	}
	for id, e := range after.edges {
		if _, ok := before.edges[id]; !ok {
			emit(e, after.nodes, 1)
		}
	}
	for id, e := range before.edges {
		if _, ok := after.edges[id]; !ok {
			emit(e, before.nodes, -1)
		}
	}
	return ds
}

func checkCountStore(s CountStore, g *cgraph) error {
	rc := g.recount()
	wantD, wantT := g.recountPairs()
	snap := s.Snapshot()
	var e, cells int
	for _, rt := range []uint32{typeR, typeS} {
		want := rc[count.EdgesKey(rt)]
		if got := s.CountE(rt); got != want {
			return fmt.Errorf("CountE(%d) = %d, want %d", rt, got, want)
		}
		if snap.E[rt] != want {
			return fmt.Errorf("Snapshot().E[%d] = %d, want %d", rt, snap.E[rt], want)
		}
		if want != 0 {
			e++
		}
		for _, l := range allLabels() {
			dk := uint64(l)<<32 | uint64(rt)
			for _, d := range []struct {
				dir  count.Direction
				snap map[uint64]int64
			}{{count.Out, snap.DOut}, {count.In, snap.DIn}} {
				want := wantD[dkey{l, rt, d.dir}]
				if got := s.CountD(l, rt, d.dir); got != want {
					return fmt.Errorf("CountD(%d, %d, dir %d) = %d, want %d", l, rt, d.dir, got, want)
				}
				if d.snap[dk] != want {
					return fmt.Errorf("Snapshot() D[%d, %d, dir %d] = %d, want %d", l, rt, d.dir, d.snap[dk], want)
				}
				if want != 0 {
					cells++
				}
			}
			for _, b := range allLabels() {
				want := wantT[[3]uint32{l, rt, b}]
				if got := s.CountT(l, rt, b); got != want {
					return fmt.Errorf("CountT(%d, %d, %d) = %d, want %d", l, rt, b, got, want)
				}
				if snap.T[[3]uint32{l, rt, b}] != want {
					return fmt.Errorf("Snapshot().T[%d %d %d] = %d, want %d", l, rt, b, snap.T[[3]uint32{l, rt, b}], want)
				}
				if want != 0 {
					cells++
				}
			}
		}
	}
	if got := len(snap.E); got != e {
		return fmt.Errorf("Snapshot() lists %d E cells, want the %d non-zero ones", got, e)
	}
	if got := len(snap.DOut) + len(snap.DIn) + len(snap.T); got != cells {
		return fmt.Errorf("Snapshot() lists %d D and T cells, want the %d non-zero ones", got, cells)
	}
	return nil
}
