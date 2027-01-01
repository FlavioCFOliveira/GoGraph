package mvcc

import (
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestNewestCommitAgainstModel ends timestamps in any order, each as a commit or not, some twice, and compares
// the newest commit with that of a model: the highest one at or below the frontier that was not abandoned.
func TestNewestCommitAgainstModel(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 200) {
		var c Clock
		floor := uint64(r.IntN(3) * 10)
		c.RatchetTo(floor)
		n := 1 + r.IntN(40)
		infos := commits4250(&c, n)
		void := make([]bool, n)
		share := 1 + r.IntN(5) // of 6
		order := r.Perm(n)
		if r.IntN(2) == 0 { // nearly in order, so that runs are dropped
			for i := range order {
				order[i] = i
			}
			for i := 1; i < n; i += 1 + r.IntN(4) {
				order[i], order[i-1] = order[i-1], order[i]
			}
		}
		for k, i := range order {
			ts := floor + uint64(i) + 1
			if void[i] = r.IntN(6) < share; void[i] {
				c.AbandonCommit(infos[i], ts)
			} else {
				c.PublishCommit(infos[i], ts)
				c.AbandonCommit(infos[i], ts) // too late: it is a commit
			}
			f := c.ReadTS()
			want := f
			for want > floor && void[want-floor-1] {
				want--
			}
			if got := c.NewestCommit(); got != want {
				t.Fatalf("after %d ends of %v, abandoned %v: newest commit %d at frontier %d, want %d", k+1, order, void, got, f, want)
			}
			if l := len(c.voids.runs); l > n {
				t.Fatalf("%d runs of %d timestamps", l, n)
			}
		}
	}
}

// TestNewestCommitUnderLoad: beside many commits and ticks, the newest commit is never a tick, never above the frontier,
// and never below a commit that was visible before.
func TestNewestCommitUnderLoad(t *testing.T) {
	env := testfw.Begin(t)
	const workers, rounds = 8, 3000
	var (
		c     Clock
		wg    sync.WaitGroup
		ticks sync.Map
	)
	for range workers {
		r := env.Fork()
		wg.Go(func() {
			for range rounds {
				own := uint64(0)
				if r.IntN(3) == 0 {
					info := &CommitInfo{}
					ts := c.AllocateFor(info, false)
					ticks.Store(ts, true)
					c.AbandonCommit(info, ts)
				} else {
					own = c.NextCommitTS()
					c.PublishCommitTS(own)
					if err := c.AwaitVisible(t.Context(), own); err != nil {
						t.Error(err)
					}
				}
				got := c.NewestCommit()
				if _, tick := ticks.Load(got); tick || got < own || got > c.ReadTS() {
					t.Errorf("newest commit %d, a tick %t, after the own commit %d", got, tick, own)
					return
				}
			}
		})
	}
	wg.Wait()
	if l := len(c.voids.runs); l > workers+1 {
		t.Errorf("%d runs are kept, more than one for each commit in flight", l)
	}
}
