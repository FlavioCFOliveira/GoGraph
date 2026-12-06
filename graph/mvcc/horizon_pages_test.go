package mvcc

// horizon_pages_test.go — the horizon allocates its slot pages as concurrency
// demands them, and still reaches its whole capacity (rmp #3168).
//
// Layer: short.

import (
	"sync"
	"testing"
)

// allocatedPages counts the out-of-line pages, words inlinePages to 15; the
// inline pages are always present.
func (h *Horizon) allocatedPages() int {
	n := 0
	for w := inlinePages; w < horizonWords; w++ {
		if h.pages[w].Load() != nil {
			n++
		}
	}
	return n
}

// TestHorizonPages_SequentialReaderKeepsOnePage: a graph read by one goroutine
// at a time never contends, so it must never pay for more than the inline pages.
func TestHorizonPages_SequentialReaderKeepsOnePage(t *testing.T) {
	t.Parallel()
	var h Horizon
	if got := h.allocatedPages(); got != 0 {
		t.Fatalf("a fresh Horizon holds %d pages, want 0", got)
	}
	for i := 0; i < 10_000; i++ {
		outer := h.EnterHolding() // a write bracket's slot
		h.Publish(outer, uint64(i))
		h.Leave(h.Enter(uint64(i))) // a read inside it
		h.Leave(outer)
	}
	if got := h.allocatedPages(); got != 0 {
		t.Errorf("sequential use allocated %d pages beyond the inline one, want 0", got)
	}
	if got := h.StaleLeaves(); got != 0 {
		t.Errorf("StaleLeaves = %d, want 0", got)
	}
}

// TestHorizonPages_FillReachesCapacityAndOldestSeesEverySlot fills every slot
// from one goroutine — which widens the span only because each span fills —
// and requires the watermark to account for the oldest reader wherever it
// landed.
func TestHorizonPages_FillReachesCapacityAndOldestSeesEverySlot(t *testing.T) {
	t.Parallel()
	var h Horizon
	slots := make([]int, 0, HorizonCapacity)
	for i := 0; i < HorizonCapacity; i++ {
		s := h.Enter(uint64(1000 + i))
		if s == unregistered {
			t.Fatalf("reader %d unregistered below capacity", i)
		}
		slots = append(slots, s)
	}
	if got := h.allocatedPages(); got != horizonWords-inlinePages {
		t.Errorf("a full Horizon holds %d out-of-line pages, want %d", got, horizonWords-inlinePages)
	}
	if got := h.Oldest(1 << 40); got != 1000 {
		t.Errorf("Oldest = %d, want 1000", got)
	}
	// Release all but the newest reader; the watermark must follow it.
	for _, s := range slots[:len(slots)-1] {
		h.Leave(s)
	}
	if got, want := h.Oldest(1<<40), uint64(1000+HorizonCapacity-1); got != want {
		t.Errorf("Oldest = %d, want %d", got, want)
	}
	h.Leave(slots[len(slots)-1])
	if got := h.StaleLeaves(); got != 0 {
		t.Errorf("StaleLeaves = %d, want 0", got)
	}
}

// TestHorizonPages_ConcurrentReadersExclusive: concurrent registration across
// widening must still hand each slot to one reader at a time.
func TestHorizonPages_ConcurrentReadersExclusive(t *testing.T) {
	t.Parallel()
	var (
		h     Horizon
		owner [HorizonCapacity]int32
		mu    sync.Mutex
		wg    sync.WaitGroup
	)
	for g := 0; g < 32; g++ {
		wg.Go(func() {
			for i := 0; i < 500; i++ {
				s := h.Enter(uint64(i + 1))
				if s == unregistered {
					t.Error("unregistered with at most 32 readers active")
					return
				}
				mu.Lock()
				owner[s]++
				if owner[s] != 1 {
					t.Errorf("slot %d held by %d readers", s, owner[s])
				}
				mu.Unlock()
				mu.Lock()
				owner[s]--
				mu.Unlock()
				h.Leave(s)
			}
		})
	}
	wg.Wait()
	if got := h.StaleLeaves(); got != 0 {
		t.Errorf("StaleLeaves = %d, want 0", got)
	}
	if got := h.Oldest(77); got != 77 {
		t.Errorf("Oldest after every reader left = %d, want the fallback 77", got)
	}
}
