// Package storecsr projects the paged store into an immutable, budgeted
// [csr.CSR] (sprint 382 task 3460, catalogue need N77;
// docs/research/sprint-382/phase2-gap-analysis.md §4.3, §4.4; decisions D6b,
// D11a, D17a, D18).
//
// Whole-graph (class B/C) algorithms run over an in-RAM CSR. Under the paged
// engine that CSR is a projection of the store at one snapshot, and its arrays
// are O(V + E) of RAM that the shared memory budget must see (D11a). [Build]
// charges every array to a memtrack account through a [csr.Reservation]
// BEFORE it allocates it; a refusal returns the account's typed error and
// releases what was already charged, so no partial CSR exists.
//
// Responsibility and boundaries: this package owns the read of the store (the
// node scan, the adjacency traversal, weight decoding, the label and type
// filter) and nothing else. The CSR layout, its run-ordering invariant and the
// reservation accounting belong to graph/csr, which this package reaches only
// through its exported API ([csr.NewReservation], [csr.FromRunsBudget]). It is
// a separate package so that graph/csr depends on no store package (task 3460
// coordinator DECISION 4891: store/txn tests import store/snapshot, which
// imports graph/csr, while store/kernel imports store/txn through
// store/record).
//
// Prior art: docs/research/sprint-382/phase1b-prior-art.md §9.4 (the CSR as an
// analytic projection of the store) and §1.4 (Kùzu charges its frontier and
// state arrays to its buffer manager; MIT, insight only).
//
// Out-of-core execution of class B/C algorithms when even the projection does
// not fit (semi-external vertex state, edge-centric partitions) is recorded on
// task 3391 (FINDINGs 4243, 4245) and is not implemented this sprint (D14a).
package storecsr

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/storeerr"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// sizeU64 is the size of one uint64 or graph.NodeID element.
const sizeU64 = 8

// pollEvery is the node-id cadence at which a scan polls ctx and the snapshot
// revocation; it equals the cadence of [csr.BuildFromAdjListCtx].
const pollEvery = 1 << 16

// hasWeights reports whether W carries weight information: false for the
// empty struct, whose weights column would carry none (the rule graph/csr
// applies to its own builders).
func hasWeights[W any]() bool {
	var zero W
	_, empty := any(zero).(struct{})
	return !empty
}

// WeightDecoder decodes one relationship weight from its stored encoding
// (record.RelStore weight encoding, format §9.2). enc is the relationship
// record's encoded weight, or — when the store copies weights into adjacency
// entries (D18) — the 8-byte copy word: the fixed-width encoding zero-padded to
// 8 bytes, little-endian. A decoder that reads its fixed-width prefix (as
// store/txn WeightCodec.Decode does) accepts both. enc aliases a cursor buffer
// and is valid only during the call.
//
// A WeightDecoder is called from the building goroutine only; it need not be
// safe for concurrent use.
type WeightDecoder[W any] func(enc []byte) (W, error)

// Source names the paged store, and the reader's instant in it, that [Build]
// projects.
//
// A Source is a plain value. The kernel it names is safe for concurrent
// use; Decode and Revoked are called from the building goroutine only.
type Source[W any] struct {
	// Kernel is the store's cursor API. Required.
	Kernel *kernel.Kernel
	// Snapshot is the reader's snapshot. The caller pins it (holds its
	// reclamation-horizon slot) for the whole build.
	Snapshot mvcc.Snapshot
	// Decode decodes relationship weights. nil projects no weights (the
	// result's weights column is nil and reads as the zero W), as does a
	// zero-size W.
	Decode WeightDecoder[W]
	// Revoked, optional, reports whether the reader's snapshot has been
	// revoked by the undo retention budget. The build validates after
	// reading: it polls Revoked with ctx and once after its last read, and
	// returns an error wrapping mvcc.ErrSnapshotTooOld when it reports true.
	Revoked func() bool
}

// Filter selects what [Build] projects.
//
// A Filter is a plain value; the build copies nothing from it and only
// reads it, so one Filter is safe for concurrent use by several builds as
// long as no goroutine modifies it.
type Filter struct {
	// Labels are node label token ids: a node is projected when it carries
	// at least one of them. Empty projects every node.
	Labels []uint32
	// Types are relationship type token ids: a relationship is projected
	// when its type is listed. Empty projects every type.
	Types []uint32
}

