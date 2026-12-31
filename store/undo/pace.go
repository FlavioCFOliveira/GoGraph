package undo

import (
	"context"
	"sync"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// pace.go — writers that wait for a purge that is behind (rmp #3906, #3959, #4222).
//
// space.go says when a new writer waits and for how long at most. Here is how: it parks, and purge,
// which alone changes what it waits for, lets it go. The writers used to look for themselves, up to 256
// times without a pause and then every 100 µs, and each look computed the horizon: eight of
// them took the processors that the one purge needed.
//
// After each pass, purge looks once for all of them ([Purger.freePaced]). They go on when there is
// no more too much history, or when no history is left that purge may free. One goes on for itself
// when two passes have run to their end since it came and have purged nothing: what is
// left waits for something else, such as the next page of a stream.
//
// # No wake-up is lost
//
// A writer enters the list and THEN calls [Purger.Notify]. So a pass begins after it has entered, or has
// begun and will be followed by another, because a pass takes the word of Notify at its beginning; and the
// end of that pass finds the writer. While writers are in the list the worker does not sleep longer than
// pacedBackoff between two passes ([Purger.waitAfter]). When the worker ends, whether by Close, by a
// failure or by a panic, it says so first ([Purger.running]) and then lets all writers go; a
// writer that comes later sees, under the same mutex, that it has ended, and does not enter. And a
// writer has its own bound and its context in any case.

const (
	// paceWait is the bound of the wait of a new writer for the pace of purge.
	paceWait = admitSleeps * admitSleep
	// paceRoomWait is the bound while half of the undo space is used and purge makes room.
	paceRoomWait = time.Duration(roomSleeps) * admitSleep
	// pacedBackoff is the wait of the worker between two passes while writers wait for it.
	pacedBackoff = admitSleep
)

// pacedWriter is a new writer that waits for purge.
type pacedWriter struct {
	passes, txs uint64 // [Purger.reached] and [Purger.txs] when it came
	free        chan struct{}
}

// pacedWriters are the writers that wait. There are no more of them than undo streams that writers
// may ask for at once, which the admission of write transactions bounds.
type pacedWriters struct {
	mu   sync.Mutex
	list []*pacedWriter // guarded by mu
	pool sync.Pool      // *pacedWriter, not in the list and with an empty channel
}

// pacing returns the store's purge when a new writer has to wait for its pace, and nil otherwise: the
// live undo bytes exceed the retention budget, or half of the undo space or of the commit-status
// rings is used, and purge has history it may free. It computes the horizon only in the first case.
func (s *Store) pacing() *Purger {
	p := s.purger.Load()
	if p == nil || !p.over() || !p.behind() {
		return nil
	}
	return p
}

// over reports whether there is so much history that new writers wait, if purge is behind.
func (p *Purger) over() bool { return p.overPace() || p.s.halfFull() }

// pace makes a new writer wait, no longer than admit does, while [Store.pacing] holds. It fails only
// with ctx's error. The caller holds no latch; its snapshot holds the horizon at most where it is,
// which purge can reach.
func (s *Store) pace(ctx context.Context) error {
	p := s.pacing()
	if p == nil {
		return nil
	}
	s.paceWait.Add(1)
	metrics.IncCounter("undo.space.pace_waits", 1)
	return p.park(ctx)
}

// park is the wait of [Store.pace].
func (p *Purger) park(ctx context.Context) error {
	done := ctx.Done() // the caller's code, before the writer is in the list
	timer := time.NewTimer(paceWait)
	defer timer.Stop()
	w := p.enter()
	if w == nil {
		return nil // no purge to wait for
	}
	p.Notify() // after the entry: see "No wake-up is lost"
	for extended := false; ; extended = true {
		select {
		case <-w.free:
			p.paced.pool.Put(w)
			return nil
		case <-done:
			p.leave(w)
			return ctx.Err()
		case <-timer.C:
		}
		if extended || !p.s.halfFull() || !p.makesRoom() {
			p.leave(w)
			return nil
		}
		timer.Reset(paceRoomWait - paceWait)
	}
}

// enter puts a new writer into the list, or returns nil when the worker has ended.
func (p *Purger) enter() *pacedWriter {
	w, ok := p.paced.pool.Get().(*pacedWriter)
	if !ok {
		w = &pacedWriter{free: make(chan struct{}, 1)}
	}
	p.paced.mu.Lock()
	defer p.paced.mu.Unlock()
	if !p.running.Load() {
		return nil
	}
	w.passes, w.txs = p.reached.Load(), p.txs.Load()
	p.paced.list = append(p.paced.list, w)
	p.waiting.Store(int64(len(p.paced.list)))
	return w
}

// leave ends the wait of w, which nobody waits on any more. When purge has let it go meanwhile, its
// word is in the channel already: it is sent under the mutex.
func (p *Purger) leave(w *pacedWriter) {
	p.paced.mu.Lock()
	defer p.paced.mu.Unlock()
	found := false
	for i, x := range p.paced.list {
		if x == w {
			p.paced.list = append(p.paced.list[:i], p.paced.list[i+1:]...)
			found = true
			break
		}
	}
	if !found {
		<-w.free
	}
	p.waiting.Store(int64(len(p.paced.list)))
	p.paced.pool.Put(w)
}

// freePaced lets the writers go that need not wait any longer. The worker calls it after each pass, and
// once more when it has ended. It computes the horizon at most once, and not when nobody waits.
func (p *Purger) freePaced() {
	if p.waiting.Load() == 0 {
		return
	}
	all := !p.over() || !p.behind()
	passes, txs := p.reached.Load(), p.txs.Load()
	p.paced.mu.Lock()
	defer p.paced.mu.Unlock()
	keep := p.paced.list[:0]
	for _, w := range p.paced.list {
		if all || passes >= w.passes+2 && txs == w.txs {
			w.free <- struct{}{} // never blocks: the channel is empty and has room for one
		} else {
			keep = append(keep, w)
		}
	}
	clear(p.paced.list[len(keep):])
	p.paced.list = keep
	p.waiting.Store(int64(len(keep)))
}
