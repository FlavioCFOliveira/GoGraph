package paged_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestBuildSeesACommitNotYetVisible_4160: a transaction that began before the build could be seen by it
// commits while an earlier commit is still held, so it has ended and is not visible. The build of an index
// finds its value all the same, which it lost before. The check of a UNIQUE constraint finds the violation:
// its insert looks at the newest versions, so it did before too.
func TestBuildSeesACommitNotYetVisible_4160(t *testing.T) {
	for name, c := range map[string]struct {
		begin int // the commit of the statement behind which the writers begin; 0 before the first
		step  int // and that behind which they commit
		write func(ctx context.Context, tx *paged.Tx[int, int64], id uint64) error
		run   func(ctx context.Context, g *paged.Graph[int, int64]) error
		bad   bool // the write breaks the rule
	}{
		"index": {2, 3, func(ctx context.Context, tx *paged.Tx[int, int64], id uint64) error {
			return tx.SetNodeProperty(ctx, id, "p", value.Int64Value(7))
		}, func(ctx context.Context, g *paged.Graph[int, int64]) error {
			_, err := create4019(ctx, g)
			return err
		}, false},
		"unique": {0, 2, func(ctx context.Context, tx *paged.Tx[int, int64], id uint64) error {
			return tx.SetNodeProperty(ctx, id, "p", value.Int64Value(2))
		}, constraint4160(index.ConstraintUnique), true},
	} {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			var (
				g       *paged.Graph[int, int64]
				old     *paged.Tx[int, int64]
				wg      sync.WaitGroup
				step    atomic.Int64 // commits of the statement; it runs alone but for step c.step
				hold    atomic.Bool
				held    = make(chan struct{})
				release = make(chan struct{})
			)
			var ids []uint64
			begin := func() {
				var err error
				if old, err = g.Begin(ctx); err == nil {
					err = c.write(ctx, old, ids[0])
				}
				if err != nil {
					t.Error(err)
				}
			}
			commit := func(tx *paged.Tx[int, int64]) {
				wg.Go(func() {
					if err := tx.Commit(context.Background()); err != nil {
						t.Error(err)
					}
				})
			}
			hooks := &commithold.Hooks{
				AfterDurable: func(uint64, uint64) {
					if hold.CompareAndSwap(true, false) {
						close(held)
						<-release
					}
				},
				AfterPublish: func(uint64, uint64) {
					if step.Load() < 0 {
						return
					}
					switch step.Add(1) {
					case int64(c.begin):
						begin()
					case int64(c.step):
						step.Store(-1) // the commits below are not counted
						// This one begins so late that no step waits for its end.
						early, err := g.Begin(ctx)
						if err == nil {
							err = early.SetNodeProperty(ctx, ids[1], "other", value.Int64Value(1))
						}
						if err != nil {
							t.Error(err)
							return
						}
						hold.Store(true)
						commit(early)
						<-held
						commit(old)
						time.Sleep(50 * time.Millisecond) // it is published, and has released its snapshot
						time.AfterFunc(200*time.Millisecond, func() { close(release) })
					}
				},
			}
			step.Store(-1)
			g = open4019(t, hooks)
			ids = nodes4019(t, g, 3) // the values 0, 1 and 2
			if c.begin == 0 {
				begin()
			}
			step.Store(0)
			err := c.run(ctx, g)
			wg.Wait()
			switch v := (*index.ConstraintError)(nil); {
			case step.Load() >= 0:
				t.Fatal("setup: no commit was held")
			case c.bad && !errors.As(err, &v):
				t.Errorf("%v, want a *index.ConstraintError: the data breaks the rule", err)
			case !c.bad && err != nil:
				t.Error(err)
			case !c.bad:
				check4019(t, g)
			}
		})
	}
}

func constraint4160(kind index.ConstraintKind) func(context.Context, *paged.Graph[int, int64]) error {
	return func(ctx context.Context, g *paged.Graph[int, int64]) error {
		_, err := g.CreateConstraint(ctx, paged.ConstraintSpec{Name: "x", Token: "X", PropKey: "p", Entity: record.SchemaNodes, Kind: kind})
		return err
	}
}
