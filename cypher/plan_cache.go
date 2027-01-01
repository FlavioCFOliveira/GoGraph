package cypher

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// DefaultPlanCacheCapacity is the default upper bound on the TOTAL number
// of entries held by an [Engine]'s plan cache, across every shard.
// Chosen so that a typical OLTP workload — the same hundreds of queries
// reissued by connection pools and ORMs — stays entirely in-cache without
// unbounded growth under high query-text churn (parameter-baked queries,
// ad-hoc analytics, fuzzed input).
//
// Configure a different capacity via [EngineOptions.PlanCacheCapacity];
// pass 0 to use the default, or a positive integer to override. A
// negative value is clamped to the default by the constructor.
const DefaultPlanCacheCapacity = 1024

// planCacheShards is the number of independently-locked shards a
// [planCache] is divided into, before the clamp in [newPlanCacheWithShards]
// reduces it to fit a small capacity.
//
// It is measured on two OPPOSED axes, and it is the minimum of their sum
// rather than the best point on either. Contention falls monotonically with
// the count and has no knee, so that axis alone would choose the largest
// count measured. Hit rate falls with it too, and costs far more: dividing
// one bound into N fixed per-shard bounds lets an uneven hash overfill a
// shard while its neighbours sit part-empty, and a miss is a full recompile
// (~1.8 us) against a hit of tens of nanoseconds, so one lost point of hit
// rate outweighs a doubling of the count.
//
// At 16, 78% of the whole available contention reduction is bought for at
// most half a point of hit rate at working sets up to 75% of capacity, and
// for nothing at all at or below half capacity. Both ladders, the noise
// floor they were read against, and the price of every rung are in
// docs/benchmarks/cypher-plan-cache-shard-2026-09-16-2851-2852/shard-count.md;
// they are deliberately NOT restated here, because a number copied into two
// places drifts. This constant is the only thing that has to change to move
// the decision.
const planCacheShards = 16

// planCacheMaxBytes bounds the memory the entries keep, by the upper bound each one states
// ([planCacheEntry]). Every
// shard has an equal part, and an entry over it is not cached: it is compiled again for
// each execution.
const planCacheMaxBytes = 256 << 20

// planCacheSlot is one cached entry of a [planCacheShard]. The slots of a shard
// are allocated once, at construction, and reused for its whole life, so
// installing an entry allocates nothing beyond what the key map itself needs.
type planCacheSlot struct {
	key   string
	value *planCacheEntry
	bytes int64  // what the slot adds to the shard's bytes
	hash  uint64 // the key's shard hash, which the ghost queue remembers
	freq  uint8  // S3-FIFO access frequency, saturating at planCacheMaxFreq
}

// planCacheMaxFreq is the S3-FIFO frequency ceiling: two bits, as in the paper.
const planCacheMaxFreq = 3

// planCacheRing is a fixed-capacity FIFO of slot indices: push appends at the
// tail, pop removes the head. Its backing array is allocated once.
type planCacheRing struct {
	buf     []int32
	head, n int32
}

func (r *planCacheRing) push(i int32) {
	t := r.head + r.n
	if t >= int32(len(r.buf)) {
		t -= int32(len(r.buf))
	}
	r.buf[t] = i
	r.n++
}

func (r *planCacheRing) pop() int32 {
	i := r.buf[r.head]
	r.head++
	if r.head == int32(len(r.buf)) {
		r.head = 0
	}
	r.n--
	return i
}

// planCacheGhost is the S3-FIFO ghost queue: the hashes, and only the hashes, of
// the most recent entries evicted from the small queue, in a fixed ring whose
// oldest hash is overwritten when it is full. by maps a hash to its ring
// position so membership is O(1); a hash reinserted into the cache is removed
// from by and its ring position becomes dead, and an overwrite deletes a hash
// from by only while by still points at the overwritten position.
type planCacheGhost struct {
	ring    []uint64
	by      map[uint64]int32
	head, n int32
	cap     int32 // of ring, which add allocates with by: a cache that evicts nothing has no use for them
}

// take reports whether h is in the ghost and, when it is, removes it.
func (g *planCacheGhost) take(h uint64) bool {
	if _, ok := g.by[h]; !ok {
		return false
	}
	delete(g.by, h)
	return true
}

