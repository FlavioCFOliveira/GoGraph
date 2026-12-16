package lpg

// SetEdgeLabelAt would set the type of the relationship from src to dst with a
// given 1-based CREATE ordinal. The store has no CREATE ordinals: it returns an
// error wrapping [ErrBackendUnsupported] and changes nothing. Address a
// relationship by handle instead.
func (g *Graph[N, W]) SetEdgeLabelAt(_, _ N, _ int64, _ string) error {

	return unsupportedAt("SetEdgeLabelAt")

}

// EdgeLabelsAt would return the type of the relationship from src to dst with a
// given 1-based CREATE ordinal. The store has no CREATE ordinals, so it always
// returns nil; [Graph.EdgeLabelsByHandle] reads one relationship.
func (g *Graph[N, W]) EdgeLabelsAt(_, _ N, _ int64) []string {

	return nil

}

// EdgeLabelsAtAsOf is [Graph.EdgeLabelsAt] at snap: it always returns nil.
func (g *Graph[N, W]) EdgeLabelsAtAsOf(_, _ N, _ int64, _ *Snapshot) []string {

	return nil

}

// RemoveEdgeInstance would discard the labels and properties of the
// relationship from src to dst with a given 1-based CREATE ordinal. The store
// has no CREATE ordinals: it returns an error wrapping [ErrBackendUnsupported]
// and changes nothing. Address a relationship by handle instead.
func (g *Graph[N, W]) RemoveEdgeInstance(_, _ N, _ int64) error {

	return unsupportedAt("RemoveEdgeInstance")

}
