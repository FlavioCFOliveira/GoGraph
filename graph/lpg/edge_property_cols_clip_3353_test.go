package lpg

import (
	"testing"
)

// TestEdgePropColsBuilderBlockExactCols pins rmp #3353: a block built by
// edgePropColsBuilder carries its column slice at exact length, because the
// append-growth capacity of a published (immutable) block is never reused and
// is scanned by every GC cycle. Every value set must still read back, and the
// source block must be left untouched.
func TestEdgePropColsBuilderBlockExactCols(t *testing.T) {
	tests := []struct {
		name     string
		baseKeys int // columns of the source block, each set on slot 0
		newKeys  int // columns the builder run adds
		length   int // slots of the block
	}{
		{name: "nil base, one key", baseKeys: 0, newKeys: 1, length: 1},
		{name: "nil base, three keys", baseKeys: 0, newKeys: 3, length: 4},
		{name: "nil base, nine keys", baseKeys: 0, newKeys: 9, length: 16},
		{name: "existing block, one new key", baseKeys: 4, newKeys: 1, length: 8},
		{name: "existing block, five new keys", baseKeys: 7, newKeys: 5, length: 8},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var base *edgePropCols
			for k := 0; k < tc.baseKeys; k++ {
				base = base.set(PropertyKeyID(k), 0, tc.length, Int64Value(int64(k)))
			}
			baseLen := len(base.colsOrNil())

			b := newEdgePropColsBuilder(base, tc.length)
			for k := tc.baseKeys; k < tc.baseKeys+tc.newKeys; k++ {
				slot := k % tc.length
				if k%2 == 0 {
					b.set(PropertyKeyID(k), slot, Int64Value(int64(k)))
				} else {
					b.set(PropertyKeyID(k), slot, StringValue("v"))
				}
			}
			out := b.block()

			if got, want := len(out.cols), tc.baseKeys+tc.newKeys; got != want {
				t.Fatalf("len(cols) = %d, want %d", got, want)
			}
			if cap(out.cols) != len(out.cols) {
				t.Fatalf("cap(cols) = %d, len(cols) = %d: built block keeps append slack", cap(out.cols), len(out.cols))
			}
			for k := 0; k < tc.baseKeys; k++ {
				v, ok := out.get(PropertyKeyID(k), 0)
				if n, isInt := v.Int64(); !ok || !isInt || n != int64(k) {
					t.Fatalf("base key %d: got %v ok=%t", k, v, ok)
				}
			}
			for k := tc.baseKeys; k < tc.baseKeys+tc.newKeys; k++ {
				v, ok := out.get(PropertyKeyID(k), k%tc.length)
				if !ok {
					t.Fatalf("new key %d absent", k)
				}
				if k%2 == 0 {
					if n, isInt := v.Int64(); !isInt || n != int64(k) {
						t.Fatalf("new key %d: got %v", k, v)
					}
				} else if s, isStr := v.String(); !isStr || s != "v" {
					t.Fatalf("new key %d: got %v", k, v)
				}
			}
			if got := len(base.colsOrNil()); got != baseLen {
				t.Fatalf("source block mutated: len(cols) %d -> %d", baseLen, got)
			}
		})
	}
}

// TestEdgePropColsBuilderBlockNoSetReturnsBase pins that a run with no set
// returns the source block itself: the exact-length rule never copies it.
func TestEdgePropColsBuilderBlockNoSetReturnsBase(t *testing.T) {
	var base *edgePropCols
	base = base.set(1, 0, 2, Int64Value(7))
	b := newEdgePropColsBuilder(base, 2)
	if got := b.block(); got != base {
		t.Fatalf("block() = %p, want the source block %p", got, base)
	}
}

func (c *edgePropCols) colsOrNil() []edgePropColumn {
	if c == nil {
		return nil
	}
	return c.cols
}
