package paged_test

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// nodesWith4160 creates one node of label X for each value of p.
func nodesWith4160(t *testing.T, g *g4160, values []int64) []uint64 {
	t.Helper()
	ids := make([]uint64, len(values))
	if err := g.Update(t.Context(), func(tx *tx4160) (err error) {
		for i, v := range values {
			if ids[i], err = tx.CreateNode(t.Context(), []string{"X"}, []paged.Property{{Key: "p", Value: value.Int64Value(v)}}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return ids
}

// TestBatchWaitsForItsRollback_4160: the rollback of a refused batch of a constraint's check meets an error
// that passes, and goes on in the background. The next attempt must not take the entries that this rollback
// is still to remove for settled: all of them were gone after the CREATE had succeeded.
func TestBatchWaitsForItsRollback_4160(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	var (
		g       *g4160
		ids     []uint64
		commits atomic.Int64 // of the CREATE; negative before it
		fault   atomic.Bool
		hits    atomic.Int64
		wg      sync.WaitGroup
	)
	unblock := make(chan struct{})
	commits.Store(-1 << 40)
	g = open4019(t, &commithold.Hooks{
		AfterPublish: func(uint64, uint64) {
			if commits.Add(1) != 2 {
				return
			}
			// Behind the fence, so that no step waits for it: a writer that takes the value 5 from the node
			// before the last. The check meets it at the last node, after it has added all other entries.
			taken := make(chan struct{})
			wg.Go(func() {
				if err := g.Update(ctx, func(tx *tx4160) error {
					if err := tx.SetNodeProperty(ctx, ids[len(ids)-2], "p", value.Int64Value(6)); err != nil {
						return err
					}
					close(taken)
					<-unblock
					return nil
				}); err != nil {
					t.Error(err)
				}
			})
			<-taken
			fault.Store(true)
		},
		BeforeUndo: func(rec *undo.Record) error {
			if fault.Load() && rec.Kind == undo.KindIndexInsert {
				if hits.Add(1) == 1 {
					close(unblock)
					time.AfterFunc(300*time.Millisecond, func() { fault.Store(false) })
				}
				return fmt.Errorf("injected: %w", pagecache.ErrCacheExhausted)
			}
			return nil
		},
	})
	values := make([]int64, 900)
	for i := range values {
		values[i] = int64(1000 + i)
	}
	values[len(values)-2], values[len(values)-1] = 5, 5
	ids = nodesWith4160(t, g, values)
	commits.Store(0)
	if err := constraint4160(index.ConstraintUnique)(ctx, g); err != nil {
		t.Fatalf("CREATE CONSTRAINT: %v", err)
	}
	wg.Wait()
	if hits.Load() == 0 || g.Components().Rollback.Stats().HandedOff == 0 {
		t.Fatal("setup: no rollback went to the background")
	}
	for end := time.Now().Add(10 * time.Second); g.Components().Rollback.Stats().Completed == 0 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	values[len(values)-2] = 6
	tree, lost := tree4160(t, g), 0
	for i, id := range ids {
		if !entry4160(t, g, tree, values[i], id) {
			lost++
		}
	}
	if lost > 0 {
		t.Errorf("LOST: %d of %d nodes have no entry", lost, len(ids))
	}
	if err := g.Update(ctx, func(tx *tx4160) error {
		_, err := tx.CreateNode(ctx, []string{"X"}, []paged.Property{{Key: "p", Value: value.Int64Value(1000)}})
		return err
	}); err == nil {
		t.Error("LOST: a second node with the value of the first is accepted")
	}
}

// TestExchangedValuesAreNoViolation_4160: writers exchange the values of two nodes all the time, so no commit
// ever holds a value twice. A CREATE of a UNIQUE constraint must not say so.
func TestExchangedValuesAreNoViolation_4160(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	g := open4019(t, nil)
	values := make([]int64, 1000)
	for i := range values {
		values[i] = int64(i)
	}
	ids := nodesWith4160(t, g, values)
	var stop atomic.Bool
	var wg sync.WaitGroup
	r := env.Fork()
	wg.Go(func() {
		for !stop.Load() {
			i := 2 * r.IntN(len(ids)/2)
			j := i + 1
			if err := g.Update(ctx, func(tx *tx4160) error {
				for _, s := range []struct {
					node int
					v    int64
				}{{i, int64(len(ids) + 7)}, {j, values[i]}, {i, values[j]}} {
					if err := tx.SetNodeProperty(ctx, ids[s.node], "p", value.Int64Value(s.v)); err != nil {
						return err
					}
				}
				return nil
			}); err == nil {
				values[i], values[j] = values[j], values[i]
			}
			time.Sleep(time.Duration(r.IntN(1500)) * time.Microsecond)
		}
	})
	n, made := 60, 0
	if testfw.Layer() >= testfw.Soak {
		n = 2000
	}
	var longest time.Duration
	for range n {
		start := time.Now()
		err := constraint4160(index.ConstraintUnique)(ctx, g)
		longest = max(longest, time.Since(start))
		if double := (*index.ConstraintError)(nil); errors.As(err, &double) {
			t.Errorf("a violation that never was: %v", err)
		} else if err == nil {
			made++
		}
		for d, derr := range g.Components().Schema.All(ctx) {
			if derr != nil {
				t.Fatal(derr)
			}
			if err := g.Update(ctx, func(tx *tx4160) error { return tx.DropSchema(ctx, d.ID) }); err != nil {
				t.Fatal(err)
			}
		}
	}
	stop.Store(true)
	wg.Wait()
	t.Logf("%d of %d made, the longest in %v", made, n, longest.Round(time.Millisecond))
	if made == 0 {
		t.Error("no constraint was made")
	}
}
