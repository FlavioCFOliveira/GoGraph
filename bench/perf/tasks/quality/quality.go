// Package quality is the result-verification task family of the benchmark
// framework: result-quality measures reported apart from speed (Lucene §11
// #20; rmp #3257) and large-scale checks of GoGraph's search and analytics
// kernels against the LDBC Graphalytics reference outputs (Lucene §11 #19;
// rmp #3263). Scripts live under bench/perf/scripts/quality.
//
// Responsibility: open quality fixtures (planted-partition graphs from
// internal/shapegen, R-MAT graphs from csrfix, Graphalytics datasets), run a
// GoGraph kernel in the measured Do, and in the unmeasured Teardown either
// compute a quality value or compare the output with its reference. It
// changes no production package and never folds a quality value into a
// timing: values go to the run's quality log, which QualityReport writes.
//
// Measures (units in quality.tsv and bench.txt):
//
//   - Modularity(algorithm): Newman modularity of the Leiden or label
//     propagation partition of the fixture's undirected view ("modularity"),
//     and, on a planted-partition fixture, the normalised mutual information
//     with the planted partition ("nmi", arithmetic normalisation). Label
//     propagation runs asynchronously with the run's seed as its Seed, so
//     its partition is deterministic per seed.
//   - PageRankError: L1 and maximum absolute error of centrality.PageRank
//     ("l1-error", "max-error") against a float64 power iteration run to an
//     L1 change below 1e-14, or, on a Graphalytics fixture, against its PR
//     reference output with the dataset's damping and fixed iteration count.
//   - PlannerQError: per query, the q-error max(e/a, a/e) of every operator of
//     Engine.ProfileTable that carries an estimate, e the estimated and a the
//     actual rows, both clamped to at least 1 ("q-error-median",
//     "q-error-max"). The engine's statistics are refreshed first, and the
//     default queries (DefaultQErrorQueries) are shapes the planner
//     estimates: labelled equality and range filters and single-type
//     directed expands.
//
// GraphalyticsCheck compares a kernel's output with the dataset's reference
// file using the specification's validation rules: exact match for BFS and
// CDLP, equivalence match for WCC, epsilon match (|r-s| ≤ 1e-4·|r|) for PR,
// LCC and SSSP. A mismatch fails the run (gograph-bench exit 1).
//
// Output files: QualityReport writes quality.tsv (round, measure, subject,
// unit, value) into the run's out directory, adds the same values to the
// report sink as metrics (report.AddMetric), which bench.txt holds as Go
// benchmark lines with the units above (BenchmarkPerf/<script>/metric/
// <measure>/<subject>/round=<r>, read by benchstat), and records them in the
// run header's annotations.
//
// Concurrency: task instances are per worker (perf.Task). The fixture set and
// the quality log are run states guarded by mutexes; fixtures are immutable
// after their task opens them (csrfix.Graph memoises derived views under its
// own lock), so any number of workers may read them.
package quality

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
)

// PropGraphalyticsDir is the cache root of the Graphalytics datasets; empty
// resolves to shapegen.GraphalyticsDefaultCacheDir ($GOGRAPH_GRAPHALYTICS_DIR,
// else the user cache).
const PropGraphalyticsDir = "graphalytics.dir"

// Quality fixture generators accepted by QualityGraph's gen.
const (
	// GenCliques is k disjoint complete graphs of size nodes each
	// (shapegen.PlantedPartition with pIn 100 %, pOut 0 %).
	GenCliques = "cliques"
	// GenSBM is the planted-partition stochastic block model
	// (shapegen.PlantedPartition, internal/shapegen/sbm.go).
	GenSBM = "sbm"
	// GenLFR is the LFR benchmark (shapegen.LFR, internal/shapegen/lfr.go).
	GenLFR = "lfr"
	// GenRMAT is the directed R-MAT multigraph of csrfix.
	GenRMAT = csrfix.GenRMAT
)

// ErrMismatch wraps every Graphalytics reference mismatch.
var ErrMismatch = errors.New("quality: result differs from its reference")

// family holds the run-state keys of one registration.
type family struct {
	fixtures perf.StateKey[*fixtureSet]
	log      perf.StateKey[*qualityLog]
}

