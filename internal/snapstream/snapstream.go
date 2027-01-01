// Package snapstream reads the components of a published store/snapshot
// directory one record at a time, for the offline migration of a store whose
// snapshot is larger than RAM (rmp #3463).
//
// # Responsibility and boundaries
//
// This package owns the module-private contract between store/snapshot and the
// migration tool: the record types, the reader interfaces, and the route by
// which a caller opens a snapshot directory. It owns no decoding: every reader
// is implemented in store/snapshot, which registers its opener here from an
// init function, exactly as it registers the streamed restore in
// internal/snaprestore. It owns no graph either: the records are raw (ids, key
// bytes, weight bytes, string-table names); turning them into a store is the
// caller's work. Go's internal-package rule keeps the whole surface out of the
// module's public API, and store/snapshot exports nothing new for it (the
// package retires after the paged-engine switch, D16a).
//
// # Resource bounds
//
// Each reader reads its component through bounded buffers and hands records to
// a caller-supplied batch, so its memory does not grow with the component. The
// exceptions are named on each reader: the labels.bin string table (the label
// registry, schema-sized) and the variable-length bytes of the records of one
// batch (mapper keys, codec-encoded weights), which live in a per-reader arena
// reused from batch to batch. Every length and count decoded from a component
// is bounds-checked against the component's remaining bytes before it is used.
//
// # Integrity
//
// Every component is verified against the CRC32C its manifest entry records.
// Because the checksum covers the whole file, a mismatch is known only once the
// last record has been read: a reader returns [io.EOF] only after the checksum
// has matched, and otherwise an error wrapping snapshot.ErrCorrupted. A caller
// must therefore treat any error as the loss of everything read so far and
// publish nothing built from it. A decode or bounds failure is reported the
// same way, with a checksum mismatch taking precedence.
//
// # Concurrency
//
// The registration is written once during package initialisation and is
// read-only afterwards. A [Source] is immutable once opened and safe for
// concurrent use: each reader it returns opens its own file handles. A reader
// is used by one goroutine and is not safe for concurrent use.
package snapstream

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/snaprestore"
)

// Source is a published snapshot directory opened for streaming: its manifest
// has been read and verified, and its components are read on demand. A
// component absent from the manifest yields a reader that returns [io.EOF] at
// once (an empty component), except csr.bin, whose absence fails [Open].
//
// Implementations are immutable once opened and safe for concurrent use; every
// reader they return is used by one goroutine.
type Source interface {
	// Manifest returns the snapshot's manifest, a snapshot.Manifest.
	Manifest() any
	// ManifestVersion returns the manifest's version. From
	// snapshot.ManifestVersionSlotProps on, the edge records of properties.bin
	// describe only the slots that carried no stable handle when the snapshot
	// was written.
	ManifestVersion() int
	// LegacyShape reports the pre-multigraph shape the manifest declares
	// (snapshot.LegacyShape): undirected, every non-loop edge stored once per
	// direction; simple, a repeated edge between an ordered pair was a no-op.
	LegacyShape() (undirected, simple bool)
	// Has reports whether the manifest lists the component file name.
	Has(name string) bool
	// CSR opens csr.bin.
	CSR() (CSRReader, error)
	// Mapper opens mapper.bin.
	Mapper() (MapperReader, error)
	// Labels opens labels.bin. The string table is read during the call.
	Labels() (LabelsReader, error)
	// Tombstones opens tombstones.bin.
	Tombstones() (TombstoneReader, error)
	// NodeIDs reads and verifies nodeids.bin whole (256 per-shard high-water
	// marks); nil when the component is absent.
	NodeIDs() (*[graph.MapperShards]uint64, error)
	// IndexDefs reads and verifies indexdefs.bin whole and returns its
	// snapshot.IndexDefsReadback (empty when the component is absent).
	IndexDefs() (any, error)
	// Constraints reads and verifies constraints.bin whole and returns its
	// snapshot.ConstraintsReadback (empty when the component is absent).
	Constraints() (any, error)
	// StreamProperties decodes properties.bin record by record into sink, in
	// file order, then calls sink.Flush, and returns the number of records
	// decoded. A nil sink verifies without decoding values. A record whose key
	// index or value does not decode is skipped and counted under the
	// store.snapshot.ApplyProperties.unresolved metric, as the restore does.
	StreamProperties(sink snaprestore.PropertySink) (int, error)
	// StreamEdgeHandles decodes edgehandles.bin record by record into sink, in
	// file order, then calls sink.Flush. A nil sink verifies without applying.
	StreamEdgeHandles(sink snaprestore.EdgeHandleSink) error
}

