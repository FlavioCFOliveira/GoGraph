package cypher

import (
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// csr_pair_cache.go — cross-query reuse of the forward/reverse CSR pair
// (rmp #2143).
//
// [csrPairFromGraph] builds a forward CSR and its reverse transpose, an O(V+E)
// pass, and its doc used to note that this "happens at most once per query" — that
// is, once per query, EVERY query. On a read-mostly workload repeating a query
// against an unchanged graph that rebuild is pure waste, and it is measurable: on
// the 960k-edge cypher_scale fixture the pair build is roughly a third of a warm,
// highly selective one-hop query's wall time.
//
// It became worth fixing rather than tolerating when #2141 made the build order
// each source's neighbour run. Ordering costs about 4.2 ms on that fixture, which
// a forward-only one-hop query pays and uses none of — it needs no O(log d) probe
// at all. Caching removes the whole per-query build for every query shape rather
// than special-casing which ones benefit from the ordering.
//
// # Why TopoGeneration is the right key, and what had to change for it to be
//
// A CSR is a pure function of the graph's LIVE edge topology, so any change to
// that topology must invalidate the entry, and nothing else needs to.
// [lpg.Graph.TopoGeneration] is documented as exactly that epoch — the counter
// "any CSR-position-keyed cache" must watch — and the write path already bumps it
// on every edge add and remove.
//
// It was NOT sufficient on its own: [lpg.Graph.RemoveNode] tombstoned a node
// without bumping it, and csrPairFromGraph builds LIVE-FILTERED (it omits arcs
// incident to a tombstoned node, #1790). A tombstone between two queries would
// therefore have left a cached pair describing arcs that are no longer live —
// ghost edges, the precise defect the live filter exists to prevent. RemoveNode
// and revive now both bump the generation, which also makes the key sound against
// an ABA hazard the tombstone COUNT would have had: removing one node and
// reviving another leaves the count unchanged while the live set differs.
//
// Node properties and labels do not affect topology and correctly do not
// invalidate.
//
// # A cached pair can be NARROWER than the live node space
//
// Interning a fresh node does not change edge topology, so a bare `CREATE (z:Z)`
// correctly does not invalidate. The consequence is new and load-bearing: a cache
// HIT can therefore return a pair whose `vertices` array is shorter than the
// current node space — measured, 600 node-only creates left a cached pair with 257
// offsets against a live space of 1793. Before this cache existed the pair was
// always rebuilt, so it could not lag.
//
// This is SAFE only because every consumer bounds-checks the vertex index before
// indexing the offsets array — Expand's probes and range load, ShortestPath and its
// bidirectional variant, buildRevToFwd, buildEdgeTypeFilter (which additionally
// bounds its loop on fwdCSR.MaxNodeID()), and ExpandIntersect via its own
// outRange/inRange guards. A node with no edges has no arcs to traverse, so
// treating it as absent from the pair is the correct answer, not an
// approximation. Any NEW consumer that indexes `vertices` unguarded would be a
// latent out-of-range panic; TestCSRPairCache_NodeOnlyCreateStaysSafe pins it.
//
// Keep this list current when a consumer is added — ExpandIntersect was missing
// from it for a whole sprint (rmp #2261). It guards correctly, so nothing was
// broken, but the list is what the next reader will trust when deciding whether a
// new consumer needs a guard.
//
// # Memory
//
// The cache holds at most ONE pair per Engine — replaced wholesale when the epoch
// advances, so the previous pair becomes garbage immediately. The bound is fixed,
// but be precise about what it costs, because two easy claims are both wrong:
//
//   - it is a steady-state FLOOR, not a transient. An uncached build's snapshots
//     became garbage when the query ended; a cached pair stays reachable for the
//     Engine's lifetime. Measured at 20k edges, a warm Engine retains about
//     2.4 MB more than a cold one (~121 B/edge, including the pre-existing filter
//     cache);
//   - the PEAK is higher than uncached, not equal: on an alternating write/read
//     workload the retained pair is still reachable while the next pair is being
//     built, so four snapshots can be live at once against an uncached two.
//
// Roughly (V+1)·8 + E·24 bytes per direction. No EngineOptions result-memory
// ceiling covers it (those bound result and aggregation memory), so
// [EngineOptions.DisableCSRPairCache] exists for an Engine that is long-lived over
// a large graph and would rather pay the rebuild than the retention.
//
// csrPairKey identifies the graph state a cached pair describes.
//
// # Why the epoch alone is not a key under MVCC
//
// It was one before MVCC, when the pair was a pure function of the live
// adjacency and the epoch moved on every change to it. It stopped being one when
// the pair became a function of the reader's INSTANT as well (rmp #2293): two
// readers holding different snapshots need different pairs, and an epoch-only
// key hands each of them the other's — which made a committed edge invisible to
// a reader whose snapshot postdated the commit, and let an older reader traverse
// an arc to a node that did not exist at its instant.
//
// Adding the epoch to startTS would not be enough on its own either, and adding
// startTS to the epoch is what actually closes it. Writes apply EAGERLY and
// publish their commit timestamp afterwards, so the epoch can move before the
// commit is visible: a reader that starts in that window builds a pair without
// the arc and files it under the already-moved epoch, and the next reader — for
// whom the commit has since published — is served it. Two reads with the same
// startTS, in contrast, see the same set of published commits by construction,
// because startTS is drawn from the published instant and only moves when a
// commit publishes.
//
// # Both components, and what each one is for
//
//   - startTS answers WHICH COMMITS the pair includes. It is the load-bearing
//     component for a snapshot reader.
//   - epoch answers which topology the PRESENT-reading build saw, and is the
//     only component a nil-snapshot reader has. It is also kept for snapshot
//     readers, where it is redundant but free, so that a pair can never outlive
//     a topology change that startTS somehow failed to distinguish.
//
// versioned keeps a present read from ever colliding with a snapshot read that
// happens to carry startTS 0 — a legitimate value for a reader that started
// before any commit.
//
// # Reuse across instants (rmp #3167)
//
// An exact key match is not the only hit. Two snapshot readers at different
// instants S1 and S2 need the same pair exactly when no topology-changing
// commit lies in (min(S1,S2), max(S1,S2)], and [lpg.Graph.TopoCommitTS] — the
// largest such commit's timestamp, recorded BEFORE that commit can become
// visible — bounds that set. See [csrPairKey.servesAcross] for the rule and its
// proof. Before this, every commit — including the label- and property-only
// commits that are most of a mixed workload — moved startTS and forced an
// O(V+E) rebuild on the next read.
type csrPairKey struct {
	epoch     uint64
	startTS   uint64
	versioned bool
}

// csrPairCache is safe for concurrent use by any number of goroutines.
type csrPairCache struct {
	mu  sync.Mutex
	fwd *csr.CSR[float64]
	rev *csr.CSR[float64]
	// col is the slot-aligned relationship-type column for THIS pair (rmp #2251),
	// filled lazily on the first typed query against the pair and dropped with it.
	//
	// It lives here, beside the pair, rather than in a cache of its own because it
	// is a function of exactly the same state: the arc positions it indexes are the
	// pair's, so the pair's key is its key and the pair's invalidation is its
	// invalidation. The per-type-set LRU it replaced had to carry the pair key as a
	// second component to say the same thing (rmp #2293), and had to be consulted
	// through a second mutex on every outer row. Both are gone.
	col   *exec.RelTypeColumn
	key   csrPairKey
	valid bool
	// beforeLookup, when non-nil, runs at the start of every lookup, after the
	// caller drew its key and before the mutex is taken. It is set only by
	// tests, before the cache is shared, to hold a reader inside that window
	// deterministically (TestCSRPairCache_StaleTopoBoundRefused); production
	// leaves it nil and pays one predictable branch.
	beforeLookup func()
}

// topoCommitSource is what a lookup reads its topology bound from:
// [lpg.ReadView.TopoCommitTS]. It is an interface only so that the bound is
// read INSIDE the lookup, under the cache mutex ([csrPairKey.servesAcross]),
// rather than by the caller beforehand.
type topoCommitSource interface {
	TopoCommitTS() uint64
}

// newCSRPairCache returns an empty cache.
func newCSRPairCache() *csrPairCache { return &csrPairCache{} }

// get returns the cached pair when it describes the state key names — exactly,
// or across instants ([csrPairKey.servesAcross]) — with the key it is filed
// under, or ok false when the caller must build one.
func (c *csrPairCache) get(key csrPairKey, topo topoCommitSource) (fwd, rev *csr.CSR[float64], at csrPairKey, ok bool) {
	f, r, _, at, ok := c.getWithColumn(key, topo)
	return f, r, at, ok
}

// getWithColumn is [csrPairCache.get] also returning the pair's relationship-type
// column, which may be nil because no typed query has needed one yet. Fetching
// both in ONE lookup is the point of storing them together: a typed expand asks
// for its adjacency and its type information in a single mutex acquisition, where
// the retired per-type-set LRU cost it a second one on every outer row.
//
// topo supplies [lpg.Graph.TopoCommitTS], which is read HERE, under the mutex,
// after the entry is observed and only when an exact match fails; see
// [csrPairKey.servesAcross] for why reading it any earlier is unsound. at is the
// key the served entry was FILED under, which differs from key on a hit across
// instants and is the one a pair-derived structure must be filed against
// ([csrPairCache.putColumn]).
func (c *csrPairCache) getWithColumn(
	key csrPairKey, topo topoCommitSource,
) (fwd, rev *csr.CSR[float64], col *exec.RelTypeColumn, at csrPairKey, ok bool) {
	if c == nil {
		return nil, nil, nil, csrPairKey{}, false
	}
	if c.beforeLookup != nil {
		c.beforeLookup()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || (c.key != key && !c.servesAcrossLocked(key, topo)) {
		metrics.IncCounter("cypher.csr_pair_cache.misses", 1)
		return nil, nil, nil, csrPairKey{}, false
	}
	metrics.IncCounter("cypher.csr_pair_cache.hits", 1)
	return c.fwd, c.rev, c.col, c.key, true
}

// servesAcrossLocked reports whether the valid entry also serves key, reading
// the topology bound only when the cheap structural conditions already hold.
// The caller holds c.mu and has observed the entry, which is the ordering
// [csrPairKey.servesAcross] requires of the bound.
func (c *csrPairCache) servesAcrossLocked(key csrPairKey, topo topoCommitSource) bool {
	if !c.key.versioned || !key.versioned || c.key.epoch != key.epoch {
		return false
	}
	return c.key.servesAcross(key, topo.TopoCommitTS())
}

// servesAcross reports whether a pair built for the snapshot state k describes
// the snapshot state other as well, although their start instants differ.
//
// # The rule
//
// Both must be snapshot reads (versioned), at the same eager epoch, and topoTS
// must be at most min(k.startTS, other.startTS), where topoTS is
// [lpg.Graph.TopoCommitTS] read UNDER THE CACHE MUTEX, AFTER the entry filed
// under k was observed ([csrPairCache.servesAcrossLocked]).
//
// # Why it is sound
//
// An as-of build at instant S contains exactly the arcs whose versions are
// visible at S between nodes live at S. Its output at S1 and at S2 can differ
// only through a commit with a timestamp in (min, max] that changed topology —
// an edge added or removed, a node tombstoned or revived, an edge label set or
// cleared — or through a change no commit timestamp orders.
//
//   - Commits. Let T change topology with min < T.ts <= max. The instant equal
//     to max was drawn from the published frontier, so T was published before
//     that draw, and T's committer recorded T.ts before T could become visible
//     (graph/mvcc/topo_commit.go). Both draws happen before topoTS is read:
//     the looking reader drew other.startTS before it called the lookup, and
//     the building reader drew k.startTS before its [csrPairCache.put], which
//     released the mutex this lookup has since acquired and under which it
//     observed the entry. So topoTS >= T.ts > min, and the rule refuses. An
//     untransacted write is its own commit and records itself the same way.
//   - Everything else is what the epoch component has always covered, and it
//     still must match: any change that bumps the epoch after k's build sampled
//     it makes the epochs differ.
//
// # Why topoTS may not be read before the mutex (rmp #3167 audit)
//
// The ordering above needs BOTH draws before the read. A bound read by the
// looking reader before it reaches the mutex precedes the BUILDER's draw
// whenever the entry was filed in between, and then it proves nothing about
// (min, max]:
//
//	reader A  draws S2, reads topoTS = M0 <= S2       (T applied, not published)
//	writer T  records T.ts, publishes                  (S2 < T.ts)
//	reader B  draws S1 >= T.ts, builds a pair with T's arc, files it at (E, S1)
//	reader A  looks up (E, S2): M0 <= min(S1, S2)      -> served T's arc
//
// Reading the bound under the mutex after the entry is observed places it
// after B's put, so A reads M >= T.ts > S2 and builds its own pair. The
// alternative — filing the builder's own bound with the entry and requiring
// max(entry bound, lookup bound) <= min — is equally sound but stores a word
// per entry and reads the bound on every exact hit too; this costs one atomic
// load, under a mutex the lookup already holds, on cross-instant candidates
// only. Pinned by TestCSRPairCache_StaleTopoBoundRefused.
//
// A reader can therefore never be served a pair that omits an arc committed at
// or before its instant, nor one that includes an arc committed after it.
// Neither direction depends on which reader built the entry first: the rule is
// symmetric in the two instants.
func (k csrPairKey) servesAcross(other csrPairKey, topoTS uint64) bool {
	return k.versioned && other.versioned &&
		k.epoch == other.epoch &&
		topoTS <= min(k.startTS, other.startTS)
}

// putColumn records col as the relationship-type column of the pair currently
// cached under key, and is a no-op when the entry has since been replaced by a
// different state. Dropping the column in that case is correct and not merely
// convenient: it indexes the arc positions of the pair it was built from, so
// filing it against another pair would mistype relationships rather than merely
// miss them (the rmp #2293 failure mode).
func (c *csrPairCache) putColumn(key csrPairKey, col *exec.RelTypeColumn) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || c.key != key {
		return
	}
	c.col = col
}

// put records a pair describing the state key names.
//
// A concurrent builder may have already stored a pair at a LATER instant, in
// which case this call is dropped rather than regressing the entry — both pairs
// are individually valid, so keeping the one more readers will ask for is always
// at least as useful. "Later" compares startTS first and the epoch second,
// because startTS is what a snapshot reader's key turns on; a present read
// (versioned false) carries startTS 0 and so is ordered by its epoch alone,
// which is the only thing that distinguishes two of them.
func (c *csrPairCache) put(key csrPairKey, fwd, rev *csr.CSR[float64]) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.valid && c.key.newerThan(key) {
		metrics.IncCounter("cypher.csr_pair_cache.stale_puts_dropped", 1)
		return
	}
	// Utilisation (rmp #2201). The cache holds at most ONE pair, so its
	// occupancy is 0 or 1 and its real cost is the pair's footprint: the resident
	// bytes of both CSRs' vertex, edge and weight arrays. Published only when a
	// pair is installed, which is the only moment either can change; process-wide,
	// so several engines in one process show the most recent install.
	metrics.SetGauge("cypher.csr_pair_cache.entries", 1)
	metrics.SetGauge("cypher.csr_pair_cache.capacity", 1)
	metrics.SetGauge("cypher.csr_pair_cache.bytes", float64(csrPairBytes(fwd)+csrPairBytes(rev)))
	if c.valid {
		// Replacing an entry at a superseded state: the equivalent of an eviction,
		// and the signal that tells an operator the graph is being written often
		// enough that the cache is not paying for itself.
		metrics.IncCounter("cypher.csr_pair_cache.replacements", 1)
	}
	// The column describes the OUTGOING pair's arc positions, so it must not
	// survive the pair it was built for.
	c.fwd, c.rev, c.col, c.key, c.valid = fwd, rev, nil, key, true
}

