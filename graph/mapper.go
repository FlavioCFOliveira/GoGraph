package graph

import (
	"fmt"
	"hash/fnv"
	"hash/maphash"
	"sync"
	"sync/atomic"
	"unsafe"
)

// FNV-1a 64-bit constants. Kept inline (not via hash/fnv) so the fast
// paths in [mapperShardFor] run zero-allocation; hash/fnv.New64a
// returns an interface and forces a heap allocation per call.
//
// The hash is intentionally UNSEEDED (fixed FNV offset basis), which makes
// shard placement deterministic — a requirement for reproducible runs and the
// deterministic-simulation harness. This is deliberately NOT a hash-flooding
// DoS vector: the shard hash only distributes keys across independently locked
// shards for write parallelism; an attacker who collapses many keys into one
// shard forfeits only that parallelism (no algorithmic blow-up), the per-shard
// containers are Go maps which are themselves internally flood-resistant
// (randomised seed), and the mutating path is single-writer-serialised
// regardless. Seeding the shard hash would buy no security and break
// determinism, so it is left fixed.
const (
	fnvOffset uint64 = 14695981039346656037
	fnvPrime  uint64 = 1099511628211
)

// fnv1aString hashes s with FNV-1a, byte by byte, without copying s
// into a temporary []byte. Suitable for the hot path of
// [mapperShardFor] when N=string.
func fnv1aString(s string) uint64 {
	h := fnvOffset
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime
	}
	return h
}

// fnv1aUint64 hashes a fixed-size 8-byte little-endian encoding of v.
// Used by the integer fast paths.
func fnv1aUint64(v uint64) uint64 {
	h := fnvOffset
	for i := 0; i < 8; i++ {
		h ^= v & 0xff
		h *= fnvPrime
		v >>= 8
	}
	return h
}

// mapperShardCount is the number of independently locked shards used by
// every Mapper. It must be a power of two so the modulo operation on the
// shard index collapses to a bitwise AND.
const (
	mapperShardCount = 256
	mapperShardBits  = 8 // log2(mapperShardCount)
	mapperShardMask  = mapperShardCount - 1
)

// MapperShardCount returns the number of independently locked shards
// every [Mapper] uses internally. Test and tooling code that needs to
// reason about shard placement at runtime — e.g. adversarial key
// generators that collapse many distinct keys into a single shard —
// should call this function instead of hardcoding the constant so the
// caller is automatically robust to future configuration changes.
func MapperShardCount() int { return mapperShardCount }

// MapperShardOf returns the shard index encoded in id. It is the
// public counterpart of [unpackNodeID] restricted to the shard
// component and exists so external tooling can validate placement
// without depending on the internal [packNodeID] layout.
func MapperShardOf(id NodeID) uint64 { return uint64(id) & mapperShardMask }

// Mapper interns user-facing identifiers of type N as compact [NodeID]
// values. Interning is stable for the lifetime of the Mapper: a value
// always resolves to the same NodeID and a NodeID always resolves back
// to the value that produced it.
//
// Mapper is safe for concurrent use by any number of goroutines. The
// implementation is sharded into 256 independent stripes keyed by the
// hash of N, so contention only arises between goroutines operating on
// values that collide on the lowest 8 bits of their hash.
//
// The zero value of Mapper is not usable; construct one with [NewMapper].
type Mapper[N comparable] struct {
	shards [mapperShardCount]mapperShard[N]
	// kind classifies N once at construction so the per-call shard hash can
	// dispatch on a plain integer instead of boxing the key into interface{}.
	// Boxing a string into any() heap-allocates its 16-byte header on every
	// call; on the string-keyed Cypher/LPG read path that single allocation
	// dominated per-row cost. kind is set once in NewMapper and never mutated,
	// so concurrent reads in shardFor are race-free.
	kind keyKind
	// seed keys the hash of every shard's [keyIndex]. Drawn once in NewMapper
	// and never written again, so concurrent readers race on nothing. It does
	// not affect any NodeID, shard choice or walk order.
	seed maphash.Seed
	// reserver is the installed id reserver ([Mapper.SetIDReserver]), nil when
	// none is installed: a WAL-less mapper interns without limit (WAL v2 step 4).
	reserver atomic.Pointer[idReserverRef]
}

// keyKind enumerates the concrete key types that [Mapper.shardFor] can hash
// without boxing. Types not covered here (named string/int types, custom
// structs) fall through to [mapperShardFor], which boxes once via a type
// switch — acceptable because those types are not on any hot path.
type keyKind uint8

const (
	kindOther keyKind = iota
	kindString
	kindInt
	kindInt8
	kindInt16
	kindInt32
	kindInt64
	kindUint
	kindUint8
	kindUint16
	kindUint32
	kindUint64
	kind16Bytes
)

