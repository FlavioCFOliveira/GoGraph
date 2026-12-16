package snapshot

// edgehandles.bin format (little-endian throughout).
//
//   ['SEHD' magic = 0x44484553]  uint32
//   [format-version = 5]         uint32
//   [one zstd frame, with no frame content size, whose content is:
//     [row groups, the record columns and one column per property key;
//      see edgehandles_columns.go — each group starts with its record count
//      n >= 1]
//     [end marker]               uvarint 0
//     [recordCount]              uint64   (the sum of the groups' counts)
//   ]
//
// Version 5 (rmp #3305) is version 4 made streamable: the body is written as
// the walk produces it, so the writer never holds it, which a length or count
// declared before it required (versions 3 and 4 buffered the whole uncompressed
// body to know its length). The end of the records is the end marker, and the
// count that follows it is checked against the groups read.
//
// The zstd frame (RFC 8878) is written at level 1 (SpeedFastest) with a 4 MiB
// window and a content checksum. Versions 3 and 4 hold the same groups after a
// [payloadLen] uint64 header field (the decompressed payload length, also the
// frame content size) and a leading [recordCount] uint64 inside the payload,
// with no end marker; version 4 may hold PropPoint values, version 3 not.
// Format versions 1 and 2, written before rmp #3153, carry a row payload
// instead:
//
//     [labelTableLen]              uint64
//     [labels: labelTableLen × (uint32 utf8Len, [utf8Len]byte)]
//     [keyTableLen]                uint64
//     [keys:   keyTableLen   × (uint32 utf8Len, [utf8Len]byte)]
//     [recordCount]                uint64
//     [records:
//         uint64 src
//         uint64 dst
//         uint64 handle
//         uint32 labelCount
//         [labelCount × uint32 labelIdx]            (index into label table)
//         uint32 propCount
//         [propCount × (uint32 keyIdx, uint8 kind, uint32 valueLen, [valueLen]byte value)]
//     ]
//
// Version 2 holds that payload in a zstd frame after [payloadLen]; version 1
// stores it uncompressed directly after the version field. The writer emits
// only version 5 and the readers accept all five.
//
// # Relationship types and migration
//
// A record's labels are its relationship's instance types. Since rmp #3305 the
// first of them lives in the slot's label cell in memory rather than in a
// per-handle map; the file still carries every one of them, in every version.
// Loading any version therefore restores the first type into the cell and the
// rest into the map (the deleted snaprestore.EdgeHandleApplier), which is the migration
// of an older store: the next checkpoint writes version 5.
//
// The value bytes per kind are identical to properties.bin (see
// [encodePropertyValue] / [decodePropertyValue]), so the two components share
// one value codec.
//
// # Why this component exists
//
// The CSR component (csr.bin) carries the per-slot stable edge HANDLE column
// (Stage 2 trailing block), which re-stamps each recovered edge with its
// original identity. But the per-CREATE metadata keyed BY that handle — the
// relationship type and properties of one specific parallel edge — has no
// other on-disk home: labels.bin and properties.bin deliberately collapse
// parallel edges onto a single (src, dst) per-pair record. Without this
// component a self-sufficient snapshot (one whose WAL was truncated after the
// checkpoint) would recover the right number of parallel edges with the right
// handles, but every parallel edge between a pair would read back the per-pair
// UNION of types instead of its own type. edgehandles.bin closes that.
//
// # Optionality and backward compatibility
//
// The component is OPTIONAL: the writer emits it only when the graph carries
// at least one per-handle label or property record. A snapshot of a graph
// that never used the handle-keyed metadata stores (e.g. a pure simple graph,
// or one written before this component existed) omits the file entirely and
// loads as an empty readback — the same backward-compatibility contract
// tombstones.bin follows. A reader that predates this component ignores the
// unknown file name (and so would read parallel-edge types from the per-pair
// union); reopening with a current binary restores the per-handle types.

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/snaprestore"
)

