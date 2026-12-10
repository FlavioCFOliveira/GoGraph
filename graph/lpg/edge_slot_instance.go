package lpg

// edge_slot_instance.go — a relationship's instance type kept in its adjacency
// slot instead of a per-handle map entry (rmp #3305).
//
// # What moved, and what did not
//
// A relationship created through the handle API (Cypher CREATE/MERGE, the bulk
// builder, store/txn, WAL replay) records its type against its stable handle:
// the "instance" type, authoritative for its slot over the label column and the
// pair's overflow list ([Graph.slotCarriesType]). That record used to be a
// map[edgeKey]instMap[uint64, labelBag] entry per relationship, 154 B to hold
// one type id (rmp #3301), while the slot's own 4-byte label cell sat empty.
//
// The FIRST instance type of a relationship now lives in that cell, marked by
// [adjlist.LabelInstanceBit]. The cell can still describe the column at the
// same time: [adjlist.LabelColumnBit] says the column carries the same type,
// which is the state a Cypher CREATE leaves (it names the pair with
// [Graph.SetEdgeLabel] before it records the instance type). So every state the
// two stores could hold for a slot maps onto one value:
//
//	column 0, record {T}  →  T | I        (the bulk builder, store/txn)
//	column T, record {T}  →  T | I | C    (Cypher CREATE / MERGE)
//	column U, no record   →  U            (unchanged)
//
// The column readers decode the COLUMN half ([decodeSlotLabel]), so the pair
// unions, the overflow precedence, the edge-label index and labels.bin see
// exactly what they saw before. The record readers — [Graph.EdgeLabelsByHandleIDAsOf]
// and the rest — read the instance half and add whatever the per-handle map
// still holds.
//
// The map is kept for what one cell cannot hold: a second distinct type on one
// relationship (the Go API's labelBag is a set), a record whose slot carries a
// DIFFERENT column type, and a type written after the relationship was created
// by a transaction that does not already own the source's adjacency.
//
// # Why only the creating transaction writes the slot
//
// The cell is part of the source's adjacency entry, whose unit of conflict is
// the source node, while the map's unit is the one relationship. A transaction
// that created the relationship already holds the source's adjacency claim, so
// writing the cell refuses nobody the map would not have refused. Any other
// writer goes to the map, so a post-creation type write keeps its per-relationship
// conflict granularity. WAL replay and the snapshot restore run with no
// concurrent writer and always use the cell.
//
// # The WAL is unchanged
//
// OpSetEdgeLabelByHandle is a logical frame (src, dst, type, handle), so replay
// writes the cell exactly as the live write does. Only edgehandles.bin changed
// version (v5), for the streamed body; it still carries the types.

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgbuild"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
)

const (
	slotInstBit  = adjlist.LabelInstanceBit
	slotColBit   = adjlist.LabelColumnBit
	slotValueMax = adjlist.LabelValueMask
)

// encodeSlotInstance returns the cell value carrying lid as the slot's instance
// type, with the column half also set when column is true. ok is false for an
// id the cell cannot encode (one at or above 2^30-1), which then stays in the
// per-handle map.
func encodeSlotInstance(lid LabelID, column bool) (v uint32, ok bool) {
	if uint64(lid)+1 > uint64(slotValueMax) {
		return 0, false
	}
	v = (uint32(lid) + 1) | slotInstBit
	if column {
		v |= slotColBit
	}
	return v, true
}

// slotInstance returns the instance type a cell value carries, if any.
func slotInstance(v uint32) (LabelID, bool) {
	if v&slotInstBit == 0 {
		return 0, false
	}
	return LabelID(v&slotValueMax - 1), true
}

// slotLabelAt returns the cell of slot i of labels, or 0 past its end.
func slotLabelAt(labels []uint32, i int) uint32 {
	if i < len(labels) {
		return labels[i]
	}
	return 0
}

