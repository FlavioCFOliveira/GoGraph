package paged_test

import (
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
)

// TestRollbackAfterTheEndOfTheLogWasLost: an fsync of the log fails while a transaction commits,
// and the process is killed. The next process reads the whole log from the cache, and is killed at
// one of its own changes, in turn; then the lost pages leave the cache. If the second process built
// on them, a data page holds a version that the log does not know. The third one rolls the
// transaction back and finds a relationship version that no undo record of it produced
// (rmp #4050, seen once on a build without that correction).
func TestRollbackAfterTheEndOfTheLogWasLost(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	lost := 0
	for n := int64(1); ; n++ {
		d := simdisk.NewDisk(1, 0)
		root := filepath.Join(env.TempDir(), "sim")
		simRoot(t, d, root)
		dir := filepath.Join(root, "s")
		l := &life3992{c: faultfs.NewController(faultfs.Config{Rand: env.Fork()})}
		var armed, failed atomic.Bool
		l.c.FailOn(func(op faultfs.Op) error {
			switch op.Kind {
			case faultfs.KindOpen, faultfs.KindRead, faultfs.KindStat, faultfs.KindSeek, faultfs.KindClose:
				return nil
			}
			if failed.Load() {
				l.dead.Store(true)
				return errDied3992
			}
			if armed.Load() && op.Kind == faultfs.KindSync && strings.HasSuffix(op.Path, ".wal") {
				d.ArmSyncFaultForPath(op.Path)
				failed.Store(true)
			}
			return nil
		})
		o, err := l.open(ctx, d, dir)
		if err != nil {
			t.Fatal(err)
		}
		g := o.Paged()
		var a, b, e uint64
		if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) (err error) {
			if a, err = tx.CreateNode(ctx, nil, nil); err != nil {
				return err
			}
			if b, err = tx.CreateNode(ctx, nil, nil); err != nil {
				return err
			}
			e, err = tx.CreateRel(ctx, a, b, "T", 1, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		x, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		set := func(c string) {
			if err := x.SetRelProperty(ctx, e, "p", value.StringValue(strings.Repeat(c, 300))); err != nil {
				t.Fatal(err)
			}
		}
		set("1") // makes the undo record that the rollback comes to in the end
		// The rollback undoes these first. Its records make the log longer than it was before the
		// loss, so a page from the lost part no longer shows as newer than the log.
		for range 3000 {
			if _, err := x.CreateNode(ctx, []string{"M"}, nil); err != nil {
				t.Fatal(err)
			}
		}
		if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error { return tx.SetNodeProperty(ctx, a, "y", value.Int64Value(1)) }); err != nil {
			t.Fatal(err) // makes the first write of x durable
		}
		if err := g.Components().Checkpoint.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		set("2")
		armed.Store(true)
		_ = x.Commit(ctx)
		if !failed.Load() || d.LostPages() == 0 {
			t.Fatal("no lost page of the log")
		}
		l.dead.Store(true)
		d.CrashProcess()
		bury3992(o)

		// The second process reads the whole log, and ends at its change n.
		l2 := newLife3992(env.Fork(), n, func() { d.CrashProcess() })
		o2, _ := l2.open(ctx, d, dir)
		if !l2.dead.Load() {
			if o2 != nil {
				_ = o2.CloseCtx(ctx)
			}
			break
		}
		if o2 != nil {
			bury3992(o2)
		}
		// The lost pages leave the cache.
		if d.EvictLost(func(string, int64) bool { return true }) > 0 {
			lost++
		}
		o3, err := newLife3992(env.Fork(), 0, func() {}).open(ctx, d, dir)
		if err != nil {
			t.Errorf("killed at change %d (%v): the next open: %v", n, l2.at.Load(), err)
			continue
		}
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
			if st := o3.Paged().Components().Rollback.Stats(); st.Completed+st.Failed >= st.Losers {
				break
			}
		}
		if err := errors.Join(o3.Paged().Components().Rollback.Err(), o3.CloseCtx(ctx)); err != nil {
			t.Errorf("killed at change %d (%v): %v", n, l2.at.Load(), err)
			continue
		}
		rep, err := storecheck.Check(ctx, storecheck.Input{FS: d.PageFS(), WALFS: d.WALFS(), Dir: dir}, storecheck.LevelCrossRef)
		if err != nil || !rep.OK() {
			t.Errorf("killed at change %d (%v): %v, %v", n, l2.at.Load(), rep, err)
		}
	}
	if lost == 0 {
		t.Error("no page of the log was lost: the case is not tested")
	}
}