// detectKeyKind classifies N exactly once (at Mapper construction). The single
// any() boxing here is amortised over the Mapper's whole lifetime. A type
// switch matches exact types, not underlying types, so a defined type such as
// `type Key string` resolves to kindOther and uses the boxing fallback — the
// same behaviour [mapperShardFor] already had for such types.
func detectKeyKind[N comparable]() keyKind {
	var zero N
	switch any(zero).(type) {
	case string:
		return kindString
	case int:
		return kindInt
	case int8:
		return kindInt8
	case int16:
		return kindInt16
	case int32:
		return kindInt32
	case int64:
		return kindInt64
	case uint:
		return kindUint
	case uint8:
		return kindUint8
	case uint16:
		return kindUint16
	case uint32:
		return kindUint32
	case uint64:
		return kindUint64
	case [16]byte:
		return kind16Bytes
	default:
		return kindOther
	}
}

// shardFor selects the shard for key k. It produces the identical index to
// [mapperShardFor] (same FNV-1a hash, same mask) but avoids boxing k into
// interface{} on the hot path: the key's concrete type is known from m.kind,
// so the bytes of k are reinterpreted directly via unsafe.Pointer. This is
// sound because m.kind was derived from N's exact dynamic type, so the
// reinterpretation matches N's memory layout precisely. The shared FNV
// helpers guarantee shard placement stays byte-for-byte stable across
// processes, which the persistence/restore path depends on.
func (m *Mapper[N]) shardFor(k N) uint64 {
	// Each unsafe reinterpretation below is sound because m.kind was derived
	// from N's exact dynamic type in detectKeyKind, so &k addresses memory whose
	// layout matches the target pointer type precisely. The pointer never
	// escapes (the value is read, hashed, and discarded), so no allocation or
	// aliasing hazard arises. The //nolint:gosec markers acknowledge the
	// project's audit policy for intentional zero-copy reinterpretation.
	switch m.kind {
	case kindString:
		return fnv1aString(*(*string)(unsafe.Pointer(&k))) & mapperShardMask //nolint:gosec // G103: audited reinterpretation of a string key
	case kindInt:
		return fnv1aUint64(uint64(*(*int)(unsafe.Pointer(&k)))) & mapperShardMask //nolint:gosec // G103: audited reinterpretation of an int key
	case kindInt8:
		return fnv1aUint64(uint64(uint8(*(*int8)(unsafe.Pointer(&k))))) & mapperShardMask //nolint:gosec // G103: audited reinterpretation of an int8 key
	case kindInt16:
		return fnv1aUint64(uint64(uint16(*(*int16)(unsafe.Pointer(&k))))) & mapperShardMask //nolint:gosec // G103: audited reinterpretation of an int16 key
	case kindInt32:
		return fnv1aUint64(uint64(uint32(*(*int32)(unsafe.Pointer(&k))))) & mapperShardMask //nolint:gosec // G103: audited reinterpretation of an int32 key
	case kindInt64:
		return fnv1aUint64(uint64(*(*int64)(unsafe.Pointer(&k)))) & mapperShardMask //nolint:gosec // G103: audited reinterpretation of an int64 key
	case kindUint:
		return fnv1aUint64(uint64(*(*uint)(unsafe.Pointer(&k)))) & mapperShardMask //nolint:gosec // G103: audited reinterpretation of a uint key
	case kindUint8:
		return fnv1aUint64(uint64(*(*uint8)(unsafe.Pointer(&k)))) & mapperShardMask //nolint:gosec // G103: audited reinterpretation of a uint8 key
	case kindUint16:
		return fnv1aUint64(uint64(*(*uint16)(unsafe.Pointer(&k)))) & mapperShardMask //nolint:gosec // G103: audited reinterpretation of a uint16 key
	case kindUint32:
		return fnv1aUint64(uint64(*(*uint32)(unsafe.Pointer(&k)))) & mapperShardMask //nolint:gosec // G103: audited reinterpretation of a uint32 key
	case kindUint64:
		return fnv1aUint64(*(*uint64)(unsafe.Pointer(&k))) & mapperShardMask //nolint:gosec // G103: audited reinterpretation of a uint64 key
	case kind16Bytes:
		v := *(*[16]byte)(unsafe.Pointer(&k)) //nolint:gosec // G103: audited reinterpretation of a [16]byte key
		h := fnvOffset
		for i := 0; i < 16; i++ {
			h ^= uint64(v[i])
			h *= fnvPrime
		}
		return h & mapperShardMask
	default:
		// Exotic key types (named types, structs): one boxing per call, but
		// these never appear on a hot path.
		return mapperShardFor(k)
	}
}

