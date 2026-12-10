package cypher

import (
	"context"
	"errors"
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
// Roughly (V+1)·8 + E·24 bytes per direction, plus E·8 bytes for the
// reverse→forward position table once a reverse-traversing search has asked for
// it (rmp #3328, [csrPairCache.revToFwdFor]), plus E·4 bytes per direction for
// the relationship-type index once a typed expand has asked for it (rmp #3332,
// [csrPairCache.relTypeIndexFor]). No EngineOptions result-memory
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

// csrPairCache is safe for concurrent use by any number of goroutines. Every
// method may be called concurrently with every other; the entry, the column
// and both in-flight build slots are guarded by mu, which is never held while
// a pair or a column is being built.
//
// # Concurrent misses build once (rmp #3287)
//
// Readers that miss at the same snapshot state wait for ONE build instead of
// each running their own O(V+E) pass: [csrPairCache.loadOrBuild] for the pair
// and [csrPairCache.columnFor] for its relationship-type column. The contract:
//
//   - one build per state: a miss that the in-flight build can serve
//     ([csrPairFlight.canServe]) waits for it rather than building;
//   - context-aware waiting: a waiter whose context ends returns ctx.Err()
//     at once, and the build continues for the leader and every other waiter;
//   - failures are not cached: a build that returns an error, panics or calls
//     runtime.Goexit files nothing, and every waiter returns an error
//     ([errCSRPairBuildAborted] for the last two) — none is left blocked;
//   - bounded: at most ONE pair build and ONE column build are shared at a
//     time, matching the single entry. A miss the in-flight build cannot serve
//     builds privately, exactly as every miss did before, and no goroutine is
//     ever spawned: the leader builds on its own goroutine;
//   - hits are unchanged: one mutex acquisition, no allocation.
//
// Only snapshot (versioned) states are shared. A present-reading build
// ([lpg.ReadView] with no snapshot) relies on its caller excluding writers
// ([csr.BuildFromAdjListLive]); making such a caller wait on another
// goroutine's build could wait on work that the caller's own exclusion blocks,
// so those misses keep building privately.
//
// The design takes golang.org/x/sync/singleflight (v0.24.0, singleflight.go)
// as prior art — a leader runs the work, duplicates wait and share its result,
// the slot is cleared when the leader returns — and departs from it where this
// project's rules require: completion is a closed channel rather than a
// sync.WaitGroup so that a waiter can select on its context, and a leader's
// panic is never recovered (the project forbids recover outside owned
// goroutines); a deferred flag records the abort and wakes the waiters while
// the panic keeps unwinding. No code is copied.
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
	col *exec.RelTypeColumn
	// rtf is the reverse→forward position table slot for THIS pair (rmp #3328),
	// created on the first reverse-traversing search against the pair and dropped
	// with it. It lives here for the reason col does: the table indexes the pair's
	// reverse positions, so the pair's replacement is its invalidation. See
	// [csrPairCache.revToFwdFor].
	rtf *revToFwdSlot
	// rti is the relationship-type index slot for THIS pair and its column
	// (rmp #3332), created on the first typed expand that asks for it and dropped
	// with the pair. See [csrPairCache.relTypeIndexFor].
	rti *relTypeIndexSlot
	// relTypeIndexBuilds counts the shared index builds, so a test can prove the
	// index is built once per pair and column rather than once per execution.
	relTypeIndexBuilds atomic.Uint64
	// revToFwdBuilds counts the shared table builds, so a test can prove the
	// table is built once per pair rather than once per execution.
	revToFwdBuilds atomic.Uint64
	key            csrPairKey
	valid          bool
	// flight is the pair build other missers may wait on, nil when none runs;
	// colFlight is the same for the column. See the type's doc for why there
	// is at most one of each.
	flight    *csrPairFlight
	colFlight *csrColumnFlight
	// onFlightJoin, when non-nil, runs after a miss has joined an in-flight
	// build and released the mutex, before it starts waiting. It is set only
	// by tests, before the cache is shared, to know deterministically that
	// every waiter has joined; production leaves it nil.
	onFlightJoin func()
	// beforeLookup, when non-nil, runs at the start of every lookup, after the
	// caller drew its key and before the mutex is taken. It is set only by
	// tests, before the cache is shared, to hold a reader inside that window
	// deterministically (TestCSRPairCache_StaleTopoBoundRefused); production
	// leaves it nil and pays one predictable branch.
	beforeLookup func()
	// relTypeIndexSrc and revToFwdSrc are the method values
	// [csrPairCache.relTypeIndexFor] and [csrPairCache.revToFwdFor], made once
	// by [newCSRPairCache] and never written again: every hop of every build hands
	// one to its operator, and making the method value there cost an allocation
	// per hop per execution (rmp #3338).
	relTypeIndexSrc exec.RelTypeIndexSource
	revToFwdSrc     exec.RevToFwdSource
}

