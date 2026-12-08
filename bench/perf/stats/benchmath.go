package stats

import (
	"errors"
	"math"
	"math/big"
	"slices"
	"strconv"
)

// This file ports the two statistics benchstat reports beside a median, so
// that the benchmark tools compute and print them exactly instead of relaying
// benchstat's rounded text ("± 3%", "p=0.002"):
//
//   - the confidence interval of a median: the order statistics that bound it
//     (QuantileCI of github.com/aclements/go-moremath/stats, quantileci.go,
//     with binomdist.go, normaldist.go and mathx/choose.go), and the
//     percentage range benchstat derives from them (PctRangeString of
//     golang.org/x/perf/benchmath, sample.go);
//   - the Mann-Whitney U test of two samples (MannWhitneyUTest and UDist of
//     go-moremath/stats, utest.go and udist.go), as benchmath's
//     AssumeNothing.Compare runs it.
//
// Sources: github.com/aclements/go-moremath at
// v0.0.0-20210112150236-f10218a38794 (the version benchstat links) and
// golang.org/x/perf at v0.0.0-20261117185222-4febdb082b2c, both BSD-3-Clause,
// Copyright 2015 and 2009 The Go Authors; notices in THIRD_PARTY_NOTICES.
//
// What is exact and what is not:
//
//   - The interval's order statistics are chosen by benchstat's own float64
//     procedure, ported operation for operation, so they are the order
//     statistics benchstat uses: the procedure is the definition of the
//     interval. The percentage is then computed from the exact sample values
//     and the exact median in rational arithmetic, never rounded.
//   - The U test's p-value is exact (a ratio of integer arrangement counts,
//     ties included) wherever benchstat uses the exact distribution: no ties
//     and both samples of at most 50 values, or ties and at most 25. Beyond
//     those sizes benchstat uses a normal approximation, which is reproduced
//     and is exact only to the float64 it computes.

// CIConfidence is the confidence level benchstat reports intervals at.
const CIConfidence = 0.95

// CompareAlpha is the significance level benchstat compares p against.
const CompareAlpha = 0.05

// medianCIOrders returns the 1-based order statistics [lo, hi] bounding the
// median of n values at CIConfidence; lo < 1 or hi > n means that side is
// unbounded. It is go-moremath's QuantileCI(n, 0.5, confidence), returning
// LoOrder and HiOrder.
func medianCIOrders(n int) (lo, hi int) {
	const q, confidence = 0.5, CIConfidence
	var l, r int
	if n <= 30 { // quantileCIApproxThreshold
		pmf := func(k int) float64 { return binomPMF(n, q, k) }
		x := int(math.Ceil(float64(n+1)*q) - 1)
		accum := pmf(x)
		l, r = x, x+1
		lp, rp := pmf(l-1), pmf(r)
		for accum < confidence && (lp > 0 || rp > 0) {
			if lp >= rp { // left bias
				accum += lp
				l--
				lp = pmf(l - 1)
			} else {
				accum += rp
				r++
				rp = pmf(r)
			}
		}
	} else {
		mu, sigma := float64(n)*q, math.Sqrt(float64(n)*q*(1-q))
		alpha := (1 - confidence) / 2
		l1 := normInvCDF(mu, sigma, alpha)
		r1 := 2*mu - l1
		l = int(math.Floor(math.Floor(l1-0.5)+0.5)) + 1
		r = int(math.Floor(math.Ceil(r1-0.5)+0.5)) + 1
		cdf := func(l, r int) float64 {
			return normCDF(mu, sigma, float64(r)-0.5) - normCDF(mu, sigma, float64(l)-0.5)
		}
		conf := cdf(l, r)
		if aBiased := cdf(l, r-1); aBiased >= confidence && aBiased < conf {
			r--
		}
	}
	return max(l, 0), min(r, n+1)
}

// binomPMF is go-moremath's BinomialDist{N: n, P: p}.PMF(k).
func binomPMF(n int, p float64, k int) float64 {
	if k < 0 || k > n {
		return 0
	}
	return chooseF(n, k) * math.Pow(p, float64(k)) * math.Pow(1-p, float64(n-k))
}

