package lpg

import (
	"math"
	"strconv"
	"testing"
	"unsafe"
)

// TestEdgePropColumn_SizeIsPinned pins the size of the columnar edge-property
// column, which is instantiated once per (source node, property key). rmp #3155
// erased its four value-backing slice headers into one pointer and two int32s,
// taking it from 176 B to 96 B (b 240 -> 160 B per source node and key,
// docs/benchmarks/edge-property-type-erasure-2026-11-25.md).
func TestEdgePropColumn_SizeIsPinned(t *testing.T) {
	t.Parallel()
	if got, want := unsafe.Sizeof(edgePropColumn{}), uintptr(96); got != want {
		t.Fatalf("unsafe.Sizeof(edgePropColumn{}) = %d, want %d. A change here changes the "+
			"per-(source node, key) cost of every edge property; re-run the degree sweep of "+
			"docs/benchmarks/edge-property-type-erasure-2026-11-25.md, not just this constant.",
			got, want)
	}
}

// TestBackingOf pins the kind -> element-type mapping every accessor relies on.
func TestBackingOf(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		kind   PropertyKind
		packed bool
		want   valueBacking
	}{
		{PropInt64, false, backingNums},
		{PropFloat64, false, backingNums},
		{PropBool, false, backingNums},
		{dateKind, true, backingNums},
		{dateKind, false, backingDays},
		{PropString, false, backingStrs},
		{PropBytes, false, backingBoxed},
		{PropList, false, backingBoxed},
		{PropTime, false, backingBoxed},
	} {
		if got := backingOf(tc.kind, tc.packed); got != tc.want {
			t.Errorf("backingOf(%d, packed=%v) = %d, want %d", tc.kind, tc.packed, got, tc.want)
		}
	}
}

// TestEdgePropColumn_CellsRoundTrip asserts each setter/accessor pair returns
// the slice it stored — same base, length and capacity — and keeps nil distinct
// from a non-nil empty slice, which several callers test.
func TestEdgePropColumn_CellsRoundTrip(t *testing.T) {
	t.Parallel()
	nums := make([]uint64, 3, 5)
	nums[2] = 7
	c := edgePropColumn{kind: PropInt64}
	c.setNums(nums)
	if got := c.nums(); &got[0] != &nums[0] || len(got) != 3 || cap(got) != 5 || got[2] != 7 {
		t.Fatalf("nums round trip: len %d cap %d, want the stored 3/5 slice", len(got), cap(got))
	}
	if got := cellAt[uint64](&c, 2); got != 7 {
		t.Fatalf("cellAt(2) = %d, want 7", got)
	}

	d := edgePropColumn{kind: dateKind}
	d.setDays([]int32{-1, 2})
	if got := d.days(); len(got) != 2 || got[0] != -1 {
		t.Fatalf("days round trip = %v", got)
	}

	s := edgePropColumn{kind: PropString}
	s.setStrs([]string{"a", "b"})
	if got := cellAt[string](&s, 1); got != "b" {
		t.Fatalf("strs cellAt(1) = %q, want b", got)
	}

	b := edgePropColumn{kind: PropBytes}
	b.setBoxed([]PropertyValue{StringValue("x")})
	if got, _ := b.boxed()[0].String(); got != "x" {
		t.Fatalf("boxed round trip = %q, want x", got)
	}

	b.setBoxed(nil)
	if b.boxed() != nil {
		t.Fatal("a nil backing read back non-nil")
	}
	b.setBoxed([]PropertyValue{})
	if got := b.boxed(); got == nil || len(got) != 0 {
		t.Fatal("a non-nil empty backing read back nil")
	}
}

// TestEdgePropColumn_ClipCells asserts clipCells is s[:n:n]: it bounds length
// and capacity, so an append reallocates, and it refuses to grow past the
// capacity.
func TestEdgePropColumn_ClipCells(t *testing.T) {
	t.Parallel()
	c := edgePropColumn{kind: PropInt64}
	backing := make([]uint64, 4, 8)
	c.setNums(backing)
	c.clipCells(2)
	if got := c.nums(); len(got) != 2 || cap(got) != 2 {
		t.Fatalf("after clipCells(2): len %d cap %d, want 2/2", len(got), cap(got))
	}
	c.setNums(append(c.nums(), 9))
	if backing[2] == 9 {
		t.Fatal("append after clipCells wrote into the clipped backing")
	}
	mustPanic(t, "clipCells past the capacity", func() { c.clipCells(int(c.vcap) + 1) })
	mustPanic(t, "clipCells below zero", func() { c.clipCells(-1) })
}

// TestSetCells_RejectsMismatchedBacking asserts a setter refuses a backing the
// column's kind does not derive (contract invariant 2).
func TestSetCells_RejectsMismatchedBacking(t *testing.T) {
	t.Parallel()
	mustPanic(t, "[]string on an int64 column", func() {
		c := edgePropColumn{kind: PropInt64}
		c.setStrs([]string{"x"})
	})
	mustPanic(t, "[]int32 on a packed date column", func() {
		c := edgePropColumn{kind: dateKind, packedDate: true}
		c.setDays([]int32{1})
	})
	mustPanic(t, "[]uint64 on an unpacked date column", func() {
		c := edgePropColumn{kind: dateKind}
		c.setNums([]uint64{1})
	})
}

// TestBackingExtent asserts the int32 capacity guard (contract invariant 4): a
// capacity above math.MaxInt32 is clamped, and a length above it panics.
func TestBackingExtent(t *testing.T) {
	t.Parallel()
	if strconv.IntSize < 64 {
		t.Skip("int cannot exceed math.MaxInt32 on this platform")
	}
	if l, c := backingExtent(3, 5); l != 3 || c != 5 {
		t.Fatalf("backingExtent(3, 5) = %d, %d", l, c)
	}
	limit := int64(math.MaxInt32)
	if l, c := backingExtent(int(limit), int(limit)+7); l != math.MaxInt32 || c != math.MaxInt32 {
		t.Fatalf("backingExtent(MaxInt32, MaxInt32+7) = %d, %d, want both MaxInt32", l, c)
	}
	mustPanic(t, "length above math.MaxInt32", func() { backingExtent(int(limit)+1, int(limit)+1) })
}

func mustPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("%s: did not panic", what)
		}
	}()
	f()
}
