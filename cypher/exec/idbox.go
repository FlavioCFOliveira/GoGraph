package exec

// idbox.go — batch boxing of the NodeIDs the row-path scans emit (rmp #2211).
//
// # The cost it removes
//
// A scan writes each NodeID into its row as an [expr.Value]. [expr.IntegerValue]
// is an int64, so `buf[0] = expr.IntegerValue(id)` is an interface conversion the
// compiler lowers to runtime.convT64, which heap-allocates 8 bytes for every id
// of 256 or more. On a filtered scan that projects a scalar this was the one
// allocation left per input row (docs/benchmarks/columnar-agg-argument-2026-07-26.md
// section 2).
//
// # How
//
// [idBoxer] allocates the int64 cells for a BATCH of ids at once and builds each
// interface value directly over its cell, so a batch of up to idBoxMaxBatch ids
// costs one allocation instead of one per id. The interface value it produces
// is bit-for-bit the one the conversion produces — the same method table and a
// data pointer to an immutable int64 holding the id — so every consumer (type
// switches, ==, [expr.Equivalent], hashing, cmpInt64Float64) sees exactly the
// value it saw before.
//
// # Why it is safe
//
//   - A cell is written once, before its interface value exists, and never again:
//     the boxer only ever advances, and a new batch is a new allocation. A row
//     retained past its batch (collect, sort, aggregation, a materialised result)
//     therefore keeps reading its own id for as long as it lives.
//   - The interface's data word points INTO the batch array; Go's collector
//     treats an interior pointer as keeping the whole array alive, so a retained
//     row keeps its batch alive and nothing else does.
//   - Ids below 256 still take the ordinary conversion, which the runtime serves
//     from its static small-integer table without allocating.
//
// The one cost moved rather than removed: a retained row pins its whole batch
// (at most idBoxMaxBatch*8 bytes) instead of 8 bytes. Batches start at
// idBoxMinBatch and double, so a scan that emits one row allocates one small
// cell array, not a full batch.
//
// # Concurrency
//
// An idBoxer is owned by one operator, which one goroutine drives; it is not
// safe for concurrent use. The values it hands out are immutable and may be read
// by any number of goroutines.

import (
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

const (
	// idBoxMinBatch is the size of a scan's first batch.
	idBoxMinBatch = 8
	// idBoxMaxBatch bounds a batch, and with it the memory one retained row can
	// pin: 64 cells, 512 bytes.
	idBoxMaxBatch = 64
)

// ifaceWords is the runtime layout of a non-empty interface value: its method
// table and its data pointer. It is read and written only through
// [intValueTab] and [idBoxer.box].
type ifaceWords struct {
	tab  unsafe.Pointer
	data unsafe.Pointer
}

// intValueTab is the method table of the interface value an
// [expr.IntegerValue] converts to as an [expr.Value], taken once from a real
// conversion so it is exactly the table the compiler uses.
var intValueTab = func() unsafe.Pointer {
	var v expr.Value = expr.IntegerValue(1 << 40)
	return (*ifaceWords)(unsafe.Pointer(&v)).tab //nolint:gosec // audited: reads the method table of a real conversion; see the file comment
}()

// idBoxer hands out boxed NodeIDs, allocating their cells a batch at a time.
// The zero value is ready to use.
type idBoxer struct {
	cells []expr.IntegerValue
	next  int
}

// box returns id as an [expr.Value] holding expr.IntegerValue(id). It is
// value-identical to the plain conversion.
func (b *idBoxer) box(id int64) expr.Value {
	if uint64(id) < 256 {
		// Served by the runtime's static table: no allocation to save.
		return expr.IntegerValue(id)
	}
	if b.next == len(b.cells) {
		n := min(max(2*len(b.cells), idBoxMinBatch), idBoxMaxBatch)
		b.cells = make([]expr.IntegerValue, n)
		b.next = 0
	}
	cell := &b.cells[b.next]
	b.next++
	*cell = expr.IntegerValue(id)
	var v expr.Value
	*(*ifaceWords)(unsafe.Pointer(&v)) = ifaceWords{tab: intValueTab, data: unsafe.Pointer(cell)} //nolint:gosec // audited: builds the value the conversion would; see the file comment
	return v
}
