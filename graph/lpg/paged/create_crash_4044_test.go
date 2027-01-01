package paged_test

// Crash sweep of the creation of a store (rmp #4044). A creation that a crash cuts has
// acknowledged nothing. Every open after it creates the store, or says that the creation was
// never committed; it never reports a damaged store, whose advice is to restore a backup.
//
// Layer: short (one disk per case; the second creation is cut at every fifth change, from a
// random one on); soak (20 disks, every change).

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

var errFault4044 = errors.New("one operation fails")

// failing4044 is a process one of whose changes, the fault-th, fails, and that dies cut
// changes later (never when cut is 0): the creation it runs cleans up in between.
func failing4044(env *testfw.Env, fault, cut int64, crash func()) *life3992 {
	l := &life3992{c: faultfs.NewController(faultfs.Config{Rand: env.Fork()})}
	l.c.FailOn(func(op faultfs.Op) error {
		switch op.Kind {
		case faultfs.KindOpen, faultfs.KindRead, faultfs.KindStat, faultfs.KindSeek, faultfs.KindClose:
			return nil
		}
		if l.dead.Load() {
			return errDied3992
		}
		switch n := l.ops.Add(1); {
		case n == fault:
			return errFault4044
		case cut > 0 && n == fault+cut:
			l.at.Store(&op)
			l.dead.Store(true)
			l.begun(op)
			crash()
			return errDied3992
		}
		return nil
	})
	return l
}

// disk4044 returns a new disk and the directory of a store that is not there yet.
func disk4044(t *testing.T, env *testfw.Env) (d *simdisk.Disk, dir string) {
	t.Helper()
	d = simdisk.NewDisk(env.Rand().Uint64(), 0)
	root := filepath.Join(env.TempDir(), "sim")
	simRoot(t, d, root)
	return d, filepath.Join(root, "store")
}

// cleared4044 counts the opens that found a committed store with the mark and removed it.
var cleared4044 atomic.Int64

// marks4044 reports whether the store in dir has a WAL control file and the staging
// directory of its creation.
func marks4044(t *testing.T, d *simdisk.Disk, dir string) bool {
	t.Helper()
	names, err := d.PageFS().ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return slices.Contains(names, "wal.control") && slices.Contains(names, pagefile.StagingDir)
}

// attempt4044 opens the store in dir as process l. It returns the changes l made, and
// whether the creation is over: it succeeded, or the open called it uncommitted.
func attempt4044(ctx context.Context, t *testing.T, l *life3992, d *simdisk.Disk, dir, what string) (n int64, over bool) {
	t.Helper()
	left := marks4044(t, d, dir)
	o, err := l.open(ctx, d, dir)
	n = l.ops.Load()
	switch {
	case err == nil:
		if marks4044(t, d, dir) {
			t.Errorf("%s: the open leaves %s in a committed store", what, pagefile.StagingDir)
		} else if left {
			cleared4044.Add(1)
		}
		l.dead.Store(true)
		d.CrashHost()
		bury3992(o)
		return n, true
	case errors.Is(err, store.ErrUncommittedStore):
		return n, true
	case errors.Is(err, store.ErrCorruption) || !l.dead.Load() && !errors.Is(err, errFault4044):
		t.Errorf("%s: open = %v, want a new store or ErrUncommittedStore", what, err)
		return n, true
	}
	return n, false
}

// diskSeeds4044 is how many disks each case runs on: which of the changes that no fsync
// covers survive a power failure is drawn from the disk's seed.
func diskSeeds4044() int {
	if testfw.Layer() >= testfw.Soak {
		return 20
	}
	return 1
}

// step4044 is the distance between two cuts of the second creation.
func step4044() int64 {
	if testfw.Layer() >= testfw.Soak {
		return 1
	}
	return 5
}

