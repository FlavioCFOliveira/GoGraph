package lpg

// edge_property_cells.go — the type-erased value backing of [edgePropColumn]
// (rmp #3155; design (b′) of spike #2409, priced in
// docs/benchmarks/edge-property-type-erasure-2026-11-25.md).
//
// # Why
//
// A column holds its values in exactly one typed slice, chosen by its kind.
// Four slice-header fields, one per element type, cost 96 B of which 72 B were
// always nil, in a struct instantiated once per (source node, property key).
// The backing is therefore stored as ONE base pointer plus an int32 length and
// an int32 capacity (16 B), and rebuilt as a typed slice with unsafe.Slice on
// access, as graph/index/nodeset.go does for its small tier. This takes
// edgePropColumn from 176 B to 96 B and the per-(source node, key) cost from
// 240 B to 160 B, with no extra allocation. A `data any` field was rejected: it
// boxes a 24 B slice header onto the heap on every store.
//
// # Which element type the backing holds
//
// The element type is not stored. It is a function of the column's kind and
// packedDate flag, computed by [backingOf]:
//
//	PropInt64, PropFloat64, PropBool  []uint64 (two's complement, IEEE-754 bits, packed bits)
//	dateKind with packedDate          []uint64 (frame-of-reference residuals)
//	dateKind                          []int32  (epoch-day)
//	PropString                        []string
//	every other kind                  []PropertyValue
//
// A column's kind never changes. packedDate is set only on a column built
// fresh by [edgePropColumn.maybePackDate], before its backing is stored, and a
// packed column is never mutated (every mutation unpacks it into a new column).
// So the element type is fixed for the life of a backing, and there is no second
// discriminator that could fall out of step with kind.
//
// # GC-safety, alignment and bounds contract
//
// These invariants are the safety argument for the unsafe code in this file. A
// violation is undefined behaviour and corrupts property values, which is an
// ACID Consistency violation.
//
//  1. GC. vptr is an unsafe.Pointer field, which the collector scans as a
//     pointer. It always holds nil or unsafe.SliceData of a live Go slice: the
//     base of a heap array, or the runtime's zero-size base of a non-nil empty
//     slice. It never holds a uintptr, a tagged value or an offset. A pointer to
//     an allocation keeps the whole allocation alive, and the allocation's own
//     type information, recorded when make or append created it, decides whether
//     the collector scans its elements. So the strings of a []string backing and
//     the interface words of a []PropertyValue backing stay reachable exactly as
//     they would through a typed slice field.
//  2. Type and alignment. Every store goes through [setCells], which is handed
//     the backing it stores and panics unless that backing is the one
//     [backingOf] derives for the column. Every load converts vptr back to a
//     pointer to that same element type. vptr is therefore only ever converted
//     to the element type it was allocated with, the same-type unsafe.Pointer
//     round trip, and its alignment is the one the allocator guarantees for that
//     type.
//  3. Bounds. 0 <= vlen <= vcap, and vcap never exceeds the real capacity of the
//     slice that was stored. unsafe.Slice(vptr, vcap) therefore spans memory
//     inside one allocation. Every reslice in this file keeps index 0 as its
//     start, so no pointer past the end of an allocation is ever formed.
//  4. int32 range. [setCells] panics on a slice longer than math.MaxInt32
//     elements: such a column could not be addressed, because slot indices are
//     already int32 (edgePropColumn.idx). A capacity above math.MaxInt32 is
//     clamped to math.MaxInt32. That keeps invariant 3, since the recorded
//     capacity only shrinks, and it forfeits only spare capacity: a later append
//     reallocates sooner.
//  5. No arithmetic. No conversion between unsafe.Pointer and uintptr exists in
//     this file, so the code is clean under the race build's checkptr
//     instrumentation.
//
// # Concurrency
//
// The accessors carry no synchronisation. A published column is immutable and
// is read lock-free. The setters and the in-place cell writes run only on a
// column that is still being built, or on a shared append buffer's unpublished
// tail cell, under the source's adjacency shard write lock (see
// edge_property_column.go and edge_property_shared.go).

import (
	"math"
	"unsafe"
)

// valueBacking names the element type of a column's value backing. It is
// derived from the column's kind by [backingOf], never stored.
type valueBacking uint8

const (
	backingNums  valueBacking = iota // []uint64
	backingDays                      // []int32
	backingStrs                      // []string
	backingBoxed                     // []PropertyValue
)

