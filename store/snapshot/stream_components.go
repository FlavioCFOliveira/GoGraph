package snapshot

// stream_components.go — record-at-a-time readers for every snapshot component,
// for the offline migration of a store larger than RAM (rmp #3463).
//
// The whole readers ([Open], [ReadMapperBytes], [ReadLabels], [ReadTombstones])
// decode a component into memory; these readers hand its records to a
// caller-supplied batch instead, through bounded buffers, so their memory does
// not grow with the component. The on-disk formats are unchanged and each
// reader applies the same structural checks as its whole counterpart.
//
// Nothing here is exported: internal/snapstream declares the record types and
// reader interfaces, and the init function below registers the opener there.
//
// # Integrity
//
// Each component's CRC32C is verified against its manifest entry over exactly
// the bytes the whole reader checksums. A reader returns io.EOF only once the
// checksum has matched; a decode or bounds failure drains the component through
// the checksum and is returned under [ErrCorrupted], a mismatch taking
// precedence, as [streamedComponent.stream] does.
//
// csr.bin is columnar, so its records are assembled from one cursor per column,
// each a sequential read of its own region through its own handle; the file's
// CRC32C is the ordered [crc32Combine] of the regions' checksums, so the file
// is read once.

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"path/filepath"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/snaprestore"
	"github.com/FlavioCFOliveira/GoGraph/internal/snapstream"
)

// streamArenaCap is the arena size past which a batch of records carrying
// variable-length bytes (mapper keys, codec-encoded weights) ends early. A
// batch always admits at least one record, so a single value larger than the
// cap is still returned; the arena then grows to that value, which is bounded
// by the component's remaining bytes.
const streamArenaCap = 1 << 20

// cursorMinBuffer is the smallest cursor buffer: bufio's own minimum, which
// still exceeds the largest fixed-width read ([readFixedLE], 8 bytes).
const cursorMinBuffer = 16

// init registers the streaming opener with internal/snapstream, the
// module-private route by which the migration tool reaches it (rmp #3463).
func init() {
	snapstream.Register(func(fsys any, dir string) (snapstream.Source, error) {
		s, err := openStreamSource(seamFS(fsys), dir)
		if err != nil {
			return nil, err
		}
		return s, nil
	})
}

// hashCountReader passes the reads of r through, CRC32C-hashing and counting
// every byte it returns.
type hashCountReader struct {
	r io.Reader
	h hash.Hash32
	n int64
}

func (c *hashCountReader) Read(p []byte) (int, error) {
	k, err := c.r.Read(p)
	_, _ = c.h.Write(p[:k]) // hash.Hash.Write never returns an error
	c.n += int64(k)
	return k, err
}

// cursor reads one contiguous region of a component sequentially through a
// bounded buffer, checksumming every byte it pulls from the file. pos counts
// the bytes the decoder consumed; the buffer may have read (and hashed) ahead.
//
// A cursor is used by one goroutine; it is not safe for concurrent use.
type cursor struct {
	src    hashCountReader
	br     *bufio.Reader
	length int64 // region length, or -1: read to the end of the file
	pos    int64
}

// newCursor returns a cursor over the next length bytes of r (to the end of r
// when length < 0). The buffer is sized for length, or for hint, the expected
// byte count, when length < 0.
func newCursor(r io.Reader, length, hint int64) *cursor {
	if length >= 0 {
		r = io.LimitReader(r, length)
		hint = length
	}
	size := restoreBufferSize(hint)
	if hint >= 0 && hint < cursorMinBuffer {
		size = cursorMinBuffer
	}
	c := &cursor{length: length}
	c.src = hashCountReader{r: r, h: crc32.New(castagnoli)}
	c.br = bufio.NewReaderSize(&c.src, size)
	return c
}

// unexpected maps the clean end of input inside a declared structure to
// io.ErrUnexpectedEOF.
func unexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (c *cursor) u16() (uint16, error) {
	b, err := readFixedLE(c.br, 2)
	if err != nil {
		return 0, unexpected(err)
	}
	c.pos += 2
	return binary.LittleEndian.Uint16(b), nil
}

func (c *cursor) u32() (uint32, error) {
	b, err := readFixedLE(c.br, 4)
	if err != nil {
		return 0, unexpected(err)
	}
	c.pos += 4
	return binary.LittleEndian.Uint32(b), nil
}

func (c *cursor) u64() (uint64, error) {
	b, err := readFixedLE(c.br, 8)
	if err != nil {
		return 0, unexpected(err)
	}
	c.pos += 8
	return binary.LittleEndian.Uint64(b), nil
}

// readInto fills p.
func (c *cursor) readInto(p []byte) error {
	k, err := io.ReadFull(c.br, p)
	c.pos += int64(k)
	if err != nil {
		return unexpected(err)
	}
	return nil
}

// skip consumes n bytes without returning them; they are still checksummed.
func (c *cursor) skip(n uint64) error {
	for n > 0 {
		k := min(n, 1<<30)
		d, err := c.br.Discard(int(k)) //nolint:gosec // G115: k <= 1<<30
		c.pos += int64(d)
		if err != nil {
			return unexpected(err)
		}
		n -= k
	}
	return nil
}

