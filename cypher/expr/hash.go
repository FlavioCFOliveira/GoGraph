package expr

// hash.go — row-level hashing helpers for the Cypher executor.
//
// HashRow produces a single uint64 fingerprint for a Row (slice of Values) by
// combining each element's Hash() using a polynomial rolling hash. Hash() depends
// on the representation of a value, so HashRow does not serve DISTINCT, grouping
// or a join: those use [HashRowEquivalent], which agrees with [Equivalent].
//
// Collision probability follows birthday paradox at 64-bit width; a caller must
// still perform an element-wise check before declaring two rows the same.
//
// # Concurrency
//
// HashRow is pure and safe for concurrent use.

// HashRow returns a uint64 hash that represents the ordered sequence of values
// in row, folding each element's [Value.Hash]. Two rows whose elements are pairwise
// of the same type and the same value have the same hash; the inverse is not
// guaranteed.
//
// It does NOT follow openCypher equality or equivalence: 1 and 1.0 are equal but
// hash apart, and so do rows holding them. Use [HashRowEquivalent] to bucket rows
// for [Equivalent].
//
// NULL contributes its own hash (0).
func HashRow(row []Value) uint64 {
	const (
		offset uint64 = 14695981039346656037
		prime  uint64 = 1099511628211
	)
	h := offset
	for _, v := range row {
		h = h*prime ^ v.Hash()
	}
	return h
}
