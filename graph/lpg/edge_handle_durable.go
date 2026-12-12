package lpg

// edge_handle_durable.go — Stage 2/3 durability surface for stable edge
// handles: the helpers the WAL replay and the snapshot load paths use to
// rebuild a recovered graph whose parallel edges keep their original
// per-CREATE identity (type + properties) and whose handle counter stays
// monotone across a reopen.
//
// # Why these exist
//
// edge_handle.go assigns handles in memory and keys per-instance edge
// metadata by them, but the handle was volatile: a recovered edge got a
// fresh handle and an empty per-handle store, so two distinctly-typed
// parallel CREATEs collapsed to one type on the next reopen. Persisting the
// handle (WAL: OpAddEdgeH / OpSetEdge{Label,Property}ByHandle; snapshot:
// the edgehandles.bin component) closes that, but recovery must replay it
// without double-inserting an edge the snapshot already loaded. These
// helpers give recovery the two primitives it needs:
//
//   - [Graph.HasEdgeHandle] — does this (src, dst) pair already carry an
//     edge stamped with `handle`? Lets replay of an OpAddEdgeH no-op when
//     the snapshot (or an earlier replayed frame) already materialised it,
//     making snapshot + full-WAL recovery idempotent (the examples/24
//     doubling fix). The per-pair handle column is the single source of
//     truth; no second live-handle set is kept (derive, don't duplicate).
//   - [Graph.AddEdgeHIfAbsent] — insert (src, dst, w) with the explicit
//     `handle` only when [Graph.HasEdgeHandle] is false, so the replay is
//     all-or-nothing per edge.
//   - [Graph.SeedEdgeHandle] — raise the handle high-water counter to at
//     least `next` after recovery so a post-recovery AddEdge never re-mints
//     a handle already live on disk (invariant I5).
//   - [Graph.WalkEdgeHandles] — enumerate every live (src, dst, handle)
//     triple so the snapshot writer can persist the handle column and the
//     per-handle metadata deterministically.
//
// # Concurrency
//
// All four are intended for the single-threaded recovery / snapshot phase.
// HasEdgeHandle and SeedEdgeHandle are individually safe for concurrent
// use (they take the same locks the in-memory write path takes);
// AddEdgeHIfAbsent and WalkEdgeHandles are not (they read-then-write or
// walk the whole adjacency without a global barrier).

import (
	"context"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// HasEdgeHandle reports whether the directed (src, dst) pair carries a
// stored edge whose stable handle equals `handle`. It scans the pair's
// parallel handle column on the adjacency slot — the single source of
// truth for which handles are live on which pair — and returns false when
// handle is 0 (the no-handle sentinel), when either endpoint is unknown to
// the mapper, or when the pair has no slot stamped with that handle.
//
// HasEdgeHandle is the idempotency predicate WAL replay uses: an
// OpAddEdgeH whose handle is already present (loaded from the snapshot or
// applied by an earlier frame) is a no-op, so snapshot + full-WAL recovery
// does not double the edge.
//
// HasEdgeHandle is safe for concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
func (g *Graph[N, W]) HasEdgeHandle(src, dst N, handle uint64) bool {
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.HasEdgeHandleAsOf(src, dst, handle, g.latestCommitted(&cs))
}

// HasEdgeHandleAsOf is [Graph.HasEdgeHandle] resolved at s: whether the edge
// carrying handle on (src, dst) exists as of that snapshot. A nil s reads the
// stored entry, including uncommitted writes.
//
// Safe for concurrent use.
func (g *Graph[N, W]) HasEdgeHandleAsOf(src, dst N, handle uint64, s *Snapshot) bool {
	if handle == 0 {
		return false
	}
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return false
	}
	dstID, ok := g.adj.Mapper().Lookup(dst)
	if !ok {
		return false
	}
	v := g.EntryViewAsOf(srcID, s)
	for i, nb := range v.Neighbours {
		if nb == dstID && i < len(v.Handles) && v.Handles[i] == handle {
			return true
		}
	}
	return false
}

