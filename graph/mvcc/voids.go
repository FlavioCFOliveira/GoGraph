package mvcc

import (
	"sync"
	"sync/atomic"
)

// voids.go — which timestamps are not commits (rmp #4250).
//
// A bookmark names the newest commit that its holder may have seen. Each commit used to raise two words
// for that, which all writers share: one before its publication and one when it was acknowledged. But the
// frontier tells it nearly always: a timestamp that has finished is a commit, unless its transaction failed after
// it had taken it ([Clock.AbandonCommit]) or a rollback made it to move the frontier ([Clock.Tick]). So
// those few are noted, before they finish, and a commit notes nothing.

// voidRun is a run of timestamps without a commit, both ends included.
type voidRun struct{ from, to uint64 }

// voidRuns are the runs that end at the frontier or above it. The zero value is ready to use. There are at
// most as many as commits are in flight, and one.
type voidRuns struct {
	newest atomic.Uint64 // the newest timestamp noted
	mu     sync.Mutex
	runs   []voidRun // guarded by mu: ascending, with a gap between two of them
}

// note records that ts, which has not finished, will not be a commit.
func (v *voidRuns) note(ts uint64, visible *atomic.Uint64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	// A run that ends below the frontier is of no use. The next timestamp after the end of a run that is
	// dropped has finished, so it is not ts.
	f, drop := visible.Load(), 0
	for drop < len(v.runs) && v.runs[drop].to < f {
		drop++
	}
	v.runs = append(v.runs[:0], v.runs[drop:]...)
	i := len(v.runs)
	for i > 0 && v.runs[i-1].from > ts {
		i--
	}
	left, right := i > 0 && v.runs[i-1].to+1 == ts, i < len(v.runs) && v.runs[i].from == ts+1
	switch {
	case left && right:
		v.runs[i-1].to = v.runs[i].to
		v.runs = append(v.runs[:i], v.runs[i+1:]...)
	case left:
		v.runs[i-1].to = ts
	case right:
		v.runs[i].from = ts
	default:
		v.runs = append(v.runs, voidRun{})
		copy(v.runs[i+1:], v.runs[i:])
		v.runs[i] = voidRun{ts, ts}
	}
	if ts > v.newest.Load() {
		v.newest.Store(ts)
	}
}

// NewestCommit returns the timestamp of the newest commit that a snapshot taken now shows, or the
// timestamp the clock was raised to ([Clock.RatchetTo]) when there has been none since. It is at least that of every
// commit that was visible to anybody before the call, and never a timestamp that was abandoned.
//
// Safe for concurrent use. Two atomic loads, unless the newest timestamps are not commits.
func (c *Clock) NewestCommit() uint64 {
	f := c.visible.Load()
	if f > c.voids.newest.Load() { // read after the frontier: a void is noted before it finishes
		return f
	}
	c.voids.mu.Lock()
	defer c.voids.mu.Unlock()
	f = c.visible.Load() // not below the frontier at which any run was dropped
	for _, r := range c.voids.runs {
		if r.from <= f && f <= r.to {
			return r.from - 1
		}
	}
	return f
}