// EdgeHandlesFile is the conventional file name carrying the durable
// per-handle edge metadata (per-CREATE relationship type and properties keyed
// by the stable edge handle) inside a snapshot directory. It is a sibling of
// [CSRFile] and is referenced by an additional [FileEntry] in the manifest
// only when the writer emitted at least one record.
const EdgeHandlesFile = "edgehandles.bin"

// edgeHandlesMagic is the four-byte magic ('S','E','H','D') that prefixes
// every edgehandles.bin file. Stored as a uint32 LE; the bytes appear on disk
// as 'SEHD'.
const edgeHandlesMagic uint32 = 0x44484553

// edgeHandlesFormatVersion is the edgehandles.bin internal format version the
// writer emits, independent of [ManifestVersion] (the same discipline the
// sibling components follow): the column-encoded row groups of version 4 in a
// streamed zstd frame, ended by a marker and the record count (rmp #3305). A
// build that predates a version refuses the file as [ErrEdgeHandlesCorrupted]
// ("unsupported version").
const edgeHandlesFormatVersion uint32 = 5

// edgeHandlesFormatVersionPoint is version 4, written from rmp #2048 until rmp
// #3305: the row groups of the current version behind a declared payload length
// and a leading record count.
const edgeHandlesFormatVersionPoint uint32 = 4

// edgeHandlesFormatVersionTemporal is version 3, written from rmp #3186 until rmp
// #2048: the layout of version 4, never holding a PropPoint.
const edgeHandlesFormatVersionTemporal uint32 = 3

// edgeHandlesFormatVersionZstd is version 2: the row payload in one zstd frame,
// written before rmp #3186, so a temporal in it is a tagged PropString the
// reader converts with [value.UpgradeLegacyTagged].
const edgeHandlesFormatVersionZstd uint32 = 2

// edgeHandlesFormatVersionPlain is the earliest internal format version, the
// row payload stored uncompressed. The readers still accept it, because
// snapshots written before rmp #3138, released ones included, carry it. Like
// version 2 it predates rmp #3186, so its tagged temporal strings are converted.
const edgeHandlesFormatVersionPlain uint32 = 1

// edgeHandlesMaxCount bounds a declared count read from a hostile or corrupt
// file, mirroring the implausibility ceilings the sibling readers apply.
const edgeHandlesMaxCount uint64 = 1 << 40

// edgeHandlesCapHintMax caps an eager slice reservation so a hostile count
// cannot drive a multi-gigabyte allocation before the per-record reads have a
// chance to fail on a truncated file.
const edgeHandlesCapHintMax = 1 << 20

// ErrEdgeHandlesCorrupted is returned by [ReadEdgeHandles] when the
// edgehandles.bin file is structurally malformed (bad magic, unsupported
// version, implausible count, label/key index past its table, unknown
// property kind, or a truncated record).
var ErrEdgeHandlesCorrupted = errors.New("snapshot: edgehandles.bin corrupted")

// EdgeHandleRecord is one persisted per-handle edge metadata record: the
// endpoint NodeIDs, the stable handle, the per-CREATE label names, and the
// per-CREATE properties. NodeIDs are stored verbatim (the snapshot mapper is
// restored before this component is applied), matching csr.bin's NodeID
// references.
type EdgeHandleRecord struct {
	Properties map[string]value.PropertyValue
	Labels     []string
	Src        uint64
	Dst        uint64
	Handle     uint64
}

// EdgeHandlesReadback is the structural parse of an edgehandles.bin file. The
// caller materialises it back into a live [lpg.Graph] via
// the deleted ApplyEdgeHandlesToGraph once the underlying mapper is populated.
type EdgeHandlesReadback struct {
	Records []EdgeHandleRecord
}

