package lpg

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// SetEdgeRelTypeAtSlotByID attaches name as a relationship type to the ONE slot
// of the directed pair (srcID → dstID) sitting at the supplied canonical ordinal
// (see the file comment). It reports whether the ordinal resolved to a slot; a
// pair holding fewer slots than the ordinal demands is a no-op returning false,
// which is how the snapshot apply path degrades when the adjacency it replays
// onto is not the one the records were written from.
//
// It is the per-SLOT counterpart of [Graph.SetEdgeLabel], which names the PAIR
// and therefore types every free column-typed slot of it. The type goes into the
// slot's own label column when that column is free. When the column already
// holds a DIFFERENT type the call does NOT overwrite it — a slot carries
// {inline} plus the pair's overflow, so the extra type spills to the overflow,
// exactly where SetEdgeLabel puts a type it cannot place per slot. Not
// overwriting is what keeps a snapshot replayed on top of a WAL tail from
// destroying the tail's more recent type. Re-asserting a type the slot already
// holds inline is a no-op that still reports true.
//
// It does NOT write the by-handle type store, which has its own durable
// component and stays authoritative for the slots it covers; this writes the
// adjacency label column, which is what [Graph.EdgeLabels],
// [Graph.HasEdgeLabel] and [Graph.RelationshipTypesInUse] read regardless of
// whether a handle record also exists.
//
// SetEdgeRelTypeAtSlotByID is safe for concurrent use.
//
// It refuses a relationship type longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748).
// The error result is a breaking change: SetEdgeRelTypeAtSlotByID used to
// return the bool alone.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an error
// wrapping [ErrDirectWriteConflict], reporting false and changing nothing, while
// another transaction holds an uncommitted write on src's adjacency or the
// pair's overflow relationship types. The refusal is retryable.
//
// On a graph with a storage backend ([BackendData]) it returns
// [ErrRelTypeImmutable] and changes nothing: the store fixes a relationship's
// type at creation (D565).
func (g *Graph[N, W]) SetEdgeRelTypeAtSlotByID(_, _ graph.NodeID, _ int, _ string) (bool, error) {

	return false, fmt.Errorf("%w: SetEdgeRelTypeAtSlotByID", ErrRelTypeImmutable)

}

// AddEdgeRelTypeOverflowByID adds name to the OVERFLOW list of the directed pair
// (srcID → dstID) — the per-pair half of its type state, read by
// [Graph.slotCarriesType] as carried by every column-typed slot of the pair. It
// reports whether the list changed; re-asserting a type already present reports
// false.
//
// It exists so the snapshot apply path can restore a pair's overflow exactly as
// it stood, instead of re-deriving it from a placement heuristic. Ordinary
// callers should use [Graph.SetEdgeLabel], which decides for itself whether a
// type fits in a slot's column or has to spill.
//
// Unlike [Graph.SetEdgeLabel] it does NOT require the edge to exist: an overflow
// entry for an absent pair is inert, and the apply path has already checked
// [adjlist.AdjList.HasEdge] before calling.
//
// AddEdgeRelTypeOverflowByID is safe for concurrent use.
//
// It refuses a relationship type longer than [MaxTokenLen] bytes with an error wrapping
// [ErrTokenTooLong], before changing any state (rmp #2748).
// The error result is a breaking change: AddEdgeRelTypeOverflowByID used to
// return the bool alone.
//
// It runs as a single-operation transaction (rmp #2947): it refuses with an error
// wrapping [ErrDirectWriteConflict], reporting false and changing nothing, while
// another transaction holds an uncommitted write on the pair's overflow
// relationship types. The refusal is retryable.
//
// On a graph with a storage backend ([BackendData]) it returns
// [ErrRelTypeImmutable] and changes nothing: the store fixes a relationship's
// type at creation (D565).
func (g *Graph[N, W]) AddEdgeRelTypeOverflowByID(_, _ graph.NodeID, _ string) (bool, error) {

	return false, fmt.Errorf("%w: AddEdgeRelTypeOverflowByID", ErrRelTypeImmutable)

}