// TestCreationCutTwice cuts a creation at every change, by a kill or by a power failure. If
// the next open begins another one, the power fails in that one too.
func TestCreationCutTwice(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	cases, second := 0, 0
	cleared := cleared4044.Load()
	run := func(first, next int64, kill bool) (n1, n2 int64) {
		d, dir := disk4044(t, env)
		crash, how := d.CrashHost, "power failure"
		if kill {
			crash, how = d.CrashProcess, "kill"
		}
		what := fmt.Sprintf("%s at change %d of the creation, power failure at change %d of the next open", how, first, next)
		cases++
		l1 := newLife3992(env.Fork(), first, crash)
		n1, over := attempt4044(ctx, t, l1, d, dir, what)
		if over {
			return n1, 0
		}
		l2 := newLife3992(env.Fork(), next, d.CrashHost)
		if n2, over = attempt4044(ctx, t, l2, d, dir, fmt.Sprintf("%s (%v)", what, l1)); over {
			return n1, n2
		}
		second++
		attempt4044(ctx, t, newLife3992(env.Fork(), 0, nil), d, dir, fmt.Sprintf("%s (%v, %v)", what, l1, l2))
		return n1, n2
	}
	for range diskSeeds4044() {
		for _, kill := range []bool{true, false} {
			for first := int64(1); ; first++ {
				var n1 int64
				for next := 1 + env.Rand().Int64N(step4044()); ; next += step4044() {
					var n2 int64
					if n1, n2 = run(first, next, kill); n2 < next || t.Failed() {
						break
					}
				}
				if n1 < first || t.Failed() {
					break
				}
			}
		}
	}
	if !t.Failed() && second < 50 {
		t.Errorf("only %d of %d cases cut a second creation: too few to prove anything", second, cases)
	}
	if cleared = cleared4044.Load() - cleared; !t.Failed() && cleared == 0 {
		t.Error("no case left the staging directory in a committed store")
	}
	t.Logf("%d cases, %d with a second creation cut, %d with the staging directory left in a committed store", cases, second, cleared)
}

// TestFailedCreationCutInItsCleanUp lets one change of a creation fail and then the power,
// at every change of the clean-up that follows.
func TestFailedCreationCutInItsCleanUp(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	cases := 0
	for range diskSeeds4044() {
		for fault := int64(1); ; fault++ {
			d, dir := disk4044(t, env)
			all, _ := attempt4044(ctx, t, failing4044(env, fault, 0, nil), d, dir, fmt.Sprintf("change %d fails", fault))
			if all < fault || t.Failed() {
				break
			}
			for cut := int64(1); fault+cut <= all; cut++ {
				d, dir := disk4044(t, env)
				l := failing4044(env, fault, cut, d.CrashHost)
				what := fmt.Sprintf("change %d fails, power failure %d changes later", fault, cut)
				if _, over := attempt4044(ctx, t, l, d, dir, what); !over {
					attempt4044(ctx, t, newLife3992(env.Fork(), 0, nil), d, dir, fmt.Sprintf("%s (%v)", what, l))
				}
				cases++
			}
		}
	}
	if !t.Failed() && cases < 200 {
		t.Errorf("only %d cases: too few to prove anything", cases)
	}
	t.Logf("%d cases", cases)
}

// TestRenameThatFailsAfterItWasMade: a file system can make a rename and report an error,
// as a network file system does when the answer is lost. The failed creation then takes back
// the control file it published, and the next open creates the store.
func TestRenameThatFailsAfterItWasMade(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	d, dir := disk4044(t, env)
	l := failing4044(env, 0, 0, nil)
	published := filepath.Join(dir, "wal.control")
	made := false
	l.c.FailOnSerial(func(op faultfs.Op) error {
		if made || op.Kind != faultfs.KindRename || op.Path != filepath.Join(dir, pagefile.StagingDir, "wal.control") {
			return nil
		}
		made = true
		if err := d.Rename(op.Path, published); err != nil {
			t.Error(err)
		}
		return errFault4044
	})
	if _, err := l.open(ctx, d, dir); !errors.Is(err, errFault4044) {
		t.Fatalf("open = %v, want the error of the rename", err)
	}
	if !made {
		t.Fatal("the creation did not publish its control file by a rename")
	}
	attempt4044(ctx, t, newLife3992(env.Fork(), 0, nil), d, dir, "after the failed creation")
}

// TestMarkThatStaysKeepsNoStoreShut: the staging directory of a committed store holds
// nothing the store needs, so an open that cannot remove it opens the store, and the next
// open removes it.
func TestMarkThatStaysKeepsNoStoreShut(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	d, dir := disk4044(t, env)
	staging := filepath.Join(dir, pagefile.StagingDir)
	open := func(removable bool) {
		t.Helper()
		l := newLife3992(env.Fork(), 0, nil)
		l.c.FailOn(func(op faultfs.Op) error {
			if !removable && op.Kind == faultfs.KindRemove && op.Path == staging {
				return fs.ErrPermission
			}
			return nil
		})
		o, err := l.open(ctx, d, dir)
		if err != nil {
			t.Fatalf("open with a staging directory that is removable=%v: %v", removable, err)
		}
		if err := set3992(ctx, o.Paged(), 1); err != nil {
			t.Error(err)
		}
		if err := o.CloseCtx(ctx); err != nil {
			t.Error(err)
		}
	}
	open(false) // the creation leaves it
	for range 2 {
		if !marks4044(t, d, dir) {
			t.Fatal("the staging directory is gone: the test proves nothing")
		}
		open(false)
	}
	open(true)
	if marks4044(t, d, dir) {
		t.Error("the staging directory stays after an open that could remove it")
	}
}
