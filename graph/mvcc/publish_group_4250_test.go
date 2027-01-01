package mvcc

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// commits4250 allocates n commits, each stamped as the commit-status table does it.
func commits4250(c *Clock, n int) []*CommitInfo {
	out := make([]*CommitInfo, n)
	for i := range out {
		out[i] = NewCommitInfo(c.NextTxID())
		out[i].Commit(c.AllocateFor(out[i], false))
	}
	return out
}

// TestPublishGroupMovesTheFrontierOnce: a group without a gap, right above the frontier, becomes visible at
// one step, and everybody who waits for one of its commits is woken once (rmp #4250).
func TestPublishGroupMovesTheFrontierOnce(t *testing.T) {
	testfw.Begin(t)
	const n = 8
	var c Clock
	var steps []uint64
	c.afterInOrderPublish = func(ts uint64) { steps = append(steps, ts) }
	group := commits4250(&c, n)
	done := make(chan error, n)
	for i := range n {
		go func() { done <- c.AwaitVisible(context.Background(), uint64(i+1)) }()
	}
	awaitBlocked(t, &c, n)
	c.PublishGroup(group)
	if !slices.Equal(steps, []uint64{n}) || c.ReadTS() != n {
		t.Errorf("the frontier moved to %v and stands at %d, want one step to %d", steps, c.ReadTS(), n)
	}
	for range n {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if w, o := c.waiting.wokenSoFar(), c.OutOfOrderPublications(); w != n || o != 0 {
		t.Errorf("%d waiters woken and %d commits out of order, want %d and 0", w, o, n)
	}
}

// TestPublishGroupStopsBelowACommitInFlight: what lies above a commit in flight stays invisible, whether
// that one is below the group or inside it, and is visible once it ends in either way.
func TestPublishGroupStopsBelowACommitInFlight(t *testing.T) {
	testfw.Begin(t)
	const n = 6
	for gap := range n {
		for _, abandon := range []bool{false, true} {
			var c Clock
			all := commits4250(&c, n)
			c.PublishGroup(slices.Delete(slices.Clone(all), gap, gap+1))
			if got := c.ReadTS(); got != uint64(gap) {
				t.Fatalf("frontier %d while commit %d is in flight", got, gap+1)
			}
			if abandon {
				c.AbandonCommit(all[gap], uint64(gap+1))
			} else {
				c.PublishCommit(all[gap], uint64(gap+1))
			}
			if got, p := c.ReadTS(), c.reg.pending.Load(); got != n || p != 0 {
				t.Fatalf("gap %d, abandoned %t: frontier %d and %d commits pending at the end, want %d and 0", gap+1, abandon, got, p, n)
			}
		}
	}
}

// TestPublishGroupCarriesTheFrontierOn: a commit above the group has finished before it. The group is published in
// order, and takes the frontier on over that one: nobody else would.
func TestPublishGroupCarriesTheFrontierOn(t *testing.T) {
	testfw.Begin(t)
	var c Clock
	all := commits4250(&c, 5)
	c.PublishCommit(all[4], 5)
	done := make(chan error, 1)
	go func() { done <- c.AwaitVisible(context.Background(), 5) }()
	awaitBlocked(t, &c, 1)
	c.PublishGroup(all[:4])
	if got, p := c.ReadTS(), c.reg.pending.Load(); got != 5 || p != 0 {
		t.Fatalf("frontier %d and %d commits pending, want 5 and 0", got, p)
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// TestPublishGroupAgainstOthers: groups, single publications and abandoned commits of many goroutines run
// at the same time. The frontier never passes a commit that has not begun its publication, nobody misses a wake-up, and all
// is visible at the end.
func TestPublishGroupAgainstOthers(t *testing.T) {
	env := testfw.Begin(t)
	const workers, rounds = 8, 400
	var c Clock
	begun := make([]atomic.Bool, workers*rounds*8+1)
	var wg sync.WaitGroup
	for range workers {
		r := env.Fork()
		wg.Go(func() {
			for range rounds {
				group := commits4250(&c, 1+r.IntN(8))
				top := group[len(group)-1].claim.Load()
				for len(group) > 0 {
					k := 1 + r.IntN(len(group))
					for _, m := range group[:k] {
						begun[m.claim.Load()].Store(true)
					}
					switch m := group[0]; {
					case k > 1:
						c.PublishGroup(group[:k])
					case r.IntN(4) == 0:
						c.AbandonCommit(m, m.claim.Load())
					default:
						c.PublishCommit(m, m.claim.Load())
					}
					group = group[k:]
					for f := c.ReadTS(); f > 0 && f+16 > c.ReadTS(); f-- {
						if !begun[f].Load() {
							t.Errorf("the frontier has passed commit %d, which is in flight", f)
							return
						}
					}
				}
				if err := c.AwaitVisible(context.Background(), top); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if got, want := c.ReadTS(), c.Allocated(); got != want || c.reg.pending.Load() != 0 || c.AwaitingVisible() != 0 {
		t.Errorf("frontier %d of %d, %d pending, %d waiting at the end", got, want, c.reg.pending.Load(), c.AwaitingVisible())
	}
}
