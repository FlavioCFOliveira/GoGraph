// Package lpg implements the Labelled Property Graph model on top of
// the [github.com/FlavioCFOliveira/GoGraph/graph/adjlist] mutable adjacency-list backend.
//
// An LPG decorates each node and each edge with a set of labels
// (interned strings identifying classes/types) and a bag of typed
// properties. This package provides labels (see [Graph.SetNodeLabel],
// [Graph.SetEdgeLabel]) and typed properties (see [Graph.SetNodeProperty],
// [Graph.SetEdgeProperty]).
//
// # Concurrency
//
// The Graph type is safe for concurrent use: every individual operation
// is internally synchronised — label and property shards by RWMutex,
// adjacency by lock-free atomic per-shard snapshots, and the per-instance,
// edge-create-count, and edge-handle stores by mutex — so no single
// accessor races another.
//
// Transaction-atomic visibility, however, is OPT-IN. A committed
// transaction may span several operations across several substructures
// (adjacency, node/edge labels, node/edge properties, tombstones, the
// roaring label bitmaps, and the secondary indexes).
//
// # Isolation comes from an INSTANT, not from a barrier (sprint 334)
//
// Every one of those structures is VERSIONED. A read carries a start timestamp
// and resolves each structure against it, so it observes exactly the
// transactions committed at or before that instant — a whole transaction or
// none of it, and never a torn cross-substructure view. A write publishes its
// whole transaction with ONE atomic store into a shared commit record, so there
// is no window in which part of it is visible.
//
//   - Per-operation atomicity holds for every accessor, always.
//   - Partial-transaction-free reads hold for any read carrying a snapshot
//     ([Graph.BeginRead] / [Graph.ReadAt]), which is what the Cypher engine and
//     every explicit read transaction take.
//   - Cross-substructure consistency (e.g. "if the edge exists, both of its
//     endpoint labels exist") holds for the same reads, for the same reason: one
//     instant resolves every structure.
//
// A direct accessor called with NO snapshot reads the present. That is
// per-operation atomic and is the right answer for a caller outside any
// transaction, but it is not a transactional view: two such calls can straddle
// a commit.
//
// [Graph.ApplyAtomically] still exists and is now the SCHEMA BARRIER — it
// serialises DDL against readers, not writers against each other. (Graph.View
// was the read side of that pair; rmp #2344 removed it, and reads now take no
// barrier at all — they take a snapshot.)
// An ordinary write holds the barrier SHARED and relies on versioning for its
// isolation. Reads take no barrier at all.
//
// # What this paragraph used to say
//
// It said reads must run inside Graph.View to be partial-transaction-free,
// and pointed at "the tracked lock-free per-shard snapshot that will make every
// read transaction-consistent without the barrier" as future work. Neither is
// true: reads are transaction-consistent WITHOUT the barrier today, and the
// single-root design that was to deliver it was closed as superseded (rmp #2051,
// closed by rmp #2311) in favour of the per-object version chains both
// PostgreSQL and Memgraph use. Recorded rather than silently rewritten, because
// a reader who remembers the old contract would otherwise look for a lock that
// nothing takes. See docs/isolation-design.md for the full model.
//
// # Secondary indexes are maintained by the engine's write path only
//
// A secondary index registered on [Graph.IndexManager] — a hash or btree property
// index, or a UNIQUE constraint's backing index — is written by exactly one path:
// the change fan-out of its [index.Manager], which the Cypher engine drives when a
// transaction commits, from the changes its write operators recorded. A method of
// [Graph] that mutates the graph directly delivers no change, so it cannot keep an
// index current. The contract is therefore:
//
//   - Populate a graph through the raw mutators BEFORE its first index exists;
//     creating an index backfills it from the graph as it stands.
//   - Once an index is registered, or being built, every raw mutator that can
//     change what a node index holds — a node's labels, its properties, its
//     existence — refuses with [ErrIndexedRawWrite] and changes nothing. Write an
//     indexed graph through the engine.
//   - The raw EDGE mutators are admitted while only node indexes exist, and
//     refused with [ErrIndexedRawWrite] while a relationship index is registered
//     or being built (see [ErrIndexedRawWrite]).
//
// An index registered through the Go API without a binding (for example
// [index.Manager.CreateIndex] with an index from hash.New) is maintained by no
// path at all, and the Cypher planner never serves a read from one.
package lpg

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/label"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// LabelID is the compact internal identifier produced by the
// [LabelRegistry] for an interned label string.
type LabelID uint32

// labelNames is an immutable id→name table published by
// [LabelRegistry] via copy-on-write. Once stored into the registry's
// atomic pointer it is never mutated; a new interning allocates a fresh
// table. Readers load the pointer once with zero synchronisation and
// index into the slice, so the read path (Resolve) is fully lock-free.
type labelNames struct {
	names []string
}

// forwardLabelName is the immutable name→id table published by
// [LabelRegistry] via copy-on-write. Once stored it is never mutated;
// interning a previously unseen name allocates a fresh map. Readers
// (Lookup) load the pointer once with zero synchronisation, so the name→id
// read path is fully lock-free — matching the id→name Resolve path.
type forwardLabelName struct {
	m map[string]LabelID
}

// LabelRegistry interns label names and assigns sequential LabelIDs.
// It is safe for concurrent use.
//
// Both read paths are fully lock-free: [LabelRegistry.Lookup] (name→id)
// loads the immutable forward table through an [atomic.Pointer] and
// [LabelRegistry.Resolve] (id→name) loads the immutable id→name snapshot,
// neither taking any lock. The write path ([LabelRegistry.Intern] of a
// previously unseen name — a rare event) serialises under a mutex, builds
// fresh immutable tables extended by one entry, and publishes them — the
// id→name snapshot before the name→id table — so any reader that observes
// an id from Lookup can already Resolve it, and any reader that observes an
// id in a bag observes (by release/acquire ordering through that bag's own
// publication) tables at least as new as the ones Intern published. Lookup
// and Resolve therefore never miss a live id.
type LabelRegistry struct {
	// fwd holds the immutable name→id table. Loaded lock-free by Lookup;
	// swapped under mu by Intern.
	fwd atomic.Pointer[forwardLabelName]
	// snap holds the immutable id→name table. Loaded lock-free by
	// Resolve; swapped under mu by Intern.
	snap atomic.Pointer[labelNames]
	// mu serialises Intern (the write path) only; the read paths never take
	// it. The steady-state label vocabulary is small and stable, so Intern
	// is contended only while the vocabulary is first built up.
	mu sync.Mutex
}

// NewLabelRegistry returns an empty registry.
func NewLabelRegistry() *LabelRegistry {
	r := &LabelRegistry{}
	r.snap.Store(&labelNames{})
	r.fwd.Store(&forwardLabelName{m: make(map[string]LabelID)})
	return r
}

// Intern returns a stable LabelID for name, allocating one on first
// encounter. It runs on the write path only (label assignment). A
// lock-free fast path returns an already-interned id without taking the
// mutex; only the first interning of a previously unseen name serialises
// under mu to publish the extended tables. The steady-state label
// vocabulary is small and stable.
//
// It refuses a name longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], allocating nothing (rmp #2748). This is a breaking change:
// Intern used to return the id alone and accept a name of any length.
func (r *LabelRegistry) Intern(name string) (LabelID, error) {
	if err := CheckToken("label", name); err != nil {
		return 0, err
	}
	return r.intern(name), nil
}

