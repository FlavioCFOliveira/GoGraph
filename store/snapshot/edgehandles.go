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
// rest into the map ([snaprestore.EdgeHandleApplier]), which is the migration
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
	"hash"
	"hash/crc32"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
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
// reader converts with [lpg.UpgradeLegacyTagged].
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
	Properties map[string]lpg.PropertyValue
	Labels     []string
	Src        uint64
	Dst        uint64
	Handle     uint64
}

// EdgeHandlesReadback is the structural parse of an edgehandles.bin file. The
// caller materialises it back into a live [lpg.Graph] via
// [ApplyEdgeHandlesToGraph] once the underlying mapper is populated.
type EdgeHandlesReadback struct {
	Records []EdgeHandleRecord
}

// edgeHandleRaw is one record collected from the live graph before it is added
// to a row group: its endpoints, handle, label names, and property keys with
// their values, keys sorted.
type edgeHandleRaw struct {
	labels           []string
	propKeys         []string
	propVals         []lpg.PropertyValue
	src, dst, handle uint64
}

// WriteEdgeHandles serialises every per-handle edge label and property
// attached to g into w in the edgehandles.bin format. It returns the number of
// bytes written and the CRC32C of the serialised payload — both stored in the
// manifest's [FileEntry] so [LoadSnapshotFull] can verify integrity at load
// time. It returns (0, 0, nil, false) when the graph carries no per-handle
// metadata, signalling the caller to omit the component entirely.
//
// Records are emitted in the deterministic order [lpg.Graph.WalkEdgeHandles]
// yields (the same source-node order csr.bin / labels.bin use), and within a
// record the label names and property keys are sorted. Each row group is
// encoded as the walk completes it, so the uncompressed body never holds more
// than the encoded groups; the groups, their tables and their column encodings
// are a pure function of the records, so the payload is byte-stable across
// writes of the same logical state — the cross-process byte-equality contract
// the snapshot relies on. The payload is compressed by a single-threaded zstd
// encoder at a fixed level and window, which is deterministic, so the file
// bytes are byte-stable too for a given build of the compression library.
//
// WriteEdgeHandles is safe for concurrent use with distinct writers; each call
// takes its own encoder from a pool.
//
// edgehandles write: walk + per-record guards + row groups + zstd, each guarded
func WriteEdgeHandles[N comparable, W any](w io.Writer, g *lpg.Graph[N, W], at *lpg.Snapshot) (size int64, crc uint32, emitted bool, err error) {
	return writeEdgeHandles(w, g, at, nil)
}

// writeEdgeHandles is [WriteEdgeHandles] polling cp once per walked handle, so
// a cancelled offline publish stops inside the walk (rmp #3303); a nil cp
// never stops.
func writeEdgeHandles[N comparable, W any](w io.Writer, g *lpg.Graph[N, W], at *lpg.Snapshot, cp *cancelPoll) (size int64, crc uint32, emitted bool, err error) {
	defer metrics.Time("store.snapshot.WriteEdgeHandles").Stop()

	sw := &ehStreamWriter{w: w}
	defer sw.release()
	count, err := streamEdgeHandleGroups(g, at, sw, cp)
	if err == nil && count > 0 {
		size, crc, err = sw.finish(count)
	}
	if err != nil {
		metrics.IncCounter("store.snapshot.WriteEdgeHandles.errors", 1)
		return 0, 0, false, err
	}
	if count == 0 {
		// No group was flushed, so nothing reached w: the component is omitted.
		return 0, 0, false, nil
	}
	return size, crc, true, nil
}

// streamEdgeHandleGroups walks every live durable edge handle at `at` and
// encodes each one that carries a label or a property into the row groups of
// body, in the walk's deterministic order, with its label names and property
// keys sorted. It returns the number of records.
func streamEdgeHandleGroups[N comparable, W any](g *lpg.Graph[N, W], at *lpg.Snapshot, body io.Writer, cp *cancelPoll) (count uint64, err error) {
	gw := newEhGroupWriter()
	var raw edgeHandleRaw
	g.WalkEdgeHandlesAsOf(at, func(t lpg.EdgeHandleTriple) bool {
		if err = cp.poll(); err != nil {
			return false
		}
		lbls := g.EdgeLabelsByHandleIDAsOf(t.Src, t.Dst, t.Handle, at)
		props := g.EdgePropertiesByHandleIDAsOf(t.Src, t.Dst, t.Handle, at)
		if len(lbls) == 0 && len(props) == 0 {
			return true
		}
		sort.Strings(lbls)
		raw.propKeys = raw.propKeys[:0]
		for k := range props {
			raw.propKeys = append(raw.propKeys, k)
		}
		sort.Strings(raw.propKeys)
		clear(raw.propVals)
		raw.propVals = raw.propVals[:0]
		for _, k := range raw.propKeys {
			raw.propVals = append(raw.propVals, props[k])
		}
		raw.src, raw.dst, raw.handle, raw.labels = uint64(t.Src), uint64(t.Dst), t.Handle, lbls
		if err = gw.add(&raw, body); err != nil {
			return false
		}
		count++
		return true
	})
	if err != nil {
		return 0, err
	}
	if err := gw.flush(body); err != nil {
		return 0, err
	}
	return count, nil
}

// ehStreamWriter writes a version-5 edgehandles.bin to w as its row groups
// arrive (rmp #3305): the header and the zstd frame are opened by the first
// group written, each group is compressed as it is written and then dropped, and
// [ehStreamWriter.finish] appends the end marker and the record count and closes
// the frame. Nothing is written to w until the first group, so a walk that
// emits no record leaves w empty. It counts the bytes written to w and their
// CRC32C, the file bytes as written, which the manifest entry records. It is
// used by one goroutine.
type ehStreamWriter struct {
	w      io.Writer
	bw     *bufio.Writer
	hasher hash.Hash32
	out    *byteCountWriter
	enc    *zstd.Encoder
}

