package count

import (
	"sync"
	"testing"
)

// TestChunkReclaimerHonoursPinnedReader is the deterministic form of the
// grace-period rule (task 3530): a chunk retired while a reader is pinned is
// never handed out again until that reader unpins, however often the getter
// polls the epoch; once it unpins, the chunk is reused. Pins on either parity
// are covered by pinning before and after one epoch advance.
func TestChunkReclaimerHonoursPinnedReader(t *testing.T) {
	for _, advanceFirst := range []bool{false, true} {
		var tokens sync.Pool
		r := newChunkReclaimer(4, &tokens)
		if advanceFirst {
			r.tryAdvance()
			if r.epoch.Load() != 1 {
				t.Fatalf("idle reclaimer did not advance: epoch %d", r.epoch.Load())
			}
		}
		held := new(chunk)
		held.n.Store(chunkEntries)
		p := r.pinAt(2) // a reader on another slot than the writer's
		r.retireAt(0, []*chunk{held})
		for i := range 64 {
			if c := r.getAt(0); c == held {
				t.Fatalf("advanceFirst=%v: chunk reused on get %d while its reader is pinned (epoch %d)", advanceFirst, i, r.epoch.Load())
			}
		}
		r.unpin(p)
		var got *chunk
		for range 4 {
			if got = r.getAt(0); got == held {
				break
			}
		}
		if got != held {
			t.Fatalf("advanceFirst=%v: chunk not reused after its reader unpinned (epoch %d)", advanceFirst, r.epoch.Load())
		}
		if got.n.Load() != 0 || got.sum != 0 || got.maxTS != 0 {
			t.Fatalf("reused chunk not reset: n=%d sum=%d maxTS=%d", got.n.Load(), got.sum, got.maxTS)
		}
	}
}

// TestChunkReclaimerPoolBound checks that a pool retains at most poolChunks
// retired chunks; the rest are left to the garbage collector.
func TestChunkReclaimerPoolBound(t *testing.T) {
	var tokens sync.Pool
	r := newChunkReclaimer(1, &tokens)
	chunks := make([]*chunk, poolChunks+10)
	for i := range chunks {
		chunks[i] = new(chunk)
	}
	r.retireAt(0, chunks)
	if n := r.pools[0].n; n != poolChunks {
		t.Fatalf("pool holds %d chunks, want %d", n, poolChunks)
	}
}
