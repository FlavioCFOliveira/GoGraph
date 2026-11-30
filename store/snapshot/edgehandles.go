package snapshot

// edgehandles.bin format (little-endian throughout).
//
//   ['SEHD' magic = 0x44484553]  uint32
//   [format-version = 2]         uint32
//   [payloadLen]                 uint64   (decompressed payload length)
//   [one zstd frame whose content is the payloadLen-byte payload:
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
//   ]
//
// The zstd frame (RFC 8878) is written at level 1 (SpeedFastest) with a 4 MiB
// window, the payload length as its frame content size, and a content
// checksum. Format version 1 is the same payload stored uncompressed directly
// after the version field, with no payloadLen; the writer emits only version 2
// and the readers accept both (snapshots written before rmp #3138 carry
// version 1).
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
	"hash/crc32"
	"io"
	"slices"
	"sort"
	"strings"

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
// sibling components follow): version 3, the record payload in one zstd frame,
// with PropTemporal values (rmp #3186). A build that predates version 3 refuses
// the file as [ErrEdgeHandlesCorrupted] ("unsupported version").
const edgeHandlesFormatVersion uint32 = 3

// edgeHandlesFormatVersionZstd is version 2: the layout of version 3, written
// before rmp #3186, so a temporal in it is a tagged PropString the reader
// converts with [lpg.UpgradeLegacyTagged].
const edgeHandlesFormatVersionZstd uint32 = 2

// edgeHandlesFormatVersionPlain is the earliest internal format version, the
// record payload stored uncompressed. The readers still accept it, because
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

// edgeHandleRaw is one record collected from the live graph before the string
// tables are built. Labels and property keys are kept as names so the two
// embedded tables can be assembled deterministically.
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
// record the label names and property keys are sorted, so the payload is
// byte-stable across writes of the same logical state — the cross-process
// byte-equality contract the snapshot relies on. The payload is compressed by
// a single-threaded zstd encoder at a fixed level and window, which is
// deterministic, so the file bytes are byte-stable too for a given build of
// the compression library.
//
// WriteEdgeHandles is safe for concurrent use with distinct writers; each call
// takes its own encoder from a pool.
//
// edgehandles write: collect + two string tables + per-record labels + per-record props, each guarded
func WriteEdgeHandles[N comparable, W any](w io.Writer, g *lpg.Graph[N, W], at *lpg.Snapshot) (size int64, crc uint32, emitted bool, err error) {
	defer metrics.Time("store.snapshot.WriteEdgeHandles").Stop()

	// The format writes the sorted label and key tables and the record count
	// BEFORE the records, and a record names its labels and keys by their
	// index in those tables. Until rmp #3144 every record was therefore first
	// materialised (3.1 GiB of transient records on the audited store) and
	// serialised afterwards. Now each record is serialised as the walk reaches
	// it, into an in-memory body, naming its labels and keys by PROVISIONAL
	// indices (first-seen order); once the walk has seen every name, the
	// indices in the body are rewritten in place to the sorted tables'. The
	// body then holds exactly the bytes the old writer emitted.
	var body chunkSink
	labelIDs := newProvisionalTable()
	keyIDs := newProvisionalTable()
	count, bodyBytes, err := streamEdgeHandleRecords(g, at, &body, labelIDs, keyIDs)
	if err != nil {
		metrics.IncCounter("store.snapshot.WriteEdgeHandles.errors", 1)
		return 0, 0, false, err
	}
	if count == 0 {
		return 0, 0, false, nil
	}
	labelNames, labelRemap := labelIDs.sorted()
	keyNames, keyRemap := keyIDs.sorted()
	if err := remapEdgeHandleBody(body.chunks, count, labelRemap, keyRemap); err != nil {
		metrics.IncCounter("store.snapshot.WriteEdgeHandles.errors", 1)
		return 0, 0, false, err
	}

	size, crc, err = writeEdgeHandlesFile(w, labelNames, keyNames, count, bodyBytes, &body)
	if err != nil {
		metrics.IncCounter("store.snapshot.WriteEdgeHandles.errors", 1)
		return 0, 0, false, err
	}
	return size, crc, true, nil
}

