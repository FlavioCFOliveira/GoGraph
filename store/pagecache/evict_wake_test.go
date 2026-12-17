package pagecache

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// Task 3581: the background evictor must be woken once per batch of faults,
// not once per fault. Before the fix the wake level (per stripe,
// ceil(reserve/stripes)) equalled the refill target (the global reserve), so
// almost every pop below it woke the evictor again: 141,470 wakes in 4.43 s
// of one query (sprint 383 investigation #3577, FINDING 6081).

// maxWakesPerFault is the acceptance bound of task 3581: at most one
// evictor wake (one background pass) per 32 faults.
const maxWakesPerFault = 1.0 / 32

// TestEvictorWakeHysteresis is the regression test of task 3581: a
// sequential scan of eight times a small started cache (256 frames: 16
// stripes, reserve 30, high watermark 94) wakes the evictor, counted as
// background passes (one per delivered wake), at most once per 32 faults,
// and every page of the scan is faulted.
//
// The deadline bounds each fault, not the scan: under -race on a loaded host
// the 2048 faults take several seconds, and a whole-scan deadline failed with
// context.DeadlineExceeded while every fault was progressing (#3581 FINDING).
func TestEvictorWakeHysteresis(t *testing.T) {
	const frames = 256
	c := newCache(t, cacheOpts{frames: frames, start: true})
	pages := uint64(frames) * 8
	begin := time.Now()
	for pg := range pages {
		ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
		_, err := c.pager.Fault(ctx, kNodes, pg)
		cancel()
		if err != nil {
			t.Fatalf("fault of page %d: %v", pg, err)
		}
	}
	elapsed := time.Since(begin)
	ps, es := c.pager.Stats(), c.ev.Stats()
	if ps.Faults != pages {
		t.Fatalf("faults = %d, want %d (every page of the scan misses)", ps.Faults, pages)
	}
	ratio := float64(es.Passes) / float64(ps.Faults)
	t.Logf("reserve %d: %d passes / %d faults = %.4f (bound %.4f); blocked %d, cooperative %d, scan %v",
		c.ev.Reserve(), es.Passes, ps.Faults, ratio, maxWakesPerFault, es.BlockedAcquires, es.CooperativeEvictions, elapsed)
	if ratio > maxWakesPerFault {
		t.Fatalf("evictor woken %d times for %d faults (%.4f per fault), want at most %.4f",
			es.Passes, ps.Faults, ratio, maxWakesPerFault)
	}
}

// BenchmarkEvictorScanFault measures faults that miss the cache and take
// their frame from the evictor's free list, at 1 and 8 goroutines, over a
// cache of 1024 frames and a file of 8192 pages that each goroutine scans
// sequentially from its own offset (task 3581). wakes/fault is background
// passes per fault.
func BenchmarkEvictorScanFault(b *testing.B) {
	const frames, pages = 1024, 8192
	for _, g := range []int{1, 8} {
		b.Run(fmt.Sprintf("goroutines=%d", g), func(b *testing.B) {
			c := newCache(b, cacheOpts{frames: frames, start: true})
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			var wg sync.WaitGroup
			for w := range g {
				n := b.N / g
				if w < b.N%g {
					n++
				}
				wg.Go(func() {
					pg := uint64(w) * pages / uint64(g)
					for range n {
						if _, err := c.pager.Fault(ctx, kNodes, pg%pages); err != nil {
							b.Error(err)
							return
						}
						pg++
					}
				})
			}
			wg.Wait()
			b.StopTimer()
			if f := c.pager.Stats().Faults; f > 0 {
				b.ReportMetric(float64(c.ev.Stats().Passes)/float64(f), "wakes/fault")
			}
		})
	}
}

// TestEvictorWatermarks checks the watermarks of task 3581: the wake level is
// the reserve, and the refill target is the reserve plus refillGap, clamped
// to max(reserve, frames/2), so it never lies below the wake level.
func TestEvictorWatermarks(t *testing.T) {
	tests := []struct {
		frames            uint32
		reserve           int
		wantLow, wantHigh int64
	}{
		{frames: 1, wantLow: 1, wantHigh: 1},
		{frames: 8, wantLow: 4, wantHigh: 4},
		{frames: 64, wantLow: 30, wantHigh: 32}, // paged.MinPageCacheBytes
		{frames: 64, reserve: 32, wantLow: 32, wantHigh: 32},
		{frames: 256, wantLow: 30, wantHigh: 94},
		{frames: 8192, wantLow: 409, wantHigh: 473},
		{frames: 4 << 20, wantLow: 100_000, wantHigh: 100_064},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("frames=%d reserve=%d", tc.frames, tc.reserve), func(t *testing.T) {
			_, ft := smallTable(t, tc.frames)
			pt, err := NewPageTable(1, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer pt.Close()
			ev, err := NewEvictor(&EvictorConfig{Frames: ft, Pages: pt, Reserve: tc.reserve})
			if err != nil {
				t.Fatal(err)
			}
			defer ev.Close()
			if ev.lowWater != tc.wantLow || ev.highWater != tc.wantHigh {
				t.Fatalf("watermarks low %d high %d, want %d %d", ev.lowWater, ev.highWater, tc.wantLow, tc.wantHigh)
			}
			if int64(ev.Reserve()) != ev.lowWater {
				t.Fatalf("Reserve() = %d, want the low watermark %d", ev.Reserve(), ev.lowWater)
			}
		})
	}
}
