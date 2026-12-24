package recovery_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Crash tests of rmp #3970. The record that allocates a page or a run of a
// value chain names its undo record only by the append to the undo page. The
// first change of a page after a checkpoint is logged as an image of the page,
// without the append: recovery then took the record before it for the newest of
// the transaction, and its rollback left the allocation behind for ever.

// ctx3970 is a context that ends when it has been looked at left times, so that
// left = 0, 1, 2, … stops a write at each of its cancellation points in turn.
type ctx3970 struct {
	context.Context //nolint:containedctx // it is a context
	mu              sync.Mutex
	left            int
	done            chan struct{}
}

func (c *ctx3970) look() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.left == 0 {
		close(c.done)
	}
	c.left--
	return c.left < 0
}

func (c *ctx3970) Done() <-chan struct{} { c.look(); return c.done }

func (c *ctx3970) Err() error {
	if c.look() {
		return context.Canceled
	}
	return nil
}

func (c *ctx3970) Deadline() (time.Time, bool) { return time.Time{}, false }

// TestCrashAfterChainAllocationFreesIt stops the write of a long value at each of
// its cancellation points, the first change after a checkpoint, and crashes the store
// there with the transaction open. The recovered store must hold no page and no run
// that nothing uses.
func TestCrashAfterChainAllocationFreesIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"run", 9000},   // the head of a packed chain only
		{"page", 16200}, // one whole page
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			root := t.TempDir()
			live := filepath.Join(root, "live")
			o := mustOpenPaged(t, live, pagedOpts(0))
			g := o.Paged()
			c := g.Components()
			var id uint64
			if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) (err error) {
				// With this value the record has no room for another of 9 000 bytes.
				id, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "base", Value: value.StringValue(strings.Repeat("b", 9000))}})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			long := value.StringValue(strings.Repeat("x", tc.size))
			for n, done := 0, false; !done; n++ {
				tx, err := g.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err := tx.SetNodeProperty(ctx, id, "short", value.Int64Value(int64(n))); err != nil {
					t.Fatal(err)
				}
				if err := c.Checkpoint.RunOnce(ctx); err != nil {
					t.Fatal(err)
				}
				done = tx.SetNodeProperty(&ctx3970{Context: ctx, left: n, done: make(chan struct{})}, id, "long", long) == nil
				if err := c.WAL.Sync(); err != nil {
					t.Fatal(err)
				}
				img := filepath.Join(root, "crash")
				crashCopy(t, live, img)
				if err := tx.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
				checkRecovered3970(t, img, n)
			}
			closePaged(t, o)
		})
	}
}

// checkRecovered3970 opens the crash image img, lets the rollback of the open
// transaction and its purge end, and checks the closed store.
func checkRecovered3970(t *testing.T, img string, n int) {
	t.Helper()
	ctx := t.Context()
	r := mustOpenPaged(t, img, pagedOpts(0))
	c := r.Paged().Components()
	for deadline := time.Now().Add(30 * time.Second); c.Status.Stats().StreamsHeld > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("stop %d: the rollback after the crash did not end: %+v", n, c.Rollback.Stats())
		}
	}
	first := c.Purger.Stats().Passes
	for deadline := time.Now().Add(30 * time.Second); c.Purger.Stats().History > 0 || c.Purger.Stats().Passes < first+3; time.Sleep(time.Millisecond) {
		c.Purger.Notify()
		if time.Now().After(deadline) {
			t.Fatalf("stop %d: purge after the crash did not end: %+v", n, c.Purger.Stats())
		}
	}
	closePaged(t, r)
	rep, err := storecheck.Check(ctx, storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: img}, storecheck.LevelCrossRef)
	if err != nil {
		t.Fatalf("stop %d: %v", n, err)
	}
	if !rep.OK() {
		t.Errorf("stop %d: %v", n, rep)
	}
	removeAll3970(t, img)
}

func removeAll3970(t *testing.T, dir string) {
	t.Helper()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
}