// finish drains the rest of the region through the checksum and returns the
// region's CRC32C and the number of bytes it covers. A bounded region shorter
// than its length is reported as io.ErrUnexpectedEOF.
func (c *cursor) finish() (crc uint32, n int64, err error) {
	_, err = io.Copy(io.Discard, c.br)
	if err == nil && c.length >= 0 && c.src.n != c.length {
		err = io.ErrUnexpectedEOF
	}
	return c.src.h.Sum32(), c.src.n, err
}

// componentBound returns the byte bound every decoded count and length of a
// component is checked against: the smaller of the manifest size (when
// positive) and the size of the open file, which a lying manifest cannot
// inflate (see [safeCSRAllocBound]).
func componentBound(f ReadFile, manifestSize int64, name string) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("%w: stat %s: %w", ErrCorrupted, name, err)
	}
	bound := info.Size()
	if manifestSize > 0 && manifestSize < bound {
		bound = manifestSize
	}
	return bound, nil
}

// openComponentAt opens the component at path positioned at offset off,
// seeking when the handle supports it and discarding otherwise.
func openComponentAt(fsys fileSystem, path string, off int64) (ReadFile, error) {
	f, err := fsys.OpenComponent(path)
	if err != nil {
		return nil, fmt.Errorf("snapshot: open %s: %w", filepath.Base(path), err)
	}
	if off == 0 {
		return f, nil
	}
	if s, ok := f.(io.Seeker); ok {
		if _, err := s.Seek(off, io.SeekStart); err != nil {
			_ = f.Close() // best-effort: read-only handle, seek err preserved
			return nil, fmt.Errorf("snapshot: seek %s: %w", filepath.Base(path), err)
		}
		return f, nil
	}
	if _, err := io.CopyN(io.Discard, f, off); err != nil {
		_ = f.Close() // best-effort: read-only handle, read err preserved
		return nil, fmt.Errorf("%w: %s: %w", ErrCorrupted, filepath.Base(path), unexpected(err))
	}
	return f, nil
}