// backingOf returns the element type a column of the given kind and packing
// stores its values in. It is the single definition of that mapping.
func backingOf(kind PropertyKind, packedDate bool) valueBacking {
	switch kind {
	case PropInt64, PropFloat64, PropBool:
		return backingNums
	case dateKind:
		if packedDate {
			return backingNums
		}
		return backingDays
	case PropString:
		return backingStrs
	default: // PropBytes, PropList, PropTime and any collision spill.
		return backingBoxed
	}
}

// backing returns the element type of the column's value backing.
func (col *edgePropColumn) backing() valueBacking {
	return backingOf(col.kind, col.packedDate)
}

// cell is the set of element types a value backing can hold.
type cell interface {
	uint64 | int32 | string | PropertyValue
}

// cells rebuilds the column's backing as a []T with its stored length and
// capacity. The caller guarantees that T is the element type the column's kind
// derives. The result aliases the backing: writing a cell writes the column, and
// appending within the capacity writes the shared array.
func cells[T cell](col *edgePropColumn) []T {
	//nolint:gosec // G103: audited — vptr is nil or a []T base and vlen <= vcap <= the real capacity (contract invariants 1-3).
	return unsafe.Slice((*T)(col.vptr), col.vcap)[:col.vlen]
}

// cellAt returns cell i of the column's backing, rebuilt with its length only:
// the read path's form, which needs no capacity and no reslice. The caller
// guarantees that T is the element type the column's kind derives; i is
// bounds-checked against the length.
func cellAt[T cell](col *edgePropColumn, i int) T {
	//nolint:gosec // G103: audited — vptr is nil or a []T base and vlen <= the real capacity (contract invariants 1-3).
	return unsafe.Slice((*T)(col.vptr), col.vlen)[i]
}

// setCells stores s as the column's value backing. want is the backing s
// represents; it must be the one the column's kind and packing derive, so the
// column's kind and packedDate must be final before the call. A mismatch, or a
// slice longer than math.MaxInt32 elements, is a programming error and panics
// (contract invariants 2 and 4). A capacity above math.MaxInt32 is clamped.
func setCells[T cell](col *edgePropColumn, want valueBacking, s []T) {
	if want != col.backing() {
		panic("lpg: edge-property value backing does not match the column kind")
	}
	col.vlen, col.vcap = backingExtent(len(s), cap(s))
	col.vptr = unsafe.Pointer(unsafe.SliceData(s)) //nolint:gosec // G103: audited — stores nil or a real []T base (contract invariant 1).
}

// backingExtent returns the stored int32 length and capacity of a backing
// slice of length n and capacity c (contract invariant 4). It panics when n
// exceeds math.MaxInt32, and clamps c to math.MaxInt32.
func backingExtent(n, c int) (vlen, vcap int32) {
	if n > math.MaxInt32 {
		panic("lpg: edge-property value backing longer than math.MaxInt32 cells")
	}
	return int32(n), int32(min(c, math.MaxInt32)) // n is checked above; c is clamped
}

// nums returns the []uint64 backing of a PropInt64, PropFloat64, PropBool or
// FOR-packed date column.
func (col *edgePropColumn) nums() []uint64 { return cells[uint64](col) }

// days returns the []int32 epoch-day backing of an unpacked date column.
func (col *edgePropColumn) days() []int32 { return cells[int32](col) }

// strs returns the []string backing of a PropString column.
func (col *edgePropColumn) strs() []string { return cells[string](col) }

// boxed returns the []PropertyValue backing of every other kind.
func (col *edgePropColumn) boxed() []PropertyValue { return cells[PropertyValue](col) }

// setNums stores s as the backing of a column whose kind derives []uint64.
func (col *edgePropColumn) setNums(s []uint64) { setCells(col, backingNums, s) }

// setDays stores s as the backing of an unpacked date column.
func (col *edgePropColumn) setDays(s []int32) { setCells(col, backingDays, s) }

// setStrs stores s as the backing of a PropString column.
func (col *edgePropColumn) setStrs(s []string) { setCells(col, backingStrs, s) }

// setBoxed stores s as the backing of a column whose kind derives
// []PropertyValue.
func (col *edgePropColumn) setBoxed(s []PropertyValue) { setCells(col, backingBoxed, s) }

// clipCells limits the backing to its first n cells, length and capacity both:
// the type-independent form of s = s[:n:n]. A later append therefore
// reallocates instead of writing past cell n. n must not exceed the capacity,
// as for the slice expression it replaces.
func (col *edgePropColumn) clipCells(n int) {
	if n < 0 || n > int(col.vcap) {
		panic("lpg: edge-property value backing clipped past its capacity")
	}
	col.vlen = int32(n) // 0 <= n <= vcap <= math.MaxInt32, checked above
	col.vcap = col.vlen
}
