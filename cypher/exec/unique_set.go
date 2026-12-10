package exec

import (
	"encoding/binary"
	"hash/maphash"
	"iter"
)

// uniqueSet is the value set of one UNIQUE constraint: a set of canonical value
// keys (see [propertyValueToString]) whose backing memory holds no pointers
// (rmp #3359).
//
// # Why not map[string]struct{}
//
// A map of strings is one heap object per value plus buckets the garbage
// collector must scan, because every string header points at its bytes. On the
// real 2012–2014 store the UNIQUE value sets measured 65 MiB, about 6 % of the
// scanned heap and 1.4 M objects (rmp #3353). Here the whole set is two
// allocations, a []uint64 table and a []byte arena, and neither is scanned.
//
// # Layout
//
// Open addressing with linear probing over slots. A slot packs the arena
// offset of its entry plus one in its high 48 bits and a 16-bit tag (the top
// bits of the hash) in its low 16 bits; 0 is an empty slot and 1 a tombstone.
// A tag match is confirmed by comparing the entry's bytes, so a hash collision
// is never a false member. An entry is uvarint(len) followed by the bytes. The
// hash is [maphash] with a seed chosen per set, so an adversary who controls
// property values cannot aim them at one probe chain.
//
// Forty-eight offset bits cannot overflow: a Go slice cannot be longer than
// the 2^48-byte address space of the 64-bit platforms Go supports, nor longer
// than 2^31 on 32-bit ones.
//
// # Bounded by the live data
//
// The table is rebuilt to a load of at most 1/2 when live entries plus
// tombstones would exceed 3/4 of it, and shrunk when the live entries fall
// under 1/8 of it. A removal leaves its bytes in the arena; the arena is
// compacted when those dead bytes exceed the live ones (and a 4 KiB floor, so
// a tiny set does not rebuild on every removal). Every rebuild also compacts
// the arena. Each rebuild is O(live) and is paid for by at least a constant
// fraction of that many prior operations, so every operation is amortised O(1).
//
// A seed grows its arena by append, which leaves up to one growth step of spare
// capacity; [uniqueSet.trimArena] drops it once the seed is complete (rmp
// #3369).
//
// # Concurrency
//
// uniqueSet is NOT safe for concurrent use. Every set lives in
// [ConstraintRegistry.valueSets] and is read under [ConstraintRegistry.mu]
// (shared or exclusive) and changed only under it held exclusively; has and
// all never write to the set, so concurrent readers under the shared lock are
// sound.
type uniqueSet struct {
	seed  maphash.Seed
	slots []uint64 // len is zero or a power of two
	arena []byte
	live  int // entries present
	tombs int // tombstone slots
	dead  int // arena bytes of removed entries
}

const (
	uniqueSetEmpty     = 0
	uniqueSetTombstone = 1
	uniqueSetTagBits   = 16
	uniqueSetTagMask   = 1<<uniqueSetTagBits - 1
	uniqueSetMinSlots  = 8
	uniqueSetDeadFloor = 4 << 10
)

// newUniqueSet returns an empty set with room for n entries before its first
// rebuild.
func newUniqueSet(n int) *uniqueSet {
	s := &uniqueSet{seed: maphash.MakeSeed()}
	if n > 0 {
		s.slots = make([]uint64, uniqueSetSlotsFor(n))
	}
	return s
}

// uniqueSetSlotsFor returns the table size for n live entries: the smallest
// power of two, at least uniqueSetMinSlots, that holds them at a load of at
// most 1/2.
func uniqueSetSlotsFor(n int) int {
	c := uniqueSetMinSlots
	for c < 2*n {
		c <<= 1
	}
	return c
}

// len returns the number of values in the set.
func (s *uniqueSet) len() int { return s.live }

// has reports whether v is in the set. It never writes to the set.
func (s *uniqueSet) has(v string) bool {
	_, found := s.find(v)
	return found
}

// add inserts v and reports whether it was absent.
func (s *uniqueSet) add(v string) bool {
	if (s.live+s.tombs+1)*4 > len(s.slots)*3 {
		s.rebuild(uniqueSetSlotsFor(s.live + 1))
	}
	i, found := s.find(v)
	if found {
		return false
	}
	if s.slots[i] == uniqueSetTombstone {
		s.tombs--
	}
	off := len(s.arena)
	s.arena = binary.AppendUvarint(s.arena, uint64(len(v)))
	s.arena = append(s.arena, v...)
	s.slots[i] = uint64(off+1)<<uniqueSetTagBits | maphash.String(s.seed, v)>>(64-uniqueSetTagBits)
	s.live++
	return true
}

