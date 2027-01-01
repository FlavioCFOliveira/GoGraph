package lpg_test

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/graphconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
)

// conformCloseTimeout bounds the Close of a conformance engine.
const conformCloseTimeout = 60 * time.Second

// TestLPGConformance runs the graph.GraphV2 conformance suite over lpg.Graph
// on the paged engine's in-memory mode with randomised options.
func TestLPGConformance(t *testing.T) {
	testfw.Begin(t)
	graphconf.RunGraphV2(t, func(t *testing.T, env *testfw.Env) graph.GraphV2[int64, float64] {
		return openConformLPG(t, env)
	})
}

// openConformLPG returns an lpg.Graph over an in-memory paged engine opened
// with engcfg options; closing the lpg graph, which lpgtest.Own does when the
// test ends, closes the engine.
func openConformLPG(t *testing.T, env *testfw.Env) *lpg.Graph[int64, float64] {
	t.Helper()
	opts, _ := engcfg.New(t, env).Paged()
	pg, err := paged.OpenInMemory[int64, float64](t.Context(), paged.Config[int64, float64]{
		Codec: codec.Int64(), WeightCodec: codec.Float64Weight(),
	}, &opts)
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), conformCloseTimeout)
		defer cancel()
		if err := pg.Close(ctx); err != nil {
			t.Errorf("paged.Graph.Close: %v", err)
		}
	})
	g, err := lpg.NewWithBackend[int64, float64](pg)
	if err != nil {
		t.Fatalf("lpg.NewWithBackend: %v", err)
	}
	lpgtest.Own(t, g)
	return g
}