// csrPairBytes is the resident size of one CSR's arrays: 8 bytes per vertex
// offset, per edge target and per float64 weight. A nil CSR counts zero.
func csrPairBytes(c *csr.CSR[float64]) uint64 {
	if c == nil {
		return 0
	}
	return 8 * uint64(len(c.VerticesSlice())+len(c.EdgesSlice())+len(c.WeightsSlice()))
}

// newerThan reports whether k describes a strictly later state than other.
func (k csrPairKey) newerThan(other csrPairKey) bool {
	if k.startTS != other.startTS {
		return k.startTS > other.startTS
	}
	return k.epoch > other.epoch
}

// csrPairCached returns the forward/reverse CSR pair for g, reusing the cached
// pair when the graph's topology has not changed since it was built.
//
// cache may be nil (the public BuildPlanWithMutator path has no Engine behind the
// build), in which case it falls back to an uncached [csrPairFromGraph] — correct,
// just unamortised, exactly as [edgeTypeFilterFor] does.
//
// The key the entry is filed under comes BACK from the build, sampled with it,
// rather than being read here beforehand: a topology change racing the build
// would otherwise have the pair recorded under a state it does not describe.
func csrPairCached(cache *csrPairCache, g *lpg.ReadView[string, float64]) (fwd, rev *csr.CSR[float64]) {
	f, r, _ := csrPairCachedAt(cache, g)
	return f, r
}