// AddEdgeHIfAbsent inserts a directed edge (src, dst, w) stamped with the
// explicit stable `handle`, but only when no edge with that handle already
// exists on the (src, dst) pair ([Graph.HasEdgeHandle]). When the handle is
// already present the call is a no-op and returns (false, nil): the edge
// was loaded by the snapshot or applied by an earlier WAL frame, so
// re-inserting it would create a spurious parallel duplicate. When the
// handle is absent the edge is inserted via the explicit-handle adjacency
// path ([adjlist.AdjList.AddEdgeH]) and the call returns (true, nil).
//
// AddEdgeHIfAbsent is the replay primitive that makes snapshot + full-WAL
// recovery idempotent without a second live-handle index. It does NOT
// advance the handle counter — the handle is supplied by the durable
// record, not freshly minted; [Graph.SeedEdgeHandle] re-seeds the counter
// once after replay.
//
// A handle of 0 is treated as "no durable identity" and falls back to a
// plain [Graph.AddEdge] so a pre-Stage-2 WAL frame (which carried no
// handle) still replays. AddEdgeHIfAbsent is NOT safe for concurrent use.
//
// It runs as a single-operation transaction (rmp #2947) and claims both
// existing endpoints as [Graph.AddEdge] does: it refuses with an error wrapping
// [ErrDirectWriteConflict], and changes nothing, while another transaction holds
// an uncommitted write on either endpoint's adjacency. The refusal is retryable.
// See [ErrDirectWriteConflict]. Inside a transaction
// ([WriteView.AddEdgeHIfAbsent], the path a durable store commit takes) the same
// claims, and the adjacency's refusal of any write over another transaction's
// uncommitted entry, refuse it with a [*mvcc.Conflict] that dooms that
// transaction instead.
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) AddEdgeHIfAbsent(src, dst N, w W, handle uint64) (inserted bool, err error) {
	if g.bdata != nil {
		wt := w
		err = g.bw(func(ctx context.Context, w BackendWriter[N, W]) (err error) {
			inserted, err = bwAddEdgeHIfAbsent(ctx, w, src, dst, wt, handle)
			return err
		})
		return inserted && err == nil, err
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return false, err
	}
	err = g.direct(func(tx *writeCtx) error {
		var e error
		inserted, e = g.addEdgeHIfAbsentInfo(src, dst, w, handle, 0, tx)
		return e
	})
	if err != nil {
		return false, err
	}
	return inserted, nil
}

