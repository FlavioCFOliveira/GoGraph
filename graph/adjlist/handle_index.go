package adjlist

// handle_index.go — the per-entry handle-to-slot index and the reserved bits of
// a slot label value (rmp #3305).

import (
	"cmp"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// The two high bits of a slot label value are reserved by the higher layer's
// relationship-type encoding (rmp #3305). The rest of the value stays opaque.
//
//   - [LabelInstanceBit] marks a slot whose relationship INSTANCE type (the type
//     the higher layer would otherwise record against the slot's stable handle)
//     is the value's low bits.
//   - [LabelColumnBit], set only together with LabelInstanceBit, marks that the
//     slot's COLUMN label is that same value.
//
// A value without LabelInstanceBit is a plain column label, exactly as before.
// The column-matching operations — [AdjList.ClearEdgeLabelSlotsValue] and the
// snapshot restore's free-slot write — compare a slot by its column half
// ([LabelColumnValue]) and clear or fill only that half, so an instance type is
// never lost to a column operation.
const (
	// LabelInstanceBit marks a slot value that carries the slot's instance type.
	LabelInstanceBit uint32 = 1 << 31
	// LabelColumnBit marks an instance-typed slot whose column carries the same
	// value.
	LabelColumnBit uint32 = 1 << 30
	// LabelValueMask selects the label of a value, without the reserved bits.
	LabelValueMask uint32 = LabelColumnBit - 1
)

// LabelColumnValue returns the column half of a slot label value: the value
// itself when it is a plain column label, its label when it is an
// instance-typed value whose column carries the same label, and 0 when it is an
// instance-typed value whose column is empty.
func LabelColumnValue(v uint32) uint32 {
	if v&LabelInstanceBit == 0 {
		return v
	}
	if v&LabelColumnBit != 0 {
		return v & LabelValueMask
	}
	return 0
}

// labelClearColumn returns v with its column half cleared: 0 for a plain value,
// the bare instance-typed value for one that also carried its column.
func labelClearColumn(v uint32) uint32 {
	if v&LabelInstanceBit == 0 {
		return 0
	}
	return v &^ LabelColumnBit
}

// handleIndexMinDegree is the entry size from which [EntryView.SlotOfHandle]
// builds and caches an index; below it a scan of the handle column is cheaper.
const handleIndexMinDegree = 32

// entryHandleIndex is the non-zero handles of one entry in ascending order,
// keys, beside the slot each one sits in, slots. Immutable once built.
type entryHandleIndex struct {
	keys  []uint64
	slots []int32
}

// SlotOfHandle returns the index of the slot of the view carrying the stable
// handle h, or -1 when none does or h is 0. It scans the handle column: a view
// is a copy of an entry's columns and carries no index. A hot by-handle read
// uses [AdjList.SlotLabelOfHandle], which reads the entry's cached index.
//
// Safe for concurrent use.
func (v *EntryView[W]) SlotOfHandle(h uint64) int { return scanHandles(v.Handles, h) }

// SlotLabelOfHandle returns the label value of the slot of id's CURRENT entry
// that carries the stable handle h and points at dst, and whether there is
// one. It reads only the columns it needs; on an entry of at least
// [handleIndexMinDegree] slots it binary-searches an index built once per entry
// version and cached on the entry, below that it scans. An entry with no label
// column answers without any lookup (rmp #3305).
//
// It is a STORED-state primitive: it reflects every uncommitted write.
//
// Safe for concurrent use.
func (a *AdjList[N, W]) SlotLabelOfHandle(id, dst graph.NodeID, h uint64) (uint32, bool) {
	return loadEntry[W](&a.shards[id&shardMask], uint64(id)>>shardBits).labelOfHandle(dst, h)
}

// SlotLabelOfHandleVisible is [AdjList.SlotLabelOfHandle] on the entry as a
// reader for which visible decides what is committed would see it, as
// [AdjList.EntryViewAsOfVisible] resolves it.
//
// Safe for concurrent use.
func (a *AdjList[N, W]) SlotLabelOfHandleVisible(id, dst graph.NodeID, h uint64, visible func(*mvcc.CommitInfo, uint64) bool) (uint32, bool) {
	s := &a.shards[id&shardMask]
	return a.entryAsOfLoadedVisible(loadEntry(s, uint64(id)>>shardBits), visible).labelOfHandle(dst, h)
}

// labelOfHandle is the body of [AdjList.SlotLabelOfHandle] on one entry,
// which may be nil.
func (e *adjEntry[W]) labelOfHandle(dst graph.NodeID, h uint64) (uint32, bool) {
	if e == nil || h == 0 || len(e.labels) == 0 || len(e.handles) != len(e.neighbours) {
		return 0, false
	}
	slot := e.slotOfHandle(h)
	if slot < 0 || slot >= len(e.labels) || e.neighbours[slot] != dst {
		return 0, false
	}
	return e.labels[slot], true
}

// slotOfHandle returns the slot of the entry carrying h, or -1, through the
// entry's cached index ([AdjList.SlotLabelOfHandle]).
func (e *adjEntry[W]) slotOfHandle(h uint64) int {
	hs := e.handles
	if h == 0 || len(hs) == 0 {
		return -1
	}
	if len(hs) < handleIndexMinDegree {
		return scanHandles(hs, h)
	}
	ix := e.indexes()
	x := ix.handles.Load()
	if x == nil {
		x = buildEntryHandleIndex(hs)
		if !ix.handles.CompareAndSwap(nil, x) {
			x = ix.handles.Load()
		}
	}
	if i, ok := slices.BinarySearch(x.keys, h); ok {
		if sl := int(x.slots[i]); sl < len(hs) && hs[sl] == h {
			return sl
		}
	}
	return -1
}

// scanHandles returns the index of h in hs, or -1.
func scanHandles(hs []uint64, h uint64) int {
	if h == 0 {
		return -1
	}
	for i, x := range hs {
		if x == h {
			return i
		}
	}
	return -1
}

// buildEntryHandleIndex returns the index of the handle column hs.
func buildEntryHandleIndex(hs []uint64) *entryHandleIndex {
	slots := make([]int32, 0, len(hs))
	for i, h := range hs {
		if h != 0 {
			slots = append(slots, int32(i))
		}
	}
	slices.SortFunc(slots, func(a, b int32) int { return cmp.Compare(hs[a], hs[b]) })
	keys := make([]uint64, len(slots))
	for i, sl := range slots {
		keys[i] = hs[sl]
	}
	return &entryHandleIndex{keys: keys, slots: slots}
}
