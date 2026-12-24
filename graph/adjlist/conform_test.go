package adjlist_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/graphconf"
)

// TestAdjListConformance runs the graph.Graph conformance suite over
// adjlist.AdjList, with MaxShardCapacity 1 as the bounded resource.
func TestAdjListConformance(t *testing.T) {
	testfw.Begin(t)
	graphconf.RunGraph(t, func(*testing.T, *testfw.Env) graph.Graph[int64, float64] {
		return adjlist.New[int64, float64](adjlist.Config{})
	}, graphconf.GraphCaps{
		Bounded: func(*testing.T, *testfw.Env) graph.Graph[int64, float64] {
			return adjlist.New[int64, float64](adjlist.Config{MaxShardCapacity: 1})
		},
		BoundErr: adjlist.ErrShardFull,
	})
}
