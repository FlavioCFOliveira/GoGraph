package funcs

// aggregators.go — stateful aggregator implementations for the Cypher executor.
//
// # Interface
//
// [Aggregator] is the accumulation contract. An [AggregatorFactory] is a zero-
// argument function that constructs a fresh Aggregator; it is used by
// EagerAggregation to create one instance per group.
//
// # Supported aggregators
//
//   - [CountAgg] / [CountStarAgg] — row count, NULL-skipping unless count(*)
//   - [SumAgg] — sum of numbers or of durations, NULL-skipping
//   - [AvgAgg] — arithmetic mean of numbers or of durations, NULL-skipping
//   - [MinAgg] — minimum value, NULL-skipping
//   - [MaxAgg] — maximum value, NULL-skipping
//   - [CollectAgg] — collect non-NULL values into a list
//   - [StdDevAgg] — sample standard deviation (Welford online, NULL-skip)
//   - [StdDevPAgg] — population standard deviation
//   - [PercentileContAgg] — percentile by linear interpolation
//   - [PercentileDiscAgg] — percentile by nearest discrete value
//
// # NULL handling
//
// All aggregators skip NULL inputs except [CountStarAgg] which counts every row
// regardless. When no non-NULL values have been accumulated, the result is NULL
// (except count(*) / count(x) / sum(x) which return 0).
//
// # Input types
//
// sum and avg accept numbers or durations, not both in one group; the standard
// deviations and the percentiles accept numbers. Any other value makes Step
// return an InvalidArgumentType [expr.EvalError] (rmp #3919). count, min, max
// and collect accept every type.
//
// # Per-group element budget
//
// The buffering aggregators — [CollectAgg], [PercentileContAgg], and
// [PercentileDiscAgg] — retain every accepted value in one group. Each has a
// per-group element budget ([DefaultMaxCollectItems] by default): once the
// budget is exceeded, [Aggregator.Step] returns [ErrCollectItemsExceeded]
// instead of growing the buffer without bound. The streaming aggregators
// (count/sum/avg/min/max and the Welford-online standard deviations) hold O(1)
// state and never trip the budget. Construct a buffering aggregator with an
// explicit budget via its NewXAggN constructor; the zero-argument NewXAgg
// constructors use [DefaultMaxCollectItems].
//
// # Concurrency
//
// Aggregator instances are NOT safe for concurrent use. Each pipeline goroutine
// owns its own set of instances, one per group per column.

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/calendar"
)

// ─────────────────────────────────────────────────────────────────────────────
// Per-aggregator element budget
// ─────────────────────────────────────────────────────────────────────────────

// DefaultMaxCollectItems is the default upper bound on the number of values a
// single buffering aggregator ([CollectAgg], [PercentileContAgg],
// [PercentileDiscAgg]) will retain in one group before [Aggregator.Step]
// returns [ErrCollectItemsExceeded].
//
// Unlike the group-count cap enforced by EagerAggregation, this budget bounds
// the size of any one group's buffer. A grouping-key-free aggregate such as
// `RETURN collect(n)` produces exactly one group, so the group-count cap never
// fires; without a per-aggregator budget, `MATCH (n) RETURN collect(n)` would
// build an N-element list with no bound — exhausting memory — on a
// sufficiently large graph.
//
// The value matches the sibling pipeline-breaker caps (the engine's
// DefaultMaxResultRows and exec.DefaultMaxGroups / exec.DefaultMaxDistinct): high
// enough that ordinary queries — and the entire openCypher TCK — never reach it,
// yet finite so an unbounded scan fails fast with a typed error instead of an
// out-of-memory crash.
const DefaultMaxCollectItems = 10_000_000

// ErrCollectItemsExceeded is returned by [Aggregator.Step] when a buffering
// aggregator's per-group element count exceeds its configured budget. It is the
// aggregator-level analogue of the group-count cap enforced by EagerAggregation.
var ErrCollectItemsExceeded = errors.New("funcs: aggregator per-group element budget exceeded")

// maxItems is the per-aggregator element budget shared by the buffering
// aggregators. The convention matches the internal pipeline-breaker caps: a
// positive value is an active limit and zero disables the cap (the explicit
// opt-out). Resolving the public zero-is-default ergonomic is the caller's
// responsibility — the budget-carrying factory constructors take the already
// resolved value.
type maxItems struct {
	limit int // >0 active; 0 disables the cap
}

