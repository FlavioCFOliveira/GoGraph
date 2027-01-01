package paged_test

// void_conflict_test.go — a write-write conflict hit by a WriteView primitive
// that reports a bool (RemoveEdge, RemoveEdgeByHandle, RemoveAllEdgesFrom)
// cannot be returned by the write, so it must doom the transaction: WriteTx.Err
// reports it and the end rolls everything back (task 3488, catalogue GG06 lpg
// arm). Before the fix the backend dropped the conflict: the primitive reported
// false, as for "no such edge", and the transaction committed its other writes
// with the conflicting removal silently lost.

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

func TestVoidPrimitiveConflictDoomsTransaction(t *testing.T) {
	t.Parallel()
	removers := []struct {
		name string
		do   func(wv lpg.WriteView[int, int64], h uint64) bool
	}{
		{"RemoveEdgeByHandle", func(wv lpg.WriteView[int, int64], h uint64) bool { return wv.RemoveEdgeByHandle(1, 2, h) }},
		{"RemoveEdge", func(wv lpg.WriteView[int, int64], _ uint64) bool { return wv.RemoveEdge(1, 2) }},
		{"RemoveAllEdgesFrom", func(wv lpg.WriteView[int, int64], _ uint64) bool { return wv.RemoveAllEdgesFrom(1) }},
	}
	for _, rm := range removers {
		for _, peerCommits := range []bool{false, true} {
			name := rm.name + "/peer-in-flight"
			if peerCommits {
				name = rm.name + "/peer-committed"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				o := openDurable(t, filepath.Join(t.TempDir(), "db"))
				defer mustCloseOpened(t, o)
				pg := o.Paged()
				g := lpgOf(pg)
				var h uint64
				if err := pg.WriteImplicit(ctx, func(bw lpg.BackendWriter[int, int64]) error {
					a, err := bw.MergeNode(ctx, 1)
					if err != nil {
						return err
					}
					b, err := bw.MergeNode(ctx, 2)
					if err != nil {
						return err
					}
					if _, err := bw.MergeNode(ctx, 3); err != nil {
						return err
					}
					h, err = bw.CreateRel(ctx, a, b, 1, "R", nil)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				// tx2's snapshot predates the peer's removal.
				tx2 := g.BeginVersionedTx()
				defer g.EndVersionedTx(tx2) // idempotent: releases it when the test fails early
				peer := g.BeginVersionedTx()
				defer g.EndVersionedTx(peer)
				if err := g.ApplyInVersionedTx(ctx, peer, func(tx lpg.WriteTx) error {
					if !g.Writer(tx).RemoveEdgeByHandle(1, 2, h) {
						return errors.New("the peer's removal was not applied")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if peerCommits {
					g.EndVersionedTx(peer)
					if err := peer.Err(); err != nil {
						t.Fatalf("peer commit: %v", err)
					}
				}
				var removed bool
				// Node 3 is untouched by the peer, so this write is admitted; the
				// atomicity check below proves it is rolled back with the doom.
				if err := g.ApplyInVersionedTx(ctx, tx2, func(tx lpg.WriteTx) error {
					wv := g.Writer(tx)
					if err := wv.SetNodeProperty(3, "p", lpg.Int64Value(7)); err != nil {
						return err
					}
					removed = rm.do(wv, h)
					return nil
				}); err != nil {
					t.Fatalf("statement of tx2: %v", err)
				}
				if removed {
					t.Fatal("a removal over the peer's concurrent removal was applied")
				}
				if err := tx2.Err(); !errors.Is(err, mvcc.ErrSerializationConflict) {
					t.Fatalf("WriteTx.Err after the refused removal = %v, want a serialization conflict", err)
				}
				g.EndVersionedTx(tx2)
				if err := tx2.Err(); !errors.Is(err, mvcc.ErrSerializationConflict) {
					t.Fatalf("WriteTx.Err after the end = %v, want the serialization conflict", err)
				}
				if !peerCommits {
					g.EndVersionedTx(peer)
				}
				// Atomicity: nothing of the doomed transaction was committed.
				if _, ok, err := g.NodePropertyCtx(ctx, 3, "p"); err != nil || ok {
					t.Fatalf("the doomed transaction's property write is visible (present=%v, err=%v)", ok, err)
				}
			})
		}
	}
}
