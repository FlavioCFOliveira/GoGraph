package snapshot

// properties.bin format (little-endian throughout).
//
//   ['SPRP' magic = 0x53505250]  uint32
//   [format-version = 1]         uint32
//   [keyTableLen]                uint64
//   [keys: keyTableLen × (uint32 utf8Len, [utf8Len]byte)]
//   [nodePropEntries]            uint64
//   [node records:
//       uint64 NodeID
//       uint32 keyIdx       (index into the embedded key string table)
//       uint8  kind         (lpg.PropertyKind: PropString..PropList)
//       uint32 valueLen
//       [valueLen]byte value
//   ]
//   [edgePropEntries]            uint64
//   [edge records:
//       uint64 src
//       uint64 dst
//       uint32 keyIdx
//       uint8  kind
//       uint32 valueLen
//       [valueLen]byte value
//   ]
//
// Value bytes per kind (fixed-width — varint is intentionally avoided
// so the file is straightforward to dump and inspect with xxd):
//
//   PropString  (1) → raw utf-8 bytes (valueLen = byte length)
//   PropInt64   (2) → 8 bytes LE (binary.LittleEndian.Uint64)
//   PropFloat64 (3) → 8 bytes LE (math.Float64bits → LE uint64)
//   PropBool    (4) → 1 byte (0x00 false / 0x01 true)
//   PropTime    (5) → 16 bytes: uint64 seconds (Unix epoch) || uint64
//                     nanoseconds-within-second. Reconstituted via
//                     time.Unix(sec, nsec).UTC().
//   PropBytes   (6) → raw bytes (valueLen = byte length).
//   PropList    (7) → uint32 LE element-count followed by element-count
//                     sub-records, each encoded as:
//                         uint8  elem-kind
//                         uint32 elem-valueLen
//                         [elem-valueLen]byte elem-value
//                     Nesting is not permitted: list elements must not be
//                     PropList themselves.
//   PropTemporal (8) → the lpg.Temporal binary encoding (a kind byte and
//                     fixed-width fields; see [lpg.Temporal.AppendBinary]).
//                     Format version 2 and later (rmp #3186). In a version-1
//                     file a temporal is a PropString whose first byte tags
//                     its kind; the reader converts it.
//   PropPoint   (9) → the lpg.Point binary encoding: int64 SRID LE, then X, Y
//                     and, for a 3D SRID, Z as float64 LE bits (24 or 32
//                     bytes; see [lpg.Point.AppendBinary]). Format version 3
//                     and later (rmp #2048).
//
// The whole file is covered by a single CRC32C (Castagnoli) recorded
// in the surrounding manifest's FileEntry, including the magic
// header. The reader recomputes the CRC end-to-end at load time.

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"math"
	"slices"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/edgepropseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/snaprestore"
)

// PropertiesFile is the conventional file name carrying the durable
// LPG typed-property state inside a v2 snapshot directory. It is a
// sibling of [CSRFile] and [LabelsFile] and is referenced by an
// additional entry in [Manifest.Files] when the writer emitted any
// property at all.
const PropertiesFile = "properties.bin"

// MetricPropertiesSkippedEmptyRegistry counts how many times [WriteProperties]
// proved, from an empty property-key registry, that no node and no edge carries
// a property and therefore skipped the O(V + E) collection walk (rmp #2271).
//
// The property counterpart of [MetricLabelsSkippedEmptyRegistry]; see that
// constant for why an engagement counter is required rather than optional.
const MetricPropertiesSkippedEmptyRegistry = "store.snapshot.WriteProperties.skippedEmptyRegistry"

// propertiesMagic is the four-byte magic ('S','P','R','P') that
// prefixes every properties.bin file. Stored as a uint32 LE; the
// magic bytes appear on disk as 'SPRP'.
const propertiesMagic uint32 = 0x50525053

// propertiesFormatVersion is the properties.bin internal format
// version the writer emits. It is independent of [ManifestVersion]: a
// properties.bin layout change bumps this without forcing a manifest
// schema bump.
//
// Version 2 (rmp #3186) added PropTemporal (kind 8): a string in it is always a
// string. Version 3 (rmp #2048) added PropPoint (kind 9); a version-2 file never
// holds one and is read unchanged. A build that predates a version refuses the
// file as [ErrPropertiesCorrupted] ("unsupported properties format version").
const propertiesFormatVersion uint32 = 3

// propertiesFormatVersionTemporal is the version written from rmp #3186 until rmp
// #2048, still read. It differs from the current version only in never holding a
// PropPoint.
const propertiesFormatVersionTemporal uint32 = 2

// propertiesFormatVersionTagged is the version written before rmp #3186, still
// read. A temporal in it is a PropString whose first byte tags its kind, which
// the reader converts with [lpg.UpgradeLegacyTagged].
const propertiesFormatVersionTagged uint32 = 1

// ErrPropertiesCorrupted is returned by [ReadProperties] when the
// properties.bin file is structurally malformed (bad magic, truncated
// record, key index past the embedded key table, unknown kind, or a
// value length implausibly large).
var ErrPropertiesCorrupted = errors.New("snapshot: properties.bin corrupted")

// NodePropertyEntry pairs a NodeID with the key string-table index,
// the kind tag, and the encoded value bytes for one property attached
// to that node. A node carrying P properties yields P entries.
type NodePropertyEntry struct {
	ValueBytes []byte
	NodeID     uint64
	KeyIdx     uint32
	Kind       lpg.PropertyKind
}

// EdgePropertyEntry pairs an (src, dst) NodeID couple with the key
// string-table index, the kind tag, and the encoded value bytes for
// one property attached to that edge. An edge carrying P properties
// yields P entries; as with labels, parallel edges between the same
// endpoints fold into the same edgeKey on disk just as they do in
// [lpg.Graph]'s in-memory shards.
type EdgePropertyEntry struct {
	ValueBytes []byte
	Src        uint64
	Dst        uint64
	KeyIdx     uint32
	Kind       lpg.PropertyKind
}

// PropertiesReadback is the structural parse of a properties.bin
// file. The caller materialises it back into a live [lpg.Graph] via
// [ApplyPropertiesToGraph] once the underlying mapper is populated.
type PropertiesReadback struct {
	Keys           []string
	NodeProperties []NodePropertyEntry
	EdgeProperties []EdgePropertyEntry
	// slotRule is non-nil when the readback came from a snapshot of manifest
	// version [ManifestVersionSlotProps] or later, whose edge records describe
	// the slots without a stable handle only; see [slotPropsRule].
	// [LoadSnapshotFull] sets it; a readback parsed by [ReadProperties] alone
	// carries the v1 rule (nil). A pointer keeps the readback the size it was.
	slotRule *slotPropsRule
	// legacyTags reports a [propertiesFormatVersionTagged] file: its tagged
	// temporal strings are converted when the values are decoded (rmp #3186).
	legacyTags bool
}

// slotPropsRule is the edge-record rule of a version-6 snapshot: a record
// restores onto the slots that carried no stable handle when the snapshot was
// written, which are those with handle 0 and those whose handle the CSR apply
// minted above mintedAbove, the largest handle of the snapshot's csr.bin.
type slotPropsRule struct {
	mintedAbove uint64
}

// timeValueSize is the fixed on-disk size of an encoded PropTime
// value (uint64 sec + uint64 nsec).
const timeValueSize = 16

// boolValueSize is the fixed on-disk size of an encoded PropBool
// value (single byte: 0x00 / 0x01).
const boolValueSize = 1

// fixed64ValueSize is the fixed on-disk size of an encoded PropInt64
// or PropFloat64 value.
const fixed64ValueSize = 8

// maxValueLen caps a single property's encoded value at 1 GiB.
// Larger values are rejected by [ReadProperties] as corruption —
// without this cap, a flipped byte in the length prefix could ask the
// reader to allocate an absurd buffer.
//
// # It is the MODULE's cap on a property value (rmp #2750)
//
// Because this reader refuses anything larger, this is the largest value the
// checkpoint format can carry, and therefore the largest value the module may
// accept at all: a value that commits to the WAL but cannot be folded into a
// snapshot makes phase-1 capture fail with [ErrFieldTooLong] on every
// checkpoint attempt, for as long as it lives in the graph, and the WAL prefix
// is never truncated. store/txn holds the same number as its
// maxSnapshotValueLen and refuses such a value at COMMIT, where the caller can
// still act on it, so this cap now bounds what may be WRITTEN and not only what
// may be read back.
//
// The two constants are separate declarations of one number — store/txn does
// not import this package — and each side's test names the other, so neither
// can be moved alone. Note that the two formats measure the same value
// DIFFERENTLY: the per-element widths below (fixed64ValueSize, timeValueSize)
// make a list of integers or timestamps larger here than in the WAL, which is
// exactly how a value could pass the WAL's bounds and fail this one.
const maxValueLen = 1 << 30

