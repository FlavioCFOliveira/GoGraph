package graph

import (
	"encoding/binary"
	"hash/maphash"
	"math"
	"math/bits"
	"unsafe"
)

// keyGroup is eight slots of a shard's key index: the shard's key ->
// intra-index table, an open-addressed table of intra indices that point into
// the shard's reverse slots, where the key itself is stored. The index replaced
// a map[N]NodeID that held a second copy of every key (rmp #2404).
//
// # Why the key is stored once
//
// A Go map keeps each key inline in its slot, so a shard that also keeps the key
// in its reverse table holds it twice: for a string key that is a second 16-byte
// header plus the map's 8-byte value, control byte and free slots. The index
// keeps a 4-byte intra index and a 1-byte control byte per slot and compares a
// candidate against the key in the reverse table. The layout is the compact
// dictionary of CPython (Objects/dictobject.c: an index array over a dense entry
// array) and of Rust's indexmap, the entry array being the reverse table the
// shard already had. Measured by bench/memprobe on 1 000 000 nodes: 93.13 ->
// 47.84 bytes per node for the synthetic string key, 48.61 -> 21.35 for a uint64
// key.
//
// # Probing
//
// The probing is the Swiss table's, as in the Go runtime's own map
// (internal/runtime/maps) and Abseil's flat_hash_map: a group's eight control
// bytes are read as one word and matched against the key's 7-bit tag in a few
// word operations, so a probe costs one group load and, nearly always, one key
// comparison; groups are visited in triangular order, which reaches every group
// of a power-of-two table. A per-slot probe loop over the same layout measured
// 22.5 ns against the map's 15.6 ns on BenchmarkMapperPaths_Lookup, its time in
// the branch taken on each mismatching slot (rmp #2404 comment log). The group
// slice lives inline in the shard, so reaching it costs no load beyond the
// shard itself.
//
// # Control bytes
//
// A control byte is [ctrlEmpty], [ctrlDeleted] (a tombstone), or 0x80 | the top
// seven bits of the key's hash. Deletion writes ctrlEmpty when the group still
// has an empty slot — no probe sequence continues past such a group — and a
// tombstone otherwise, which a rebuild clears.
//
// # Hashing
//
// The hash is [maphash] under a seed drawn per [Mapper], so the probe sequence
// is not predictable from outside the process and a caller cannot flood one
// chain with chosen keys. It never influences a [NodeID], a shard choice or the
// [Mapper.Walk] order: those stay on the deterministic FNV shard hash.
//
// # Indices beyond 32 bits
//
// An intra index of math.MaxUint32 or above is not stored in a slot; such a key
// is kept in the shard's overflow map instead. That needs 2^32 ids issued in one
// shard, which nothing short of a trillion-node id space reaches, so the map is
// nil in every practical shard and costs its readers one nil check.
type keyGroup struct {
	ctrl  [keyGroupSlots]uint8
	slots [keyGroupSlots]uint32
}

// Group geometry: eight slots, so a group's control bytes are one 64-bit word.
const (
	keyGroupBits  = 3
	keyGroupSlots = 1 << keyGroupBits
)

// Control byte values and the word constants the group match uses.
const (
	ctrlEmpty   = 0x00
	ctrlDeleted = 0x01
	ctrlLSB     = 0x0101010101010101
	ctrlMSB     = 0x8080808080808080
	ctrlLow7    = 0x7f7f7f7f7f7f7f7f
)

// zeroBytes returns a word with bit 7 of each byte set exactly where w's byte is
// zero. It is exact — no false positive — because the per-byte addition below
// cannot carry across a byte boundary.
func zeroBytes(w uint64) uint64 { return ^((w&ctrlLow7 + ctrlLow7) | w) & ctrlMSB }

// matchByte returns the lanes of control word w that equal b, as bit 7 of each
// matching byte.
func matchByte(w uint64, b uint8) uint64 { return zeroBytes(w ^ ctrlLSB*uint64(b)) }

// lane converts the lowest set bit of a match word into a slot number.
func lane(m uint64) uint64 { return uint64(bits.TrailingZeros64(m)) >> 3 }

// ctrlWord loads a group's eight control bytes as one word.
func (g *keyGroup) ctrlWord() uint64 { return binary.LittleEndian.Uint64(g.ctrl[:]) }

// keyTag is the control byte a key with hash h stores.
func keyTag(h uint64) uint8 { return uint8(h>>57) | 0x80 }

// keyIndexGroupsFor returns the number of groups that hold n keys at a load
// factor of at most 1/2 — the size a rebuild targets, so the table does not sit
// at the growth threshold straight after it. Always a power of two.
func keyIndexGroupsFor(n int) int {
	g := 1
	for g*keyGroupSlots < 2*n {
		g <<= 1
	}
	return g
}

// keyHash returns the per-Mapper seeded hash of k that drives the shard's key
// index. A string key is hashed through maphash.String, read in place as in
// [Mapper.shardFor]; every other key type through maphash.Comparable.
func (m *Mapper[N]) keyHash(k N) uint64 {
	if m.kind == kindString {
		return maphash.String(m.seed, *(*string)(unsafe.Pointer(&k))) //nolint:gosec // G103: audited reinterpretation of a string key, as in shardFor
	}
	return maphash.Comparable(m.seed, k)
}

// keyAtLocked returns the key bound at intra index idx, which must be a bound
// slot of the reverse table or the tail. The caller holds s.mu.
func (s *mapperShard[N]) keyAtLocked(idx uint64) N {
	if idx < uint64(len(s.reverse)) {
		return s.reverse[idx]
	}
	rel := idx - s.tailBase
	return s.tail[rel>>mapperPageBits][rel&mapperPageMask]
}