// csrPairCachedAt is [csrPairCached] also returning the key the pair it hands
// back describes, for a caller that derives a second structure from the pair and
// must file it under the same state — see [edgeTypeFilterFor].
func csrPairCachedAt(
	cache *csrPairCache, g *lpg.ReadView[string, float64],
) (fwd, rev *csr.CSR[float64], at csrPairKey) {
	if cache == nil || g == nil || viewCarriesOwnWrites(g) {
		countCSRPairBypass(cache, g)
		if cache == nil {
			csrPairAbsentCacheBuildCount.Add(1)
		}
		f, r, built := csrPairFromGraphAt(g)
		return f, r, built
	}
	if f, r, at, ok := cache.get(csrPairKeyFor(g), g); ok {
		return f, r, at
	}
	f, r, built := csrPairFromGraphAt(g)
	cache.put(built, f, r)
	return f, r, built
}

// countCSRPairBypass records ONE consultation of the engine-scoped pair cache
// that never reached it, and says WHY.
//
// # What it completes, and why the hit rate was unmeasurable without it
//
// [csrPairCache.getWithColumn] already emits `cypher.csr_pair_cache.hits` and
// `…misses` for every consultation that reaches the map. It emits nothing for a
// consultation that is turned away BEFORE the lookup — no cache, no view, or the
// rmp #2446 own-writes exclusion — so the two existing counters partition only the
// consultations that could hit. A hit rate computed from them alone therefore
// silently omits its own denominator's third arm, and reads 100% for a workload
// in which every single consultation was bypassed.
//
// With this counter the partition is exact:
//
//	hits + misses + bypasses_{no_cache,own_writes} = every consultation
//
// # Why it is non-vacuous
//
// It observes the NON-matching event — a consultation that did not reach the
// cache — so an over-counting bug reads differently from a correct one rather than
// inflating a rate in the same direction as a hit. And it is cross-checkable
// against a counter maintained independently of it: every bypass and every miss
// builds a pair through [csrPairFromGraphAt], so
//
//	misses + bypasses == Δ csrPairUncachedBuildCount
//
// must hold over any drive, and production reaches no other route into a build
// ([csrPairFromGraph] is called from tests only). TestCSRPairCache_ConsultationsPartitionExactly
// pins both identities.
//
// # Cost
//
// One [metrics.IncCounter] on a path that already carries two of them, taken only
// on the branch that is about to do an O(V+E) build. Against the no-op backend
// that is an atomic pointer load and an inlined empty call, which is why it is
// ungated where the per-ROW counters in rel_stored_dir.go are not.
//
// # Why the guard's three conditions become two buckets
//
// The guard is `cache == nil || g == nil || viewCarriesOwnWrites(g)`, but only two
// of those reasons can be OBSERVED. A nil view falls through to
// [csrPairFromGraphAt], which dereferences it (`g.AdjList()`), so a consultation
// bypassed for that reason panics before any reader could see its bucket —
// measured, not reasoned: the third bucket this function first carried could not
// be made to increment in a surviving process. A bucket nothing can move is
// exactly the vacuous counter this file's gate exists to refuse, so it is not
// emitted. The nil-view arm of the guard protects nothing and is recorded as a
// finding rather than changed here (rmp #2866 is a SPIKE).
func countCSRPairBypass(cache *csrPairCache, _ *lpg.ReadView[string, float64]) {
	if cache == nil {
		metrics.IncCounter("cypher.csr_pair_cache.bypasses_no_cache", 1)
		return
	}
	metrics.IncCounter("cypher.csr_pair_cache.bypasses_own_writes", 1)
}