// Build projects the paged store named by src, as src.Snapshot sees
// it, into an immutable CSR whose every array is charged to budget before it is
// allocated (D11a, D17a).
//
// The projection:
//
//   - node ids are the store's: the offsets array has one entry per id up to
//     the largest node id the snapshot holds, plus the end offset (length
//     largest id + 2; 1 for a store with no node), so MaxNodeID is that id + 1;
//     ids that are holes or not projected have empty runs. The kernel's node
//     id high-water ([kernel.Kernel.NodeIDHighWater]), read once when the
//     build starts, bounds the scans and sizes (and charges) the backing;
//   - a node is projected when filter selects it ([Filter.Labels]); a
//     relationship is projected when its type is selected
//     ([Filter.Types]) and both endpoints are projected — arcs to
//     unprojected nodes are dropped;
//   - each projected relationship is one arc from its source to its target;
//     a self-loop is one arc;
//   - the handles column holds the relationship ids (D6b), always present;
//   - the weights column holds decoded weights when src.Decode is set, W
//     is not zero-size and at least one arc is projected (nil otherwise), read from the adjacency copy word when the store
//     copies weights (D18) and from the relationship record otherwise;
//   - every run is ordered by (destination, relationship id), the invariant
//     of every CSR this package builds ([csr.OrderRuns]);
//   - Order is the number of projected nodes.
//
// A pass is a node scan in id order through the kernel's scan ring, with one
// traversal of each projected node from the version the scan has read. Without a
// label filter, the store's relationship counters usually say how many arcs the
// snapshot has ([kernel.Kernel.Counts]): the arrays are sized by them and one
// pass fills them. The counters are a size and nothing more: when they decline,
// or the pass finds another number of arcs, the build makes two passes, the first
// of which counts the projected out-arcs and the second fills them. A label
// filter always takes two, after one earlier scan that marks projected ids in a
// temporary bitmap. The snapshot is immutable, so both passes read the same arcs;
// a disagreement is reported as an error wrapping [csr.ErrMalformedCSR].
// Reservations, in order: the label bitmap (released
// before return), the offsets array, the per-arc columns, and the run-ordering
// scratch (released after ordering). When budget refuses one, the build
// releases everything it charged and returns an error wrapping
// memtrack.ErrPoolExhausted; no partial CSR is ever returned.
//
// ctx is polled every 65 536 node ids of every scan, as
// [csr.BuildFromAdjListCtx] polls it, and every cursor honours it while it waits
// on I/O. src.Revoked is polled at the same cadence and after the last read; a
// revoked snapshot returns an error wrapping mvcc.ErrSnapshotTooOld.
//
// The result owns its reservation until [csr.CSR.Release]. A nil budget or kernel
// returns an error wrapping [csr.ErrProjectionConfig].
//
// Concurrency: Build is safe to call concurrently with any number of
// other builds and with writers of the store; each build uses its own cursors
// and reads only what its snapshot sees. The returned CSR has the concurrent
// read contract of [csr.CSR].
//
// Complexity: O(H + E_s) time over cached pages, where H is the node
// high-water and E_s the arcs scanned; memory is the result's O(H + E) arrays
// plus the H-bit label bitmap and the ordering scratch.
func Build[W any](ctx context.Context, src Source[W], filter Filter, budget *memtrack.Account) (*csr.CSR[W], error) {
	b, err := newBuilder(ctx, &src, &filter, budget)
	if err != nil {
		return nil, err
	}
	total, counted, err := b.counted()
	if err != nil {
		return nil, storeerr.Map(err)
	}
	return b.run(total, counted)
}

// builder is the state of one [Build] call. It is owned by the
// building goroutine.
type builder[W any] struct {
	ctx      context.Context //nolint:containedctx // scoped to one Build call, owned by its goroutine
	src      *Source[W]
	filter   *Filter
	res      *csr.Reservation
	hw       uint64   // node high-water: ids are in [0, hw)
	maxSeen  uint64   // largest node id the snapshot holds, plus one; 0 when none
	weighted bool     // a weights column is built
	include  []uint64 // projected-node bitmap; nil projects every node
	order    uint64   // projected nodes

	nc   *kernel.NodeCursor
	trav *kernel.RelTraversalCursor
	rel  *kernel.RelCursor // weight reads without the D18 copy; nil otherwise
	wbuf [sizeU64]byte     // the copy word, little-endian, for Decode
}

