package paged_test

// Crash sweep of the open (rmp #3992). An open reads files that the process before it
// may have written without an fsync. They are in the cache of the operating system
// only, and a power failure can still take them away. Whatever the open relies on it
// must make durable first: the end of the log, and the names of the segments.
//
// A process dies at some write or fsync of a workload, the creation of the store
// included. The power fails at some write or fsync of the next open, and again of the
// one after that. The store must then open, hold every acknowledged commit, and keep
// a commit made now over one more power failure.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

const nodes3992 = 60

var errDied3992 = errors.New("the process died")

// life3992 is one process: it opens the store on d and dies, by crash, just before its
// nth change of a file or a directory (never when n is 0).
type life3992 struct {
	c    *faultfs.Controller
	ops  atomic.Int64
	dead atomic.Bool
	at   atomic.Pointer[faultfs.Op]
	disk atomic.Pointer[simdisk.Disk] // of the last open
}

// begun tells the disk that the process dies in op.
func (l *life3992) begun(op faultfs.Op) {
	if d := l.disk.Load(); d != nil && op.Kind == faultfs.KindSync {
		d.SyncBegun(op.Path)
	}
}

func newLife3992(r *rand.Rand, n int64, crash func()) *life3992 {
	l := &life3992{c: faultfs.NewController(faultfs.Config{Rand: r})}
	l.c.FailOn(func(op faultfs.Op) error {
		switch op.Kind {
		case faultfs.KindOpen, faultfs.KindRead, faultfs.KindStat, faultfs.KindSeek, faultfs.KindClose:
			return nil
		}
		if l.dead.Load() {
			return errDied3992
		}
		if l.ops.Add(1) == n {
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

func (l *life3992) open(ctx context.Context, d *simdisk.Disk, dir string) (*store.Opened[int, int64], error) {
	l.disk.Store(d)
	return store.OpenPagedCtx(ctx, dir, store.Options[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}, &paged.Options{
		FS: l.c.PageFS(d.PageFS()), WALFS: l.c.WALFS(d.WALFS()), PageCacheBytes: paged.MinPageCacheBytes, Streams: 2,
		CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40,
	})
}

func (l *life3992) String() string {
	if op := l.at.Load(); op != nil {
		return op.String()
	}
	return "no crash"
}

// bury3992 releases what a dead process holds in memory. Its transactions never end, so
// the close does not wait for them, and it fails: the disk refuses the dead process.
func bury3992(o *store.Opened[int, int64]) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	_ = o.CloseCtx(ctx)
}

// set3992 writes v to every node in one transaction.
func set3992(ctx context.Context, g *paged.Graph[int, int64], v int64) error {
	return g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		for k := range nodes3992 {
			id, _, err := tx.MergeNode(ctx, k)
			if err != nil {
				return err
			}
			if err := tx.SetNodeProperty(ctx, id, "v", value.Int64Value(v)); err != nil {
				return err
			}
		}
		return nil
	})
}

// get3992 returns the value every node holds, 0 for an empty store.
func get3992(ctx context.Context, g *paged.Graph[int, int64]) (int64, error) {
	tx, err := g.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }() // it read only
	var all int64
	for k := range nodes3992 {
		var v int64
		id, ok, err := tx.NodeID(ctx, k)
		if err != nil {
			return 0, err
		}
		if ok {
			p, _, err := tx.View().NodePropertyOf(ctx, graph.NodeID(id), "v")
			if err != nil {
				return 0, err
			}
			v, _ = p.Int64()
		}
		if k == 0 {
			all = v
		} else if v != all {
			return 0, fmt.Errorf("node %d holds %d, node 0 holds %d", k, v, all)
		}
	}
	return all, nil
}

// case3992 is one run: the change at which each process dies, 0 for none.
type case3992 struct{ work, open1, open2 int64 }