// viewCarriesOwnWrites reports whether g resolves through a WRITE
// transaction's view — one whose snapshot carries the transaction's own id and
// therefore sees its own uncommitted writes ([mvcc.Visible]'s own-id rule).
//
// Such a view must NEITHER be served from NOR stored into any cache shared
// across transactions (rmp #2446, found by the DST multi-session mode): the
// pair it builds embeds its own pending arcs, and a pure reader at the same
// (epoch, startTS) served that pair sees uncommitted topology — CSR positions
// shift and the position-keyed edge-type filter mislands, so committed edges
// lose their types. The converse serve hides the writer's own writes from
// itself. Pure readers carry TxID zero ([lpg.Graph.BeginRead]) and identical
// visibility at identical (epoch, startTS), so their sharing stays sound.
func viewCarriesOwnWrites(g *lpg.ReadView[string, float64]) bool {
	snap := g.Snapshot()
	return snap != nil && snap.TxID() != 0
}

// csrPairKeyFor is the key a lookup for g asks about. It must name exactly what
// [csrPairFromGraphAt] stamps a pair with, so the two are kept adjacent.
//
// It deliberately does NOT read [lpg.Graph.TopoCommitTS]: the lookup reads that
// bound itself, under the cache mutex ([csrPairKey.servesAcross]).
func csrPairKeyFor(g *lpg.ReadView[string, float64]) csrPairKey {
	key := csrPairKey{epoch: g.TopoGeneration()}
	if snap := g.Snapshot(); snap != nil {
		key.startTS, key.versioned = snap.StartTS(), true
	}
	return key
}

