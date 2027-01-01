// Package exactsum is the sum() of the Cypher engine over numbers and durations.
//
// The outcome depends on the values alone and not on the order of the rows (rmp #4166):
//
//   - Integers are added in 128 bits to the end, so no step fails. When there is no
//     float, the result is the exact Integer total, or an ArithmeticOverflow when that
//     total does not fit an Int64.
//   - When a float is seen the result is a Float, the integer total plus the sum of
//     the floats, and never an overflow.
//   - Durations are added component by component in the same way. An ArithmeticOverflow
//     is the outcome when a component of the total does not fit an Int64, or the total is
//     longer than a duration may be ([calendar.DurationFits]).
//
// The floats are added in the order in which they come. IEEE 754 addition is not
// associative, so the last bits of a Float result can still depend on that order.
//
// An overflow is known only after the last row, and [funcs.Aggregator] has no way to
// return an error then. An operator must therefore ask [Err] for each aggregator when
// its input ends, before it emits a row, and an aggregator that wraps another one
// must implement SumErr and pass the question on.
//
// The public [funcs.SumAgg] has another rule: it fails at the step at which its running
// total leaves Int64.
//
// # Concurrency contract
//
// [Sum] and [Agg] are not safe for concurrent use. The package holds no state.
package exactsum

import (
	"math"
	"math/bits"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/calendar"
)

// int128 is an exact total of int64 values: hi·2^64 + lo. No number of rows that a query
// can read overflows it.
type int128 struct {
	hi int64
	lo uint64
}

func (t *int128) add(v int64) {
	lo, carry := bits.Add64(t.lo, uint64(v), 0) //nolint:gosec // G115: the low word of v in two's complement
	t.lo = lo
	t.hi += v>>63 + int64(carry) //nolint:gosec // G115: carry is 0 or 1
}

// int64 returns the total and whether it fits an int64.
func (t int128) int64() (int64, bool) {
	v := int64(t.lo) //nolint:gosec // G115: the total itself when hi is the sign of this word
	return v, t.hi == v>>63
}

// float returns the float nearest to the total, ties to even.
func (t int128) float() float64 {
	if v, ok := t.int64(); ok {
		return float64(v)
	}
	hi, lo := uint64(t.hi), t.lo //nolint:gosec // G115: two's complement
	if t.hi < 0 {
		var borrow uint64
		lo, borrow = bits.Sub64(0, lo, 0)
		hi, _ = bits.Sub64(0, hi, borrow)
	}
	// The top 64 bits, with every bit below them folded into the last one, round to
	// the same float as the whole number does.
	shift := bits.LeadingZeros64(hi) // 64 when hi is 0
	top, rest := hi<<shift|lo>>(64-shift), lo<<shift
	if rest != 0 {
		top |= 1
	}
	return math.Copysign(math.Ldexp(float64(top), 64-shift), float64(t.hi))
}

// Sum is a sum of numbers. The zero value is the sum of nothing. It allocates nothing.
//
// Sum is not safe for concurrent use.
type Sum struct {
	ints  int128
	f     float64 // the sum of the floats
	any   bool    // a number was added
	float bool    // a float was seen
}

// AddInt adds an integer.
func (s *Sum) AddInt(v int64) {
	s.ints.add(v)
	s.any = true
}

// AddFloat adds a float.
func (s *Sum) AddFloat(v float64) {
	s.f += v
	s.any, s.float = true, true
}

// SeeFloat makes the result a Float and adds nothing: a float equal to a number that is
// already in the sum was dropped by DISTINCT.
func (s *Sum) SeeFloat() { s.float = true }

// Any reports whether a number was added.
func (s *Sum) Any() bool { return s.any }

// Result returns the sum, Integer 0 for the sum of nothing, or an [*expr.EvalError] when it
// is an integer that does not fit an Int64.
func (s *Sum) Result() (expr.Value, error) {
	if s.float {
		return expr.FloatValue(s.ints.float() + s.f), nil
	}
	v, ok := s.ints.int64()
	if !ok {
		return nil, &expr.EvalError{Msg: "ArithmeticOverflow: sum() result exceeds Int64 range"}
	}
	return expr.IntegerValue(v), nil
}