// viewSlotOfHandle returns the slot of the view carrying handle towards dstID,
// or -1. It uses the property block's cached index when the entry has one and
// the entry's own index otherwise, so a by-handle lookup stays logarithmic on a
// hub with or without properties.
func viewSlotOfHandle[W any](v *adjlist.EntryView[W], dstID graph.NodeID, handle uint64) int {
	if handle == 0 || len(v.Handles) != len(v.Neighbours) {
		return -1
	}
	var slot int
	if b := propsOf(v.Aux); !b.none() {
		slot = slotOfHandle(b.hidxRef(), v.Handles, handle)
	} else {
		slot = v.SlotOfHandle(handle)
	}
	if slot < 0 || v.Neighbours[slot] != dstID {
		return -1
	}
	return slot
}

// slotInstanceAsOf returns the instance type the slot of handle carries in
// srcID's entry as of snap (nil: the stored entry). It reads the slot's cell
// alone, through the entry's handle index, without projecting the entry.
func (g *Graph[N, W]) slotInstanceAsOf(srcID, dstID graph.NodeID, handle uint64, snap *Snapshot) (LabelID, bool) {
	v, ok := g.slotCellOfHandleAsOf(srcID, dstID, handle, snap)
	if !ok {
		return 0, false
	}
	return slotInstance(v)
}

// slotCellOfHandleAsOf returns the label-column cell of the slot of handle in
// srcID's entry as of snap (nil: the stored entry), and whether a slot towards
// dstID carries handle. An entry without a label column reports false.
func (g *Graph[N, W]) slotCellOfHandleAsOf(srcID, dstID graph.NodeID, handle uint64, snap *Snapshot) (uint32, bool) {
	if handle == 0 {
		return 0, false
	}
	if startTS, txID, walk := snapshotTimes(snap); walk {
		return g.adj.SlotLabelOfHandleVisible(srcID, dstID, handle, func(info *commitInfo, ts uint64) bool {
			return snap.visible(info, ts, startTS, txID)
		})
	}
	return g.adj.SlotLabelOfHandle(srcID, dstID, handle)
}

// handleTypesInMap reports whether the per-handle type map may hold anything:
// a one-way latch set before the first map write (rmp #3305). While it is false
// the map is empty and has no version for any reader, so the by-handle type
// readers skip its shard lock — the state of every graph whose relationships
// each got their one type from their creator.
func (g *Graph[N, W]) handleTypesInMap() bool { return g.handleTypeMapUsed.Load() }

// holdsAdjacency reports whether tx already holds a write stamp on src's
// adjacency — it appended to it or wrote it exclusively — so a further write to
// src's entry by tx can refuse nobody tx's own stamp does not already refuse.
func (av *adjVersions) holdsAdjacency(src graph.NodeID, tx *writeCtx) bool {
	if tx == nil {
		return false
	}
	sh := av.shard(src)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	e := sh.d[src]
	if e == nil {
		return false
	}
	return stampTS(e.appendInfo) == tx.txID || stampTS(e.exclusiveInfo) == tx.txID
}

// setHandleTypeRaw records lid as an instance type of the relationship handle on
// (srcID, dstID) inside tx, WITHOUT testing that a slot carries handle (the
// caller has, or is the replay/restore that must accept a missing slot). It
// writes the slot's cell when that is allowed (see the file comment; force is
// the replay and restore form) and the per-handle map otherwise. It reports
// whether the type set changed; a refusal is recorded on tx.
func (g *Graph[N, W]) setHandleTypeRaw(srcID, dstID graph.NodeID, handle uint64, lid LabelID, force bool, tx *writeCtx) bool {
	if handle == 0 {
		return false
	}
	k := edgeKey{src: srcID, dst: dstID}
	key := edgeHandleKey{pair: k, handle: handle}
	sh := g.edgeHandleLabelShardFor(k)
	sh.mu.Lock()
	// EVERY write tests the record's head before the presence guard: a peer's
	// uncommitted add makes the type look present, and returning then would lose
	// this write to the peer's rollback (rmp #2947; ACID audit round 6, C1).
	if tx != nil {
		if head := sh.v.headStamp(key); tx.conflicts(head) {
			_ = tx.conflictErr(mvcc.StoreEdgeTypesHandle, head)
			sh.mu.Unlock()
			return false
		}
	}
	im := sh.m[k]
	bag, hasRec := im.get(handle)
	if bag.has(lid) {
		sh.mu.Unlock()
		return false
	}
	sh.mu.Unlock()

	// The cell, when the relationship has no type yet and this writer may
	// write src's entry. The adjacency lock is never taken under the shard
	// lock above (lock order: see [Graph.columnTypedSlots]).
	if !hasRec && (force || tx == nil || g.adjVer.holdsAdjacency(srcID, tx)) {
		if done, changed := g.setSlotInstance(srcID, dstID, handle, lid, tx); done {
			return changed
		}
	}
	if tx.doomed() {
		return false
	}
	return g.addHandleTypeToMap(k, handle, lid, tx)
}

