package paged

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestSameHeadVersion is the regression test of task 3475 FINDING 5180: a
// head whose undo pointer purge cut (and whose stamp it hinted) is the version
// the writer read, so the write plan must not refuse it as a new version; a
// head written by another transaction is not. want is always a version the
// writer's claim accepted (its own, or committed and visible), as in the
// write paths.
func TestSameHeadVersion(t *testing.T) {
	t.Parallel()
	// txid is a committed writer's transaction id as a stamp; it was
	// committed at timestamp 9.
	const (
		txid = mvcc.TxIDBase | 9
		ptr  = undo.Ptr(793072)
	)
	hdr := func(stamp uint64, p undo.Ptr) record.Header {
		return record.Header{Stamp: stamp, UndoPtr: p, CID: 1, Epoch: 1, Flags: 9}
	}
	cases := []struct {
		name      string
		cur, want record.Header
		same      bool
	}{
		{"unchanged", hdr(txid, ptr), hdr(txid, ptr), true},
		{"stamp hinted", hdr(9, ptr), hdr(txid, ptr), true},
		{"undo pointer cut, stamp hinted", hdr(9, 0), hdr(txid, ptr), true},
		{"undo pointer cut, stamp kept", hdr(txid, 0), hdr(txid, ptr), true},
		{"undo pointer cut after a hint", hdr(9, 0), hdr(9, ptr), true},
		{"undo pointer cut, stamp frozen", hdr(mvcc.FrozenTS, 0), hdr(txid, ptr), true},
		{"already cut when read", hdr(9, 0), hdr(9, 0), true},
		{"another writer's version", hdr(mvcc.TxIDBase|11, ptr+1), hdr(txid, ptr), false},
		{"another writer's version, hinted", hdr(11, ptr+1), hdr(9, ptr), false},
		{"another writer's in-flight version", hdr(mvcc.TxIDBase|11, ptr+1), hdr(9, 0), false},
		{"cut head with another commit timestamp", hdr(11, 0), hdr(9, ptr), false},
		{"another writer's version at an undo position used again", hdr(mvcc.TxIDBase|11, ptr), hdr(txid, ptr), false},
		{"the same, over a hinted version", hdr(mvcc.TxIDBase|11, ptr), hdr(9, ptr), false},
		{"the same, committed later", hdr(11, ptr), hdr(9, ptr), false},
		{"another cid", record.Header{Stamp: 9, CID: 2, Epoch: 1, Flags: 9}, hdr(txid, ptr), false},
		{"another epoch", record.Header{Stamp: 9, CID: 1, Epoch: 2, Flags: 9}, hdr(txid, ptr), false},
		{"another flags", record.Header{Stamp: 9, CID: 1, Epoch: 1, Flags: 8}, hdr(txid, ptr), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := sameHeadVersion(tc.cur, tc.want); got != tc.same {
				t.Fatalf("sameHeadVersion(cur %+v, want %+v) = %v, want %v", tc.cur, tc.want, got, tc.same)
			}
		})
	}
	t.Run("node slot compares body descriptor and dynamic reference", func(t *testing.T) {
		t.Parallel()
		want := record.NodeSlot{Header: hdr(txid, ptr), DynRef: 197952}
		cut := want
		cut.Header = hdr(9, 0)
		if !sameNodeVersion(cut, want) {
			t.Fatal("a purge-cut node head is not the version read")
		}
		moved := cut
		moved.DynRef++
		if sameNodeVersion(moved, want) {
			t.Fatal("a node head with another dynamic reference is the version read")
		}
	})
}
