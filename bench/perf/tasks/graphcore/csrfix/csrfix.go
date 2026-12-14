// Package csrfix holds what the graph-core and search task families of the
// benchmark framework share: deterministic dense-ID CSR fixtures, the source
// feed drawn by workers, the node counts of the engine scale property, the generic adapter
// that turns an algorithm kernel into a perf.Task, and naive reference
// implementations the kernels are verified against.
//
// Responsibility: inputs and verification plumbing for the families under
// bench/perf/tasks ({graphcore, paths, structure, analytics, tier2}). It
// measures nothing itself and never changes a production package.
//
// Measurement contract (Lucene §11 #2, #19; BT/tasks/PerfTask.java): a kernel's
// Run is the measured Do and holds the algorithm call alone. Everything else
// is unmeasured: the execution's source is drawn and its scratch is reset in
// Setup (perf.WorkerSetup, Kernel.Prepare); the digest of the output is
// computed in Verify (perf.Verifier, Kernel.Digest); Check runs in Teardown
// and fails the run when the result differs from its reference. The CSR
// projections a kernel reads (Kernel.Views) are built in Setup; a projection
// built inside Run fails the run.
//
// Work units, one definition each across the families:
//
//   - "node" for a whole-graph kernel is the fixture's live nodes
//     (len(Graph.Live)), never the id space Graph.N, which includes isolated
//     ids; for a traversal from one source it is the nodes the traversal
//     reached.
//   - "query" is one single-source or single-pair question whose answer is a
//     scalar or a vector (pair shortest path, max flow, personalised
//     PageRank): Count 1, the answer in the digest, so the rate never scales
//     with the answer's magnitude.
//
// Concurrency: a Graph is immutable after Generate apart from its memo and
// result maps, which are mutex-guarded, so any number of workers may read it.
// Set and Sources are perf states; their methods are safe for the accesses the
// engine makes (Sources.Next on distinct workers; Bind only between blocks).
package csrfix

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/feed"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
)

// Generator names accepted by Spec.Gen.
const (
	// GenRMAT is a directed R-MAT multigraph (Graph500 quadrants, through
	// feed.NewEdges): self-loops and parallel edges kept, weights in [1, 100].
	GenRMAT = "rmat"
	// GenSimple is the R-MAT edge set made simple: loops dropped, each
	// unordered pair kept once as u→v with u < v. Undirected kernels read its
	// symmetric projection (Graph.Sym).
	GenSimple = "simple"
	// GenGrid is a side×side 4-neighbour grid with both arc directions,
	// weights in [1, 10]; node id = row*side + col.
	GenGrid = "grid"
	// GenNegDAG is a random DAG (every arc u→v with u < v), weights in
	// [-20, 100]: negative arcs, no negative cycle.
	GenNegDAG = "negdag"
	// GenDAG is shapegen.BuildDepDAG (internal/shapegen/dags.go): a layered
	// dependency DAG with fan-in 3 and fan-out 2.
	GenDAG = "dag"
	// GenEuler is a directed circulant i→i+k (k = 1..degree/2) under a seeded
	// relabelling: simple, strongly connected, in-degree = out-degree.
	// Its symmetric projection is an undirected simple graph of even degree.
	GenEuler = "euler"
)

// Scale names: the engine property perf.PropScale selects the fixture size.
const (
	ScaleTiny  = perf.ScaleTiny
	ScaleSmall = perf.ScaleSmall
	ScaleLarge = perf.ScaleLarge
)

// Verification cost classes: a check whose reference costs more than linear
// time runs only on fixtures up to the bound, so a large-scale run stays
// feasible. Tiny fixtures (256 nodes) are always fully verified.
const (
	// QuadraticLimit bounds the fixture size of O(n·m) references.
	QuadraticLimit = 1 << 12
	// CubicLimit bounds the fixture size of O(n³) references.
	CubicLimit = 1 << 9
)

// ErrMismatch is wrapped by every verification failure.
var ErrMismatch = errors.New("csrfix: result differs from its reference")

// ScaleNodes returns the node count of a scale: 2^8, 2^14 or 2^20.
func ScaleNodes(scale string) (int, error) {
	switch scale {
	case ScaleTiny:
		return 1 << 8, nil
	case ScaleSmall:
		return 1 << 14, nil
	case ScaleLarge:
		return 1 << 20, nil
	}
	return 0, fmt.Errorf("csrfix: scale %q is not tiny, small or large", scale)
}

// Mix is the splitmix64 finaliser.
func Mix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ x>>31
}

// Int converts a fixture node id to an index.
func Int(v graph.NodeID) int {
	return int(v) //nolint:gosec // G115: fixture node ids are below Graph.N, an int
}

// HashString is FNV-1a over s.
func HashString(s string) uint64 {
	h := uint64(0xcbf29ce484222325)
	for i := range len(s) {
		h ^= uint64(s[i])
		h *= 0x100000001b3
	}
	return h
}

