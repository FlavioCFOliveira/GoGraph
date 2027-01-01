package record

import (
	"math/rand/v2"
	"testing"
)

// TestDynBitmapSpanIsMatchesPerUnit checks the word-mask spanIs (task 3604)
// against its per-unit definition for every span inside the page, both wants,
// over structured bitmaps (empty, full, one unit used, one unit free at each
// word boundary) and seeded random ones.
func TestDynBitmapSpanIsMatchesPerUnit(t *testing.T) {
	t.Parallel()
	perUnit := func(b *dynBitmap, first, n int, want bool) bool {
		for u := first; u < first+n; u++ {
			if b.used(u) != want {
				return false
			}
		}
		return true
	}
	boundaries := []int{0, 1, 62, 63, 64, 65, 127, 128, 191, 192, 253, 254}
	const random = 16
	maps := make([]dynBitmap, 0, 2+2*len(boundaries)+random)
	full := dynBitmap{^uint64(0), ^uint64(0), ^uint64(0), ^uint64(0) >> 1}
	maps = append(maps, dynBitmap{}, full)
	for _, u := range boundaries {
		var one dynBitmap
		one.set(u, 1, true)
		hole := full
		hole.set(u, 1, false)
		maps = append(maps, one, hole)
	}
	rng := rand.New(rand.NewPCG(3604, 1)) //nolint:gosec // G404: a seeded, reproducible test input, not a secret
	for range random {
		maps = append(maps, dynBitmap{rng.Uint64(), rng.Uint64(), rng.Uint64(), rng.Uint64() >> 1})
	}
	for i := range maps {
		b := &maps[i]
		for first := range DynUnitsPerPage {
			for n := 0; first+n <= DynUnitsPerPage; n++ {
				for _, want := range []bool{true, false} {
					if got, ref := b.spanIs(first, n, want), perUnit(b, first, n, want); got != ref {
						t.Fatalf("bitmap %d %#x: spanIs(%d, %d, %v) = %v, per unit %v", i, *b, first, n, want, got, ref)
					}
				}
			}
		}
	}
}
