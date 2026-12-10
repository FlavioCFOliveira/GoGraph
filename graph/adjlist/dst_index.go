package adjlist

// dst_index.go — the per-entry destination-ordered slot index, and the
// module-private read of the slots of one entry that point at one destination
// (rmp #3340).

import (
	"cmp"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/inedgeseam"
)

// dstIndexMinDegree is the entry size from which [AdjList.slotsTo] builds and
// caches a destination-ordered index; below it a scan of the neighbour column
// is at least as cheap as a binary search and costs no memory.
const dstIndexMinDegree = 32

// entryIndexes is the holder of an entry's lazily built lookup indexes
// ([adjEntry.idx]). Each index is built at most once per entry version by the
// first lookup that needs it; a lost build race discards its copy.
type entryIndexes struct {
	handles atomic.Pointer[entryHandleIndex]
	dsts    atomic.Pointer[entryDstIndex]
}

// entryDstIndex is the slots of one entry ordered by (neighbour, slot): the
// slots pointing at one destination are contiguous, in ascending slot order.
// Immutable once built; 4 bytes per slot.
type entryDstIndex struct {
	slots []int32
}

// indexes returns e's index holder, installing an empty one on first use.
func (e *adjEntry[W]) indexes() *entryIndexes {
	if x := e.idx.Load(); x != nil {
		return x
	}
	x := &entryIndexes{}
	if !e.idx.CompareAndSwap(nil, x) {
		x = e.idx.Load()
	}
	return x
}

// dstIndex returns e's destination-ordered slot index, building and caching it
// on first use.
func (e *adjEntry[W]) dstIndex() *entryDstIndex {
	ix := e.indexes()
	x := ix.dsts.Load()
	if x == nil {
		x = buildEntryDstIndex(e.neighbours)
		if !ix.dsts.CompareAndSwap(nil, x) {
			x = ix.dsts.Load()
		}
	}
	return x
}

// buildEntryDstIndex returns the destination-ordered index of the neighbour
// column nb.
func buildEntryDstIndex(nb []graph.NodeID) *entryDstIndex {
	slots := make([]int32, len(nb))
	for i := range slots {
		slots[i] = int32(i)
	}
	slices.SortFunc(slots, func(a, b int32) int {
		if c := cmp.Compare(nb[a], nb[b]); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	return &entryDstIndex{slots: slots}
}

// visitSlotsTo calls v with the handle and label cell of every slot of e whose
// neighbour is dst, in ascending slot order, until v stops. It reports whether
// v stopped and how many neighbour cells it read: the whole column below
// [dstIndexMinDegree] slots, else a binary search of the cached index plus the
// run of slots into dst and the cell that ends it.
func (e *adjEntry[W]) visitSlotsTo(dst graph.NodeID, v inedgeseam.SlotVisitor) (stopped bool, reads int) {
	nb := e.neighbours
	if len(nb) < dstIndexMinDegree {
		for i, x := range nb {
			reads++
			if x == dst && v.VisitSlot(cellOf(e.handles, i), cellOf(e.labels, i)) {
				return true, reads
			}
		}
		return false, reads
	}
	slots := e.dstIndex().slots
	lo, hi := 0, len(slots)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		reads++
		if nb[slots[mid]] < dst {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	for _, sl := range slots[lo:] {
		reads++
		if nb[sl] != dst {
			break
		}
		if v.VisitSlot(cellOf(e.handles, int(sl)), cellOf(e.labels, int(sl))) {
			return true, reads
		}
	}
	return false, reads
}

// cellOf returns col[i], or the zero value when the column is shorter (absent).
func cellOf[T uint64 | uint32](col []T, i int) T {
	if i < len(col) {
		return col[i]
	}
	return 0
}

// slotsVisitor is satisfied by every instantiation of *AdjList and by nothing
// outside this package, because its method is unexported.
type slotsVisitor interface {
	slotsTo(src, dst graph.NodeID, visible func(*mvcc.CommitInfo, uint64) bool, v inedgeseam.SlotVisitor) (bool, int)
}

// init registers the slot read with internal/inedgeseam, the module-private
// route by which graph/lpg reaches [AdjList.slotsTo] (rmp #3340).
func init() { inedgeseam.RegisterAdjSlots(slotsToAny) }

// slotsToAny is the registered form of [AdjList.slotsTo]. adj must be an
// *AdjList of any instantiation; anything else is a programming error and
// panics.
func slotsToAny(adj any, src, dst graph.NodeID, visible func(*mvcc.CommitInfo, uint64) bool, v inedgeseam.SlotVisitor) (bool, int) {
	w, ok := adj.(slotsVisitor)
	if !ok {
		panic(fmt.Sprintf("adjlist: slotsTo on %T, want *adjlist.AdjList", adj))
	}
	return w.slotsTo(src, dst, visible, v)
}

// slotsTo visits the slots of src's entry whose neighbour is dst, in ascending
// slot order, until v stops, and reports whether it did and how many neighbour
// cells it read ([adjEntry.visitSlotsTo]). With a nil visible it reads the
// STORED entry, as [AdjList.LoadEntryView] does; otherwise the entry a reader
// for which visible decides what is committed resolves, as
// [AdjList.EntryViewAsOfVisible] does. Either way the slots, handles and cells
// come from that one entry, so they are mutually consistent.
//
// Safe for concurrent use.
func (a *AdjList[N, W]) slotsTo(src, dst graph.NodeID, visible func(*mvcc.CommitInfo, uint64) bool, v inedgeseam.SlotVisitor) (bool, int) {
	s := &a.shards[src&shardMask]
	e := loadEntry[W](s, uint64(src)>>shardBits)
	if visible != nil {
		e = a.entryAsOfLoadedVisible(e, visible)
	}
	if e == nil {
		return false, 0
	}
	return e.visitSlotsTo(dst, v)
}
