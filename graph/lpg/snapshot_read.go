package lpg

// snapshot_read.go — the versioned read surface (rmp #2289, MVCC P4b).
//
// Every accessor here takes a *Snapshot, and nil means "the current stored
// value with no version walk". The plain accessors elsewhere in the package
// delegate here with nil, so there is ONE implementation per read rather than
// two that can drift apart.
//
// # Why nil is the writer's snapshot
//
// A writer inside the visibility barrier applies its changes EAGERLY and must
// see them — read-your-own-writes within a statement is what MERGE, DELETE and
// SET all depend on. Its own versions are stamped with an in-flight transaction
// id, so a versioned read would step back over them and hand the writer the
// state it started from. Reading the current value is not a shortcut for a
// writer; it is the only correct answer.
//
// # What is still NOT snapshot-consistent, and where that is resolved
//
// These accessors answer what an OBJECT contains. They do not answer which
// objects a scan should consider: the label bitmap index, the property indexes,
// the tombstone set, the node mapper and the count store are not versioned, so
// a scan driven by one of them can see a candidate set from a later instant.
// That is the candidate-set discipline of P4c (rmp #2290), and until it lands
// the barrier is still what closes the gap.

import (
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/scalarseam"
)

// ── node labels ──────────────────────────────────────────────────────────────

// NodeLabelsByIDAsOf returns the names of every label id carried at s, in
// unspecified order, or nil when it carried none.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodeLabelsByIDAsOf(id graph.NodeID, s *Snapshot) []string {
	if g.bdata != nil {
		return g.bLabelsByID(s, nil, id)
	}
	var out []string
	g.withLabelBag(id, s, func(bag labelBag) {
		if bag.len() == 0 {
			return
		}
		out = make([]string, 0, bag.len())
		bag.forEach(func(lid LabelID) {
			if name, ok := g.reg.Resolve(lid); ok {
				out = append(out, name)
			}
		})
	})
	return out
}

// NodeLabelsAsOf is [Graph.NodeLabelsByIDAsOf] keyed by the external node key.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodeLabelsAsOf(n N, s *Snapshot) []string {
	if g.bdata != nil {
		return g.bLabels(s, nil, n)
	}
	id, ok := g.adj.Mapper().Lookup(n)
	if !ok {
		return nil
	}
	return g.NodeLabelsByIDAsOf(id, s)
}

// HasNodeLabelByIDAsOf reports whether id carried the named label at s.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) HasNodeLabelByIDAsOf(id graph.NodeID, name string, s *Snapshot) bool {
	if g.bdata != nil {
		return slices.Contains(g.bLabelsByID(s, nil, id), name)
	}
	lid, ok := g.reg.Lookup(name)
	if !ok {
		return false
	}
	return g.HasNodeLabelIDAsOf(id, lid, s)
}

// HasNodeLabelIDAsOf is [Graph.HasNodeLabelByIDAsOf] for a label already
// resolved to its interned id, for a caller that holds the id and would
// otherwise pay a name round trip per call (the commit-time index fan-out, rmp
// #2931).
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) HasNodeLabelIDAsOf(id graph.NodeID, lid LabelID, s *Snapshot) bool {
	if g.bdata != nil {
		name, known := g.reg.Resolve(lid)
		return known && slices.Contains(g.bLabelsByID(s, nil, id), name)
	}
	// Written out for the same reason as [Graph.NodePropertyByIDAsOf]: this is a
	// per-ROW predicate on every labelled scan. The membership test runs INSIDE
	// the lock, because the bag aliases the stored backing array; see
	// [Graph.withLabelBag].
	// The gate is the shard's own side map, read UNDER the lock. A graph-level
	// counter sampled BEFORE the lock is fast and wrong: a writer can create
	// the first version in between, and the reader then takes the raw current
	// value here and the pre-write value at the next node. See
	// [Graph.propBagAsOf].
	sh := g.nodeLabelShardFor(id)
	sh.mu.RLock()
	bag := sh.m[id]
	if s != nil && sh.d != nil {
		// Through the SNAPSHOT (rmp #2420/#2378). This predicate is what
		// ReadView.HasNodeLabel resolves to, and it used to pass only the
		// timestamps — so it read each record's MUTABLE commit stamp live and
		// never consulted [Snapshot.visible]. The verdict memo was wired into
		// [Graph.withLabelBag] and [Graph.EntryViewAsOf] but not here, which is
		// why TestIsolation_CrossSubstructure_EdgeImpliesLabels kept tearing after
		// #2378 was closed: its two label reads go through THIS function, so they
		// never saw the pinned verdict at all.
		bag = g.labelBagAsOfLockedSnap(sh, id, s, s.startTS, s.txID)
	}
	present := bag.has(lid)
	sh.mu.RUnlock()
	return present
}