// writeEdgeHandlesFile writes a version-2 edgehandles.bin to w: the header,
// then the payload (the two string tables, count, and the bodyBytes of
// serialised records in body) compressed as one zstd frame. The compression is
// streamed: each body chunk is compressed as it is reached and then dropped, so
// the uncompressed body shrinks while the compressed file grows and no second
// full copy exists. It returns the bytes written to w and their CRC32C, the
// file bytes as written, which the manifest entry records.
func writeEdgeHandlesFile(w io.Writer, labelNames, keyNames []string, count uint64, bodyBytes int64, body *chunkSink) (size int64, crc uint32, err error) {
	payloadLen := edgeHandleStrTableLen(labelNames) + edgeHandleStrTableLen(keyNames) + 8 + bodyBytes

	bw := bufio.NewWriterSize(w, 1<<16)
	hasher := crc32.New(castagnoli)
	out := &byteCountWriter{w: io.MultiWriter(bw, hasher)}

	var hdr [16]byte
	binary.LittleEndian.PutUint32(hdr[0:4], edgeHandlesMagic)
	binary.LittleEndian.PutUint32(hdr[4:8], edgeHandlesFormatVersion)
	binary.LittleEndian.PutUint64(hdr[8:16], uint64(payloadLen)) //nolint:gosec // G115: a byte count, never negative
	if _, err := out.Write(hdr[:]); err != nil {
		return 0, 0, err
	}

	// The frame content size makes the encoder's Close fail if the payload
	// written differs from the length the header declares.
	enc, err := getEdgeHandlesEncoder(out, payloadLen)
	if err != nil {
		return 0, 0, err
	}
	defer putEdgeHandlesEncoder(enc)
	if _, err := writeEdgeHandleStrTable(enc, labelNames); err != nil {
		return 0, 0, err
	}
	if _, err := writeEdgeHandleStrTable(enc, keyNames); err != nil {
		return 0, 0, err
	}
	binary.LittleEndian.PutUint64(hdr[0:8], count)
	if _, err := enc.Write(hdr[:8]); err != nil {
		return 0, 0, err
	}
	chunks := body.take()
	for i, c := range chunks {
		if _, err := enc.Write(c); err != nil {
			return 0, 0, err
		}
		chunks[i] = nil // compressed: let the collector reclaim it
	}
	if err := enc.Close(); err != nil {
		return 0, 0, err
	}
	if err := bw.Flush(); err != nil {
		return 0, 0, err
	}
	return out.n, hasher.Sum32(), nil
}

// edgeHandleStrTableLen returns the encoded length of a string table, the
// byte count [writeEdgeHandleStrTable] emits for names.
func edgeHandleStrTableLen(names []string) int64 {
	n := int64(8)
	for _, s := range names {
		n += 4 + int64(len(s))
	}
	return n
}

// provisionalTable assigns each distinct name a provisional index in
// first-seen order while edge-handle records are serialised, and later the
// permutation to the sorted table the format stores. It is used by one
// goroutine; it is not safe for concurrent use.
type provisionalTable struct {
	ids   map[string]uint32
	names []string
}

func newProvisionalTable() *provisionalTable {
	return &provisionalTable{ids: make(map[string]uint32)}
}

// sorted returns the names in ascending order and remap, where remap[p] is the
// sorted index of the name with provisional index p.
func (t *provisionalTable) sorted() (names []string, remap []uint32) {
	names = slices.Clone(t.names)
	sort.Strings(names)
	final := make(map[string]uint32, len(names))
	for i, n := range names {
		final[n] = uint32(i)
	}
	remap = make([]uint32, len(t.names))
	for p, n := range t.names {
		remap[p] = final[n]
	}
	return names, remap
}

// streamEdgeHandleRecords walks every live durable edge handle at `at` and
// serialises each one that carries a label or a property into body, in the
// walk's deterministic order, with label and key names given provisional
// indices by labels and keys. Within a record the label names and property keys
// are sorted for byte-stability, exactly as before. It returns the number of
// records and of body bytes.
func streamEdgeHandleRecords[N comparable, W any](g *lpg.Graph[N, W], at *lpg.Snapshot, body io.Writer, labels, keys *provisionalTable) (count uint64, bodyBytes int64, err error) {
	var raw edgeHandleRaw
	var arena propValueArena
	// scratch is the reusable per-record packing buffer (28 bytes covers the
	// largest fixed group), allocated once so records cost no per-field allocs.
	var scratch [28]byte
	g.WalkEdgeHandlesAsOf(at, func(t lpg.EdgeHandleTriple) bool {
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
		for _, l := range lbls {
			labels.add(l)
		}
		for _, k := range raw.propKeys {
			keys.add(k)
		}
		raw.src, raw.dst, raw.handle, raw.labels = uint64(t.Src), uint64(t.Dst), t.Handle, lbls
		arena.reset()
		n, werr := writeEdgeHandleRecord(body, scratch[:], &raw, labels.ids, keys.ids, &arena)
		if werr != nil {
			err = werr
			return false
		}
		bodyBytes += n
		count++
		return true
	})
	return count, bodyBytes, err
}