// topoCommitSource is what a lookup reads its topology bound from:
// [lpg.ReadView.TopoCommitTS]. It is an interface only so that the bound is
// read INSIDE the lookup, under the cache mutex ([csrPairKey.servesAcross]),
// rather than by the caller beforehand.
type topoCommitSource interface {
	TopoCommitTS() uint64
}

// newCSRPairCache returns an empty cache.
func newCSRPairCache() *csrPairCache {
	c := &csrPairCache{}
	c.relTypeIndexSrc = c.relTypeIndexFor
	c.revToFwdSrc = c.revToFwdFor
	return c
}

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
	if !c.servesLocked(key, topo) {
		metrics.IncCounter("cypher.csr_pair_cache.misses", 1)
		return nil, nil, nil, csrPairKey{}, false
	}
	metrics.IncCounter("cypher.csr_pair_cache.hits", 1)
	return c.fwd, c.rev, c.col, c.key, true
}

// servesLocked reports whether the entry exists and serves key, exactly or
// across instants. The caller holds c.mu.
func (c *csrPairCache) servesLocked(key csrPairKey, topo topoCommitSource) bool {
	return c.valid && (c.key == key || c.servesAcrossLocked(key, topo))
}

// errCSRPairBuildAborted is what a waiter receives when the build it waited on
// ended without a result because its leader panicked or called
// runtime.Goexit. The waiter is woken rather than left blocked; the panic
// itself keeps unwinding on the leader's goroutine.
var errCSRPairBuildAborted = errors.New("cypher: shared CSR pair build aborted")

// csrPairFlight is one in-flight pair build that concurrent missers wait on.
// want is written once, before the flight is published under the cache mutex;
// fwd, rev, at and err are written by the leader before done is closed and
// only read after it, so the close orders them.
type csrPairFlight struct {
	done     chan struct{}
	want     csrPairKey
	fwd, rev *csr.CSR[float64]
	at       csrPairKey
	err      error
}

// canServe reports whether a miss for key should wait on this flight. It holds
// when the keys are equal snapshot states, or when the pair the flight builds
// may serve key across instants ([csrPairKey.servesAcross]) on the topology
// bound read NOW. That bound only grows, so a flight it refuses now would be
// refused after the build too; one it admits is re-checked under the mutex
// after the build ([csrPairCache.loadOrBuild]), so admission here is an
// optimisation and never the soundness argument.
func (f *csrPairFlight) canServe(key csrPairKey, topo topoCommitSource) bool {
	if !f.want.versioned || !key.versioned {
		return false
	}
	return f.want == key || f.want.servesAcross(key, topo.TopoCommitTS())
}

// csrPairBuild builds a pair and returns the key it was sampled at, as
// [csrPairFromGraphAt] does. It may fail; a failed build is never filed.
type csrPairBuild func() (fwd, rev *csr.CSR[float64], at csrPairKey, err error)