// HasNodeLabelAsOf is [Graph.HasNodeLabelByIDAsOf] keyed by the external node
// key.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) HasNodeLabelAsOf(n N, name string, s *Snapshot) bool {
	if g.bdata != nil {
		return slices.Contains(g.bLabels(s, nil, n), name)
	}
	id, ok := g.adj.Mapper().Lookup(n)
	if !ok {
		return false
	}
	return g.HasNodeLabelByIDAsOf(id, name, s)
}

// withLabelBag resolves a node's label bag as of s and hands it to fn WHILE THE
// SHARD READ LOCK IS HELD.
//
// The lock is not an implementation detail here. The bag is returned by value
// but its small tier is a slice header over the STORED backing array, so
// consuming it after the lock is released races a concurrent writer's in-place
// mutation — `-race` reported exactly that, a write in labelBag.del against a
// read in labelBag.has. Every accessor that CONSUMES a bag rather than copying
// a scalar out of it goes through this.
//
// fn must not touch this shard again: sync.RWMutex is not re-entrant, and a
// writer arriving in between deadlocks the pair. Reading a DIFFERENT structure
// (the label registry, the existence records) is fine and is what the callers
// do.
func (g *Graph[N, W]) withLabelBag(id graph.NodeID, s *Snapshot, fn func(labelBag)) {
	sh := g.nodeLabelShardFor(id)
	startTS, txID, walk := snapshotTimes(s)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	if !walk || sh.d == nil {
		fn(sh.m[id])
		return
	}
	fn(g.labelBagAsOfLockedSnap(sh, id, s, startTS, txID))
}

// labelBagTest applies pred to a node's label bag as of s, under the shard
// lock. pred must be pure; see [Graph.withLabelBag].
func (g *Graph[N, W]) labelBagTest(id graph.NodeID, s *Snapshot, pred func(labelBag) bool) bool {
	out := false
	g.withLabelBag(id, s, func(b labelBag) { out = pred(b) })
	return out
}

// ── node properties ──────────────────────────────────────────────────────────

// NodePropertiesByIDAsOf returns a map of every property id carried at s, or
// nil when it carried none.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodePropertiesByIDAsOf(id graph.NodeID, s *Snapshot) map[string]PropertyValue {
	if g.bdata != nil {
		return g.bPropsByID(s, nil, id)
	}
	var out map[string]PropertyValue
	g.withPropBag(id, s, func(bag propBag) {
		if bag.len() == 0 {
			return
		}
		out = make(map[string]PropertyValue, bag.len())
		bag.forEach(func(pid PropertyKeyID, v PropertyValue) {
			if name, ok := g.pkeys.Resolve(pid); ok {
				out[name] = v
			}
		})
	})
	return out
}

// NodePropertiesAsOf is [Graph.NodePropertiesByIDAsOf] keyed by the external
// node key.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodePropertiesAsOf(n N, s *Snapshot) map[string]PropertyValue {
	if g.bdata != nil {
		return g.bProps(s, nil, n)
	}
	id, ok := g.adj.Mapper().Lookup(n)
	if !ok {
		return nil
	}
	return g.NodePropertiesByIDAsOf(id, s)
}

// NodePropertyByIDAsOf returns the value id carried under key at s.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodePropertyByIDAsOf(id graph.NodeID, key string, s *Snapshot) (PropertyValue, bool) {
	if g.bdata != nil {
		return g.bPropByID(s, nil, id, key)
	}
	pid, ok := g.pkeys.Lookup(key)
	if !ok {
		return PropertyValue{}, false
	}
	return g.NodePropertyIDAsOf(id, pid, s)
}

