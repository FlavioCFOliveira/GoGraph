package query

// compare.go — the range predicate and the openCypher comparators every
// predicate of this package evaluates with ([equalValue] lives in query.go).

import (
	"cmp"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// withRange matches nodes whose given property lies in the inclusive interval
// [lo, hi] under openCypher comparability. It is the range counterpart to
// withProperty.
type withRange[N comparable, W any] struct {
	lo, hi lpg.PropertyValue
	key    string
}

// Match implements the per-node comparison for a range predicate: it keeps a
// node when its property value satisfies BOTH bound tests of [WithRange] —
// v >= lo and v <= hi — each evaluated independently under openCypher's
// comparability rules, so lo and hi need not share a kind. INTEGER and FLOAT
// compare in one numeric order, exactly (an int64 is never widened to float64);
// every other cross-kind pair is not comparable and its bound test is false.
//
// It reads the property at the graph's newest committed state through
// [lpg.Graph.NodePropertyByID]; a [StorePattern] evaluates the same comparison
// at its own snapshot.
func (p withRange[N, W]) Match(g *lpg.Graph[N, W], id graph.NodeID) bool {
	v, ok := g.NodePropertyByID(id, p.key)
	if !ok {
		return false
	}
	return valueInRange(v, p.lo, p.hi)
}

// WithRange returns a [Predicate] selecting nodes whose named property lies in
// the inclusive interval [lo, hi].
//
// # Comparison semantics
//
// The two bound tests — v >= lo and v <= hi — are INDEPENDENT, exactly as
// openCypher's comparability rules make them, so lo and hi need not share a
// kind. A bound test holds only when the two values are comparable AND the
// relation is true:
//
//   - STRING against STRING: byte-wise order.
//   - INTEGER against INTEGER, FLOAT against FLOAT, and INTEGER against FLOAT:
//     one numeric order, compared EXACTLY. An int64 is never widened to
//     float64, so 4611686018427387905 and 4611686018427387900 stay distinct
//     even though both round to the same float64 (2^62).
//   - TEMPORAL against TEMPORAL of the same kind: [lpg.CompareTemporal] —
//     Date by day, LocalTime by time of day, Time and DateTime by instant,
//     whatever the offset and the zone, LocalDateTime by wall clock.
//   - Every other pair — a number against a string, a temporal against a string
//     or another temporal kind, or either side a stored [lpg.PropBool],
//     [lpg.PropBytes], [lpg.PropTime] or [lpg.PropList] — is not comparable,
//     and its bound test is false.
//
// A NaN operand makes every comparison FALSE (never null), which is the
// IEEE-754 outcome openCypher adopts: a NaN property value never matches, and a
// NaN bound matches nothing.
//
// # Bounds without an order
//
// Boolean, byte-array, list, point, duration, [lpg.PropTime] and null values have no
// order here, so a range with such a bound could match nothing. [StorePattern.Vertex]
// refuses it: [StorePattern.Err] returns [ErrUnorderedBound]. A Match of the predicate
// alone, which has no error to return, reports false.
//
// # Index acceleration
//
// When the store has a property index covering the predicate's (label,
// property) pair and the same [StorePattern.Vertex] call constrains that label,
// the pattern narrows its working set with one index seek; the per-node
// comparison above still runs over what the seek left, so the answer is
// identical to the answer the same query returns with no index present.
func WithRange[N comparable, W any](key string, lo, hi lpg.PropertyValue) Predicate[N, W] {
	return withRange[N, W]{key: key, lo: lo, hi: hi}
}

// ordered reports whether [WithRange] orders values of the kind of v: whether v compares
// with a value of its own kind. NaN is a number, and is ordered in this sense.
func ordered(v lpg.PropertyValue) bool {
	switch v.Kind() {
	case lpg.PropInt64, lpg.PropFloat64, lpg.PropString:
		return true
	case lpg.PropTemporal:
		t, _ := v.Temporal()
		return t.Kind != lpg.TemporalDuration
	}
	return false
}

// valueInRange reports whether v satisfies both bound tests of [WithRange]:
// v >= lo AND v <= hi, each under openCypher comparability and each independent
// of the other, so lo and hi need not share a kind.
//
// It is the predicate's DEFINITION: an index seek only narrows the working set,
// and this comparison decides over what the seek left.
func valueInRange(v, lo, hi lpg.PropertyValue) bool {
	if c, ok := compareValues(v, lo); !ok || c < 0 {
		return false
	}
	c, ok := compareValues(v, hi)
	return ok && c <= 0
}

// compareValues orders two [lpg.PropertyValue]s under openCypher's
// comparability rules, returning -1, 0 or +1 for a < b, a == b and a > b.
//
// ok is false when the pair is NOT ordered, and the caller must then treat
// every relational test over it as false. Two situations produce ok=false, and
// collapsing them is deliberate because [WithRange] cannot distinguish their
// outcomes:
//
//   - A cross-type pair other than INTEGER/FLOAT. openCypher makes comparing
//     across types null, and a null bound test fails the filter exactly as a
//     false one does.
//   - A NaN operand. Every comparison involving NaN is FALSE, so reporting the
//     pair as unordered yields the same false for >=, <= and ==.
//
// It is NOT an equality or an equivalence test and must not be reused as one:
// all three unify INTEGER and FLOAT but they differ at NaN, where equivalence
// holds (a value set folds NaN onto itself — cypher/exec/constraints.go
// floatCanonicalKey) and comparability does not.
func compareValues(a, b lpg.PropertyValue) (int, bool) {
	switch a.Kind() {
	case lpg.PropString:
		if b.Kind() != lpg.PropString {
			return 0, false
		}
		x, _ := a.String()
		y, _ := b.String()
		return cmp.Compare(x, y), true
	case lpg.PropInt64:
		x, _ := a.Int64()
		switch b.Kind() {
		case lpg.PropInt64:
			y, _ := b.Int64()
			return cmp.Compare(x, y), true
		case lpg.PropFloat64:
			y, _ := b.Float64()
			return cmpInt64Float64(x, y)
		}
		return 0, false
	case lpg.PropFloat64:
		x, _ := a.Float64()
		switch b.Kind() {
		case lpg.PropInt64:
			y, _ := b.Int64()
			c, ok := cmpInt64Float64(y, x)
			return -c, ok
		case lpg.PropFloat64:
			y, _ := b.Float64()
			// Raw IEEE-754 comparison, deliberately: it is what makes every
			// relation against NaN FALSE rather than giving NaN a position in the
			// order. cmp.Compare cannot be used here — it treats NaN as less than
			// every non-NaN and equal to itself, which is a sortable total order
			// and neither the comparability rule nor openCypher's ORDER BY rule
			// (which places NaN after every number — cypher/expr/value.go
			// cmpFloat64).
			switch {
			case x < y:
				return -1, true
			case x > y:
				return 1, true
			case x == y:
				return 0, true
			}
			return 0, false // an operand is NaN
		}
		return 0, false
	case lpg.PropTemporal:
		x, _ := a.Temporal()
		y, ok := b.Temporal()
		if !ok {
			return 0, false
		}
		return lpg.CompareTemporal(x, y)
	}
	// PropBool, PropTime, PropBytes and PropList are not ordered scalars under
	// openCypher comparability, so no bound test over them can hold.
	return 0, false
}

// float64TwoTo63 is 2^63 as a float64, which is exactly representable. Every
// int64 is strictly below it and at or above its negation, so comparing a
// float64 against it is what makes the float64 -> int64 conversion in
// [cmpInt64Float64] well defined.
const float64TwoTo63 = 9223372036854775808.0

// cmpInt64Float64 compares an int64 against a float64 EXACTLY — as
// unlimited-precision numbers — returning -1, 0 or +1 for i < f, i == f and
// i > f. ok is false when f is NaN, which is not a position in the order.
//
// It never widens i to float64. float64(i) rounds for |i| > 2^53, so a widening
// comparison would fold 4611686018427387905 and 4611686018427387900 onto the
// same value (both round to 2^62) and report them equal — which the openCypher
// TCK explicitly forbids (expressions/comparison/Comparison1.feature, the
// large-integer inequality scenarios). The precedent for refusing a lossy
// widening in this repository is the int64 round-trip guard in
// cypher/exec/constraints.go floatCanonicalKey.
func cmpInt64Float64(i int64, f float64) (int, bool) {
	if math.IsNaN(f) {
		return 0, false
	}
	// A float outside int64's range settles the comparison on its own; the two
	// guards also cover +Inf and -Inf, and are what bound the conversion below.
	if f >= float64TwoTo63 {
		return -1, true
	}
	if f < -float64TwoTo63 {
		return 1, true
	}
	// f is finite and within int64 range, so its integral part converts exactly.
	t := math.Trunc(f)
	if c := cmp.Compare(i, int64(t)); c != 0 {
		return c, true
	}
	// Equal integral parts: the fractional part decides. Trunc rounds towards
	// zero, so a positive f has f > t and a negative f has f < t.
	switch {
	case f > t:
		return -1, true
	case f < t:
		return 1, true
	}
	return 0, true
}

// isNumericKind reports whether k is one of the two kinds openCypher places in
// a single numeric order.
func isNumericKind(k lpg.PropertyKind) bool {
	return k == lpg.PropInt64 || k == lpg.PropFloat64
}