// add gives name a provisional index if it has none.
func (t *provisionalTable) add(name string) {
	if _, ok := t.ids[name]; ok {
		return
	}
	t.ids[name] = uint32(len(t.names)) //nolint:gosec // G115: bounded by the table ceiling, as in sorted
	t.names = append(t.names, name)
}

// remapEdgeHandleBody rewrites, in place, every label index and property-key
// index of the count serialised edge-handle records in chunks from provisional
// to final indices. It walks the records with the layout
// [writeEdgeHandleRecord] emits; a field may straddle two chunks. It returns an
// error only for a body that does not hold count well-formed records, which
// would be a defect of the writer.
func remapEdgeHandleBody(chunks [][]byte, count uint64, labelRemap, keyRemap []uint32) error {
	identity := func(m []uint32) bool {
		for i, v := range m {
			if uint32(i) != v {
				return false
			}
		}
		return true
	}
	if identity(labelRemap) && identity(keyRemap) {
		return nil
	}
	c := chunkCursor{chunks: chunks}
	for r := uint64(0); r < count; r++ {
		c.skip(24) // src, dst, handle
		labelCount := c.u32()
		for range labelCount {
			if err := c.remapU32(labelRemap); err != nil {
				return err
			}
		}
		propCount := c.u32()
		for range propCount {
			if err := c.remapU32(keyRemap); err != nil {
				return err
			}
			c.skip(1) // kind
			c.skip(int(c.u32()))
		}
		if c.err != nil {
			return c.err
		}
	}
	return c.err
}

// chunkCursor reads and patches a byte stream held as a list of chunks, in
// order. A fixed-width field may straddle two chunks. Reading past the end
// sets err and yields zeros.
type chunkCursor struct {
	err    error
	chunks [][]byte
	ci     int // current chunk
	off    int // offset in the current chunk
}

// at returns a pointer to the next byte and advances past it.
func (c *chunkCursor) next() *byte {
	for c.ci < len(c.chunks) && c.off == len(c.chunks[c.ci]) {
		c.ci++
		c.off = 0
	}
	if c.ci == len(c.chunks) {
		if c.err == nil {
			c.err = errors.New("snapshot: edge handle body shorter than its records")
		}
		return nil
	}
	p := &c.chunks[c.ci][c.off]
	c.off++
	return p
}

// skip advances n bytes.
func (c *chunkCursor) skip(n int) {
	for n > 0 && c.err == nil {
		for c.ci < len(c.chunks) && c.off == len(c.chunks[c.ci]) {
			c.ci++
			c.off = 0
		}
		if c.ci == len(c.chunks) {
			c.err = errors.New("snapshot: edge handle body shorter than its records")
			return
		}
		k := min(n, len(c.chunks[c.ci])-c.off)
		c.off += k
		n -= k
	}
}

// u32 reads one little-endian uint32.
func (c *chunkCursor) u32() uint32 {
	var v uint32
	for i := range 4 {
		p := c.next()
		if p == nil {
			return 0
		}
		v |= uint32(*p) << (8 * i)
	}
	return v
}

// remapU32 replaces the next little-endian uint32 v with m[v], in place.
func (c *chunkCursor) remapU32(m []uint32) error {
	var ps [4]*byte
	var v uint32
	for i := range 4 {
		ps[i] = c.next()
		if ps[i] == nil {
			return c.err
		}
		v |= uint32(*ps[i]) << (8 * i)
	}
	if uint64(v) >= uint64(len(m)) {
		return fmt.Errorf("snapshot: edge handle body names provisional index %d of %d", v, len(m))
	}
	nv := m[v]
	for i := range 4 {
		*ps[i] = byte(nv >> (8 * i)) //nolint:gosec // G115: deliberate truncation, one little-endian byte of nv per iteration
	}
	return nil
}

