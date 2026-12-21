package lpgtest_test

import (
	"context"
	"iter"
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

// TestProjectionConformance runs the graph.Graph conformance suite over
// lpgtest.Projection: writes go to an lpg.Graph and every read goes through
// a Projection of its newest committed state.
func TestProjectionConformance(t *testing.T) {
	testfw.Begin(t)
	graphconf.RunGraph(t, func(t *testing.T, env *testfw.Env) graph.Graph[int64, float64] {
		return &projGraph{t: t, g: openConformLPG(t, env)}
	}, graphconf.GraphCaps{})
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

// projGraph adapts lpgtest.Projection to graph.Graph for graphconf.RunGraph:
// writes go to g and drop the cached projection; reads go through a
// Projection of g's newest committed state, built on the first read after a
// write. It is used by the test goroutine only.
type projGraph struct {
	t *testing.T
	g *lpg.Graph[int64, float64]
	p *lpgtest.Projection[int64, float64]
}

func (pg *projGraph) proj() *lpgtest.Projection[int64, float64] {
	if pg.p == nil {
		pg.p = lpgtest.Project(pg.t, pg.g)
	}
	return pg.p
}

func (pg *projGraph) Order() uint64                                { return pg.proj().Order() }
func (pg *projGraph) Size() uint64                                 { return pg.proj().Size() }
func (pg *projGraph) HasEdge(src, dst int64) bool                  { return pg.proj().HasEdge(src, dst) }
func (pg *projGraph) Neighbours(n int64) iter.Seq2[int64, float64] { return pg.proj().Neighbours(n) }

func (pg *projGraph) AddNode(n int64) error {
	pg.p = nil
	return pg.g.AddNode(n)
}

func (pg *projGraph) AddEdge(src, dst int64, w float64) error {
	pg.p = nil
	return pg.g.AddEdge(src, dst, w)
}

func (pg *projGraph) RemoveEdge(src, dst int64) error {
	pg.p = nil
	return pg.g.RemoveEdge(src, dst)
}
