package exec

// write_graph_paged.go — relationship creation with its type (sprint 382 task
// 3450, D6b).
//
// The in-memory engine creates a relationship untyped ([GraphMutator.AddEdgeH])
// and types it afterwards (SetEdgeLabel, SetEdgeLabelAt, SetEdgeLabelByHandle).
// The paged engine stores a relationship as one record whose type is fixed when
// the record is written, so its mutator creates the relationship and its type
// in one call. [addEdgeTyped] is the single place the CREATE and MERGE
// operators create a relationship: it takes the typed route when the mutator
// offers it and the old route otherwise, so the in-memory engine's behaviour is
// unchanged (D16a).

import "github.com/FlavioCFOliveira/GoGraph/graph"

// TypedRelCreator is the optional mutator capability of a storage engine whose
// relationship type is fixed at creation (the paged engine's mutator).
//
// After AddEdgeTyped the operators still issue the in-memory engine's typing
// calls (SetEdgeLabel, SetEdgeLabelAt, SetEdgeLabelByHandle) with the same
// type; an implementation accepts them as no-ops.
//
// Implementations follow [GraphMutator]'s concurrency contract: one operator
// tree owns one instance.
type TypedRelCreator interface {
	// AddEdgeTyped creates a relationship of type relType from src to dst with
	// weight w and returns the endpoints' NodeIDs and the relationship's
	// identity — on the paged engine its relationship id, which id(r) reports.
	AddEdgeTyped(src, dst string, w float64, relType string) (srcID, dstID graph.NodeID, handle uint64, err error)
}

// addEdgeTyped creates the relationship (src, dst) of type relType through mut:
// with [TypedRelCreator.AddEdgeTyped] when mut implements it, with
// [GraphMutator.AddEdgeH] otherwise, the caller then typing it as before.
func addEdgeTyped(mut GraphMutator, src, dst string, w float64, relType string) (srcID, dstID graph.NodeID, handle uint64, err error) {
	if tc, ok := mut.(TypedRelCreator); ok {
		return tc.AddEdgeTyped(src, dst, w, relType)
	}
	return mut.AddEdgeH(src, dst, w)
}