// propertiesCapHintMax caps an eager slice reservation in [ReadProperties]
// so a hostile count (up to the implausibility ceilings: 1<<30 for the key
// table, 1<<40 for the record arrays) cannot drive a multi-gigabyte
// allocation before the per-record reads fail on a truncated body. The reader
// validates the count against the ceiling first, then grows via append.
// Mirrors labels.go's labelsCapHintMax and tombstones.go's tombstonesCapHintMax.
const propertiesCapHintMax = 1 << 20

// WriteProperties serialises every node and edge property attached
// to g into w in the properties.bin format documented at the top of
// this file. It returns the number of bytes written and the CRC32C of
// the serialised payload — both stored in the manifest's [FileEntry]
// for the properties.bin component so [LoadSnapshotFull] can verify
// integrity at load time.
//
// The CRC32C covers the entire on-disk file, including the magic
// header. This lets the manifest's CRC field validate every byte of
// properties.bin end-to-end without a separate inner-payload
// checksum.
//
// The on-disk key string table is populated by walking g's
// [lpg.PropertyKeyRegistry] in interning order; the keyIdx written
// for each (node | edge) record indexes into that table.
//
// Concurrency contract: [lpg.PropertyKeyRegistry] is a lock-free,
// copy-on-write structure (see its own doc), so the walk relies on the
// same lock-free / RLock-only primitives the public LPG accessors
// expose, with no RLock held across the key-table snapshot and the
// later node/edge enumeration — the identical structure [WriteLabels]
// uses for labels, and the identical narrow race applies: a key
// interned strictly between those two reads and immediately attached
// to a node/edge is visible to the enumeration but absent from the
// already-captured key table, which the collectors detect and reject
// with a "not in registry snapshot" error. As in [WriteLabels],
// WriteProperties re-captures and retries the key-table snapshot plus
// record collection as one consistent unit (self-healing, bounded by
// [maxRegistryCaptureRetries]); the monotonic append-only registry
// guarantees the retry converges (#1880). Budget exhaustion under
// sustained churn falls back to the prior fail-stop — a clean abort of
// this checkpoint attempt with nothing written or truncated — never a
// silently inconsistent record.
func WriteProperties[N comparable, W any](w io.Writer, g *lpg.Graph[N, W], at *lpg.Snapshot) (size int64, crc uint32, err error) {
	return writeProperties(w, g, at, snapshotPropertyKeys, newPropValueArena, componentBufMax)
}

// newPropValueArena is the production value-arena factory: it hands writeProperties
// a fresh, empty [propValueArena] for each self-heal attempt.
func newPropValueArena() *propValueArena { return &propValueArena{} }

// writeProperties is the seam-injected body of [WriteProperties]. snapKeys
// captures the property-key table and newArena allocates the per-attempt value
// arena at the top of every self-heal attempt; production passes the real
// [snapshotPropertyKeys] and [newPropValueArena], and the retry-loop wiring tests
// substitute per-call closures — one that interns a fresh key to force a
// re-capture, and one that records every arena handed out so the "fresh arena per
// attempt" invariant can be asserted (#1890). Both are ordinary per-call
// parameters — there is no package-level mutable state, so writeProperties stays
// exactly as re-entrant and safe for concurrent independent calls as before.
//
// properties write: header + key table + node records + edge records, each guarded
func writeProperties[N comparable, W any](
	w io.Writer,
	g *lpg.Graph[N, W],
	at *lpg.Snapshot,
	snapKeys func(*lpg.PropertyKeyRegistry) []string,
	newArena func() *propValueArena,
	bufSize int,
) (size int64, crc uint32, err error) {
	return writePropertiesSlots(w, g, at, snapKeys, newArena, bufSize, false, nil)
}

// writePropertiesSlots is [writeProperties] choosing which slots a pair's edge
// record coalesces. With allEdgeSlots false (every snapshot whose csr.bin
// carries the graph's handle column) it coalesces the handle-less slots only,
// because each handled slot's properties are its edgehandles.bin record (rmp
// #3138). With allEdgeSlots true it coalesces every slot of the pair: the
// snapshot's csr.bin carries no handle column, so its edgehandles.bin records
// name handles the restored slots will not carry, and the per-pair records are
// the only form of the edge properties that restore finds a slot for. Restoring
// such a snapshot, the CSR apply mints every slot's handle above the image's
// (absent) maximum, so a version-6 per-pair record reaches every slot of its
// pair, as it was written.
func writePropertiesSlots[N comparable, W any](
	w io.Writer,
	g *lpg.Graph[N, W],
	at *lpg.Snapshot,
	snapKeys func(*lpg.PropertyKeyRegistry) []string,
	newArena func() *propValueArena,
	bufSize int,
	allEdgeSlots bool,
	cp *cancelPoll,
) (size int64, crc uint32, err error) {
	defer metrics.Time("store.snapshot.WriteProperties").Stop()

	bw := bufio.NewWriterSize(w, bufSize)
	hasher := crc32.New(castagnoli)
	tee := io.MultiWriter(bw, hasher)

	if err := binary.Write(tee, binary.LittleEndian, propertiesMagic); err != nil {
		metrics.IncCounter("store.snapshot.WriteProperties.errors", 1)
		return 0, 0, err
	}
	if err := binary.Write(tee, binary.LittleEndian, propertiesFormatVersion); err != nil {
		metrics.IncCounter("store.snapshot.WriteProperties.errors", 1)
		return 0, 0, err
	}

	// Capture the property-key table and serialise the node/edge property
	// records as ONE consistent unit BEFORE emitting any of them. Phase 2 is
	// lock-free, so a concurrent commit may intern a brand-new property key
	// between the key snapshot and the node/edge walk, making that key visible
	// to the walk but absent from the snapshot; the collectors detect this and
	// return an error. Because the registry is monotonic and append-only, a
	// re-snapshot after such a race includes the new key, so a bounded retry
	// self-heals (typically first retry). Exhausting the budget under sustained
	// adversarial churn falls back to the prior fail-stop (return the error →
	// the checkpoint attempt aborts, the WAL is retained, the next tick
	// retries) — no correctness or durability regression (#1880). Each attempt
	// uses a FRESH value arena and fresh record bodies, so nothing of a
	// discarded attempt reaches the output.
	//
	// The records are serialised straight into two in-memory bodies (one for
	// the node section, one for the edge section) as the walk produces them,
	// because the format writes each section's COUNT before its records. Until
	// rmp #3144 they were first materialised as []NodePropertyEntry /
	// []EdgePropertyEntry plus a value arena (5.5 GiB of transient records on
	// the audited store) and serialised afterwards; the bodies hold exactly the
	// bytes that will be emitted, and are handed on without a copy.
	var keys []string
	var nodeBody, edgeBody chunkSink
	var nodeCount, edgeCount uint64
	var nodeBytes, edgeBytes int64
	// scratch is the reusable fixed-header buffer for every node and edge
	// record (25 bytes covers the larger edge header).
	var scratch [25]byte
	for attempt := 0; ; attempt++ {
		keys = snapKeys(g.PropertyKeys())
		nodeBody, edgeBody = chunkSink{}, chunkSink{}
		nodeCount, edgeCount, nodeBytes, edgeBytes = 0, 0, 0, 0
		// EMPTY-REGISTRY SHORT-CIRCUIT (rmp #2271), the property counterpart of
		// the one in writeLabels. Both collectors are O(V), the edge one
		// O(V + E), and this runs inside the checkpoint's exclusion window where
		// the cost is paid by every blocked writer.
		//
		// A property can only be attached through the key registry, which is
		// append-only and never reassigns an id, so an EMPTY key table proves no
		// node and no edge carries a property. The converse does not hold — a
		// key stays interned after its last value is deleted — so a non-empty
		// table still walks, which is correct.
		//
		// Measured on 200 000 nodes and 100 000 edges carrying no properties:
		// 14.578 ms before, and the walk is skipped entirely after.
		if len(keys) == 0 {
			// See the note on MetricLabelsSkippedEmptyRegistry: the skip changes
			// no byte and no allocation, so this counter is the only way a test
			// can prove it engaged rather than silently not firing.
			metrics.IncCounter(MetricPropertiesSkippedEmptyRegistry, 1)
			break
		}
		// A fresh arena per attempt; it is reset after every node and pair, so
		// it never holds more than one node's or one pair's values.
		arena := newArena()
		// werr is a serialisation refusal (a value over the format's cap): it is
		// not a key-table race, so it fails the write at once instead of
		// retrying.
		var werr error
		cerr := streamNodePropertyRecords(g, at, keys, arena, cp, func(rec *NodePropertyEntry) error {
			n, err := writeNodePropRecord(&nodeBody, scratch[:], rec)
			if err != nil {
				werr = err
				return err
			}
			nodeBytes += n
			nodeCount++
			return nil
		})
		if cerr == nil {
			cerr = streamEdgePropertyRecords(g, at, keys, arena, allEdgeSlots, cp, func(rec *EdgePropertyEntry) error {
				n, err := writeEdgePropRecord(&edgeBody, scratch[:], rec)
				if err != nil {
					werr = err
					return err
				}
				edgeBytes += n
				edgeCount++
				return nil
			})
		}
		if werr != nil {
			metrics.IncCounter("store.snapshot.WriteProperties.errors", 1)
			return 0, 0, werr
		}
		if cerr == nil {
			break
		}
		if attempt >= maxRegistryCaptureRetries {
			metrics.IncCounter("store.snapshot.WriteProperties.captureRetryExhausted", 1)
			metrics.IncCounter("store.snapshot.WriteProperties.errors", 1)
			return 0, 0, cerr
		}
		metrics.IncCounter("store.snapshot.WriteProperties.captureRetry", 1)
	}

	// Emit the now-consistent key table.
	if err := binary.Write(tee, binary.LittleEndian, uint64(len(keys))); err != nil {
		metrics.IncCounter("store.snapshot.WriteProperties.errors", 1)
		return 0, 0, err
	}
	for _, key := range keys {
		if err := checkSnapshotStringLen("property key", len(key)); err != nil {
			metrics.IncCounter("store.snapshot.WriteProperties.errors", 1)
			return 0, 0, err
		}
		//nolint:gosec // G115: bounded by checkSnapshotStringLen("property key") just above, which aborts WriteProperties at maxStringTableLen (1 MiB) — the cap ReadProperties enforces (rmp #2743)
		if err := binary.Write(tee, binary.LittleEndian, uint32(len(key))); err != nil {
			metrics.IncCounter("store.snapshot.WriteProperties.errors", 1)
			return 0, 0, err
		}
		if _, err := tee.Write([]byte(key)); err != nil {
			metrics.IncCounter("store.snapshot.WriteProperties.errors", 1)
			return 0, 0, err
		}
	}

	if err := binary.Write(tee, binary.LittleEndian, nodeCount); err != nil {
		metrics.IncCounter("store.snapshot.WriteProperties.errors", 1)
		return 0, 0, err
	}
	if err := emitBody(w, bw, hasher, &nodeBody); err != nil {
		metrics.IncCounter("store.snapshot.WriteProperties.errors", 1)
		return 0, 0, err
	}
	if err := binary.Write(tee, binary.LittleEndian, edgeCount); err != nil {
		metrics.IncCounter("store.snapshot.WriteProperties.errors", 1)
		return 0, 0, err
	}
	if err := emitBody(w, bw, hasher, &edgeBody); err != nil {
		metrics.IncCounter("store.snapshot.WriteProperties.errors", 1)
		return 0, 0, err
	}

	if err := bw.Flush(); err != nil {
		metrics.IncCounter("store.snapshot.WriteProperties.errors", 1)
		return 0, 0, err
	}

	// Total bytes: 4 (magic) + 4 (formatVersion) + 8 (keyCount)
	// + for each key: 4 (utf8Len) + utf8Len bytes
	// + 8 (nodeCount) + nodeBytes
	// + 8 (edgeCount) + edgeBytes.
	total := int64(4 + 4 + 8)
	for _, key := range keys {
		total += 4 + int64(len(key))
	}
	total += 8 + nodeBytes
	total += 8 + edgeBytes
	return total, hasher.Sum32(), nil
}