// addHandleTypeToMap records lid as an instance type of the relationship handle
// of the pair k in the per-handle map, versioned for tx, and reports whether
// the map changed. It takes k's handle-label shard lock, so the caller must not
// hold it, nor hold an adjacency shard lock (lock order: see
// [Graph.columnTypedSlots]).
func (g *Graph[N, W]) addHandleTypeToMap(k edgeKey, handle uint64, lid LabelID, tx *writeCtx) bool {
	// Latched before the record or its version can be observed.
	g.handleTypeMapUsed.Store(true)
	sh := g.edgeHandleLabelShardFor(k)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if sh.m == nil {
		sh.m = make(map[edgeKey]instMap[uint64, labelBag])
	}
	// Both tiers are held BY VALUE and each write-back is load-bearing (add may
	// grow or promote the bag, set the instMap).
	im := sh.m[k]
	bag, _ := im.get(handle)
	if bag.has(lid) {
		return false
	}
	if !g.pushHandleLabelVersion(sh, k, handle, tx) {
		return false
	}
	bag.add(lid)
	im.set(handle, bag)
	sh.m[k] = im
	return true
}

// setSlotInstance writes lid into the cell of the slot of handle as its
// instance type. done is false when the cell cannot take it — no such slot,
// the cell already carries an instance type (lid is then a second type), the
// column carries a different type, or lid does not fit — and the caller falls
// back to the per-handle map. changed reports whether the cell changed.
func (g *Graph[N, W]) setSlotInstance(srcID, dstID graph.NodeID, handle uint64, lid LabelID, tx *writeCtx) (done, changed bool) {
	if err := g.adjVer.noteExclusive(srcID, tx); err != nil {
		return true, false
	}
	v := g.adj.LoadEntryView(srcID)
	slot := viewSlotOfHandle(&v, dstID, handle)
	if slot < 0 {
		return false, false
	}
	cur := slotLabelAt(v.Labels, slot)
	if il, ok := slotInstance(cur); ok {
		return il == lid, false
	}
	var col bool
	switch {
	case cur == 0:
	case cur == encodeSlotLabel(lid):
		col = true
	default:
		return false, false
	}
	nv, ok := encodeSlotInstance(lid, col)
	if !ok {
		return false, false
	}
	one := [1]int{slot}
	n, err := g.adj.Writer(tx.adjTx()).SetEdgeLabelSlotsAt(srcID, dstID, one[:], nv)
	if adjErr(tx, err) != nil {
		return true, false
	}
	return true, n > 0
}

// clearSlotInstance removes the instance type from the cell of the slot of
// handle, leaving its column half, and reports whether the cell changed. A
// cell with no instance type takes no claim (rmp #3006).
func (g *Graph[N, W]) clearSlotInstance(srcID, dstID graph.NodeID, handle uint64, tx *writeCtx) bool {
	carries := func(v adjlist.EntryView[W]) bool {
		slot := viewSlotOfHandle(&v, dstID, handle)
		return slot >= 0 && slotLabelAt(v.Labels, slot)&slotInstBit != 0
	}
	if !g.slotWriteNeeded(srcID, tx, carries) {
		return false
	}
	if g.adjVer.noteExclusive(srcID, tx) != nil {
		return false
	}
	v := g.adj.LoadEntryView(srcID)
	slot := viewSlotOfHandle(&v, dstID, handle)
	if slot < 0 {
		return false
	}
	cur := slotLabelAt(v.Labels, slot)
	if cur&slotInstBit == 0 {
		return false
	}
	nv := adjlist.LabelColumnValue(cur)
	one := [1]int{slot}
	n, err := g.adj.Writer(tx.adjTx()).SetEdgeLabelSlotsAt(srcID, dstID, one[:], nv)
	if adjErr(tx, err) != nil {
		return false
	}
	return n > 0
}