// NodePropertyIDAsOf is [Graph.NodePropertyByIDAsOf] for a property key already
// resolved to its interned id; see [Graph.HasNodeLabelIDAsOf].
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodePropertyIDAsOf(id graph.NodeID, pid PropertyKeyID, s *Snapshot) (PropertyValue, bool) {
	if g.bdata != nil {
		key, known := g.pkeys.Resolve(pid)
		if !known {
			return PropertyValue{}, false
		}
		return g.bPropByID(s, nil, id, key)
	}
	// The fast path is written out HERE rather than delegated through
	// propBagAsOf, and that is measured: this is the per-ROW accessor of a
	// scalar projection, so two extra call frames returning a 32-byte bag cost
	// 21 ns per row — 23 % of BenchmarkEngReadProjectLargeSerial over 60 000
	// rows. Both the GATE and the lookup run inside the lock: the gate because
	// sampling it before would let a write land in between and tear the read
	// (see [Graph.propBagAsOf]), the lookup because the bag aliases the stored
	// backing array (see [Graph.withLabelBag]).
	sh := g.nodePropShardFor(id)
	sh.mu.RLock()
	bag := sh.m[id]
	if s != nil && sh.d != nil {
		// Through the SNAPSHOT (rmp #2420), not the bare timestamps: the record's
		// TS is mutable and flips at commit, so two reads of one snapshot that
		// straddle that flip classify the same transaction differently and observe
		// a partial one. See [Graph.propBagAsOfLockedSnap].
		bag = g.propBagAsOfLockedSnap(sh, id, s, s.startTS, s.txID)
	}
	v, ok2 := bag.get(pid)
	sh.mu.RUnlock()
	return v, ok2
}

// NodePropertyStringIDAsOf is [Graph.NodePropertyIDAsOf] for a caller that only
// compares string values: it returns the string without boxing it into a
// [PropertyValue], so it allocates nothing on the current-version path. isString
// is false when the property holds another kind; ok is false when it is absent.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodePropertyStringIDAsOf(id graph.NodeID, pid PropertyKeyID, s *Snapshot) (str string, isString, ok bool) {
	if g.bdata != nil {
		key, known := g.pkeys.Resolve(pid)
		if !known {
			return "", false, false
		}
		return bStringOf(g.bPropByID(s, nil, id, key))
	}
	// The same lock and snapshot visibility as [Graph.NodePropertyIDAsOf], but the
	// version chain is walked for pid alone ([propStringAsOfLockedSnap]) instead of
	// rebuilding the whole bag, which cloned it for every node a later commit had
	// touched.
	sh := g.nodePropShardFor(id)
	sh.mu.RLock()
	if s != nil && sh.d != nil {
		str, isString, ok = propStringAsOfLockedSnap(sh, id, pid, s)
	} else {
		bag := sh.m[id]
		str, isString, ok = bag.getString(pid)
	}
	sh.mu.RUnlock()
	return str, isString, ok
}

// propStringAsOfLockedSnap is [Graph.propBagAsOfLockedSnap] followed by
// [propBag.getString], restricted to the one key pid. The chain walk visits the
// same undo records in the same order and stops at the same visible one; an undo
// on another key cannot change pid's value, so applying only pid's undos yields
// the value the rebuilt bag would hold, and allocates nothing. The caller holds
// the shard's read lock.
func propStringAsOfLockedSnap(sh *nodePropShard, id graph.NodeID, pid PropertyKeyID, snap *Snapshot) (string, bool, bool) {
	cur := sh.m[id]
	undone, present := false, false
	var val PropertyValue
	for d := sh.d[id]; d != nil; d = d.next {
		if snap.visible(d.info, d.ts, snap.startTS, snap.txID) {
			break
		}
		if d.key != pid {
			continue
		}
		switch d.action {
		case undoSetProp:
			undone, present, val = true, true, d.prev
		case undoDelProp:
			undone, present, val = true, false, PropertyValue{}
		}
	}
	if !undone {
		return cur.getString(pid)
	}
	if !present {
		return "", false, false
	}
	if val.kind != PropString {
		return "", false, true
	}
	str, _ := val.v.(string)
	return str, true, true
}