// closeAll closes every handle in fs and returns the first error.
func closeAll(fs []ReadFile) error {
	var first error
	for _, f := range fs {
		if err := f.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// streamVerdict is the end-of-component outcome shared by every reader: nil
// when the checksum matched and nothing failed, else an error wrapping
// [ErrCorrupted]. A mismatch takes precedence and keeps the decode error, which
// carries the component's sentinel, in the chain.
func streamVerdict(name string, got, want uint32, decodeErr, drainErr error) error {
	if got != want {
		metrics.IncCounter("store.snapshot.StreamComponent.errors", 1)
		if decodeErr != nil {
			return fmt.Errorf("%w: %s crc32c=%d want=%d: %w", ErrCorrupted, name, got, want, decodeErr)
		}
		return fmt.Errorf("%w: %s crc32c=%d want=%d", ErrCorrupted, name, got, want)
	}
	switch {
	case decodeErr != nil:
		metrics.IncCounter("store.snapshot.StreamComponent.errors", 1)
		return fmt.Errorf("%w: %w", ErrCorrupted, decodeErr)
	case drainErr != nil:
		metrics.IncCounter("store.snapshot.StreamComponent.errors", 1)
		return fmt.Errorf("%w: %s: %w", ErrCorrupted, name, drainErr)
	}
	return nil
}

// streamSource is the [snapstream.Source] of one published snapshot
// directory. It is immutable once opened and safe for concurrent use; every
// reader it returns opens its own handles.
type streamSource struct {
	fsys fileSystem
	dir  string
	m    Manifest
	// ls holds the manifest and the two components the streamed restore reads
	// (properties.bin, edgehandles.bin); nothing is decoded into it.
	ls *LoadedSnapshot
}

var _ snapstream.Source = (*streamSource)(nil)

// openStreamSource reads the manifest of the snapshot rooted at dir through
// fsys and returns a source that reads its components on demand.
func openStreamSource(fsys fileSystem, dir string) (*streamSource, error) {
	m, err := readManifestFileWith(fsys, filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	if findEntry(m.Files, CSRFile) == nil {
		return nil, fmt.Errorf("%w: manifest missing %q", ErrCorrupted, CSRFile)
	}
	s := &streamSource{fsys: fsys, dir: dir, m: m}
	ls := &LoadedSnapshot{Manifest: m}
	if e := findEntry(s.m.Files, PropertiesFile); e != nil {
		ls.streamed.properties = newStreamedComponent(fsys, filepath.Join(dir, PropertiesFile), PropertiesFile, e)
	}
	if e := findEntry(s.m.Files, EdgeHandlesFile); e != nil {
		ls.streamed.edgeHandles = newStreamedComponent(fsys, filepath.Join(dir, EdgeHandlesFile), EdgeHandlesFile, e)
	}
	s.ls = ls
	return s, nil
}

func (s *streamSource) Manifest() any { return s.m }

func (s *streamSource) ManifestVersion() int { return s.m.Version }

func (s *streamSource) LegacyShape() (undirected, simple bool) {
	l := s.m.GraphConfig.legacyShape()
	return l.Undirected, l.Simple
}

func (s *streamSource) Has(name string) bool { return findEntry(s.m.Files, name) != nil }

// entry returns the manifest entry of the component name and its path.
func (s *streamSource) entry(name string) (*FileEntry, string) {
	return findEntry(s.m.Files, name), filepath.Join(s.dir, name)
}

func (s *streamSource) NodeIDs() (*[graph.MapperShards]uint64, error) {
	e, path := s.entry(NodeIDsFile)
	if e == nil {
		return nil, nil
	}
	return readVerifiedNodeIDs(s.fsys, path, e.CRC32C)
}

func (s *streamSource) IndexDefs() (any, error) {
	e, path := s.entry(IndexDefsFile)
	if e == nil {
		return IndexDefsReadback{}, nil
	}
	return readVerifiedIndexDefs(s.fsys, path, e.CRC32C, e.Size)
}

func (s *streamSource) Constraints() (any, error) {
	e, path := s.entry(ConstraintsFile)
	if e == nil {
		return ConstraintsReadback{}, nil
	}
	return readVerifiedConstraints(s.fsys, path, e.CRC32C, e.Size)
}

func (s *streamSource) StreamProperties(sink snaprestore.PropertySink) (int, error) {
	return restoreProperties(s.ls, sink)
}

func (s *streamSource) StreamEdgeHandles(sink snaprestore.EdgeHandleSink) error {
	return restoreEdgeHandles(s.ls, sink)
}

// csrHeaderSize is the fixed csr.bin header: nVertices, nEdges, hasWeights,
// weightSizeBytes.
const csrHeaderSize = 18

// csrStream is the [snapstream.CSRReader] over csr.bin. It is used by one
// goroutine; it is not safe for concurrent use.
type csrStream struct {
	info  snapstream.CSRInfo
	want  uint32
	files []ReadFile

	// Regions in file order. weights is set for the dense layout; offs and
	// payload for the codec layout; tail covers the optional handle block and
	// any trailing bytes, to the end of the file.
	hdrCRC                   uint32
	verts, edges             *cursor
	weights, offs, payload   *cursor
	tail                     *cursor
	nOffsets                 uint64 // vertex offsets in the file
	offsetsRead              uint64
	prevOff                  uint64 // last vertex offset read
	src, k, end              uint64 // current source, next edge slot, end of its range
	codecOff, codecTotal     uint64 // offsets[k], offsets[nEdges]
	wsize                    uint64
	arena                    []byte
	spans                    []int
	err                      error
	closed, started, handles bool
}

func (s *streamSource) CSR() (snapstream.CSRReader, error) {
	e, path := s.entry(CSRFile)
	return openCSRStream(s.fsys, path, e)
}

// openCSRStream opens csr.bin, validates its header and layout against the
// file's real size, and positions one cursor per column. A decode failure found
// here is reported through [csrOpenVerdict], so a checksum mismatch is reported
// first, as the readers' later failures report it.
func openCSRStream(fsys fileSystem, path string, e *FileEntry) (*csrStream, error) {
	r := &csrStream{want: e.CRC32C}
	ok := false
	defer func() {
		if !ok {
			_ = closeAll(r.files) // best-effort: failed open, its error preserved
		}
	}()
	fail := func(decodeErr error) error { return csrOpenVerdict(fsys, path, e.CRC32C, decodeErr) }
	corrupt := func(format string, args ...any) error {
		return fail(fmt.Errorf("%w: %s", ErrCSRCorrupted, fmt.Sprintf(format, args...)))
	}

	f, err := openComponentAt(fsys, path, 0)
	if err != nil {
		return nil, err
	}
	r.files = append(r.files, f)
	bound, err := componentBound(f, e.Size, CSRFile)
	if err != nil {
		return nil, err
	}
	var hdr [csrHeaderSize]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return nil, corrupt("header: %v", unexpected(err))
	}
	r.hdrCRC = crc32.Checksum(hdr[:], castagnoli)
	nV := binary.LittleEndian.Uint64(hdr[0:8])
	nE := binary.LittleEndian.Uint64(hdr[8:16])
	hasW := hdr[16] == 1
	wsize := hdr[17]
	if hasW && !validCSRWeightSize(wsize) {
		return nil, corrupt("unknown CSR weight width %d", wsize)
	}
	// The count bounds of readCSRLimited: every vertex and edge needs 8 bytes.
	byteBudget := uint64(8 * maxCSRCount)
	if bound > 0 && uint64(bound) < byteBudget {
		byteBudget = uint64(bound)
	}
	recordCap := min(byteBudget/8, maxCSRCount)
	if nV > recordCap || nE > recordCap {
		return nil, corrupt("implausible vertex/edge count %d/%d (max %d for %d bytes)", nV, nE, recordCap, byteBudget)
	}
	// Both counts are at most 1<<34, so no offset below can overflow.
	vertLen := 8 * nV
	edgeOff := csrHeaderSize + vertLen
	edgeEnd := edgeOff + 8*nE
	weightsEnd := edgeEnd
	var offLen uint64
	switch {
	case hasW && wsize == weightSizeCodec:
		ol, err := codecWeightsOffsetsLen(nE, byteBudget)
		if err != nil {
			return nil, fail(err)
		}
		offLen = uint64(ol) //nolint:gosec // G115: non-negative int
		if edgeEnd+offLen > uint64(bound) {
			return nil, corrupt("codec weight offsets end %d past file size %d", edgeEnd+offLen, bound)
		}
		total, err := readUint64At(fsys, path, int64(edgeEnd+offLen-8)) //nolint:gosec // G115: < bound
		if errors.Is(err, ErrCSRCorrupted) {
			return nil, fail(err)
		}
		if err != nil {
			return nil, err
		}
		if total > byteBudget || total > maxInt || edgeEnd+offLen+total > uint64(bound) {
			return nil, corrupt("codec weights payload %d bytes exceeds file budget %d", total, bound)
		}
		r.codecTotal = total
		weightsEnd = edgeEnd + offLen + total
		r.info.Layout = snapstream.WeightsCodec
	case hasW:
		wl, err := weightsByteLen(wsize, nE, bound, byteBudget)
		if err != nil {
			return nil, fail(err)
		}
		weightsEnd = edgeEnd + uint64(wl) //nolint:gosec // G115: non-negative int
		r.wsize = uint64(wsize)
		r.info.Layout = snapstream.WeightsDense
		r.info.WeightWidth = wsize
	}
	if weightsEnd > uint64(bound) {
		return nil, corrupt("columns end %d past file size %d", weightsEnd, bound)
	}

	// The header handle continues as the vertex-offsets cursor.
	r.verts = newCursor(f, int64(vertLen), 0) //nolint:gosec // G115: <= bound
	r.nOffsets = nV
	if r.edges, err = r.cursorAt(fsys, path, edgeOff, int64(8*nE), 0); err != nil { //nolint:gosec // G115: <= bound
		return nil, err
	}
	switch r.info.Layout {
	case snapstream.WeightsDense:
		if r.weights, err = r.cursorAt(fsys, path, edgeEnd, int64(weightsEnd-edgeEnd), 0); err != nil { //nolint:gosec // G115: <= bound
			return nil, err
		}
	case snapstream.WeightsCodec:
		if r.offs, err = r.cursorAt(fsys, path, edgeEnd, int64(offLen), 0); err != nil { //nolint:gosec // G115: <= bound
			return nil, err
		}
		if r.payload, err = r.cursorAt(fsys, path, edgeEnd+offLen, int64(r.codecTotal), 0); err != nil { //nolint:gosec // G115: <= bound
			return nil, err
		}
		first, err := r.offs.u64()
		if err != nil {
			return nil, corrupt("codec weights offsets: %v", err)
		}
		if first != 0 {
			return nil, corrupt("codec weights offsets[0] = %d, want 0", first)
		}
	}
	if r.tail, err = r.cursorAt(fsys, path, weightsEnd, -1, bound-int64(weightsEnd)); err != nil { //nolint:gosec // G115: weightsEnd <= bound
		return nil, err
	}
	// The optional handle block: EOF means none, 1 means nEdges handles follow.
	switch flag, err := r.tail.br.ReadByte(); {
	case errors.Is(err, io.EOF):
	case err != nil:
		return nil, fmt.Errorf("snapshot: read %s: %w", CSRFile, err)
	case flag == 1:
		r.tail.pos++
		if weightsEnd+1+8*nE > uint64(bound) {
			return nil, corrupt("handle block end %d past file size %d", weightsEnd+1+8*nE, bound)
		}
		r.handles = true
	default:
		return nil, corrupt("bad handle-block flag %#x", flag)
	}
	r.info.Edges = nE
	if nV > 0 {
		r.info.Sources = nV - 1
	}
	r.info.HasHandles = r.handles
	ok = true
	return r, nil
}

// cursorAt opens a handle positioned at off and returns a cursor over the next
// length bytes, or to the end of the file when length < 0; hint sizes the
// buffer in that case (see [newCursor]).
func (r *csrStream) cursorAt(fsys fileSystem, path string, off uint64, length, hint int64) (*cursor, error) {
	f, err := openComponentAt(fsys, path, int64(off)) //nolint:gosec // G115: off was bounded by the file size
	if err != nil {
		return nil, err
	}
	r.files = append(r.files, f)
	return newCursor(f, length, hint), nil
}

// readUint64At reads the little-endian uint64 at offset off of the component.
// A short read is a decode failure and wraps [ErrCSRCorrupted] alone; the
// caller reports it through [csrOpenVerdict].
func readUint64At(fsys fileSystem, path string, off int64) (uint64, error) {
	f, err := openComponentAt(fsys, path, off)
	if err != nil {
		return 0, err
	}
	// best-effort: read-only file, close err is non-actionable for callers.
	defer func() { _ = f.Close() }()
	var b [8]byte
	if _, err := io.ReadFull(f, b[:]); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrCSRCorrupted, unexpected(err))
	}
	return binary.LittleEndian.Uint64(b[:]), nil
}

