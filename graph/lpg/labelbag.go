package lpg

// labelbag.go — the per-node label set's compact tiered representation
// (sprint 221, #1629).
//
// # Motivation
//
// Node labels were stored as map[graph.NodeID]map[LabelID]struct{}. The INNER
// map — allocated per node even when the node carries a single label — costs
// ~300 B in bucket and header overhead. A memory audit measured ~150 B per
// node attributable to the label store alone on a graph where most nodes carry
// one or two labels (the dominant case: every node is at least one type).
//
// # Design
//
// [labelBag] is a tagged union stored BY VALUE in the outer
// map[graph.NodeID]labelBag, mirroring the per-node property [propBag] and the
// secondary-index [index.NodeSet]:
//
//	empty      — count 0, no allocation.
//	singleton  — exactly one label, held inline in single; no allocation. This
//	             captures the dominant one-label-per-node case at zero heap cost.
//	small      — 2..smallLabelMax labels in one UNSORTED []LabelID. One slice
//	             allocation, 4 B per element.
//	map        — a promoted map[LabelID]struct{}. Reached when an add would grow
//	             the small tier past smallLabelMax. Promotion is ONE-WAY.
//
// Like [propBag], the small tier is UNSORTED and looked up by linear scan:
// label iteration order is NOT observable (NodeLabels/NodeLabelsByID document
// "unspecified order", and the snapshot serializer emits self-describing
// records whose on-disk order never depended on bag iteration order), so a
// linear scan at n<=8 ties or beats a map probe and avoids the per-node map
// allocation entirely.
//
// # Concurrency
//
// [labelBag] is NOT safe for concurrent use on its own. The per-shard RWMutex
// of [nodeLabelShard] guards every read and write exactly as it guarded the
// nested maps before; a labelBag value is mutated only under the shard write
// lock and read only under the matching read lock.

// smallLabelMax is the largest number of labels held in the unsorted
// inline-slice tier before a labelBag promotes to a map. Chosen to match the
// [propBag]/[index.NodeSet] small-set threshold and to keep the dominant
// 1-2-label case off the map's ~300 B overhead.
const smallLabelMax = 8

// labelBag is the per-node label set. The zero value is a valid empty bag.
//
// It is 16 bytes, stored by value in the shard map, because the map entry is
// paid by every labelled node: the 40-byte bag it replaced (a map pointer and
// an ids slice header held inline) cost 66 B per node on Portal BASE, almost
// all of it for the empty fields of the one-label case (rmp #3307). The rare
// multi-label states move out of line into a [labelBagExt]:
//   - ext == nil, count 0 -> empty.
//   - ext == nil, count 1 -> singleton state (single).
//   - ext != nil, ext.m == nil -> small state (len(ext.ids) in [2, smallLabelMax]).
//   - ext != nil, ext.m != nil -> map state (promoted; never demotes).
//
// The small state's ext is copy-on-write: a mutation installs a new ext and
// never writes a published one, so two copies of a bag — the stored value and
// a reader's copy taken under the read lock — cannot disturb each other. The
// map state shares and mutates its map in place, exactly as the inline map
// field it replaced did.
type labelBag struct {
	ext    *labelBagExt // nil in the empty and singleton states
	single LabelID      // the lone label in singleton state
	count  uint8        // 0 empty, 1 singleton; ignored once ext != nil
}

// labelBagExt is the out-of-line multi-label state of a [labelBag].
type labelBagExt struct {
	m   map[LabelID]struct{} // non-nil iff promoted to map (one-way)
	ids []LabelID            // small state, when m == nil; never written once published
}

// mapTier returns the promoted map, or nil when the bag is not in the map tier.
func (b *labelBag) mapTier() map[LabelID]struct{} {
	if b.ext == nil {
		return nil
	}
	return b.ext.m
}

// has reports whether the bag contains lid.
func (b *labelBag) has(lid LabelID) bool {
	if b.ext == nil {
		return b.count == 1 && b.single == lid
	}
	if b.ext.m != nil {
		_, ok := b.ext.m[lid]
		return ok
	}
	for _, v := range b.ext.ids {
		if v == lid {
			return true
		}
	}
	return false
}

// add inserts lid, promoting to a map when the small tier would overflow.
// Adding a label already present is a no-op (set semantics).
func (b *labelBag) add(lid LabelID) {
	if b.ext == nil {
		switch b.count {
		case 0:
			b.single = lid
			b.count = 1
		default:
			if lid == b.single {
				return
			}
			b.ext = &labelBagExt{ids: []LabelID{b.single, lid}}
			b.single = 0
			b.count = 0
		}
		return
	}
	if b.ext.m != nil {
		b.ext.m[lid] = struct{}{}
		return
	}
	ids := b.ext.ids
	for _, v := range ids {
		if v == lid {
			return // already present
		}
	}
	if len(ids) >= smallLabelMax {
		m := make(map[LabelID]struct{}, len(ids)+1)
		for _, v := range ids {
			m[v] = struct{}{}
		}
		m[lid] = struct{}{}
		b.ext = &labelBagExt{m: m}
		return
	}
	next := make([]LabelID, len(ids)+1)
	copy(next, ids)
	next[len(ids)] = lid
	b.ext = &labelBagExt{ids: next}
}

// del removes lid from the bag. It reports whether the bag became EMPTY as a
// result, so the caller can drop the node's entry. A bag in the map tier never
// demotes (promote-and-never-demote, mirroring [propBag]/[index.NodeSet]).
func (b *labelBag) del(lid LabelID) (nowEmpty bool) {
	if b.ext == nil {
		if b.count != 1 || b.single != lid {
			return false
		}
		b.single = 0
		b.count = 0
		return true
	}
	if b.ext.m != nil {
		delete(b.ext.m, lid)
		return len(b.ext.m) == 0
	}
	ids := b.ext.ids
	i := 0
	for i < len(ids) && ids[i] != lid {
		i++
	}
	if i == len(ids) {
		return false
	}
	if len(ids) == 2 {
		// Collapse back to the singleton state.
		b.single = ids[1-i]
		b.count = 1
		b.ext = nil
		return false
	}
	// Order is not observable; the survivors keep their relative order.
	next := make([]LabelID, 0, len(ids)-1)
	next = append(next, ids[:i]...)
	next = append(next, ids[i+1:]...)
	b.ext = &labelBagExt{ids: next}
	return false
}

// len returns the number of labels in the bag.
func (b *labelBag) len() int {
	if b.ext == nil {
		return int(b.count)
	}
	if b.ext.m != nil {
		return len(b.ext.m)
	}
	return len(b.ext.ids)
}

// forEach invokes fn once per label in the bag. The iteration order is
// unspecified, matching the prior map-backed behaviour. fn must not mutate
// the bag.
func (b *labelBag) forEach(fn func(LabelID)) {
	if b.ext == nil {
		if b.count == 1 {
			fn(b.single)
		}
		return
	}
	if b.ext.m != nil {
		for lid := range b.ext.m {
			fn(lid)
		}
		return
	}
	for _, lid := range b.ext.ids {
		fn(lid)
	}
}

// clone returns a copy of b that can be mutated without disturbing b. Only the
// map tier needs a deep copy: the small tier's ext is copy-on-write, so the
// copy shares it until its first mutation replaces it.
func (b labelBag) clone() labelBag {
	if b.ext == nil || b.ext.m == nil {
		return b
	}
	m := make(map[LabelID]struct{}, len(b.ext.m))
	for k := range b.ext.m {
		m[k] = struct{}{}
	}
	b.ext = &labelBagExt{m: m}
	return b
}