// intern is [LabelRegistry.Intern] without the length check, for the callers
// in this package that have already run [CheckToken] on name at their own
// entry, before changing any state.
func (r *LabelRegistry) intern(name string) LabelID {
	if id, ok := r.fwd.Load().m[name]; ok {
		return id
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cur := r.fwd.Load()
	if id, ok := cur.m[name]; ok { // re-check under the lock
		return id
	}
	names := r.snap.Load()
	id := LabelID(len(names.names))
	nextNames := &labelNames{names: make([]string, len(names.names)+1)}
	copy(nextNames.names, names.names)
	nextNames.names[id] = name
	nextFwd := &forwardLabelName{m: make(map[string]LabelID, len(cur.m)+1)}
	for k, v := range cur.m {
		nextFwd.m[k] = v
	}
	nextFwd.m[name] = id
	// Publish id→name before name→id so a reader that observes the new id
	// via Lookup can already Resolve it.
	r.snap.Store(nextNames)
	r.fwd.Store(nextFwd)
	return id
}

// Lookup returns the LabelID for name and true, or 0 and false when name
// has not been interned. It is lock-free: it loads the immutable name→id
// table once and reads it, so concurrent per-row label-predicate lookups
// never serialise nor bounce a shared reader-count cache line.
func (r *LabelRegistry) Lookup(name string) (LabelID, bool) {
	id, ok := r.fwd.Load().m[name]
	return id, ok
}

// Resolve returns the name interned under id, or the empty string and
// false when id is unknown. It is lock-free: it loads the immutable
// id→name snapshot once and indexes into it.
func (r *LabelRegistry) Resolve(id LabelID) (string, bool) {
	s := r.snap.Load()
	if uint64(id) >= uint64(len(s.names)) {
		return "", false
	}
	return s.names[id], true
}

// edgeKey identifies a single directed edge endpoints pair for label
// storage. Multigraph parallel edges share a key here; v1 stores the
// union of labels across parallel edges. A future revision can carry
// a per-edge index when parallel-edge label semantics matter.
type edgeKey struct {
	src, dst graph.NodeID
}

// propMapShards is the number of independent locks striping the per-vertex and
// per-edge property, label and lifecycle maps — nine shard arrays in all. It
// MUST stay a power of two (the shard index is NodeID & (propMapShards-1), or
// the src endpoint for the edge arrays). It is a runtime-only
// concurrency-striping constant: snapshot capture walks interned node ids
// through the Mapper, never shard order, so no on-disk format or snapshot
// depends on it and it can change freely between versions.
//
// 64 was set by the 2026-06-24 audit, which measured that per-row property
// reads (NodePropertyByID, hit once per scanned row per reader) ARE hot under
// concurrent full-table scans: at high core counts the per-shard RWMutex
// reader-count atomic bounces its cache line, and widening 16 to 64 spread
// those atomics across 4x more cache lines.
//
// 256 was chosen on 2026-09-16 (rmp #2839), measured on an Apple M4 (10 cores,
// go1.27.1) against a noise floor of two byte-identical binaries that stayed
// indistinguishable (p=0.93 at 64 connections, p=0.17 at 1024). The whole
// trade:
//
//   - It BUYS a level shift under concurrency. On the Bolt txwrite ladder
//     (examples/23_bolt_server) aggregate throughput rose 7.0% at 64
//     connections and 13.3% at 1024 — n=8 interleaved, order-rotated runs per
//     arm, with no overlap at all between the treatment runs and the 16 control
//     runs at either rung — and tail latency fell 16.1% at p99 and 14.8% at
//     p999. One reader contending with one writer costs 36.5% less
//     (165.3ns to 104.9ns).
//   - It does NOT change the scaling behaviour. The collapse from 64 to 1024
//     connections moves only 0.660 to 0.698 of peak: four times the shards buy
//     a better constant, not a better curve. What remains is the map work under
//     the lock, which striping cannot reach.
//   - It COSTS small-graph resources, because New eagerly allocates one map per
//     stripe in three of the nine arrays. An empty graph grows 237.6 to
//     328.6 KiB (+38.3%, 466 to 1042 allocations), New 18.6 to 29.2us (+57.3%),
//     a ten-node graph's whole life 24.4 to 36.3us (+48.4%), and an idle
//     reclamation sweep — which takes every shard lock however little there is
//     to reclaim — 29.9 to 37.9us (+26.8%). A process holding many graphs pays
//     this per graph.
//   - It costs little single-threaded. A spread property write costs 5.5% more
//     (159.0 to 167.6ns); a full scan read is indistinguishable from 64
//     (60.0 vs 64.8ns, p=0.114), so the read path that 16 to 64 bought is not
//     surrendered. That is what separates 256 from 4096, which #2839 rejected
//     for penalising both.
//
// The fully lock-free per-shard read remains the deferred F3/#1671 COW epic;
// this striping is the cheap, ACID-neutral mitigation.
const propMapShards = 256

// nodePropShard is one stripe of the per-vertex property map. The inner
// per-node bag is a compact tiered [propBag] (sprint 207, #1587) stored by
// value, not a nested Go map: a node carrying a handful of properties pays a
// single small slice backing instead of ~300 B of map overhead. The bag is
// guarded by mu exactly as the nested map was.
type nodePropShard struct {
	m map[graph.NodeID]propBag
	// d is the SPARSE per-node property-delta head map (rmp #2279), nil until
	// this shard takes its first delta. Sparse for the same reason the label
	// one is: GoGraph has no per-node struct, so a field on propBag would be
	// paid by every node with a property, including in graphs that never write.
	// See mvcc_props.go.
	d  map[graph.NodeID]*nodePropDelta
	mu sync.RWMutex
}

// nodeLabelShard is one stripe of the node-label bag. The mutex
// serialises mutations on this shard only; readers hold an RLock
// for HasNodeLabel / NodeLabels. Splitting the bag into propMapShards stripes
// removes the global nodeMu contention point that previously
// serialised every Set/Remove/Has across all NodeIDs in the graph.
type nodeLabelShard struct {
	m map[graph.NodeID]labelBag
	// d is the SPARSE per-node label-delta head map of the P0 MVCC spike
	// (rmp #2275), nil until this shard takes its first delta. It is sparse
	// rather than a field on labelBag because GoGraph has no per-node struct:
	// a pointer on the bag would grow the map value for every labelled node,
	// including in graphs that never write. See mvcc_labels.go.
	d  map[graph.NodeID]*nodeLabelDelta
	mu sync.RWMutex
	// hasD is false only while d is nil, so [Graph.appendSuspects] can skip
	// this shard without its read lock (rmp #3115). It is raised under mu
	// BEFORE d is allocated, so before any delta exists, and lowered under mu
	// only by [nodeLabelShard.dropDeltasIfEmpty] when d is set back to nil. A
	// stale true costs one lock and an empty walk; a false is never stale.
	hasD atomic.Bool
}

// edgeLabelShard is the OVERFLOW half of the edge-label store, the edge
// counterpart of [nodeLabelShard]; the shard is keyed by the src endpoint so
// all overflow labels of edges out of one node coalesce in the same shard
// (favourable for the common access pattern: walk-out-of-node-then-inspect-
// label) and the shard alignment matches [edgePropShardFor].
//
// # Two-tier representation (task #1583)
//
// The single relationship type of the overwhelmingly common LIVE single-label
// edge is NOT stored here at all: it lives in the per-slot label column
// co-located in the [adjlist.AdjList] adjacency entry (encoded as id+1, 0 ==
// no label), removing the redundant 16-byte (src,dst) key plus per-entry map
// overhead that previously dominated resident memory on label-heavy graphs.
//
// This overflow map holds only the two cases the slot column cannot:
//
//	(a) the 2nd..Nth label of a multi-label endpoint pair (>= 2 labels), the
//	    first of which is in the slot; and
//	(b) ORPHANED labels — a label set on a (src,dst) whose adjacency edge was
//	    later removed within a failed statement, since [Graph.RemoveEdgeLabel]
//	    does not require the edge to still exist (the executor's transaction-
//	    undo path). Such a label has no live slot to live in, so it can only
//	    reside in overflow.
//
// The per-pair label set a caller observes via [Graph.EdgeLabels] is therefore
// DERIVED: the dedup-union of the decoded slot labels of every dst-matching
// adjacency slot and overflow[k]. The overflow map is allocated lazily, so an
// all-single-label graph never pays for sixteen empty spill maps.
type edgeLabelShard struct {
	// overflow holds the extra (beyond the slot) labels of a pair, deduplicated.
	// nil until the first label spills here.
	overflow map[edgeKey][]LabelID
	// v indexes the pre-image chains of the pairs a writer has touched, so a
	// reader can reconstruct the overflow set as of its own start timestamp
	// (rmp #2291). Lazily allocated: a shard nothing has written keeps none.
	v  sideVersions[edgeKey, []LabelID]
	mu sync.RWMutex
}

// addOverflow appends lid to k's overflow list if not already present, and
// reports whether it changed the list. The caller must hold sh.mu for writing.
//
// The bool is load-bearing rather than informational: [Graph.SetEdgeLabel] bumps
// the topology generation only on a genuine change (rmp #2255), so a caller that
// re-asserts a label already present must be distinguishable from one that adds
// a new one.
func (sh *edgeLabelShard) addOverflow(k edgeKey, lid LabelID) bool {
	ls := sh.overflow[k]
	for _, x := range ls {
		if x == lid {
			return false
		}
	}
	if sh.overflow == nil {
		sh.overflow = make(map[edgeKey][]LabelID)
	}
	sh.overflow[k] = append(ls, lid)
	return true
}

// hasOverflow reports whether k's overflow list carries lid. The caller must
// hold sh.mu for reading (or writing).
func (sh *edgeLabelShard) hasOverflow(k edgeKey, lid LabelID) bool {
	for _, x := range sh.overflow[k] {
		if x == lid {
			return true
		}
	}
	return false
}

// removeOverflow detaches lid from k's overflow list, dropping the entry when
// its last label goes. Returns true when lid was present. The caller must hold
// sh.mu for writing.
func (sh *edgeLabelShard) removeOverflow(k edgeKey, lid LabelID) bool {
	ls, ok := sh.overflow[k]
	if !ok {
		return false
	}
	for i, x := range ls {
		if x == lid {
			ls = append(ls[:i], ls[i+1:]...)
			if len(ls) == 0 {
				delete(sh.overflow, k)
			} else {
				sh.overflow[k] = ls
			}
			return true
		}
	}
	return false
}

// clearOverflow drops every overflow label on k and returns how many were
// dropped, so the caller can keep [Graph.edgeLabelOverflowActive] exact. The
// caller must hold sh.mu for writing.
func (sh *edgeLabelShard) clearOverflow(k edgeKey) int {
	n := len(sh.overflow[k])
	delete(sh.overflow, k)
	return n
}

// Graph is a labelled property graph generic over the user node type
// N and edge weight type W. It composes an [adjlist.AdjList] with a
// label registry and per-vertex / per-edge label storage backed by
// [label.Index] bitmaps.
//
// Memory during growth: while nodes are being added, resident memory can peak
// at up to about 1.35× the level it settles to once the load ends and the
// garbage collector has run. A monotonic load of 250,000 to 6,000,000 nodes,
// each with one label and one string property, measured a peak-over-steady
// ratio of 1.19–1.33 on darwin/arm64 with go1.27 and default GOGC, and the
// ratio did not grow with the node count; other platforms and Go releases
// were not measured. A memory-capped deployment (for example a container)
// should set GOMEMLIMIT with at least 1.2× headroom over the expected live
// heap; at that headroom the measured peak fell by 13–17%. See
// docs/benchmarks/node-growth-peak-2026-11-23.md and the bench/nodegrowth
// benchmark.
type Graph[N comparable, W any] struct {
	// backend is the storage backend of a graph built by graph/lpg/paged, nil
	// for the in-memory engine; see backend.go. Set once, before sharing.
	backend Backend[N, W]
	// bdata is backend as a [BackendData] when it is one (set with backend by
	// [Graph.AttachBackend]); nil otherwise. See backend_data.go.
	bdata BackendData[N, W]
	// edgeOps pools the *edgePropOp of [Graph.AddEdgeLabeledWithProperty] on a
	// backend, so the write allocates no closure per call (task 3530).
	edgeOps sync.Pool

	adj     *adjlist.AdjList[N, W]
	reg     *LabelRegistry
	pkeys   *PropertyKeyRegistry
	nodeIdx *label.Index
	edgeIdx *label.Index

	// keySeq is the graph's synthetic node-key sequence ([Graph.KeySequence]).
	keySeq KeySequence

	// labelDeltas arms the P0 MVCC spike (rmp #2275); labelDeltaActive mirrors
	// the number of live label deltas as a lock-free gate, exactly as
	// tombstoneActive does for the tombstone set.
	//
	// It is set by [Graph.armMVCC], which runs by DEFAULT, so both are live on
	// every graph from [New]. [Graph.EnableLabelDeltas] is a leftover of the
	// spike's opt-in era and is now a no-op; [Graph.disarmMVCCForTest] is the
	// seam that actually turns the substrate off (rmp #2623). See
	// mvcc_labels.go.
	labelDeltas      bool
	labelDeltaActive atomic.Int64

	// labelCountGateProbe is a TEST-ONLY seam, nil in production and with no
	// exported setter, called by [Graph.LabelCountExact] and
	// [Graph.LabelsCountExact] inside the window their second gate sample exists
	// to close — so a test can make a write land exactly inside it (rmp #2688).
	//
	// !! ITS POSITION DIFFERS BETWEEN THE TWO CALL SITES, DELIBERATELY !!
	//
	//	[Graph.LabelCountExact]  — BETWEEN the cardinality and the gate that
	//	  follows it (moved there by rmp #2775).
	//	[Graph.LabelsCountExact] — BEFORE the cardinality read.
	//
	// The position decides which mutant the seam can kill, which was established
	// by mutation in rmp #2773 and re-measured in rmp #2775. From BEFORE the
	// cardinality it kills a MISSING second sample — the count then carries the
	// driven write and is reported exact — and it CANNOT kill an INVERTED order,
	// because a write landing before both reads is seen by the second gate
	// wherever that gate sits, so both orders decline. From BETWEEN the two reads
	// it kills the INVERTED order, and it still kills the missing second sample on
	// the other symptom: the value is then the snapshot's own and only the
	// exactness flag is wrong.
	//
	// LabelCountExact can be gated from the between-position alone because its
	// oracle is the FLAG, which both mutants get wrong. LabelsCountExact CORRECTS
	// rather than declines, so its oracle is the VALUE, and the value distinguishes
	// the two mutants only from opposite sides of the cardinality — it therefore
	// keeps this seam at the before-position and takes the between-position from
	// [Graph.labelCountWindowProbe]. Neither function pays for both.
	//
	// !! NOTHING DEFENDS EITHER POSITION !! A mutation that relocates a call site
	// instead of reordering the reads restores the hole with no test failing. Only
	// this godoc and the comment at each call site hold them in place.
	//
	// It exists because a CONCURRENT ORACLE CANNOT PIN THIS WINDOW, which was
	// measured rather than assumed: a 3-reader race gave 110 exact answers in a
	// whole run and 0 violations against the DEFECTIVE build, and a 96-reader
	// race did not finish. The window is a few nanoseconds between two atomic
	// loads, and a reader cannot establish the truth faster than it closes. It is
	// the same conclusion, for the same function, that
	// TestLabelIndexAddWindow_PresentTimeCountDeclinesWhileAnAddIsInFlight
	// already records for the present-time add window: drive the state directly,
	// because the race stays green against a build with no gate at all.
	//
	// It follows the HOUSE PATTERN for this package: [Graph.disarmMVCCForTest] is
	// the same shape — an unexported seam with no exported setter, reachable only
	// from this package's own tests, existing because the capability it provides
	// cannot be obtained any other way. This is not a one-off.
	//
	// The cost in production is one nil load and a predictable branch, on a path
	// that takes the label index's read lock either side of it.
	labelCountGateProbe func()
	// reclaimAbortedLifeHookForTest is a TEST-ONLY seam, nil in production and
	// with no exported setter, called by [Graph.reclaimAbortedLife] in every
	// life shard, under the shard's lock, BETWEEN its birth loop and its death
	// loop (rmp #2949). A test aborts a transaction there, which is the one
	// interleaving that split an aborted birth and death of one node across two
	// passes and tombstoned a node that was alive before the transaction.
	reclaimAbortedLifeHookForTest func(sh *nodeLifeShard)
	// nodeLifePublishedHookForTest is a TEST-ONLY seam, nil in production and
	// with no exported setter, called by [Graph.noteNodeLife] IMMEDIATELY after
	// it releases the life shard's lock on a record it wrote (rmp #2842). That
	// is the earliest instant any other goroutine can observe the record, so a
	// test reading the record and [Graph.nodeLifeActive] there sees what a
	// reader scheduled at that instant would see. It pins that the counter is
	// published under the same lock as the record: placed after the unlock, the
	// increment left the record visible while the lock-free gate still read 0.
	nodeLifePublishedHookForTest func(id graph.NodeID)
	// retireStripFlipHookForTest is a TEST-ONLY seam, nil in production and with
	// no exported setter, called by [Graph.removeNodeInfo] BETWEEN the deferred
	// label strip and the tombstone flip (rmp #2964). A test re-asserts a label
	// there, the one interleaving that withdrew the retirement's deferred removal
	// and left the deleted node in the label bitmap for good.
	retireStripFlipHookForTest func()
	// edgeRemovalHookForTest and nodeRemovalClaimedHookForTest are TEST-ONLY
	// seams, nil in production and with no exported setter (rmp #2947). The first
	// is called by a DIRECT edge removal ([Graph.removeArcInfo],
	// [Graph.removeAllEdgesFromInfo]) right before its adjacency write
	// (afterAdjacency false) and right after it (true); the second by a DIRECT
	// [Graph.removeNodeInfo] once every claim is taken. A test runs a peer
	// transaction's write there — the windows the rejected point checks left
	// open — and asserts the removal is still all-or-nothing.
	edgeRemovalHookForTest        func(afterAdjacency bool)
	nodeRemovalClaimedHookForTest func()
	// nodeRemovalEntryHookForTest is a TEST-ONLY seam, nil in production, called
	// by [Graph.removeNodeInfo] on entry for a transactional removal, before it
	// takes any claim (ACID audit round 6). A test commits a peer's label write
	// there: the window between a durable removal's first strip and its claim.
	nodeRemovalEntryHookForTest func()
	// lifeWithdrawalHookForTest is a TEST-ONLY seam, nil in production and with
	// no exported setter, called once per withdrawal of aborted node-life
	// records ([Graph.reclaimAbortedLifeOf]) BETWEEN its two halves: the
	// tombstone flips and the record deletion (rmp #3362). It runs on the
	// aborting goroutine, with no life-shard lock and no tombstone lock held. A
	// test runs a peer's existence write there, the window in which a removal
	// was once admitted as a no-op and then undone by the flip.
	lifeWithdrawalHookForTest func()
	// lifeWithdrawnHookForTest is a TEST-ONLY seam, nil in production and with
	// no exported setter, called in the second half of the same withdrawal
	// after each node's aborted records are deleted, with that node's id, on
	// the aborting goroutine with no life-shard lock held (rmp #3362). A test
	// runs a peer's write of a node the withdrawal has already finished.
	lifeWithdrawnHookForTest func(graph.NodeID)
	// unborn holds the ids whose only existence was a creation by a transaction
	// that never committed: [Graph.tombstoneAborted] tombstoned them when the
	// abort was processed, so to every reader they never existed (rmp #2947). An
	// append to such a key creates it again ([Graph.internEndpoint]) — without
	// this, the key looked like a node someone had deleted, which an append does
	// not revive, and a direct AddEdge refused once (or a statement that aborted
	// after creating an endpoint) left every later edge to that key pointing at a
	// dead node. unbornN gates the map lock-free; both are guarded by unbornMu.
	unbornMu sync.Mutex
	unborn   map[graph.NodeID]struct{}
	unbornN  atomic.Int64
	// labelCountWindowProbe is a TEST-ONLY seam, nil in production and with no
	// exported setter, called by [Graph.LabelsCountExact] and
	// [Graph.LabelCountBound] BETWEEN their cardinality read and the gate sample
	// that follows it (rmp #2775).
	//
	// It is [Graph.labelCountAsOfWindowProbe]'s shape, for the two functions whose
	// ORDER claim rmp #2775 found undefended, and it is kept SEPARATE from that
	// field so a test driving one function's window cannot be re-entered from
	// another's.
	//
	// The position is the whole point, and it is why
	// [Graph.labelCountGateProbe] could not serve here. That seam fires BEFORE the
	// cardinality in [Graph.LabelsCountExact], and a write driven from there lands
	// before both reads, so the gate that follows sees its hold whichever side of
	// the cardinality it sits on: an inverted implementation returns the corrected
	// answer and passes. Firing HERE drives the one interleaving the order exists
	// to defeat — the gate reads clear, the write raises its hold and touches the
	// index, and the cardinality read that follows is contaminated — which the
	// inverted order returns and the sound order cannot.
	//
	// Both call sites keep their own reason for existing:
	//
	//	[Graph.LabelsCountExact] — also fires [Graph.labelCountGateProbe] from the
	//	  before-position, because its oracle is the VALUE and the two mutants are
	//	  distinguished only from opposite sides of the cardinality.
	//	[Graph.LabelCountBound]  — had NO seam at all, so its documented order was
	//	  untestable rather than merely untested.
	//
	// A CONCURRENT ORACLE CANNOT PIN THIS WINDOW — the measurement recorded on
	// [Graph.labelCountGateProbe] applies unchanged: a 3-reader race gave 110 exact
	// answers and 0 violations against the DEFECTIVE build, and a 96-reader race
	// did not finish. The window is a few nanoseconds between two atomic loads.
	//
	// The cost in production is one nil load and a predictable branch, on paths
	// that have just taken the label index's read lock. rmp #2775 MEASURED it on
	// [Graph.LabelCountBound]'s cheapest path rather than assuming it away:
	// +0.337 ns/op, 9.410n ± 2% against 9.073n ± 1%, +3.58%, p=0.004, n=6,
	// interleaved A/B on an Apple M4 at loadavg ~2.4 (not idle), with B/op and
	// allocs/op unchanged at 0. Real, and ~1e-4 of the plan build that calls it
	// once. [Graph.LabelCountBound] carries the full weighing.
	labelCountWindowProbe func()
	// labelCountAsOfWindowProbe is a TEST-ONLY seam, nil in production and with no
	// exported setter, called by [Graph.LabelCountAsOf] BETWEEN its cardinality
	// read and the gate sample that follows it (rmp #2773).
	//
	// That position is the whole point, and it is a DIFFERENT window from
	// [Graph.labelCountGateProbe]'s. The soundness of LabelCountAsOf rests on the
	// order "cardinality first, gate second", and a seam firing before both reads
	// cannot test an order: a write driven there lands before the gate whichever
	// side of the count the gate is on, so the gate refuses either way and an
	// inverted implementation passes. Firing here lets a test drive the one
	// interleaving the order exists to defeat — gate reads clear, write raises its
	// hold and touches the index, cardinality read is contaminated — which is an
	// Isolation break the inverted order commits and the sound order cannot.
	//
	// The cost in production is one nil load and a predictable branch, on a path
	// that has just taken the label index's read lock.
	labelCountAsOfWindowProbe func()
	// labelCountCorrectWindowProbe is a TEST-ONLY seam, nil in production and with
	// no exported setter, called by [Graph.labelCountAsOfFiltered] immediately
	// BEFORE it acquires the label image, after [Graph.labelAsOfSample] has taken
	// its pre-acquire suspect sample (rmp #2776).
	//
	// A write driven from here lands after the pre-sample and before the image,
	// so the image holds it and only the POST-acquire sample can name it. That is
	// the one interleaving that separates the sound implementation from both
	// inversions: sampling every suspect before the acquire leaves the write
	// uncorrected (an over-count), and reading the cardinality from the live index
	// separately from the image's membership counts it on one side and corrects it
	// on the other (an under-count). Kept separate from
	// [Graph.labelCountAsOfWindowProbe] so a test driving one window cannot
	// re-enter the other.
	//
	// The cost in production is one nil load and a predictable branch on the
	// correction path, which has just walked every suspect shard.
	labelCountCorrectWindowProbe func()
	// mvccClock mints commit timestamps and transaction ids from the two
	// disjoint ranges either side of mvcc.TxIDBase, so one uint64 on a
	// version's commit record distinguishes in-flight from committed. Shared
	// with the adjacency's versioning, which is why it lives in graph/mvcc.
	mvccClock mvcc.Clock
	// propDeltas / propDeltaActive are the node-property half of the substrate,
	// kept separate from the label pair so a property write cannot push a label
	// reader off its fast path. See mvcc_props.go.
	propDeltas      bool
	propDeltaActive atomic.Int64

	nodeLabelShards [propMapShards]nodeLabelShard
	edgeLabelShards [propMapShards]edgeLabelShard

	nodePropShards [propMapShards]nodePropShard
	// Edge properties are NOT stored in a per-pair map. They live in the
	// per-source-node columnar block ([edgePropCols]) carried inside each
	// adjacency entry as its opaque aux column (sprint 222, #1637-1643). See
	// edge_property.go and edge_property_column.go.

	// edgeCreateCountShards tracks how many CREATE statements have
	// targeted each directed (src, dst) endpoint pair. Used by MERGE to emit one output row per
	// recorded CREATE call when the search matches an existing edge
	// (Merge5 [3]). See edge_create_count.go for full semantics.
	edgeCreateCountShards [propMapShards]edgeCreateCountShard

	// edgeInstanceLabelShards / edgeInstancePropShards carry the
	// per-CREATE-instance label and property sets so each parallel
	// CREATE call can supply its own attributes independent of the
	// merged-union view the per-pair stores keep. The instance index
	// is the 1-based value returned by IncEdgeCreateCount; CreateRelationship
	// writes through both stores so the per-pair surfaces stay
	// untouched while the per-instance surfaces unlock Match2 [6] /
	// Match7 [29] / Merge5 [21] / Match6 [14]. See
	// edge_instance_labels.go and edge_instance_props.go.
	//
	// They live, with edgeHandleLabelShards below, in the lazily allocated
	// [edgeInstanceStores] behind edgeInst ([Graph.edgeInstStores]): a graph
	// that never writes a relationship through those surfaces never pays their
	// 26 KB (rmp #3168).
	edgeInst atomic.Pointer[edgeInstanceStores]

	// edgeHandleLabelShards is the stable-handle keyed analogue of the
	// *InstanceLabel store above. Where the instance stores key per-CREATE
	// metadata by the 1-based per-pair CREATE index — which the read path had
	// to re-derive positionally from CSR slot order, breaking after a delete —
	// this store keys by the immutable per-edge handle allocated by
	// [Graph.AddEdgeH], so the read path resolves an edge's type by an identity
	// that survives sibling-edge deletion. An edge's PROPERTIES are the cells of
	// its adjacency slot and have no per-handle store (rmp #3137).
	//
	// See edge_handle.go and edge_handle_slot.go. It is a field of
	// [edgeInstanceStores], reached through edgeInst above.

	// anyHandleProp latches true the first time an edge PROPERTY is written,
	// through any surface, and is NEVER cleared. It exists so a reader that
	// only needs to know whether a relationship can carry any property at all
	// can answer with one atomic load — the shape rmp #2387 measured at 1.15%
	// of example 26's CPU, where the probe ran 17 009 744 times.
	//
	// Monotonicity is what makes it safe, and it is deliberately one-way:
	//   - It is set BEFORE the write rebuilds the adjacency entry, so any
	//     property that is visible to a reader was preceded, in the
	//     sequentially-consistent order Go's memory model gives atomics, by
	//     the latch store. A false observation of `false` therefore cannot
	//     hide a visible property.
	//   - It is never cleared, so a delete, an abort or a vacuum can only ever
	//     leave it conservatively true. Over-reporting costs a probe that
	//     returns nothing; under-reporting would lose a stored property, so the
	//     asymmetry is chosen on purpose.
	// Every writer of the columnar block latches it: the per-pair write
	// (edge_property.go), its bulk restore, the by-handle write and the
	// per-source slot restore (edge_handle_slot.go), and the fused
	// property-carrying append. See [Graph.AnyEdgeHandlePropertyEverWritten].
	anyHandleProp atomic.Bool
	// handleTypeMapUsed latches, never to be cleared, before the first write
	// to the per-handle relationship-type map ([Graph.handleTypesInMap],
	// rmp #3305).
	handleTypeMapUsed atomic.Bool

	// tombstones records NodeIDs that have been removed by RemoveNode.
	// The underlying Mapper cannot release the index slot (NodeID stability
	// is a hard contract), so removal is observable only via this set:
	// every logical read path (LiveOrder, IsTombstoned, and every
	// TombstonedIDs consumer) must filter tombstoned ids. A tombstone is
	// cleared by revive (re-materialising the node), so the set holds
	// exactly the currently-removed ids.
	//
	// The set is published through an atomic.Pointer to an IMMUTABLE
	// roaring64.Bitmap so readers are fully lock-free: IsTombstoned,
	// LiveOrder, TombstonedIDs and every introspection consumer load the
	// pointer once (a nil pointer means no tombstone) and do read-only
	// Contains/iteration with no synchronisation — a per-node MATCH (n)
	// scan no longer bounces a shared reader-count cache line across cores
	// (rmp #2039). Mutators (RemoveNode, revive, RestoreTombstones) hold
	// tombstoneMu, CLONE the current bitmap, mutate the private clone, and
	// atomic.Store the new pointer — copy-on-write. The clone cost is
	// O(tombstones) and paid only on the rare delete/revive, never on a
	// read. A concurrent reader, which loads the pointer once, therefore
	// observes either the pre- or the post-mutation set, never a torn state; the clone
	// deep-copies (copyOnWrite is never enabled), so mutating it cannot
	// race a reader still holding the previously published bitmap.
	tombstoneMu sync.Mutex
	tombstones  atomic.Pointer[roaring64.Bitmap]
	// tombstoneActive mirrors the tombstone-set cardinality as a lock-free
	// gate. AddNode is a hot path; on the overwhelmingly common case of a
	// graph that has never deleted a node this lets AddNode (and every read
	// path) skip the pointer load and the mapper lookup entirely. It is
	// mutated only under tombstoneMu, in lock-step with the published
	// bitmap, so it always equals the bitmap's cardinality.
	tombstoneActive atomic.Int64

	// edgeLabelOverflowActive mirrors the total number of overflow labels held
	// across every [edgeLabelShard] as a lock-free gate, exactly as
	// tombstoneActive gates the tombstone set.
	//
	// It exists for [Graph.slotCarriesType], which resolves a relationship type
	// once PER SLOT of a walked adjacency entry. A pair's overflow list is the
	// one part of its type state that is not per-slot addressable (see
	// [edgeLabelShard]), so a slot whose own column entry does not carry the
	// wanted type must still consult it — and doing so unconditionally would take
	// the pair's shard read lock on every non-matching slot of every typed degree
	// walk. Overflow is populated only by a [Graph.SetEdgeLabel] that found no
	// free slot to place the type in, which no Cypher-built graph and no
	// single-type graph ever reaches, so this counter is 0 for essentially every
	// graph and one atomic load replaces the lock.
	//
	// It is mutated only under the owning shard's write lock, in lock-step with
	// the overflow map itself. It is therefore exact, and a reader that observes
	// 0 is observing a state in which no overflow label existed.
	edgeLabelOverflowActive atomic.Int64

	// constraintCount DERIVES the cypher engine's schema-constraint count, rather
	// than mirroring it. The checkpointer reads it (via HasConstraints) to decide
	// whether a snapshot must carry constraints.bin before the WAL prefix that
	// first declared the constraints can be truncated; without it an embedder
	// that forgets checkpoint.WithConstraintSpecs would silently lose every
	// schema constraint on the next reopen (#1464).
	//
	// DERIVED, NOT MAINTAINED, and that is this gate's ordering basis (rmp #2303,
	// audit finding on the constraintActive/indexActive gates). It used to be an
	// atomic.Int64 that Engine.syncConstraintCount STORED the registry's count
	// into, documented as correct because the engine held its single-writer lock.
	// A store of a separately-read count is a lost update waiting for a second
	// writer: A reads 1, B reads 2 and stores 2, A stores 1, and the gate
	// UNDER-REPORTS. Under-reporting is the dangerous direction — the checkpointer
	// then truncates the WAL prefix holding a CREATE CONSTRAINT and the constraint
	// is silently gone on reopen, which is exactly #1464.
	//
	// A function call cannot be stale: it reads the registry at the instant the
	// question is asked, so there is no window and no ordering requirement at all.
	// Nil when no engine is attached, in which case only the store-direct count
	// answers. Set once by [Graph.SetConstraintCountSource] at wiring time.
	constraintCount atomic.Pointer[func() int64]

	// indexCount DERIVES the cypher engine's secondary-index-definition count, the
	// exact index analogue of constraintCount above and derived for the same
	// reason. The engine's CREATE INDEX commits via Tx.CommitWALOnly, which
	// appends the WAL frame but does NOT replay it through the store apply path,
	// so the store-direct storeIndexActive counter never sees an engine index. The
	// checkpointer's phase-3 self-sufficiency re-check therefore consults
	// HasIndexes, which ORs this derived count with the store-direct one, so a
	// CREATE INDEX committed during the lock-free snapshot-write window is caught
	// and the WAL prefix holding it is retained (#1755).
	//
	// Nil when no engine is attached. Set once by [Graph.SetIndexCountSource].
	indexCount atomic.Pointer[func() int64]

	// storeConstraints tracks the schema constraints declared through the
	// txn.Store-direct API (txn.Tx.CreateConstraint / DropConstraint) for an
	// embedder that does NOT drive the graph through the cypher engine and so
	// never calls SetActiveConstraintCount. It is keyed by (kind, label,
	// property) — the same identity recovery dedups on — so re-declaring the
	// same constraint is idempotent and a drop removes exactly one slot. The
	// store-layer checkpoint fail-safe (Graph.HasConstraints) consults its
	// count via storeConstraintActive so a store-direct constraint is never
	// silently dropped by a WAL-truncating checkpoint (#1756). It is a separate
	// source from constraintActive so an embedder that mixes the engine and the
	// store on one graph cannot corrupt either counter.
	storeConstraintMu     sync.Mutex
	storeConstraints      map[storeConstraintKey]string
	storeConstraintActive atomic.Int64

	// storeIndexes tracks the secondary indexes declared through the
	// txn.Store-direct API (txn.Tx.CreateIndex / DropIndex) for an embedder
	// that does NOT drive the graph through the cypher engine and so never goes
	// through Engine.registerRecoveredIndexes. It is keyed by index NAME — the
	// index identity recovery dedups on (indexSet.byName, last-writer-wins) — so
	// re-declaring the same index is idempotent and a drop removes exactly one
	// slot. The store-layer checkpoint fail-safe (Graph.HasIndexes) consults its
	// count via storeIndexActive so a store-direct index definition is never
	// silently dropped by a WAL-truncating checkpoint (#1755). It is a separate
	// source from the cypher engine's own index-def registry so an embedder that
	// mixes the engine and the store on one graph cannot corrupt either count.
	storeIndexMu     sync.Mutex
	storeIndexes     map[string]struct{}
	storeIndexActive atomic.Int64

	// nodesAddedCount / nodesRemovedCount / edgesAddedCount /
	// edgesRemovedCount track per-direction counters used by the TCK
	// side-effect comparator. Net Order() / Size() can't distinguish a
	// CREATE+DELETE from a no-op, so the comparator needs the explicit
	// addition and removal counts.
	nodesAddedCount   atomic.Uint64
	nodesRemovedCount atomic.Uint64
	edgesAddedCount   atomic.Uint64
	edgesRemovedCount atomic.Uint64

	// topoGeneration is a dedicated, purely monotonic counter — bumped by
	// exactly 1 on every edge addition, removal, or undo of either (never
	// decremented), whether driven through the Cypher engine's write
	// adapters/undo log ([Graph.IncrEdgesAdded] and siblings) or through a
	// direct [store/txn.Tx] write with no Cypher statement in the loop
	// ([Graph.BumpTopoGeneration]) — that a caller can use to tell "has
	// anything that could change a CSR-position-keyed structure happened
	// since I last built it" with a single equality check (rmp #1871). It is
	// deliberately NOT the same counters as edgesAddedCount/edgesRemovedCount
	// above (which exist for the TCK side-effect comparator, a Cypher-
	// statement-scoped concern that could change independently in the
	// future, and that a store-direct write was never part of in the first
	// place) and deliberately NOT a net/live
	// count such as Size() (two independent accumulators that only ever
	// increase can't produce a false-unchanged reading across an add and an
	// unrelated remove, but a net count can: add X, later remove an
	// unrelated pre-existing Y, and the net count returns to its original
	// value even though every CSR position from Y's old slot onward has
	// shifted).
	//
	// Interning a fresh node does NOT bump this: its CSR range is appended after
	// every existing range, so it shifts no existing edge's position. TOMBSTONING
	// does bump it (RemoveNode, revive, RestoreTombstones), because
	// csr.BuildFromAdjListLive omits the arcs incident to a tombstoned node, so the
	// LIVE topology a cache is derived from has changed even when no edge was
	// touched (rmp #2143).
	topoGeneration atomic.Uint64

	idxMgr    atomicIndexManager
	validator atomicValidator

	// visMu is the SCHEMA barrier. It began as the transaction-visibility
	// barrier (audit gap F3, docs/isolation-design.md) and has been narrowed
	// twice; what it protects now is the catalog, not visibility.
	//
	//   - rmp #2290 took it off the read path. [Engine.Run] does not acquire it;
	//     a read gets its consistency from an MVCC snapshot.
	//   - rmp #2320 took the ORDINARY WRITE path off its exclusive side. An
	//     autocommit statement and the durable store's apply run under
	//     [Graph.ApplyVersioned], which holds this SHARED, so writers no longer
	//     exclude one another; atomic visibility comes from the transaction's
	//     shared commit record instead (see ApplyVersioned for the substitution
	//     and the prior art). rmp #2304 made the same flip first and had to revert
	//     it, because the writes did not yet CARRY their transaction.
	//
	// Who still holds it EXCLUSIVELY, and why each genuinely needs to:
	//
	//   - index and constraint registration ([Graph.ApplyAtomically] from
	//     cypher's runCreateIndex / runCreateConstraint / runDropConstraint).
	//     The catalog is not versioned, so a reader building a plan has no
	//     snapshot to read a half-registered index pair from.
	//   - an explicit multi-statement transaction
	//     ([Graph.LockBarrier]/[Graph.UnlockBarrier], task #1412). Retiring this
	//     one is rmp #2305: holding it across client think-time is what makes an
	//     idle Bolt session stall every writer.
	//
	// The SHARED side is held by every ordinary write for its whole bracket,
	// publication included, which is precisely what makes the exclusive
	// acquisitions above wait for every in-flight write to become visible.
	// Reads take this lock in NO mode at all: rmp #2344 removed Graph.View, which
	// used to take it shared, so a read never excludes a writer and this lock is
	// now only a consistent view of what the catalog holders change. A caller that
	// needs a consistent view of DATA takes a snapshot. The checkpointer's capture
	// (store/checkpoint) is such a caller: it opens an MVCC instant under the
	// store's commit lock, paired with the WAL's durable offset (rmp #2310), and
	// does not rest on this lock. See
	// [Graph.BeginRead] for the reader side that replaced Graph.View, and
	// docs/isolation-design.md for the full division and the measurement behind it.
	//
	// # Why this is an mvcc.Gate and no longer a sync.RWMutex (rmp #2337)
	//
	// The contract is UNCHANGED — many weak (ordinary write) holders together, a
	// strong (DDL) holder excluding all of them — and only the implementation moved.
	// As a sync.RWMutex the shared acquisition was an atomic add on that mutex's ONE
	// readerCount word, so every write on every core took a coherence miss on a
	// single shared line purely to announce a NON-conflict; rmp #2203 measured that
	// shape degrading 17.6x from 1 to 10 cores. [mvcc.Gate] stripes the weak side
	// over padded per-slot counters and makes the strong flag read-mostly, so an
	// uncontended weak acquisition touches no globally shared line: 3.77 ns at 1 core
	// falling to 0.434 ns at 10, where the RWMutex rises from 3.75 ns to 89.5 ns
	// (docs/benchmarks/mvcc-weak-strong-gate-2026-08-07.md).
	//
	// WHAT IT DOES NOT BUY, STATED SO NOBODY INFERS OTHERWISE. The end-to-end effect
	// on BenchmarkWriteScaling/mem is NOT ESTABLISHED. Interleaved back-to-back arms
	// measured the swap as performance-neutral within noise, and an earlier
	// across-time comparison that appeared to show a gain was invalid — the host
	// drifts enough between runs to manufacture both a win and a regression from the
	// same code. What is established is the primitive's own scaling and the removal
	// of a shared cache line from the write path; the write-scaling CEILING is set
	// elsewhere, by the label.Index nesting of rmp #2338/#2339.
	//
	// MVCC cannot subsume this barrier: what it guards is the CATALOG, which is not
	// versioned, so a DDL has no snapshot to be made visible through. Memgraph and
	// PostgreSQL both keep the identical weak/strong split for the same reason.
	//
	// The gate is non-re-entrant in both modes, exactly as the RWMutex was, and the
	// re-entrancy guard below is unchanged — it tracks goroutine identity and never
	// depended on the primitive's type. The immutable CSR analytics path does not go
	// through these methods and stays lock-free.
	visGate mvcc.Gate

	// writeTx names the write transaction whose bracket is currently open, and
	// through it the read view the WRITE path resolves through (rmp #2299): as of
	// the instant the transaction began, plus its own uncommitted versions.
	//
	// A SLOT holding per-transaction state, not the state itself (rmp #2301): the
	// commit record, the version count, the snapshot and the conflict flag all
	// live on the [writeCtx] the bracket owns, so two writers cannot corrupt each
	// other's. Before that they were fields here and on [mvcc.WriteStamp], and
	// audit finding E3 is what a second writer did to them — see
	// graph/mvcc/stamp.go.
	//
	// The state is recycled through [Graph.writeCtxPool] so opening a bracket
	// still allocates nothing, which
	// TestBarrierGuard_ApplyAtomicallyAllocatesNothing requires.
	writeTx atomic.Pointer[writeCtx]
	// commitApply serialises the stamp-and-apply step of transactions that
	// registered a [CommitApplier] and touch a common node shard. See
	// [CommitApplier] and [Graph.commitAndApply]. Allocated on the first such
	// commit ([Graph.commitApplyTable]): a graph with no index never registers
	// an applier, and the table is 13 KB of its fixed cost otherwise (rmp #3168).
	commitApply atomic.Pointer[[commitApplyShards]commitApplyShard]
	// commitApplySnaps recycles the snapshot of a [CommitApplier] that holds no
	// shard lock, and so owns no shard's snapshot. See [Graph.commitAndApply].
	commitApplySnaps sync.Pool
	// writeCtxFree caches ONE finished [writeCtx] for the next bracket to reuse,
	// so per-transaction state costs no allocation in steady state. See
	// [Graph.acquireWriteCtx] for why one slot and not a sync.Pool, with the
	// measurement that settled it.
	writeCtxFree atomic.Pointer[writeCtx]
	// implicitCtx recycles the per-transaction state of the IMPLICIT
	// transactions direct writes run as ([Graph.direct], rmp #2947). A
	// sync.Pool rather than the one-slot cache above: direct writers run
	// concurrently by design, and a single slot would make every contended
	// direct write allocate its state. It emits no utilisation counter:
	// get/put counters cost +2.4 % on BenchmarkDirectWriteUncontended
	// (rmp #3183).
	implicitCtx sync.Pool
	// txWait holds every in-flight bounded transaction and the FIFO queue of
	// writers waiting for it to end (rmp #2965, round 5); see txwait.go.
	txWait txWaitTable

	// adjVer is the per-node adjacency write-write conflict index (rmp #2300).
	// Adjacency keeps no per-object delta chain — its only version signal is the
	// global topoGeneration below — so it cannot use the rule every other store
	// uses, and this holds the two stamps per node that replace it. See
	// [adjVersions] for the rule: an adjacency APPEND claims both endpoints and
	// conflicts with another transaction's pending or invisible append or removal
	// on either (rmp #2445), and for why the Memgraph-derived premise that appends
	// commute was retired.
	adjVer adjVersions

	// conVer is the per-node CONSTRAINT write-write conflict index (rmp #2353).
	// Every other store here versions ONE substore of a node, which is why write
	// skew across two of them could commit a state violating a declared NOT NULL
	// constraint: the label half and the property half never met. This holds one
	// stamp per node, written only for nodes an existence constraint actually
	// covers, so the node granularity every reference engine uses applies exactly
	// where the invariant needs it and nowhere else. See [constraintVersions].
	conVer constraintVersions

	// barrier enforces that no single goroutine re-enters visMu via
	// [Graph.ApplyAtomically]. visMu is not re-entrant, so a
	// nested acquisition from a goroutine already inside the barrier would
	// deadlock the engine; the guard converts that silent hang into an immediate
	// panic.
	//
	// It is enforcing only under -race or -tags gograph_debug
	// (reentrancy_enabled.go); a released binary links the zero-sized no-op in
	// reentrancy_disabled.go, which documents the mechanism, the measured cost
	// that motivated the split, and the diagnosability it trades away.
	barrier barrierGuard

	// ── MVCC write-side state (rmp #2288) ───────────────────────────────────
	//
	// Placed LAST on purpose. These fields are touched only by the write path,
	// and inserting them in the middle of the struct moved visMu and barrier
	// away from the fields the read path touches beside them — measured as
	// +3 % on BenchmarkBarrier_View, paid by a read that never reads any of
	// this.

	// mvccArmed is the single arm for the whole versioning substrate — the node
	// label and property delta chains plus the adjacency's entry chains. Set
	// once at construction, so it stays a plain field. See mvcc_write.go.
	mvccArmed bool
	// The three per-edge side stores each keep their OWN lock-free version
	// counter (rmp #2291), so a read that touches one of them is not pushed off
	// its fast path by churn in another — the same separation the node-label
	// and node-property pairs have, for the same reason. See mvcc_edge_side.go.
	edgeLabelVersionActive         atomic.Int64
	edgeHandleLabelVersionActive   atomic.Int64
	edgeInstanceLabelVersionActive atomic.Int64
	edgeInstancePropVersionActive  atomic.Int64
	// stamp NAMES the write transaction a write that carries none must resolve
	// to, SHARED with the adjacency so one transaction's labels, properties,
	// topology, relationship types and edge properties all publish with one
	// atomic store. The record is allocated lazily, so a bracket that versions
	// nothing allocates nothing.
	//
	// It holds no transaction state of its own since rmp #2301 — only the clock,
	// the slot naming the open transaction's [mvcc.TxState], and the count of
	// versions belonging to no transaction at all. See mvcc_write.go and
	// [mvcc.WriteStamp].
	stamp mvcc.WriteStamp
	// horizon tracks the start timestamps of active readers so reclamation
	// knows which versions no reader can reach. Readers register with it from
	// MVCC P4c onward; until then it is empty and the watermark is the clock,
	// which reclaims everything a completed write superseded.
	//
	// A POINTER, not a value: the horizon is 64 slots padded to a cache line
	// each, so embedding it would put 8 KiB inside every Graph.
	horizon *mvcc.Horizon
	// vac is the background vacuum's control state: the demand-started,
	// self-terminating goroutine that owns reclamation (rmp #2308). See
	// mvcc_vacuum.go.
	vac vacuumState
	// ret is the retention budget and its enforcement counters (rmp #3141). See
	// mvcc_retention.go.
	ret retentionState
	// writeCounts is the write-side MVCC telemetry: writers in flight, commits,
	// aborts and serialization conflicts by store (rmp #2312). Striped over
	// cache-line-isolated banks keyed by transaction id, so observing the commit
	// path does not contend with it; see [mvcc.WriteCounters].
	writeCounts mvcc.WriteCounters
	// chainDepth is the retained version-chain depth distribution, one histogram
	// per versioned store, filled by the reclaimer during the walk it already
	// performs (rmp #2312). Indexed by [depthStore]; see mvcc_depth.go.
	chainDepth [depthStoreCount]mvcc.DepthHist
	// reclaimDebt counts versions created since the last vacuum pass began, so
	// the vacuum is woken on a bounded amount of churn rather than on every
	// commit. See [Graph.chargeReclaimDebt].
	reclaimDebt atomic.Int64
	// Reclamation is serialised against itself by [vacuumState.sweeping], which
	// admits one sweeper. The reclaimers are mutually excluded from WRITERS by the
	// per-shard locks they and the write path both take, and safe against readers
	// by the watermark argument — but two sweeps at once would race on the same
	// chains, so exactly one runs. See mvcc_vacuum.go.
	// nodeLifeShards version node EXISTENCE — when each node was created and
	// when it was removed — so a reader knows which nodes it may see at all,
	// not merely what they contain. nodeLifeActive is the lock-free gate. See
	// mvcc_life.go.
	nodeLifeShards [propMapShards]nodeLifeShard
	nodeLifeActive atomic.Int64
	// lifeSeq orders two existence events a commit timestamp cannot separate;
	// see [lifeStamp].
	lifeSeq atomic.Uint64
	// idxDeferred holds label-index removals waiting for the watermark, so a
	// reader older than the removal still finds the entry; idxPendingActive is
	// the lock-free gate and the observable backlog. See mvcc_index.go.
	idxDeferred      deferredIdx
	idxPendingActive atomic.Int64
	// labelChurn narrows the three counters above from "is ANY node suspect" to
	// "is any node suspect FOR THIS LABEL", so a reader scanning a quiet label
	// skips the suspect gathering and the correction entirely. It is the index
	// that makes that question answerable without walking the side maps; see
	// mvcc_label_churn.go for the storage, and for the invariant that it may
	// over-count but must never under-count.
	labelChurn labelChurn
	// idxAddActive counts the versioned label writes currently between claiming
	// a label in the bag and having it in the label-index bitmap. It does two
	// jobs at once, and [Graph.setNodeLabelInfo] explains both.
	//
	// It is the lock-free GATE that keeps the window from ever being observed:
	// while it is non-zero [Graph.labelBitmapNeedsFilter] answers yes for EVERY
	// reader, snapshot or present-time, exactly as idxPendingActive does for the
	// mirror-image removal window.
	//
	// It is also the CONTENTION SIGNAL that decides whether a given write
	// applies its bitmap entry inside the shard lock or after releasing it: a
	// post-increment above one means another writer is in the same window, which
	// is the condition under which releasing first pays.
	idxAddActive atomic.Int64
}

// ApplyAtomically runs fn while holding the graph's transaction-visibility
// write lock, which excludes every other WRITER for the duration of fn.
// fn is the in-memory apply of one durable transaction; callers invoke it
// only after the transaction's WAL frames are fsynced.
//
// # fn has no transaction to write through (rmp #2947)
//
// fn takes no [WriteTx], so nothing it writes belongs to this bracket's
// transaction. Every direct mutator it calls — [Graph.AddEdge],
// [Graph.SetNodeLabel] and the rest — runs as an implicit transaction of its own
// ([ErrDirectWriteConflict] describes it). Each one commits at its own instant
// and survives the bracket. So several such writes become visible at several
// instants, and a snapshot taken between two of them sees part of the set.
// Before rmp #2947 a direct write joined the open bracket instead. The module
// cannot tell the bracket's goroutine from an unrelated one, so a write from
// another goroutine joined as well, and it was lost when the bracket aborted.
//
// SO THREAD ONE TRANSACTION when the writes must land together. Use
// [Graph.ApplyAtomicallyTx] and issue every write through [Graph.Writer] over the
// transaction it hands fn. Every write then shares one commit record and one
// commit instant. This method remains for exclusive work that writes no
// versioned data: index and constraint registration, and the checkpointer's
// capture.
//
// THREADING ONE TRANSACTION WAS NECESSARY BUT, FOR A TIME, NOT SUFFICIENT — AND
// THAT GAP IS NOW CLOSED. Removing the three-separate-instants cause left a
// residual tear: the same workload still tore in 4 runs of 100, in both pairings
// and both directions. rmp #2378 found why and fixed it in commit 509929e2:
// mvcc.Visible was re-evaluated per substructure against a MUTABLE
// CommitInfo.ts that flips at commit, so a reader straddling a commit split.
// A Snapshot now PINS the visibility verdict per commit record, and AdjList
// resolves through it instead of short-circuiting on the global versionActive
// counter. Both halves were required — the pinned verdict alone still tore 2 in
// 100 and the counter alone 3 in 100 — and together they measured ZERO IN 300
// RUNS against a pre-fix rate of 2 to 5 per 100, under the peer load that was
// the only environment able to reproduce it. Read-path cost and allocations
// were unchanged.
//
// So a caller threading ONE transaction may now rely on writes across different
// substructures, and across different label shards, becoming visible together.
// A caller that does NOT thread one transaction still cannot: the several
// distinct commit instants described above are a separate cause and are not
// affected by that fix.
//
// Exclusive-writer brackets around state that is not versioned per-write — an
// index registration, for example — are unaffected, since there is no commit
// instant to split.
//
// ApplyAtomically must not be called re-entrantly, and the mutations inside fn
// must not call [Graph.ApplyAtomically] (the RWMutex is not re-entrant, so a
// nested acquisition from this goroutine would deadlock).
//
// The invariant is CHECKED in builds made with -race or -tags gograph_debug: a
// nested call from a goroutine already inside the barrier panics with a clear
// message instead of deadlocking. The panic indicates a programmer error and is
// not recovered by this package. A released build omits the check, because
// identifying the calling goroutine costs a runtime.Stack call that measured
// 97-99% of this method and did not scale with cores; there, violating the
// invariant deadlocks silently. Build with -tags gograph_debug to diagnose a
// suspected freeze. See graph/lpg/reentrancy_disabled.go for the full rationale.
//
// The graph's
// per-shard write methods that fn calls take their own shard locks beneath
// visMu, which is safe because visMu is acquired only here and in View.
//
// Concurrent calls from DIFFERENT goroutines are unaffected: they serialise on
// visMu as before, and the guard never trips on them.
//
// # The bulk-load bracket (rmp #2395)
//
// Beyond excluding other writers, this method opens a write TRANSACTION for the
// duration of fn. With [Graph.ApplyAtomicallyTx], which opens the same bracket
// and hands fn the transaction, that is what makes it the bulk-load bracket. The
// adjacency's clone-once dedup keys on a non-zero BUILDER OWNER
// ([adjlist.AdjList.storeEntry] takes it from the write's own transaction, else
// from [adjlist.AdjList.builderOwner], which prefers the ambient transaction's
// id and falls back to the token [adjlist.AdjList.BeginCommit] mints). With an
// owner, each touched shard's slot array is cloned AT MOST ONCE and then
// mutated in place. With NO owner — a direct Go-API write outside any bracket —
// every single write clones the whole array again. A bulk load that appends
// edges one call at a time therefore pays a copy per edge, which the 2026-08-10
// profile sweep measured at 50.75% of every object allocated by
// examples/01_basic.
//
// So the ownership matters, not the window as such: this bracket also calls
// BeginCommit, but that call is redundant here and the transaction is what
// carries the dedup. BeginCommit exists for the exclusive paths that write with
// NO transaction open — single-threaded WAL replay and bulk import — which is
// why it documents a narrower single-writer contract.
//
// So a caller loading many edges should wrap the loop rather than reach for a
// different API — there is no separate bulk-import entry point on Graph, and
// none is needed. Since rmp #2947 the loop is wrapped in [Graph.ApplyAtomicallyTx]
// and writes through [Graph.Writer]; see the cautions below. Measured before
// rmp #2947 on a 5 000-node / 101 974-edge build, three
// interleaved rounds in one process, with the resulting graph verified
// byte-identical by an order-sensitive fingerprint over every out-neighbour and
// weight:
//
//	per-edge, unbracketed        86 MB   1.36M objects   69 ms
//	one ApplyAtomically          58 MB   1.06M objects   50 ms   (0.68x / 0.78x)
//	ApplyAtomically per 10k      60 MB   1.11M objects   55 ms   (0.70x / 0.81x)
//
// The bracket changes COST, never CONTENT. Chunking recovers almost all of the
// win while bounding how long the exclusive barrier is held, which is the shape
// to prefer when the load cannot lock out readers for its whole duration — a
// single bracket over a very large load blocks every other writer, and every
// snapshot-taking reader, until fn returns.
//
// TWO mechanisms produced that saving, and they were separated by measurement
// rather than assumed: forcing the adjacency's dedup off left the bracketed arm
// at 0.921x instead of 0.758x, so roughly two thirds of the objects saved were
// the per-edge slot-array clone and the remaining third is ONE shared MVCC
// commit record in place of a fresh one per write. The table above predates
// rmp #2882, which removed the first mechanism's cause: an unbracketed write
// now stores its slot in place unless a Snapshot has pinned the array, so it
// no longer clones, and the bracket's remaining saving is the commit record
// (0.911x objects on the graph/lpg/bulkload_bracket_test.go fixture).
// That test pins it against a threshold between that regime and no bracket at
// all, so losing the bracket fails the test. It now loads through Writer(tx)
// inside ApplyAtomicallyTx; the cautions below give the figures since rmp #2947.
//
// Two cautions:
//
//   - Direct writes inside this method buy ALLOCATION, not atomic visibility:
//     each is its own implicit transaction (see above). Write the load through
//     [Graph.Writer] inside [Graph.ApplyAtomicallyTx] to get both. Since
//     rmp #2947, on the graph/lpg/bulkload_bracket_test.go fixture, measured
//     over three rounds in one process: direct writes inside this method
//     allocate 0.79x the objects of the same load unbracketed, and the same load
//     through Writer(tx) inside ApplyAtomicallyTx allocates 0.66x. Both
//     brackets go through openWriteBracket.
//   - A caller writing directly against [adjlist.AdjList] rather than Graph —
//     as examples/01_basic does — has no transaction to borrow an owner from and
//     brackets with [adjlist.AdjList.BeginCommit]/EndCommit instead, honouring
//     that pair's narrower single-writer contract itself. Graph's bracket cannot
//     leak, because it closes on every path out of fn including a panic; the raw
//     pair can, which is why it spells that contract out.
//
// The equivalent bracket is why store/recovery's snapshot apply records
// 737.6 MiB -> 113.6 MiB and 147.45 ms -> 73.57 ms at 50k nodes / 500k edges
// (rmp #2170) and why WAL replay brackets itself (rmp #1526).
func (g *Graph[N, W]) ApplyAtomically(fn func() error) error {
	// Guard ordering (#1286, #1355): the re-entrancy CHECK runs before Lock so
	// a nested call panics instead of deadlocking, but the writer STAMP is
	// taken only after Lock succeeds — a writer queued on visMu must never
	// overwrite the active writer's identity, or the active writer's nested
	// View/ApplyAtomically would sail past the guard into the deadlock. The
	// clear is deferred after the deferred Unlock, so on the unwind (LIFO) the
	// stamp is removed while the lock is still held and only ever by its
	// owner.
	gid := g.barrier.checkWriter() // panics on re-entry from this goroutine
	g.visGate.StrongLock()
	g.barrier.stampWriter(gid)
	w := g.openWriteBracket()
	// ONE deferred call for the whole unwind rather than three. Each open-coded
	// defer costs about a nanosecond of bookkeeping, and adding a fourth for
	// endWrite took this bracket from 9.6 ns to 14.3 ns on an EMPTY apply —
	// most of it the defer, not the atomics. Folding the three into
	// finishWrite gets it back; see that method for the ordering the fold must
	// preserve.
	defer g.visGate.StrongUnlock()
	defer g.finishWrite(w, gid)
	if err := fn(); err != nil {
		return err
	}
	// A DOOMED BRACKET NEVER REPORTS SUCCESS (rmp #2947). fn has no transaction
	// to write through, so its direct calls are implicit transactions of their own
	// and cannot doom it, and a raw adjacency write is one too (rmp #2967); a
	// write fn makes through [Graph.AmbientWriteTx] still can, and the deferred
	// finish then aborts the whole bracket.
	return w.err()
}

// ApplyVersioned runs fn as one write transaction WITHOUT excluding other
// writers: it holds the schema barrier in SHARED mode, so concurrent
// ApplyVersioned brackets overlap and are serialised only by the per-object
// latches that guard each version-chain head (rmp #2304).
//
// This is the ordinary write path — the Cypher engine's autocommit statement and
// the durable store's in-memory apply. [Graph.ApplyAtomically] remains the
// EXCLUSIVE bracket, and what is left inside it is catalog work: index and
// constraint registration, and the checkpointer's capture. See the visMu field
// comment for the division and for the prior art it follows.
//
// # What delivers atomic visibility now that a lock does not
//
// The guarantee is unchanged and its mechanism is different. Every version fn
// creates points at ONE commit record, and [Graph.endWrite] publishes that
// record's commit timestamp with a single atomic store, so a concurrent reader
// resolving through [mvcc.Visible] observes either every version of the
// transaction or none of them — however many stores they span, and whether or
// not any other writer is mid-apply. Exclusion made the same promise by making
// the interleaving impossible; versioning makes it by making the interleaving
// unobservable. That substitution is only sound because A1-A5 and B1 landed
// first: out-of-order commit publication (rmp #2298), a writer snapshot with a
// real transaction id (#2299), per-object write-write conflict detection
// (#2300), per-transaction commit state (#2301), WAL frame contiguity (#2302)
// and a publication order for the derived structures (#2303).
//
// # What the shared hold is still for
//
// Not writers — DDL. A schema change must see a graph in which no write is
// half-applied, and it has no snapshot to read that from because the catalog it
// mutates is not versioned. Holding this shared for the whole bracket, including
// the transaction's publication, is what lets [Graph.ApplyAtomically] wait for
// every in-flight write to become visible before it registers an index or
// validates a constraint. Memgraph draws the line in the same place — an
// ordinary write takes `main_lock_` with a `std::shared_lock` and only the
// index/constraint and durability transitions take it uniquely
// (memgraph/memgraph, branch master, read 2026-08-02;
// src/storage/v2/inmemory/storage.cpp) — and PostgreSQL expresses it through the
// conflict matrix, where an ordinary write's RowExclusiveLock does not conflict
// with itself and CREATE INDEX's ShareLock does (src/backend/storage/lmgr/lock.c,
// LockConflicts).
//
// # An error from fn does not abort the transaction
//
// fn's error is returned to the caller unchanged, but it does NOT abort the
// write: every version fn created before returning is published. The
// transaction is aborted only when a write conflict dooms it or the caller
// calls [WriteTx.Abandon] inside fn. A caller that needs all-or-nothing on its
// own failure must therefore abandon the transaction, use [Graph.ApplyDurable]
// (which abandons it when apply or durable fails), or undo its own writes
// inside fn from an undo log, as the Cypher engine does. For an abandoned
// transaction that kept no undo log, the adjacency entries it wrote are
// restored by [adjlist.AdjList.WithdrawTx].
//
// fn must not call [Graph.ApplyAtomically] or ApplyVersioned: the
// hold is shared, and Go's [sync.RWMutex] prefers a queued writer, so a nested
// shared acquisition deadlocks the instant one queues. Enforced by the same
// re-entrancy guard, under -race or -tags gograph_debug.
//
// Safe for concurrent use from any number of goroutines.
//
// On a graph with a storage backend ([BackendData]) fn runs in ONE storage
// transaction that commits when fn returns nil and is rolled back — leaving
// nothing — when fn returns an error, abandons it, or panics (D565).
func (g *Graph[N, W]) ApplyVersioned(fn func(WriteTx) error) error {
	if g.bdata != nil {
		_, err := g.bApply(context.Background(), fn, nil)
		return err
	}
	// COMMIT LATENCY (rmp #2312). This bracket opens a transaction, runs fn and
	// publishes — so its duration IS the commit latency of an autocommit write
	// transaction, which is the observability mandate's "latency histogram on every
	// public blocking API" applied to the one API that commits. The cost is one
	// time.Now pair, measured in docs/benchmarks/mvcc-observability-2026-08-05.md.
	defer metrics.Time("graph.lpg.ApplyVersioned").Stop()
	// The guard's WRITER role, not its reader role: this bracket writes, and
	// what must be rejected is every nested acquisition in either mode. The
	// stamp is taken only after the lock succeeds, for the reason spelled out in
	// [Graph.ApplyAtomically].
	gid := g.barrier.checkWriter() // panics on re-entry from this goroutine
	visTok := g.visGate.WeakLockAuto()
	g.barrier.stampWriter(gid)
	// NO adjacency commit window here, unlike the exclusive bracket — see
	// [Graph.finishWriteShared] for why opening one would be a data race and why
	// the shard-clone dedup it exists to provide is preserved without it.
	w := g.beginWrite(false)
	defer g.visGate.WeakUnlock(visTok)
	defer g.finishWriteShared(w, gid)
	return fn(WriteTx{w: w})
}

// ApplyDurable runs apply as one write transaction and, while every version it
// wrote is still UNCOMMITTED, runs durable — the caller's step that makes the
// transaction durable, a WAL append and fsync — and publishes the transaction
// only when both returned nil. It is the bracket of the durable store's commit
// ([github.com/FlavioCFOliveira/GoGraph/store/txn.Tx.Commit]).
//
// # Claims before the commit record
//
// A version a transaction has written and not committed is its CLAIM on what it
// wrote: every other writer's conflict test refuses it, and every reader steps
// back over it — a snapshot read, and every direct present-state accessor
// ([Graph.GetNodeProperty], [Graph.HasNodeLabel], [adjlist.AdjList.HasEdge] and
// the rest; see [Graph.latestCommitted]) except the eagerly maintained
// tombstone, label-index and count readers. Running apply first therefore takes
// the transaction's claims on every object it will write before durable logs
// anything, so a conflict refuses
// the transaction while nothing is durable, and once durable has returned nil
// nothing can refuse it: the publication that follows tests nothing. This is the
// order PostgreSQL and InnoDB keep — row locks are taken by the statements,
// before the commit record is written and flushed — and the order the Cypher
// engine's durable path already keeps (it applies, fsyncs inside its bracket,
// then publishes).
//
// # Outcomes
//
//   - apply returned an error, or a conflict doomed the transaction: it is
//     ABORTED, every version it wrote is withdrawn, durable is not called, and
//     the error is returned.
//   - durable returned an error: the transaction is aborted the same way and
//     durable's error is returned. durable must leave no durable record behind
//     on that path.
//   - both returned nil: the transaction publishes at one instant.
//   - apply or durable panicked: the transaction is aborted and the panic
//     continues to the caller.
//
// # Waiting instead of refusing
//
// The transaction's id carries [mvcc.BoundedTxBit]: it runs no caller code
// between its first write and its end, so a direct write that meets one of its
// versions waits for it instead of being refused ([Graph.direct]). In the other
// direction, an attempt refused by another bounded transaction is aborted and
// then PARKS on that transaction's end, in arrival order, and runs again from
// the start when it is woken; one refused by an implicit transaction or by an
// aborted version that is being withdrawn reruns after the short backoff a
// direct write uses. Both stay within the same budget, so a stalled fsync times
// its waiters out with the retryable refusal. It never waits holding a lock or
// a version, so two attempts cannot wait for each other. See txwait.go
// (rmp #2965, round 5) for the queue and its properties.
//
// Writes to one object serialise across this transaction's durable step: its
// versions are claims held until it is durable. That is inherent; the queue
// decides only who goes next. A refusal by an explicit transaction, which may be
// held open across client round-trips, is returned at once, and so is the last
// refusal once the budget is spent. apply must therefore be re-runnable; durable
// runs at most once.
//
// The transaction reads the latest committed state, as an implicit transaction
// does: it replays buffered operations, so it has no earlier snapshot to be
// stale against, and it conflicts with exactly the versions no transaction has
// committed.
//
// On a graph whose versioning substrate is disarmed (tests only) there is no
// version to claim with: durable runs first and apply after it.
//
// apply and durable must not call [Graph.ApplyAtomically] or
// [Graph.ApplyVersioned], for the reason given on ApplyVersioned.
//
// # Cancellation
//
// ctx bounds the WAITS only: the call returns ctx's error, wrapping
// [context.Canceled] or [context.DeadlineExceeded], when ctx is already done on
// entry or finishes while an attempt waits for the visibility gate behind a
// strong holder (rmp #2985), is parked behind another bounded transaction, or is
// backing off. Every such return happens before an attempt runs apply, so
// the transaction is aborted, holds nothing, has not run durable, and has handed
// on any waiters it inherited. ctx does NOT interrupt a running attempt: once
// apply has run, durable is called and the attempt ends as it decides, so a
// cancellation never leaves a durable record that was not published. An
// uncancellable ctx such as [context.Background] costs nothing extra.
//
// Safe for concurrent use from any number of goroutines.
//
// On a graph with a storage backend ([BackendData]) apply runs in one storage
// transaction, durable runs after it, and the transaction commits — durably,
// through the store's own log — only when both returned nil; otherwise it is
// rolled back and leaves nothing (D565). apply runs once.
func (g *Graph[N, W]) ApplyDurable(ctx context.Context, apply func(WriteTx) error, durable func() error) error {
	defer metrics.Time("graph.lpg.ApplyDurable").Stop()
	if g.bdata != nil {
		_, err := g.bApply(ctx, apply, durable)
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("lpg: ApplyDurable: %w", err)
	}
	if !g.mvccArmed {
		if err := durable(); err != nil {
			return err
		}
		return g.ApplyVersioned(apply)
	}
	var start time.Time
	var inherited waitQueue
	woken := false
	// A fresh commit does not barge in front of a waiter a hand-off has just
	// woken (see [txWaitTable.yieldToHandoffs]).
	g.txWait.yieldToHandoffs()
	for attempt := 0; ; attempt++ {
		head, retry, err := g.applyDurableOnce(ctx, apply, durable, inherited, woken)
		inherited, woken = waitQueue{}, false // entered with the attempt, handed on by its end
		if !retry {
			return err
		}
		if attempt == 0 {
			start = time.Now()
		}
		if time.Since(start) >= directWaitBudget {
			return err
		}
		if mvcc.IsBoundedTx(head) {
			// Park on the blocking commit's end, in arrival order, holding
			// nothing: this attempt has already been aborted (see txwait.go).
			q, ok, wk, cerr := g.txWait.wait(ctx, head, start.Add(directWaitBudget))
			if cerr != nil {
				return fmt.Errorf("lpg: ApplyDurable: waiting for a conflicting commit: %w", cerr)
			}
			if !ok {
				return err
			}
			inherited, woken = q, wk
			continue
		}
		directBackoff(attempt)
		if cerr := ctx.Err(); cerr != nil {
			return fmt.Errorf("lpg: ApplyDurable: %w", cerr)
		}
	}
}

// applyDurableOnce is one attempt of [Graph.ApplyDurable]. retry reports that
// apply was refused by a version the attempt may wait out, and head names that
// version's transaction; durable did not run.
//
// The attempt is entered in [Graph.txWait] with the queue of waiters it
// inherited, for its whole lifetime, and leaves it on every exit — after its
// versions are published or withdrawn, panic included — so whoever waits on it
// is woken exactly when it can make progress.
//
// woken says a hand-off woke this attempt's caller; the token it owes is retired
// once apply has run — its claims are then taken, or it was refused — panic
// included.
//
// The shared acquisition of the visibility gate is bounded by ctx (rmp #2985): a
// strong holder — [Graph.ApplyAtomically], [Graph.ApplyAtomicallyTx], or the
// barrier [Graph.LockBarrier] holds until [Graph.UnlockBarrier], and through them
// a DDL's registration and backfill — would otherwise hold a durable commit past
// its deadline for its whole tenure. When ctx finishes first the attempt holds
// nothing and has run neither apply nor durable; it hands on the queue it
// inherited and retires the hand-off token it owes, exactly as a waiter that gives
// up does, and returns ctx's error.
func (g *Graph[N, W]) applyDurableOnce(ctx context.Context, apply func(WriteTx) error, durable func() error, inherited waitQueue, woken bool) (head uint64, retry bool, err error) {
	gid := g.barrier.checkWriter() // panics on re-entry from this goroutine
	visTok, gerr := g.visGate.WeakLockCtxAuto(ctx)
	if gerr != nil {
		g.txWait.handOff(inherited)
		if woken {
			g.txWait.handoffDone()
		}
		return 0, false, fmt.Errorf("lpg: ApplyDurable: waiting for the visibility gate: %w", gerr)
	}
	g.barrier.stampWriter(gid)
	w := g.beginBoundedWrite()
	txID := w.txID // w is recycled by finishWriteShared; the id is not
	g.txWait.enter(txID, inherited)
	defer g.txWait.leave(txID) // runs last: after the publication or the abort
	defer g.visGate.WeakUnlock(visTok)
	defer g.finishWriteShared(w, gid)
	// Abandoned until the work has succeeded, so every other exit — an error, a
	// conflict, a panic out of apply or durable — aborts.
	w.abandon = true
	if woken {
		retired := false
		defer func() {
			if !retired {
				g.txWait.handoffDone()
			}
		}()
		err = apply(WriteTx{w: w})
		retired = true
		g.txWait.handoffDone()
	} else {
		err = apply(WriteTx{w: w})
	}
	if err == nil {
		err = w.err()
	}
	if err != nil {
		var c *mvcc.Conflict
		if errors.As(err, &c) && implicitBlocker(c.HeadTS) {
			return c.HeadTS, true, err
		}
		return 0, false, err
	}
	if derr := durable(); derr != nil {
		return 0, false, derr
	}
	w.abandon = false
	return 0, false, nil
}

// beginBoundedWrite is [Graph.beginWrite] for a bounded transaction
// ([mvcc.BoundedTxBit]): never published on the ambient slot, its id carries the
// bit, and it reads the latest committed state, as [Graph.acquireImplicit]'s
// transaction does. Its horizon slot holds the instant it began, as every write
// bracket's does. The substrate must be armed.
func (g *Graph[N, W]) beginBoundedWrite() *writeCtx {
	slot := g.horizon.EnterHolding()
	g.horizon.Publish(slot, g.mvccClock.ReadTS())
	txID := g.mvccClock.NextBoundedTxID()
	w := g.acquireWriteCtx(implicitStartTS, txID)
	w.snap.slot = slot
	g.writeCounts.BeginWriter(txID)
	return w
}

// ApplyVersionedCtx is [Graph.ApplyVersioned] with the barrier acquisition bounded
// by ctx. It returns ctx's error — wrapping [context.Canceled] or
// [context.DeadlineExceeded] — without running fn if ctx finishes first, in which case
// NOTHING is held and no transaction was opened.
//
// # Why a writer still needs a deadline (rmp #2306)
//
// The shared hold is uncontended against other ordinary writes, which is the point of
// rmp #2320. It is NOT uncontended against the exclusive holders: a DDL statement, and
// an explicit multi-statement transaction that holds the barrier from BEGIN to COMMIT
// across client think-time. A writer arriving behind one of those waits for its whole
// tenure.
//
// Before this, that wait ignored the caller's context entirely, and the measurement is
// the reason this exists: with one explicit transaction open, an autocommit write
// carrying a 200 ms deadline blocked for TEN MINUTES and returned only when the test
// harness killed it. Retiring [Engine.writeMu] did not fix that — it moved the same
// unbounded wait from the writer mutex onto this barrier, which is exactly the shape
// rmp #2174 fixed for [Graph.LockBarrierCtx] and left unfixed here.
//
// rmp #2305 removes the transaction-lifetime hold and with it most of the reason to
// wait at all. The bound is still owed: a DDL statement legitimately excludes writers
// for as long as it runs, and a caller with a deadline is entitled to hear about it.
//
// Safe for concurrent use from any number of goroutines.
//
// On a graph with a storage backend it is [Graph.ApplyVersioned]'s storage
// transaction, refused with ctx's error when ctx is done on entry.
func (g *Graph[N, W]) ApplyVersionedCtx(ctx context.Context, fn func(WriteTx) error) error {
	_, err := g.applyVersionedInstant(ctx, fn)
	return err
}

// BeginVersionedTx opens a write transaction that OUTLIVES a single statement, for
// a caller that runs several statements as one transaction — the Cypher engine's
// explicit transaction ([cypher.Engine.BeginTx]).
//
// # What it deliberately does NOT do — rmp #2305
//
// It takes NO LOCK. Until rmp #2305 an explicit write transaction acquired the
// schema barrier EXCLUSIVELY at BEGIN and held it until COMMIT or ROLLBACK, across
// client network round-trips and think-time. Over Bolt that meant one client which
// sent BEGIN and then stopped talking blocked EVERY other writer in the process for
// as long as its transaction stayed open. The audit called it the most consequential
// single fact in it, and the reason is structural: no MVCC engine behaves this way,
// because an open transaction is supposed to hold VERSIONS, not the engine.
//
// So the lock is not held across the transaction at all. Each statement takes the
// barrier SHARED for its own duration through [Graph.ApplyInVersionedTx], and
// between statements nothing is held.
//
// # What the transaction is, then
//
// It is the commit record. Every version the transaction's statements write is
// stamped with it, and [Graph.EndVersionedTx] publishes it ONCE — which is what
// makes a multi-statement transaction become visible at a single instant, and what
// makes a rolled-back one leave no trace. Atomicity comes from the record, not from
// exclusion; that is the whole point of doing this with MVCC.
//
// # Contract
//
// The caller MUST close the returned transaction with exactly one call to
// [Graph.EndVersionedTx], on every exit path including a panic, or its horizon slot
// stays pinned and no version it could reach is ever reclaimed. The returned value
// MUST be threaded into every write the transaction makes (via [Graph.Writer] or
// [Graph.ApplyInVersionedTx]) and never resolved from the graph's ambient slot: two
// concurrent explicit transactions overwrite that slot, and reading it would attribute
// one transaction's writes to the other (rmp #2320's defect class).
//
// Safe for concurrent use from any number of goroutines.
//
// On a graph with a storage backend ([BackendData]) it opens one storage
// transaction; a failure to open it is reported by [WriteTx.Err] and refuses
// every write through the returned value. [Graph.EndVersionedTx] commits it,
// or rolls it back when it was abandoned (D565).
func (g *Graph[N, W]) BeginVersionedTx() WriteTx {
	if g.bdata != nil {
		return WriteTx{b: g.bBegin(context.Background())}
	}
	return WriteTx{w: g.beginWrite(false)}
}

// ApplyInVersionedTx runs fn AS tx, holding the schema barrier SHARED for the
// duration of fn and nothing longer. It is the per-statement bracket of a
// multi-statement transaction opened with [Graph.BeginVersionedTx].
//
// The shared hold is what a statement genuinely needs: a catalog — the declared
// indexes and constraints, and the structures a DDL transition rebuilds — that does
// not change underneath it. It does not exclude another writer, and it must not:
// concurrent statements from different transactions overlap, and a collision
// between them is arbitrated by the version chain, not by this lock.
//
// It differs from [Graph.ApplyVersioned] in exactly one way, and it is the
// important one: ApplyVersioned opens and closes a transaction around fn, so each
// call is its own atomic unit, whereas this runs fn inside a transaction the caller
// already owns. Nothing is published when fn returns; publication happens once, in
// [Graph.EndVersionedTx].
//
// It also differs from [Graph.ApplyInsideLockedTx], which resolves the transaction
// from the graph's AMBIENT slot and is therefore only correct while a caller holds
// the barrier exclusively. This takes the transaction as a parameter for the reason
// rmp #2320 established: with concurrent writers the ambient slot names whichever
// transaction published last.
//
// The acquisition is bounded by ctx, so a caller with a deadline is not held by a
// concurrent DDL for longer than it agreed to wait (rmp #2174). When ctx finishes
// first, fn does NOT run, nothing is held, and ctx's error is returned — the
// caller's transaction remains open and usable.
//
// fn must not call [Graph.ApplyAtomically] or [Graph.ApplyVersioned]:
// the hold is shared, and Go's [sync.RWMutex] prefers a queued writer, so a nested
// shared acquisition deadlocks the instant one queues. Enforced by the re-entrancy
// guard under -race or -tags gograph_debug.
//
// Safe for concurrent use; each goroutine must pass its own transaction.
func (g *Graph[N, W]) ApplyInVersionedTx(ctx context.Context, tx WriteTx, fn func(WriteTx) error) error {
	if tx.b != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fn(tx)
	}
	gid := g.barrier.checkWriter() // panics on re-entry from this goroutine
	visTok, err := g.visGate.WeakLockCtxAuto(ctx)
	if err != nil {
		return err
	}
	g.barrier.stampWriter(gid)
	defer g.visGate.WeakUnlock(visTok)
	defer g.barrier.clearWriter(gid)
	return fn(tx)
}