// addEdgeHIfAbsentInfo is [Graph.AddEdgeHIfAbsent] inside write transaction tx;
// tx is nil only on a graph whose versioning substrate is disarmed. See
// [writeCtx].
//
// It needs the transaction-carrying form for TWO callers that both run inside a
// write bracket, which is what makes it different from the other replay
// primitives in this file:
//
//   - the Cypher engine's in-memory undo log, whose inverse of a DELETE re-adds
//     the removed instance (cypher/undo_record.go) while the failing statement's
//     bracket is still open;
//   - the durable store's in-memory apply, which replays a transaction's
//     OpAddEdgeH frames inside one bracket (store/txn).
//
// A write on either path that resolved its commit record through the ambient slot
// would publish part of its transaction at another transaction's instant once two
// brackets overlap (rmp #2320).
//
// It CLAIMS both existing endpoints before the adjacency mutation, in one
// test-then-stamp step ([adjVersions.claimAppendPair]), exactly as
// [Graph.appendEdgeInfo] does, and stamps an endpoint the append creates after
// the insert. Until the ACID audit of rmp #2965 it claimed nothing, so a store
// commit's apply built its entry on another transaction's uncommitted one: the
// commit published that transaction's arc, and the transaction's abort then
// restored the stacked entry with the arc still in it. The adjacency itself now
// refuses that write structurally ([adjlist.AdjList] direct_conflict.go); the
// claim is what also orders it against a node removal or another append that
// the stamps record.
//
// A handle already present is a no-op that writes nothing and takes no claim:
// replaying a snapshot-loaded edge costs no stamp. The verdict is taken only
// once both endpoints' adjacency heads admit tx ([adjVersions.admits]) and the
// handle is present in what tx can SEE, because the stored entry also carries
// other transactions' uncommitted ones (ACID audit round 6, finding C1): a
// durable store commit that found a peer's pending identical handle there used
// to be acknowledged with no claim and no WAL record, and its edge was gone
// once the peer aborted.
//
// The read-then-write it performs is NOT made atomic by the transaction: the
// method's contract already says it is not safe for concurrent use, and its
// idempotence is against a snapshot that has already been loaded, not against a
// concurrent writer.
func (g *Graph[N, W]) addEdgeHIfAbsentInfo(src, dst N, w W, handle uint64, label uint32, tx *writeCtx) (inserted bool, err error) {
	// The STORED entry (nil snapshot) first: it is the cheap filter, and an edge
	// absent from it is absent from every view.
	if handle != 0 && g.HasEdgeHandleAsOf(src, dst, handle, nil) {
		if tx == nil {
			return false, nil
		}
		var ids [2]graph.NodeID
		n := 0
		if srcID, ok := g.adj.Mapper().Lookup(src); ok {
			ids[n], n = srcID, n+1
		}
		if src != dst {
			if dstID, ok := g.adj.Mapper().Lookup(dst); ok {
				ids[n], n = dstID, n+1
			}
		}
		if err := g.adjVer.admits(ids, n, tx); err != nil {
			return false, err
		}
		// An edge this transaction, or a replay, already inserted is visible to
		// it whether or not it has committed. Read after the admit, through a
		// view no earlier read of tx has pinned ([Graph.admittedRead], rmp #3032).
		var cs Snapshot
		if g.HasEdgeHandleAsOf(src, dst, handle, g.admittedRead(&cs, tx)) {
			return false, nil
		}
	}
	// The existing endpoints, claimed together so a refusal on either stamps
	// neither and allocates no commit record; see [Graph.appendEdgeInfo] for why
	// the destination is claimed on a directed graph too.
	var srcClaimed, dstClaimed bool
	if tx != nil {
		var ids [2]graph.NodeID
		n := 0
		if srcID, ok := g.adj.Mapper().Lookup(src); ok {
			ids[n], n, srcClaimed = srcID, n+1, true
		}
		if src != dst {
			if dstID, ok := g.adj.Mapper().Lookup(dst); ok {
				ids[n], n, dstClaimed = dstID, n+1, true
			}
		}
		if err := g.adjVer.claimAppendPair(ids, n, tx); err != nil {
			return false, err
		}
	}
	// Endpoints interned through the hooked path BEFORE either insert, so a node this
	// append CREATES is born at the transaction's instant rather than at the beginning
	// of time; see [Graph.internEndpoint] (rmp #2331).
	//
	// This is the path store/txn's OpAddEdgeH apply takes, and therefore the one every
	// DURABLE edge write reaches the graph through. The first fix covered
	// [Graph.addEdgeInfo] alone, which the direct Go API uses; a checkpoint capture
	// then measured the remainder at 154 visible nodes against 71 visible edges, where
	// 142 was owed.
	g.internEndpoint(src, tx)
	if src != dst {
		g.internEndpoint(dst, tx)
	}
	if tx.doomed() {
		return false, tx.err()
	}
	switch {
	case handle == 0:
		err = g.adj.Writer(tx.adjTx()).AddEdge(src, dst, w)
	case label != 0:
		// The fused typed append of store/txn's apply and the WAL replay
		// (rmp #3305): the instance type lands in the new slot's cell.
		err = g.adj.Writer(tx.adjTx()).AppendEdge(src, dst, w, handle, label, true, nil)
	default:
		err = g.adj.Writer(tx.adjTx()).AddEdgeH(src, dst, w, handle)
	}
	if err != nil {
		return false, adjErr(tx, err)
	}
	// An endpoint this append CREATED is stamped after the insert, because its id
	// did not exist before it; see [adjVersions.claimAppend].
	if tx != nil {
		if !srcClaimed {
			if srcID, ok := g.adj.Mapper().Lookup(src); ok {
				g.adjVer.stampAppend(srcID, tx)
			}
		}
		if src != dst && !dstClaimed {
			if dstID, ok := g.adj.Mapper().Lookup(dst); ok {
				g.adjVer.stampAppend(dstID, tx)
			}
		}
	}
	// Invalidate every CSR-position-keyed cache at SOURCE; see [Graph.AddEdge].
	g.topoGeneration.Add(1)
	return true, nil
}

// SeedEdgeHandle raises the per-graph stable-handle high-water counter so
// the next [Graph.AddEdgeH] returns a value strictly greater than `next-1`
// — i.e. at least `next`. It is called once at the end of recovery with
// max(live handle)+1 so a post-recovery edge creation never re-mints a
// handle that is already live on disk (invariant I5: handles stay unique
// and monotone across a reopen).
//
// The operation is monotone: seeding with a value at or below the current
// counter is a no-op, so calling it with a stale `next` cannot rewind the
// counter. SeedEdgeHandle is safe for concurrent use, though recovery
// calls it from the single load goroutine.
func (g *Graph[N, W]) SeedEdgeHandle(next uint64) {
	if next == 0 {
		return
	}
	// Raise the counter to next-1 so the following Add(1) yields next. The
	// counter lives in the ADJACENCY (rmp #2317) and holds the last HANDED-OUT
	// handle, so to make the next handout >= next it must be >= next-1.
	g.adj.SeedHandleSeq(next - 1)
}

