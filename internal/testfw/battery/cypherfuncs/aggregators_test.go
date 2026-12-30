package cypherfuncs_test

import (
	"errors"
	"math"
	"math/big"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/exactsum"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
)

// aggOutcome is a naive aggregate: a value, or an error; equiv compares
// under equivalence (min, max and percentileDisc over mixed representations),
// tol is an absolute tolerance for a float.
type aggOutcome struct {
	v     expr.Value
	err   bool
	equiv bool
	tol   float64
}

// genGroup draws one group: empty, all-null, numbers with the integer
// extremes and NaN, durations (only when durations is set: the comparison model of
// min and max has none), or mixed kinds.
func genGroup(r *rand.Rand, durations bool) []expr.Value {
	n := r.IntN(12)
	if r.IntN(8) == 0 {
		n = 0
	}
	kind := r.IntN(4)
	out := make([]expr.Value, n)
	for i := range out {
		switch {
		case r.IntN(6) == 0:
			out[i] = expr.Null
		case kind < 2 || kind == 3 && r.IntN(3) != 0:
			out[i] = genNumber(r)
		case durations && (kind == 2 || r.IntN(4) == 0):
			out[i] = genDuration(r)
		default:
			out[i] = genScalar(r)
		}
	}
	return out
}

func nums(vals []expr.Value) []expr.Value {
	var out []expr.Value
	for _, v := range vals {
		switch v.(type) {
		case expr.IntegerValue, expr.FloatValue:
			out = append(out, v)
		}
	}
	return out
}

// typed gives a naive aggregate over numbers its type rule (rmp #3919): a value that
// is neither null nor a number is an error, but for a group of durations alone when
// durations is given.
func typed(naive, durations func([]expr.Value) aggOutcome) func([]expr.Value) aggOutcome {
	return func(vals []expr.Value) aggOutcome {
		numbers, durs, others := len(nums(vals)), 0, 0
		for _, v := range vals {
			switch v.(type) {
			case expr.IntegerValue, expr.FloatValue:
			case expr.DurationValue:
				durs++
			default:
				if !expr.IsNull(v) {
					others++
				}
			}
		}
		switch {
		case others > 0, durs > 0 && (numbers > 0 || durations == nil):
			return aggOutcome{err: true}
		case durs > 0:
			return durations(vals)
		}
		return naive(vals)
	}
}

// naiveDurationSum adds the durations of vals component by component. The components
// genDuration draws are far from the int64 range.
func naiveDurationSum(vals []expr.Value) (sum expr.DurationValue, n int) {
	var nanos int64
	for _, v := range vals {
		d, ok := v.(expr.DurationValue)
		if !ok {
			continue
		}
		sum.Months += d.Months
		sum.Days += d.Days
		sum.Seconds += d.Seconds
		nanos += int64(d.Nanos)
		n++
	}
	return expr.NewDuration(sum.Months, sum.Days, sum.Seconds+nanos/1e9, int32(nanos%1e9)), n
}

func hasNaN(vals []expr.Value) bool {
	return slices.ContainsFunc(vals, func(v expr.Value) bool {
		f, ok := v.(expr.FloatValue)
		return ok && math.IsNaN(float64(f))
	})
}

// naiveSum follows the SumAgg contract (cypher/funcs godoc): integers summed
// exactly until the first float, which promotes the sum; an integer prefix
// leaving the int64 range fails; nulls are skipped; no input
// sums to integer 0.
func naiveSum(vals []expr.Value) aggOutcome {
	ns := nums(vals)
	acc := new(big.Int)
	for _, v := range ns {
		i, ok := v.(expr.IntegerValue)
		if !ok {
			break
		}
		if !acc.Add(acc, big.NewInt(int64(i))).IsInt64() {
			return aggOutcome{err: true}
		}
	}
	return naiveExactSum(vals)
}

