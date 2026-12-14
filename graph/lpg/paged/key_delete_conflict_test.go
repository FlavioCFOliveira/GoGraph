package paged

// key_delete_conflict_test.go — a node delete whose user key carries another
// transaction's in-flight delete stamp is a write-write conflict (task 3488,
// example 37 ladder row L15). UserKeyStore.Delete used to read the stamp as
// "already deleted" and write nothing: the deleting transaction then deleted
// the node itself, the peer rolled back and restored the key, and purge of the
// committed node delete released the node id with its KEY_BY_ID entry still
// present ("KEY_BY_ID entry exists for a newly allocated node id" at the id's
// next allocation).

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func TestNodeDeleteOverInFlightKeyDeleteConflicts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	g, err := OpenInMemory(ctx, Config[int, int64]{Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec()},
		&Options{PageCacheBytes: 4 << 20, Streams: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := g.Close(cctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	var id uint64
	if err := g.Update(ctx, func(tx *Tx[int, int64]) error {
		var err error
		id, _, err = tx.MergeNode(ctx, 1)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// The peer stops inside DeleteNode, after its key delete stamp and before
	// its node delete stamp.
	peer, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = peer.Rollback(context.WithoutCancel(ctx)) }()
	if err := peer.ensureWriter(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := g.c.UserKeys.Delete(ctx, &peer.ukw, id); err != nil || !ok {
		t.Fatalf("peer key delete: ok=%v err=%v", ok, err)
	}

	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	derr := tx.DeleteNode(ctx, id)
	if rerr := tx.Rollback(context.WithoutCancel(ctx)); rerr != nil {
		t.Fatal(rerr)
	}
	if !errors.Is(derr, mvcc.ErrSerializationConflict) {
		t.Fatalf("DeleteNode over a peer's in-flight key delete = %v, want a serialization conflict", derr)
	}
}