// lookupLocked returns the id bound to k. The caller holds s.mu.
func (m *Mapper[N]) lookupLocked(s *mapperShard[N], shardIdx uint64, k N) (NodeID, bool) {
	if ix := s.index; ix != nil {
		h := m.keyHash(k)
		tag := keyTag(h)
		gmask := uint64(len(ix) - 1)
		gi := h & gmask
		for step := uint64(1); ; step++ {
			g := &ix[gi]
			w := g.ctrlWord()
			for mt := matchByte(w, tag); mt != 0; mt &= mt - 1 {
				if idx := uint64(g.slots[lane(mt)]); s.keyAtLocked(idx) == k {
					return packNodeID(shardIdx, idx), true
				}
			}
			if zeroBytes(w) != 0 {
				break
			}
			gi = (gi + step) & gmask
		}
	}
	if s.overflow != nil {
		id, ok := s.overflow[k]
		return id, ok
	}
	return 0, false
}

// indexKeyLocked records that k, already bound at intra index idx of the
// reverse table or the tail, resolves there. k must not be in the index yet. The
// caller holds s.mu for writing.
func (m *Mapper[N]) indexKeyLocked(s *mapperShard[N], shardIdx uint64, k N, idx uint64) {
	if idx >= math.MaxUint32 {
		if s.overflow == nil {
			s.overflow = make(map[N]NodeID)
		}
		s.overflow[k] = packNodeID(shardIdx, idx)
		return
	}
	// Grow, or clear tombstones, before the occupied slots pass 7/8 — the Go
	// runtime map's own ceiling for this probing scheme.
	if (int(s.indexed)+int(s.dead)+1)*8 > len(s.index)*keyGroupSlots*7 {
		m.rebuildIndexLocked(s, keyIndexGroupsFor(int(s.indexed)+1))
	}
	if placeKey(s.index, m.keyHash(k), uint32(idx)) {
		s.dead--
	}
	s.indexed++
}

// placeKey puts intra index idx, whose key hashes to h and is absent from ix,
// in the first empty or deleted slot of its probe sequence, and reports whether
// that slot was a tombstone. ix has such a slot by its load-factor invariant.
func placeKey(ix []keyGroup, h uint64, idx uint32) (reusedTombstone bool) {
	gmask := uint64(len(ix) - 1)
	gi := h & gmask
	for step := uint64(1); ; step++ {
		g := &ix[gi]
		// A full slot has bit 7 set; empty and deleted slots have it clear.
		if free := ^g.ctrlWord() & ctrlMSB; free != 0 {
			l := lane(free)
			reusedTombstone = g.ctrl[l] == ctrlDeleted
			g.ctrl[l] = keyTag(h)
			g.slots[l] = idx
			return reusedTombstone
		}
		gi = (gi + step) & gmask
	}
}

// rebuildIndexLocked replaces the shard's index with one of the given number of
// groups holding the same keys and no tombstone, rehashing each key from the
// reverse table or the tail. The caller holds s.mu for writing.
func (m *Mapper[N]) rebuildIndexLocked(s *mapperShard[N], groups int) {
	old := s.index
	ix := make([]keyGroup, groups)
	for gi := range old {
		g := &old[gi]
		for l, c := range g.ctrl {
			if c&0x80 != 0 {
				idx := g.slots[l]
				placeKey(ix, m.keyHash(s.keyAtLocked(uint64(idx))), idx)
			}
		}
	}
	s.index = ix
	s.dead = 0
}

// unindexKeyLocked removes k, bound at intra index idx, from the index, and
// rebuilds the index smaller once fewer than an eighth of its slots hold a key,
// so a shard that released most of its keys gives the memory back (rmp #3119).
// It must run while every other indexed key is still bound, because a rebuild
// rehashes them. The caller holds s.mu for writing.
func (m *Mapper[N]) unindexKeyLocked(s *mapperShard[N], k N, idx uint64) {
	if idx >= math.MaxUint32 {
		delete(s.overflow, k)
		if len(s.overflow) == 0 {
			s.overflow = nil
		}
		return
	}
	ix := s.index
	h := m.keyHash(k)
	tag := keyTag(h)
	gmask := uint64(len(ix) - 1)
	gi := h & gmask
	for step := uint64(1); ; step++ {
		g := &ix[gi]
		w := g.ctrlWord()
		for mt := matchByte(w, tag); mt != 0; mt &= mt - 1 {
			l := lane(mt)
			if uint64(g.slots[l]) != idx {
				continue
			}
			if zeroBytes(w) != 0 {
				g.ctrl[l] = ctrlEmpty
			} else {
				g.ctrl[l] = ctrlDeleted
				s.dead++
			}
			g.slots[l] = 0
			s.indexed--
			switch {
			case s.indexed == 0:
				s.index, s.dead = nil, 0
			case len(ix) > 1 && int(s.indexed)*8 < len(ix)*keyGroupSlots:
				m.rebuildIndexLocked(s, keyIndexGroupsFor(int(s.indexed)))
			}
			return
		}
		if zeroBytes(w) != 0 {
			// k was found by the caller, so its slot lies on this probe
			// sequence; an empty slot first is a corrupted index, which must
			// stop loudly rather than leave a stale binding behind.
			panic("graph: mapper key index lost a bound key")
		}
		gi = (gi + step) & gmask
	}
}

// indexedLocked returns the number of keys the shard's index resolves. The
// caller holds s.mu.
func (s *mapperShard[N]) indexedLocked() int { return int(s.indexed) + len(s.overflow) }
