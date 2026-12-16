package adjlist

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// mustAddEdge wraps [AdjList.AddEdge] for tests that expect the call
// to succeed. It fails the test on any error rather than letting a
// would-be-silent failure mask further assertions.
func mustAddEdge[N comparable, W any](tb testing.TB, a *AdjList[N, W], src, dst N, w W) {
	tb.Helper()
	if err := a.AddEdge(src, dst, w); err != nil {
		tb.Fatalf("AddEdge(%v, %v): %v", src, dst, err)
	}
}

// mustAddNode wraps [AdjList.AddNode] for tests that expect the call
// to succeed.
func mustAddNode[N comparable, W any](tb testing.TB, a *AdjList[N, W], n N) {
	tb.Helper()
	if err := a.AddNode(n); err != nil {
		tb.Fatalf("AddNode(%v): %v", n, err)
	}
}

// LoadEntryHandles is a test convenience over the handle column of key's entry.
func (a *AdjList[N, W]) LoadEntryHandles(key N) ([]graph.NodeID, []uint64) {
	id, ok := a.Mapper().Lookup(key)
	if !ok {
		return nil, nil
	}
	nbs, _, hs := a.LoadEntryH(id)
	return nbs, hs
}