// newBuilder checks the arguments of [Build] and returns its state, which charges nothing yet.
func newBuilder[W any](ctx context.Context, src *Source[W], filter *Filter, budget *memtrack.Account) (*builder[W], error) {
	res, err := csr.NewReservation(budget)
	if err != nil {
		return nil, err
	}
	if src.Kernel == nil {
		return nil, fmt.Errorf("%w: nil kernel", csr.ErrProjectionConfig)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &builder[W]{
		ctx:      ctx,
		src:      src,
		filter:   filter,
		res:      res,
		hw:       src.Kernel.NodeIDHighWater(),
		weighted: src.Decode != nil && hasWeights[W](),
	}, nil
}

// run is build for the caller of the package: on an error nothing stays charged.
func (b *builder[W]) run(total uint64, counted bool) (*csr.CSR[W], error) {
	c, err := b.build(total, counted)
	if err != nil {
		b.res.ReleaseAll()
		return nil, storeerr.Map(err)
	}
	return c, nil
}

// build runs the passes and returns the CSR, or an error with every
// reservation still held by b.res for the caller to release. total and counted
// are the result of [builder.counted].
func (b *builder[W]) build(total uint64, counted bool) (*csr.CSR[W], error) {
	k := b.src.Kernel
	b.nc = k.NodeCursor()
	defer b.nc.Close()
	b.trav = k.RelTraversalCursor()
	defer b.trav.Close()
	if b.weighted && !k.WeightCopy() {
		b.rel = k.RelCursor()
		defer b.rel.Close()
	}

	if b.hw == 0 {
		if err := b.res.ReserveArray(1, sizeU64); err != nil {
			return nil, err
		}
		if err := b.validate(); err != nil {
			return nil, err
		}
		return csr.FromRunsBudget[W]([]uint64{0}, nil, nil, nil, 0, b.res)
	}

	var bitmapBytes int64
	if len(b.filter.Labels) > 0 {
		words := (b.hw + 63) / 64
		if err := b.res.ReserveArray(words, sizeU64); err != nil {
			return nil, err
		}
		bitmapBytes = int64(words * sizeU64) // admitted by ReserveArray, so it fits an int64
		b.include = make([]uint64, words)
		if err := b.markLabels(); err != nil {
			return nil, err
		}
	}

	if err := b.res.ReserveArray(b.hw+1, sizeU64); err != nil {
		return nil, err
	}
	vertices := make([]uint64, b.hw+1)
	var cols columns[W]
	filled := false
	var err error
	if counted {
		if err := b.reserve(&cols, total); err != nil {
			return nil, err
		}
		if filled, err = b.fillCounted(vertices, &cols); err != nil {
			return nil, err
		}
		if !filled { // the counter was wrong: nothing of this pass is kept
			b.res.Release(cols.bytes)
			cols = columns[W]{}
			b.order, b.maxSeen = 0, 0
			clear(vertices)
		}
	}
	if !filled {
		if total, err = b.count(vertices); err != nil {
			return nil, err
		}
	}
	// The offsets array spans the largest node id the snapshot holds, plus
	// one, not the allocator high-water, which is not snapshot-consistent
	// (csrfile.ExportFromStore uses the same rule: task 3468 NOTE 4770). The
	// backing stays sized by the high-water and stays charged as such.
	vertices = vertices[: b.maxSeen+1 : b.maxSeen+1]

	if !filled {
		if err := b.reserve(&cols, total); err != nil {
			return nil, err
		}
		if err := b.fill(vertices, &cols); err != nil {
			return nil, err
		}
	}

	c, err := csr.FromRunsBudget(vertices, cols.edges, cols.weights, cols.handles, b.order, b.res)
	if err != nil {
		return nil, err
	}
	if err := b.validate(); err != nil {
		return nil, err
	}
	b.include = nil
	b.res.Release(bitmapBytes)
	return c, nil
}

// columns are the per-arc arrays of the result.
type columns[W any] struct {
	edges   []graph.NodeID
	handles []uint64
	weights []W   // nil without weights
	bytes   int64 // what they are charged as
}

// reserve charges the columns of n arcs, then allocates them.
func (b *builder[W]) reserve(c *columns[W], n uint64) error {
	weighted := b.weighted && n > 0
	// unsafe.Sizeof only sizes the weights column; no pointer is converted.
	size := unsafe.Sizeof(*new(W))
	if err := b.res.ReserveColumns(n, weighted, true, size); err != nil {
		return err
	}
	per := uint64(2 * sizeU64)
	c.edges, c.handles = make([]graph.NodeID, n), make([]uint64, n)
	if weighted {
		c.weights = make([]W, n)
		per += uint64(size)
	}
	c.bytes = int64(n * per) // admitted by ReserveColumns, so it fits an int64
	return nil
}

// set stores the current relationship of the traversal as arc pos.
func (b *builder[W]) set(c *columns[W], pos, other uint64) error {
	rel := b.trav.RelID()
	c.edges[pos], c.handles[pos] = graph.NodeID(other), rel
	if c.weights == nil {
		return nil
	}
	w, err := b.weight(rel)
	c.weights[pos] = w
	return err
}

// counted returns the number of arcs of the projection by the store's counters, or false
// when they do not give it: they know no label filter and not what the reader's own
// transaction has written, and they decline a snapshot they no longer hold. A number above
// what the store can hold is no answer either.
func (b *builder[W]) counted() (uint64, bool, error) {
	if len(b.filter.Labels) > 0 || b.src.Snapshot.TxID != 0 {
		return 0, false, nil
	}
	types := slices.Clone(b.filter.Types)
	if len(types) == 0 {
		types = []uint32{count.AnyType}
	}
	slices.Sort(types)
	most := b.src.Kernel.RelIDHighWater()
	counts := b.src.Kernel.Counts(b.src.Snapshot, nil)
	var total uint64
	for _, t := range slices.Compact(types) {
		n, exact, err := counts.Relationships(b.ctx, count.AnyLabel, t, count.AnyLabel)
		if err != nil {
			return 0, false, b.fail(err)
		}
		if !exact || n < 0 || uint64(n) > most-total {
			return 0, false, nil
		}
		total += uint64(n)
	}
	return total, true, nil
}

// validate reports a cancelled ctx or a revoked snapshot.
func (b *builder[W]) validate() error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	if b.src.Revoked != nil && b.src.Revoked() {
		return fmt.Errorf("storecsr: projection: %w", mvcc.ErrSnapshotTooOld)
	}
	return nil
}

