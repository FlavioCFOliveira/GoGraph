package shapegen

// paged_parity_test.go — every catalogue shape built on the paged engine
// (sprint 382 task 3504; D3a, D16a). The store-backed constructor opens the
// paged engine's in-memory mode (paged.OpenInMemory: a temporary store with no
// fsync, deleted at Close) and hands the generator its lpg.Graph, whose
// AddNode/AddEdge route to the store. Parity then compares the graph built on
// lpg.New with the one built on the paged engine for fixed seeds, through the
// fallible read API only: Order, Size, every node's out-neighbours with their
// weights and multiplicities, and the exact node-key set of the paged store.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// newPagedGraph is the store-backed [GraphConstructor]: the paged engine's
// in-memory mode with a small page cache. The caller closes the graph
// (lpg.Graph.CloseCtx routes to the store's Close).
func newPagedGraph(cfg adjlist.Config) (*lpg.Graph[int, int64], error) {
	pc := paged.Config[int, int64]{Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec()}
	if cfg.Weightless {
		pc.WeightCodec, pc.Weightless = nil, true
	}
	pg, err := paged.OpenInMemory(context.Background(), pc, &paged.Options{
		PageCacheBytes:     4 << 20,
		Streams:            2,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
	})
	if err != nil {
		return nil, err
	}
	return pg.LPG(), nil
}

// buildOn builds s with newGraph and registers the graph's Close with t.
func buildOn(t *testing.T, s Shape[int, int64], newGraph GraphConstructor[int, int64]) *lpg.Graph[int, int64] {
	t.Helper()
	g, err := BuildWith(s, newGraph, adjlist.Config{})
	if err != nil {
		t.Fatalf("BuildWith(%s): %v", s.Name(), err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := g.CloseCtx(ctx); err != nil {
			t.Errorf("Close(%s): %v", s.Name(), err)
		}
	})
	return g
}

// parityCase is one catalogue shape at fixed knobs and seed. first is the
// shape's first canonical key (see [nodeKeys]).
type parityCase struct {
	shape Shape[int, int64]
	first int
}

// parityCatalogue returns every exported Shape[int, int64] constructor of the
// catalogue at small, fixed parameters (the goldens' seeds where one exists).
func parityCatalogue() []parityCase {
	return []parityCase{
		{shape: EmptyGraph()},
		{shape: SingleNode()},
		{shape: SingleEdge(true, false)},
		{shape: SingleEdge(false, true)},
		{shape: ParallelDigon(3)},
		{shape: IsolatedOnly(5)},
		{shape: UniversalSelfLoops(4, true)},
		{shape: Path(6)},
		{shape: Cycle(6, true)},
		{shape: Star(5, true)},
		{shape: DoubleStar(3, 3)},
		{shape: Complete(5, true)},
		{shape: CompleteBipartite(2, 3)},
		{shape: Multipartite([]int{2, 3, 4})},
		{shape: Hypercube(3)},
		{shape: Grid(3, 3, true)},
		{shape: Torus(3, 3)},
		{shape: Rook(3)},
		{shape: Mobius(3)},
		{shape: Ladder(3)},
		{shape: Prism(3)},
		{shape: Theta(2, 3, 4)},
		{shape: BalancedBinary(3)},
		{shape: CompleteKAry(3, 2)},
		{shape: PruferTree(8, 42)},
		{shape: PathDegenerate(5)},
		{shape: Caterpillar(3, []int{1, 2, 1})},
		{shape: Spider(3, 2)},
		{shape: Lobster([]int{1, 2, 1})},
		{shape: TransitiveTournament(5)},
		{shape: Diamond(3)},
		{shape: Layered(3, 3, 50, 42)},
		{shape: LengauerTarjanExample(), first: 1},
		{shape: BuildDepDAG(3, 2, 2, 42)},
		{shape: NegativeWeightAcyclic(5, 50, 42)},
		{shape: Petersen()},
		{shape: Dodecahedral()},
		{shape: GoldnerHarary()},
		{shape: MoserSpindle()},
		{shape: Kneser(5, 2)},
		{shape: ErdosRenyiNP(10, 50, 42)},
		{shape: ErdosRenyiNM(10, 20, 42)},
		{shape: BarabasiAlbert(10, 2, 42)},
		{shape: WattsStrogatz(8, 4, 50, 42)},
		{shape: RandomRegular(10, 3, 42)},
		{shape: ConfigurationModel([]int{2, 2, 2, 2}, true, 42)},
		{shape: RGG(10, 30, 2, 42)},
		{shape: SBM([]int{3, 3}, [][]int{{50, 5}, {5, 50}}, 42)},
		{shape: PlantedPartition(3, 4, 50, 5, 42)},
		{shape: RMAT(5, 4, 57, 19, 19, 5, 42)},
		{shape: LFR(50, 300, 150, 5, 15, 5, 15, 30, 42)},
	}
}

// adjacencyOf renders g's adjacency over its canonical keys as sorted
// "u -> v [w]" lines (parallel edges repeated), read through the fallible
// API. Two graphs with equal Order and equal adjacencyOf have equal edges,
// weights and multiplicities.
func adjacencyOf(t *testing.T, g *lpg.Graph[int, int64], first int) []string {
	t.Helper()
	var lines []string
	for _, u := range nodeKeys(t, g, first) {
		for v, w := range mustNeighbours(t, g, u) {
			lines = append(lines, fmt.Sprintf("%d -> %d [%d]", u, v, w))
		}
	}
	slices.Sort(lines)
	return lines
}

