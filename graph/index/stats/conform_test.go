package stats_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/indexconf"
)

// TestConformance runs the indexconf planner-statistics suite over the
// estimators and the bundle codec of package stats.
func TestConformance(t *testing.T) {
	testfw.Begin(t)
	indexconf.RunStats(t, indexconf.StatsFactory{
		NewHLL: func() indexconf.HLLEstimator { return stats.NewHLL() },
		BuildHistogram: func(v, f []int64, b int, heavy func(int64) bool) indexconf.HistogramEstimator {
			return stats.BuildEquiDepth(v, f, b, heavy)
		},
		BuildTopK:    func(all []stats.MCVEntry[int64], k int) indexconf.MCVLister { return stats.BuildTopK(all, k) },
		AppendBundle: stats.AppendBundle[int64],
		DecodeBundle: stats.DecodeBundle[int64],
	})
}