// remove deletes v and reports whether it was present.
func (s *uniqueSet) remove(v string) bool {
	i, found := s.find(v)
	if !found {
		return false
	}
	_, n := s.entry(s.slots[i])
	s.dead += n
	s.slots[i] = uniqueSetTombstone
	s.tombs++
	s.live--
	switch {
	case s.live*8 < len(s.slots) && len(s.slots) > uniqueSetMinSlots:
		s.rebuild(uniqueSetSlotsFor(s.live))
	case s.dead > len(s.arena)-s.dead+uniqueSetDeadFloor:
		s.rebuild(len(s.slots))
	}
	return true
}

// trimArena drops the arena's spare capacity when it exceeds uniqueSetDeadFloor,
// replacing the arena with an exactly sized copy. Seeding calls it once the set
// is complete: append growth leaves up to one growth step of capacity unused,
// and a seeded set may never grow again (rmp #3369). make plus copy, not
// append, so the new capacity is the length and not a rounded size class.
func (s *uniqueSet) trimArena() {
	if cap(s.arena)-len(s.arena) <= uniqueSetDeadFloor {
		return
	}
	a := make([]byte, len(s.arena))
	copy(a, s.arena)
	s.arena = a
}

// all yields every value in the set, in no particular order. The set must not
// change during the iteration.
func (s *uniqueSet) all() iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, sl := range s.slots {
			if sl <= uniqueSetTombstone {
				continue
			}
			b, _ := s.entry(sl)
			if !yield(string(b)) {
				return
			}
		}
	}
}

// find returns the slot holding v and true, or false and the slot an insert of
// v must take: the first tombstone on v's probe chain, else the empty slot that
// ends it. With no table it returns (0, false); add rebuilds before calling.
func (s *uniqueSet) find(v string) (int, bool) {
	if len(s.slots) == 0 {
		return 0, false
	}
	h := maphash.String(s.seed, v)
	tag := h >> (64 - uniqueSetTagBits)
	mask := uint64(len(s.slots) - 1)
	free := -1
	for i := h & mask; ; i = (i + 1) & mask {
		sl := s.slots[i]
		switch {
		case sl == uniqueSetEmpty:
			if free < 0 {
				free = int(i)
			}
			return free, false
		case sl == uniqueSetTombstone:
			if free < 0 {
				free = int(i)
			}
		case sl&uniqueSetTagMask == tag:
			if b, _ := s.entry(sl); string(b) == v {
				return int(i), true
			}
		}
	}
}

// entry returns the bytes of the entry slot sl refers to and the number of
// arena bytes the entry occupies, length prefix included.
func (s *uniqueSet) entry(sl uint64) ([]byte, int) {
	off := int(sl>>uniqueSetTagBits) - 1
	n, w := binary.Uvarint(s.arena[off:])
	start := off + w
	return s.arena[start : start+int(n)], w + int(n)
}

// rebuild re-inserts every live entry into a fresh table of size slots and a
// fresh, exactly sized arena, dropping every tombstone and dead byte.
func (s *uniqueSet) rebuild(slots int) {
	oldSlots, oldArena := s.slots, s.arena
	s.slots = make([]uint64, slots)
	s.arena = make([]byte, 0, len(oldArena)-s.dead)
	s.tombs, s.dead = 0, 0
	mask := uint64(slots - 1)
	for _, sl := range oldSlots {
		if sl <= uniqueSetTombstone {
			continue
		}
		off := int(sl>>uniqueSetTagBits) - 1
		n, w := binary.Uvarint(oldArena[off:])
		e := oldArena[off : off+w+int(n)]
		h := maphash.Bytes(s.seed, e[w:])
		i := h & mask
		for s.slots[i] != uniqueSetEmpty {
			i = (i + 1) & mask
		}
		s.slots[i] = uint64(len(s.arena)+1)<<uniqueSetTagBits | h>>(64-uniqueSetTagBits)
		s.arena = append(s.arena, e...)
	}
}