// EndVersionedTx closes a transaction opened with [Graph.BeginVersionedTx]: it
// publishes the transaction's commit record — making every version its statements
// wrote visible at ONE instant — or, if the transaction was doomed, marks the record
// aborted so none of them ever becomes visible. It then returns the transaction's
// horizon slot and recycles its state.
//
// It is idempotent for the zero value and for a graph whose versioning substrate is
// disarmed, so a caller may invoke it unconditionally on its teardown path.
//
// The publish runs under a SHARED hold on the schema barrier, matching every other
// write bracket, so a commit cannot land in the middle of a DDL transition. The hold
// is uncancellable: once a transaction's statements have applied, abandoning the
// publish would leave the record neither published nor aborted, which stalls the
// contiguous commit frontier permanently.
//
// Calling it exactly once per [Graph.BeginVersionedTx] is the caller's obligation.
// Twice would return an already-returned horizon slot and corrupt the reclamation
// watermark for every other transaction; never at all pins the slot forever.
//
// On a graph with a storage backend it commits the storage transaction, or
// rolls it back when it was abandoned; a commit failure is reported by
// [WriteTx.Err] on tx afterwards, and the transaction then left nothing. A
// second call does nothing.
func (g *Graph[N, W]) EndVersionedTx(tx WriteTx) { _ = g.endVersionedTxInstant(tx) }

// endVersionedTxInstant is [Graph.EndVersionedTx] reporting the instant the
// transaction published at, or zero when it published none. It exists for [Session],
// which records that instant as its read floor (rmp #2328).
func (g *Graph[N, W]) endVersionedTxInstant(tx WriteTx) uint64 {
	if tx.b != nil {
		// A commit failure is kept on tx.b and reported by WriteTx.Err.
		ts, _ := tx.b.bEnd(context.Background(), nil)
		return ts
	}
	if tx.w == nil {
		return 0
	}
	// The PUBLISH latency of a multi-statement transaction (rmp #2312). Measured
	// after the zero-value guard so a caller that closes an absent transaction
	// unconditionally does not fill the histogram with samples of nothing.
	defer metrics.Time("graph.lpg.EndVersionedTx").Stop()
	gid := g.barrier.checkWriter()
	visTok := g.visGate.WeakLockAuto()
	g.barrier.stampWriter(gid)
	defer g.visGate.WeakUnlock(visTok)
	defer g.barrier.clearWriter(gid)
	// After endWrite, so nothing the transaction still reads is reclaimable while
	// its record publishes, and unconditionally, because a transaction that
	// versioned nothing still took a slot (rmp #2299). Deferred, so a panic out
	// of endWrite — a commit applier's — does not leak the slot and pin the
	// reclamation watermark for the life of the process (rmp #2936 audit, L2).
	defer g.releaseWriterSnapshot(tx.w)
	return g.endWrite(tx.w)
}

// openWriteBracket opens the adjacency's commit window and the transaction's
// stamping window — the two halves of "this region is one write transaction" —
// and returns the state the transaction owns.
//
// Used by the exclusive brackets only, which are the brackets that claim the
// ambient slot; see [Graph.beginWrite].
func (g *Graph[N, W]) openWriteBracket() *writeCtx {
	// Open the adjacency commit window for exactly the bracket's region so the
	// transaction's adjacency writes clone each touched shard once (then mutate
	// in place) instead of once per op (task #1526). EndCommit must run before
	// the barrier is released — it freezes the per-shard builders — so the
	// caller defers it AFTER the unlock to run BEFORE it on the LIFO unwind.
	g.adj.BeginCommit()
	// Allocate the commit record that stamps every version this apply creates,
	// on the same bracket as the adjacency window and for the same reason: this
	// region IS one write transaction. endWrite publishes it. See mvcc_write.go,
	// including why a rolled-back apply publishes too.
	return g.beginWrite(true)
}

// finishWrite is the unwind of an exclusively-held write, in the one order that
// is correct: publish the transaction's versions, freeze the adjacency's
// per-shard builders, then release the re-entrancy stamp — all with visMu still
// held, because the caller defers Unlock FIRST so it runs LAST.
//
// Publishing before the builders freeze keeps the commit record live for the
// whole window it stamped. Clearing the stamp under the lock keeps it removable
// only by its owner, which is what stops a queued writer clobbering it (#1286,
// #1355).
func (g *Graph[N, W]) finishWrite(w *writeCtx, gid int64) {
	// Deferred in reverse of the order they must run, so that a panic out of
	// endWrite — a commit applier's — still returns the horizon slot, freezes the
	// builders and clears the stamp (rmp #2936 audit, L2).
	defer g.barrier.clearWriter(gid)
	defer g.adj.EndCommit()
	// Return the writer's horizon slot after endWrite, so nothing the writer
	// still reads is reclaimable while it runs, and unconditionally, because a
	// bracket that versioned nothing still took a slot (rmp #2299).
	defer g.releaseWriterSnapshot(w)
	g.endWrite(w)
}

// finishWriteShared is [Graph.finishWrite] for the shared bracket. The order is
// identical, minus the adjacency window the shared bracket never opened.
//
// # Why the shared bracket opens no adjacency window (rmp #2304)
//
// [AdjList.BeginCommit]/[AdjList.EndCommit] maintain two PLAIN per-AdjList
// fields — a window depth and a synthetic owner token — and are documented as
// "NOT internally synchronised", licensed by the exclusive barrier the serving
// write path used to hold. Calling them from a shared bracket is a data race,
// and not a theoretical one: `go test -race ./cypher/...` reported it on
// EndCommit's depth read the first time this bracket opened a window, because
// writers overlap: the unwind of one therefore runs concurrently with the open of
// another.
//
// Removing the window costs nothing, because what the window actually bought was
// already provided by something better. Its job is to let a transaction's second
// and later writes to the SAME adjacency shard mutate that shard's private
// builder in place instead of re-cloning the slot array (task #1526, O(distinct
// shards) rather than O(ops)), and the reuse test is an owner comparison —
// [AdjList.builderOwner], which since rmp #2302 answers with the open
// TRANSACTION's id and falls back to the synthetic window token only when there
// is no transaction. A bracket published its transaction id in
// [Graph.beginWrite] before it can write anything, so the dedup keys on the
// transaction throughout, and the window token it no longer mints was the part
// that was SHARED between writers — adjlist's own note at BeginExclusiveBuild
// spells out that two concurrent writers presenting one token would reuse each
// other's unpublished builders.
//
// The exclusive bracket keeps its window: it is the path a provably-exclusive
// rebuild's reclamation sweep nests inside, and the counter that observes that
// nesting ([AdjList.NestedServingWindows]) would otherwise stop counting.
//
// # The owner is now threaded (rmp #2320)
//
// This note used to record an outstanding obligation: [adjlist.AdjList.builderOwner]
// resolved the transaction through the AMBIENT stamp slot rather than through a
// parameter, which was correct only because the eager apply of a write was still
// bounded to one writer at a time — by Engine.writeMu on a store-less engine and by
// the store's single-writer semaphore on a WAL-backed one.
//
// rmp #2320 discharged it. The adjacency's write chain takes the transaction as an
// explicit parameter ([adjlist.Writer] carries it, storeEntry consumes it), so the
// owner comes from the write itself and the ambient lookup remains only for a
// write that carries no bracket's transaction: an implicit transaction's, or a raw
// adjacency write's. Since rmp #2967 that lookup is an identity for builder reuse
// only; neither write's version nor its conflict test reads the slot. rmp #2306
// then retired writeMu and the store semaphore with no second problem attached.
func (g *Graph[N, W]) finishWriteShared(w *writeCtx, gid int64) {
	g.finishWriteSharedInstant(w, gid, nil)
}

// finishWriteSharedInstant is [Graph.finishWriteShared] with the published instant
// reported into out, for a caller that must record it (rmp #2328).
//
// The instant has to be captured HERE and not by the caller afterwards: the
// transaction's state is recycled by releaseWriterSnapshot on this same unwind, so
// by the time the bracket has returned the record is gone and the object may already
// belong to another transaction. out may be nil.
func (g *Graph[N, W]) finishWriteSharedInstant(w *writeCtx, gid int64, out *uint64) {
	// Deferred so a panic out of endWrite still returns the horizon slot and
	// clears the stamp (rmp #2936 audit, L2); they run in the order written here.
	defer g.barrier.clearWriter(gid)
	defer g.releaseWriterSnapshot(w)
	ts := g.endWrite(w)
	if out != nil {
		*out = ts
	}
}

// applyVersionedInstant is [Graph.ApplyVersionedCtx] reporting the instant the
// transaction published at, or zero when it published none.
//
// It exists for [Session], which must record that instant as its read floor. The
// exported form does not return it because a caller that is not tracking a session
// has no use for it and would have to discard it at every call site.
// The results are NAMED on purpose: the instant is filled by the deferred finish,
// which runs after the return statement has evaluated its values. Returning a local
// would return the zero it held at that moment — which is exactly the bug the first
// draft of this function had.
func (g *Graph[N, W]) applyVersionedInstant(ctx context.Context, fn func(WriteTx) error) (ts uint64, err error) {
	defer metrics.Time("graph.lpg.ApplyVersionedCtx").Stop()
	if g.bdata != nil {
		return g.bApply(ctx, fn, nil)
	}
	gid := g.barrier.checkWriter() // panics on re-entry from this goroutine
	visTok, err := g.visGate.WeakLockCtxAuto(ctx)
	if err != nil {
		return 0, err
	}
	g.barrier.stampWriter(gid)
	w := g.beginWrite(false)
	defer g.visGate.WeakUnlock(visTok)
	defer g.finishWriteSharedInstant(w, gid, &ts)
	return 0, fn(WriteTx{w: w})
}

// LockBarrier acquires the graph's transaction-visibility write lock and stamps
// the calling goroutine as the barrier holder, identical to [Graph.ApplyAtomically]
// but split into a manual acquire/release pair for callers that need to hold the
// barrier across multiple operations (e.g. an explicit multi-statement transaction
// that must block concurrent readers for its whole lifetime, task #1412).
//
// The caller MUST release the lock with exactly one paired call to
// [Graph.UnlockBarrier], even if an error or panic occurs — failing to do so
// deadlocks the engine. The typical pattern is:
//
//	g.LockBarrier()
//	defer g.UnlockBarrier()
//
// While the lock is held, any operation inside the barrier that needs to run
// under the same lock (e.g. [Engine.execUnderBarrier] called from an in-flight
// Exec) MUST use [Graph.ApplyInsideLocked] — or [Graph.ApplyInsideLockedTx] for a
// statement that writes — instead of [Graph.ApplyAtomically];
// calling ApplyAtomically from the goroutine that holds the barrier via
// LockBarrier panics (re-entrancy guard) — in a build made with -race or
// -tags gograph_debug; a released build deadlocks instead, see
// [Graph.ApplyAtomically].
//
// LockBarrier must not be called from a goroutine already inside the barrier
// (ApplyAtomically or a previous LockBarrier). Under -race or
// -tags gograph_debug it panics instead of deadlocking; a released build
// deadlocks.
// LockBarrier waits for the barrier however long it takes. Prefer
// [Graph.LockBarrierCtx], which bounds the wait by a context.
//
// On a graph with a storage backend ([BackendData]) there is no barrier to
// take: LockBarrier does nothing, [Graph.LockBarrierCtx] returns
// [ErrBackendUnsupported], [Graph.ApplyInsideLockedTx] refuses with it and
// [Graph.UnlockBarrier] does nothing. Running the bracket's writes as separate
// storage transactions would break the atomicity the bracket promises; an
// atomic batch on such a graph is [Graph.ApplyAtomicallyTx].
func (g *Graph[N, W]) LockBarrier() {
	// context.Background() never finishes, so Acquire reduces to the blocking
	// acquire this method has always performed and cannot return an error.
	_ = g.LockBarrierCtx(context.Background())
}

// LockBarrierCtx is [Graph.LockBarrier] with the acquisition bounded by ctx. It
// returns nil once the barrier is held, or ctx's error — wrapping
// [context.Canceled] or [context.DeadlineExceeded] — if ctx finishes first.
//
// On error NOTHING is held and [Graph.UnlockBarrier] must NOT be called; on nil
// the caller owns the barrier and must release it exactly once, as with
// LockBarrier.
//
// The wait exists because a DDL holds the visibility gate strongly for its whole
// scan-and-register sequence, so a writer arriving mid-DDL queues behind it.
// Before rmp #2174 that wait was unbounded from the caller's point of view: the
// round-3 audit measured Engine.BeginTx with a 50 ms deadline returning after
// 601 ms, and after 11.60 s under load, in both cases with a live transaction
// and err=nil. See [mvcc.Gate.StrongLockCtx] for how the wait is bounded and how
// an abandoned request is withdrawn. (It used to say "Graph.View readers hold the barrier's read side";
// rmp #2344 removed Graph.View and reads take no barrier at all.)
func (g *Graph[N, W]) LockBarrierCtx(ctx context.Context) error {
	if g.bdata != nil {
		return lockedBracketUnsupported("LockBarrierCtx")
	}
	gid := g.barrier.checkWriter() // panics on re-entry from this goroutine
	if err := g.visGate.StrongLockCtx(ctx); err != nil {
		return err
	}
	// The stamp records the CALLING goroutine, the logical holder: the guard
	// exists to detect same-goroutine nesting, and only the caller runs user code
	// under the barrier.
	g.barrier.stampWriter(gid)
	// Open the adjacency commit window for the whole explicit-transaction
	// lifetime; UnlockBarrier closes it. This makes the window span every
	// statement applied via ApplyInsideLocked under this barrier, so the
	// transaction's adjacency writes share the per-shard clone-once dedup
	// (task #1526). It is opened only on the success path, so a cancelled
	// acquisition leaves no window to close.
	g.adj.BeginCommit()
	// One commit record for the WHOLE explicit transaction, so every statement
	// applied under this barrier via ApplyInsideLockedTx stamps its versions with
	// it and the transaction publishes atomically. UnlockBarrier closes it.
	//
	// The returned state is NOT carried in a local here — this half of the
	// bracket returns to its caller and the other half runs later, so there is
	// nowhere to carry it. UnlockBarrier reads it back off the graph's slot,
	// which is correct for this path and only for this path: the exclusive hold
	// makes an explicit transaction the only open bracket by construction, so the
	// slot cannot name anyone else. Every path that can overlap another writer
	// carries the handle instead (rmp #2304; see [Graph.ApplyVersioned]).
	g.beginWrite(true)
	return nil
}

// UnlockBarrier releases the transaction-visibility write lock acquired via
// [Graph.LockBarrier]. It MUST be called from the same goroutine that called
// LockBarrier, and exactly once per LockBarrier call. After this call completes,
// [Graph.ApplyAtomically] may be called again from any goroutine. (It used to say
// "concurrent Graph.View readers may proceed" as well; rmp #2344 removed that
// reader, and a snapshot reader never waited on this barrier in the first place.)
func (g *Graph[N, W]) UnlockBarrier() {
	if g.bdata != nil {
		return // LockBarrier took nothing on a storage-backed graph
	}
	gid := g.barrier.currentGID()
	// The transaction this barrier opened, read back off the slot the exclusive
	// hold makes unambiguous; see the note in [Graph.LockBarrierCtx].
	w := g.writeTx.Load()
	// Publish the transaction's versions while the barrier is still held, so
	// its commit instant is exactly where it has always been. Before EndCommit
	// so the record is live for the whole window it stamped.
	g.endWrite(w)
	// Return the writer's horizon slot. After endWrite, so nothing it reads is
	// reclaimable while it still runs, and unconditionally, because a bracket
	// that versioned nothing still took a slot.
	g.releaseWriterSnapshot(w)
	// Close the adjacency commit window while visMu is still held (freezes the
	// per-shard builders), matching the BeginCommit in LockBarrier, before
	// releasing the barrier.
	g.adj.EndCommit()
	g.barrier.clearWriter(gid)
	g.visGate.StrongUnlock()
}

// ApplyInsideLocked is the barrier-already-held variant of [Graph.ApplyAtomically].
// It runs fn directly without acquiring or releasing visMu — the caller MUST already
// hold the barrier via [Graph.LockBarrier]. The re-entrancy guard is NOT re-checked
// (the caller's stamp stays in effect) and the lock is NOT released afterward.
//
// This method exists solely to satisfy callers that hold the barrier for the
// lifetime of an explicit transaction (task #1412) and need to run a sub-operation
// (e.g. one Exec statement) under the same already-held lock. Calling this
// method without first calling LockBarrier yields undefined behaviour.
//
// fn has no transaction to write through, so a direct mutator it calls is an
// implicit transaction of its own and not part of the barrier's transaction
// (rmp #2947). A statement whose writes belong to that transaction uses
// [Graph.ApplyInsideLockedTx] and writes through [Graph.Writer].
func (g *Graph[N, W]) ApplyInsideLocked(fn func() error) error {
	return fn()
}

// ApplyAtomicallyTx is [Graph.ApplyAtomically] for a caller that needs the
// transaction handle its bracket opened — the same exclusive bracket, with the
// handle passed in rather than left to be looked up.
//
// It is THE exclusive bracket for writes (rmp #2947): fn writes through
// [Graph.Writer] over the transaction it is handed, so every write shares one
// commit record, becomes visible at one instant, and is withdrawn whole if the
// bracket is doomed. A direct mutator called inside fn is NOT part of the
// bracket: it is an implicit transaction of its own, and the bracket's own
// uncommitted writes refuse it with [ErrDirectWriteConflict].
//
// It also lets the Cypher engine thread one shape of apply function over
// both the exclusive and the shared bracket ([Graph.ApplyVersioned]) and over
// [Graph.ApplyInsideLockedTx], instead of resolving the writer's transaction off
// the graph in three different places.
//
// On a graph with a storage backend ([BackendData]) fn runs in one storage
// transaction, committed when fn returns nil and rolled back — leaving
// nothing — otherwise (D565); the in-memory barrier is not taken.
func (g *Graph[N, W]) ApplyAtomicallyTx(fn func(WriteTx) error) error {
	if g.bdata != nil {
		_, err := g.bApply(context.Background(), fn, nil)
		return err
	}
	gid := g.barrier.checkWriter() // panics on re-entry from this goroutine
	g.visGate.StrongLock()
	g.barrier.stampWriter(gid)
	w := g.openWriteBracket()
	defer g.visGate.StrongUnlock()
	defer g.finishWrite(w, gid)
	if err := fn(WriteTx{w: w}); err != nil {
		return err
	}
	// A doomed bracket never reports success; see [Graph.ApplyAtomically].
	return w.err()
}

// ApplyInsideLockedTx is [Graph.ApplyInsideLocked] with the enclosing
// transaction's handle. It opens NO transaction of its own — the statement must
// share the record the enclosing [Graph.LockBarrier] opened, or the explicit
// transaction is not atomically visible — and takes the handle off the graph's
// slot, which the exclusive hold makes unambiguous (see [Graph.AmbientWriteTx]).
//
// Calling it without holding the barrier via LockBarrier yields undefined
// behaviour, exactly as with ApplyInsideLocked.
//
// On a graph with a storage backend it runs nothing and returns
// [ErrBackendUnsupported] (see [Graph.LockBarrier]).
func (g *Graph[N, W]) ApplyInsideLockedTx(fn func(WriteTx) error) error {
	if g.bdata != nil {
		return lockedBracketUnsupported("ApplyInsideLockedTx")
	}
	return fn(g.AmbientWriteTx())
}

// lockedBracketUnsupported is the refusal of the explicit-transaction barrier
// bracket on a graph with a storage backend.
func lockedBracketUnsupported(op string) error {
	return fmt.Errorf("%w: %s: the barrier bracket would run each write as its own storage transaction; use ApplyAtomicallyTx", ErrBackendUnsupported, op)
}

// Graph.View was REMOVED in rmp #2344.
//
// It ran fn while holding the graph's visibility barrier in READ mode, and it was
// the last pre-MVCC read barrier in the module. Nothing needs it: a caller that
// needs a consistent view of DATA takes a SNAPSHOT ([Graph.BeginRead] plus
// [Graph.ReadAt], paired with [Graph.EndRead]), and a caller that needs a
// consistent view of the CATALOG is covered by the engine's schema gate, which is
// strictly stronger — a DDL holds it exclusively while an ordinary write holds it
// shared, whereas View shared the barrier WITH ordinary writes and therefore
// excluded nothing at all.
//
// That last point is why keeping it was not harmless. Since rmp #2320 an ordinary
// write holds the visibility barrier SHARED, so a View reader using unversioned
// accessors read the newest stored value — another transaction's uncommitted work
// included. Measured on this build: 7040 partial-transaction observations from a
// View reader against ZERO from a snapshot reader over 6 488 034 reads. The method
// looked like an isolation primitive and provided no isolation.
//
// Removing it also retires the READER half of the re-entrancy guard, which had no
// other caller: see [barrierGuard]. The WRITER half stays, because
// [Graph.ApplyAtomically] still nests fatally.

// SetValidator installs v as the runtime schema validator for this graph.
// Once set, every call to [Graph.SetNodeProperty] and [Graph.SetEdgeProperty]
// will invoke v.Validate before applying the write; a non-nil error from
// Validate causes the write to be rejected and the error returned to the
// caller.
//
// When v also implements [NodeValidator] (as *schema.Schema does), whole-node
// invariants such as required-property existence are enforced separately, at
// the node-finalisation boundary, via [Graph.ValidateNode]. Per-property
// typing is enforced eagerly here at each [Graph.SetNodeProperty]; existence
// cannot be, because a node acquires its properties one mutation at a time and
// is not complete until finalised.
//
// Pass nil to remove any previously installed validator.
//
// SetValidator is safe for concurrent use.
func (g *Graph[N, W]) SetValidator(v SchemaValidator) { g.validator.store(v) }