// mapperShard is one of the independently locked stripes of a Mapper.
// The reverse slots (reverse and the tail) hold each key once and answer
// Resolve; the index answers Intern and Lookup by pointing into them.
type mapperShard[N comparable] struct {
	// index maps a key to the intra index of the slot that holds it, without a
	// second copy of the key (rmp #2404; see [keyGroup]). Its length is a power
	// of two. Nil while the shard indexes no key, so an empty shard allocates
	// nothing (rmp #3168).
	index []keyGroup
	// indexed is the number of keys in index, and dead the number of its
	// tombstones. Both fit 32 bits: a key whose intra index does not goes to
	// overflow instead.
	indexed, dead uint32
	// overflow holds the keys whose intra index does not fit an index slot
	// (above math.MaxUint32). Nil in every shard that has not issued 2^32 ids.
	overflow map[N]NodeID
	// reverse is indexed by intra-shard index. A HOLE — an index below next
	// that names no key (an id never born, restored by [Mapper.LoadFrom]) —
	// holds the zero value and has its bit set in holes.
	reverse []N
	// holes is a lazily allocated bitset over reverse: bit i set means index i
	// is a hole. Nil while the shard has none, which is every shard of a mapper
	// that was never restored from a snapshot with holes (WAL v2 step 1).
	holes []uint64
	// holeCount is the number of set bits in holes.
	holeCount int
	// tail holds the slots from tailBase on once a key has been bound at least
	// [mapperTailGap] indices past the end of reverse — which happens after a
	// release cut the end of the shard and the high-water mark kept its indices
	// out of reuse (rmp #3121). The indices between the end of reverse and
	// tailBase are holes that hold no memory at all, and within the tail a slot
	// lives at tail[(i-tailBase)>>mapperPageBits][(i-tailBase)&mapperPageMask],
	// in fixed-size pages allocated on the first binding and freed when every
	// slot of theirs is a hole. A shard that never released keys has no tail, so
	// its reverse table and every read path over it are exactly what they were.
	tail []*[mapperPageSize]N
	// tailBase is the index of the tail's first slot and tailLen its slot count;
	// tailLen is zero exactly when the shard has no tail.
	tailBase, tailLen uint64
	// tailHoles is the tail's hole bitset, indexed from tailBase, and
	// tailHoleCount the number of its set bits.
	tailHoles     []uint64
	tailHoleCount int
	// next is the shard's high-water mark: the intra index the next new key
	// receives. Always >= the shard's last slot + 1; greater when a restore
	// named a next above the last restored index or a release cut the end.
	next uint64
	// idLimit is the reserved limit (WAL v2 step 4): with a reserver installed,
	// every intra index below it is covered by a logged reservation, and a new key
	// whose index is at or above it reserves first. Written by the reserver
	// ([Mapper.PublishReservation]) with no mapper lock; read by the interner
	// under s.mu. Monotone non-decreasing; math.MaxUint64 means unlimited.
	idLimit atomic.Uint64
	// live publishes what [Mapper.Exists] needs to answer without the lock
	// (rmp #3337): the length of reverse in the low 63 bits, and in the top bit
	// ([mapperLiveSlow]) whether the shard holds a hole or a tail. Written only by
	// [mapperShard.publishLiveLocked], under the write lock, after every
	// mutation of reverse, holes or the tail; read with one atomic load.
	live atomic.Uint64
	mu   sync.RWMutex
}

// mapperLiveSlow is the top bit of [mapperShard.live]: set while the shard has a
// hole or a tail, whose slots only the locked [Mapper.Resolve] can classify.
const mapperLiveSlow = uint64(1) << 63

// publishLiveLocked stores the shard's current [mapperShard.live] word. The
// caller holds s.mu for writing and has finished mutating the shard: until the
// store, a lock-free reader sees the state before the mutation, which is the
// state a reader that took the read lock just before the writer would see.
func (s *mapperShard[N]) publishLiveLocked() {
	w := uint64(len(s.reverse))
	if s.holeCount != 0 || s.tailLen != 0 {
		w |= mapperLiveSlow
	}
	s.live.Store(w)
}

// The tail's page size, and the gap past the end of reverse at which a new key
// starts a tail rather than filling the gap with holes (rmp #3121).
const (
	mapperPageBits = 6
	mapperPageSize = 1 << mapperPageBits
	mapperPageMask = mapperPageSize - 1
	mapperTailGap  = mapperPageSize
)

// endLocked returns one past the shard's last slot. The caller holds s.mu.
func (s *mapperShard[N]) endLocked() uint64 {
	if s.tailLen != 0 {
		return s.tailBase + s.tailLen
	}
	return uint64(len(s.reverse))
}

// bindAtLocked binds k at idx, which lies at or beyond the end of reverse and
// is not a bound slot. A small gap is filled with holes, as it always was; a gap
// of [mapperTailGap] or more starts the tail instead. An index inside the gap
// below an existing tail — reachable only by a recovery placement — extends
// reverse up to it. The caller holds s.mu for writing.
func (s *mapperShard[N]) bindAtLocked(idx uint64, k N) {
	dense := uint64(len(s.reverse))
	if s.tailLen == 0 {
		if idx-dense < mapperTailGap {
			s.growToLocked(idx)
			s.reverse = append(s.reverse, k)
			return
		}
		s.tailBase = idx
	}
	if idx < s.tailBase {
		s.growToLocked(idx)
		s.reverse = append(s.reverse, k)
		return
	}
	rel := idx - s.tailBase
	for s.tailLen < rel {
		s.setTailHoleLocked(s.tailLen)
		s.tailLen++
	}
	if rel < s.tailLen {
		s.tailHoles[rel>>6] &^= 1 << (rel & 63)
		s.tailHoleCount--
	} else {
		s.tailLen = rel + 1
	}
	p := int(rel >> mapperPageBits)
	for len(s.tail) <= p {
		s.tail = append(s.tail, nil)
	}
	if s.tail[p] == nil {
		s.tail[p] = new([mapperPageSize]N)
	}
	s.tail[p][rel&mapperPageMask] = k
}