// add records h as the newest ghost, overwriting the oldest when full. A
// zero-capacity ghost (a one-entry shard) records nothing.
func (g *planCacheGhost) add(h uint64) {
	c := g.cap
	if c == 0 {
		return
	}
	if g.ring == nil {
		g.ring, g.by = make([]uint64, c), make(map[uint64]int32, c)
	}
	var pos int32
	if g.n < c {
		pos = g.head + g.n
		if pos >= c {
			pos -= c
		}
		g.n++
	} else {
		pos = g.head
		if old := g.ring[pos]; g.by[old] == pos {
			delete(g.by, old)
		}
		g.head++
		if g.head == c {
			g.head = 0
		}
	}
	g.ring[pos] = h
	g.by[h] = pos
}

func (g *planCacheGhost) reset() {
	g.head, g.n = 0, 0
	clear(g.by)
}

// planCacheShardState is the state of one shard; [planCacheShard] pads it.
type planCacheShardState struct {
	mu    sync.Mutex // guards every other field; cap, sCap and maxBytes are written only at construction
	by    map[string]int32
	slots []planCacheSlot
	free  []int32 // unused slot indices, a stack within a fixed backing array
	small planCacheRing
	main  planCacheRing
	ghost planCacheGhost
	cap   int32 // this shard's entry bound
	sCap  int32 // small-queue target: cap/10, at least 1

	bytes    int64 // the memory of the entries, at most maxBytes
	maxBytes int64 // written only at construction
}

// planCacheShardPadBytes pads [planCacheShard] out to a whole number of
// 128-byte lines — the LARGER of the two line sizes Go assumes for this
// module's shipped targets (internal/cpu.CacheLinePadSize is 128 on arm64 and 64
// on amd64) — so that two shards locked by two cores never write to the same
// line. It is derived from the state's size, so adding a field cannot silently
// misalign the stride; TestPlanCacheShard_IsCacheLineSized pins the result.
const planCacheShardPadBytes = (128 - unsafe.Sizeof(planCacheShardState{})%128) % 128

// planCacheShard is one independently-locked slice of a [planCache]: its own
// mutex, its own S3-FIFO queues, its own map and its own capacity bound. Nothing
// is shared with any other shard, so two lookups whose keys hash to different
// shards never touch the same memory.
type planCacheShard struct {
	planCacheShardState
	_ [planCacheShardPadBytes]byte
}

