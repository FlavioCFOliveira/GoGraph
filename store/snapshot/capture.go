package snapshot

import (
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/gcgate"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// component is one fully-serialised snapshot component held in memory: the
// exact bytes the streaming writer emitted, together with the (size, CRC32C)
// pair that writer computed over them. Holding the writer's own tuple — rather
// than re-deriving it at publish time — makes a captured snapshot byte-identical
// to one written straight to disk by construction, not by inspection.
//
// present distinguishes "this optional component was not emitted" (tombstones
// for a graph that never deleted a node, mapper for a non-string key type with
// no codec) from "emitted and empty".
//
// The bytes are kept as the list of chunks they were serialised into, never
// joined into one slice: joining a 1.3 GB properties.bin copied it once more
// and held both copies at the capture's peak (rmp #3144). The publish step
// writes the chunks in order.
//
// A component of the one-shot present-time writer carries a stream instead of
// chunks (rmp #3303, see stream_full.go): [writeCaptureCore] runs it against
// the component's staging file, and its returned size and CRC32C are the ones
// the manifest records. emitted false means the stream wrote nothing, and the
// component is then absent, as an optional component the capture did not emit.
type component struct {
	chunks  [][]byte
	size    int64
	crc     uint32
	present bool
	stream  func(f File) (size int64, crc uint32, emitted bool, err error)
}

// capturedIndex is one serialisable secondary index's payload, captured with
// the same by-value discipline as [component].
type capturedIndex struct {
	name string
	comp component
}

// Capture is a point-in-time, fully-serialised image of EVERY snapshot
// component that derives from the live graph: csr.bin, labels.bin,
// properties.bin, mapper.bin, tombstones.bin, edgehandles.bin, the
// indexes/<name>.bin payloads, and the graph's weightless shape.
//
// # Why this type exists (ACID Atomicity, rmp #2269)
//
// A checkpoint is an OBSERVER of the graph, and the file it publishes is what a
// crash recovery replays. The snapshot must therefore be an image of ONE
// transaction-boundary state — never a mixture of two.
//
// Before this type, the checkpointer captured only the CSR adjacency under the
// commit lock and then handed the LIVE graph to the writer, which walked it for
// the mapper, labels, properties, tombstones, edge handles and index payloads
// during the deliberately lock-free snapshot write. Those walks therefore
// observed a LATER state than the CSR. For a workload of
// `CREATE (a)-[:R]->(b)` transactions the published snapshot carried the node
// pairs of transactions that committed DURING the write while carrying none of
// their edges, so a snapshot-only recovery reconstructed a graph with
// Order > 2*Size — an artefact no serial schedule could produce, and a partial
// transaction made durable. The same skew could publish a node's labels or
// properties from after a mutation whose edge changes were not captured, and
// (worse) could capture the eagerly-applied writes of a transaction whose WAL
// commit had not yet succeeded and might still be rolled back.
//
// The invariant this type enforces is therefore: every byte of a snapshot comes
// from the same instant. The publish step ([WriteCapture]) touches no graph at all,
// so publishing stays lock-free because what phase 2 writes is bytes, not a graph.
//
// # How the one instant is obtained (rmp #2310)
//
// Originally by EXCLUSION: the caller took the Capture inside its own window, which
// for the checkpointer meant the store's commit serialisation plus the old
// lpg.Graph.View,
// held for the whole serialisation. That made the stall proportional to the graph,
// and it was the last place in the module where a reader excluded writers.
//
// Now by VERSIONING: the caller opens an MVCC snapshot and passes it as `at`, every
// component resolves through it, and writers commit throughout. Exclusion is still
// available for callers that want the present (`at == nil`) and is what the offline
// one-shot writer uses. See [CaptureGraph] for the obligations each mode carries.
//
// Concurrency: a Capture is an immutable value once returned; it shares no
// state with the graph it was taken from and is safe to publish from another
// goroutine.
//
// Cost: a Capture holds the whole serialised snapshot in memory until it is
// published. That is the price of an atomic image; see [CaptureGraph].
type Capture[W any] struct {
	csr *csr.CSR[W]
	// wenc, when non-nil, is the weight codec [WriteCapture] serialises the
	// CSR's weights column through for weight types the fixed-width layout
	// cannot size (rmp #2526). Nil means the fixed-width layout is the only one
	// available, and publishing a capture whose weights carry information it
	// cannot express fails with [ErrWeightNotPersistable] rather than silently
	// publishing a weightless image.
	wenc weightEncoder[W]
	// order is how many nodes the image carries — the count admitted by the same
	// instant filter the mapper used. orderKnown distinguishes "not computed" (the
	// present-time capture, which falls back to the CSR) from a genuine zero.
	order      uint64
	orderKnown bool
	labels     component
	properties component
	mapper     component
	// nodeIDs is nodeids.bin: the mapper's per-shard high-water marks, emitted
	// with mapper.bin (WAL v2 step 1).
	nodeIDs     component
	tombstones  component
	edgeHandles component
	indexes     []capturedIndex
	config      GraphConfig
	// commitTS is the MVCC instant this image was taken at, or 0 for a graph with
	// no MVCC clock (rmp #2309, MVCC C3d).
	//
	// # Why a snapshot has to name its instant
	//
	// Recovery DERIVES the MVCC clock rather than reading a persisted counter, by
	// folding a maximum over the commit timestamps it can see. A snapshot TRUNCATES
	// the WAL prefix, so after a checkpoint the instants of everything it folded are
	// no longer anywhere in the log — and a derivation that only reads the WAL would
	// restore a clock far below what the snapshot already contains, then re-mint
	// instants that are durably in the image.
	//
	// That is not a hypothetical gap: rmp #2309's C3c measured that WAL-only replay
	// overshoots the durable maximum on its own (an instant per op against a maximum
	// counting transactions), so the WAL half of the derivation is unobservable and
	// the SNAPSHOT half is the one that actually carries it in a checkpointed
	// directory — which is the normal production shape.
	//
	// It is the same quantity Memgraph reads back as info.start_timestamp from its
	// snapshot, and restores as timestamp_ = max(timestamp_, next_timestamp).
	commitTS uint64
	// indexesCommitTS is the instant the `indexes` payloads below are declared to
	// describe, and indexesQuiesced reports whether the capture could name one at
	// all. See [Manifest.IndexesCommitTS] for why "could not name one" is the
	// answer that keeps every pre-existing snapshot unhydratable, and
	// [Capture.IndexesCommitTS] for the accessor the writer reads.
	indexesCommitTS uint64
	indexesQuiesced bool
	// walStoreID and walRedoPos are the WAL store id and the WAL position this
	// image covers (WAL v2, docs/design-wal-v2.md §3.3), set by the
	// checkpointer through [Capture.SetWALPosition]; walStoreID 0 means unset.
	walStoreID uint64
	walRedoPos uint64
}

// SetWALPosition records the store id of the write-ahead log this image pairs
// with and the log position it covers — every frame below redoPos is folded
// into the image. A capture that publishes a mapper (manifest version 4 or 5) then
// writes them as the manifest's store_id, wal_redo_pos and wal_format = 2,
// which recovery checks against the log (rmp #3014). A storeID of 0 records
// nothing. Call it before the capture is published; a Capture is not safe for
// concurrent mutation.
func (c *Capture[W]) SetWALPosition(storeID uint64, redoPos int64) {
	if storeID == 0 || redoPos < 0 {
		return
	}
	c.walStoreID, c.walRedoPos = storeID, uint64(redoPos)
}

// Order reports how many NODES this image carries.
//
// # It is the mapper's count, not the CSR's vertex-array length (rmp #2310)
//
// The CSR's array is sized from the present id space, because node ids are packed as
// (intra << shardBits) | shard and an id-indexed array must span that space whatever
// instant is being read. A concurrent capture therefore has vertex SLOTS for ids
// interned after its instant — empty slots naming no node, because the mapper the image
// carries is filtered at the instant and does not hold them.
//
// Reporting the array length here made the manifest disagree with the image it
// describes: measured as manifest Order=2178 against a reconstructed 2176, two slots
// belonging to one transaction that was still in flight. What a consumer means by
// "Order" is how many nodes it will get back, so that is what this returns.
func (c *Capture[W]) Order() uint64 {
	if c.orderKnown {
		return c.order
	}
	return c.csr.Order()
}

// CommitTS reports the MVCC instant this image was captured at, or 0 when the
// originating graph had no MVCC clock.
//
// It is what [Manifest.CommitTS] records and what recovery folds into the derived
// clock floor. Exported so a caller that publishes a capture through its own path
// can carry the instant, and so a test can assert what an image claims.
func (c *Capture[W]) CommitTS() uint64 { return c.commitTS }

// IndexesCommitTS reports the MVCC instant this image's secondary-index payloads
// are declared to describe, and whether the capture could name one at all.
//
// ok is true ONLY for a capture taken at an explicit instant — the quiesced
// checkpointer path, whose instant is paired with the WAL watermark, so a
// recovery can tell from the WAL suffix alone what changed after the payloads
// were serialised. It is false for a present-time capture (a nil `at`), which
// has no such pairing; the writer then omits [Manifest.IndexesCommitTS] and no
// reader may hydrate from the payloads.
//
// # It is at-or-BEFORE the payload bytes, which is the safe direction
//
// [captureIndexes] serialises the live [index.Manager] rather than reading it as
// of `at`, so a payload can carry entries for a transaction that committed
// during this serialisation. Those transactions are all ABOVE the watermark, so
// they are in the WAL suffix a recovery replays, and the recovery's own
// per-index staleness filter refuses the payload whenever the suffix touched
// that index's (label, property). The reported instant is therefore a floor on
// what the payloads contain, never a ceiling — which is the direction that makes
// the filter conservative rather than wrong.
func (c *Capture[W]) IndexesCommitTS() (uint64, bool) {
	return c.indexesCommitTS, c.indexesQuiesced
}

// Size reports the edge count of the captured CSR adjacency.
func (c *Capture[W]) Size() uint64 { return c.csr.Size() }

// CaptureGraph serialises every live-graph-derived snapshot component of g
// into memory, producing an atomic image that [WriteCapture] can publish
// without touching g again.
//
// cs is the CSR adjacency the caller has already built for this same instant
// (via [csr.BuildFromAdjList]); it is adopted, not rebuilt, so the caller pays
// the adjacency cost once.
//
// codec, when non-nil, serialises the NodeID->key interning table for ANY key
// type N, making the snapshot self-sufficient so a checkpointer may truncate
// the WAL. When nil the mapper is emitted only for string-keyed graphs (the
// historical v3 behaviour) and non-string snapshots stay v2.
//
// at is the MVCC instant every component is resolved at. When non-nil, writers may
// commit freely throughout the capture and the image still describes exactly that
// instant (rmp #2310). When nil, the capture reads the PRESENT and the caller must
// hold its own exclusion for the read to be atomic — which is the offline and
// single-goroutine shape, and the one [WriteSnapshotFull] uses.
//
// # Caller's obligation
//
// CaptureGraph performs NO locking of its own, and which obligation the caller
// carries depends on whether it supplies an instant.
//
// With at == nil the caller MUST hold whatever exclusion makes the read of g atomic
// with respect to writers, and must have built cs inside that same window. Capturing
// the present without such exclusion reintroduces exactly the cross-component skew
// this type exists to prevent (rmp #2269).
//
// With at != nil the caller does NOT need to exclude writers for the capture — that
// is the whole point — and it must have built cs at the same instant. Transactions
// open at the instant are allowed: the image carries only ids ever born as of at,
// and every other assigned id is a hole (WAL v2 step 1). A snapshot opened with
// [lpg.Graph.BeginCaptureRead] also supplies the per-shard high-water marks for
// nodeids.bin; for any other snapshot they are read after the walk.
//
// The component writers this calls take only their own per-shard read locks and
// never re-enter the visibility barrier, so calling CaptureGraph from inside a
// barrier hold is deadlock-free and does not trip the barrier's re-entrancy
// guard. (This used to name lpg.Graph.View as the enclosing hold; rmp #2344
// removed it, and the checkpointer now pins a snapshot with
// [lpg.Graph.BeginRead] instead.)
//
// # Cost
//
// The returned Capture holds the fully serialised snapshot in memory. This is
// deliberate: it is what lets the publish step run lock-free while remaining
// atomic. The peak cost is the on-disk snapshot size, held for the duration of
// the publish, on top of the CSR the caller already built.
// A Capture taken through this entry point carries NO weight codec, so
// publishing it fails with [ErrWeightNotPersistable] when the graph holds
// weights of a type the fixed-width layout cannot size. Use
// [CaptureGraphWithWeightCodec] for those. See csr_weight_codec.go.
func CaptureGraph[N comparable, W any](
	g *lpg.Graph[N, W],
	cs *csr.CSR[W],
	codec keyEncoder[N],
	at *lpg.Snapshot,
) (*Capture[W], error) {
	return CaptureGraphWithWeightCodec[N, W](g, cs, codec, nil, at)
}

// CaptureGraphWithWeightCodec is the weight-codec-aware variant of
// [CaptureGraph]. wcodec is adopted by the returned Capture and used by
// [WriteCapture] to serialise the CSR's weights column for any weight type W —
// pass the owning store's codec, [txn.Store.WeightCodec].
//
// The codec is consulted only for weight types the fixed-width layout cannot
// size, so a float64, int64 or int32 graph publishes byte-identical bytes with
// or without it. A nil wcodec is accepted and behaves exactly as
// [CaptureGraph].
//
// The codec is captured here rather than passed at publish time so that a
// Capture stays what it claims to be: a self-contained image that
// [WriteCapture] can publish without any further input about how to encode it.
func CaptureGraphWithWeightCodec[N comparable, W any](
	g *lpg.Graph[N, W],
	cs *csr.CSR[W],
	codec keyEncoder[N],
	wcodec weightEncoder[W],
	at *lpg.Snapshot,
) (*Capture[W], error) {
	defer metrics.Time("store.snapshot.CaptureGraph").Stop()
	c, err := captureGraph(g, cs, codec, at)
	if err != nil {
		metrics.IncCounter("store.snapshot.CaptureGraph.errors", 1)
		return c, err
	}
	c.wenc = wcodec
	return c, nil
}

// one capture per component: labels + properties + mapper + tombstones + edgehandles + indexes
func captureGraph[N comparable, W any](
	g *lpg.Graph[N, W],
	cs *csr.CSR[W],
	codec keyEncoder[N],
	at *lpg.Snapshot,
) (*Capture[W], error) {
	if cs == nil {
		return nil, errors.New("snapshot: nil CSR capture")
	}
	// The instant this image is being taken at. Read FIRST, before any component is
	// serialised, so the recorded instant can only be at or BEFORE the state the
	// image contains — never after it. Getting that direction wrong would let
	// recovery restore a clock below data the snapshot already holds.
	//
	// AS OF THE CAPTURE'S OWN INSTANT (rmp #2310). Writers no longer stop for a
	// capture, so "the present" is a moving target and reading it here would record an
	// instant the components do not describe. The snapshot's own start timestamp IS the
	// instant every component below is read at, so it is exactly what the image
	// contains — not merely at-or-before it.
	//
	// A nil snapshot means the caller is reading the present under its own exclusion,
	// which is the only remaining shape that can do so; then the clock is the instant.
	commitTS := g.MVCCStats().Now
	if at != nil {
		commitTS = at.StartTS()
	}
	out := &Capture[W]{csr: cs, commitTS: commitTS}
	// Name the instant for the index payloads ONLY when the caller supplied one.
	// A present-time capture (at == nil) cannot pair its read with a WAL
	// watermark, so it publishes no watermark and its payloads are never
	// hydratable — see [Manifest.IndexesCommitTS].
	if at != nil {
		out.indexesCommitTS, out.indexesQuiesced = at.StartTS(), true
	}

	// ONE WALK OF THE MAPPER, and every number below derives from it (rmp #2310).
	//
	// A concurrent capture must not compute the same set twice: writers commit between
	// two walks, so a mapper written at one moment and a dead set counted at another do
	// not agree. That disagreement was measured and narrowed three times — 8 nodes, then
	// 10, then 2 — without ever closing, because the window IS the design. So the walk
	// happens once here and its results are handed to the writers.
	//
	// interned is membership as of the instant: the ids the image carries at all. dead
	// is the subset of those the instant sees as removed. Order is their difference,
	// which is exactly what a recovery reconstructs — it interns every mapper entry and
	// then applies the tombstones.
	var interned map[graph.NodeID]struct{}
	var dead []graph.NodeID
	if at != nil {
		interned = make(map[graph.NodeID]struct{}, g.AdjList().Mapper().Len())
		// MEMBERSHIP IS "EVER BORN AS OF THE INSTANT" (WAL v2 step 1,
		// docs/design-wal-v2.md §3.2). An id is carried when it had been assigned at
		// the instant and some committed transaction had created it by then, alive or
		// since removed. Every other id — interned by a transaction still open at the
		// instant, by one that later aborted, or after the instant — is a HOLE: absent
		// from mapper.bin and not a tombstone. [graph.Mapper.LoadFrom] accepts holes,
		// so no interleaving of interning, commits and aborts makes the image
		// unloadable, and the refusal this walk used to raise (the retired ErrCaptureNotQuiesced)
		// cannot occur.
		//
		// A hole rather than a tombstone matters after the instant: a key written as
		// a tombstone is a REMOVED node, which an append (AddEdge) does not revive,
		// while the live graph — where the key's creation was open or aborted, and a
		// later transaction created it through an edge alone — holds it alive (design
		// risk 7, pinned by checkpoint.TestCheckpoint_KeyInternedAtInstantRevivedByAddEdgeOnly).
		g.AdjList().Mapper().Walk(func(id graph.NodeID, _ N) bool {
			if !g.NodeInternedAsOf(id, at) || !g.NodeBornAsOf(id, at) {
				return true
			}
			interned[id] = struct{}{}
			if !g.NodeExistsAsOf(id, at) {
				dead = append(dead, id)
			}
			return true
		})
		// tombstones.bin's input contract is ASCENDING ids, and the walk above does not
		// produce them in that order: a NodeID packs as (intra << shardBits) | shard and
		// Walk is shard-major, so it yields 0, 256, 512, …, 1, 257, … on any graph with
		// more than one node in a shard. The present-time path gets its ascending order
		// from the roaring bitmap's ToArray; this one has to sort. O(D log D) in the
		// tombstone count, after an O(V) walk.
		slices.Sort(dead)
		// Order is NOT computed here. It comes from the two writers' own emitted counts
		// below, because a number counted here and bytes written later are two moments,
		// and under -race that gap reopened the disagreement this task spent four fixes
		// narrowing. The walk's job is to decide MEMBERSHIP once; the writers report how
		// much of it they actually serialised.
	}

	var err error
	// edgehandles.bin — emitted ONLY when the graph carries per-handle edge
	// metadata; WriteEdgeHandles reports that itself via emitted. It is
	// captured FIRST because its walk produces the most garbage (one property
	// map per handle from lpg's per-handle reader): run while the image is
	// still empty, that garbage peaks on the smallest live heap (rmp #3144).
	// Every component reads the same instant, so the order changes no byte.
	var ehSink chunkSink
	size, crc, emitted, ehErr := WriteEdgeHandles(&ehSink, g, at)
	if ehErr != nil {
		return nil, fmt.Errorf("snapshot: capture %s: %w", EdgeHandlesFile, ehErr)
	}
	if emitted {
		out.edgeHandles = component{chunks: ehSink.take(), size: size, crc: crc, present: true}
	}
	captureBoundary(at)

	// labels.bin — always emitted (possibly empty), matching the writer.
	if out.labels, err = captureComponent(func(w io.Writer) (int64, uint32, error) {
		return writeLabels(w, g, at, snapshotRegistry, captureBufSize, nil)
	}); err != nil {
		return nil, fmt.Errorf("snapshot: capture %s: %w", LabelsFile, err)
	}
	captureBoundary(at)

	// properties.bin — always emitted (possibly empty), matching the writer.
	if out.properties, err = captureComponent(func(w io.Writer) (int64, uint32, error) {
		// A CSR without a handle column cannot carry the identities
		// edgehandles.bin keys properties by, so the per-pair records carry
		// every slot's (see writePropertiesSlots).
		return writePropertiesSlots(w, g, at, snapshotPropertyKeys, newPropValueArena, captureBufSize, cs.HandlesSlice() == nil, nil)
	}); err != nil {
		return nil, fmt.Errorf("snapshot: capture %s: %w", PropertiesFile, err)
	}
	captureBoundary(at)

	// mapper.bin — emitted for every key type when a codec is supplied,
	// otherwise for string-keyed graphs only (the v2 fallback).
	var mapperNodes uint64
	if out.mapper, mapperNodes, err = captureMapper(g, codec, interned); err != nil {
		return nil, fmt.Errorf("snapshot: capture %s: %w", MapperFile, err)
	}

	// nodeids.bin — the per-shard high-water marks, with every mapper.bin. A
	// capture read's watermark was taken at the instant and covers every id the
	// image carries; any other capture reads the mapper now, after its walk,
	// which covers everything walked. Each mark is raised to the shard's logged
	// reservation limit (WAL v2 step 4, docs/design-wal-v2.md §2.4, §3.3): a
	// checkpoint calls this after reading its redo position W, and a reservation
	// is published under the WAL writer's mutex in the same hold that appends it,
	// so every reservation below W is read here. An id a later transaction takes
	// from such a reservation is thereby never reissued, even once the segment
	// holding the reservation is reclaimed.
	if out.mapper.present {
		m := g.AdjList().Mapper()
		wm := at.InternWatermark()
		if wm == nil {
			wm = m.Watermark()
		}
		next := wm.Next()
		reserved := m.ReservedLimits()
		for i := range next {
			next[i] = max(next[i], reserved[i])
		}
		if out.nodeIDs, err = captureComponent(func(w io.Writer) (int64, uint32, error) {
			return WriteNodeIDs(w, &next)
		}); err != nil {
			return nil, fmt.Errorf("snapshot: capture %s: %w", NodeIDsFile, err)
		}
	}

	// tombstones.bin — emitted ONLY when the instant sees a removed node, from the set
	// the single walk above produced. A present-time capture keeps the old behaviour.
	var deadWritten uint64
	if at != nil {
		if len(dead) > 0 {
			if out.tombstones, err = captureComponent(func(w io.Writer) (int64, uint32, error) {
				size, crc, n, werr := writeTombstonesFromN(w, dead)
				deadWritten = n
				return size, crc, werr
			}); err != nil {
				return nil, fmt.Errorf("snapshot: capture %s: %w", TombstonesFile, err)
			}
		}
		// ORDER, from the two writers' OWN numbers: every mapper entry the image carries
		// minus every tombstone it carries. That is exactly what a recovery reconstructs
		// — it interns the first set and then applies the second — so the manifest cannot
		// describe a graph different from the one the bytes produce.
		//
		// Only when a mapper was actually EMITTED. Without one the image names no nodes
		// of its own (a codec-less, non-string-keyed graph), recovery reconstructs the
		// node set from the CSR alone, and mapperNodes is zero because nothing was
		// written — not because the graph is empty. Claiming a known order of zero there
		// would report an empty graph for a populated image.
		if out.mapper.present && mapperNodes >= deadWritten {
			out.order, out.orderKnown = mapperNodes-deadWritten, true
		}

	} else if g.TombstoneCountStored() > 0 {
		if out.tombstones, err = captureComponent(func(w io.Writer) (int64, uint32, error) {
			return WriteTombstones(w, g, nil)
		}); err != nil {
			return nil, fmt.Errorf("snapshot: capture %s: %w", TombstonesFile, err)
		}
	}

	captureBoundary(at)

	// indexes/<name>.bin — one payload per registered index that implements
	// [index.Serializer]. Captured here so the payloads match the adjacency
	// they index rather than a later state.
	if out.indexes, err = captureIndexes(g.IndexManager()); err != nil {
		return nil, err
	}

	cfg := g.Config()
	out.config = GraphConfig{Weightless: cfg.Weightless}
	return out, nil
}

// captureComponent runs a streaming component writer against an in-memory
// buffer and records the (bytes, size, CRC32C) triple it produced. The writer's
// own size and CRC are kept verbatim, so the captured component is byte- and
// manifest-identical to one streamed straight to a file.
//
// The in-memory sink is a [chunkSink], not a bytes.Buffer: a bytes.Buffer fed
// in small flushes regrows by doubling, copying every prior byte at each step
// and ending with up to twice the component's size in capacity (rmp #3083).
func captureComponent(write func(io.Writer) (int64, uint32, error)) (component, error) {
	var sink chunkSink
	size, crc, err := write(&sink)
	if err != nil {
		return component{}, err
	}
	return component{chunks: sink.take(), size: size, crc: crc, present: true}, nil
}

// captureBoundary forces a garbage collection between two components of a
// capture taken at an MVCC instant — the checkpointer's capture (and the one
// recovery takes when it migrates a legacy store, which is a checkpoint). A
// present-time capture (at == nil, the offline writer) never collects.
//
// # Why the collection is forced
//
// A checkpoint runs against the live heap of the whole graph (4.1 GiB on the
// audited store), and the Go GC paces itself against that heap: with GOGC=100
// it lets the heap reach about twice the live heap before it collects. A
// capture allocates gigabytes of short-lived data while it walks the graph, so
// left to the pacer the checkpoint peaked at 11-14 GiB (rmp #3144). Collecting
// at each component boundary returns the heap to the live graph plus the image
// built so far before the next component starts, so each component's garbage
// stacks on that floor and not on the previous components' garbage. It never
// changes GOGC or GOMEMLIMIT for the process.
//
// # Cost
//
// Four forced collections per capture, each a full mark of the live heap
// (the checkpointer forces a fifth before it verifies the published snapshot).
// Measured on the audited store (rmp #3144, live heap 5.1-6.4 GiB at the
// boundaries): 200-245 ms each, about 1.07 s for the five. The checkpoint as a
// whole still got faster, 9.80-10.39 s at e69e50e2 against 9.07-9.64 s, because
// the capture now allocates 5,553 MiB instead of 16,175 MiB; and its peak
// HeapInuse fell from 12,658-12,666 MiB to 6,846-6,847 MiB.
//
// # Only on a large heap (rmp #3175)
//
// The collection is forced only when the process's live heap is at least
// [gcgate.CheckpointThreshold]. Below it the bound is not worth a full cycle:
// the pacer already collects once the heap doubles, so a skip can add at most
// about the threshold to the peak, while a forced cycle costs its fixed
// stop-the-world overhead each time. The simulator's checkpoints, on a 2-6 MiB
// live heap, spent 27 % of their test's CPU in these collections.
func captureBoundary(at *lpg.Snapshot) {
	if at != nil {
		// Crash-injection point between two components of a checkpoint's
		// capture, with part of the image in memory and nothing published
		// (rmp #3144). Compiled out (no-op) in every released binary.
		crashpoint.Breakpoint("snapshot.capture.component-boundary")
		gcgate.CollectIfLiveAtLeast(gcgate.CheckpointThreshold)
	}
}

// Chunk sizes of a [chunkSink]: the first chunk is chunkSinkFirst bytes and
// each later one doubles, up to chunkSinkMax.
const (
	chunkSinkFirst = 4 << 10
	chunkSinkMax   = 1 << 20
)

// chunkSink is the append-only in-memory io.Writer [captureComponent] serialises
// a component into. It stores the bytes in a list of chunks that are never
// copied, while writing or after: [chunkSink.take] hands the chunks over as
// they are, and [chunkSink.adopt] takes another sink's chunks without copying.
// The total allocation is therefore the component's size plus at most one
// partly filled chunk, against two to four times the size for a bytes.Buffer
// grown by doubling, or twice for chunks joined into one slice.
//
// A chunkSink is used by one goroutine at a time; it is not safe for
// concurrent use. The zero value is ready to use.
type chunkSink struct {
	chunks [][]byte // every chunk but the last is full
	n      int      // total bytes written
}

// Write appends p. It never fails.
func (s *chunkSink) Write(p []byte) (int, error) {
	written := len(p)
	for len(p) > 0 {
		last := len(s.chunks) - 1
		if last < 0 || len(s.chunks[last]) == cap(s.chunks[last]) {
			next := chunkSinkFirst
			if last >= 0 {
				next = min(2*cap(s.chunks[last]), chunkSinkMax)
			}
			s.chunks = append(s.chunks, make([]byte, 0, next))
			last++
		}
		c := s.chunks[last]
		k := min(len(p), cap(c)-len(c))
		s.chunks[last] = append(c, p[:k]...)
		p = p[k:]
	}
	s.n += written
	return written, nil
}

// take returns the written bytes as the list of chunks they were written into,
// in order, and empties the sink. No byte is copied.
func (s *chunkSink) take() [][]byte {
	out := s.chunks
	s.chunks, s.n = nil, 0
	return out
}

// adopt appends chunks, in order, as if their bytes had been written, without
// copying them; the sink owns them from then on. A later Write may fill the
// spare capacity of the last adopted chunk, which the sink now owns.
func (s *chunkSink) adopt(chunks [][]byte) {
	for _, c := range chunks {
		if len(c) == 0 {
			continue
		}
		s.chunks = append(s.chunks, c)
		s.n += len(c)
	}
}

// captureMapper serialises the NodeID->key interning table. With a codec it is
// emitted for every key type (a self-sufficient snapshot); without one it is
// emitted only when N is string, and the returned component is absent
// otherwise, which keeps the snapshot at v2 exactly as before.
func captureMapper[N comparable, W any](g *lpg.Graph[N, W], codec keyEncoder[N], interned map[graph.NodeID]struct{}) (comp component, emitted uint64, err error) {
	mapper := g.AdjList().Mapper()
	// BOUNDED AT THE CAPTURED INSTANT (rmp #2310). An id interned after `at` must not
	// reach the image: the recovered graph would hold a node that did not exist at the
	// instant the image claims. An id interned before it stays even if its node was
	// already removed — that pairing of mapper entry plus tombstone is how a removal
	// survives a restart.
	var include func(graph.NodeID) bool
	if interned != nil {
		include = func(id graph.NodeID) bool { _, ok := interned[id]; return ok }
	}
	if codec != nil {
		comp, err = captureComponent(func(w io.Writer) (int64, uint32, error) {
			var n uint64
			size, crc, n, werr := writeMapperN(w, mapper, codec, include, captureBufSize)
			emitted = n
			return size, crc, werr
		})
		return comp, emitted, err
	}
	// Reflection-free probe, mirroring writeMapperIfStringKeyed: only the
	// string-keyed mapper has a codec-free serialisation.
	stringMapper, ok := any(mapper).(*graph.Mapper[string])
	if !ok {
		// No mapper is emitted at all, so the image names no nodes of its own and
		// [Capture.Order] falls back to the CSR, exactly as it did before.
		return component{}, 0, nil
	}
	comp, err = captureComponent(func(w io.Writer) (int64, uint32, error) {
		size, crc, n, werr := writeMapperStringN(w, stringMapper, include, captureBufSize)
		emitted = n
		return size, crc, werr
	})
	return comp, emitted, err
}

// captureIndexes serialises each registered index that supports serialisation.
// It mirrors writeIndexesWith's selection rules — skip a subscriber that is not
// an [index.Serializer] (rebuild-on-restart), skip an index dropped between
// ListIndexes and GetIndex, and reject a name that would escape the indexes/
// directory — so the published set is identical, only captured earlier.
//
// UNLIKE EVERY SIBLING COMPONENT, IT TAKES NO INSTANT. WriteEdgeHandles,
// captureMapper and the CSR build are all bounded at `at`; an index is not,
// because an [index.Manager] exposes no as-of read — [index.Serializer.Serialize]
// dumps the live index. A payload can therefore include a transaction that
// committed after `at`, during this very serialisation.
//
// That is why the instant the manifest records for these payloads
// ([Capture.IndexesCommitTS]) is documented as a FLOOR: everything committed
// after `at` is above the WAL watermark and so lands in the suffix a recovery
// replays, and the reader refuses a payload whose (label, property) that suffix
// touched. Widening the payload past `at` can only make the reader MORE
// conservative, never wrong.
func captureIndexes(m *index.Manager) ([]capturedIndex, error) {
	if m == nil || m.Count() == 0 {
		return nil, nil
	}
	names := m.ListIndexes()
	out := make([]capturedIndex, 0, len(names))
	for _, name := range names {
		sub, err := m.GetIndex(name)
		if err != nil {
			// Race: dropped between ListIndexes and GetIndex. The manager is
			// the source of truth and a dropped index has no state to keep.
			continue
		}
		ser, ok := sub.(index.Serializer)
		if !ok {
			continue
		}
		if err := validateIndexName(name); err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		if serr := ser.Serialize(&buf); serr != nil {
			return nil, fmt.Errorf("snapshot: index %q: %w", name, serr)
		}
		b := buf.Bytes()
		out = append(out, capturedIndex{
			name: name,
			comp: component{
				chunks:  [][]byte{b},
				size:    int64(len(b)),
				crc:     crc32.Checksum(b, castagnoli),
				present: true,
			},
		})
	}
	return out, nil
}
