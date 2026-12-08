package stats

import (
	"encoding/csv"
	"fmt"
	"math"
	"math/big"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// bruteP is an independent exact oracle for the two-sided U-test p-value:
// it enumerates every assignment of the pooled values to the first sample,
// computes each assignment's U with averaged ranks, and counts those whose U
// is at most the observed smaller U (the test's p = 2·P[U ≤ Usmall], 1 when
// U1 = U2).
func bruteP(x1, x2 []int64) *big.Rat {
	all := slices.Concat(x1, x2)
	n1, n := len(x1), len(x1)+len(x2)
	sorted := slices.Clone(all)
	slices.Sort(sorted)
	twoRank := func(v int64) int64 { // twice the averaged rank
		lo, _ := slices.BinarySearch(sorted, v)
		hi := lo
		for hi < n && sorted[hi] == v {
			hi++
		}
		return int64(lo + 1 + hi)
	}
	twoU := func(idx []int) int64 {
		var r int64
		for _, i := range idx {
			r += twoRank(all[i])
		}
		return r - int64(n1*(n1+1))
	}
	obs := make([]int, n1)
	for i := range obs {
		obs[i] = i
	}
	u1 := twoU(obs)
	u2 := 2*int64(n1*(n-n1)) - u1
	if u1 == u2 {
		return big.NewRat(1, 1)
	}
	small := min(u1, u2)
	var count, total int64
	var rec func(start int, idx []int)
	rec = func(start int, idx []int) {
		if len(idx) == n1 {
			total++
			if twoU(idx) <= small {
				count++
			}
			return
		}
		for i := start; i <= n-(n1-len(idx)); i++ {
			rec(i+1, append(idx, i))
		}
	}
	rec(0, nil)
	return big.NewRat(2*count, total)
}

func ratsOf(xs []int64) []*big.Rat {
	out := make([]*big.Rat, len(xs))
	for i, x := range xs {
		out[i] = big.NewRat(x, 1)
	}
	return out
}

// TestUTestIsExact: in benchstat's exact regime, the p-value equals the
// enumeration oracle as a rational, with and without ties.
func TestUTestIsExact(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: seeded test data
	for trial := range 300 {
		n1, n2 := 1+r.IntN(7), 1+r.IntN(7)
		span := int64(3 + r.IntN(40)) // small spans force ties
		x1, x2 := make([]int64, n1), make([]int64, n2)
		for i := range x1 {
			x1[i] = r.Int64N(span)
		}
		for i := range x2 {
			x2[i] = r.Int64N(span) + int64(r.IntN(3))
		}
		p, exact, err := uTest(ratsOf(x1), ratsOf(x2))
		if err != nil {
			continue // every value equal: benchstat reports p = 1
		}
		if !exact {
			t.Fatalf("trial %d: small samples must use the exact distribution", trial)
		}
		if want := bruteP(x1, x2); p.Cmp(want) != 0 {
			t.Fatalf("trial %d %v %v: p = %s, want %s", trial, x1, x2, p.RatString(), want.RatString())
		}
	}
	if p, _ := UTest(ratsOf([]int64{5, 5}), ratsOf([]int64{5})); p.Cmp(big.NewRat(1, 1)) != 0 {
		t.Fatalf("all-equal samples: p = %s, want 1", p.RatString())
	}
}

// TestMedianCIPercentIsExact pins the interval percentage on a hand case:
// 6 values give orders 1 and 6 at 95 %, so the range is max(hi/m − 1,
// 1 − lo/m) with m the exact median.
func TestMedianCIPercentIsExact(t *testing.T) {
	t.Parallel()
	if lo, hi := medianCIOrders(6); lo != 1 || hi != 6 {
		t.Fatalf("orders for n=6 = %d, %d; want 1, 6", lo, hi)
	}
	if lo, hi := medianCIOrders(5); lo >= 1 && hi <= 5 {
		t.Fatalf("n=5 must be unbounded, got %d, %d", lo, hi)
	}
	m, ci := MedianCI(ratsOf([]int64{90, 100, 101, 103, 107, 120}))
	// median 102; up 120/102 − 1 = 3/17, down 1 − 90/102 = 2/17 → 300/17 %
	if m.Cmp(big.NewRat(102, 1)) != 0 || ci != DecimalString(big.NewRat(300, 17))+"%" {
		t.Fatalf("MedianCI = %s, %q", m.RatString(), ci)
	}
	if _, ci := MedianCI(ratsOf([]int64{1, 2, 3})); ci != "∞" {
		t.Fatalf("n=3 CI %q, want ∞", ci)
	}
	if _, ci := MedianCI(ratsOf([]int64{-1, 1, 1, 1, 1, 1})); ci != "?" {
		t.Fatalf("mixed signs CI %q, want ?", ci)
	}
}

// TestAgreesWithBenchstat cross-checks the port against the benchstat binary
// on random samples covering both interval procedures (n ≤ 30 and n > 30) and
// both p regimes (exact and normal approximation, with and without ties):
// every median, interval and p-value must equal benchstat's to its printed
// precision. It needs benchstat on PATH.
func TestAgreesWithBenchstat(t *testing.T) {
	t.Parallel()
	bin, err := exec.LookPath("benchstat")
	if err != nil {
		t.Skip("benchstat not on PATH")
	}
	r := rand.New(rand.NewPCG(3, 4)) //nolint:gosec // G404: seeded test data
	dir := t.TempDir()
	type sample struct{ a, b []int64 }
	cases := make([]sample, 0, 44)
	for _, n := range []int{6, 7, 9, 12, 20, 25, 30, 31, 40, 55, 70} {
		for range 4 {
			span := []int64{30, 1000000}[r.IntN(2)]
			a, b := make([]int64, n), make([]int64, n-r.IntN(3))
			for i := range a {
				a[i] = 1000 + r.Int64N(span)
			}
			shift := int64(r.IntN(3)) * span / 4
			for i := range b {
				b[i] = 1000 + r.Int64N(span) + shift
			}
			cases = append(cases, sample{a, b})
		}
	}
	var fa, fb strings.Builder
	for i, c := range cases {
		for _, v := range c.a {
			fmt.Fprintf(&fa, "BenchmarkC%d\t1\t%d x/op\n", i, v)
		}
		for _, v := range c.b {
			fmt.Fprintf(&fb, "BenchmarkC%d\t1\t%d x/op\n", i, v)
		}
	}
	for f, s := range map[string]string{"a.txt": fa.String(), "b.txt": fb.String()} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(bin, "-format", "csv", "a.txt", "b.txt") //nolint:gosec // G204: the benchstat on PATH
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	cr := csv.NewReader(strings.NewReader(string(out)))
	cr.FieldsPerRecord = -1
	rows, err := cr.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, row := range rows {
		var i int
		if len(row) < 7 || !strings.HasPrefix(row[0], "C") {
			continue
		}
		if _, err := fmt.Sscanf(row[0], "C%d", &i); err != nil {
			continue
		}
		c := cases[i]
		seen++
		for side, vals := range [][]int64{c.a, c.b} {
			m, ci := MedianCI(ratsOf(vals))
			center, pct := row[1+2*side], row[2+2*side]
			bc, _ := new(big.Rat).SetString(center)
			mf, _ := m.Float64()
			bf, _ := bc.Float64()
			if math.Abs(mf-bf) > 1e-9*math.Abs(mf) {
				t.Errorf("C%d side %d: median %s, benchstat %s", i, side, m.RatString(), center)
			}
			mine, ok1 := new(big.Rat).SetString(strings.TrimSuffix(ci, "%"))
			theirs, ok2 := new(big.Rat).SetString(strings.TrimSuffix(pct, "%"))
			switch {
			case !ok1 || !ok2:
				if ci != pct {
					t.Errorf("C%d side %d (n=%d): CI %q, benchstat %q", i, side, len(vals), ci, pct)
				}
			case new(big.Rat).Abs(new(big.Rat).Sub(mine, theirs)).Cmp(big.NewRat(1, 2)) > 0:
				t.Errorf("C%d side %d (n=%d): CI %s, benchstat %s", i, side, len(vals), ci, pct)
			}
		}
		p, _ := UTest(ratsOf(c.a), ratsOf(c.b))
		ps, _, _ := strings.Cut(strings.TrimPrefix(row[6], "p="), " ")
		bp, ok := new(big.Rat).SetString(ps)
		if !ok || new(big.Rat).Abs(new(big.Rat).Sub(p, bp)).Cmp(big.NewRat(1, 2000)) > 0 {
			t.Errorf("C%d (n=%d+%d): p %s, benchstat %q", i, len(c.a), len(c.b), DecimalString(p), row[6])
		}
		if want := " " + SizeLabel(len(c.a), len(c.b)); !strings.HasSuffix(row[6], want) {
			t.Errorf("C%d: sizes %q vs %q", i, want, row[6])
		}
	}
	if seen != len(cases) {
		t.Fatalf("benchstat reported %d of %d cases", seen, len(cases))
	}
}