// ValidateProperty runs the installed [SchemaValidator] against one property
// value WITHOUT writing anything, returning nil when no validator is installed.
//
// It exists so a caller that BUFFERS a write can reject it before the write
// becomes durable. The graph's own setters validate at the mutation point,
// which is the right place for them — but a write-ahead log is appended and
// fsynced BEFORE it is applied, so on that path the mutation point is already
// too late: the refused value is durable by the time the validator sees it, and
// a replay that installs no validator materialises it (rmp #2602).
//
// [store/txn.Tx] calls this at buffer time for exactly that reason, which also
// makes it agree with the Cypher write path, where walMutatorAdapter has always
// validated before buffering its WAL op.
//
// ValidateProperty is safe for concurrent use.
func (g *Graph[N, W]) ValidateProperty(propKey string, value PropertyValue) error {
	v := g.validator.load()
	if v == nil {
		return nil
	}
	return v.Validate(propKey, value)
}

// ValidateNode enforces the installed validator's whole-node invariants
// against the current, complete label and property set of the node interned
// under n. It is the node-finalisation hook: a caller building a node (one
// [Graph.AddNode], then any number of [Graph.SetNodeLabel] and
// [Graph.SetNodeProperty] calls) invokes ValidateNode once the node is fully
// populated to reject it when it violates a required-property/existence
// constraint that the per-value [Graph.SetNodeProperty] check cannot detect.
//
// Enforcement is deliberately split from the mutation point. Per-property
// typing is checked eagerly inside [Graph.SetNodeProperty] because a single
// value can be judged in isolation; required-property existence cannot, since
// a legitimate node receives its label before the property that the label
// requires (for example CREATE (:User {email:'a@b'}) sets the User label
// before the email property). Validating existence at the mutation point would
// reject such a node mid-construction, so existence is enforced here instead,
// once the node is finalised.
//
// ValidateNode returns nil when no validator is installed, when the installed
// validator does not implement [NodeValidator], or when the node satisfies
// every whole-node invariant. It does not mutate the graph; on a non-nil
// return the caller is responsible for rolling back or discarding the
// half-built node.
//
// ValidateNode is safe for concurrent use, under the same per-operation
// snapshot contract as [Graph.NodeLabels] and [Graph.NodeProperties]: it reads
// a consistent label set and a consistent property bag, but a writer mutating
// the same node concurrently may change the node between the two reads. Build
// a node to completion before finalising it.
func (g *Graph[N, W]) ValidateNode(n N) error {
	v := g.validator.load()
	if v == nil {
		return nil
	}
	nv, ok := v.(NodeValidator)
	if !ok {
		return nil
	}
	if g.bdata != nil {
		// A storage-backed graph: the node lives in the store, not in the
		// in-memory mapper (which would answer "never interned" and skip the
		// check). An absent node reads as no labels and no properties, which
		// requires nothing (3476 FINDING: ValidateNode on a paged graph
		// reported every node clean).
		ctx := context.Background()
		labels, err := g.NodeLabelsCtx(ctx, n)
		if err != nil {
			return err
		}
		props, err := g.NodePropertiesCtx(ctx, n)
		if err != nil {
			return err
		}
		if props == nil {
			props = map[string]PropertyValue{}
		}
		return nv.ValidateNode(labels, props)
	}
	id, ok := g.adj.Mapper().Lookup(n)
	if !ok {
		// n was never interned: there is no node to validate. A caller
		// finalising a node it built always has it interned (AddNode/Set*
		// intern it), so this is the benign "nothing to check" case.
		return nil
	}
	labels := g.NodeLabelsByID(id)
	props := g.NodePropertiesByID(id)
	if props == nil {
		// NodePropertiesByID returns nil for a node with no recorded
		// properties; NodeValidator expects a (possibly empty) map so a
		// required-property check reports the property as missing rather than
		// dereferencing nil.
		props = map[string]PropertyValue{}
	}
	return nv.ValidateNode(labels, props)
}

// nodePropShardFor returns the shard responsible for NodeID id.
func (g *Graph[N, W]) nodePropShardFor(id graph.NodeID) *nodePropShard {
	return &g.nodePropShards[uint64(id)&(propMapShards-1)]
}

// nodeLabelShardFor returns the label shard responsible for NodeID id.
func (g *Graph[N, W]) nodeLabelShardFor(id graph.NodeID) *nodeLabelShard {
	return &g.nodeLabelShards[uint64(id)&(propMapShards-1)]
}

// edgeLabelShardFor returns the label shard responsible for the
// edgeKey k. Keyed on the src endpoint so the shard alignment
// matches [edgePropShardFor].
func (g *Graph[N, W]) edgeLabelShardFor(k edgeKey) *edgeLabelShard {
	return &g.edgeLabelShards[uint64(k.src)&(propMapShards-1)]
}

// EncodeSlotLabel maps a [LabelID] to its on-slot encoding. The adjacency
// label column reserves 0 for "no label", so the stored value is lid+1. The
// id space is uint32; the +1 bias forbids only the single id math.MaxUint32,
// which would require 2^32 distinct relationship-type names to ever reach.
//
// It is exported because the query layer's slot-aligned relationship-type column
// (rmp #2251) speaks this same encoding rather than inventing a private
// dictionary: the two describe the same arcs, so a divergence between their code
// spaces would be a silent mistyping waiting to happen.
func EncodeSlotLabel(lid LabelID) uint32 { return uint32(lid) + 1 }

// encodeSlotLabel is [EncodeSlotLabel] under the name this package's own call
// sites have always used.
func encodeSlotLabel(lid LabelID) uint32 { return EncodeSlotLabel(lid) }

// decodeSlotLabel is the inverse of [encodeSlotLabel]. The second return is
// false for the 0 ("no label") sentinel.
//
// It decodes the COLUMN half of a cell (rmp #3305): a cell that carries only the
// slot's instance type ([adjlist.LabelInstanceBit] without
// [adjlist.LabelColumnBit]) has no column label, so every column reader — the
// pair unions, the overflow precedence, labels.bin — sees what it saw when the
// instance type lived in the per-handle map.
func decodeSlotLabel(v uint32) (LabelID, bool) {
	v = adjlist.LabelColumnValue(v)
	if v == 0 {
		return 0, false
	}
	return LabelID(v - 1), true
}

// slotLabelsForPair scans src's adjacency label column and invokes fn for the
// decoded label of every slot whose neighbour is dstID and that carries a
// label. fn may be called more than once with the SAME id when parallel edges
// happen to share a relationship type; callers that enumerate distinct labels
// must deduplicate. This reads the lock-free adjacency snapshot and takes no
// lock; it is safe for concurrent use.
func (g *Graph[N, W]) slotLabelsForPair(srcID, dstID graph.NodeID, snap *Snapshot, fn func(LabelID)) {
	// ONE entry, so the neighbour and label columns are the same version. The
	// previous form loaded them separately and bounded the scan by the shorter
	// of the two lengths, which kept the index in range but did not make the
	// columns agree; a snapshot read has to.
	//
	// It asks for exactly these two columns rather than the whole
	// [adjlist.EntryView]: copying the five-field view's discarded slice
	// headers measured 21.7 ns per call here, over half of the entire
	// EdgeLabelsByID read.
	nbs, labs := g.entrySlotLabels(srcID, snap)
	if labs == nil {
		return
	}
	n := len(nbs)
	if len(labs) < n {
		n = len(labs)
	}
	for i := 0; i < n; i++ {
		if nbs[i] != dstID {
			continue
		}
		if lid, ok := decodeSlotLabel(labs[i]); ok {
			fn(lid)
		}
	}
}

// entrySlotLabels resolves a node's neighbour and per-slot label columns from
// ONE entry, either as of snap or as they currently stand.
func (g *Graph[N, W]) entrySlotLabels(id graph.NodeID, snap *Snapshot) ([]graph.NodeID, []uint32) {
	startTS, txID, walk := snapshotTimes(snap)
	if !walk {
		return g.adj.LoadEntrySlotLabels(id)
	}
	return g.adj.EntrySlotLabelsAsOf(id, startTS, txID)
}

// propKeys returns the property-key registry.
func (g *Graph[N, W]) propKeys() *PropertyKeyRegistry { return g.pkeys }

// PropertyKeys returns the property-key registry.
func (g *Graph[N, W]) PropertyKeys() *PropertyKeyRegistry { return g.pkeys }

// New returns a fresh LPG built on top of a new [adjlist.AdjList]
// configured by cfg.
func New[N comparable, W any](cfg adjlist.Config) *Graph[N, W] {
	g := &Graph[N, W]{
		adj:     adjlist.New[N, W](cfg),
		reg:     NewLabelRegistry(),
		pkeys:   NewPropertyKeyRegistry(),
		nodeIdx: label.NewIndex(),
		edgeIdx: label.NewIndex(),
		horizon: &mvcc.Horizon{},
	}
	// Every per-shard map — node labels, node properties, the edge-label
	// overflow, the CREATE-call counters — stays nil until its shard takes its
	// first write, under the shard's write lock ([nodeLabelShard.setBag],
	// [nodePropShard.setBag], [Graph.IncEdgeCreateCount]). A nil map reads as
	// empty, so readers need no change. Eager, the three maps cost 256 headers
	// each, about 36 KB of an empty graph's fixed cost (rmp #3168).
	//
	// Edge properties need no per-shard map: they are carried in the adjacency
	// entries' columnar aux blocks, allocated lazily on the first SetEdgeProperty.
	// Register the aux-column factory the fused property-carrying append path
	// (AddEdgeLabeledWithProperty) uses to build a node's FIRST edge-property
	// block: adjlist cannot construct the opaque columnar block itself, so it
	// calls back through this factory. See edge_property_column.go
	// (newEdgePropColsWithValue) and edge_property.go (AddEdgeLabeledWithProperty).
	g.adj.SetAuxFactory(newEdgePropColsAux)
	g.barrier.init()
	// The vacuum's channels. The goroutine itself is NOT started here: it is
	// demand-started by the first write whose debt is due, and it terminates on
	// its own, so a graph that is only read never spawns one. See
	// mvcc_vacuum.go.
	g.vac.init()
	// MVCC is ARMED by default (rmp #2288). Every store a read touches carries
	// version chains, every write allocates one shared commit record for them,
	// and the reclamation driver keeps the memory bounded. Turn it off with
	// There is no way to disarm it: MVCC is the module's only concurrency control
	// (rmp #2311). A same-process A/B for measurement goes through the unexported
	// [Graph.disarmMVCCForTest] seam.
	g.armMVCC()
	return g
}

// AdjList returns the underlying adjacency-list backend.
//
// A write made directly on it carries no transaction of the graph's: it is its
// own single-operation transaction, committed the instant it is made, and never
// part of an open bracket's transaction, even inside [Graph.ApplyAtomically] or
// under [Graph.LockBarrierCtx] (rmp #2967). It returns a [*mvcc.Conflict], and
// changes nothing, while another transaction holds an uncommitted write on an
// adjacency entry it would replace; the refusal is retryable. It updates the
// adjacency only — no label, property, index or constraint store — so a write
// that must keep those consistent goes through the graph's own mutators or
// [Graph.Writer]. See [adjlist.AdjList.SetWriteStamp].
func (g *Graph[N, W]) AdjList() *adjlist.AdjList[N, W] { return g.adj }

// Config returns the [adjlist.Config] the graph was constructed with.
// It delegates to the underlying [adjlist.AdjList.Config]; the
// configuration is fixed at [New] and never mutated, so Config is safe
// to call concurrently with any other operation and always returns the
// same value for the lifetime of the graph. The snapshot writer reads
// it to persist the weightless shape into the manifest.
func (g *Graph[N, W]) Config() adjlist.Config { return g.adj.Config() }

// Registry returns the underlying label registry.
func (g *Graph[N, W]) Registry() *LabelRegistry { return g.reg }

// NodeIndex returns the label index over nodes.
//
// It is a STORED-state primitive: it reflects every uncommitted write, because
// it is an eagerly maintained structure with no versioned form. It is not one
// of the committed-only present-state readers (rmp #2965, round 6); see
// docs/design-write-conflict-detection.md.
func (g *Graph[N, W]) NodeIndex() *label.Index { return g.nodeIdx }

// EdgeIndex returns the label index over edges. Edge bitmaps are
// keyed by the source NodeID; this is suitable for label-filtered
// out-neighbour scans but not for direct edge enumeration.
func (g *Graph[N, W]) EdgeIndex() *label.Index { return g.edgeIdx }

// IndexManager returns the manager of secondary indexes attached to
// this graph, or nil when no manager has been set. Callers that need
// snapshot-durable indexes must register them via [index.Manager.CreateIndex]
// on a manager set via [Graph.SetIndexManager].
//
// IndexManager is safe for concurrent use; the pointer is loaded with
// sequential consistency.
func (g *Graph[N, W]) IndexManager() *index.Manager { return g.idxMgr.load() }

// SetIndexManager installs m as the manager of secondary indexes on
// this graph. Passing nil detaches the current manager. The Graph
// retains a borrowed reference to m; the caller owns m's lifetime.
//
// SetIndexManager is safe for concurrent use; the pointer is stored
// with sequential consistency. Goroutines that call [Graph.IndexManager]
// after this store returns will observe m (or a later value).
//
// It also gives m the graph's visible commit frontier as its frontier source
// ([index.Manager.SetFrontierSource]), so registering an index on m raises the
// watermark that tells a snapshot whether the indexes describe it.
func (g *Graph[N, W]) SetIndexManager(m *index.Manager) {
	if m != nil {
		m.SetFrontierSource(g.mvccClock.ReadTS)
	}
	g.idxMgr.store(m)
}

// ErrIndexedRawWrite is returned by a raw node mutator of [Graph] —
// [Graph.AddNode] when it would revive a removed node, [Graph.SetNodeLabel],
// [Graph.RemoveNodeLabel], [Graph.SetNodeProperty], [Graph.DelNodeProperty],
// [Graph.RemoveNode], [Graph.Revive] and [Graph.RestoreTombstones] — when it is
// called while a secondary index is registered on, or being built for, the
// graph's [Graph.IndexManager]. The refused call changes nothing.
//
// # The index-maintenance contract (rmp #2848)
//
// A secondary index is maintained by exactly one path: the change fan-out of
// its [index.Manager], which the Cypher engine drives at commit from the changes
// its write path records. The raw mutators write the graph directly and deliver
// no change, so a node they seed, relabel, re-value or retire after an index
// exists is invisible to that index: before this error existed, an index created
// before a raw seed of 100 nodes answered a seek with 0 rows while a label scan
// returned all 100, and a raw removal left a seek returning a node the scan no
// longer found.
//
// So an indexed graph is written through the engine. The raw mutators remain
// the way to populate a graph BEFORE its first index is created: creating an
// index backfills it from the graph as it stands. Refusal is decided per call
// from one atomic read ([index.Manager.Active]), so the mutators stay lock-free;
// a call that races the registration of the first index is ordered by that read
// alone.
//
// # The edge mutators are refused while an edge-consuming index exists
//
// [Graph.AddEdge], [Graph.RemoveEdge], [Graph.SetEdgeLabel],
// [Graph.SetEdgeProperty] and the other edge mutators change no node's labels,
// properties or existence, so they cannot change what a NODE index holds, and
// they are admitted while only node indexes exist (rmp #2062). A relationship
// index (graph/index/relprop, rmp #2166) is maintained from RELATIONSHIP
// changes, which the raw edge mutators do not deliver either, so while one is
// registered or being built ([index.Manager.EdgeActive]) every raw edge mutator
// is refused with this error and changes nothing (audit F4 of rmp #2166). That
// covers store/bulkimport, which writes edges through them.
//
// Callers should match it with [errors.Is].
var ErrIndexedRawWrite = errors.New("lpg: raw write refused: a secondary index is registered, " +
	"and only the engine's write path maintains it")

// refuseIndexedRawWrite returns [ErrIndexedRawWrite] while an index is
// registered on, or being built for, g's index manager, and nil otherwise. It is
// the single decision every raw node mutator takes before it writes; see
// [ErrIndexedRawWrite]. One atomic pointer load and one atomic counter load.
func (g *Graph[N, W]) refuseIndexedRawWrite() error {
	if g.idxMgr.load().Active() {
		return ErrIndexedRawWrite
	}
	return nil
}

// refuseIndexedRawEdgeWrite returns [ErrIndexedRawWrite] while an index that
// consumes relationship changes is registered on, or being built for, g's index
// manager ([index.Manager.EdgeActive]), and nil otherwise. It is the decision
// every raw edge mutator takes before it writes. One atomic pointer load and one
// atomic counter load.
func (g *Graph[N, W]) refuseIndexedRawEdgeWrite() error {
	if g.idxMgr.load().EdgeActive() {
		return ErrIndexedRawWrite
	}
	return nil
}

// AddNode inserts n if not already present. The error contract
// matches the underlying [adjlist.AdjList.AddNode]: callers must
// propagate [adjlist.ErrShardFull] when the responsible shard is at
// [adjlist.Config.MaxShardCapacity].
//
// AddNode also clears any tombstone on n: re-creating a node that was
// previously removed via [Graph.RemoveNode] brings it back to life under
// the same stable NodeID (resurrection). This is the single node-
// materialising entry point through which a delete→recreate cycle flows —
// in-process, on WAL replay, and on snapshot apply — so it is the one
// place that must revive. [Graph.SetNodeLabel] does not revive: a
// tombstoned node is never matched by a read clause, so a label can only
// reach a removed key after AddNode has already revived it.
//
// Index maintenance: AddNode delivers no change to the secondary indexes (see
// [ErrIndexedRawWrite]). Creating a new node changes no indexed state, so it is
// always admitted; REVIVING a removed node restores whatever labels and
// properties it kept, so while an index is registered a revival is refused with
// [ErrIndexedRawWrite] and changes nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an error
// wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the existence of the node it would
// create or revive. The refusal is retryable. See [ErrDirectWriteConflict].
func (g *Graph[N, W]) AddNode(n N) error {
	if g.backend != nil {
		return g.backend.AddNode(n)
	}
	if err := g.refuseIndexedRawWrite(); err != nil {
		if id, ok := g.adj.Mapper().Lookup(n); ok && g.IsTombstonedStored(id) {
			return err
		}
	}
	return g.direct(func(tx *writeCtx) error { return g.addNodeInfo(n, tx) })
}

// addNodeInfo is [Graph.AddNode] with an explicit write transaction; tx is
// nil for a direct Go-API mutation, which is committed the instant it is made
// and takes no conflict check. See [writeCtx].
func (g *Graph[N, W]) addNodeInfo(n N, tx *writeCtx) error {
	// InternNew rather than Intern: MVCC has to know WHEN a node came into
	// existence, so a reader from before that instant does not see it, and this
	// is the one call that can tell without a second map probe on every
	// AddNode. See mvcc_life.go.
	// The birth is recorded UNDER the mapper's write lock, before the id
	// becomes reachable through Walk. Recording it afterwards leaves a window
	// in which a reader finds the node with no birth record and treats it as
	// having existed forever; see [graph.Mapper.InternNewHook].
	//
	// The two arms are spelled out rather than selected into a variable so the
	// autocommit path keeps exactly the shape it had before the transaction was
	// threaded through — a bare method value the compiler can keep off the heap.
	// The hook cannot refuse, and does not need to: InternNewHook fires only for
	// an id NEVER seen before, whose life chain is therefore empty, and an empty
	// chain never conflicts. A delete-then-recreate reaches [Graph.revive]
	// instead, which does propagate a refusal.
	var (
		id      graph.NodeID
		created bool
	)
	if tx == nil {
		id, created = g.adj.Mapper().InternNewHook(n, g.noteNodeBornAutocommit)
	} else {
		id, created = g.adj.Mapper().InternNewHook(n, func(nid graph.NodeID) { g.noteNodeBorn(nid, tx) })
	}
	if created {
		if g.tombstoneActive.Load() == 0 {
			g.reclaimAfterDirectWrite(tx)
			return nil
		}
	}
	// Fast path: no node has ever been removed, so there is nothing to
	// revive. This keeps the common AddNode free of the tombstone lock.
	//
	// The node is live in the STORED state, and that is a verdict of "nothing
	// to do" only once it is known not to rest on another transaction's
	// uncommitted creation (ACID audit round 6, finding C1): the existence head
	// is tested first, exactly as every effective write tests it, so a pending
	// creation refuses this write — a bounded commit waits it out and reruns —
	// instead of being acknowledged with no claim and no log record, and lost
	// when that creation aborts.
	if g.tombstoneActive.Load() == 0 {
		g.existenceNoOpAdmits(id, tx)
		return nil
	}
	g.revive(id, tx)
	g.reclaimAfterDirectWrite(tx)
	return nil
}

// internEndpoint interns n, recording a versioned birth stamped with tx when the id
// is new (rmp #2331).
//
// It is the shared shape [Graph.addNodeInfo] uses, extracted so the edge path cannot
// drift from it. The hook fires only for an id NEVER seen before, whose life chain is
// therefore empty and cannot conflict, so it needs no refusal path — a
// delete-then-recreate reaches [Graph.revive] instead.
//
// It deliberately does NOT revive a tombstoned endpoint: an append to a removed node
// is a different question from creating one, and answering it here would change
// AddEdge's semantics. What it guarantees is only that a node the append CREATES is
// born at the transaction's instant rather than at the beginning of time.
//
// [Graph.setNodeLabelInfo] and [Graph.setNodePropertyInfo] intern through it too
// (ACID audit round 6): a label or property written on a key never seen creates
// the node, and a creation that carries no birth record exists for every reader
// from the beginning of time, so an aborted transaction's creation survived its
// abort in memory while recovery, replaying no record of it, rebuilt no node.
func (g *Graph[N, W]) internEndpoint(n N, tx *writeCtx) graph.NodeID {
	if tx == nil {
		id, _ := g.adj.Mapper().InternNewHook(n, g.noteNodeBornAutocommit)
		return id
	}
	id, created := g.adj.Mapper().InternNewHook(n, func(nid graph.NodeID) { g.noteNodeBorn(nid, tx) })
	// A key whose only creation aborted never existed, so the append creates it
	// as it would a key never seen (rmp #2947). A key a committed removal
	// tombstoned is NOT in the set, and stays dead: an append does not revive.
	if created {
		return id
	}
	if g.unbornN.Load() != 0 && g.isUnborn(id) {
		g.revive(id, tx)
		return id
	}
	// The key exists in the STORED state, which may be a peer's uncommitted
	// creation; a write that builds on it must wait for, or be refused by, that
	// creation like any other write on the node (ACID audit round 6, finding
	// C1), or an aborted creation leaves the write's edge, label or property on
	// a node memory then holds dead and recovery rebuilds alive. A refusal is
	// recorded on tx; the caller reads it from [writeCtx.doomed].
	g.existenceNoOpAdmits(id, tx)
	return id
}

// existenceNoOpAdmits tests id's existence head for tx before a write that
// found, in the STORED state, nothing to do to the node's existence, and
// reports whether tx may take that verdict (ACID audit round 6, finding C1).
//
// The stored state carries other transactions' uncommitted births and deaths,
// so "nothing to do" read from it can rest on a write that will abort. Such a
// verdict takes no claim and writes no WAL record, so its acknowledgement would
// be lost with the peer's abort. Refusing on the head records the conflict on
// tx, exactly as an effective write refuses: a bounded commit waits for the peer
// and reruns, an explicit transaction is refused retryably.
//
// One atomic load when no life record exists anywhere, which is the steady state
// of a graph nobody is creating or removing nodes in.
func (g *Graph[N, W]) existenceNoOpAdmits(id graph.NodeID, tx *writeCtx) bool {
	if tx == nil {
		return true
	}
	// THE HEAD FIRST, THE UNBORN SET LAST (rmp #3029). Withdrawing an aborted
	// first creation flips the tombstone first (rmp #3362), then marks the id
	// unborn and deletes its birth record, both under the life-shard lock, and
	// decrements the record count after the unlock. Read in this order, every
	// interleaving refuses: a head read that still finds the record finds it
	// uncommitted or aborted and conflicts; one that finds it gone — through the
	// shard lock or through the record count — is ordered after the unborn mark,
	// which the read below then sees. Reading the unborn set first let a write
	// slip between the two reads of one withdrawal and find neither.
	if !g.existenceHeadAdmits(id, tx) {
		return false
	}
	// AN UNBORN ID IS NEVER A NO-OP (WAL v2 step 3, rmp #3029). Every caller
	// decided BEFORE this call that the key is not "unborn and tombstoned" — the
	// state in which it would have recreated the node — so an unborn id here
	// means that decision raced the withdrawal: the flip landed between the
	// caller's read and this one, and the node is already dead (the flip precedes
	// the unborn mark, rmp #3362). The write would build on
	// a node it does not create, so the commit marker's id annex would not name
	// it, and recovery refuses such a log (ErrUnboundNodeKey). Testing the
	// tombstone here as well, as this did before rmp #3029, admitted the second
	// case. Refused as a conflict: the bounded commit waits and reruns, and the
	// rerun reads the key unborn and tombstoned and recreates it.
	if g.unbornN.Load() != 0 && g.inUnborn(id) {
		_ = tx.conflictErr(mvcc.StoreNodeExistence, mvcc.AbortedTS)
		return false
	}
	return true
}

// existenceHeadAdmits is the existence-head half of [Graph.existenceNoOpAdmits]:
// it refuses only on another transaction's uncommitted birth or death. tx is
// non-nil.
func (g *Graph[N, W]) existenceHeadAdmits(id graph.NodeID, tx *writeCtx) bool {
	if g.nodeLifeActive.Load() == 0 {
		return true
	}
	if head := g.nodeLifeHeadFor(id); tx.conflicts(head) {
		_ = tx.conflictErr(mvcc.StoreNodeExistence, head)
		return false
	}
	return true
}

// markUnborn records that id's only existence was an aborted creation; see
// [Graph.unborn].
func (g *Graph[N, W]) markUnborn(id graph.NodeID) {
	g.unbornMu.Lock()
	if _, ok := g.unborn[id]; !ok {
		if g.unborn == nil {
			g.unborn = make(map[graph.NodeID]struct{}, 1)
		}
		g.unborn[id] = struct{}{}
		g.unbornN.Add(1)
	}
	g.unbornMu.Unlock()
}

// clearUnborn forgets id once it exists again, and reports whether it was in
// the set.
func (g *Graph[N, W]) clearUnborn(id graph.NodeID) bool {
	if g.unbornN.Load() == 0 {
		return false
	}
	g.unbornMu.Lock()
	_, ok := g.unborn[id]
	if ok {
		delete(g.unborn, id)
		g.unbornN.Add(-1)
	}
	g.unbornMu.Unlock()
	return ok
}

// inUnborn reports whether id is in [Graph.unborn], whatever its tombstone.
func (g *Graph[N, W]) inUnborn(id graph.NodeID) bool {
	if g.unbornN.Load() == 0 {
		return false
	}
	g.unbornMu.Lock()
	_, ok := g.unborn[id]
	g.unbornMu.Unlock()
	return ok
}

// isUnborn reports whether id is in [Graph.unborn] and still tombstoned.
func (g *Graph[N, W]) isUnborn(id graph.NodeID) bool {
	g.unbornMu.Lock()
	_, ok := g.unborn[id]
	g.unbornMu.Unlock()
	return ok && g.IsTombstonedStored(id)
}

// revive clears any tombstone on id, marking the node live again. It is
// the inverse of [Graph.RemoveNode] and is invoked by [Graph.AddNode] when
// a removed node is re-created. The clear publishes a fresh copy-on-write
// bitmap under tombstoneMu, so it becomes visible atomically to the
// lock-free IsTombstoned / LiveOrder / TombstonedIDs readers.
//
// # When the revival is REFUSED
//
// noteNodeRevived can report a write-write conflict (rmp #2300) — a revival is
// the one birth that can, because the node already carries a death record and
// its life chain is therefore not empty. The conflict is recorded on tx and the
// transaction can no longer commit, so the revival never becomes VISIBLE.
//
// A refusal of the claim taken BEFORE the flip returns at once, with nothing
// changed (rmp #2947). The claim taken AFTER the flip — a node that was alive at
// the check and that a racing delete tombstoned before the flip — cannot be
// hoisted: it must run under the life shard's lock, and holding that across
// tombstoneMu would invert the order the reclaimer uses. An implicit
// transaction (a direct write outside every bracket) never reaches it: it
// returns at the check instead, having tested the existence head. Any other
// transaction can, and the physical undo log of the statement that made it
// (cypher/undo.go) repairs the bitmap when that statement rolls back.
func (g *Graph[N, W]) revive(id graph.NodeID, tx *writeCtx) {
	revived := false
	// THE REVIVAL IS RECORDED BEFORE THE FLIP — the exact mirror of rmp #2687's
	// repair on the retirement side, and it closes the mirror-image window.
	//
	// This method clears the tombstone and only then restores the label bitmaps.
	// In between, the node is ALIVE and absent from every one of its bitmaps, and
	// a present-time reader that takes the raw bitmap silently LOSES it — the
	// direction mvcc_index.go calls unrecoverable, because no per-row predicate
	// can put back a row the candidate set never offered. MEASURED against a
	// drained substrate, where no leftover death record was covering for it: 54
	// lost rows in 5342 reads (TestDeleteVisibility_ReviveIsTheMirrorOfRetirement).
	//
	// Recording the birth first is what makes the changeover atomic. The record
	// raises the churn gate for every label the bag names — [Graph.noteNodeRevived]
	// reads the bag for exactly that reason — and puts the node in the suspect
	// set, so from here on every present-time reader runs the correction over it.
	// The correction's answer is `labelBagTest && NodeExistsAsOf(id, nil)`, and
	// with a nil snapshot that second half IS `!IsTombstoned(id)`: before the flip
	// it refuses to add the node, after the flip it adds it back. The restore
	// below then merely materialises what the correction was already reporting.
	//
	// It stays OUTSIDE the tombstone lock, which is what the previous comment
	// here was protecting: noteNodeRevived takes a life-shard lock, and taking one
	// UNDER the tombstone lock would invert the order the reclaimer uses. Moving
	// it earlier keeps it unnested.
	//
	// The pre-check is not exact, and the fallback below is why that is safe. A
	// node that is tombstoned now can be revived by a racing caller before this
	// one reaches the flip, in which case the record written here is still
	// truthful — the node is alive, and the peer wrote an equivalent one. The
	// reverse, a node NOT tombstoned here that a racing DELETE tombstones before
	// the flip, leaves this call doing the reviving with nothing recorded, which
	// the deferred fallback covers exactly as before.
	noted := false
	if g.IsTombstonedStored(id) {
		if !g.noteNodeRevived(id, tx, g.inUnborn(id)) {
			// REFUSED, and refused BEFORE the flip (rmp #2947): the conflict is
			// recorded on tx and nothing has changed, so there is nothing for an
			// abort to repair. Flipping anyway undid a peer's pending delete in the
			// present state — a direct revival over a zero [WriteTx] did exactly
			// that to a committed one (audit F6).
			return
		}
		noted = true
	} else if tx != nil {
		// The node looks alive, and may look alive only because a peer's
		// revival or creation is pending, so the existence head is tested before
		// the no-op verdict, as every store tests before its own (rmp #2943).
		// For EVERY transaction, not only a direct write's (ACID audit round 6,
		// finding C1): a durable store commit that returned here took no claim
		// and logged nothing, and the peer's abort then took its acknowledged
		// AddNode with it.
		if !g.existenceNoOpAdmits(id, tx) {
			return
		}
		if tx.implicit() {
			// A direct revival of a node that is alive at this check has nothing
			// to do, and does it here: the deferred path below would revive a
			// node a racing delete tombstoned after the check, with a claim that
			// can only be refused once the flip is out.
			return
		}
	}
	wasUnborn := false
	defer func() {
		if revived && !noted {
			g.noteNodeRevived(id, tx, wasUnborn)
		}
	}()
	g.tombstoneMu.Lock()
	if cur := g.tombstones.Load(); cur != nil && cur.Contains(uint64(id)) {
		next := cur.Clone()
		next.Remove(uint64(id))
		// The counter comes DOWN only after the bitmap is out (rmp #2687), which is
		// the mirror of the raise above: the count may exceed the published set for
		// an instant but never fall short of it, so [Graph.IsTombstoned]'s zero fast
		// path stays the honest claim its comment makes.
		g.tombstones.Store(next)
		g.tombstoneActive.Add(-1)
		revived = true
		wasUnborn = g.clearUnborn(id)
		// Reviving restores the node's arcs to the live topology, so the same
		// invalidation argument as [Graph.RemoveNode] applies in reverse. Bumping
		// on BOTH transitions is also what makes the generation a sound cache key:
		// the tombstone COUNT is not, because removing one node and reviving
		// another leaves it unchanged while the live set differs.
		g.topoGeneration.Add(1)
	}
	g.tombstoneMu.Unlock()
	// Re-add id to all label bitmaps for labels that survived in the
	// node's label bag. RemoveNode strips those bitmaps when tombstoning;
	// revive must restore them so label-index consumers observe the node
	// again without requiring a SetNodeLabel call for each old label.
	g.restoreLabelBitmaps(id)
}

// Revive clears any tombstone on the node interned under key n, marking it
// live again. It is the exported, key-addressed inverse of [Graph.RemoveNode]
// used by the Cypher executor's transaction-undo path to restore a node that a
// failed write query had tombstoned. No-op when n was never interned or is not
// currently tombstoned. The clear is taken under the same lock as
// [Graph.IsTombstoned]/[Graph.LiveOrder], so it is atomic against those
// readers.
//
// Index maintenance: Revive delivers no change to the secondary indexes, so
// while an index is registered it is refused with [ErrIndexedRawWrite] and
// changes nothing. The engine's undo path revives through [WriteView.Revive].
//
// Revive is safe for concurrent use.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an error
// wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the node's existence. The refusal is
// retryable. See [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) Revive(n N) error {
	if g.bdata != nil {
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			_, err := w.MergeNode(ctx, n)
			return err
		})
	}
	if err := g.refuseIndexedRawWrite(); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error {
		g.reviveInfo(n, tx)
		return nil
	})
}

// reviveInfo is [Graph.Revive] with an explicit write transaction; tx is
// nil for a direct Go-API mutation, which is committed the instant it is made
// and takes no conflict check. See [writeCtx].
func (g *Graph[N, W]) reviveInfo(n N, tx *writeCtx) {
	id, ok := g.adj.Mapper().Lookup(n)
	if !ok {
		return
	}
	// A key whose only creation aborted never existed, so it is not revived,
	// exactly as a key never interned is not (ACID audit round 6, finding C2):
	// reviving it made memory hold a node no WAL record creates. Leaving it dead
	// IS this call's answer for an unborn key, so only its existence head is
	// tested before the no-op verdict (rmp #3029: the unborn refusal of
	// [Graph.existenceNoOpAdmits] would refuse it forever).
	if g.unbornN.Load() != 0 && g.isUnborn(id) {
		if tx != nil {
			g.existenceHeadAdmits(id, tx)
		}
		return
	}
	g.revive(id, tx)
}