// durationSum is a sum of durations.
type durationSum struct {
	months, days, seconds int128
	nanos                 int64 // in [0, 1e9)
}

func (s *durationSum) add(d expr.DurationValue) {
	const giga = 1_000_000_000
	s.months.add(d.Months)
	s.days.add(d.Days)
	s.seconds.add(d.Seconds)
	s.nanos += int64(d.Nanos)
	carry := s.nanos / giga
	s.nanos %= giga
	if s.nanos < 0 { // only after a duration that was built with negative nanoseconds
		s.nanos += giga
		carry--
	}
	s.seconds.add(carry)
}

// result returns the sum in the canonical form of [expr.NewDuration].
func (s *durationSum) result() (expr.Value, error) {
	months, ok1 := s.months.int64()
	days, ok2 := s.days.int64()
	seconds, ok3 := s.seconds.int64()
	if !ok1 || !ok2 || !ok3 || !calendar.DurationFits(months, days, seconds) {
		return nil, &expr.EvalError{Msg: "ArithmeticOverflow: sum() of durations is out of range"}
	}
	return expr.NewDuration(months, days, seconds, int32(s.nanos)), nil //nolint:gosec // G115: in [0, 1e9)
}

// Agg is the aggregator of sum() in the engine: a [Sum] of numbers, or a sum of
// durations. It accepts and refuses the values that [funcs.SumAgg] does.
//
// Agg is not safe for concurrent use.
type Agg struct {
	sum       Sum
	durations *durationSum // the sum of a group of durations; nil for any other group
}

// New returns an empty [Agg]. It is a [funcs.AggregatorFactory].
func New() funcs.Aggregator { return &Agg{} }

// Init makes the aggregator empty.
func (a *Agg) Init() { *a = Agg{} }

// Step adds v and skips null. It refuses a value that is neither a number nor a duration,
// and numbers and durations in one group.
func (a *Agg) Step(v expr.Value) error {
	switch v := v.(type) {
	case expr.IntegerValue:
		if a.durations == nil {
			a.sum.AddInt(int64(v))
			return nil
		}
	case expr.FloatValue:
		if a.durations == nil {
			a.sum.AddFloat(float64(v))
			return nil
		}
	case expr.DurationValue:
		if !a.sum.any {
			if a.durations == nil {
				a.durations = &durationSum{}
			}
			a.durations.add(v)
			return nil
		}
	}
	if expr.IsNull(v) {
		return nil
	}
	return a.refuse(v)
}

// refuse returns the error for v, which the group cannot take. It is the one that
// [funcs.SumAgg] gives, so there is one place for its text.
func (a *Agg) refuse(v expr.Value) error {
	s := &funcs.SumAgg{}
	held := expr.Value(expr.Null)
	switch {
	case a.sum.any:
		held = expr.IntegerValue(0)
	case a.durations != nil:
		held = expr.DurationValue{}
	}
	if err := s.Step(held); err != nil {
		return err
	}
	return s.Step(v)
}

// SeeFloat is [Sum.SeeFloat].
func (a *Agg) SeeFloat() { a.sum.SeeFloat() }

func (a *Agg) total() (expr.Value, error) {
	if a.durations != nil {
		return a.durations.result()
	}
	return a.sum.Result()
}

// SumErr returns the overflow of the sum, if there is one. See [Err].
func (a *Agg) SumErr() error {
	_, err := a.total()
	return err
}

// Result returns the sum. It is null, and not a number, for a sum that [Agg.SumErr] refuses.
func (a *Agg) Result() expr.Value {
	v, err := a.total()
	if err != nil {
		return expr.Null
	}
	return v
}

// Err returns the error that a holds after its last Step, and nil for an aggregator that
// reports each of its errors from Step.
func Err(a funcs.Aggregator) error {
	if s, ok := a.(interface{ SumErr() error }); ok {
		return s.SumErr()
	}
	return nil
}