// ReadEdgeHandles parses an edgehandles.bin file produced by
// the deleted WriteEdgeHandles, of format version 5, 4, 3, 2 or 1. It performs strict structural
// validation: a missing or wrong magic, an unsupported version, an implausible
// declared payload length or count, a label/key index past its table, an
// unknown property kind, a truncated record, a row group or column that breaks
// a bound of its layout, a damaged or truncated zstd frame, and a decompressed
// payload longer or shorter than its declared length (a decompression bomb is
// refused after at most one block past that length) all surface as
// [ErrEdgeHandlesCorrupted]. Decoding memory is bounded by the 4 MiB zstd
// window, one row group and the per-value caps, whatever the file declares.
//
// ReadEdgeHandles is safe for concurrent use with distinct readers; each call
// takes its own decoder from a pool.
//
// edgehandles read: header + per-record rows or row groups, each bounds-checked
func ReadEdgeHandles(r io.Reader) (EdgeHandlesReadback, error) {
	defer metrics.Time("store.snapshot.ReadEdgeHandles").Stop()
	br := bufio.NewReader(r)

	payload, count, err := readEdgeHandlesHeader(br)
	if err != nil {
		return failEdgeHandles(err)
	}
	defer payload.release()
	hint := count
	if hint > edgeHandlesCapHintMax {
		hint = edgeHandlesCapHintMax
	}
	records := make([]EdgeHandleRecord, 0, hint)
	var row edgeHandleRow
	for i := uint64(0); ; i++ {
		rerr := payload.next(&row)
		if errors.Is(rerr, errEdgeHandlesEnd) {
			break
		}
		if rerr != nil {
			return failEdgeHandles(fmt.Errorf("record %d: %w", i, rerr))
		}
		records = append(records, row.record())
	}
	if err := payload.finish(); err != nil {
		return failEdgeHandles(err)
	}
	return EdgeHandlesReadback{Records: records}, nil
}

// readEdgeHandlesHeader reads the edgehandles.bin header (magic and format
// version; for versions 2 to 4 also the declared payload length, after which
// it opens the bounded zstd payload; for version 5 the streamed payload), then,
// before version 5, the record count and, for the row layout of versions 1 and
// 2, the label and key string tables, rejecting an implausible length or count.
// count is 0 for version 5, whose count follows its records. The records
// follow: the caller reads them with payload.next until it returns
// [errEdgeHandlesEnd], calls payload.finish, and releases payload in every case
// once the header succeeded. It is shared by [ReadEdgeHandles] and the streamed
// restore ([restoreEdgeHandles]). The caller wraps a failure under
// [ErrEdgeHandlesCorrupted].
func readEdgeHandlesHeader(br *bufio.Reader) (payload *edgeHandlesPayload, count uint64, err error) {
	var magic, version uint32
	if err := binary.Read(br, binary.LittleEndian, &magic); err != nil {
		return nil, 0, err
	}
	if magic != edgeHandlesMagic {
		return nil, 0, fmt.Errorf("bad magic %#x", magic)
	}
	if err := binary.Read(br, binary.LittleEndian, &version); err != nil {
		return nil, 0, err
	}
	payloadLen := uint64(0)
	switch version {
	case edgeHandlesFormatVersion:
		// Streamed: no declared length or count. The decoded stream is bounded
		// by edgeHandlesMaxPayload, and the records end at the end marker.
		dec, derr := getEdgeHandlesDecoder(br, edgeHandlesMaxPayload)
		if derr != nil {
			return nil, 0, derr
		}
		payload = &edgeHandlesPayload{r: dec.br, dec: dec, groups: &dec.groups, streamed: true}
		dec.groups.resetStreamed()
		return payload, 0, nil
	case edgeHandlesFormatVersionPlain:
		payload = &edgeHandlesPayload{r: br, legacyTags: true}
	case edgeHandlesFormatVersionZstd, edgeHandlesFormatVersionTemporal, edgeHandlesFormatVersionPoint:
		if payloadLen, err = readUint64LE(br); err != nil {
			return nil, 0, err
		}
		if payloadLen > edgeHandlesMaxPayload {
			return nil, 0, fmt.Errorf("implausible payload length %d (max %d)", payloadLen, edgeHandlesMaxPayload)
		}
		dec, derr := getEdgeHandlesDecoder(br, payloadLen)
		if derr != nil {
			return nil, 0, derr
		}
		payload = &edgeHandlesPayload{r: dec.br, dec: dec, legacyTags: version == edgeHandlesFormatVersionZstd}
		if version >= edgeHandlesFormatVersionTemporal {
			payload.groups = &dec.groups
		}
	default:
		return nil, 0, fmt.Errorf("unsupported version %d", version)
	}
	fail := func(err error) (*edgeHandlesPayload, uint64, error) {
		payload.release()
		return nil, 0, err
	}
	if payload.groups == nil {
		if payload.labels, err = readEdgeHandleStrTable(payload.r); err != nil {
			return fail(err)
		}
		if payload.keys, err = readEdgeHandleStrTable(payload.r); err != nil {
			return fail(err)
		}
	}
	if count, err = readUint64LE(payload.r); err != nil {
		return fail(err)
	}
	if count > edgeHandlesMaxCount {
		return fail(fmt.Errorf("implausible record count %d", count))
	}
	// A compressed payload must hold count records of at least the minimum
	// encoded size, so a count its declared length cannot carry is refused
	// before a record is read.
	minLen := uint64(edgeHandlesMinRecordLen)
	if payload.groups != nil {
		minLen = ehMinColumnarRecordLen
		payload.groups.reset(count)
	}
	if payload.dec != nil && count > payloadLen/minLen {
		return fail(fmt.Errorf("record count %d exceeds what the %d-byte payload can hold", count, payloadLen))
	}
	payload.count = count
	return payload, count, nil
}