// loadOrBuild returns the pair for key: from the entry when it serves key,
// from the in-flight build when that build can serve key, and otherwise from
// build, which it runs on the calling goroutine and files with
// [csrPairCache.put]. col is the entry's column on a hit and nil otherwise;
// at is the key the returned pair is filed under. See [csrPairCache] for the
// concurrency contract.
//
// A key that is not a snapshot state never joins nor leads a shared build.
// err is non-nil only when build failed — directly for the caller that ran it,
// or as the shared failure for a waiter — or when ctx ended while waiting.
func (c *csrPairCache) loadOrBuild(
	ctx context.Context, key csrPairKey, topo topoCommitSource, build csrPairBuild,
) (fwd, rev *csr.CSR[float64], col *exec.RelTypeColumn, at csrPairKey, err error) {
	if c.beforeLookup != nil {
		c.beforeLookup()
	}
	c.mu.Lock()
	if c.servesLocked(key, topo) {
		fwd, rev, col, at = c.fwd, c.rev, c.col, c.key
		c.mu.Unlock()
		metrics.IncCounter("cypher.csr_pair_cache.hits", 1)
		return fwd, rev, col, at, nil
	}
	fl := c.flight
	switch {
	case fl != nil && fl.canServe(key, topo):
		hook := c.onFlightJoin
		c.mu.Unlock()
		if hook != nil {
			hook()
		}
		return c.awaitPair(ctx, fl, key, topo, build)
	case fl == nil && key.versioned:
		fl = &csrPairFlight{done: make(chan struct{}), want: key}
		c.flight = fl
		c.mu.Unlock()
		metrics.IncCounter("cypher.csr_pair_cache.misses", 1)
		return c.leadPair(fl, build)
	default:
		c.mu.Unlock()
		metrics.IncCounter("cypher.csr_pair_cache.misses", 1)
		return c.buildPrivately(build)
	}
}

// awaitPair waits for fl and returns what it built when that serves key. A
// pair filed under exactly key is served directly; any other is re-checked
// against the entry under the mutex, which is where [csrPairKey.servesAcross]
// requires the topology bound to be read. A refused waiter builds privately,
// so a reader is never handed a pair that does not describe its state.
func (c *csrPairCache) awaitPair(
	ctx context.Context, fl *csrPairFlight, key csrPairKey, topo topoCommitSource, build csrPairBuild,
) (fwd, rev *csr.CSR[float64], col *exec.RelTypeColumn, at csrPairKey, err error) {
	select {
	case <-fl.done:
	case <-ctx.Done():
		metrics.IncCounter("cypher.csr_pair_cache.flight_abandoned", 1)
		return nil, nil, nil, csrPairKey{}, ctx.Err()
	}
	if fl.err != nil {
		return nil, nil, nil, csrPairKey{}, fl.err
	}
	if fl.at == key {
		metrics.IncCounter("cypher.csr_pair_cache.flight_shared", 1)
		return fl.fwd, fl.rev, nil, fl.at, nil
	}
	c.mu.Lock()
	if c.servesLocked(key, topo) {
		fwd, rev, col, at = c.fwd, c.rev, c.col, c.key
		c.mu.Unlock()
		metrics.IncCounter("cypher.csr_pair_cache.hits", 1)
		return fwd, rev, col, at, nil
	}
	c.mu.Unlock()
	metrics.IncCounter("cypher.csr_pair_cache.misses", 1)
	return c.buildPrivately(build)
}

// leadPair runs build for the flight fl, files a successful result, then
// clears the slot and wakes every waiter — on success, on error, and on a
// panic or runtime.Goexit inside build, which it does not recover.
func (c *csrPairCache) leadPair(
	fl *csrPairFlight, build csrPairBuild,
) (fwd, rev *csr.CSR[float64], col *exec.RelTypeColumn, at csrPairKey, err error) {
	finished := false
	defer func() {
		if !finished {
			fl.err = errCSRPairBuildAborted
		}
		c.mu.Lock()
		if c.flight == fl {
			c.flight = nil
		}
		c.mu.Unlock()
		close(fl.done)
	}()
	fwd, rev, at, err = build()
	finished = true
	if err != nil {
		fl.err = err
		return nil, nil, nil, csrPairKey{}, err
	}
	fl.fwd, fl.rev, fl.at = fwd, rev, at
	c.put(at, fwd, rev)
	return fwd, rev, nil, at, nil
}