// emitBody appends a serialised section held in body to the component stream:
// bw (the buffered writer over w) is flushed so the section lands after
// everything already written, the section's bytes are fed to hasher, and the
// chunks are handed to w without a copy when w is itself a [chunkSink] (a
// capture), or written to w in order otherwise. body is empty afterwards.
func emitBody(w io.Writer, bw *bufio.Writer, hasher hash.Hash32, body *chunkSink) error {
	if err := bw.Flush(); err != nil {
		return err
	}
	chunks := body.take()
	for _, c := range chunks {
		_, _ = hasher.Write(c) // hash.Hash.Write never returns an error
	}
	if dst, ok := w.(*chunkSink); ok {
		dst.adopt(chunks)
		return nil
	}
	for _, c := range chunks {
		if _, err := w.Write(c); err != nil {
			return err
		}
	}
	return nil
}

// writeNodePropRecord writes one node property record and returns the
// number of bytes emitted (always 8 + 4 + 1 + 4 + len(value)).
// scratch must be a caller-owned buffer of at least 17 bytes, reused across
// records so the encode allocates nothing per record.
func writeNodePropRecord(w io.Writer, scratch []byte, rec *NodePropertyEntry) (int64, error) {
	if err := checkSnapshotValueLen("node property value", len(rec.ValueBytes)); err != nil {
		return 0, err
	}
	// Pack the fixed 17-byte header — NodeID(8) | KeyIdx(4) | Kind(1) |
	// valLen(4) — into the reused scratch buffer and emit it in one Write.
	// This is byte-identical to the per-field binary.Write/LittleEndian
	// encoding it replaces, but avoids that path's per-field reflection
	// (scalar boxed to any) and scratch make([]byte,n) — two heap allocations
	// per field. The buffer is allocated once by the caller, so the per-record
	// cost is zero allocations.
	hdr := scratch[:17]
	binary.LittleEndian.PutUint64(hdr[0:8], rec.NodeID)
	binary.LittleEndian.PutUint32(hdr[8:12], rec.KeyIdx)
	hdr[12] = byte(rec.Kind)
	//nolint:gosec // G115: bounded by checkSnapshotValueLen("node property value"), the first statement of writeNodePropRecord, which fail-stops at maxValueLen (1 GiB) — the cap ReadProperties enforces (rmp #2743)
	binary.LittleEndian.PutUint32(hdr[13:17], uint32(len(rec.ValueBytes)))
	if _, err := w.Write(hdr); err != nil {
		return 0, err
	}
	if len(rec.ValueBytes) > 0 {
		if _, err := w.Write(rec.ValueBytes); err != nil {
			return 0, err
		}
	}
	return int64(17 + len(rec.ValueBytes)), nil
}

// writeEdgePropRecord writes one edge property record and returns the
// number of bytes emitted (8 + 8 + 4 + 1 + 4 + len(value)).
// scratch must be a caller-owned buffer of at least 25 bytes, reused across
// records so the encode allocates nothing per record.
func writeEdgePropRecord(w io.Writer, scratch []byte, rec *EdgePropertyEntry) (int64, error) {
	if err := checkSnapshotValueLen("edge property value", len(rec.ValueBytes)); err != nil {
		return 0, err
	}
	// Pack the fixed 25-byte header — Src(8) | Dst(8) | KeyIdx(4) | Kind(1) |
	// valLen(4) — into the reused scratch buffer and emit it in one Write,
	// byte-identical to the per-field binary.Write encoding but without its
	// per-field boxing and per-field scratch allocation.
	hdr := scratch[:25]
	binary.LittleEndian.PutUint64(hdr[0:8], rec.Src)
	binary.LittleEndian.PutUint64(hdr[8:16], rec.Dst)
	binary.LittleEndian.PutUint32(hdr[16:20], rec.KeyIdx)
	hdr[20] = byte(rec.Kind)
	//nolint:gosec // G115: bounded by checkSnapshotValueLen("edge property value"), the first statement of writeEdgePropRecord, which fail-stops at maxValueLen (1 GiB) — the cap ReadProperties enforces (rmp #2743)
	binary.LittleEndian.PutUint32(hdr[21:25], uint32(len(rec.ValueBytes)))
	if _, err := w.Write(hdr); err != nil {
		return 0, err
	}
	if len(rec.ValueBytes) > 0 {
		if _, err := w.Write(rec.ValueBytes); err != nil {
			return 0, err
		}
	}
	return int64(25 + len(rec.ValueBytes)), nil
}

// snapshotPropertyKeys returns the key table in interning order. We
// rely on [lpg.PropertyKeyRegistry.Resolve] which honours the
// registry's own RWMutex; iterating by id from 0 upwards is
// well-defined because PropertyKeyID is dense and assigned
// monotonically by [lpg.PropertyKeyRegistry.Intern].
func snapshotPropertyKeys(reg *lpg.PropertyKeyRegistry) []string {
	out := make([]string, 0, 16)
	for i := uint32(0); ; i++ {
		name, ok := reg.Resolve(lpg.PropertyKeyID(i))
		if !ok {
			break
		}
		out = append(out, name)
	}
	return out
}