// Fold appends v to the order-dependent digest h.
func Fold(h, v uint64) uint64 { return Mix(h + 0x9e3779b97f4a7c15 ^ v) }

// Spec names a fixture: generator, node count, average degree and seed.
//
// A Spec is a plain value, safe for concurrent use.
type Spec struct {
	Name   string
	Gen    string
	Nodes  int
	Degree int
	Seed   uint64
}

// Graph is an immutable dense-ID fixture: node ids are 0..N-1, the CSR's
// runs are ordered by (destination), and the edge columns are in CSR order.
//
// Concurrency: safe for concurrent use; see the package documentation.
type Graph struct {
	Spec Spec
	// N is the node-id space: the CSR's MaxNodeID.
	N int
	// Src, Dst and W are the arcs in CSR order.
	Src, Dst []graph.NodeID
	W        []float64
	// C is the directed CSR over Src, Dst and W.
	C *csr.CSR[float64]
	// Live are the node ids with at least one incident arc, ascending.
	Live []graph.NodeID
	// Side is the grid side for GenGrid, 0 otherwise.
	Side int
	// Digest is an order-dependent hash of (N, Src, Dst, W).
	Digest uint64

	mu      sync.Mutex
	memo    map[string]*memoEntry
	results map[string]any
	lazy    atomic.Int64 // projections built on first use by Sym or Rev instead of Prepare
}

type memoEntry struct {
	once sync.Once
	v    any
	err  error
}

// Memo returns the value f computes for key, computing it once per Graph.
// Concurrent callers of the same key wait for the first.
func (g *Graph) Memo(key string, f func() (any, error)) (any, error) {
	g.mu.Lock()
	e, ok := g.memo[key]
	if !ok {
		e = &memoEntry{}
		g.memo[key] = e
	}
	g.mu.Unlock()
	e.once.Do(func() { e.v, e.err = f() })
	return e.v, e.err
}

// MemoOf is Memo with a typed result.
func MemoOf[T any](g *Graph, key string, f func() (T, error)) (T, error) {
	v, err := g.Memo(key, func() (any, error) { return f() })
	if err != nil {
		var zero T
		return zero, err
	}
	t, ok := v.(T)
	if !ok {
		var zero T
		return zero, fmt.Errorf("csrfix: memo %q holds %T", key, v)
	}
	return t, nil
}

// View names the derived CSR projections of a Graph a kernel reads.
type View uint8

// Views a Kernel declares; they combine with |.
const (
	// ViewSym is Graph.Sym, the symmetric projection.
	ViewSym View = 1 << iota
	// ViewRev is Graph.Rev, the reverse.
	ViewRev
)

// If returns v when cond holds and no view otherwise, for a kernel whose
// variant decides whether it reads a projection.
func (v View) If(cond bool) View {
	if cond {
		return v
	}
	return 0
}

const (
	memoSym = "csrfix/sym"
	memoRev = "csrfix/rev"
)

// Prepare builds the projections v names, once per Graph. The kernel adapter
// calls it in the unmeasured Setup with the kernel's declared Views, so no
// projection is built inside a timed region.
func (g *Graph) Prepare(v View) {
	if v&ViewSym != 0 {
		_, _ = MemoOf(g, memoSym, func() (*csr.CSR[float64], error) { return g.C.BuildSymmetric(), nil }) // cannot fail
	}
	if v&ViewRev != 0 {
		_, _ = MemoOf(g, memoRev, func() (*csr.CSR[float64], error) { return g.C.BuildReverse(), nil }) // cannot fail
	}
}

// Sym returns the symmetric projection of C (csr.CSR.BuildSymmetric). When no
// Prepare(ViewSym) built it first, Sym builds it and counts a lazy build
// (LazyViews).
func (g *Graph) Sym() *csr.CSR[float64] {
	c, _ := MemoOf(g, memoSym, func() (*csr.CSR[float64], error) { g.lazy.Add(1); return g.C.BuildSymmetric(), nil }) // cannot fail
	return c
}

// Rev returns the reverse of C (csr.CSR.BuildReverse). When no
// Prepare(ViewRev) built it first, Rev builds it and counts a lazy build
// (LazyViews).
func (g *Graph) Rev() *csr.CSR[float64] {
	c, _ := MemoOf(g, memoRev, func() (*csr.CSR[float64], error) { g.lazy.Add(1); return g.C.BuildReverse(), nil }) // cannot fail
	return c
}

// LazyViews returns how many projections Sym and Rev built on first use
// instead of Prepare. The kernel adapter fails the run when it is non-zero:
// a lazy build runs inside the timed Do of the first kernel that reads the
// projection, and every concurrent reader waits for it inside its own timed
// region.
func (g *Graph) LazyViews() int64 { return g.lazy.Load() }

