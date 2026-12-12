package csrfile

// export.go — streaming csrfile export from a paged-store snapshot (sprint 382
// task 3468, catalogue need N85; docs/research/sprint-382/phase2-gap-analysis.md
// §4.3, §15). R1 keeps csrfile only as the read-only analytic export tier; this
// is the path that produces it from the paged store without an in-RAM CSR.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// ErrInvalidExport reports a [StoreExport] that cannot describe an export: a
// nil export or kernel, or a weight encoding that is invalid or disagrees with
// the kernel's weight copy.
var ErrInvalidExport = errors.New("csrfile: invalid store export")

// exportBufBytes is the export's staging buffer: every section is assembled
// in it and written to the publish tee one buffer at a time. It is the
// export's only byte buffer and does not depend on the graph's size.
const exportBufBytes = 256 << 10

// exportWeightChunk is the number of decoded weights the export holds before
// writing them out; with W at most 8 bytes it bounds that buffer to 32 KiB.
const exportWeightChunk = 4096

// WeightDecoder decodes one stored relationship weight into W. Decode reads a
// value from the head of buf and returns it with the unread tail; the export
// requires the tail to be empty. txn.WeightCodec[W] satisfies it.
//
// The export calls Decode from its own goroutine only; an implementation used
// by concurrent exports must be safe for concurrent use, as the stateless
// built-in codecs are.
type WeightDecoder[W any] interface {
	Decode(buf []byte) (value W, rest []byte, err error)
}

// StoreExport describes one export of a paged-store snapshot to a csrfile:
// the read side of the store, the snapshot, how weights are decoded and which
// nodes and relationships are exported.
//
// A StoreExport is a plain value read by [ExportFromStore] and never retained
// or modified by it; it may be shared by concurrent exports as long as no
// goroutine mutates it (or the slices it holds) while they run.
type StoreExport[W any] struct {
	// Kernel is the read side of the store.
	Kernel *kernel.Kernel
	// Snapshot is the snapshot every pass reads at. The caller pins it for
	// the whole export (it keeps the snapshot registered so the undo history
	// it reads is retained); a snapshot revoked by undo retention surfaces as
	// the cursors' error.
	Snapshot mvcc.Snapshot
	// Weights is the store's relationship weight encoding
	// (record.RelStore.Weight). Its Copy flag must equal the kernel's
	// WeightCopy.
	Weights pagefile.WeightEncoding
	// Decoder decodes the stored weights into W. It is required when the
	// store is weighted and W is not struct{}; it is not used otherwise.
	Decoder WeightDecoder[W]
	// Labels, when non-empty, exports only the nodes carrying at least one of
	// these label token ids; the other nodes keep their vertex slot with no
	// edges.
	Labels []uint32
	// Types, when non-empty, exports only the relationships of these type
	// token ids.
	Types []uint32
}

