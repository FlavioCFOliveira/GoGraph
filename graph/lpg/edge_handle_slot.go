package lpg

// edge_handle_slot.go — the per-relationship edge-property surface, served from
// the per-slot columns of the adjacency entry (rmp #3137, option A of
// docs/design-edge-property-dedup-2026-11.md).
//
// # One home per edge property
//
// The columnar block ([edgePropCols]) attached to a source node's adjacency
// entry holds one cell per (slot, key). The relationship whose stable handle is
// stamped on slot i owns the cells of slot i: they ARE its properties. There is
// no second, per-handle store. The by-handle surface ([Graph.SetEdgePropertyByHandle],
// [Graph.EdgePropertiesByHandle] and their variants) reads and writes exactly one
// slot, and the per-pair surface ([Graph.SetEdgeProperty], [Graph.GetEdgeProperty])
// keeps its lockstep rule over every slot of the pair. The two are views of the
// same cells, so a per-pair write is visible to a by-handle read of every
// parallel relationship it touched, and a by-handle write to the per-pair read
// when its slot is the highest dst-matching slot carrying the key.
//
// # Locating a slot
//
// A slot is found from its handle in the SAME entry version that holds the
// cells: a reader loads the entry once ([Graph.EntryViewAsOf]) and resolves the
// handle and the cell from it, and a writer locates the slot inside the
// [adjlist.AdjList.UpdateEntryAux] transform, under the source's adjacency shard
// lock and after claiming the source node (conditions C5 and C6 of the design).
// Entries of at least [handleIndexMinDegree] slots use the handle-to-slot index
// cached on the block ([edgePropCols.hidx]); smaller ones scan the handle column.
//
// # Isolation and conflicts
//
// The cells are versioned with their adjacency entry, so a reader at a snapshot
// sees the properties of exactly the relationships that existed at it, and an
// abort restores them with the entry. A by-handle write claims the whole source
// node, as every write that rebuilds an adjacency entry does (rmp #2966): two
// transactions writing properties of two relationships out of one node conflict,
// and the second retries.

import (
	"cmp"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
)

// handleIndexMinDegree is the slot count from which a by-handle lookup builds
// and uses the handle-to-slot index instead of scanning the handle column. The
// design measured the scan at 21.3 ns and the index at 22.3 ns at degree 16, and
// 107.8 against 26.9 ns at degree 610; the crossover lies between, and 32 keeps
// the index off the median source (degree 3) where it would only cost memory.
const handleIndexMinDegree = 32

// handleSlotIndex is the non-zero handles of one adjacency entry in ascending
// order, keys, beside the slot each one sits in, slots. It is immutable once
// built and costs 12 bytes per indexed slot.
//
// The sorted handles are stored, not only the slot numbers sorted by handle
// (4 bytes per slot), because the lookup is the whole cost of a by-handle read:
// searching slot numbers dereferences the entry's handle column at every probe,
// two dependent loads per step, which measured 43.8 ns per read at degree 610,
// 48% of it in the search (rmp #3137). A contiguous key array makes each probe
// one load and the search branch-free.
type handleSlotIndex struct {
	keys  []uint64
	slots []int32
}

// buildHandleSlotIndex returns the index of the handle column hs.
func buildHandleSlotIndex(hs []uint64) *handleSlotIndex {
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
	return &handleSlotIndex{keys: keys, slots: slots}
}

