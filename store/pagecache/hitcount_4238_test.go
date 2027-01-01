package pagecache

import (
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestHitCountIsExact: counts of many goroutines are all in the total, and a read
// of the total between them never goes down.
func TestHitCountIsExact(t *testing.T) {
	env := testfw.Begin(t)
	c := new(hitCounter)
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
	}
}
