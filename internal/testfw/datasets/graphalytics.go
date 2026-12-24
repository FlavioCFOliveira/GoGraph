package datasets

// The Graphalytics parameters, reference parsing and comparison rules below
// are ported from bench/perf/tasks/quality/graphalytics.go (exactMatch,
// equivalenceMatch, epsilonMatch, pageRankOptions, finish,
// graphalyticsInfinity; same repository, MIT licence), which follows the LDBC
// Graphalytics specification v1.0 §2.3 (repository ldbc/ldbc_graphalytics_docs,
// tex/definition.tex). The bench keeps its unexported copy.

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
	"github.com/FlavioCFOliveira/GoGraph/search/community"
)

// The Graphalytics algorithms (specification §2.3), as named by the
// reference output files "<dataset>-<ALG>".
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

// Infinity is the BFS depth of an unreachable vertex in a Graphalytics
// output. The SSSP distance of an unreachable vertex is +Inf.
const Infinity = math.MaxInt64

// graphalyticsDir returns the extracted directory of an available
// Graphalytics dataset (the archive is checksum-verified by shapegen on every
// call; nothing is downloaded when it is present).
func graphalyticsDir(name string) (string, error) {
	d, err := lookup(name)
	if err != nil {
		return "", err
	}
	if d.Source != SourceGraphalytics {
		return "", fmt.Errorf("datasets: %s is not a Graphalytics dataset", name)
	}
	if err := ensure(context.Background(), &d, ModeOffline); err != nil {
		return "", err
	}
	return shapegen.GraphalyticsDir(name, "")
}