// find returns the slot of hs carrying h. It verifies the slot it returns
// against hs, so an index that does not describe hs reports a miss, never a
// wrong slot.
//
// The search interpolates before it bisects. Handles are minted from one
// monotone counter shared by every source, so the handles of one entry are
// spread close to uniformly over their range, and a guess proportional to h's
// place in that range lands on or next to the key: a hub read measured 42.9 ns
// at degree 610 with bisection alone, 18 of it in the search (rmp #3137). At
// most [interpolationProbes] guesses are made; a skewed entry then finishes by
// bisection of the window they narrowed, so the worst case stays O(log n).
func (x *handleSlotIndex) find(hs []uint64, h uint64) (int, bool) {
	keys := x.keys
	lo, hi := 0, len(keys)-1
	if hi < 0 || h < keys[0] || h > keys[hi] {
		return -1, false
	}
	at := -1
	for range interpolationProbes {
		kl, kh := keys[lo], keys[hi]
		if kh == kl {
			if kl == h {
				at = lo
			}
			break
		}
		pos := lo + int(float64(h-kl)/float64(kh-kl)*float64(hi-lo))
		pos = min(max(pos, lo), hi)
		k := keys[pos]
		if k == h {
			at = pos
			break
		}
		if k < h {
			lo = pos + 1
		} else {
			hi = pos - 1
		}
		if lo > hi || h < keys[lo] || h > keys[hi] {
			return -1, false
		}
	}
	if at < 0 {
		i, found := slices.BinarySearch(keys[lo:hi+1], h)
		if !found {
			return -1, false
		}
		at = lo + i
	}
	if sl := int(x.slots[at]); sl < len(hs) && hs[sl] == h {
		return sl, true
	}
	return -1, false
}

// interpolationProbes bounds the interpolation guesses of
// [handleSlotIndex.find] before it bisects.
const interpolationProbes = 3

// slotOfHandle returns the slot of the handle column hs carrying h, or -1. x is
// the handle-to-slot index cell of the same entry's columnar block, in either
// form ([edgePropsView.hidxRef]), or nil without a block: on an entry of at
// least [handleIndexMinDegree] slots its cached index answers, built and cached
// here by compare-and-swap when absent. A miss of the index falls back to the scan,
// so the answer never depends on the index being current. h == 0 names no slot.
//
// It allocates only when it builds an index, once per entry version.
func slotOfHandle(x *atomic.Pointer[handleSlotIndex], hs []uint64, h uint64) int {
	if h == 0 {
		return -1
	}
	if x != nil && len(hs) >= handleIndexMinDegree {
		idx := x.Load()
		if idx == nil {
			idx = buildHandleSlotIndex(hs)
			if !x.CompareAndSwap(nil, idx) {
				idx = x.Load()
			}
		}
		if s, ok := idx.find(hs, h); ok {
			return s
		}
	}
	for i, v := range hs {
		if v == h {
			return i
		}
	}
	return -1
}

// handleCellSlot returns the block and the slot of the relationship handle from
// the entry view v when that slot's neighbour is dstID and the block spans it,
// and ok=false otherwise: no handle, no block, no such slot, or a slot of
// another pair.
func handleCellSlot[W any](v *adjlist.EntryView[W], dstID graph.NodeID, handle uint64) (b edgePropsView, slot int, ok bool) {
	b = propsOf(v.Aux)
	if b.none() || handle == 0 || len(v.Handles) != len(v.Neighbours) {
		return edgePropsView{}, -1, false
	}
	slot = slotOfHandle(b.hidxRef(), v.Handles, handle)
	if slot < 0 || v.Neighbours[slot] != dstID || slot >= b.lenOrZero() {
		return edgePropsView{}, -1, false
	}
	return b, slot, true
}

// forEachEdgePropertyByHandleIDAsOf invokes visit once per property of the
// relationship handle on the directed pair (srcID, dstID) as it stood at snap (a
// nil snap reads the stored entry). It allocates nothing and holds no lock
// across visit. It reports whether the relationship's slot was found; a found
// slot with no property visits nothing.
//
// Safe for concurrent use.
func (g *Graph[N, W]) forEachEdgePropertyByHandleIDAsOf(srcID, dstID graph.NodeID, handle uint64, snap *Snapshot, visit func(key PropertyKeyID, v PropertyValue)) bool {
	v := g.EntryViewAsOf(srcID, snap)
	b, slot, ok := handleCellSlot(&v, dstID, handle)
	if !ok {
		return false
	}
	b.forEachAt(slot, visit)
	return true
}