// planCache is a bounded cache keyed by query text, SHARDED by a hash of that
// key, whose shards evict by S3-FIFO. Each shard holds a key map, a fixed array
// of slots and three fixed rings behind its own mutex, so N shards admit N
// concurrent lookups of keys that hash apart and no lookup, install or eviction
// allocates beyond the key map's own needs. The mutex is held only across the
// map and ring manipulation. Every field of the cached *planCacheEntry that the
// cache itself publishes is written before [planCache.loadOrStore] installs it
// and never again, so callers operate on the returned pointer without any
// further synchronisation; the two memos filled lazily on it afterwards
// ([planCacheEntry.scalarUse] and [planCacheEntry.countVarRewrite]) are NOT
// covered by that and carry their own.
//
// # Why it is sharded
//
// A single mutex across the whole cache made the warm lookup SLOWER with
// more cores, not faster: [Engine.parseAndAnalyse] on a warm cache measured
// 15.04 ns/op at -cpu=1 and 92.14 ns/op at -cpu=10 (66.5 M/s down to
// 10.9 M/s — ten cores delivering 16% of one core's throughput), with the
// mutex profile charging 98.46% of 19.75 s of delay to (*planCache).get.
// The path is on EVERY statement the engine executes. Evidence:
// docs/benchmarks/cypher-parse-lab-2026-09-16-spike2846/ and
// docs/benchmarks/cypher-plan-cache-shard-2026-09-16-2851-2852/.
//
// # Eviction is S3-FIFO, per shard
//
// Each shard runs S3-FIFO (J. Yang, Y. Zhang, Z. Qiu, Y. Yue, K. V. Rashmi,
// "FIFO queues are all you need for cache eviction", SOSP 2023, Algorithm 1),
// written from the paper with no code copied. A new key enters the SMALL FIFO,
// sized to a tenth of the shard; a hit only raises the entry's two-bit
// frequency, so a hit moves nothing. When the shard is full, the small queue's
// oldest entry moves to the MAIN FIFO if it was hit more than once since it was
// inserted, and is otherwise dropped with its hash remembered in the GHOST
// queue; a key found in the ghost re-enters straight into the main queue. The
// main queue drops its oldest entry whose frequency is zero, reinserting and
// decrementing the others. Keys requested once — ad-hoc, literal-baked query
// texts — therefore leave through the small queue without displacing the
// plans a workload reuses. One deviation from Algorithm 1 is deliberate: an
// install evicts exactly one entry, so a promotion that overfills the main queue
// ends the eviction once the main queue has dropped one.
//
// Measured against the LRU it replaced (rmp #3047), at the default capacity:
// the hit rate rose on both skewed workloads, a miss allocates no more, and
// contention at 8 and 64 goroutines did not regress. The numbers are in
// docs/benchmarks/cypher-plan-cache-policy-2026-12-02-3047/ and are deliberately
// not restated here.
//
// Sharding makes the order per shard: an install that overflows a shard evicts
// from THAT SHARD only. The hit/miss semantics are unchanged by either the
// policy or the sharding: a key that is present is still found, a key that is
// absent still misses, and the plan built for a key is unchanged. Only WHICH
// entry is dropped at capacity depends on them. The cache remains a cache —
// correctness never depends on an entry surviving, because a miss simply
// recompiles.
//
// # The total bound is exact
//
// [newPlanCacheWithShards] divides the requested capacity across the shards
// so the per-shard bounds SUM to exactly the requested total: with capacity
// C over N shards, C%N shards hold ⌈C/N⌉ entries and the rest hold ⌊C/N⌋.
// Each shard enforces its own bound under its own lock, so the total entry
// count can never exceed C, and [planCache.Capacity] reports C.
// The shard count is clamped to the largest power of two not exceeding the
// capacity, so no shard is ever given a bound of zero — a zero-bound shard
// would silently make every key hashing to it permanently uncacheable.
//
// The memory of the entries has a bound of its own, [planCacheMaxBytes], in equal parts
// for the shards. Only plans of long statements, or of very wide rows, reach it.
//
// # Metrics
//
// Hit, miss, eviction and invalidation events are reported via the
// global metrics surface under the names:
//
//   - cypher.plan_cache.hits
//   - cypher.plan_cache.misses
//   - cypher.plan_cache.evictions
//   - cypher.plan_cache.invalidations
//
// Utilisation is published as two gauges (rmp #2201): cypher.plan_cache.size,
// the number of cached plans, and cypher.plan_cache.capacity, the configured
// total bound. Both are published on every change of size — an install, a
// clear — never on a hit, so the warm lookup path pays nothing for them. size is
// an exact atomic count maintained beside the shard mutations; a gauge write
// that loses a race with a concurrent one may briefly show the neighbouring
// value until the next change. The gauges are process-wide: with several
// engines in one process they show the most recent writer's cache.
//
// On the default no-op metrics backend the cost is two atomic loads
// per event. The events are emitted OUTSIDE the shard mutex: the counter
// is still incremented exactly once per lookup, but the work no longer
// lengthens a critical section every caller queues behind.
//
// # Invalidation is a generation, not only an emptying
//
// An entry memoises state read from the index catalog while it is compiled
// (paramTypes), so emptying the cache is not by itself an invalidation: a
// compilation that read the catalog before a DDL and publishes after the DDL's
// [planCache.clear] would re-install the pre-change inference for every later
// caller (rmp #2854, reproduced by plan_cache_ddl_window_test.go). clear
// therefore also advances gen, and [planCache.loadOrStoreAt] installs an entry
// only while gen still equals the value the compilation read before it touched
// the catalog. The check runs under the shard mutex and clear advances gen
// while holding every shard mutex, so a publication either lands before the
// clear, and is removed by it, or sees the new generation and is refused.
//
// planCache is safe for concurrent use by any number of goroutines.
type planCache struct {
	shards []planCacheShard
	seed   maphash.Seed
	mask   uint64
	cap    int
	gen    atomic.Uint64 // advanced by every clear; see the section above
	size   atomic.Int64  // cached entries across every shard; see Metrics above
}

// publishSize records the cache's utilisation gauges after a change of size.
func (c *planCache) publishSize(n int64) {
	metrics.SetGauge("cypher.plan_cache.size", float64(n))
	metrics.SetGauge("cypher.plan_cache.capacity", float64(c.cap))
}

// newPlanCache constructs a planCache with the given capacity and the
// measured default shard count. A non-positive capacity falls back to
// [DefaultPlanCacheCapacity] so misconfiguration cannot silently disable
// the bound.
func newPlanCache(capacity int) *planCache {
	return newPlanCacheWithShards(capacity, planCacheShards)
}