// addEdgeTyped appends a directed edge carrying a fresh stable handle, relType
// as its instance type ("" for none) and props as its properties, in ONE
// append: the type lands in the slot's cell and the properties in its columnar
// block in the same O(1)-amortised append that creates the slot, with no
// per-edge copy of the source's label column or property columns (rmp #3305,
// #3306). It returns the handle.
//
// It is the observable equivalent of [Graph.AddEdgeH], then
// [Graph.SetEdgeLabelByHandle], then one [Graph.SetEdgePropertyByHandle] per
// property in order: the type is the relationship's instance type only (the
// pair's label column and the edge-label index are untouched), and each
// property is a cell of its slot. props must not repeat a key.
//
// It refuses a type or key longer than [MaxTokenLen] with an error wrapping
// [ErrTokenTooLong], and a property the installed [SchemaValidator] rejects
// with that error, before changing any state. It runs as a single-operation
// transaction, refusing on the terms of [Graph.AddEdge] (rmp #2947); on a
// graph built through internal/lpgbuild it records no version.
func (g *Graph[N, W]) addEdgeTyped(src, dst N, w W, relType string, props []lpgbuild.Prop[PropertyValue]) (uint64, error) {
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return 0, err
	}
	enc, aux, err := g.typedAppend(relType, props)
	if err != nil {
		return 0, err
	}
	var h, handle uint64
	err = g.direct(func(tx *writeCtx) error {
		var e error
		handle, e = g.appendEdgeInfo(src, dst, w, enc, aux, &h, tx)
		if e != nil || relType == "" || enc != 0 {
			return e
		}
		// The type id does not fit a cell: the map holds it instead.
		lid, _ := g.reg.Lookup(relType)
		srcID, _ := g.adj.Mapper().Lookup(src)
		dstID, _ := g.adj.Mapper().Lookup(dst)
		g.setHandleTypeRaw(srcID, dstID, handle, lid, true, tx)
		return tx.err()
	})
	if err != nil {
		return 0, err
	}
	return handle, nil
}

// typedAppend validates the type and properties of [Graph.addEdgeTyped] and
// returns the cell value and the aux payload [Graph.appendEdgeInfo] takes. The
// cell is 0 — the type then goes to the map — for an id no cell can encode.
func (g *Graph[N, W]) typedAppend(relType string, props []lpgbuild.Prop[PropertyValue]) (uint32, any, error) {
	if relType != "" {
		if err := CheckToken("relationship type", relType); err != nil {
			return 0, nil, err
		}
	}
	for i := range props {
		if err := CheckToken("property key", props[i].Key); err != nil {
			return 0, nil, err
		}
	}
	if v := g.validator.load(); v != nil {
		for i := range props {
			if err := v.Validate(props[i].Key, props[i].Value); err != nil {
				return 0, nil, err
			}
		}
	}
	var enc uint32
	if relType != "" {
		enc, _ = encodeSlotInstance(g.reg.intern(relType), false)
	}
	if len(props) == 0 {
		return enc, nil, nil
	}
	// Latched before the append makes a cell visible; see [Graph.anyHandleProp].
	g.anyHandleProp.Store(true)
	if len(props) == 1 {
		return enc, &edgePropPayload{keyID: g.pkeys.intern(props[0].Key), value: props[0].Value}, nil
	}
	ps := make(edgePropPayloads, len(props))
	for i := range props {
		ps[i] = edgePropPayload{keyID: g.pkeys.intern(props[i].Key), value: props[i].Value}
	}
	return enc, &ps, nil
}