// SetResult keeps the last output of the named task on the fixture, so later
// tasks (result-quality measures, rmp #3257) can read it. The value must not
// be mutated after the call.
func (g *Graph) SetResult(name string, v any) {
	g.mu.Lock()
	g.results[name] = v
	g.mu.Unlock()
}

// Result returns the last output SetResult kept under name.
func (g *Graph) Result(name string) (any, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	v, ok := g.results[name]
	return v, ok
}

// Pick maps a feed item to a live node.
func (g *Graph) Pick(item int64) graph.NodeID {
	if len(g.Live) == 0 {
		return 0
	}
	return g.Live[uint64(item)%uint64(len(g.Live))] //nolint:gosec // G115: feed items are non-negative
}

// FromArcs builds a Graph over node ids [0, n) from arcs (any order). The
// columns are sorted by (src, dst, weight) and the CSR is assembled with
// csr.FromArrays after csr.OrderRuns.
func FromArcs(spec Spec, n int, src, dst []graph.NodeID, w []float64) (*Graph, error) {
	m := len(src)
	if len(dst) != m || len(w) != m {
		return nil, fmt.Errorf("csrfix: %d sources, %d destinations, %d weights", m, len(dst), len(w))
	}
	idx := make([]int, m)
	for i := range idx {
		idx[i] = i
	}
	slices.SortFunc(idx, func(a, b int) int {
		return cmp.Or(cmp.Compare(src[a], src[b]), cmp.Compare(dst[a], dst[b]), cmp.Compare(w[a], w[b]))
	})
	g := &Graph{Spec: spec, N: n, Src: make([]graph.NodeID, m), Dst: make([]graph.NodeID, m), W: make([]float64, m),
		memo: make(map[string]*memoEntry), results: make(map[string]any)}
	vertices := make([]uint64, n+1)
	live := make([]bool, n)
	for k, i := range idx {
		s, d := src[i], dst[i]
		if int(s) >= n || int(d) >= n { //nolint:gosec // G115: node ids are below n
			return nil, fmt.Errorf("csrfix: arc %d→%d outside [0, %d)", s, d, n)
		}
		g.Src[k], g.Dst[k], g.W[k] = s, d, w[i]
		vertices[s+1]++
		live[s], live[d] = true, true
	}
	for i := range n {
		vertices[i+1] += vertices[i]
	}
	edges := slices.Clone(g.Dst)
	weights := slices.Clone(g.W)
	csr.OrderRuns(vertices, edges, weights, nil)
	for i := range n {
		if live[i] {
			g.Live = append(g.Live, graph.NodeID(i))
		}
	}
	g.C = csr.FromArrays(vertices, edges, weights, uint64(len(g.Live)), uint64(m))
	if err := g.C.Validate(); err != nil {
		return nil, err
	}
	h := Fold(0, uint64(n)) //nolint:gosec // G115: n >= 0
	for k := range m {
		h = Fold(Fold(Fold(h, uint64(g.Src[k])), uint64(g.Dst[k])), math.Float64bits(g.W[k]))
	}
	g.Digest = h
	return g, nil
}

// pcg returns the generator's PRNG, seeded with (seed, stream).
func pcg(seed, stream uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, stream)) //nolint:gosec // G404: seeded workload generator, not cryptography
}

// Generate builds the fixture spec names.
func Generate(spec Spec) (*Graph, error) {
	if spec.Nodes < 4 || spec.Degree < 1 {
		return nil, fmt.Errorf("csrfix: fixture needs nodes >= 4 and degree >= 1, got %d and %d", spec.Nodes, spec.Degree)
	}
	switch spec.Gen {
	case GenRMAT, GenSimple:
		return genRMAT(spec)
	case GenGrid:
		return genGrid(spec)
	case GenNegDAG:
		return genNegDAG(spec)
	case GenDAG:
		return genDAG(spec)
	case GenEuler:
		return genEuler(spec)
	}
	return nil, fmt.Errorf("csrfix: unknown generator %q (rmat, simple, grid, negdag, dag, euler)", spec.Gen)
}

