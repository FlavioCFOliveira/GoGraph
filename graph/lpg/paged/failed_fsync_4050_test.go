package paged_test

// A failed fsync loses the pages it should have written (rmp #4050): they can still be read,
// later fsyncs succeed without them, and a power failure takes them away. The next process
// must not take for durable what it reads. Here every fsync of a history fails in turn, of
// the log, the data files, the control file and the directories, and the power fails at some
// change of the next open, or later. No acknowledged commit may be lost, and neither may one
// that a later process has shown.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// fault4050 is what happens to one process, and how it ends.
type fault4050 struct {
	at     int64 // the change of the disk that is hit, 0 for none
	fsync  bool  // the first fsync from there on fails; else the process ends there
	after  int64 // changes from the failed fsync to the end of the process; negative: it goes on
	during bool  // a transaction commits while the fsync that fails is running
	power  bool  // the end is a power failure, not a kill
	evict  int   // quarters of the lost pages that have left the cache when the next process starts
}

func (f fault4050) String() string {
	s := fmt.Sprintf("change %d", f.at)
	if f.fsync {
		s = fmt.Sprintf("fsync fails at %d, end after %d, commit during %t", f.at, f.after, f.during)
	}
	return fmt.Sprintf("%s, power %t, evicted %d/4", s, f.power, f.evict)
}

// store4050 is a store on a simulated disk through the lives of several processes.
type store4050 struct {
	t            *testing.T
	env          *testfw.Env
	d            *simdisk.Disk
	dir          string
	acked, tried int64
	history      []string
	fresh        bool   // a copy that no open has returned yet
	refused      bool   // an open refused a fresh copy that may not be on the disk
	evicted      bool   // pages of a fresh copy that an fsync lost have left the cache
	noIdentity   bool   // the files have no identity
	onNames      func() // runs at every fsync of the directory of the data files
	lost         int    // pages that some failed fsync lost
}

// syncs4050 are the fsyncs of one process: the change and the path.
type sync4050 struct {
	at   int64
	path string
}

func open4050(t *testing.T, env *testfw.Env) *store4050 {
	t.Helper()
	s := &store4050{t: t, env: env, d: simdisk.NewDisk(env.Rand().Uint64(), 0)}
	s.d.SetDirSyncFaultLoses(true)
	root := filepath.Join(env.TempDir(), "sim")
	simRoot(t, s.d, root)
	s.dir = filepath.Join(root, "store")
	return s
}

// mayRefuse reports whether err refuses a fresh copy that may not be on the disk.
func (s *store4050) mayRefuse(err error) bool {
	return s.fresh && (s.evicted || errors.Is(err, store.ErrIOFailure) && strings.Contains(err.Error(), "copy the store again from its source"))
}

// anonymous4054 is a WAL filesystem whose files have no identity.
type anonymous4054 struct{ paged.WALFS }

func (s *store4050) open(ctx context.Context, l *life3992) (*store.Opened[int, int64], error) {
	if !s.noIdentity {
		return l.open(ctx, s.d, s.dir)
	}
	return store.OpenPagedCtx(ctx, s.dir, store.Options[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}, &paged.Options{
		FS: l.c.PageFS(s.d.PageFS()), WALFS: anonymous4054{l.c.WALFS(s.d.WALFS())}, PageCacheBytes: paged.MinPageCacheBytes, Streams: 2,
		CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40,
	})
}

func (s *store4050) fatalf(format string, args ...any) {
	s.t.Helper()
	s.t.Fatalf(format+"\n%s", append(args, strings.Join(s.history, "\n"))...)
}

// set commits the next value.
func (s *store4050) set(ctx context.Context, g *paged.Graph[int, int64], dead func() bool) error {
	s.tried++
	err := set3992(ctx, g, s.tried)
	if err == nil && !dead() {
		s.acked = s.tried
	}
	return err
}

// show reads the value, which must be an acknowledged one or one in doubt. It must stay now.
func (s *store4050) show(ctx context.Context, o *store.Opened[int, int64]) error {
	v, err := get3992(ctx, o.Paged())
	if err != nil {
		return err
	}
	if v < s.acked || v > s.tried {
		s.fatalf("the store holds %d, want %d to %d", v, s.acked, s.tried)
	}
	s.acked = v
	return nil
}

