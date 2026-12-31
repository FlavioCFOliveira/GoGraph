package pagecache

import (
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestHitCountIsExact: counts of many goroutines are all in the total, at once and after garbage
// collections have taken the lenders; the cells of those are used again.
func TestHitCountIsExact(t *testing.T) {
	env := testfw.Begin(t)
	c := newHitCounter()
	const workers = 16
	each := testfw.AtLeast(env.Rand(), 2000)
	total := uint64(0)
	for range 4 {
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				last := c.load()
				for i := range each {
					c.inc()
					if i%256 == 0 {
						n := c.load()
						if n <= last && i > 0 {
							t.Errorf("the total went from %d to %d while hits were counted", last, n)
						}
						last = n
					}
				}
			})
		}
		wg.Wait()
		total += uint64(workers * each)
		if got := c.load(); got != total {
			t.Fatalf("%d hits counted, want %d", got, total)
		}
		runtime.GC()
		runtime.GC()
	}
	if raceBuild {
		return // counts without cells
	}
	idle := func() (cells, free int) {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.cells), len(c.free)
	}
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		runtime.GC()
		if cells, free := idle(); cells > 0 && cells == free {
			break
		} else if time.Now().After(end) {
			t.Fatalf("%d of %d cells came back after every lender is gone", free, cells)
		}
	}
	before, _ := idle()
	c.inc()
	if cells, free := idle(); cells != before || free != before-1 {
		t.Errorf("%d cells and %d free after one more hit, want %d and %d: a free cell is not used again", cells, free, before, before-1)
	}
	if got := c.load(); got != total+1 {
		t.Errorf("%d hits counted, want %d", got, total+1)
	}
}
