package lpg

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// SetEdgeRelTypeAtSlotByID would set the type of the relationship from srcID to
// dstID at a given ordinal among the pair's relationships. The store fixes a
// relationship's type at creation, so it always reports false with an error
// wrapping [ErrRelTypeImmutable] and changes nothing.
func (g *Graph[N, W]) SetEdgeRelTypeAtSlotByID(_, _ graph.NodeID, _ int, _ string) (bool, error) {

	return false, fmt.Errorf("%w: SetEdgeRelTypeAtSlotByID", ErrRelTypeImmutable)

}

// AddEdgeRelTypeOverflowByID would add a type to the directed pair (srcID,
// dstID) without naming a relationship. The store fixes a relationship's type
// at creation, so it always reports false with an error wrapping
// [ErrRelTypeImmutable] and changes nothing.
func (g *Graph[N, W]) AddEdgeRelTypeOverflowByID(_, _ graph.NodeID, _ string) (bool, error) {

	return false, fmt.Errorf("%w: AddEdgeRelTypeOverflowByID", ErrRelTypeImmutable)

}