// csrPairCachedFor is [csrPairCached] taking the build options, so call sites need
// no nil dance of their own. A nil bopts (or a bopts with no Engine behind it)
// builds uncached.
func csrPairCachedFor(bopts *buildOpts, g *lpg.ReadView[string, float64]) (fwd, rev *csr.CSR[float64]) {
	f, r, _ := csrPairCachedForAt(bopts, g)
	return f, r
}

// csrPairCachedForAt is [csrPairCachedFor] also returning the key the pair
// describes, for a caller that must file a pair-derived structure under the same
// state.
func csrPairCachedForAt(
	bopts *buildOpts, g *lpg.ReadView[string, float64],
) (fwd, rev *csr.CSR[float64], at csrPairKey) {
	if bopts == nil {
		countCSRPairBypass(nil, g)
		csrPairAbsentCacheBuildCount.Add(1)
		return csrPairFromGraphAt(g)
	}
	return csrPairCachedAt(bopts.csrPairCache, g)
}

// csrPairAbsentCacheBuildCount counts the subset of [csrPairUncachedBuildCount]
// whose cause is that THERE WAS NO CACHE TO CONSULT — a nil bopts, or a bopts
// whose csrPairCache field was never threaded — as distinct from a cache that was
// consulted and missed, or from the deliberate [viewCarriesOwnWrites] bypass.
//
// The distinction is the whole of the root cause when a rebuild turns out to be
// unamortised, and no timing and no profile can supply it: a per-row rebuild
// caused by an absent cache is a WIRING defect, one caused by misses is an
// INVALIDATION defect, and the two have nothing in common but their symptom.
// Process-global and monotonic, like [csrPairUncachedBuildCount]; bracket a drive
// to read a delta.
var csrPairAbsentCacheBuildCount atomic.Uint64