// edgeSlotEntry returns the slot of the relationship handle on (srcID, dstID) in
// the entry the caller is rebuilding, whose neighbours the
// [adjlist.AdjList.UpdateEntryAux] transform received, or -1. It must be called
// inside that transform: the transform holds srcID's adjacency shard lock, so
// the entry it loads here is the one the transform was handed, and its handle
// column is aligned with neighbours.
func (g *Graph[N, W]) edgeSlotEntry(srcID, dstID graph.NodeID, handle uint64, b *edgePropCols, neighbours []graph.NodeID) int {
	hs := g.adj.LoadEntryView(srcID).Handles
	if len(hs) != len(neighbours) {
		return -1
	}
	slot := slotOfHandle(b.hidxRef(), hs, handle)
	if slot < 0 || neighbours[slot] != dstID {
		return -1
	}
	return slot
}

// edgeHandleNotFound returns the refusal of a live by-handle write whose
// handle no slot of the pair carries: an error wrapping [ErrEdgeHandleNotFound].
// It allocates, on the refusal path only.
func edgeHandleNotFound(handle uint64) error {
	return fmt.Errorf("%w: handle %d", ErrEdgeHandleNotFound, handle)
}

// entryHasEdgeSlot reports whether a slot of the entry view v is towards dstID
// and carries handle. It allocates nothing beyond what [slotOfHandle] caches.
func entryHasEdgeSlot[W any](v *adjlist.EntryView[W], dstID graph.NodeID, handle uint64) bool {
	if handle == 0 || len(v.Handles) != len(v.Neighbours) {
		return false
	}
	slot := slotOfHandle(propsOf(v.Aux).hidxRef(), v.Handles, handle)
	return slot >= 0 && v.Neighbours[slot] == dstID
}

// requireEdgeSlot is the precondition of every live by-handle write that does
// not locate its slot under the adjacency shard lock: a slot of srcID towards
// dstID carries handle in the entry tx sees. That is the entry as of tx's
// admitted read position ([Graph.admittedRead]): what committed before tx may
// observe, plus tx's own uncommitted writes, so a relationship tx created is
// found and one another transaction is still creating is not. A nil tx (a graph
// whose versioning substrate is disarmed) reads the stored entry.
//
// Deciding from the stored entry instead would rest the verdict on another
// transaction's uncommitted write: a peer's pending creation of the handle would
// admit the write, and the peer's abort would then leave a type recorded for a
// relationship that never existed (ACID audit round 6, finding C1). Against a
// peer's pending creation the refusal is the serial order "this write, then the
// peer"; against a peer's pending removal the write proceeds and the claims it
// takes afterwards refuse it.
//
// It returns nil when the slot exists and an error wrapping
// [ErrEdgeHandleNotFound] otherwise. It changes nothing and takes no claim.
func (g *Graph[N, W]) requireEdgeSlot(srcID, dstID graph.NodeID, handle uint64, tx *writeCtx) error {
	if handle != 0 {
		var snap *Snapshot
		var cs Snapshot
		if tx != nil {
			snap = g.admittedRead(&cs, tx)
		}
		v := g.EntryViewAsOf(srcID, snap)
		if entryHasEdgeSlot(&v, dstID, handle) {
			return nil
		}
	}
	return edgeHandleNotFound(handle)
}

