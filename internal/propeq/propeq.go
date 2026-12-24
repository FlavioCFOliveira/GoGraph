// Package propeq is the equality of openCypher over stored property values: the one
// function that decides it for MERGE (cypher/exec) and for graph/query (rmp #4025,
// #4026).
//
// The operator = decides over Cypher values (cypher/expr, Value.Equal) and a UNIQUE
// constraint over keys (store/index, AppendFoldedKey). The three are one relation, except
// that a UNIQUE constraint and DISTINCT hold two NaN to be one value and = does not. The
// battery internal/testfw/battery/onerule compares them over one table of values.
//
// # Concurrency contract
//
// The package has no state: its functions are safe for concurrent use.
package propeq

import (
	"bytes"
	"math"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// Equal reports whether a = b is true:
//
//   - an integer and a float are equal when they are the same number, compared without
//     rounding; NaN equals nothing;
//   - two DateTime, or two Time, are equal when they are the same instant, whatever their
//     offsets and zones ([value.CompareTemporal]); two durations when their components are;
//   - two lists are equal when they have one length and equal elements;
//   - values of other kinds are equal within their kind. A value of no kind (null) equals
//     nothing.
func Equal(a, b value.PropertyValue) bool {
	switch a.Kind() {
	case value.PropInt64:
		x, _ := a.Int64()
		if y, ok := b.Int64(); ok {
			return x == y
		}
		y, ok := b.Float64()
		return ok && intEqualsFloat(x, y)
	case value.PropFloat64:
		x, _ := a.Float64()
		if y, ok := b.Float64(); ok {
			return x == y
		}
		y, ok := b.Int64()
		return ok && intEqualsFloat(y, x)
	case value.PropString:
		x, _ := a.String()
		y, ok := b.String()
		return ok && x == y
	case value.PropBool:
		x, _ := a.Bool()
		y, ok := b.Bool()
		return ok && x == y
	case value.PropTime:
		x, _ := a.Time()
		y, ok := b.Time()
		return ok && x.Equal(y)
	case value.PropBytes:
		x, _ := a.Bytes()
		y, ok := b.Bytes()
		return ok && bytes.Equal(x, y)
	case value.PropTemporal:
		x, _ := a.Temporal()
		y, ok := b.Temporal()
		if !ok {
			return false
		}
		if x.Kind == value.TemporalDuration {
			return x == y // not ordered
		}
		c, ok := value.CompareTemporal(x, y)
		return ok && c == 0
	case value.PropPoint:
		x, _ := a.Point()
		y, ok := b.Point()
		return ok && x == y
	case value.PropList:
		x, _ := a.List()
		y, ok := b.List()
		return ok && slices.EqualFunc(x, y, Equal)
	}
	return false
}

// intEqualsFloat reports whether i and f are the same number.
func intEqualsFloat(i int64, f float64) bool {
	const twoTo63 = 1 << 63
	return f >= -twoTo63 && f < twoTo63 && f == math.Trunc(f) && int64(f) == i
}