// EdgeHandleTriple is one live durable edge identity: the (src, dst)
// endpoint NodeIDs and the stable handle stamped on that slot. Emitted by
// [Graph.WalkEdgeHandles] for the snapshot writer.
type EdgeHandleTriple struct {
	Src    graph.NodeID
	Dst    graph.NodeID
	Handle uint64
}

// WalkEdgeHandles calls fn once for every live directed edge slot that
// carries a non-zero stable handle. It returns early if fn returns false.
// Slots with a 0 handle (the no-handle sentinel, e.g. a pre-Stage-2 edge) are skipped: there is no durable identity to
// persist for them.
//
// The walk is the snapshot writer's enumeration of the adjacency handle
// column. It iterates source nodes in the underlying mapper's [Walk] order
// — the exact order the CSR, labels and properties snapshot writers use —
// and within each source in adjacency slot order (insertion order). That
// makes the persisted edgehandles.bin component byte-stable across writes
// of the same logical state and aligned with the CSR component, honouring
// the cross-process byte-equality contract the snapshot relies on.
//
// WalkEdgeHandles is NOT safe for concurrent use with mutations on g.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
func (g *Graph[N, W]) WalkEdgeHandles(fn func(EdgeHandleTriple) bool) {
	var cs Snapshot // the read position: newest committed (rmp #2965)
	g.WalkEdgeHandlesAsOf(g.latestCommitted(&cs), fn)
}

// walkEdgeHandlesRaw is the present-state body of [Graph.WalkEdgeHandles], reading the newest
// stored entry including uncommitted writes; [Graph.WalkEdgeHandlesAsOf] uses it
// for a nil snapshot.
func (g *Graph[N, W]) walkEdgeHandlesRaw(fn func(EdgeHandleTriple) bool) {
	adj := g.adj
	adj.Mapper().Walk(func(srcID graph.NodeID, _ N) bool {
		neighbours, _, handles := adj.LoadEntryH(srcID)
		if handles == nil {
			return true
		}
		for i, dstID := range neighbours {
			if i >= len(handles) {
				break
			}
			h := handles[i]
			if h == 0 {
				continue
			}
			if !fn(EdgeHandleTriple{Src: srcID, Dst: dstID, Handle: h}) {
				return false
			}
		}
		return true
	})
}

// EdgeLabelsByHandleID returns the labels recorded for the edge identified
// by `handle` on the directed (srcID, dstID) NodeID pair, resolving NodeIDs
// directly rather than through the natural key. It is the NodeID-keyed
// dual of [Graph.EdgeLabelsByHandle] used by the snapshot writer, which
// walks the adjacency by NodeID and must not pay a Resolve→Lookup round
// trip per handle. Returns nil when handle is 0, the handle was never
// labelled, or no handle store exists for the pair.
//
// EdgeLabelsByHandleID is safe for concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabelsByHandleID(srcID, dstID graph.NodeID, handle uint64) []string {
	if g.bdata != nil {
		rel, _, found := g.bRel(nil, nil, srcID, dstID, handle, false)
		return relLabels(rel, found)
	}
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.EdgeLabelsByHandleIDAsOf(srcID, dstID, handle, g.latestCommitted(&cs))
}