// writeEdgeHandleRecord serialises one record and returns the byte count. A
// non-nil arena receives the encoded values (the caller resets it between
// records); nil encodes each value into a fresh slice.
// scratch must be a caller-owned buffer of at least 28 bytes, reused across
// records so each fixed-width field group is packed with PutUintNN and emitted
// in one Write — byte-identical to the per-field binary.Write it replaces, but
// without that path's per-field reflection/boxing and per-record allocation.
func writeEdgeHandleRecord(w io.Writer, scratch []byte, r *edgeHandleRaw, labelIdx, keyIdx map[string]uint32, arena *propValueArena) (int64, error) {
	total := int64(0)
	// Fixed prefix: src(8) | dst(8) | handle(8) | labelCount(4) = 28 bytes.
	binary.LittleEndian.PutUint64(scratch[0:8], r.src)
	binary.LittleEndian.PutUint64(scratch[8:16], r.dst)
	binary.LittleEndian.PutUint64(scratch[16:24], r.handle)
	if err := checkSnapshotPerRecordCount("edge handle label count", len(r.labels)); err != nil {
		return 0, err
	}
	//nolint:gosec // G115: bounded by checkSnapshotPerRecordCount just above, which fail-stops at maxPerRecordCount (1 Mi) — the ceiling readEdgeHandleRecord now enforces, so writer and reader admit exactly the same records (rmp #2743)
	binary.LittleEndian.PutUint32(scratch[24:28], uint32(len(r.labels)))
	if _, err := w.Write(scratch[:28]); err != nil {
		return 0, err
	}
	total += 28
	for _, name := range r.labels {
		si, ok := labelIdx[name]
		if !ok {
			return 0, fmt.Errorf("snapshot: edge handle label %q not in table", name)
		}
		binary.LittleEndian.PutUint32(scratch[0:4], si)
		if _, err := w.Write(scratch[:4]); err != nil {
			return 0, err
		}
		total += 4
	}
	if err := checkSnapshotPerRecordCount("edge handle property count", len(r.propKeys)); err != nil {
		return 0, err
	}
	//nolint:gosec // G115: bounded by checkSnapshotPerRecordCount just above, which fail-stops at maxPerRecordCount (1 Mi) — the ceiling readEdgeHandleRecord now enforces (rmp #2743)
	binary.LittleEndian.PutUint32(scratch[0:4], uint32(len(r.propKeys)))
	if _, err := w.Write(scratch[:4]); err != nil {
		return 0, err
	}
	total += 4
	for j, key := range r.propKeys {
		ki, ok := keyIdx[key]
		if !ok {
			return 0, fmt.Errorf("snapshot: edge handle property key %q not in table", key)
		}
		var valBytes []byte
		var verr error
		if arena != nil {
			valBytes, verr = encodePropertyValueInto(arena, r.propVals[j])
		} else {
			valBytes, verr = encodePropertyValue(r.propVals[j])
		}
		if verr != nil {
			return 0, verr
		}
		// Per-property header: keyIdx(4) | kind(1) | valLen(4) = 9 bytes.
		binary.LittleEndian.PutUint32(scratch[0:4], ki)
		scratch[4] = byte(r.propVals[j].Kind())
		if err := checkSnapshotValueLen("edge handle property value", len(valBytes)); err != nil {
			return 0, err
		}
		//nolint:gosec // G115: bounded by checkSnapshotValueLen just above — the guard this site lacked entirely until rmp #2743, which is why a value >=4 GiB used to TRUNCATE its prefix here while its siblings properties.go/writeNodePropRecord and /writeEdgePropRecord fail-stopped. Now all three refuse at maxValueLen (1 GiB), the cap their readers enforce
		binary.LittleEndian.PutUint32(scratch[5:9], uint32(len(valBytes)))
		if _, err := w.Write(scratch[:9]); err != nil {
			return 0, err
		}
		if _, err := w.Write(valBytes); err != nil {
			return 0, err
		}
		total += 4 + 1 + 4 + int64(len(valBytes))
	}
	return total, nil
}