// ExportFromStore writes the directed out-adjacency of x.Snapshot to a csrfile
// at path and returns the published header.
//
// # Content
//
// The file is the one [WriteToFile] writes for a CSR[W] holding, for every
// node id of the snapshot, its exported outgoing relationships:
//
//   - NVertices is the visible node-id space plus one: the largest node id
//     visible at the snapshot, plus two (one for an empty snapshot). Ids the
//     snapshot does not see, and nodes the label filter drops, have degree 0.
//   - A relationship is exported when its type passes x.Types and both of its
//     endpoints pass x.Labels. Each node's edges come in the kernel's
//     traversal order for record.Outgoing (type ascending, then outgoing
//     before self-loop, then neighbour id, then relationship id); a self-loop
//     appears once.
//   - The weight kind is [WeightAbsent] for a weightless store, for W =
//     struct{}, and when no relationship is exported (as WriteToFile
//     downgrades a CSR without weights); otherwise it is W's kind, and each
//     weight is the stored weight decoded by x.Decoder. An unsupported W, or a
//     weighted store without a decoder, returns an error wrapping
//     [ErrUnknownWeightKind] before any file is created.
//
// # Snapshot and passes
//
// The export reads the store in up to four streaming passes at the one
// snapshot x.Snapshot — count, vertex offsets, edges, weights (the last only
// for a weighted file) — through the kernel's cursors, whose node scans read
// through a BulkRead ring. The file therefore reflects exactly that snapshot.
// Passes that disagree, which a stable snapshot cannot produce, return an
// error wrapping record.ErrCorrupt and publish nothing.
//
// # Resources
//
// Memory is O(1) in the graph's size: a 256 KiB staging buffer, a 4 096-value
// weight buffer, the publish path's 1 MiB write buffer and the pooled kernel
// cursors. Nothing is sized by the number of vertices or edges. The cost is
// I/O: every pass re-reads the snapshot's nodes and outgoing adjacency; a label
// filter adds one node read per relationship examined; a weighted store
// without the D18 weight copy adds one relationship read per exported edge in
// the weights pass. ctx is honoured by the cursors at every page and by the
// writer at every staging buffer.
//
// # Publication
//
// Publication is [WriteToFile]'s, with its error contract: the file is
// written to path + ".tmp" with mode 0600, fsync'd, renamed onto path and the
// parent directory fsync'd. Any error other than one wrapping
// [ErrPublishedNotDurable] means nothing was published and the temp file was
// removed. Section counts with no on-disk representation return an error
// wrapping [ErrNotRepresentable].
//
// # Concurrency
//
// ExportFromStore is safe for concurrent use: each call owns its cursors and
// buffers, and the kernel is safe for concurrent readers. It does not
// coordinate concurrent exports to the same path, which race on path + ".tmp"
// exactly as concurrent WriteToFile calls do. It spawns no goroutine.
func ExportFromStore[W any](ctx context.Context, path string, x *StoreExport[W]) (Header, error) {
	return exportFromStore(ctx, osFS{}, path, x)
}

// exportFromStore is [ExportFromStore] over the filesystem seam fsys.
func exportFromStore[W any](ctx context.Context, fsys fs, path string, x *StoreExport[W]) (h Header, err error) {
	defer metrics.Time(metricExport).Stop()
	defer func() {
		if err != nil {
			metrics.IncCounter(metricExportErrors, 1)
		}
	}()
	switch {
	case x == nil || x.Kernel == nil:
		return Header{}, fmt.Errorf("%w: nil export or kernel", ErrInvalidExport)
	case !x.Weights.Valid():
		return Header{}, fmt.Errorf("%w: weight encoding %+v", ErrInvalidExport, x.Weights)
	case x.Weights.Copy != x.Kernel.WeightCopy():
		return Header{}, fmt.Errorf("%w: weight copy %t, kernel weight copy %t",
			ErrInvalidExport, x.Weights.Copy, x.Kernel.WeightCopy())
	}
	kind, err := exportWeightKind(x)
	if err != nil {
		notePublishFailure(stepWeightKind)
		return Header{}, err
	}

	e := newStoreExporter(ctx, x)
	defer e.close()

	idSpace, nEdges, err := e.count()
	if err != nil {
		return Header{}, err
	}
	if nEdges == 0 {
		kind = WeightAbsent
	}
	header, total, err := layoutForWrite(idSpace+1, nEdges, kind)
	if err != nil {
		notePublishFailure(stepLayout)
		return Header{}, err
	}
	if err := publishFile(fsys, path, total, func(w io.Writer, _ hash.Hash32) error {
		return e.writeBody(w, header, idSpace)
	}); err != nil {
		return Header{}, err
	}
	return header, nil
}

// exportWeightKind returns the weight kind an export of x writes when it
// exports at least one relationship.
func exportWeightKind[W any](x *StoreExport[W]) (WeightKind, error) {
	if x.Weights.Kind == pagefile.WeightNone {
		return WeightAbsent, nil
	}
	kind, err := weightKindOf[W]()
	if err != nil || kind == WeightAbsent {
		return kind, err
	}
	if x.Decoder == nil {
		return WeightAbsent, fmt.Errorf("%w: store weights (%s) have no decoder into %T",
			ErrUnknownWeightKind, x.Weights.Kind, *new(W))
	}
	return kind, nil
}

