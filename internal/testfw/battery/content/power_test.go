package content_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// opTimeout bounds the work of one store.
const opTimeout = 10 * time.Minute

// byLayer returns the value of the active layer.
func byLayer[T any](short, soak, nightly T) T {
	switch testfw.Layer() {
	case testfw.Nightly:
		return nightly
	case testfw.Soak:
		return soak
	}
	return short
}

// drawOptions draws engine options with a small cache and frequent checkpoints.
func drawOptions(t testing.TB, env *testfw.Env, frames ...int) *paged.Options {
	t.Helper()
	r := env.Rand()
	o, _ := engcfg.New(t, env).Paged()
	o.PageCacheBytes = int64(testfw.Pick(r, frames)) * 16384
	o.MemoryBudgetBytes = 0
	o.EvictionReserve, o.PrefetchQueueLen = 0, 0 // drawn for another cache size
	o.CheckpointWALBytes = testfw.Pick(r, []int64{32 << 10, 200 << 10, 1 << 20, 4 << 20})
	return &o
}

// powerStats counts what the stores of TestPowerLoss went through.
type powerStats struct {
	stores, ends, fsyncs, deceived, recoveries, backups int
	commits, unknown, snapshots                         int64
}

func (s *powerStats) add(o powerStats) {
	s.stores++
	s.ends += o.ends
	s.fsyncs += o.fsyncs
	s.deceived += o.deceived
	s.recoveries += o.recoveries
	s.backups += o.backups
	s.commits += o.commits
	s.unknown += o.unknown
	s.snapshots += o.snapshots
}

// TestPowerLoss: the package documentation describes it.
func TestPowerLoss(t *testing.T) {
	testfw.Begin(t)
	var total powerStats
	for i := range byLayer(2, 40, 400) {
		t.Run(fmt.Sprintf("store=%d", i), func(t *testing.T) {
			env := testfw.Begin(t)
			ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
			defer cancel()
			st, err := powerLoss(ctx, env, drawOptions(t, env, 64, 100, 256, 2048), noDefect)
			if err != nil {
				t.Fatal(err)
			}
			total.add(st)
		})
	}
	t.Logf("%d stores: %d crashes, %d after a failed fsync, %d of a process that began on lost pages, %d inside a recovery; %d backups compared; %d commits, %d unknown at a crash; %d snapshots",
		total.stores, total.ends, total.fsyncs, total.deceived, total.recoveries, total.backups, total.commits, total.unknown, total.snapshots)
	if t.Failed() || total.stores < 2 {
		return
	}
	if total.commits == 0 || total.unknown == 0 {
		t.Error("no commit was acknowledged, or none was under way at a crash: the test compared nothing")
	}
	if total.stores >= 20 && (total.fsyncs == 0 || total.deceived == 0 || total.recoveries == 0 || total.backups == 0) {
		t.Error("no fsync failed, no process began on lost pages, no recovery was cut, or no backup was compared")
	}
}

// powerLoss runs the load on one store of the simulated disk through some crashes.
func powerLoss(ctx context.Context, env *testfw.Env, opts *paged.Options, d defect) (st powerStats, err error) {
	r := env.Rand()
	g, err := newRig(env, "/content/store", opts, true, d)
	if err != nil {
		return st, err
	}
	if d == noDefect {
		defer func() {
			if err != nil {
				err = errors.Join(err, g.keepImage(env.TempDir()))
			}
		}()
	}
	defer func() { _ = g.close(ctx) }() // after an error; closed already otherwise
	l := newLoad(ctx, env, 4)
	l.long = r.IntN(2) == 0
	if err := g.open(ctx); err != nil {
		return st, fmt.Errorf("create: %w", err)
	}
	if err := prepare(ctx, g, l, r); err != nil {
		return st, err
	}
	at := "" // every crash so far
	for round := range testfw.IntBetween(r, 1, byLayer(2, 5, 5)) {
		bs, how, err := loadUntilCrash(ctx, env, g, l, round, &st)
		if round > 0 {
			at += "; "
		}
		at += fmt.Sprintf("%d. %s after %d commits", round+1, how, l.commits.Load())
		if err != nil {
			return st, fmt.Errorf("%s: %w", at, err)
		}
		if r.IntN(3) == 0 && d == noDefect {
			st.recoveries++
			how, err := cutRecovery(ctx, g, r)
			if err != nil {
				return st, fmt.Errorf("%s: the recovery that was to be cut: %w", at, err)
			}
			at += ", in the recovery a " + how
		}
		if err := g.open(ctx); err != nil {
			return st, fmt.Errorf("%s: open: %w", at, err)
		}
		eng := cypher.NewEngineWithOpened(g.o)
		if err := errors.Join(l.verify(eng, r, nil, nil), eng.Close()); err != nil {
			return st, fmt.Errorf("%s: %w", at, err)
		}
		for _, b := range bs {
			if err := b.compare(ctx, g, l, r); err != nil {
				return st, fmt.Errorf("%s: the backup made before it: %w", at, err)
			}
			st.backups++
		}
	}
	if err := g.close(ctx); err != nil {
		return st, fmt.Errorf("close: %w", err)
	}
	st.commits, st.unknown, st.snapshots = l.commits.Load(), l.unknown.Load(), l.snapshots.Load()
	return st, g.check(ctx)
}