// newPlanCacheWithShards constructs a planCache with an explicit shard
// count. It exists so the shard-count ladder and the eviction-contract
// tests can pin a count; production goes through [newPlanCache].
//
// The effective shard count is the largest power of two that is at most
// both shards and capacity — a power of two so the shard index is a mask
// rather than a division, and at most capacity so every shard is given a
// bound of at least one entry.
//
// Every shard's map, slots and rings are allocated once, with its first entry
// ([planCacheShard.allocate]), and its ghost with its first eviction, sized to its bound:
// an engine that runs few texts does not pay for all of them. The small and main rings can each hold the whole shard, because an entry
// re-admitted from the ghost enters the main queue directly, and the ghost holds
// as many hashes as the main queue's target, cap − sCap.
func newPlanCacheWithShards(capacity, shards int) *planCache {
	if capacity <= 0 {
		capacity = DefaultPlanCacheCapacity
	}
	if shards < 1 {
		shards = 1
	}
	n, limit := 1, min(shards, capacity)
	for n*2 <= limit {
		n *= 2
	}
	c := &planCache{
		shards: make([]planCacheShard, n),
		seed:   maphash.MakeSeed(),
		mask:   uint64(n - 1),
		cap:    capacity,
	}
	// Divide the total bound so the per-shard bounds sum to it EXACTLY:
	// the first capacity%n shards carry one extra entry.
	base, rem := capacity/n, capacity%n
	for i := range c.shards {
		s := &c.shards[i]
		sc := base
		if i < rem {
			sc++
		}
		s.cap = int32(sc)
		s.sCap = max(1, s.cap/10)
		s.maxBytes = planCacheMaxBytes / int64(n)
	}
	return c
}

// allocate gives an empty shard its map, slots and rings.
func (s *planCacheShard) allocate() {
	s.by = make(map[string]int32, s.cap)
	s.slots = make([]planCacheSlot, s.cap)
	s.free = make([]int32, s.cap)
	s.small.buf = make([]int32, s.cap)
	s.main.buf = make([]int32, s.cap)
	s.ghost.cap = s.cap - s.sCap
	s.resetFree()
}

// resetFree marks every slot unused.
func (s *planCacheShard) resetFree() {
	s.free = s.free[:cap(s.free)]
	for i := range s.free {
		s.free[i] = int32(len(s.free) - 1 - i)
	}
}

// locate returns the shard that owns key and the key's hash, which is also what
// the ghost queue remembers. The seed is per-cache and drawn at construction, so
// the shard a given query text lands in is not predictable from outside the
// process — an attacker cannot craft a set of query texts that all collide on one
// shard and evict a hot plan from it.
//
// Every statement calls it, and TestPlanCache_ShardLookupInlines fails when the
// compiler stops inlining it.
func (c *planCache) locate(key string) (*planCacheShard, uint64) {
	h := maphash.String(c.seed, key)
	return &c.shards[h&c.mask], h
}

// get returns the cached entry for key and records the access in the entry's
// S3-FIFO frequency and the hit or miss counter. It returns (nil, false) on a
// miss.
func (c *planCache) get(key string) (*planCacheEntry, bool) {
	v, ok := c.lookup(key)
	if ok {
		c.recordHit()
	} else {
		c.recordMiss()
	}
	return v, ok
}

// lookup is [planCache.get] without the hit and miss counters, for a caller that
// counts the outcome of a statement rather than of each probe it makes
// ([Engine.parseAndAnalyseContext]). It still records the access in the entry's
// S3-FIFO frequency.
func (c *planCache) lookup(key string) (*planCacheEntry, bool) {
	s, _ := c.locate(key)
	s.mu.Lock()
	i, ok := s.by[key]
	var v *planCacheEntry
	if ok {
		v = s.touch(i)
	}
	s.mu.Unlock()
	return v, ok
}

// recordHit and recordMiss count one plan-cache hit or miss.
func (c *planCache) recordHit()  { metrics.IncCounter("cypher.plan_cache.hits", 1) }
func (c *planCache) recordMiss() { metrics.IncCounter("cypher.plan_cache.misses", 1) }

// touch raises slot i's frequency, saturating, and returns its entry.
func (s *planCacheShard) touch(i int32) *planCacheEntry {
	sl := &s.slots[i]
	if sl.freq < planCacheMaxFreq {
		sl.freq++
	}
	return sl.value
}

// loadOrStore returns the cached entry for key when present, recording the
// access, or installs entry. The bool result mirrors sync.Map's LoadOrStore
// semantics: true when a previously-installed entry was returned, false when
// the supplied entry was installed.
//
// When installing exceeds the number of entries OF THAT SHARD, exactly one of them is
// dropped by the S3-FIFO rule; when it exceeds the shard's bytes, as many as it needs.
// metrics.cypher.plan_cache.evictions counts them. An entry of more bytes than a whole
// shard may keep is not installed: the call returns (entry, false). See the eviction
// contract on [planCache].
func (c *planCache) loadOrStore(key string, entry *planCacheEntry) (*planCacheEntry, bool) {
	return c.loadOrStoreAt(key, entry, c.generation())
}

