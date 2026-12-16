package snapshot

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// LabelsFile is the conventional file name carrying the durable LPG
// label state inside a v2 snapshot directory. It is a sibling of
// [CSRFile] and is referenced by an additional entry in the
// [Manifest.Files] slice.
const LabelsFile = "labels.bin"

// MetricLabelsSkippedEmptyRegistry counts how many times the deleted WriteLabels proved,
// from an empty label registry, that no node and no edge carries a label and
// therefore skipped the O(V + E) collection walk (rmp #2271).
//
// It exists because the optimisation is otherwise unobservable: skipping a walk
// whose result was empty changes no output byte and no allocation, so a test
// cannot distinguish "the short-circuit fired" from "the short-circuit is not
// there and the walk happened to find nothing". Without this counter the
// regression test passes against the unfixed code — which is exactly what the
// first draft of that test did.
const MetricLabelsSkippedEmptyRegistry = "store.snapshot.WriteLabels.skippedEmptyRegistry"

// labelsMagic is the four-byte magic ('S','L','B','L') that prefixes
// every labels.bin file. Stored as a uint32 in little-endian; spelled
// out as 0x4C424C53 because the magic bytes appear on disk as 'SLBL'.
const labelsMagic uint32 = 0x4C424C53

// labelsFormatVersion is the labels.bin internal format version the writer
// emits. It is independent of [ManifestVersion]: a labels.bin layout change
// bumps this field without forcing a manifest schema bump.
//
// Version 2 (rmp #2262) widened the edge record with a SLOT ORDINAL, so the
// file can say WHICH parallel slot of a pair carries a relationship type.
// Version 1 keyed an edge-label record by (src, dst) alone; on a multigraph
// pair the parallel slots folded into one record and the per-slot truth was
// not representable. See [labelsFormatVersionPerSlot] for what a v1 file means
// on load.
const labelsFormatVersion uint32 = 2

// labelsFormatVersionPerSlot is the first labels.bin version whose edge records
// carry a slot ordinal. A file at or above it is applied PER SLOT; a file below
// it is applied with the v1 PER-PAIR semantics it was written with.
//
// # Reading an older file: accepted, with its original semantics
//
// A labels.bin already on disk cannot be rewritten retroactively, so rejecting
// v1 outright would turn a Durability fix into a Durability REGRESSION: a store
// that opened before the upgrade would fail to open after it, and committed data
// would become unreachable for no gain — the missing per-slot information is not
// recoverable from the file either way. v1 is therefore read exactly as v1 always
// meant: each record names the PAIR, and the deleted ApplyLabelsToGraph replays it through
// the deleted lpg.Graph.SetEdgeLabel, which types every free column-typed slot of that
// pair. That reproduces the pre-upgrade load behaviour byte for byte, so
// upgrading changes nothing about an existing snapshot — including the fact that
// a v1 file recorded a multigraph pair lossily. The loss is FROZEN, not repaired:
// the information was never written. The first checkpoint after the upgrade
// emits v2 and the pair becomes durable from then on.
//
// This is the read-the-old-format / write-the-new upgrade path the mature
// engines use (PostgreSQL's catalog version, RocksDB's format_version, Lucene's
// read-the-previous-major policy). A FUTURE version is still rejected: a reader
// cannot invent semantics it does not have.
const labelsFormatVersionPerSlot uint32 = 2

// ErrLabelsCorrupted is returned by [ReadLabels] when the labels.bin
// file is structurally malformed (bad magic, truncated record, or a
// label-string index that points beyond the embedded string table).
var ErrLabelsCorrupted = errors.New("snapshot: labels.bin corrupted")

// labelsCapHintMax caps an eager slice reservation in [ReadLabels] so a
// hostile count (up to the implausibility ceilings: 1<<30 for the string
// table, 1<<40 for the record arrays) cannot drive a multi-gigabyte
// allocation before the per-record reads have a chance to fail on a
// truncated body. The reader still validates the count against the ceiling
// first and then grows via append, so a header declaring a vast count with
// a short body hits EOF on the first read rather than after a giant make().
// Mirrors tombstones.go's tombstonesCapHintMax and edgehandles.go's
// edgeHandlesCapHintMax.
const labelsCapHintMax = 1 << 20

// NodeLabelEntry pairs a NodeID with the string-table index of one
// label name attached to that node. A node carrying N labels yields
// N entries.
type NodeLabelEntry struct {
	NodeID    uint64
	StringIdx uint32
}

// EdgeLabelSlotOverflow is the reserved [EdgeLabelEntry.Slot] value marking a
// record that belongs to the pair's OVERFLOW list rather than to one slot's
// inline label column. A pair's durable type state is exactly those two halves,
// so the file needs to distinguish them; every real ordinal is a slot index and
// so cannot collide with the maximum uint32.
const EdgeLabelSlotOverflow uint32 = ^uint32(0)