// maxItemsCap wraps a resolved budget value. A positive value is an active cap;
// zero disables it.
func maxItemsCap(limit int) maxItems { return maxItems{limit: limit} }

// exceeded reports whether the buffer already holds enough values that
// appending one more would push it past the budget. It is called by Step before
// the append so the typed error trips at the boundary rather than after the
// buffer has already grown.
func (m maxItems) exceeded(have int) bool {
	return m.limit > 0 && have >= m.limit
}

// ─────────────────────────────────────────────────────────────────────────────
// Aggregator interface
// ─────────────────────────────────────────────────────────────────────────────

// Aggregator accumulates values from a single aggregate column across multiple
// input rows within one group.
//
// Lifecycle: Init → Step (once per row) → Result (once per group).
//
// Aggregator is NOT safe for concurrent use.
type Aggregator interface {
	// Init resets the aggregator to its initial (empty) state. Called once per
	// group before any Step calls for that group.
	Init()

	// Step incorporates a single input value into the running accumulation.
	// NULL handling is defined per aggregator (most skip NULLs).
	//
	// Step returns a non-nil error when it cannot accept the input: a buffering
	// aggregator returns [ErrCollectItemsExceeded] once its per-group element
	// budget is exceeded, and an aggregator over numbers returns an
	// [expr.EvalError] for a value of another type or a sum out of range. A
	// non-nil error aborts the enclosing aggregation: the caller must propagate
	// it rather than continue stepping.
	Step(v expr.Value) error

	// Result returns the final aggregated value for the group. It must be called
	// exactly once after all Step calls for the group, and before any reuse.
	Result() expr.Value
}

// AggregatorFactory is a zero-argument constructor that returns a new,
// initialised Aggregator. EagerAggregation holds one factory per aggregate
// expression and calls it once per group.
type AggregatorFactory func() Aggregator

// ─────────────────────────────────────────────────────────────────────────────
// CountAgg — count(expr), NULL-skipping
// ─────────────────────────────────────────────────────────────────────────────

// CountAgg counts non-NULL input values. Corresponds to count(expr).
//
// CountAgg is NOT safe for concurrent use.
type CountAgg struct {
	n int64
}

// NewCountAgg returns an AggregatorFactory for CountAgg.
func NewCountAgg() AggregatorFactory {
	return func() Aggregator { a := &CountAgg{}; a.Init(); return a }
}

// Init resets the counter to zero.
func (a *CountAgg) Init() { a.n = 0 }

// Step increments the counter for non-NULL values.
func (a *CountAgg) Step(v expr.Value) error {
	if !expr.IsNull(v) {
		a.n++
	}
	return nil
}

// Result returns the count as an IntegerValue.
func (a *CountAgg) Result() expr.Value { return expr.IntegerValue(a.n) }

// ─────────────────────────────────────────────────────────────────────────────
// CountStarAgg — count(*), counts every row including NULLs
// ─────────────────────────────────────────────────────────────────────────────

// CountStarAgg counts every input row regardless of NULLs. Corresponds to
// count(*).
//
// CountStarAgg is NOT safe for concurrent use.
type CountStarAgg struct {
	n int64
}

// NewCountStarAgg returns an AggregatorFactory for CountStarAgg.
func NewCountStarAgg() AggregatorFactory {
	return func() Aggregator { a := &CountStarAgg{}; a.Init(); return a }
}

// Init resets the counter to zero.
func (a *CountStarAgg) Init() { a.n = 0 }

// Step increments the counter unconditionally.
func (a *CountStarAgg) Step(_ expr.Value) error { a.n++; return nil }

// Result returns the count as an IntegerValue.
func (a *CountStarAgg) Result() expr.Value { return expr.IntegerValue(a.n) }

// ─────────────────────────────────────────────────────────────────────────────
// SumAgg — sum(expr) of numbers or durations, NULL-skipping
// ─────────────────────────────────────────────────────────────────────────────