// generation returns the current invalidation generation. A compilation reads
// it BEFORE it reads the index catalog and passes it to
// [planCache.loadOrStoreAt].
func (c *planCache) generation() uint64 { return c.gen.Load() }

// loadOrStoreAt is [planCache.loadOrStore] for an entry compiled under
// generation gen. When a [planCache.clear] has run since gen was read, the
// entry may carry pre-change catalog state, so it is NOT installed: the call
// returns (entry, false) and the cache is left unchanged. The caller may still
// use entry for its own execution, which overlapped the schema change; no later
// caller receives it from the cache.
func (c *planCache) loadOrStoreAt(key string, entry *planCacheEntry, gen uint64) (*planCacheEntry, bool) {
	s, h := c.locate(key)
	s.mu.Lock()
	if i, ok := s.by[key]; ok {
		v := s.touch(i)
		s.mu.Unlock()
		return v, true
	}
	if c.gen.Load() != gen {
		s.mu.Unlock()
		return entry, false
	}
	bytes := entry.cacheBytes + int64(len(key))
	if bytes > s.maxBytes {
		s.mu.Unlock()
		return entry, false
	}
	if s.by == nil {
		s.allocate()
	}
	before := len(s.by)
	for int32(len(s.by)) >= s.cap || s.bytes+bytes > s.maxBytes {
		s.evict()
	}
	evicted := before - len(s.by)
	s.bytes += bytes
	i := s.free[len(s.free)-1]
	s.free = s.free[:len(s.free)-1]
	s.slots[i] = planCacheSlot{key: key, value: entry, bytes: bytes, hash: h}
	s.by[key] = i
	if s.ghost.take(h) {
		s.main.push(i)
	} else {
		s.small.push(i)
	}
	size := c.size.Add(int64(1 - evicted))
	s.mu.Unlock()
	if evicted > 0 {
		metrics.IncCounter("cypher.plan_cache.evictions", uint64(evicted))
	}
	c.publishSize(size)
	return entry, false
}

// evict drops exactly one entry from a full shard: from the small queue while it
// holds at least its target share, from the main queue otherwise. A full shard
// with fewer than sCap small entries holds at least one main entry, so the
// chosen queue is never empty. In a shard that is not full, and holds an entry, it can
// instead move the whole small queue to the main one, from which the next call drops.
func (s *planCacheShard) evict() {
	if s.small.n >= s.sCap || s.main.n == 0 {
		s.evictSmall()
		return
	}
	s.evictMain()
}

// evictSmall moves the small queue's oldest entries hit more than once into the
// main queue, and drops the first one that was not, remembering its hash in the
// ghost. A promotion that takes the main queue past its target ends the
// eviction with one main-queue drop instead.
func (s *planCacheShard) evictSmall() {
	for s.small.n > 0 {
		i := s.small.pop()
		if s.slots[i].freq > 1 {
			s.main.push(i)
			if s.main.n > s.cap-s.sCap {
				s.evictMain()
				return
			}
			continue
		}
		s.ghost.add(s.slots[i].hash)
		s.drop(i)
		return
	}
}

// evictMain drops the main queue's oldest entry with frequency zero, giving
// each older entry with a non-zero frequency another pass at one less. It ends
// within planCacheMaxFreq passes over the queue.
func (s *planCacheShard) evictMain() {
	for s.main.n > 0 {
		i := s.main.pop()
		if sl := &s.slots[i]; sl.freq > 0 {
			sl.freq--
			s.main.push(i)
			continue
		}
		s.drop(i)
		return
	}
}

// drop removes slot i from the map and frees it, releasing its key and entry.
func (s *planCacheShard) drop(i int32) {
	s.bytes -= s.slots[i].bytes
	delete(s.by, s.slots[i].key)
	s.slots[i] = planCacheSlot{}
	s.free = append(s.free, i)
}