// life runs one process: it opens the store and commits, with two checkpoints between the
// commits. It returns the fsyncs, the number of changes, and that of the open. gone reports
// that the creation of the store was cut short.
func (s *store4050) life(f fault4050) (syncs []sync4050, all, open int64, gone bool) {
	t, ctx := s.t, s.t.Context()
	t.Helper()
	l := &life3992{c: faultfs.NewController(faultfs.Config{Rand: s.env.Fork()})}
	var (
		failed atomic.Bool
		inside atomic.Bool // the transaction of f.during runs
		end    atomic.Int64
		graph  atomic.Pointer[paged.Graph[int, int64]]
		mu     sync.Mutex // guards syncs and what while the store runs
		what   = "nothing"
	)
	setWhat := func(w string) {
		mu.Lock()
		defer mu.Unlock()
		what = w
	}
	die := func() {
		if f.power {
			s.d.CrashHost()
		} else {
			s.d.CrashProcess()
		}
	}
	// Not FailOnSerial: the commit of f.during runs inside the function and calls it again.
	l.c.FailOn(func(op faultfs.Op) error {
		switch op.Kind {
		case faultfs.KindOpen, faultfs.KindRead, faultfs.KindStat, faultfs.KindSeek, faultfs.KindClose:
			return nil
		}
		if l.dead.Load() {
			return errDied3992
		}
		n := l.ops.Add(1)
		if s.onNames != nil && op.Kind == faultfs.KindSyncDir && filepath.Base(op.Path) == "pages" {
			s.onNames()
		}
		isSync := op.Kind == faultfs.KindSync || op.Kind == faultfs.KindSyncDir
		if isSync && f.at == 0 {
			mu.Lock()
			syncs = append(syncs, sync4050{n, op.Path})
			mu.Unlock()
		}
		switch {
		case f.at == 0 || n < f.at || inside.Load():
			return nil
		case failed.Load():
			if e := end.Load(); e == 0 || n <= e {
				return nil
			}
		case f.fsync:
			if !isSync {
				return nil
			}
			setWhat(op.String())
			if g := graph.Load(); f.during && g != nil && strings.Contains(op.Path, "pages") {
				inside.Store(true)
				if err := s.set(ctx, g, l.dead.Load); err != nil {
					t.Errorf("a commit during the checkpoint: %v", err)
				}
				inside.Store(false)
				setWhat(op.String() + " with a commit in it")
			}
			if op.Kind == faultfs.KindSync {
				s.d.ArmSyncFaultForPath(op.Path)
			} else {
				s.d.ArmDirSyncFaultForPath(op.Path)
				s.d.ArmParentDirSyncFaultForPath(op.Path)
			}
			if f.after >= 0 {
				end.Store(l.ops.Load() + f.after)
			}
			failed.Store(true)
			return nil
		default:
			setWhat(op.String())
		}
		if l.dead.CompareAndSwap(false, true) {
			die()
		}
		return errDied3992
	})
	hit := func() bool { return failed.Load() || l.dead.Load() }
	o, err := s.open(ctx, l)
	open = l.ops.Load()
	s.history = append(s.history, "")
	defer func() {
		s.history[len(s.history)-1] = fmt.Sprintf("%v: hit %s; %d acknowledged, %d tried", f, what, s.acked, s.tried)
	}()
	switch {
	case errors.Is(err, store.ErrUncommittedStore) && s.acked == 0:
		return syncs, open, open, true // the open says that the creation was cut short
	case err != nil && !hit() && s.mayRefuse(err):
		s.refused = true
		return syncs, open, open, true
	case err != nil && !hit():
		s.fatalf("open refused: %v", err)
	case err == nil:
		s.fresh = false
		if n := o.PagedRecovery(); n != nil && n.Stats.Skipped != 0 {
			s.fatalf("recovery skipped %d changes because the page read looked newer", n.Stats.Skipped)
		}
		if err := s.show(ctx, o); err != nil && !hit() {
			s.fatalf("read: %v", err)
		}
		graph.Store(o.Paged())
		if loser, err := o.Paged().Begin(ctx); err == nil { // stays open: recovery rolls it back
			_, _ = loser.CreateNode(ctx, []string{"X"}, nil)
		}
		for i := range 4 {
			if i%2 == 1 {
				if err := o.Paged().Components().Checkpoint.RunOnce(ctx); err != nil && !hit() {
					s.fatalf("checkpoint: %v", err)
				}
			}
			if err := s.set(ctx, o.Paged(), l.dead.Load); err != nil {
				if !hit() {
					s.fatalf("commit: %v", err)
				}
				break
			}
		}
	}
	all = l.ops.Load()
	s.lost += s.d.LostPages()
	if l.dead.CompareAndSwap(false, true) {
		die()
	}
	if o != nil {
		bury3992(o)
	}
	s.d.ArmSyncFaultForPath("")
	s.d.ArmDirSyncFaultForPath("")
	s.d.ArmParentDirSyncFaultForPath("")
	r := s.env.Rand()
	if n := s.d.EvictLost(func(string, int64) bool { return r.IntN(4) < f.evict }); n > 0 && s.fresh {
		s.evicted = true
	}
	return syncs, all, open, false
}