// csrPairAndColumnCachedFor returns the CSR pair AND the slot-aligned
// relationship-type column describing it, in ONE cache lookup (rmp #2251).
//
// # Why they are fetched together
//
// The column indexes the pair's ABSOLUTE ARC POSITIONS, so it is meaningful
// against that exact pair and no other. Fetching them separately is what made the
// retired per-type-set filter cache need the pair's key as a second key component
// (rmp #2293) and cost a second mutex acquisition on every outer row. Stored
// beside the pair, the column is invalidated by the pair's own replacement and
// costs nothing extra to reach.
//
// The column is built LAZILY: an untyped workload never pays for one. It is built
// OUTSIDE the cache mutex, deliberately — it is an O(V+E) sweep, and serialising
// concurrent queries behind it is exactly the hot-path contention this project's
// concurrency mandates forbid. Two racers may therefore both build one; both
// results are equally valid for the state they were built against, and whichever
// lands last is kept.
func csrPairAndColumnCachedFor(
	bopts *buildOpts, g *lpg.ReadView[string, float64],
) (fwd, rev *csr.CSR[float64], col *exec.RelTypeColumn) {
	var cache *csrPairCache
	if bopts != nil {
		cache = bopts.csrPairCache
	}
	// A write transaction's view sees its own uncommitted writes, so neither the
	// pair NOR the column it describes may be shared across transactions — the same
	// rmp #2446 rule the pair alone already obeyed, and for the same reason: the
	// column is position-keyed, so a reader served a private pair's column would
	// have committed edges mistyped rather than merely missing.
	if cache == nil || g == nil || viewCarriesOwnWrites(g) {
		countCSRPairBypass(cache, g)
		if cache == nil {
			csrPairAbsentCacheBuildCount.Add(1)
		}
		f, r, _ := csrPairFromGraphAt(g)
		return f, r, buildRelTypeColumn(g, f, r)
	}
	key := csrPairKeyFor(g)
	f, r, c, at, ok := cache.getWithColumn(key, g)
	if ok {
		key = at
	} else {
		var built csrPairKey
		f, r, built = csrPairFromGraphAt(g)
		cache.put(built, f, r)
		key, c = built, nil
	}
	if c == nil {
		c = buildRelTypeColumn(g, f, r)
		cache.putColumn(key, c)
	} else {
		metrics.IncCounter("cypher.reltype_column.reuses", 1)
	}
	return f, r, c
}