// storeExporter runs the passes of one export. It is owned by the exporting
// goroutine.
type storeExporter[W any] struct {
	//nolint:containedctx // the context of the one export it runs, honoured by every pass
	ctx  context.Context
	x    *StoreExport[W]
	snap mvcc.Snapshot

	nodes   *kernel.NodeCursor         // the pass's node scan
	targets *kernel.NodeCursor         // label checks of relationship targets
	trav    *kernel.RelTraversalCursor // outgoing adjacency of the scanned node
	rels    *kernel.RelCursor          // weights not copied into adjacency; opened on demand

	src  uint64
	word [8]byte
}

// newStoreExporter takes the cursors of an export of x.
func newStoreExporter[W any](ctx context.Context, x *StoreExport[W]) *storeExporter[W] {
	e := &storeExporter[W]{
		ctx:   ctx,
		x:     x,
		snap:  x.Snapshot,
		nodes: x.Kernel.NodeCursor(),
		trav:  x.Kernel.RelTraversalCursor(),
	}
	if len(x.Labels) > 0 {
		e.targets = x.Kernel.NodeCursor()
	}
	return e
}

// close returns the cursors to the kernel's pools.
func (e *storeExporter[W]) close() {
	e.nodes.Close()
	e.trav.Close()
	if e.targets != nil {
		e.targets.Close()
	}
	if e.rels != nil {
		e.rels.Close()
	}
}

// kept reports whether the node c is positioned on passes the label filter.
func (e *storeExporter[W]) kept(c *kernel.NodeCursor) (bool, error) {
	if len(e.x.Labels) == 0 {
		return true, nil
	}
	for _, l := range e.x.Labels {
		has, err := c.HasLabel(l)
		if err != nil || has {
			return has, err
		}
	}
	return false, nil
}

// beginNode starts the outgoing relationships of the scanned node, which the
// label filter kept.
func (e *storeExporter[W]) beginNode(id uint64) {
	e.src = id
	e.trav.Init(e.ctx, e.snap, id, record.Outgoing, e.x.Types)
}

