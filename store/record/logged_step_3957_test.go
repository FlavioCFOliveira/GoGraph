package record_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// errStep3957 is the panic value of a context that panics.
var errStep3957 = errors.New("interrupted by the test")

// stepCtx3957 is the context of a rollback. It ends, or panics, at its
// interrupt-th check (from 0) that falls inside a rollback step whose record is
// already logged: the WAL has grown since the walk checked the context before
// the step, and the step is not yet counted. Nothing else writes to the WAL
// meanwhile. The only work left in such a step is the merge of the leaf it
// deleted from. It is used by the rollback's goroutine alone.
type stepCtx3957 struct {
	context.Context //nolint:containedctx // the type is a context: it wraps the one it extends
	c               *paged.Components
	interrupt       int
	panics          bool
	steps           uint64
	pos             int64
	seen            bool // this step's record was seen logged
	started         bool
	interrupts      int // steps seen with work after their record
	ended           bool
}

func (x *stepCtx3957) Err() error {
	if x.ended {
		return context.Canceled
	}
	steps, pos := x.c.Rollback.Stats().Steps, x.c.WAL.InsertPos()
	switch {
	case !x.started || steps != x.steps:
		x.started, x.seen, x.steps, x.pos = true, false, steps, pos
	case pos != x.pos && !x.seen:
		x.seen = true
		x.interrupts++
		if x.interrupts-1 != x.interrupt {
			break
		}
		x.ended = true
		if x.panics {
			panic(errStep3957)
		}
		return context.Canceled
	}
	return x.Context.Err()
}

// TestRollbackInterruptedAfterLoggedStep: a rollback step deletes an entry,
// logs it, and is interrupted while it merges the leaf, by the end of the
// caller's context or by a panic. The background pool finishes the rollback. It
// must start at the next undo record: repeated, the step finds no entry, which
// the restore of a dense entry or of a user key rightly calls corruption, and
// the store stops (rmp #3957).
func TestRollbackInterruptedAfterLoggedStep(t *testing.T) {
	const (
		writes = 700 // entries of several leaves, so that deleting them merges
		// most is the number of interruptions tried, each in a rollback of its
		// own. The first merges are those of the tree concerned: before the fix
		// the store stopped at the first or the second.
		most = 4
	)
	for _, tc := range []struct {
		name  string
		write func(ctx context.Context, tx *tx3940, hub uint64, spokes []uint64) error
	}{
		{"dense entry", func(ctx context.Context, tx *tx3940, hub uint64, spokes []uint64) error {
			for _, s := range spokes {
				if _, err := tx.CreateRel(ctx, hub, s, "T", 1, nil); err != nil {
					return err
				}
			}
			return nil
		}},
		{"user key", func(ctx context.Context, tx *tx3940, _ uint64, spokes []uint64) error {
			for k := range spokes {
				if _, _, err := tx.CreateKeyedNode(ctx, k, nil, nil); err != nil {
					return err
				}
			}
			return nil
		}},
	} {
		for _, panics := range []bool{false, true} {
			name := tc.name + ", context ends"
			if panics {
				name = tc.name + ", panic"
			}
			t.Run(name, func(t *testing.T) {
				testfw.Begin(t)
				ctx := t.Context()
				g := open3940(t)
				c := g.Components()
				var hub uint64
				spokes := make([]uint64, writes)
				commit3940(ctx, t, g, func(tx *tx3940) (err error) {
					if hub, err = tx.CreateNode(ctx, nil, nil); err != nil {
						return err
					}
					for i := range spokes {
						if spokes[i], err = tx.CreateNode(ctx, nil, nil); err != nil {
							return err
						}
					}
					// The hub is dense from the start.
					for _, s := range spokes[:threshold(g)+1] {
						if _, err := tx.CreateRel(ctx, hub, s, "T", 1, nil); err != nil {
							return err
						}
					}
					return nil
				})
				dense := len(denseEntries(ctx, t, g, hub))
				for k := range most {
					tx := begin3940(ctx, t, g, func(tx *tx3940) error { return tc.write(ctx, tx, hub, spokes) })
					before := c.Rollback.Stats()
					x := &stepCtx3957{Context: ctx, c: c, interrupt: k, panics: panics}
					err := func() (err error) {
						defer func() {
							if r := recover(); r != nil {
								if r != any(errStep3957) {
									panic(r)
								}
								err = errStep3957
							}
						}()
						return tx.Rollback(x)
					}()
					if !x.ended {
						t.Fatalf("interruption %d: no step had work after its record (%v)", k, err)
					}
					if err == nil {
						t.Fatalf("interruption %d: the rollback reported no error", k)
					}
					for end := time.Now().Add(20 * time.Second); c.Rollback.Stats().Completed == before.Completed; time.Sleep(time.Millisecond) {
						if err := c.Rollback.Err(); err != nil {
							t.Fatalf("interruption %d: %v", k, err)
						}
						if time.Now().After(end) {
							t.Fatalf("interruption %d: the rollback did not end: %+v", k, c.Rollback.Stats())
						}
					}
					if err := c.Undo.Err(); err != nil {
						t.Fatalf("interruption %d: %v", k, err)
					}
					if n := len(denseEntries(ctx, t, g, hub)); n != dense {
						t.Fatalf("interruption %d: %d dense entries after the rollback, want %d", k, n, dense)
					}
				}
			})
		}
	}
}
