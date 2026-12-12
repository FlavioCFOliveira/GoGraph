package lpg

import (
	"math/bits"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// This file holds the read-only schema-introspection enumerators:
// NodeLabelsInUse, RelationshipTypesInUse, and PropertyKeysInUse. They
// report the distinct names currently borne by live (non-tombstoned)
// graph elements and back the Cypher procedures db.labels(),
// db.relationshipTypes(), and db.propertyKeys().
//
// All three are read-only snapshot enumerators. Each iterates the 16
// label/property shards one at a time, acquiring a single shard lock at
// a time (never two simultaneously), deduplicating the interned ids into
// a set before resolving them to strings via the lock-free registries.
// They are safe for concurrent use with each other and with mutators;
// the result is a point-in-time snapshot whose elements are not
// guaranteed to reflect any single instant across shards.
//
// Empty-result convention: all three return a freshly allocated, non-nil
// empty slice (len 0) when nothing matches. The caller owns the returned
// slice and may mutate it. Order is unspecified.

// edgeEndpointLive reports whether both endpoints of k are live, i.e.
// neither src nor dst is tombstoned. When no tombstone exists in the
// graph (tombstoneActive == 0) every node is live, so the call resolves
// without touching the tombstone lock.
func (g *Graph[N, W]) edgeEndpointLive(k edgeKey) bool {
	if g.tombstoneActive.Load() == 0 {
		return true
	}
	return !g.IsTombstonedStored(k.src) && !g.IsTombstonedStored(k.dst)
}

// NodeLabelsInUse returns the distinct names of every label currently
// attached to at least one non-tombstoned node, in unspecified order.
// Labels borne only by tombstoned (removed) nodes are excluded.
//
// The returned slice is freshly allocated and non-nil; when no live node
// carries a label it is empty (len 0). The caller owns the slice and may
// mutate it.
//
// NodeLabelsInUse is safe for concurrent use. It snapshots each of the 16
// node-label shards under that shard's RLock (one at a time) and resolves
// ids through the lock-free [LabelRegistry]. The result is a point-in-time
// view and is not guaranteed to be consistent across shards.
//
// It is a STORED-state primitive: it reflects every uncommitted write, because
// it is an eagerly maintained structure with no versioned form. It is not one
// of the committed-only present-state readers (rmp #2965, round 6); see
// docs/design-write-conflict-detection.md.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodeLabelsInUse() []string {
	if g.bdata != nil {
		return g.bInUse(false)
	}
	tombstoned := g.tombstoneActive.Load() != 0
	seen := make(map[LabelID]struct{})
	for i := range g.nodeLabelShards {
		sh := &g.nodeLabelShards[i]
		sh.mu.RLock()
		for id, bag := range sh.m {
			if bag.len() == 0 {
				continue
			}
			if tombstoned && g.IsTombstonedStored(id) {
				continue
			}
			bag.forEach(func(lid LabelID) {
				seen[lid] = struct{}{}
			})
		}
		sh.mu.RUnlock()
	}
	return g.resolveLabelIDs(seen)
}

