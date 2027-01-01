package lpg

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// *Graph implements the fallible graph contract.
var _ graph.GraphV2[string, float64] = (*Graph[string, float64])(nil)

// Order returns the number of nodes that exist at the newest committed state.
// It implements [graph.GraphV2]; it returns ctx's error or the store's read
// error.
//
// The cost is the backend's. The paged engine ([paged.ReadView.Order]) answers
// from its count store when the count is exact at that snapshot, otherwise by
// one scan of the nodes.
//
// Safe for concurrent use.
func (g *Graph[N, W]) Order(ctx context.Context) (uint64, error) {

	return g.backend.Order(ctx)

}

// Size returns the number of edges at the newest committed state whose two
// endpoints exist; parallel edges count separately. It implements
// [graph.GraphV2]; it returns ctx's error or the store's read error.
//
// The cost is the backend's. The paged engine ([paged.ReadView.Size]) answers
// from its count store when the count is exact at that snapshot, otherwise by
// one scan of the relationships.
//
// Safe for concurrent use.
func (g *Graph[N, W]) Size(ctx context.Context) (uint64, error) {

	return g.backend.Size(ctx)

}

// HasEdge reports whether an edge from src to dst exists at the newest
// committed state with both endpoints existing. It returns false when either
// endpoint is unknown. It implements [graph.GraphV2]; the only error is ctx's.
//
// Safe for concurrent use.
func (g *Graph[N, W]) HasEdge(ctx context.Context, src, dst N) (bool, error) {

	return g.backend.HasEdge(ctx, src, dst)

}

// View opens a [graph.View] pinned at the newest committed state: the view
// registers in the purge horizon and reads at one snapshot instant, as a
// [Graph.BeginRead] snapshot does. The caller must call Close on it; until then the view
// holds back the reclamation of every version it can read. It implements
// [graph.GraphV2]; the only error is ctx's, checked before the view opens.
//
// The returned view is safe for concurrent use by several goroutines for every
// method except Close, which must not run concurrently with any other method
// of the same view.
//
// Safe for concurrent use.
func (g *Graph[N, W]) View(ctx context.Context) (graph.View[N, W], error) {

	return g.backend.View(ctx)

}
