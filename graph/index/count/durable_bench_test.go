package count_test

import (
	"context"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
)

// countBenchRig returns a rig whose hot counter holds n published deltas
// spread over its 8 stripes, all at or below the visible frontier.
func countBenchRig(b *testing.B, n int) (*rig, count.Key, uint64) {
	b.Helper()
	r := newRig(b)
	hot := count.EdgesKey(11)
	for i := range n {
		ts := r.clock.NextCommitTS()
		r.apply(b, i%8, ts, hot, 1)
		r.clock.PublishCommitTS(ts)
	}
	return r, hot, r.clock.ReadTS()
}

// BenchmarkCountsCount measures one lock-free read of a hot counter: the
// per-read cost of the chunk reclaimer's pin (task 3530).
// The deltas=8 case is dominated by the fixed per-read cost, deltas=800 by
// the sum.
func BenchmarkCountsCount(b *testing.B) {
	for _, n := range []int{8, 800} {
		b.Run("deltas="+strconv.Itoa(n), func(b *testing.B) {
			r, hot, s := countBenchRig(b, n)
			ctx := context.Background()
			b.ReportAllocs()
			for b.Loop() {
				if _, ok, err := r.c.Count(ctx, hot, s, nil); err != nil || !ok {
					b.Fatal(ok, err)
				}
			}
		})
	}
}

// BenchmarkCountsCount_Parallel is BenchmarkCountsCount from every P.
func BenchmarkCountsCount_Parallel(b *testing.B) {
	r, hot, s := countBenchRig(b, 8)
	ctx := context.Background()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, ok, err := r.c.Count(ctx, hot, s, nil); err != nil || !ok {
				b.Error(ok, err)
				return
			}
		}
	})
}