// EdgeLabelsByHandleIDAsOf is [Graph.EdgeLabelsByHandleID] as the instance
// stood at snap. A nil snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgeLabelsByHandleIDAsOf(srcID, dstID graph.NodeID, handle uint64, snap *Snapshot) []string {
	if g.bdata != nil {
		rel, _, found := g.bRel(snap, nil, srcID, dstID, handle, false)
		return relLabels(rel, found)
	}
	if handle == 0 {
		return nil
	}
	// The first instance type lives in the slot's cell (rmp #3305); the map
	// holds only the rest, and is not consulted at all while nothing was ever
	// written to it ([Graph.handleTypesInMap]).
	il, inSlot := g.slotInstanceAsOf(srcID, dstID, handle, snap)
	var bag labelBag
	ok := false
	if g.handleTypesInMap() {
		k := edgeKey{src: srcID, dst: dstID}
		sh := g.edgeHandleLabelShardFor(k)
		// Shared, not exclusive: nothing below mutates the shard, and the CSR
		// column build calls this once per edge from many goroutines at once
		// (rmp #3292: 97% of mutex delay at 64 workers under an exclusive lock).
		// Held until the names are built: the bag's small tier aliases a
		// backing the writer may change in place.
		sh.mu.RLock()
		defer sh.mu.RUnlock()
		// Inline rather than through handleLabelBagAsOf: each extra call frame
		// returning a 40-byte bag cost 3.6 ns on
		// BenchmarkEdgeSideRead_LabelsByHandle. Indexing the nil OUTER map is
		// deliberate — Go returns the zero instMap, whose get reports "no record".
		im := sh.m[k]
		bag, ok = im.get(handle)
		if snap != nil && !sh.v.empty() {
			bag, ok = sh.v.asOfSnap(edgeHandleKey{pair: k, handle: handle}, bag, ok, snap, snap.startTS, snap.txID)
		}
	}
	if !ok && !inSlot {
		return nil
	}
	n := bag.len()
	if inSlot {
		n++
	}
	out := make([]string, 0, n)
	if inSlot {
		if name, ok := g.reg.Resolve(il); ok {
			out = append(out, name)
		}
	}
	bag.forEach(func(lid LabelID) {
		if inSlot && lid == il {
			return
		}
		if name, ok := g.reg.Resolve(lid); ok {
			out = append(out, name)
		}
	})
	return out
}

// EdgePropertiesByHandleID returns the property map of the edge identified by
// `handle` on the directed (srcID, dstID) NodeID pair: the cells of its
// adjacency slot (rmp #3137). It is the NodeID-keyed dual of
// [Graph.EdgePropertiesByHandle] used by the snapshot writer. Returns nil when
// handle is 0, no slot of srcID towards dstID carries handle, or the
// relationship carries no property.
//
// EdgePropertiesByHandleID is safe for concurrent use.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertiesByHandleID(srcID, dstID graph.NodeID, handle uint64) map[string]PropertyValue {
	if g.bdata != nil {
		_, props, _ := g.bRel(nil, nil, srcID, dstID, handle, true)
		return props
	}
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.EdgePropertiesByHandleIDAsOf(srcID, dstID, handle, g.latestCommitted(&cs))
}

// EdgePropertiesByHandleIDAsOf is [Graph.EdgePropertiesByHandleID] as the
// instance stood at snap. A nil snapshot reads the current value; see
// snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertiesByHandleIDAsOf(srcID, dstID graph.NodeID, handle uint64, snap *Snapshot) map[string]PropertyValue {
	if g.bdata != nil {
		_, props, _ := g.bRel(snap, nil, srcID, dstID, handle, true)
		return props
	}
	var out map[string]PropertyValue
	g.forEachEdgePropertyByHandleIDAsOf(srcID, dstID, handle, snap, func(pid PropertyKeyID, v PropertyValue) {
		name, ok := g.pkeys.Resolve(pid)
		if !ok {
			return
		}
		if out == nil {
			out = make(map[string]PropertyValue, 4)
		}
		out[name] = v
	})
	return out
}