// setEdgePropertyBySlot writes value under keyID on the slot of the
// relationship handle on (srcID, dstID), inside write transaction tx; tx is nil
// only on a graph whose versioning substrate is disarmed. It claims srcID first
// and locates the slot inside the entry rebuild (condition C5). A relationship
// with no slot — handle 0, an unknown handle, or a handle of another pair — is
// refused with an error wrapping [ErrEdgeHandleNotFound] and changes nothing:
// the cells of a relationship exist only while its slot does.
func (g *Graph[N, W]) setEdgePropertyBySlot(srcID, dstID graph.NodeID, handle uint64, keyID PropertyKeyID, value PropertyValue, tx *writeCtx) error {
	if handle == 0 {
		return edgeHandleNotFound(handle)
	}
	if err := g.adjVer.noteExclusive(srcID, tx); err != nil {
		return err
	}
	// Latched BEFORE the write is visible; see [Graph.anyHandleProp].
	g.anyHandleProp.Store(true)
	missing := true // stays true when srcID has no entry and the transform never runs
	_, err := g.adj.Writer(tx.adjTx()).UpdateEntryAux(srcID, func(cur adjlist.AuxColumn, neighbours []graph.NodeID) (adjlist.AuxColumn, bool) {
		block := asEdgePropCols(cur)
		slot := g.edgeSlotEntry(srcID, dstID, handle, block, neighbours)
		missing = slot < 0 // the transform may run again on a retried attempt
		if missing {
			return cur, false
		}
		return block.set(keyID, slot, len(neighbours), value), true
	})
	if err != nil {
		return adjErr(tx, err)
	}
	if missing {
		return edgeHandleNotFound(handle)
	}
	return nil
}

// edgeKeyOnSlot reports whether the relationship handle on (srcID's entry v,
// dstID) carries keyID. It reads only the validity planes and allocates nothing.
func edgeKeyOnSlot[W any](v adjlist.EntryView[W], dstID graph.NodeID, handle uint64, keyID PropertyKeyID) bool {
	b, slot, ok := handleCellSlot(&v, dstID, handle)
	return ok && b.keyPresentAt(keyID, slot)
}

// edgeSlotHasCells reports whether the relationship handle on (srcID's entry v,
// dstID) carries any property.
func edgeSlotHasCells[W any](v adjlist.EntryView[W], dstID graph.NodeID, handle uint64) bool {
	b, slot, ok := handleCellSlot(&v, dstID, handle)
	return ok && b.slotHasAny(slot)
}

// slotWriteNeeded decides whether a removal on the relationship handle of
// (srcID, dstID) must claim srcID. present reports, for an entry view, whether
// the removal would change it. A removal that changes nothing takes no claim
// (rmp #3006); "nothing" is the verdict only once srcID's adjacency stamps admit
// tx and the target is absent from what tx sees, the rule
// [Graph.delEdgePropertyInfo] applies (ACID audit round 6, finding C1). It
// returns false, with any refusal recorded on tx, when the removal is a no-op.
func (g *Graph[N, W]) slotWriteNeeded(srcID graph.NodeID, tx *writeCtx, present func(adjlist.EntryView[W]) bool) bool {
	if tx == nil || present(g.EntryViewAsOf(srcID, nil)) {
		return true
	}
	if g.adjVer.admits([2]graph.NodeID{srcID}, 1, tx) != nil {
		return false
	}
	var cs Snapshot
	return present(g.EntryViewAsOf(srcID, g.admittedRead(&cs, tx)))
}

