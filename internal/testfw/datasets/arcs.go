package datasets

import (
	"context"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// ArcSet is a dataset as dense-id arcs: node ids 0..N-1, and arc k from Src[k]
// to Dst[k] with weight W[k] (1 for an unweighted dataset). An undirected
// dataset stores each edge once, in its source orientation; undirected
// kernels read the CSR's symmetric projection (csr.CSR.BuildSymmetric).
//
// IDs maps dense id i to the dataset's own vertex id IDs[i] (Graphalytics and
// SNAP vertex ids, ascending, so the mapping preserves their order; the
// engine's node ids for generators that intern keys; store node ids for
// Portal BASE); nil means the dense ids are the dataset's ids.
//
// An ArcSet is immutable once returned and safe for concurrent reads; its
// slices must not be modified.
type ArcSet struct {
	N        int
	Src, Dst []graph.NodeID
	W        []float64
	IDs      []int64
	Directed bool
	Weighted bool
}

// Len returns the number of arcs.
func (a *ArcSet) Len() int { return len(a.Src) }

// ID returns the dataset's vertex id of dense id i.
func (a *ArcSet) ID(i graph.NodeID) int64 {
	if a.IDs == nil {
		return int64(i) //nolint:gosec // G115: i < N, an int
	}
	return a.IDs[i]
}

// CSR builds the directed CSR of a over node ids [0, N): runs grouped by
// source in ascending id order and ordered within a source by
// csr.OrderRuns, weights parallel to the edges; Order is the number of
// nodes with an incident arc. It fails on an arc outside [0, N) or columns
// of unequal length.
func (a *ArcSet) CSR() (*csr.CSR[float64], error) {
	n, m := a.N, len(a.Src)
	if len(a.Dst) != m || len(a.W) != m || n < 0 {
		return nil, fmt.Errorf("datasets: arcs: N=%d, %d sources, %d destinations, %d weights", n, m, len(a.Dst), len(a.W))
	}
	vertices := make([]uint64, n+1)
	live := make([]bool, n)
	for k := range m {
		s, d := a.Src[k], a.Dst[k]
		if uint64(s) >= uint64(n) || uint64(d) >= uint64(n) {
			return nil, fmt.Errorf("datasets: arc %d→%d outside [0, %d)", s, d, n)
		}
		vertices[s+1]++
		live[s], live[d] = true, true
	}
	for i := range n {
		vertices[i+1] += vertices[i]
	}
	next := slices.Clone(vertices[:n])
	edges := make([]graph.NodeID, m)
	weights := make([]float64, m)
	for k := range m {
		p := next[a.Src[k]]
		next[a.Src[k]]++
		edges[p], weights[p] = a.Dst[k], a.W[k]
	}
	csr.OrderRuns(vertices, edges, weights, nil)
	return assemble(vertices, edges, weights, countTrue(live))
}

// assemble builds a CSR from final arrays and validates it.
func assemble(vertices []uint64, edges []graph.NodeID, weights []float64, order int) (*csr.CSR[float64], error) {
	c := csr.FromArrays(vertices, edges, weights, uint64(order), uint64(len(edges))) //nolint:gosec // G115: counts are non-negative
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("datasets: %w", err)
	}
	return c, nil
}

func countTrue(b []bool) int {
	n := 0
	for _, v := range b {
		if v {
			n++
		}
	}
	return n
}

// Arcs loads the dataset named name as dense-id arcs, after the
// availability check of GOGRAPH_TEST_DATASETS (offline: an error wrapping
// ErrNotCached when it is not on disk; fetch: download first). Portal BASE
// rows build their store under env.TempDir(), which env removes at test end.
// Every call loads the dataset anew; use CSR for the cached CSR.
func Arcs(ctx context.Context, env *testfw.Env, name string) (*ArcSet, error) {
	d, err := lookup(name)
	if err != nil {
		return nil, err
	}
	mode, err := currentMode()
	if err != nil {
		return nil, err
	}
	if err := ensure(ctx, &d, mode); err != nil {
		return nil, err
	}
	return load(ctx, env, &d)
}

// load reads an available dataset.
func load(ctx context.Context, env *testfw.Env, d *Dataset) (*ArcSet, error) {
	var (
		a   *ArcSet
		err error
	)
	switch d.Source {
	case SourceGraphalytics:
		a, err = loadGraphalytics(d)
	case SourceSNAP:
		a, err = loadSNAP(ctx, d)
	case SourceCSRFix:
		a, err = loadCSRFix(d)
	case SourceRMAT:
		a, err = loadRMAT(d)
	case SourceDIMACS9:
		a, err = loadDIMACS9(ctx, d)
	case SourceSNB:
		a, err = loadSNB(d)
	case SourceLDBC:
		a, err = loadLDBC(ctx, d)
	case SourcePortalBase:
		a, err = loadPortalBase(ctx, env, d)
	default:
		err = fmt.Errorf("datasets: dataset %s has no loader for source %q", d.Name, d.Source)
	}
	if err != nil {
		return nil, fmt.Errorf("datasets: load %s: %w", d.Name, err)
	}
	if d.Nodes > 0 && int64(a.N) != d.Nodes || d.Edges > 0 && int64(a.Len()) != d.Edges {
		return nil, fmt.Errorf("datasets: load %s: %d nodes and %d arcs, catalogue states %d and %d", d.Name, a.N, a.Len(), d.Nodes, d.Edges)
	}
	if !d.flagsAtLoad && (a.Directed != d.Directed || a.Weighted != d.Weighted) {
		return nil, fmt.Errorf("datasets: load %s: directed=%t weighted=%t, catalogue states %t and %t", d.Name, a.Directed, a.Weighted, d.Directed, d.Weighted)
	}
	return a, nil
}

// arcsFromSparse turns a CSR over a sparse node-id space (ids interned by
// graph.Mapper, spread over its shards) into dense arcs: the nodes with an
// incident arc, in ascending id order, become 0..N-1, and IDs keeps their
// original ids. w converts a weight; a CSR without weights gives weight 1.
func arcsFromSparse[W any](c *csr.CSR[W], w func(W) float64, directed, weighted bool) *ArcSet {
	live := c.LiveMask()
	vertices, edges, weights := c.VerticesSlice(), c.EdgesSlice(), c.WeightsSlice()
	dense := make([]graph.NodeID, len(live))
	a := &ArcSet{Directed: directed, Weighted: weighted, Src: make([]graph.NodeID, 0, len(edges)),
		Dst: make([]graph.NodeID, 0, len(edges)), W: make([]float64, 0, len(edges))}
	for id, ok := range live {
		if ok {
			dense[id] = nodeID(a.N)
			a.IDs = append(a.IDs, int64(id))
			a.N++
		}
	}
	for s := 0; s+1 < len(vertices); s++ {
		for k := vertices[s]; k < vertices[s+1]; k++ {
			wt := 1.0
			if weights != nil {
				wt = w(weights[k])
			}
			a.Src, a.Dst, a.W = append(a.Src, dense[s]), append(a.Dst, dense[edges[k]]), append(a.W, wt)
		}
	}
	return a
}

// nodeID converts a dense index, which is below ArcSet.N, to a node id.
func nodeID(i int) graph.NodeID { return graph.NodeID(i) } //nolint:gosec // G115: callers pass 0 <= i < N
