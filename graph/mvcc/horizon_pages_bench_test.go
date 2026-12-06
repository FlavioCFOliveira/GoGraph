package mvcc

// horizon_pages_bench_test.go — the read-path cost of the lazily paged horizon
// (rmp #3168) at the concurrency levels the module publishes.
//
// Layer: short (bench; skipped unless -bench is set).

import (
	"fmt"
	"runtime"
	"testing"
)

// BenchmarkHorizonEnterLeaveParallel measures one reader registration and
// release — what every snapshot read pays — with 1 to 1024 goroutines doing it
// at once on one Horizon.
func BenchmarkHorizonEnterLeaveParallel(b *testing.B) {
	for _, goroutines := range []int{1, 8, 64, 256, 1024} {
		b.Run(fmt.Sprintf("goroutines=%d", goroutines), func(b *testing.B) {
			var h Horizon
			procs := runtime.GOMAXPROCS(0)
			b.SetParallelism(max(1, (goroutines+procs-1)/procs))
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				for ts := uint64(1); pb.Next(); ts++ {
					h.Leave(h.Enter(ts))
				}
			})
		})
	}
}
