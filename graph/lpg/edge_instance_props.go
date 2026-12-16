package lpg

// SetEdgePropertyAt would set a property on the relationship from src to dst
// with a given 1-based CREATE ordinal. The store has no CREATE ordinals: it
// returns an error wrapping [ErrBackendUnsupported] and changes nothing.
// Address a relationship by handle instead.
func (g *Graph[N, W]) SetEdgePropertyAt(_, _ N, _ int64, _ string, _ PropertyValue) error {

	return unsupportedAt("SetEdgePropertyAt")

}

// EdgePropertiesAt would return the properties of the relationship from src to
// dst with a given 1-based CREATE ordinal. The store has no CREATE ordinals, so
// it always returns nil; [Graph.EdgePropertiesByHandle] reads one relationship.
func (g *Graph[N, W]) EdgePropertiesAt(_, _ N, _ int64) map[string]PropertyValue {

	return nil

}

// EdgePropertiesAtAsOf is [Graph.EdgePropertiesAt] at snap: it always returns
// nil.
func (g *Graph[N, W]) EdgePropertiesAtAsOf(_, _ N, _ int64, _ *Snapshot) map[string]PropertyValue {

	return nil

}