// failEdgeHandles wraps err under [ErrEdgeHandlesCorrupted] and bumps the
// error metric, returning the zero readback.
func failEdgeHandles(err error) (EdgeHandlesReadback, error) {
	metrics.IncCounter("store.snapshot.ReadEdgeHandles.errors", 1)
	return EdgeHandlesReadback{}, fmt.Errorf("%w: %w", ErrEdgeHandlesCorrupted, err)
}

// readEdgeHandleStrTable reads a length-prefixed string table. A hostile
// length (up to the 1<<30 ceiling, a ~16 GiB string-header allocation) is
// bounded to edgeHandlesCapHintMax: the count is validated against the
// ceiling first, then the per-string read loop grows via append and fails on
// the first truncated read rather than after a giant make() — mirroring the
// record-loop clamp [ReadEdgeHandles] already applies.
func readEdgeHandleStrTable(br *bufio.Reader) ([]string, error) {
	var n uint64
	if err := binary.Read(br, binary.LittleEndian, &n); err != nil {
		return nil, err
	}
	if n > 1<<30 {
		return nil, fmt.Errorf("implausible string-table length %d", n)
	}
	out := make([]string, 0, capHint(n, edgeHandlesCapHintMax))
	for i := uint64(0); i < n; i++ {
		var slen uint32
		if err := binary.Read(br, binary.LittleEndian, &slen); err != nil {
			return nil, err
		}
		if slen > maxStringTableLen {
			return nil, fmt.Errorf("implausible string length %d", slen)
		}
		buf := make([]byte, slen)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, err
		}
		out = append(out, string(buf))
	}
	return out, nil
}

// edgeHandleProp is one property of an edgehandles.bin record, decoded. It is
// the internal/lpgrestore record, so a row's properties are handed to lpg's
// bulk per-handle restore as they are (rmp #3135).
type edgeHandleProp = snaprestore.EdgeHandleProperty

// edgeHandleRow is one edgehandles.bin record decoded into reusable storage:
// [readEdgeHandleRow] overwrites it, keeping the capacity of labels and props,
// so a stream of records allocates nothing for the record itself. Labels and
// keys are strings of the file's tables; each value is decoded into storage of
// its own, so a row's contents stay valid after the next read reuses it, but
// the slices themselves do not.
type edgeHandleRow struct {
	labels           []string
	props            []edgeHandleProp
	src, dst, handle uint64
}