// delEdgePropertyBySlot removes keyID from the slot of the relationship handle
// on (srcID, dstID) inside write transaction tx; see [Graph.setEdgePropertyBySlot].
// The caller has tested the slot ([Graph.requireEdgeSlot]). A removal that finds
// the key absent takes no claim; see [Graph.slotWriteNeeded]. A conflict
// refusal is recorded on tx and returns nil; a slot that is gone once srcID is
// claimed returns an error wrapping [ErrEdgeHandleNotFound], changing nothing.
func (g *Graph[N, W]) delEdgePropertyBySlot(srcID, dstID graph.NodeID, handle uint64, keyID PropertyKeyID, tx *writeCtx) error {
	if handle == 0 {
		return edgeHandleNotFound(handle)
	}
	if !g.slotWriteNeeded(srcID, tx, func(v adjlist.EntryView[W]) bool { return edgeKeyOnSlot(v, dstID, handle, keyID) }) {
		return nil
	}
	if g.adjVer.noteExclusive(srcID, tx) != nil {
		return nil //nolint:nilerr // the refusal is recorded on tx, which reports it; it is not this call's error
	}
	missing := true // stays true when srcID has no entry and the transform never runs
	_, err := g.adj.Writer(tx.adjTx()).UpdateEntryAux(srcID, func(cur adjlist.AuxColumn, neighbours []graph.NodeID) (adjlist.AuxColumn, bool) {
		block := asEdgePropCols(cur)
		slot := g.edgeSlotEntry(srcID, dstID, handle, block, neighbours)
		missing = slot < 0 // the transform may run again on a retried attempt
		if missing || block == nil {
			return cur, false
		}
		next, did := block.del(keyID, slot)
		if !did {
			return cur, false
		}
		return next, true
	})
	// The slot test is decided only by a rebuild that ran.
	if refused := adjErr(tx, err) != nil; !refused && missing {
		return edgeHandleNotFound(handle)
	}
	return nil //nolint:nilerr // a refusal is recorded on tx by adjErr, which reports it; it is not this call's error
}

// clearEdgePropertiesBySlot removes every property of the relationship handle
// on (srcID, dstID) inside write transaction tx, leaving its slot and every
// sibling slot unchanged. It is the property half of
// [Graph.RemoveEdgeInstanceByHandle]. A slot with no property takes no claim;
// see [Graph.slotWriteNeeded].
func (g *Graph[N, W]) clearEdgePropertiesBySlot(srcID, dstID graph.NodeID, handle uint64, tx *writeCtx) {
	if handle == 0 {
		return
	}
	if !g.slotWriteNeeded(srcID, tx, func(v adjlist.EntryView[W]) bool { return edgeSlotHasCells(v, dstID, handle) }) {
		return
	}
	if g.adjVer.noteExclusive(srcID, tx) != nil {
		return
	}
	_, err := g.adj.Writer(tx.adjTx()).UpdateEntryAux(srcID, func(cur adjlist.AuxColumn, neighbours []graph.NodeID) (adjlist.AuxColumn, bool) {
		block := asEdgePropCols(cur)
		if block == nil {
			return cur, false
		}
		slot := g.edgeSlotEntry(srcID, dstID, handle, block, neighbours)
		if slot < 0 {
			return cur, false
		}
		b := newEdgePropColsBuilder(block, len(neighbours))
		b.clearSlot(slot)
		if !b.changed() {
			return cur, false
		}
		return b.block(), true
	})
	_ = adjErr(tx, err) // the refusal is recorded on tx
}

// ── restore ──────────────────────────────────────────────────────────────────

// edgeHandleSlotRestore is one edgehandles.bin record's property set, applied
// by [Graph.restoreEdgeHandleSlots]. It is the internal/lpgrestore record, so
// internal/snaprestore can build it without the type being exported from lpg.
type edgeHandleSlotRestore = lpgrestore.EdgeHandleSlot[PropertyValue]

// edgeHandleSlotRestorer is satisfied by every instantiation of *Graph and by
// nothing outside this package, because its method is unexported.
type edgeHandleSlotRestorer interface {
	restoreEdgeHandleSlots(src graph.NodeID, recs []edgeHandleSlotRestore, countMixed bool) (missing, mixed int, err error)
}

// init registers the per-source slot restore with internal/lpgrestore.
func init() { lpgrestore.RegisterEdgeHandleSlots(restoreEdgeHandleSlotsAny) }