// EdgeLabelEntry names ONE relationship type of the directed pair (Src, Dst):
// Slot says WHERE on that pair the type lives, and StringIdx indexes the file's
// string table.
//
// Slot is what makes a multigraph pair representable. A relationship type
// belongs to the relationship INSTANCE, so two parallel edges between the same
// endpoints may carry different types — or one may carry a type and the other
// none. Version 1 had no such field and keyed a record by (Src, Dst) alone, so
// those slots folded together on disk and a checkpoint could silently lose a
// committed type or invent one that was never attached (rmp #2262).
//
// Slot is either:
//
//   - a canonical slot ordinal — the slot's position among the pair's slots after
//     a STABLE sort by stable-edge handle ascending, the order BOTH recovery
//     paths converge on. The record carries that slot's INLINE adjacency label
//     column entry. the deleted lpg.Graph.ForEachPairSlotRelTypeByID produces it on the
//     write side and [lpg.Graph.SetEdgeRelTypeAtSlotByID] resolves it on the
//     apply side; or
//   - [EdgeLabelSlotOverflow], meaning the type is in the pair's overflow list —
//     a type that could not be placed in any slot's column and that every
//     column-typed slot of the pair therefore carries.
//
// Slot is meaningless in a version-1 readback and is left zero there.
//
// A slot's inline entry is recorded whether or not a by-handle type record also
// covers it. The by-handle store has its own durable component
// (edgehandles.bin) and stays authoritative for what such a slot IS, but the
// column is what the deleted lpg.Graph.EdgeLabels and
// the deleted lpg.Graph.RelationshipTypesInUse read, so omitting it here would leave every
// Cypher-created relationship's type absent from those answers after a restart.
type EdgeLabelEntry struct {
	Src       uint64
	Dst       uint64
	Slot      uint32
	StringIdx uint32
}

// LabelsReadback is the structural parse of a labels.bin file. The
// caller materialises it back into a live [lpg.Graph] via
// the deleted ApplyLabelsToGraph once the underlying mapper is populated.
type LabelsReadback struct {
	Strings    []string
	NodeLabels []NodeLabelEntry
	EdgeLabels []EdgeLabelEntry
	// Version is the on-disk labels.bin format version this readback was parsed
	// from. It selects how the deleted ApplyLabelsToGraph replays EdgeLabels: at or above
	// [labelsFormatVersionPerSlot] each record names one SLOT, below it each
	// record names the PAIR. A hand-constructed readback leaves it zero and is
	// therefore replayed with the conservative per-pair semantics.
	Version uint32
}