// isTailHoleLocked reports whether tail-relative index rel (< tailLen) is a
// hole. The caller holds s.mu.
func (s *mapperShard[N]) isTailHoleLocked(rel uint64) bool {
	return s.tail[rel>>mapperPageBits] == nil || s.tailBitLocked(rel)
}

// tailBitLocked reports whether rel's bit is set in tailHoles, which is
// allocated only as far as the tail's highest hole. The caller holds s.mu.
func (s *mapperShard[N]) tailBitLocked(rel uint64) bool {
	w := rel >> 6
	return w < uint64(len(s.tailHoles)) && s.tailHoles[w]&(1<<(rel&63)) != 0
}

// setTailHoleLocked marks tail-relative index rel a hole. The caller holds s.mu
// for writing.
func (s *mapperShard[N]) setTailHoleLocked(rel uint64) {
	w := rel >> 6
	for uint64(len(s.tailHoles)) <= w {
		s.tailHoles = append(s.tailHoles, 0)
	}
	if s.tailHoles[w]&(1<<(rel&63)) == 0 {
		s.tailHoles[w] |= 1 << (rel & 63)
		s.tailHoleCount++
	}
}

// resolveTailLocked is [Mapper.Resolve] for an index at or beyond the end of
// reverse. The caller holds s.mu.
func (s *mapperShard[N]) resolveTailLocked(idx uint64) (N, bool) {
	var zero N
	if s.tailLen == 0 || idx < s.tailBase || idx-s.tailBase >= s.tailLen {
		return zero, false
	}
	rel := idx - s.tailBase
	if s.isTailHoleLocked(rel) {
		return zero, false
	}
	return s.tail[rel>>mapperPageBits][rel&mapperPageMask], true
}

// unplaceTailLocked turns the bound tail slot idx into a hole, frees its page
// when the page holds no bound slot any more, and cuts the holes at the end of
// the tail, dropping the tail once it binds nothing. It reports false when idx
// is not a bound tail slot. The caller holds s.mu for writing.
func (s *mapperShard[N]) unplaceTailLocked(idx uint64) bool {
	if s.tailLen == 0 || idx < s.tailBase || idx-s.tailBase >= s.tailLen {
		return false
	}
	rel := idx - s.tailBase
	if s.isTailHoleLocked(rel) {
		return false
	}
	p := rel >> mapperPageBits
	var zero N
	s.tail[p][rel&mapperPageMask] = zero
	s.setTailHoleLocked(rel)
	lo, hi := p<<mapperPageBits, min((p+1)<<mapperPageBits, s.tailLen)
	free := true
	for i := lo; i < hi && free; i++ {
		free = s.tailBitLocked(i)
	}
	if free {
		s.tail[p] = nil
	}
	s.next = max(s.next, s.tailBase+s.tailLen)
	for s.tailLen > 0 && s.isTailHoleLocked(s.tailLen-1) {
		s.tailLen--
		if s.tailBitLocked(s.tailLen) {
			s.tailHoles[s.tailLen>>6] &^= 1 << (s.tailLen & 63)
			s.tailHoleCount--
		}
	}
	pages := int((s.tailLen + mapperPageMask) >> mapperPageBits)
	clear(s.tail[pages:])
	s.tail = s.tail[:pages]
	if s.tailLen == 0 {
		s.tail, s.tailHoles, s.tailBase, s.tailHoleCount = nil, nil, 0, 0
	} else if words := int((s.tailLen + 63) >> 6); len(s.tailHoles) > words {
		s.tailHoles = s.tailHoles[:words]
	}
	return true
}

// walkTailLocked is [Mapper.Walk] over the tail of shard shardIdx. It reports
// false when fn stopped the walk. The caller holds s.mu.
func (s *mapperShard[N]) walkTailLocked(shardIdx uint64, fn func(NodeID, N) bool) bool {
	for p, pg := range s.tail {
		if pg == nil {
			continue
		}
		lo := uint64(p) << mapperPageBits
		hi := min(lo+mapperPageSize, s.tailLen)
		for rel := lo; rel < hi; rel++ {
			if s.tailBitLocked(rel) {
				continue
			}
			if !fn(packNodeID(shardIdx, s.tailBase+rel), pg[rel&mapperPageMask]) {
				return false
			}
		}
	}
	return true
}

// isHoleLocked reports whether intra index idx (< len(reverse)) is a hole. The
// caller holds s.mu.
func (s *mapperShard[N]) isHoleLocked(idx uint64) bool {
	w := idx >> 6
	return w < uint64(len(s.holes)) && s.holes[w]&(1<<(idx&63)) != 0
}

// setHoleLocked marks idx as a hole. The caller holds s.mu for writing.
func (s *mapperShard[N]) setHoleLocked(idx uint64) {
	w := idx >> 6
	if w >= uint64(len(s.holes)) {
		grown := make([]uint64, w+1)
		copy(grown, s.holes)
		s.holes = grown
	}
	if s.holes[w]&(1<<(idx&63)) == 0 {
		s.holes[w] |= 1 << (idx & 63)
		s.holeCount++
	}
}

// growToLocked extends reverse with holes up to (not including) idx. The caller
// holds s.mu for writing.
func (s *mapperShard[N]) growToLocked(idx uint64) {
	var zero N
	for uint64(len(s.reverse)) < idx {
		s.setHoleLocked(uint64(len(s.reverse)))
		s.reverse = append(s.reverse, zero)
	}
}