// OpenFunc opens the snapshot rooted at dir, read through fsys (nil: the OS
// backend; otherwise a value implementing store/snapshot's filesystem seam). Every
// read, also a later one of the [Source], ends with ctx.
//
// The registered function is safe for concurrent use on any directories; it
// mutates no shared state.
type OpenFunc func(ctx context.Context, fsys any, dir string) (Source, error)

// open is the registered opener. Written once by [Register] during package
// initialisation; read-only afterwards.
var open OpenFunc

// Register installs the store/snapshot opener. store/snapshot calls it once,
// from an init function. A second registration is a programming error and
// panics. Register is not safe for concurrent use; it is meant for package
// initialisation only.
func Register(o OpenFunc) {
	if open != nil {
		panic("snapstream: Register called twice")
	}
	open = o
}

// mustRegistered panics when store/snapshot has not registered: with
// store/snapshot linked in, its init has always run before any caller.
func mustRegistered() {
	if open == nil {
		panic("snapstream: store/snapshot has not registered")
	}
}

// Open opens the snapshot rooted at dir on the OS filesystem. The directory
// must stay unchanged until every reader of the returned [Source] has been
// closed. The caller must link store/snapshot (importing it registers the
// opener).
func Open(dir string) (Source, error) { return OpenCtx(context.Background(), dir) }

// OpenCtx is [Open] with a context for everything that is read, now and by the
// readers of the [Source]. A read that ctx has cut can be reported as damage of
// the component: a caller that gets an error looks at ctx first.
func OpenCtx(ctx context.Context, dir string) (Source, error) {
	mustRegistered()
	return open(ctx, nil, dir)
}

// OpenFS is [Open] reading through fsys, which must implement store/snapshot's
// filesystem seam; a test may pass an in-memory disk adapter.
func OpenFS(fsys any, dir string) (Source, error) {
	mustRegistered()
	return open(context.Background(), fsys, dir)
}

// WeightLayout is how csr.bin stores edge weights.
type WeightLayout uint8

const (
	// WeightsNone means that the snapshot carries no weights; every [CSREdge.Weight] is
	// empty.
	WeightsNone WeightLayout = iota
	// WeightsDense means that every weight is [CSRInfo.WeightWidth] little-endian bytes,
	// the native encoding of a fixed-width primitive weight type.
	WeightsDense
	// WeightsCodec means that every weight is the variable-length output of the store's
	// weight codec.
	WeightsCodec
)

// CSRInfo is the header of csr.bin. It is a plain value: safe to copy and to
// read concurrently.
type CSRInfo struct {
	// Sources is the number of source slots: the vertex-offsets array length
	// minus one (0 for an empty CSR). Source slot i is NodeID i.
	Sources uint64
	// Edges is the length of the edge column.
	Edges uint64
	// Layout is the weights layout; WeightWidth is the dense width in bytes.
	Layout      WeightLayout
	WeightWidth uint8
	// HasHandles reports whether the file carries the stable-handle column.
	// Without it every [CSREdge.Handle] is 0; a legacy undirected snapshot's
	// mirror handles are not reconstructed.
	HasHandles bool
}

// CSREdge is one edge slot of csr.bin.
type CSREdge struct {
	// Src is the source slot's NodeID, Dst the edge column entry.
	Src, Dst graph.NodeID
	// Handle is the stable edge handle (the relationship id), 0 when absent.
	Handle uint64
	// Slot is the edge's index in the edge column.
	Slot uint64
	// Weight is the encoded weight, per [CSRInfo.Layout]. It aliases the
	// reader's storage and is valid until the next Read or Close.
	Weight []byte
}