// RelationshipTypesInUse returns the distinct names of every edge label
// attached to at least one edge whose endpoints are both non-tombstoned,
// in unspecified order. An edge label survives only while at least one
// live edge (both endpoints live) still bears it.
//
// The returned slice is freshly allocated and non-nil; when no live edge
// carries a label it is empty (len 0). The caller owns the slice and may
// mutate it.
//
// A relationship type is recorded in up to three stores, and all three are
// read: the inline per-slot label column, the per-pair edge-label overflow,
// and the handle-keyed per-relationship store. Cypher CREATE writes the
// column (or the overflow) and the handle-keyed store;
// [Graph.SetEdgeLabelByHandle] alone — the path of store/bulkimport and
// of the WAL replay of a by-handle type — writes only the handle-keyed store,
// so a graph built that way is listed only through it (rmp #3265). A
// handle-keyed type counts only while a slot of its pair still carries the
// handle, because the WAL replay accepts a type for a handle no slot carries.
//
// RelationshipTypesInUse is safe for concurrent use. It walks the inline
// per-slot label column of every source's adjacency (the lock-free snapshot),
// each of the 16 edge-label overflow shards under that shard's RLock, and each
// of the 16 handle-label shards under that shard's mutex (one shard at a
// time), and resolves ids through the lock-free [LabelRegistry]. The result is
// a point-in-time view and is not guaranteed to be consistent across shards.
//
// It is a STORED-state primitive: it reflects every uncommitted write, because
// it is an eagerly maintained structure with no versioned form. It is not one
// of the committed-only present-state readers (rmp #2965, round 6); see
// docs/design-write-conflict-detection.md.
func (g *Graph[N, W]) RelationshipTypesInUse() []string {
	seen := make(map[LabelID]struct{})
	// Inline labels: walk every source's adjacency label column. A label
	// counts only while both endpoints of the bearing slot are live.
	maxID := uint64(g.adj.MaxNodeID())
	for id := uint64(0); id < maxID; id++ {
		srcID := graph.NodeID(id)
		labs := g.adj.LoadEntryLabels(srcID)
		if labs == nil {
			continue
		}
		nbs, _ := g.adj.LoadEntry(srcID)
		n := len(nbs)
		if len(labs) < n {
			n = len(labs)
		}
		for i := 0; i < n; i++ {
			lid, ok := decodeSlotLabel(labs[i])
			il, inst := slotInstance(labs[i]) // the slot's instance type (rmp #3305)
			if !ok && !inst {
				continue
			}
			if !g.edgeEndpointLive(edgeKey{src: srcID, dst: nbs[i]}) {
				continue
			}
			if ok {
				seen[lid] = struct{}{}
			}
			if inst {
				seen[il] = struct{}{}
			}
		}
	}
	// Overflow labels (multi-label and orphaned pairs).
	for i := range g.edgeLabelShards {
		sh := &g.edgeLabelShards[i]
		sh.mu.RLock()
		for k, ls := range sh.overflow {
			if !g.edgeEndpointLive(k) {
				continue
			}
			for _, lid := range ls {
				seen[lid] = struct{}{}
			}
		}
		sh.mu.RUnlock()
	}
	// Handle-keyed types (rmp #3265). A type already seen costs one set probe;
	// an unseen one is admitted only once a slot of its pair carries the handle.
	// The slot test reads the lock-free adjacency snapshot, so holding the shard
	// mutex across it acquires no second lock.
	if st := g.edgeInst.Load(); st != nil {
		for i := range st.handles {
			sh := &st.handles[i]
			sh.mu.Lock()
			for k, im := range sh.m {
				if !g.edgeEndpointLive(k) {
					continue
				}
				im.forEachKey(func(h uint64) bool {
					bag, _ := im.get(h)
					slotChecked, slotLive := false, false
					bag.forEach(func(lid LabelID) {
						if _, ok := seen[lid]; ok {
							return
						}
						if !slotChecked {
							slotChecked, slotLive = true, g.slotCarriesHandle(k, h)
						}
						if slotLive {
							seen[lid] = struct{}{}
						}
					})
					return true
				})
			}
			sh.mu.Unlock()
		}
	}
	return g.resolveLabelIDs(seen)
}

// slotCarriesHandle reports whether a slot of k.src's stored adjacency entry
// points at k.dst and carries handle. It reads the lock-free entry snapshot.
func (g *Graph[N, W]) slotCarriesHandle(k edgeKey, handle uint64) bool {
	nbs, _, handles := g.adj.LoadEntryH(k.src)
	if len(handles) < len(nbs) {
		return false
	}
	for i, nb := range nbs {
		if nb == k.dst && handles[i] == handle {
			return true
		}
	}
	return false
}