// loadGraphalytics reads an available Graphalytics dataset: vertex ids in
// ascending order become dense ids 0..n-1; directed comes from the
// .properties file, weighted from the edge file's third column.
func loadGraphalytics(d *Dataset) (*ArcSet, error) {
	dir, err := graphalyticsDir(d.Name)
	if err != nil {
		return nil, err
	}
	props, err := shapegen.ReadGraphalyticsProperties(dir, d.Name)
	if err != nil {
		return nil, err
	}
	a := &ArcSet{}
	if a.Directed, err = strconv.ParseBool(props["directed"]); err != nil {
		return nil, fmt.Errorf("property directed: %w", err)
	}
	if a.IDs, err = shapegen.ReadGraphalyticsVertices(dir, d.Name); err != nil {
		return nil, err
	}
	a.N = len(a.IDs)
	capacity := max(d.Edges, 0)
	a.Src, a.Dst, a.W = make([]graph.NodeID, 0, capacity), make([]graph.NodeID, 0, capacity), make([]float64, 0, capacity)
	weighted := 0
	err = shapegen.ReadGraphalyticsEdges(dir, d.Name, func(s, t int64, w float64, hasW bool) error {
		u, ok1 := denseID(a.IDs, s)
		v, ok2 := denseID(a.IDs, t)
		if !ok1 || !ok2 {
			return fmt.Errorf("edge %d %d: endpoint not in the vertex file", s, t)
		}
		if hasW {
			weighted++
		}
		a.Src, a.Dst, a.W = append(a.Src, u), append(a.Dst, v), append(a.W, w)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if weighted != 0 && weighted != a.Len() {
		return nil, fmt.Errorf("%d of %d edges carry a weight", weighted, a.Len())
	}
	a.Weighted = weighted > 0
	return a, nil
}

// denseID returns the dense id of vertex id v in the ascending ids.
func denseID(ids []int64, v int64) (graph.NodeID, bool) {
	i, ok := slices.BinarySearch(ids, v)
	return nodeID(i), ok
}

// GraphalyticsParams are a Graphalytics dataset's algorithm parameters, from
// its .properties file, with source vertices as dense ids.
//
// A GraphalyticsParams is a plain value; Props must not be modified.
type GraphalyticsParams struct {
	Name     string
	Directed bool
	// BFSSource is the BFS source vertex (bfs.source-vertex).
	BFSSource graph.NodeID
	// SSSPSource is the SSSP source vertex (sssp.source-vertex), valid when
	// HasSSSP (the specification defines SSSP on weighted datasets only).
	SSSPSource graph.NodeID
	HasSSSP    bool
	// PRIterations and PRDamping are pr.num-iterations and
	// pr.damping-factor.
	PRIterations int
	PRDamping    float64
	// CDLPIterations is cdlp.max-iterations.
	CDLPIterations int
	// Props are every "graph.<name>." property, prefix removed.
	Props map[string]string
}

// Params returns the parameters of the Graphalytics dataset name, which must
// be on disk (an error wrapping ErrNotCached otherwise). It fails on a
// missing or malformed mandatory parameter (BFS, PR, CDLP) and on a source
// vertex that is not in the dataset.
func Params(name string) (GraphalyticsParams, error) {
	dir, err := graphalyticsDir(name)
	if err != nil {
		return GraphalyticsParams{}, err
	}
	props, err := shapegen.ReadGraphalyticsProperties(dir, name)
	if err != nil {
		return GraphalyticsParams{}, err
	}
	ids, err := shapegen.ReadGraphalyticsVertices(dir, name)
	if err != nil {
		return GraphalyticsParams{}, err
	}
	p := GraphalyticsParams{Name: name, Props: props}
	source := func(key string) (graph.NodeID, error) {
		v, err := strconv.ParseInt(props[key], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("datasets: %s %s: %w", name, key, err)
		}
		i, ok := denseID(ids, v)
		if !ok {
			return 0, fmt.Errorf("datasets: %s %s %d is not a vertex", name, key, v)
		}
		return i, nil
	}
	var e [6]error
	p.Directed, e[0] = strconv.ParseBool(props["directed"])
	p.BFSSource, e[1] = source("bfs.source-vertex")
	if _, ok := props["sssp.source-vertex"]; ok {
		p.SSSPSource, e[2] = source("sssp.source-vertex")
		p.HasSSSP = e[2] == nil
	}
	p.PRIterations, e[3] = strconv.Atoi(props["pr.num-iterations"])
	p.PRDamping, e[4] = strconv.ParseFloat(props["pr.damping-factor"], 64)
	p.CDLPIterations, e[5] = strconv.Atoi(props["cdlp.max-iterations"])
	for _, err := range e {
		if err != nil {
			return GraphalyticsParams{}, fmt.Errorf("datasets: %s parameters: %w", name, err)
		}
	}
	return p, nil
}

// ReferenceOutput is the Graphalytics reference output of one algorithm on one
// dataset, in dense-id order: Ints for BFS, WCC and CDLP, Floats for PR,
// LCC and SSSP (an SSSP "infinity" is +Inf).
//
// A ReferenceOutput is immutable once returned and safe for concurrent reads.
type ReferenceOutput struct {
	Alg    string
	Ints   []int64
	Floats []float64
}

// Reference reads the reference output of alg for the Graphalytics dataset
// name, which must be on disk. Every vertex of the dataset must be listed
// exactly once; a malformed file wraps ErrMismatch.
func Reference(name, alg string) (_ *ReferenceOutput, err error) {
	dir, err := graphalyticsDir(name)
	if err != nil {
		return nil, err
	}
	ids, err := shapegen.ReadGraphalyticsVertices(dir, name)
	if err != nil {
		return nil, err
	}
	rc, err := shapegen.LoadGraphalyticsReference(name, alg, "")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rc.Close()) }()
	ref := &ReferenceOutput{Alg: alg}
	isInt := alg == AlgoBFS || alg == AlgoWCC || alg == AlgoCDLP
	if isInt {
		ref.Ints = make([]int64, len(ids))
	} else {
		ref.Floats = make([]float64, len(ids))
	}
	seen := make([]bool, len(ids))
	n := 0
	sc := bufio.NewScanner(rc)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, " ")
		if !ok {
			return nil, fmt.Errorf("%w: %s-%s: malformed line %q", ErrMismatch, name, alg, line)
		}
		id, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: %s-%s: vertex %q: %w", ErrMismatch, name, alg, k, err)
		}
		i, known := denseID(ids, id)
		switch {
		case !known:
			return nil, fmt.Errorf("%w: %s-%s: vertex %d is not in the dataset", ErrMismatch, name, alg, id)
		case seen[i]:
			return nil, fmt.Errorf("%w: %s-%s: vertex %d listed twice", ErrMismatch, name, alg, id)
		}
		v = strings.TrimSpace(v)
		if isInt {
			ref.Ints[i], err = strconv.ParseInt(v, 10, 64)
		} else if v == "infinity" {
			ref.Floats[i] = math.Inf(1)
		} else {
			ref.Floats[i], err = strconv.ParseFloat(v, 64)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %s-%s: vertex %d value %q: %w", ErrMismatch, name, alg, id, v, err)
		}
		seen[i] = true
		n++
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if n != len(ids) {
		return nil, fmt.Errorf("%w: %s-%s: %d of %d vertices listed", ErrMismatch, name, alg, n, len(ids))
	}
	return ref, nil
}

