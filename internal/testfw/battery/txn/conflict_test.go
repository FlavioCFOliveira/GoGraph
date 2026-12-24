package txn_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// writers is the fan-out of the conflict tests: the host cap of eight.
const writers = stress.MaxShortLevel

// waitSlack is the scheduling allowance on top of mvcc.DefaultWaitBudget for
// a bounded refusal measured under the race detector.
const waitSlack = 4 * time.Second

// counterNodes creates n nodes holding "c" = 0 and returns their ids.
func counterNodes(ctx context.Context, t *testing.T, g *graphT, n int) []uint64 {
	t.Helper()
	ids := make([]uint64, n)
	if err := g.Update(ctx, func(tx *txT) error {
		for i := range ids {
			id, err := tx.CreateNode(ctx, nil, []paged.Property{{Key: "c", Value: value.Int64Value(0)}})
			if err != nil {
				return err
			}
			ids[i] = id
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return ids
}

// readC reads node id's "c" in a new snapshot of g.
func readC(ctx context.Context, t *testing.T, g *graphT, id uint64) int64 {
	t.Helper()
	s := g.BeginRead()
	defer g.EndRead(s)
	pv, ok, err := snapView(t, g, s).NodePropertyOf(ctx, graph.NodeID(id), "c")
	n, isInt := pv.Int64()
	if err != nil || !ok || !isInt {
		t.Fatalf("read node %d: present=%t int=%t: %v", id, ok, isInt, err)
	}
	return n
}

// increment reads "c" of id in tx and writes it plus one.
func increment(ctx context.Context, tx *txT, id uint64) error {
	pv, ok, err := tx.View().NodePropertyOf(ctx, graph.NodeID(id), "c")
	if err != nil {
		return err
	}
	n, isInt := pv.Int64()
	if !ok || !isInt {
		return fmt.Errorf("node %d holds no int64 \"c\"", id)
	}
	return tx.SetNodeProperty(ctx, id, "c", value.Int64Value(n+1))
}

// TestConflicts checks first-updater-wins (snapshot isolation, D19):
//   - eight explicit writers on disjoint keys, all open at once, all commit;
//   - eight explicit writers that all took their snapshot before the first
//     write of one shared key: the first updater commits, every other gets
//     mvcc.ErrSerializationConflict at its write, at once, and nothing of it is
//     visible;
//   - eight goroutines incrementing one key through bounded transactions
//     (Graph.Update) each commit or get a refusal wrapping
//     mvcc.ErrSerializationConflict within mvcc.DefaultWaitBudget, and the
//     final value counts exactly the commits (no lost update).
func TestConflicts(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s := storetest.Open[string, int64](t, env)
	g := s.Graph()

	t.Run("disjoint", func(t *testing.T) {
		r := testfw.Begin(t).Rand()
		for round := range testfw.AtLeast(r, 3) {
			ids := counterNodes(ctx, t, g, writers)
			txs := make([]*txT, writers)
			for i := range txs {
				tx, err := g.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				txs[i] = tx
			}
			errs := make([]error, writers)
			var wg sync.WaitGroup
			for i, tx := range txs {
				wg.Go(func() {
					if err := increment(ctx, tx, ids[i]); err != nil {
						errs[i] = errors.Join(err, tx.Rollback(ctx))
						return
					}
					errs[i] = tx.Commit(ctx)
				})
			}
			wg.Wait()
			for i, err := range errs {
				if err != nil {
					t.Fatalf("round %d: writer %d on its own key: %v", round, i, err)
				}
				if c := readC(ctx, t, g, ids[i]); c != 1 {
					t.Fatalf("round %d: writer %d's key holds %d, want 1", round, i, c)
				}
			}
		}
	})

	t.Run("shared explicit", func(t *testing.T) {
		r := testfw.Begin(t).Rand()
		for round := range testfw.AtLeast(r, 3) {
			id := counterNodes(ctx, t, g, 1)[0]
			txs := make([]*txT, writers)
			for i := range txs {
				tx, err := g.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				txs[i] = tx
			}
			first := r.IntN(writers)
			if err := increment(ctx, txs[first], id); err != nil {
				t.Fatalf("round %d: the first updater: %v", round, err)
			}
			for i, tx := range txs {
				if i == first {
					continue
				}
				start := time.Now()
				err := increment(ctx, tx, id)
				el := time.Since(start)
				if !errors.Is(err, mvcc.ErrSerializationConflict) || el > mvcc.DefaultWaitBudget+waitSlack {
					t.Fatalf("round %d: writer %d after the first updater = %v after %v, want ErrSerializationConflict at once", round, i, err, el)
				}
				if err := tx.Rollback(ctx); err != nil {
					t.Fatalf("round %d: rollback of loser %d: %v", round, i, err)
				}
			}
			if err := txs[first].Commit(ctx); err != nil {
				t.Fatalf("round %d: the first updater's commit: %v", round, err)
			}
			if c := readC(ctx, t, g, id); c != 1 {
				t.Fatalf("round %d: the shared key holds %d, want 1 (the first updater only)", round, c)
			}
		}
	})

	t.Run("shared bounded", func(t *testing.T) {
		env := testfw.Begin(t)
		id := counterNodes(ctx, t, g, 1)[0]
		var commits, refusals atomic.Int64
		worker := func(ctx context.Context, gr *stress.Goroutine) error {
			for range gr.Ops {
				if gr.Stopped() {
					return nil
				}
				start := time.Now()
				err := g.Update(ctx, func(tx *txT) error { return increment(ctx, tx, id) })
				el := time.Since(start)
				switch {
				case err == nil:
					commits.Add(1)
				case errors.Is(err, mvcc.ErrSerializationConflict):
					refusals.Add(1)
				case stopping(ctx, gr):
					return nil
				default:
					return fmt.Errorf("Update: %w", err)
				}
				if el > mvcc.DefaultWaitBudget+waitSlack {
					return fmt.Errorf("Update took %v, beyond the wait budget %v", el, mvcc.DefaultWaitBudget)
				}
			}
			return nil
		}
		stress.Run(t, env, stress.Config{Workers: []stress.Worker{worker}, Ops: testfw.AtLeast(env.Rand(), 96), Levels: []int{1, writers}})
		if c := readC(ctx, t, g, id); c != commits.Load() {
			t.Fatalf("the key holds %d after %d committed increments (%d refused): an update was lost or duplicated", c, commits.Load(), refusals.Load())
		}
		if commits.Load() == 0 {
			t.Fatal("no increment committed")
		}
	})
	closeStore(ctx, t, s)
}
