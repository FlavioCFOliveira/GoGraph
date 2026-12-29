package pagecache

import (
	"errors"
	"fmt"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestWritePause: after a write on a full device one more is tried after each pause, the pauses
// grow up to a bound, and a success ends them.
func TestWritePause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		full := fmt.Errorf("%w: %w", pagefile.ErrDiskFull, syscall.ENOSPC)
		var p writePause
		first, ok1 := p.begin()
		late, ok2 := p.begin()
		if !ok1 || !ok2 {
			t.Fatal("a write is refused although none has failed")
		}
		p.end(first, full)
		p.end(late, full) // it began before the pause: no longer pause for it
		if d := p.remaining(); d != RetryMinBackoff {
			t.Errorf("the first pause lasts %v, want %v", d, RetryMinBackoff)
		}
		start, tried := time.Now(), 0
		for time.Since(start) < 10*time.Second {
			if _, ok := p.begin(); ok && p.remaining() > 0 {
				t.Fatal("a write is let through during the pause")
			} else if !ok {
				time.Sleep(time.Millisecond)
				continue
			}
			if _, ok := p.begin(); ok {
				t.Fatal("two writes at once after one pause")
			}
			tried++
			p.end(p.attempts.Load(), full)
			if d := p.remaining(); d > writePauseMax {
				t.Fatalf("a pause of %v, more than %v", d, writePauseMax)
			}
		}
		if tried < 40 || tried > 45 {
			t.Errorf("%d writes in 10 s, want about 43", tried)
		}
		// A fault that comes now waits for two writes of its own time.
		seen := p.attempts.Load()
		for i := range 2 {
			if p.failedSince(seen) != nil {
				t.Errorf("given up after %d failed writes", i)
			}
			time.Sleep(p.remaining())
			n, ok := p.begin()
			if !ok {
				t.Fatal("no write after the pause")
			}
			p.end(n, full)
		}
		if err := p.failedSince(seen); !errors.Is(err, syscall.ENOSPC) || !errors.Is(p.cause(), pagefile.ErrDiskFull) {
			t.Errorf("after two failed writes: %v, %v; want the error of the device", err, p.cause())
		}
		// A write that does not reach the device decides nothing; the next one does.
		time.Sleep(p.remaining())
		n, _ := p.begin()
		p.end(n, errLatchBusy)
		if n, ok1 = p.begin(); !ok1 || p.cause() == nil {
			t.Fatal("a busy latch ended the pause, or kept the next write from being tried")
		}
		p.end(n, nil)
		if _, ok := p.begin(); !ok || p.cause() != nil || p.remaining() != 0 || p.failedSince(0) != nil {
			t.Error("a write that succeeded does not end the pause")
		}
	})
}