// RMATArcs returns the first count arcs of the R-MAT feed over 2^scale nodes
// (feed.NewEdges with seed), read in item order with one worker.
func RMATArcs(seed uint64, scale int, count int64) ([]feed.Edge, error) {
	f, err := feed.NewEdges(seed, scale, count)
	if err != nil {
		return nil, err
	}
	if err := f.Bind(1); err != nil {
		return nil, err
	}
	out := make([]feed.Edge, 0, count)
	for {
		e, err := f.Next(0)
		if errors.Is(err, perf.ErrExhausted) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
}

// log2 returns the exponent of the smallest power of two >= n.
func log2(n int) int {
	s := 0
	for 1<<s < n {
		s++
	}
	return s
}

func genRMAT(spec Spec) (*Graph, error) {
	scale := log2(spec.Nodes)
	n := 1 << scale
	arcs, err := RMATArcs(spec.Seed, scale, int64(n)*int64(spec.Degree))
	if err != nil {
		return nil, err
	}
	src := make([]graph.NodeID, 0, len(arcs))
	dst := make([]graph.NodeID, 0, len(arcs))
	w := make([]float64, 0, len(arcs))
	seen := make(map[[2]uint64]bool)
	for i, e := range arcs {
		s, d := e.Src, e.Dst
		if spec.Gen == GenSimple {
			if s == d {
				continue
			}
			if s > d {
				s, d = d, s
			}
			if seen[[2]uint64{s, d}] {
				continue
			}
			seen[[2]uint64{s, d}] = true
		}
		src = append(src, graph.NodeID(s))
		dst = append(dst, graph.NodeID(d))
		w = append(w, float64(1+Mix(spec.Seed^uint64(i))%100))
	}
	return FromArcs(spec, n, src, dst, w)
}

func genGrid(spec Spec) (*Graph, error) {
	side := int(math.Sqrt(float64(spec.Nodes)))
	n := side * side
	r := pcg(spec.Seed, 0x67726964)
	var src, dst []graph.NodeID
	var w []float64
	add := func(a, b int) {
		src = append(src, graph.NodeID(a), graph.NodeID(b)) //nolint:gosec // G115: ids in [0, n)
		dst = append(dst, graph.NodeID(b), graph.NodeID(a)) //nolint:gosec // G115: ids in [0, n)
		w = append(w, float64(1+r.IntN(10)), float64(1+r.IntN(10)))
	}
	for row := range side {
		for col := range side {
			v := row*side + col
			if col+1 < side {
				add(v, v+1)
			}
			if row+1 < side {
				add(v, v+side)
			}
		}
	}
	g, err := FromArcs(spec, n, src, dst, w)
	if err != nil {
		return nil, err
	}
	g.Side = side
	return g, nil
}

func genNegDAG(spec Spec) (*Graph, error) {
	n := spec.Nodes
	m := n * spec.Degree
	r := pcg(spec.Seed, 0x6e6567)
	src := make([]graph.NodeID, 0, m)
	dst := make([]graph.NodeID, 0, m)
	w := make([]float64, 0, m)
	for range m {
		a, b := r.IntN(n), r.IntN(n)
		if a == b {
			continue
		}
		if a > b {
			a, b = b, a
		}
		src = append(src, graph.NodeID(a)) //nolint:gosec // G115: a in [0, n)
		dst = append(dst, graph.NodeID(b)) //nolint:gosec // G115: b in [0, n)
		w = append(w, float64(r.IntN(121)-20))
	}
	return FromArcs(spec, n, src, dst, w)
}

func genDAG(spec Spec) (*Graph, error) {
	depth := min(max(log2(spec.Nodes)-1, 1), 20)
	lg, err := shapegen.BuildDepDAG(depth, 3, 2, spec.Seed).Build(adjlist.Config{})
	if err != nil {
		return nil, err
	}
	defer lg.Close() //nolint:errcheck // in-memory graph: Close releases nothing that can fail here
	// The generator is read through its fallible graph.View (engine-neutral);
	// BuildDepDAG keys its nodes 0 .. order-1.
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
	var src, dst []graph.NodeID
	var w []float64
	for key := range n {
		for d, wt := range v.Neighbours(ctx, key) {
			if d < 0 || d >= n {
				return nil, fmt.Errorf("csrfix: dag arc %d -> %d leaves the key range [0, %d)", key, d, n)
			}
			src = append(src, graph.NodeID(key)) //nolint:gosec // G115: shapegen keys are >= 0
			dst = append(dst, graph.NodeID(d))   //nolint:gosec // G115: shapegen keys are >= 0
			w = append(w, float64(wt))
		}
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	return FromArcs(spec, n, src, dst, w)
}

func genEuler(spec Spec) (*Graph, error) {
	n := spec.Nodes
	k := max(spec.Degree/2, 1)
	if 2*k >= n {
		return nil, fmt.Errorf("csrfix: euler fixture needs nodes > degree, got %d and %d", n, spec.Degree)
	}
	perm := pcg(spec.Seed, 0x65756c).Perm(n)
	src := make([]graph.NodeID, 0, n*k)
	dst := make([]graph.NodeID, 0, n*k)
	w := make([]float64, 0, n*k)
	for i := range n {
		for o := 1; o <= k; o++ {
			src = append(src, graph.NodeID(perm[i]))       //nolint:gosec // G115: ids in [0, n)
			dst = append(dst, graph.NodeID(perm[(i+o)%n])) //nolint:gosec // G115: ids in [0, n)
			w = append(w, float64(1+Mix(spec.Seed^uint64(i*k+o))%100))
		}
	}
	return FromArcs(spec, n, src, dst, w)
}

// Set is the perf state holding a family's fixtures by name.
//
// Concurrency: safe for concurrent use.
type Set struct {
	mu sync.Mutex
	m  map[string]*Graph
}

// Close implements io.Closer; a Set holds no resource.
func (s *Set) Close() error { return nil }

// Get returns the fixture named name.
func (s *Set) Get(name string) (*Graph, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, ok := s.m[name]
	return g, ok
}

func (s *Set) put(name string, g *Graph) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.m[name]; dup {
		return fmt.Errorf("csrfix: fixture %q already opened in this run (ResetSystem closes fixtures)", name)
	}
	s.m[name] = g
	return nil
}

// Sources is the perf state of a family's source feeds: one stream of tuples
// (src, dst) of feed.NewParams per task type, all with the same seed, so every
// kernel of a family reads the same query sequence and each stream is
// partitioned by worker index whatever the other kernels draw.
//
// Concurrency: see the package documentation; stream takes a mutex.
type Sources struct {
	seed  uint64
	mu    sync.Mutex
	width int
	m     map[string]*feed.Gen[[]int64]
}

// Close implements io.Closer; the feeds hold no resource.
func (s *Sources) Close() error { return nil }

// Rewind implements perf.Input: every stream restarts at its first item.
func (s *Sources) Rewind() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, g := range s.m {
		if err := g.Rewind(); err != nil {
			return err
		}
	}
	return nil
}

