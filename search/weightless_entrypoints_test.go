package search_test

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
)

// weightedEntryPoints returns the exported functions of the package in dir that
// read arc weights: those with a type parameter constrained by Weight, and those
// that take a float64 CSR or store source.
func weightedEntryPoints(t *testing.T, dir string) []string {
	t.Helper()
	pkgs, err := parser.ParseDir(token.NewFileSet(), dir, func(f fs.FileInfo) bool { return !strings.HasSuffix(f.Name(), "_test.go") }, 0) //nolint:staticcheck // one directory without build-tag variants of an entry point
	if err != nil {
		t.Fatal(err)
	}
	has := func(fields *ast.FieldList, match func(typ string) bool) bool {
		return fields != nil && slices.ContainsFunc(fields.List, func(f *ast.Field) bool { return match(types.ExprString(f.Type)) })
	}
	var names []string
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if ok && fn.Recv == nil && fn.Name.IsExported() &&
					(has(fn.Type.TypeParams, func(typ string) bool { return typ == "Weight" }) ||
						has(fn.Type.Params, func(typ string) bool { return strings.HasSuffix(typ, "[float64]") })) {
					names = append(names, fn.Name.Name)
				}
			}
		}
	}
	return names
}

// TestWeightlessEntryPoints calls every weighted entry point of package search
// and of search/centrality with a graph that has arcs and no weight column, which
// csr.FromArrays documents as valid (rmp #1776, #3798). An algorithm that admits
// the zero weight must succeed; weighted betweenness, which requires positive
// weights, must refuse it. None may panic.
func TestWeightlessEntryPoints(t *testing.T) {
	env := testfw.Begin(t)
	g := &oracle.Graph[float64]{N: 5}
	for _, a := range [][2]graph.NodeID{{0, 1}, {1, 2}, {2, 3}, {3, 4}, {0, 2}, {4, 1}, {0, 1}} {
		g.Arcs = append(g.Arcs, oracle.Arc[float64]{From: a[0], To: a[1], W: 1})
	}
	weighted := g.CSR(t)
	c := csr.FromArrays[float64](weighted.VerticesSlice(), weighted.EdgesSlice(), nil, weighted.Order(), weighted.Size())
	if err := c.Validate(); err != nil || c.WeightsSlice() != nil {
		t.Fatalf("precondition: a valid CSR without weights; Validate: %v", err)
	}
	rev, sym := c.BuildReverse(), c.BuildSymmetric()
	n := int(c.MaxNodeID())
	const src, dst, k, workers = graph.NodeID(0), graph.NodeID(4), 3, 2
	zero := func(graph.NodeID) float64 { return 0 }
	dist, parent, found := make([]float64, n), make([]graph.NodeID, n), make([]bool, n)

	ls := oracle.LoadStore(t, env, g)
	store := ls.CSRSource(nil)
	store.Decode = nil // the projection then has no weight column
	filter := storecsr.Filter{}
	cursor, err := search.NewCursorSource(search.CursorConfig[float64]{Kernel: store.Kernel, Snapshot: store.Snapshot})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cursor.Close)
	budget := oracle.NewAccount(t, 0)
	ctx := t.Context()

	// each runs a source algorithm over a weightless CSR and store cursor.
	each := func(run func(s search.AdjacencySource[float64], src, dst graph.NodeID) error) func() error {
		return func() error {
			return errors.Join(run(search.NewCSRSource(c, rev), src, dst), run(cursor, ls.ID[src], ls.ID[dst]))
		}
	}
	calls := map[string]func() error{
		"AStar":    func() error { _, _, err := search.AStar(c, src, dst, zero); return err },
		"AStarCtx": func() error { _, _, err := search.AStarCtx(ctx, c, src, dst, zero); return err },
		"AStarInto": func() error {
			var path []graph.NodeID
			_, err := search.AStarInto(ctx, c, src, dst, zero, dist, parent, found, &path)
			return err
		},
		"AStarSource": each(func(s search.AdjacencySource[float64], src, dst graph.NodeID) error {
			_, _, err := search.AStarSource(ctx, s, src, dst, zero, budget)
			return err
		}),
		"BellmanFord":     func() error { _, err := search.BellmanFord(c, src); return err },
		"BellmanFordCtx":  func() error { _, err := search.BellmanFordCtx(ctx, c, src); return err },
		"BellmanFordInto": func() error { return search.BellmanFordInto(ctx, c, src, dist, parent, found) },
		"BellmanFordSource": each(func(s search.AdjacencySource[float64], src, _ graph.NodeID) error {
			_, err := search.BellmanFordSource(ctx, s, src, budget)
			return err
		}),
		"BidirectionalDijkstra":   func() error { _, _, err := search.BidirectionalDijkstra(c, src, dst); return err },
		"BidirectionalDijkstraOn": func() error { _, _, err := search.BidirectionalDijkstraOn(c, rev, src, dst); return err },
		"BidirectionalDijkstraOnCtx": func() error {
			_, _, err := search.BidirectionalDijkstraOnCtx(ctx, c, rev, src, dst)
			return err
		},
		"BidirectionalDijkstraSource": each(func(s search.AdjacencySource[float64], src, dst graph.NodeID) error {
			_, _, err := search.BidirectionalDijkstraSource(ctx, s, src, dst, budget)
			return err
		}),
		"Dijkstra":          func() error { _, err := search.Dijkstra(c, src); return err },
		"DijkstraCtx":       func() error { _, err := search.DijkstraCtx(ctx, c, src); return err },
		"DijkstraInto":      func() error { return search.DijkstraInto(ctx, c, src, dist, parent, found) },
		"DijkstraAPSP":      func() error { _, err := search.DijkstraAPSP(c); return err },
		"DijkstraAPSPCtx":   func() error { _, err := search.DijkstraAPSPCtx(ctx, c); return err },
		"DijkstraAPSPStore": func() error { _, err := search.DijkstraAPSPStore(ctx, store, filter, budget); return err },
		"DijkstraSource": each(func(s search.AdjacencySource[float64], src, _ graph.NodeID) error {
			_, err := search.DijkstraSource(ctx, s, src, budget)
			return err
		}),
		"EppsteinKShortest":    func() error { search.EppsteinKShortest(c, src, dst, k); return nil },
		"EppsteinKShortestCtx": func() error { _, err := search.EppsteinKShortestCtx(ctx, c, src, dst, k); return err },
		"FloydWarshall":        func() error { search.FloydWarshall(c); return nil },
		"FloydWarshallCtx":     func() error { _, err := search.FloydWarshallCtx(ctx, c); return err },
		"FloydWarshallStore":   func() error { _, err := search.FloydWarshallStore(ctx, store, filter, budget); return err },
		"FloydWarshallParallel": func() error {
			search.FloydWarshallParallel(c, workers)
			return nil
		},
		"FloydWarshallParallelCtx": func() error { _, err := search.FloydWarshallParallelCtx(ctx, c, workers); return err },
		"FloydWarshallParallelStore": func() error {
			_, err := search.FloydWarshallParallelStore(ctx, store, filter, budget, workers)
			return err
		},
		"JohnsonAPSP":            func() error { _, err := search.JohnsonAPSP(c); return err },
		"JohnsonAPSPCtx":         func() error { _, err := search.JohnsonAPSPCtx(ctx, c); return err },
		"JohnsonAPSPStore":       func() error { _, err := search.JohnsonAPSPStore(ctx, store, filter, budget); return err },
		"JohnsonAPSPParallel":    func() error { _, err := search.JohnsonAPSPParallel(c, workers); return err },
		"JohnsonAPSPParallelCtx": func() error { _, err := search.JohnsonAPSPParallelCtx(ctx, c, workers); return err },
		"JohnsonAPSPParallelStore": func() error {
			_, err := search.JohnsonAPSPParallelStore(ctx, store, filter, budget, workers)
			return err
		},
		"KShortestPathsLoopless":    func() error { search.KShortestPathsLoopless(c, src, dst, k); return nil },
		"KShortestPathsLooplessCtx": func() error { _, err := search.KShortestPathsLooplessCtx(ctx, c, src, dst, k); return err },
		"KShortestPathsLooplessCtxWithOpts": func() error {
			_, err := search.KShortestPathsLooplessCtxWithOpts(ctx, c, src, dst, k, search.KShortestPathsLooplessOpts{})
			return err
		},
		"KShortestPathsLooplessSource": each(func(s search.AdjacencySource[float64], src, dst graph.NodeID) error {
			_, err := search.KShortestPathsLooplessSource(ctx, s, src, dst, k, search.KShortestPathsLooplessOpts{}, budget)
			return err
		}),
		"KruskalMST":      func() error { _, _, err := search.KruskalMST(sym); return err },
		"KruskalMSTCtx":   func() error { _, _, err := search.KruskalMSTCtx(ctx, sym); return err },
		"KruskalMSTStore": func() error { _, _, err := search.KruskalMSTStore(ctx, store, filter, budget); return err },
		"NewSSSP": func() error {
			engine, err := search.NewSSSP(c)
			if err != nil {
				return err
			}
			_, plain := engine.From(src)
			_, withCtx := engine.FromCtx(ctx, src)
			return errors.Join(plain, withCtx)
		},
		"PrimMST":         func() error { _, _, _, err := search.PrimMST(sym, src); return err },
		"PrimMSTCtx":      func() error { _, _, _, err := search.PrimMSTCtx(ctx, sym, src); return err },
		"PrimMSTStore":    func() error { _, _, _, err := search.PrimMSTStore(ctx, store, filter, budget, ls.ID[src]); return err },
		"YenKShortest":    func() error { search.YenKShortest(c, src, dst, k); return nil },
		"YenKShortestCtx": func() error { _, err := search.YenKShortestCtx(ctx, c, src, dst, k); return err },
		"YenKShortestSource": each(func(s search.AdjacencySource[float64], src, dst graph.NodeID) error {
			_, err := search.YenKShortestSource(ctx, s, src, dst, k, budget)
			return err
		}),
		"WeightedBetweenness":         func() error { _, err := centrality.WeightedBetweenness(c); return err },
		"WeightedBetweennessCtx":      func() error { _, err := centrality.WeightedBetweennessCtx(ctx, c); return err },
		"WeightedBetweennessParallel": func() error { _, err := centrality.WeightedBetweennessParallel(c, workers); return err },
		"WeightedBetweennessParallelCtx": func() error {
			_, err := centrality.WeightedBetweennessParallelCtx(ctx, c, workers)
			return err
		},
		"WeightedBetweennessStore": func() error {
			_, err := centrality.WeightedBetweennessStore(ctx, store, filter, search.ProjectOutgoing, budget)
			return err
		},
		"WeightedBetweennessParallelStore": func() error {
			_, err := centrality.WeightedBetweennessParallelStore(ctx, store, filter, search.ProjectOutgoing, budget, workers)
			return err
		},
	}

	declared := append(weightedEntryPoints(t, "."), weightedEntryPoints(t, "centrality")...)
	slices.Sort(declared)
	called := slices.Sorted(maps.Keys(calls))
	if !slices.Equal(declared, called) {
		t.Errorf("the packages declare the weighted entry points\n%v\nand this test calls\n%v", declared, called)
	}
	for _, name := range called {
		t.Run(name, func(t *testing.T) {
			var want error
			if strings.HasPrefix(name, "WeightedBetweenness") {
				want = centrality.ErrNonPositiveWeight
			}
			if err := calls[name](); !errors.Is(err, want) {
				t.Errorf("error %v, want %v", err, want)
			}
		})
	}
	if d, err := search.DijkstraCtx(context.Background(), c, src); err != nil {
		t.Error(err)
	} else if w, ok := d.Distance(dst); !ok || w != 0 {
		t.Errorf("distance %v (found %t), want 0", w, ok)
	}
}