// csrOpenVerdict is the outcome of a decode failure found while opening
// csr.bin. The open has read only the header and a few positioned words, so the
// component's CRC32C is not known yet: on this failure path only, the whole
// file is read once through the checksum, and the result goes through
// [streamVerdict], so a mismatch is reported first, as every later failure of
// the CSR reader and every failure of the single-cursor readers reports it. If
// the file cannot be read to its end, the decode error is reported alone.
func csrOpenVerdict(fsys fileSystem, path string, want uint32, decodeErr error) error {
	f, err := fsys.OpenComponent(path)
	if err == nil {
		h := crc32.New(castagnoli)
		_, err = io.Copy(h, f)
		_ = f.Close() // best-effort: read-only handle, the verdict below is the error
		if err == nil {
			return streamVerdict(CSRFile, h.Sum32(), want, decodeErr, nil)
		}
	}
	metrics.IncCounter("store.snapshot.StreamComponent.errors", 1)
	return fmt.Errorf("%w: %w", ErrCorrupted, decodeErr)
}

func (r *csrStream) Info() snapstream.CSRInfo { return r.info }

func (r *csrStream) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	if r.err == nil {
		r.err = errors.New("snapshot: csr.bin stream closed")
	}
	return closeAll(r.files)
}

func (r *csrStream) Read(dst []snapstream.CSREdge) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	r.arena, r.spans = r.arena[:0], r.spans[:0]
	n := 0
	for n < len(dst) && len(r.arena) < streamArenaCap {
		if r.k == r.end {
			more, err := r.nextSource()
			if err != nil {
				return 0, r.fail(err)
			}
			if !more {
				break
			}
			continue
		}
		if err := r.readEdge(&dst[n]); err != nil {
			return 0, r.fail(err)
		}
		n++
	}
	if n == 0 && len(dst) > 0 {
		r.err = r.verdict(nil)
		if r.err == nil {
			r.err = io.EOF
		}
		return 0, r.err
	}
	if r.info.Layout != snapstream.WeightsNone {
		r.spans = append(r.spans, len(r.arena))
		for i := range n {
			dst[i].Weight = r.arena[r.spans[i]:r.spans[i+1]:r.spans[i+1]]
		}
	}
	return n, nil
}