// record returns the row as an [EdgeHandleRecord] that owns its storage: nil
// Labels and Properties when the row has none, exactly as the reader produced
// before rows existed.
func (r *edgeHandleRow) record() EdgeHandleRecord {
	rec := EdgeHandleRecord{Src: r.src, Dst: r.dst, Handle: r.handle}
	if len(r.labels) > 0 {
		rec.Labels = slices.Clone(r.labels)
	}
	if len(r.props) > 0 {
		rec.Properties = make(map[string]value.PropertyValue, len(r.props))
		for i := range r.props {
			rec.Properties[r.props[i].Key] = r.props[i].Value
		}
	}
	return rec
}

// readEdgeHandleRow reads one (src, dst, handle, labels, props) record into
// row, reusing its slices. scratch holds each value's raw bytes until the value
// is decoded (see [readLenPrefixedValueInto]); decoded values never alias it.
func readEdgeHandleRow(br *bufio.Reader, labels, keys []string, legacyTags bool, row *edgeHandleRow, scratch *[]byte) error {
	clear(row.props) // drop the previous record's values before reuse
	row.labels, row.props = row.labels[:0], row.props[:0]
	var err error
	if row.src, err = readUint64LE(br); err != nil {
		return err
	}
	if row.dst, err = readUint64LE(br); err != nil {
		return err
	}
	if row.handle, err = readUint64LE(br); err != nil {
		return err
	}
	labelCount, err := readUint32LE(br)
	if err != nil {
		return err
	}
	// A per-record ceiling that CAN fail. This compared labelCount against
	// edgeHandlesMaxCount (1<<40) until rmp #2743: labelCount is a uint32, so
	// that condition was true for no value the type can hold — the check read as
	// protection and provided none, and the append loop below grew unclamped for
	// any count a large enough body could satisfy. maxPerRecordCount is
	// reachable by a uint32, so a crafted header is now rejected here, on the
	// count, before a single label index is read. The writer refuses the same
	// ceiling (checkSnapshotPerRecordCount in ehGroupWriter.add), so the two
	// halves admit exactly the same records.
	if uint64(labelCount) > maxPerRecordCount {
		return fmt.Errorf("implausible label count %d (max %d)", labelCount, maxPerRecordCount)
	}
	for j := uint32(0); j < labelCount; j++ {
		li, err := readUint32LE(br)
		if err != nil {
			return err
		}
		if uint64(li) >= uint64(len(labels)) {
			return fmt.Errorf("label idx %d >= %d", li, len(labels))
		}
		row.labels = append(row.labels, labels[li])
	}
	propCount, err := readUint32LE(br)
	if err != nil {
		return err
	}
	// The sibling of the label ceiling above, and vacuous in exactly the same way
	// before rmp #2743: a uint32 never exceeds 1<<40.
	if uint64(propCount) > maxPerRecordCount {
		return fmt.Errorf("implausible prop count %d (max %d)", propCount, maxPerRecordCount)
	}
	// No eager reservation from propCount, a u32 read from a possibly hostile
	// file (#1829): props grows by append as tuples actually arrive, so a
	// truncated body fails in readEdgeHandleProp (io.ReadFull EOF ->
	// ErrEdgeHandlesCorrupted) long before a forged count could drive a large
	// allocation.
	for j := uint32(0); j < propCount; j++ {
		key, val, perr := readEdgeHandleProp(br, keys, legacyTags, scratch)
		if perr != nil {
			return perr
		}
		row.props = append(row.props, edgeHandleProp{Key: key, Value: val})
	}
	return nil
}