// chooseF is go-moremath's mathx.Choose: exact up to n = 20, else
// exp(lgamma) like the original.
func chooseF(n, k int) float64 {
	if k == 0 || k == n {
		return 1
	}
	if k < 0 || n < k {
		return 0
	}
	if n <= 20 {
		numer := int64(1)
		for n1 := int64(n - (k - 1)); n1 <= int64(n); n1++ {
			numer *= n1
		}
		denom := int64(1)
		for i := int64(2); i <= int64(k); i++ {
			denom *= i
		}
		return float64(numer / denom)
	}
	a, _ := math.Lgamma(float64(n + 1))
	b, _ := math.Lgamma(float64(k + 1))
	c, _ := math.Lgamma(float64(n - k + 1))
	return math.Exp(a - b - c)
}

// normCDF is go-moremath's NormalDist{mu, sigma}.CDF(x).
func normCDF(mu, sigma, x float64) float64 {
	return math.Erfc(-(x-mu)/(sigma*math.Sqrt2)) / 2
}

// normInvCDF is go-moremath's NormalDist{mu, sigma}.InvCDF(p) (Acklam's
// algorithm with one refinement step) for 0 < p < 1.
func normInvCDF(mu, sigma, p float64) float64 {
	const (
		a1 = -3.969683028665376e+01
		a2 = 2.209460984245205e+02
		a3 = -2.759285104469687e+02
		a4 = 1.383577518672690e+02
		a5 = -3.066479806614716e+01
		a6 = 2.506628277459239e+00

		b1 = -5.447609879822406e+01
		b2 = 1.615858368580409e+02
		b3 = -1.556989798598866e+02
		b4 = 6.680131188771972e+01
		b5 = -1.328068155288572e+01

		c1 = -7.784894002430293e-03
		c2 = -3.223964580411365e-01
		c3 = -2.400758277161838e+00
		c4 = -2.549732539343734e+00
		c5 = 4.374664141464968e+00
		c6 = 2.938163982698783e+00

		d1 = 7.784695709041462e-03
		d2 = 3.224671290700398e-01
		d3 = 2.445134137142996e+00
		d4 = 3.754408661907416e+00

		plow  = 0.02425
		phigh = 1 - plow
	)
	var x float64
	switch {
	case p < plow:
		q := math.Sqrt(-2 * math.Log(p))
		x = (((((c1*q+c2)*q+c3)*q+c4)*q+c5)*q + c6) /
			((((d1*q+d2)*q+d3)*q+d4)*q + 1)
	case phigh < p:
		q := math.Sqrt(-2 * math.Log(1-p))
		x = -(((((c1*q+c2)*q+c3)*q+c4)*q+c5)*q + c6) /
			((((d1*q+d2)*q+d3)*q+d4)*q + 1)
	default:
		q := p - 0.5
		r := q * q
		x = (((((a1*r+a2)*r+a3)*r+a4)*r+a5)*r + a6) * q /
			(((((b1*r+b2)*r+b3)*r+b4)*r+b5)*r + 1)
	}
	e := 0.5*math.Erfc(-x/math.Sqrt2) - p
	u := e * math.Sqrt(2*math.Pi) * math.Exp(x*x/2)
	x -= u / (1 + x*u/2)
	return x*sigma + mu
}

// MedianCI returns the exact median of vals and the confidence interval of
// that median as benchstat reports it, without rounding: "∞" when the sample
// is too small for a bounded interval, "?" when a bound's sign differs from
// the median's, "0%" for a zero median, else max(hi/median − 1,
// 1 − lo/median)·100 written by DecimalString followed by "%". vals is sorted
// in place; an empty vals returns (nil, "∞").
func MedianCI(vals []*big.Rat) (*big.Rat, string) {
	med := MedianRat(vals) // sorts vals
	if med == nil {
		return nil, "∞"
	}
	lo, hi := medianCIOrders(len(vals))
	if lo < 1 || hi > len(vals) {
		return med, "∞"
	}
	l, h := vals[lo-1], vals[hi-1]
	if med.Sign() != l.Sign() || med.Sign() != h.Sign() {
		return med, "?"
	}
	if med.Sign() == 0 {
		return med, "0%"
	}
	one := big.NewRat(1, 1)
	up := new(big.Rat).Sub(new(big.Rat).Quo(h, med), one)
	down := new(big.Rat).Sub(one, new(big.Rat).Quo(l, med))
	v := up
	if down.Cmp(up) > 0 {
		v = down
	}
	return med, DecimalString(v.Mul(v, big.NewRat(100, 1))) + "%"
}