// NodePropertyScalarByIDAsOf is [Graph.NodePropertyByIDAsOf] without boxing: it
// returns the value id carried under key at s as a [PropertyScalar], so an
// int64, float64, bool or string read allocates nothing on the current-version
// path. A PropTime, PropBytes or PropList value is reported by kind only; read
// it with [Graph.NodePropertyByIDAsOf]. ok is false when the property is absent.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodePropertyScalarByIDAsOf(id graph.NodeID, key string, s *Snapshot) (PropertyScalar, bool) {
	if g.bdata != nil {
		pv, ok := g.bPropByID(s, nil, id, key)
		if !ok {
			return PropertyScalar{}, false
		}
		return scalarOf(pv), true
	}
	pid, ok := g.pkeys.Lookup(key)
	if !ok {
		return PropertyScalar{}, false
	}
	// The same lock and snapshot visibility as [Graph.NodePropertyIDAsOf]; the
	// version chain is walked for pid alone, as [Graph.NodePropertyStringIDAsOf]
	// does, instead of rebuilding the whole bag.
	sh := g.nodePropShardFor(id)
	sh.mu.RLock()
	var (
		sv      PropertyScalar
		present bool
	)
	if s != nil && sh.d != nil {
		sv, present = propScalarAsOfLockedSnap(sh.m[id], sh.d[id], pid, s)
	} else {
		bag := sh.m[id]
		sv, present = bag.getScalar(pid)
	}
	sh.mu.RUnlock()
	return sv, present
}

// nodePropScalarsInline is the number of keys [Graph.NodePropertyScalarsByIDAsOf]
// resolves without allocating.
const nodePropScalarsInline = 8

// NodePropertyScalarsByIDAsOf reads several properties of id at s in one call
// (rmp #3336): out[i] and present[i] are exactly what
// [Graph.NodePropertyScalarByIDAsOf] returns for keys[i] at s. out and present
// must be at least as long as keys.
//
// It takes the node's property-shard read lock and looks the node up once for
// all the keys, instead of once per key, and decodes a wide bag's header once.
// The keys are read under that one lock, so the answers are also mutually
// consistent when s is nil. It allocates nothing for up to eight keys.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodePropertyScalarsByIDAsOf(id graph.NodeID, keys []string, s *Snapshot, out []PropertyScalar, present []bool) {
	if g.bdata != nil {
		g.bScalars(s, nil, id, keys, out, present)
		return
	}
	var (
		pidBuf   [nodePropScalarsInline]PropertyKeyID
		knownBuf [nodePropScalarsInline]bool
	)
	pids, known := pidBuf[:0], knownBuf[:0]
	if len(keys) > nodePropScalarsInline {
		pids, known = make([]PropertyKeyID, 0, len(keys)), make([]bool, 0, len(keys))
	}
	for _, k := range keys {
		pid, ok := g.pkeys.Lookup(k)
		pids, known = append(pids, pid), append(known, ok)
	}
	// The same lock, snapshot gate and per-key version walk as
	// [Graph.NodePropertyScalarByIDAsOf]; a node with no undo record reads its
	// current bag, which is what that walk reads for it.
	sh := g.nodePropShardFor(id)
	sh.mu.RLock()
	if head := snapUndoHead(sh, id, s); head != nil {
		cur := sh.m[id]
		for i, pid := range pids {
			if known[i] {
				out[i], present[i] = propScalarAsOfLockedSnap(cur, head, pid, s)
			} else {
				out[i], present[i] = PropertyScalar{}, false
			}
		}
	} else {
		bag := sh.m[id]
		bag.getScalars(pids, known, out, present)
	}
	sh.mu.RUnlock()
}

// nodePropertyScalarsHintedAsOf is [Graph.NodePropertyScalarsByIDAsOf] through
// the caller-owned memo h (rmp #3342), for the read view view: out[i] and
// present[i] are exactly what that read returns for keys[i] at s.
//
// h is reset when it was built for another view or another key list, so it
// never outlives the view it serves. Each key is interned-id-resolved once per
// view (a key not yet interned is looked up again on every call, since a later
// write may intern it); a wide bag is read through the position memo of
// [propBag.getScalarsHinted]. A node with undo records at s takes the per-key
// version walk, unchanged. It allocates nothing once h has grown to keys.
func (g *Graph[N, W]) nodePropertyScalarsHintedAsOf(view any, id graph.NodeID, keys []string, s *Snapshot, h *scalarseam.Hint, out []PropertyScalar, present []bool) {
	if !h.Matches(view, keys) {
		h.Reset(view, keys)
	}
	slots := h.Slots
	for i := range slots {
		if !slots[i].Known {
			if pid, ok := g.pkeys.Lookup(keys[i]); ok {
				slots[i].PID, slots[i].Known = uint32(pid), true
			}
		}
	}
	sh := g.nodePropShardFor(id)
	sh.mu.RLock()
	h.Resolves++
	// One lookup of the bag and, when s can need it, of the undo chain, for
	// every key (rmp #3351).
	bag := sh.m[id]
	if head := snapUndoHead(sh, id, s); head != nil {
		for i := range slots {
			if slots[i].Known {
				out[i], present[i] = propScalarAsOfLockedSnap(bag, head, PropertyKeyID(slots[i].PID), s)
			} else {
				out[i], present[i] = PropertyScalar{}, false
			}
		}
	} else {
		bag.getScalarsHinted(slots, &h.Searches, out, present)
	}
	sh.mu.RUnlock()
}

