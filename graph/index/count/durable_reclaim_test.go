package count_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
)

// TestCountsChunkReuseUnderConcurrentReaders drives chunk retirement and reuse
// on one hot counter while lock-free readers sum it (task 3530). Every commit
// adds +1 at a fresh timestamp, so an exact read at snapshot s is s minus the
// starting frontier. A chunk reused while a reader still sums it resets the
// entries that reader must count, which this test sees as a wrong value and
// the race detector as a write racing the reader's entry loads. Folds and
// trims run beside them so that the fold-side reads and eviction are covered
// too. It also requires that reuse actually happened.
func TestCountsChunkReuseUnderConcurrentReaders(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	hot := count.EdgesKey(13)
	const (
		writers = 2
		readers = 6
		perW    = 32000
		// A chunk is reused only when no reader is in its way, which few cores make
		// rare: the writers then go on (rmp #3918).
		maxRounds = 20
	)
	reuseSeen := func() bool { reused, _ := count.ChunkReuse(r.c); return reused > 0 }
	base := r.clock.ReadTS()
	var (
		wg      sync.WaitGroup
		done    atomic.Bool
		exact   atomic.Int64
		writing sync.WaitGroup
	)
	for w := range writers {
		writing.Add(1)
		wg.Go(func() {
			defer writing.Done()
			var td count.TxDeltas
			for i := 0; i < perW || i < maxRounds*perW && !reuseSeen(); i++ {
				td.Reset()
				td.Add(hot, 1)
				if err := r.c.Prepare(&td); err != nil {
					t.Error(err)
					return
				}
				ts := r.clock.NextCommitTS()
				r.c.Apply(w, ts, &td)
				r.clock.PublishCommitTS(ts)
			}
		})
	}
	for range readers {
		wg.Go(func() {
			for !done.Load() {
				s := r.clock.ReadTS()
				n, ok, err := r.c.Count(ctx, hot, s, nil)
				if err != nil {
					t.Error(err)
					return
				}
				if !ok {
					continue // trimmed above s: a legal decline
				}
				if want := int64(s - base); n != want {
					t.Errorf("Count at %d = %d, want %d", s, n, want)
					return
				}
				exact.Add(1)
			}
		})
	}
	wg.Go(func() { // checkpoint-side reads, trims and evictions
		for !done.Load() {
			if err := r.c.Fold(ctx, r.clock.ReadTS()); err != nil {
				t.Error(err)
				return
			}
			if err := r.c.Trim(ctx); err != nil {
				t.Error(err)
				return
			}
		}
	})
	writing.Wait()
	done.Store(true)
	wg.Wait()

	end := r.clock.ReadTS()
	if n, ok := r.count(t, hot, end, nil); !ok || n != int64(end-base) {
		t.Fatalf("final Count at %d = %d, %v; want %d", end, n, ok, end-base)
	}
	if exact.Load() == 0 {
		t.Fatal("no reader obtained an exact count: the test proved nothing")
	}
	reused, allocated := count.ChunkReuse(r.c)
	if reused == 0 {
		t.Fatalf("no chunk was reused (allocated %d): the test proved nothing", allocated)
	}
	t.Logf("exact reads %d, chunks reused %d, allocated %d", exact.Load(), reused, allocated)
}

// TestCountsChunkReuseServesWarmAppends pins the allocation the reuse
// removes: once the pools are warm, at least 90 % of the chunks a hot
// counter's appends need come from a pool rather than the heap. The ratio,
// not zero, is asserted because the per-P slot hint is a hint (the race
// detector drops pooled tokens on purpose).
func TestCountsChunkReuseServesWarmAppends(t *testing.T) {
	r := newRig(t)
	hot := count.EdgesKey(14)
	var td count.TxDeltas
	publish := func() {
		td.Reset()
		td.Add(hot, 1)
		if err := r.c.Prepare(&td); err != nil {
			t.Fatal(err)
		}
		ts := r.clock.NextCommitTS()
		r.c.Apply(0, ts, &td)
		r.clock.PublishCommitTS(ts)
	}
	for range 64 * 64 { // warm: retire chunks and let the epoch advance
		publish()
	}
	reused0, alloc0 := count.ChunkReuse(r.c)
	for range 64 * 256 {
		publish()
	}
	reused1, alloc1 := count.ChunkReuse(r.c)
	reused, allocated := reused1-reused0, alloc1-alloc0
	if reused+allocated < 200 || reused*10 < (reused+allocated)*9 {
		t.Fatalf("warm appends: %d chunks reused, %d allocated; want >= 90 %% reused of >= 200", reused, allocated)
	}
}
