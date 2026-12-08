package quality

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
	"github.com/FlavioCFOliveira/GoGraph/search/community"
)

// Graphalytics algorithms accepted by GraphalyticsCheck's algorithm: the
// six of the LDBC Graphalytics specification (v1.0, §2.3; repository
// ldbc/ldbc_graphalytics_docs, tex/definition.tex).
const (
	AlgoBFS  = "BFS"
	AlgoSSSP = "SSSP"
	AlgoWCC  = "WCC"
	AlgoPR   = "PR"
	AlgoCDLP = "CDLP"
	AlgoLCC  = "LCC"
)

// Epsilon is the relative tolerance of the specification's epsilon match
// (PR, LCC, SSSP): |r − s| ≤ Epsilon·|r|.
const Epsilon = 1e-4

// graphalyticsInfinity is the BFS depth of an unreachable vertex.
const graphalyticsInfinity = math.MaxInt64

// dataset is the Graphalytics side of a fixture: the cache root and name,
// the dense-id → vertex-id map, the properties, and the shape facts the
// kernels' preconditions need.
//
// Concurrency: immutable after load; references are memoised on the
// fixture's csrfix.Graph.
type dataset struct {
	root, name string
	// ids maps dense node id i to vertex id ids[i]; ascending, so the
	// mapping preserves order (CDLP's smallest-label rule holds on either).
	ids      []int64
	props    map[string]string
	directed bool
	weighted bool
	// simple reports no self-loop and no repeated edge.
	simple bool
	// selfLoop reports at least one self-loop.
	selfLoop bool
	g        *csrfix.Graph
}

// dense returns the dense id of vertex id v.
func (d *dataset) dense(v int64) (graph.NodeID, bool) {
	i, ok := slices.BinarySearch(d.ids, v)
	return graph.NodeID(i), ok //nolint:gosec // G115: i >= 0
}

func (d *dataset) intProp(key string) (int64, error) {
	s, ok := d.props[key]
	if !ok {
		return 0, fmt.Errorf("quality: dataset %s has no property %s", d.name, key)
	}
	return strconv.ParseInt(s, 10, 64)
}

func (d *dataset) source(key string) (graph.NodeID, error) {
	v, err := d.intProp(key)
	if err != nil {
		return 0, err
	}
	src, ok := d.dense(v)
	if !ok {
		return 0, fmt.Errorf("quality: dataset %s: %s %d is not a vertex", d.name, key, v)
	}
	return src, nil
}

// pageRankOptions returns the dataset's PR parameters in the fixed-iteration
// form of centrality.PageRank: MaxIterations = pr.num-iterations and the
// smallest positive tolerance, so the run stops on the iteration count alone
// (an L1 change of exactly 0 is the only earlier stop, and then the result
// is the same).
func (d *dataset) pageRankOptions() (centrality.PageRankOptions, error) {
	it, err := d.intProp("pr.num-iterations")
	if err != nil {
		return centrality.PageRankOptions{}, err
	}
	damping, err := strconv.ParseFloat(d.props["pr.damping-factor"], 64)
	if err != nil {
		return centrality.PageRankOptions{}, fmt.Errorf("quality: dataset %s pr.damping-factor: %w", d.name, err)
	}
	if len(d.g.Live) != len(d.ids) {
		// Graphalytics ranks every vertex; centrality.PageRank ranks only
		// nodes with an incident arc, so the two differ on such a dataset.
		return centrality.PageRankOptions{}, fmt.Errorf("quality: dataset %s has %d isolated vertices; centrality.PageRank ranks live nodes only", d.name, len(d.ids)-len(d.g.Live))
	}
	return centrality.PageRankOptions{Damping: damping, MaxIterations: int(it), Tolerance: math.SmallestNonzeroFloat64}, nil
}