// nodePropertyScalarHintedAsOf is [Graph.NodePropertyScalarByIDAsOf] for
// keys[0] through the caller-owned memo h (rmp #3346), for the read view view:
// it returns exactly what that read returns for keys[0] at s. keys must hold
// exactly one key; its slice identity is what binds h to it.
//
// h is reset when it was built for another view or another key list, exactly
// as [Graph.nodePropertyScalarsHintedAsOf] resets it. The key is
// interned-id-resolved once per view (a key not yet interned is looked up again
// on every call, since a later write may intern it); a wide bag is read through
// the position memo of [propBag.getScalarHinted]. A node with undo records at
// s takes the per-key version walk, unchanged. It allocates nothing once h has
// grown to the key.
func (g *Graph[N, W]) nodePropertyScalarHintedAsOf(view any, id graph.NodeID, keys []string, s *Snapshot, h *scalarseam.Hint) (PropertyScalar, bool) {
	if !h.Matches(view, keys) {
		h.Reset(view, keys)
	}
	sl := &h.Slots[0]
	if !sl.Known {
		pid, ok := g.pkeys.Lookup(keys[0])
		if !ok {
			return PropertyScalar{}, false
		}
		sl.PID, sl.Known = uint32(pid), true
	}
	sh := g.nodePropShardFor(id)
	sh.mu.RLock()
	h.Resolves++
	var (
		sv      PropertyScalar
		present bool
	)
	bag := sh.m[id]
	if head := snapUndoHead(sh, id, s); head != nil {
		sv, present = propScalarAsOfLockedSnap(bag, head, PropertyKeyID(sl.PID), s)
	} else {
		sv, present = bag.getScalarHinted(sl, &h.Searches)
	}
	sh.mu.RUnlock()
	return sv, present
}

// snapUndoHead returns the head of id's undo chain when a read at s must walk
// it, nil when the current bag is the answer: s is nil, or the shard or the node
// has no undo record. The caller holds the shard's read lock.
func snapUndoHead(sh *nodePropShard, id graph.NodeID, s *Snapshot) *nodePropDelta {
	if s == nil || sh.d == nil {
		return nil
	}
	return sh.d[id]
}

// propScalarAsOfLockedSnap is [propStringAsOfLockedSnap] for every scalar kind:
// the same walk over a node's undo records, applying only pid's, so it yields
// the value the rebuilt bag would hold without rebuilding it. cur and head are
// the node's current bag and undo-chain head (sh.m[id] and sh.d[id]), which a
// caller reading several keys looks up once for all of them (rmp #3351). The
// caller holds the shard's read lock.
func propScalarAsOfLockedSnap(cur propBag, head *nodePropDelta, pid PropertyKeyID, snap *Snapshot) (PropertyScalar, bool) {
	undone, present := false, false
	var val PropertyValue
	for d := head; d != nil; d = d.next {
		if snap.visible(d.info, d.ts, snap.startTS, snap.txID) {
			break
		}
		if d.key != pid {
			continue
		}
		switch d.action {
		case undoSetProp:
			undone, present, val = true, true, d.prev
		case undoDelProp:
			undone, present, val = true, false, PropertyValue{}
		}
	}
	if !undone {
		return cur.getScalar(pid)
	}
	if !present {
		return PropertyScalar{}, false
	}
	return scalarOf(val), true
}

// GetNodePropertyAsOf is [Graph.NodePropertyByIDAsOf] keyed by the external
// node key.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) GetNodePropertyAsOf(n N, key string, s *Snapshot) (PropertyValue, bool) {
	if g.bdata != nil {
		return g.bProp(s, nil, n, key)
	}
	id, ok := g.adj.Mapper().Lookup(n)
	if !ok {
		return PropertyValue{}, false
	}
	return g.NodePropertyByIDAsOf(id, key, s)
}