// buildPrivately runs build for one caller and files a successful result.
func (c *csrPairCache) buildPrivately(
	build csrPairBuild,
) (fwd, rev *csr.CSR[float64], col *exec.RelTypeColumn, at csrPairKey, err error) {
	fwd, rev, at, err = build()
	if err != nil {
		return nil, nil, nil, csrPairKey{}, err
	}
	c.put(at, fwd, rev)
	return fwd, rev, nil, at, nil
}

// csrColumnFlight is one in-flight column build, for the pair filed under key.
// col and err are written before done is closed and read only after it.
type csrColumnFlight struct {
	done chan struct{}
	key  csrPairKey
	col  *exec.RelTypeColumn
	err  error
}

// columnFor returns the relationship-type column of the pair filed under key:
// the entry's column when it is present, the in-flight column build for the
// same key when one runs, and otherwise the result of build, run on the
// calling goroutine and filed with [csrPairCache.putColumn]. Only a snapshot
// key leads or joins a shared build. reused reports whether the column was
// built by another goroutine. err is non-nil when build failed or ctx ended
// while waiting; nothing is filed then.
func (c *csrPairCache) columnFor(
	ctx context.Context, key csrPairKey, build func() (*exec.RelTypeColumn, error),
) (col *exec.RelTypeColumn, reused bool, err error) {
	c.mu.Lock()
	if c.valid && c.key == key && c.col != nil {
		col = c.col
		c.mu.Unlock()
		return col, true, nil
	}
	fl := c.colFlight
	switch {
	case fl != nil && fl.key == key:
		hook := c.onFlightJoin
		c.mu.Unlock()
		if hook != nil {
			hook()
		}
		select {
		case <-fl.done:
		case <-ctx.Done():
			metrics.IncCounter("cypher.csr_pair_cache.flight_abandoned", 1)
			return nil, false, ctx.Err()
		}
		if fl.err != nil {
			return nil, false, fl.err
		}
		return fl.col, true, nil
	case fl == nil && key.versioned:
		fl = &csrColumnFlight{done: make(chan struct{}), key: key}
		c.colFlight = fl
		c.mu.Unlock()
		finished := false
		defer func() {
			if !finished {
				fl.err = errCSRPairBuildAborted
			}
			c.mu.Lock()
			if c.colFlight == fl {
				c.colFlight = nil
			}
			c.mu.Unlock()
			close(fl.done)
		}()
		col, err = build()
		finished = true
		if err != nil {
			fl.err = err
			return nil, false, err
		}
		fl.col = col
		c.putColumn(key, col)
		return col, false, nil
	default:
		c.mu.Unlock()
		if col, err = build(); err != nil {
			return nil, false, err
		}
		c.putColumn(key, col)
		return col, false, nil
	}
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
	c.fwd, c.rev, c.col, c.rtf, c.rti, c.key, c.valid = fwd, rev, nil, nil, nil, key, true
}

// revToFwdSlot is the shared reverse→forward table of one cached pair. table is
// written once, inside once, and read only after once.Do returns, which orders it.
type revToFwdSlot struct {
	once  sync.Once
	table []uint64
}