// SumAgg accumulates a sum of numbers or of durations. Integer-only inputs
// produce an integer result; any float input causes the result to be a float.
// Durations are added component by component.
//
// The running total of the integers must fit an int64 after each [SumAgg.Step] until the
// first float comes, so the order of the values can decide whether a sum fails: MaxInt64, 1
// and -5 fail in this order, and give a result with -5 before 1. The sum() of the Cypher
// engine does not use this type and does not depend on the order.
//
// SumAgg is NOT safe for concurrent use.
type SumAgg struct {
	iSum   int64
	fSum   float64
	isF    bool
	hasAny bool
	dur    *expr.DurationValue // the sum of a group of durations; nil for any other
}

// NewSumAgg returns an AggregatorFactory for SumAgg.
func NewSumAgg() AggregatorFactory {
	return func() Aggregator { a := &SumAgg{}; a.Init(); return a }
}

// Init resets the accumulator.
func (a *SumAgg) Init() {
	a.iSum = 0
	a.fSum = 0
	a.isF = false
	a.hasAny = false
	a.dur = nil
}

// Step adds v to the running sum, skipping NULLs. Promotes to float on the
// first FloatValue encountered. Returns [expr.EvalError] with an
// ArithmeticOverflow message if the running total of integers or durations
// would overflow int64 at this step, whatever the values after it are, and
// with an InvalidArgumentType message for a value that is neither a number nor
// a duration or that mixes the two in the group.
func (a *SumAgg) Step(v expr.Value) error {
	switch val := v.(type) {
	case expr.IntegerValue:
		if a.dur != nil {
			return errMixedDuration("sum")
		}
		a.hasAny = true
		if a.isF {
			a.fSum += float64(int64(val))
		} else {
			iv := int64(val)
			// Overflow detection mirrors the evalIntArith '+' guard: if val and
			// iSum have the same sign and adding would cross the int64 boundary,
			// the result is not representable.
			if iv > 0 && a.iSum > math.MaxInt64-iv {
				return &expr.EvalError{Msg: fmt.Sprintf("ArithmeticOverflow: sum() result exceeds Int64 range (positive overflow at %d + %d)", a.iSum, iv)}
			}
			if iv < 0 && a.iSum < math.MinInt64-iv {
				return &expr.EvalError{Msg: fmt.Sprintf("ArithmeticOverflow: sum() result exceeds Int64 range (negative overflow at %d + %d)", a.iSum, iv)}
			}
			a.iSum += iv
		}
	case expr.FloatValue:
		if a.dur != nil {
			return errMixedDuration("sum")
		}
		a.hasAny = true
		if !a.isF {
			// Promote: carry over integer sum.
			a.fSum = float64(a.iSum) + float64(val)
			a.isF = true
		} else {
			a.fSum += float64(val)
		}
	case expr.DurationValue:
		if a.hasAny {
			return errMixedDuration("sum")
		}
		if err := addToDuration("sum", &a.dur, val); err != nil {
			return err
		}
		if !calendar.DurationFits(a.dur.Months, a.dur.Days, a.dur.Seconds) {
			return &expr.EvalError{Msg: "ArithmeticOverflow: sum() of durations is out of range"}
		}
	default:
		return refuseUnlessNull("sum", "numbers or durations", v)
	}
	return nil
}

// Result returns the sum as IntegerValue, FloatValue or DurationValue. Per openCypher (Neo4j
// Cypher Manual: "sum(null) returns 0"; null values are excluded), an empty or
// all-NULL input yields integer 0 — NOT NULL. This mirrors the EagerAggregation
// contract (cypher/exec/eager_aggregation.go: "sum → 0"); contrast avg, which
// returns NULL on no input.
func (a *SumAgg) Result() expr.Value {
	if a.dur != nil {
		return *a.dur
	}
	if !a.hasAny {
		return expr.IntegerValue(0)
	}
	if a.isF {
		return expr.FloatValue(a.fSum)
	}
	return expr.IntegerValue(a.iSum)
}

// ─────────────────────────────────────────────────────────────────────────────
// AvgAgg — avg(expr), arithmetic mean, NULL-skipping
// ─────────────────────────────────────────────────────────────────────────────

// AvgAgg computes the arithmetic mean of numbers or of durations, skipping
// NULLs. The mean of durations is their sum divided by their number, as the
// expression `sum / n` computes it.
//
// AvgAgg is NOT safe for concurrent use.
type AvgAgg struct {
	sum float64
	n   int64
	dur *expr.DurationValue // the sum of a group of durations; nil for any other
}