// readRef parses the reference output of alg: one "vertex value" line per
// vertex of the dataset, each exactly once.
func readRef[T any](d *dataset, alg string, parse func(string) (T, error)) ([]T, error) {
	rc, err := shapegen.LoadGraphalyticsReference(d.name, alg, d.root)
	if err != nil {
		return nil, err
	}
	defer rc.Close() //nolint:errcheck // read-only file
	b, err := io.ReadAll(rc)
	if err != nil {
		return nil, err
	}
	out := make([]T, len(d.ids))
	seen := make([]bool, len(d.ids))
	n := 0
	for line := range strings.SplitSeq(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			if strings.TrimSpace(line) != "" {
				return nil, fmt.Errorf("%w: %s-%s: malformed line %q", ErrMismatch, d.name, alg, line)
			}
			continue
		}
		id, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: %s-%s: vertex %q: %w", ErrMismatch, d.name, alg, k, err)
		}
		i, known := d.dense(id)
		switch {
		case !known:
			return nil, fmt.Errorf("%w: %s-%s: vertex %d is not in the dataset", ErrMismatch, d.name, alg, id)
		case seen[i]:
			return nil, fmt.Errorf("%w: %s-%s: vertex %d listed twice", ErrMismatch, d.name, alg, id)
		}
		if out[i], err = parse(strings.TrimSpace(v)); err != nil {
			return nil, fmt.Errorf("%w: %s-%s: vertex %d value %q: %w", ErrMismatch, d.name, alg, id, v, err)
		}
		seen[i] = true
		n++
	}
	if n != len(d.ids) {
		return nil, fmt.Errorf("%w: %s-%s: %d of %d vertices listed", ErrMismatch, d.name, alg, n, len(d.ids))
	}
	return out, nil
}

func parseInt(s string) (int64, error) { return strconv.ParseInt(s, 10, 64) }

func parseFloat(s string) (float64, error) {
	if s == "infinity" {
		return math.Inf(1), nil
	}
	return strconv.ParseFloat(s, 64)
}

func (d *dataset) intRef(alg string) ([]int64, error) {
	return csrfix.MemoOf(d.g, "quality/ref/"+alg, func() ([]int64, error) { return readRef(d, alg, parseInt) })
}

func (d *dataset) floatRef(alg string) ([]float64, error) {
	return csrfix.MemoOf(d.g, "quality/ref/"+alg, func() ([]float64, error) { return readRef(d, alg, parseFloat) })
}