// errSamplesEqual and errSampleSize mirror go-moremath's U-test errors.
var (
	errSamplesEqual = errors.New("stats: all samples are equal")
	errSampleSize   = errors.New("stats: sample is too small")
)

// UTest returns the two-sided p-value of the Mann-Whitney U test of x1
// against x2, as benchmath's AssumeNothing.Compare computes it: 1 when the
// test cannot run (an empty sample, or every value equal), and exact (see the
// file comment) when exact is true.
func UTest(x1, x2 []*big.Rat) (p *big.Rat, exact bool) {
	p, exact, err := uTest(x1, x2)
	if err != nil {
		return big.NewRat(1, 1), true
	}
	return p, exact
}

func uTest(x1, x2 []*big.Rat) (*big.Rat, bool, error) {
	n1, n2 := len(x1), len(x2)
	if n1 == 0 || n2 == 0 {
		return nil, false, errSampleSize
	}
	type lv struct {
		v     *big.Rat
		first bool
	}
	merged := make([]lv, 0, n1+n2)
	for _, v := range x1 {
		merged = append(merged, lv{v, true})
	}
	for _, v := range x2 {
		merged = append(merged, lv{v, false})
	}
	slices.SortStableFunc(merged, func(a, b lv) int { return a.v.Cmp(b.v) })
	// Twice the rank sum of x1 (ranks of tied values are averaged, so twice
	// them are integers), and the tie group sizes.
	var twoR1 int64
	var t []int
	ties := false
	for i := 0; i < len(merged); {
		j, nx1 := i, 0
		for ; j < len(merged) && merged[j].v.Cmp(merged[i].v) == 0; j++ {
			if merged[j].first {
				nx1++
			}
		}
		// ranks i+1 … j, mean (i+1+j)/2
		twoR1 += int64(i+1+j) * int64(nx1)
		t = append(t, j-i)
		if j-i > 1 {
			ties = true
		}
		i = j
	}
	twoU1 := twoR1 - int64(n1*(n1+1))
	twoU2 := 2*int64(n1*n2) - twoU1
	twoUsmall := min(twoU1, twoU2)
	if (!ties && n1 <= 50 && n2 <= 50) || (ties && n1 <= 25 && n2 <= 25) {
		if len(t) == 1 {
			return nil, false, errSamplesEqual
		}
		if twoU1 == twoU2 {
			return big.NewRat(1, 1), true, nil
		}
		var count *big.Int
		if ties {
			count = tiesCount(int(twoUsmall), n1, t)
		} else {
			count = noTiesCount(n1, n2, int(twoUsmall/2))
		}
		total := new(big.Int).Binomial(int64(n1+n2), int64(n1))
		p := new(big.Rat).SetFrac(count.Lsh(count, 1), total)
		return p, true, nil
	}
	// Normal approximation with tie and continuity correction.
	tc := 0
	for _, x := range t {
		tc += x*x*x - x
	}
	nn := float64(n1 + n2)
	mu := float64(n1*n2) / 2
	sigma := math.Sqrt(float64(n1*n2) * ((nn + 1) - float64(tc)/(nn*(nn-1))) / 12)
	if sigma == 0 {
		return nil, false, errSamplesEqual
	}
	numer := float64(twoU1)/2 - mu
	switch {
	case numer > 0:
		numer -= 0.5
	case numer < 0:
		numer += 0.5
	}
	z := numer / sigma
	c := normCDF(0, 1, z)
	pf := 2 * math.Min(c, 1-c)
	return new(big.Rat).SetFloat64(pf), false, nil
}

// noTiesCount returns the number of arrangements of n1 and n2 distinct values
// whose U statistic of the first sample is at most u: the recurrence
// c(n, m, U) = c(n−1, m, U−m) + c(n, m−1, U) of go-moremath's UDist.p, in
// integers.
func noTiesCount(n1, n2, u int) *big.Int {
	// c[n][U] for the current m.
	c := make([][]*big.Int, n1+1)
	for n := range c {
		c[n] = make([]*big.Int, u+1)
		for k := range c[n] {
			c[n][k] = new(big.Int)
		}
	}
	for n := range c {
		c[n][0].SetInt64(1) // m = 0: one arrangement of n values, U = 0
	}
	for m := 1; m <= n2; m++ {
		// Ascending n: c[n-1] already holds m, c[n] still holds m−1.
		for n := 1; n <= n1; n++ {
			for k := u; k >= 0; k-- {
				if k-m >= 0 {
					c[n][k].Add(c[n][k], c[n-1][k-m])
				}
			}
		}
	}
	sum := new(big.Int)
	for _, x := range c[n1] {
		sum.Add(sum, x)
	}
	return sum
}