// NewAvgAgg returns an AggregatorFactory for AvgAgg.
func NewAvgAgg() AggregatorFactory {
	return func() Aggregator { a := &AvgAgg{}; a.Init(); return a }
}

// Init resets the accumulator.
func (a *AvgAgg) Init() { a.sum = 0; a.n = 0; a.dur = nil }

// Step adds v to the running total, skipping NULLs. It refuses the values that
// [SumAgg.Step] refuses for their type, and a sum of durations out of range.
func (a *AvgAgg) Step(v expr.Value) error {
	switch val := v.(type) {
	case expr.IntegerValue:
		if a.dur != nil {
			return errMixedDuration("avg")
		}
		a.sum += float64(int64(val))
		a.n++
	case expr.FloatValue:
		if a.dur != nil {
			return errMixedDuration("avg")
		}
		a.sum += float64(val)
		a.n++
	case expr.DurationValue:
		if a.n > 0 && a.dur == nil {
			return errMixedDuration("avg")
		}
		a.n++
		return addToDuration("avg", &a.dur, val)
	default:
		return refuseUnlessNull("avg", "numbers or durations", v)
	}
	return nil
}

// Result returns NULL if no non-NULL values were accumulated, otherwise the
// mean: a DurationValue for durations, a FloatValue for numbers.
func (a *AvgAgg) Result() expr.Value {
	if a.n == 0 {
		return expr.Null
	}
	if a.dur != nil {
		return expr.DivDurationFloat(*a.dur, float64(a.n))
	}
	return expr.FloatValue(a.sum / float64(a.n))
}

// ─────────────────────────────────────────────────────────────────────────────
// MinAgg — min(expr), NULL-skipping, openCypher total ordering
// ─────────────────────────────────────────────────────────────────────────────

// MinAgg accumulates the minimum value across all non-NULL inputs using the
// openCypher total ordering defined by [expr.Compare].
//
// MinAgg is NOT safe for concurrent use.
type MinAgg struct {
	min expr.Value
}

// NewMinAgg returns an AggregatorFactory for MinAgg.
func NewMinAgg() AggregatorFactory {
	return func() Aggregator { a := &MinAgg{}; a.Init(); return a }
}

// Init resets the accumulator to "no value seen".
func (a *MinAgg) Init() { a.min = nil }

// Step updates the minimum if v is non-NULL and less than the current minimum.
// Among values [expr.Compare] orders equal it keeps the canonical
// representative ([canonicalBefore]), so the result does not depend on the
// order the values arrive in (rmp #2124).
func (a *MinAgg) Step(v expr.Value) error {
	if expr.IsNull(v) {
		return nil
	}
	if a.min == nil {
		a.min = v
		return nil
	}
	if c := expr.Compare(v, a.min); c < 0 || (c == 0 && canonicalBefore(v, a.min)) {
		a.min = v
	}
	return nil
}

// Result returns NULL if no non-NULL values were accumulated, otherwise the
// minimum value.
func (a *MinAgg) Result() expr.Value {
	if a.min == nil {
		return expr.Null
	}
	return a.min
}

// ─────────────────────────────────────────────────────────────────────────────
// MaxAgg — max(expr), NULL-skipping, openCypher total ordering
// ─────────────────────────────────────────────────────────────────────────────

// MaxAgg accumulates the maximum value across all non-NULL inputs using the
// openCypher total ordering defined by [expr.Compare].
//
// MaxAgg is NOT safe for concurrent use.
type MaxAgg struct {
	max expr.Value
}

// NewMaxAgg returns an AggregatorFactory for MaxAgg.
func NewMaxAgg() AggregatorFactory {
	return func() Aggregator { a := &MaxAgg{}; a.Init(); return a }
}

// Init resets the accumulator to "no value seen".
func (a *MaxAgg) Init() { a.max = nil }

// Step updates the maximum if v is non-NULL and greater than the current maximum.
// Among values [expr.Compare] orders equal it keeps the canonical
// representative ([canonicalBefore]), the same one [MinAgg] keeps (rmp #2124).
func (a *MaxAgg) Step(v expr.Value) error {
	if expr.IsNull(v) {
		return nil
	}
	if a.max == nil {
		a.max = v
		return nil
	}
	if c := expr.Compare(v, a.max); c > 0 || (c == 0 && canonicalBefore(v, a.max)) {
		a.max = v
	}
	return nil
}

