package paged_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// TestForgedHeaderInAValue: an unfinished transaction replaces a value that holds the bytes of its own undo header again and again, a
// checkpoint runs, the transaction writes once more, and the power fails. The image of the undo page shows these bytes right
// before the last undo record. Recovery must not take them for the header: the rollback missed the real one then, and each
// later open refused all writes. The place of the value on the page depends on its length, so eight
// lengths are tried; one of them hits.
func TestForgedHeaderInAValue(t *testing.T) {
	for pad := range 8 {
		t.Run(fmt.Sprint(pad), func(t *testing.T) {
			env := testfw.Begin(t)
			ctx := t.Context()
			d := simdisk.NewDisk(env.Rand().Uint64(), 0)
			simRoot(t, d, "/sim/s")
			open := func() *store.Opened[int, int64] {
				t.Helper()
				o, err := store.OpenPagedCtx(ctx, "/sim/s", intStoreOptions(), initOptions(d))
				if err != nil {
					t.Fatal(err)
				}
				return o
			}
			o := open()
			g := o.Paged()
			commitKeyed(t, g, 1000)
			tx, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := tx.CreateKeyedNode(ctx, 1, []string{"L"}, nil); err != nil {
				t.Fatal(err)
			}
			id, _, err := tx.CreateKeyedNode(ctx, 2, []string{"L"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			pair := binary.LittleEndian.AppendUint64(nil, 1) // the kind of a TXHDR, and its txid
			pair = binary.LittleEndian.AppendUint64(pair, tx.TxID())
			forged := append(bytes.Repeat([]byte{7}, pad), bytes.Repeat(pair, 4)...)
			forged = append(forged, pair[:8]...) // so that the kind, and not the txid, lies 48 bytes before the end of the record
			set := func(v value.PropertyValue) {
				t.Helper()
				if err := tx.SetNodeProperty(ctx, id, "p", v); err != nil {
					t.Fatal(err)
				}
				tx.NextStatement()
			}
			set(value.StringValue(string(forged)))
			set(value.Int64Value(1)) // the undo record with the forged value
			if err := g.Components().Checkpoint.RunOnce(ctx); err != nil {
				t.Fatal(err)
			}
			set(value.Int64Value(2)) // logged with an image of the undo page
			commitKeyed(t, g, 2000)  // makes the log durable
			d.CrashHost()
			_ = tx.Rollback(context.Background()) // of the dead process
			bury3992(o)
			for n := range 2 {
				o = open()
				g := o.Paged()
				await3948(t, "the rollback of the unfinished transaction", func() bool {
					s := g.Components().Rollback.Stats()
					return s.Completed >= s.Losers || g.Components().Rollback.Err() != nil
				})
				if err := g.Components().Rollback.Err(); err != nil {
					t.Fatalf("open %d: %v", n+1, err)
				}
				ok, err := has4250(ctx, g, 1000)
				left, err2 := has4250(ctx, g, 1)
				if !ok || left || err != nil || err2 != nil {
					t.Errorf("open %d: the committed node is there %t, the unfinished one %t: %v", n+1, ok, left, errors.Join(err, err2))
				}
				if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
					_, _, err := tx.CreateKeyedNode(ctx, 5000+n, []string{"L"}, nil)
					return err
				}); err != nil {
					t.Errorf("open %d: a write: %v", n+1, err)
				}
				if err := o.CloseCtx(ctx); err != nil {
					t.Error(err)
				}
			}
		})
	}
}