// run3992 runs c and returns the changes that the three processes made before they
// died or ended, and those of the creation of the store.
func run3992(t *testing.T, env *testfw.Env, c case3992) (done case3992, created int64) {
	t.Helper()
	ctx := t.Context()
	d := simdisk.NewDisk(env.Rand().Uint64(), 0)
	root := filepath.Join(env.TempDir(), "sim")
	simRoot(t, d, root)
	dir := filepath.Join(root, "store")
	var acked, tried int64
	set := func(l *life3992, g *paged.Graph[int, int64]) {
		tried++
		if err := set3992(ctx, g, tried); err == nil && !l.dead.Load() {
			acked = tried
		}
	}
	// 1. The workload: creation, commits, a checkpoint, commits.
	work := newLife3992(env.Fork(), c.work, d.CrashProcess)
	if o, err := work.open(ctx, d, dir); err == nil {
		created = work.ops.Load()
		loser, err := o.Paged().Begin(ctx) // stays open: recovery rolls it back
		if err == nil {
			_, _ = loser.CreateNode(ctx, []string{"X"}, nil) // fails when the process dies in it
		}
		for i := range 5 {
			if i == 2 {
				_ = o.Paged().Components().Checkpoint.RunOnce(ctx) // fails when the process dies in it
			}
			set(work, o.Paged())
		}
		if !work.dead.Load() {
			work.dead.Store(true)
			d.CrashProcess()
		}
		bury3992(o)
	}
	done.work = work.ops.Load()
	// 2. Two opens, each cut by a power failure.
	var opens [2]*life3992
	for i, n := range [2]int64{c.open1, c.open2} {
		l := newLife3992(env.Fork(), n, d.CrashHost)
		opens[i] = l
		if o, err := l.open(ctx, d, dir); err == nil {
			l.dead.Store(true)
			d.CrashHost() // just after the open
			bury3992(o)
		} else if errors.Is(err, store.ErrUncommittedStore) && acked == 0 {
			return done, created // the creation was cut short: the open says so
		} else if !l.dead.Load() {
			t.Fatalf("open %d refused: %v\nworkload died at %v, open 1 at %v", i+1, err, work, opens[0])
		}
	}
	done.open1, done.open2 = opens[0].ops.Load(), opens[1].ops.Load()
	where := fmt.Sprintf("workload died at %v, open 1 at %v, open 2 at %v", work, opens[0], opens[1])
	// 3. The store is sound and holds every acknowledged commit; a commit made now stays.
	for i := range 2 {
		l := newLife3992(env.Fork(), 0, nil)
		o, err := l.open(ctx, d, dir)
		if errors.Is(err, store.ErrUncommittedStore) && acked == 0 {
			return done, created
		}
		if err != nil {
			t.Fatalf("open refused: %v\n%s", err, where)
		}
		v, err := get3992(ctx, o.Paged())
		if err != nil || v < acked || v > tried {
			t.Errorf("the store holds %d, %v, want %d to %d\n%s", v, err, acked, tried, where)
		}
		if i == 0 {
			tried = max(tried, v)
			set(l, o.Paged())
			if acked != tried {
				t.Errorf("a commit after the crashes failed\n%s", where)
			}
			d.CrashHost()
			bury3992(o)
			continue
		}
		if err := o.CloseCtx(ctx); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := storecheck.Check(ctx, storecheck.Input{FS: d.PageFS(), WALFS: d.WALFS(), Dir: dir}, storecheck.LevelCrossRef)
	if err != nil || !rep.OK() {
		t.Errorf("%v, %v\n%s", rep, err, where)
	}
	return done, created
}

// TestPowerFailureDuringOpenAfterKill lets the process die in the fsync of its last
// commit, and the power fail at every change of the next open in turn. Then it draws
// all three points at random.
func TestPowerFailureDuringOpenAfterKill(t *testing.T) {
	env := testfw.Begin(t)
	full, created := run3992(t, env, case3992{})
	r := env.Fork()
	run := func(c case3992) (done case3992) {
		t.Run(fmt.Sprintf("%d-%d-%d", c.work, c.open1, c.open2), func(t *testing.T) { done, _ = run3992(t, testfw.Begin(t), c) })
		return done
	}
	// The last change of the workload is the fsync of its last commit.
	for n := int64(1); ; n++ {
		if run(case3992{full.work, n, 0}).open1 < n || t.Failed() {
			if n < 20 && !t.Failed() {
				t.Fatalf("the open changed the disk %d times: too few to prove anything", n-1)
			}
			break
		}
	}
	for range testfw.AtLeast(r, 25) {
		c := case3992{1 + r.Int64N(full.work+1), 1 + r.Int64N(full.open1+20), 1 + r.Int64N(full.open1+20)}
		if r.IntN(8) != 0 { // most after the creation of the store
			c.work = created + 1 + r.Int64N(full.work-created+1)
		}
		run(c)
	}
}