// bind partitions every stream, present and future, among width workers and
// rewinds it.
func (s *Sources) bind(width int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.width = width
	for _, g := range s.m {
		if err := g.Bind(width); err != nil {
			return err
		}
	}
	return nil
}

// Stream returns the stream of the named task type, creating it bound to the
// current width.
func (s *Sources) Stream(name string) (*feed.Gen[[]int64], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if g, ok := s.m[name]; ok {
		return g, nil
	}
	g, err := feed.NewParams(s.seed, []int64{1 << 40, 1 << 40}, 0)
	if err != nil {
		return nil, err
	}
	if err := g.Bind(s.width); err != nil {
		return nil, err
	}
	s.m[name] = g
	return g, nil
}

// Family is the registration context one task family shares: its name, its
// iteration property, and the state keys of its fixtures and
// sources. Its task types are <Prefix>Graph and <Prefix>Sources.
//
// A Family is immutable after NewFamily and safe for concurrent use.
type Family struct {
	Name, Prefix string
	Fixtures     perf.StateKey[*Set]
	Sources      perf.StateKey[*Sources]
}

// NewFamily returns the registration context of the family name (lower case,
// the property prefix) whose task-name prefix is prefix.
func NewFamily(name, prefix string) *Family {
	return &Family{
		Name: name, Prefix: prefix,
		Fixtures: perf.NewStateKey[*Set](name + ".fixtures"),
		Sources:  perf.NewStateKey[*Sources](name + ".sources"),
	}
}

// ItersProp is the family's per-worker repetition property, "<name>.iters".
func (f *Family) ItersProp() string { return f.Name + ".iters" }

// Register declares the family's properties and its <Prefix>Graph and
// <Prefix>Sources task types; defaultGen is <Prefix>Graph's default generator.
// An empty defaultGen registers no <Prefix>Graph, for a family whose graphs
// come from elsewhere.
func (f *Family) Register(reg *perf.Registry, defaultGen string) error {
	errs := []error{
		reg.RegisterProperty(perf.ParamSpec{Name: f.ItersProp(), Kind: perf.KindInt, Default: "1",
			Doc: "per-worker repetitions of the " + f.Name + " kernels, written ': ${" + f.ItersProp() + "}'"}),
		reg.Register(f.sourcesTask()),
	}
	if defaultGen != "" {
		errs = append(errs, reg.Register(f.graphTask(defaultGen)))
	}
	return errors.Join(errs...)
}

// Graph returns the fixture named name, or an error naming the task that
// opens it.
func (f *Family) Graph(rc *perf.RunContext, name string) (*Graph, error) {
	s, ok := f.Fixtures.Get(rc)
	if !ok {
		return nil, fmt.Errorf("csrfix: no %s fixture is open; run %sGraph first", f.Name, f.Prefix)
	}
	g, ok := s.Get(name)
	if !ok {
		return nil, fmt.Errorf("csrfix: %s fixture %q is not open; run %sGraph(name: %q, …) first", f.Name, name, f.Prefix, name)
	}
	return g, nil
}