// expandAdjacencySource returns an [exec.AdjacencySource] that resolves the CSR
// pair AND the relationship-type admission view keyed to it at EXECUTION time
// rather than when the plan is built (rmp #2317).
//
// # Why the type information travels with the pair
//
// The type column is indexed by ABSOLUTE ARC POSITION in the pair it was built
// from. A column built against one CSR is meaningless against another: the
// positions name different edges. Resolving the two separately — the pair at
// execution time and the types at plan-build time — would apply type information
// built for the pre-write topology to the post-write one, which silently MISTYPES
// relationships rather than merely missing them.
//
// # Why the accepted-type set is resolved per Init, not once
//
// The column says what each arc IS; the MASK says what this pattern accepts, and
// it is derived from the graph's label registry, which a preceding clause of the
// same statement may have extended. Resolving it here, beside the adjacency,
// keeps the two describing the same instant. It costs one registry lookup per
// named type and — because [exec.RelTypeAdmit] is a value — no allocation at all
// for any schema whose LabelIDs stay below 64.
func expandAdjacencySource(
	bopts *buildOpts, g *lpg.ReadView[string, float64], relTypes []string,
) exec.AdjacencySource {
	if len(relTypes) == 0 {
		return func() (exec.CSRAdjacency, exec.CSRAdjacency, exec.RelTypeAdmit) {
			fwd, rev := csrPairCachedFor(bopts, g)
			return fwd, rev, exec.RelTypeAdmit{}
		}
	}
	return func() (exec.CSRAdjacency, exec.CSRAdjacency, exec.RelTypeAdmit) {
		fwd, rev, col := csrPairAndColumnCachedFor(bopts, g)
		return fwd, rev, col.Admit(relTypeCodesFor(g, relTypes))
	}
}

// intersectAdjacencySource is [expandAdjacencySource] for the fused cyclic expand,
// which filters two legs and so needs both admission views keyed to the one
// adjacency. Both legs share ONE column — it is type-set independent — so the
// second leg costs only its own mask.
func intersectAdjacencySource(
	bopts *buildOpts, g *lpg.ReadView[string, float64], midRelTypes, endRelTypes []string,
) exec.IntersectAdjacencySource {
	if len(midRelTypes) == 0 && len(endRelTypes) == 0 {
		return func() (exec.CSRAdjacency, exec.CSRAdjacency, exec.RelTypeAdmit, exec.RelTypeAdmit) {
			fwd, rev := csrPairCachedFor(bopts, g)
			return fwd, rev, exec.RelTypeAdmit{}, exec.RelTypeAdmit{}
		}
	}
	return func() (exec.CSRAdjacency, exec.CSRAdjacency, exec.RelTypeAdmit, exec.RelTypeAdmit) {
		fwd, rev, col := csrPairAndColumnCachedFor(bopts, g)
		var mid, end exec.RelTypeAdmit
		if len(midRelTypes) > 0 {
			mid = col.Admit(relTypeCodesFor(g, midRelTypes))
		}
		if len(endRelTypes) > 0 {
			end = col.Admit(relTypeCodesFor(g, endRelTypes))
		}
		return fwd, rev, mid, end
	}
}

// newCSRPairCacheIfEnabled returns a cache unless the Engine opted out via
// [EngineOptions.DisableCSRPairCache], in which case it returns nil and every
// lookup falls through to an uncached build — the same behaviour the public
// BuildPlanWithMutator path already has.
func newCSRPairCacheIfEnabled(disabled bool) *csrPairCache {
	if disabled {
		return nil
	}
	return newCSRPairCache()
}
