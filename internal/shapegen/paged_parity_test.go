package shapegen

// paged_parity_test.go — every catalogue shape built on the paged engine
// (sprint 382 tasks 3504 and 3532; D3a, D16a, D648). Shape.Build records the
// shape and materialises it with the bulk builder; BuildWith replays the
// recorded writes into the graph of a store-backed constructor (the paged
// engine's in-memory mode, paged.OpenInMemory), one implicit transaction per
// write. Parity then compares the bulk-built graph with the replayed one for
// fixed seeds, through the fallible read API only: Order, Size, every node's out-neighbours with their
// weights and multiplicities, and the exact node-key set of the paged store.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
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
	g, err := lpg.NewWithBackend[int, int64](pg)
	if err != nil {
		return nil, errors.Join(err, pg.Close(context.Background()))
	}
	return g, nil
}

// buildOn builds s with newGraph and registers the graph's Close with t.
func buildOn(t *testing.T, s Shape[int, int64], newGraph GraphConstructor[int, int64]) *lpg.Graph[int, int64] {
	t.Helper()
	g, err := BuildWith(s, newGraph, adjlist.Config{})
	if err != nil {
		t.Fatalf("BuildWith(%s): %v", s.Name(), err)
	}
	lpgtest.Own(t, g)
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

// TestPaged_ShapeParity builds every catalogue shape through Shape.Build (the
// recording constructor materialised by the bulk builder) and through
// BuildWith on the paged engine (the recorded writes replayed one implicit
// transaction at a time, the insertion path every shape used before task
// 3532) and asserts the two graphs are equal: Order, Size, every edge with its
// weight and multiplicity, and both stores' exact key sets.
func TestPaged_ShapeParity(t *testing.T) {
	t.Parallel()
	for _, c := range parityCatalogue() {
		t.Run(c.shape.Name(), func(t *testing.T) {
			t.Parallel()
			mem := buildBulk(t, c.shape)
			pgd := buildOn(t, c.shape, newPagedGraph)
			if got, want := mustOrder(t, pgd), mustOrder(t, mem); got != want {
				t.Fatalf("Order: replayed %d, bulk %d", got, want)
			}
			if got, want := mustSize(t, pgd), mustSize(t, mem); got != want {
				t.Fatalf("Size: replayed %d, bulk %d", got, want)
			}
			got, want := adjacencyOf(t, pgd, c.first), adjacencyOf(t, mem, c.first)
			if !slices.Equal(got, want) {
				t.Fatalf("adjacency differs:\n--- replayed ---\n%s\n--- bulk ---\n%s",
					strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			assertPagedKeys(t, pgd, c.first, mustOrder(t, mem))
			assertPagedKeys(t, mem, c.first, mustOrder(t, pgd))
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
	return newGraph[int, int64](cfg)
}

// TestBuildWith_Contract covers BuildWith's refusals and its failure path: a
// foreign Shape is refused rather than built on the default graph, a nil constructor is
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
		{name: "foreign shape", shape: foreignShape{}, newGraph: newGraph[int, int64], wantErr: ErrConstructorUnsupported},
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
	t.Run("invalid shape opens no graph", func(t *testing.T) {
		t.Parallel()
		// SBM validates its matrix while recording, before any graph is
		// constructed.
		called := false
		capture := func(cfg adjlist.Config) (*lpg.Graph[int, int64], error) {
			called = true
			return newPagedGraph(cfg)
		}
		g, err := BuildWith(SBM([]int{2, 2}, [][]int{{50}}, 1), capture, adjlist.Config{})
		if !errors.Is(err, ErrSBMBlockMismatch) || g != nil {
			t.Fatalf("BuildWith = (%p, %v), want (nil, ErrSBMBlockMismatch)", g, err)
		}
		if called {
			t.Fatal("the constructor was called for a shape that failed validation")
		}
	})
	t.Run("failed replay closes its graph", func(t *testing.T) {
		t.Parallel()
		var built *lpg.Graph[int, int64]
		capture := func(cfg adjlist.Config) (*lpg.Graph[int, int64], error) {
			g, err := newPagedGraph(cfg)
			if err == nil {
				// The validator refuses SBM's block_id property.
				g.SetValidator(refuseProps{})
			}
			built = g
			return g, err
		}
		g, err := BuildWith(SBM([]int{2, 2}, [][]int{{50, 10}, {10, 50}}, 1), capture, adjlist.Config{})
		if !errors.Is(err, errRefusedProp) || g != nil {
			t.Fatalf("BuildWith = (%p, %v), want (nil, errRefusedProp)", g, err)
		}
		if built == nil {
			t.Fatal("the constructor was not called")
		}
		if _, err := built.Order(context.Background()); err == nil {
			t.Fatal("the graph of a failed replay is still open")
		}
	})
	t.Run("nil constructor", func(t *testing.T) {
		t.Parallel()
		if g, err := BuildWith(Path(3), nil, adjlist.Config{}); err == nil || g != nil {
			t.Fatalf("BuildWith(nil constructor) = (%v, %v), want (nil, error)", g, err)
		}
	})
}

// errRefusedProp is the error of [refuseProps].
var errRefusedProp = errors.New("test: property refused")

// refuseProps is a schema validator that refuses every property write.
type refuseProps struct{}

func (refuseProps) Validate(string, lpg.PropertyValue) error { return errRefusedProp }

// renderValue renders a property value canonically for comparison: its kind
// and its exact value (a float by its bits, so NaN and -0 compare exactly; a
// time with its offset).
func renderValue(t *testing.T, v lpg.PropertyValue) string {
	t.Helper()
	switch v.Kind() {
	case lpg.PropInt64:
		n, _ := v.Int64()
		return fmt.Sprintf("int:%d", n)
	case lpg.PropFloat64:
		f, _ := v.Float64()
		return fmt.Sprintf("float:%016x", math.Float64bits(f))
	case lpg.PropString:
		s, _ := v.String()
		return fmt.Sprintf("string:%q", s)
	case lpg.PropBool:
		b, _ := v.Bool()
		return fmt.Sprintf("bool:%t", b)
	case lpg.PropBytes:
		b, _ := v.Bytes()
		return fmt.Sprintf("bytes:%x", b)
	case lpg.PropTime:
		tm, _ := v.Time()
		return "time:" + tm.Format(time.RFC3339Nano)
	default:
		t.Fatalf("unexpected property kind %v", v.Kind())
		return ""
	}
}

// renderProps renders a property map as sorted "key=value" entries.
func renderProps(t *testing.T, m map[string]lpg.PropertyValue) string {
	t.Helper()
	parts := make([]string, 0, len(m))
	for k, v := range m {
		parts = append(parts, k+"="+renderValue(t, v))
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// labelsAndPropsOf renders, through the error-returning readers (D564), the
// labels and properties of every canonical node of g and the coalesced
// properties of every connected pair, as sorted lines.
func labelsAndPropsOf(t *testing.T, g *lpg.Graph[int, int64], first int) []string {
	t.Helper()
	ctx := context.Background()
	var lines []string
	for _, u := range nodeKeys(t, g, first) {
		labels, err := g.NodeLabelsCtx(ctx, u)
		if err != nil {
			t.Fatalf("NodeLabelsCtx(%d): %v", u, err)
		}
		slices.Sort(labels)
		props, err := g.NodePropertiesCtx(ctx, u)
		if err != nil {
			t.Fatalf("NodePropertiesCtx(%d): %v", u, err)
		}
		lines = append(lines, fmt.Sprintf("node %d labels=%v props={%s}", u, labels, renderProps(t, props)))
		seen := map[int]bool{}
		for v := range mustNeighbours(t, g, u) {
			if seen[v] {
				continue
			}
			seen[v] = true
			ep, err := g.EdgePropertiesCtx(ctx, u, v)
			if err != nil {
				t.Fatalf("EdgePropertiesCtx(%d, %d): %v", u, v, err)
			}
			if len(ep) > 0 {
				lines = append(lines, fmt.Sprintf("edge %d->%d props={%s}", u, v, renderProps(t, ep)))
			}
		}
	}
	slices.Sort(lines)
	return lines
}

// assertStoreHasLabelsAndProps asserts, through a paged.Tx that never
// commits, that the paged store behind g holds every node label and property
// the lpg readers report: adding a present label reports added=false and
// removing a present property reports removed=true (task 3504 FINDING 5257
// found added=true and removed=false: they lived only in the lpg skeleton).
func assertStoreHasLabelsAndProps(t *testing.T, g *lpg.Graph[int, int64], first int) {
	t.Helper()
	pg, ok := g.Backend().(*paged.Graph[int, int64])
	if !ok {
		t.Fatalf("graph backend is %T, want *paged.Graph[int, int64]", g.Backend())
	}
	ctx := context.Background()
	for _, u := range nodeKeys(t, g, first) {
		labels, err := g.NodeLabelsCtx(ctx, u)
		if err != nil {
			t.Fatalf("NodeLabelsCtx(%d): %v", u, err)
		}
		props, err := g.NodePropertiesCtx(ctx, u)
		if err != nil {
			t.Fatalf("NodePropertiesCtx(%d): %v", u, err)
		}
		if len(labels) == 0 && len(props) == 0 {
			continue
		}
		tx, err := pg.Begin(ctx)
		if err != nil {
			t.Fatalf("Begin: %v", err)
		}
		id, found, err := tx.NodeID(ctx, u)
		if err != nil || !found {
			t.Fatalf("NodeID(%d) = %v, %v", u, found, err)
		}
		for _, l := range labels {
			added, err := tx.AddLabel(ctx, id, l)
			if err != nil {
				t.Fatalf("AddLabel(%d, %q): %v", u, l, err)
			}
			if added {
				t.Errorf("paged store: node %d lacks label %q", u, l)
			}
		}
		for k := range props {
			removed, err := tx.RemoveNodeProperty(ctx, id, k)
			if err != nil {
				t.Fatalf("RemoveNodeProperty(%d, %q): %v", u, k, err)
			}
			if !removed {
				t.Errorf("paged store: node %d lacks property %q", u, k)
			}
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatalf("Rollback: %v", err)
		}
	}
}

// TestPaged_ShapeLabelPropertyParity builds every catalogue shape through
// Shape.Build (bulk) and through BuildWith on the paged engine (replay) and
// asserts equal node labels, node properties and
// per-pair edge properties, read through the error-returning readers; on both
// graphs it also proves the labels and properties are in the store
// (D563). The shapes
// that set labels (Petersen, Dodecahedral, Goldner-Harary, Moser spindle,
// Kneser, Lengauer-Tarjan) and properties (SBM, planted partition, RGG, LFR)
// are among them; the others prove both engines carry none.
func TestPaged_ShapeLabelPropertyParity(t *testing.T) {
	t.Parallel()
	for _, c := range parityCatalogue() {
		t.Run(c.shape.Name(), func(t *testing.T) {
			t.Parallel()
			mem := buildBulk(t, c.shape)
			pgd := buildOn(t, c.shape, newPagedGraph)
			got, want := labelsAndPropsOf(t, pgd, c.first), labelsAndPropsOf(t, mem, c.first)
			if !slices.Equal(got, want) {
				t.Fatalf("labels/properties differ:\n--- replayed ---\n%s\n--- bulk ---\n%s",
					strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			assertStoreHasLabelsAndProps(t, pgd, c.first)
			assertStoreHasLabelsAndProps(t, mem, c.first)
		})
	}
}

// storeTimeRange reports whether the paged store can hold time tm: its value
// encoding is int64 Unix nanoseconds (docs/storage-format-v1.md §10.4), and a
// time outside that range is refused with record.ErrInvalidValue.
func storeTimeRange(tm time.Time) bool {
	return !tm.Before(time.Unix(0, math.MinInt64)) && !tm.After(time.Unix(0, math.MaxInt64))
}

// expectedAdversarial is the oracle of [ApplyAdversarialProps] with AllMix on
// g: the node properties by key position, and each pair's properties as the
// last of its edges in g's Neighbours order writes them (the documented
// bucket rule). A time timeOK rejects is absent: ApplyAdversarialProps drops
// its write error. It renders them as labelsAndPropsOf does, without labels.
func expectedAdversarial(t *testing.T, g *lpg.Graph[int, int64], keys []int, timeOK func(time.Time) bool) map[string]string {
	t.Helper()
	ints, floats, strs := AdversarialIntWeights(), AdversarialFloatWeights(), AdversarialStrings()
	bs, times, bools := AdversarialBytes(), AdversarialTimes(), AdversarialBools()
	stamp := func(i int) map[string]lpg.PropertyValue {
		m := map[string]lpg.PropertyValue{
			AdvKeyInt:    lpg.Int64Value(ints[i%len(ints)]),
			AdvKeyFloat:  lpg.Float64Value(floats[i%len(floats)]),
			AdvKeyString: lpg.StringValue(strs[i%len(strs)]),
			AdvKeyBytes:  lpg.BytesValue(bs[i%len(bs)]),
			AdvKeyBool:   lpg.BoolValue(bools[i%len(bools)]),
		}
		if tm := times[i%len(times)]; timeOK(tm) {
			m[AdvKeyTime] = lpg.TimeValue(tm)
		}
		return m
	}
	out := map[string]string{}
	for idx, k := range keys {
		out[fmt.Sprintf("node %d", k)] = renderProps(t, stamp(idx))
	}
	for srcIdx, src := range keys {
		edgeIdx := 0
		for dst := range mustNeighbours(t, g, src) {
			out[fmt.Sprintf("edge %d->%d", src, dst)] = renderProps(t, stamp(srcIdx*7+edgeIdx))
			edgeIdx++
		}
	}
	return out
}

// TestPaged_AdversarialPropsParity applies ApplyAdversarialProps (every kind:
// int, float with NaN and infinities, string, bytes, time, bool) to shapes
// built through BuildWith on the fixture constructor and on a separately
// configured paged engine. On each engine every node and
// every pair must hold exactly what the documented bucket rule writes (pair
// values depend on the engine's Neighbours order). Both constructors run the
// paged engine since the in-memory engine was retired (task 3532); the
// corpus holds only storable times, and the refusal of a time outside int64
// Unix nanoseconds is asserted by TestPaged_StoreRefusesOutOfRangeTime.
func TestPaged_AdversarialPropsParity(t *testing.T) {
	t.Parallel()
	shapes := []parityCase{
		{shape: Petersen()},
		{shape: ParallelDigon(3)},
		{shape: UniversalSelfLoops(3, true)},
		{shape: Complete(4, true)},
		{shape: LengauerTarjanExample(), first: 1},
	}
	for _, c := range shapes {
		t.Run(c.shape.Name(), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			engines := []struct {
				name     string
				newGraph GraphConstructor[int, int64]
				timeOK   func(time.Time) bool
			}{
				{"fixture", newGraph[int, int64], storeTimeRange},
				{"paged", newPagedGraph, storeTimeRange},
			}
			for _, e := range engines {
				name := e.name
				g := buildOn(t, c.shape, e.newGraph)
				keys := nodeKeys(t, g, c.first)
				if err := ApplyAdversarialProps(ctx, g, keys, AllMix()); err != nil {
					t.Fatalf("%s: ApplyAdversarialProps: %v", name, err)
				}
				want := expectedAdversarial(t, g, keys, e.timeOK)
				got := map[string]string{}
				for _, u := range keys {
					props, err := g.NodePropertiesCtx(ctx, u)
					if err != nil {
						t.Fatalf("%s: NodePropertiesCtx(%d): %v", name, u, err)
					}
					got[fmt.Sprintf("node %d", u)] = renderProps(t, props)
					for v := range mustNeighbours(t, g, u) {
						ep, err := g.EdgePropertiesCtx(ctx, u, v)
						if err != nil {
							t.Fatalf("%s: EdgePropertiesCtx(%d, %d): %v", name, u, v, err)
						}
						got[fmt.Sprintf("edge %d->%d", u, v)] = renderProps(t, ep)
					}
				}
				if !maps.Equal(got, want) {
					for k, w := range want {
						if got[k] != w {
							t.Errorf("%s: %s = {%s}, want {%s}", name, k, got[k], w)
						}
					}
					t.FailNow()
				}
			}
		})
	}
}

// TestPaged_StoreRefusesOutOfRangeTime pins that the paged engine refuses a
// time outside int64 Unix nanoseconds with record.ErrInvalidValue and leaves
// nothing, and stores every time of the adversarial corpus (which holds the
// two extremes of the storable range).
func TestPaged_StoreRefusesOutOfRangeTime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	outOfRange := []time.Time{
		time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(9999, 12, 31, 23, 59, 59, 999_999_999, time.UTC),
	}
	for _, tm := range append(AdversarialTimes(), outOfRange...) {
		g := buildOn(t, SingleNode(), newPagedGraph)
		err := g.SetNodeProperty(0, AdvKeyTime, lpg.TimeValue(tm))
		if storeTimeRange(tm) {
			if err != nil {
				t.Errorf("SetNodeProperty(%v): %v", tm, err)
			}
			continue
		}
		if !errors.Is(err, record.ErrInvalidValue) {
			t.Errorf("SetNodeProperty(%v) = %v, want record.ErrInvalidValue", tm, err)
		}
		if _, ok, err := g.NodePropertyCtx(ctx, 0, AdvKeyTime); err != nil || ok {
			t.Errorf("after the refusal NodePropertyCtx = %v, %v; want absent", ok, err)
		}
	}
}

// closedGraph returns a recorder whose every write fails with lpg.ErrClosed,
// as a closed graph's would: the error-path tests make a build helper's write
// fail through it.
func closedGraph(t *testing.T) *recorder[int, int64] {
	t.Helper()
	r, err := newRecorder[int, int64](adjlist.Config{})
	if err != nil {
		t.Fatalf("newRecorder: %v", err)
	}
	r.fail = lpg.ErrClosed
	return r
}

// testRecorder returns an empty recorder for a test that drives a build
// helper directly.
func testRecorder(t *testing.T) *recorder[int, int64] {
	t.Helper()
	r, err := newRecorder[int, int64](adjlist.Config{})
	if err != nil {
		t.Fatalf("newRecorder: %v", err)
	}
	return r
}

// recordedArcs returns the arcs s records, as (source key, target key) pairs
// in insertion order, without materialising a graph.
func recordedArcs(t *testing.T, s Shape[int, int64]) [][2]int {
	t.Helper()
	rs, ok := s.(interface {
		record(adjlist.Config) (*recorder[int, int64], error)
	})
	if !ok {
		t.Fatalf("%s: %T records nothing", s.Name(), s)
	}
	r, err := rs.record(defaultCfg)
	if err != nil {
		t.Fatalf("%s: record: %v", s.Name(), err)
	}
	out := make([][2]int, len(r.edges))
	for i, e := range r.edges {
		out[i] = [2]int{r.nodes[e.src].key, r.nodes[e.dst].key}
	}
	return out
}

// buildBulk builds s through Shape.Build (the recording constructor and the
// bulk builder) and registers the graph's Close with t.
func buildBulk(t *testing.T, s Shape[int, int64]) *lpg.Graph[int, int64] {
	t.Helper()
	g, err := s.Build(adjlist.Config{})
	if err != nil {
		t.Fatalf("Build(%s): %v", s.Name(), err)
	}
	lpgtest.Own(t, g)
	return g
}