// withPropBag is [Graph.withLabelBag] for the property bag, under the same
// aliasing contract and the same re-entrancy restriction on fn.
func (g *Graph[N, W]) withPropBag(id graph.NodeID, s *Snapshot, fn func(propBag)) {
	sh := g.nodePropShardFor(id)
	startTS, txID, walk := snapshotTimes(s)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	if !walk || sh.d == nil {
		fn(sh.m[id])
		return
	}
	// Through the SNAPSHOT (rmp #2420); see [Graph.propBagAsOfLockedSnap]. This is
	// the accessor behind NodeProperties/NodePropertiesByIDAsOf, so a projection
	// reading a whole bag pins its verdicts exactly as a single-key read does.
	fn(g.propBagAsOfLockedSnap(sh, id, s, startTS, txID))
}

// ── adjacency ────────────────────────────────────────────────────────────────

// EntryViewAsOf returns every column of id's adjacency entry as it stood at s,
// resolved from ONE entry so the columns are mutually consistent.
//
// Safe for concurrent use.
func (g *Graph[N, W]) EntryViewAsOf(id graph.NodeID, s *Snapshot) adjlist.EntryView[W] {
	startTS, txID, walk := snapshotTimes(s)
	if !walk {
		return g.adj.LoadEntryView(id)
	}
	return g.adj.EntryViewAsOfVisible(id, func(info *commitInfo, ts uint64) bool {
		return s.visible(info, ts, startTS, txID)
	})
}

// InNeighbourIDsAsOf returns the distinct NodeIDs holding an edge into dstID
// as it stood at s, excluding dstID itself, in [graph.Mapper.Walk] order. A nil
// s reads the present, exactly as [adjlist.AdjList.InNeighbourIDs] does.
//
// It is the question the delete path asks — "does this node still have an
// incoming relationship", and "which ones must DETACH DELETE remove" — answered
// from the reader's snapshot plus its own writes, never from another in-flight
// transaction's work (rmp #2884). See [adjlist.AdjList.InNeighbourIDsVisible]
// for how the present-state in-edge index is reconciled with the snapshot.
//
// Safe for concurrent use.
func (g *Graph[N, W]) InNeighbourIDsAsOf(dstID graph.NodeID, s *Snapshot) []graph.NodeID {
	startTS, txID, walk := snapshotTimes(s)
	if !walk {
		// The STORED in-edges, including uncommitted writes: the adjacency's own
		// InNeighbourIDs is committed-only (rmp #2965, round 5).
		return g.adj.InNeighbourIDsStored(dstID)
	}
	return g.adj.InNeighbourIDsVisible(dstID, func(info *commitInfo, ts uint64) bool {
		return s.visible(info, ts, startTS, txID)
	})
}

// HasInNeighbourAsOf reports whether [Graph.InNeighbourIDsAsOf] would return at
// least one NodeID, stopping at the first confirmed one.
//
// Safe for concurrent use.
func (g *Graph[N, W]) HasInNeighbourAsOf(dstID graph.NodeID, s *Snapshot) bool {
	startTS, txID, walk := snapshotTimes(s)
	if !walk {
		return len(g.adj.InNeighbourIDsStored(dstID)) > 0
	}
	return g.adj.HasInNeighbourVisible(dstID, func(info *commitInfo, ts uint64) bool {
		return s.visible(info, ts, startTS, txID)
	})
}

// HasEdgeByIDAsOf reports whether a directed edge srcID→dstID existed at s.
//
// Safe for concurrent use.
func (g *Graph[N, W]) HasEdgeByIDAsOf(srcID, dstID graph.NodeID, s *Snapshot) bool {
	startTS, txID, walk := snapshotTimes(s)
	if !walk {
		// The current value, read from the same one-load view the versioned
		// path uses, so the two answer the same question.
		for _, n := range g.adj.LoadEntryView(srcID).Neighbours {
			if n == dstID {
				return true
			}
		}
		return false
	}
	return g.adj.HasEdgeAsOf(srcID, dstID, startTS, txID)
}

// HasEdgeAsOf is [Graph.HasEdgeByIDAsOf] keyed by the external node keys.
//
// Safe for concurrent use.
func (g *Graph[N, W]) HasEdgeAsOf(src, dst N, s *Snapshot) bool {
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return false
	}
	dstID, ok := g.adj.Mapper().Lookup(dst)
	if !ok {
		return false
	}
	return g.HasEdgeByIDAsOf(srcID, dstID, s)
}
