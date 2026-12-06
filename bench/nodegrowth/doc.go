// Package nodegrowth is the committed instrument for the resident-memory peak
// of a monotonic node load into an in-memory
// [github.com/FlavioCFOliveira/GoGraph/graph/lpg.Graph] (rmp #2407).
//
// # What it measures
//
// BenchmarkNodeGrowthPeak, in the test files, loads N nodes into a fresh
// lpg.Graph[string, float64]. Node i has the key "__cx_<hex i>", the label
// "P1", and the property sid = "p%08d". The benchmark reports, per size:
//
//   - peak/steady: the peak resident estimate during the load divided by the
//     settled resident estimate after it. This is the headline metric.
//   - peak-MiB and steady-MiB: the two terms of that ratio.
//   - live-MiB: the growth in HeapAlloc across the load, both readings taken
//     after two forced collections.
//
// The resident estimate is /memory/classes/total:bytes minus
// /memory/classes/heap/released:bytes from [runtime/metrics]: everything the
// runtime has mapped, minus what it has returned to the OS. Reading it does
// not allocate and does not stop the world.
//
// # Sampling method
//
//   - Peak: the estimate is sampled every 5,000 inserted nodes; peak is the
//     largest sample.
//   - Steady: after the load, two [runtime.GC] calls and one
//     [runtime/debug.FreeOSMemory] call, then one more reading.
//
// Each iteration builds a new graph. Between iterations the previous graph is
// closed and the heap is collected and returned to the OS, with the timer
// stopped. When b.N > 1 the reported metrics come from the iteration with the
// largest ratio. The reference figures were measured with one process per
// size per run and -benchtime=1x, so that every load starts from a fresh
// runtime.
//
// # Sizes and test layers
//
// The sizes are 250,000, 1,000,000 and 4,000,000 nodes. A benchmark never runs
// under a plain go test ./..., so the short layer loads none of them. The
// 1,000,000- and 4,000,000-node sizes also require the soak layer
// (-tags=soak or SOAK_FULL=1); without it, -bench runs only the 250,000-node
// size. The 4,000,000-node size peaks at about 1.8 GiB resident.
//
// The graph is in memory only: the benchmark creates no data files.
//
// # Reproducing the reference table
//
// The table in docs/benchmarks/node-growth-peak-2026-11-23.md (default
// runtime settings: GOGC=100, no GOMEMLIMIT) is reproduced by one process per
// size and run:
//
//	for n in 250000 1000000 4000000; do for r in 1 2; do
//	  SOAK_FULL=1 go test -run='^$' -bench="BenchmarkNodeGrowthPeak/n=${n}\$" \
//	    -benchtime=1x -count=1 ./bench/nodegrowth/
//	done; done
//
// The measured figures are specific to the platform and Go release they were
// taken on (darwin/arm64, go1.27); the benchmark measures, it does not assert.
package nodegrowth