// AddEdge inserts a directed edge from src to dst with weight w. The error
// contract matches the underlying [adjlist.AdjList.AddEdge]: callers must
// propagate [adjlist.ErrShardFull] when the responsible shard is at
// [adjlist.Config.MaxShardCapacity].
//
// AddEdge does NOT revive a tombstoned endpoint: only [Graph.AddNode]
// clears a tombstone. The contract is that callers materialise node
// patterns via AddNode before linking them, so a live edge is never
// created onto a logically-removed node. The query executor upholds
// this (CREATE routes every endpoint through the mutator's AddNode).
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on either endpoint's existence or
// adjacency. The refusal is retryable. See [ErrDirectWriteConflict].
func (g *Graph[N, W]) AddEdge(src, dst N, w W) error {
	if g.backend != nil {
		return g.backend.AddEdge(src, dst, w)
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	var h uint64
	return g.direct(func(tx *writeCtx) error {
		_, err := g.appendEdgeInfo(src, dst, w, 0, nil, &h, tx)
		return err
	})
}

// addEdgeInfo is [Graph.AddEdge] inside write transaction tx; tx is nil only on
// a graph whose versioning substrate is disarmed. See [writeCtx].
//
// The append conflicts with any other transaction's pending adjacency write on
// either endpoint, append included, and records a stamp so a later write sees
// it. The rule, and the Memgraph source that informed it, are in [adjVersions].
func (g *Graph[N, W]) addEdgeInfo(src, dst N, w W, tx *writeCtx) error {
	var h uint64
	_, err := g.appendEdgeInfo(src, dst, w, 0, nil, &h, tx)
	return err
}

// appendEdgeInfo is the one append path behind [Graph.AddEdge],
// [Graph.AddEdgeLabeled], [Graph.AddEdgeLabeledWithProperty] and [Graph.AddEdgeH]:
// it appends one src→dst slot carrying a stable handle, the encoded relationship
// type when relType is non-zero, and payload when non-nil, and returns the
// handle.
//
// The handle is minted into *h the first time the append gets past its conflict
// checks, and reused when *h is already set: a direct write retried after another
// direct write refused it ([Graph.direct]) appends under the identity its first
// attempt took, so concurrent appenders still leave the handle sequence
// contiguous.
//
// payload is the new slot's aux payload: nil, a *edgePropPayload or a
// *edgePropPayloads (rmp #3306). A caller passes a nil interface, never a
// typed nil pointer.
func (g *Graph[N, W]) appendEdgeInfo(src, dst N, w W, relType uint32, payload any, h *uint64, tx *writeCtx) (uint64, error) {
	// An endpoint that already exists is CLAIMED before the adjacency mutation —
	// tested and stamped in one step ([adjVersions.claimAppend]) — so a doomed
	// transaction appends nothing, a refused append consumes no identity and
	// creates no endpoint, and of two concurrent appenders to one node the second
	// is refused before it writes (rmp #2947). A node that does not exist yet
	// cannot carry a stamp, so nothing could conflict with it — an append is
	// allowed to create its endpoints — and it is stamped after the insert below.
	var srcClaimed, dstClaimed bool
	if tx != nil {
		// The DESTINATION is claimed on DIRECTED graphs too (rmp #2444): an edge
		// references both endpoints, so a pending exclusive write on dst — above
		// all a pending node removal, which claims the node's adjacency
		// exclusively — must refuse the append even though the physical insert
		// touches only src's list. Memgraph prepares BOTH endpoint vertices for
		// an edge creation for the same reason (see [adjVersions]). Both are
		// claimed in one step, so a refusal on either stamps neither and
		// allocates no commit record ([adjVersions.claimAppendPair]).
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
			return 0, err
		}
	}
	// ENDPOINTS ARE INTERNED HERE, THROUGH THE HOOKED PATH (rmp #2331).
	//
	// adjlist.addEdge interns its endpoints with the plain Mapper.Intern, which fires
	// no birth hook — so a node an append CREATED had no versioned birth record, and
	// [Graph.noteNodeLife]'s stated invariant ("it is the ONLY place a birth is
	// recorded, so a node with no record is one that has existed for longer than any
	// reader can remember") was false. Both NodeExistsAsOf and NodeInternedAsOf read a
	// missing record as "exists", so an endpoint created by an in-flight transaction
	// was visible to every snapshot, including ones that predate it.
	//
	// Interning here rather than inside adjlist keeps the versioning knowledge in this
	// package: adjlist does not import lpg and must not learn about life records. The
	// call is idempotent for an endpoint that already exists — InternNewHook fires only
	// for an id never seen before — so the cost on the common path is one extra map
	// probe per endpoint, and adjlist's own Intern below then finds them present.
	g.internEndpoint(src, tx)
	if src != dst {
		g.internEndpoint(dst, tx)
	}
	if tx.doomed() {
		return 0, tx.err()
	}
	if *h == 0 {
		*h = g.nextEdgeHandle()
	}
	handle := *h
	if err := g.adj.Writer(tx.adjTx()).AppendEdge(src, dst, w, handle, relType, relType != 0, payload); err != nil {
		return 0, adjErr(tx, err)
	}
	// An endpoint this append CREATED is stamped AFTER the insert, because its id
	// did not exist before it. Leaving it unstamped skipped every
	// edge-creates-its-endpoint write — most of a bulk CREATE — leaving those
	// nodes invisible to a later removal's conflict check. See
	// [adjVersions.claimAppend].
	if tx != nil {
		// unInsert physically withdraws the slot the insert above just added, by
		// its handle, so a cross-check refusal leaves the adjacency EXACTLY as it
		// found it (rmp #2446, found by the DST multi-session mode; exact by
		// handle since rmp #2947 — the first-match removal it replaces could take a
		// pre-existing parallel slot instead, with its labels and properties).
		// Since rmp #2965 the abort would also withdraw it, but only once the
		// transaction ends; the immediate withdrawal keeps a refused direct write
		// from leaving the slot visible meanwhile. Returning the error with
		// the arc still in place left an invisible slot no undo would ever remove,
		// and the NEXT committed append on the same node built its immutable entry
		// from that dirty base and PUBLISHED the phantom arc. The removal runs
		// under this same transaction, so linkVersion's same-transaction elision
		// collapses insert+removal out of the version chain.
		unInsert := func(cause error) error {
			_, werr := g.adj.Writer(tx.adjTx()).RemoveEdgeByHandle(src, dst, handle)
			return errors.Join(cause, adjErr(tx, werr))
		}
		if srcID, ok := g.adj.Mapper().Lookup(src); ok {
			if !srcClaimed {
				g.adjVer.stampAppend(srcID, tx)
			}
			// The append is CLAIMED; now cross-check the endpoint's existence —
			// a node removal committed after this transaction began, or pending
			// in another transaction, refuses the edge rather than letting it
			// dangle (rmp #2444; ordering argument in mvcc_node_conflict.go).
			if err := g.crossCheckNodeLife(srcID, tx); err != nil {
				return 0, unInsert(err)
			}
		}
		if src != dst {
			if dstID, ok := g.adj.Mapper().Lookup(dst); ok {
				if !dstClaimed {
					g.adjVer.stampAppend(dstID, tx)
				}
				if err := g.crossCheckNodeLife(dstID, tx); err != nil {
					return 0, unInsert(err)
				}
			}
		}
	}
	if col := adjlist.LabelColumnValue(relType); col != 0 {
		// The coarse src-keyed edge-label index, exactly as [Graph.SetEdgeLabel]
		// updates it, so index-driven candidate enumeration is unaffected. An
		// instance type alone (rmp #3305) is not a column label and, as with
		// [Graph.SetEdgeLabelByHandle], is not indexed.
		if srcID, ok := g.adj.Mapper().Lookup(src); ok {
			g.edgeIdx.Add(col-1, srcID)
		}
	}
	defer g.reclaimAfterDirectWrite(tx)
	// topoGeneration is bumped HERE, in the graph's own mutator, rather than left to
	// callers. Every CSR-position-keyed cache is invalidated by that counter, and a
	// caller that mutates the graph directly through this API -- an embedder holding
	// the *Graph it handed to cypher.NewEngine -- has no reason to know it must bump
	// anything. Leaving it to callers made a committed edge invisible to every
	// subsequent query on that Engine (rmp #2143). The write adapters and store/txn
	// also bump; a double bump is unobservable because the counter is only ever
	// compared for equality. This mirrors PostgreSQL, which calls
	// CacheInvalidateHeapTuple inside heap_insert/heap_delete rather than delegating
	// it to callers.
	g.topoGeneration.Add(1)
	return handle, nil
}

// AddEdgeLabeled inserts a directed edge from src to dst with weight w and tags
// it with the relationship-type name in a SINGLE adjacency operation: the type is interned
// and written into the edge's inline label slot AT insertion time, instead of
// the two-step [Graph.AddEdge] + [Graph.SetEdgeLabel] which copies the whole
// label column after the append. For a bulk labelled build this restores
// O(degree) amortised cost per source (the fused append is O(1) amortised),
// versus the O(degree²) a per-edge column copy-on-write would cost.
//
// AddEdgeLabeled is the labelled-build fast path. For the simple single-label
// case its observable result is identical to AddEdge followed by SetEdgeLabel:
// the type lands in the first dst-matching inline slot, so [Graph.EdgeLabels],
// [Graph.HasEdgeLabel], the per-slot label scan, and the TCK read path all see
// exactly the same derived label set. To ADD A SECOND distinct type to an
// already-labelled pair, or to (re)label a PRE-EXISTING edge, use
// [Graph.SetEdgeLabel]; that path keeps its general copy-on-write semantics and
// the overflow spill for multi-label pairs.
//
// The coarse src-keyed edge-label index (g.edgeIdx) is updated exactly as
// SetEdgeLabel updates it, so index-driven candidate enumeration is unaffected.
//
// AddEdgeLabeled honours the same error and revival contract as [Graph.AddEdge]:
// it propagates [adjlist.ErrShardFull] and does NOT revive a tombstoned
// endpoint. A repeated (src, dst) appends a parallel edge carrying the supplied
// type; callers that re-label an existing edge use SetEdgeLabel.
//
// It runs as a single-operation transaction and refuses on the same terms as
// [Graph.AddEdge] (rmp #2947).
//
// It refuses a relationship type longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748).
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) AddEdgeLabeled(src, dst N, w W, relType string) error {
	if g.bdata != nil {
		wt := w
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			_, err := bwAddEdge(ctx, w, src, dst, wt, relType, nil)
			return err
		})
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	if err := CheckToken("relationship type", relType); err != nil {
		return err
	}
	enc := encodeSlotLabel(g.reg.intern(relType))
	var h uint64
	return g.direct(func(tx *writeCtx) error {
		_, err := g.appendEdgeInfo(src, dst, w, enc, nil, &h, tx)
		return err
	})
}

// AddEdgeLabeledWithProperty inserts a directed edge from src to dst with weight
// w, tags it with the relationship-type name, AND records one property (key, value) on it — all in a SINGLE adjacency
// operation. Both the type and the property value are written into the new edge's
// inline slot AT insertion time, instead of the three-step [Graph.AddEdgeLabeled]
// + [Graph.SetEdgeProperty] whose final step copies the whole per-source property
// column. For a bulk property-carrying build this restores O(degree) amortised
// cost per source (the fused append is O(1) amortised), versus the O(degree²) the
// per-edge column copy-on-write of [Graph.SetEdgeProperty] costs.
//
// AddEdgeLabeledWithProperty is the property-carrying labelled-build fast path.
// Its observable result is identical to AddEdgeLabeled followed by
// SetEdgeProperty for the simple single-edge-per-pair case the bulk builders use:
// the type lands in the first dst-matching inline slot and the value lands on the
// new slot's columnar block, so [Graph.EdgeProperties], [Graph.GetEdgeProperty],
// the per-pair coalesce, and the TCK read path all see exactly the same derived
// state. To set a SECOND property on the edge, or to mutate a PRE-EXISTING edge,
// use [Graph.SetEdgeProperty]; that path keeps its general copy-on-write
// semantics.
//
// If the installed [SchemaValidator] rejects the value the edge is NOT inserted
// and the error is returned (validation runs before any mutation), so the
// fused write keeps the same all-or-nothing contract as a validated
// SetEdgeProperty. AddEdgeLabeledWithProperty otherwise honours the same error
// and revival contract as [Graph.AddEdge]: it propagates [adjlist.ErrShardFull]
// and does NOT revive a tombstoned endpoint. A repeated (src, dst) appends a
// parallel edge carrying its own type and property.
//
// A date-shaped string value (a Cypher Date delivered as a SOH-tagged canonical
// string) is folded into the int32 epoch-day column exactly as SetEdgeProperty
// folds it, so it round-trips to a native Date through the Cypher read path.
//
// It runs as a single-operation transaction and refuses on the same terms as
// [Graph.AddEdge] (rmp #2947).
//
// AddEdgeLabeledWithProperty is safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) AddEdgeLabeledWithProperty(src, dst N, w W, relType, key string, value PropertyValue) error {
	if g.bdata != nil {
		return g.addEdgePropBackend(src, dst, w, relType, key, value)
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	enc, payload, err := g.labeledPropAppend(relType, key, value)
	if err != nil {
		return err
	}
	var h uint64
	return g.direct(func(tx *writeCtx) error {
		_, err := g.appendEdgeInfo(src, dst, w, enc, payload, &h, tx)
		return err
	})
}

// labeledPropAppend validates the relationship type and the property of a
// labelled, propertied append and returns the encoded slot label and the
// payload [Graph.appendEdgeInfo] takes.
func (g *Graph[N, W]) labeledPropAppend(relType, key string, value PropertyValue) (uint32, *edgePropPayload, error) {
	if err := checkTokens("relationship type", relType, "property key", key); err != nil {
		return 0, nil, err
	}
	if v := g.validator.load(); v != nil {
		if err := v.Validate(key, value); err != nil {
			return 0, nil, err
		}
	}
	// The payload becomes the new slot's property cell: latch before the append
	// makes it visible; see [Graph.anyHandleProp].
	g.anyHandleProp.Store(true)
	return encodeSlotLabel(g.reg.intern(relType)), &edgePropPayload{keyID: g.pkeys.intern(key), value: value}, nil
}

// AddEdgeH inserts a directed edge exactly like [Graph.AddEdge] but first
// allocates a stable per-edge handle for it and stamps that handle onto
// the adjacency slot (via [adjlist.AdjList.AddEdgeH]). It returns the
// handle so the caller can key per-instance edge metadata
// (SetEdgeLabelByHandle / SetEdgePropertyByHandle) by an identity that
// survives sibling-edge deletion, instead of the positional CREATE index
// that the old read path re-derived from CSR slot order.
//
// The returned handle is always non-zero and names the slot the call
// appended. See edge_handle.go.
//
// AddEdgeH honours the same error, revival and refusal contract as
// [Graph.AddEdge].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) AddEdgeH(src, dst N, w W) (handle uint64, err error) {
	if g.bdata != nil {
		wt := w
		err = g.bw(func(ctx context.Context, w BackendWriter[N, W]) (err error) {
			handle, err = bwAddEdge(ctx, w, src, dst, wt, "", nil)
			return err
		})
		if err != nil {
			return 0, err
		}
		return handle, nil
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return 0, err
	}
	var h uint64
	err = g.direct(func(tx *writeCtx) error {
		var e error
		handle, e = g.appendEdgeInfo(src, dst, w, 0, nil, &h, tx)
		return e
	})
	if err != nil {
		return 0, err
	}
	return handle, nil
}

// addEdgeHInfo is [Graph.AddEdgeH] inside write transaction tx; see
// [Graph.addEdgeInfo]. It is the append that names its slot, and through
// [Graph.appendEdgeInfo] every append now does.
func (g *Graph[N, W]) addEdgeHInfo(src, dst N, w W, tx *writeCtx) (handle uint64, err error) {
	var h uint64
	return g.appendEdgeInfo(src, dst, w, 0, nil, &h, tx)
}

// nextEdgeHandle returns a fresh, never-reused stable edge handle. Handles
// start at 1; 0 is the reserved "no handle" sentinel in the adjacency and
// CSR handle columns. See edge_handle.go for the full contract.
// It delegates to the ADJACENCY's counter, which is the single source of edge
// identity (rmp #2317). Two counters is exactly the defect this collapsed: while
// the adjacency minted handles for its own inserts and this graph minted them for
// AddEdgeH, both started at 1 and handed the SAME handle to different slots of the
// same pair — measured as two slots of one pair reporting one type, and an edge
// lost across a checkpoint, by
// recovery.TestRecovery_PerSlotRelType_SurvivesCheckpoint.
func (g *Graph[N, W]) nextEdgeHandle() uint64 { return g.adj.NextHandle() }

// NextEdgeHandle returns a fresh, never-reused stable edge handle from the
// per-graph monotone counter (the exported form of [Graph.nextEdgeHandle]).
// It is used by the transactional store ([store/txn]) to mint the handle
// stamped onto a durable OpAddEdgeH WAL frame BEFORE the edge is applied,
// so the same handle is written to the log and to the in-memory adjacency.
// Handles start at 1; 0 is the reserved "no handle" sentinel. The counter
// is re-seeded after recovery via [Graph.SeedEdgeHandle] so handles stay
// monotone across a reopen.
//
// NextEdgeHandle is safe for concurrent use.
func (g *Graph[N, W]) NextEdgeHandle() uint64 { return g.nextEdgeHandle() }

// RemoveEdge removes one edge (src, dst) from the adjacency layer. When this leaves
// the endpoint pair with NO remaining edge — the last parallel edge between
// them is gone — RemoveEdge also strips the per-pair edge labels and edge
// properties, so re-creating an edge between the same endpoints later does
// not resurrect the removed edge's labels or properties (the edge analogue
// of node-tombstone hygiene). While any parallel edge between the pair
// survives, the shared per-pair label and property surfaces are left intact.
//
// RemoveEdge is the edge-deletion entry point used by the Cypher executor
// and WAL replay, so the in-memory state and the recovered state agree.
// Callers that operate purely on adjacency (e.g. search algorithms) may keep
// using [adjlist.AdjList.RemoveEdge] directly; that path does not touch
// labels or properties.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on either endpoint, either adjacency
// entry the removal replaces, or any per-edge record of the pair. The refusal is
// retryable. See [ErrDirectWriteConflict].
func (g *Graph[N, W]) RemoveEdge(src, dst N) error {
	if g.backend != nil {
		return g.backend.RemoveEdge(src, dst)
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error {
		g.removeEdgeInfo(src, dst, tx)
		return nil
	})
}

// removeEdgeInfo is [Graph.RemoveEdge] inside write transaction tx; tx is nil
// only on a graph whose versioning substrate is disarmed. See [writeCtx].
//
// It reports whether the removal was APPLIED. FALSE means tx hit a write-write
// conflict and NOTHING was mutated; TRUE means the removal ran, whether or not an
// arc was actually there to take out — the caller's own presence probe answers
// that second question, and only this one answers the first (rmp #2725).
//
// A caller that journals an inverse MUST consult it, exactly as
// [Graph.removeAllEdgesFromInfo] (rmp #2694) and [Graph.removeEdgeByHandleInfo]
// (rmp #2018) require: a refused per-edge removal that left an inverse in the undo
// log RE-ADDS an arc this transaction never took out. See [WriteView.RemoveEdge].
//
// It differs from [Graph.removeAllEdgesFromInfo], which also returns false when
// there was nothing to remove: here false means REFUSED and nothing else, so a
// caller can distinguish "lost the race" from "no such edge".
func (g *Graph[N, W]) removeEdgeInfo(src, dst N, tx *writeCtx) bool {
	return g.removeArcInfo(src, dst, 0, tx)
}

// removeArcInfo is the one per-arc removal behind [Graph.removeEdgeInfo] (handle
// 0: the first src→dst slot) and [Graph.removeEdgeByHandleInfo] (the slot
// carrying handle). It reports whether the removal was applied: false when tx
// was refused, and — for a by-handle removal only — when no slot carries handle.
//
// # Every refusal comes before the adjacency changes (rmp #2947)
//
// An abort withdraws the transaction's adjacency entries (rmp #2965,
// [Graph.abortRecord]), but a present-time reader sees an entry from the moment
// it is written until then. So the order of the work is what keeps a refused
// removal from ever showing a change it did not make:
//
//  1. Claim both endpoints' adjacency ([adjVersions.noteExclusive]). From here no
//     claiming writer can append to or remove from either node until this
//     transaction ends, so the pair's slot count read next stays true.
//  2. Write the side stores first, while a refusal there still leaves the
//     adjacency untouched: the removed instance's per-handle records, and — when
//     this removes the pair's last slot — the pair's overflow types and every
//     per-handle and per-ordinal record of the pair. These stores are versioned,
//     so an abort withdraws whatever of them was written.
//  3. When parallel slots survive, hold the pair's edge-label shard lock from a
//     test of the overflow head through the re-assertion that follows the removal, so the one
//     overflow write that can only be decided after the removal cannot be refused.
//  4. Remove the slot. An implicit or untransacted write refuses there, before
//     changing either entry, over another transaction's uncommitted entry.
//  5. Re-assert the survivors' labels and properties onto entries this
//     transaction now owns, which no other writer can build on; or, when the pair
//     is gone, drop its unversioned CREATE counters, the last write of all.
func (g *Graph[N, W]) removeArcInfo(src, dst N, handle uint64, tx *writeCtx) bool {
	defer g.reclaimAfterDirectWrite(tx)
	srcID, srcOK := g.adj.Mapper().Lookup(src)
	dstID, dstOK := g.adj.Mapper().Lookup(dst)
	// An arc removal is the NON-COMMUTATIVE adjacency write: it may not step over
	// another transaction's in-flight append or removal on this source. Checked
	// before anything is captured or mutated, so a doomed transaction leaves the
	// adjacency untouched (rmp #2300). The typed conflict is RECORDED on tx by
	// [writeCtx.conflictErr] rather than returned — this primitive's own return
	// is the boolean applied-report, not an error — and the false below is what
	// tells the caller not to journal an inverse for it (rmp #2725).
	if srcOK && tx != nil {
		if err := g.adjVer.noteExclusive(srcID, tx); err != nil {
			return false
		}
		// The DESTINATION is claimed on DIRECTED graphs too (rmp #2884), exactly
		// as an append already claims it (rmp #2444): the arc references both
		// endpoints, and a concurrent delete of dst decides from dst's in-edges.
		// Without the claim, a transaction that removed x→d and then rolled back
		// re-created the arc into a d that a concurrent DELETE had committed away
		// — the delete saw no conflict because nothing it claimed was touched.
		if dstOK && dstID != srcID {
			if err := g.adjVer.noteExclusive(dstID, tx); err != nil {
				return false
			}
		}
	}
	if !srcOK || !dstOK {
		// No such node, so no such arc and no per-pair state.
		return handle == 0
	}
	k := edgeKey{src: srcID, dst: dstID}

	// How many src→dst slots there are, and whether the target is among them.
	count, found := g.pairSlots(srcID, dstID, handle)
	if handle != 0 && !found {
		return false
	}
	last := count <= 1

	// Capture the per-pair label set BEFORE the adjacency removal when a
	// parallel edge will survive. The removed slot may be the very one carrying
	// an inline relationship type the surviving edges still share, so the
	// captured set is re-asserted onto the survivors.
	//
	// Properties are NOT re-asserted (rmp #3137). Each slot's cells are the
	// properties of its own relationship and the only copy of them: the removed
	// slot's cells leave with it, and every survivor keeps its own. Writing the
	// pair's coalesced map back onto the survivors, as this did when the slot
	// cells were a per-pair mirror, overwrote each surviving relationship with
	// the values of the highest slot.
	var fwdLabels []LabelID
	if !last {
		fwdLabels = g.pairLabelIDs(srcID, dstID)
	}

	// Step 2: the side stores, before the adjacency.
	if handle != 0 {
		// The removed instance's per-handle labels and properties. Sibling
		// handles are untouched. Through the transaction-carrying form: the
		// exported one would open a transaction of its own (rmp #2320).
		g.removeEdgeInstanceByHandleRaw(srcID, dstID, handle, true, tx)
	}
	if last {
		g.clearPairSides(k, tx)
	}
	if tx.doomed() {
		return false
	}

	if h := g.edgeRemovalHookForTest; h != nil && tx.implicit() {
		h(false)
	}

	// Step 3: the overflow lock held across the removal, when survivors remain.
	var held *edgeLabelShard
	if !last {
		held = g.edgeLabelShardFor(k)
		held.mu.Lock()
		if !g.overflowWritable(k, tx) {
			held.mu.Unlock()
			return false
		}
	}

	// Step 4: the adjacency.
	var err error
	if handle == 0 {
		err = g.adj.Writer(tx.adjTx()).RemoveEdge(src, dst)
	} else {
		var removed bool
		removed, err = g.adj.Writer(tx.adjTx()).RemoveEdgeByHandle(src, dst, handle)
		if err == nil && !removed {
			// The slot vanished between the count and the removal, which only an
			// untransacted adjacency writer can cause. Nothing was removed.
			unlockLabelShard(held)
			return false
		}
	}
	if err != nil {
		_ = adjErr(tx, err)
		unlockLabelShard(held)
		return false
	}
	// Deferred, not immediate: the bump must follow the LAST write to any
	// epoch-keyed state, and the label re-assertion below is such a
	// write. A reader that samples the epoch between an immediate bump and that
	// re-assertion would cache a filter missing a surviving parallel edge's
	// re-asserted type, under the FINAL epoch.
	defer g.topoGeneration.Add(1)

	// Step 5.
	if !last {
		g.reassertPairLabelsLocked(k, fwdLabels, tx)
		held.mu.Unlock()
		if h := g.edgeRemovalHookForTest; h != nil && tx.implicit() {
			h(true)
		}
		return true
	}
	if h := g.edgeRemovalHookForTest; h != nil && tx.implicit() {
		h(true)
	}
	if !tx.doomed() {
		g.clearPairCreateCount(k)
	}
	return true
}

// pairSlots returns how many slots of srcID's present adjacency entry point at
// dstID, and — when handle is non-zero — whether one of them carries it.
func (g *Graph[N, W]) pairSlots(srcID, dstID graph.NodeID, handle uint64) (count int, found bool) {
	nbs, _, handles := g.adj.LoadEntryH(srcID)
	for i, nb := range nbs {
		if nb != dstID {
			continue
		}
		count++
		if handle != 0 && i < len(handles) && handles[i] == handle {
			found = true
		}
	}
	return count, found
}

// unlockLabelShard releases the edge-label shard lock [Graph.removeArcInfo]
// holds across a removal that leaves parallel slots; nil releases nothing.
func unlockLabelShard(held *edgeLabelShard) {
	if held != nil {
		held.mu.Unlock()
	}
}

// overflowWritable reports whether tx may write the overflow list of k,
// recording the conflict on tx when it may not. The caller holds the pair's
// edge-label shard lock and keeps it until its overflow writes are done, so the
// answer cannot change in between.
func (g *Graph[N, W]) overflowWritable(k edgeKey, tx *writeCtx) bool {
	if tx == nil || !g.mvccArmed {
		return true
	}
	if head := g.edgeLabelShardFor(k).v.headStamp(k); tx.conflicts(head) {
		_ = tx.conflictErr(mvcc.StoreEdgeTypes, head)
		return false
	}
	return true
}

// RemoveEdgeByHandle removes the single parallel edge instance identified by
// the stable handle on the (src, dst) pair — its adjacency slot (via
// [adjlist.AdjList.RemoveEdgeByHandle]) AND its per-handle label/property
// metadata (via [Graph.RemoveEdgeInstanceByHandle]) — leaving every sibling
// instance's slot, handle, and metadata intact. It returns true when a slot
// carrying handle was removed and false when none matched (already removed,
// wrong handle, or unknown endpoint).
//
// It is the instance-precise analogue of [Graph.RemoveEdge] (which removes the
// FIRST src→dst slot regardless of identity): a Cypher DELETE of a
// specifically-bound parallel-edge instance must retire the EXACT instance,
// not the lowest-indexed one (rmp #2018). Like RemoveEdge it applies edge
// tombstone hygiene on the per-pair coalesced surfaces: the shared per-pair
// labels and properties are captured before the adjacency removal and
// re-asserted onto the survivors when a sibling remains, and cleared when the
// removal leaves the pair fully disconnected (so a later re-add between the
// same endpoints does not resurrect stale labels/properties).
//
// A handle of 0 has no stable identity, so it falls back to [Graph.RemoveEdge]
// (first-match) and returns whether an edge was present — a caller that lost
// the handle still removes one edge rather than silently no-opping.
//
// RemoveEdgeByHandle is the by-handle edge-deletion entry point used by the
// Cypher executor and WAL replay, so the in-memory state and the recovered
// state agree.
//
// It runs as a single-operation transaction and refuses on the same terms as
// [Graph.RemoveEdge] (rmp #2947), reporting false together with the refusal;
// a refused removal changed nothing.
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) RemoveEdgeByHandle(src, dst N, handle uint64) (bool, error) {
	if g.bdata != nil {
		var removed bool
		err := g.bw(func(ctx context.Context, w BackendWriter[N, W]) (err error) {
			removed, err = bwRemoveEdgeByHandle(ctx, w, src, dst, handle)
			return err
		})
		return removed && err == nil, err
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return false, err
	}
	var removed bool
	err := g.direct(func(tx *writeCtx) error {
		removed = g.removeEdgeByHandleInfo(src, dst, handle, tx)
		return nil
	})
	if err != nil {
		return false, err
	}
	return removed, nil
}

// removeEdgeByHandleInfo is [Graph.RemoveEdgeByHandle] inside write transaction
// tx; see [Graph.removeArcInfo] for the order its work runs in.
func (g *Graph[N, W]) removeEdgeByHandleInfo(src, dst N, handle uint64, tx *writeCtx) bool {
	if handle == 0 {
		had := g.HasEdgeAsOf(src, dst, nil) // stored entry: see own writes
		// The presence probe alone is NOT the answer this function owes (rmp
		// #2725): a removal refused on the adjacency claim mutates nothing, and
		// returning `had` would tell the caller to journal an inverse for it. The
		// caller journals on THIS return, so it has to carry both facts.
		applied := g.removeEdgeInfo(src, dst, tx)
		return had && applied
	}
	return g.removeArcInfo(src, dst, handle, tx)
}

// pairLabelIDs returns the deduplicated label-id set of the directed pair
// (srcID, dstID) — the union of inline slot labels and overflow — under the
// pair's edge-label shard RLock. Used to snapshot a pair's labels before an
// adjacency mutation that may relocate them.
func (g *Graph[N, W]) pairLabelIDs(srcID, dstID graph.NodeID) []LabelID {
	k := edgeKey{src: srcID, dst: dstID}
	sh := g.edgeLabelShardFor(k)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	var ids []LabelID
	seen := func(lid LabelID) bool {
		for _, x := range ids {
			if x == lid {
				return true
			}
		}
		return false
	}
	g.slotLabelsForPair(srcID, dstID, nil, func(lid LabelID) {
		if !seen(lid) {
			ids = append(ids, lid)
		}
	})
	for _, lid := range sh.overflow[k] {
		if !seen(lid) {
			ids = append(ids, lid)
		}
	}
	return ids
}

// reassertPairLabelsLocked re-applies every label in ids to the directed pair k,
// placing each on a surviving inline slot or in overflow. It is idempotent: a
// label already present is a no-op. Called after removing one of several
// parallel edges, when the removed slot might have carried a label the surviving
// edges still share. The caller holds k's edge-label shard write lock.
//
// It places each label on ONE free slot, not on every free slot the way
// [Graph.SetEdgeLabel] does. The two are different operations: SetEdgeLabel NAMES
// the pair, so it types every one of the pair's column-typed slots; this only
// REPAIRS a set that the removal may have taken a carrier away from, and the
// surviving slots keep the types they already had. Typing every free slot here
// would spread the removed slot's type onto siblings that never carried it and
// inflate their typed degree.
func (g *Graph[N, W]) reassertPairLabelsLocked(k edgeKey, ids []LabelID, tx *writeCtx) {
	for _, lid := range ids {
		g.repairEdgeLabelLocked(k, lid, tx)
	}
}

// repairEdgeLabelLocked re-establishes lid as carried by the pair k, placing it
// on the FIRST free column-typed slot or, when there is none, in overflow. It is
// the single-carrier counterpart of [Graph.setEdgeLabelLocked] and carries the
// same lock requirement: the caller must hold k's edge-label shard write lock.
// A no-op when the pair already carries lid.
func (g *Graph[N, W]) repairEdgeLabelLocked(k edgeKey, lid LabelID, tx *writeCtx) {
	enc := encodeSlotLabel(lid)
	free, present := g.columnTypedSlots(k.src, k.dst, lid, enc, tx)
	if tx.doomed() {
		return
	}
	if len(free) > 0 {
		_, err := g.adj.Writer(tx.adjTx()).SetEdgeLabelSlotsAt(k.src, k.dst, free[:1], enc)
		_ = adjErr(tx, err)
		return
	}
	if present {
		return
	}
	sh := g.edgeLabelShardFor(k)
	if g.addOverflowVersioned(sh, k, lid, tx) {
		g.edgeLabelOverflowActive.Add(1)
	}
}

// RemoveAllEdgesFrom removes all edges incident from src in O(d) time for a
// degree-d hub, rather than the O(d²) cost of d sequential [Graph.RemoveEdge]
// calls. After clearing the adjacency layer it also clears the per-pair edge
// state (labels, properties, handles, instance records, CREATE counters) for
// every endpoint pair that src was involved in, exactly as [Graph.RemoveEdge]
// does for each individual edge.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on src, any neighbour, any adjacency
// entry the removal replaces, or any per-edge record of a pair it retires. The
// refusal is retryable.
//
// RemoveAllEdgesFrom is safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) RemoveAllEdgesFrom(src N) error {
	if g.bdata != nil {
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			return bwRemoveAllEdgesFrom(ctx, w, src)
		})
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error {
		g.removeAllEdgesFromInfo(src, tx)
		return nil
	})
}

// removeAllEdgesFromInfo is [Graph.RemoveAllEdgesFrom] inside write transaction
// tx; tx is nil only on a graph whose versioning substrate is disarmed. Its work
// runs in the order [Graph.removeArcInfo] documents, every pair being its last.
//
// It reports whether the removal was APPLIED. FALSE means tx hit a write-write
// conflict and NOTHING was mutated, or there was nothing to remove — the same
// signal [Graph.removeEdgeByHandleInfo] returns, and callers that journal an
// inverse must consult it before recording one (rmp #2694).
func (g *Graph[N, W]) removeAllEdgesFromInfo(src N, tx *writeCtx) bool {
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return false
	}
	nbs, _ := g.adj.LoadEntry(srcID)
	if len(nbs) == 0 {
		// Nothing stored to remove. That is a verdict of "nothing to do" only
		// once the adjacency head admits tx and nothing is VISIBLE to it either
		// (ACID audit round 6, finding C1): the stored entry may be showing a
		// peer's uncommitted removal, whose abort would restore the arcs under
		// an acknowledged removal that took no claim and logged nothing.
		if tx == nil {
			return false
		}
		if err := g.adjVer.admits([2]graph.NodeID{srcID}, 1, tx); err != nil {
			return false
		}
		// Read after the admit through a view no earlier read of tx has pinned
		// ([Graph.admittedRead], rmp #3032).
		var cs Snapshot
		if len(g.EntryViewAsOf(srcID, g.admittedRead(&cs, tx)).Neighbours) == 0 {
			return false
		}
	}

	// THE BULK ARC REMOVAL IS STILL AN ARC REMOVAL (rmp #2694).
	//
	// It is the same NON-COMMUTATIVE adjacency write [Graph.removeEdgeInfo] and
	// [Graph.removeEdgeByHandleInfo] both guard. It does not remove the arcs THIS
	// transaction can see: [AdjList.removeAllEdgesFromTx] publishes a nil entry,
	// so without the claim it would wipe the whole slot INCLUDING a concurrent
	// transaction's in-flight append (measured: a rolled-back edge survived both
	// rollbacks, `[ACID_CONSISTENCY] edge-count mismatch: oracle=3 engine=4`, seed
	// 29 of [sim.RunMVCCSessions] at ticks 60 and 61).
	//
	// src is claimed FIRST and its neighbours read AFTER, so the set the side
	// stores are cleared for is the set the adjacency removal takes out: from the
	// claim on, no claiming writer can append to src (rmp #2947). Each destination
	// is claimed too: a concurrent delete of the destination decides from its
	// in-edges, so the arc's removal must collide with it (rmp #2884).
	if tx != nil {
		if err := g.adjVer.noteExclusive(srcID, tx); err != nil {
			return false
		}
		nbs, _ = g.adj.LoadEntry(srcID)
		if len(nbs) == 0 {
			return false
		}
	}
	dstIDs := slices.Clone(nbs)
	slices.Sort(dstIDs)
	dstIDs = slices.Compact(dstIDs)
	if tx != nil {
		for _, dstID := range dstIDs {
			if dstID == srcID {
				continue // a self-loop's destination is src, claimed above
			}
			if err := g.adjVer.noteExclusive(dstID, tx); err != nil {
				return false
			}
		}
	}

	// The side stores of every pair, before the adjacency (see removeArcInfo).
	for _, dstID := range dstIDs {
		g.clearPairSides(edgeKey{src: srcID, dst: dstID}, tx)
		if tx.doomed() {
			return false
		}
	}

	// Bulk-remove from the adjacency layer.
	if h := g.edgeRemovalHookForTest; h != nil && tx.implicit() {
		h(false)
	}
	if err := g.adj.Writer(tx.adjTx()).RemoveAllEdgesFrom(src); err != nil {
		_ = adjErr(tx, err)
		return false
	}
	if h := g.edgeRemovalHookForTest; h != nil && tx.implicit() {
		h(true)
	}
	// Deferred so the bump follows the LAST write to epoch-keyed state below; see
	// [Graph.RemoveEdge].
	defer g.topoGeneration.Add(1)
	for _, dstID := range dstIDs {
		g.clearPairCreateCount(edgeKey{src: srcID, dst: dstID})
	}
	return true
}