// ReadEdgeHandles parses an edgehandles.bin file produced by
// [WriteEdgeHandles], of format version 2 or 1. It performs strict structural
// validation: a missing or wrong magic, an unsupported version, an implausible
// declared payload length or count, a label/key index past its table, an
// unknown property kind, a truncated record, a damaged or truncated zstd frame,
// and a decompressed payload longer or shorter than its declared length (a
// decompression bomb is refused after at most one block past that length) all
// surface as [ErrEdgeHandlesCorrupted]. Decoding memory is bounded by the 4 MiB
// zstd window and the per-value caps, whatever the file declares.
//
// ReadEdgeHandles is safe for concurrent use with distinct readers; each call
// takes its own decoder from a pool.
//
// edgehandles read: header + two string tables + per-record labels + per-record props, each bounds-checked
func ReadEdgeHandles(r io.Reader) (EdgeHandlesReadback, error) {
	defer metrics.Time("store.snapshot.ReadEdgeHandles").Stop()
	br := bufio.NewReader(r)

	payload, labels, keys, count, err := readEdgeHandlesHeader(br)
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
	var scratch []byte
	for i := uint64(0); i < count; i++ {
		if rerr := readEdgeHandleRow(payload.r, labels, keys, payload.legacyTags, &row, &scratch); rerr != nil {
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
// version; for version 2 also the declared payload length, after which it
// opens the bounded zstd payload), then the label and key string tables and the
// record count from the payload, rejecting an implausible length or count. The
// records follow in payload.r; the caller reads them, calls payload.finish, and
// releases payload in every case once the header succeeded. It is shared by
// [ReadEdgeHandles] and the streamed restore ([restoreEdgeHandles]). The caller
// wraps a failure under [ErrEdgeHandlesCorrupted].
func readEdgeHandlesHeader(br *bufio.Reader) (payload *edgeHandlesPayload, labels, keys []string, count uint64, err error) {
	var magic, version uint32
	if err := binary.Read(br, binary.LittleEndian, &magic); err != nil {
		return nil, nil, nil, 0, err
	}
	if magic != edgeHandlesMagic {
		return nil, nil, nil, 0, fmt.Errorf("bad magic %#x", magic)
	}
	if err := binary.Read(br, binary.LittleEndian, &version); err != nil {
		return nil, nil, nil, 0, err
	}
	payloadLen := uint64(0)
	switch version {
	case edgeHandlesFormatVersionPlain:
		payload = &edgeHandlesPayload{r: br, legacyTags: true}
	case edgeHandlesFormatVersionZstd, edgeHandlesFormatVersion:
		if payloadLen, err = readUint64LE(br); err != nil {
			return nil, nil, nil, 0, err
		}
		if payloadLen > edgeHandlesMaxPayload {
			return nil, nil, nil, 0, fmt.Errorf("implausible payload length %d (max %d)", payloadLen, edgeHandlesMaxPayload)
		}
		dec, derr := getEdgeHandlesDecoder(br, payloadLen)
		if derr != nil {
			return nil, nil, nil, 0, derr
		}
		payload = &edgeHandlesPayload{r: dec.br, dec: dec, legacyTags: version == edgeHandlesFormatVersionZstd}
	default:
		return nil, nil, nil, 0, fmt.Errorf("unsupported version %d", version)
	}
	fail := func(err error) (*edgeHandlesPayload, []string, []string, uint64, error) {
		payload.release()
		return nil, nil, nil, 0, err
	}
	if labels, err = readEdgeHandleStrTable(payload.r); err != nil {
		return fail(err)
	}
	if keys, err = readEdgeHandleStrTable(payload.r); err != nil {
		return fail(err)
	}
	if err := binary.Read(payload.r, binary.LittleEndian, &count); err != nil {
		return fail(err)
	}
	if count > edgeHandlesMaxCount {
		return fail(fmt.Errorf("implausible record count %d", count))
	}
	// A version-2 payload must hold count records of at least the minimum
	// encoded size, so a count its declared length cannot carry is refused
	// before a record is read.
	if payload.dec != nil && count > payloadLen/edgeHandlesMinRecordLen {
		return fail(fmt.Errorf("record count %d exceeds what the %d-byte payload can hold", count, payloadLen))
	}
	return payload, labels, keys, count, nil
}

// failEdgeHandles wraps err under [ErrEdgeHandlesCorrupted] and bumps the
// error metric, returning the zero readback.
func failEdgeHandles(err error) (EdgeHandlesReadback, error) {
	metrics.IncCounter("store.snapshot.ReadEdgeHandles.errors", 1)
	return EdgeHandlesReadback{}, fmt.Errorf("%w: %w", ErrEdgeHandlesCorrupted, err)
}

// writeEdgeHandleStrTable emits a length-prefixed string table and returns the
// byte count. It is the exact dual of [readEdgeHandleStrTable] and is a
// package-level function, rather than the closure it was, so the guard it
// applies is reachable from a test without reconstructing the format by hand
// (rmp #2743).
func writeEdgeHandleStrTable(w io.Writer, names []string) (int64, error) {
	if err := binary.Write(w, binary.LittleEndian, uint64(len(names))); err != nil {
		return 0, err
	}
	total := int64(8)
	for _, n := range names {
		if err := checkSnapshotStringLen("edge handle string-table entry", len(n)); err != nil {
			return total, err
		}
		//nolint:gosec // G115: bounded by checkSnapshotStringLen just above, which fail-stops at maxStringTableLen (1 MiB) — the cap readEdgeHandleStrTable enforces (rmp #2743)
		if err := binary.Write(w, binary.LittleEndian, uint32(len(n))); err != nil {
			return total, err
		}
		if _, err := w.Write([]byte(n)); err != nil {
			return total, err
		}
		total += 4 + int64(len(n))
	}
	return total, nil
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
	// ceiling (checkSnapshotPerRecordCount in writeEdgeHandleRecord), so the two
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
// properties in ascending key-name order: the order [streamEdgeHandleRecords]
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