// clear removes every cached entry and resets every shard's queues and ghost.
// It is invoked by the DDL operators (CREATE/DROP INDEX, CREATE/DROP
// CONSTRAINT) via [Engine.ClearPlanCache] whenever the schema mutates so that
// subsequent queries re-plan against the new schema.
//
// clear emits cypher.plan_cache.invalidations exactly once per call —
// even when the cache is already empty — so callers can drive the
// metric unconditionally without first inspecting [planCache.Len].
//
// EVERY shard mutex is held across the whole reset, and the reset is split
// into three loops on purpose: acquire all, then reset all, then release all.
// Acquiring mutates nothing, so a concurrent [planCache.get] or
// [planCache.loadOrStore] sees either its shard before ANY shard was reset or
// its shard after EVERY shard was reset — never a cache half cleared. Fusing
// the reset into the acquisition loop would destroy that property.
//
// [planCache.Len] is not such an observer and makes no such claim: it takes
// one shard lock at a time, so a clear running beside it can leave it
// returning a total no instant ever held. It is introspection, and its own
// contract says so.
//
// The order is ascending, but what actually makes the fixed order safe is that
// a shard mutex is a LEAF: nothing inside any shard critical section acquires
// another lock, blocks, or calls out to caller-supplied code — the metrics
// events are emitted outside. No other path holds two shard mutexes.
//
// The generation (see [planCache]) is advanced inside the same all-shards hold,
// which is what turns the emptying into an invalidation. The ghost is emptied
// too: a hash remembered from before the schema change would admit its key
// straight into the main queue of the new schema's cache.
func (c *planCache) clear() {
	for i := range c.shards {
		c.shards[i].mu.Lock()
	}
	removed := 0
	for i := range c.shards {
		s := &c.shards[i]
		removed += len(s.by)
		clear(s.by)
		clear(s.slots)
		s.bytes = 0
		s.resetFree()
		s.small.head, s.small.n = 0, 0
		s.main.head, s.main.n = 0, 0
		s.ghost.reset()
	}
	size := c.size.Add(-int64(removed))
	// Advanced while every shard mutex is still held, so no loadOrStoreAt can
	// install an entry compiled under the old generation after this clear.
	c.gen.Add(1)
	for i := range c.shards {
		c.shards[i].mu.Unlock()
	}
	metrics.IncCounter("cypher.plan_cache.invalidations", 1)
	c.publishSize(size)
}

// Len returns the current number of cached entries across every shard.
// Intended for tests and operational introspection.
//
// The shards are counted one at a time, each under its own mutex, so the
// result is not an instantaneous snapshot of the whole cache when writers
// are concurrently active. It is nonetheless a sound BOUND: each shard's
// count never exceeds that shard's own capacity, so any sum of per-shard
// reads is at most [planCache.Capacity].
func (c *planCache) Len() int {
	n := 0
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		n += len(s.by)
		s.mu.Unlock()
	}
	return n
}

// Capacity returns the configured maximum TOTAL number of entries, summed
// over every shard. Intended for tests and operational introspection.
func (c *planCache) Capacity() int { return c.cap }

// Shards returns the effective number of shards. Intended for tests and
// operational introspection.
func (c *planCache) Shards() int { return len(c.shards) }

const (
	// rewriteSlots is the number of texts whose rewrite a [rewriteMemo] can hold, and
	// rewriteMaxText the longest text it holds. Together they bound its memory: at most
	// about 1.5 MiB for an engine, and some tens of KiB for the texts of an application.
	rewriteSlots   = 256
	rewriteMaxText = 2 << 10
)

// rewriteMemo keeps what [parser.StripLiterals] made of the texts that an engine is given again
// and again, so that a statement that is repeated as it is does not pay for the scan, the new text
// and the map of its values each time (rmp #4248). The rewrite is a function of the text alone, so
// nothing ever invalidates it; the plan is still looked up, under the new text, in the [planCache].
//
// A text has one slot, by its hash. It takes the slot when it comes twice with no other text of that
// slot in between: statements that differ in a literal pass by and leave a hash, not a copy.
//
// It is safe for concurrent use and takes no lock. A text that it holds costs two reads.
type rewriteMemo struct {
	seed  maphash.Seed
	slots [rewriteSlots]rewriteSlot
}

type rewriteSlot struct {
	seen atomic.Uint64 // hash of the last text that was not kept here
	kept atomic.Pointer[rewrite]
}

// rewrite is one result of [parser.StripLiterals]. It is immutable.
type rewrite struct {
	query, stripped string
	lits            hoistedLiterals
	ok              bool
}

func newRewriteMemo() *rewriteMemo { return &rewriteMemo{seed: maphash.MakeSeed()} }