// buildView is the [lpgbuild.Builder] of one graph: the private-build mode
// store/bulkimport drives (rmp #3306). See internal/lpgbuild.
type buildView[N comparable, W any] struct {
	g     *Graph[N, W]
	armed bool
}

// AddEdge implements [lpgbuild.Builder].
func (b *buildView[N, W]) AddEdge(src, dst N, w W, relType string, props []lpgbuild.Prop[PropertyValue]) (uint64, error) {
	if b.armed {
		return 0, lpgbuild.ErrArmed
	}
	return b.g.addEdgeTyped(src, dst, w, relType, props)
}

// Arm implements [lpgbuild.Builder]: the graph's versioning is switched on and
// stays on.
func (b *buildView[N, W]) Arm() {
	if b.armed {
		return
	}
	b.armed = true
	b.g.armMVCC()
}

// beginBuild disarms the fresh graph g for a private build. It refuses a graph
// that has an interned node, which every write creates.
func (g *Graph[N, W]) beginBuild() (any, error) {
	if g.adj.MaxNodeID() != 0 {
		return nil, lpgbuild.ErrNotFresh
	}
	g.disarmMVCC()
	return &buildView[N, W]{g: g}, nil
}

// typedAppender is the [lpgrestore.TypedAppender] of a graph (replay: each
// call is its own single-operation transaction, and a type the append does not
// place is written by the replay primitive) or of a write view (store/txn's
// apply, inside the view's transaction, through the live by-handle write).
type typedAppender[N comparable, W any] struct {
	g  *Graph[N, W]
	wv *WriteView[N, W]
}

// AddEdgeHTyped implements [lpgrestore.TypedAppender]: it is
// AddEdgeHIfAbsent(src, dst, w, handle) followed by the by-handle type write of
// relType, fused into the append when the append inserts.
func (a typedAppender[N, W]) AddEdgeHTyped(src, dst N, w W, handle uint64, relType string) (bool, error) {
	g := a.g
	if err := CheckToken("relationship type", relType); err != nil {
		return false, err
	}
	enc, _ := encodeSlotInstance(g.reg.intern(relType), false)
	var inserted bool
	run := func(tx *writeCtx) error {
		var e error
		inserted, e = g.addEdgeHIfAbsentInfo(src, dst, w, handle, enc, tx)
		return e
	}
	var err error
	if a.wv != nil && a.wv.w != nil {
		err = run(a.wv.w)
	} else {
		err = g.direct(run)
	}
	if err != nil {
		return false, err
	}
	if inserted && enc != 0 {
		return true, nil
	}
	if a.wv != nil {
		return inserted, a.wv.SetEdgeLabelByHandle(src, dst, handle, relType)
	}
	srcID, okS := g.adj.Mapper().Lookup(src)
	dstID, okD := g.adj.Mapper().Lookup(dst)
	if !okS || !okD {
		return inserted, nil
	}
	return inserted, g.replayEdgeLabelByHandle(srcID, dstID, handle, relType)
}

// typedAppenderOf is the [lpgrestore.TypedAppender] of a graph.
func (g *Graph[N, W]) typedAppenderOf() any { return typedAppender[N, W]{g: g} }

// typedAppenderOf is the [lpgrestore.TypedAppender] of a write view.
func (wv WriteView[N, W]) typedAppenderOf() any { return typedAppender[N, W]{g: wv.g, wv: &wv} }

func init() {
	lpgbuild.Register(func(g any) (any, error) {
		x, ok := g.(interface{ beginBuild() (any, error) })
		if !ok {
			panic(fmt.Sprintf("lpg: lpgbuild.Begin on %T, want *lpg.Graph", g))
		}
		return x.beginBuild()
	})
	lpgrestore.RegisterTypedAppender(func(x any) any {
		t, ok := x.(interface{ typedAppenderOf() any })
		if !ok {
			panic(fmt.Sprintf("lpg: lpgrestore.TypedAppenderOf on %T, want *lpg.Graph or lpg.WriteView", x))
		}
		return t.typedAppenderOf()
	})
}