// revToFwdFor is the [exec.RevToFwdSource] of the engine cache (rmp #3328). It
// returns the reverse→forward position table of the pair (fwd, rev) when that
// pair IS the cached entry — compared by pointer identity, so a pair this cache
// did not hand out (a write transaction's private pair, an entry replaced since
// the statement resolved its pair) is never served a table — and nil otherwise,
// in which case the operator builds its own, as before.
//
// # Built once per pair, shared read-only
//
// The table is built by [exec.BuildRevToFwd], outside the cache mutex, at most
// once per entry: concurrent first callers for the same entry wait on the slot's
// sync.Once rather than each running their own O(V+E) pass, which bounds the
// transient memory of a cold burst to one table. The wait is bounded by one build
// and carries no context, for the reason [csrPairCache.pairFor] gives. A build
// that panics leaves the slot done with a nil table, so every later caller for
// that entry builds privately — the behaviour before this cache — and the panic
// surfaces on the goroutine that ran the build.
//
// # Invalidation and bound
//
// [csrPairCache.put] replaces the slot together with the pair, so a table can
// never outlive the pair it describes, and the cache holds at most one table:
// 8 bytes per reverse arc, retained for as long as the pair is.
func (c *csrPairCache) revToFwdFor(fwd, rev exec.CSRAdjacency) []uint64 {
	if c == nil {
		return nil
	}
	f, fok := fwd.(*csr.CSR[float64])
	r, rok := rev.(*csr.CSR[float64])
	if !fok || !rok || f == nil || r == nil {
		return nil
	}
	c.mu.Lock()
	if !c.valid || c.fwd != f || c.rev != r {
		c.mu.Unlock()
		return nil
	}
	slot := c.rtf
	if slot == nil {
		slot = &revToFwdSlot{}
		c.rtf = slot
	}
	c.mu.Unlock()
	slot.once.Do(func() {
		c.revToFwdBuilds.Add(1)
		slot.table = exec.BuildRevToFwd(f, r)
	})
	return slot.table
}

// relTypeIndexSlot is the shared relationship-type index of one cached pair and
// its column. idx is written once, inside once, and read only after once.Do
// returns, which orders it.
type relTypeIndexSlot struct {
	once sync.Once
	col  *exec.RelTypeColumn
	idx  *exec.RelTypeIndex
}

// relTypeIndexFor is the [exec.RelTypeIndexSource] of the engine cache
// (rmp #3332). It returns the type index of the pair (fwd, rev) and the column
// col when that pair IS the cached entry, col IS the entry's column — both
// compared by pointer identity, the rule [csrPairCache.revToFwdFor] follows —
// and the entry describes a SNAPSHOT state. Otherwise it returns nil and the
// operator scans every slot, as before.
//
// # What it refuses, and why
//
//   - a pair the cache did not hand out: a write transaction's private pair,
//     which carries its own uncommitted arcs (rmp #2446), or an entry replaced
//     since the statement resolved its pair;
//   - a column that is not the entry's: the index is a function of the column,
//     and a column filed against another pair names other arcs;
//   - a present-time entry (no snapshot): its builder relies on its caller
//     excluding writers, so it is not shared further than the pair itself.
//
// # Built once per pair and column, shared read-only
//
// The index is built by [exec.BuildRelTypeIndex], outside the cache mutex, at
// most once per entry: concurrent first callers wait on the slot's sync.Once
// rather than each running their own O(V+E) pass, which bounds the transient
// memory of a cold burst to one index. A build that panics leaves the slot done
// with a nil index, so every later caller scans, and the panic surfaces on the
// goroutine that ran the build.
//
// # Invalidation and bound
//
// [csrPairCache.put] replaces the slot together with the pair, so an index can
// never outlive the pair it describes, and the cache holds at most one: 4 bytes
// per arc per indexed direction, retained for as long as the pair is.
func (c *csrPairCache) relTypeIndexFor(fwd, rev exec.CSRAdjacency, col *exec.RelTypeColumn) *exec.RelTypeIndex {
	if c == nil || col == nil {
		return nil
	}
	f, fok := fwd.(*csr.CSR[float64])
	r, rok := rev.(*csr.CSR[float64])
	if !fok || !rok || f == nil || r == nil {
		return nil
	}
	c.mu.Lock()
	if !c.valid || !c.key.versioned || c.fwd != f || c.rev != r || c.col != col {
		c.mu.Unlock()
		return nil
	}
	slot := c.rti
	if slot == nil || slot.col != col {
		slot = &relTypeIndexSlot{col: col}
		c.rti = slot
	}
	c.mu.Unlock()
	slot.once.Do(func() {
		c.relTypeIndexBuilds.Add(1)
		slot.idx = exec.BuildRelTypeIndex(f, r, col)
		metrics.SetGauge("cypher.reltype_index.bytes", float64(slot.idx.RelTypeIndexBytes()))
	})
	return slot.idx
}