// trimTrailingHolesLocked cuts the holes at the end of reverse and gives back
// the capacity that frees (rmp #3119). The high-water mark keeps the trimmed
// indices out of reuse, so no id is issued twice. The caller holds s.mu for
// writing.
func (s *mapperShard[N]) trimTrailingHolesLocked() {
	oldLen := uint64(len(s.reverse))
	s.next = max(s.next, oldLen)
	n := oldLen
	for n > 0 && s.isHoleLocked(n-1) {
		n--
		s.holes[n>>6] &^= 1 << (n & 63)
		s.holeCount--
	}
	if n == oldLen {
		return
	}
	s.reverse = s.reverse[:n]
	if uint64(cap(s.reverse)) > 2*n+64 {
		if n == 0 {
			s.reverse = nil
		} else {
			trimmed := make([]N, n)
			copy(trimmed, s.reverse)
			s.reverse = trimmed
		}
	}
	if s.holeCount == 0 {
		s.holes = nil
	} else if words := int((n + 63) >> 6); len(s.holes) > words {
		if cap(s.holes) > 2*words {
			trimmed := make([]uint64, words)
			copy(trimmed, s.holes)
			s.holes = trimmed
		} else {
			s.holes = s.holes[:words]
		}
	}
}

// NewMapper returns a fresh, empty Mapper ready for concurrent use.
func NewMapper[N comparable]() *Mapper[N] {
	// Each shard's key index stays nil until the shard interns its first key,
	// under the shard's write lock (see [Mapper.indexKeyLocked]); a nil index
	// reads as empty. Allocating all of them here cost every Mapper about 12 KB
	// before it held a single key (rmp #3168).
	return &Mapper[N]{kind: detectKeyKind[N](), seed: maphash.MakeSeed()}
}

// Reserve pre-allocates interning capacity for an expected total of n
// distinct keys, spread evenly across the Mapper's shards. It is a pure
// capacity hint: it never assigns a NodeID, never changes the NodeID a
// future [Mapper.Intern] will assign, and never changes iteration or
// resolution order. Calling Reserve only reduces the number of map and
// slice re-growths the subsequent Intern calls incur, which is the
// project's "pre-size all slices and maps" mandate applied to bulk
// ingest. A non-positive n is a no-op.
//
// Because keys hash uniformly across the 256 shards, the per-shard
// reservation is ceil(n / shardCount); a heavily skewed key
// distribution may still grow some shards past the hint, which is
// harmless. Reserve takes each shard's write lock in turn and is safe
// for concurrent use, though it is intended to be called once, before
// ingest begins, on a quiescent Mapper.
func (m *Mapper[N]) Reserve(n int) {
	if n <= 0 {
		return
	}
	perShard := (n + mapperShardCount - 1) / mapperShardCount
	for i := range m.shards {
		s := &m.shards[i]
		s.mu.Lock()
		// Only grow: never discard already-interned state. The key index is
		// rebuilt at the hinted size when it is smaller, and the reverse slice
		// is grown via a capacity-preserving reallocation when it is still
		// smaller than the hint.
		if want := keyIndexGroupsFor(perShard); len(s.index) < want {
			m.rebuildIndexLocked(s, want)
		}
		if cap(s.reverse) < perShard {
			grown := make([]N, len(s.reverse), perShard)
			copy(grown, s.reverse)
			s.reverse = grown
		}
		s.mu.Unlock()
	}
}

// Intern returns the [NodeID] associated with k, allocating a new one
// on first encounter. Subsequent calls with the same value return the
// same NodeID. The fast path (k already interned) takes a read lock
// only and performs no heap allocation.
func (m *Mapper[N]) Intern(k N) NodeID {
	id, _ := m.InternNew(k)
	return id
}

// InternNew is [Mapper.Intern] with the answer to "did this call CREATE the
// node?".
//
// created is true exactly once per key, on the call that first assigns it an
// id. It exists because a layer above has to record WHEN a node came into
// existence — MVCC needs a reader from before that instant not to see it — and
// the alternative, a Lookup before every Intern, puts a second map probe on the
// hottest write path there is, on behalf of a case that happens once per node.
//
// Safe for concurrent use; concurrent callers racing on the same new key see
// exactly one created=true between them.
func (m *Mapper[N]) InternNew(k N) (id NodeID, created bool) {
	return m.InternNewHook(k, nil)
}

// InternNewHook is [Mapper.InternNew] with a callback invoked, for a newly
// created id only, WHILE THE SHARD WRITE LOCK IS STILL HELD.
//
// # Why the hook and not a call after the return
//
// The layer above records when each node came into existence, so a reader from
// before that instant does not see it. Recording it after InternNew returns
// leaves a window in which the node is already reachable through [Mapper.Walk]
// and carries no such record — and a reader in that window treats it as having
// existed forever, emitting a row for a node that does not exist yet.
//
// Publishing the record under this lock closes it: [Mapper.Walk] holds the same
// shard's read lock, so a reader that can see the id is ordered after the
// callback that recorded it.
//
// onCreate must not re-enter the Mapper. It may take other locks, and the
// order that establishes — mapper shard, then the caller's own — must not be
// inverted anywhere.
func (m *Mapper[N]) InternNewHook(k N, onCreate func(NodeID)) (id NodeID, created bool) {
	shardIdx := m.shardFor(k)
	s := &m.shards[shardIdx]

	s.mu.RLock()
	id, ok := m.lookupLocked(s, shardIdx, k)
	s.mu.RUnlock()
	if ok {
		return id, false
	}
	return m.internSlowHook(s, shardIdx, k, onCreate)
}