// EdgePropertyByHandleIDAsOf returns the value recorded under key for the edge
// identified by handle on the directed (srcID, dstID) NodeID pair, as the
// instance stood at snap. A nil snapshot reads the current value. The boolean
// reports whether the instance carries that key at all; it is false when handle
// is 0, the key name was never interned, no slot carries handle, or the slot
// carries no value for the key.
//
// It is the SINGLE-KEY dual of [Graph.EdgePropertiesByHandleIDAsOf] and returns
// exactly the PropertyValue that map would hold under key: the two read the same
// cell of the same slot of the same entry version, and differ only in that this
// one reads one cell instead of enumerating the slot. The map builder drops a
// cell whose PropertyKeyID does not resolve to a name; this one starts from the
// name and fails when it is not interned, which is the same set of keys viewed
// from the other side of the registry. It exists so a caller that needs ONE property of a bound parallel
// instance does not allocate the whole map to read one cell (rmp #2388).
//
// EdgePropertyByHandleIDAsOf is safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) EdgePropertyByHandleIDAsOf(srcID, dstID graph.NodeID, handle uint64, key string, snap *Snapshot) (PropertyValue, bool) {
	if g.bdata != nil {
		_, props, _ := g.bRel(snap, nil, srcID, dstID, handle, true)
		v, ok := props[key]
		return v, ok
	}
	if handle == 0 {
		return PropertyValue{}, false
	}
	pid, known := g.pkeys.Lookup(key)
	if !known {
		return PropertyValue{}, false
	}
	// The body of handleCellSlot and edgePropCols.get, written out: this is
	// the per-relationship read of every Cypher `r.k`, and the two calls cost
	// a fifth of it (rmp #3137, BenchmarkEdgePropertyByHandle).
	var v adjlist.EntryView[W]
	if snap == nil {
		v = g.adj.LoadEntryView(srcID) // the stored entry; see [Graph.EntryViewAsOf]
	} else {
		v = g.EntryViewAsOf(srcID, snap)
	}
	pv := propsOf(v.Aux)
	hs := v.Handles
	if pv.none() || len(hs) != len(v.Neighbours) {
		return PropertyValue{}, false
	}
	slot := -1
	if len(hs) < handleIndexMinDegree {
		for i, x := range hs {
			if x == handle {
				slot = i
				break
			}
		}
	} else {
		slot = slotOfHandle(pv.hidxRef(), hs, handle)
	}
	if slot < 0 || v.Neighbours[slot] != dstID || slot >= pv.lenOrZero() {
		return PropertyValue{}, false
	}
	if f := pv.f; f != nil {
		// The frozen form of the dense-column fast path below (rmp #3372): a
		// dense, unpacked column of a scalar or boxed kind is read straight
		// from the directory, its validity word and its value cell. The
		// get -> locate -> cellValue chain is not inlined and made the read
		// 2-7 ns slower than the write form's fast path (rmp #3361). Every
		// other shape takes [edgePropFrozen.locate] and
		// [edgePropFrozen.cellValue], exactly as [edgePropFrozen.get] does.
		// slot < length was checked above.
		w := f.words
		length := int(w[0] >> 32)
		for i := range int(uint32(w[0])) {
			j := 1 + frozenDirWords*i
			d0 := w[j]
			if PropertyKeyID(uint32(d0)) != pid {
				continue
			}
			if flags := uint8(d0 >> 40); flags&(frozenSparse|frozenPacked) == 0 {
				off := int(uint32(w[j+2]))
				if flags&frozenHasValid != 0 {
					if w[off+slot>>6]&(1<<(uint(slot)&63)) == 0 {
						continue
					}
					off += words(length)
				}
				switch PropertyKind(d0 >> 32) {
				case PropInt64:
					return Int64Value(int64(w[off+slot])), true
				case PropFloat64:
					return Float64Value(math.Float64frombits(w[off+slot])), true
				case PropString:
					return StringValue(f.str(off, slot)), true
				case PropBool, dateKind: // bit-packed and half-word cells: locate below
				default: // a boxed kind: the cell is in the boxed tail
					return (*f.boxed)[int(w[j+2]>>32)+slot], true
				}
			}
			if c, ok := f.locate(i, slot, length); ok {
				return f.cellValue(&c), true
			}
		}
		return PropertyValue{}, false
	}
	b := pv.h
	var tmp edgePropColumn
	for i := range b.cols {
		c := &b.cols[i]
		if c.key != pid {
			continue
		}
		// An unshared dense column of a scalar kind is read in place: the
		// slotValue -> backingIndex -> slotValid chain is not inlined, and on a
		// degree-16 read it cost a sixth of the read (rmp #3138). The test is
		// slotValid's dense arm; every other shape takes the general path.
		if (i >= maxSharedCols || b.shr&(1<<uint(i)) == 0) && !c.sparse && slot < c.length && c.denseValid(slot) {
			switch c.kind {
			case PropInt64:
				return Int64Value(int64(cellAt[uint64](c, slot))), true
			case PropFloat64:
				return Float64Value(math.Float64frombits(cellAt[uint64](c, slot))), true
			case PropString:
				return StringValue(cellAt[string](c, slot)), true
			}
		}
		if pv, ok := b.colAt(i, &tmp).slotValue(slot); ok {
			return pv, true
		}
	}
	return PropertyValue{}, false
}

