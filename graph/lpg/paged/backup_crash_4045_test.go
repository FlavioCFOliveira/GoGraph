package paged_test

// Crash sweep of a backup (rmp #4045). An open of a backup that a crash cut says that the copy
// was not finished; it never reports a damaged store. A backup that was finished opens.
//
// Layer: short (every fourth change, from a random one on); soak (every change, 10 disks).

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// backup4045 makes a store and a backup of it. The fault-th change of the backup fails, 0 for
// none, and the process dies cut changes after that, 0 for never. It returns the changes the
// backup made, and what an open of the backup found.
func backup4045(ctx context.Context, t *testing.T, env *testfw.Env, fault, cut int64, kill bool) (changes int64, found string) {
	t.Helper()
	what := fmt.Sprintf("change %d fails, crash %d changes later (kill %v)", fault, cut, kill)
	d, dir := disk4044(t, env)
	dst := filepath.Join(filepath.Dir(dir), "backup")
	crash := d.CrashHost
	if kill {
		crash = d.CrashProcess
	}
	l := newLife3992(env.Fork(), 0, nil)
	o, err := l.open(ctx, d, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := set3992(ctx, o.Paged(), 7); err != nil {
		t.Fatal(err)
	}
	var n atomic.Int64
	// The mark goes when the backup is complete: a failure of that is none of the backup. Nor
	// is there one when this backup makes fewer changes than the one that was counted.
	failed := false
	l.c.FailOnSerial(func(op faultfs.Op) error {
		switch op.Kind {
		case faultfs.KindOpen, faultfs.KindRead, faultfs.KindStat, faultfs.KindSeek, faultfs.KindClose:
			return nil
		}
		if l.dead.Load() {
			return errDied3992
		}
		if !strings.HasPrefix(op.Path, dst) && op.Path != filepath.Dir(dst) {
			return nil // of the store itself
		}
		switch i := n.Add(1); {
		case i == fault:
			failed = op.Kind != faultfs.KindRemove || op.Path != filepath.Join(dst, pagefile.CopyDir)
			return errFault4044
		case cut > 0 && i == fault+cut:
			l.at.Store(&op)
			l.dead.Store(true)
			l.begun(op)
			crash()
			return errDied3992
		}
		return nil
	})
	_, err = o.BackupDir(ctx, dst, store.BackupOptions{})
	changes = n.Load()
	if !l.dead.Load() && (err != nil) != failed {
		t.Errorf("%s: backup = %v", what, err)
	}
	if !l.dead.Load() {
		l.dead.Store(true)
		d.CrashHost()
	}
	bury3992(o)
	names, err := d.PageFS().ReadDir(dst)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	if len(names) == 0 {
		return changes, "nothing"
	}
	l2 := newLife3992(env.Fork(), 0, nil)
	b, err := l2.open(ctx, d, dst)
	if err != nil {
		var u *store.UncommittedStoreError
		if !errors.As(err, &u) || !u.Copy || !errors.Is(err, store.ErrUncommittedStore) || !strings.Contains(err.Error(), "backup") || slices.Contains(names, "wal.control") {
			t.Errorf("%s: the directory holds %v; open = %v, want an unfinished copy", what, names, err)
		}
		return changes, "unfinished"
	}
	if v, err := get3992(ctx, b.Paged()); err != nil || v != 7 {
		t.Errorf("%s: the backup holds %d, %v, want 7", what, v, err)
	}
	if after, err := d.PageFS().ReadDir(dst); err != nil || slices.Contains(after, pagefile.CopyDir) {
		t.Errorf("%s: the open leaves %s: %v, %v", what, pagefile.CopyDir, after, err)
	}
	if err := b.CloseCtx(ctx); err != nil {
		t.Error(err)
	}
	return changes, "whole"
}

func TestBackupCutByACrash(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	disks, step := 1, int64(4)
	if testfw.Layer() >= testfw.Soak {
		disks, step = 10, 1
	}
	all, found := backup4045(ctx, t, env, 0, 0, false)
	if found != "whole" || all < 20 {
		t.Fatalf("a backup with %d changes is %s", all, found)
	}
	count := map[string]int{}
	for range disks {
		for _, kill := range []bool{false, true} {
			for cut := 1 + env.Rand().Int64N(step); cut <= all && !t.Failed(); cut += step {
				_, found := backup4045(ctx, t, env, 0, cut, kill)
				count[found]++
			}
		}
		// A backup that fails cleans up, and the crash comes meanwhile.
		for fault := 1 + env.Rand().Int64N(step); fault <= all && !t.Failed(); fault += step {
			end, _ := backup4045(ctx, t, env, fault, 0, false)
			for cut := 1 + env.Rand().Int64N(step); fault+cut <= end && !t.Failed(); cut += step {
				_, found := backup4045(ctx, t, env, fault, cut, false)
				count["clean-up: "+found]++
			}
		}
	}
	if !t.Failed() && (count["unfinished"] == 0 || count["clean-up: unfinished"] == 0) {
		t.Errorf("no unfinished backup was opened: %v", count)
	}
	t.Logf("a backup makes %d changes; %v", all, count)
}
