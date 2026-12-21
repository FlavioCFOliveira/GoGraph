package datasets

import (
	"errors"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// Subsample returns the subgraph of a induced by at most budget nodes,
// grown by breadth-first search over a's arcs in both directions from a root
// drawn from env.Rand() (the analogue of Lucene LineFileDocs' random start).
// When the root's component holds fewer than budget nodes, the search
// continues from the next unvisited node in dense-id order, wrapping around,
// so exactly min(budget, N) nodes are taken. The kept nodes keep their
// relative order (dense id i < j stays before j), IDs maps them to a's
// dataset ids, and every arc between two kept nodes is kept, in a's order.
// budget must be positive. Call it on the test goroutine.
func Subsample(env *testfw.Env, a *ArcSet, budget int) (*ArcSet, error) {
	if budget <= 0 {
		return nil, errors.New("datasets: Subsample budget must be positive")
	}
	n := a.N
	budget = min(budget, n)
	// Undirected adjacency in CSR form: offsets, then neighbours.
	off := make([]int, n+1)
	for k := range a.Src {
		off[a.Src[k]+1]++
		off[a.Dst[k]+1]++
	}
	for i := range n {
		off[i+1] += off[i]
	}
	adj := make([]graph.NodeID, off[n])
	next := slices.Clone(off[:n])
	for k := range a.Src {
		s, d := a.Src[k], a.Dst[k]
		adj[next[s]], next[s] = d, next[s]+1
		adj[next[d]], next[d] = s, next[d]+1
	}
	kept := make([]bool, n)
	taken := 0
	queue := make([]graph.NodeID, 0, budget)
	start := 0
	if n > 0 {
		start = env.Rand().IntN(n)
	}
	for i := 0; i < n && taken < budget; i++ {
		root := nodeID((start + i) % n)
		if kept[root] {
			continue
		}
		kept[root] = true
		taken++
		queue = append(queue[:0], root)
		for h := 0; h < len(queue) && taken < budget; h++ {
			u := queue[h]
			for _, v := range adj[off[u]:off[u+1]] {
				if taken == budget {
					break
				}
				if !kept[v] {
					kept[v] = true
					taken++
					queue = append(queue, v)
				}
			}
		}
	}
	dense := make([]graph.NodeID, n)
	out := &ArcSet{Directed: a.Directed, Weighted: a.Weighted, IDs: make([]int64, 0, taken)}
	for i := range n {
		if kept[i] {
			dense[i] = nodeID(out.N)
			out.IDs = append(out.IDs, a.ID(nodeID(i)))
			out.N++
		}
	}
	for k := range a.Src {
		if s, d := a.Src[k], a.Dst[k]; kept[s] && kept[d] {
			out.Src, out.Dst, out.W = append(out.Src, dense[s]), append(out.Dst, dense[d]), append(out.W, a.W[k])
		}
	}
	return out, nil
}
