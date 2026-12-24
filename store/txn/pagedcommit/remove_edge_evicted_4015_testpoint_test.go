//go:build gograph_testpoint

package pagedcommit_test

import (
	"context"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/tpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// evictDenseMeta reads other pages until the frame of dense.bin's meta page holds one
// with a 0 in the place of the root page number, its first slot, and reports whether
// it does. Pages past the end of a file read as zeros.
func (e *env) evictDenseMeta(t *testing.T) bool {
	c := e.g.Components()
	w, _ := pagefile.MetaSlotWord(pagefile.MetaSlotDenseRootLayer)
	f, ok := c.Pages.Lookup(uint8(pagefile.FileKindDense), pagefile.MetaPageNo)
	if !ok {
		t.Error("the meta page has no frame")
		return false
	}
	meta := pagecache.MakeBinding(uint8(pagefile.FileKindDense), pagefile.MetaPageNo)
	for page := uint64(1 << 20); page < 1<<20+20_000; page++ {
		if _, err := c.Pager.Fault(t.Context(), pagefile.FileKindNodes, page); err != nil {
			t.Errorf("read page %d: %v", page, err)
			return false
		}
		b := c.Frames.Binding(f)
		if b != meta && b != pagecache.Unbound && c.Frames.Holds(f, b) && c.Arena.Words(f)[w] == 0 {
			return true
		}
	}
	return false
}

// TestDenseHubReadWhileMetaPageIsEvicted_4015: a transaction removes the only
// relationship of a node, whose other end has very many, and then the node. The meta
// page of dense.bin was evicted while the first operation read it: the relationship
// was not found, its removal did nothing, without an error, and the node could not be
// removed. A traversal of the hub returned no relationship at all (rmp #4015).
func TestDenseHubReadWhileMetaPageIsEvicted_4015(t *testing.T) {
	const items = 600
	open := func(t *testing.T) (*env, func() bool) {
		fw := testfw.Begin(t)
		e := openEnv(t)
		for i := range items {
			k := "i-" + strconv.Itoa(i)
			e.commitOps(t, opAddNode(k), opEdge("hub", k, 0), opEdgeLabel("hub", k, "OWNS"))
		}
		evicted := false
		tpoint.Install(t, fw, tpoint.FailAt("btree.root-layer.meta-opened", 1, func() { evicted = e.evictDenseMeta(t) }))
		return e, func() bool { return evicted }
	}
	t.Run("remove", func(t *testing.T) {
		e, evicted := open(t)
		err := e.b.CommitOps(t.Context(), []pOp{opRemoveEdge("hub", "i-7"), opRemoveNode("i-7")})
		if !evicted() {
			t.Fatal("the meta page was not evicted: the test proves nothing")
		}
		if err != nil {
			t.Errorf("remove the relationship and its node: %v", err)
		}
	})
	t.Run("traverse", func(t *testing.T) {
		e, evicted := open(t)
		tx, err := e.g.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }() // it only reads
		id, ok, err := tx.NodeID(t.Context(), "hub")
		if err != nil || !ok {
			t.Fatalf("hub: found %t, %v", ok, err)
		}
		cur := e.g.Kernel().RelTraversalCursor()
		defer cur.Close()
		cur.Init(t.Context(), tx.Snapshot(), id, record.Outgoing, nil)
		n := 0
		for cur.Next() {
			n++
		}
		if !evicted() {
			t.Fatal("the meta page was not evicted: the test proves nothing")
		}
		if err := cur.Err(); err != nil || n != items {
			t.Errorf("a traversal of the hub gives %d relationships and error %v, want %d", n, err, items)
		}
	})
}