// Register declares the property graphalytics.dir and the task types
// QualityGraph, GraphalyticsGraph, Modularity, PageRankError, PlannerQError,
// GraphalyticsCheck and QualityReport.
func Register(reg *perf.Registry) error {
	f := &family{
		fixtures: perf.NewStateKey[*fixtureSet]("quality.fixtures"),
		log:      perf.NewStateKey[*qualityLog]("quality.log"),
	}
	return errors.Join(
		reg.RegisterProperty(perf.ParamSpec{Name: PropGraphalyticsDir, Kind: perf.KindString,
			Doc: "Graphalytics dataset cache root (empty: $GOGRAPH_GRAPHALYTICS_DIR, else the user cache)"}),
		reg.Register(f.qualityGraphTask()),
		reg.Register(f.graphalyticsGraphTask()),
		reg.Register(f.modularityTask()),
		reg.Register(f.pageRankErrorTask()),
		reg.Register(f.plannerQErrorTask()),
		reg.Register(f.graphalyticsCheckTask()),
		reg.Register(f.reportTask()),
	)
}

// fixture is one opened quality fixture.
type fixture struct {
	name string
	g    *csrfix.Graph
	// directed reports whether kernels read g.C; an undirected fixture is
	// read through its symmetric projection g.Sym().
	directed bool
	// planted is the planted community of every node id, nil when the
	// fixture has none.
	planted []int
	// ga is the Graphalytics dataset behind the fixture, nil otherwise.
	ga *dataset
}

// view returns the CSR kernels read: g.C, or g.Sym() for an undirected
// fixture.
func (f *fixture) view() *csr.CSR[float64] {
	if f.directed {
		return f.g.C
	}
	return f.g.Sym()
}

// fixtureSet is the run state of the opened fixtures, by name.
//
// Concurrency: safe for concurrent use.
type fixtureSet struct {
	mu sync.Mutex
	m  map[string]*fixture
}

// Close implements io.Closer; fixtures hold no resource.
func (*fixtureSet) Close() error { return nil }

func (f *family) put(rc *perf.RunContext, fx *fixture) error {
	s, ok := f.fixtures.Get(rc)
	if !ok {
		s = &fixtureSet{m: make(map[string]*fixture)}
		if err := f.fixtures.Put(rc, s); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.m[fx.name]; dup {
		return fmt.Errorf("quality: fixture %q already opened in this run (ResetSystem closes fixtures)", fx.name)
	}
	s.m[fx.name] = fx
	return nil
}

func (f *family) get(rc *perf.RunContext, name string) (*fixture, error) {
	s, ok := f.fixtures.Get(rc)
	if !ok {
		return nil, fmt.Errorf("quality: no fixture is open; run QualityGraph or GraphalyticsGraph first")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fx, ok := s.m[name]
	if !ok {
		return nil, fmt.Errorf("quality: fixture %q is not open; run QualityGraph(name: %q, …) or GraphalyticsGraph first", name, name)
	}
	return fx, nil
}

// adapter turns closures into a perf.Task; nil members do nothing.
type adapter struct {
	setup func(context.Context, *perf.RunContext) error
	do    func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error)
	// verify, when non-nil, computes the digest after the clock stops
	// (perf.Verifier); nil keeps Do's digest.
	verify   func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error)
	teardown func(context.Context, *perf.RunContext, perf.Result) error
}

var _ perf.Verifier = (*adapter)(nil)

// Verify implements perf.Verifier.
func (t *adapter) Verify(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (uint64, error) {
	if t.verify == nil {
		return res.Digest, nil
	}
	return t.verify(ctx, rc, w, res)
}

func (t *adapter) Setup(ctx context.Context, rc *perf.RunContext) error {
	if t.setup == nil {
		return nil
	}
	return t.setup(ctx, rc)
}

func (t *adapter) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	return t.do(ctx, rc, w)
}

func (t *adapter) Teardown(ctx context.Context, rc *perf.RunContext, res perf.Result) error {
	if t.teardown == nil {
		return nil
	}
	return t.teardown(ctx, rc, res)
}