// ExactMatch is the specification's exact match: got[i] == want[i] for every
// dense id i. The error wraps ErrMismatch and names the first differing id.
func ExactMatch(got, want []int64) error {
	if len(got) != len(want) {
		return fmt.Errorf("%w: %d values, reference has %d", ErrMismatch, len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			return fmt.Errorf("%w: dense id %d: %d, reference %d", ErrMismatch, i, got[i], want[i])
		}
	}
	return nil
}

// EquivalenceMatch is the specification's equivalence match: a bijection
// between the labels of got and those of want (partition equality).
func EquivalenceMatch(got, want []int64) error {
	if len(got) != len(want) {
		return fmt.Errorf("%w: %d values, reference has %d", ErrMismatch, len(got), len(want))
	}
	fwd, back := map[int64]int64{}, map[int64]int64{}
	for i := range want {
		if w, ok := fwd[got[i]]; ok && w != want[i] {
			return fmt.Errorf("%w: dense id %d: label %d maps to reference %d and %d", ErrMismatch, i, got[i], w, want[i])
		}
		if g, ok := back[want[i]]; ok && g != got[i] {
			return fmt.Errorf("%w: dense id %d: reference label %d maps to %d and %d", ErrMismatch, i, want[i], g, got[i])
		}
		fwd[got[i]], back[want[i]] = want[i], got[i]
	}
	return nil
}

// EpsilonMatch is the specification's epsilon match, |r − s| ≤ Epsilon·|r|
// for reference r and result s (two equal infinities match; NaN never
// does). It returns the largest relative error seen.
func EpsilonMatch(got, want []float64) (float64, error) {
	if len(got) != len(want) {
		return 0, fmt.Errorf("%w: %d values, reference has %d", ErrMismatch, len(got), len(want))
	}
	var worst float64
	for i, r := range want {
		s := got[i]
		if math.IsInf(r, 0) || math.IsInf(s, 0) {
			if r == s {
				continue
			}
			return worst, fmt.Errorf("%w: dense id %d: %v, reference %v", ErrMismatch, i, s, r)
		}
		diff := math.Abs(r - s)
		if !(diff <= Epsilon*math.Abs(r)) { // NaN fails too
			return worst, fmt.Errorf("%w: dense id %d: %.17g, reference %.17g (relative tolerance %g)", ErrMismatch, i, s, r, Epsilon)
		}
		if r != 0 {
			worst = max(worst, diff/math.Abs(r))
		}
	}
	return worst, nil
}

// SSSPDistances converts search.DijkstraInto's output to the specification's
// SSSP output: dist[i] where found[i], else +Inf.
func SSSPDistances(dist []float64, found []bool) []float64 {
	out := make([]float64, len(dist))
	for i := range out {
		out[i] = math.Inf(1)
		if found[i] {
			out[i] = dist[i]
		}
	}
	return out
}

// ComponentLabels converts search.WCC's component slice to n labels in
// dense-id order: an isolated vertex (component -1, or beyond the slice) is
// its own component, labelled -(i+1) so it matches no other label.
func ComponentLabels(comp []int, n int) []int64 {
	out := make([]int64, n)
	for i := range out {
		out[i] = -int64(i) - 1
		if i < len(comp) && comp[i] >= 0 {
			out[i] = int64(comp[i])
		}
	}
	return out
}

// CDLPLabels converts community.LabelPropagationLabels' dense labels to
// vertex-id labels, as the specification states them: vertex i's label is
// the vertex id of its label node; a vertex with no arc keeps its own id.
func CDLPLabels(labels []int, a *ArcSet) []int64 {
	out := make([]int64, a.N)
	for i := range out {
		out[i] = a.ID(graph.NodeID(i))
		if i < len(labels) && labels[i] >= 0 {
			out[i] = a.ID(graph.NodeID(labels[i]))
		}
	}
	return out
}