// ReadLabels parses a labels.bin payload produced by the deleted WriteLabels. It
// performs strict structural validation: a missing or wrong magic, a
// future format-version byte, a truncated record, or an out-of-range
// string-table index all surface as [ErrLabelsCorrupted].
//
// The caller is responsible for verifying the surrounding manifest
// CRC matches the file bytes (the [Open] / [LoadSnapshotFull]
// helpers do this); this function only enforces the structural
// contract.
//
// labels read: header + string table + node records + edge records, each bounds-checked
func ReadLabels(r io.Reader) (LabelsReadback, error) {
	defer metrics.Time("store.snapshot.ReadLabels").Stop()
	br := bufio.NewReader(r)

	var magic uint32
	if err := binary.Read(br, binary.LittleEndian, &magic); err != nil {
		metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
		return LabelsReadback{}, fmt.Errorf("%w: %w", ErrLabelsCorrupted, err)
	}
	if magic != labelsMagic {
		metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
		return LabelsReadback{}, fmt.Errorf("%w: bad magic %#x", ErrLabelsCorrupted, magic)
	}
	var version uint32
	if err := binary.Read(br, binary.LittleEndian, &version); err != nil {
		metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
		return LabelsReadback{}, fmt.Errorf("%w: %w", ErrLabelsCorrupted, err)
	}
	// Accept every version this build knows how to interpret, not just the one it
	// writes: a labels.bin already on disk cannot be rewritten retroactively, so
	// rejecting the previous version would make committed data unreachable after
	// an upgrade. A version 1 file is parsed with the narrower edge record and
	// applied with the PER-PAIR semantics it was written with; see
	// [labelsFormatVersionPerSlot]. A version this build does not know is still
	// rejected — a reader cannot invent semantics it does not have.
	if version == 0 || version > labelsFormatVersion {
		metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
		return LabelsReadback{}, fmt.Errorf("%w: unsupported labels format version %d",
			ErrLabelsCorrupted, version)
	}
	perSlot := version >= labelsFormatVersionPerSlot
	if !perSlot {
		metrics.IncCounter("store.snapshot.ReadLabels.legacyPerPair", 1)
	}

	var stringCount uint64
	if err := binary.Read(br, binary.LittleEndian, &stringCount); err != nil {
		metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
		return LabelsReadback{}, fmt.Errorf("%w: %w", ErrLabelsCorrupted, err)
	}
	if stringCount > 1<<30 {
		metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
		return LabelsReadback{}, fmt.Errorf("%w: implausible string count %d",
			ErrLabelsCorrupted, stringCount)
	}
	// Clamp the eager reservation: a hostile stringCount (up to 1<<30, a
	// ~16 GiB string-header allocation) is bounded to labelsCapHintMax here;
	// the per-string read loop grows via append, so a truncated body fails on
	// the first ReadFull rather than after a giant make().
	strings := make([]string, 0, capHint(stringCount, labelsCapHintMax))
	for i := uint64(0); i < stringCount; i++ {
		var n uint32
		if err := binary.Read(br, binary.LittleEndian, &n); err != nil {
			metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
			return LabelsReadback{}, fmt.Errorf("%w: %w", ErrLabelsCorrupted, err)
		}
		if n > maxStringTableLen {
			metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
			return LabelsReadback{}, fmt.Errorf("%w: implausible string len %d",
				ErrLabelsCorrupted, n)
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(br, buf); err != nil {
			metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
			return LabelsReadback{}, fmt.Errorf("%w: %w", ErrLabelsCorrupted, err)
		}
		strings = append(strings, string(buf))
	}

	var nodeCount uint64
	if err := binary.Read(br, binary.LittleEndian, &nodeCount); err != nil {
		metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
		return LabelsReadback{}, fmt.Errorf("%w: %w", ErrLabelsCorrupted, err)
	}
	if nodeCount > 1<<40 {
		metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
		return LabelsReadback{}, fmt.Errorf("%w: implausible node-label count %d",
			ErrLabelsCorrupted, nodeCount)
	}
	// Clamp the eager reservation: a hostile nodeCount (up to 1<<40, a
	// ~16 TiB make()) is bounded to labelsCapHintMax; the per-record read loop
	// grows via append and fails on the first truncated read.
	nodes := make([]NodeLabelEntry, 0, capHint(nodeCount, labelsCapHintMax))
	for i := uint64(0); i < nodeCount; i++ {
		var rec NodeLabelEntry
		if err := binary.Read(br, binary.LittleEndian, &rec.NodeID); err != nil {
			metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
			return LabelsReadback{}, fmt.Errorf("%w: %w", ErrLabelsCorrupted, err)
		}
		if err := binary.Read(br, binary.LittleEndian, &rec.StringIdx); err != nil {
			metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
			return LabelsReadback{}, fmt.Errorf("%w: %w", ErrLabelsCorrupted, err)
		}
		if uint64(rec.StringIdx) >= stringCount {
			metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
			return LabelsReadback{}, fmt.Errorf("%w: node string idx %d >= %d",
				ErrLabelsCorrupted, rec.StringIdx, stringCount)
		}
		nodes = append(nodes, rec)
	}

	var edgeCount uint64
	if err := binary.Read(br, binary.LittleEndian, &edgeCount); err != nil {
		metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
		return LabelsReadback{}, fmt.Errorf("%w: %w", ErrLabelsCorrupted, err)
	}
	if edgeCount > 1<<40 {
		metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
		return LabelsReadback{}, fmt.Errorf("%w: implausible edge-label count %d",
			ErrLabelsCorrupted, edgeCount)
	}
	// Clamp the eager reservation: a hostile edgeCount (up to 1<<40) is bounded
	// to labelsCapHintMax; the per-record read loop grows via append.
	edges := make([]EdgeLabelEntry, 0, capHint(edgeCount, labelsCapHintMax))
	for i := uint64(0); i < edgeCount; i++ {
		var rec EdgeLabelEntry
		if err := binary.Read(br, binary.LittleEndian, &rec.Src); err != nil {
			metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
			return LabelsReadback{}, fmt.Errorf("%w: %w", ErrLabelsCorrupted, err)
		}
		if err := binary.Read(br, binary.LittleEndian, &rec.Dst); err != nil {
			metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
			return LabelsReadback{}, fmt.Errorf("%w: %w", ErrLabelsCorrupted, err)
		}
		// The slot ordinal exists only from version 2 on; a version 1 record goes
		// straight from Dst to StringIdx and leaves Slot at its zero value, which
		// the per-pair apply path ignores.
		if perSlot {
			if err := binary.Read(br, binary.LittleEndian, &rec.Slot); err != nil {
				metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
				return LabelsReadback{}, fmt.Errorf("%w: %w", ErrLabelsCorrupted, err)
			}
		}
		if err := binary.Read(br, binary.LittleEndian, &rec.StringIdx); err != nil {
			metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
			return LabelsReadback{}, fmt.Errorf("%w: %w", ErrLabelsCorrupted, err)
		}
		if uint64(rec.StringIdx) >= stringCount {
			metrics.IncCounter("store.snapshot.ReadLabels.errors", 1)
			return LabelsReadback{}, fmt.Errorf("%w: edge string idx %d >= %d",
				ErrLabelsCorrupted, rec.StringIdx, stringCount)
		}
		// Slot is deliberately NOT range-checked here: the file cannot know how
		// many slots the pair will have once the adjacency is replayed, and the
		// number legitimately differs when the snapshot is applied onto a graph a
		// WAL tail has since changed. The deleted ApplyLabelsToGraph resolved it against the
		// live adjacency and skips (with a metric) what it cannot place, so a
		// hostile ordinal costs one failed lookup and never an out-of-range index.
		edges = append(edges, rec)
	}

	return LabelsReadback{
		Strings:    strings,
		NodeLabels: nodes,
		EdgeLabels: edges,
		Version:    version,
	}, nil
}