// streamNodePropertyRecords walks every interned node and hands emit one
// [NodePropertyEntry] per (node, key, value) triple, in the order the format
// requires. An entry, and the value bytes it points into the arena, are valid
// only during the emit call. keys is the
// registry snapshot taken by [snapshotPropertyKeys]; we re-intern
// each key name to translate the LPG's runtime PropertyKeyID back
// into the snapshot's key-table index. The two indexes are equal in
// practice (both follow interning order), but the explicit lookup
// keeps the writer robust against a future divergence.
func streamNodePropertyRecords[N comparable, W any](
	g *lpg.Graph[N, W],
	at *lpg.Snapshot,
	keys []string,
	arena *propValueArena,
	cp *cancelPoll,
	emit func(*NodePropertyEntry) error,
) error {
	idx := buildKeyIndex(keys)
	// out holds ONE node's records at a time: they are sorted, emitted and
	// dropped before the next node is visited, so the collector never holds
	// more than one node's properties (rmp #3144).
	out := make([]NodePropertyEntry, 0, 32)
	// Snapshot node IDs inside Mapper.Walk; resolve properties afterwards by
	// streaming each node's bag through the lock-free
	// [lpg.Graph.NodePropertiesByIDFunc], which holds only the property-shard
	// read lock and never re-enters the Mapper (so it is safe against a
	// concurrent intern, #1648 — see [collectInternedNodeIDs]). Streaming avoids
	// the throwaway map[string]PropertyValue that NodePropertiesByID allocates
	// per node, and the values are packed into the shared arena rather than a
	// []byte per value — the two dominant allocations of the prior collector.
	// The visit closure is defined ONCE and reused for every node (it captures
	// the stable idx/arena/out plus a per-node curNodeID), so NodePropertiesByIDFunc
	// does not allocate a fresh escaping closure per node.
	var visitErr error
	var curNodeID uint64
	visit := func(key string, val lpg.PropertyValue) {
		if visitErr != nil {
			return
		}
		ki, ok := idx[key]
		if !ok {
			visitErr = fmt.Errorf("snapshot: node property key %q not in registry snapshot", key)
			return
		}
		vb, encErr := encodePropertyValueInto(arena, val)
		if encErr != nil {
			visitErr = encErr
			return
		}
		out = append(out, NodePropertyEntry{
			NodeID:     curNodeID,
			KeyIdx:     ki,
			Kind:       val.Kind(),
			ValueBytes: vb,
		})
	}
	for _, id := range collectInternedNodeIDs(g) {
		if err := cp.poll(); err != nil {
			return err
		}
		curNodeID = uint64(id)
		clear(out)
		out = out[:0]
		arena.reset()
		start := 0
		g.NodePropertiesByIDFuncAsOf(id, at, visit)
		if visitErr != nil {
			return visitErr
		}
		// Emit each node's records in ascending KeyIdx order, exactly as
		// [streamEdgePropertyRecords] does for a pair. The bag is visited in
		// its own order, and a bag promoted to the map tier (more than
		// smallBagMax entries, or a kind the stream does not model, such as a
		// list) is visited in Go's randomised map order, so two snapshots of
		// the IDENTICAL graph would otherwise disagree byte for byte
		// (rmp #2519). A node carries few properties, so the sort is cheap.
		if len(out)-start > 1 {
			slices.SortFunc(out[start:], func(a, b NodePropertyEntry) int {
				return cmp.Compare(a.KeyIdx, b.KeyIdx)
			})
		}
		for i := range out {
			if err := emit(&out[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// streamEdgePropertyRecords walks every interned source node,
// snapshots its adjacency via the lock-free [adjlist.AdjList.LoadEntry],
// and hands emit one [EdgePropertyEntry] per (src, dst, key, value) tuple.
// An entry, and the value bytes it points into the arena, are valid only
// during the emit call.
// Each (src, dst) pair is visited once even when the graph is a
// multigraph: an edge record is keyed by endpoints only.
//
// Since manifest version 6 (rmp #3138) a pair's record coalesces only the
// slots that carry no stable handle, unless allSlots (see
// [writePropertiesSlots]). A handled slot's properties are the cells its
// edgehandles.bin record carries, their only on-disk home; writing them here
// too stored every handled relationship's properties twice.
func streamEdgePropertyRecords[N comparable, W any](
	g *lpg.Graph[N, W],
	at *lpg.Snapshot,
	keys []string,
	arena *propValueArena,
	allSlots bool,
	cp *cancelPoll,
	emit func(*EdgePropertyEntry) error,
) error {
	idx := buildKeyIndex(keys)
	var rec EdgePropertyEntry
	adj := g.AdjList()
	// seen dedups the (possibly parallel-edge) destinations of one source so each
	// (src,dst) pair is emitted once; coalesce reproduces EdgePropertiesByID's
	// per-pair last-write-wins map by keyIdx. Both are allocated ONCE and cleared
	// per source / per pair, replacing the per-source `seen` map and the per-pair
	// map that EdgePropertiesByID allocates (the dominant edge-path allocations);
	// values are packed into the shared arena rather than a []byte each.
	//
	// Snapshot source IDs inside Mapper.Walk; resolve adjacency and edge
	// properties afterwards via the lock-free [adjlist.AdjList.LoadEntry] and
	// [lpg.Graph.ForEachEdgePropertyByID]. Neither re-enters the Mapper, so this
	// is safe against a concurrent intern (#1648 — see [collectInternedNodeIDs]).
	seen := make(map[graph.NodeID]struct{}, 16)
	coalesce := make(map[uint32]lpg.PropertyValue, 4)
	var dsts []graph.NodeID
	var keyOrder []uint32
	var visitErr error
	// The visit closure is defined ONCE and reused for every pair (it captures
	// the stable idx and the reused coalesce map), so ForEachEdgePropertyByID does
	// not allocate a fresh escaping closure per pair. It coalesces the pair's
	// properties last-write-wins by keyIdx, matching EdgePropertiesByID (which
	// builds the same map and is itself defined in terms of ForEachEdgePropertyByID).
	visit := func(key string, val lpg.PropertyValue) {
		if visitErr != nil {
			return
		}
		ki, ok := idx[key]
		if !ok {
			visitErr = fmt.Errorf("snapshot: edge property key %q not in registry snapshot", key)
			return
		}
		coalesce[ki] = val
	}
	for _, srcID := range collectInternedNodeIDs(g) {
		if err := cp.poll(); err != nil {
			return err
		}
		neighbours, _ := adj.LoadEntry(srcID)
		if len(neighbours) == 0 || (!allSlots && allSlotsHandled(g.EntryViewAsOf(srcID, at))) {
			continue
		}
		src := uint64(srcID)
		dsts = distinctDestinationsSorted(neighbours, seen, dsts)
		for _, dstID := range dsts {
			clear(coalesce)
			arena.reset()
			if allSlots {
				g.ForEachEdgePropertyByIDAsOf(srcID, dstID, at, visit)
			} else {
				edgepropseam.ForEachHandlelessEdgeProperty(g, srcID, dstID, at, visit)
			}
			if visitErr != nil {
				return visitErr
			}
			dst := uint64(dstID)
			// Emit in ascending KeyIdx order. Ranging over coalesce directly
			// would inherit Go's randomised map iteration order, so two
			// snapshots of the IDENTICAL graph would disagree byte-for-byte
			// whenever an edge carries two or more properties — the durable
			// artefact must be a deterministic function of the graph's content.
			keyOrder = keyOrder[:0]
			for ki := range coalesce {
				keyOrder = append(keyOrder, ki)
			}
			slices.Sort(keyOrder)
			for _, ki := range keyOrder {
				val := coalesce[ki]
				vb, encErr := encodePropertyValueInto(arena, val)
				if encErr != nil {
					return encErr
				}
				rec = EdgePropertyEntry{
					Src:        src,
					Dst:        dst,
					KeyIdx:     ki,
					Kind:       val.Kind(),
					ValueBytes: vb,
				}
				if err := emit(&rec); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// allSlotsHandled reports whether every slot of the entry v carries a stable
// handle, or v carries no edge property at all: either way none of its pairs
// has an edge record in a version-6 properties.bin, and the per-pair reads are
// skipped.
func allSlotsHandled[W any](v adjlist.EntryView[W]) bool {
	if v.Aux == nil {
		return true
	}
	if len(v.Handles) != len(v.Neighbours) {
		return false
	}
	for _, h := range v.Handles {
		if h == 0 {
			return false
		}
	}
	return true
}

// buildKeyIndex returns name -> keyTableIndex.
func buildKeyIndex(names []string) map[string]uint32 {
	m := make(map[string]uint32, len(names))
	for i, n := range names {
		m[n] = uint32(i)
	}
	return m
}

// encodePropertyValue returns the on-disk byte payload for v. Layout
// per kind is fixed-width to keep the format human-debuggable.
func encodePropertyValue(v lpg.PropertyValue) ([]byte, error) {
	switch v.Kind() {
	case lpg.PropString:
		s, _ := v.String()
		return []byte(s), nil
	case lpg.PropInt64:
		i, _ := v.Int64()
		out := make([]byte, fixed64ValueSize)
		//nolint:gosec // G115: int64->uint64 is a same-width bit reinterpretation, reversed exactly by the int64(Uint64) decode at properties.go:1055
		binary.LittleEndian.PutUint64(out, uint64(i))
		return out, nil
	case lpg.PropFloat64:
		f, _ := v.Float64()
		out := make([]byte, fixed64ValueSize)
		binary.LittleEndian.PutUint64(out, math.Float64bits(f))
		return out, nil
	case lpg.PropBool:
		b, _ := v.Bool()
		if b {
			return []byte{0x01}, nil
		}
		return []byte{0x00}, nil
	case lpg.PropTime:
		t, _ := v.Time()
		out := make([]byte, timeValueSize)
		// We store seconds since the Unix epoch + nanosecond remainder
		// within the second. time.Unix(sec, nsec) reconstitutes the
		// instant exactly; we force .UTC() at decode time to drop the
		// caller's location (snapshots travel between machines).
		//nolint:gosec // G115: int64->uint64 is a same-width bit reinterpretation, reversed exactly by the int64(Uint64) decode at properties.go:1071
		binary.LittleEndian.PutUint64(out[0:8], uint64(t.Unix()))
		//nolint:gosec // G115: time.Time.Nanosecond() is documented to return an int in [0,999999999], which widens to uint64 losslessly; decoded back at properties.go:1073
		binary.LittleEndian.PutUint64(out[8:16], uint64(t.Nanosecond()))
		return out, nil
	case lpg.PropBytes:
		b, _ := v.Bytes()
		// Copy so the on-disk payload does not alias the caller-held
		// slice (which the graph might mutate after the snapshot is
		// written).
		out := make([]byte, len(b))
		copy(out, b)
		return out, nil
	case lpg.PropList:
		return encodeListPropertyValue(v)
	case lpg.PropTemporal:
		t, _ := v.Temporal()
		return t.AppendBinary(nil)
	case lpg.PropPoint:
		p, _ := v.Point()
		return p.AppendBinary(nil)
	default:
		return nil, fmt.Errorf("snapshot: unknown property kind %d", v.Kind())
	}
}

// encodeListPropertyValue encodes a PropList value as:
//
//	uint32 LE element-count
//	element-count × ( uint8 elem-kind | uint32 elem-valueLen | [elem-valueLen]byte elem-value )
//
// Nested lists are rejected: list elements must not be PropList.
//
// # Why this refusal is now unreachable in practice, and why it stays (rmp #2783)
//
// This is the ORIGINAL refusal of a nested list in the module, and for a long
// time it was the only one. That made it the wrong refusal in the wrong place:
// it fires when the checkpointer folds an already-committed graph, so a nested
// list written through the Go API was acknowledged as durable and only condemned
// later, at which point every checkpoint failed for as long as the value lived
// and the WAL prefix was never truncated (the permanent block rmp #2750 named).
// Worse, store/txn's WAL encoder had no PropList element arm at all, so it wrote
// such an element as (kind 7 | length 0): the inner list was destroyed at write
// time, both WAL decoders then refused the unknown element kind, and replay
// stopped inside an already-committed transaction — dropping that transaction and
// every one after it while Open reported success.
//
// store/txn now refuses the same value AT COMMIT, with
// txn.ErrNestedPropertyList, so no new store can reach this function with a
// nested list. The refusal here is kept all the same, for two reasons: it is the
// last line of defence for a graph assembled by any route that does not pass
// through store/txn's encoder (a snapshot written from an in-memory lpg.Graph
// populated directly), and a fold that could not represent the value must fail
// loudly rather than write a snapshot that silently disagrees with the graph it
// captured.
//
// The decision recorded here is REFUSE, not support. openCypher restricts a
// property value to a primitive or a flat list of primitives and classifies a
// nested list as InvalidPropertyType, so supporting one would mean widening two
// durable formats to carry a value the query language rejects. See
// txn.ErrNestedPropertyList for the full account and the measured evidence.
func encodeListPropertyValue(v lpg.PropertyValue) ([]byte, error) {
	elems, _ := v.List()
	var buf []byte
	//nolint:gosec // G115: 2^32 elements imply len(buf) >= 5*2^32; every consumer of encodePropertyValue now fail-stops the result at maxValueLen (1 GiB) before its length prefix is emitted — properties.go via checkSnapshotValueLen in writeNodePropRecord/writeEdgePropRecord, edgehandles.go via the same check at its per-property header (rmp #2743 closed the edgehandles hole this note used to name)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(elems)))
	for _, elem := range elems {
		if elem.Kind() == lpg.PropList {
			return nil, fmt.Errorf("snapshot: nested PropList not supported")
		}
		payload, err := encodePropertyValue(elem)
		if err != nil {
			return nil, err
		}
		buf = append(buf, byte(elem.Kind()))
		//nolint:gosec // G115: payload is appended to buf, so len(payload) >= 2^32 implies len(buf) > MaxUint32; buf is in turn fail-stopped at maxValueLen by checkSnapshotValueLen on BOTH consumers, properties.go and edgehandles.go (rmp #2743)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(payload)))
		buf = append(buf, payload...)
	}
	return buf, nil
}

// propValueArena packs encoded property-value bytes into chunked backing
// buffers so the snapshot writer allocates a handful of chunks instead of one
// []byte per property value. A value's bytes are a three-index sub-slice of a
// chunk; when a chunk cannot fit the next value a fresh chunk is started,
// leaving the previous chunk alive via the sub-slices already handed out (which
// the collected records retain until they are written). It is owned by the
// single snapshot-writer goroutine and is NOT safe for concurrent use.
type propValueArena struct{ chunk []byte }

// reset makes the arena's current chunk available again from its start. Every
// slice reserve handed out before the reset may then be overwritten, so the
// caller resets only once it no longer uses them (the snapshot writer resets
// after each node's or pair's records are serialised, rmp #3144).
func (a *propValueArena) reset() { a.chunk = a.chunk[:0] }

// propValueArenaChunk is the default backing-chunk size; a value larger than it
// gets its own exact-sized chunk.
const propValueArenaChunk = 64 << 10

// reserve returns a sub-slice of length n (capped to n) for the caller to write
// the value bytes into. The region is drawn from freshly-extended, zero-filled
// chunk capacity, so it never aliases a previously returned slice.
func (a *propValueArena) reserve(n int) []byte {
	if n == 0 {
		return nil
	}
	if cap(a.chunk)-len(a.chunk) < n {
		sz := propValueArenaChunk
		if n > sz {
			sz = n
		}
		a.chunk = make([]byte, 0, sz)
	}
	start := len(a.chunk)
	a.chunk = a.chunk[:start+n]
	return a.chunk[start : start+n : start+n]
}

// encodePropertyValueInto is the arena-backed counterpart of
// [encodePropertyValue]: it writes v's on-disk bytes into the arena and returns
// the owning sub-slice, byte-identical to encodePropertyValue's output but
// without a per-value heap allocation. PropList falls back to the recursive
// encoder + one copy (lists are rare and nested lists are rejected).
func encodePropertyValueInto(a *propValueArena, v lpg.PropertyValue) ([]byte, error) {
	switch v.Kind() {
	case lpg.PropString:
		s, _ := v.String()
		b := a.reserve(len(s))
		copy(b, s)
		return b, nil
	case lpg.PropInt64:
		i, _ := v.Int64()
		b := a.reserve(fixed64ValueSize)
		//nolint:gosec // G115: int64->uint64 is a same-width bit reinterpretation, reversed exactly by the int64(Uint64) decode at properties.go:1055 (arena variant of :605)
		binary.LittleEndian.PutUint64(b, uint64(i))
		return b, nil
	case lpg.PropFloat64:
		f, _ := v.Float64()
		b := a.reserve(fixed64ValueSize)
		binary.LittleEndian.PutUint64(b, math.Float64bits(f))
		return b, nil
	case lpg.PropBool:
		bb, _ := v.Bool()
		b := a.reserve(1)
		if bb {
			b[0] = 0x01
		} else {
			b[0] = 0x00
		}
		return b, nil
	case lpg.PropTime:
		t, _ := v.Time()
		b := a.reserve(timeValueSize)
		//nolint:gosec // G115: int64->uint64 is a same-width bit reinterpretation, reversed exactly by the int64(Uint64) decode at properties.go:1071 (arena variant of :625)
		binary.LittleEndian.PutUint64(b[0:8], uint64(t.Unix()))
		//nolint:gosec // G115: time.Time.Nanosecond() is documented to return an int in [0,999999999], which widens to uint64 losslessly (arena variant of :626)
		binary.LittleEndian.PutUint64(b[8:16], uint64(t.Nanosecond()))
		return b, nil
	case lpg.PropBytes:
		src, _ := v.Bytes()
		b := a.reserve(len(src))
		copy(b, src)
		return b, nil
	case lpg.PropList:
		payload, err := encodeListPropertyValue(v)
		if err != nil {
			return nil, err
		}
		b := a.reserve(len(payload))
		copy(b, payload)
		return b, nil
	case lpg.PropTemporal:
		t, _ := v.Temporal()
		var scratch [320]byte
		enc, err := t.AppendBinary(scratch[:0])
		if err != nil {
			return nil, err
		}
		b := a.reserve(len(enc))
		copy(b, enc)
		return b, nil
	case lpg.PropPoint:
		p, _ := v.Point()
		var scratch [32]byte
		enc, err := p.AppendBinary(scratch[:0])
		if err != nil {
			return nil, err
		}
		b := a.reserve(len(enc))
		copy(b, enc)
		return b, nil
	default:
		return nil, fmt.Errorf("snapshot: unknown property kind %d", v.Kind())
	}
}

// ReadProperties parses a properties.bin payload produced by
// [WriteProperties]. It performs strict structural validation: a
// missing or wrong magic, a future format-version byte, a truncated
// record, an unknown kind tag, or a key-table index that points
// beyond the embedded string table all surface as
// [ErrPropertiesCorrupted].
//
// The caller is responsible for verifying the surrounding manifest
// CRC matches the file bytes (the [LoadSnapshotFull] helper does
// this); this function only enforces the structural contract.
//
// properties read: header + key table + node records + edge records, each bounds-checked
func ReadProperties(r io.Reader) (PropertiesReadback, error) {
	defer metrics.Time("store.snapshot.ReadProperties").Stop()
	br := bufio.NewReader(r)

	keys, legacyTags, err := readPropertiesKeys(br)
	if err != nil {
		metrics.IncCounter("store.snapshot.ReadProperties.errors", 1)
		return PropertiesReadback{}, err
	}
	keyCount := uint64(len(keys))

	nodeCount, err := readPropertiesSectionCount(br, "node-property")
	if err != nil {
		metrics.IncCounter("store.snapshot.ReadProperties.errors", 1)
		return PropertiesReadback{}, err
	}
	// Clamp the eager reservation: a hostile nodeCount (up to 1<<40, a make()
	// of nodeCount*40 bytes) is bounded to propertiesCapHintMax; the per-record
	// read loop grows via append and fails on the first truncated read.
	nodes := make([]NodePropertyEntry, 0, capHint(nodeCount, propertiesCapHintMax))
	for i := uint64(0); i < nodeCount; i++ {
		var rec NodePropertyEntry
		// nil scratch: every record keeps its own value bytes.
		if err := readNodePropRecord(br, &rec, keyCount, nil); err != nil {
			metrics.IncCounter("store.snapshot.ReadProperties.errors", 1)
			return PropertiesReadback{}, err
		}
		nodes = append(nodes, rec)
	}

	edgeCount, err := readPropertiesSectionCount(br, "edge-property")
	if err != nil {
		metrics.IncCounter("store.snapshot.ReadProperties.errors", 1)
		return PropertiesReadback{}, err
	}
	// Clamp the eager reservation: a hostile edgeCount (up to 1<<40) is bounded
	// to propertiesCapHintMax; the per-record read loop grows via append.
	edges := make([]EdgePropertyEntry, 0, capHint(edgeCount, propertiesCapHintMax))
	for i := uint64(0); i < edgeCount; i++ {
		var rec EdgePropertyEntry
		if err := readEdgePropRecord(br, &rec, keyCount, nil); err != nil {
			metrics.IncCounter("store.snapshot.ReadProperties.errors", 1)
			return PropertiesReadback{}, err
		}
		edges = append(edges, rec)
	}

	return PropertiesReadback{
		Keys:           keys,
		NodeProperties: nodes,
		EdgeProperties: edges,
		legacyTags:     legacyTags,
	}, nil
}

// readPropertiesKeys reads the properties.bin header (magic and format
// version) and the embedded key string table. Every failure wraps
// [ErrPropertiesCorrupted]. It is shared by [ReadProperties] and the streamed
// restore ([restoreProperties]), so both enforce one structural contract.
//
// legacyTags reports a [propertiesFormatVersionTagged] file, whose temporal
// values are tagged strings the caller converts with [lpg.UpgradeLegacyTagged].
func readPropertiesKeys(br *bufio.Reader) (keys []string, legacyTags bool, err error) {
	var magic uint32
	if err := binary.Read(br, binary.LittleEndian, &magic); err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	if magic != propertiesMagic {
		return nil, false, fmt.Errorf("%w: bad magic %#x", ErrPropertiesCorrupted, magic)
	}
	var version uint32
	if err := binary.Read(br, binary.LittleEndian, &version); err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	if version != propertiesFormatVersion && version != propertiesFormatVersionTemporal && version != propertiesFormatVersionTagged {
		return nil, false, fmt.Errorf("%w: unsupported properties format version %d",
			ErrPropertiesCorrupted, version)
	}

	var keyCount uint64
	if err := binary.Read(br, binary.LittleEndian, &keyCount); err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	if keyCount > 1<<30 {
		return nil, false, fmt.Errorf("%w: implausible key count %d",
			ErrPropertiesCorrupted, keyCount)
	}
	// Clamp the eager reservation: a hostile keyCount (up to 1<<30, a ~16 GiB
	// string-header allocation) is bounded to propertiesCapHintMax; the
	// per-key read loop grows via append and fails on the first truncated read.
	keys = make([]string, 0, capHint(keyCount, propertiesCapHintMax))
	for i := uint64(0); i < keyCount; i++ {
		var n uint32
		if err := binary.Read(br, binary.LittleEndian, &n); err != nil {
			return nil, false, fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
		}
		if n > maxStringTableLen {
			return nil, false, fmt.Errorf("%w: implausible key len %d",
				ErrPropertiesCorrupted, n)
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, false, fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
		}
		keys = append(keys, string(buf))
	}
	return keys, version == propertiesFormatVersionTagged, nil
}

// readPropertiesSectionCount reads the record count that opens the node or the
// edge section of properties.bin (what names it in the error) and rejects an
// implausible one. Every failure wraps [ErrPropertiesCorrupted].
func readPropertiesSectionCount(br *bufio.Reader, what string) (uint64, error) {
	var count uint64
	if err := binary.Read(br, binary.LittleEndian, &count); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	if count > 1<<40 {
		return 0, fmt.Errorf("%w: implausible %s count %d",
			ErrPropertiesCorrupted, what, count)
	}
	return count, nil
}

// snapshotEagerReadCap bounds the up-front allocation for a length-prefixed
// value read from an untrusted snapshot component. A value up to this size is
// pre-sized exactly (a single allocation, identical to the historical make); a
// larger declared length grows incrementally as bytes actually arrive. This
// keeps the common case (keys, scalar values, typical strings) unchanged while
// bounding the pathological case: a forged length up to the per-kind ceiling
// (maxValueLen / maxMapperKeyLen = 1 GiB) can no longer force a large
// speculative make ahead of the read failing on the truncated component.
const snapshotEagerReadCap = 1 << 20

// readLenPrefixedValue reads exactly n bytes from br into a fresh slice without
// eagerly reserving an untrusted n. The caller has already enforced the
// per-kind maximum and any fixed-width length; this bounds only the SPECULATIVE
// allocation. It returns nil for n == 0, and a raw error (io.EOF /
// io.ErrUnexpectedEOF on a short read) for the caller to wrap with its own
// corruption sentinel. bytes.Buffer grows geometrically, so on the large-n path
// the peak transient stays ~2x the bytes truly present, never ~n.
func readLenPrefixedValue(br *bufio.Reader, n uint32) ([]byte, error) {
	if n == 0 {
		return nil, nil
	}
	if n <= snapshotEagerReadCap {
		buf := make([]byte, n)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, err
		}
		return buf, nil
	}
	var b bytes.Buffer
	b.Grow(snapshotEagerReadCap)
	if _, err := io.CopyN(&b, br, int64(n)); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// readLenPrefixedValueInto is [readLenPrefixedValue] for a caller that
// consumes the bytes before it reads the next value. With a non-nil scratch,
// a value up to [snapshotEagerReadCap] is read into *scratch, which grows to
// the largest such value seen and is reused, so a stream of values allocates
// nothing per value. A larger value, or a nil scratch, takes
// [readLenPrefixedValue]'s fresh allocation. The returned slice aliases
// *scratch until the next call; the caller must not retain it.
func readLenPrefixedValueInto(br *bufio.Reader, n uint32, scratch *[]byte) ([]byte, error) {
	if scratch == nil || n > snapshotEagerReadCap {
		return readLenPrefixedValue(br, n)
	}
	if n == 0 {
		return nil, nil
	}
	if cap(*scratch) < int(n) {
		*scratch = make([]byte, n)
	}
	buf := (*scratch)[:n]
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// readFixedLE returns the next n bytes of br, consuming them, without
// allocating. binary.Read allocates a scratch slice on every call (it reads
// through an io.Reader), which on the streamed restore of a 2.3 GB snapshot
// was millions of tiny objects sharing heap blocks with live strings (rmp
// #3134). Errors match binary.Read's: io.EOF when no byte is left,
// io.ErrUnexpectedEOF when fewer than n are, or the reader's own error. n
// must not exceed br's buffer size.
func readFixedLE(br *bufio.Reader, n int) ([]byte, error) {
	b, err := br.Peek(n)
	if len(b) < n {
		if err == io.EOF && len(b) > 0 {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	// Peek returned n bytes, so Discard(n) cannot fail.
	_, _ = br.Discard(n)
	return b, nil
}

// readUint32LE reads one little-endian uint32 from br without allocating;
// see [readFixedLE].
func readUint32LE(br *bufio.Reader) (uint32, error) {
	b, err := readFixedLE(br, 4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

// readUint64LE reads one little-endian uint64 from br without allocating;
// see [readFixedLE].
func readUint64LE(br *bufio.Reader) (uint64, error) {
	b, err := readFixedLE(br, 8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b), nil
}

// readNodePropRecord parses one node property record. A non-nil scratch makes
// out.ValueBytes alias *scratch until the next read (see
// [readLenPrefixedValueInto]); nil gives the record bytes of its own.
//
// record read: id + keyIdx + kind + length-prefixed value with bounds checks
func readNodePropRecord(br *bufio.Reader, out *NodePropertyEntry, keyCount uint64, scratch *[]byte) error {
	var err error
	if out.NodeID, err = readUint64LE(br); err != nil {
		return fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	if out.KeyIdx, err = readUint32LE(br); err != nil {
		return fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	if uint64(out.KeyIdx) >= keyCount {
		return fmt.Errorf("%w: node key idx %d >= %d",
			ErrPropertiesCorrupted, out.KeyIdx, keyCount)
	}
	kind, err := br.ReadByte()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	out.Kind = lpg.PropertyKind(kind)
	if !validKind(out.Kind) {
		return fmt.Errorf("%w: node unknown kind %d", ErrPropertiesCorrupted, out.Kind)
	}
	valLen, err := readUint32LE(br)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	if valLen > maxValueLen {
		return fmt.Errorf("%w: node value len %d > %d", ErrPropertiesCorrupted, valLen, maxValueLen)
	}
	if err := validateFixedLen(out.Kind, valLen); err != nil {
		return err
	}
	vb, err := readLenPrefixedValueInto(br, valLen, scratch)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	out.ValueBytes = vb
	return nil
}

// readEdgePropRecord parses one edge property record. scratch is used as in
// [readNodePropRecord].
//
// record read: src + dst + keyIdx + kind + length-prefixed value with bounds checks
func readEdgePropRecord(br *bufio.Reader, out *EdgePropertyEntry, keyCount uint64, scratch *[]byte) error {
	var err error
	if out.Src, err = readUint64LE(br); err != nil {
		return fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	if out.Dst, err = readUint64LE(br); err != nil {
		return fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	if out.KeyIdx, err = readUint32LE(br); err != nil {
		return fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	if uint64(out.KeyIdx) >= keyCount {
		return fmt.Errorf("%w: edge key idx %d >= %d",
			ErrPropertiesCorrupted, out.KeyIdx, keyCount)
	}
	kind, err := br.ReadByte()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	out.Kind = lpg.PropertyKind(kind)
	if !validKind(out.Kind) {
		return fmt.Errorf("%w: edge unknown kind %d", ErrPropertiesCorrupted, out.Kind)
	}
	valLen, err := readUint32LE(br)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	if valLen > maxValueLen {
		return fmt.Errorf("%w: edge value len %d > %d", ErrPropertiesCorrupted, valLen, maxValueLen)
	}
	if err := validateFixedLen(out.Kind, valLen); err != nil {
		return err
	}
	vb, err := readLenPrefixedValueInto(br, valLen, scratch)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
	}
	out.ValueBytes = vb
	return nil
}

// validKind reports whether k is one of the defined PropertyKind
// enum values. Anything else surfaces as corruption rather than
// silently degrading.
func validKind(k lpg.PropertyKind) bool {
	switch k {
	case lpg.PropString, lpg.PropInt64, lpg.PropFloat64,
		lpg.PropBool, lpg.PropTime, lpg.PropBytes, lpg.PropList, lpg.PropTemporal, lpg.PropPoint:
		return true
	}
	return false
}

// validateFixedLen enforces that fixed-width kinds (Int64, Float64,
// Bool, Time) carry exactly the expected number of bytes. Variable-
// width kinds (String, Bytes) accept any length up to maxValueLen.
func validateFixedLen(k lpg.PropertyKind, n uint32) error {
	switch k {
	case lpg.PropInt64, lpg.PropFloat64:
		if n != fixed64ValueSize {
			return fmt.Errorf("%w: kind %d expects %d-byte value, got %d",
				ErrPropertiesCorrupted, k, fixed64ValueSize, n)
		}
	case lpg.PropBool:
		if n != boolValueSize {
			return fmt.Errorf("%w: kind %d expects %d-byte value, got %d",
				ErrPropertiesCorrupted, k, boolValueSize, n)
		}
	case lpg.PropTime:
		if n != timeValueSize {
			return fmt.Errorf("%w: kind %d expects %d-byte value, got %d",
				ErrPropertiesCorrupted, k, timeValueSize, n)
		}
	}
	return nil
}

// decodePropertyValue rebuilds a [lpg.PropertyValue] from a record's
// raw value bytes. Length and validity have already been checked by
// the reader, so this function only handles the type-specific
// transcoding.
func decodePropertyValue(kind lpg.PropertyKind, raw []byte) (lpg.PropertyValue, error) {
	switch kind {
	case lpg.PropString:
		return lpg.StringValue(string(raw)), nil
	case lpg.PropInt64:
		if len(raw) != fixed64ValueSize {
			return lpg.PropertyValue{}, fmt.Errorf("%w: int64 value size %d", ErrPropertiesCorrupted, len(raw))
		}
		//nolint:gosec // G115: exact inverse of the uint64(int64) written at properties.go:609/724; len(raw) is pinned to 8 by the check at properties.go:1052
		return lpg.Int64Value(int64(binary.LittleEndian.Uint64(raw))), nil
	case lpg.PropFloat64:
		if len(raw) != fixed64ValueSize {
			return lpg.PropertyValue{}, fmt.Errorf("%w: float64 value size %d", ErrPropertiesCorrupted, len(raw))
		}
		return lpg.Float64Value(math.Float64frombits(binary.LittleEndian.Uint64(raw))), nil
	case lpg.PropBool:
		if len(raw) != boolValueSize {
			return lpg.PropertyValue{}, fmt.Errorf("%w: bool value size %d", ErrPropertiesCorrupted, len(raw))
		}
		return lpg.BoolValue(raw[0] != 0), nil
	case lpg.PropTime:
		if len(raw) != timeValueSize {
			return lpg.PropertyValue{}, fmt.Errorf("%w: time value size %d", ErrPropertiesCorrupted, len(raw))
		}
		//nolint:gosec // G115: exact inverse of uint64(t.Unix()) written at properties.go:630/744; len(raw) is pinned to 16 by the check at properties.go:1067
		sec := int64(binary.LittleEndian.Uint64(raw[0:8]))
		//nolint:gosec // G115: exact inverse of uint64(t.Nanosecond()) written at properties.go:632/746; len(raw) is pinned to 16 by the check at properties.go:1067
		nsec := int64(binary.LittleEndian.Uint64(raw[8:16]))
		return lpg.TimeValue(time.Unix(sec, nsec).UTC()), nil
	case lpg.PropBytes:
		// Allocate a fresh slice so the rebuilt PropertyValue does not
		// alias the readback's storage, which might later be
		// re-used / overwritten by the caller.
		cp := make([]byte, len(raw))
		copy(cp, raw)
		return lpg.BytesValue(cp), nil
	case lpg.PropList:
		return decodeListPropertyValue(raw)
	case lpg.PropTemporal:
		var t lpg.Temporal
		if err := t.UnmarshalBinary(raw); err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
		}
		return lpg.TemporalValue(t), nil
	case lpg.PropPoint:
		var p lpg.Point
		if err := p.UnmarshalBinary(raw); err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("%w: %w", ErrPropertiesCorrupted, err)
		}
		return lpg.PointValue(p), nil
	}
	return lpg.PropertyValue{}, fmt.Errorf("%w: decode unknown kind %d", ErrPropertiesCorrupted, kind)
}

// decodeVersionedPropertyValue is [decodePropertyValue] for a value read from a
// file that may predate rmp #3186: with legacyTags set, a tagged temporal string
// is converted to the PropTemporal it encodes ([lpg.UpgradeLegacyTagged]).
func decodeVersionedPropertyValue(kind lpg.PropertyKind, raw []byte, legacyTags bool) (lpg.PropertyValue, error) {
	v, err := decodePropertyValue(kind, raw)
	if err == nil && legacyTags {
		v = lpg.UpgradeLegacyTagged(v)
	}
	return v, err
}

// listElemMinBytes is the smallest number of bytes one PropList element
// can occupy on the wire: a 1-byte kind plus a 4-byte value-length
// prefix (the value itself may be zero bytes). It is the divisor used to
// bound a list capacity hint against the remaining input.
const listElemMinBytes = 5

// listCapHint returns a safe capacity hint for a PropList decode buffer.
// count is the untrusted element count from the wire; remaining is the
// number of bytes left to parse. Because each element consumes at least
// [listElemMinBytes] bytes, no more than remaining/listElemMinBytes
// elements can follow, so the hint is min(count, remaining/listElemMinBytes).
// This prevents a hostile count (up to ~4.3e9) from triggering a
// multi-gigabyte eager reservation while still pre-sizing accurately for
// legitimate lists.
func listCapHint(count uint32, remaining int) int {
	maxElems := remaining / listElemMinBytes
	if int64(count) < int64(maxElems) {
		return int(count)
	}
	return maxElems
}

// decodeListPropertyValue decodes the PropList wire format produced by
// [encodeListPropertyValue]:
//
//	uint32 LE element-count
//	element-count × ( uint8 elem-kind | uint32 elem-valueLen | [elem-valueLen]byte elem-value )
func decodeListPropertyValue(raw []byte) (lpg.PropertyValue, error) {
	if len(raw) < 4 {
		return lpg.PropertyValue{}, fmt.Errorf("%w: PropList: short element count", ErrPropertiesCorrupted)
	}
	count := binary.LittleEndian.Uint32(raw)
	raw = raw[4:]
	// count is an untrusted uint32 (up to ~4.3e9). Each element needs at
	// least listElemMinBytes on the wire, so at most len(raw)/listElemMinBytes
	// elements can actually follow; clamp the capacity hint to that ceiling
	// so a hostile count cannot drive a multi-GB eager reservation. The loop
	// below still validates and bounds every element, so a smaller-than-count
	// capacity only costs a few re-grows for a genuinely large legitimate list.
	elems := make([]lpg.PropertyValue, 0, listCapHint(count, len(raw)))
	for i := uint32(0); i < count; i++ {
		if len(raw) < 5 { // kind(1) + valueLen(4)
			return lpg.PropertyValue{}, fmt.Errorf("%w: PropList: truncated element header at index %d",
				ErrPropertiesCorrupted, i)
		}
		elemKind := lpg.PropertyKind(raw[0])
		elemLen := binary.LittleEndian.Uint32(raw[1:5])
		raw = raw[5:]
		// The encoder ([encodeListPropertyValue]) forbids nesting: a list
		// element is never itself a PropList. A nested PropList element kind
		// can therefore only come from a corrupt or hostile artifact, and
		// honouring it would recurse without a depth bound. Reject it as a
		// typed corruption error, enforcing the encoder's invariant exactly.
		if elemKind == lpg.PropList {
			return lpg.PropertyValue{}, fmt.Errorf("%w: PropList: nested PropList element at index %d not supported",
				ErrPropertiesCorrupted, i)
		}
		if uint64(len(raw)) < uint64(elemLen) {
			return lpg.PropertyValue{}, fmt.Errorf("%w: PropList: truncated element body at index %d",
				ErrPropertiesCorrupted, i)
		}
		elem, err := decodePropertyValue(elemKind, raw[:elemLen])
		if err != nil {
			return lpg.PropertyValue{}, fmt.Errorf("%w: PropList: element %d: %w",
				ErrPropertiesCorrupted, i, err)
		}
		elems = append(elems, elem)
		raw = raw[elemLen:]
	}
	return lpg.ListValue(elems), nil
}

// ApplyPropertiesToGraph replays rb into a live g. The pre-condition
// is that g's underlying mapper has already been populated with every
// NodeID referenced by rb — typically by replaying the WAL prefix
// covered by the snapshot, or by re-issuing the original AddNode /
// AddEdge calls. Records whose NodeID cannot be resolved by the
// mapper are skipped and counted via the
// `store.snapshot.ApplyProperties.unresolved` metric counter; the
// function does not return an error for them so a partial mapper
// degrades cleanly rather than aborting recovery mid-way.
//
// Edge property records whose endpoints are resolvable but whose
// edge is absent from the adjacency list (e.g., the CSR was not yet
// applied) are likewise skipped and counted under
// `store.snapshot.ApplyProperties.edgeMissing`; this matches
// [lpg.Graph.SetEdgeProperty]'s own no-op-on-missing-edge contract.
//
// An edge record of a readback that [LoadSnapshotFull] read from a snapshot of
// manifest version [ManifestVersionSlotProps] or later writes only the slots
// of its pair that carried no stable handle when the snapshot was written:
// handle 0, or a handle [ApplyCSRToGraph] minted above every handle of that
// snapshot's csr.bin. Any other edge record writes every slot of its pair, as
// [lpg.Graph.SetEdgeProperty] does.
//
// apply: bounds + mapper resolve + edge resolve + kind decode
//
//nolint:gocritic // hugeParam: rb is taken by value as it always was (exported signature); it grew by one pointer, the v6 edge rule.
func ApplyPropertiesToGraph[N comparable, W any](g *lpg.Graph[N, W], rb PropertiesReadback) error {
	defer metrics.Time("store.snapshot.ApplyPropertiesToGraph").Stop()
	var opts snaprestore.PropertyRestoreOptions
	if rb.slotRule != nil {
		opts.HandlelessEdges, opts.MintedAbove = true, rb.slotRule.mintedAbove
	}
	return feedPropertiesReadback(&rb, snaprestore.NewPropertyApplierWith(g, opts))
}

// feedPropertiesReadback hands every record of rb to sink in file order, then
// flushes it.
func feedPropertiesReadback(rb *PropertiesReadback, sink snaprestore.PropertySink) error {
	for i := range rb.NodeProperties {
		if err := feedNodeProperty(&rb.NodeProperties[i], rb.Keys, rb.legacyTags, sink); err != nil {
			return err
		}
	}
	for i := range rb.EdgeProperties {
		feedEdgeProperty(&rb.EdgeProperties[i], rb.Keys, rb.legacyTags, sink)
	}
	sink.Flush()
	return nil
}

// feedNodeProperty decodes one node property record and hands it to sink, the
// graph-side applier shared by [ApplyPropertiesToGraph] and the streamed
// restore ([restoreProperties]), so both make the same calls on the graph. A
// record whose key index or value does not resolve is skipped and counted; the
// error is the graph's refusal of the write.
func feedNodeProperty(np *NodePropertyEntry, keys []string, legacyTags bool, sink snaprestore.PropertySink) error {
	if uint64(np.KeyIdx) >= uint64(len(keys)) {
		metrics.IncCounter("store.snapshot.ApplyProperties.unresolved", 1)
		return nil
	}
	v, err := decodeVersionedPropertyValue(np.Kind, np.ValueBytes, legacyTags)
	if err != nil {
		metrics.IncCounter("store.snapshot.ApplyProperties.unresolved", 1)
		return nil //nolint:nilerr // an undecodable value is skipped and counted, never fatal (see ApplyPropertiesToGraph)
	}
	if err := sink.NodeProperty(graph.NodeID(np.NodeID), keys[np.KeyIdx], v); err != nil {
		return fmt.Errorf("snapshot.ApplyPropertiesToGraph: SetNodeProperty: %w", err)
	}
	return nil
}

// feedEdgeProperty decodes one edge property record and hands it to sink (see
// [feedNodeProperty]). It decodes the value, so ep.ValueBytes may be reused
// once it returns.
func feedEdgeProperty(ep *EdgePropertyEntry, keys []string, legacyTags bool, sink snaprestore.PropertySink) {
	if uint64(ep.KeyIdx) >= uint64(len(keys)) {
		metrics.IncCounter("store.snapshot.ApplyProperties.unresolved", 1)
		return
	}
	v, err := decodeVersionedPropertyValue(ep.Kind, ep.ValueBytes, legacyTags)
	if err != nil {
		metrics.IncCounter("store.snapshot.ApplyProperties.unresolved", 1)
		return
	}
	sink.EdgeProperty(graph.NodeID(ep.Src), graph.NodeID(ep.Dst), keys[ep.KeyIdx], v)
}

// maxCSRHandle returns the largest stable handle rb carries, 0 when it carries
// none. Restoring rb, [ApplyCSRToGraph] mints every handle it assigns to a
// handle-less slot above this value; a version-6 per-pair edge record restores
// onto exactly those slots (rmp #3138). It is a pure function, safe for
// concurrent use.
func maxCSRHandle(rb *CSRReadback) uint64 {
	var m uint64
	for _, h := range rb.Handles {
		m = max(m, h)
	}
	return m
}