func oneOf(name string, allowed ...string) func(perf.Params) error {
	return func(p perf.Params) error {
		v, err := p.Str(name)
		if err != nil {
			return err
		}
		if !slices.Contains(allowed, v) {
			return fmt.Errorf("%w: %s %q is not one of %v", perf.ErrInvalidValue, name, v, allowed)
		}
		return nil
	}
}

func (f *family) qualityGraphTask() *perf.TaskType {
	gens := []string{GenCliques, GenSBM, GenLFR, GenRMAT}
	return &perf.TaskType{
		Name: "QualityGraph", Unit: "arc", Fixture: true, Packages: []string{"internal/shapegen", "graph/csr"},
		Params: []perf.ParamSpec{
			{Name: "gen", Kind: perf.KindString, Default: GenCliques, Doc: "generator: cliques, sbm, lfr or rmat"},
			{Name: "name", Kind: perf.KindString, Doc: "fixture name (default: the generator)"},
			{Name: "k", Kind: perf.KindInt, Default: "4", Doc: "cliques, sbm: block count"},
			{Name: "size", Kind: perf.KindInt, Default: "16", Doc: "cliques, sbm: nodes per block"},
			{Name: "pin", Kind: perf.KindInt, Default: "50", Doc: "sbm: intra-block edge probability, percent"},
			{Name: "pout", Kind: perf.KindInt, Default: "2", Doc: "sbm: inter-block edge probability, percent"},
			{Name: "n", Kind: perf.KindInt, Default: "300", Doc: "lfr: node count, 50 to 50000"},
			{Name: "mu", Kind: perf.KindInt, Default: "20", Doc: "lfr: mixing parameter, percent"},
			{Name: "nodes", Kind: perf.KindInt, Default: "0", Doc: "rmat: node count (0: from the scale property)"},
			{Name: "degree", Kind: perf.KindInt, Default: "8", Doc: "rmat: average out-degree"},
		},
		Check: oneOf("gen", gens...),
		New: func(p perf.Params) (perf.Task, error) {
			gen, e1 := p.Str("gen")
			name, e2 := p.Str("name")
			k, e3 := p.Int("k")
			size, e4 := p.Int("size")
			pin, e5 := p.Int("pin")
			pout, e6 := p.Int("pout")
			n, e7 := p.Int("n")
			mu, e8 := p.Int("mu")
			nodes, e9 := p.Int("nodes")
			degree, e10 := p.Int("degree")
			if err := errors.Join(e1, e2, e3, e4, e5, e6, e7, e8, e9, e10); err != nil {
				return nil, err
			}
			if name == "" {
				name = gen
			}
			// Do builds and registers the fixture; verify annotates it after
			// the clock stops.
			var fx *fixture
			var seed uint64
			return &adapter{
				do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					var err error
					seed, err = rc.Seed()
					if err != nil {
						return perf.Result{}, err
					}
					seed = csrfix.Mix(seed ^ csrfix.HashString(gen))
					switch gen {
					case GenCliques:
						fx, err = plantedFixture(name, gen, shapegen.PlantedPartition, int(k), int(size), 100, 0, seed)
					case GenSBM:
						fx, err = plantedFixture(name, gen, shapegen.PlantedPartition, int(k), int(size), int(pin), int(pout), seed)
					case GenLFR:
						fx, err = lfrFixture(name, int(n), int(mu), seed)
					default:
						fx, err = rmatFixture(rc, name, int(nodes), int(degree), seed)
					}
					if err != nil {
						return perf.Result{}, err
					}
					if err := f.put(rc, fx); err != nil {
						return perf.Result{}, err
					}
					return perf.Result{Count: int64(len(fx.g.Src)), Digest: fx.g.Digest}, nil
				},
				verify: func(_ context.Context, rc *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
					return res.Digest, rc.Annotate("quality/fixture/"+name, map[string]any{
						"gen": gen, "nodes": fx.g.N, "arcs": len(fx.g.Src), "directed": fx.directed,
						"seed": fmt.Sprint(seed), "digest": fmt.Sprint(fx.g.Digest),
					})
				},
			}, nil
		},
	}
}