// SpecFor resolves a fixture spec against the run: nodes 0 takes the
// engine scale property (perf.PropScale).
func (f *Family) SpecFor(rc *perf.RunContext, name, gen string, nodes, degree int) (Spec, error) {
	seed, err := rc.Seed()
	if err != nil {
		return Spec{}, err
	}
	if nodes == 0 {
		scale, err := rc.PropStr(perf.PropScale)
		if err != nil {
			return Spec{}, err
		}
		if nodes, err = ScaleNodes(scale); err != nil {
			return Spec{}, err
		}
	}
	if name == "" {
		name = gen
	}
	return Spec{Name: name, Gen: gen, Nodes: nodes, Degree: degree, Seed: Mix(seed ^ HashString(gen))}, nil
}

// Task adapts closures to perf.Task; nil members do nothing.
type Task struct {
	SetupFn func(ctx context.Context, rc *perf.RunContext) error
	// SetupWorkerFn, when non-nil, replaces SetupFn and receives the
	// execution's Worker (perf.WorkerSetup).
	SetupWorkerFn func(ctx context.Context, rc *perf.RunContext, w perf.Worker) error
	DoFn          func(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error)
	// VerifyFn, when non-nil, computes the execution's digest after the clock
	// stops (perf.Verifier); nil keeps Do's digest.
	VerifyFn   func(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (uint64, error)
	TeardownFn func(ctx context.Context, rc *perf.RunContext, res perf.Result) error
}

var (
	_ perf.WorkerSetup = (*Task)(nil)
	_ perf.Verifier    = (*Task)(nil)
)

// Setup implements perf.Task.
func (t *Task) Setup(ctx context.Context, rc *perf.RunContext) error {
	return t.SetupWorker(ctx, rc, perf.Worker{Width: 1})
}

// SetupWorker implements perf.WorkerSetup: SetupWorkerFn, else SetupFn.
func (t *Task) SetupWorker(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
	switch {
	case t.SetupWorkerFn != nil:
		return t.SetupWorkerFn(ctx, rc, w)
	case t.SetupFn != nil:
		return t.SetupFn(ctx, rc)
	}
	return nil
}

// Do implements perf.Task.
func (t *Task) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	return t.DoFn(ctx, rc, w)
}

// Verify implements perf.Verifier: VerifyFn, else Do's digest unchanged.
func (t *Task) Verify(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (uint64, error) {
	if t.VerifyFn == nil {
		return res.Digest, nil
	}
	return t.VerifyFn(ctx, rc, w, res)
}

// Teardown implements perf.Task.
func (t *Task) Teardown(ctx context.Context, rc *perf.RunContext, res perf.Result) error {
	if t.TeardownFn == nil {
		return nil
	}
	return t.TeardownFn(ctx, rc, res)
}

func (f *Family) graphTask(defaultGen string) *perf.TaskType {
	return &perf.TaskType{
		Name: f.Prefix + "Graph", Unit: "arc", Fixture: true, Packages: []string{"graph/csr", "internal/shapegen"},
		Params: []perf.ParamSpec{
			{Name: "gen", Kind: perf.KindString, Default: defaultGen, Doc: "generator: rmat, simple, grid, negdag, dag or euler"},
			{Name: "name", Kind: perf.KindString, Doc: "fixture name kernels refer to (default: the generator)"},
			{Name: "nodes", Kind: perf.KindInt, Default: "0", Doc: "node count (0: from the scale property)"},
			{Name: "degree", Kind: perf.KindInt, Default: "8", Doc: "average out-degree"},
		},
		New: func(p perf.Params) (perf.Task, error) {
			gen, err1 := p.Str("gen")
			name, err2 := p.Str("name")
			nodes, err3 := p.Int("nodes")
			degree, err4 := p.Int("degree")
			if err := errors.Join(err1, err2, err3, err4); err != nil {
				return nil, err
			}
			if nodes < 0 || degree < 1 {
				return nil, fmt.Errorf("csrfix: %sGraph: nodes must be >= 0 and degree >= 1", f.Prefix)
			}
			// The fixture is annotated in Verify, after the clock stops: the
			// annotation's JSON encoding is not the fixture build.
			var spec Spec
			var g *Graph
			return &Task{
				DoFn: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					var err error
					g = nil
					if spec, err = f.SpecFor(rc, name, gen, int(nodes), int(degree)); err != nil {
						return perf.Result{}, err
					}
					built, err := Generate(spec)
					if err != nil {
						return perf.Result{}, err
					}
					s, ok := f.Fixtures.Get(rc)
					if !ok {
						s = &Set{m: make(map[string]*Graph)}
						if err := f.Fixtures.Put(rc, s); err != nil {
							return perf.Result{}, err
						}
					}
					if err := s.put(spec.Name, built); err != nil {
						return perf.Result{}, err
					}
					g = built
					return perf.Result{Count: int64(len(g.Src)), Digest: g.Digest}, nil
				},
				VerifyFn: func(_ context.Context, rc *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
					if g == nil {
						return res.Digest, nil
					}
					return res.Digest, rc.Annotate(f.Name+"/fixture/"+spec.Name, map[string]any{
						"gen": spec.Gen, "nodes": g.N, "live": len(g.Live), "arcs": len(g.Src), "degree": spec.Degree,
						"seed": fmt.Sprint(spec.Seed), "digest": fmt.Sprint(g.Digest),
						// Design doc §6: the CSR pair cache belongs to cypher.Engine;
						// these fixtures are built with csr.FromArrays, so it is not on the path.
						"csr_pair_cache": "not used: CSR built directly (csr.FromArrays), no cypher.Engine",
					})
				},
			}, nil
		},
	}
}