// clearPairSides drops the per-pair VERSIONED side state of k — its overflow
// relationship types and every per-handle and per-ordinal label and property
// record — once the pair's last edge is going away. The coarse, src-keyed edge
// label index (g.edgeIdx) is intentionally left untouched: it is read only as an
// over-approximation that the executor verifies against the authoritative
// per-pair labels, so a stale entry can cost at most a filtered-out candidate,
// never a wrong result.
//
// It reports whether the drop was applied. FALSE means tx hit a write-write
// conflict on one of the stores (rmp #2300): the conflict is recorded on the
// transaction, the store that refused keeps its data, and the transaction can no
// longer commit. The stores take separate locks, so a refusal part-way leaves the
// earlier ones dropped — as versions of a doomed transaction, which its abort
// withdraws. Its callers run it BEFORE the adjacency removal, which no abort
// withdraws, so a refusal here leaves the adjacency untouched (rmp #2947); the
// unversioned CREATE counters are dropped afterwards by [Graph.clearPairCreateCount].
//
// The slot half of the pair's label set needs no clear: the labels on the
// pair's adjacency slots go with the slots themselves.
//
// Edge properties need no explicit per-pair clear either: they live ONLY on the
// adjacency slots, and the removed slot's columnar cells are dropped in lockstep
// by the adjlist compaction (CompactSlot) — re-creating an edge between the same
// endpoints starts from an absent column slot, exactly as the old map-delete
// guaranteed.
func (g *Graph[N, W]) clearPairSides(k edgeKey, tx *writeCtx) bool {
	lsh := g.edgeLabelShardFor(k)
	lsh.mu.Lock()
	dropped := g.clearOverflowVersioned(lsh, k, tx)
	lsh.mu.Unlock()
	if tx.doomed() {
		// clearOverflowVersioned refused; it recorded the conflict and left the
		// overflow list alone.
		return false
	}
	if dropped > 0 {
		g.edgeLabelOverflowActive.Add(int64(-dropped))
	}
	// Drop the stable-handle keyed per-instance types for the pair too,
	// matching the per-pair hygiene above: once the last edge between the
	// endpoints is gone, no handle for the pair can be resolved again, so
	// re-creating an edge between the same endpoints must not resurrect a
	// removed edge's per-handle type. Its properties left with its slot.
	hlsh := g.edgeHandleLabelShardFor(k)
	hlsh.mu.Lock()
	ok := g.pushHandleLabelVersionsForPair(hlsh, k, tx)
	if ok {
		delete(hlsh.m, k)
	}
	hlsh.mu.Unlock()
	if !ok {
		return false
	}
	// Drop the per-CREATE-instance label and property stores. Without these,
	// re-creating an edge between the same endpoints after RemoveEdge would
	// resurrect the removed edge's per-instance labels and properties.
	ilsh := g.edgeInstanceLabelShardFor(k)
	ilsh.mu.Lock()
	ok = g.pushInstanceLabelVersionsForPair(ilsh, k, tx)
	if ok {
		delete(ilsh.m, k)
	}
	ilsh.mu.Unlock()
	if !ok {
		return false
	}
	ipsh := g.edgeInstancePropShardFor(k)
	ipsh.mu.Lock()
	ok = g.pushInstancePropVersionsForPair(ipsh, k, tx)
	if ok {
		delete(ipsh.m, k)
	}
	ipsh.mu.Unlock()
	return ok
}

// clearPairCreateCount drops k's CREATE multiplicity counter, so re-creating an
// edge between the same endpoints starts the counter fresh at 1. The counter is
// not versioned, so this is the last write of a pair's removal, after every
// write that can be refused (rmp #2947, audit F1).
func (g *Graph[N, W]) clearPairCreateCount(k edgeKey) {
	ccsh := g.edgeCreateCountShardFor(k)
	ccsh.mu.Lock()
	delete(ccsh.m, k)
	ccsh.mu.Unlock()
}

// EdgeWeight returns the weight of the first edge from src to dst and true when
// such an edge exists, or the zero weight and false otherwise. When several
// parallel edges connect the pair it returns the weight of the first slot, which
// is sufficient for the executor's transaction-undo path: it captures the weight
// of an edge before a failed write query removes it so the inverse [Graph.AddEdge]
// restores the same weight.
//
// EdgeWeight performs an O(out-degree) scan of src's adjacency and allocates
// nothing. It is safe for concurrent use under the same lock-free adjacency
// snapshot contract as [adjlist.AdjList.LoadEntry].
//
// For a weightless graph (adjlist.Config.Weightless) the adjacency carries no
// weights column, so a present edge reports the zero value of W with ok=true.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
func (g *Graph[N, W]) EdgeWeight(src, dst N) (W, bool) {
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.EdgeWeightAsOf(src, dst, g.latestCommitted(&cs))
}

// EdgeWeightAsOf is [Graph.EdgeWeight] as the pair stood at snap. A nil
// snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
func (g *Graph[N, W]) EdgeWeightAsOf(src, dst N, snap *Snapshot) (W, bool) {
	var zero W
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return zero, false
	}
	dstID, ok := g.adj.Mapper().Lookup(dst)
	if !ok {
		return zero, false
	}
	v := g.EntryViewAsOf(srcID, snap)
	nbs, ws := v.Neighbours, v.Weights
	for i, nb := range nbs {
		if nb == dstID {
			// A weightless graph (adjlist.Config.Weightless) carries no weights
			// column, so ws is nil; the edge exists with the zero weight.
			if ws == nil {
				return zero, true
			}
			return ws[i], true
		}
	}
	return zero, false
}

// SetNodeLabel attaches label to n, inserting n if needed. Returns
// the error from the underlying [adjlist.AdjList.AddNode] when the responsible
// shard is at [adjlist.Config.MaxShardCapacity], or [ErrIndexedRawWrite].
//
// Index maintenance: SetNodeLabel writes the graph directly and delivers no
// change to the secondary indexes, which only the engine's write path maintains.
// While any index is registered on, or being built for, [Graph.IndexManager] it
// is refused with [ErrIndexedRawWrite] and changes nothing; label an indexed
// graph through the engine, or before its first index is created.
//
// It refuses a label longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748).
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the node's labels or existence. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) SetNodeLabel(n N, name string) error {
	if g.bdata != nil {
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			return bwSetNodeLabel(ctx, w, n, name)
		})
	}
	if err := CheckToken("node label", name); err != nil {
		return err
	}
	if err := g.refuseIndexedRawWrite(); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error { return g.setNodeLabelInfo(n, name, tx) })
}

// setNodeLabelInfo is [Graph.SetNodeLabel] with an explicit commit record.
//
// info is the transaction's shared record, or nil for an autocommit write —
// which is what the exported method passes, matching the single-statement
// transaction semantics the Go API already documents. It is threaded rather
// than looked up so a transaction's deltas all point at ONE record and its
// commit is a single store (rmp #2278).
func (g *Graph[N, W]) setNodeLabelInfo(n N, name string, tx *writeCtx) error {
	// The token bound runs before the node is interned, so a refused label
	// creates no node either (rmp #2748).
	if err := CheckToken("node label", name); err != nil {
		return err
	}
	// ONE mapper shard acquisition, not two (rmp #2360). Mapper.Intern already
	// RETURNS the id it assigned, and [adjlist.AdjList.AddNode] is exactly
	// `mapper.Intern(n); return nil` — so the Lookup that used to follow it re-took
	// the same shard's lock to re-resolve a key the intern had just resolved. The id
	// is identical by construction: the mapper's slot assignment is permanent by
	// contract, so interning a key twice yields the same NodeID, and reading it from
	// the intern is the same value the Lookup returned.
	//
	// The reference engines do not pay this either: PostgreSQL and InnoDB resolve a
	// tuple's identity once per write, and Memgraph's accessor carries the vertex
	// pointer rather than re-looking it up per store.
	//
	// Interned through [Graph.internEndpoint], so a node this write CREATES is
	// born at the transaction's instant and withdrawn with it on abort (ACID
	// audit round 6).
	id := g.internEndpoint(n, tx)
	if tx.doomed() {
		return tx.err()
	}
	lid := g.reg.intern(name)
	sh := g.nodeLabelShardFor(id)
	sh.mu.Lock()
	// labelBag is stored by value: read it out, mutate, write it back under the
	// shard lock. The write-back is load-bearing — add may grow or promote the
	// bag's backing storage, so the updated header must be re-stored.
	bag := sh.m[id]
	// P0 MVCC spike (rmp #2275), inert unless armed.
	if g.labelDeltasEnabled() {
		// Write-write conflict (rmp #2300), tested against THIS transaction's
		// snapshot — which travels in tx rather than being looked up on the
		// graph, so a concurrent writer is never tested against a transaction
		// that is not its own (rmp #2301). Checked before deltaStamp so a
		// doomed write allocates no commit record.
		//
		// THE TEST RUNS UNCONDITIONALLY, and that is the fix for rmp #2354.
		//
		// It used to sit inside the `!bag.has(lid)` guard below, on the reasoning
		// that only a write which RECORDS a version can conflict. That reasoning
		// compares against the RAW STORED bag, which already carries other
		// in-flight transactions' eager writes, so a peer's UNCOMMITTED add of the
		// same label made has() true and skipped the test — and with it the delta.
		// The write then reported SUCCESS having applied nothing, and when the peer
		// rolled back its label went with it:
		//
		//	T1: SET n:Acct (eager write puts :Acct in the raw bag), uncommitted
		//	T2: SET n:Acct → has() is true ⇒ no conflict, no delta, bag.add a no-op
		//	T2: COMMIT → nil
		//	T1: ROLLBACK → its undo strips :Acct
		//	final state: n carries NO :Acct, yet T2 was told it committed.
		//
		// Measured exactly that (TestLabelStore_ConcurrentAddThenPeerRollback):
		// an acknowledged commit that applied nothing, which is a LOST UPDATE.
		// This is the identical defect rmp #2324 fixed for the node-PROPERTY store,
		// whose comment in graph/lpg/property.go records the same reasoning failing
		// there; the label store kept the guard.
		//
		// Testing the head first cannot reintroduce a spurious abort. MERGE's MATCH
		// branch re-asserts a label it just read, and the head it re-asserts over is
		// its OWN write or an older committed one — visible either way, so no
		// conflict. A head that is NOT visible means another transaction changed
		// this node's labels underneath, and refusing that is the correct answer.
		if head := sh.headStamp(id); tx.conflicts(head) {
			sh.mu.Unlock()
			return tx.conflictErr(mvcc.StoreNodeLabels, head)
		}
	}
	// Record the undo BEFORE mutating, and only when the label is not already
	// present — re-asserting a label the node already carries changes nothing, so a
	// delta for it would be a version that never existed. MERGE's MATCH branch
	// re-asserts labels on every match, so this guard is what keeps a delta per
	// WRITE rather than a delta per statement. Only the DELTA is guarded; the
	// conflict test above is not (rmp #2354).
	versioned := false
	if g.labelDeltasEnabled() && !bag.has(lid) {
		ci, ts := g.deltaStamp(tx.record())
		sh.pushLabelDelta(id, undoRemoveLabel, lid, ci, ts, &g.labelDeltaActive, &g.labelChurn)
		tx.noteSide(sideNodeLabels, uint64(id), 0, 0)
		versioned = true
	}
	bag.add(lid)
	sh.setBag(id, bag)
	// Withdraw any pending removal for this entry BEFORE adding it, not after.
	// Re-attaching a label the same statement stripped is what a ROLLBACK does, and a
	// surviving deferred removal would delete the restored entry at the next sweep.
	//
	// The ORDER is load-bearing against the background vacuum (rmp #2308).
	// Cancel-then-add makes this path and [Graph.applyDeferredIndexRemovals] mutually
	// exclusive on idxDeferred.mu in both interleavings, so the bitmap can only ever
	// end up a superset of the truth. Add-then-cancel lost the entry outright when the
	// sweep landed in between; the failure is spelled out at
	// applyDeferredIndexRemovals.
	//
	// MAKING IT CONDITIONAL on the label having been absent was tried for rmp #2326
	// and is NOT justified: the cancel keys on (lid, id) with no transaction identity,
	// which looks like it could withdraw a concurrent transaction's removal, but the
	// bag read and the cancel are both reached under the shard lock, and the
	// regression test written for that theory did not discriminate — it passed against
	// the unconditional form. See rmp #2326, which records the hypothesis as UNPROVEN
	// rather than fixed.
	//
	// BOTH RUN UNDER THE SHARD LOCK, with the bag write (rmp #2326). They used to run
	// after sh.mu.Unlock(), which left a window in which the bag said the label was
	// PRESENT and the bitmap did not yet contain it — and that is the UNRECOVERABLE
	// direction: a present-time reader taking the raw bitmap misses the node
	// entirely, which is a lost row rather than an over-report. The removal path has
	// the mirror-image window and is closed the same way. The bag and the index must
	// transition together or a reader can observe one without the other; before
	// rmp #2308 the visibility barrier hid both windows.
	//
	// THE CANCEL IS ONLY FOR A NODE THAT STAYS (rmp #2964). A label re-asserted
	// on a node whose retirement is in flight — its removals deferred by the strip
	// that runs BEFORE the tombstone flip — or done withdrew that retirement's
	// removal and left the deleted node in the bitmap for good, returned by every
	// present-time label scan after the death record was reclaimed. So a dead node
	// cancels nothing, and a retirement's own removals are withdrawn only by a
	// revival ([Graph.restoreLabelBitmaps]).
	indexable := !g.IsTombstonedStored(id)
	if indexable {
		g.cancelDeferredIndexRemoval(uint32(lid), id, false)
	}
	// THE BITMAP ADD LEAVES THE SHARD LOCK WHEN, AND ONLY WHEN, ANOTHER WRITER
	// IS ALREADY IN THE SAME WINDOW (rmp #2681). The paragraph above still
	// holds: what it forbids is a window a reader can OBSERVE, not the two
	// stores moving at different instants. When the add is hoisted the window is
	// closed by idxAddActive instead of by the lock.
	//
	// # Why it has to leave
	//
	// [label.Index.Add] takes the index's own process-global mutex. Taking it
	// while holding a shard lock is a lock convoy: the holder can PARK there,
	// and at 64 goroutines on ten cores the park-and-reschedule is tens of
	// microseconds in which this shard is closed to everyone. Measured with the
	// committed contention instrument (bench/contention, 2026-09-01, Apple M4,
	// 10 cores, cypher-write-mem@64): the shard lock accounted for 14.62 s of
	// 19.22 s of mutex delay while the index's own lock accounted for 0.70 s, so
	// the shard lock was not itself hot — it was held across somebody else's
	// queue. Only 1.95 us per write of that hold was CPU.
	//
	// # Why it leaves only under contention, and how that is detected
	//
	// Hoisting unconditionally is a LOSS below oversubscription, because the
	// shard lock doubles as admission control on the index lock: at 8 goroutines
	// on 10 cores, where no convoy forms, releasing first let more writers arrive
	// at the index mutex at once and cost 4.07% of throughput. Measured, and the
	// counter was measured separately and is not the cause: an arm that raised
	// and lowered idxAddActive but kept the add inside the lock ran at 726 531
	// ops/s against a 719 498 ops/s baseline.
	//
	// So the decision is taken per write, from the one signal that answers the
	// question directly: is another versioned label write in this same window
	// right now? idxAddActive is raised for the whole of this region in BOTH
	// branches, so it is a live count of writers in it, and a post-increment
	// above one means this write has company and would queue. Below
	// oversubscription that is rare and the add stays inside the lock; at 64 and
	// above it is the common case and the convoy is broken. No threshold is
	// tuned and no core count is consulted: the contention measures itself.
	//
	// # Why the hoisted window cannot be observed
	//
	// Two facts close it, and both are established here rather than assumed:
	//
	//  1. idxAddActive is raised UNDER this lock, so it is already non-zero for
	//     any reader that can see the bag write, and it stays non-zero until the
	//     bitmap agrees. [Graph.labelBitmapNeedsFilter] answers yes while it is,
	//     for a present-time reader as much as for a snapshot one — which is the
	//     half rmp #2308 and rmp #2326 found missing on the removal side.
	//  2. The node is in the SUSPECT set for the whole window, because this write
	//     pushed a delta into sh.d a few lines above and nothing can reclaim it
	//     while tx is open: a writer registers with the horizon ([Graph.beginWrite]),
	//     so the reclamation watermark cannot pass its own start. So
	//     [Graph.correctBitmapOver] visits the node and takes its
	//     `!present && should` branch, ADDING the member the raw bitmap has not
	//     got yet.
	//
	// Together they turn the one direction rmp #2308 called unrecoverable — the
	// bag says PRESENT and the bitmap does not — into a correction the reader
	// makes for itself.
	//
	// # Why only a VERSIONED write may hoist
	//
	// `versioned` is exactly "this call pushed a delta", and it is what supplies
	// fact 2. The other cases keep the old ordering:
	//
	//   - the label was ALREADY in the bag: no delta, but also nothing to
	//     publish — the bitmap already carries the entry, so Add is a no-op and
	//     there is no window to close.
	//   - deltas disarmed, or a direct Go-API write with no transaction
	//     (tx == nil): no delta, or one a sweep may reclaim at once because no
	//     open transaction holds the horizon back.
	//
	// A concurrent REMOVAL cannot slip into the window either. A transactional
	// one is refused by its own conflict test, because the head this write just
	// pushed is uncommitted and therefore invisible to it. A direct Go-API one
	// defers its bitmap removal with a stamp NEWER than this transaction's start,
	// and the sweep collects only what the watermark has passed — which this
	// transaction is holding back. Either way the sweep cannot remove an entry
	// this add is about to re-assert.
	// A DEAD NODE IS NEVER PUT INTO A LABEL BITMAP (rmp #2687).
	//
	// The bag write above is unconditional and must stay so: a tombstoned node
	// keeps its labels precisely so [Graph.revive] can restore them through
	// [Graph.restoreLabelBitmaps]. The BITMAP is the part that must not carry it —
	// that is the whole contract [Graph.stripLabelBitmaps] exists to uphold, "so
	// label-index consumers see the node as absent without consulting
	// IsTombstoned". Adding the entry back for a node that is already dead breaks
	// it, and breaks it PERMANENTLY: the delta this write pushed keeps the node
	// correctable only until the reclaimer takes it, after which the entry is in
	// no suspect source and every present-time reader is handed a deleted node.
	//
	// MEASURED, deterministically: tombstone a node, then label it, then
	// ReclaimNow — LabelBitmapAsOf(lid, nil) reports it. That sequence is not
	// hypothetical, it is the shape recovery replays, which applies the snapshot's
	// tombstone set BEFORE the snapshot's labels while the label capture walks the
	// mapper (tombstoned slots included) and the label bag survives tombstoning.
	// Pinned by TestDeleteVisibility_LabellingADeadNodeDoesNotIndexIt.
	//
	// The check is the lock-free accelerator, whose zero fast path costs one
	// atomic load on a graph that has never deleted anything, and it is taken
	// under the shard lock so it is ordered against the bag write it guards. It is
	// read once, above, for the cancel and the add alike.
	gated := versioned && tx != nil && g.mvccArmed
	hoist := false
	if gated {
		hoist = g.idxAddActive.Add(1) > 1
	}
	if indexable && !hoist {
		g.nodeIdx.Add(uint32(lid), id)
	}
	sh.mu.Unlock()
	if indexable && hoist {
		g.nodeIdx.Add(uint32(lid), id)
	}
	// A RETIREMENT THAT FLIPPED THE TOMBSTONE AFTER THE CHECK ABOVE (rmp #2947,
	// audit F5). The node was alive when indexable was read, and dead by the time
	// the entry went in: its retirement stripped the labels its bag held when it
	// began, and this label was not among them. Re-read after the add, and retire
	// the entry the add just made exactly as the strip would have — a deferred
	// removal marked as a retirement's, which only a revival withdraws. The
	// retirement re-reads the bag after its flip for the opposite order
	// ([Graph.removeNodeInfo]); between the two re-reads one of them always sees
	// the other, so no order leaves a dead node in the bitmap.
	if indexable && g.IsTombstonedStored(id) {
		if !g.deferLabelIndexRemoval(uint32(lid), id, tx, true) {
			g.nodeIdx.Remove(uint32(lid), id)
		}
	}
	if gated {
		g.idxAddActive.Add(-1)
	}
	// The write is CLAIMED in this store; now cross-check the existence store —
	// a pending DETACH DELETE of this node by another transaction refuses the
	// write, symmetrically with the delete's own label-head cross-check
	// (rmp #2444; ordering argument in mvcc_node_conflict.go).
	return g.crossCheckNodeLife(id, tx)
}

// RemoveNode marks the node n as removed. Subsequent reads through
// IsTombstoned / LiveOrder / TombstonedIDs treat n as absent. The underlying
// Mapper retains the slot (NodeID stability is a hard contract), but
// label, property, and adjacency reads on the tombstoned id remain
// safe; callers should also strip labels / properties / incident
// edges before calling RemoveNode so the tombstone reflects the
// fully-deleted node state. No-op when n was never interned or is
// already tombstoned.
//
// Index maintenance: RemoveNode delivers no change to the secondary indexes,
// which only the engine's write path maintains, so a node it retired stayed
// reachable through an index seek. While any index is registered on, or being
// built for, [Graph.IndexManager] it is refused with [ErrIndexedRawWrite] and
// changes nothing; delete from an indexed graph through the engine.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the node's existence, properties or labels, or on an arc
// touching it. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) RemoveNode(n N) error {
	if g.bdata != nil {
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			return bwRemoveNode(ctx, w, n)
		})
	}
	if err := g.refuseIndexedRawWrite(); err != nil {
		return err
	}
	return g.removeNodeDirect(n)
}

// removeNodeDirect is the direct removal behind [Graph.RemoveNode] and a
// [WriteView] over the zero [WriteTx]: [Graph.removeNodeInfo] as a
// single-operation transaction. Its admitted-report is the refusal itself, which
// the transaction records.
func (g *Graph[N, W]) removeNodeDirect(n N) error {
	return g.direct(func(tx *writeCtx) error {
		g.removeNodeInfo(n, tx)
		return nil
	})
}

// removeNodeInfo is [Graph.RemoveNode] with an explicit write transaction; tx is nil
// for a direct Go-API mutation, which is committed the instant it is made and takes
// no conflict check. See [writeCtx].
//
// It reports whether the removal was ADMITTED. FALSE means this transaction hit a
// write-write conflict and the node was NOT retired; the contract, and why a caller
// that journals an inverse must gate on it, are on [WriteView.RemoveNode] (rmp
// #2726). Every false return below is taken either before any mutation at all or
// on a path that has already DOOMED the transaction, so a false never leaves a
// half-applied retirement behind.
//
// A FALSE ALWAYS COMES WITH A DOOMED TRANSACTION. All four refusal doors —
// [Graph.noteNodeDied], the node-property head, the node-label head and
// [adjVersions.noteExclusive] — record the conflict through
// [writeCtx.conflictErr], whose own contract is that the transaction is doomed
// however the caller treats the return. Callers rely on this: the Cypher
// adapters leave the secondary-index fan-out enqueued ahead of the removal
// because a transaction that cannot commit discards that buffer instead of
// fanning it out.
func (g *Graph[N, W]) removeNodeInfo(n N, tx *writeCtx) bool {
	id, ok := g.adj.Mapper().Lookup(n)
	if !ok {
		// Nothing to remove and nothing refused, which is ADMITTED — the same
		// reading [WriteView.RemoveEdge] gives a removal of an absent edge.
		return true
	}
	// A node already tombstoned has nothing to remove, and the removal records
	// no death (ACID audit round 6, finding C2). It used to record one on the
	// dead node, and an abort withdrawing a lone death restores the node ALIVE,
	// because a death happens only to a living node: a refused removal of a
	// committed-dead node revived it in memory while recovery kept it dead.
	//
	// It still CLAIMS the node and cross-checks its labels and properties, as
	// the removal of a living node does below: a durable removal strips what
	// its transaction sees, replay strips what the log holds at its position,
	// and only a claim stops a label or property another transaction adds to
	// the dead node from committing ahead of the removal in between. The claim
	// is an existence stamp no reader consults ([Graph.noteNodeClaim]).
	if h := g.nodeRemovalEntryHookForTest; h != nil && tx != nil {
		h()
	}
	if g.mvccArmed && g.IsTombstonedStored(id) {
		if tx == nil {
			return true
		}
		if !g.noteNodeClaim(id, tx) {
			return false
		}
		if head := g.nodePropHeadFor(id); tx.conflicts(head) {
			_ = tx.conflictErr(mvcc.StoreNodeProperties, head)
			return false
		}
		if head := g.nodeLabelHeadFor(id); tx.conflicts(head) {
			_ = tx.conflictErr(mvcc.StoreNodeLabels, head)
			return false
		}
		return true
	}
	// THE ABORT WITHDRAWS THIS CREATION ITSELF (rmp #3122, #3123). See
	// [Graph.abortWithdrawsCreation]: retiring the node here would only record a
	// death, an exclusive adjacency claim and a tombstone that the abort then
	// withdraws again, one node at a time.
	if g.abortWithdrawsCreation(id, tx) {
		return true
	}
	// NO SCOPED CHURN HOLD (rmp #2963). The churn gate of every label in the bag
	// is raised before the first mutation by two holders that outlive the
	// retirement: the death claim below ([Graph.noteNodeDied] raises it before
	// it publishes the record), and the deferred strip, which raises it per
	// entry before the tombstone flip. Armed, tx is never nil — a direct write
	// runs as an implicit transaction — so the claim always precedes the strip
	// and the flip. The hold rmp #2686 took across the whole retirement covered
	// an autocommit window that no longer exists; it was removed with a
	// deterministic guard on the window
	// (TestRetireHold_GateRaisedAcrossStripAndFlip).
	var bagLids []LabelID
	if g.mvccArmed {
		// ONE bag read for the whole retirement: the death record's hold and the
		// bitmap strip need the same set.
		bagLids = g.nodeLabelBagLids(id)
	}
	claimed := false
	if g.mvccArmed && tx != nil {
		// CLAIM the death in the existence store BEFORE any mutation (rmp
		// #2444). The check-and-record runs under the life shard's lock, so a
		// concurrent node write either sees this claim on its own cross-check
		// or landed first and is seen by the cross-checks below — see
		// mvcc_node_conflict.go for the ordering argument. A refusal leaves
		// the graph untouched: before this, the death was noted only AFTER the
		// tombstone bitmap flipped and the label bitmaps were stripped, so a
		// delete that lost its conflict check had already mutated present
		// state that a rollback could not fully restore.
		if !g.noteNodeDied(id, tx, bagLids) {
			// NOTHING has been mutated: the claim runs before every write, which
			// is rmp #2444's ordering. Reporting the refusal is what stops the
			// caller journalling an inverse for a retirement that never happened
			// (rmp #2726).
			return false
		}
		claimed = true
		// CROSS-CHECK the node's other stores: a pending write by another
		// transaction on this node's properties or labels refuses the delete
		// (first-committer-wins, the node being the unit of conflict), exactly
		// as a second property write on the same node would be refused. The
		// death claim above stays with the transaction and is withdrawn by the
		// abort machinery if the transaction rolls back.
		if head := g.nodePropHeadFor(id); tx.conflicts(head) {
			_ = tx.conflictErr(mvcc.StoreNodeProperties, head)
			return false
		}
		if head := g.nodeLabelHeadFor(id); tx.conflicts(head) {
			_ = tx.conflictErr(mvcc.StoreNodeLabels, head)
			return false
		}
		// Claim the node's adjacency EXCLUSIVELY: a pending edge append touching
		// this node (either endpoint — appends stamp both since rmp #2444) is a
		// write this removal may not step over, and the claim is what a racing
		// append's own cross-check sees. noteExclusive records the conflict on
		// the transaction itself.
		if err := g.adjVer.noteExclusive(id, tx); err != nil {
			return false
		}
		if h := g.nodeRemovalClaimedHookForTest; h != nil && tx.implicit() {
			h()
		}
	}
	died := false
	defer func() {
		// Outside the tombstone lock, for the lock-order reason given on
		// [Graph.revive]. A reader older than this instant must still SEE the
		// node, and the bitmap alone cannot tell it that. The claim-first path
		// above already recorded the death; the autocommit path (tx == nil)
		// records it here, at the flip, exactly as before.
		if died {
			if !claimed {
				g.noteNodeDied(id, tx, bagLids)
			}
			g.reclaimAfterDirectWrite(tx)
		}
	}()
	// THE INDEX ENTRIES ARE RETIRED BEFORE THE IDENTITY IS (rmp #2687).
	//
	// [Graph.NodeExistsAsOf] with a nil snapshot IS `!IsTombstoned(id)`, so for a
	// PRESENT-TIME reader the tombstone bitmap is the authority on existence and
	// the label bitmap is a candidate set derived from it. The two therefore have
	// to change over at ONE instant, and they did not: the flip came first and
	// the strip after, and in between the node was dead, still in every label
	// bitmap, and present in NO suspect source — so
	// [Graph.labelBitmapAsOfFiltered] took its short-circuit and handed the dead
	// node to the reader. [exec.NodeByLabelScan] emits every member of that
	// bitmap and consults no tombstone, so the row reached the caller: an ACID
	// Consistency break, reachable from the plain Go API.
	//
	// DEFERRAL is what makes moving the registration here a closure of that
	// window rather than a trade for the mirror one. While versioning is armed
	// the strip REMOVES NOTHING. It records a deferred removal, which raises
	// idxPendingActive and so makes every present-time reader from this instant
	// on take the correction, and puts the node in the suspect set the correction
	// walks — while leaving the entry physically in the bitmap until the
	// watermark passes it. So between here and the flip the correction re-checks
	// the node, finds it ALIVE, and keeps it; from the flip on the same re-check
	// finds it dead and drops it. The changeover is the flip itself, in both
	// directions, with no window on either side.
	//
	// PRIOR ART, and it agrees. PostgreSQL states this ordering as an invariant
	// rather than an optimisation: VACUUM removes a dead tuple's INDEX entries
	// before the heap line pointer is marked LP_UNUSED, "to preserve a basic
	// invariant that all index AMs rely on: no extant index tuple can ever be
	// allowed to contain a TID that points to an LP_UNUSED line pointer in the
	// heap" (src/backend/access/heap/vacuumlazy.c, REL_17_2). Memgraph arrives at
	// the same place from the other end — it removes the index entry at delete
	// time not at all, and its read-time filter is UNCONDITIONAL, because a
	// vertex's `deleted` flag and its delta pointer are the same word, read under
	// one shared lock (src/storage/v2/vertex.hpp, v3.9.0): a reader cannot
	// observe the death without also observing what corrects for it. GoGraph's
	// filter is CONDITIONAL — gated on the suspect set — which is exactly why the
	// registration has to precede the death here.
	//
	// The IMMEDIATE branches stay BELOW the flip, where they were. A removal that
	// cannot be deferred — a disarmed substrate, or an undo replay — takes the
	// entry out for real, and hoisting THAT above the flip would open the mirror
	// window: a live node absent from the index, with no correction on a disarmed
	// graph able to put it back. PostgreSQL's order is right for PostgreSQL
	// because its index is never authoritative; a disarmed GoGraph's is, so the
	// premise does not carry and the order must not be copied there.
	deferrable := g.indexRemovalDeferrable(tx)
	if deferrable {
		g.stripLabelBitmaps(id, bagLids, tx)
	}
	if h := g.retireStripFlipHookForTest; h != nil {
		h()
	}
	g.tombstoneMu.Lock()
	cur := g.tombstones.Load()
	if cur == nil || !cur.Contains(uint64(id)) {
		died = true
		var next *roaring64.Bitmap
		if cur == nil {
			next = roaring64.New()
		} else {
			next = cur.Clone()
		}
		next.Add(uint64(id))
		// THE COUNTER GOES UP BEFORE THE BITMAP GOES OUT (rmp #2687).
		//
		// [Graph.IsTombstoned] short-circuits on `tombstoneActive == 0` and its
		// comment claims that "a 0 observed here means no tombstone is committed".
		// With the store first that claim was FALSE for the width of one
		// instruction: the published bitmap already carried the id while the
		// counter still read zero, so IsTombstoned — which IS
		// NodeExistsAsOf(id, nil), the present-time authority on existence —
		// reported the node ALIVE while the bitmap said it was gone. MEASURED at
		// 19 disagreements in 2938 samples under -race, and it is what made
		// [Graph.correctBitmapOver] keep a retired node in a reader's answer.
		//
		// Raising it first can only ever OVER-count, which costs a reader the
		// bitmap probe it would have skipped and tells it the truth either way.
		// Both are under tombstoneMu, so no other writer interleaves.
		g.tombstoneActive.Add(1)
		g.tombstones.Store(next)
		// Tombstoning changes the LIVE edge topology every CSR-position-keyed
		// cache is derived from: csr.BuildFromAdjListLive omits the arcs incident
		// to a tombstoned node, so a cache built before this call describes a
		// graph that no longer exists. Bump the generation for exactly the reason
		// [Graph.BumpTopoGeneration] documents — a caller reaching RemoveNode
		// directly through the Go API has no enclosing Cypher statement to
		// attribute an edge-removal counter to, but the live topology still
		// changed. Without this a cached CSR (or edge-type filter) would serve
		// ghost edges for a logically-deleted node, which is the #1790 defect the
		// live filter exists to prevent.
		g.topoGeneration.Add(1)
	}
	g.tombstoneMu.Unlock()
	// Strip id from every label bitmap so label-index consumers see the
	// node as absent without consulting IsTombstoned (task #1409,
	// option a). This is a no-op when the caller already removed labels
	// via RemoveNodeLabel (the Cypher executor delete path), and
	// correct when RemoveNode is called directly via the Go API without
	// prior label removal.
	//
	// Reached only when the removal could NOT be deferred; the deferrable case
	// was registered ABOVE the flip, for the reason given there (rmp #2687).
	if !deferrable {
		g.stripLabelBitmaps(id, bagLids, tx)
	} else if died {
		// A LABEL SET BETWEEN THE STRIP AND THE FLIP (rmp #2947, audit F5). The
		// strip retired the labels the bag held when this retirement began; a
		// label set after that and before the flip went into its bitmap while the
		// node was still alive, so nothing retires it, and once the delta that
		// keeps the node correctable is reclaimed every present-time scan of that
		// label returns the dead node. Re-read the bag now that the flip is out
		// and retire whatever the strip did not see. A label set after the flip
		// is retired by its own writer, which re-reads the tombstone after its add
		// ([Graph.setNodeLabelInfo]).
		if late := lidsNotIn(g.nodeLabelBagLids(id), bagLids); len(late) > 0 {
			g.stripLabelBitmaps(id, late, tx)
		}
	}
	return true
}

// lidsNotIn returns the members of got that are not in had, or nil.
func lidsNotIn(got, had []LabelID) []LabelID {
	var out []LabelID
	for _, lid := range got {
		if !slices.Contains(had, lid) {
			out = append(out, lid)
		}
	}
	return out
}

// stripLabelBitmaps removes id from every label bitmap in lids.
// Called by RemoveNode to keep nodeIdx exact so consumers outside the
// Cypher executor do not need to consult IsTombstoned (task #1409).
//
// lids is the node's label bag as its caller read it. It is passed in rather than
// re-read because [Graph.removeNodeInfo] already needs the same set for the death
// record's churn hold. Nothing on this path writes the bag, but a peer may commit
// a label before the removal's claim is held; the durable store therefore strips
// again after the claim (store/txn applyOp, OpRemoveNode).
func (g *Graph[N, W]) stripLabelBitmaps(id graph.NodeID, lids []LabelID, tx *writeCtx) {
	if !g.mvccArmed {
		// The disarmed path never read the bag, so read it here.
		lids = g.nodeLabelBagLids(id)
	}
	for _, lid := range lids {
		// DEFERRED while versioning is armed: a reader older than the removal
		// must still find this node in the label bitmap, or it silently loses a
		// row. See mvcc_index.go. Marked as a retirement's removal, which only a
		// revival may withdraw (rmp #2964).
		if !g.deferLabelIndexRemoval(uint32(lid), id, tx, true) {
			g.nodeIdx.Remove(uint32(lid), id)
		}
	}
}

