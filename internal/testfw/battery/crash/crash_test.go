package crash_test

// The in-process crash and recovery loop and its durability detector (sprint
// 384 task 3658).
//
// Layer: short (20 cycles); soak (500 cycles); nightly (10 000 cycles). Under
// the gograph_testpoint tag half of the cycles crash at a named test point.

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

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// Sizes and bounds of the loop.
const (
	// cycleTxs is the base workload length of one cycle (testfw.AtLeast).
	cycleTxs = 20
	// maxValueBytes bounds one property value of the workload, so that the
	// pages and the WAL grow past the small checkpoint trigger.
	maxValueBytes = 2000
	// cutOpsPerTx scales the operation-count crash point: it is drawn in
	// [1, cutOpsPerTx·len(workload)], so most cycles crash mid-workload and
	// some after it.
	cutOpsPerTx = 6
	// recoveryCutOps bounds the operation count of a crash inside recovery.
	recoveryCutOps = 120
	// maxCrashes bounds the crashes of one store.
	maxCrashes = 3
	// maxParallel bounds the cycles that run at once (host cap of CLAUDE.md).
	maxParallel = 8
	// opTimeout bounds the operations of one cycle.
	opTimeout = 5 * time.Minute
)

// layerSizes returns the cycle and kill counts of the active layer.
func layerSizes() (cycles, kills int) {
	switch testfw.Layer() {
	case testfw.Nightly:
		return 10_000, 1_000
	case testfw.Soak:
		return 500, 200
	}
	return 20, 5
}

// ctxFor returns a context bounded by opTimeout, cancelled at the test's end.
func ctxFor(tb testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	tb.Cleanup(cancel)
	return ctx
}

// errKilled is the error every filesystem operation of a store returns after
// its simulated kill.
var errKilled = errors.New("crash battery: process killed")

// killSwitch kills a store's I/O at a chosen filesystem operation or test
// point: from then on every operation but Close fails, as after a kill -9,
// until reset. It is safe for concurrent use.
type killSwitch struct {
	left   atomic.Int64
	armed  atomic.Bool
	dead   atomic.Bool
	byHook atomic.Bool
	// hookOn admits the test-point hook: only while workload steps run, so a
	// hit drawn but not reached cannot kill a recovery check or the close.
	hookOn atomic.Bool

	// With disk set, armFsync makes an fsync fail, of a file or a directory, with the loss
	// of what it should have written (simdisk's rule for a failed fsync).
	disk   *simdisk.Disk
	fsync  atomic.Bool
	after  atomic.Int64 // operations from the failure to the kill; negative: no kill
	failed atomic.Bool  // the fsync has failed
}

// newKillSwitch returns a kill switch wired into c.
func newKillSwitch(c *faultfs.Controller) *killSwitch {
	k := &killSwitch{}
	c.FailOn(k.check)
	return k
}

// check is the faultfs FailOn function.
func (k *killSwitch) check(op faultfs.Op) error {
	if op.Kind == faultfs.KindClose {
		return nil
	}
	if k.dead.Load() {
		return errKilled
	}
	if k.armed.Load() && k.left.Add(-1) <= 0 {
		if k.fsync.Load() {
			if op.Kind == faultfs.KindSync || op.Kind == faultfs.KindSyncDir {
				k.failFsync(op)
			}
			return nil
		}
		if k.disk != nil && op.Kind == faultfs.KindSync {
			k.disk.SyncBegun(op.Path)
		}
		k.dead.Store(true)
		return errKilled
	}
	return nil
}

// armFsync makes the first fsync from the n-th operation on fail; the I/O is killed after
// operations later, or never when after is negative.
func (k *killSwitch) armFsync(n, after int64) {
	k.after.Store(after)
	k.fsync.Store(true)
	k.arm(n)
}

// failFsync makes the disk fail op, an fsync.
func (k *killSwitch) failFsync(op faultfs.Op) {
	if !k.fsync.CompareAndSwap(true, false) {
		return
	}
	if op.Kind == faultfs.KindSync {
		k.disk.ArmSyncFaultForPath(op.Path)
	} else { // the path of a data-file directory is its own, of the log it is the child
		k.disk.ArmDirSyncFaultForPath(op.Path)
		k.disk.ArmParentDirSyncFaultForPath(op.Path)
	}
	k.failed.Store(true)
	if n := k.after.Load(); n >= 0 {
		k.left.Store(n + 1)
	} else {
		k.armed.Store(false)
	}
}

// faulted reports whether an error of the store is expected.
func (k *killSwitch) faulted() bool { return k.dead.Load() || k.failed.Load() }

// arm kills the I/O at the n-th operation from now.
func (k *killSwitch) arm(n int64) {
	k.left.Store(n)
	k.armed.Store(true)
}

// kill kills the I/O now; it is the test-point hook.
func (k *killSwitch) kill() {
	if !k.hookOn.Load() {
		return
	}
	k.byHook.Store(true)
	k.dead.Store(true)
}