func (f *Family) sourcesTask() *perf.TaskType {
	return &perf.TaskType{
		Name: f.Prefix + "Sources", Unit: "feed", Fixture: true,
		Params: []perf.ParamSpec{{Name: "width", Kind: perf.KindInt, Default: "0", Doc: "width of the parallel blocks that draw (0: the workers property)"}},
		New: func(p perf.Params) (perf.Task, error) {
			width, err := p.Int("width")
			if err != nil {
				return nil, err
			}
			return &Task{DoFn: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
				wd := width
				if wd == 0 {
					if wd, err = rc.PropInt(perf.PropWorkers); err != nil {
						return perf.Result{}, err
					}
				}
				if wd < 1 {
					return perf.Result{}, fmt.Errorf("csrfix: %sSources: width %d < 1", f.Prefix, wd)
				}
				if s, ok := f.Sources.Get(rc); ok {
					// Rebinding resets every cursor: each round replays the streams.
					return perf.Result{Count: 1}, s.bind(int(wd))
				}
				seed, err := rc.Seed()
				if err != nil {
					return perf.Result{}, err
				}
				s := &Sources{seed: Mix(seed ^ 0x736f75726365), width: int(wd), m: make(map[string]*feed.Gen[[]int64])}
				if err := f.Sources.Put(rc, s); err != nil {
					return perf.Result{}, err
				}
				rc.RegisterInput(s)
				return perf.Result{Count: 1}, nil
			}}, nil
		},
	}
}

// Query is what one kernel execution reads: a source and a target node.
//
// A Query is a plain value, safe for concurrent use.
type Query struct {
	Src, Dst graph.NodeID
}

// Kernel is one measured algorithm. Run is the measured region: the
// algorithm call and the minimum its API needs to hand over the output (a
// visitor that counts the units it is given); it keeps the output in its
// closures and computes nothing else: no digest, no count derived by a scan,
// no input. Count, when non-nil, derives the work count from that output in
// the unmeasured Verify (perf.CountingVerifier) and replaces Run's count.
// Digest, when non-nil, computes the digest of the output in the unmeasured
// Verify and replaces Run's digest; Run returns digest 0. Check, when non-nil,
// verifies res (whose count and digest are Count's and Digest's) and any
// output Run kept against a reference in the unmeasured Teardown.
// SerialCheck, when non-nil, runs in Teardown after Check only when the
// execution's block has width 1: it is for a check that re-runs GoGraph work
// (for example the content of a traversal Run only counted), which in a
// parallel block would load the cores the other workers are timed on. A
// Kernel is per task instance, so it may keep scratch buffers and the last
// output in its closures.
// Views declares the projections Run reads (Graph.Sym, Graph.Rev); the adapter
// builds them in Setup, and fails the run in Teardown when Run built one
// itself (Graph.LazyViews).
// Prepare, when non-nil, runs in Setup before every execution (unmeasured),
// with the execution's query, for inputs a kernel consumes, such as a flow
// network's residual capacities or a query's heuristic, and for scratch Run
// writes into: it is sized and reset there, so the first execution allocates
// nothing more than the others.
type Kernel struct {
	Views       View
	Prepare     func(ctx context.Context, g *Graph, q Query) error
	Run         func(ctx context.Context, g *Graph, q Query) (perf.Result, error)
	Count       func(g *Graph, q Query, res perf.Result) int64
	Digest      func(g *Graph, q Query, res perf.Result) uint64
	Check       func(ctx context.Context, g *Graph, q Query, res perf.Result) error
	SerialCheck func(ctx context.Context, g *Graph, q Query, res perf.Result) error
}

// Algo declares one kernel task type of a family.
//
// An Algo is plain data, safe for concurrent reads.
type Algo struct {
	Name     string
	Unit     string
	Packages []string
	Params   []perf.ParamSpec
	// Graph is the default fixture name (the task's "graph" parameter).
	Graph string
	// Sources reports whether each execution draws a (src, dst) tuple from the
	// family's source feed.
	Sources bool
	New     func(p perf.Params) (Kernel, error)
}