// PropertyKeysInUse returns the distinct names of every property key
// present on at least one non-tombstoned node, or on at least one edge
// whose endpoints are both non-tombstoned, in unspecified order. The
// result is the union across the node and edge property stores.
//
// The returned slice is freshly allocated and non-nil; when no live
// element carries a property it is empty (len 0). The caller owns the
// slice and may mutate it.
//
// PropertyKeysInUse is safe for concurrent use. It snapshots each of the
// 16 node-property shards and each of the 16 edge-property shards under
// that shard's RLock (one at a time) and resolves ids through the
// lock-free [PropertyKeyRegistry]. The result is a point-in-time view and
// is not guaranteed to be consistent across shards.
//
// It is a STORED-state primitive: it reflects every uncommitted write, because
// it is an eagerly maintained structure with no versioned form. It is not one
// of the committed-only present-state readers (rmp #2965, round 6); see
// docs/design-write-conflict-detection.md.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) PropertyKeysInUse() []string {
	if g.bdata != nil {
		return g.bInUse(true)
	}
	tombstoned := g.tombstoneActive.Load() != 0
	// A bitset over the registry's dense, sequential ids, not a map (rmp #3081):
	// the column-major edge walk probes it once per (source, column), which made
	// a map probe the dominant cost of the call once no value was decoded.
	seen := newPropKeySet(g.pkeys.snap.Load().names)

	for i := range g.nodePropShards {
		sh := &g.nodePropShards[i]
		sh.mu.RLock()
		for id, bag := range sh.m {
			if bag.len() == 0 {
				continue
			}
			if tombstoned && g.IsTombstonedStored(id) {
				continue
			}
			// Keys only: the value is never needed here (rmp #3081).
			bag.forEachKey(seen.add)
		}
		sh.mu.RUnlock()
	}

	// Edge properties live in the per-source-node columnar aux block, not a
	// per-pair map. Walk every source's adjacency aux column and record the key
	// of each present per-slot value whose bearing edge has two live endpoints,
	// mirroring the inline-label walk in RelationshipTypesInUse.
	//
	// The walk is column-major and reads presence only (rmp #3081). A column
	// carries exactly one key, so once that key is in seen no slot of the column
	// can add anything and the column is skipped; otherwise the column's present
	// slots are visited in ascending order and the walk stops at the first one
	// whose edge is live. No value cell is decoded: the slot-major walk this
	// replaces built every present value (boxing each string) only to read its
	// key, which was 84% of the call's CPU and all of its allocation in example
	// 25. The set recorded is the same: a key is added iff some present slot
	// below n carrying it has two live endpoints.
	var (
		srcID graph.NodeID
		nbs   []graph.NodeID
	)
	live := func(slot int) bool {
		return g.edgeEndpointLive(edgeKey{src: srcID, dst: nbs[slot]})
	}
	maxID := uint64(g.adj.MaxNodeID())
	for id := uint64(0); id < maxID; id++ {
		srcID = graph.NodeID(id)
		block := propsOf(g.adj.LoadEntryAux(srcID))
		if block.none() {
			continue
		}
		nbs = nil
		loaded := false
		load := func() int {
			if !loaded {
				nbs, _ = g.adj.LoadEntry(srcID)
				loaded = true
			}
			return minInt(len(nbs), block.lenOrZero())
		}
		if f := block.f; f != nil {
			// The frozen form (rmp #3361): the same column-major,
			// presence-only walk over the encoded directory.
			for ci := range f.ncols() {
				key := f.colKey(ci)
				if !seen.has(key) && f.anyPresentSlot(ci, load(), live) {
					seen.add(key)
				}
			}
			continue
		}
		var tmp edgePropColumn
		for ci := range block.h.cols {
			col := block.h.colAt(ci, &tmp)
			if !seen.has(col.key) && col.anyPresentSlot(load(), live) {
				seen.add(col.key)
			}
		}
	}

	out := make([]string, 0, seen.n)
	for w, word := range seen.bits {
		for word != 0 {
			pk := PropertyKeyID(w<<6 + bits.TrailingZeros64(word))
			word &= word - 1
			if name, ok := g.pkeys.Resolve(pk); ok {
				out = append(out, name)
			}
		}
	}
	return out
}

// propKeySet is a growable bitset of [PropertyKeyID]s. Property-key ids are
// assigned densely from zero by [PropertyKeyRegistry], so the set is sized by the
// registry and costs one bit per interned key. Not safe for concurrent use.
type propKeySet struct {
	bits []uint64
	n    int // number of set bits
}

// newPropKeySet returns an empty set pre-sized for the ids of names.
func newPropKeySet(names []string) *propKeySet {
	return &propKeySet{bits: make([]uint64, (len(names)+63)>>6)}
}

func (s *propKeySet) has(k PropertyKeyID) bool {
	w := int(k >> 6)
	return w < len(s.bits) && s.bits[w]&(1<<(k&63)) != 0
}

func (s *propKeySet) add(k PropertyKeyID) {
	w := int(k >> 6)
	if w >= len(s.bits) {
		// An id interned after the set was sized: grow to cover it.
		s.bits = append(s.bits, make([]uint64, w+1-len(s.bits))...)
	}
	if s.bits[w]&(1<<(k&63)) == 0 {
		s.bits[w] |= 1 << (k & 63)
		s.n++
	}
}

// resolveLabelIDs turns a deduplicated set of label ids into a
// freshly allocated, non-nil slice of their names, dropping any id the
// registry cannot resolve.
func (g *Graph[N, W]) resolveLabelIDs(seen map[LabelID]struct{}) []string {
	out := make([]string, 0, len(seen))
	for lid := range seen {
		if name, ok := g.reg.Resolve(lid); ok {
			out = append(out, name)
		}
	}
	return out
}
