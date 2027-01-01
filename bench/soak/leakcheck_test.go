package main_test

import (
	"context"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// verifyNoLeak closes g and then fails t for every goroutine left running. The graph
// runs goroutines of its own until it is closed, and its cleanup runs only after the
// test's body: a check in the body must close it first. The caller has shut its server
// down and waited for its workers. The later Close of the cleanup does nothing.
func verifyNoLeak(t *testing.T, g *lpg.Graph[string, float64]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := g.CloseCtx(ctx); err != nil {
		t.Errorf("close the graph: %v", err)
	}
	goleak.VerifyNone(t)
}

// TestLeakCheck_FindsAnOpenGraph proves that the check of verifyNoLeak can fail: it
// finds the goroutines of a graph left open, and none once the graph is closed.
func TestLeakCheck_FindsAnOpenGraph(t *testing.T) {
	g := fixture.TestStringGraph(t)
	if err := goleak.Find(); err == nil {
		t.Error("the leak check does not find the goroutines of an open graph")
	}
	verifyNoLeak(t, g)
}