// internSlow is the write-locked slow path of [Mapper.Intern]. It is
// also called directly by concurrency tests to deterministically
// exercise the double-check that resolves the race between two
// goroutines that both miss the read-locked fast path for the same
// key.
func (m *Mapper[N]) internSlow(s *mapperShard[N], shardIdx uint64, k N) NodeID {
	id, _ := m.internSlowNew(s, shardIdx, k)
	return id
}

// internSlowNew is [Mapper.internSlow] reporting whether it created the id.
func (m *Mapper[N]) internSlowNew(s *mapperShard[N], shardIdx uint64, k N) (NodeID, bool) {
	return m.internSlowHook(s, shardIdx, k, nil)
}

// internSlowHook is [Mapper.internSlowNew] with the creation callback.
func (m *Mapper[N]) internSlowHook(s *mapperShard[N], shardIdx uint64, k N, onCreate func(NodeID)) (NodeID, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id, ok := m.lookupLocked(s, shardIdx, k); ok {
		return id, false
	}
	defer s.publishLiveLocked()
	// The new key takes the shard's high-water mark. It equals len(reverse)
	// except after a restore that named a higher next, when the indices in
	// between become holes: ids that were reserved and never born.
	idx := max(s.next, s.endLocked())
	if ref := m.reserver.Load(); ref != nil {
		// WAL v2 step 4: the id is issued only once a logged reservation covers it.
		// The lock order is mapper shard, then the reserver's (the WAL writer's).
		if idx >= s.idLimit.Load() {
			ref.r.ReserveIDs(int(shardIdx), idx+1)
		}
	}
	id := packNodeID(shardIdx, idx)
	if s.tailLen == 0 && idx == uint64(len(s.reverse)) {
		s.reverse = append(s.reverse, k)
	} else {
		s.bindAtLocked(idx, k)
	}
	s.next = idx + 1
	m.indexKeyLocked(s, shardIdx, k, idx)
	if onCreate != nil {
		onCreate(id)
	}
	return id, true
}

// Lookup returns the [NodeID] previously assigned to k and true, or
// the zero NodeID and false when k has not been interned. The fast
// path holds a read lock only and performs no heap allocation. Unlike
// [Mapper.Intern], Lookup never mutates the Mapper, which makes it
// the right primitive for read-only operations (HasEdge, Neighbours,
// existence checks) on backends layered above the Mapper.
func (m *Mapper[N]) Lookup(k N) (NodeID, bool) {
	shardIdx := m.shardFor(k)
	s := &m.shards[shardIdx]
	s.mu.RLock()
	id, ok := m.lookupLocked(s, shardIdx, k)
	s.mu.RUnlock()
	return id, ok
}

// Resolve returns the value previously interned under id, or the zero
// value of N and false when id was not produced by this Mapper or is a hole
// (an id below the shard's high-water mark that names no key).
func (m *Mapper[N]) Resolve(id NodeID) (N, bool) {
	// unpackNodeID always returns a shard index in [0, mapperShardCount)
	// thanks to the mask, so no further bounds check on shardIdx is
	// needed; the intra-shard index is bounds-checked against the
	// reverse slice length.
	shardIdx, idx := unpackNodeID(id)
	s := &m.shards[shardIdx]
	s.mu.RLock()
	defer s.mu.RUnlock()
	if idx >= uint64(len(s.reverse)) {
		return s.resolveTailLocked(idx)
	}
	if s.isHoleLocked(idx) {
		var zero N
		return zero, false
	}
	return s.reverse[idx], true
}

// Exists reports whether id names an interned value: exactly the second result
// of [Mapper.Resolve], without the value (rmp #3337).
//
// Concurrency: safe for concurrent use with every other method. On a shard that
// holds no hole and no tail — every shard of a mapper that never released a key
// and was not restored from a snapshot with holes — it takes no lock and
// performs one atomic load: the answer is whether id's intra index lies below
// the shard's published length. A mutation becomes visible to it when the
// writer publishes, still under the write lock, after the mutation is complete;
// an Exists that loads the word before that answers as of the state before the
// mutation, as a [Mapper.Resolve] that took the read lock before the writer
// would. A key being released concurrently ([Mapper.Unplace]) therefore reads
// as present until the release is complete and absent afterwards, and its hole
// then routes every later Exists on that shard through [Mapper.Resolve], which
// classifies holes and tail slots under the read lock.
func (m *Mapper[N]) Exists(id NodeID) bool {
	shardIdx, idx := unpackNodeID(id)
	if w := m.shards[shardIdx].live.Load(); w&mapperLiveSlow == 0 {
		return idx < w
	}
	_, ok := m.Resolve(id)
	return ok
}

