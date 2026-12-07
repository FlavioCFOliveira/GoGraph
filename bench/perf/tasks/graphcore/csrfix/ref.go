package csrfix

import (
	"container/heap"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// Adj is a reference adjacency built from arc lists by its own counting sort,
// independently of graph/csr, so references never share code with the
// kernels they verify. Arcs keep the input order within a source.
//
// An Adj is immutable after NewAdj and safe for concurrent reads.
type Adj struct {
	N   int
	Off []int
	To  []int
	W   []float64
}

// NewAdj builds the adjacency of the arcs src→dst over [0, n). With
// undirected set, every non-loop arc also yields its mirror and a loop is kept
// once, as csr.CSR.BuildSymmetric defines the projection.
func NewAdj(n int, src, dst []graph.NodeID, w []float64, undirected bool) *Adj {
	a := &Adj{N: n, Off: make([]int, n+1)}
	for i := range src {
		a.Off[src[i]+1]++
		if undirected && src[i] != dst[i] {
			a.Off[dst[i]+1]++
		}
	}
	for i := range n {
		a.Off[i+1] += a.Off[i]
	}
	a.To = make([]int, a.Off[n])
	a.W = make([]float64, a.Off[n])
	pos := make([]int, n)
	copy(pos, a.Off[:n])
	put := func(s, d int, wt float64) {
		a.To[pos[s]], a.W[pos[s]] = d, wt
		pos[s]++
	}
	for i := range src {
		s, d := int(src[i]), int(dst[i]) //nolint:gosec // G115: ids in [0, n)
		put(s, d, w[i])
		if undirected && s != d {
			put(d, s, w[i])
		}
	}
	return a
}

// Reverse returns the transposed adjacency.
func (a *Adj) Reverse() *Adj {
	src := make([]graph.NodeID, 0, len(a.To))
	dst := make([]graph.NodeID, 0, len(a.To))
	for u := range a.N {
		for k := a.Off[u]; k < a.Off[u+1]; k++ {
			src = append(src, graph.NodeID(a.To[k])) //nolint:gosec // G115: ids >= 0
			dst = append(dst, graph.NodeID(u))
		}
	}
	return NewAdj(a.N, src, dst, slices64(a), false)
}

func slices64(a *Adj) []float64 {
	out := make([]float64, 0, len(a.W))
	for u := range a.N {
		out = append(out, a.W[a.Off[u]:a.Off[u+1]]...)
	}
	return out
}

// RefAdj returns the fixture's directed reference adjacency, built once.
func (g *Graph) RefAdj() *Adj {
	a, _ := MemoOf(g, "csrfix/refadj", func() (*Adj, error) { return NewAdj(g.N, g.Src, g.Dst, g.W, false), nil }) // cannot fail
	return a
}

// RefSym returns the fixture's undirected reference adjacency, built once.
func (g *Graph) RefSym() *Adj {
	a, _ := MemoOf(g, "csrfix/refsym", func() (*Adj, error) { return NewAdj(g.N, g.Src, g.Dst, g.W, true), nil }) // cannot fail
	return a
}

// BFSDepths returns the hop distance from src to every node (-1: unreached)
// by a FIFO breadth-first search.
func (a *Adj) BFSDepths(src graph.NodeID) []int32 {
	d := make([]int32, a.N)
	for i := range d {
		d[i] = -1
	}
	d[src] = 0
	q := []int{Int(src)}
	for h := 0; h < len(q); h++ {
		u := q[h]
		for k := a.Off[u]; k < a.Off[u+1]; k++ {
			if v := a.To[k]; d[v] < 0 {
				d[v] = d[u] + 1
				q = append(q, v)
			}
		}
	}
	return d
}

// DepthDigest is the digest of a depth vector, order-dependent over node ids,
// seeded with src.
func DepthDigest(src graph.NodeID, d []int32) uint64 {
	h := Fold(0, uint64(src))
	for i, x := range d {
		h = Fold(h, uint64(i)<<32|uint64(uint32(x))) //nolint:gosec // G115: bit pattern
	}
	return h
}

// heapItem is a binary-heap entry of Dijkstra.
type heapItem struct {
	v int
	d float64
}

type minHeap []heapItem

func (h minHeap) Len() int           { return len(h) }
func (h minHeap) Less(i, j int) bool { return h[i].d < h[j].d }
func (h minHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *minHeap) Push(x any)        { *h = append(*h, x.(heapItem)) } //nolint:forcetypeassert // only heapItem is pushed
func (h *minHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// Dijkstra returns the shortest distances from src (+Inf: unreached) with a
// binary-heap Dijkstra; weights must be non-negative.
func (a *Adj) Dijkstra(src graph.NodeID) []float64 {
	d := make([]float64, a.N)
	for i := range d {
		d[i] = math.Inf(1)
	}
	d[src] = 0
	h := &minHeap{{v: Int(src)}}
	for h.Len() > 0 {
		it := heap.Pop(h).(heapItem) //nolint:forcetypeassert // only heapItem is pushed
		if it.d > d[it.v] {
			continue
		}
		for k := a.Off[it.v]; k < a.Off[it.v+1]; k++ {
			if nd := it.d + a.W[k]; nd < d[a.To[k]] {
				d[a.To[k]] = nd
				heap.Push(h, heapItem{v: a.To[k], d: nd})
			}
		}
	}
	return d
}

// DistDigest is the digest of a distance vector (+Inf: unreached),
// seeded with src.
func DistDigest(src graph.NodeID, d []float64) uint64 {
	h := Fold(0, uint64(src))
	for i, x := range d {
		if math.IsInf(x, 1) {
			h = Fold(h, uint64(i)<<1)
			continue
		}
		h = Fold(Fold(h, uint64(i)<<1|1), math.Float64bits(x+0)) // +0 folds -0 into +0
	}
	return h
}

// Components returns, for every node, the smallest node id of its weakly
// connected component, by BFS over the undirected adjacency, and the number
// of components among nodes with mark[v] (all nodes when mark is nil).
func (a *Adj) Components(mark []bool) ([]int, int) {
	rep := make([]int, a.N)
	for i := range rep {
		rep[i] = -1
	}
	k := 0
	for s := range a.N {
		if rep[s] >= 0 {
			continue
		}
		if len(mark) == 0 || mark[s] {
			k++
		}
		rep[s] = s
		q := []int{s}
		for h := 0; h < len(q); h++ {
			u := q[h]
			for e := a.Off[u]; e < a.Off[u+1]; e++ {
				if v := a.To[e]; rep[v] < 0 {
					rep[v] = s
					q = append(q, v)
				}
			}
		}
	}
	return rep, k
}

// LiveMask returns the fixture's live nodes as a mask.
func (g *Graph) LiveMask() []bool {
	m := make([]bool, g.N)
	for _, v := range g.Live {
		m[v] = true
	}
	return m
}

// PartitionDigest hashes a partition given as one representative per node
// (the smallest member), over the nodes with mark[v].
func PartitionDigest(rep []int, mark []bool) uint64 {
	var h uint64
	for v, r := range rep {
		if mark[v] {
			h = Fold(h, uint64(v)<<32|uint64(r)) //nolint:gosec // G115: ids >= 0
		}
	}
	return h
}

// Canonical relabels labels (one per node; any value marks a class) to the
// smallest node id of each class, over the nodes with mark[v]; other nodes
// map to -1.
func Canonical(labels []int, mark []bool) []int {
	first := make(map[int]int)
	out := make([]int, len(labels))
	for v, l := range labels {
		if !mark[v] {
			out[v] = -1
			continue
		}
		r, ok := first[l]
		if !ok {
			r = v
			first[l] = v
		}
		out[v] = r
	}
	return out
}