// Write implements io.Writer for the group writer: it compresses p into the
// frame, opening the file first.
func (s *ehStreamWriter) Write(p []byte) (int, error) {
	if s.enc == nil {
		if err := s.open(); err != nil {
			return 0, err
		}
	}
	return s.enc.Write(p)
}

// open writes the header and opens the frame, with no content size.
func (s *ehStreamWriter) open() error {
	s.bw = bufio.NewWriterSize(s.w, 1<<16)
	s.hasher = crc32.New(castagnoli)
	s.out = &byteCountWriter{w: io.MultiWriter(s.bw, s.hasher)}
	var hdr [8]byte
	binary.LittleEndian.PutUint32(hdr[0:4], edgeHandlesMagic)
	binary.LittleEndian.PutUint32(hdr[4:8], edgeHandlesFormatVersion)
	if _, err := s.out.Write(hdr[:]); err != nil {
		return err
	}
	enc, err := getEdgeHandlesEncoder(s.out, 0)
	if err != nil {
		return err
	}
	s.enc = enc
	return nil
}

// finish appends the end marker and count, closes the frame and flushes, and
// returns the file's size and CRC32C.
func (s *ehStreamWriter) finish(count uint64) (int64, uint32, error) {
	if s.enc == nil {
		if err := s.open(); err != nil {
			return 0, 0, err
		}
	}
	var tail [1 + 8]byte
	tail[0] = 0 // uvarint 0: the end marker
	binary.LittleEndian.PutUint64(tail[1:], count)
	if _, err := s.enc.Write(tail[:]); err != nil {
		return 0, 0, err
	}
	if err := s.enc.Close(); err != nil {
		return 0, 0, err
	}
	if err := s.bw.Flush(); err != nil {
		return 0, 0, err
	}
	return s.out.n, s.hasher.Sum32(), nil
}

// release returns the encoder to its pool.
func (s *ehStreamWriter) release() {
	if s.enc != nil {
		putEdgeHandlesEncoder(s.enc)
		s.enc = nil
	}
}

// ReadEdgeHandles parses an edgehandles.bin file produced by
// [WriteEdgeHandles], of format version 5, 4, 3, 2 or 1. It performs strict structural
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
type edgeHandleProp = lpgrestore.EdgeHandleProperty[lpg.PropertyValue]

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
		rec.Properties = make(map[string]lpg.PropertyValue, len(r.props))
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
func readEdgeHandleProp(br *bufio.Reader, keys []string, legacyTags bool, scratch *[]byte) (string, lpg.PropertyValue, error) {
	ki, err := readUint32LE(br)
	if err != nil {
		return "", lpg.PropertyValue{}, err
	}
	if uint64(ki) >= uint64(len(keys)) {
		return "", lpg.PropertyValue{}, fmt.Errorf("key idx %d >= %d", ki, len(keys))
	}
	kindByte, err := br.ReadByte()
	if err != nil {
		return "", lpg.PropertyValue{}, err
	}
	kind := lpg.PropertyKind(kindByte)
	if !validKind(kind) {
		return "", lpg.PropertyValue{}, fmt.Errorf("unknown property kind %d", kindByte)
	}
	valueLen, err := readUint32LE(br)
	if err != nil {
		return "", lpg.PropertyValue{}, err
	}
	if valueLen > 1<<30 {
		return "", lpg.PropertyValue{}, fmt.Errorf("implausible value length %d", valueLen)
	}
	raw, err := readLenPrefixedValueInto(br, valueLen, scratch)
	if err != nil {
		return "", lpg.PropertyValue{}, err
	}
	// decodePropertyValue copies every variable-width payload (string, bytes,
	// list elements), so the value never aliases scratch.
	val, derr := decodeVersionedPropertyValue(kind, raw, legacyTags)
	if derr != nil {
		return "", lpg.PropertyValue{}, derr
	}
	return keys[ki], val, nil
}

// ApplyEdgeHandlesToGraph replays rb into a live g, re-attaching every
// per-handle edge label and property keyed by its stable handle and the
// endpoint NodeID pair. It MUST run AFTER the mapper and CSR (with its handle
// column) are applied so the handle the record references is already live on
// the adjacency slot — though the per-handle metadata stores are keyed by
// (NodeID pair, handle) directly and do not require the adjacency edge to be
// present, so a record whose edge the CSR did not materialise is still
// re-attached harmlessly. The handle high-water counter is re-seeded for every
// record so a post-recovery edge creation never re-mints a live handle
// (invariant I5).
//
// It returns an error wrapping [lpg.ErrTokenTooLong] when a record carries a
// relationship type or property key longer than [lpg.MaxTokenLen] bytes (rmp
// #2748): the engine refuses such a token on every write path, so a snapshot
// carrying one predates that bound, and loading it silently would hide the data
// it names. The error result is a breaking change: this function used to return
// nothing.
func ApplyEdgeHandlesToGraph[N comparable, W any](g *lpg.Graph[N, W], rb EdgeHandlesReadback) error {
	defer metrics.Time("store.snapshot.ApplyEdgeHandlesToGraph").Stop()
	return feedEdgeHandleRecords(rb.Records, snaprestore.NewEdgeHandleApplier(g))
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
// shared by [ApplyEdgeHandlesToGraph] and the streamed restore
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