// naiveExactSum follows the sum() of the engine (internal/exactsum, rmp #4166): the exact
// total of the integers, an error when it leaves the int64 range, and a float when there is
// one among them.
func naiveExactSum(vals []expr.Value) aggOutcome {
	ns := nums(vals)
	acc := new(big.Int)
	promoted := false
	var mag float64
	for _, v := range ns {
		if i, ok := v.(expr.IntegerValue); ok {
			acc.Add(acc, big.NewInt(int64(i)))
			continue
		}
		promoted = true
	}
	if !promoted && !acc.IsInt64() {
		return aggOutcome{err: true}
	}
	if !promoted {
		return aggOutcome{v: expr.IntegerValue(acc.Int64())}
	}
	if hasNaN(ns) {
		return aggOutcome{v: expr.FloatValue(math.NaN())}
	}
	exact := new(big.Float).SetPrec(4096)
	pos, neg := false, false
	for _, v := range ns {
		f := toF(v)
		switch {
		case math.IsInf(f, 1):
			pos = true
			continue
		case math.IsInf(f, -1):
			neg = true
			continue
		}
		exact.Add(exact, new(big.Float).SetFloat64(f))
		mag += math.Abs(f)
	}
	switch {
	case pos && neg:
		return aggOutcome{v: expr.FloatValue(math.NaN())}
	case pos:
		return aggOutcome{v: expr.FloatValue(math.Inf(1))}
	case neg:
		return aggOutcome{v: expr.FloatValue(math.Inf(-1))}
	}
	s, _ := exact.Float64()
	return aggOutcome{v: expr.FloatValue(s), tol: float64(len(ns)+2) * 0x1p-52 * mag}
}

func naiveAvg(vals []expr.Value) aggOutcome {
	ns := nums(vals)
	if len(ns) == 0 {
		return aggOutcome{v: expr.Null}
	}
	if hasNaN(ns) {
		return aggOutcome{v: expr.FloatValue(math.NaN())}
	}
	exact := new(big.Float).SetPrec(4096)
	var mag float64
	inf := 0.0
	for _, v := range ns {
		f := toF(v)
		if math.IsInf(f, 0) {
			if inf != 0 && inf != f {
				return aggOutcome{v: expr.FloatValue(math.NaN())}
			}
			inf = f
			continue
		}
		exact.Add(exact, new(big.Float).SetPrec(4096).SetFloat64(f))
		mag += math.Abs(f)
	}
	if inf != 0 {
		return aggOutcome{v: expr.FloatValue(inf)}
	}
	mean, _ := new(big.Float).SetPrec(4096).Quo(exact, new(big.Float).SetInt64(int64(len(ns)))).Float64()
	return aggOutcome{v: expr.FloatValue(mean), tol: float64(len(ns)+2)*0x1p-52*mag/float64(len(ns)) + 4*0x1p-52*math.Abs(mean)}
}

// naiveMinMax uses orderability (TCK Aggregation2) over the non-null values.
func naiveMinMax(vals []expr.Value, isMax bool) aggOutcome {
	var best expr.Value
	for _, v := range vals {
		if expr.IsNull(v) {
			continue
		}
		if best == nil {
			best = v
			continue
		}
		c := cyphergen.Order(cyphergen.FromEngine(v), cyphergen.FromEngine(best))
		if (isMax && c > 0) || (!isMax && c < 0) {
			best = v
		}
	}
	if best == nil {
		return aggOutcome{v: expr.Null}
	}
	return aggOutcome{v: best, equiv: true}
}

// naiveStdDev is the two-pass standard deviation of the numeric values:
// sample (n-1) or population (n), null without a value and 0.0 for one.
func naiveStdDev(vals []expr.Value, sample bool) aggOutcome {
	ns := nums(vals)
	switch len(ns) {
	case 0:
		return aggOutcome{v: expr.Null}
	case 1:
		return aggOutcome{v: expr.FloatValue(0)}
	}
	for _, v := range ns {
		if f := toF(v); math.IsNaN(f) || math.Abs(f) > 1e150 {
			// Not compared: NaN/Inf propagation and squares beyond float64's
			// range are each algorithm's own (Welford against two-pass).
			return aggOutcome{}
		}
	}
	var sum float64
	for _, v := range ns {
		sum += toF(v)
	}
	mean := sum / float64(len(ns))
	var ss float64
	for _, v := range ns {
		d := toF(v) - mean
		ss += d * d
	}
	div := float64(len(ns))
	if sample {
		div--
	}
	sd := math.Sqrt(ss / div)
	return aggOutcome{v: expr.FloatValue(sd), tol: 1e-9*math.Max(sd, 1) + 1e-9*math.Abs(mean)}
}