// finish opens the store without faults: it holds what it must, a commit made now survives
// one more power failure, and the store is sound.
func (s *store4050) finish() {
	s.t.Helper()
	ctx := s.t.Context()
	if _, _, _, gone := s.life(fault4050{power: true}); gone {
		return
	}
	l := &life3992{c: faultfs.NewController(faultfs.Config{Rand: s.env.Fork()})}
	o, err := s.open(ctx, l)
	if err != nil {
		s.fatalf("last open refused: %v", err)
	}
	if err := s.show(ctx, o); err != nil {
		s.fatalf("last read: %v", err)
	}
	if err := o.CloseCtx(ctx); err != nil {
		s.fatalf("last close: %v", err)
	}
	rep, err := storecheck.Check(ctx, storecheck.Input{FS: s.d.PageFS(), WALFS: s.d.WALFS(), Dir: s.dir}, storecheck.LevelCrossRef)
	if err != nil || !rep.OK() {
		s.fatalf("%v, %v", rep, err)
	}
}

// TestPowerFailureAfterFailedFsync is the sweep.
func TestPowerFailureAfterFailedFsync(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	probe := open4050(t, env)
	syncs, _, created, _ := probe.life(fault4050{power: true})
	_, _, open, _ := probe.life(fault4050{power: true})
	probe.finish()
	run := func(name string, lives ...fault4050) (lost int) {
		t.Run(name, func(t *testing.T) {
			s := open4050(t, testfw.Begin(t))
			for _, f := range lives {
				if _, _, _, gone := s.life(f); gone {
					return
				}
			}
			s.finish()
			lost = s.lost
		})
		return lost
	}
	files := map[string]int{} // file to runs in which its fsync failed
	lost := 0
	for i, y := range syncs {
		rel := filepath.Base(y.path)
		data := strings.Contains(y.path, "pages") && y.at > created
		cases := []fault4050{{at: y.at, fsync: true}, {at: y.at, fsync: true, after: 1 + r.Int64N(4)}, {at: y.at, fsync: true, after: -1}}
		if data {
			cases = append(cases, fault4050{at: y.at, fsync: true, during: true}, fault4050{at: y.at, fsync: true, during: true, after: -1})
		}
		for j, f := range cases {
			f.evict = r.IntN(5) * r.IntN(2)
			points := []int64{max(0, r.Int64N(2*open)-open)} // half of them after commits
			if i == len(syncs)-1 && j == 0 || testfw.Layer() != testfw.Short {
				points = append(make([]int64, 0, open+5), 0)
				for n := range open + 4 {
					points = append(points, n+1) // every change of the open
				}
			}
			for _, n := range points {
				lost += run(fmt.Sprintf("%d-%s-%d-%d", y.at, rel, j, n), f, fault4050{at: n, power: true})
				files[rel]++
			}
			if t.Failed() {
				return
			}
		}
	}
	for _, want := range []string{"wal.control.tmp", "0000000000000001.wal"} {
		if files[want] == 0 {
			t.Errorf("no fsync of %s failed: %v", want, files)
		}
	}
	if len(files) < 10 || lost == 0 {
		t.Errorf("%d files, %d pages lost: too few to prove anything: %v", len(files), lost, files)
	}
	t.Logf("%d fsyncs, %d pages lost, runs per file: %v", len(syncs), lost, files)
	// Several processes, each with a fault of its own.
	for i := range testfw.AtLeast(r, 25) {
		var lives []fault4050
		for range 2 + r.IntN(3) {
			lives = append(lives, fault4050{
				at: 1 + r.Int64N(created+60), fsync: r.IntN(3) > 0, after: r.Int64N(6) - 1,
				during: r.IntN(2) == 0, power: r.IntN(3) == 0, evict: r.IntN(5) * r.IntN(2),
			})
		}
		run(fmt.Sprintf("drawn-%d", i), lives...)
	}
}