// prepare creates the hubs and some indexes and constraints.
func prepare(ctx context.Context, g *rig, l *load, r *rand.Rand) error {
	eng := cypher.NewEngineWithOpened(g.o)
	if err := setup(ctx, eng); err != nil {
		return errors.Join(err, eng.Close())
	}
	for range r.IntN(12) {
		l.changeSchema(eng, r)
	}
	return errors.Join(l.defect(), eng.Close())
}

// backup is a backup made during the load, with the histories at its begin and its end.
type backup struct {
	dir      string
	from, to []int
}

// loadUntilCrash runs the load until some commits are made and ends the process, the machine,
// or an fsync and then the process.
func loadUntilCrash(ctx context.Context, env *testfw.Env, g *rig, l *load, round int, st *powerStats) (bs []backup, how string, err error) {
	r := env.Rand()
	l.crashed.Store(false)
	l.stop.Store(false)
	l.mayStop.Store(false)
	a, b := cypher.NewEngineWithOpened(g.o), cypher.NewEngineWithOpened(g.o)
	want := l.commits.Load() + int64(testfw.IntBetween(r, 20, byLayer(100, 300, 900)))
	failSync := g.defect == noDefect && r.IntN(2) == 0
	end := testfw.Pick(r, []crash{kill, power, torn, torn})
	if g.defect != noDefect {
		end = power
	}
	if g.deceived {
		// This process began on what a failed fsync of the one before had not written. Only a
		// power failure shows whether it built on that.
		g.deceived = false
		failSync, end = false, testfw.Pick(r, []crash{power, torn})
		st.deceived++
	}
	wait := l.start(env, a, b)
	done := make(chan struct{})
	delay, opened := time.Duration(r.IntN(60))*time.Millisecond, g.o
	if r.IntN(2) == 0 {
		go func() {
			defer close(done)
			time.Sleep(delay)
			from, _ := l.bounds()
			dir := filepath.Join(filepath.Dir(g.dir), fmt.Sprintf("backup%d", round))
			_, err := opened.BackupDir(ctx, dir, store.BackupOptions{})
			_, to := l.bounds()
			switch {
			case l.crashed.Load():
			case err == nil:
				bs = append(bs, backup{dir, from, to})
			case !l.mayStop.Load():
				l.fail("backup: %w", err)
			}
		}()
	} else {
		close(done)
	}
	for l.commits.Load() < want && !l.ending() {
		time.Sleep(200 * time.Microsecond)
	}
	how = end.String()
	if failSync && !l.ending() {
		l.mayStop.Store(true)
		g.armFsync(r, 20)
		for t0 := time.Now(); !g.fsyncFailed() && time.Since(t0) < 5*time.Second && !l.ending(); {
			time.Sleep(50 * time.Microsecond)
		}
		if g.fsyncFailed() {
			st.fsyncs++
		}
		if r.IntN(2) == 0 { // the process lives a little after the store has stopped
			time.Sleep(time.Duration(r.IntN(5)) * time.Millisecond)
		}
		if r.IntN(4) > 0 {
			end = kill // a power failure would hide the fault from the next process
		}
		how = "failed fsync, then " + end.String()
	}
	l.crashed.Store(true)
	st.ends++
	g.end(ctx, end, r)
	wait()
	<-done
	_ = errors.Join(a.Close(), b.Close()) // engines of a dead store
	return bs, how, l.defect()
}

// cutRecovery opens the store and crashes it at some operation of the recovery, or lets an
// fsync of the recovery fail and then kills the process.
func cutRecovery(ctx context.Context, g *rig, r *rand.Rand) (how string, err error) {
	if r.IntN(2) == 0 {
		how = "failed fsync and a "
		g.armFsync(r, 10)
	} else {
		g.left.Store(int64(testfw.IntBetween(r, 1, 200)))
		g.cut.Store(true)
	}
	if err := g.open(ctx); err != nil && !g.off.Load() && !g.fsyncFailed() {
		return how, err
	}
	c := testfw.Pick(r, []crash{kill, kill, power, torn})
	g.end(ctx, c, r)
	return how + c.String(), nil
}

// compare opens the backup and compares it with the histories between its begin and its end.
func (b backup) compare(ctx context.Context, g *rig, l *load, r *rand.Rand) error {
	o := g.opts
	o.FS, o.WALFS = g.disk.PageFS(), g.disk.WALFS()
	opened, err := store.OpenPagedCtx(ctx, b.dir, storeOptions(), &o)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	eng := cypher.NewEngineWithOpened(opened)
	return errors.Join(l.verify(eng, r, b.from, b.to), eng.Close(), opened.CloseCtx(ctx))
}