// loadDataset fetches (through internal/shapegen) and reads a Graphalytics
// dataset into a dense-id fixture: vertex ids in ascending order become node
// ids 0..n-1; an undirected edge is stored once as (min, max) and read
// through the symmetric projection.
func loadDataset(name, fixtureName, root string) (*fixture, error) {
	if root == "" {
		root = shapegen.GraphalyticsDefaultCacheDir()
	}
	dir, err := shapegen.GraphalyticsDir(name, root)
	if err != nil {
		return nil, err
	}
	d := &dataset{root: root, name: name}
	if d.props, err = shapegen.ReadGraphalyticsProperties(dir, name); err != nil {
		return nil, err
	}
	d.directed = d.props["directed"] == "true"
	if d.ids, err = shapegen.ReadGraphalyticsVertices(dir, name); err != nil {
		return nil, err
	}
	ds := shapegen.GraphalyticsDatasets[name]
	src := make([]graph.NodeID, 0, ds.Edges)
	dst := make([]graph.NodeID, 0, ds.Edges)
	w := make([]float64, 0, ds.Edges)
	weighted := 0
	err = shapegen.ReadGraphalyticsEdges(dir, name, func(s, t int64, wt float64, hasW bool) error {
		a, ok1 := d.dense(s)
		b, ok2 := d.dense(t)
		if !ok1 || !ok2 {
			return fmt.Errorf("edge %d %d: endpoint not in the vertex file", s, t)
		}
		if !d.directed && a > b {
			a, b = b, a
		}
		if hasW {
			weighted++
		}
		src, dst, w = append(src, a), append(dst, b), append(w, wt)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if weighted != 0 && weighted != len(src) {
		return nil, fmt.Errorf("quality: dataset %s: %d of %d edges carry a weight", name, weighted, len(src))
	}
	d.weighted = weighted > 0
	if d.g, err = csrfix.FromArcs(csrfix.Spec{Name: fixtureName, Gen: "graphalytics/" + name, Nodes: len(d.ids)}, len(d.ids), src, dst, w); err != nil {
		return nil, err
	}
	d.simple = true
	for k := range d.g.Src {
		if d.g.Src[k] == d.g.Dst[k] {
			d.selfLoop = true
		}
	}
	for k := range d.g.Src {
		if d.g.Src[k] == d.g.Dst[k] || k > 0 && d.g.Src[k] == d.g.Src[k-1] && d.g.Dst[k] == d.g.Dst[k-1] {
			d.simple = false
			break
		}
	}
	return &fixture{name: fixtureName, g: d.g, directed: d.directed, ga: d}, nil
}

func (f *family) graphalyticsGraphTask() *perf.TaskType {
	return &perf.TaskType{
		Name: "GraphalyticsGraph", Unit: "arc", Fixture: true, Packages: []string{"internal/shapegen", "graph/csr"},
		Params: []perf.ParamSpec{
			{Name: "dataset", Kind: perf.KindString, Required: true, Doc: "registered Graphalytics dataset (shapegen.GraphalyticsDatasets)"},
			{Name: "name", Kind: perf.KindString, Doc: "fixture name (default: the dataset)"},
		},
		Check: func(p perf.Params) error {
			ds, err := p.Str("dataset")
			if err != nil {
				return err
			}
			if _, ok := shapegen.GraphalyticsDatasets[ds]; !ok {
				return fmt.Errorf("%w: dataset %q is not registered in shapegen.GraphalyticsDatasets", perf.ErrInvalidValue, ds)
			}
			return nil
		},
		New: func(p perf.Params) (perf.Task, error) {
			ds, e1 := p.Str("dataset")
			name, e2 := p.Str("name")
			if err := errors.Join(e1, e2); err != nil {
				return nil, err
			}
			if name == "" {
				name = ds
			}
			// Do loads the dataset and registers the fixture; verify annotates
			// it after the clock stops.
			var fx *fixture
			return &adapter{
				do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					root, err := rc.PropStr(PropGraphalyticsDir)
					if err != nil {
						return perf.Result{}, err
					}
					if fx, err = loadDataset(ds, name, root); err != nil {
						return perf.Result{}, err
					}
					if err := f.put(rc, fx); err != nil {
						return perf.Result{}, err
					}
					return perf.Result{Count: int64(len(fx.ga.g.Src)), Digest: fx.ga.g.Digest}, nil
				},
				verify: func(_ context.Context, rc *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
					d := fx.ga
					return res.Digest, rc.Annotate("quality/graphalytics/"+name, map[string]any{
						"dataset": ds, "vertices": len(d.ids), "arcs": len(d.g.Src), "live": len(d.g.Live),
						"directed": d.directed, "weighted": d.weighted, "simple": d.simple, "digest": fmt.Sprint(d.g.Digest),
					})
				},
			}, nil
		},
	}
}

// checkOut is a kernel's output in vertex order: ints (BFS, WCC, CDLP) or
// floats (PR, LCC, SSSP).
type checkOut struct {
	ints   []int64
	floats []float64
}

func (o *checkOut) digest() uint64 {
	if o.floats != nil {
		return floatsDigest(o.floats)
	}
	var h uint64
	for _, x := range o.ints {
		h = csrfix.Fold(h, uint64(x)) //nolint:gosec // G115: bit pattern
	}
	return h
}

// checkRun is one GraphalyticsCheck execution split into its three phases,
// so that the measured Do holds the GoGraph kernel call alone: prepare
// (Setup: parameters, the source vertex and scratch sized and reset), run (Do:
// the kernel) and finish (Verify: the kernel's raw output converted to the
// specification's vertex-ordered output).
type checkRun struct {
	fx  *fixture
	alg string
	src graph.NodeID

	depth  []int64        // BFS
	dist   []float64      // SSSP
	parent []graph.NodeID // SSSP
	found  []bool         // SSSP
	comp   []int          // WCC
	pr     centrality.PageRankOptions
	ranks  []float64 // PR
	lp     community.LabelPropagationOptions
	labels []int   // CDLP
	tri    []int64 // LCC
}

// prepare readies r for one execution of alg over fx, unmeasured.
func (r *checkRun) prepare(fx *fixture, alg string) error {
	d := fx.ga
	n := len(d.ids)
	r.fx, r.alg = fx, alg
	var err error
	switch alg {
	case AlgoBFS:
		if r.src, err = d.source("bfs.source-vertex"); err != nil {
			return err
		}
		if len(r.depth) != n {
			r.depth = make([]int64, n)
		}
		for i := range r.depth {
			r.depth[i] = graphalyticsInfinity
		}
	case AlgoSSSP:
		if !d.weighted {
			return fmt.Errorf("quality: dataset %s has no edge weights; SSSP is not defined on it", d.name)
		}
		if r.src, err = d.source("sssp.source-vertex"); err != nil {
			return err
		}
		if len(r.dist) != n {
			r.dist, r.parent, r.found = make([]float64, n), make([]graph.NodeID, n), make([]bool, n)
		}
	case AlgoPR:
		r.pr, err = d.pageRankOptions()
		return err
	case AlgoCDLP:
		it, err := d.intProp("cdlp.max-iterations")
		if err != nil {
			return err
		}
		if d.directed && d.selfLoop {
			return fmt.Errorf("quality: directed dataset %s has a self-loop: the symmetric projection counts it once, CDLP twice", d.name)
		}
		// Graphalytics CDLP (spec §2.3.4) is GoGraph's synchronous label
		// propagation over the symmetric projection of the stored graph:
		// it holds every in- and out-neighbour once per arc, the
		// multiplicity the specification counts. Dense ids keep the vertex
		// ids' order, so the smallest-label rule agrees on both.
		r.lp = community.LabelPropagationOptions{MaxIterations: int(it), Mode: community.LabelPropagationSynchronous}
	case AlgoLCC:
		// LCC (spec §2.3.5) is derived from search.CountTriangles, which
		// counts the undirected definition only.
		if d.directed || !d.simple {
			return fmt.Errorf("quality: LCC is checked on undirected simple datasets only; %s is directed=%t simple=%t", d.name, d.directed, d.simple)
		}
	}
	return nil
}

// run is the measured GoGraph kernel call of the prepared execution.
func (r *checkRun) run(ctx context.Context) error {
	fx := r.fx
	var err error
	switch r.alg {
	case AlgoBFS:
		depth := r.depth
		return search.BFSCtx(ctx, fx.view(), r.src, func(v graph.NodeID, k int) bool {
			depth[v] = int64(k)
			return true
		})
	case AlgoSSSP:
		return search.DijkstraInto(ctx, fx.view(), r.src, r.dist, r.parent, r.found)
	case AlgoWCC:
		r.comp, _, err = search.WCCCtx(ctx, fx.g.C)
	case AlgoPR:
		r.ranks, _, err = centrality.PageRankCtx(ctx, fx.view(), r.pr)
	case AlgoCDLP:
		r.labels, err = community.LabelPropagationLabelsCtx(ctx, fx.g.Sym(), r.lp)
	default:
		_, r.tri, err = search.CountTrianglesCtx(ctx, fx.g.Sym())
	}
	return err
}

// finish converts the kernel's raw output to the specification's output in
// vertex order, unmeasured.
func (r *checkRun) finish() checkOut {
	d := r.fx.ga
	n := len(d.ids)
	switch r.alg {
	case AlgoBFS:
		return checkOut{ints: r.depth}
	case AlgoSSSP:
		out := make([]float64, n)
		for i := range out {
			out[i] = math.Inf(1)
			if r.found[i] {
				out[i] = r.dist[i]
			}
		}
		return checkOut{floats: out}
	case AlgoWCC:
		out := make([]int64, n)
		for i := range out {
			out[i] = -int64(i) - 1 // an isolated vertex is its own component
			if i < len(r.comp) && r.comp[i] >= 0 {
				out[i] = int64(r.comp[i])
			}
		}
		return checkOut{ints: out}
	case AlgoPR:
		return checkOut{floats: r.ranks}
	case AlgoCDLP:
		out := make([]int64, n)
		for i := range out {
			// A vertex with no arc is not live (label -1, or beyond the
			// CSR's last source); CDLP keeps its own identifier.
			out[i] = d.ids[i]
			if i < len(r.labels) && r.labels[i] >= 0 {
				out[i] = d.ids[r.labels[i]]
			}
		}
		return checkOut{ints: out}
	default:
		// LCC(v) = 2·T(v)/(d(d−1)), 0 when d ≤ 1.
		verts := r.fx.g.Sym().VerticesSlice()
		out := make([]float64, n)
		for v := range out {
			deg := float64(verts[v+1] - verts[v])
			if deg > 1 && v < len(r.tri) {
				out[v] = 2 * float64(r.tri[v]) / (deg * (deg - 1))
			}
		}
		return checkOut{floats: out}
	}
}

// exactMatch is the specification's exact match.
func exactMatch(d *dataset, alg string, got, want []int64) error {
	for i := range want {
		if got[i] != want[i] {
			return fmt.Errorf("%w: %s %s vertex %d: %d, reference %d", ErrMismatch, d.name, alg, d.ids[i], got[i], want[i])
		}
	}
	return nil
}

// equivalenceMatch is the specification's equivalence match: a bijection
// between the output's labels and the reference's.
func equivalenceMatch(d *dataset, alg string, got, want []int64) error {
	fwd, back := map[int64]int64{}, map[int64]int64{}
	for i := range want {
		if w, ok := fwd[got[i]]; ok && w != want[i] {
			return fmt.Errorf("%w: %s %s vertex %d: label %d maps to reference %d and %d", ErrMismatch, d.name, alg, d.ids[i], got[i], w, want[i])
		}
		if g, ok := back[want[i]]; ok && g != got[i] {
			return fmt.Errorf("%w: %s %s vertex %d: reference label %d maps to %d and %d", ErrMismatch, d.name, alg, d.ids[i], want[i], g, got[i])
		}
		fwd[got[i]], back[want[i]] = want[i], got[i]
	}
	return nil
}

// epsilonMatch is the specification's epsilon match, |r − s| ≤ ε·|r|
// (both infinite also match). It returns the largest relative error seen.
func epsilonMatch(d *dataset, alg string, got, want []float64) (float64, error) {
	var worst float64
	for i, r := range want {
		s := got[i]
		if math.IsInf(r, 0) || math.IsInf(s, 0) {
			if r == s {
				continue
			}
			return worst, fmt.Errorf("%w: %s %s vertex %d: %v, reference %v", ErrMismatch, d.name, alg, d.ids[i], s, r)
		}
		diff := math.Abs(r - s)
		if !(diff <= Epsilon*math.Abs(r)) { // NaN fails too
			return worst, fmt.Errorf("%w: %s %s vertex %d: %.17g, reference %.17g (relative tolerance %g)", ErrMismatch, d.name, alg, d.ids[i], s, r, Epsilon)
		}
		if r != 0 {
			worst = max(worst, diff/math.Abs(r))
		}
	}
	return worst, nil
}

// compare checks out against the reference of alg.
func compare(d *dataset, alg string, out *checkOut) (map[string]any, error) {
	facts := map[string]any{"vertices": len(d.ids)}
	switch alg {
	case AlgoBFS, AlgoCDLP, AlgoWCC:
		want, err := d.intRef(alg)
		if err != nil {
			return nil, err
		}
		if alg == AlgoWCC {
			facts["rule"] = "equivalence"
			return facts, equivalenceMatch(d, alg, out.ints, want)
		}
		facts["rule"] = "exact"
		return facts, exactMatch(d, alg, out.ints, want)
	default:
		want, err := d.floatRef(alg)
		if err != nil {
			return nil, err
		}
		worst, err := epsilonMatch(d, alg, out.floats, want)
		facts["rule"], facts["epsilon"], facts["max_relative_error"] = "epsilon", Epsilon, worst
		return facts, err
	}
}

func (f *family) graphalyticsCheckTask() *perf.TaskType {
	pkgs := []string{"search", "search/centrality", "search/community", "graph/csr"}
	return &perf.TaskType{
		Name: "GraphalyticsCheck", Unit: "node", Packages: pkgs,
		Params: []perf.ParamSpec{
			{Name: "algorithm", Kind: perf.KindString, Required: true, Doc: "BFS, SSSP, WCC, PR, CDLP or LCC"},
			{Name: "graph", Kind: perf.KindString, Required: true, Doc: "Graphalytics fixture name"},
		},
		Check: oneOf("algorithm", AlgoBFS, AlgoSSSP, AlgoWCC, AlgoPR, AlgoCDLP, AlgoLCC),
		New: func(p perf.Params) (perf.Task, error) {
			alg, e1 := p.Str("algorithm")
			name, e2 := p.Str("graph")
			if err := errors.Join(e1, e2); err != nil {
				return nil, err
			}
			var fx *fixture
			var run checkRun
			var out checkOut
			ok := false
			return &adapter{
				setup: func(_ context.Context, rc *perf.RunContext) (err error) {
					ok = false
					if fx, err = f.get(rc, name); err != nil {
						return err
					}
					if fx.ga == nil {
						return fmt.Errorf("quality: fixture %q is not a Graphalytics dataset", name)
					}
					// Build the undirected view outside the measured region.
					fx.g.Prepare(csrfix.ViewSym.If(!fx.directed || alg == AlgoCDLP || alg == AlgoLCC))
					return run.prepare(fx, alg)
				},
				do: func(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					err := run.run(ctx)
					ok = err == nil
					return perf.Result{Count: int64(len(fx.ga.ids))}, err
				},
				verify: func(_ context.Context, _ *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
					if !ok {
						return res.Digest, nil
					}
					out = run.finish()
					return out.digest(), nil
				},
				teardown: func(_ context.Context, rc *perf.RunContext, _ perf.Result) error {
					if !ok {
						return nil
					}
					ok = false
					facts, err := compare(fx.ga, alg, &out)
					if err != nil {
						return err
					}
					return rc.Annotate("quality/graphalytics/"+name+"/"+alg, facts)
				},
			}, nil
		},
	}
}