// Result returns NULL if no non-NULL values were accumulated, otherwise the
// maximum value.
func (a *MaxAgg) Result() expr.Value {
	if a.max == nil {
		return expr.Null
	}
	return a.max
}

// ─────────────────────────────────────────────────────────────────────────────
// CollectAgg — collect(expr), builds a ListValue, NULL-skipping
// ─────────────────────────────────────────────────────────────────────────────

// CollectAgg collects non-NULL values into an ordered [expr.ListValue]. The
// per-group element count is bounded by a budget (see [DefaultMaxCollectItems]);
// once exceeded, [CollectAgg.Step] returns [ErrCollectItemsExceeded].
//
// CollectAgg is NOT safe for concurrent use.
type CollectAgg struct {
	items  expr.ListValue
	budget maxItems
	nested expr.NestedElements
}

// NewCollectAgg returns an AggregatorFactory for CollectAgg using the default
// per-group element budget ([DefaultMaxCollectItems]).
func NewCollectAgg() AggregatorFactory {
	return NewCollectAggN(DefaultMaxCollectItems)
}

// NewCollectAggN returns an AggregatorFactory for CollectAgg with an explicit
// per-group element budget. A positive limit is an active cap; zero disables
// the cap (the explicit opt-out). Callers thread the resolved budget here; the
// public zero-is-default ergonomic lives at the engine boundary.
func NewCollectAggN(limit int) AggregatorFactory {
	return func() Aggregator { a := &CollectAgg{budget: maxItemsCap(limit)}; a.Init(); return a }
}

// Init resets the collection.
func (a *CollectAgg) Init() { a.items, a.nested = nil, 0 }

// Step appends v to the collection if it is non-NULL. It returns
// [ErrCollectItemsExceeded] when the append would push the buffer past the
// configured budget, so the cap trips at the boundary rather than after the
// buffer has grown.
func (a *CollectAgg) Step(v expr.Value) error {
	if expr.IsNull(v) {
		return nil
	}
	if a.budget.exceeded(len(a.items)) {
		return ErrCollectItemsExceeded
	}
	if a.nested.Exceed(v, a.budget.limit) {
		return ErrCollectItemsExceeded
	}
	a.items = append(a.items, v)
	return nil
}

// Result returns a [expr.ListValue] containing all accumulated non-NULL values,
// or an empty list if none were collected.
func (a *CollectAgg) Result() expr.Value {
	if a.items == nil {
		return expr.ListValue{}
	}
	return a.items
}

// ─────────────────────────────────────────────────────────────────────────────
// StdDevAgg — stdev(expr), sample standard deviation (Welford online)
// ─────────────────────────────────────────────────────────────────────────────

// StdDevAgg computes the sample standard deviation using Welford's numerically
// stable online algorithm. NULLs are skipped.
//
// Returns NULL if no non-NULL values were accumulated, and 0.0 for a single value,
// as Neo4j does.
//
// StdDevAgg is NOT safe for concurrent use.
type StdDevAgg struct {
	n    int64
	mean float64
	m2   float64 // Welford's M2 accumulator
}

// NewStdDevAgg returns an AggregatorFactory for StdDevAgg.
func NewStdDevAgg() AggregatorFactory {
	return func() Aggregator { a := &StdDevAgg{}; a.Init(); return a }
}

// Init resets the accumulator.
func (a *StdDevAgg) Init() { a.n = 0; a.mean = 0; a.m2 = 0 }

// Step incorporates v via Welford's online update, skipping NULLs. A value that
// is not a number is an InvalidArgumentType [expr.EvalError].
func (a *StdDevAgg) Step(v expr.Value) error {
	f, ok := toFloat64(v)
	if !ok {
		return refuseUnlessNull("stDev", "numbers", v)
	}
	a.n++
	delta := f - a.mean
	a.mean += delta / float64(a.n)
	a.m2 += delta * (f - a.mean)
	return nil
}