// fail returns the error a cursor reported, or the revocation in its place:
// a read made after the snapshot was revoked may fail for that reason alone.
func (b *builder[W]) fail(err error) error {
	if b.src.Revoked != nil && b.src.Revoked() {
		return fmt.Errorf("storecsr: projection: %w", mvcc.ErrSnapshotTooOld)
	}
	return fmt.Errorf("storecsr: projection: %w", err)
}

// projected reports whether node id is projected.
func (b *builder[W]) projected(id uint64) bool {
	if b.include == nil {
		return true // no label filter
	}
	// include spans (hw+63)/64 words and every caller passes id < hw.
	return b.include[id>>6]&(1<<(id&63)) != 0
}

// scanNodes runs fn on every node id in [0, hw) that exists at the snapshot,
// polling ctx and the revocation every [pollEvery] ids.
func (b *builder[W]) scanNodes(fn func(id uint64) error) error {
	b.nc.Scan(b.ctx, b.src.Snapshot, 0, b.hw)
	block := uint64(math.MaxUint64)
	for b.nc.Next() {
		id := b.nc.ID()
		if blk := id / pollEvery; blk != block {
			block = blk
			if err := b.validate(); err != nil {
				return err
			}
		}
		if id >= b.hw {
			return fmt.Errorf("%w: node %d at or above the scanned high-water %d", csr.ErrMalformedCSR, id, b.hw)
		}
		if err := fn(id); err != nil {
			return err
		}
	}
	if err := b.nc.Err(); err != nil {
		return b.fail(err)
	}
	return nil
}

// markLabels sets the bitmap bit of every node carrying one of the filter's
// labels.
func (b *builder[W]) markLabels() error {
	return b.scanNodes(func(id uint64) error {
		for _, l := range b.filter.Labels {
			ok, err := b.nc.HasLabel(l)
			if err != nil {
				return b.fail(err)
			}
			if ok {
				b.include[id>>6] |= 1 << (id & 63)
				return nil
			}
		}
		return nil
	})
}

