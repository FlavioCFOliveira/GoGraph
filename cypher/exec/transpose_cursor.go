package exec

import (
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// transpose_cursor.go — reuse of the transpose replay's per-vertex cursor
// (rmp #3167).
//
// [projectFwdToRevByTranspose] needs one uint64 per vertex of the node-id
// space as scratch: its size follows the largest node id, not the number of
// arcs. Allocated per call, it was a third of the bytes of every CSR pair
// build on the former simulator's schema-mutation sweep (1.66 GB of scratch against
// under 10 MB of edge arrays). The array is dead as soon as the replay
// returns, so it is recycled through a [sync.Pool]: bounded by the collector,
// which empties the pool across garbage collections, and contention-free
// across goroutines.

// transposeCursorPool holds *[]uint64 scratch arrays. A pointer to the slice
// header is pooled, not the slice, so Put does not allocate.
var transposeCursorPool sync.Pool

// acquireTransposeCursor returns a zeroed scratch slice of length n.
//
// The pooled array is cleared before use because the replay reads every
// element it increments; a stale count from a previous replay would misplace
// arcs and make the replay decline (or, worse, pair them wrongly).
func acquireTransposeCursor(n int) *[]uint64 {
	metrics.IncCounter("cypher.pool.transpose_cursor.get", 1)
	if p, ok := transposeCursorPool.Get().(*[]uint64); ok && cap(*p) >= n {
		*p = (*p)[:n]
		clear(*p)
		return p
	}
	metrics.IncCounter("cypher.pool.transpose_cursor.new", 1)
	s := make([]uint64, n)
	return &s
}

// releaseTransposeCursor returns a scratch slice obtained from
// [acquireTransposeCursor] to the pool. The caller must not use it afterwards.
func releaseTransposeCursor(p *[]uint64) {
	metrics.IncCounter("cypher.pool.transpose_cursor.put", 1)
	transposeCursorPool.Put(p)
}
