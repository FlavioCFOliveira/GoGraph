package search

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestBellmanFordSLFNoFalseNegativeCycle is the regression test of rmp #3634:
// SLF ordering queues a node more than V times on graphs without a negative
// cycle, which the per-node queue counter reported as ErrNegativeCycle. Every
// row runs through BellmanFord, BellmanFordCtx, BellmanFordInto and
// BellmanFordSource, source 0. Rows with want == nil expect ErrNegativeCycle.
func TestBellmanFordSLFNoFalseNegativeCycle(t *testing.T) {
	_ = testfw.Begin(t)
	tests := []struct {
		name string
		n    int
		arcs string // "u>v:w,..."
		want []int64
	}{
		{
			// Minimal counterexample (rmp #3634 comment 6467): node 1 is
			// improved along 6 simple paths, SLF queueing it 6 times.
			name: "five-node DAG",
			n:    5,
			arcs: "0>1:0,0>2:0,0>3:0,0>4:0,2>1:-1,3>1:-2,3>2:-2,4>3:-2",
			want: []int64{0, -5, -4, -2, 0},
		},
		{
			// rmp #3634 comment 6463: a node reaches queue count 13 > 12.
			name: "twelve-node graph without negative cycle",
			n:    12,
			arcs: "0>9:-3,9>8:-3,0>4:0,2>11:-2,8>10:-3,10>7:-3,7>3:-3,3>6:-1,1>2:-2,0>3:3,3>1:-1,6>1:-2,1>11:-3,3>11:-3,0>8:-3,0>6:1,5>3:-3,7>5:-3,0>10:-2,9>6:-3,9>5:-1,0>5:3,0>2:3,9>3:-1,9>7:0,11>4:-2,9>4:-3,2>4:3,5>11:3,7>2:-1",
			want: []int64{0, -21, -23, -18, -27, -15, -19, -12, -6, -3, -9, -25},
		},
		{
			// The five-node DAG plus the negative cycle 1>5>1: detection must
			// survive the switch to FIFO order.
			name: "five-node DAG with a negative cycle behind it",
			n:    6,
			arcs: "0>1:0,0>2:0,0>3:0,0>4:0,2>1:-1,3>1:-2,3>2:-2,4>3:-2,1>5:-1,5>1:-1",
		},
		{
			// A negative self-loop on the source: the parent-pointer walk
			// must not take parent[src] == src for the root (it would loop).
			name: "negative self-loop on the source",
			n:    1,
			arcs: "0>0:-1",
		},
	}
	b, err := memtrack.NewBudget(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	acct, err := b.Account("bellman-ford-slf")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := bfSLFBuildCSR(t, tc.n, tc.arcs)
			check := func(fn string, err error, dist func(graph.NodeID) (int64, bool)) {
				t.Helper()
				if tc.want == nil {
					if !errors.Is(err, ErrNegativeCycle) {
						t.Fatalf("%s error = %v, want ErrNegativeCycle", fn, err)
					}
					return
				}
				if err != nil {
					t.Fatalf("%s: %v, want distances %v", fn, err, tc.want)
				}
				for i, w := range tc.want {
					if d, ok := dist(graph.NodeID(i)); !ok || d != w {
						t.Fatalf("%s distance of %d = (%d, %v), want (%d, true)", fn, i, d, ok, w)
					}
				}
			}

			d, err := BellmanFord(c, 0)
			check("BellmanFord", err, func(v graph.NodeID) (int64, bool) { return d.Distance(v) })

			d, err = BellmanFordCtx(ctx, c, 0)
			check("BellmanFordCtx", err, func(v graph.NodeID) (int64, bool) { return d.Distance(v) })

			dist := make([]int64, tc.n)
			parent := make([]graph.NodeID, tc.n)
			found := make([]bool, tc.n)
			err = BellmanFordInto(ctx, c, 0, dist, parent, found)
			check("BellmanFordInto", err, func(v graph.NodeID) (int64, bool) { return dist[v], found[v] })

			sd, err := BellmanFordSource(ctx, NewCSRSource(c, nil), 0, acct)
			check("BellmanFordSource", err, func(v graph.NodeID) (int64, bool) { return sd.Distance(v) })
			if sd != nil {
				sd.Release()
			}
		})
	}
}

// bfSLFBuildCSR builds an n-node CSR from "u>v:w,..." with each node's arcs
// sorted by destination, the order csr.BuildFromAdjList produces.
func bfSLFBuildCSR(t *testing.T, n int, spec string) *csr.CSR[int64] {
	t.Helper()
	type arc struct {
		u, v int
		w    int64
	}
	var arcs []arc
	for f := range strings.SplitSeq(spec, ",") {
		uv, ws, ok1 := strings.Cut(f, ":")
		us, vs, ok2 := strings.Cut(uv, ">")
		u, err1 := strconv.Atoi(us)
		v, err2 := strconv.Atoi(vs)
		w, err3 := strconv.ParseInt(ws, 10, 64)
		if !ok1 || !ok2 || err1 != nil || err2 != nil || err3 != nil || u < 0 || u >= n || v < 0 || v >= n {
			t.Fatalf("bad arc %q", f)
		}
		arcs = append(arcs, arc{u, v, w})
	}
	slices.SortFunc(arcs, func(a, b arc) int { return cmp.Or(cmp.Compare(a.u, b.u), cmp.Compare(a.v, b.v)) })
	verts := make([]uint64, n+1)
	edges := make([]graph.NodeID, len(arcs))
	weights := make([]int64, len(arcs))
	for i, a := range arcs {
		verts[a.u+1]++
		edges[i] = graph.NodeID(a.v)
		weights[i] = a.w
	}
	for i := 1; i <= n; i++ {
		verts[i] += verts[i-1]
	}
	return csr.FromArrays(verts, edges, weights, uint64(n), uint64(len(arcs)))
}