// assertPagedKeys asserts that the paged store behind g holds exactly the
// node keys [first, first+order): each resolves through the store's user-key
// index, and the keys just outside the range do not.
func assertPagedKeys(t *testing.T, g *lpg.Graph[int, int64], first int, order uint64) {
	t.Helper()
	pg, ok := g.Backend().(*paged.Graph[int, int64])
	if !ok {
		t.Fatalf("graph backend is %T, want *paged.Graph[int, int64]", g.Backend())
	}
	ctx := context.Background()
	tx, err := pg.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Errorf("Rollback: %v", err)
		}
	}()
	for k := first - 1; k <= first+int(order); k++ {
		_, found, err := tx.NodeID(ctx, k)
		if err != nil {
			t.Fatalf("NodeID(%d): %v", k, err)
		}
		if want := k >= first && k < first+int(order); found != want {
			t.Errorf("paged store: key %d present = %v, want %v", k, found, want)
		}
	}
}

// TestPaged_ShapeParity builds every catalogue shape on lpg.New and on the
// paged engine and asserts the two graphs are equal: Order, Size, every edge
// with its weight and multiplicity, and the paged store's exact key set.
func TestPaged_ShapeParity(t *testing.T) {
	t.Parallel()
	for _, c := range parityCatalogue() {
		t.Run(c.shape.Name(), func(t *testing.T) {
			t.Parallel()
			mem := buildOn(t, c.shape, newLPG[int, int64])
			pgd := buildOn(t, c.shape, newPagedGraph)
			if got, want := mustOrder(t, pgd), mustOrder(t, mem); got != want {
				t.Fatalf("Order: paged %d, lpg.New %d", got, want)
			}
			if got, want := mustSize(t, pgd), mustSize(t, mem); got != want {
				t.Fatalf("Size: paged %d, lpg.New %d", got, want)
			}
			got, want := adjacencyOf(t, pgd, c.first), adjacencyOf(t, mem, c.first)
			if !slices.Equal(got, want) {
				t.Fatalf("adjacency differs:\n--- paged ---\n%s\n--- lpg.New ---\n%s",
					strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			assertPagedKeys(t, pgd, c.first, mustOrder(t, mem))
		})
	}
}

// TestPaged_ShapeDeterminism builds every catalogue shape twice on the paged
// engine: one seed yields one graph.
func TestPaged_ShapeDeterminism(t *testing.T) {
	t.Parallel()
	for _, c := range parityCatalogue() {
		t.Run(c.shape.Name(), func(t *testing.T) {
			t.Parallel()
			a := buildOn(t, c.shape, newPagedGraph)
			b := buildOn(t, c.shape, newPagedGraph)
			if !slices.Equal(adjacencyOf(t, a, c.first), adjacencyOf(t, b, c.first)) {
				t.Fatal("two paged builds of the same shape and seed differ")
			}
		})
	}
}

// foreignShape is a Shape implemented outside the catalogue.
type foreignShape struct{}

func (foreignShape) Name() string  { return "test.foreign" }
func (foreignShape) Knobs() []Knob { return nil }
func (foreignShape) Build(cfg adjlist.Config) (*lpg.Graph[int, int64], error) {
	return lpg.New[int, int64](cfg), nil
}

// TestBuildWith_Contract covers BuildWith's refusals and its failure path: a
// foreign Shape is refused rather than built on lpg.New, a nil constructor is
// refused, a constructor error is returned, and a failed build closes the
// graph it constructed and returns no graph.
func TestBuildWith_Contract(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	cases := []struct {
		name     string
		shape    Shape[int, int64]
		newGraph GraphConstructor[int, int64]
		cfg      adjlist.Config
		wantErr  error
	}{
		{name: "foreign shape", shape: foreignShape{}, newGraph: newLPG[int, int64], wantErr: ErrConstructorUnsupported},
		{name: "constructor error", shape: Path(3), wantErr: boom,
			newGraph: func(adjlist.Config) (*lpg.Graph[int, int64], error) { return nil, boom }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			g, err := BuildWith(c.shape, c.newGraph, c.cfg)
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("err = %v, want %v", err, c.wantErr)
			}
			if g != nil {
				t.Fatal("a failed BuildWith returned a graph")
			}
		})
	}
	t.Run("failed build closes its graph", func(t *testing.T) {
		t.Parallel()
		// SBM validates its matrix inside the build, after the constructor
		// opened the store.
		var built *lpg.Graph[int, int64]
		capture := func(cfg adjlist.Config) (*lpg.Graph[int, int64], error) {
			g, err := newPagedGraph(cfg)
			built = g
			return g, err
		}
		g, err := BuildWith(SBM([]int{2, 2}, [][]int{{50}}, 1), capture, adjlist.Config{})
		if !errors.Is(err, ErrSBMBlockMismatch) || g != nil {
			t.Fatalf("BuildWith = (%p, %v), want (nil, ErrSBMBlockMismatch)", g, err)
		}
		if built == nil {
			t.Fatal("the constructor was not called")
		}
		if _, err := built.Order(context.Background()); err == nil {
			t.Fatal("the graph of a failed build is still open")
		}
	})
	t.Run("nil constructor", func(t *testing.T) {
		t.Parallel()
		if g, err := BuildWith(Path(3), nil, adjlist.Config{}); err == nil || g != nil {
			t.Fatalf("BuildWith(nil constructor) = (%v, %v), want (nil, error)", g, err)
		}
	})
}