// reset revives the I/O and disarms the switch.
func (k *killSwitch) reset() {
	k.armed.Store(false)
	k.dead.Store(false)
	k.fsync.Store(false)
	k.failed.Store(false)
	if k.disk != nil {
		k.disk.ArmSyncFaultForPath("")
		k.disk.ArmDirSyncFaultForPath("")
		k.disk.ArmParentDirSyncFaultForPath("")
	}
}

// cycleConfig shapes one cycle.
type cycleConfig struct {
	// backend pins the storetest backend ("" draws it).
	backend string
	// kinds pins the crash kinds (nil draws them per backend).
	kinds []storetest.CrashKind
	// lie makes every WAL fsync report success without reaching the disk.
	lie bool
	// noCut crashes only after the whole workload: no operation-count or
	// test-point kill, no crash inside recovery, the default checkpoint
	// trigger.
	noCut bool
}

// cycleStats counts what one or more cycles exercised.
type cycleStats struct {
	cycles, crashes, killed, recoveryCrashes, inFlight, survived int
	fsyncs, lost                                                 int // failed fsyncs, and pages they had lost at a crash
	pointsFired                                                  map[string]int
}

// add accumulates o.
func (s *cycleStats) add(o cycleStats) {
	s.cycles += o.cycles
	s.crashes += o.crashes
	s.killed += o.killed
	s.recoveryCrashes += o.recoveryCrashes
	s.inFlight += o.inFlight
	s.survived += o.survived
	s.fsyncs += o.fsyncs
	s.lost += o.lost
	for p, n := range o.pointsFired {
		if s.pointsFired == nil {
			s.pointsFired = map[string]int{}
		}
		s.pointsFired[p] += n
	}
}

// TestCrashRecoveryLoop runs the cycles of the layer. Each cycle opens a
// storetest store with a small checkpoint trigger, runs a mirrored workload
// of at least cycleTxs transactions, and crashes it up to maxCrashes times at
// drawn operation counts or test points, with a second crash inside half of
// the recoveries; after each recovery the store must equal the acknowledged
// model version, or that version plus the transaction in flight.
func TestCrashRecoveryLoop(t *testing.T) {
	testfw.Begin(t)
	cycles, _ := layerSizes()
	var mu sync.Mutex
	var total cycleStats
	t.Run("cycles", func(t *testing.T) {
		testfw.Begin(t)
		sem := make(chan struct{}, maxParallel)
		for i := range cycles {
			t.Run(fmt.Sprintf("cycle=%d", i), func(t *testing.T) {
				env := testfw.Begin(t)
				if !testPoints {
					env.Parallel()
					sem <- struct{}{}
					t.Cleanup(func() { <-sem }) // after the store's epilogue
				}
				var st cycleStats
				runGated(t, func(tb testing.TB) { st = crashCycle(tb, env, cycleConfig{}) })
				mu.Lock()
				total.add(st)
				mu.Unlock()
			})
		}
	})
	t.Logf("%d cycles: %d crashes (%d killed mid-workload, %d inside recovery), %d failed fsyncs (%d pages lost), %d commits in flight (%d found applied); test points fired: %v",
		total.cycles, total.crashes, total.killed, total.recoveryCrashes, total.fsyncs, total.lost, total.inFlight, total.survived, total.pointsFired)
	if t.Failed() {
		return
	}
	// Coverage of the run, asserted only over enough cycles (a reproduction
	// filtered to one cycle runs one).
	if total.cycles >= 10 && total.killed == 0 {
		t.Errorf("no crash was injected mid-workload in %d cycles: the kill switch was never reached", total.cycles)
	}
	if testPoints && total.cycles >= 10 && len(total.pointsFired) == 0 {
		t.Errorf("no named test point fired in %d cycles", total.cycles)
	}
}

// drawKind draws a crash kind: the pinned ones, else process, host or torn
// host on simdisk and process on the operating system.
func drawKind(env *testfw.Env, s *storetest.Store[string, int64], cfg *cycleConfig) storetest.CrashKind {
	r := env.Rand()
	switch {
	case cfg.kinds != nil:
		return testfw.Pick(r, cfg.kinds)
	case s.Disk() == nil:
		return storetest.CrashProcess
	}
	return testfw.Pick(r, []storetest.CrashKind{storetest.CrashProcess, storetest.CrashHost, storetest.CrashHostTorn})
}