// restoreEdgeHandleSlotsAny is the registered form of
// [Graph.restoreEdgeHandleSlots]. g must be a *Graph of any instantiation;
// anything else is a programming error and panics.
func restoreEdgeHandleSlotsAny(g any, src graph.NodeID, recs []edgeHandleSlotRestore, countMixed bool) (int, int, error) {
	r, ok := g.(edgeHandleSlotRestorer)
	if !ok {
		panic(fmt.Sprintf("lpg: restoreEdgeHandleSlots on %T, want *lpg.Graph", g))
	}
	return r.restoreEdgeHandleSlots(src, recs, countMixed)
}

// restoreEdgeHandleSlots applies the property sets of the edgehandles.bin
// records recs, all of source src, to the slots their handles name: each record
// REPLACES its slot's whole property set, a record with no property included
// (the v1 restore rule, condition C4 of the design). That reproduces what Cypher
// read from a pre-#3137 store, where a relationship with a by-handle record read
// its own bag and never the per-pair values that properties.bin had written to
// every slot of the pair before this call.
//
// It rebuilds src's block ONCE, as [Graph.restoreEdgeProperties] does (rmp
// #3130): one private copy of each column it touches, one publish, and no MVCC
// pre-image. Records arrive in slot order (the writer walks the adjacency), so a
// forward cursor finds each slot in O(1); a record out of order falls back to
// the index or the scan. A record whose handle names no slot of src towards its
// Dst changes nothing and is counted in missing.
//
// With countMixed it also returns the number of pairs of src that hold both a
// slot a record of recs named and a slot no record named: the mixed pairs of
// condition C4 (rmp #3138). Restoring a snapshot written before that task, such
// a pair's unnamed slots read the per-pair coalesce while its named slots read
// their record, which is what Cypher read there except when an unnamed slot was
// appended after the pair's last per-pair write.
//
// It refuses with an error wrapping [ErrTokenTooLong], before any state
// changes, when a property key is longer than [MaxTokenLen] bytes, and with an
// error wrapping [ErrDirectWriteConflict], changing nothing, while another
// transaction holds an uncommitted write on src's adjacency.
//
// Safe for concurrent use.
func (g *Graph[N, W]) restoreEdgeHandleSlots(src graph.NodeID, recs []edgeHandleSlotRestore, countMixed bool) (missing, mixed int, err error) {
	typed := false
	for i := range recs {
		for j := range recs[i].Props {
			if err := CheckToken("property key", recs[i].Props[j].Key); err != nil {
				return 0, 0, err
			}
		}
		for _, name := range recs[i].Labels {
			if err := CheckToken("relationship type", name); err != nil {
				return 0, 0, err
			}
			typed = true
		}
	}
	if len(recs) == 0 {
		return 0, 0, nil
	}
	err = g.direct(func(tx *writeCtx) error {
		if err := g.adjVer.noteExclusive(src, tx); err != nil {
			return err
		}
		g.anyHandleProp.Store(true)
		_, err := g.adj.Writer(tx.adjTx()).UpdateEntryAux(src, func(cur adjlist.AuxColumn, neighbours []graph.NodeID) (adjlist.AuxColumn, bool) {
			missing, mixed = 0, 0 // the transform may run again on a retried attempt
			hs := g.adj.LoadEntryView(src).Handles
			if len(hs) != len(neighbours) {
				missing = len(recs)
				return cur, false
			}
			var named []bool
			if countMixed {
				named = make([]bool, len(neighbours))
			}
			base := asEdgePropCols(cur)
			b := newEdgePropColsBuilder(base, len(neighbours))
			cursor := 0
			var idBuf [16]PropertyKeyID
			ids := idBuf[:0]
			for i := range recs {
				r := &recs[i]
				var slot int
				if cursor < len(hs) && hs[cursor] == r.Handle && r.Handle != 0 {
					slot = cursor
				} else {
					slot = slotOfHandle(base.hidxRef(), hs, r.Handle)
				}
				if slot < 0 || neighbours[slot] != r.Dst {
					missing++
					continue
				}
				cursor = slot + 1
				if named != nil {
					named[slot] = true
				}
				// Replace: clear the keys the record does not name, then set the
				// ones it does in place (see clearSlotExcept for why not clear all).
				ids = ids[:0]
				for j := range r.Props {
					ids = append(ids, g.pkeys.intern(r.Props[j].Key))
				}
				b.clearSlotExcept(slot, ids)
				for j := range r.Props {
					b.set(ids[j], slot, r.Props[j].Value)
				}
			}
			if named != nil {
				mixed = countMixedPairs(neighbours, named)
			}
			if !b.changed() {
				return cur, false
			}
			return b.block(), true
		})
		if err := adjErr(tx, err); err != nil || !typed {
			return err
		}
		return g.restoreEdgeHandleTypes(src, recs, tx)
	})
	return missing, mixed, err
}

