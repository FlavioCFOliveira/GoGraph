package paths

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// bodyFixture returns the rmat fixture of n nodes the body benchmarks run on,
// and the query from its first live node.
func bodyFixture(b *testing.B, n int) (*csrfix.Graph, csrfix.Query) {
	b.Helper()
	g, err := csrfix.Generate(csrfix.Spec{Name: "rmat", Gen: csrfix.GenRMAT, Nodes: n, Degree: 8, Seed: 20261207})
	if err != nil {
		b.Fatal(err)
	}
	return g, csrfix.Query{Src: g.Live[0]}
}

// timedKernel runs k's Prepare, Run and Verify work as the adapter does, and
// times Run alone with two clock readings around it, as the engine times Do
// (per-iteration StopTimer/StartTimer would stop the world at every
// iteration). It reports "timed-ns/op", the mean of those readings.
func timedKernel(b *testing.B, k csrfix.Kernel, g *csrfix.Graph, q csrfix.Query) {
	b.Helper()
	ctx := context.Background()
	var timed time.Duration
	for b.Loop() {
		if k.Prepare != nil {
			if err := k.Prepare(ctx, g, q); err != nil {
				b.Fatal(err)
			}
		}
		t0 := time.Now()
		res, err := k.Run(ctx, g, q)
		timed += time.Since(t0)
		if err != nil {
			b.Fatal(err)
		}
		if k.Count != nil {
			res.Count = k.Count(g, q, res) // Verify's work, unmeasured
		}
		if k.Digest != nil {
			_ = k.Digest(g, q, res) // Verify's work, unmeasured; its value is checked by the scripts
		}
	}
	b.ReportMetric(float64(timed.Nanoseconds())/float64(b.N), "timed-ns/op")
}

// BenchmarkBFSBody (rmp #3277 F5, #3285) compares what one measured BFS
// execution runs with the bare kernel: "bare" is search.BFSCtx with a visitor
// that only counts, the least a caller of the visitor API can do; "body" is
// the BFS kernel's Run, with its Prepare and Digest outside the timer as the
// adapter runs them in Setup and Verify. Compare with benchstat: body must
// match bare within noise.
func BenchmarkBFSBody(b *testing.B) {
	for _, n := range []int{256, 16384} {
		g, q := bodyFixture(b, n)
		name := map[int]string{256: "n=256", 16384: "n=16384"}[n]
		b.Run(name+"/bare", func(b *testing.B) {
			ctx := context.Background()
			var count int64
			visit := func(graph.NodeID, int) bool {
				count++
				return true
			}
			var timed time.Duration
			for b.Loop() {
				count = 0
				t0 := time.Now()
				err := search.BFSCtx(ctx, g.C, q.Src, visit)
				timed += time.Since(t0)
				if err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(timed.Nanoseconds())/float64(b.N), "timed-ns/op")
		})
		b.Run(name+"/body", func(b *testing.B) {
			k, err := bfsKernel(false)(perf.Params{})
			if err != nil {
				b.Fatal(err)
			}
			timedKernel(b, k, g, q)
		})
	}
}

// BenchmarkDijkstraBody (rmp #3285) compares what one measured Dijkstra
// execution runs with the bare kernel: "bare" is search.DijkstraInto into
// buffers sized outside the timer; "body" is the Dijkstra kernel's Run, with
// its Prepare, Count and Digest outside the timer as the adapter runs them in
// Setup and Verify. Before #3285 the body also scanned found for the count
// inside the timer. Compare with benchstat: body must match bare within noise.
func BenchmarkDijkstraBody(b *testing.B) {
	for _, n := range []int{256, 16384} {
		g, q := bodyFixture(b, n)
		name := map[int]string{256: "n=256", 16384: "n=16384"}[n]
		b.Run(name+"/bare", func(b *testing.B) {
			ctx := context.Background()
			dist, parent, found := make([]float64, g.N), make([]graph.NodeID, g.N), make([]bool, g.N)
			var timed time.Duration
			for b.Loop() {
				t0 := time.Now()
				err := search.DijkstraInto(ctx, g.C, q.Src, dist, parent, found)
				timed += time.Since(t0)
				if err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(timed.Nanoseconds())/float64(b.N), "timed-ns/op")
		})
		b.Run(name+"/body", func(b *testing.B) {
			k, err := sssKernel(false)(perf.Params{})
			if err != nil {
				b.Fatal(err)
			}
			timedKernel(b, k, g, q)
		})
	}
}