// restoreLabelBitmaps re-adds id to every label bitmap for labels still
// in the node's label bag. It is the inverse of [Graph.stripLabelBitmaps],
// called when a tombstoned node is revived via [Graph.AddNode]: the label
// bag survives tombstoning (only the bitmap is stripped), so reviving the
// node must restore those entries so label-index consumers observe the
// node again (task #1409).
func (g *Graph[N, W]) restoreLabelBitmaps(id graph.NodeID) {
	sh := g.nodeLabelShardFor(id)
	sh.mu.RLock()
	bag := sh.m[id]
	lids := make([]LabelID, 0, bag.len())
	bag.forEach(func(lid LabelID) {
		lids = append(lids, lid)
	})
	sh.mu.RUnlock()
	for _, lid := range lids {
		// Withdraw the retirement's pending removal BEFORE the add, in the
		// cancel-then-add order [Graph.setNodeLabelInfo] keeps against the sweep
		// (rmp #2308). Without it the removal deferred when the node was retired
		// still fired at the next sweep and took the restored entry out, so a
		// revived node carrying the label vanished from every label scan
		// (rmp #2964, the mirror of the retirement case).
		g.cancelDeferredIndexRemoval(uint32(lid), id, true)
		g.nodeIdx.Add(uint32(lid), id)
	}
}

// TombstonedIDsStored returns the NodeIDs currently marked removed via
// [Graph.RemoveNode], in ascending order. The result is a fresh slice the
// caller owns; an empty (never-deleted) graph returns a zero-length slice.
// Used by the snapshot writer to persist the tombstone set durably so node
// deletions survive a store reopen.
//
// TombstonedIDsStored is safe for concurrent use: it loads the immutable
// published bitmap once and reads it without any lock.
//
// It reads the STORED state, which includes every uncommitted removal and
// revival: the read a writer and the versioned readers need. Every other
// caller wants [Graph.TombstonedIDs], which reads the newest committed state
// (rmp #2965, round 6).
func (g *Graph[N, W]) TombstonedIDsStored() []graph.NodeID {
	bm := g.tombstones.Load()
	if bm == nil {
		return []graph.NodeID{}
	}
	// roaring64 stores ids in ascending order, so ToArray already yields the
	// ascending sequence the snapshot writer expects — no explicit sort.
	arr := bm.ToArray()
	out := make([]graph.NodeID, len(arr))
	for i, v := range arr {
		out[i] = graph.NodeID(v)
	}
	return out
}

// TombstoneCountStored returns the number of NodeIDs currently marked removed.
// It reads a lock-free counter, so it is cheap enough to gate the optional
// emission of the snapshot tombstone component on every checkpoint.
//
// TombstoneCountStored is safe for concurrent use.
//
// It reads the STORED state, which includes every uncommitted removal and
// revival: the read a writer and the versioned readers need. Every other
// caller wants [Graph.TombstoneCount], which reads the newest committed state
// (rmp #2965, round 6).
func (g *Graph[N, W]) TombstoneCountStored() int { return int(g.tombstoneActive.Load()) }

// OutDegree returns the number of out-neighbours of src that a traversal would
// visit, without enumerating them. ok is false when src is not interned; a node
// with no outgoing edges reports (0, true).
//
// It exists so a degree-answerable question — "does this node have any outgoing
// :KNOWS edge?", "how many does it have?" — costs a counter read rather than an
// expansion. The audit that motivated it measured `COUNT { (a)-[:K]->(:P) } > 0`
// at 88× a bare label scan per outer row, because the count was reached by
// enumerating every neighbour in order to compare against zero.
//
// # Live-node semantics
//
// Unlike [github.com/FlavioCFOliveira/GoGraph/graph/adjlist.AdjList.OutDegree],
// which counts adjacency slots, this method excludes edges whose far endpoint has
// been tombstoned. That is the difference that makes it substitutable for a
// traversal: [Graph.RemoveNode] tombstones a node and strips it from the label
// bitmaps but does NOT remove the incident edges other nodes hold, so a raw slot
// count would include an edge to a node the query layer treats as absent.
//
// The result is the out-degree only: in-degree is not an adjacency-local
// quantity and is served by the reverse CSR.
//
// # Cost
//
// O(1) when the graph holds no tombstones, which is the common case — the
// tombstone set is consulted through one lock-free counter, and on zero the
// adjacency column length is returned directly. O(d) in the node's degree once
// anything has been deleted, since each far endpoint must then be checked.
//
// # Concurrency
//
// Safe for concurrent use with readers and writers, and lock-free.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
func (g *Graph[N, W]) OutDegree(src N) (int, bool) {
	if g.tombstoneActive.Load() == 0 {
		return g.adj.OutDegree(src)
	}
	return g.outDegreeFiltered(src, false, 0)
}

// OutDegreeByType is [Graph.OutDegree] restricted to edges whose relationship
// type is relType. ok is false when src is not interned.
//
// # Cost
//
// O(d) in the node's degree: the relationship type of each slot must be resolved
// to decide which edges match. No allocation, and — on a graph with no overflow
// labels, which is every Cypher-built one — no lock and no access beyond src's own
// columns and the per-handle records of its typed slots.
//
// It routes through the same walk as [Graph.OutDegreeByTypeBoundedByID] rather
// than reading the adjacency label column directly. The column alone is not the
// whole per-slot truth — a Cypher-created edge records its type against its
// stable handle — so the column-only count reported 1 for three Cypher-created
// parallel :K edges where 3 was correct, and 0 for a type that had spilled to the
// pair's overflow list. Sharing the walk is what makes the bounded and unbounded
// forms unable to disagree about WHICH edges count, which is the contract their
// documentation rests on (rmp #2241/#2258).
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
func (g *Graph[N, W]) OutDegreeByType(src N, relType LabelID) (int, bool) {
	return g.outDegreeFiltered(src, true, relType)
}

// outDegreeFiltered counts src's out-edges excluding tombstoned endpoints, and
// when byType is set also restricting to relType.
//
// For the UNTYPED count it is the slow path, taken only once the graph holds at
// least one tombstone; [Graph.OutDegree] answers from the column length otherwise.
// For the TYPED count it is the only path: resolving a slot's relationship type
// needs the slot's handle as well as its column entry, so there is no O(1)
// shortcut to fall back from (see [Graph.OutDegreeByType]).
//
// It counts by iterating src's neighbours through the adjacency's own iterator,
// so the population it walks is exactly the one [Graph.Neighbours] exposes and
// the two cannot drift apart.
func (g *Graph[N, W]) outDegreeFiltered(src N, byType bool, relType LabelID) (int, bool) {
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return 0, false
	}
	// Routed through the same body as the bounded walkers so a typed count is
	// resolved by HANDLE here too — otherwise the unbounded and bounded forms
	// would disagree about parallel edges, which is exactly the drift their
	// shared-predicate contract rules out (rmp #2241).
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.outDegreeMatchingByID(srcID, relType, byType, maxInt, nil, g.latestCommitted(&cs))
}

// OutDegreeByID is [Graph.OutDegree] keyed by an already-resolved
// [graph.NodeID]. Tombstoned far endpoints are excluded exactly as
// [Graph.OutDegree] excludes them, through the same predicate.
//
// It exists for the query layer, which holds ids and would otherwise pay an
// id → node-value → id round-trip (an array read plus a string hash) on every
// call; see [github.com/FlavioCFOliveira/GoGraph/graph/adjlist.AdjList.OutDegreeByID]
// for the measurement that motivated it.
//
// # Cost
//
// O(1) when the graph holds no tombstones; O(d) once anything has been deleted.
// A caller that only needs to know whether the degree reaches some bound should
// use [Graph.OutDegreeBoundedByID], which does not pay the full O(d) walk.
//
// # Concurrency
//
// Safe for concurrent use with readers and writers, and lock-free.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
func (g *Graph[N, W]) OutDegreeByID(srcID graph.NodeID) (int, bool) {
	return g.OutDegreeBoundedByID(srcID, maxInt)
}

// OutDegreeBoundedByID is [Graph.OutDegreeByID] with an early exit: it returns
// min(trueLiveOutDegree, limit) and stops as soon as limit live out-edges have
// been counted. A non-positive limit returns 0 without inspecting any edge, the
// correct answer for "at most zero".
//
// It is the untyped counterpart of [Graph.OutDegreeByTypeBoundedByID], and it
// exists because the untyped degree is only O(1) while the graph is free of
// tombstones. Once ANY node has been deleted — anywhere in the graph, related or
// not — the count has to exclude edges landing on a tombstone, which means
// walking the node's adjacency. Without a limit to stop it, that walk runs to the
// end of a supernode's column to answer a question a bounded caller settled after
// one edge: rmp #2265 measured `EXISTS { (a)-->() }` at degree 400 000 going from
// 2 µs to 2.243 ms — 1170×, permanent and graph-wide — after a single unrelated
// DELETE, purely because the caller's limit was replaced with maxInt here.
//
// # The cap counts LIVE edges only
//
// The limit is charged per edge that SURVIVES the liveness gate, never per slot
// inspected. That distinction is the whole correctness of the bound: a node whose
// first slots all point at tombstoned neighbours must keep walking past them, and
// a cap that counted slots would stop early and report a degree of zero for a node
// that has live edges further along its column. The gate and the cap are
// independent concerns, and [github.com/FlavioCFOliveira/GoGraph/graph/adjlist.AdjList.OutDegreeFuncBoundedByID]
// keeps them so.
//
// # Cost
//
// O(1) when the graph holds no tombstones; O(min(d, limit)) once anything has
// been deleted, where the min is taken over LIVE edges as described above — a
// column of tombstoned slots is still walked through.
//
// # Concurrency
//
// Safe for concurrent use with readers and writers, and lock-free.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
func (g *Graph[N, W]) OutDegreeBoundedByID(srcID graph.NodeID, limit int) (int, bool) {
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.OutDegreeBoundedByIDAsOf(srcID, limit, g.latestCommitted(&cs))
}

// OutDegreeBoundedByIDAsOf is [Graph.OutDegreeBoundedByID] as the node stood at
// snap. A nil snapshot reads the current value.
//
// The tombstone gate is NOT yet versioned: a node deleted after this reader
// started is still excluded. That is the candidate-set gap P4c (rmp #2290)
// closes; until then the visibility barrier is what keeps a read from
// straddling it.
//
// Safe for concurrent use.
func (g *Graph[N, W]) OutDegreeBoundedByIDAsOf(srcID graph.NodeID, limit int, snap *Snapshot) (int, bool) {
	if limit <= 0 {
		return 0, true
	}
	if _, interned := g.adj.Mapper().Resolve(srcID); !interned {
		return 0, false
	}
	// A nil snapshot reads the STORED entry, including uncommitted writes; the
	// present-state [Graph.OutDegreeBoundedByID] passes a committed-only one
	// (rmp #2965, round 5).
	v := g.EntryViewAsOf(srcID, snap)
	// Neighbour liveness at the read position, as in [Graph.outDegreeMatchingByID]
	// (rmp #2969): a snapshot also needs the filter whenever a life record exists.
	if g.tombstoneActive.Load() == 0 && (snap == nil || g.nodeLifeActive.Load() == 0) {
		return min(len(v.Neighbours), limit), true
	}
	n := 0
	for _, dst := range v.Neighbours {
		if !g.nodeExistsAt(dst, snap) {
			continue
		}
		n++
		if n >= limit {
			break
		}
	}
	return n, true
}

// OutDegreeByTypeBoundedByID is [Graph.OutDegreeByTypeBounded] keyed by an
// already-resolved [graph.NodeID]. See [Graph.OutDegreeByID].
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
func (g *Graph[N, W]) OutDegreeByTypeBoundedByID(srcID graph.NodeID, relType LabelID, limit int) (int, bool) {
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.OutDegreeByTypeBoundedByIDAsOf(srcID, relType, limit, g.latestCommitted(&cs))
}

// OutDegreeByTypeBoundedByIDAsOf is [Graph.OutDegreeByTypeBoundedByID] as the
// node stood at snap. A nil snapshot reads the current value.
//
// Safe for concurrent use.
func (g *Graph[N, W]) OutDegreeByTypeBoundedByIDAsOf(srcID graph.NodeID, relType LabelID, limit int, snap *Snapshot) (int, bool) {
	return g.outDegreeMatchingByID(srcID, relType, true, limit, nil, snap)
}

// slotCarriesTypeAsOf is [Graph.slotCarriesType] as the slot stood at snap. All
// three sources it consults are versioned, so the precedence between them —
// a handle record is authoritative, else the column, else the pair's
// overflow — is resolved at the reader's own instant rather than at the
// writer's.
func (g *Graph[N, W]) slotCarriesTypeAsOf(srcID, dst graph.NodeID, handle uint64, lbl, want uint32, relType LabelID, snap *Snapshot) bool {
	// A cell carrying the slot's instance type is a record (rmp #3305): the
	// record is authoritative, so the column and the overflow are not read.
	if il, ok := slotInstance(lbl); ok {
		if il == relType {
			return true
		}
		has, _ := g.handleMapHasLabelAsOf(srcID, dst, handle, relType, snap)
		return has
	}
	// The cell carries no instance type, so only the map can hold a record.
	if has, known := g.handleMapHasLabelAsOf(srcID, dst, handle, relType, snap); known {
		return has
	}
	if adjlist.LabelColumnValue(lbl) == want {
		return true
	}
	return g.pairOverflowHasTypeAsOf(srcID, dst, relType, snap)
}

// pairOverflowHasTypeAsOf is [Graph.pairOverflowHasType] as the pair stood at
// snap.
//
// The gate keeps its two halves for two different reasons: with no snapshot a
// graph that has never spilled a type takes no lock at all, and with one the
// version counter must be consulted too, because a type PRESENT for this reader
// may already have been removed from the live list.
func (g *Graph[N, W]) pairOverflowHasTypeAsOf(srcID, dstID graph.NodeID, lid LabelID, snap *Snapshot) bool {
	if g.edgeLabelOverflowActive.Load() == 0 &&
		(snap == nil || g.edgeLabelVersionActive.Load() == 0) {
		return false
	}
	k := edgeKey{src: srcID, dst: dstID}
	sh := g.edgeLabelShardFor(k)
	sh.mu.RLock()
	has := false
	for _, x := range g.overflowLabelsAsOf(sh, k, snap) {
		if x == lid {
			has = true
			break
		}
	}
	sh.mu.RUnlock()
	return has
}

// outDegreeMatchingByID is the shared walk behind [Graph.OutDegreeByTypeBoundedByID]
// and [Graph.OutDegreeMatchingBoundedByID]: it counts srcID's out-edges that
// pass the type gate, the liveness gate and, when farOK is non-nil, the caller's
// far-node predicate, stopping once limit have been counted.
//
// It walks the handle-carrying entry ([AdjList.LoadEntryH]) rather than going
// through [AdjList.OutDegreeFuncBoundedByID], because resolving a slot's type
// correctly requires the slot's HANDLE and that walk does not expose one.
//
// # Hoisted type gates
//
// [Graph.slotCarriesType] consults three sources per slot, but two of them are
// properties of the ENTRY (or of the whole graph) rather than of the slot, and are
// read once here:
//
//   - handles == nil means no slot of this entry carries a stable handle, so the
//     handle store cannot have a record for any of them.
//   - edgeLabelOverflowActive == 0 means no pair in the graph has an overflow
//     label, so the overflow half cannot contribute for any of them.
//
// When neither can contribute, the per-slot test is provably just `lbl == want`,
// and inlining it keeps the walk a single comparison per slot. That matters: going
// through the general resolver unconditionally measured ~11× slower per slot on a
// 4096-slot labelled hub than the column-only scan it replaced, for a graph on
// which the general resolver could not possibly return a different answer.
func (g *Graph[N, W]) outDegreeMatchingByID(
	srcID graph.NodeID,
	relType LabelID,
	typed bool,
	limit int,
	farOK func(dst graph.NodeID) bool,
	snap *Snapshot,
) (int, bool) {
	if limit <= 0 {
		return 0, true
	}
	if _, interned := g.adj.Mapper().Resolve(srcID); !interned {
		return 0, false
	}
	// ONE entry, so the neighbour, handle and label columns are the same
	// version. The previous form loaded LoadEntryH and LoadEntryLabels
	// separately, which under a snapshot could pair a handle with a label from
	// a different instant.
	v := g.EntryViewAsOf(srcID, snap)
	nbs, handles, labs := v.Neighbours, v.Handles, v.Labels
	want := encodeSlotLabel(relType) // see OutDegreeByType on the encoding
	// Neighbour liveness is resolved AT THE READ POSITION (rmp #2969): through
	// the snapshot when there is one, so a removal committed after it, or one no
	// transaction has committed, does not hide a neighbour the snapshot still
	// sees. The stored bitmap answers only a nil snapshot. A snapshot needs the
	// filter whenever any life record exists, even with no tombstone set: a
	// node created after it is absent to it.
	live := g.tombstoneActive.Load() != 0 || (snap != nil && g.nodeLifeActive.Load() != 0)
	// See "Hoisted type gates" above. Read before the loop, never inside it.
	columnOnly := typed && handles == nil && g.edgeLabelOverflowActive.Load() == 0

	// Specialised scan for the shape a plain typed degree actually asks for: the
	// column is the whole truth, nothing is tombstoned, there is no far-node
	// predicate, and the cap cannot bind. It reads ONE 4-byte column sequentially
	// with no per-slot bound check, cap check or neighbour load, which is what the
	// column-only count this method replaced did — the general loop below touches
	// three times the bytes per slot and measured ~4.8× slower on a 4096-slot hub.
	if columnOnly && !live && farOK == nil {
		m := min(len(nbs), len(labs))
		if limit >= m {
			n := 0
			for _, lbl := range labs[:m] {
				if lbl == want {
					n++
				}
			}
			return n, true
		}
	}

	n := 0
	for i, dst := range nbs {
		if typed {
			var lbl uint32
			if i < len(labs) {
				lbl = labs[i]
			}
			if columnOnly {
				if lbl != want {
					continue
				}
			} else {
				var handle uint64
				if i < len(handles) {
					handle = handles[i]
				}
				if !g.slotCarriesTypeAsOf(srcID, dst, handle, lbl, want, relType, snap) {
					continue
				}
			}
		}
		if live && !g.nodeExistsAt(dst, snap) {
			continue
		}
		if farOK != nil && !farOK(dst) {
			continue
		}
		n++
		if n >= limit {
			break
		}
	}
	return n, true
}

// OutDegreeMatchingBoundedByID counts srcID's out-edges whose far endpoint
// satisfies farOK, optionally restricted to one relationship type, capped at
// limit. It returns min(trueMatchingCount, limit); ok is false when srcID is not
// interned.
//
// When typed is false relType is ignored and every out-edge is offered to farOK.
//
// It exists for a caller that must qualify the FAR NODE — the cypher engine
// counting `(a)-[:K]->(:P)` without materialising a neighbour (rmp #2235). A
// plain degree cannot answer that: a degree counts every out-edge and has no
// way to ask anything about where the edge lands. Pushing the predicate in here
// rather than exposing the raw adjacency walk keeps the TOMBSTONE GATE in one
// place — a caller that assembled this from [AdjList.OutDegreeFuncBoundedByID]
// would have to re-derive the liveness rule and could drift from
// [Graph.OutDegreeByType], which is precisely the disagreement about WHICH edges
// count that the bounded/unbounded pair is documented to rule out.
//
// farOK is called at most once per out-edge, in adjacency order, and only for
// edges that already passed the type and liveness gates — so it never sees a
// tombstoned endpoint and need not re-check one.
//
// # Cost
//
// O(min(d, limit)) in the node's degree, plus the cost of farOK. No allocation.
//
// # Concurrency
//
// Safe for concurrent use with readers and writers, and lock-free, on the same
// terms as [Graph.OutDegreeByTypeBoundedByID].
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
func (g *Graph[N, W]) OutDegreeMatchingBoundedByID(
	srcID graph.NodeID,
	relType LabelID,
	typed bool,
	limit int,
	farOK func(dst graph.NodeID) bool,
) (int, bool) {
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.OutDegreeMatchingBoundedByIDAsOf(srcID, relType, typed, limit, farOK, g.latestCommitted(&cs))
}

// OutDegreeMatchingBoundedByIDAsOf is [Graph.OutDegreeMatchingBoundedByID] as
// the node stood at snap. A nil snapshot reads the current value.
//
// Safe for concurrent use.
func (g *Graph[N, W]) OutDegreeMatchingBoundedByIDAsOf(
	srcID graph.NodeID,
	relType LabelID,
	typed bool,
	limit int,
	farOK func(dst graph.NodeID) bool,
	snap *Snapshot,
) (int, bool) {
	if farOK == nil {
		return 0, false
	}
	return g.outDegreeMatchingByID(srcID, relType, typed, limit, farOK, snap)
}

// maxInt is the effectively-unbounded limit for the bounded degree walkers, used
// where the caller wants every matching edge counted but still needs the
// id-keyed, predicate-carrying walk.
const maxInt = int(^uint(0) >> 1)

// OutDegreeByTypeBounded is [Graph.OutDegreeByType] capped at limit: it stops as
// soon as limit matching edges have been counted and returns
// min(trueDegree, limit). ok is false when src is not interned.
//
// It answers a comparison of a typed degree against a small literal without
// walking a high-degree node to the end. The untyped degree has no bounded
// companion because it is already O(1) — there is nothing to stop early.
//
// Tombstoned far endpoints are excluded exactly as [Graph.OutDegreeByType]
// excludes them, through the same predicate, so a bounded and an unbounded count
// can never disagree about WHICH edges count — only about when they stop
// counting.
//
// # Cost
//
// O(min(d, limit)) in the node's degree. No allocation.
//
// # Concurrency
//
// Safe for concurrent use with readers and writers, and lock-free.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
func (g *Graph[N, W]) OutDegreeByTypeBounded(src N, relType LabelID, limit int) (int, bool) {
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return 0, false
	}
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.outDegreeMatchingByID(srcID, relType, true, limit, nil, g.latestCommitted(&cs))
}

// HasConstraints reports whether the cypher engine currently has any schema
// constraint registered on this graph. It reads a lock-free counter maintained
// by the engine (SetActiveConstraintCount), so it is cheap enough for the
// checkpointer to consult on every checkpoint to gate the constraints.bin
// self-sufficiency requirement (#1464).
//
// HasConstraints is safe for concurrent use.
//
// It reports true when EITHER the engine-maintained count
// (SetActiveConstraintCount) OR the store-direct count
// (AddStoreConstraint, maintained by the txn.Store apply path) is positive,
// so the checkpoint fail-safe is correct whether the constraint was declared
// through the cypher engine or directly through txn.Tx.CreateConstraint
// (#1756).
func (g *Graph[N, W]) HasConstraints() bool {
	return derivedCount(&g.constraintCount) > 0 || g.storeConstraintActive.Load() > 0
}

// storeConstraintKey identifies one store-direct constraint slot. Name is
// deliberately excluded so re-declaring a constraint on the same (kind, label,
// property) under a different name updates the one slot rather than adding a
// second — matching the recovery accumulator's dedup identity.
type storeConstraintKey struct {
	label    string
	property string
	kind     uint8
}

// AddStoreConstraint records that a schema constraint of the given kind on
// (label, property) is declared through the txn.Store-direct API. It is the
// store-layer dual of the cypher engine's syncConstraintCount: the txn.Store
// commit-apply path calls it for every committed OpCreateConstraint so that
// Graph.HasConstraints reports the constraint to a WAL-truncating checkpoint,
// independent of whether a cypher engine is wired in (#1756).
//
// The (kind, label, property) key makes re-declaring the same constraint
// idempotent — the active count never over-counts a single durable
// constraint, the only direction that could let a checkpoint silently drop it.
//
// AddStoreConstraint is safe for concurrent use.
func (g *Graph[N, W]) AddStoreConstraint(kind uint8, labelName, property string) {
	g.AddStoreConstraintTyped(kind, labelName, property, "")
}

// AddStoreConstraintTyped is [Graph.AddStoreConstraint] for a constraint that
// carries a type (rmp #2202): propertyType is the canonical type text of a
// property-type constraint, kept so [Graph.StoreConstraints] can hand it back,
// and the empty string for every other kind. Re-declaring the same (kind,
// label, property) replaces the stored type.
//
// AddStoreConstraintTyped is safe for concurrent use.
func (g *Graph[N, W]) AddStoreConstraintTyped(kind uint8, labelName, property, propertyType string) {
	key := storeConstraintKey{kind: kind, label: labelName, property: property}
	g.storeConstraintMu.Lock()
	if g.storeConstraints == nil {
		g.storeConstraints = make(map[storeConstraintKey]string, 1)
	}
	if _, dup := g.storeConstraints[key]; !dup {
		g.storeConstraintActive.Add(1)
	}
	g.storeConstraints[key] = propertyType
	g.storeConstraintMu.Unlock()
}

// RemoveStoreConstraint drops the store-direct constraint slot identified by
// (kind, label, property), the dual of [Graph.AddStoreConstraint] for a
// committed OpDropConstraint. Dropping a constraint that was never recorded is
// a no-op, so a DROP that suppresses a CREATE folded away by a prior checkpoint
// cannot drive the active count negative.
//
// RemoveStoreConstraint is safe for concurrent use.
func (g *Graph[N, W]) RemoveStoreConstraint(kind uint8, labelName, property string) {
	key := storeConstraintKey{kind: kind, label: labelName, property: property}
	g.storeConstraintMu.Lock()
	if _, ok := g.storeConstraints[key]; ok {
		delete(g.storeConstraints, key)
		g.storeConstraintActive.Add(-1)
	}
	g.storeConstraintMu.Unlock()
}

// StoreConstraint is a durable schema-constraint slot recorded on the graph by
// the txn.Store apply path or by recovery (see [Graph.AddStoreConstraint]). It
// carries the constraint's enforcement identity — kind, label, property — but
// not its user-defined name, which the store-direct path does not retain.
type StoreConstraint struct {
	// Label is the constrained node label.
	Label string
	// Property is the constrained property key.
	Property string
	// PropertyType is the canonical type text of a property-type constraint
	// (rmp #2202), and the empty string for every other kind.
	PropertyType string
	// Kind is the constraint kind (0 = UNIQUE, 1 = NOT NULL, 2 = PROPERTY
	// TYPE), matching the txn package's ConstraintKind ordinals.
	Kind uint8
}

// StoreConstraints returns a snapshot of the store-direct schema constraints
// recorded on this graph (seeded by recovery, or by the txn.Store apply path).
// It lets the cypher engine re-enforce durable UNIQUE / NOT NULL constraints
// when it opens over a recovered store even if the caller did not thread them
// explicitly (see cypher.NewEngineWithStore). The returned order is
// unspecified; the slice is a fresh copy the caller owns.
//
// StoreConstraints is safe for concurrent use.
func (g *Graph[N, W]) StoreConstraints() []StoreConstraint {
	g.storeConstraintMu.Lock()
	defer g.storeConstraintMu.Unlock()
	if len(g.storeConstraints) == 0 {
		return nil
	}
	out := make([]StoreConstraint, 0, len(g.storeConstraints))
	for k, pt := range g.storeConstraints {
		out = append(out, StoreConstraint{Kind: k.kind, Label: k.label, Property: k.property, PropertyType: pt})
	}
	return out
}

// ClearStoreConstraints empties the store-direct constraint set, returning the
// store-direct count to zero. The cypher engine calls it when it takes
// ownership of a recovered graph: from that point the engine's own count
// (SetActiveConstraintCount) is the authoritative source for HasConstraints, so
// the store-direct count — seeded by recovery for the engine-less case — must
// not linger and force a checkpoint to over-retain the WAL after the engine
// later drops a constraint.
//
// ClearStoreConstraints is safe for concurrent use.
func (g *Graph[N, W]) ClearStoreConstraints() {
	g.storeConstraintMu.Lock()
	if len(g.storeConstraints) > 0 {
		g.storeConstraints = nil
		g.storeConstraintActive.Store(0)
	}
	g.storeConstraintMu.Unlock()
}

// HasIndexes reports whether any secondary index has been declared through the
// txn.Store-direct API on this graph. It reads a lock-free counter maintained
// by the txn.Store apply path (AddStoreIndex / RemoveStoreIndex), so it is
// cheap enough for the checkpointer to consult on every checkpoint to gate the
// indexdefs.bin self-sufficiency requirement: a checkpoint that truncates the
// WAL prefix which first declared an index must carry the index definition in
// the snapshot, or the index is silently lost on the next reopen (#1755).
//
// It reports true when EITHER the engine-maintained count (SetActiveIndexCount)
// OR the store-direct count (AddStoreIndex, maintained by the txn.Store apply
// path) is positive, so the checkpoint fail-safe is correct whether the index
// was declared through the cypher engine or directly through txn.Tx.CreateIndex
// (#1755). Two sources are required because the engine's CREATE INDEX commits
// via Tx.CommitWALOnly, which never replays through the store apply path, so
// storeIndexActive alone would be blind to every engine-declared index.
//
// HasIndexes is safe for concurrent use.
func (g *Graph[N, W]) HasIndexes() bool {
	return derivedCount(&g.indexCount) > 0 || g.storeIndexActive.Load() > 0
}

// AddStoreIndex records that a secondary index named name is declared through
// the txn.Store-direct API. It is the store-layer dual of the cypher engine's
// index-def registry: the txn.Store commit-apply path calls it for every
// committed OpCreateIndex so that Graph.HasIndexes reports the index to a
// WAL-truncating checkpoint, independent of whether a cypher engine is wired in
// (#1755).
//
// The index NAME key makes re-declaring the same index idempotent — the active
// count never over-counts a single durable index, the only direction that could
// let a checkpoint silently drop it.
//
// AddStoreIndex is safe for concurrent use.
func (g *Graph[N, W]) AddStoreIndex(name string) {
	g.storeIndexMu.Lock()
	if g.storeIndexes == nil {
		g.storeIndexes = make(map[string]struct{}, 1)
	}
	if _, dup := g.storeIndexes[name]; !dup {
		g.storeIndexes[name] = struct{}{}
		g.storeIndexActive.Add(1)
	}
	g.storeIndexMu.Unlock()
}

// RemoveStoreIndex drops the store-direct index slot identified by name, the
// dual of [Graph.AddStoreIndex] for a committed OpDropIndex. Dropping an index
// that was never recorded is a no-op, so a DROP that suppresses a CREATE folded
// away by a prior checkpoint cannot drive the active count negative.
//
// RemoveStoreIndex is safe for concurrent use.
func (g *Graph[N, W]) RemoveStoreIndex(name string) {
	g.storeIndexMu.Lock()
	if _, ok := g.storeIndexes[name]; ok {
		delete(g.storeIndexes, name)
		g.storeIndexActive.Add(-1)
	}
	g.storeIndexMu.Unlock()
}

// ClearStoreIndexes empties the store-direct index set, returning the
// store-direct count to zero. The cypher engine calls it when it takes
// ownership of a recovered graph: from that point the engine's own index-def
// registry is the authoritative source it threads into the checkpoint, so the
// store-direct count — seeded by recovery for the engine-less case — must not
// linger and force a checkpoint to over-retain the WAL after the engine later
// drops an index.
//
// ClearStoreIndexes is safe for concurrent use.
func (g *Graph[N, W]) ClearStoreIndexes() {
	g.storeIndexMu.Lock()
	if len(g.storeIndexes) > 0 {
		g.storeIndexes = nil
		g.storeIndexActive.Store(0)
	}
	g.storeIndexMu.Unlock()
}

// SetConstraintCountSource attaches the function [Graph.HasConstraints] derives
// the engine's schema-constraint count from. Called once, at wiring time, by
// whatever owns the constraint registry; a nil src detaches it.
//
// It replaces a SetActiveConstraintCount(n int64) that stored a count the caller
// had read separately. That shape is a lost update as soon as a second writer
// exists — A reads 1, B reads 2 and stores 2, A stores 1, and the gate
// under-reports, which makes the checkpointer truncate the WAL prefix holding a
// CREATE CONSTRAINT (#1464). Deriving removes the window rather than guarding it:
// there is no stored value to go stale, so the gate needs no ordering guarantee
// from its caller at all. See the field comment on constraintCount.
//
// src must be safe for concurrent use: it is called from readers, including the
// checkpointer, with no lock held here.
func (g *Graph[N, W]) SetConstraintCountSource(src func() int64) {
	if src == nil {
		g.constraintCount.Store(nil)
		return
	}
	g.constraintCount.Store(&src)
}

// SetIndexCountSource attaches the function [Graph.HasIndexes] derives the
// engine's secondary-index count from — the index analogue of
// [Graph.SetConstraintCountSource] (#1755), derived for the same reason. Called
// once at wiring time; a nil src detaches it.
//
// src must be safe for concurrent use: it is called from readers, including the
// checkpointer's phase-3 re-check, with no lock held here.
func (g *Graph[N, W]) SetIndexCountSource(src func() int64) {
	if src == nil {
		g.indexCount.Store(nil)
		return
	}
	g.indexCount.Store(&src)
}

// derivedCount reads a count source, or zero when none is attached.
func derivedCount(p *atomic.Pointer[func() int64]) int64 {
	if fp := p.Load(); fp != nil {
		return (*fp)()
	}
	return 0
}