// Walk invokes fn for every interned (NodeID, value) pair, skipping holes, taking
// each shard's RLock once for the whole iteration instead of once
// per Resolve call. Returns early when fn returns false.
//
// Concurrency: Walk holds each shard's RLock while iterating that
// shard, so concurrent Intern calls on the same shard block until
// Walk advances past it. Concurrent Resolve calls on the same shard
// also block (the read lock is held for the duration of the inner
// loop). Use Walk for bulk export where many Resolves would
// otherwise dominate; prefer Resolve for individual lookups.
//
// The callback must not re-enter this Mapper — directly or through
// any structure layered above it (Lookup, Intern, Resolve, Len) —
// while a concurrent writer may be running: a key walked in shard S
// re-locks shard S on Lookup, and once a writer's Intern queues on
// that shard's write lock, sync.RWMutex admits no new readers, so
// the nested read lock deadlocks the callback, the writer, and every
// future operation on the shard. Snapshot the (NodeID, value) pairs
// inside the callback and resolve any dependent state after Walk
// returns instead (see cypher task #1339).
func (m *Mapper[N]) Walk(fn func(NodeID, N) bool) {
	for shardIdx := uint64(0); shardIdx < mapperShardCount; shardIdx++ {
		s := &m.shards[shardIdx]
		s.mu.RLock()
		for intraIdx, v := range s.reverse {
			if s.holes != nil && s.isHoleLocked(uint64(intraIdx)) {
				continue
			}
			if !fn(packNodeID(shardIdx, uint64(intraIdx)), v) {
				s.mu.RUnlock()
				return
			}
		}
		if s.tailLen != 0 && !s.walkTailLocked(shardIdx, fn) {
			s.mu.RUnlock()
			return
		}
		s.mu.RUnlock()
	}
}

// MapperCursor is a resumable position in [Mapper.Walk] order, consumed and
// advanced by [Mapper.AppendIDs]. The zero value is the start of the walk.
//
// A MapperCursor is a plain value: it is not safe for concurrent use by
// several goroutines, but it holds no lock and no reference into the Mapper,
// so it may be kept across calls and abandoned at any time.
type MapperCursor struct {
	shard uint64
	intra uint64
}

// Done reports whether the cursor has passed the last shard, so a further
// [Mapper.AppendIDs] appends nothing.
func (c MapperCursor) Done() bool { return c.shard >= mapperShardCount }

// AppendIDs appends to dst the ids of at most limit interned values, holes
// skipped, starting at cur and in exactly [Mapper.Walk] order, and returns the
// extended slice and the position just after the last id visited. Repeated
// calls from the zero cursor until [MapperCursor.Done] visit every id Walk
// would visit, once each, plus any id interned behind the cursor's position
// while the walk is in progress.
//
// Concurrency: safe for concurrent use. Each shard's RLock is held only while
// that shard's ids are copied into dst, and no caller code runs under any
// Mapper lock, so — unlike Walk — the caller may re-enter the Mapper between
// calls. A limit of zero or less appends nothing and returns cur unchanged.
func (m *Mapper[N]) AppendIDs(dst []NodeID, cur MapperCursor, limit int) ([]NodeID, MapperCursor) {
	for limit > 0 && cur.shard < mapperShardCount {
		s := &m.shards[cur.shard]
		s.mu.RLock()
		n := uint64(len(s.reverse))
		for cur.intra < n && limit > 0 {
			if s.holes == nil || !s.isHoleLocked(cur.intra) {
				dst = append(dst, packNodeID(cur.shard, cur.intra))
				limit--
			}
			cur.intra++
		}
		if s.tailLen != 0 {
			cur.intra = max(cur.intra, s.tailBase)
			n = s.tailBase + s.tailLen
			for cur.intra < n && limit > 0 {
				rel := cur.intra - s.tailBase
				if s.tail[rel>>mapperPageBits] == nil {
					cur.intra = min(n, s.tailBase+(rel|mapperPageMask)+1)
					continue
				}
				if !s.isTailHoleLocked(rel) {
					dst = append(dst, packNodeID(cur.shard, cur.intra))
					limit--
				}
				cur.intra++
			}
		}
		s.mu.RUnlock()
		if cur.intra >= n {
			cur.shard++
			cur.intra = 0
		}
	}
	return dst, cur
}

// Len returns the total number of values currently interned across
// every shard, holes excluded. The returned count is a consistent snapshot
// per shard but may not reflect concurrent inserts in other shards.
func (m *Mapper[N]) Len() int {
	n := 0
	for i := range m.shards {
		s := &m.shards[i]
		s.mu.RLock()
		n += len(s.reverse) - s.holeCount + int(s.tailLen) - s.tailHoleCount
		s.mu.RUnlock()
	}
	return n
}

