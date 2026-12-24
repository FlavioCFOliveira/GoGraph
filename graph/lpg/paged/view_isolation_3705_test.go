package paged_test

// view_isolation_3705_test.go — Graph.View is snapshot-isolated (task 3705).
//
// rmp #2344 removed an older lpg.Graph.View that read the newest stored values
// under a shared visibility barrier and so observed other transactions'
// uncommitted work. The current View pins a horizon-registered snapshot
// (Graph.pin). This test is the behavioural evidence that every read through
// such a view sees each concurrent multi-entity transaction wholly or not at
// all, across every method of the view and for the view's whole lifetime.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// Workload size: the smallest that still overlaps every reader with many
// commits, rollbacks and pair deletions.
const (
	viewIsoWriters      = 2
	viewIsoReaders      = 2
	viewIsoTxPerWriter  = 150
	viewIsoMinViews     = 20
	viewIsoKeySpaceSize = 1 << 20 // disjoint key range per writer
)

// TestViewSnapshotIsolation runs writers that commit or roll back
// multi-entity transactions — a pair (a, b) is created as two nodes and the
// two relationships a->b and b->a in one transaction, and deleted as all four
// in another — while View readers check, inside one view, the invariant every
// committed state satisfies: each node's only out-neighbour is its partner,
// the partner exists, HasEdge agrees, and Order and Size both equal the
// number of nodes. A view that saw part of a transaction, or that read
// different instants from different calls, breaks it.
func TestViewSnapshotIsolation(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	pg, err := paged.OpenInMemory(ctx, paged.Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()},
		&paged.Options{PageCacheBytes: 4 << 20, Streams: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := pg.Close(cctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	var (
		wg        sync.WaitGroup
		writersOn atomic.Int32
		committed atomic.Int64
		views     atomic.Int64
	)
	writersOn.Store(viewIsoWriters)
	for w := range viewIsoWriters {
		r := env.Fork()
		wg.Go(func() {
			defer writersOn.Add(-1)
			if err := viewIsoWriter(ctx, pg, r, w*viewIsoKeySpaceSize, &committed); err != nil {
				t.Errorf("writer %d: %v", w, err)
			}
		})
	}
	for rd := range viewIsoReaders {
		r := env.Fork()
		wg.Go(func() {
			for writersOn.Load() > 0 {
				if err := viewIsoCheck(ctx, pg, r); err != nil {
					t.Errorf("reader %d: %v", rd, err)
					return
				}
				views.Add(1)
			}
		})
	}
	wg.Wait()
	t.Logf("%d transactions committed, %d views checked", committed.Load(), views.Load())

	// Non-vacuity: the readers checked many views while writes were landing.
	if c := committed.Load(); c < viewIsoWriters*viewIsoTxPerWriter/2 {
		t.Errorf("only %d transactions committed; the run did not exercise concurrent commits", c)
	}
	if v := views.Load(); v < viewIsoMinViews {
		t.Errorf("only %d views checked, want at least %d", v, viewIsoMinViews)
	}
}

// viewIsoWriter runs viewIsoTxPerWriter transactions over its own keys from
// base: create a pair (committed, or rolled back one time in five) or delete
// a live pair. Keys are never reused, so a rolled-back pair must never be
// seen. Every commit is awaited visible before the next transaction begins
// ([viewIsoCommit]).
func viewIsoWriter(ctx context.Context, pg *paged.Graph[int, int64], r *rand.Rand, base int, committed *atomic.Int64) error {
	type pair struct{ a, b uint64 }
	var live []pair
	next := base
	for range viewIsoTxPerWriter {
		tx, err := pg.Begin(ctx)
		if err != nil {
			return err
		}
		if len(live) > 0 && r.IntN(3) == 0 {
			i := r.IntN(len(live))
			p := live[i]
			if err := tx.DetachDeleteNode(ctx, p.a); err != nil {
				return rollbackWith(ctx, tx, err)
			}
			runtime.Gosched() // widen the window between the transaction's writes
			if err := tx.DetachDeleteNode(ctx, p.b); err != nil {
				return rollbackWith(ctx, tx, err)
			}
			if err := viewIsoCommit(ctx, pg, tx); err != nil {
				return err
			}
			live[i] = live[len(live)-1]
			live = live[:len(live)-1]
			committed.Add(1)
			continue
		}
		ka, kb := next, next+1
		next += 2
		a, _, err := tx.MergeNode(ctx, ka)
		if err != nil {
			return rollbackWith(ctx, tx, err)
		}
		b, _, err := tx.MergeNode(ctx, kb)
		if err != nil {
			return rollbackWith(ctx, tx, err)
		}
		if _, err := tx.CreateRel(ctx, a, b, "P", int64(ka), nil); err != nil {
			return rollbackWith(ctx, tx, err)
		}
		runtime.Gosched()
		if _, err := tx.CreateRel(ctx, b, a, "P", int64(kb), nil); err != nil {
			return rollbackWith(ctx, tx, err)
		}
		if r.IntN(5) == 0 {
			if err := tx.Rollback(ctx); err != nil {
				return err
			}
			continue
		}
		if err := viewIsoCommit(ctx, pg, tx); err != nil {
			return err
		}
		live = append(live, pair{a, b})
		committed.Add(1)
	}
	return nil
}

// viewIsoCommit commits tx and waits until the frontier covers its commit,
// as a client that reads its own writes must (docs/isolation-design.md §4,
// "Read-your-own-writes across transactions"; decision D577): Tx.Commit does
// not wait, so while a concurrent writer's earlier commit still holds the
// frontier back, the writer's next snapshot would precede its own commit, and
// deleting the pair it just created would be refused with
// mvcc.ErrSerializationConflict on the pair's user-key entry (task 3728).
func viewIsoCommit(ctx context.Context, pg *paged.Graph[int, int64], tx *paged.Tx[int, int64]) error {
	ts, err := tx.CommitTS(ctx)
	if err != nil {
		return err
	}
	return pg.AwaitVisible(ctx, ts)
}

// rollbackWith rolls tx back and returns cause, joined with a rollback error.
func rollbackWith(ctx context.Context, tx *paged.Tx[int, int64], cause error) error {
	if err := tx.Rollback(ctx); err != nil {
		return fmt.Errorf("%w (rollback: %w)", cause, err)
	}
	return cause
}

// viewIsoCheck opens one view and verifies the pair invariant through every
// view method. Gosched between calls lets commits land mid-view, which a view
// that is not pinned to one instant would observe.
func viewIsoCheck(ctx context.Context, pg *paged.Graph[int, int64], r *rand.Rand) error {
	v, err := pg.View(ctx)
	if err != nil {
		return err
	}
	defer v.Close()

	nodes := map[int]graph.NodeID{}
	for id, k := range v.Nodes(ctx) {
		nodes[k] = id
	}
	if err := v.Err(); err != nil {
		return err
	}
	for k := range nodes {
		if r.IntN(4) == 0 {
			runtime.Gosched()
		}
		partner := k ^ 1
		if _, ok := nodes[partner]; !ok {
			return fmt.Errorf("node %d visible without its partner %d (partial transaction)", k, partner)
		}
		var got []int
		for nb, w := range v.Neighbours(ctx, k) {
			if w != int64(k) {
				return fmt.Errorf("edge %d->%d has weight %d, want %d", k, nb, w, k)
			}
			got = append(got, nb)
		}
		if err := v.Err(); err != nil {
			return err
		}
		if len(got) != 1 || got[0] != partner {
			return fmt.Errorf("node %d out-neighbours %v, want [%d] (partial transaction or mixed instants)", k, got, partner)
		}
		has, err := v.HasEdge(ctx, k, partner)
		if err != nil {
			return err
		}
		if !has {
			return fmt.Errorf("HasEdge(%d, %d) = false after Neighbours yielded it (mixed instants)", k, partner)
		}
	}
	runtime.Gosched()
	order, err := v.Order(ctx)
	if err != nil {
		return err
	}
	size, err := v.Size(ctx)
	if err != nil {
		return err
	}
	if n := uint64(len(nodes)); order != n || size != n {
		return fmt.Errorf("Order = %d, Size = %d, want both %d, the nodes the view's scan returned (mixed instants)", order, size, n)
	}
	return nil
}
