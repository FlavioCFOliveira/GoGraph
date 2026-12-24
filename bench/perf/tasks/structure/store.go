package structure

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// storeState is a fixture of the family loaded into a paged store: node v of the
// fixture is node v+1 of the store.
//
// Concurrency: read only after StructureStore; the store and the account are safe for
// concurrent use.
type storeState struct {
	g      *csrfix.Graph
	fx     *fixture.Fixture
	pg     *paged.Graph[string, float64]
	budget *memtrack.Account
}

// Close closes the store and deletes it.
func (s *storeState) Close() error { return s.fx.Close() }

func openStore(ctx context.Context, g *csrfix.Graph) (*storeState, error) {
	nodes := make([]fixture.Node, g.N)
	for v := range nodes {
		nodes[v].Key = strconv.Itoa(v)
	}
	edges := make([]fixture.Edge, len(g.Src))
	for k := range edges {
		edges[k] = fixture.Edge{Src: nodes[g.Src[k]].Key, Dst: nodes[g.Dst[k]].Key, Type: "ARC"}
	}
	fx, err := fixture.OpenRecords(ctx, nodes, edges)
	if err != nil {
		return nil, err
	}
	s := &storeState{g: g, fx: fx, pg: fixture.PagedOf(fx.Graph())}
	if s.budget, err = s.pg.SharedMemoryBudget().Account("bench.structure"); err != nil {
		return nil, errors.Join(err, fx.Close())
	}
	return s, nil
}

// wcc runs the components over the store at a snapshot of its own.
func (s *storeState) wcc(ctx context.Context) ([]int, int, error) {
	v, err := s.pg.View(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer v.Close()
	rv, ok := v.(*paged.ReadView[string, float64])
	if !ok {
		return nil, 0, fmt.Errorf("structure: paged view is %T", v)
	}
	return search.WCCStore(ctx, storecsr.Source[float64]{Kernel: rv.PagedKernel(), Snapshot: rv.PagedSnapshot()}, storecsr.Filter{}, s.budget)
}

// registerStore declares StructureStore and WCCStore.
func registerStore(reg *perf.Registry, f *csrfix.Family) error {
	key := perf.NewStateKey[*storeState]("structure.store")
	return errors.Join(
		reg.Register(&perf.TaskType{
			Name: "StructureStore", Unit: "arc", Fixture: true, Packages: []string{"store/bulk", "graph/lpg/paged", "bench/perf/fixture"},
			Params: []perf.ParamSpec{{Name: "graph", Kind: perf.KindString, Default: csrfix.GenRMAT, Doc: "fixture to load into a paged store"}},
			New: func(p perf.Params) (perf.Task, error) {
				name, err := p.Str("graph")
				if err != nil {
					return nil, err
				}
				return &csrfix.Task{DoFn: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					g, err := f.Graph(rc, name)
					if err != nil {
						return perf.Result{}, err
					}
					s, err := openStore(ctx, g)
					if err != nil {
						return perf.Result{}, err
					}
					if err := key.Put(rc, s); err != nil {
						return perf.Result{}, errors.Join(err, s.Close())
					}
					return perf.Result{Count: int64(len(g.Src)), Digest: g.Digest}, nil
				}}, nil
			},
		}),
		reg.Register(&perf.TaskType{
			Name: "WCCStore", Unit: "node", Packages: []string{"search", "graph/csr", "graph/csr/storecsr", "search/internal/storeproj", "store/kernel"},
			New: func(perf.Params) (perf.Task, error) {
				var (
					s    *storeState
					comp []int
				)
				return &csrfix.Task{
					SetupFn: func(_ context.Context, rc *perf.RunContext) error {
						var ok bool
						if s, ok = key.Get(rc); !ok {
							return errors.New("structure: no store is open; run StructureStore first")
						}
						return nil
					},
					DoFn: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						var err error
						comp, _, err = s.wcc(ctx)
						return perf.Result{Count: int64(len(s.g.Live))}, err
					},
					VerifyFn: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
						if len(comp) < s.g.N+1 {
							return 0, fmt.Errorf("%w: %d component labels for %d nodes", csrfix.ErrMismatch, len(comp), s.g.N)
						}
						live := s.g.LiveMask()
						can := csrfix.Canonical(comp[1:], live)
						return csrfix.Fold(csrfix.PartitionDigest(can, live), uint64(countReps(can, live))), nil //nolint:gosec // G115: count >= 0
					},
					TeardownFn: func(_ context.Context, _ *perf.RunContext, res perf.Result) error {
						ref, err := wccRef(s.g)
						if err != nil {
							return err
						}
						return csrfix.Expect(res, ref)
					},
				}, nil
			},
		}),
	)
}