// strip is [parser.StripLiterals].
func (m *rewriteMemo) strip(query string) (stripped string, lits hoistedLiterals, ok bool) {
	if len(query) > rewriteMaxText {
		stripped, lits.params, ok = parser.StripLiterals(query)
		return stripped, lits, ok
	}
	h := maphash.String(m.seed, query)
	s := &m.slots[h%rewriteSlots]
	if r := s.kept.Load(); r != nil && r.query == query {
		return r.stripped, r.lits, r.ok
	}
	stripped, lits.params, ok = parser.StripLiterals(query)
	if s.seen.Swap(h) == h {
		lits.values = lits.bind(nil)
		s.kept.Store(&rewrite{query: query, stripped: stripped, lits: lits, ok: ok})
	}
	return stripped, lits, ok
}

// hoistedLiterals are the literals that [parser.StripLiterals] took out of a text, none in the
// zero value. It is immutable.
type hoistedLiterals struct {
	params []parser.AutoParam
	values map[string]expr.Value // of params, by name; nil when nobody has made it
}

// bind returns a new map of params and the literals, or nil when there is neither.
func (l hoistedLiterals) bind(params map[string]expr.Value) map[string]expr.Value {
	if len(params)+len(l.params) == 0 {
		return nil
	}
	out := make(map[string]expr.Value, len(params)+len(l.params))
	for k, v := range params {
		out[k] = v
	}
	if l.values != nil {
		for k, v := range l.values {
			out[k] = v
		}
		return out
	}
	for i := range l.params {
		switch a := &l.params[i]; a.Kind {
		case parser.AutoInteger:
			out[a.Name] = expr.IntegerValue(a.Int)
		case parser.AutoFloat:
			out[a.Name] = expr.FloatValue(a.Float)
		default:
			out[a.Name] = expr.StringValue(a.Str)
		}
	}
	return out
}

// mergeAutoParams returns params extended with the auto-parameters
// [parser.StripLiterals] hoisted out of the query text, each bound to the value
// of the literal it replaced: an [expr.StringValue], an [expr.IntegerValue] or an
// [expr.FloatValue].
//
// The caller's map is never mutated: it belongs to the caller, may be reused
// across executions, and may be read concurrently. The same holds of the map returned:
// when there is nothing to merge it is the caller's, and when the caller gave no
// parameter it can be that of the [rewriteMemo], which every execution of the text
// shares. So no execution writes to its parameters.
//
// Auto-parameter names carry a reserved prefix and are backtick-quoted in the
// rewritten text, and StripLiterals refuses a query that already contains the
// prefix, so they cannot collide with a user parameter.
func mergeAutoParams(params map[string]expr.Value, auto hoistedLiterals) map[string]expr.Value {
	switch {
	case len(auto.params) == 0:
		return params
	case len(params) == 0 && auto.values != nil:
		return auto.values
	}
	return auto.bind(params)
}

// planBuild is one in-flight compilation of a single cache key. done is
// closed exactly once, by the goroutine that performed the build; entry and
// err are written before the close and read only after it, so the close is the
// happens-before edge that publishes them.
type planBuild struct {
	done  chan struct{}
	entry *planCacheEntry
	err   error
	gen   uint64 // plan-cache generation the leader started under
}