// nextSource advances to the next source whose offset range is valid, skipping
// the edge slots before it. It returns false once every source has been read.
func (r *csrStream) nextSource() (bool, error) {
	if !r.started {
		r.started = true
		if r.nOffsets == 0 {
			return false, nil
		}
		v0, err := r.verts.u64()
		if err != nil {
			return false, fmt.Errorf("vertex offset 0: %w", err)
		}
		if v0 > r.info.Edges {
			return false, fmt.Errorf("vertex offset 0 = %d exceeds edge count %d", v0, r.info.Edges)
		}
		r.prevOff, r.offsetsRead = v0, 1
		if err := r.skipEdges(v0); err != nil {
			return false, err
		}
		r.end = v0
	}
	if r.offsetsRead >= r.nOffsets {
		return false, nil
	}
	next, err := r.verts.u64()
	if err != nil {
		return false, fmt.Errorf("vertex offset %d: %w", r.offsetsRead, err)
	}
	if next < r.prevOff {
		return false, fmt.Errorf("non-monotonic vertex offsets at index %d (%d > %d)", r.offsetsRead-1, r.prevOff, next)
	}
	if next > r.info.Edges {
		return false, fmt.Errorf("vertex offset %d = %d exceeds edge count %d", r.offsetsRead, next, r.info.Edges)
	}
	r.src = r.offsetsRead - 1
	r.offsetsRead++
	r.prevOff, r.end = next, next
	return true, nil
}

// skipEdges consumes m edge slots in every edge-aligned column.
func (r *csrStream) skipEdges(m uint64) error {
	if m == 0 {
		return nil
	}
	if err := r.edges.skip(8 * m); err != nil {
		return fmt.Errorf("edges: %w", err)
	}
	switch r.info.Layout {
	case snapstream.WeightsDense:
		if err := r.weights.skip(r.wsize * m); err != nil {
			return fmt.Errorf("weights: %w", err)
		}
	case snapstream.WeightsCodec:
		for range m {
			ln, err := r.nextCodecLen()
			if err != nil {
				return err
			}
			if err := r.payload.skip(ln); err != nil {
				return fmt.Errorf("codec weights payload: %w", err)
			}
		}
	}
	if r.handles {
		if err := r.tail.skip(8 * m); err != nil {
			return fmt.Errorf("handles: %w", err)
		}
	}
	r.k += m
	return nil
}

// nextCodecLen reads the next codec offset and returns the encoded length of
// the current slot's weight.
func (r *csrStream) nextCodecLen() (uint64, error) {
	next, err := r.offs.u64()
	if err != nil {
		return 0, fmt.Errorf("codec weights offsets: %w", err)
	}
	if next < r.codecOff || next > r.codecTotal {
		return 0, fmt.Errorf("codec weights offset %d out of order or past payload %d (previous %d)", next, r.codecTotal, r.codecOff)
	}
	ln := next - r.codecOff
	r.codecOff = next
	return ln, nil
}

// readEdge decodes edge slot k of the current source into e. The weight bytes
// are appended to the arena; Read points e.Weight at them once the batch ends.
func (r *csrStream) readEdge(e *snapstream.CSREdge) error {
	dst, err := r.edges.u64()
	if err != nil {
		return fmt.Errorf("edge %d: %w", r.k, err)
	}
	*e = snapstream.CSREdge{Src: graph.NodeID(r.src), Dst: graph.NodeID(dst), Slot: r.k}
	var wl uint64
	switch r.info.Layout {
	case snapstream.WeightsDense:
		wl = r.wsize
	case snapstream.WeightsCodec:
		if wl, err = r.nextCodecLen(); err != nil {
			return err
		}
	}
	if r.info.Layout != snapstream.WeightsNone {
		start := len(r.arena)
		r.spans = append(r.spans, start)
		r.arena = slices.Grow(r.arena, int(wl))[:start+int(wl)] //nolint:gosec // G115: wl <= payload total <= maxInt, bounded by the file size
		c := r.weights
		if c == nil {
			c = r.payload
		}
		if err := c.readInto(r.arena[start:]); err != nil {
			return fmt.Errorf("weight %d: %w", r.k, err)
		}
	}
	if r.handles {
		if e.Handle, err = r.tail.u64(); err != nil {
			return fmt.Errorf("handle %d: %w", r.k, err)
		}
	}
	r.k++
	return nil
}