// restoreEdgeHandleTypes restores the relationship types of the edgehandles.bin
// records recs, all of source src, inside tx (rmp #3305): each record's first
// type goes into its slot's cell in ONE copy-on-write of src's label column for
// the whole run, through the same cell rule as the labels.bin restore
// ([lpgrestore.SetEdgeLabelSlotsIfFree]); a type the cell cannot take, a
// record's further types, and the types of a record whose handle names no slot
// go to the per-handle map, which is where every one of them went before.
func (g *Graph[N, W]) restoreEdgeHandleTypes(src graph.NodeID, recs []edgeHandleSlotRestore, tx *writeCtx) error {
	v := g.adj.LoadEntryView(src)
	writes := make([]lpgrestore.LabelSlot, 0, len(recs))
	owner := make([]int, 0, len(recs))
	cursor := 0
	toMap := func(r *edgeHandleSlotRestore, names []string) {
		for _, name := range names {
			g.addHandleTypeToMap(edgeKey{src: src, dst: r.Dst}, r.Handle, g.reg.intern(name), tx)
		}
	}
	for i := range recs {
		r := &recs[i]
		if len(r.Labels) == 0 || r.Handle == 0 {
			continue
		}
		var slot int
		if cursor < len(v.Handles) && v.Handles[cursor] == r.Handle && v.Neighbours[cursor] == r.Dst {
			slot = cursor
		} else {
			slot = viewSlotOfHandle(&v, r.Dst, r.Handle)
		}
		enc, fits := encodeSlotInstance(g.reg.intern(r.Labels[0]), false)
		if slot < 0 || !fits {
			toMap(r, r.Labels)
			continue
		}
		cursor = slot + 1
		writes = append(writes, lpgrestore.LabelSlot{Dst: r.Dst, Idx: slot, Value: enc})
		owner = append(owner, i)
		toMap(r, r.Labels[1:])
	}
	if len(writes) > 0 {
		_, err := lpgrestore.SetEdgeLabelSlotsIfFree(g.adj, src, writes, tx.adjTx())
		if adjErr(tx, err) != nil {
			return tx.err()
		}
		for j := range writes {
			if o := writes[j].Outcome; o == lpgrestore.LabelSlotOccupied || o == lpgrestore.LabelSlotSkipped {
				r := &recs[owner[j]]
				toMap(r, r.Labels[:1])
			}
		}
	}
	return tx.err()
}

// countMixedPairs returns the number of distinct destinations in neighbours
// that have at least one slot marked in named and at least one slot not marked.
func countMixedPairs(neighbours []graph.NodeID, named []bool) int {
	var withNamed, withUnnamed map[graph.NodeID]struct{}
	for i, nb := range neighbours {
		if named[i] {
			if withNamed == nil {
				withNamed = make(map[graph.NodeID]struct{})
			}
			withNamed[nb] = struct{}{}
			continue
		}
		if withUnnamed == nil {
			withUnnamed = make(map[graph.NodeID]struct{})
		}
		withUnnamed[nb] = struct{}{}
	}
	n := 0
	for nb := range withNamed {
		if _, ok := withUnnamed[nb]; ok {
			n++
		}
	}
	return n
}