// CSRReader streams the edges of csr.bin in source-slot order and, within a
// source, in edge-column order. Edge slots outside every source's offset range
// are not returned (the restore ignores them) but are still checksummed.
//
// A CSRReader is used by one goroutine; it is not safe for concurrent use.
type CSRReader interface {
	// Info returns the header.
	Info() CSRInfo
	// Read fills dst with the next edges and returns how many it wrote. It
	// returns 0 and [io.EOF] once every edge has been returned and the file's
	// CRC32C has matched; any other error wraps snapshot.ErrCorrupted (or is an
	// I/O error) and is returned again by every later call.
	Read(dst []CSREdge) (int, error)
	// Close releases the file handles. It does not verify the checksum.
	Close() error
}

// MapperInfo is the header of mapper.bin. It is a plain value: safe to copy and
// to read concurrently.
type MapperInfo struct {
	// Version is the mapper.bin format version: 1 for raw UTF-8 string keys,
	// 2 for keys encoded by the store's key codec.
	Version uint16
	// Pairs is the declared record count.
	Pairs uint64
}

// MapperRecord is one (NodeID, natural key) record of mapper.bin.
type MapperRecord struct {
	ID graph.NodeID
	// Key is the key's bytes (per [MapperInfo.Version]). It aliases the
	// reader's storage and is valid until the next Read or Close.
	Key []byte
}

// MapperReader streams the records of mapper.bin in file order (the mapper's
// shard-major walk order).
//
// A MapperReader is used by one goroutine; it is not safe for concurrent use.
type MapperReader interface {
	// Info returns the header.
	Info() MapperInfo
	// Read fills dst; its end-of-stream and error contract is
	// [CSRReader.Read]'s.
	Read(dst []MapperRecord) (int, error)
	// Close releases the file handle. It does not verify the checksum.
	Close() error
}

// EdgeLabelSlotOverflow is the [EdgeLabel.Slot] value marking a type held in
// the pair's overflow list rather than in one slot's label column (the value of
// snapshot.EdgeLabelSlotOverflow).
const EdgeLabelSlotOverflow uint32 = ^uint32(0)

// LabelsInfo is the header and string table of labels.bin. It is a plain value:
// safe to copy and to read concurrently; Strings must not be modified.
type LabelsInfo struct {
	// Version is the labels.bin format version.
	Version uint32
	// PerSlot reports a file whose edge records name one slot each (version 2
	// on); in an older file every edge record names the whole pair and
	// [EdgeLabel.Slot] is 0.
	PerSlot bool
	// Strings is the string table in label-registry interning order.
	Strings []string
}

// NodeLabel is one (node, label) record of labels.bin. A node's label set is
// the labels of all its records.
type NodeLabel struct {
	ID    graph.NodeID
	Label string
}

// EdgeLabel is one relationship-type record of labels.bin.
type EdgeLabel struct {
	Src, Dst graph.NodeID
	// Slot is the canonical slot ordinal within the (Src, Dst) pair, or
	// [EdgeLabelSlotOverflow]; meaningless when [LabelsInfo.PerSlot] is false.
	Slot  uint32
	Label string
}

// LabelsReader streams the node-label records, then the edge-label records, of
// labels.bin. It holds the string table, which is schema-sized.
//
// A LabelsReader is used by one goroutine; it is not safe for concurrent use.
type LabelsReader interface {
	// Info returns the header and string table.
	Info() LabelsInfo
	// ReadNodes fills dst with the next node-label records. It returns 0 and
	// [io.EOF] at the end of the node section (the checksum is verified by
	// ReadEdges, at the end of the file).
	ReadNodes(dst []NodeLabel) (int, error)
	// ReadEdges fills dst with the next edge-label records, first skipping any
	// node record ReadNodes has not returned. Its end-of-stream and error
	// contract is [CSRReader.Read]'s.
	ReadEdges(dst []EdgeLabel) (int, error)
	// Close releases the file handle. It does not verify the checksum.
	Close() error
}

// TombstoneReader streams the tombstoned NodeIDs of tombstones.bin.
//
// A TombstoneReader is used by one goroutine; it is not safe for concurrent
// use.
type TombstoneReader interface {
	// Count returns the declared number of ids.
	Count() uint64
	// Read fills dst; its end-of-stream and error contract is
	// [CSRReader.Read]'s.
	Read(dst []graph.NodeID) (int, error)
	// Close releases the file handle. It does not verify the checksum.
	Close() error
}
