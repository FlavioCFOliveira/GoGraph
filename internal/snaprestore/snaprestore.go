// Package snaprestore lets store/recovery reach the streamed snapshot restore
// of store/snapshot without it being part of the module's public API (rmp
// #3134).
//
// # Why this package exists
//
// store/snapshot streams properties.bin and edgehandles.bin into a graph one
// record at a time instead of decoding them whole into its LoadedSnapshot.
// store/recovery, another package, drives that restore during an open, but the
// entry points are load-path primitives, not operations the module offers its
// users, so store/snapshot does not export them. Go's internal-package rule
// makes this package importable only from inside the GoGraph module, so it can
// carry them between the two packages without widening the public API. The
// same reasoning motivates internal/lpgrestore.
//
// # Mechanism
//
// store/snapshot registers four functions once, from an init function: a
// loader that leaves the two components on disk, the parse half of the
// published-snapshot verification, and one streaming function per component.
// The loader and the verification take the snapshot filesystem as an any: nil
// selects the OS, and the simulator passes its in-memory disk adapter, which
// implements store/snapshot's filesystem seam (rmp #3139, #3140). They are not generic, because a function value cannot be,
// and this package cannot import store/snapshot (store/snapshot imports it), so
// the loaded snapshot travels as an any: the loader returns a
// snapshot.LoadedSnapshot, and each streaming function takes a
// *snapshot.LoadedSnapshot.
//
// The graph is generic, so the graph side lives here instead: each streaming
// function decodes records and hands them to a sink interface ([PropertySink],
// [EdgeHandleSink]) that [PropertyApplier] and [EdgeHandleApplier] implement
// for any *lpg.Graph. store/snapshot's own exported appliers
// (ApplyPropertiesToGraph, ApplyEdgeHandlesToGraph) use the same appliers, so a
// streamed and a materialised restore make the same calls on the graph.
//
// # Concurrency
//
// The registrations are written once during package initialisation, before any
// goroutine of the program can call an entry point, and are read-only
// afterwards. A restore, and each applier, is used by one goroutine on a graph
// nothing else can reach yet; neither is safe for concurrent use.
package snaprestore

