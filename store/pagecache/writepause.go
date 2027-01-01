package pagecache

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// writePauseMax bounds the pause between two page writes that the background write-back
// tries on a full device, and with it how long the store takes to notice that there is
// space again.
const writePauseMax = 250 * time.Millisecond

// writePause keeps the write-back workers of an [Evictor] from trying page after page while
// the device has no space (rmp #4045). A write that fails with [pagefile.ErrDiskFull] starts
// a pause, during which none is tried. One write follows it: when that fails too the next
// pause is twice as long, from [RetryMinBackoff] to [writePauseMax], and when it succeeds
// the write-back goes on as before. It also remembers the error for the faults that find no
// frame because of it.
//
// It is safe for concurrent use. While nothing fails, a write-back costs it two atomic
// operations.
type writePause struct {
	failing  atomic.Bool   // err is set
	attempts atomic.Uint64 // write-backs begun; the number of the latest

	mu      sync.Mutex
	err     error // of the latest failed write, nil once one has succeeded
	wait    time.Duration
	until   time.Time
	probing bool // the write after the pause is under way
	// last and before are the numbers of the latest two write-backs that failed in a row.
	last, before uint64
}

// begin returns the number of a write-back about to start, or false when it must not.
func (p *writePause) begin() (n uint64, ok bool) {
	if p.failing.Load() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.err != nil {
			if p.probing || time.Now().Before(p.until) {
				return 0, false
			}
			p.probing = true
		}
	}
	return p.attempts.Add(1), true
}

// end records the outcome of write-back n.
func (p *writePause) end(n uint64, err error) {
	full := errors.Is(err, pagefile.ErrDiskFull)
	if !full && !p.failing.Load() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case full:
		if p.err != nil && !p.probing {
			return // it began before the pause did
		}
		p.wait = min(max(2*p.wait, RetryMinBackoff), writePauseMax)
		p.until = time.Now().Add(p.wait)
		p.err, p.probing = err, false
		p.before, p.last = p.last, n
		p.failing.Store(true)
	case err == nil:
		p.err, p.probing, p.wait, p.before, p.last = nil, false, 0, 0, 0
		p.failing.Store(false)
	default: // a busy latch, or the store stops: it says nothing about the device
		p.probing = false
	}
}

// remaining returns how long no page may be written yet; 0 when one may.
func (p *writePause) remaining() time.Duration {
	if !p.failing.Load() {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err == nil {
		return 0
	}
	return max(time.Until(p.until), 0)
}

// cause returns the error of the latest page write when it failed for lack of space.
func (p *writePause) cause() error {
	if !p.failing.Load() {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// failedSince returns that error when two write-backs in a row that began after the n-th
// have failed: one alone may be a page of a file that has to grow, while others can be
// written.
func (p *writePause) failedSince(n uint64) error {
	if !p.failing.Load() {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err == nil || p.before <= n {
		return nil
	}
	return p.err
}
