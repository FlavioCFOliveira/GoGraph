package funcs

// minmax_canonical.go — the canonical min/max tie representative (rmp #2124).
//
// [expr.Compare] orders some distinct representations as equal: int 1 and
// float 1.0, +0.0 and -0.0, two NaN payloads, two DateTimes or two
// Times of one instant with different offsets, and lists or maps built from such values. min and max
// used to keep the FIRST-SEEN member of such a tie, so the representation they
// returned depended on scan order, which is not stable across independently
// built graphs. They now keep the canonical-least member, defined below.
//
// cypher/exec carries an identical copy (exec/minmax_canonical.go) for the
// columnar and parallel kernels, because this package cannot export it without
// widening the public API; exec/minmax_canonical_test.go pins the two together.

import (
	"cmp"
	"math"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// canonicalBefore reports whether a precedes b in the canonical order of the
// representations inside one [expr.Compare]-equivalence class. The caller must
// already know that Compare(a, b) == 0; for such a pair it is a strict total
// order on representations, so a set of tied values has exactly one
// canonical-least member whatever order it is visited in.
func canonicalBefore(a, b expr.Value) bool { return canonicalOrder(a, b) < 0 }

// canonicalOrder is the canonical order as a three-way comparison: negative when a
// precedes b, 0 when neither does. It visits each pair of elements once; asking first
// whether a precedes b and then whether b precedes a doubled the work at each level of a
// nested list (rmp #3987).
//
// The order: an integer precedes a float; two floats order by IEEE-754 bit
// pattern; two DateTimes by UTC offset, then location name; two Times by UTC offset;
// two lists element by element; two maps by sorted key list, then value by value. Every other kind
// ties under Compare only when the representations are identical, so it is 0.
func canonicalOrder(a, b expr.Value) int {
	switch av := a.(type) {
	case expr.IntegerValue:
		if _, isFloat := b.(expr.FloatValue); isFloat {
			return -1
		}
	case expr.FloatValue:
		switch bv := b.(type) {
		case expr.IntegerValue:
			return 1
		case expr.FloatValue:
			return cmp.Compare(math.Float64bits(float64(av)), math.Float64bits(float64(bv)))
		}
	case expr.DateTimeValue:
		bv, ok := b.(expr.DateTimeValue)
		if !ok {
			return 0
		}
		_, ao := av.T.Zone()
		_, bo := bv.T.Zone()
		if ao != bo {
			return cmp.Compare(ao, bo)
		}
		return cmp.Compare(av.T.Location().String(), bv.T.Location().String())
	case expr.TimeValue:
		if bv, ok := b.(expr.TimeValue); ok {
			return cmp.Compare(av.OffsetSec, bv.OffsetSec)
		}
	case expr.ListValue:
		bv, ok := b.(expr.ListValue)
		if !ok {
			return 0
		}
		for i := range min(len(av), len(bv)) {
			if c := canonicalOrder(av[i], bv[i]); c != 0 {
				return c
			}
		}
	case expr.MapValue:
		if bv, ok := b.(expr.MapValue); ok {
			return canonicalMapOrder(av, bv)
		}
	}
	return 0
}

// canonicalMapOrder orders two maps that [expr.Compare] ties: by their sorted key
// lists, then key by key by Compare and, for a Compare-tie, by [canonicalOrder]. It
// allocates the two key lists, which is paid only when two map extrema tie.
func canonicalMapOrder(a, b expr.MapValue) int {
	ak := sortedKeys(a)
	bk := sortedKeys(b)
	if c := slices.Compare(ak, bk); c != 0 {
		return c
	}
	for _, k := range ak {
		if c := expr.Compare(a[k], b[k]); c != 0 {
			return c
		}
		if c := canonicalOrder(a[k], b[k]); c != 0 {
			return c
		}
	}
	return 0
}

func sortedKeys(m expr.MapValue) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
