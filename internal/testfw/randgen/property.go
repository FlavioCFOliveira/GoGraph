package randgen

import (
	"math"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
)

// allKinds lists every value.PropertyKind constant of graph/lpg/value.
var allKinds = [...]value.PropertyKind{
	value.PropString, value.PropInt64, value.PropFloat64, value.PropBool, value.PropTime,
	value.PropBytes, value.PropList, value.PropTemporal, value.PropPoint,
}

// Kinds returns every value.PropertyKind the generators produce: each
// constant of graph/lpg/value's PropertyKind block. The slice is a fresh copy.
func Kinds() []value.PropertyKind { return append([]value.PropertyKind(nil), allKinds[:]...) }

// adversarialPercent is the probability, in percent, that [PropertyValue]
// draws a scalar from the matching shapegen.Adversarial* corpus.
const adversarialPercent = 10

// maxListLen bounds the length of a generated list.
const maxListLen = 16

// The shapegen corpora hold 1 MiB entries built on each call; they are built
// once per process. The strings are immutable; byte slices are copied before
// they are returned.
var (
	advStrings = sync.OnceValue(shapegen.AdversarialStrings)
	advBytes   = sync.OnceValue(shapegen.AdversarialBytes)
)

// PropertyValue returns a property value of a kind drawn uniformly from kinds
// (every kind of [Kinds] when kinds is empty), each payload biased to its
// extremes: strings of every [StringKind] but Token, the full int64 and
// float64 ranges (NaN, ±Inf, ±0 and subnormals included), times over the
// int64-nanosecond range the store accepts, byte slices from [Bytes],
// temporals from [Temporal] and points from [Point]. With probability 1/10 a
// string, integer, float, boolean, time or byte-slice value is taken from the
// matching shapegen.Adversarial* corpus instead.
//
// A list is flat — empty, one element, or up to 16 — with elements of one
// non-list kind of kinds (or any non-list kind when kinds holds only
// value.PropList), and, rarely, of mixed kinds. Lists do not nest: the value
// package admits any depth, but the store's VE1 codec (store/record
// AppendValue) refuses a nested list, so a nested list could never be stored.
//
// String and byte-slice payloads, a list's included, total at most maxBytes
// bytes. It panics on a negative maxBytes or an unknown kind.
func PropertyValue(r *rand.Rand, kinds []value.PropertyKind, maxBytes int) value.PropertyValue {
	if maxBytes < 0 {
		panic("randgen: PropertyValue with a negative maxBytes")
	}
	if len(kinds) == 0 {
		kinds = allKinds[:]
	}
	k := kinds[r.IntN(len(kinds))]
	if k != value.PropList {
		return scalarValue(r, k, maxBytes)
	}
	elemKinds := make([]value.PropertyKind, 0, len(kinds))
	for _, ek := range kinds {
		if ek != value.PropList {
			elemKinds = append(elemKinds, ek)
		}
	}
	if len(elemKinds) == 0 {
		elemKinds = append(elemKinds, allKinds[:]...)
		elemKinds = removeKind(elemKinds, value.PropList)
	}
	var n int
	switch r.IntN(4) {
	case 0:
		n = 0
	case 1:
		n = 1
	default:
		n = r.IntN(maxListLen + 1)
	}
	mixed := r.IntN(10) == 0
	ek := elemKinds[r.IntN(len(elemKinds))]
	elems := make([]value.PropertyValue, n)
	budget := maxBytes
	for i := range elems {
		if mixed {
			ek = elemKinds[r.IntN(len(elemKinds))]
		}
		share := budget / (n - i)
		elems[i] = scalarValue(r, ek, share)
		budget -= payloadLen(elems[i])
	}
	return value.ListValue(elems)
}

// removeKind returns ks without k, reusing its array.
func removeKind(ks []value.PropertyKind, k value.PropertyKind) []value.PropertyKind {
	out := ks[:0]
	for _, x := range ks {
		if x != k {
			out = append(out, x)
		}
	}
	return out
}

// payloadLen is the string or byte-slice length of a scalar value, 0 for
// every other kind.
func payloadLen(v value.PropertyValue) int {
	if s, ok := v.String(); ok {
		return len(s)
	}
	if b, ok := v.Bytes(); ok {
		return len(b)
	}
	return 0
}

// scalarValue returns a value of the non-list kind k.
func scalarValue(r *rand.Rand, k value.PropertyKind, maxBytes int) value.PropertyValue {
	adv := r.IntN(100) < adversarialPercent
	switch k {
	case value.PropString:
		if adv {
			if s, ok := pickFitting(r, advStrings(), maxBytes, func(s string) int { return len(s) }); ok {
				return value.StringValue(s)
			}
		}
		return value.StringValue(String(r, stringKinds[r.IntN(len(stringKinds)-1)], maxBytes)) // Token is the last kind
	case value.PropInt64:
		if adv {
			return value.Int64Value(pick(r, shapegen.AdversarialIntWeights()))
		}
		return value.Int64Value(Int64(r, math.MinInt64, math.MaxInt64))
	case value.PropFloat64:
		if adv {
			return value.Float64Value(pick(r, shapegen.AdversarialFloatWeights()))
		}
		return value.Float64Value(Float64(r, math.Inf(-1), math.Inf(1)))
	case value.PropBool:
		if adv {
			return value.BoolValue(pick(r, shapegen.AdversarialBools()))
		}
		return value.BoolValue(Bool(r))
	case value.PropTime:
		if adv {
			return value.TimeValue(pick(r, shapegen.AdversarialTimes()))
		}
		return value.TimeValue(time.Unix(0, Int64(r, math.MinInt64, math.MaxInt64)).UTC())
	case value.PropBytes:
		if adv {
			if b, ok := pickFitting(r, advBytes(), maxBytes, func(b []byte) int { return len(b) }); ok {
				return value.BytesValue(append([]byte{}, b...))
			}
		}
		return value.BytesValue(Bytes(r, drawLen(r, maxBytes)))
	case value.PropTemporal:
		return value.TemporalValue(Temporal(r))
	case value.PropPoint:
		return value.PointValue(Point(r))
	default:
		panic("randgen: PropertyValue with an unknown or list element kind")
	}
}

// pick returns a uniformly random element of s, which must not be empty.
func pick[T any](r *rand.Rand, s []T) T { return s[r.IntN(len(s))] }

// pickFitting returns a uniformly random element of s whose size is at most
// maxBytes; ok is false when none fits.
func pickFitting[T any](r *rand.Rand, s []T, maxBytes int, size func(T) int) (T, bool) {
	n := 0
	for _, x := range s {
		if size(x) <= maxBytes {
			n++
		}
	}
	var zero T
	if n == 0 {
		return zero, false
	}
	i := r.IntN(n)
	for _, x := range s {
		if size(x) <= maxBytes {
			if i == 0 {
				return x, true
			}
			i--
		}
	}
	return zero, false
}
