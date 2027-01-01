package adjlist_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// BenchmarkWritePath_BulkBuild measures the write-path cost of building a hub
// of out-degree d. Each AddEdge republishes the shard's slot array under the
// F3.2 copy-on-write rule, so this gates the write-path non-regression /
// mitigation decision (task #1526).
func BenchmarkWritePath_BulkBuild(b *testing.B) {
	for _, d := range []int{16, 256, 4096} {
		b.Run(benchName(d), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				a := adjlist.New[int, int64](adjlist.Config{})
				for k := 1; k <= d; k++ {
					_ = a.AddEdge(0, k, int64(k))
				}
			}
		})
	}
}

// BenchmarkWritePath_ManyShards measures cost when each edge lands in a
// different source shard (spread sources), so the per-op shard-slice clone is
// over small, growing shards rather than one large hub shard.
func BenchmarkWritePath_ManyShards(b *testing.B) {
	const edges = 4096
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		a := adjlist.New[int, int64](adjlist.Config{})
		for k := 0; k < edges; k++ {
			_ = a.AddEdge(k, k+1, 1)
		}
	}
}

func benchName(d int) string {
	switch d {
	case 16:
		return "deg16"
	case 256:
		return "deg256"
	case 4096:
		return "deg4096"
	default:
		return "deg?"
	}
}