// fail records the terminal outcome of a decode failure.
func (r *csrStream) fail(decodeErr error) error {
	r.err = r.verdict(fmt.Errorf("%w: %w", ErrCSRCorrupted, decodeErr))
	return r.err
}

// verdict drains every column through its checksum, assembles the file's
// CRC32C in region order and returns the end-of-file outcome.
func (r *csrStream) verdict(decodeErr error) error {
	var drainErr error
	keep := func(err error) {
		if drainErr == nil && err != nil {
			drainErr = err
		}
	}
	// The codec offsets past the last returned slot are still validated, as the
	// whole reader validates the entire array.
	if decodeErr == nil && r.offs != nil {
		for r.offs.pos < r.offs.length {
			if _, err := r.nextCodecLen(); err != nil {
				decodeErr = fmt.Errorf("%w: %w", ErrCSRCorrupted, err)
				break
			}
		}
		if decodeErr == nil && r.codecOff != r.codecTotal {
			decodeErr = fmt.Errorf("%w: codec weights last offset %d, payload %d", ErrCSRCorrupted, r.codecOff, r.codecTotal)
		}
	}
	crc := r.hdrCRC
	for _, c := range []*cursor{r.verts, r.edges, r.weights, r.offs, r.payload, r.tail} {
		if c == nil {
			continue
		}
		cc, n, err := c.finish()
		keep(err)
		crc = crc32Combine(crc, cc, n)
	}
	return streamVerdict(CSRFile, crc, r.want, decodeErr, drainErr)
}

// singleStream is the state shared by the readers of a component decoded
// front to back through one cursor (mapper.bin, labels.bin, tombstones.bin).
// It is used by one goroutine; it is not safe for concurrent use.
type singleStream struct {
	name   string
	f      ReadFile
	c      *cursor
	bound  int64 // the byte bound every decoded length is checked against
	want   uint32
	sentry error // the component's corruption sentinel
	err    error
	closed bool
}

// openSingle opens the component at path for one-cursor decoding. bounded
// selects the manifest-size limit of [boundedComponentReader] (the whole
// readers of mapper.bin and labels.bin are bounded; that of tombstones.bin
// reads to the end of the file).
func openSingle(fsys fileSystem, path, name string, e *FileEntry, bounded bool, sentry error) (*singleStream, error) {
	f, err := openComponentAt(fsys, path, 0)
	if err != nil {
		return nil, err
	}
	bound, err := componentBound(f, e.Size, name)
	if err != nil {
		_ = f.Close() // best-effort: read-only handle, stat err preserved
		return nil, err
	}
	length := int64(-1)
	if bounded && e.Size > 0 {
		length = e.Size
	}
	return &singleStream{name: name, f: f, c: newCursor(f, length, bound), bound: bound, want: e.CRC32C, sentry: sentry}, nil
}

// remaining returns the bytes of the component left after the decoder's
// position, per the bound.
func (s *singleStream) remaining() uint64 {
	if s.c.pos >= s.bound {
		return 0
	}
	return uint64(s.bound - s.c.pos) //nolint:gosec // G115: positive by the test above
}

// checkCount rejects a declared count of records of at least size bytes each
// that the component's remaining bytes cannot hold, or above ceiling.
func (s *singleStream) checkCount(what string, count, size, ceiling uint64) error {
	if count > ceiling || count > s.remaining()/size {
		return fmt.Errorf("implausible %s count %d", what, count)
	}
	return nil
}

// fail records the terminal outcome of a decode failure.
func (s *singleStream) fail(decodeErr error) error {
	s.err = s.verdict(fmt.Errorf("%w: %w", s.sentry, decodeErr))
	return s.err
}

// end records the terminal outcome once the last record has been returned:
// io.EOF when the checksum matched.
func (s *singleStream) end() error {
	s.err = s.verdict(nil)
	if s.err == nil {
		s.err = io.EOF
	}
	return s.err
}

func (s *singleStream) verdict(decodeErr error) error {
	crc, _, drainErr := s.c.finish()
	return streamVerdict(s.name, crc, s.want, decodeErr, drainErr)
}

func (s *singleStream) close() error {
	if s.closed || s.f == nil {
		return nil
	}
	s.closed = true
	if s.err == nil {
		s.err = fmt.Errorf("snapshot: %s stream closed", s.name)
	}
	return s.f.Close()
}

// mapperStream is the [snapstream.MapperReader] over mapper.bin. It is used by
// one goroutine; it is not safe for concurrent use.
type mapperStream struct {
	singleStream
	info  snapstream.MapperInfo
	read  uint64
	arena []byte
	spans []int
}

func (s *streamSource) Mapper() (snapstream.MapperReader, error) {
	e, path := s.entry(MapperFile)
	if e == nil {
		return &mapperStream{singleStream: singleStream{name: MapperFile, err: io.EOF}}, nil
	}
	ss, err := openSingle(s.fsys, path, MapperFile, e, true, ErrMapperCorrupted)
	if err != nil {
		return nil, err
	}
	r := &mapperStream{singleStream: *ss}
	if err := r.header(); err != nil {
		err = r.fail(err)
		_ = r.close() // best-effort: failed open, its error preserved
		return nil, err
	}
	return r, nil
}