import (
	"errors"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ErrOpen marks a failure to open a snapshot component a streamed restore or
// verification reads (rmp #3143 F5). store/snapshot wraps the open error in it;
// store/recovery reports such a failure as a snapshot-open failure, as it
// reports the loader's own open errors. The underlying error stays in the chain
// (for example fs.ErrNotExist for a missing file).
var ErrOpen = errors.New("snaprestore: open snapshot component")

// PropertySink receives the decoded records of properties.bin in file order.
// Flush is called once after the last record.
//
// Implementations are used by one goroutine restoring one unpublished graph;
// the interface promises no safety for concurrent use.
type PropertySink interface {
	// NodeProperty applies v under key to the node id. The error is the
	// graph's refusal of the write.
	NodeProperty(id graph.NodeID, key string, v lpg.PropertyValue) error
	// EdgeProperty applies v under key to the directed edge (src, dst).
	EdgeProperty(src, dst graph.NodeID, key string, v lpg.PropertyValue)
	// Flush applies whatever the sink still buffers.
	Flush()
}

// EdgeHandleSink receives the decoded records of edgehandles.bin in file
// order. labels and props are valid only for the duration of the call.
//
// Implementations are used by one goroutine restoring one unpublished graph;
// the interface promises no safety for concurrent use.
type EdgeHandleSink interface {
	// EdgeHandle applies one record. The error is the graph's refusal of it.
	EdgeHandle(src, dst graph.NodeID, handle uint64, labels []string, props []lpgrestore.EdgeHandleProperty[lpg.PropertyValue]) error
	// Flush applies whatever the sink still buffers. It is called once after the
	// last record; the error is the graph's refusal of the buffered records.
	Flush() error
}

// LoadFunc loads the snapshot rooted at dir, read through fsys (nil: the OS),
// and returns a snapshot.LoadedSnapshot that leaves properties.bin and
// edgehandles.bin on disk.
//
// The registered function is safe for concurrent use on distinct snapshot
// directories; it does not mutate shared state.
type LoadFunc func(fsys any, dir string) (any, error)

// VerifyFunc runs the parse half of snapshot.VerifySnapshotReadable on the
// snapshot rooted at dir, read through fsys (nil: the OS), and returns its
// snapshot.MapperReadback for the decode half.
//
// The registered function is safe for concurrent use with readers of dir; it
// does not mutate shared state.
type VerifyFunc func(fsys any, dir string) (any, error)

// PropertiesFunc streams the properties of ls, a *snapshot.LoadedSnapshot, into
// sink and returns the number of records it decoded.
//
// The registered function is not safe for concurrent use on one ls or sink:
// one goroutine restores one unpublished graph.
type PropertiesFunc func(ls any, sink PropertySink) (int, error)

// EdgeHandlesFunc streams the per-handle edge metadata of ls, a
// *snapshot.LoadedSnapshot, into sink.
//
// The registered function is not safe for concurrent use on one ls or sink:
// one goroutine restores one unpublished graph.
type EdgeHandlesFunc func(ls any, sink EdgeHandleSink) error

// The registered functions. Written once by [Register] during package
// initialisation; read-only afterwards.
var (
	load        LoadFunc
	verify      VerifyFunc
	properties  PropertiesFunc
	edgeHandles EdgeHandlesFunc
)

// Register installs the store/snapshot implementations. store/snapshot calls it
// once, from an init function. A second registration is a programming error
// and panics. Register is not safe for concurrent use; it is meant for package
// initialisation only.
func Register(l LoadFunc, v VerifyFunc, p PropertiesFunc, e EdgeHandlesFunc) {
	if load != nil {
		panic("snaprestore: Register called twice")
	}
	load, verify, properties, edgeHandles = l, v, p, e
}

// mustRegistered panics when store/snapshot has not registered: with
// store/snapshot linked in, its init has always run before any caller.
func mustRegistered() {
	if load == nil {
		panic("snaprestore: store/snapshot has not registered")
	}
}

// Load verifies and loads the snapshot rooted at dir, every component except
// properties.bin and edgehandles.bin, which stay on disk for
// [RestoreProperties] and [RestoreEdgeHandles]. The result is a
// snapshot.LoadedSnapshot; its Properties and EdgeHandles are empty. The
// snapshot directory must stay unchanged until both restores have returned.
func Load(dir string) (any, error) {
	mustRegistered()
	return load(nil, dir)
}

// LoadFS is [Load] reading through fsys, which must implement store/snapshot's
// filesystem seam; the simulator passes its in-memory disk adapter. The
// streamed components keep reading through fsys when [RestoreProperties] and
// [RestoreEdgeHandles] stream them.
func LoadFS(fsys any, dir string) (any, error) {
	mustRegistered()
	return load(fsys, dir)
}

// VerifyFS runs the parse half of snapshot.VerifySnapshotReadable on the
// snapshot rooted at dir, reading through fsys as [LoadFS] does: every
// component is parsed and checksummed, properties.bin and edgehandles.bin
// streamed without being decoded whole, and a legacy shape refused. It returns
// the snapshot.MapperReadback, for the caller to run
// snapshot.VerifyMapperDecodable with its codec.
func VerifyFS(fsys any, dir string) (any, error) {
	mustRegistered()
	return verify(fsys, dir)
}

// PropertyRestoreOptions selects how [RestoreProperties] applies edge records.
// The zero value is the rule of a snapshot written before rmp #3138.
//
// It is a plain value: safe to copy and to read concurrently.
type PropertyRestoreOptions struct {
	// ObserveEdge, when non-nil, is called with every edge property record the
	// restore applies, before it is applied, with the record's resolved node
	// ids. A record whose endpoints do not resolve or whose edge is absent is
	// not observed.
	ObserveEdge func(src, dst graph.NodeID, key string, v lpg.PropertyValue)
	// MintedAbove is the largest stable handle of the restored image's csr.bin;
	// see [lpgrestore.SlotTarget.MintedAbove].
	MintedAbove uint64
	// HandlelessEdges restricts each edge record to the slots of its pair that
	// carried no stable handle when the snapshot was written (handle 0, or a
	// handle above MintedAbove): the rule of a version-6 snapshot (rmp #3138),
	// whose properties.bin holds edge records for those slots alone. False is
	// the v1 rule: every slot of the pair.
	HandlelessEdges bool
}

// EdgeHandleRestoreOptions selects what [RestoreEdgeHandles] reports.
//
// It is a plain value: safe to copy and to read concurrently.
type EdgeHandleRestoreOptions struct {
	// ObserveHandle, when non-nil, is called with every record that carries a
	// relationship type or a property, before its property set joins a run:
	// the record bit the replay of a legacy history seeds (rmp #3138).
	ObserveHandle func(src, dst graph.NodeID, handle uint64)
	// CountMixedPairs counts the pairs that mix slots a record names with slots
	// none names (condition C4 of the design, rmp #3138).
	CountMixedPairs bool
}

// EdgeHandleRestoreStats is what [RestoreEdgeHandles] counted.
//
// It is a plain value: safe to copy and to read concurrently.
type EdgeHandleRestoreStats struct {
	// SlotMissing is the number of records whose handle named no slot of their
	// source towards their destination; each changed nothing.
	SlotMissing int
	// MixedPairs is the number of pairs holding both a slot a record named and
	// a slot none named, when [EdgeHandleRestoreOptions.CountMixedPairs] was
	// set, else 0.
	MixedPairs int
}

// RestoreProperties applies the properties of ls, a *snapshot.LoadedSnapshot
// returned by [Load] or by snapshot.LoadSnapshotFull, to g, with the edge rule
// opts selects, and returns the number of records decoded, unresolved ones
// included. For a snapshot from [Load] it streams properties.bin, verifying its
// CRC32C over the whole file.
//
// An error wrapping snapshot.ErrCorrupted is returned after records have been
// applied: g must then be discarded, never returned to a caller or published.
func RestoreProperties[N comparable, W any](g *lpg.Graph[N, W], ls any, opts PropertyRestoreOptions) (int, error) {
	mustRegistered()
	return properties(ls, NewPropertyApplierWith(g, opts))
}

// RestoreEdgeHandles applies the per-handle edge metadata of ls, a
// *snapshot.LoadedSnapshot, to g, streaming edgehandles.bin for a snapshot from
// [Load], and returns what opts asked it to count. After any error g must be
// discarded, as for [RestoreProperties].
func RestoreEdgeHandles[N comparable, W any](g *lpg.Graph[N, W], ls any, opts EdgeHandleRestoreOptions) (EdgeHandleRestoreStats, error) {
	mustRegistered()
	a := NewEdgeHandleApplierWith(g, opts)
	err := edgeHandles(ls, a)
	return a.Stats(), err
}

// PropertyApplier is the [PropertySink] that writes properties.bin records to a
// graph. It is used by one goroutine restoring one unpublished graph; it is not
// safe for concurrent use.
type PropertyApplier[N comparable, W any] struct {
	g *lpg.Graph[N, W]
	// Edge properties are applied one source node at a time (rmp #3130). The
	// writer emits every record of a source contiguously, so consecutive
	// records with the same source form a run, and the run is handed whole to
	// lpg's bulk restore through [lpgrestore.RestoreEdgeProperties]: it rebuilds
	// the source's columnar block once instead of once per record, which copied
	// the block O(degree²·keys) bytes per source. Runs are correct whatever the
	// record order: a record of another source closes the run, and records of
	// one source keep their file order inside each run, so the result equals one
	// SetEdgeProperty per record in file order.
	run    []lpgrestore.EdgeProperty[lpg.PropertyValue]
	runSrc graph.NodeID
	opts   PropertyRestoreOptions
}

// NewPropertyApplier returns a [PropertyApplier] writing to g with the v1 edge
// rule: an edge record writes every slot of its pair.
func NewPropertyApplier[N comparable, W any](g *lpg.Graph[N, W]) *PropertyApplier[N, W] {
	return &PropertyApplier[N, W]{g: g}
}

// NewPropertyApplierWith returns a [PropertyApplier] writing to g with the edge
// rule opts selects.
func NewPropertyApplierWith[N comparable, W any](g *lpg.Graph[N, W], opts PropertyRestoreOptions) *PropertyApplier[N, W] {
	return &PropertyApplier[N, W]{g: g, opts: opts}
}

// NodeProperty applies v under key to the node id. A node the mapper does not
// resolve is skipped and counted under
// `store.snapshot.ApplyProperties.unresolved`.
func (a *PropertyApplier[N, W]) NodeProperty(id graph.NodeID, key string, v lpg.PropertyValue) error {
	n, ok := a.g.AdjList().Mapper().Resolve(id)
	if !ok {
		metrics.IncCounter("store.snapshot.ApplyProperties.unresolved", 1)
		return nil
	}
	if err := a.g.SetNodeProperty(n, key, v); err != nil {
		metrics.IncCounter("store.snapshot.ApplyProperties.setNodePropertyErrors", 1)
		return err
	}
	return nil
}

// EdgeProperty adds v under key on the edge (src, dst) to the current run,
// flushing the run first when the record belongs to another source. An
// endpoint the mapper does not resolve is skipped and counted under
// `store.snapshot.ApplyProperties.unresolved`, an absent edge under
// `store.snapshot.ApplyProperties.edgeMissing`.
func (a *PropertyApplier[N, W]) EdgeProperty(src, dst graph.NodeID, key string, v lpg.PropertyValue) {
	adj := a.g.AdjList()
	srcN, ok := adj.Mapper().Resolve(src)
	if !ok {
		metrics.IncCounter("store.snapshot.ApplyProperties.unresolved", 1)
		return
	}
	dstN, ok := adj.Mapper().Resolve(dst)
	if !ok {
		metrics.IncCounter("store.snapshot.ApplyProperties.unresolved", 1)
		return
	}
	if !adj.HasEdgeByID(src, dst) {
		metrics.IncCounter("store.snapshot.ApplyProperties.edgeMissing", 1)
		return
	}
	// The ids SetEdgeProperty(srcN, dstN, …) would write through: the mapper's
	// forward lookups of the resolved keys. A key that does not look up was a
	// no-op there and is skipped here.
	srcID, ok := adj.Mapper().Lookup(srcN)
	if !ok {
		return
	}
	dstID, ok := adj.Mapper().Lookup(dstN)
	if !ok {
		return
	}
	if a.opts.ObserveEdge != nil {
		a.opts.ObserveEdge(srcID, dstID, key, v)
	}
	if srcID != a.runSrc {
		a.Flush()
		a.runSrc = srcID
	}
	a.run = append(a.run, lpgrestore.EdgeProperty[lpg.PropertyValue]{Dst: dstID, Key: key, Value: v})
}

// Flush applies the current run, if any, and empties it.
func (a *PropertyApplier[N, W]) Flush() {
	if len(a.run) == 0 {
		return
	}
	// No schema validator during snapshot restore, and no concurrent
	// transaction, so no refusal is expected; one would leave the run
	// unapplied, exactly as the per-record call this replaces ignored its
	// error.
	_ = lpgrestore.RestoreEdgeProperties(a.g, a.runSrc, a.run, lpgrestore.SlotTarget{
		HandlelessOnly: a.opts.HandlelessEdges,
		MintedAbove:    a.opts.MintedAbove,
	})
	clear(a.run) // drop the decoded values' references before reuse
	a.run = a.run[:0]
}

// EdgeHandleApplier is the [EdgeHandleSink] that writes edgehandles.bin records
// to a graph. It is used by one goroutine restoring one unpublished graph; it is
// not safe for concurrent use.
//
// A record's relationship types are applied when the record arrives. Its
// property set is the cells of the relationship's adjacency slot (rmp #3137),
// and records are applied to the slots one source node at a time: the writer
// emits every record of a source contiguously, in slot order, so consecutive
// records with the same source form a run, handed whole to lpg's per-source slot
// restore through [lpgrestore.RestoreEdgeHandleSlots]. It rebuilds the source's
// columnar block once instead of once per record, which would copy the block
// O(degree²·keys) bytes per source. Each record REPLACES its slot's property set,
// a record without properties included: the v1 restore rule, which reproduces
// what Cypher read from a store written before rmp #3137. Runs are correct
// whatever the record order: a record of another source closes the run, and the
// records of one source keep their file order inside each run.
type EdgeHandleApplier[N comparable, W any] struct {
	g      *lpg.Graph[N, W]
	run    []lpgrestore.EdgeHandleSlot[lpg.PropertyValue]
	runSrc graph.NodeID
	opts   EdgeHandleRestoreOptions
	stats  EdgeHandleRestoreStats
}

// NewEdgeHandleApplier returns an [EdgeHandleApplier] writing to g.
func NewEdgeHandleApplier[N comparable, W any](g *lpg.Graph[N, W]) *EdgeHandleApplier[N, W] {
	return &EdgeHandleApplier[N, W]{g: g}
}

// NewEdgeHandleApplierWith returns an [EdgeHandleApplier] writing to g that
// observes and counts what opts asks for.
func NewEdgeHandleApplierWith[N comparable, W any](g *lpg.Graph[N, W], opts EdgeHandleRestoreOptions) *EdgeHandleApplier[N, W] {
	return &EdgeHandleApplier[N, W]{g: g, opts: opts}
}

// Stats returns what the applier has counted so far.
func (a *EdgeHandleApplier[N, W]) Stats() EdgeHandleRestoreStats { return a.stats }

// EdgeHandle applies one record: its relationship types at once, through lpg's
// per-handle restore ([lpgrestore.RestoreEdgeHandle]), then the handle
// high-water seed, so a post-recovery edge creation never re-mints a live
// handle; its property set joins the current source's run, flushed first when
// the record belongs to another source. A record with neither a type nor a
// property is ignored, as the writer never emits one.
func (a *EdgeHandleApplier[N, W]) EdgeHandle(src, dst graph.NodeID, handle uint64, labels []string, props []lpgrestore.EdgeHandleProperty[lpg.PropertyValue]) error {
	if len(labels) > 0 {
		if err := lpgrestore.RestoreEdgeHandle[lpg.PropertyValue](a.g, src, dst, handle, labels, nil); err != nil {
			return err
		}
	}
	if len(labels) > 0 || len(props) > 0 {
		if a.opts.ObserveHandle != nil {
			a.opts.ObserveHandle(src, dst, handle)
		}
		if src != a.runSrc || len(a.run) == 0 {
			if err := a.Flush(); err != nil {
				return err
			}
			a.runSrc = src
		}
		// props is valid only for this call: copy it, at its exact size. The
		// values themselves never alias the decoder's scratch.
		var own []lpgrestore.EdgeHandleProperty[lpg.PropertyValue]
		if len(props) > 0 {
			own = slices.Clone(props)
		}
		a.run = append(a.run, lpgrestore.EdgeHandleSlot[lpg.PropertyValue]{Dst: dst, Handle: handle, Props: own})
	}
	a.g.SeedEdgeHandle(handle + 1)
	return nil
}

// Flush applies the current run, if any, and empties it. A record whose handle
// names no slot of its source is counted under
// `store.snapshot.ApplyEdgeHandles.slotMissing` and changes nothing: a
// relationship's properties exist only while its slot does.
func (a *EdgeHandleApplier[N, W]) Flush() error {
	if len(a.run) == 0 {
		return nil
	}
	missing, mixed, err := lpgrestore.RestoreEdgeHandleSlots(a.g, a.runSrc, a.run, a.opts.CountMixedPairs)
	if missing > 0 {
		metrics.IncCounter("store.snapshot.ApplyEdgeHandles.slotMissing", uint64(missing))
	}
	a.stats.SlotMissing += missing
	a.stats.MixedPairs += mixed
	clear(a.run) // drop the decoded values' references before reuse
	a.run = a.run[:0]
	return err
}