// naivePercentile sorts the numeric values; percentileCont interpolates
// linearly at p·(n−1), percentileDisc picks the value at ⌈p·n⌉−1 (TCK
// Aggregation6 [1]/[2]).
func naivePercentile(vals []expr.Value, p float64, cont bool) aggOutcome {
	ns := nums(vals)
	if len(ns) == 0 {
		return aggOutcome{v: expr.Null}
	}
	// NaN ranks after every number (cyphergen.Order; rmp #3796).
	slices.SortStableFunc(ns, func(a, b expr.Value) int {
		return cyphergen.Order(cyphergen.FromEngine(a), cyphergen.FromEngine(b))
	})
	if !cont {
		// Neo4j 2025.12.1 PercentileFunction.computePercentileDisc: index
		// ⌊p·n⌋, minus one when p·n is a non-zero integer (= ⌈p·n⌉−1), the
		// last value for p = 1.
		n := len(ns)
		idx := n - 1
		if p != 1 && n != 1 {
			f := p * float64(n)
			idx = int(f)
			if f == float64(idx) && idx != 0 {
				idx--
			}
		}
		return aggOutcome{v: ns[idx], equiv: true}
	}
	pos := p * float64(len(ns)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	a, b := toF(ns[lo]), toF(ns[hi])
	if math.IsInf(a, 0) || math.IsInf(b, 0) {
		return aggOutcome{} // interpolating an infinity has no defined value
	}
	v := a + (b-a)*(pos-float64(lo))
	if lo == hi {
		v = a
	}
	return aggOutcome{v: expr.FloatValue(v), tol: 1e-12 * math.Max(1, math.Max(math.Abs(a), math.Abs(b)))}
}

func runAgg(f funcs.AggregatorFactory, vals []expr.Value) (expr.Value, error) {
	a := f()
	a.Init()
	for _, v := range vals {
		if err := a.Step(v); err != nil {
			return nil, err
		}
	}
	if err := exactsum.Err(a); err != nil {
		return nil, err
	}
	return a.Result(), nil
}

// TestAggregators compares each aggregator of cypher/funcs with a naive
// evaluation over random groups.
func TestAggregators(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	p := float64(r.IntN(11)) / 10
	aggs := []struct {
		name      string
		f         funcs.AggregatorFactory
		naive     func([]expr.Value) aggOutcome
		durations bool // draw durations too
	}{
		{"count", funcs.NewCountAgg(), func(v []expr.Value) aggOutcome {
			n := 0
			for _, x := range v {
				if !expr.IsNull(x) {
					n++
				}
			}
			return aggOutcome{v: expr.IntegerValue(n)}
		}, false},
		{"count(*)", funcs.NewCountStarAgg(), func(v []expr.Value) aggOutcome { return aggOutcome{v: expr.IntegerValue(len(v))} }, false},
		{"sum", funcs.NewSumAgg(), typed(naiveSum, func(v []expr.Value) aggOutcome {
			sum, _ := naiveDurationSum(v)
			return aggOutcome{v: sum}
		}), true},
		{"sum of the engine", exactsum.New, typed(naiveExactSum, func(v []expr.Value) aggOutcome {
			sum, _ := naiveDurationSum(v)
			return aggOutcome{v: sum}
		}), true},
		{"avg", funcs.NewAvgAgg(), typed(naiveAvg, func(v []expr.Value) aggOutcome {
			sum, n := naiveDurationSum(v)
			return aggOutcome{v: expr.DivDurationFloat(sum, float64(n))}
		}), true},
		{"min", funcs.NewMinAgg(), func(v []expr.Value) aggOutcome { return naiveMinMax(v, false) }, false},
		{"max", funcs.NewMaxAgg(), func(v []expr.Value) aggOutcome { return naiveMinMax(v, true) }, false},
		{"collect", funcs.NewCollectAgg(), func(v []expr.Value) aggOutcome {
			out := expr.ListValue{}
			for _, x := range v {
				if !expr.IsNull(x) {
					out = append(out, x)
				}
			}
			return aggOutcome{v: out}
		}, false},
		{"stDev", funcs.NewStdDevAgg(), typed(func(v []expr.Value) aggOutcome { return naiveStdDev(v, true) }, nil), true},
		{"stDevP", funcs.NewStdDevPAgg(), typed(func(v []expr.Value) aggOutcome { return naiveStdDev(v, false) }, nil), true},
		{"percentileCont", funcs.NewPercentileContAgg(p), typed(func(v []expr.Value) aggOutcome { return naivePercentile(v, p, true) }, nil), true},
		{"percentileDisc", funcs.NewPercentileDiscAgg(p), typed(func(v []expr.Value) aggOutcome { return naivePercentile(v, p, false) }, nil), true},
	}
	groups := testfw.AtLeast(r, 200)
	// Fixed edge groups, checked first by every aggregator: empty, all null,
	// the integer extremes alone and together.
	edges := [][]expr.Value{
		{}, {expr.Null, expr.Null},
		{expr.IntegerValue(math.MaxInt64)}, {expr.IntegerValue(math.MinInt64)},
		{expr.IntegerValue(math.MinInt64), expr.IntegerValue(math.MaxInt64)},
		{expr.IntegerValue(math.MaxInt64), expr.IntegerValue(1)},
		{expr.IntegerValue(math.MaxInt64), expr.IntegerValue(1), expr.IntegerValue(-5)},
		{expr.IntegerValue(math.MaxInt64), expr.IntegerValue(1), expr.FloatValue(0.5)},
		// An Integer no float64 holds, alone and among Floats, and an Integer
		// next to a Float it is not equal to (rmp #3784).
		{expr.IntegerValue(2990878854280362149)},
		{expr.FloatValue(-1000), expr.IntegerValue(-7667715083939895001), expr.FloatValue(-1000)},
		{expr.IntegerValue(5), expr.FloatValue(5.5)}, {expr.FloatValue(4.5), expr.IntegerValue(5)},
	}
	for _, a := range aggs {
		t.Run(a.name, func(t *testing.T) {
			testfw.Begin(t)
			compared := 0
			for i := range groups + len(edges) {
				var vals []expr.Value
				if i < len(edges) {
					vals = edges[i]
				} else {
					vals = genGroup(r, a.durations)
				}
				want := a.naive(vals)
				got, err := runAgg(a.f, vals)
				if want.err {
					if err == nil {
						t.Errorf("%s over %s = %s, want an error", a.name, render(expr.ListValue(vals)), render(got))
					} else if ee := (*expr.EvalError)(nil); !errors.As(err, &ee) {
						t.Errorf("%s returned %T, want *expr.EvalError", a.name, err)
					}
					continue
				}
				if want.v == nil {
					continue // outcome left to the aggregator's own definition
				}
				if err != nil {
					t.Errorf("%s over %s failed: %v", a.name, render(expr.ListValue(vals)), err)
					continue
				}
				compared++
				ok := sameValue(want.v, got, 0)
				switch {
				case want.equiv:
					ok = cyphergen.EquivKey(cyphergen.FromEngine(want.v)) == cyphergen.EquivKey(cyphergen.FromEngine(got))
					// The result is an element of the group, in its own
					// representation (rmp #3784).
					ok = ok && (expr.IsNull(got) || slices.ContainsFunc(vals, func(v expr.Value) bool { return render(v) == render(got) }))
				case want.tol > 0:
					g, isF := got.(expr.FloatValue)
					w := float64(want.v.(expr.FloatValue))
					if math.IsNaN(w) || math.IsInf(w, 0) || math.IsInf(want.tol, 0) {
						ok = render(want.v) == render(got)
						break
					}
					ok = isF && math.Abs(float64(g)-w) <= want.tol
				}
				if !ok {
					t.Errorf("%s over %s = %s, want %s (tolerance %g)", a.name, render(expr.ListValue(vals)), render(got), render(want.v), want.tol)
				}
			}
			if compared == 0 {
				t.Fatalf("%s: no group compared", a.name)
			}
		})
	}
}
