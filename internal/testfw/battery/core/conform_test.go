package core

import (
	"context"
	"errors"
	"iter"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/graphconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
)

// closeTimeout bounds the Close of a test engine.
const closeTimeout = 60 * time.Second

// TestAdjListConformance runs the graph.Graph suite over adjlist.AdjList,
// with MaxShardCapacity 1 as the bounded resource.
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

// TestLPGConformance runs the graph.GraphV2 suite over lpg.Graph on the paged
// engine's in-memory mode with randomised options.
func TestLPGConformance(t *testing.T) {
	testfw.Begin(t)
	graphconf.RunGraphV2(t, func(t *testing.T, env *testfw.Env) graph.GraphV2[int64, float64] {
		return openLPG(t, env)
	})
}

// TestPagedReadViewConformance runs the graph.View suite over the views of
// paged.Graph, which are *paged.ReadView values documented safe for
// concurrent use except Close.
func TestPagedReadViewConformance(t *testing.T) {
	testfw.Begin(t)
	graphconf.RunView(t, func(t *testing.T, env *testfw.Env) graph.GraphV2[int64, float64] {
		return readViewGraph{openPaged(t, env)}
	}, graphconf.ViewCaps{Concurrent: true})
}

// TestProjectionConformance runs the graph.Graph suite over
// lpgtest.Projection: writes go to an lpg.Graph and every read goes through
// a Projection of its newest committed state.
func TestProjectionConformance(t *testing.T) {
	testfw.Begin(t)
	graphconf.RunGraph(t, func(t *testing.T, env *testfw.Env) graph.Graph[int64, float64] {
		return &projGraph{t: t, g: openLPG(t, env)}
	}, graphconf.GraphCaps{})
}

// openPaged opens an in-memory paged graph with engcfg options and closes it
// when the test ends.
func openPaged(t *testing.T, env *testfw.Env) *paged.Graph[int64, float64] {
	t.Helper()
	opts, _ := engcfg.New(t, env).Paged()
	g, err := paged.OpenInMemory[int64, float64](t.Context(), paged.Config[int64, float64]{
		Codec: codec.Int64(), WeightCodec: codec.Float64Weight(),
	}, &opts)
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			t.Errorf("paged.Graph.Close: %v", err)
		}
	})
	return g
}

// openLPG returns an lpg.Graph over an openPaged engine; closing the lpg
// graph closes the engine.
func openLPG(t *testing.T, env *testfw.Env) *lpg.Graph[int64, float64] {
	t.Helper()
	g, err := lpg.NewWithBackend[int64, float64](openPaged(t, env))
	if err != nil {
		t.Fatalf("lpg.NewWithBackend: %v", err)
	}
	lpgtest.Own(t, g)
	return g
}

// readViewGraph is a paged.Graph whose View additionally asserts that the
// view is a *paged.ReadView, the implementation under test.
type readViewGraph struct{ *paged.Graph[int64, float64] }

// View opens a view and fails it when the view is not a *paged.ReadView.
func (g readViewGraph) View(ctx context.Context) (graph.View[int64, float64], error) {
	v, err := g.Graph.View(ctx)
	if err != nil {
		return nil, err
	}
	if _, ok := v.(*paged.ReadView[int64, float64]); !ok {
		v.Close()
		return nil, errNotReadView
	}
	return v, nil
}

// errNotReadView reports a paged view of an unexpected type.
var errNotReadView = errors.New("paged.Graph.View did not return a *paged.ReadView")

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