// count is pass 1: it stores each projected node's projected out-arc count in
// vertices, turns the counts into start offsets, and returns the arc total.
func (b *builder[W]) count(vertices []uint64) (uint64, error) {
	err := b.scanNodes(func(id uint64) error {
		b.maxSeen = id + 1 // ascending scan: the last node seen is the largest
		if !b.projected(id) {
			return nil
		}
		b.order++
		var n uint64
		if err := b.nc.Relationships(b.trav, record.Outgoing, b.filter.Types); err != nil {
			return b.fail(err)
		}
		for b.trav.Next() {
			other := b.trav.Other()
			if other >= b.hw {
				return b.beyond(other)
			}
			if b.projected(other) {
				n++
			}
		}
		if err := b.trav.Err(); err != nil {
			return b.fail(err)
		}
		vertices[id] = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	var total uint64
	for id := range b.maxSeen {
		n := vertices[id]
		vertices[id] = total
		total += n
	}
	vertices[b.maxSeen] = total
	return total, nil
}

// fillCounted is the only pass of a build without a label filter whose number of arcs the
// counters gave: it stores the start offsets in vertices and every arc in c. It returns false
// when the snapshot has more or fewer arcs than c has room for.
func (b *builder[W]) fillCounted(vertices []uint64, c *columns[W]) (bool, error) {
	total := uint64(len(c.edges))
	var pos, most, mostRel uint64 // most: the largest neighbour, which mostRel names
	fits := true
	errMore := errors.New("more arcs than counted")
	err := b.scanNodes(func(id uint64) error {
		for v := b.maxSeen; v <= id; v++ {
			vertices[v] = pos
		}
		b.maxSeen = id + 1
		b.order++
		if err := b.nc.Relationships(b.trav, record.Outgoing, b.filter.Types); err != nil {
			return b.fail(err)
		}
		for b.trav.Next() {
			other := b.trav.Other()
			if other >= b.hw {
				return b.beyond(other)
			}
			if other > most {
				most, mostRel = other, b.trav.RelID()
			}
			if pos == total {
				fits = false
				return errMore
			}
			if err := b.set(c, pos, other); err != nil {
				return err
			}
			pos++
		}
		if err := b.trav.Err(); err != nil {
			return b.fail(err)
		}
		return nil
	})
	if !fits {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if pos > 0 && most >= b.maxSeen {
		return false, absent(mostRel, most)
	}
	vertices[b.maxSeen] = pos
	return pos == total, nil
}

// beyond is the error of an arc to node other, an id the scan does not reach.
func (b *builder[W]) beyond(other uint64) error {
	return fmt.Errorf("%w: relationship %d names node %d at or above the high-water %d",
		csr.ErrMalformedCSR, b.trav.RelID(), other, b.hw)
}

// absent is the error of an arc of relationship rel to node other, above every node of the
// snapshot.
func absent(rel, other uint64) error {
	return fmt.Errorf("%w: relationship %d names node %d, absent at the snapshot", csr.ErrMalformedCSR, rel, other)
}

// fill is pass 2: it writes every projected node's projected out-arcs into the
// run pass 1 sized for it.
func (b *builder[W]) fill(vertices []uint64, c *columns[W]) error {
	return b.scanNodes(func(id uint64) error {
		pos, end := vertices[id], vertices[id+1]
		if pos == end {
			return nil
		}
		if err := b.nc.Relationships(b.trav, record.Outgoing, b.filter.Types); err != nil {
			return b.fail(err)
		}
		for b.trav.Next() {
			other := b.trav.Other()
			if other >= b.maxSeen {
				return absent(b.trav.RelID(), other)
			}
			if !b.projected(other) {
				continue
			}
			if pos == end {
				return fmt.Errorf("%w: node %d holds more projected arcs in pass 2 than the %d of pass 1",
					csr.ErrMalformedCSR, id, vertices[id+1]-vertices[id])
			}
			if err := b.set(c, pos, other); err != nil {
				return err
			}
			pos++
		}
		if err := b.trav.Err(); err != nil {
			return b.fail(err)
		}
		if pos != end {
			return fmt.Errorf("%w: node %d holds %d projected arcs in pass 2, %d in pass 1",
				csr.ErrMalformedCSR, id, pos-vertices[id], end-vertices[id])
		}
		return nil
	})
}

// weight decodes the weight of the traversal's current relationship rel: from
// the adjacency copy word under D18, otherwise from the relationship record.
func (b *builder[W]) weight(rel uint64) (W, error) {
	var zero W
	if b.rel == nil {
		word, ok := b.trav.Weight()
		if !ok {
			return zero, fmt.Errorf("%w: relationship %d carries no adjacency weight copy", csr.ErrMalformedCSR, rel)
		}
		binary.LittleEndian.PutUint64(b.wbuf[:], word)
		w, err := b.src.Decode(b.wbuf[:])
		if err != nil {
			return zero, fmt.Errorf("storecsr: projection: relationship %d weight: %w", rel, err)
		}
		return w, nil
	}
	found, err := b.rel.Single(b.ctx, b.src.Snapshot, rel)
	if err != nil {
		return zero, b.fail(err)
	}
	if !found {
		return zero, fmt.Errorf("%w: relationship %d in adjacency but absent at the snapshot", csr.ErrMalformedCSR, rel)
	}
	w, err := b.src.Decode(b.rel.Weight())
	if err != nil {
		return zero, fmt.Errorf("storecsr: projection: relationship %d weight: %w", rel, err)
	}
	return w, nil
}
