package funcs

// minmax_canonical.go — the canonical min/max tie representative (rmp #2124).
//
// [expr.Compare] orders some distinct representations as equal: int 1 and
// float 1.0, +0.0 and -0.0, two NaN payloads, two DateTimes at the same instant
// in different zones, and lists or maps built from such values. min and max
// used to keep the FIRST-SEEN member of such a tie, so the representation they
// returned depended on scan order, which is not stable across independently
// built graphs. They now keep the canonical-least member, defined below.
//
// cypher/exec carries an identical copy (exec/minmax_canonical.go) for the
// columnar and parallel kernels, because this package cannot export it without
// widening the public API; exec/minmax_canonical_test.go pins the two together.

import (
	"math"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// canonicalBefore reports whether a precedes b in the canonical order of the
// representations inside one [expr.Compare]-equivalence class. The caller must
// already know that Compare(a, b) == 0; for such a pair it is a strict total
// order on representations, so a set of tied values has exactly one
// canonical-least member whatever order it is visited in.
//
// The order: an integer precedes a float; two floats order by IEEE-754 bit
// pattern; two DateTimes by UTC offset, then location name; two lists element by
// element; two maps by sorted key list, then value by value. Every other kind
// ties under Compare only when the representations are identical, so it reports
// false.
func canonicalBefore(a, b expr.Value) bool {
	switch av := a.(type) {
	case expr.IntegerValue:
		_, isFloat := b.(expr.FloatValue)
		return isFloat
	case expr.FloatValue:
		bv, ok := b.(expr.FloatValue)
		return ok && math.Float64bits(float64(av)) < math.Float64bits(float64(bv))
	case expr.DateTimeValue:
		bv, ok := b.(expr.DateTimeValue)
		if !ok {
			return false
		}
		_, ao := av.T.Zone()
		_, bo := bv.T.Zone()
		if ao != bo {
			return ao < bo
		}
		return av.T.Location().String() < bv.T.Location().String()
	case expr.ListValue:
		bv, ok := b.(expr.ListValue)
		if !ok {
			return false
		}
		for i := range min(len(av), len(bv)) {
			if canonicalBefore(av[i], bv[i]) {
				return true
			}
			if canonicalBefore(bv[i], av[i]) {
				return false
			}
		}
		return false
	case expr.MapValue:
		bv, ok := b.(expr.MapValue)
		return ok && canonicalMapBefore(av, bv)
	}
	return false
}

// canonicalMapBefore orders two maps that [expr.Compare] ties (it compares maps
// by hash): by their sorted key lists, then key by key by Compare and, for a
// Compare-tie, by [canonicalBefore]. It allocates the two key lists, which is
// paid only when two map extrema tie.
func canonicalMapBefore(a, b expr.MapValue) bool {
	ak := sortedKeys(a)
	bk := sortedKeys(b)
	if c := slices.Compare(ak, bk); c != 0 {
		return c < 0
	}
	for _, k := range ak {
		if c := expr.Compare(a[k], b[k]); c != 0 {
			return c < 0
		}
		if canonicalBefore(a[k], b[k]) {
			return true
		}
		if canonicalBefore(b[k], a[k]) {
			return false
		}
	}
	return false
}

func sortedKeys(m expr.MapValue) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