// PageRankOptions returns p's PageRank parameters in the fixed-iteration form
// of centrality.PageRank: MaxIterations = pr.num-iterations and the smallest
// positive tolerance, so the run stops on the iteration count alone. It
// refuses (ErrUnsupported) a dataset with an isolated vertex: Graphalytics
// ranks every vertex, centrality.PageRank ranks only nodes with an arc.
func PageRankOptions(p *GraphalyticsParams, a *ArcSet) (centrality.PageRankOptions, error) {
	if live := countTrue(liveMask(a)); live != a.N {
		return centrality.PageRankOptions{}, fmt.Errorf("%w: %s has %d isolated vertices; centrality.PageRank ranks live nodes only", ErrUnsupported, p.Name, a.N-live)
	}
	return centrality.PageRankOptions{Damping: p.PRDamping, MaxIterations: p.PRIterations, Tolerance: math.SmallestNonzeroFloat64}, nil
}

// CDLPOptions returns p's CDLP parameters for community.LabelPropagation
// run synchronously over the symmetric CSR (Graphalytics CDLP, §2.3.4). It
// refuses (ErrUnsupported) a directed dataset with a self-loop: the
// symmetric projection counts it once, the specification twice.
func CDLPOptions(p *GraphalyticsParams, a *ArcSet) (community.LabelPropagationOptions, error) {
	if a.Directed && slices.ContainsFunc(a.loops(), func(b bool) bool { return b }) {
		return community.LabelPropagationOptions{}, fmt.Errorf("%w: directed dataset %s has a self-loop", ErrUnsupported, p.Name)
	}
	return community.LabelPropagationOptions{MaxIterations: p.CDLPIterations, Mode: community.LabelPropagationSynchronous}, nil
}

// LCCValues returns LCC(v) = 2·T(v)/(d(d−1)) (0 when d ≤ 1) from the
// per-node triangle counts tri of search.CountTriangles over sym, the
// symmetric CSR of a, d being v's degree in sym. It refuses
// (ErrUnsupported) a directed or non-simple dataset: CountTriangles counts
// the undirected definition only.
func LCCValues(a *ArcSet, sym *csr.CSR[float64], tri []int64) ([]float64, error) {
	if a.Directed || !a.simple() {
		return nil, fmt.Errorf("%w: LCC is compared on undirected simple datasets only (directed=%t)", ErrUnsupported, a.Directed)
	}
	verts := sym.VerticesSlice()
	out := make([]float64, a.N)
	for v := range out {
		if v+1 >= len(verts) {
			break
		}
		deg := float64(verts[v+1] - verts[v])
		if deg > 1 && v < len(tri) {
			out[v] = 2 * float64(tri[v]) / (deg * (deg - 1))
		}
	}
	return out, nil
}

// liveMask marks the nodes of a with an incident arc.
func liveMask(a *ArcSet) []bool {
	live := make([]bool, a.N)
	for k := range a.Src {
		live[a.Src[k]], live[a.Dst[k]] = true, true
	}
	return live
}

// loops reports, per arc, whether it is a self-loop.
func (a *ArcSet) loops() []bool {
	out := make([]bool, a.Len())
	for k := range out {
		out[k] = a.Src[k] == a.Dst[k]
	}
	return out
}

// simple reports no self-loop and no repeated edge (an undirected edge
// compared without orientation).
func (a *ArcSet) simple() bool {
	type pair struct{ u, v graph.NodeID }
	ps := make([]pair, a.Len())
	for k := range ps {
		u, v := a.Src[k], a.Dst[k]
		if u == v {
			return false
		}
		if !a.Directed && u > v {
			u, v = v, u
		}
		ps[k] = pair{u, v}
	}
	slices.SortFunc(ps, func(x, y pair) int { return cmp.Or(cmp.Compare(x.u, y.u), cmp.Compare(x.v, y.v)) })
	for k := 1; k < len(ps); k++ {
		if ps[k] == ps[k-1] {
			return false
		}
	}
	return true
}