// denseValid is the validity test of a DENSE column's in-range slot, the
// dense arm of [edgePropColumn.slotValid], small enough to inline: an omitted
// bitmap means every slot is present.
func (col *edgePropColumn) denseValid(slot int) bool {
	if col.valid == nil {
		return true
	}
	w := slot >> 6
	return w < len(col.valid) && col.valid[w]&(1<<(uint(slot)&63)) != 0
}

// SetEdgeLabelByHandleID attaches `name` to the edge identified by `handle`
// on the directed (srcID, dstID) NodeID pair, resolving by NodeID rather
// than natural key. It is the NodeID-keyed dual of
// [Graph.SetEdgeLabelByHandle] used by the snapshot/WAL recovery path,
// which has already restored the mapper by NodeID and must not pay a
// Resolve→Lookup round trip. It refuses with an error wrapping
// [ErrEdgeHandleNotFound], changing nothing, when no slot of srcID towards
// dstID carries handle (handle 0 included).
//
// SetEdgeLabelByHandleID is safe for concurrent use.
//
// It refuses a relationship type longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748). The error return is a
// breaking change: SetEdgeLabelByHandleID used to return nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the instance's per-handle types. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) SetEdgeLabelByHandleID(srcID, dstID graph.NodeID, handle uint64, name string) error {
	if g.bdata != nil {
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			rel, err := bwHandleID(ctx, w, srcID, dstID, handle)
			if err != nil {
				return err
			}
			return bwSetRelLabel(rel, true, name)
		})
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	if err := CheckToken("relationship type", name); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error {
		return g.setEdgeLabelByHandleIDInfo(srcID, dstID, handle, name, tx)
	})
}

// setEdgeLabelByHandleIDInfo is [Graph.SetEdgeLabelByHandleID] inside write transaction tx; tx is
// nil only on a graph whose versioning substrate is disarmed. See [writeCtx].
func (g *Graph[N, W]) setEdgeLabelByHandleIDInfo(srcID, dstID graph.NodeID, handle uint64, name string, tx *writeCtx) error {
	if err := CheckToken("relationship type", name); err != nil {
		return err
	}
	if err := g.requireEdgeSlot(srcID, dstID, handle, tx); err != nil {
		return err
	}
	return g.setEdgeLabelByHandleIDRaw(srcID, dstID, handle, name, tx)
}

// setEdgeLabelByHandleIDRaw is [Graph.setEdgeLabelByHandleIDInfo] without the
// slot test. The snapshot restore ([Graph.restoreEdgeHandle]) applies its label
// records through it, so a record whose handle names no slot loads as it did
// before rmp #3137 refused such a live write.
func (g *Graph[N, W]) setEdgeLabelByHandleIDRaw(srcID, dstID graph.NodeID, handle uint64, name string, tx *writeCtx) error {
	return g.setEdgeLabelByHandleMode(srcID, dstID, handle, name, false, tx)
}

// SetEdgePropertyByHandleID records key=value on the edge identified by
// `handle` on the directed (srcID, dstID) NodeID pair. It is the
// NodeID-keyed dual of [Graph.SetEdgePropertyByHandle] used by the
// snapshot/WAL recovery path. It refuses with an error wrapping
// [ErrEdgeHandleNotFound], changing nothing, when no slot of srcID towards
// dstID carries handle (handle 0 included).
//
// This method is intentionally called only by the snapshot/WAL recovery
// path and bypasses the SchemaValidator: values replayed here were
// validated at the time of the original write and must not fail during
// recovery.
//
// SetEdgePropertyByHandleID is safe for concurrent use.
//
// It refuses a property key longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748). The error return is a
// breaking change: SetEdgePropertyByHandleID used to return nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on srcID's adjacency entry. The
// refusal is retryable. See [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) SetEdgePropertyByHandleID(srcID, dstID graph.NodeID, handle uint64, key string, value PropertyValue) error {
	if g.bdata != nil {
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			if _, err := bwHandleID(ctx, w, srcID, dstID, handle); err != nil {
				return err
			}
			return w.SetRelProperty(ctx, handle, key, value)
		})
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	if err := CheckToken("property key", key); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error {
		return g.setEdgePropertyByHandleIDInfo(srcID, dstID, handle, key, value, tx)
	})
}

