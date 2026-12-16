package snapshot

import (
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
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
// one-shot writer uses. See the deleted CaptureGraph for the obligations each mode carries.
//
// Concurrency: a Capture is an immutable value once returned; it shares no
// state with the graph it was taken from and is safe to publish from another
// goroutine.
//
// Cost: a Capture holds the whole serialised snapshot in memory until it is
// published. That is the price of an atomic image; see the deleted CaptureGraph.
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
