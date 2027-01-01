package lpg

// NodeLabelsInUse returns the sorted names of the labels some node carries at
// the newest committed state. The slice is non-nil and owned by the caller.
//
// Safe for concurrent use. It is lossy: a storage failure reads as an empty
// slice (see the package documentation).
func (g *Graph[N, W]) NodeLabelsInUse() []string {

	return g.bInUse(false)

}

// PropertyKeysInUse returns the sorted names of the property keys some node or
// relationship carries at the newest committed state. The slice is non-nil and
// owned by the caller.
//
// Safe for concurrent use. It is lossy: a storage failure reads as an empty
// slice (see the package documentation).
func (g *Graph[N, W]) PropertyKeysInUse() []string {

	return g.bInUse(true)

}
