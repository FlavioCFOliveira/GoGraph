package randgen

import (
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// frequencyDraws is the sample size of the category-frequency test.
const frequencyDraws = 100_000

// TestCategoryFrequencies checks that each bias category is drawn with a
// frequency within ±30 % of its configured weight over 100 000 draws, for the
// integer, unsigned and float generators.
func TestCategoryFrequencies(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	// The specified weights (BiasedNumbers, plus the float special share),
	// written out here rather than read from the implementation's tables.
	specInt := [numCategories]int{catLeft: 1, catRight: 1, catNearEnds: 20, catZero: 5, catProportion: 10, catBits: 10, catUniform: 53}
	specFloat := [numCategories]int{catLeft: 1, catRight: 1, catNearEnds: 20, catZero: 5, catProportion: 10, catBits: 10, catSpecial: 5, catUniform: 48}
	cases := []struct {
		name    string
		weights *[numCategories]int
		draw    func() category
	}{
		{"int64", &specInt, func() category { _, c := int64Cat(r, -1000, 1_000_000); return c }},
		{"uint64", &specInt, func() category { _, c := uint64Cat(r, 0, math.MaxUint64); return c }},
		{"float64", &specFloat, func() category { _, c := float64Cat(r, math.Inf(-1), math.Inf(1)); return c }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got [numCategories]int
			for range frequencyDraws {
				got[tc.draw()]++
			}
			for c := range numCategories {
				want := float64(tc.weights[c]) / 100 * frequencyDraws
				if want == 0 {
					if got[c] != 0 {
						t.Errorf("category %d: %d draws, weight 0", c, got[c])
					}
					continue
				}
				if f := float64(got[c]); f < want*0.7 || f > want*1.3 {
					t.Errorf("category %d: %d draws, want %.0f ±30%%", c, got[c], want)
				}
			}
		})
	}
}

// TestInt64Categories checks, over ranges that include the extremes of int64,
// that every value lies in its range and has the property of its category.
func TestInt64Categories(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ranges := []struct{ lo, hi int64 }{
		{math.MinInt64, math.MaxInt64}, {-1000, 1000}, {5, 5}, {7, 8}, {10, 100},
		{-100, -10}, {math.MaxInt64 - 3, math.MaxInt64}, {math.MinInt64, math.MinInt64 + 2},
	}
	for _, rg := range ranges {
		for range 20_000 {
			v, c := int64Cat(r, rg.lo, rg.hi)
			if v < rg.lo || v > rg.hi {
				t.Fatalf("[%d, %d]: %d out of range (category %d)", rg.lo, rg.hi, v, c)
			}
			// Distances in uint64: exact for every lo <= v <= hi.
			fromLo, toHi := uint64(v)-uint64(rg.lo), uint64(rg.hi)-uint64(v)
			switch c {
			case catLeft:
				if v != rg.lo {
					t.Fatalf("[%d, %d]: left category gave %d", rg.lo, rg.hi, v)
				}
			case catRight:
				if v != rg.hi {
					t.Fatalf("[%d, %d]: right category gave %d", rg.lo, rg.hi, v)
				}
			case catNearEnds:
				if fromLo > maxNearSteps && toHi > maxNearSteps {
					t.Fatalf("[%d, %d]: near-ends category gave %d", rg.lo, rg.hi, v)
				}
			case catZero:
				if rg.lo <= 0 && rg.hi >= 0 && (v < -4 || v > 4) {
					t.Fatalf("[%d, %d]: zero category gave %d", rg.lo, rg.hi, v)
				}
			}
		}
	}
}