// planBuildGroup collapses the concurrent compilations of one cache key into a
// single compilation whose result every caller shares.
//
// # Why it exists
//
// The plan cache absorbs a repeated query completely — but only from the
// SECOND execution onwards, and only after the first has published its entry.
// Until then every concurrent caller misses, and every one of them compiles.
// Measured on bench/contention at rmp #2740, the miss count was exactly the
// concurrency level at every rung of the ladder (8, 64, 128, 192, 256, 384,
// 512, 1024): each goroutine misses once, on its first call, and hits forever
// after. So N goroutines released together perform N redundant compilations of
// the same text.
//
// That is expensive twice over. The obvious cost is N-1 wasted parses. The
// large one is that they are not independent: the ANTLR parser and lexer share
// ONE ATN per grammar for the whole process (gen.CypherParserParserStaticData
// and gen.CypherLexerLexerStaticData are package-level), and the ATN's
// stateMu, edgeMu and mu are taken — the first two in WRITE mode — while the
// DFA for a not-yet-seen token path is filled in. N concurrent first parses
// therefore serialise on a process-global mutex. On cypher-read-scan-large at
// level 1024, over five interleaved replicas of bench/contention, the median
// was 762.68 s of mutex delay inside parser.ParseStatement out of 762.90 s in
// the whole process. Publishing the entry before the same workload ran — the
// single-variable control — took the parse-path figure to exactly zero.
//
// # Prior art
//
// Neo4j reaches the same conclusion for the same topology — one shared plan
// cache behind many concurrent clients. Its query and execution-plan caches go
// through LFUCache.computeIfAbsent (neo4j/neo4j, branch dev,
// community/cypher/cypher-cache/src/main/scala/org/neo4j/cypher/internal/cache/LFUCache.scala),
// which is a single call to Caffeine's Cache.get(key, mappingFunction) rather
// than a get / compute / put sequence. That method's contract (ben-manes/caffeine,
// tag v3.1.8, caffeine/src/main/java/com/github/benmanes/caffeine/cache/Cache.java)
// is "The entire method invocation is performed atomically, so the function is
// applied at most once per key", with other callers blocked while it runs.
//
// PostgreSQL takes the other route and is worth recording because it does NOT
// transfer: its plan cache is per-backend — "the backend's list of 'saved'
// CachedPlanSources" (postgres/postgres, REL_16_STABLE,
// src/backend/utils/cache/plancache.c) — so a process-wide stampede cannot
// arise in the first place. GoGraph is embedded and shares one Engine across
// every goroutine, which is Neo4j's shape, not PostgreSQL's.
//
// # What it does and does not change
//
// It changes WHO compiles, never WHAT is compiled. The build is a pure
// function of the query text and the index schema, and the entry it produces
// is immutable once published, which is already why the LRU may hand the same
// pointer to every later caller. Sharing it with the callers that raced the
// first one is the same sharing, one execution earlier. No openCypher-visible
// behaviour depends on which goroutine ran the parser.
//
// The group is NOT a cache: an entry lives in the map only while its build is
// running, and is removed as soon as it finishes, whether it succeeded or
// failed. Failures are therefore not cached, exactly as before. The map's size
// is bounded by the number of DISTINCT query texts being compiled at one
// instant, which is bounded in turn by the number of goroutines executing a
// query — the same bound the caller already imposes, and far smaller than the
// N simultaneous parse trees the unshared path allocated.
//
// planBuildGroup is safe for concurrent use by any number of goroutines.
type planBuildGroup struct {
	inflight map[string]*planBuild
	mu       sync.Mutex
}

// newPlanBuildGroup constructs an empty group.
func newPlanBuildGroup() *planBuildGroup {
	return &planBuildGroup{inflight: make(map[string]*planBuild)}
}

// do returns the result of build(key), performing at most one build per key
// per instant: the first caller runs build while every caller that arrives
// before it finishes waits and receives that same result.
//
// g.mu guards only the in-flight map and is never held across build, so a
// compilation of one query never delays a lookup — or a build — of another.
//
// gen is the plan-cache generation the caller read before calling. A caller
// joins an in-flight build only when that build's leader started under the
// same generation: a leader that started before a [planCache.clear] may have
// read the pre-change catalog, and a caller that arrived after the clear must
// not receive its result (rmp #2854). Such a caller builds for itself, without
// replacing the in-flight record.
//
// If build panics, the deferred close still releases the waiters, which then
// see the zero (nil, nil) result and build for themselves rather than
// deadlocking. build never returns (nil, nil) on any non-panicking path, so
// that pair is unambiguous as a signal. The panic itself is not recovered:
// panics indicate programmer error and must surface.
func (g *planBuildGroup) do(key string, gen uint64, build func(string) (*planCacheEntry, error)) (*planCacheEntry, error) {
	return g.doContext(context.Background(), key, gen, build)
}

// doContext is [planBuildGroup.do] whose wait for the build of another caller ends with
// ctx: that build can itself wait for memory (parse_memory.go).
func (g *planBuildGroup) doContext(ctx context.Context, key string, gen uint64, build func(string) (*planCacheEntry, error)) (*planCacheEntry, error) {
	g.mu.Lock()
	if b, ok := g.inflight[key]; ok {
		g.mu.Unlock()
		if b.gen != gen {
			return build(key)
		}
		select {
		case <-b.done:
		case <-ctx.Done():
			return nil, fmt.Errorf("cypher: parse: %w", ctx.Err())
		}
		if b.entry == nil && b.err == nil {
			return build(key) // leader panicked; do not inherit its silence
		}
		if errors.Is(b.err, context.Canceled) || errors.Is(b.err, context.DeadlineExceeded) {
			// The leader's statement was cancelled; that says nothing about this
			// one, so it compiles under its own context (rmp #3205).
			return build(key)
		}
		return b.entry, b.err
	}
	b := &planBuild{done: make(chan struct{}), gen: gen}
	g.inflight[key] = b
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(g.inflight, key)
		g.mu.Unlock()
		close(b.done)
	}()

	b.entry, b.err = build(key)
	return b.entry, b.err
}