// readEdgeHandleProp reads one (keyIdx, kind, valueLen, value) property tuple.
// scratch is used as in [readLenPrefixedValueInto]; the decoded value does not
// alias it.
func readEdgeHandleProp(br *bufio.Reader, keys []string, legacyTags bool, scratch *[]byte) (string, value.PropertyValue, error) {
	ki, err := readUint32LE(br)
	if err != nil {
		return "", value.PropertyValue{}, err
	}
	if uint64(ki) >= uint64(len(keys)) {
		return "", value.PropertyValue{}, fmt.Errorf("key idx %d >= %d", ki, len(keys))
	}
	kindByte, err := br.ReadByte()
	if err != nil {
		return "", value.PropertyValue{}, err
	}
	kind := value.PropertyKind(kindByte)
	if !validKind(kind) {
		return "", value.PropertyValue{}, fmt.Errorf("unknown property kind %d", kindByte)
	}
	valueLen, err := readUint32LE(br)
	if err != nil {
		return "", value.PropertyValue{}, err
	}
	if valueLen > 1<<30 {
		return "", value.PropertyValue{}, fmt.Errorf("implausible value length %d", valueLen)
	}
	raw, err := readLenPrefixedValueInto(br, valueLen, scratch)
	if err != nil {
		return "", value.PropertyValue{}, err
	}
	// decodePropertyValue copies every variable-width payload (string, bytes,
	// list elements), so the value never aliases scratch.
	val, derr := decodeVersionedPropertyValue(kind, raw, legacyTags)
	if derr != nil {
		return "", value.PropertyValue{}, derr
	}
	return keys[ki], val, nil
}

// feedEdgeHandleRecords hands every record to sink in order, each record's
// properties in ascending key-name order: the order [streamEdgeHandleGroups]
// writes them and the streamed restore reads them. The applier interns a key
// on its first write, so ranging over the Properties map instead made the
// restored key registry, and the key table of every later properties.bin,
// follow Go's randomised map order (rmp #3137).
func feedEdgeHandleRecords(records []EdgeHandleRecord, sink snaprestore.EdgeHandleSink) error {
	var row edgeHandleRow
	for i := range records {
		rec := &records[i]
		clear(row.props)
		row.src, row.dst, row.handle = rec.Src, rec.Dst, rec.Handle
		row.labels, row.props = rec.Labels, row.props[:0]
		for key, val := range rec.Properties {
			row.props = append(row.props, edgeHandleProp{Key: key, Value: val})
		}
		slices.SortFunc(row.props, func(a, b edgeHandleProp) int { return strings.Compare(a.Key, b.Key) })
		if err := feedEdgeHandleRow(&row, sink); err != nil {
			return err
		}
	}
	return flushEdgeHandleSink(sink)
}

// flushEdgeHandleSink applies what sink still buffers after the last record:
// the property sets of the last source run (rmp #3137).
func flushEdgeHandleSink(sink snaprestore.EdgeHandleSink) error {
	if err := sink.Flush(); err != nil {
		return fmt.Errorf("snapshot.ApplyEdgeHandlesToGraph: %w", err)
	}
	return nil
}

// feedEdgeHandleRow hands one decoded record to sink, the graph-side applier
// shared by the deleted ApplyEdgeHandlesToGraph and the streamed restore
// ([restoreEdgeHandles]). The applier restores the record's labels and
// properties through lpg's per-source slot restore, which replaces the cells
// of the relationship's own adjacency slot in one entry rebuild with no MVCC
// pre-image copy, where one SetEdgePropertyByHandleID per property would copy
// the whole block on every property (rmp #3135, #3137), then seeds the handle
// high-water mark.
func feedEdgeHandleRow(row *edgeHandleRow, sink snaprestore.EdgeHandleSink) error {
	if err := sink.EdgeHandle(graph.NodeID(row.src), graph.NodeID(row.dst), row.handle, row.labels, row.props); err != nil {
		return fmt.Errorf("snapshot.ApplyEdgeHandlesToGraph: %w", err)
	}
	return nil
}
