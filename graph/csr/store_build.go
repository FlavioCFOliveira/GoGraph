package csr

// store_build.go — the budgeted CSR projection of the paged store (sprint 382
// task 3460, catalogue need N77; docs/research/sprint-382/phase2-gap-analysis.md
// §4.3, §4.4; decisions D6b, D11a, D17a, D18).
//
// Whole-graph (class B/C) algorithms run over an in-RAM CSR. Under the paged
// engine that CSR is a projection of the store at one snapshot, and its arrays
// are O(V + E) of RAM that the shared memory budget must see (D11a: the O(V)
// state of a whole-graph algorithm is charged to the budget, with a typed error
// when it does not fit). Every array a builder in this file allocates is charged
// to a memtrack account BEFORE it is allocated; a refusal returns the account's
// typed error and releases what was already charged, so no partial CSR exists.
//
// Prior art: docs/research/sprint-382/phase1b-prior-art.md §9.4 (the CSR as an
// analytic projection of the store) and §1.4 (Kùzu charges its frontier and
// state arrays to its buffer manager; MIT, insight only).
//
// Out-of-core execution of class B/C algorithms when even the projection does
// not fit (semi-external vertex state, edge-centric partitions) is recorded on
// task 3391 (FINDINGs 4243, 4245) and is not implemented this sprint (D14a).

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// ErrProjectionConfig reports a budgeted build called with a missing input: a
// nil memory account, kernel or node id allocator.
var ErrProjectionConfig = errors.New("csr: invalid projection configuration")

// sizeU64 is the size of one uint64 or graph.NodeID element.
const sizeU64 = 8

// sizeOf returns the in-memory size of one W.
//
// unsafe.Sizeof is used only to size a reservation; no pointer is converted.
func sizeOf[W any]() uintptr {
	var zero W
	return unsafe.Sizeof(zero)
}

// arrayBytes returns n·elem as an int64, or an error wrapping
// memtrack.ErrPoolExhausted when the product does not fit: an array that large
// can never be admitted by any budget.
func arrayBytes(n uint64, elem uintptr) (int64, error) {
	e := uint64(elem)
	if e == 0 || n == 0 {
		return 0, nil
	}
	if n > math.MaxInt64/e {
		return 0, fmt.Errorf("csr: array of %d × %d bytes: %w", n, e, memtrack.ErrPoolExhausted)
	}
	return int64(n * e), nil // n·e ≤ MaxInt64, checked above
}

// orderScratchBytes returns the bytes [OrderRuns] allocates for a CSR whose
// longest run holds longest slots: the destination, weight and handle scratch
// columns above the insertion-sort cutoff, and the two packed-key radix buffers
// above the radix cutoff. It mirrors the allocations in orderRuns exactly.
func orderScratchBytes(longest uint64, weighted, handled bool, wSize uintptr) (int64, error) {
	var total int64
	add := func(elem uintptr) error {
		n, err := arrayBytes(longest, elem)
		if err != nil {
			return err
		}
		if total > math.MaxInt64-n {
			return fmt.Errorf("csr: ordering scratch: %w", memtrack.ErrPoolExhausted)
		}
		total += n
		return nil
	}
	if longest > runOrderInsertionCutoff {
		if err := add(sizeU64); err != nil {
			return 0, err
		}
		if weighted {
			if err := add(wSize); err != nil {
				return 0, err
			}
		}
		if handled {
			if err := add(sizeU64); err != nil {
				return 0, err
			}
		}
	}
	if longest > radixSortCutoff {
		if err := add(2 * sizeU64); err != nil {
			return 0, err
		}
	}
	return total, nil
}

// reservation is the memory a budgeted build charged to its account. The build
// charges it from one goroutine; once the CSR is published, [CSR.Release] may
// return it from any goroutine, exactly once, through the atomic swap.
//
// A nil *reservation is the unbudgeted path: every method is a no-op that
// never fails.
type reservation struct {
	acct *memtrack.Account
	n    atomic.Int64 // bytes currently charged
}

