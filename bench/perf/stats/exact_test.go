package stats

import (
	"math"
	"math/big"
	"strconv"
	"testing"
)

// TestDecimalStringIsExact pins the no-rounding rule of rmp #3284: a value
// whose decimal expansion terminates is written digit for digit, however many
// digits it has; a non-terminating quotient is written as the shortest
// decimal of its nearest float64; nothing is rounded to a few significant
// digits and no binary scaling noise appears.
func TestDecimalStringIsExact(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		r    *big.Rat
		want string
	}{
		{big.NewRat(337917, 2), "168958.5"},                               // a median of two integer ns: never "169000" or "1.69e+05"
		{big.NewRat(123456789012345678, 1), "123456789012345678"},         // beyond float64's 15–17 digits, still exact
		{big.NewRat(1, 1<<20), "0.00000095367431640625"},                  // 2^-20: every digit
		{big.NewRat(3, 20), "0.15"},                                       // (0.1+0.2)/2 computed exactly, never 0.15000000000000002
		{big.NewRat(-7, 4), "-1.75"},                                      //
		{big.NewRat(0, 1), "0"},                                           //
		{big.NewRat(100, 3), "33.333333333333336"},                        // non-terminating: nearest float64, shortest form
		{big.NewRat(1845379500302830, 1000000000000), "1845.37950030283"}, // never 4 significant digits
	} {
		if got := DecimalString(c.r); got != c.want {
			t.Errorf("DecimalString(%s) = %q, want %q", c.r, got, c.want)
		}
	}
}

func TestMedianRatAndRatOf(t *testing.T) {
	t.Parallel()
	vals := []*big.Rat{RatOf(0.2), RatOf(0.1), RatOf(0.3), RatOf(0.4)}
	if got := DecimalString(MedianRat(vals)); got != "0.25" {
		t.Fatalf("median of 0.1..0.4 = %s, want 0.25", got)
	}
	if got := DecimalString(MedianRat([]*big.Rat{big.NewRat(5, 1), big.NewRat(1, 1), big.NewRat(3, 1)})); got != "3" {
		t.Fatalf("odd median = %s, want 3", got)
	}
	if MedianRat(nil) != nil || RatOf(math.NaN()) != nil {
		t.Fatal("empty median or NaN must be nil")
	}
}

// TestRateIsCorrectlyRounded: float64(count)*1e9 rounds once count·1e9
// exceeds 2^53, and the division rounds again; Rate rounds once.
func TestRateIsCorrectlyRounded(t *testing.T) {
	t.Parallel()
	const count, ns = 119505814, 4094721591
	want, _ := new(big.Rat).SetFrac(big.NewInt(count*1e9), big.NewInt(ns)).Float64()
	if got := Rate(count, ns); got != want {
		t.Fatalf("Rate = %v, want %v", got, want)
	}
	// A case where the naive double rounding is wrong.
	found := false
	for c := int64(9007199254); c < 9007199254+2000 && !found; c++ {
		naive := float64(c) * 1e9 / 3
		exact, _ := new(big.Rat).SetFrac(new(big.Int).Mul(big.NewInt(c), big.NewInt(1e9)), big.NewInt(3)).Float64()
		if naive != exact {
			found = true
			if Rate(c, 3) != exact {
				t.Fatalf("Rate(%d, 3) = %v, want %v", c, Rate(c, 3), exact)
			}
		}
	}
	if !found {
		t.Fatal("no double-rounding witness found; widen the search")
	}
	if Rate(5, 0) != 0 {
		t.Fatal("Rate with ns 0 must be 0")
	}
}

// TestSummaryIsCorrectlyRounded: Mean, Variance and Median are the float64
// nearest to their exact values, where streaming float arithmetic drifts.
func TestSummaryIsCorrectlyRounded(t *testing.T) {
	t.Parallel()
	xs := make([]float64, 0, 1001)
	exact := new(big.Rat)
	for i := range 1000 {
		x := 0.1 + float64(i)*1e-3
		xs = append(xs, x)
		exact.Add(exact, new(big.Rat).SetFloat64(x))
	}
	xs = append(xs, 1e17) // cancellation trap for naive sums
	exact.Add(exact, new(big.Rat).SetFloat64(1e17))
	wantMean, _ := exact.Quo(exact, big.NewRat(int64(len(xs)), 1)).Float64()
	s := Summarize(xs)
	if s.Mean != wantMean {
		t.Fatalf("Mean = %s, want %s", strconv.FormatFloat(s.Mean, 'g', -1, 64), strconv.FormatFloat(wantMean, 'g', -1, 64))
	}
	m := Summarize([]float64{0.1, 0.2})
	mid := new(big.Rat).Add(new(big.Rat).SetFloat64(0.1), new(big.Rat).SetFloat64(0.2))
	wantMed, _ := mid.Quo(mid, big.NewRat(2, 1)).Float64()
	if m.Median != wantMed {
		t.Fatalf("Median of 0.1 and 0.2 = %v, want %v (the exact mean, rounded once)", m.Median, wantMed)
	}
	if v := Summarize([]float64{1, 2, 3, 4}).Variance; v != 5.0/3 {
		t.Fatalf("Variance = %v, want %v", v, 5.0/3)
	}
	q8 := Summarize([]float64{2, 4, 4, 4, 5, 5, 7, 9})
	if q := q8.Quantile(0.9); q != 7.6 {
		t.Fatalf("Quantile(0.9) = %v, want 7.6 (q read as 9/10)", q)
	}
	if n := Summarize([]float64{1, math.Inf(1)}); !math.IsNaN(n.Mean) {
		t.Fatalf("Mean with +Inf = %v, want NaN", n.Mean)
	}
}
