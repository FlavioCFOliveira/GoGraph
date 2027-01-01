package content_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// roomStats counts what the stores of TestNoRoom went through.
type roomStats struct {
	outages                  int
	denied, refused, commits int64
}

// TestNoRoom: the package documentation describes it.
func TestNoRoom(t *testing.T) {
	testfw.Begin(t)
	var total roomStats
	for i := range byLayer(1, 6, 30) {
		t.Run(fmt.Sprintf("store=%d", i), func(t *testing.T) {
			env := testfw.Begin(t)
			ctx, cancel := context.WithTimeout(context.Background(), 2*opTimeout)
			defer cancel()
			st, err := noRoom(ctx, env, drawOptions(t, env, 64, 100, 256), noDefect)
			if err != nil {
				t.Fatal(err)
			}
			total.outages += st.outages
			total.denied += st.denied
			total.refused += st.refused
			total.commits += st.commits
		})
	}
	t.Logf("%d outages: %d page writes denied, %d transactions refused, %d commits", total.outages, total.denied, total.refused, total.commits)
	if !t.Failed() && total.outages > 2 && (total.denied == 0 || total.refused == 0) {
		t.Error("no page write was denied, or no transaction refused: the disk was never full")
	}
}

// outage draws how long the data files have no room.
func outage(env *testfw.Env) time.Duration {
	r := env.Rand()
	d := time.Duration(testfw.IntBetween(r, 200, byLayer(1000, 20_000, 20_000))) * time.Millisecond
	if testfw.Layer() >= testfw.Soak && r.IntN(5) == 0 {
		d = time.Duration(testfw.IntBetween(r, 60, 180)) * time.Second
	}
	return d
}

// noRoom runs the load on one store, takes the room of the data files away and gives it back,
// and crashes the store, sometimes while there is none.
func noRoom(ctx context.Context, env *testfw.Env, opts *paged.Options, d defect) (st roomStats, err error) {
	r := env.Rand()
	g, err := newRig(env, "/content/store", opts, true, d)
	if err != nil {
		return st, err
	}
	defer func() { _ = g.close(ctx) }() // after an error; closed already otherwise
	l := newLoad(ctx, env, 4)
	l.long, l.heavy = true, true
	if err := g.open(ctx); err != nil {
		return st, fmt.Errorf("create: %w", err)
	}
	if err := prepare(ctx, g, l, r); err != nil {
		return st, err
	}
	for round := range testfw.IntBetween(r, 1, byLayer(2, 4, 4)) {
		t0 := time.Now()
		lap := func(what string) {
			env.Logf("round %d: %s after %v, %d commits", round, what, time.Since(t0), l.commits.Load())
		}
		l.crashed.Store(false)
		l.stop.Store(false)
		a, b := cypher.NewEngineWithOpened(g.o), cypher.NewEngineWithOpened(g.o)
		wait := l.start(env, a, b)
		until := func(commits int64, limit time.Duration) int64 {
			from := l.commits.Load()
			for t0 := time.Now(); l.commits.Load() < from+commits && time.Since(t0) < limit && !l.ending() && !l.allLost(); {
				time.Sleep(time.Millisecond)
			}
			return l.commits.Load() - from
		}
		until(int64(testfw.IntBetween(r, 20, byLayer(60, 120, 120))), 30*time.Second)
		lap("warm")
		mode, length := testfw.Pick(r, []int32{noGrowth, noWrite}), outage(env)
		if d != noDefect {
			mode = noWrite
		}
		l.noRoom.Store(true)
		g.noRoom.Store(mode)
		st.outages++
		for t0 := time.Now(); time.Since(t0) < length && !l.ending(); {
			time.Sleep(time.Millisecond)
		}
		if r.IntN(3) > 0 || d != noDefect {
			g.noRoom.Store(0)
			if until(20, 30*time.Second) == 0 && !l.ending() && !l.allLost() {
				l.fail("no commit within 30 s after the data files had room again; health: %v", g.o.Health())
			}
		}
		lap("room again")
		l.crashed.Store(true)
		end := testfw.Pick(r, []crash{kill, power, torn})
		if d != noDefect {
			end = kill // the cache of the system keeps every write that was not swallowed
		}
		g.end(ctx, end, r)
		g.noRoom.Store(0)
		l.noRoom.Store(false)
		wait()
		_ = errors.Join(a.Close(), b.Close()) // engines of a dead store
		lap("ended")
		at := fmt.Sprintf("round %d: %v without room (mode %d), then a %v", round, length, mode, end)
		if err := l.defect(); err != nil {
			return st, fmt.Errorf("%s: %w", at, err)
		}
		if err := g.open(ctx); err != nil {
			return st, fmt.Errorf("%s: open: %w", at, err)
		}
		eng := cypher.NewEngineWithOpened(g.o)
		if err := errors.Join(l.verify(eng, r, nil, nil), eng.Close()); err != nil {
			return st, fmt.Errorf("%s: %w", at, err)
		}
		lap("compared")
	}
	if err := g.close(ctx); err != nil {
		return st, fmt.Errorf("close: %w", err)
	}
	st.denied, st.refused, st.commits = g.denied.Load(), l.refused.Load(), l.commits.Load()
	return st, g.check(ctx)
}

// allLost reports whether every writer waits for a check to tell what it has.
func (l *load) allLost() bool {
	for _, w := range l.writers {
		if !w.lost.Load() {
			return false
		}
	}
	return true
}