// Result returns NULL if n == 0, 0.0 if n == 1, and otherwise
// FloatValue(sqrt(M2/(n-1))).
func (a *StdDevAgg) Result() expr.Value {
	switch a.n {
	case 0:
		return expr.Null
	case 1:
		return expr.FloatValue(0)
	}
	return expr.FloatValue(math.Sqrt(a.m2 / float64(a.n-1)))
}

// ─────────────────────────────────────────────────────────────────────────────
// StdDevPAgg — stdevp(expr), population standard deviation
// ─────────────────────────────────────────────────────────────────────────────

// StdDevPAgg computes the population standard deviation using Welford's
// numerically stable online algorithm. NULLs are skipped. Returns NULL if no non-NULL values were accumulated.
//
// StdDevPAgg is NOT safe for concurrent use.
type StdDevPAgg struct {
	n    int64
	mean float64
	m2   float64
}

// NewStdDevPAgg returns an AggregatorFactory for StdDevPAgg.
func NewStdDevPAgg() AggregatorFactory {
	return func() Aggregator { a := &StdDevPAgg{}; a.Init(); return a }
}

// Init resets the accumulator.
func (a *StdDevPAgg) Init() { a.n = 0; a.mean = 0; a.m2 = 0 }

// Step incorporates v via Welford's online update, skipping NULLs. A value that
// is not a number is an InvalidArgumentType [expr.EvalError].
func (a *StdDevPAgg) Step(v expr.Value) error {
	f, ok := toFloat64(v)
	if !ok {
		return refuseUnlessNull("stDevP", "numbers", v)
	}
	a.n++
	delta := f - a.mean
	a.mean += delta / float64(a.n)
	a.m2 += delta * (f - a.mean)
	return nil
}

// Result returns NULL if n == 0, 0.0 if n == 1, also for NaN and the infinities,
// and otherwise FloatValue(sqrt(M2/n)).
func (a *StdDevPAgg) Result() expr.Value {
	switch a.n {
	case 0:
		return expr.Null
	case 1:
		return expr.FloatValue(0)
	}
	return expr.FloatValue(math.Sqrt(a.m2 / float64(a.n)))
}

// ─────────────────────────────────────────────────────────────────────────────
// PercentileContAgg — percentileCont(expr, p), linear interpolation
// ─────────────────────────────────────────────────────────────────────────────

// PercentileContAgg computes a percentile by linear interpolation (ANSI SQL
// PERCENTILE_CONT semantics). p must be in [0.0, 1.0]; it is clamped to that
// range. NULLs are skipped.
//
// Returns NULL if no non-NULL values were accumulated.
//
// PercentileContAgg is NOT safe for concurrent use.
type PercentileContAgg struct {
	values []float64
	p      float64
	budget maxItems
}

// NewPercentileContAgg returns an AggregatorFactory for PercentileContAgg with
// the given percentile p (in [0.0, 1.0]) and the default per-group element
// budget ([DefaultMaxCollectItems]).
func NewPercentileContAgg(p float64) AggregatorFactory {
	return NewPercentileContAggN(p, DefaultMaxCollectItems)
}

// NewPercentileContAggN returns an AggregatorFactory for PercentileContAgg with
// the given percentile p and an explicit per-group element budget. A positive
// limit is an active cap; zero disables it.
func NewPercentileContAggN(p float64, limit int) AggregatorFactory {
	return func() Aggregator { a := &PercentileContAgg{p: p, budget: maxItemsCap(limit)}; a.Init(); return a }
}

// Init resets the accumulated values.
func (a *PercentileContAgg) Init() { a.values = a.values[:0] }

// Step appends v to the list, skipping NULLs. A value that is not a number is an
// InvalidArgumentType [expr.EvalError]. It returns [ErrCollectItemsExceeded] when
// the append would push the buffer past the configured budget.
func (a *PercentileContAgg) Step(v expr.Value) error {
	f, ok := toFloat64(v)
	if !ok {
		return refuseUnlessNull("percentileCont", "numbers", v)
	}
	if a.budget.exceeded(len(a.values)) {
		return ErrCollectItemsExceeded
	}
	a.values = append(a.values, f)
	return nil
}

