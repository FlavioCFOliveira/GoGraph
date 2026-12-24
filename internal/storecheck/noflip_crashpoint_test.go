//go:build gograph_testpoint

package storecheck

// Crash-point test of rmp #3739 (audit R4b): the host crashes at
// undo.purge.record-purged right after purge's re-check of a rolled-back
// no-flip IDXBIT record removed the bit (its PURGE REMOVE made durable by a
// commit in the hook), before the stream head moves past the transaction.
// The restart re-walks the transaction: the re-check runs again and changes
// nothing; in the variant where a committed writer re-added the label before
// the crash, the re-walk keeps the bit that writer's version needs. Run with
// go test -tags gograph_testpoint.

import (
	"context"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/tpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
)

func TestNoFlipRecheckCrashAtRecordPurged(t *testing.T) {
	for _, readd := range []bool{false, true} {
		name := "recheck-only"
		if readd {
			name = "committed-readd"
		}
		t.Run(name, func(t *testing.T) {
			env := testfw.Begin(t)
			ctx := t.Context()
			b := simBackend(t, env)
			o := openStore(t, env, b, quiet)
			g := o.Paged()
			var id uint64
			update(t, g, func(tx *paged.Tx[string, int64]) error {
				var err error
				id, err = tx.CreateNode(ctx, []string{"L"}, nil)
				return err
			})
			hold := view(t, g)
			update(t, g, func(tx *paged.Tx[string, int64]) error { _, err := tx.RemoveLabel(ctx, id, "L"); return err })
			removed := g.Components().Clock.ReadTS()
			tx, err := g.Begin(ctx)
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			if _, err := tx.AddLabel(ctx, id, "L"); err != nil {
				t.Fatalf("AddLabel: %v", err)
			}
			hold.Close()
			awaitPurgedTS(t, g, removed)
			hold = view(t, g) // the rolled-back transaction stays unpurged until the hook is armed
			if err := tx.Rollback(ctx); err != nil {
				t.Fatalf("Rollback: %v", err)
			}
			crashed := make(chan struct{})
			// The first record purge hands on is the rolled-back transaction's
			// no-flip IDXBIT record: nothing else has purge work left.
			tpoint.Install(t, env, tpoint.FailAt("undo.purge.record-purged", 1, func() {
				defer close(crashed)
				err := g.Update(context.Background(), func(w *paged.Tx[string, int64]) error {
					if readd {
						_, err := w.AddLabel(context.Background(), id, "L")
						return err
					}
					_, err := w.CreateNode(context.Background(), nil, nil)
					return err
				})
				if err != nil {
					t.Errorf("commit in the crash hook: %v", err)
				}
				b.disk.CrashHost()
			}))
			hold.Close()
			select {
			case <-crashed:
			case <-time.After(30 * time.Second):
				t.Fatal("purge never reached the crash point")
			}
			closeCrashed(t, o)
			b.refresh()

			o = openStore(t, env, b, quiet)
			awaitPurge(t, o.Paged())
			has, err := labelBit(ctx, o.Paged(), "L", id)
			if err != nil {
				t.Fatal(err)
			}
			if has != readd {
				t.Fatalf("LABEL_INDEX bit of (L, %d) = %v after the re-walk, want %v", id, has, readd)
			}
			closeStore(t, o)
			requireOK(t, check(t, b.input(), LevelCrossRef))
		})
	}
}

// labelBit reads the raw LABEL_INDEX bit of (label, id) of g.
func labelBit(ctx context.Context, g *pg, label string, id uint64) (bool, error) {
	lid, ok, err := g.TokenIDs().Label(ctx, label)
	if err != nil || !ok {
		return false, fmt.Errorf("label %s: %v, %w", label, ok, err)
	}
	tr, err := g.Components().Directory.Open(ctx, btree.TreeLabelIndex)
	if err != nil {
		return false, err
	}
	var kb [16]byte
	v, _, found, err := tr.Get(ctx, index.TokenKey(&kb, uint32(lid)+1, id), nil) // lpg ids are token ids − 1
	if err != nil || !found {
		return false, err
	}
	return binary.LittleEndian.Uint64(v)&(1<<(id&63)) != 0, nil
}