// relTypeIndexSourceFor returns the shared type-index source of the build's
// engine cache, or nil when the build has no cache (every typed hop then scans).
func relTypeIndexSourceFor(bopts *buildOpts) exec.RelTypeIndexSource {
	if bopts == nil || bopts.csrPairCache == nil || bopts.relTypeIndexDisabled {
		return nil
	}
	if src := bopts.csrPairCache.relTypeIndexSrc; src != nil {
		return src
	}
	return bopts.csrPairCache.relTypeIndexFor
}

// revToFwdSourceFor returns the shared reverse→forward table source of the build's
// engine cache, or nil when the build has no cache (every operator then builds
// its own table).
func revToFwdSourceFor(bopts *buildOpts) exec.RevToFwdSource {
	if bopts == nil || bopts.csrPairCache == nil {
		return nil
	}
	if src := bopts.csrPairCache.revToFwdSrc; src != nil {
		return src
	}
	return bopts.csrPairCache.revToFwdFor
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
	f, r, _, at := cache.pairFor(g)
	return f, r, at
}

// pairFor is the production entry to [csrPairCache.loadOrBuild] for the
// snapshot g reads at, returning the pair, its column when the entry holds
// one, and the key the pair is filed under.
//
// It waits without a deadline because [exec.AdjacencySource], the only route
// production reaches it by, can carry neither a context nor an error: the
// wait is bounded by one build, the work the waiter would otherwise have done
// itself. The only error the shared build can return in production is
// [errCSRPairBuildAborted] (its leader panicked); this caller then builds the
// pair itself, as every caller did before builds were shared, so a defect in
// the build surfaces on this goroutine too rather than being masked.
func (c *csrPairCache) pairFor(
	g *lpg.ReadView[string, float64],
) (fwd, rev *csr.CSR[float64], col *exec.RelTypeColumn, at csrPairKey) {
	f, r, col, at, err := c.loadOrBuild(context.Background(), csrPairKeyFor(g), g, func() (
		*csr.CSR[float64], *csr.CSR[float64], csrPairKey, error,
	) {
		f, r, k := csrPairFromGraphAt(g)
		return f, r, k, nil
	})
	if err == nil {
		return f, r, col, at
	}
	metrics.IncCounter("cypher.csr_pair_cache.misses", 1)
	f, r, at = csrPairFromGraphAt(g)
	c.put(at, f, r)
	return f, r, nil, at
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
//	hits + misses + flight_shared + flight_abandoned
//	     + bypasses_{no_cache,own_writes} = every consultation
//
// flight_shared counts a miss served by another goroutine's in-flight build and
// flight_abandoned a waiter whose context ended first (rmp #3287); neither
// builds, so the identity with the build counter below is unchanged.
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
// concurrency mandates forbid. Concurrent missers at one snapshot state share
// ONE build of each — the pair and then the column — through
// [csrPairCache.pairFor] and [csrPairCache.columnFor] (rmp #3287). A miss the
// in-flight build cannot serve builds its own; both results are equally valid
// for the state they were built against, and whichever lands last is kept.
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
	f, r, c, key := cache.pairFor(g)
	if c != nil {
		metrics.IncCounter("cypher.reltype_column.reuses", 1)
		return f, r, c
	}
	return f, r, cache.columnOfPair(g, f, r, key)
}