// Result sorts the values and applies linear interpolation. Returns NULL if
// the list is empty.
func (a *PercentileContAgg) Result() expr.Value {
	if len(a.values) == 0 {
		return expr.Null
	}
	sortNumbers(a.values)
	p := clamp01(a.p)
	n := len(a.values)
	if n == 1 {
		return expr.FloatValue(a.values[0])
	}
	// Linear interpolation: pos in [0, n-1].
	pos := p * float64(n-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	// Defensively clamp lo/hi to [0, n-1] before indexing, mirroring
	// PercentileDiscAgg.Result. validPercentileParam now rejects a non-finite p
	// (#1493), but a NaN reaching here would make pos = NaN and int(NaN) an
	// out-of-range index (platform-dependent: MinInt64 on amd64) → a slice panic.
	// The clamp keeps the aggregator robust even if a bad p ever bypasses the
	// plan-time validation.
	lo = clampIndex(lo, n)
	hi = clampIndex(hi, n)
	if lo == hi {
		return expr.FloatValue(a.values[lo])
	}
	frac := pos - float64(lo)
	result := a.values[lo]*(1-frac) + a.values[hi]*frac
	return expr.FloatValue(result)
}

// ─────────────────────────────────────────────────────────────────────────────
// PercentileDiscAgg — percentileDisc(expr, p), nearest discrete value
// ─────────────────────────────────────────────────────────────────────────────

// PercentileDiscAgg computes a percentile by choosing the nearest discrete
// value in the sorted set (ANSI SQL PERCENTILE_DISC semantics). p must be in
// [0.0, 1.0]; it is clamped to that range. NULLs are skipped.
//
// Returns NULL if no non-NULL values were accumulated.
//
// The result is the chosen element itself: an Integer stays an exact Integer,
// whatever else the group holds. Integers and Floats are kept in one slice each,
// 8 bytes per value.
//
// PercentileDiscAgg is NOT safe for concurrent use.
type PercentileDiscAgg struct {
	ints   []int64
	floats []float64
	p      float64
	budget maxItems
}

// NewPercentileDiscAgg returns an AggregatorFactory for PercentileDiscAgg with
// the given percentile p (in [0.0, 1.0]) and the default per-group element
// budget ([DefaultMaxCollectItems]).
func NewPercentileDiscAgg(p float64) AggregatorFactory {
	return NewPercentileDiscAggN(p, DefaultMaxCollectItems)
}

// NewPercentileDiscAggN returns an AggregatorFactory for PercentileDiscAgg with
// the given percentile p and an explicit per-group element budget. A positive
// limit is an active cap; zero disables it.
func NewPercentileDiscAggN(p float64, limit int) AggregatorFactory {
	return func() Aggregator {
		a := &PercentileDiscAgg{p: p, budget: maxItemsCap(limit)}
		a.Init()
		return a
	}
}

// Init resets the accumulated values.
func (a *PercentileDiscAgg) Init() {
	a.ints, a.floats = a.ints[:0], a.floats[:0]
}

// Step appends v to the list, skipping NULLs. A value that is not a number is an
// InvalidArgumentType [expr.EvalError]. It returns [ErrCollectItemsExceeded] when
// the append would push the buffer past the configured budget.
func (a *PercentileDiscAgg) Step(v expr.Value) error {
	switch n := v.(type) {
	case expr.IntegerValue:
		if a.budget.exceeded(len(a.ints) + len(a.floats)) {
			return ErrCollectItemsExceeded
		}
		a.ints = append(a.ints, int64(n))
	case expr.FloatValue:
		if a.budget.exceeded(len(a.ints) + len(a.floats)) {
			return ErrCollectItemsExceeded
		}
		a.floats = append(a.floats, float64(n))
	default:
		return refuseUnlessNull("percentileDisc", "numbers", v)
	}
	return nil
}

// Result sorts the n values and returns the element at index ⌈p·n⌉−1, clamped to
// [0, n−1]. Returns NULL if the list is empty.
func (a *PercentileDiscAgg) Result() expr.Value {
	n := len(a.ints) + len(a.floats)
	if n == 0 {
		return expr.Null
	}
	slices.Sort(a.ints)
	sortNumbers(a.floats)
	return a.element(clampIndex(int(math.Ceil(clamp01(a.p)*float64(n)))-1, n))
}

// element returns the element of rank k (from 0) in the merge of the sorted
// slices, comparing an Integer with a Float exactly ([expr.Compare]).
func (a *PercentileDiscAgg) element(k int) expr.Value {
	ints, floats := a.ints, a.floats
	// The k elements before the wanted one are i integers and k-i floats: i is
	// the least count whose next integer is not below the last of those floats.
	lo, hi := max(0, k-len(floats)), min(k, len(ints))
	i := lo + sort.Search(hi-lo, func(d int) bool {
		return expr.Compare(expr.IntegerValue(ints[lo+d]), expr.FloatValue(floats[k-lo-d-1])) >= 0
	})
	j := k - i
	if j == len(floats) || i < len(ints) &&
		expr.Compare(expr.IntegerValue(ints[i]), expr.FloatValue(floats[j])) <= 0 {
		return expr.IntegerValue(ints[i])
	}
	return expr.FloatValue(floats[j])
}

// ─────────────────────────────────────────────────────────────────────────────
// Private helpers
// ─────────────────────────────────────────────────────────────────────────────

// sortNumbers sorts fs in the order of [expr.Compare]: NaN after every number
// (CIP2016-06-14), where [slices.Sort] puts it first.
func sortNumbers(fs []float64) {
	slices.Sort(fs)
	nans := 0
	for nans < len(fs) && math.IsNaN(fs[nans]) {
		nans++
	}
	if nans == 0 {
		return
	}
	n := copy(fs, fs[nans:])
	for i := n; i < len(fs); i++ {
		fs[i] = math.NaN()
	}
}

// refuseUnlessNull returns nil for NULL, and otherwise the InvalidArgumentType
// error of the aggregate fn, which accepts only the given values.
func refuseUnlessNull(fn, accepts string, v expr.Value) error {
	if expr.IsNull(v) {
		return nil
	}
	return &expr.EvalError{Msg: fmt.Sprintf("InvalidArgumentType: %s() accepts %s, got %s", fn, accepts, v.Kind())}
}

// errMixedDuration is the error of the aggregate fn over a group that holds
// numbers and durations.
func errMixedDuration(fn string) error {
	return &expr.EvalError{Msg: fmt.Sprintf("InvalidArgumentType: %s() cannot mix numbers and durations", fn)}
}

// addToDuration adds d to the sum *acc of the aggregate fn, nil when no duration
// came before. A component of the sum outside int64 is an ArithmeticOverflow.
func addToDuration(fn string, acc **expr.DurationValue, d expr.DurationValue) error {
	if *acc == nil {
		*acc = &d
		return nil
	}
	s := *acc
	carry := (int64(s.Nanos) + int64(d.Nanos)) / 1_000_000_000
	sum := expr.AddDurations(*s, d)
	if addOverflows(s.Months, d.Months) || addOverflows(s.Days, d.Days) ||
		addOverflows(s.Seconds, d.Seconds) || addOverflows(s.Seconds+d.Seconds, carry) {
		return &expr.EvalError{Msg: fmt.Sprintf("ArithmeticOverflow: %s() of durations exceeds the Int64 range at %s + %s", fn, s, d)}
	}
	*s = sum
	return nil
}

// addOverflows reports whether x + y is outside int64.
func addOverflows(x, y int64) bool {
	return (y > 0 && x > math.MaxInt64-y) || (y < 0 && x < math.MinInt64-y)
}

// toFloat64 extracts a float64 from an IntegerValue or FloatValue. Returns
// (0, false) for NULLs and all other types.
func toFloat64(v expr.Value) (float64, bool) {
	switch val := v.(type) {
	case expr.IntegerValue:
		return float64(int64(val)), true
	case expr.FloatValue:
		return float64(val), true
	}
	return 0, false
}

// clamp01 clamps p to [0.0, 1.0].
func clamp01(p float64) float64 {
	if p < 0 {
		return 0
	}
	if p > 1 {
		return 1
	}
	return p
}

// clampIndex clamps idx to the valid range [0, n-1] for a slice of length n
// (n ≥ 1 at every call site). It guards against an out-of-range index produced
// by int() of a non-finite float (int(NaN) is platform-dependent, e.g. MinInt64
// on amd64), keeping the percentile aggregators panic-free regardless of p.
func clampIndex(idx, n int) int {
	if idx < 0 {
		return 0
	}
	if idx >= n {
		return n - 1
	}
	return idx
}