// MaxNodeID returns one more than the largest [NodeID] whose slot the Mapper
// still holds: every interned id, and every hole below the last interned id of
// its shard, lies below it (it bounds the id space, not the node count). Holes
// at the end of a shard that [Mapper.Unplace] trimmed are not counted: they
// name no key, no walk visits them, and their indices are never issued again.
// It is the natural size for an array indexed directly by NodeID (e.g. a CSR
// offsets array). Returns 0 when no slot is held.
func (m *Mapper[N]) MaxNodeID() NodeID {
	var maxIntra uint64
	for i := range m.shards {
		s := &m.shards[i]
		s.mu.RLock()
		if e := s.endLocked(); e > maxIntra {
			maxIntra = e
		}
		s.mu.RUnlock()
	}
	if maxIntra == 0 {
		return 0
	}
	// Last assignable intra-shard index is maxIntra-1. The largest
	// possible NodeID is therefore packed with that index and shard
	// 255. We return one more than that, so the result equals the
	// length of a NodeID-indexed array large enough to cover every id.
	return packNodeID(mapperShardCount-1, maxIntra-1) + 1
}

// mapperShardFor routes a comparable value to a shard index using a
// deterministic FNV-1a hash. The hash is stable across processes for any
// key whose VALUE is address-independent, so a snapshot written by one
// process and reopened by another agrees on the same NodeID for the same
// natural key — the prerequisite for cross-process snapshot+recovery
// without label drift in [snapshot.ApplyLabelsToGraph] /
// [snapshot.ApplyPropertiesToGraph].
//
// # The address-independence precondition
//
// That qualifier is not a hedge, and it is not a gap. A comparable Go
// type containing a pointer, an unsafe.Pointer or a channel compares by
// ADDRESS, so for such a key the two properties fail together: the
// default branch below formats it through "%v", which renders the
// address, AND Go equality on it is address equality, so a key decoded
// into a fresh allocation is not the key that was written even when it
// carries identical data. "The same natural key" cannot be expressed in
// a second process at all, which is why no hash could make it stable.
//
// The consequence is refused rather than absorbed: [Mapper.LoadFrom]
// already rejects the resulting shard disagreement, and since rmp #2528
// it attributes it to the key type via [ErrMapperKeyNotPortable] instead
// of reporting a corrupted snapshot. A pointer-bearing key is therefore
// usable in memory and refused at restore, loudly, naming the cause.
//
// The previous implementation hashed via [hash/maphash.Comparable] with
// a process-local seed; the seed cannot be serialised (see the
// hash/maphash godoc), so durability of NodeID assignments required
// either persisting the mapper or replacing the hash. The FNV path
// here is the smaller fix and was selected after audit (Sprint 56 T3).
//
// Trade-off: FNV-1a does not resist hash flooding from attacker-
// controlled keys. The GoGraph mapper is an internal interning table
// behind a graph-level API; callers that expose natural keys to
// untrusted input should validate / rate-limit before [Mapper.Intern].
//
// Common comparable types (string, ints, fixed-size byte arrays) take
// dedicated zero-allocation fast paths driven by [fnv1aString] /
// [fnv1aUint64]; less common comparable types fall through to a
// [hash/fnv.New64a] + fmt.Fprintf path that handles arbitrary
// fmt-encodable values.
func mapperShardFor[N comparable](k N) uint64 {
	switch v := any(k).(type) {
	case string:
		return fnv1aString(v) & mapperShardMask
	case int:
		return fnv1aUint64(uint64(v)) & mapperShardMask
	case int8:
		return fnv1aUint64(uint64(uint8(v))) & mapperShardMask
	case int16:
		return fnv1aUint64(uint64(uint16(v))) & mapperShardMask
	case int32:
		return fnv1aUint64(uint64(uint32(v))) & mapperShardMask
	case int64:
		return fnv1aUint64(uint64(v)) & mapperShardMask
	case uint:
		return fnv1aUint64(uint64(v)) & mapperShardMask
	case uint8:
		return fnv1aUint64(uint64(v)) & mapperShardMask
	case uint16:
		return fnv1aUint64(uint64(v)) & mapperShardMask
	case uint32:
		return fnv1aUint64(uint64(v)) & mapperShardMask
	case uint64:
		return fnv1aUint64(v) & mapperShardMask
	case [16]byte: // UUID-style keys (txn.NewUUIDCodec)
		h := fnvOffset
		for i := 0; i < 16; i++ {
			h ^= uint64(v[i])
			h *= fnvPrime
		}
		return h & mapperShardMask
	default:
		// Fallback for less common comparable types (custom structs,
		// arrays, float64, etc.). fmt.Sprintf into a fresh hash is
		// acceptable here because the hot-path types are covered above,
		// and it is address-independent for every key that can be
		// reproduced in another process at all — see the
		// address-independence precondition above for why a key it
		// renders as an address is refused at restore rather than
		// hashed differently.
		h := fnv.New64a()
		_, _ = fmt.Fprintf(h, "%v", v)
		return h.Sum64() & mapperShardMask
	}
}

// packNodeID encodes a (shard, intra-shard index) pair into a NodeID.
// The shard index occupies the low mapperShardBits bits and the
// intra-shard index occupies the high bits.
func packNodeID(shard, idx uint64) NodeID {
	return NodeID((idx << mapperShardBits) | (shard & mapperShardMask))
}

// unpackNodeID is the inverse of [packNodeID].
func unpackNodeID(id NodeID) (shard, idx uint64) {
	v := uint64(id)
	return v & mapperShardMask, v >> mapperShardBits
}