// header reads the magic, the format version and the declared pair count.
func (r *mapperStream) header() error {
	magic, err := r.c.u32()
	if err != nil {
		return err
	}
	if magic != mapperMagic {
		return fmt.Errorf("bad magic %#x", magic)
	}
	if r.info.Version, err = r.c.u16(); err != nil {
		return err
	}
	if r.info.Version != mapperFormatVersionString && r.info.Version != mapperFormatVersionCodec {
		return fmt.Errorf("unsupported mapper format version %d", r.info.Version)
	}
	if r.info.Pairs, err = r.c.u64(); err != nil {
		return err
	}
	// Each pair takes at least 12 bytes (id and key length).
	return r.checkCount("pair", r.info.Pairs, 12, 1<<40)
}

func (r *mapperStream) Info() snapstream.MapperInfo { return r.info }

func (r *mapperStream) Close() error { return r.close() }

func (r *mapperStream) Read(dst []snapstream.MapperRecord) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	r.arena, r.spans = r.arena[:0], r.spans[:0]
	n := 0
	for n < len(dst) && r.read < r.info.Pairs && len(r.arena) < streamArenaCap {
		id, err := r.c.u64()
		if err != nil {
			return 0, r.fail(fmt.Errorf("pair %d: %w", r.read, err))
		}
		keyLen, err := r.c.u32()
		if err != nil {
			return 0, r.fail(fmt.Errorf("pair %d: %w", r.read, err))
		}
		if keyLen > maxMapperKeyLen || uint64(keyLen) > r.remaining() {
			return 0, r.fail(fmt.Errorf("pair %d: key len %d exceeds %d or the remaining bytes", r.read, keyLen, maxMapperKeyLen))
		}
		start := len(r.arena)
		r.spans = append(r.spans, start)
		r.arena = slices.Grow(r.arena, int(keyLen))[:start+int(keyLen)]
		if err := r.c.readInto(r.arena[start:]); err != nil {
			return 0, r.fail(fmt.Errorf("pair %d: %w", r.read, err))
		}
		dst[n] = snapstream.MapperRecord{ID: graph.NodeID(id)}
		r.read++
		n++
	}
	if n == 0 && len(dst) > 0 {
		return 0, r.end()
	}
	r.spans = append(r.spans, len(r.arena))
	for i := range n {
		dst[i].Key = r.arena[r.spans[i]:r.spans[i+1]:r.spans[i+1]]
	}
	return n, nil
}

// labelsStream is the [snapstream.LabelsReader] over labels.bin. It is used by
// one goroutine; it is not safe for concurrent use.
type labelsStream struct {
	singleStream
	info                snapstream.LabelsInfo
	nodes, nodesRead    uint64
	edges, edgesRead    uint64
	edgesStarted        bool
	nodesDone, edgesEOF bool
}

func (s *streamSource) Labels() (snapstream.LabelsReader, error) {
	e, path := s.entry(LabelsFile)
	if e == nil {
		return &labelsStream{singleStream: singleStream{name: LabelsFile, err: io.EOF}}, nil
	}
	ss, err := openSingle(s.fsys, path, LabelsFile, e, true, ErrLabelsCorrupted)
	if err != nil {
		return nil, err
	}
	r := &labelsStream{singleStream: *ss}
	if err := r.header(); err != nil {
		err = r.fail(err)
		_ = r.close() // best-effort: failed open, its error preserved
		return nil, err
	}
	return r, nil
}

// header reads the magic, the format version, the string table and the
// node-record count.
func (r *labelsStream) header() error {
	magic, err := r.c.u32()
	if err != nil {
		return err
	}
	if magic != labelsMagic {
		return fmt.Errorf("bad magic %#x", magic)
	}
	if r.info.Version, err = r.c.u32(); err != nil {
		return err
	}
	if r.info.Version == 0 || r.info.Version > labelsFormatVersion {
		return fmt.Errorf("unsupported labels format version %d", r.info.Version)
	}
	r.info.PerSlot = r.info.Version >= labelsFormatVersionPerSlot
	count, err := r.c.u64()
	if err != nil {
		return err
	}
	// Each string takes at least its 4-byte length.
	if err := r.checkCount("string", count, 4, 1<<30); err != nil {
		return err
	}
	r.info.Strings = make([]string, 0, capHint(count, labelsCapHintMax))
	var scratch []byte
	for i := range count {
		n, err := r.c.u32()
		if err != nil {
			return fmt.Errorf("string %d: %w", i, err)
		}
		if n > maxStringTableLen || uint64(n) > r.remaining() {
			return fmt.Errorf("string %d: implausible string len %d", i, n)
		}
		scratch = slices.Grow(scratch[:0], int(n))[:n]
		if err := r.c.readInto(scratch); err != nil {
			return fmt.Errorf("string %d: %w", i, err)
		}
		r.info.Strings = append(r.info.Strings, string(scratch))
	}
	if r.nodes, err = r.c.u64(); err != nil {
		return err
	}
	return r.checkCount("node-label", r.nodes, 12, 1<<40)
}

func (r *labelsStream) Info() snapstream.LabelsInfo { return r.info }

func (r *labelsStream) Close() error { return r.close() }

// label resolves a string-table index.
func (r *labelsStream) label(idx uint32) (string, error) {
	if uint64(idx) >= uint64(len(r.info.Strings)) {
		return "", fmt.Errorf("string idx %d >= %d", idx, len(r.info.Strings))
	}
	return r.info.Strings[idx], nil
}