// RestoreTombstones marks every id in ids as removed, reconstructing the
// tombstone set captured by [Graph.TombstonedIDs] at snapshot time. It is
// the load-phase dual of [Graph.RemoveNode] used by snapshot recovery: it
// re-tombstones by NodeID directly and does not require the natural key to
// be resolvable. A later [Graph.AddNode] for the same id still revives it,
// so a delete→recreate that straddles a snapshot resolves correctly.
//
// RestoreTombstones is intended for the one-shot snapshot-load phase of
// recovery and is not safe to call concurrently with other mutations or
// reads on g.
//
// Index maintenance: RestoreTombstones delivers no change to the secondary
// indexes. Recovery calls it on a graph it has just constructed, before any
// index manager is attached; while an index IS registered it is refused with
// [ErrIndexedRawWrite] and changes nothing.
func (g *Graph[N, W]) RestoreTombstones(ids []graph.NodeID) error {
	if err := g.refuseIndexedRawWrite(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	// RETIRE THE INDEX ENTRIES THIS LEAVES DISAGREEING (rmp #2687).
	//
	// This is the fourth path that retires a node, and the only exported one. It
	// records no death instant, so an id it tombstones while the label index still
	// carries it lands in NO suspect source — and the correction in
	// [Graph.correctBitmapOver] walks suspects, so nothing can ever reach the
	// entry. Raising the churn gate, which is all this used to do, does not help:
	// the gate only forces the reader onto the slow path, and the slow path then
	// finds nothing to correct. MEASURED on a drained substrate: after
	// RestoreTombstones the node was tombstoned AND still reported by
	// LabelBitmapAsOf(lid, nil), and it stayed reported after a full ReclaimNow —
	// a deleted node handed to every present-time reader for the life of the
	// process. Pinned by TestDeleteVisibility_RestoreTombstonesRetiresTheEntries.
	//
	// So the divergence is REMOVED rather than flagged. The probe stays exact —
	// only a label the index actually carries is touched — which is what keeps the
	// intended caller free: recovery applies the tombstone set before it applies
	// any label (store/recovery, self-sufficient path), so every bag is empty
	// here, the loop allocates nothing and no removal is registered.
	//
	// The removal goes through the same deferral as [Graph.removeNodeInfo] and
	// therefore BEFORE the flip, for the reason set out there: while versioning is
	// armed the deferral changes no bitmap, it only makes the node correctable, so
	// registering it first closes the over-report window without opening the
	// mirror. This method documents that it may not be called concurrently with a
	// reader, so neither window should be reachable at all — but the contract is
	// documented rather than enforced, and the safe order costs nothing.
	for _, id := range ids {
		if !g.IsTombstonedStored(id) {
			g.retireDivergentIndexEntries(id)
		}
	}
	g.tombstoneMu.Lock()
	cur := g.tombstones.Load()
	var next *roaring64.Bitmap
	if cur == nil {
		next = roaring64.New()
	} else {
		next = cur.Clone()
	}
	var added int64
	for _, id := range ids {
		if next.CheckedAdd(uint64(id)) {
			added++
		}
	}
	if added > 0 {
		// Counter first, bitmap second — see [Graph.removeNodeInfo] (rmp #2687).
		g.tombstoneActive.Add(added)
		g.tombstones.Store(next)
		// The THIRD tombstone transition, alongside RemoveNode and revive: it flips
		// LiveNodeFilter from nil to non-nil, which changes what
		// csr.BuildFromAdjListLive emits. Recovery calls this before publishing the
		// graph, so no cache can exist yet — but the method is exported, so it bumps
		// rather than relying on that precondition holding for every future caller.
		g.topoGeneration.Add(1)
	}
	g.tombstoneMu.Unlock()
	return nil
}

// IsTombstonedStored reports whether id has been marked removed via
// [Graph.RemoveNode]. Used by the Cypher executor's AllNodesScan to
// skip phantom nodes (those that the Mapper still indexes but that
// the graph treats as deleted).
//
// # It is a DERIVED ACCELERATOR, not an independent answer (rmp #2311)
//
// The authoritative answer to "does this node exist" is the versioned life store —
// [Graph.NodeExistsAsOf], which resolves the node's birth and death records against a
// reader's instant. This bitmap answers the same question for the PRESENT ONLY, and it
// keeps no history, so it cannot answer it as of any other instant at any price.
//
// It survives because it is materially faster and the rule for keeping it was
// measurement, not preference. BenchmarkExistence, Apple M4, 100k nodes, benchstat
// n=6:
//
//	clean graph      bitmap 1.179ns ± 1%   versioned 3.279ns ± 1%   2.78x
//	1 in 8 removed   bitmap 5.644ns ± 1%   versioned 7.755ns ± 1%   1.37x
//
// 2.1 ns per existence test on the common path, on a question asked once per scanned
// row, with no allocation in either arm.
//
// THE CONTRACT THAT COMES WITH KEEPING IT: it is maintained in lockstep with the death
// records by [Graph.RemoveNode] and [Graph.revive], and a caller that needs the answer
// AS OF a reader's instant must use [Graph.NodeExistsAsOf] and never this. Where the
// versioned store has no record — a birth older than every live reader, or one already
// reclaimed — NodeExistsAsOf itself falls back here, which is exactly the accelerator
// relationship and not a second source of truth.
//
// It reads the STORED state, which includes every uncommitted removal and
// revival: the read a writer and the versioned readers need. Every other
// caller wants [Graph.IsTombstoned], which reads the newest committed state
// (rmp #2965, round 6).
func (g *Graph[N, W]) IsTombstonedStored(id graph.NodeID) bool {
	// Lock-free fast path: on a graph that has never tombstoned a node the
	// answer is always false, so skip even the pointer load (mirroring the
	// same gate in AddNode). This matters under concurrent reads —
	// AllNodesScan calls IsTombstoned per node, and the previous per-call
	// tombstoneMu.RLock bounced the RWMutex reader-count cache line across
	// cores, capping read scaling (rmp #2039). tombstoneActive is mutated
	// only under tombstoneMu, so a 0 observed here means no tombstone is
	// committed.
	if g.tombstoneActive.Load() == 0 {
		return false
	}
	// Once any tombstone exists, load the immutable published bitmap once and
	// do a read-only membership test — no lock. The bitmap is never mutated
	// after publication (writers clone-mutate-store), so this is race-free
	// against a concurrent RemoveNode/revive; the reader sees either the pre-
	// or the post-mutation set. The nil check is defensive: tombstoneActive
	// and the pointer move together under tombstoneMu, so a non-zero count
	// implies a published bitmap.
	bm := g.tombstones.Load()
	if bm == nil {
		return false
	}
	return bm.Contains(uint64(id))
}

// LiveNodeFilterStored returns a predicate reporting whether a NodeID is live (not
// tombstoned), or nil when the graph carries no tombstones at all. It is the
// liveness argument for [csr.BuildFromAdjListLive]: passing it builds a search
// CSR that omits the ghost edges left behind by [Graph.RemoveNode] (which
// tombstones a node without stripping its incident edges), while the nil return
// on a tombstone-free graph preserves the zero-overhead build fast path (#1790).
//
// The returned predicate is a point-in-time view: it closes over the graph and
// re-reads tombstone state on each call, so it must be used against a quiescent
// graph (the same single state the CSR build snapshots).
//
// It reads the STORED state, which includes every uncommitted removal and
// revival: the read a writer and the versioned readers need. Every other
// caller wants [Graph.LiveNodeFilter], which reads the newest committed state
// (rmp #2965, round 6).
func (g *Graph[N, W]) LiveNodeFilterStored() func(graph.NodeID) bool {
	if g.tombstoneActive.Load() == 0 {
		return nil
	}
	return func(id graph.NodeID) bool { return !g.IsTombstonedStored(id) }
}

// LiveOrderStored returns the number of non-tombstoned interned nodes.
//
// LiveOrderStored is safe for concurrent use and takes no lock: tombstoneActive
// mirrors the published bitmap's cardinality exactly (both move together
// under tombstoneMu), so the dead count is a single atomic load.
//
// It reads the STORED state, which includes every uncommitted removal and
// revival: the read a writer and the versioned readers need. Every other
// caller wants [Graph.LiveOrder], which reads the newest committed state
// (rmp #2965, round 6).
func (g *Graph[N, W]) LiveOrderStored() uint64 {
	total := g.adj.Order()
	dead := uint64(g.tombstoneActive.Load())
	if dead > total {
		return 0
	}
	return total - dead
}

// TopoGeneration returns the current value of the graph's edge-topology
// generation counter (rmp #1871): a purely monotonic count of every change to
// the graph's LIVE edge topology since it was created. Two reads returning the
// same value guarantee that topology did not change in between, which is exactly
// the invalidation signal a CSR-position-keyed cache needs — the Cypher engine's
// edge-type-filter cache and its forward/reverse CSR pair cache both key on it.
//
// It counts edge additions and removals, undos of either, and — since rmp #2143 —
// the three TOMBSTONE transitions (RemoveNode, reviving a removed node via
// AddNode, and RestoreTombstones). Tombstoning touches no edge, but
// csr.BuildFromAdjListLive omits the arcs incident to a tombstoned node, so the
// live topology a cache is derived from has changed.
//
// Since rmp #2255 it ALSO counts every change to an edge's derived LABEL set —
// [Graph.SetEdgeLabel], [Graph.RemoveEdgeLabel] and
// [Graph.SetEdgeLabelByHandle]. An edge label moves no CSR position, so this is
// wider than the counter's name suggests, and the reason is concrete: the Cypher
// engine's edge-type-filter cache keys on this epoch while resolving relationship
// TYPE from those labels, so a label change that left the epoch still was served
// a stale filter. The observable defect was a durably committed relationship-type
// change staying invisible to a warm Engine indefinitely, and — via the rollback
// inverse — an aborted one staying visible.
//
// A mutation that changes nothing does NOT bump: re-asserting a label already
// present, removing one that is absent, or targeting an edge that does not exist
// all leave the epoch alone. That distinction is load-bearing rather than tidy,
// because the MERGE MATCH branch re-asserts an existing relationship's type on
// every match, and bumping there would force an O(V+E) CSR-pair rebuild per
// MERGE on a read-mostly workload.
//
// It says nothing about interning a fresh node or about property-only mutations,
// neither of which shifts an existing edge's CSR position or changes a
// relationship type; see the topoGeneration field doc for why that scope is
// sufficient and intentional.
//
// Callers do NOT need to bump it themselves: every [Graph] mutator that changes
// live topology bumps it internally, after publishing the change. Safe for
// concurrent use.
func (g *Graph[N, W]) TopoGeneration() uint64 { return g.topoGeneration.Load() }

// BumpTopoGeneration advances the edge-topology generation counter by one.
// Deliberately separate from [Graph.IncrEdgesAdded] / [Graph.IncrEdgesRemoved]
// (which bump topoGeneration too, alongside the unrelated TCK side-effect
// counters): a caller that mutates edge topology WITHOUT an enclosing Cypher
// statement — a direct [store/txn.Store]/[store/txn.Tx] user, bypassing the
// engine's write adapters entirely — has no Cypher-statement side-effect
// count to attribute an Incr/Decr to, but the graph's edge topology still
// changed, so any CSR-position-keyed cache still needs invalidating. Calling
// this alone leaves edgesAddedCount/edgesRemovedCount untouched, which is
// correct: those counters answer "how many edges did this Cypher statement
// add/remove," a question a store-direct write was never part of. Safe for
// concurrent use.
func (g *Graph[N, W]) BumpTopoGeneration() { g.topoGeneration.Add(1) }

// SideEffectCounters returns the per-direction counters maintained by the
// graph: nodes added, nodes removed, edges added, edges removed since
// SnapshotSideEffectCounters was last called. Used by the Cypher TCK
// side-effect comparator to verify +nodes / -nodes / +relationships /
// -relationships are accurate counts (not net changes).
func (g *Graph[N, W]) SideEffectCounters() (nodesAdded, nodesRemoved, edgesAdded, edgesRemoved uint64) {
	return g.nodesAddedCount.Load(),
		g.nodesRemovedCount.Load(),
		g.edgesAddedCount.Load(),
		g.edgesRemovedCount.Load()
}

// IncrNodesAdded / IncrNodesRemoved / IncrEdgesAdded / IncrEdgesRemoved
// expose the per-direction counters to the cypher executor so the
// mutator adapters can record each event as it happens. The graph
// itself does not call these — node and edge mutation flow through
// the adapters, which know whether a given AddNode/AddEdge was a
// fresh allocation or a no-op re-intern.
// IncrNodesAdded records that one node was freshly added.
func (g *Graph[N, W]) IncrNodesAdded() { g.nodesAddedCount.Add(1) }

// IncrNodesRemoved records that one node was removed.
func (g *Graph[N, W]) IncrNodesRemoved() { g.nodesRemovedCount.Add(1) }

// IncrEdgesAdded records that one edge was freshly added.
func (g *Graph[N, W]) IncrEdgesAdded() {
	g.edgesAddedCount.Add(1)
	g.topoGeneration.Add(1)
}

// IncrEdgesRemoved records that one edge was removed.
func (g *Graph[N, W]) IncrEdgesRemoved() {
	g.edgesRemovedCount.Add(1)
	g.topoGeneration.Add(1)
}

// DecrNodesAdded / DecrNodesRemoved / DecrEdgesAdded / DecrEdgesRemoved are the
// exact inverses of the Incr* counters above. They exist for one purpose: the
// Cypher executor's transaction-undo path replays the inverse of every eagerly
// applied mutation when a write query errors or panics, and the per-query side-
// effect deltas the openCypher TCK asserts ([Graph.SideEffectCounters]) must
// not retain the increments of a rolled-back statement. Each subtracts one from
// the matching monotone counter.
//
// These must only be called to invert a prior Incr* on the same graph; they do
// not floor at zero, so a stray over-decrement would underflow the unsigned
// counter. The undo log guarantees one Decr per recorded Incr.
//
// Decr* are safe for concurrent use.
func (g *Graph[N, W]) DecrNodesAdded() { g.nodesAddedCount.Add(^uint64(0)) }

// DecrNodesRemoved subtracts one from the removed-node counter.
func (g *Graph[N, W]) DecrNodesRemoved() { g.nodesRemovedCount.Add(^uint64(0)) }

// DecrEdgesAdded subtracts one from the added-edge counter. topoGeneration is
// NOT decremented — it only ever increases, on the Incr side too, because an
// undo is itself a topology-changing event for any CSR-position-keyed cache:
// the graph's content afterward differs from the content the moment before
// the undo ran, even though it matches the content from further back.
func (g *Graph[N, W]) DecrEdgesAdded() {
	g.edgesAddedCount.Add(^uint64(0))
	g.topoGeneration.Add(1)
}

// DecrEdgesRemoved subtracts one from the removed-edge counter. See
// [Graph.DecrEdgesAdded] for why topoGeneration still only ever increases.
func (g *Graph[N, W]) DecrEdgesRemoved() {
	g.edgesRemovedCount.Add(^uint64(0))
	g.topoGeneration.Add(1)
}

// RemoveNodeLabel detaches name from n. No-op if absent.
//
// Index maintenance: RemoveNodeLabel delivers no change to the secondary
// indexes, which only the engine's write path maintains. While any index is
// registered on, or being built for, [Graph.IndexManager] it is refused with
// [ErrIndexedRawWrite] and changes nothing.
//
// It refuses a label longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong] and changes nothing (rmp #2748): no such label can exist,
// and the WAL-backed store refuses the same call.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on the node's labels or existence. The refusal is retryable. See
// [ErrDirectWriteConflict].
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) RemoveNodeLabel(n N, name string) error {
	if g.bdata != nil {
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			return bwRemoveNodeLabel(ctx, w, n, name)
		})
	}
	if err := CheckToken("node label", name); err != nil {
		return err
	}
	if err := g.refuseIndexedRawWrite(); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error {
		g.removeNodeLabelInfo(n, name, tx)
		return nil
	})
}

// removeNodeLabelInfo is [Graph.RemoveNodeLabel] with an explicit commit
// record; see [Graph.setNodeLabelInfo].
func (g *Graph[N, W]) removeNodeLabelInfo(n N, name string, tx *writeCtx) {
	id, ok := g.adj.Mapper().Lookup(n)
	if !ok {
		return
	}
	lid, ok := g.reg.Lookup(name)
	if !ok {
		return
	}
	sh := g.nodeLabelShardFor(id)
	sh.mu.Lock()
	// P0 MVCC spike (rmp #2275), inert unless armed.
	//
	// THE CONFLICT TEST RUNS BEFORE — AND OUTSIDE — BOTH GUARDS (rmp #2354).
	//
	// It used to sit inside `if bag, ok2 := sh.m[id]; ok2` AND inside
	// `bag.has(lid)`, and each of those independently lost this transaction's
	// removal to a peer's UNCOMMITTED write, because both read the RAW stored bag:
	//
	//   - bag.has(lid) false — a peer already removed the label eagerly, so this
	//     removal was skipped silently and the transaction committed as if it had
	//     happened. When the peer rolled back, the label came back.
	//   - sh.m[id] absent — the same, in the case where the peer's eager removal
	//     took the node's LAST label and deleted the bag entry outright, so not even
	//     the has() guard was reached.
	//
	// [nodeLabelShard.headStamp] reads the DELTA CHAIN (sh.d) and not the bag, so it
	// answers correctly in both cases, including for a node with no bag entry at all
	// — where an untouched chain yields zero and never conflicts.
	//
	// See setNodeLabelInfo for the add-path half and for the rmp #2324 precedent on
	// the property store. removeNodeLabelInfo cannot return an error, so the
	// conflict is RECORDED on the transaction and the write skipped: applying a
	// doomed write would put a version on a chain whose head belongs to someone
	// else. The caller learns of it from the error its next writing call returns, or
	// from commit, which refuses to publish a transaction carrying one. Recording is
	// what makes the two paths equivalent — without it this removal would be dropped
	// and the transaction would commit as if it had happened.
	if g.labelDeltasEnabled() {
		if head := sh.headStamp(id); tx.conflicts(head) {
			_ = tx.conflictErr(mvcc.StoreNodeLabels, head)
			sh.mu.Unlock()
			return
		}
	}
	if bag, ok2 := sh.m[id]; ok2 && bag.has(lid) {
		// Everything below — the undo, the bag write and the index removal — runs
		// only when the label is actually present. Removing a label the node does
		// not carry changes nothing, so a delta for it would be a version that never
		// existed. Only the conflict test above is unconditional (rmp #2354).
		//
		// THE INDEX REMOVAL IS GUARDED TOO (rmp #2989). A no-op removal claims
		// nothing in this store, so two of them by two transactions do not
		// conflict, and neither conflicts with the committed removal whose deferred
		// entry is still pending. Each used to re-stamp that entry, and
		// [deferredIdx.shadow] keeps only ONE replaced stamp: the second no-op
		// overwrote the committed removal's stamp, both no-ops then aborted, and the
		// withdrawal dropped the key — leaving a node that no longer carries the
		// label in its bitmap for good. Measured by L06 of
		// examples/37_mvcc_write_contention as a label count one above the scan.
		if g.labelDeltasEnabled() {
			ci, ts := g.deltaStamp(tx.record())
			sh.pushLabelDelta(id, undoAddLabel, lid, ci, ts, &g.labelDeltaActive, &g.labelChurn)
			tx.noteSide(sideNodeLabels, uint64(id), 0, 0)
		}
		if bag.del(lid) {
			// Bag became empty: drop the entry so a node with no labels costs
			// no map slot (matches the prior map behaviour).
			delete(sh.m, id)
		} else {
			sh.setBag(id, bag)
		}
		// INDEX MAINTENANCE UNDER THE SAME LOCK AS THE BAG WRITE (rmp #2326).
		//
		// This used to run after sh.mu.Unlock(), which left a window in which the
		// bag said the label was ABSENT, the bitmap still said PRESENT, and
		// idxPendingActive had not yet been incremented — so
		// [Graph.labelBitmapNeedsFilter] returned false for a present-time reader
		// and the RAW bitmap was served, reporting a label the node no longer had.
		// Before rmp #2308 the sweep ran under the visibility barrier and no reader
		// could observe that window; with the vacuum on its own goroutine it is
		// reachable.
		//
		// Deferred rather than applied; see stripLabelBitmaps and mvcc_index.go for
		// why a removal may not touch the bitmap until the watermark passes it.
		if !g.deferLabelIndexRemoval(uint32(lid), id, tx, false) {
			g.nodeIdx.Remove(uint32(lid), id)
		}
	}
	sh.mu.Unlock()
	// Symmetric existence cross-check after the claim (rmp #2444); this path
	// cannot return an error, so the conflict is recorded on the transaction
	// and commit refuses it, exactly like the in-shard check above.
	_ = g.crossCheckNodeLife(id, tx)
}

// HasNodeLabel reports whether n carries the named label.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) HasNodeLabel(n N, name string) bool {
	if g.bdata != nil {
		return slices.Contains(g.bLabels(nil, nil, n), name)
	}
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.HasNodeLabelAsOf(n, name, g.latestCommitted(&cs))
}

// NodeLabels returns the names of every label attached to n in
// unspecified order.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodeLabels(n N) []string {
	if g.bdata != nil {
		return g.bLabels(nil, nil, n)
	}
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.NodeLabelsAsOf(n, g.latestCommitted(&cs))
}

// NodeLabelsByID is the NodeID-keyed counterpart of [Graph.NodeLabels]. It
// skips the external-key → NodeID Mapper lookup for callers that already hold
// the NodeID (the Cypher result-materialisation path), returning the label
// names in unspecified order, or nil when id carries no labels.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) NodeLabelsByID(id graph.NodeID) []string {
	if g.bdata != nil {
		return g.bLabelsByID(nil, nil, id)
	}
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.NodeLabelsByIDAsOf(id, g.latestCommitted(&cs))
}

// ForEachNodeLabelByID streams the labels of the node identified by id, invoking
// visit once per resolved label name without materialising the []string that
// [Graph.NodeLabelsByID] returns. It is the allocation-fusing counterpart of
// NodeLabelsByID — the label analogue of [Graph.NodePropertiesByIDFunc] —
// chiefly for the snapshot writer, which re-keys every label into its own
// string table and would otherwise allocate a throwaway slice per node.
//
// Concurrency: visit runs while the node-label shard's read lock is held, so it
// observes a consistent snapshot of the node's labels relative to any concurrent
// writer holding the shard write lock — identical to [Graph.NodeLabelsByID].
// visit therefore MUST NOT call back into any Graph method that takes a
// node-label-shard lock (it would deadlock); copying the name string out is safe.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) ForEachNodeLabelByID(id graph.NodeID, visit func(name string)) {
	if g.bdata != nil {
		bVisitLabels(g.bLabelsByID(nil, nil, id), visit)
		return
	}
	var cs Snapshot // the read position: newest committed (rmp #2965)
	g.ForEachNodeLabelByIDAsOf(id, g.latestCommitted(&cs), visit)
}

// ForEachNodeLabelByIDAsOf is [Graph.ForEachNodeLabelByID] as the node stood at
// snap. A nil snapshot reads the current value; see snapshot_read.go.
//
// The bag is resolved BEFORE visit runs and no shard lock is held across it,
// which the plain form could not offer: a reconstructed version is a private
// copy, so there is nothing left to protect.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) ForEachNodeLabelByIDAsOf(id graph.NodeID, snap *Snapshot, visit func(name string)) {
	if g.bdata != nil {
		bVisitLabels(g.bLabelsByID(snap, nil, id), visit)
		return
	}
	g.withLabelBag(id, snap, func(bag labelBag) {
		bag.forEach(func(lid LabelID) {
			if name, ok := g.reg.Resolve(lid); ok {
				visit(name)
			}
		})
	})
}

// HasNodeLabelByID is the NodeID-keyed, allocation-free counterpart of
// [Graph.HasNodeLabel]: it reports whether the node identified by id carries
// the named label without the external-key → NodeID Mapper lookup and without
// materialising the node's label slice (which [NodeLabelsByID] would).
//
// It backs the lazy `n:Label` predicate fast path in the Cypher engine, which
// holds the NodeID already and only needs a membership test. An unknown label
// name (never interned) is a definite "absent" answer, mirroring
// [Graph.HasNodeLabel].
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) HasNodeLabelByID(id graph.NodeID, name string) bool {
	if g.bdata != nil {
		return slices.Contains(g.bLabelsByID(nil, nil, id), name)
	}
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.HasNodeLabelByIDAsOf(id, name, g.latestCommitted(&cs))
}

// SetEdgeLabel attaches label to the directed edge (src, dst). The
// edge must already exist in the underlying adjacency list; otherwise
// the call is a no-op. The label is associated with the source
// NodeID's row in the edge index.
//
// The first relationship type of a pair is stored inline in the adjacency
// slot's label column; a second distinct type spills to the per-shard
// overflow store. The two together form the pair's derived label set
// returned by [Graph.EdgeLabels]. The whole update runs under the pair's
// edge-label shard write lock so the slot and overflow halves transition
// together with respect to a concurrent reader.
//
// It refuses a relationship type longer than [MaxTokenLen] bytes with an error
// wrapping [ErrTokenTooLong], before changing any state (rmp #2748). The error
// return is a breaking change: SetEdgeLabel used to return nothing.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an
// error wrapping [ErrDirectWriteConflict], and changes nothing, while another
// transaction holds an uncommitted write on src's adjacency or the pair's
// overflow relationship types. The refusal is retryable.
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) SetEdgeLabel(src, dst N, name string) error {
	if g.bdata != nil {
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			return bwSetEdgeLabel(ctx, w, src, dst, name)
		})
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	if err := CheckToken("relationship type", name); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error { return g.setEdgeLabelInfo(src, dst, name, tx) })
}

// setEdgeLabelInfo is [Graph.SetEdgeLabel] inside write transaction tx; tx is nil
// only on a graph whose versioning substrate is disarmed. See [writeCtx].
func (g *Graph[N, W]) setEdgeLabelInfo(src, dst N, name string, tx *writeCtx) error {
	if err := CheckToken("relationship type", name); err != nil {
		return err
	}
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return nil
	}
	// Every write claims src's adjacency BEFORE it decides from the present
	// entry that there is no such edge (rmp #2947): a peer's uncommitted removal
	// makes the edge look absent, and returning then would lose this write to
	// the peer's rollback. From the claim on, no claiming writer can change
	// which edges src has until this transaction ends. An explicit transaction
	// claims too (rmp #2966): the slot label rebuilds the entry, and a rebuild
	// over another transaction's uncommitted entry would embed its arcs.
	if err := g.adjVer.noteExclusive(srcID, tx); err != nil {
		return err
	}
	if !g.HasEdgeAsOf(src, dst, nil) { // stored entry: see own writes
		return nil
	}
	dstID, _ := g.adj.Mapper().Lookup(dst)
	lid := g.reg.intern(name)
	k := edgeKey{src: srcID, dst: dstID}
	sh := g.edgeLabelShardFor(k)
	sh.mu.Lock()
	changed := g.setEdgeLabelLocked(k, lid, tx)
	sh.mu.Unlock()
	if tx.doomed() {
		return nil
	}
	g.edgeIdx.Add(uint32(lid), srcID)
	if changed {
		// The derived edge-label set is part of what [Graph.TopoGeneration]
		// covers, because the Cypher engine's edge-type-filter cache is keyed on
		// it (rmp #2255). Bumping AFTER the shard is released and after the index
		// add is the ordering rmp #2151/fafc50c7 established: a reader that
		// samples the new epoch must be unable to miss the write it announces.
		g.topoGeneration.Add(1)
	}
	return nil
}

// setEdgeLabelLocked adds lid to the label set of every column-typed slot of k.
// The caller must hold k's edge-label shard write lock AND must already have
// verified that the edge (k.src, k.dst) exists (the slot to receive an inline
// label is present).
//
// # Placement is per-SLOT
//
// A relationship type belongs to the relationship INSTANCE, not to the endpoint
// pair, so on a multigraph each of a pair's parallel slots carries its own type.
// [Graph.SetEdgeLabel] names the PAIR, and therefore names every one of the
// pair's slots whose type is read from the adjacency label column — the slots
// [Graph.slotCarriesType] resolves from that column because no per-edge handle
// records their type. Those are the pair's COLUMN-TYPED slots.
//
// The label goes into EVERY column-typed slot that is still free. That is what
// makes two parallel handle-less edges both report the type, where placing it in
// the first free slot alone left the second at the 0 sentinel and a typed degree
// counted 1 where 2 was correct (rmp #2258).
//
// When no column-typed slot is free the type has nowhere per-slot to live and
// spills to the pair's overflow list, which [Graph.slotCarriesType] reads as
// carried by every column-typed slot of the pair — the only reading consistent
// with SetEdgeLabel naming the pair. So `AddEdge` ×2 + SetEdgeLabel(K) +
// SetEdgeLabel(M) gives two relationships that each carry both types, whereas
// interleaving the calls (`AddEdge`, SetEdgeLabel(K), `AddEdge`,
// SetEdgeLabel(M)) gives one K relationship and one M relationship: the two
// construction sequences are distinguishable, which under the former per-pair
// storage they were not.
//
// A slot whose type IS recorded against a handle is deliberately skipped: that
// record is authoritative for it (see [Graph.slotCarriesType]), so writing the
// column there could not change what the slot reports and would only make the
// column disagree with the handle store. This is what keeps a Cypher-created
// typed edge and a Go-API edge on the same pair counting as two distinct
// relationships with their own types.
//
// It reports whether the label set actually changed, which is what
// [Graph.SetEdgeLabel] uses to decide whether to bump the topology generation
// (rmp #2255). Re-asserting a type the pair already carries reports false — the
// MERGE match branch re-asserts on every idempotent MERGE, and a spurious bump
// would force an O(V+E) CSR cache rebuild for a mutation that changed nothing.
func (g *Graph[N, W]) setEdgeLabelLocked(k edgeKey, lid LabelID, tx *writeCtx) bool {
	enc := encodeSlotLabel(lid)
	free, present := g.columnTypedSlots(k.src, k.dst, lid, enc, tx)
	if tx.doomed() {
		return false
	}
	if len(free) > 0 {
		// At least one column-typed slot is free: place the type on all of them.
		// The adjacency refuses, before changing the entry, a write that would
		// build on another transaction's uncommitted one (rmp #2947).
		n, err := g.adj.Writer(tx.adjTx()).SetEdgeLabelSlotsAt(k.src, k.dst, free, enc)
		if adjErr(tx, err) != nil {
			return false
		}
		return n > 0
	}
	if present {
		// Already carried, by a column-typed slot or by a handle record.
		return false
	}
	// No free column-typed slot; spill to overflow, deduplicated.
	sh := g.edgeLabelShardFor(k)
	if !g.addOverflowVersioned(sh, k, lid, tx) {
		return false
	}
	g.edgeLabelOverflowActive.Add(1)
	return true
}

// columnTypedSlots partitions the dst-matching adjacency slots of srcID by
// whether they can receive lid in the label column. free lists the indexes of the
// COLUMN-TYPED slots (those with no handle-keyed label record, so
// [Graph.slotCarriesType] resolves their type from the column) that carry no
// label yet; present reports whether lid is ALREADY carried, by a column-typed
// slot's own entry or by a handle record on one of the pair's slots.
//
// The free indexes are collected into a caller-supplied-free slice rather than
// applied one at a time so [Graph.setEdgeLabelLocked] can publish one
// copy-on-write column for the whole pair ([adjlist.AdjList.SetEdgeLabelSlotsAt])
// instead of one per slot, which would be O(d²) on a hub.
//
// It reads the lock-free adjacency snapshot and the handle-label shards; it does
// NOT hold the adjacency shard lock, so an index it returns may be stale by the
// time the write lands. That is why SetEdgeLabelSlotsAt re-checks the neighbour
// under the lock. Taking the adjacency lock here instead would nest it inside
// both the edge-label and the handle-label shard locks and invert the module's
// lock order.
//
// Which source owns a slot is read from the STORED handle-label store, so each
// handle record consulted is head-tested for tx first (ACID audit round 6,
// finding C1): a peer's uncommitted removal of a record makes its slot look
// column-typed, and a write that typed the column there — or found the type
// present through a peer's uncommitted add — decided against a write that may
// abort. A refusal is recorded on tx, which the caller reads from
// [writeCtx.doomed], and the partition returned is then meaningless.
func (g *Graph[N, W]) columnTypedSlots(srcID, dstID graph.NodeID, lid LabelID, enc uint32, tx *writeCtx) (free []int, present bool) {
	nbs, _, handles := g.adj.LoadEntryH(srcID)
	labs := g.adj.LoadEntryLabels(srcID)
	for i, nb := range nbs {
		if nb != dstID {
			continue
		}
		var handle uint64
		if i < len(handles) {
			handle = handles[i]
		}
		has, known, ok := g.edgeHandleLabelForWrite(srcID, dstID, handle, lid, tx)
		if !ok {
			return nil, false
		}
		if known {
			// The handle store is authoritative for this slot; the column is not
			// consulted for it, so it is not ours to write.
			if has {
				present = true
			}
			continue
		}
		// A slot with no record has no instance bit, so its cell is its column.
		switch slotLabelAt(labs, i) {
		case 0:
			free = append(free, i)
		case enc:
			present = true
		}
	}
	return free, present
}

// HasEdgeLabel reports whether the directed edge (src, dst) carries
// name as a label.
//
// It reads the newest COMMITTED state: a version no transaction has published
// is stepped back over (rmp #2965, round 5). A transaction reads its own
// writes through [Graph.WriterViewOf].
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) HasEdgeLabel(src, dst N, name string) bool {
	if g.bdata != nil {
		return slices.Contains(g.bEdgeLabels(nil, nil, src, dst), name)
	}
	var cs Snapshot // the read position: newest committed (rmp #2965)
	return g.HasEdgeLabelAsOf(src, dst, name, g.latestCommitted(&cs))
}

// HasEdgeLabelAsOf is [Graph.HasEdgeLabel] as the edge stood at snap. A nil
// snapshot reads the current value; see snapshot_read.go.
//
// Safe for concurrent use.
//
// On a graph with a storage backend ([BackendData]) it reads the store and is
// lossy: a storage failure yields the empty result (backend_data.go, D564).
func (g *Graph[N, W]) HasEdgeLabelAsOf(src, dst N, name string, snap *Snapshot) bool {
	if g.bdata != nil {
		return slices.Contains(g.bEdgeLabels(snap, nil, src, dst), name)
	}
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return false
	}
	dstID, ok := g.adj.Mapper().Lookup(dst)
	if !ok {
		return false
	}
	lid, ok := g.reg.Lookup(name)
	if !ok {
		return false
	}
	k := edgeKey{src: srcID, dst: dstID}
	sh := g.edgeLabelShardFor(k)
	sh.mu.RLock()
	defer sh.mu.RUnlock()
	for _, x := range g.overflowLabelsAsOf(sh, k, snap) {
		if x == lid {
			return true
		}
	}
	found := false
	g.slotLabelsForPair(srcID, dstID, snap, func(slotLid LabelID) {
		if slotLid == lid {
			found = true
		}
	})
	return found
}

// RemoveEdgeLabel detaches name from the directed edge (src, dst). It is the
// exported inverse of [Graph.SetEdgeLabel] used by the Cypher executor's
// transaction-undo path to strip a label a failed write query had attached.
// No-op when either endpoint is unknown, name was never interned, or the label
// is not present on the pair. Unlike [Graph.SetEdgeLabel] it does not require
// the edge to still exist in the adjacency, so it can also undo a label that
// was set on an edge later removed within the same failed statement.
//
// Like [Graph.clearPairSides], the coarse src-keyed edge label index
// (g.edgeIdx) is intentionally left untouched: it is read only as an
// over-approximation the executor verifies against the authoritative per-pair
// labels, so a stale entry can cost at most a filtered-out candidate, never a
// wrong result.
//
// RemoveEdgeLabel is safe for concurrent use.
//
// It refuses a relationship type longer than [MaxTokenLen] bytes with an error
// wrapping [ErrTokenTooLong] and changes nothing (rmp #2748). The error return
// is a breaking change: RemoveEdgeLabel used to return nothing.
//
// It runs as a single-operation transaction and refuses on the same terms as
// [Graph.SetEdgeLabel] (rmp #2947).
//
// On a graph with a storage backend ([BackendData]) it writes the store as one
// implicit storage transaction (backend_data.go, D565).
func (g *Graph[N, W]) RemoveEdgeLabel(src, dst N, name string) error {
	if g.bdata != nil {
		return g.bw(func(ctx context.Context, w BackendWriter[N, W]) error {
			return bwRemoveEdgeLabel(ctx, w, src, dst, name)
		})
	}
	if err := g.refuseIndexedRawEdgeWrite(); err != nil {
		return err
	}
	if err := CheckToken("relationship type", name); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error {
		g.removeEdgeLabelInfo(src, dst, name, tx)
		return nil
	})
}

// removeEdgeLabelInfo is [Graph.RemoveEdgeLabel] inside write transaction tx; tx
// is nil only on a graph whose versioning substrate is disarmed. See [writeCtx].
func (g *Graph[N, W]) removeEdgeLabelInfo(src, dst N, name string, tx *writeCtx) {
	srcID, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return
	}
	dstID, ok := g.adj.Mapper().Lookup(dst)
	if !ok {
		return
	}
	lid, ok := g.reg.Lookup(name)
	if !ok {
		return
	}
	// Claimed like [Graph.setEdgeLabelInfo]: clearing a slot label rebuilds the
	// entry (rmp #2966). A refusal is recorded on tx and dooms it.
	if g.adjVer.noteExclusive(srcID, tx) != nil {
		return
	}
	k := edgeKey{src: srcID, dst: dstID}
	sh := g.edgeLabelShardFor(k)
	sh.mu.Lock()
	// Detach the type from BOTH halves: the pair's overflow copy and EVERY
	// dst-matching slot whose column entry decodes to lid. Clearing only the first
	// such slot would leave a parallel sibling still reporting the type, which is
	// the same per-pair-versus-per-slot mismatch rmp #2258 fixed on the read side —
	// and this is the exact inverse of [Graph.SetEdgeLabel], which types every free
	// column-typed slot of the pair. The whole update is under the shard lock so
	// the slot and overflow halves transition together for readers.
	changed := g.removeOverflowVersioned(sh, k, lid, tx)
	if changed {
		g.edgeLabelOverflowActive.Add(-1)
	}
	// A refused overflow write dooms the transaction, and the slot half must not
	// land after it (rmp #2947): a doomed transaction writes nothing further,
	// and its abort withdraws what it did write — the overflow half like every
	// versioned store, the slots with the adjacency (rmp #2965).
	if !tx.doomed() && g.clearSlotLabelsValue(srcID, dstID, lid, tx) {
		changed = true
	}
	sh.mu.Unlock()
	if changed {
		// See [Graph.SetEdgeLabel]: the derived edge-label set is inside
		// [Graph.TopoGeneration]'s scope (rmp #2255). Removal matters as much as
		// addition — this is the rollback inverse of a label SET, so without the
		// bump an ABORTED transaction's relationship type stayed visible to a
		// warm Engine, which is an Atomicity violation and not merely a stale read.
		g.topoGeneration.Add(1)
	}
}

// clearSlotLabelsValue clears the label of EVERY dst-matching adjacency slot of
// src whose column entry decodes to lid — not merely the first, because a
// multigraph pair's parallel slots each carry their own type and
// [Graph.SetEdgeLabel] types all of the free ones, so detaching the type must
// clear all of them. Slots carrying a DIFFERENT type are untouched.
//
// The caller must hold the pair's edge-label shard write lock. No-op when no slot
// carries lid (e.g. the edge was already removed — the orphan case, where the
// label lived only in overflow and was handled by the caller).
//
// It reports whether any slot was actually cleared, which [Graph.RemoveEdgeLabel]
// uses to bump the topology generation only on a genuine change (rmp #2255).
//
// The adjacency refuses, before changing the entry, a write that would build on
// another transaction's uncommitted one (rmp #2947); the refusal is recorded on
// tx and reported as no change.
func (g *Graph[N, W]) clearSlotLabelsValue(srcID, dstID graph.NodeID, lid LabelID, tx *writeCtx) bool {
	n, err := g.adj.Writer(tx.adjTx()).ClearEdgeLabelSlotsValue(srcID, dstID, encodeSlotLabel(lid))
	if adjErr(tx, err) != nil {
		return false
	}
	return n > 0
}