// plantedFixture builds a planted-partition shape (k blocks of size nodes,
// pin/pout percent) and keeps its "block_id" labels.
func plantedFixture(name, gen string, shape func(k, size, pin, pout int, seed uint64) shapegen.Shape[int, int64], k, size, pin, pout int, seed uint64) (*fixture, error) {
	if k < 1 || k > 20 || size < 1 || size > 500 || pin < 0 || pin > 100 || pout < 0 || pout > 100 {
		return nil, fmt.Errorf("%w: %s needs k in [1, 20], size in [1, 500], pin and pout in [0, 100]", perf.ErrInvalidValue, gen)
	}
	return shapeFixture(name, gen, shape(k, size, pin, pout, seed), "block_id")
}

// lfrFixture builds an LFR benchmark graph (gamma 3, beta 1.5, average
// degree 10, maximum degree 50, communities of 10 to 50 nodes) and keeps its
// "community_id" labels.
func lfrFixture(name string, n, mu int, seed uint64) (*fixture, error) {
	if n < 50 || n > 50_000 || mu < 0 || mu > 100 {
		return nil, fmt.Errorf("%w: lfr needs n in [50, 50000] and mu in [0, 100]", perf.ErrInvalidValue)
	}
	return shapeFixture(name, GenLFR, shapegen.LFR(n, 300, 150, 10, 50, 10, 50, mu, seed), "community_id")
}

// shapeFixture converts an undirected shapegen graph (each edge stored once,
// node keys 0..n-1) into an undirected fixture with unit weights, reading
// each node's planted community from the int64 property label.
func shapeFixture(name, gen string, sh shapegen.Shape[int, int64], label string) (*fixture, error) {
	lg, err := sh.Build(adjlist.Config{})
	if err != nil {
		return nil, err
	}
	defer lg.Close() //nolint:errcheck // in-memory graph: Close releases nothing that can fail here
	// The generator is read through its fallible graph.View (engine-neutral).
	ctx := context.Background()
	v, err := lg.View(ctx)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	order, err := v.Order(ctx)
	if err != nil {
		return nil, err
	}
	n := int(order) //nolint:gosec // G115: shapegen orders are small
	planted := make([]int, n)
	var src, dst []graph.NodeID
	for u := range n {
		pv, ok := lg.GetNodeProperty(u, label)
		c, isInt := pv.Int64()
		if !ok || !isInt {
			return nil, fmt.Errorf("quality: %s node %d has no %s", gen, u, label)
		}
		planted[u] = int(c)
		for d := range v.Neighbours(ctx, u) {
			src = append(src, graph.NodeID(u)) //nolint:gosec // G115: keys >= 0
			dst = append(dst, graph.NodeID(d)) //nolint:gosec // G115: keys >= 0
		}
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	w := make([]float64, len(src))
	for i := range w {
		w[i] = 1
	}
	g, err := csrfix.FromArcs(csrfix.Spec{Name: name, Gen: gen, Nodes: n}, n, src, dst, w)
	if err != nil {
		return nil, err
	}
	return &fixture{name: name, g: g, planted: planted}, nil
}

func rmatFixture(rc *perf.RunContext, name string, nodes, degree int, seed uint64) (*fixture, error) {
	if nodes == 0 {
		scale, err := rc.PropStr(perf.PropScale)
		if err != nil {
			return nil, err
		}
		if nodes, err = csrfix.ScaleNodes(scale); err != nil {
			return nil, err
		}
	}
	g, err := csrfix.Generate(csrfix.Spec{Name: name, Gen: csrfix.GenRMAT, Nodes: nodes, Degree: degree, Seed: seed})
	if err != nil {
		return nil, err
	}
	return &fixture{name: name, g: g, directed: true}, nil
}

// labelsDigest folds a label vector.
func labelsDigest(labels []int) uint64 {
	h := csrfix.Fold(0, uint64(len(labels)))
	for _, c := range labels {
		h = csrfix.Fold(h, uint64(int64(c))) //nolint:gosec // G115: bit pattern
	}
	return h
}

// floatsDigest folds a float vector bit for bit.
func floatsDigest(xs []float64) uint64 {
	var h uint64
	for _, x := range xs {
		h = csrfix.Fold(h, math.Float64bits(x+0))
	}
	return h
}
