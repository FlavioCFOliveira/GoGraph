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

// BenchmarkBFSBody (rmp #3277 F5) compares what one measured BFS execution
// runs with the bare kernel: "bare" is search.BFSCtx with the same visit
// callback over a depth slice reset outside the timer; "body" is the BFS
// kernel's Run (its Prepare and Digest run outside the timer, as the adapter
// runs them in Setup and Verify); "old" is the pre-#3277 body, which reset
// the depth slice and digested it inside the measured region. Each reports
// "timed-ns/op": the mean time of the measured call alone, read with two
// clock readings around it, as the engine times Do (per-iteration
// StopTimer/StartTimer would stop the world at every iteration). Compare with
// benchstat: body must match bare within noise.
func BenchmarkBFSBody(b *testing.B) {
	for _, n := range []int{256, 16384} {
		g, err := csrfix.Generate(csrfix.Spec{Name: "rmat", Gen: csrfix.GenRMAT, Nodes: n, Degree: 8, Seed: 20261207})
		if err != nil {
			b.Fatal(err)
		}
		q := csrfix.Query{Src: g.Live[0]}
		ctx := context.Background()
		name := map[int]string{256: "n=256", 16384: "n=16384"}[n]
		b.Run(name+"/bare", func(b *testing.B) {
			depth := make([]int32, g.N)
			var count int64
			visit := func(v graph.NodeID, d int) bool {
				depth[v] = int32(d)
				count++
				return true
			}
			var timed time.Duration
			for b.Loop() {
				for i := range depth {
					depth[i] = -1
				}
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
			var timed time.Duration
			for b.Loop() {
				if err := k.Prepare(ctx, g); err != nil {
					b.Fatal(err)
				}
				t0 := time.Now()
				_, err := k.Run(ctx, g, q)
				timed += time.Since(t0)
				if err != nil {
					b.Fatal(err)
				}
				_ = k.Digest(g, q, perf.Result{}) // Verify's work, unmeasured; its value is checked by the scripts
			}
			b.ReportMetric(float64(timed.Nanoseconds())/float64(b.N), "timed-ns/op")
		})
		b.Run(name+"/old", func(b *testing.B) {
			var depth []int32
			var timed time.Duration
			for b.Loop() {
				t0 := time.Now()
				if len(depth) != g.N {
					depth = make([]int32, g.N)
				}
				for i := range depth {
					depth[i] = -1
				}
				var count int64
				err := search.BFSCtx(ctx, g.C, q.Src, func(v graph.NodeID, d int) bool {
					depth[v] = int32(d)
					count++
					return true
				})
				if err != nil {
					b.Fatal(err)
				}
				_ = csrfix.DepthDigest(q.Src, depth)
				timed += time.Since(t0)
			}
			b.ReportMetric(float64(timed.Nanoseconds())/float64(b.N), "timed-ns/op")
		})
	}
}