// nodeRecord decodes the next node-label record.
func (r *labelsStream) nodeRecord() (snapstream.NodeLabel, error) {
	id, err := r.c.u64()
	if err != nil {
		return snapstream.NodeLabel{}, fmt.Errorf("node label %d: %w", r.nodesRead, err)
	}
	idx, err := r.c.u32()
	if err != nil {
		return snapstream.NodeLabel{}, fmt.Errorf("node label %d: %w", r.nodesRead, err)
	}
	name, err := r.label(idx)
	if err != nil {
		return snapstream.NodeLabel{}, fmt.Errorf("node label %d: %w", r.nodesRead, err)
	}
	r.nodesRead++
	return snapstream.NodeLabel{ID: graph.NodeID(id), Label: name}, nil
}

func (r *labelsStream) ReadNodes(dst []snapstream.NodeLabel) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	if r.nodesDone {
		return 0, io.EOF
	}
	n := 0
	for n < len(dst) && r.nodesRead < r.nodes {
		rec, err := r.nodeRecord()
		if err != nil {
			return 0, r.fail(err)
		}
		dst[n] = rec
		n++
	}
	if n == 0 && len(dst) > 0 {
		r.nodesDone = true
		return 0, io.EOF
	}
	return n, nil
}

func (r *labelsStream) ReadEdges(dst []snapstream.EdgeLabel) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	if !r.edgesStarted {
		for r.nodesRead < r.nodes {
			if _, err := r.nodeRecord(); err != nil {
				return 0, r.fail(err)
			}
		}
		r.nodesDone = true
		count, err := r.c.u64()
		if err != nil {
			return 0, r.fail(fmt.Errorf("edge-label count: %w", err))
		}
		size := uint64(20)
		if r.info.PerSlot {
			size = 24
		}
		if err := r.checkCount("edge-label", count, size, 1<<40); err != nil {
			return 0, r.fail(err)
		}
		r.edges, r.edgesStarted = count, true
	}
	n := 0
	for n < len(dst) && r.edgesRead < r.edges {
		rec, err := r.edgeRecord()
		if err != nil {
			return 0, r.fail(err)
		}
		dst[n] = rec
		n++
	}
	if n == 0 && len(dst) > 0 {
		return 0, r.end()
	}
	return n, nil
}

// edgeRecord decodes the next edge-label record.
func (r *labelsStream) edgeRecord() (snapstream.EdgeLabel, error) {
	var rec snapstream.EdgeLabel
	wrap := func(err error) error { return fmt.Errorf("edge label %d: %w", r.edgesRead, err) }
	src, err := r.c.u64()
	if err != nil {
		return rec, wrap(err)
	}
	dst, err := r.c.u64()
	if err != nil {
		return rec, wrap(err)
	}
	// The slot ordinal exists only from version 2 on; it is not range-checked,
	// as ReadLabels does not check it.
	if r.info.PerSlot {
		if rec.Slot, err = r.c.u32(); err != nil {
			return rec, wrap(err)
		}
	}
	idx, err := r.c.u32()
	if err != nil {
		return rec, wrap(err)
	}
	if rec.Label, err = r.label(idx); err != nil {
		return rec, wrap(err)
	}
	rec.Src, rec.Dst = graph.NodeID(src), graph.NodeID(dst)
	r.edgesRead++
	return rec, nil
}

// tombstoneStream is the [snapstream.TombstoneReader] over tombstones.bin. It
// is used by one goroutine; it is not safe for concurrent use.
type tombstoneStream struct {
	singleStream
	count, read uint64
}

func (s *streamSource) Tombstones() (snapstream.TombstoneReader, error) {
	e, path := s.entry(TombstonesFile)
	if e == nil {
		return &tombstoneStream{singleStream: singleStream{name: TombstonesFile, err: io.EOF}}, nil
	}
	ss, err := openSingle(s.fsys, path, TombstonesFile, e, false, ErrTombstonesCorrupted)
	if err != nil {
		return nil, err
	}
	r := &tombstoneStream{singleStream: *ss}
	if err := r.header(); err != nil {
		err = r.fail(err)
		_ = r.close() // best-effort: failed open, its error preserved
		return nil, err
	}
	return r, nil
}

// header reads the magic, the format version and the declared id count.
func (r *tombstoneStream) header() error {
	magic, err := r.c.u32()
	if err != nil {
		return err
	}
	if magic != tombstonesMagic {
		return fmt.Errorf("bad magic %#x", magic)
	}
	version, err := r.c.u32()
	if err != nil {
		return err
	}
	if version != tombstonesFormatVersion {
		return fmt.Errorf("unsupported tombstones format version %d", version)
	}
	if r.count, err = r.c.u64(); err != nil {
		return err
	}
	return r.checkCount("tombstone", r.count, 8, tombstonesMaxCount)
}

func (r *tombstoneStream) Count() uint64 { return r.count }

func (r *tombstoneStream) Close() error { return r.close() }

func (r *tombstoneStream) Read(dst []graph.NodeID) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	n := 0
	for n < len(dst) && r.read < r.count {
		id, err := r.c.u64()
		if err != nil {
			return 0, r.fail(fmt.Errorf("id %d: %w", r.read, err))
		}
		dst[n] = graph.NodeID(id)
		r.read++
		n++
	}
	if n == 0 && len(dst) > 0 {
		return 0, r.end()
	}
	return n, nil
}
