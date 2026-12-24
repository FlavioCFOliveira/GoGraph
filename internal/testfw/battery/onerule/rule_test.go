package onerule_test

// The rule: what equality and order are, in one place.

import (
	"cmp"
	"math"
	"math/big"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

const (
	// instantIsEqual: two datetimes, or two times, of one instant with different offsets are
	// equal (CIP2016-06-14, zoned instants; the decision is on rmp #4025).
	instantIsEqual = true
	// nanOrdersInList: inside a list, NaN is after every number and level with NaN for
	// the operators <, <=, > and >=. It is false: a number is neither less than NaN nor
	// equal to it, so the first such pair makes all four false (CIP2016-06-14; rmp #4028).
	nanOrdersInList = false
)

// table holds the values, as Cypher expressions. Each class has values that are equal and
// written in different ways, and neighbours.
var table = []string{
	// Numbers. 2^53 = 9007199254740992 is where integers without a float begin.
	"0", "1", "-1", "2", "0.0", "-0.0", "1.0", "1.5", "2.0", "0.5", "-0.5", "0.1", "0.1 + 0.2", "0.3", "5e-324", "1e300", "-1e300",
	"9007199254740991", "9007199254740992", "9007199254740993", "9007199254740994", "9007199254740992.0", "9007199254740994.0",
	"-9007199254740991", "-9007199254740993", "-9007199254740992.0",
	"4611686018427387904", "4611686018427387905", "4611686018427387904.0",
	"9223372036854775807", "9223372036854775806", "9223372036854775807.0", "9223372036854774784", "9223372036854774785", "9223372036854774784.0",
	"-9223372036854775808", "-9223372036854775807", "-9223372036854775808.0",
	"0.0 / 0.0", "1.0 / 0.0", "-1.0 / 0.0",
	// Strings: an index holds at most a prefix and a hash of a long one.
	"''", "'a'", "'A'", "'ab'", "'abc'", "'1'", "'\u00e9'", "'e\u0301'", "'a\\u0000b'", "'\u00ff'",
	"reduce(s = '', i IN range(1, 300) | s + 'x')", "reduce(s = '', i IN range(1, 300) | s + 'x') + '1'", "reduce(s = '', i IN range(1, 299) | s + 'x') + 'y'",
	"reduce(s = '', i IN range(1, 9000) | s + 'x')", "reduce(s = '', i IN range(1, 9000) | s + 'x') + 'q'",
	"true", "false",
	// Lists.
	"[]", "[0]", "[0.0]", "[-0.0]", "[1]", "[1.0]", "[1.5]", "[1, 2]", "[1.0, 2]", "[2, 1]", "[1, 2, 3]", "[0.0 / 0.0]",
	"[9007199254740992]", "[9007199254740993]", "[9007199254740992.0]", "['']", "['a']", "['a', 'b']", "[true]", "[false]",
	"[date('2020-01-01')]", "[datetime('2020-01-01T12:00:00Z')]", "[datetime('2020-01-01T13:00:00+01:00')]", "[point({x: 0, y: 0})]", "[point({x: -0.0, y: 0})]",
	// Temporal values: one instant with several offsets, and the ends of the range.
	"date('2020-01-01')", "date('2020-01-02')", "date('1969-12-31')", "date('-0044-03-15')",
	"localdatetime('2020-01-01T12:00:00')", "localdatetime('2020-01-01T12:00:00.5')", "localtime('12:00:00')", "localtime('12:00:01')",
	"datetime('2020-01-01T12:00:00Z')", "datetime('2020-01-01T13:00:00+01:00')", "datetime('2020-01-01T11:00:00-01:00')", "datetime('2020-01-01T12:00:00.000000001Z')",
	"datetime('2020-07-01T12:00:00Z')", "datetime('2020-07-01T13:00:00[Europe/Lisbon]')", "datetime('0001-01-01T00:00:00Z')", "datetime('1600-01-01T00:00:00Z')", "datetime('9999-12-31T23:59:59Z')",
	"time('12:00:00Z')", "time('13:00:00+01:00')", "time('12:00:00+01:00')", "time('13:00:00Z')", "time('00:30:00+01:00')", "time('23:30:00Z')",
	"duration('P1D')", "duration('PT24H')", "duration('P7D')", "duration('P1W')", "duration('P1M')", "duration('P30D')", "duration('P12M')", "duration('P1Y')", "duration('PT0S')", "duration('PT60S')", "duration('PT1M')", "duration('-P1D')",
	// Points.
	"point({x: 0, y: 0})", "point({x: -0.0, y: 0})", "point({x: 1, y: 2})", "point({x: 1.0, y: 2.0})", "point({x: 1, y: 2, z: 3})", "point({longitude: 1, latitude: 2})", "point({longitude: 1, latitude: 2, height: 0})",
}

func isNaN(v expr.Value) bool {
	f, ok := v.(expr.FloatValue)
	return ok && math.IsNaN(float64(f))
}

// number returns the exact value of a number, an infinity included, and false for NaN and
// for what is no number.
func number(v expr.Value) (*big.Float, bool) {
	switch x := v.(type) {
	case expr.IntegerValue:
		return new(big.Float).SetInt64(int64(x)), true
	case expr.FloatValue:
		if !isNaN(v) {
			return new(big.Float).SetFloat64(float64(x)), true
		}
	}
	return nil, false
}

// equal is the operator = over two values that are not null.
func equal(a, b expr.Value) bool {
	if x, ok := number(a); ok {
		y, ok := number(b)
		return ok && x.Cmp(y) == 0
	}
	if x, ok := a.(expr.ListValue); ok {
		y, ok := b.(expr.ListValue)
		return ok && slices.EqualFunc(x, y, equal)
	}
	if isNaN(a) || a.Kind() != b.Kind() {
		return false
	}
	switch x := a.(type) {
	case expr.DateTimeValue:
		y, _ := b.(expr.DateTimeValue)
		if instantIsEqual {
			return x.T.Equal(y.T)
		}
		return x.T.Equal(y.T) && x.String() == y.String()
	case expr.PointValue:
		y, _ := b.(expr.PointValue)
		return x.SRID == y.SRID && x.X == y.X && x.Y == y.Y && x.Z == y.Z
	case expr.TimeValue:
		y, _ := b.(expr.TimeValue)
		if instantIsEqual {
			return utc(x) == utc(y)
		}
		return x == y
	case expr.StringValue, expr.BoolValue, expr.DateValue, expr.LocalTimeValue, expr.DurationValue:
		return a == b // field by field
	case expr.LocalDateTimeValue:
		return a.String() == b.String()
	}
	panic("onerule: no rule for " + a.String())
}

// utc returns the nanoseconds from midnight UTC to v, not wrapped at midnight.
func utc(v expr.TimeValue) int64 { return v.Nanos - int64(v.OffsetSec)*1_000_000_000 }

// equivalent is the equality of DISTINCT and grouping: = with NaN equal to itself.
func equivalent(a, b expr.Value) bool {
	if isNaN(a) && isNaN(b) {
		return true
	}
	if x, ok := a.(expr.ListValue); ok {
		y, ok := b.(expr.ListValue)
		return ok && slices.EqualFunc(x, y, equivalent)
	}
	return equal(a, b)
}

// ordering is the outcome of the operators <, <=, > and >=.
type ordering struct {
	lt, le, gt, ge verdict
}

// verdict is true, false, null or "the rule does not say".
type verdict string

const (
	yes   verdict = "true"
	no    verdict = "false"
	null  verdict = "null"
	unset verdict = "unset"
)

func say(b bool) verdict {
	if b {
		return yes
	}
	return no
}

// order is the operators <, <=, > and >= over two values that are not null.
//
// The rule leaves open the order of two values of the kinds Duration and Point: the places
// must then agree with the operators, whatever these say.
func order(a, b expr.Value) ordering {
	all := func(v verdict) ordering { return ordering{v, v, v, v} }
	numeric := func(v expr.Value) bool { return v.Kind() == expr.KindInteger || v.Kind() == expr.KindFloat }
	if numeric(a) && numeric(b) {
		x, okX := number(a)
		y, okY := number(b)
		if !okX || !okY {
			return all(no) // NaN
		}
		return by(x.Cmp(y))
	}
	if isNaN(a) || isNaN(b) || a.Kind() != b.Kind() {
		return all(null)
	}
	switch x := a.(type) {
	case expr.StringValue:
		y, _ := b.(expr.StringValue)
		return by(cmp.Compare(x, y))
	case expr.BoolValue:
		y, _ := b.(expr.BoolValue)
		n := map[expr.BoolValue]int{true: 1}
		return by(cmp.Compare(n[x], n[y]))
	case expr.ListValue:
		y, _ := b.(expr.ListValue)
		return orderLists(x, y)
	case expr.LocalTimeValue:
		y, _ := b.(expr.LocalTimeValue)
		return by(cmp.Compare(x.Nanos, y.Nanos))
	case expr.DateValue:
		y, _ := b.(expr.DateValue)
		return by(cmp.Or(cmp.Compare(x.Year, y.Year), cmp.Compare(x.Month, y.Month), cmp.Compare(x.Day, y.Day)))
	case expr.TimeValue:
		y, _ := b.(expr.TimeValue)
		if c := cmp.Compare(utc(x), utc(y)); c != 0 || equal(a, b) {
			return by(c)
		}
	case expr.DateTimeValue:
		y, _ := b.(expr.DateTimeValue)
		if c := x.T.Compare(y.T); c != 0 || equal(a, b) {
			return by(c)
		}
	}
	return all(unset)
}

func by(c int) ordering {
	return ordering{lt: say(c < 0), le: say(c <= 0), gt: say(c > 0), ge: say(c >= 0)}
}

// orderLists compares element by element; the first two that are not equal decide.
func orderLists(a, b expr.ListValue) ordering {
	for i := range min(len(a), len(b)) {
		if isNaN(a[i]) || isNaN(b[i]) {
			_, numA := number(a[i])
			_, numB := number(b[i])
			if (numA || isNaN(a[i])) && (numB || isNaN(b[i])) && !nanOrdersInList {
				return ordering{no, no, no, no}
			}
			if _, ok := number(a[i]); ok {
				return by(-1)
			}
			if _, ok := number(b[i]); ok {
				return by(1)
			}
			if !isNaN(a[i]) || !isNaN(b[i]) {
				return ordering{unset, unset, unset, unset}
			}
			continue
		}
		if a[i].Kind() == expr.KindPoint && b[i].Kind() == expr.KindPoint {
			return ordering{unset, unset, unset, unset} // no order, not even beside itself
		}
		if !equal(a[i], b[i]) {
			if o := order(a[i], b[i]); o.lt != null {
				return o
			}
			return ordering{unset, unset, unset, unset}
		}
	}
	return by(cmp.Compare(len(a), len(b)))
}
