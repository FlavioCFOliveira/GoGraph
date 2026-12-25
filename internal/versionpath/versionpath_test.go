package versionpath

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// rec is the undo record at ptr by transaction tx of node id.
func rec(id uint64, ptr, tx int) *undo.Record {
	return &undo.Record{Ptr: undo.MakePtr(uint64(ptr), 64), TxID: mvcc.MakeTxID(1, uint64(tx), 0), TargetID: id, TargetKind: undo.TargetNode, Kind: undo.KindUpdate}
}

// walk records the chain of node id from record newest down to oldest, the record being
// purged; record n is at pointer n, by transaction n.
func walk(p *Paths, id uint64, newest, oldest int, head uint64) {
	p.Start(head)
	for n := newest; n > oldest; n-- {
		p.Visit(rec(id, n, n))
	}
	p.Reached(rec(id, oldest, oldest))
}

func TestPathsFollowThePurge(t *testing.T) {
	testfw.Begin(t)
	var p Paths
	if _, _, ok := p.Superseder(rec(1, 10, 10)); ok {
		t.Fatal("an empty set knows a path")
	}
	walk(&p, 1, 20, 10, 0)
	// Purge visits the versions oldest first, some of them twice (the index and the
	// record purger) and some never.
	for _, n := range []int{10, 10, 11, 14, 14, 19} {
		ptr, tx, ok := p.Superseder(rec(1, n, n))
		if want := rec(1, n+1, n+1); !ok || ptr != want.Ptr || tx != want.TxID {
			t.Fatalf("record that replaced %d: %#x of %#x, %t", n, ptr, tx, ok)
		}
	}
	// The newest version of the walk was replaced after it: a new walk is due.
	if _, _, ok := p.Superseder(rec(1, 20, 20)); ok {
		t.Error("the path names what replaced its own head")
	}
	if p.n != 0 || len(p.kept) != 0 {
		t.Errorf("%d steps of %d paths left after the path was used up", p.n, len(p.kept))
	}
}

// TestPathsMatchNoReusedPointer: undo space is reused, transaction ids are not.
func TestPathsMatchNoReusedPointer(t *testing.T) {
	testfw.Begin(t)
	var p Paths
	walk(&p, 1, 20, 10, 0)
	if _, _, ok := p.Superseder(rec(1, 12, 99)); ok {
		t.Error("a new record at the pointer of an old one matched the old step")
	}
	walk(&p, 1, 20, 10, 0)
	if _, _, ok := p.Superseder(rec(2, 12, 12)); ok {
		t.Error("the path of one record served another")
	}
}

// TestPathsLeaveOutTheHeadWriter: the rollback of the transaction in flight takes its
// versions out of the chain, so no kept path may name them.
func TestPathsLeaveOutTheHeadWriter(t *testing.T) {
	testfw.Begin(t)
	var p Paths
	head := rec(1, 20, 20).TxID | mvcc.BoundedTxBit
	walk(&p, 1, 20, 10, head)
	if _, _, ok := p.Superseder(rec(1, 19, 19)); ok {
		t.Error("the path names a version of the transaction in flight")
	}
	walk(&p, 1, 20, 10, head)
	if ptr, _, ok := p.Superseder(rec(1, 18, 18)); !ok || ptr != rec(1, 19, 19).Ptr {
		t.Error("the path lost a committed version")
	}
}

func TestPathsAreBounded(t *testing.T) {
	testfw.Begin(t)
	var p Paths
	const steps = maxSteps / 4
	for id := range uint64(10) {
		walk(&p, id, steps, 1, 0)
		n := 0
		for _, s := range p.kept {
			n += len(s)
		}
		if p.n != n || n > maxSteps {
			t.Fatalf("%d steps kept, %d counted, at most %d wanted", n, p.n, maxSteps)
		}
	}
	for _, longer := range []int{maxSteps + 10, 5*maxSteps/2 + 3} { // its oldest part is kept
		walk(&p, 99, longer, 1, 0)
		for _, n := range []int{1, 5, maxSteps - 1} {
			if ptr, _, ok := p.Superseder(rec(99, n, n)); !ok || ptr != rec(99, n+1, n+1).Ptr {
				t.Errorf("a walk of %d: the record that replaced %d is %#x, %t", longer, n, ptr, ok)
			}
		}
		if _, _, ok := p.Superseder(rec(99, maxSteps+1, maxSteps+1)); ok {
			t.Error("more than the bound was kept")
		}
	}
}