// tiesCount returns the number of arrangements of the tie groups t whose
// twice-U statistic of a first sample of n1 values is at most twoU:
// go-moremath's makeUmemo, in integers.
func tiesCount(twoU, n1 int, t []int) *big.Int {
	type ukey struct{ n1, twoU int }
	k := len(t)
	a := make([]int, k+1)
	a[1] = t[0]
	for i := 2; i <= k; i++ {
		a[i] = a[i-1] + t[i-2] + t[i-1]
	}
	twoUmin := func(n1 int, t []int) int {
		u, n := -n1*n1, n1
		for i := 1; i <= len(t); i++ {
			x := min(n, t[i-1])
			u += x * a[i]
			n -= x
		}
		return u
	}
	twoUmax := func(n1 int, t []int) int {
		u, n := -n1*n1, n1
		for i := len(t); i > 0; i-- {
			x := min(n, t[i-1])
			u += x * a[i]
			n -= x
		}
		return u
	}
	choose := func(n, r int) *big.Int {
		if r < 0 || r > n {
			return new(big.Int)
		}
		return new(big.Int).Binomial(int64(n), int64(r))
	}
	memo := make([]map[ukey]*big.Int, k+1)
	memo[k] = map[ukey]*big.Int{{n1, twoU}: nil}
	tsum := 0
	for _, x := range t {
		tsum += x
	}
	for i := k - 1; i >= 2; i-- {
		tsum -= t[i]
		memo[i] = make(map[ukey]*big.Int)
		for nxt := range memo[i+1] {
			lo, hi := max(0, nxt.n1-tsum), min(nxt.n1, t[i])
			for r := lo; r <= hi; r++ {
				u := nxt.twoU - r*(a[i+1]-2*nxt.n1+r)
				n := nxt.n1 - r
				if twoUmin(n, t[:i]) <= u && u <= twoUmax(n, t[:i]) {
					memo[i][ukey{n, u}] = nil
				}
			}
		}
	}
	n2 := t[0] + t[1]
	for key := range memo[2] {
		sum := new(big.Int)
		lo := max(0, key.n1-t[0])
		hi := (key.twoU - key.n1*(t[0]-key.n1)) / n2
		for r := lo; r <= hi; r++ {
			sum.Add(sum, new(big.Int).Mul(choose(t[0], key.n1-r), choose(t[1], r)))
		}
		memo[2][key] = sum
	}
	tsum = t[0]
	for i := 3; i <= k; i++ {
		tsum += t[i-2]
		for key := range memo[i] {
			sum := new(big.Int)
			lo, hi := max(0, key.n1-tsum), min(key.n1, t[i-1])
			for r := lo; r <= hi; r++ {
				u := key.twoU - r*(a[i]-2*key.n1+r)
				n := key.n1 - r
				x, ok := memo[i-1][ukey{n, u}]
				switch {
				case ok:
				case twoUmax(n, t[:i-1]) < u:
					x = choose(tsum, n)
				default:
					x = new(big.Int)
				}
				sum.Add(sum, new(big.Int).Mul(x, choose(t[i-1], r)))
			}
			memo[i][key] = sum
		}
	}
	return memo[k][ukey{n1, twoU}]
}

// SizeLabel writes two sample sizes as benchstat labels them: "n=6" when
// equal, else "n=6+5".
func SizeLabel(n1, n2 int) string {
	n := "n=" + strconv.Itoa(n1)
	if n1 != n2 {
		n += "+" + strconv.Itoa(n2)
	}
	return n
}

// PString writes a p-value and the sample sizes as benchstat labels them
// ("p=… n=6", "p=… n=6+5"), with p exact (DecimalString).
func PString(p *big.Rat, n1, n2 int) string {
	return "p=" + DecimalString(p) + " " + SizeLabel(n1, n2)
}