// columnOfPair returns the relationship-type column of the pair (f, r) filed
// under key, through [csrPairCache.columnFor]: the entry's column, the
// in-flight build's, or a build run here and filed against key.
func (c *csrPairCache) columnOfPair(
	g *lpg.ReadView[string, float64], f, r *csr.CSR[float64], key csrPairKey,
) *exec.RelTypeColumn {
	// Waits without a deadline, for the reason [csrPairCache.pairFor] gives.
	col, reused, err := c.columnFor(context.Background(), key, func() (*exec.RelTypeColumn, error) {
		return buildRelTypeColumn(g, f, r), nil
	})
	if err != nil {
		// Only errCSRPairBuildAborted: the shared column build's leader
		// panicked. Build here so the defect surfaces on this goroutine too.
		col = buildRelTypeColumn(g, f, r)
		c.putColumn(key, col)
		return col
	}
	if reused {
		metrics.IncCounter("cypher.reltype_column.reuses", 1)
	}
	return col
}

// csrPairMemo is one read statement's memo of the CSR pair and the
// relationship-type column it resolved at its snapshot (rmp #3291).
//
// # Why the engine cache alone is not enough
//
// [exec.Expand.Init] runs once per OUTER ROW under Apply, and each Init asks
// its [exec.AdjacencySource] for the adjacency again. The engine cache answers
// those repeats only while its single entry serves the statement's snapshot.
// A reader whose snapshot predates the newest topology commit is refused by
// [csrPairKey.servesAcross] once a newer reader has filed its pair, its own
// build is then dropped as stale by [csrPairCache.put], and so it rebuilt the
// pair and its column on EVERY outer row. Measured on the mixed load test
// (rmp #3289): 5.0 misses per read at 64 workers and 8.6 at 1024, against
// 0.11 at one, with the rebuilds ~92 % of read CPU.
//
// # Why reuse within a statement is sound
//
// A pure snapshot read — a snapshot with transaction id zero, which sees no
// uncommitted write of its own — observes exactly the commits published at
// its start instant, for the whole statement. The pair and column built for
// that snapshot therefore describe every Init of the statement, whatever
// commits or cache replacements happen meanwhile. Every other view keeps
// resolving per Init: a present-time view (no snapshot) has no fixed instant,
// and a write transaction's view changes with its own writes and must not
// share across transactions either (rmp #2317, #2446). Entries record the
// snapshot they were resolved at and serve only that snapshot.
//
// The memo changes neither the engine cache nor its semantics: a statement's
// FIRST resolution goes through the cache exactly as before, and only the
// repeats are answered here.
//
// # Concurrency
//
// csrPairMemo is safe for concurrent use: operators built for morsel-parallel
// workers share it through [buildOpts.forWorker]'s value copy. Entries are
// immutable and published with one atomic pointer swap, so a lookup is one
// atomic load and takes no lock. Two goroutines that miss together both
// resolve through the cache, and the first to publish wins.
type csrPairMemo struct {
	cur atomic.Pointer[csrPairMemoEntry]
}

// csrPairMemoEntry is one immutable resolution: the pair, its key, and the
// column when a typed operator has needed one.
type csrPairMemoEntry struct {
	snap     *lpg.Snapshot
	fwd, rev *csr.CSR[float64]
	col      *exec.RelTypeColumn
	at       csrPairKey
}

// statementPairMemo returns the memo and the snapshot it may serve for g, or
// a nil memo when g's resolutions must not be reused within the statement:
// no memo or no engine cache behind the build, no view, a present-time view,
// or a view that carries its own writes.
func statementPairMemo(bopts *buildOpts, g *lpg.ReadView[string, float64]) (*csrPairMemo, *lpg.Snapshot) {
	if bopts == nil || bopts.csrPairMemo == nil || bopts.csrPairCache == nil || g == nil {
		return nil, nil
	}
	snap := g.Snapshot()
	if snap == nil || snap.TxID() != 0 {
		return nil, nil
	}
	return bopts.csrPairMemo, snap
}