// reserve charges n bytes to the account before the caller allocates them.
// A refusal returns the account's error (wrapping memtrack.ErrPoolExhausted)
// and charges nothing.
func (r *reservation) reserve(n int64) error {
	if r == nil || n <= 0 {
		return nil
	}
	if err := r.acct.Reserve(n); err != nil {
		return fmt.Errorf("csr: %w", err)
	}
	r.n.Add(n)
	return nil
}

// reserveArray charges an array of n elements of elem bytes.
func (r *reservation) reserveArray(n uint64, elem uintptr) error {
	if r == nil {
		return nil
	}
	b, err := arrayBytes(n, elem)
	if err != nil {
		return err
	}
	return r.reserve(b)
}

// reserveColumns charges the per-arc columns of a CSR of n arcs: edges always,
// weights when weighted, handles when handled.
func (r *reservation) reserveColumns(n uint64, weighted, handled bool, wSize uintptr) error {
	if r == nil {
		return nil
	}
	per := uintptr(sizeU64)
	if weighted {
		per += wSize
	}
	if handled {
		per += sizeU64
	}
	return r.reserveArray(n, per)
}

// release returns n bytes of a temporary allocation that is no longer
// referenced.
func (r *reservation) release(n int64) {
	if r == nil || n <= 0 {
		return
	}
	r.n.Add(-n)
	r.acct.Release(n)
}

// releaseAll returns everything still charged; later calls return nothing.
func (r *reservation) releaseAll() {
	if r == nil {
		return
	}
	if n := r.n.Swap(0); n > 0 {
		r.acct.Release(n)
	}
}

// Release returns the memory reservation of a budgeted CSR ([BuildFromStore],
// [CSR.BuildReverseBudget], [CSR.BuildSymmetricBudget]) to its memtrack
// account. Call it once the CSR is no longer used: the arrays stay valid for
// readers that still hold the CSR, but the budget no longer counts them.
// Release is idempotent, safe for concurrent use with itself and with every
// reader, and a no-op on a CSR built without a budget.
func (c *CSR[W]) Release() { c.res.releaseAll() }

// BuildReverseBudget is [CSR.BuildReverse] charging every array of the result
// to budget before allocating it. When budget refuses a reservation it returns
// an error wrapping memtrack.ErrPoolExhausted, releases what it had charged and
// returns no CSR. The result owns its reservation: return it with
// [CSR.Release].
//
// When c is symmetric by construction ([CSR.KnownSymmetric]) the reverse is c's
// own arrays: the result is a new CSR value sharing them, charged nothing, and
// its Release is a no-op — the arrays stay charged to c's own reservation, if
// any, for as long as c holds it.
//
// A nil budget returns an error wrapping [ErrProjectionConfig]. Concurrency:
// as [CSR.BuildReverse], it only reads c.
func (c *CSR[W]) BuildReverseBudget(budget *memtrack.Account) (*CSR[W], error) {
	if budget == nil {
		return nil, fmt.Errorf("%w: nil memory account", ErrProjectionConfig)
	}
	if c.symmetric {
		rv := *c
		rv.res = nil
		return &rv, nil
	}
	r := &reservation{acct: budget}
	rv, err := c.buildReverse(r)
	if err != nil {
		r.releaseAll()
		return nil, err
	}
	rv.res = r
	return rv, nil
}