// nextEdge advances to the next exported relationship of the current node and
// reports whether there is one.
func (e *storeExporter[W]) nextEdge() (bool, error) {
	for e.trav.Next() {
		ok, err := e.targetKept(e.trav.Target())
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, e.trav.Err()
}

// targetKept reports whether relationship target t passes the label filter.
// A target the snapshot does not see while an adjacency entry it sees names
// it is corruption.
func (e *storeExporter[W]) targetKept(t uint64) (bool, error) {
	if e.targets == nil || t == e.src {
		return true, nil
	}
	found, err := e.targets.Single(e.ctx, e.snap, t)
	if err != nil {
		return false, err
	}
	if !found {
		return false, fmt.Errorf("%w: node %d has a relationship to node %d, absent at the snapshot",
			record.ErrCorrupt, e.src, t)
	}
	return e.kept(e.targets)
}

// degree returns the number of exported relationships of the scanned node.
func (e *storeExporter[W]) degree(id uint64) (uint64, error) {
	kept, err := e.kept(e.nodes)
	if err != nil || !kept {
		return 0, err
	}
	e.beginNode(id)
	var n uint64
	for {
		ok, err := e.nextEdge()
		if err != nil {
			return 0, err
		}
		if !ok {
			return n, nil
		}
		n++
	}
}

// count is pass 1: it returns the visible node-id space (largest visible id
// plus one, 0 for none) and the number of exported relationships.
func (e *storeExporter[W]) count() (idSpace, nEdges uint64, err error) {
	e.nodes.Scan(e.ctx, e.snap, 0, 0)
	for e.nodes.Next() {
		id := e.nodes.ID()
		idSpace = id + 1
		d, err := e.degree(id)
		if err != nil {
			return 0, 0, err
		}
		nEdges += d
	}
	if err := e.nodes.Err(); err != nil {
		return 0, 0, err
	}
	return idSpace, nEdges, nil
}

// writeBody writes everything before the CRC trailer: header, vertex
// offsets (pass 2), edges (pass 3) and weights (pass 4).
func (e *storeExporter[W]) writeBody(w io.Writer, h Header, idSpace uint64) error {
	sw := &sectionWriter{ctx: e.ctx, w: w, buf: make([]byte, 0, exportBufBytes)}
	if err := sw.bytes(EncodeHeader(h)); err != nil {
		return err
	}
	if err := sw.padTo(h.VerticesOffset); err != nil {
		return err
	}
	if err := e.writeOffsets(sw, idSpace, h.NEdges); err != nil {
		return err
	}
	if err := sw.padTo(h.EdgesOffset); err != nil {
		return err
	}
	if err := e.writeEdges(sw, idSpace, h.NEdges); err != nil {
		return err
	}
	if h.Weight != WeightAbsent {
		if err := sw.padTo(h.WeightsOffset); err != nil {
			return err
		}
		if err := e.writeWeights(sw, idSpace, h.NEdges, h.Weight.Size()); err != nil {
			return err
		}
	}
	if err := sw.padTo(h.TailCRCOffset); err != nil {
		return err
	}
	return sw.flush()
}

// scanTo starts the node scan of a pass over the ids [0, idSpace) and
// reports whether there is anything to scan. An empty id space is not
// scanned: the kernel reads a zero upper bound as no bound.
func (e *storeExporter[W]) scanTo(idSpace uint64) bool {
	if idSpace == 0 {
		return false
	}
	e.nodes.Scan(e.ctx, e.snap, 0, idSpace)
	return true
}

// errPassMismatch reports passes over one snapshot that disagree.
func errPassMismatch(what string, got, want uint64) error {
	return fmt.Errorf("%w: csrfile export: %s %d, counted %d at the same snapshot", record.ErrCorrupt, what, got, want)
}

// writeOffsets is pass 2: the idSpace+1 vertex offsets, each node's degree
// recomputed from its cursor.
func (e *storeExporter[W]) writeOffsets(sw *sectionWriter, idSpace, nEdges uint64) error {
	var next, running uint64
	scanning := e.scanTo(idSpace)
	for scanning && e.nodes.Next() {
		id := e.nodes.ID()
		for ; next <= id; next++ {
			if err := sw.u64(running); err != nil {
				return err
			}
		}
		d, err := e.degree(id)
		if err != nil {
			return err
		}
		running += d
		if running > nEdges {
			return errPassMismatch("offsets reach", running, nEdges)
		}
	}
	if err := e.nodes.Err(); err != nil {
		return err
	}
	for ; next <= idSpace; next++ {
		if err := sw.u64(running); err != nil {
			return err
		}
	}
	if running != nEdges {
		return errPassMismatch("offsets total", running, nEdges)
	}
	return nil
}

// writeEdges is pass 3: the target of every exported relationship, in node-id
// order.
func (e *storeExporter[W]) writeEdges(sw *sectionWriter, idSpace, nEdges uint64) error {
	var n uint64
	scanning := e.scanTo(idSpace)
	for scanning && e.nodes.Next() {
		kept, err := e.kept(e.nodes)
		if err != nil {
			return err
		}
		if !kept {
			continue
		}
		e.beginNode(e.nodes.ID())
		for {
			ok, err := e.nextEdge()
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			n++
			if n > nEdges {
				return errPassMismatch("edges reach", n, nEdges)
			}
			if err := sw.u64(e.trav.Target()); err != nil {
				return err
			}
		}
	}
	if err := e.nodes.Err(); err != nil {
		return err
	}
	if n != nEdges {
		return errPassMismatch("edges total", n, nEdges)
	}
	return nil
}

// writeWeights is pass 4: the decoded weight of every exported relationship,
// in the edges' order, as size-byte little-endian values of W.
func (e *storeExporter[W]) writeWeights(sw *sectionWriter, idSpace, nEdges uint64, size int) error {
	buf := make([]W, 0, exportWeightChunk)
	var n uint64
	scanning := e.scanTo(idSpace)
	for scanning && e.nodes.Next() {
		kept, err := e.kept(e.nodes)
		if err != nil {
			return err
		}
		if !kept {
			continue
		}
		e.beginNode(e.nodes.ID())
		for {
			ok, err := e.nextEdge()
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			n++
			if n > nEdges {
				return errPassMismatch("weights reach", n, nEdges)
			}
			v, err := e.weight()
			if err != nil {
				return err
			}
			buf = append(buf, v)
			if len(buf) == cap(buf) {
				if err := sw.bytes(weightsAsBytes(buf, size)); err != nil {
					return err
				}
				buf = buf[:0]
			}
		}
	}
	if err := e.nodes.Err(); err != nil {
		return err
	}
	if n != nEdges {
		return errPassMismatch("weights total", n, nEdges)
	}
	return sw.bytes(weightsAsBytes(buf, size))
}

// weight returns the decoded weight of the current relationship: from its
// adjacency entry under the D18 weight copy, otherwise from its record.
func (e *storeExporter[W]) weight() (W, error) {
	var zero W
	var enc []byte
	if word, ok := e.trav.Weight(); ok {
		// The copy exists only for fixed encodings of at most 8 bytes; the
		// word is that encoding zero-padded to 8 bytes, little-endian.
		binary.LittleEndian.PutUint64(e.word[:], word)
		enc = e.word[:e.x.Weights.Width]
	} else {
		if e.rels == nil {
			e.rels = e.x.Kernel.RelCursor()
		}
		found, err := e.rels.Single(e.ctx, e.snap, e.trav.RelID())
		if err != nil {
			return zero, err
		}
		if !found {
			return zero, fmt.Errorf("%w: adjacency entry of node %d names relationship %d, absent at the snapshot",
				record.ErrCorrupt, e.src, e.trav.RelID())
		}
		enc = e.rels.Weight()
		if e.x.Weights.Kind == pagefile.WeightFixed && len(enc) != int(e.x.Weights.Width) {
			return zero, fmt.Errorf("%w: relationship %d weight of %d bytes, fixed width %d",
				record.ErrCorrupt, e.trav.RelID(), len(enc), e.x.Weights.Width)
		}
	}
	v, rest, err := e.x.Decoder.Decode(enc)
	if err != nil {
		return zero, fmt.Errorf("csrfile: decode weight of relationship %d: %w", e.trav.RelID(), err)
	}
	if len(rest) != 0 {
		return zero, fmt.Errorf("%w: relationship %d weight leaves %d undecoded bytes",
			record.ErrCorrupt, e.trav.RelID(), len(rest))
	}
	return v, nil
}

// sectionWriter stages the export's output in one fixed buffer and writes it
// to w a buffer at a time, tracking the file offset it has reached. It checks
// ctx at every write-out. It is owned by the exporting goroutine.
type sectionWriter struct {
	//nolint:containedctx // the export's context, checked at every write-out
	ctx context.Context
	w   io.Writer
	buf []byte
	off uint64 // file offset of the next byte staged
}

// flush writes the staged bytes to w.
func (s *sectionWriter) flush() error {
	if len(s.buf) == 0 {
		return nil
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	_, err := s.w.Write(s.buf)
	s.buf = s.buf[:0]
	return err
}

// u64 stages v little-endian.
func (s *sectionWriter) u64(v uint64) error {
	if cap(s.buf)-len(s.buf) < 8 {
		if err := s.flush(); err != nil {
			return err
		}
	}
	s.buf = binary.LittleEndian.AppendUint64(s.buf, v)
	s.off += 8
	return nil
}

// bytes stages b.
func (s *sectionWriter) bytes(b []byte) error {
	for len(b) > 0 {
		if len(s.buf) == cap(s.buf) {
			if err := s.flush(); err != nil {
				return err
			}
		}
		n := copy(s.buf[len(s.buf):cap(s.buf)], b)
		s.buf = s.buf[:len(s.buf)+n]
		s.off += uint64(n) //nolint:gosec // G115: n is copy's result, never negative
		b = b[n:]
	}
	return nil
}

// padTo stages zero bytes up to file offset off. Sections are padded to
// [Alignment], so a gap is shorter than it; an offset already passed or a
// wider gap is an internal layout error.
func (s *sectionWriter) padTo(off uint64) error {
	if off < s.off || off-s.off >= Alignment {
		return fmt.Errorf("csrfile: export at offset %d cannot pad to section offset %d", s.off, off)
	}
	var zeros [Alignment]byte
	return s.bytes(zeros[:off-s.off])
}
