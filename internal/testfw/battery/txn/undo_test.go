package txn_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// undoValueBytes is the size of the string values the undo tests write, so a
// few hundred writes reach the small undo bounds the tests set.
const undoValueBytes = 512

// maxUndoWrites bounds the writes one transaction of the undo tests issues
// before the test concludes the bound was never enforced.
const maxUndoWrites = 50_000

// seedNodes commits n keyed nodes u<i> with a small property and returns
// their ids.
func seedNodes(ctx context.Context, t *testing.T, g *graphT, n int) []uint64 {
	t.Helper()
	ids := make([]uint64, 0, n)
	for lo := 0; lo < n; lo += 128 {
		err := g.Update(ctx, func(tx *txT) error {
			ids = ids[:lo]
			for i := lo; i < min(n, lo+128); i++ {
				id, _, err := tx.CreateKeyedNode(ctx, fmt.Sprintf("u%d", i), nil, []paged.Property{{Key: "p", Value: value.Int64Value(int64(i))}})
				if err != nil {
					return err
				}
				ids = append(ids, id)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("seed nodes: %v", err)
		}
	}
	return ids
}

// bigValue returns a string value of undoValueBytes bytes derived from i.
func bigValue(i int) value.PropertyValue {
	s := fmt.Sprintf("%08d", i)
	return value.StringValue(strings.Repeat(s, undoValueBytes/len(s)))
}

// writeUntil writes big values to ids, cycling, until a write fails or
// maxWrites writes succeeded; it returns the number of successful writes and
// the failure. Each write is its own statement: within one statement a rewrite
// of a version the transaction already wrote logs no undo (D570), so on few
// nodes the undo would stop growing below any limit (rmp #3789).
func writeUntil(ctx context.Context, tx *txT, ids []uint64, maxWrites int) (int, error) {
	for i := range maxWrites {
		tx.NextStatement()
		if err := tx.SetNodeProperty(ctx, ids[i%len(ids)], fmt.Sprintf("b%d", i%5), bigValue(i)); err != nil {
			return i, err
		}
	}
	return maxWrites, nil
}

// usable commits one small write, retrying while undo space is still being
// reclaimed (a refused writer may succeed once purge catches up, undo
// ErrUndoSpace), and fails the test when the store refuses it for 30 s.
func usable(ctx context.Context, t *testing.T, g *graphT, id uint64) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := g.Update(ctx, func(tx *txT) error {
			return tx.SetNodeProperty(ctx, id, "after", value.Int64Value(1))
		})
		if err == nil {
			return
		}
		if !errors.Is(err, undo.ErrUndoSpace) || time.Now().After(deadline) {
			t.Fatalf("the store refused a small write after the undo limit: %v", err)
		}
		g.Components().Purger.Notify()
		time.Sleep(5 * time.Millisecond)
	}
}

// TestUndoTxLimit: with paged.Options.MaxTxUndoBytes set low, a transaction
// whose undo exceeds it is refused with undo.ErrTxUndoLimit; its rollback
// succeeds and leaves no trace, and the store accepts the next transaction.
func TestUndoTxLimit(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	limit := int64(testfw.IntBetween(r, 32, 128)) << 10
	env.AddNote(fmt.Sprintf("txn.maxTxUndoBytes=%d", limit))
	s := storetest.Open[string, int64](t, env, storetest.WithTune(func(o *paged.Options) {
		o.MaxTxUndoBytes, o.UndoSpaceLimit = limit, 64*limit
	}))
	g := s.Graph()
	ids := seedNodes(ctx, t, g, testfw.IntBetween(r, 16, 256))
	for round := range testfw.AtLeast(r, 2) {
		before := fingerprint(ctx, t, g)
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		n, err := writeUntil(ctx, tx, ids, maxUndoWrites)
		if !errors.Is(err, undo.ErrTxUndoLimit) {
			t.Fatalf("round %d: after %d writes of %d bytes the transaction got %v, want undo.ErrTxUndoLimit (limit %d bytes)", round, n, undoValueBytes, err, limit)
		}
		if int64(n)*undoValueBytes > 8*limit {
			t.Fatalf("round %d: %d writes of %d bytes passed before a %d-byte undo limit refused one", round, n, undoValueBytes, limit)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatalf("round %d: rollback of the refused transaction: %v", round, err)
		}
		if after := fingerprint(ctx, t, g); after != before {
			t.Fatalf("round %d: the rolled-back transaction left a trace", round)
		}
		usable(ctx, t, g, ids[0])
	}
	closeStore(ctx, t, s)
}

// TestUndoSpaceLimit: with paged.Options.UndoSpaceLimit set low, open
// transactions that together hold more undo than it make a write fail with
// undo.ErrUndoSpace; once they roll back the store holds none of their writes
// and accepts new transactions.
func TestUndoSpaceLimit(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	space := int64(testfw.IntBetween(r, 16, 48)) * 16 << 10
	perTx := space / 4
	env.AddNote(fmt.Sprintf("txn.undoSpaceLimit=%d", space))
	s := storetest.Open[string, int64](t, env, storetest.WithTune(func(o *paged.Options) {
		o.MaxTxUndoBytes, o.UndoSpaceLimit = perTx, space
		o.UndoRetentionBytes = -1
	}))
	g := s.Graph()
	const txs, nodesPerTx = 24, 16
	ids := seedNodes(ctx, t, g, txs*nodesPerTx)
	before := fingerprint(ctx, t, g)
	var open []*txT
	defer func() {
		for _, tx := range open {
			if err := tx.Rollback(ctx); err != nil {
				t.Errorf("rollback: %v", err)
			}
		}
	}()
	spaceHit := false
	for i := 0; i < txs && !spaceHit; i++ {
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		open = append(open, tx)
		n, err := writeUntil(ctx, tx, ids[i*nodesPerTx:(i+1)*nodesPerTx], maxUndoWrites)
		switch {
		case errors.Is(err, undo.ErrUndoSpace):
			spaceHit = true
			env.AddNote(fmt.Sprintf("txn.undoSpaceAfter=%dtx+%dwrites", i, n))
		case errors.Is(err, undo.ErrTxUndoLimit):
			// This transaction holds its full bound; open the next one.
		default:
			t.Fatalf("transaction %d: after %d writes got %v, want an undo bound error", i, n, err)
		}
	}
	if !spaceHit {
		t.Fatalf("%d open transactions bounded at %d undo bytes each never reached the %d-byte undo space limit", txs, perTx, space)
	}
	for _, tx := range open {
		if err := tx.Rollback(ctx); err != nil {
			t.Fatalf("rollback: %v", err)
		}
	}
	open = nil
	if after := fingerprint(ctx, t, g); after != before {
		t.Fatal("the rolled-back transactions left a trace")
	}
	usable(ctx, t, g, ids[0])
	closeStore(ctx, t, s)
}