// crashCycle is one cycle; the package documentation describes it.
func crashCycle(tb testing.TB, env *testfw.Env, cfg cycleConfig) cycleStats {
	tb.Helper()
	ctx := ctxFor(tb)
	r := env.Rand()
	var opts []storetest.Option
	if cfg.backend != "" {
		opts = append(opts, storetest.WithBackend(cfg.backend))
	}
	if !cfg.noCut {
		cp := int64(testfw.IntBetween(r, 16<<10, 256<<10))
		opts = append(opts, storetest.WithTune(func(o *paged.Options) { o.CheckpointWALBytes = cp }))
		env.AddNote(fmt.Sprintf("crash.checkpointWALBytes=%d", cp))
	}
	s := storetest.Open[string, int64](tb, env, opts...)
	if cfg.lie {
		walBase := filepath.Join(s.Dir(), paged.WALFileName)
		s.Faults().LieOnSync(func(p string) bool { return strings.HasPrefix(p, walBase) })
	}
	k := newKillSwitch(s.Faults())
	if k.disk = s.Disk(); k.disk != nil {
		k.disk.SetDirSyncFaultLoses(true)
	}
	mi := newMirror()
	mi.g = s.Graph()
	w := workload(r, testfw.AtLeast(r, cycleTxs), maxValueBytes)
	st := cycleStats{cycles: 1}
	// arm draws a crash within n operations; on a simulated disk a third of them begin
	// with a failed fsync.
	arm := func(n int) {
		at := int64(testfw.IntBetween(r, 1, n))
		if k.disk != nil && r.IntN(3) == 0 {
			// Half of them end in the fsync itself: a writer that lives on cuts the log.
			after := int64(testfw.IntBetween(r, -1, 6))
			if r.IntN(2) == 0 {
				after = 0
			}
			k.armFsync(at, after)
			return
		}
		k.arm(at)
	}
	// crash crashes the store. After a failed fsync it is a kill more often than not, since a
	// power failure hides the fault from the next process, and what the fsync lost may leave
	// the cache before that process reads it.
	var last storetest.CrashKind
	crash := func(kind storetest.CrashKind) {
		if k.failed.Load() {
			st.fsyncs++
			st.lost += k.disk.LostPages()
			if cfg.kinds == nil && r.IntN(2) == 0 {
				kind = storetest.CrashProcess
			}
		}
		s.Crash(kind)
		last = kind
		k.reset()
		if k.disk != nil && k.disk.LostPages() > 0 {
			share := max(0, r.IntN(8)-3) // in quarters
			k.disk.EvictLost(func(string, int64) bool { return r.IntN(4) < share })
		}
	}
	point := ""
	if !cfg.noCut && testPoints && r.IntN(2) == 0 {
		point = installCrashPoint(tb, env, r, k.kill)
		env.AddNote("crash.point=" + point)
	}
	for i := 0; ; {
		if !cfg.noCut && (point == "" || st.crashes > 0) {
			arm(cutOpsPerTx * len(w))
		}
		k.hookOn.Store(true)
		for i < len(w) && !k.dead.Load() {
			out, err := mi.step(ctx, i, &w[i])
			if isMismatch(err) {
				tb.Fatalf("%v", err)
			}
			if out == committed || out == rolledBack {
				i++
			}
			if err != nil {
				if !k.faulted() {
					tb.Fatalf("step %d ended %s with no crash injected: %v", i, out, err)
				}
				if out == inFlight {
					st.inFlight++
				}
				break
			}
		}
		k.hookOn.Store(false)
		if k.dead.Load() {
			st.killed++
			if k.byHook.Swap(false) {
				st.pointsFired = map[string]int{point: 1}
			}
		}
		kind := drawKind(env, s, &cfg)
		crash(kind)
		st.crashes++
		when := fmt.Sprintf("crash %d (%s) after step %d", st.crashes, last, i)
		if !cfg.noCut && r.IntN(2) == 0 {
			st.recoveryCrashes++
			arm(recoveryCutOps)
			if err := s.Reopen(ctx); err != nil && !k.faulted() {
				tb.Fatalf("%s: recovery failed with no crash injected: %v", when, err)
			}
			kind2 := drawKind(env, s, &cfg)
			crash(kind2)
			when += fmt.Sprintf(", then a %s crash inside recovery", last)
		}
		if err := s.Reopen(ctx); err != nil {
			tb.Fatalf("%s: reopen: %v", when, err)
		}
		mi.g = s.Graph()
		awaitRollbacks(ctx, tb, mi.g)
		if mi.resolve(ctx, tb, when) {
			st.survived++
			i++
		}
		if tb.Failed() || i >= len(w) || st.crashes >= maxCrashes {
			break
		}
	}
	if err := s.Close(ctx); err != nil {
		tb.Fatalf("close: %v", err)
	}
	return st
}

// TestDurabilityDetector: with every WAL fsync answered without reaching the
// disk, the loop's power loss after the workload loses acknowledged commits
// and the cycle fails; the same cycle with honest fsyncs passes.
func TestDurabilityDetector(t *testing.T) {
	testfw.Begin(t)
	for _, lie := range []bool{false, true} {
		t.Run(fmt.Sprintf("lie=%t", lie), func(t *testing.T) {
			env := testfw.Begin(t)
			rec := runInner(t, func(tb testing.TB) {
				crashCycle(tb, env, cycleConfig{
					backend: storetest.BackendSim, kinds: []storetest.CrashKind{storetest.CrashHost}, lie: lie, noCut: true,
				})
			})
			out := rec.output()
			if lie != rec.Failed() || (lie && !strings.Contains(out, "Durability")) {
				t.Fatalf("lie=%t: failed=%v, want failed=%v with a Durability finding:\n%s", lie, rec.Failed(), lie, out)
			}
		})
	}
}