// setEdgePropertyByHandleIDInfo is [Graph.SetEdgePropertyByHandleID] inside write transaction tx; tx is
// nil only on a graph whose versioning substrate is disarmed. See [writeCtx].
func (g *Graph[N, W]) setEdgePropertyByHandleIDInfo(srcID, dstID graph.NodeID, handle uint64, key string, value PropertyValue, tx *writeCtx) error {
	if err := CheckToken("property key", key); err != nil {
		return err
	}
	return g.setEdgePropertyBySlot(srcID, dstID, handle, g.pkeys.intern(key), value, tx)
}

// DelEdgePropertyByHandleID removes exactly key from the edge identified by
// `handle` on the directed (srcID, dstID) NodeID pair: the cell of its
// adjacency slot. It
// is the NodeID-keyed dual of [Graph.DelEdgePropertyByHandle], provided for
// parity with the other durable NodeID-keyed setters; the WAL recovery path
// itself uses the natural-key [Graph.DelEdgePropertyByHandle] because its
// endpoints are codec-decoded natural keys at replay time. It is a no-op when
// the relationship does not carry key, and refuses with an error wrapping
// [ErrEdgeHandleNotFound], changing nothing, when no slot of srcID towards
// dstID carries handle (handle 0 included).
//
// DelEdgePropertyByHandleID is safe for concurrent use.
//
// It refuses a property key longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong] and changes nothing (rmp #2748): no such token can exist,
// and the WAL-backed store refuses the same call. The error return is a
// breaking change: DelEdgePropertyByHandleID used to return nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on srcID's adjacency entry. The
// refusal is retryable. See [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) DelEdgePropertyByHandleID(srcID, dstID graph.NodeID, handle uint64, key string) error {
	if g.bdata != nil {
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			if _, err := bwHandleID(ctx, w, srcID, dstID, handle); err != nil {
				return err
			}
			return w.RemoveRelProperty(ctx, handle, key)
		})
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	if err := CheckToken("property key", key); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error {
		return g.delEdgePropertyByHandleIDInfo(srcID, dstID, handle, key, tx)
	})
}

// delEdgePropertyByHandleIDInfo is [Graph.DelEdgePropertyByHandleID] inside write transaction tx; tx is
// nil only on a graph whose versioning substrate is disarmed. See [writeCtx].
//
// It returns an error wrapping [ErrEdgeHandleNotFound], before any state
// changes, when no slot carries handle, and nil otherwise: a conflict refusal
// is recorded on tx.
func (g *Graph[N, W]) delEdgePropertyByHandleIDInfo(srcID, dstID graph.NodeID, handle uint64, key string, tx *writeCtx) error {
	if err := g.requireEdgeSlot(srcID, dstID, handle, tx); err != nil {
		return err
	}
	pid, ok := g.pkeys.Lookup(key)
	if !ok {
		// The key was never interned, so the slot cannot carry it.
		return nil
	}
	return g.delEdgePropertyBySlot(srcID, dstID, handle, pid, tx)
}

// WalkEdgeHandlesAsOf is [Graph.WalkEdgeHandles] resolving every node's adjacency AS
// OF s rather than as of the present (rmp #2310).
//
// A nil snapshot walks the current entries, so it is exactly [Graph.WalkEdgeHandles]
// and a caller may pass whatever it has.
//
// It exists for the checkpoint capture, which must read every structure at ONE
// transactional instant while writers keep committing. The unversioned form reads
// each node's LIVE entry, so a capture using it would fold the handles of a
// transaction that committed part-way through the walk — the partial-transaction
// image that the exclusion this task removes used to prevent.
//
// Nodes are visited in mapper order, which is the order the unversioned form uses;
// a node that did not exist at s simply has no entry as of s and contributes
// nothing, so existence needs no separate test here.
//
// Safe for concurrent use.
func (g *Graph[N, W]) WalkEdgeHandlesAsOf(s *Snapshot, fn func(EdgeHandleTriple) bool) {
	if s == nil {
		g.walkEdgeHandlesRaw(fn)
		return
	}
	adj := g.adj
	adj.Mapper().Walk(func(srcID graph.NodeID, _ N) bool {
		v := adj.EntryViewAsOf(srcID, s.startTS, s.txID)
		if v.Handles == nil {
			return true
		}
		for i, dstID := range v.Neighbours {
			if i >= len(v.Handles) {
				break
			}
			h := v.Handles[i]
			if h == 0 {
				continue
			}
			if !fn(EdgeHandleTriple{Src: srcID, Dst: dstID, Handle: h}) {
				return false
			}
		}
		return true
	})
}
