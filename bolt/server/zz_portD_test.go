package server

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// portDActiveSnapshots returns the number of read snapshots registered in the
// paged engine's reader horizon: the paged counterpart of the old engine's
// MVCCStats().ActiveSnapshots.
func portDActiveSnapshots(tb testing.TB, g *lpg.Graph[string, float64]) int {
	tb.Helper()
	pg, ok := g.Backend().(*paged.Graph[string, float64])
	if !ok {
		tb.Fatalf("backend is %T, want *paged.Graph[string, float64]", g.Backend())
	}
	return pg.Components().Horizon.Active()
}