// TestUint64Categories is TestInt64Categories for Uint64.
func TestUint64Categories(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ranges := []struct{ lo, hi uint64 }{
		{0, math.MaxUint64}, {0, 10}, {3, 3}, {math.MaxUint64 - 2, math.MaxUint64}, {100, 200},
	}
	for _, rg := range ranges {
		for range 20_000 {
			v, c := uint64Cat(r, rg.lo, rg.hi)
			if v < rg.lo || v > rg.hi {
				t.Fatalf("[%d, %d]: %d out of range", rg.lo, rg.hi, v)
			}
			switch {
			case c == catLeft && v != rg.lo, c == catRight && v != rg.hi,
				c == catNearEnds && v-rg.lo > maxNearSteps && rg.hi-v > maxNearSteps,
				c == catZero && rg.lo == 0 && v > 4:
				t.Fatalf("[%d, %d]: category %d gave %d", rg.lo, rg.hi, c, v)
			}
		}
	}
}

// TestFloat64Categories checks that every float lies in its range, that NaN
// appears only for the full range, and the left, right, near-ends, zero and
// special categories.
func TestFloat64Categories(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	inf := math.Inf(1)
	ranges := []struct{ lo, hi float64 }{
		{-inf, inf}, {-1, 1}, {0, 1}, {-180, 180}, {1e300, inf}, {-inf, -1e-300},
		{2.5, 2.5}, {0, math.SmallestNonzeroFloat64}, {-math.MaxFloat64, math.MaxFloat64},
	}
	sawNaN := false
	for _, rg := range ranges {
		full := math.IsInf(rg.lo, -1) && math.IsInf(rg.hi, 1)
		for range 20_000 {
			v, c := float64Cat(r, rg.lo, rg.hi)
			if math.IsNaN(v) {
				if !full || c != catSpecial {
					t.Fatalf("[%g, %g]: NaN from category %d", rg.lo, rg.hi, c)
				}
				sawNaN = true
				continue
			}
			if v < rg.lo || v > rg.hi {
				t.Fatalf("[%g, %g]: %g out of range (category %d)", rg.lo, rg.hi, v, c)
			}
			if rg.lo == rg.hi {
				continue
			}
			ulpsLo, ulpsHi := toOrdered(v)-toOrdered(rg.lo), toOrdered(rg.hi)-toOrdered(v)
			switch {
			case c == catLeft && v != rg.lo, c == catRight && v != rg.hi,
				c == catNearEnds && (ulpsLo == 0 || ulpsLo > maxNearSteps) && (ulpsHi == 0 || ulpsHi > maxNearSteps),
				c == catZero && rg.lo <= 0 && rg.hi >= 0 && math.Abs(v) > 4*math.SmallestNonzeroFloat64:
				t.Fatalf("[%g, %g]: category %d gave %g", rg.lo, rg.hi, c, v)
			case c == catSpecial && !isSpecial(v):
				t.Fatalf("[%g, %g]: special category gave %g", rg.lo, rg.hi, v)
			}
		}
	}
	if !sawNaN {
		t.Fatal("the full range never produced NaN")
	}
}

// isSpecial reports whether v is a catSpecial candidate. Every range of
// TestFloat64Categories holds one, so the uniform fallback never runs there.
func isSpecial(v float64) bool {
	for _, s := range floatSpecials {
		if math.Float64bits(s) == math.Float64bits(v) {
			return true
		}
	}
	return false
}

// TestOrderedFloatBijection checks that toOrdered preserves order and
// fromOrdered inverts it on neighbours of the special values.
func TestOrderedFloatBijection(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range 10_000 {
		a := Float64(r, math.Inf(-1), math.Inf(1))
		b := Float64(r, math.Inf(-1), math.Inf(1))
		if math.IsNaN(a) || math.IsNaN(b) {
			continue
		}
		if math.Float64bits(fromOrdered(toOrdered(a))) != math.Float64bits(a) {
			t.Fatalf("round trip of %g", a)
		}
		if a < b && toOrdered(a) >= toOrdered(b) {
			t.Fatalf("order of %g < %g lost", a, b)
		}
	}
	if toOrdered(math.Copysign(0, -1))+1 != toOrdered(0) {
		t.Fatal("-0 does not sort just below +0")
	}
}