// BuildSymmetricBudget is [CSR.BuildSymmetric] charging every array of the
// result, and the scratch of its run ordering, to budget before allocating it.
// When budget refuses a reservation it returns an error wrapping
// memtrack.ErrPoolExhausted, releases what it had charged and returns no CSR.
// The result owns its reservation: return it with [CSR.Release].
//
// A nil budget returns an error wrapping [ErrProjectionConfig]. Concurrency:
// as [CSR.BuildSymmetric], it only reads c.
func (c *CSR[W]) BuildSymmetricBudget(budget *memtrack.Account) (*CSR[W], error) {
	if budget == nil {
		return nil, fmt.Errorf("%w: nil memory account", ErrProjectionConfig)
	}
	r := &reservation{acct: budget}
	s, err := c.buildSymmetric(r)
	if err != nil {
		r.releaseAll()
		return nil, err
	}
	s.res = r
	return s, nil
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

// StoreSource names the paged store, and the reader's instant in it, that
// [BuildFromStore] projects.
//
// A StoreSource is a plain value. The kernel it names is safe for concurrent
// use; Decode and Revoked are called from the building goroutine only.
type StoreSource[W any] struct {
	// Kernel is the store's cursor API. Required.
	Kernel *kernel.Kernel
	// Snapshot is the reader's snapshot. The caller pins it (holds its
	// reclamation-horizon slot) for the whole build.
	Snapshot mvcc.Snapshot
	// NodeIDs is the store's node id allocator; its high-water, read once
	// when the build starts, sizes the offsets array and bounds both scans.
	// Required.
	NodeIDs *pagefile.IDAllocator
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

// StoreFilter selects what [BuildFromStore] projects.
//
// A StoreFilter is a plain value; the build copies nothing from it and only
// reads it.
type StoreFilter struct {
	// Labels are node label token ids: a node is projected when it carries
	// at least one of them. Empty projects every node.
	Labels []uint32
	// Types are relationship type token ids: a relationship is projected
	// when its type is listed. Empty projects every type.
	Types []uint32
}

// BuildFromStore projects the paged store named by src, as src.Snapshot sees
// it, into an immutable CSR whose every array is charged to budget before it is
// allocated (D11a, D17a).
//
// The projection:
//
//   - node ids are the store's: the offsets array has one entry per id up to
//     the largest node id the snapshot holds, plus the end offset (length
//     largest id + 2; 1 for a store with no node), so MaxNodeID is that id + 1;
//     ids that are holes or not projected have empty runs. src.NodeIDs's
//     high-water, read once when the build starts, bounds the scans and sizes
//     (and charges) the backing;
//   - a node is projected when filter selects it ([StoreFilter.Labels]); a
//     relationship is projected when its type is selected
//     ([StoreFilter.Types]) and both endpoints are projected — arcs to
//     unprojected nodes are dropped;
//   - each projected relationship is one arc from its source to its target;
//     a self-loop is one arc;
//   - the handles column holds the relationship ids (D6b), always present;
//   - the weights column holds decoded weights when src.Decode is set, W
//     is not zero-size and at least one arc is projected (nil otherwise), read from the adjacency copy word when the store
//     copies weights (D18) and from the relationship record otherwise;
//   - every run is ordered by (destination, relationship id), the invariant
//     of every CSR this package builds ([OrderRuns]);
//   - Order is the number of projected nodes.
//
// The build makes two passes, each a node scan in id order through the
// kernel's scan ring plus one traversal per projected node: pass 1 counts
// projected out-arcs, pass 2 fills them. A label filter adds one earlier scan
// that marks projected ids in a temporary bitmap. The snapshot is immutable, so
// both passes read the same arcs; a disagreement is reported as an error
// wrapping [ErrMalformedCSR]. Reservations, in order: the label bitmap (released
// before return), the offsets array, the per-arc columns, and the run-ordering
// scratch (released after ordering). When budget refuses one, the build
// releases everything it charged and returns an error wrapping
// memtrack.ErrPoolExhausted; no partial CSR is ever returned.
//
// ctx is polled every 65 536 node ids of every scan, as
// [BuildFromAdjListCtx] polls it, and every cursor honours it while it waits
// on I/O. src.Revoked is polled at the same cadence and after the last read; a
// revoked snapshot returns an error wrapping mvcc.ErrSnapshotTooOld.
//
// The result owns its reservation until [CSR.Release]. A nil budget, kernel
// or node allocator returns an error wrapping [ErrProjectionConfig].
//
// Concurrency: BuildFromStore is safe to call concurrently with any number of
// other builds and with writers of the store; each build uses its own cursors
// and reads only what its snapshot sees. The returned CSR has the concurrent
// read contract of [CSR].
//
// Complexity: O(H + E_s) time over cached pages, where H is the node
// high-water and E_s the arcs scanned; memory is the result's O(H + E) arrays
// plus the H-bit label bitmap and the ordering scratch.
func BuildFromStore[W any](ctx context.Context, src StoreSource[W], filter StoreFilter, budget *memtrack.Account) (*CSR[W], error) {
	switch {
	case budget == nil:
		return nil, fmt.Errorf("%w: nil memory account", ErrProjectionConfig)
	case src.Kernel == nil:
		return nil, fmt.Errorf("%w: nil kernel", ErrProjectionConfig)
	case src.NodeIDs == nil:
		return nil, fmt.Errorf("%w: nil node id allocator", ErrProjectionConfig)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b := storeBuilder[W]{
		ctx:      ctx,
		src:      &src,
		filter:   &filter,
		res:      &reservation{acct: budget},
		hw:       src.NodeIDs.HighWater(),
		weighted: src.Decode != nil && hasWeights[W](),
	}
	c, err := b.build()
	if err != nil {
		b.res.releaseAll()
		return nil, err
	}
	c.res = b.res
	return c, nil
}

// storeBuilder is the state of one [BuildFromStore] call. It is owned by the
// building goroutine.
type storeBuilder[W any] struct {
	ctx      context.Context
	src      *StoreSource[W]
	filter   *StoreFilter
	res      *reservation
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

// build runs the passes and returns the CSR, or an error with every
// reservation still held by b.res for the caller to release.
func (b *storeBuilder[W]) build() (*CSR[W], error) {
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
		if err := b.res.reserveArray(1, sizeU64); err != nil {
			return nil, err
		}
		if err := b.validate(); err != nil {
			return nil, err
		}
		return &CSR[W]{vertices: []uint64{0}}, nil
	}

	var bitmapBytes int64
	if len(b.filter.Labels) > 0 {
		words := (b.hw + 63) / 64
		n, err := arrayBytes(words, sizeU64)
		if err != nil {
			return nil, err
		}
		if err := b.res.reserve(n); err != nil {
			return nil, err
		}
		bitmapBytes = n
		b.include = make([]uint64, words)
		if err := b.markLabels(); err != nil {
			return nil, err
		}
	}

	if err := b.res.reserveArray(b.hw+1, sizeU64); err != nil {
		return nil, err
	}
	vertices := make([]uint64, b.hw+1)
	total, err := b.count(vertices)
	if err != nil {
		return nil, err
	}
	// The offsets array spans the largest node id the snapshot holds, plus
	// one, not the allocator high-water, which is not snapshot-consistent
	// (csrfile.ExportFromStore uses the same rule: task 3468 NOTE 4770). The
	// backing stays sized by the high-water and stays charged as such.
	vertices = vertices[: b.maxSeen+1 : b.maxSeen+1]

	if err := b.res.reserveColumns(total, b.weighted && total > 0, true, sizeOf[W]()); err != nil {
		return nil, err
	}
	edges := make([]graph.NodeID, total)
	handles := make([]uint64, total)
	var weights []W
	if b.weighted && total > 0 {
		weights = make([]W, total)
	}
	if err := b.fill(vertices, edges, weights, handles); err != nil {
		return nil, err
	}

	if err := orderRuns(vertices, edges, weights, handles, b.res); err != nil {
		return nil, err
	}
	if err := b.validate(); err != nil {
		return nil, err
	}
	b.include = nil
	b.res.release(bitmapBytes)
	return &CSR[W]{
		vertices: vertices,
		edges:    edges,
		weights:  weights,
		handles:  handles,
		order:    b.order,
		size:     total,
	}, nil
}

// validate reports a cancelled ctx or a revoked snapshot.
func (b *storeBuilder[W]) validate() error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	if b.src.Revoked != nil && b.src.Revoked() {
		return fmt.Errorf("csr: projection: %w", mvcc.ErrSnapshotTooOld)
	}
	return nil
}

// fail returns the error a cursor reported, or the revocation in its place:
// a read made after the snapshot was revoked may fail for that reason alone.
func (b *storeBuilder[W]) fail(err error) error {
	if b.src.Revoked != nil && b.src.Revoked() {
		return fmt.Errorf("csr: projection: %w", mvcc.ErrSnapshotTooOld)
	}
	return fmt.Errorf("csr: projection: %w", err)
}

// projected reports whether node id is projected.
func (b *storeBuilder[W]) projected(id uint64) bool {
	return b.include == nil || b.include[id>>6]&(1<<(id&63)) != 0
}

// scanNodes runs fn on every node id in [0, hw) that exists at the snapshot,
// polling ctx and the revocation every [buildPollEvery] ids.
func (b *storeBuilder[W]) scanNodes(fn func(id uint64) error) error {
	b.nc.Scan(b.ctx, b.src.Snapshot, 0, b.hw)
	block := uint64(math.MaxUint64)
	for b.nc.Next() {
		id := b.nc.ID()
		if blk := id / buildPollEvery; blk != block {
			block = blk
			if err := b.validate(); err != nil {
				return err
			}
		}
		if id >= b.hw {
			return fmt.Errorf("%w: node %d at or above the scanned high-water %d", ErrMalformedCSR, id, b.hw)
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
func (b *storeBuilder[W]) markLabels() error {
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
func (b *storeBuilder[W]) count(vertices []uint64) (uint64, error) {
	err := b.scanNodes(func(id uint64) error {
		b.maxSeen = id + 1 // ascending scan: the last node seen is the largest
		if !b.projected(id) {
			return nil
		}
		b.order++
		var n uint64
		b.trav.Init(b.ctx, b.src.Snapshot, id, record.Outgoing, b.filter.Types)
		for b.trav.Next() {
			other := b.trav.Other()
			if other >= b.hw {
				return fmt.Errorf("%w: relationship %d names node %d at or above the high-water %d",
					ErrMalformedCSR, b.trav.RelID(), other, b.hw)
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

// fill is pass 2: it writes every projected node's projected out-arcs into the
// run pass 1 sized for it.
func (b *storeBuilder[W]) fill(vertices []uint64, edges []graph.NodeID, weights []W, handles []uint64) error {
	return b.scanNodes(func(id uint64) error {
		pos, end := vertices[id], vertices[id+1]
		if pos == end {
			return nil
		}
		b.trav.Init(b.ctx, b.src.Snapshot, id, record.Outgoing, b.filter.Types)
		for b.trav.Next() {
			other := b.trav.Other()
			if other >= b.maxSeen {
				return fmt.Errorf("%w: relationship %d names node %d, absent at the snapshot",
					ErrMalformedCSR, b.trav.RelID(), other)
			}
			if !b.projected(other) {
				continue
			}
			if pos == end {
				return fmt.Errorf("%w: node %d holds more projected arcs in pass 2 than the %d of pass 1",
					ErrMalformedCSR, id, vertices[id+1]-vertices[id])
			}
			rel := b.trav.RelID()
			edges[pos] = graph.NodeID(other)
			handles[pos] = rel
			if weights != nil {
				w, err := b.weight(rel)
				if err != nil {
					return err
				}
				weights[pos] = w
			}
			pos++
		}
		if err := b.trav.Err(); err != nil {
			return b.fail(err)
		}
		if pos != end {
			return fmt.Errorf("%w: node %d holds %d projected arcs in pass 2, %d in pass 1",
				ErrMalformedCSR, id, pos-vertices[id], end-vertices[id])
		}
		return nil
	})
}

// weight decodes the weight of the traversal's current relationship rel: from
// the adjacency copy word under D18, otherwise from the relationship record.
func (b *storeBuilder[W]) weight(rel uint64) (W, error) {
	var zero W
	if b.rel == nil {
		word, ok := b.trav.Weight()
		if !ok {
			return zero, fmt.Errorf("%w: relationship %d carries no adjacency weight copy", ErrMalformedCSR, rel)
		}
		binary.LittleEndian.PutUint64(b.wbuf[:], word)
		w, err := b.src.Decode(b.wbuf[:])
		if err != nil {
			return zero, fmt.Errorf("csr: projection: relationship %d weight: %w", rel, err)
		}
		return w, nil
	}
	found, err := b.rel.Single(b.ctx, b.src.Snapshot, rel)
	if err != nil {
		return zero, b.fail(err)
	}
	if !found {
		return zero, fmt.Errorf("%w: relationship %d in adjacency but absent at the snapshot", ErrMalformedCSR, rel)
	}
	w, err := b.src.Decode(b.rel.Weight())
	if err != nil {
		return zero, fmt.Errorf("csr: projection: relationship %d weight: %w", rel, err)
	}
	return w, nil
}
