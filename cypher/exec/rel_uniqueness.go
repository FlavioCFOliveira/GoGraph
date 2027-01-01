package exec

// rel_uniqueness.go — relationship uniqueness between the arms of a join (rmp
// #3778).
//
// No match of a MATCH clause binds one relationship to two relationship patterns
// (openCypher 9, Uniqueness). Inside one path, and in a path correlated with the
// ones before it, each expansion excludes the relationships already bound. The
// arms of a plain [Apply] or of a hash join do not see each other's columns, so
// the join's combined rows are filtered here.

import (
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// relUniquenessScanLimit is the number of id comparisons up to which two
// relationship sets are compared pair by pair; larger ones are sorted first.
const relUniquenessScanLimit = 64

// NewRelUniquenessFilter returns a [Filter] over child that keeps the rows in
// which no relationship held by a column of outer is also held by a column of
// inner. A column holds a relationship in any of its row forms — the raw id an
// expansion emits, a relationship value, the hop list of a variable-length
// expansion, a list of relationship values — or null, which holds none. A column
// beyond the row's width holds none either.
//
// The filter reads the columns as they are: it materialises no entity, and
// allocates only to grow its two id buffers. Like every operator it is NOT safe
// for concurrent use.
func NewRelUniquenessFilter(child Operator, outer, inner []int) *Filter {
	var a, b []uint64
	return NewFilter(child, func(row Row) (expr.Value, error) {
		a = appendRelIDs(a[:0], row, outer)
		b = appendRelIDs(b[:0], row, inner)
		return expr.BoolValue(disjointIDs(a, b)), nil
	})
}

// appendRelIDs appends the ids of the relationships the columns cols of row hold.
func appendRelIDs(ids []uint64, row Row, cols []int) []uint64 {
	for _, c := range cols {
		if c >= 0 && c < len(row) {
			ids = appendExcludedFromValue(ids, row[c])
		}
	}
	return ids
}

// disjointIDs reports whether a and b share no id. It may reorder b.
func disjointIDs(a, b []uint64) bool {
	if len(a)*len(b) <= relUniquenessScanLimit {
		for _, id := range a {
			if slices.Contains(b, id) {
				return false
			}
		}
		return true
	}
	slices.Sort(b)
	for _, id := range a {
		if _, found := slices.BinarySearch(b, id); found {
			return false
		}
	}
	return true
}