// RegisterAlgo adds a as a task type of f.
func (f *Family) RegisterAlgo(reg *perf.Registry, a *Algo) error {
	params := append(slices.Clone(a.Params), perf.ParamSpec{Name: "graph", Kind: perf.KindString, Default: a.Graph, Doc: "fixture name"})
	return reg.Register(&perf.TaskType{
		Name: a.Name, Unit: a.Unit, Packages: a.Packages, Params: params,
		New: func(p perf.Params) (perf.Task, error) {
			name, err := p.Str("graph")
			if err != nil {
				return nil, err
			}
			k, err := a.New(p)
			if err != nil {
				return nil, err
			}
			return &algoTask{f: f, task: a.Name, name: name, k: k, sources: a.Sources}, nil
		},
	})
}

// algoTask adapts a Kernel to perf.Task. It implements perf.WorkerSetup, so
// the execution's source is drawn before the clock starts, and
// perf.CountingVerifier, so the output's count and digest are computed after
// it stops.
type algoTask struct {
	f       *Family
	task    string
	name    string
	k       Kernel
	sources bool
	g       *Graph
	src     *feed.Gen[[]int64]
	q       Query
	ok      bool
	serial  bool // the execution's block has width 1 (Kernel.SerialCheck)
}

var (
	_ perf.WorkerSetup      = (*algoTask)(nil)
	_ perf.CountingVerifier = (*algoTask)(nil)
)

// Setup implements perf.Task; the engine calls SetupWorker instead.
func (t *algoTask) Setup(ctx context.Context, rc *perf.RunContext) error {
	return t.SetupWorker(ctx, rc, perf.Worker{Width: 1})
}

// SetupWorker resolves the fixture, builds the declared projections, draws
// worker w's next query and runs Kernel.Prepare, all unmeasured.
func (t *algoTask) SetupWorker(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
	t.ok, t.serial = false, w.Width <= 1
	g, err := t.f.Graph(rc, t.name)
	if err != nil {
		return err
	}
	t.g = g
	g.Prepare(t.k.Views)
	if t.sources {
		s, ok := t.f.Sources.Get(rc)
		if !ok {
			return fmt.Errorf("csrfix: no %s source feed is open; run %sSources first", t.f.Name, t.f.Prefix)
		}
		if t.src, err = s.Stream(t.task); err != nil {
			return err
		}
		item, err := t.src.Next(w.Index)
		if err != nil {
			return err
		}
		t.q = Query{Src: g.Pick(item[0]), Dst: g.Pick(item[1])}
	}
	if t.k.Prepare != nil {
		return t.k.Prepare(ctx, g, t.q)
	}
	return nil
}

// Do implements perf.Task: the kernel's Run alone.
func (t *algoTask) Do(ctx context.Context, _ *perf.RunContext, _ perf.Worker) (perf.Result, error) {
	return t.k.Run(ctx, t.g, t.q)
}

// Verify implements perf.Verifier: Kernel.Digest over the output Run kept.
func (t *algoTask) Verify(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (uint64, error) {
	_, d, err := t.VerifyCount(ctx, rc, w, res)
	return d, err
}

// VerifyCount implements perf.CountingVerifier: Kernel.Count, then
// Kernel.Digest, over the output Run kept.
//
// The engine calls it only after Do succeeded: a kernel task type declares no
// expected error. It marks the output valid for Teardown's checks, which a
// failed Do leaves unmarked (SetupWorker clears the mark).
func (t *algoTask) VerifyCount(_ context.Context, _ *perf.RunContext, _ perf.Worker, res perf.Result) (int64, uint64, error) {
	t.ok = true
	if t.k.Count != nil {
		res.Count = t.k.Count(t.g, t.q, res)
	}
	if t.k.Digest != nil {
		res.Digest = t.k.Digest(t.g, t.q, res)
	}
	return res.Count, res.Digest, nil
}

// Teardown implements perf.Task: the projection check and Kernel.Check.
func (t *algoTask) Teardown(ctx context.Context, _ *perf.RunContext, res perf.Result) error {
	if n := t.g.LazyViews(); n != 0 {
		return fmt.Errorf("csrfix: %s: %d CSR projection(s) of fixture %q were built inside a timed region; declare them in Kernel.Views", t.task, n, t.name)
	}
	if !t.ok || t.k.Check == nil {
		return nil
	}
	t.ok = false
	if err := t.k.Check(ctx, t.g, t.q, res); err != nil {
		return fmt.Errorf("%w: fixture %q, query %d→%d: %w", ErrMismatch, t.name, t.q.Src, t.q.Dst, err)
	}
	if t.serial && t.k.SerialCheck != nil {
		if err := t.k.SerialCheck(ctx, t.g, t.q, res); err != nil {
			return fmt.Errorf("%w: fixture %q, query %d→%d: %w", ErrMismatch, t.name, t.q.Src, t.q.Dst, err)
		}
	}
	return nil
}

// Expect returns an error when the digest of res differs from want.
func Expect(res perf.Result, want uint64) error {
	if res.Digest != want {
		return fmt.Errorf("digest %#x, reference %#x", res.Digest, want)
	}
	return nil
}