// statementPair is [csrPairCachedFor] answered from the statement's memo
// after its first resolution; see [csrPairMemo].
func statementPair(bopts *buildOpts, g *lpg.ReadView[string, float64]) (fwd, rev *csr.CSR[float64]) {
	m, snap := statementPairMemo(bopts, g)
	if m == nil {
		return csrPairCachedFor(bopts, g)
	}
	cur := m.cur.Load()
	if cur != nil && cur.snap == snap {
		return cur.fwd, cur.rev
	}
	f, r, col, at := bopts.csrPairCache.pairFor(g)
	m.cur.CompareAndSwap(cur, &csrPairMemoEntry{snap: snap, fwd: f, rev: r, col: col, at: at})
	return f, r
}

// statementPairAndColumn is [csrPairAndColumnCachedFor] answered from the
// statement's memo after its first resolution; see [csrPairMemo]. A memoised
// pair without a column gains one from [csrPairCache.columnOfPair], filed
// against the key the pair was resolved under.
func statementPairAndColumn(
	bopts *buildOpts, g *lpg.ReadView[string, float64],
) (fwd, rev *csr.CSR[float64], col *exec.RelTypeColumn) {
	m, snap := statementPairMemo(bopts, g)
	if m == nil {
		return csrPairAndColumnCachedFor(bopts, g)
	}
	cache := bopts.csrPairCache
	cur := m.cur.Load()
	var at csrPairKey
	if cur != nil && cur.snap == snap {
		if cur.col != nil {
			return cur.fwd, cur.rev, cur.col
		}
		fwd, rev, at = cur.fwd, cur.rev, cur.at
	} else {
		fwd, rev, col, at = cache.pairFor(g)
		if col != nil {
			metrics.IncCounter("cypher.reltype_column.reuses", 1)
		}
	}
	if col == nil {
		col = cache.columnOfPair(g, fwd, rev, at)
	}
	m.cur.CompareAndSwap(cur, &csrPairMemoEntry{snap: snap, fwd: fwd, rev: rev, col: col, at: at})
	return fwd, rev, col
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
// keeps the two describing the same instant. That is needed only while some name
// is not interned yet: when every name already resolves at build time the list
// is final, and every Init reuses it (rmp #3354). Because [exec.RelTypeAdmit] is
// a value, such an Init allocates nothing for any schema whose LabelIDs stay
// below 64.
func expandAdjacencySource(
	bopts *buildOpts, g *lpg.ReadView[string, float64], relTypes []string,
) exec.AdjacencySource {
	if len(relTypes) == 0 {
		return func() (exec.CSRAdjacency, exec.CSRAdjacency, exec.RelTypeAdmit) {
			fwd, rev := statementPair(bopts, g)
			return fwd, rev, exec.RelTypeAdmit{}
		}
	}
	if codes := relTypeCodesFor(g, relTypes); len(codes) == len(relTypes) && g.Registry() != nil {
		// Every name is already interned, so the list is final: a LabelRegistry
		// only ever adds names, each under a stable LabelID, and a graph keeps one
		// registry for its life. Resolving it again on every Init — once per outer
		// row under Apply — cost a slice allocation and a registry lookup per name
		// each time (4.1 % of the Q079 shape, rmp #3354). The shared slice is only
		// read by Admit.
		return func() (exec.CSRAdjacency, exec.CSRAdjacency, exec.RelTypeAdmit) {
			fwd, rev, col := statementPairAndColumn(bopts, g)
			return fwd, rev, col.Admit(codes)
		}
	}
	return func() (exec.CSRAdjacency, exec.CSRAdjacency, exec.RelTypeAdmit) {
		fwd, rev, col := statementPairAndColumn(bopts, g)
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
			fwd, rev := statementPair(bopts, g)
			return fwd, rev, exec.RelTypeAdmit{}, exec.RelTypeAdmit{}
		}
	}
	return func() (exec.CSRAdjacency, exec.CSRAdjacency, exec.RelTypeAdmit, exec.RelTypeAdmit) {
		fwd, rev, col := statementPairAndColumn(bopts, g)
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
