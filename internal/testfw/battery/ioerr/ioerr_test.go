package ioerr_test

// The I/O-error loop, the disk-full loop and the WAL fsync failure (sprint 384
// task 3659).
//
// Classification of an error a workload step returns, tested with errors.Is
// in this order:
//
//	class              sentinel                         defined by
//	fail-stop          store.ErrStoreUnavailable        store package errors: "a store stopped by a fail-stop;
//	                                                    every later operation returns it until the store is
//	                                                    closed and reopened"; a fail-stop error wraps it and its
//	                                                    cause (store.ErrCorruption, store.ErrIOFailure,
//	                                                    wal.ErrDurabilityFailed); paged.Tx.Commit: "A durability
//	                                                    failure fail-stops the store"; wal.ErrDurabilityFailed:
//	                                                    the poisoned WAL refuses every later append and sync
//	transaction-level  store.ErrIOFailure               store package errors: a data-file I/O failure, a database
//	                                                    error that paged.Graph.stopIfFatal returns unchanged
//	transaction-level  store.ErrDiskFull                store package errors: transient, "nothing acknowledged
//	                                                    was lost"
//	transaction-level  store.ErrCacheExhausted          store package errors: transient
//	transaction-level  memtrack.ErrPoolExhausted,       store package errors ("reused classes"): transient /
//	                   memtrack.ErrStatementExceeded    client error
//	transaction-level  mvcc.ErrSerializationConflict,   store package errors ("reused classes"): transient
//	                   mvcc.ErrSnapshotTooOld
//	transaction-level  paged.ErrTxTooLarge              paged.Tx.Commit: rolled back, "the store stays usable"
//	unclassified       anything else                    fails the test, printing the error
//
// A transaction-level error passes when, with faults disarmed, the next
// transaction succeeds and the store equals the acknowledged model version
// (the failed transaction left nothing). A fail-stop passes when two later
// writes fail with store.ErrStoreUnavailable, the store closes (an error from
// Close is accepted when it carries the fail-stop or the injected fault:
// store.DB.CloseCtx "returns the error that matters for durability", and the
// final checkpoint of a stopped store cannot run) and the reopened store
// equals the acknowledged model version or that version plus the change in
// flight.
//
// Layer: short (30 cycles per loop); soak (1 000).

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Sizes and bounds.
const (
	// cycleTxs is the base workload length of one error-loop cycle.
	cycleTxs = 20
	// maxValueBytes bounds one property value of the error loop.
	maxValueBytes = 2000
	// diskFullCyclesPerRow is the number of quota cycles of one disk-full row.
	diskFullCyclesPerRow = 10
	// diskFullTxsPerCycle is the workload length per disk-full cycle.
	diskFullTxsPerCycle = 6
	// diskFullValueBytes bounds one property value of the disk-full loop,
	// so that a cycle's writes can exceed its headroom.
	diskFullValueBytes = 8000
	// walSyncRows is the number of WAL fsync failure rows.
	walSyncRows = 4
	// minRate and maxRate bound a drawn per-class error rate.
	minRate, maxRate = 0.001, 0.05
	// maxParallel bounds the rows that run at once (host cap of CLAUDE.md).
	maxParallel = 8
	// opTimeout bounds the operations of one row.
	opTimeout = 5 * time.Minute
)

// loopCycles returns the cycles per loop of the active layer.
func loopCycles() int {
	if testfw.Layer() >= testfw.Soak {
		return 1_000
	}
	return 30
}

// ctxFor returns a context bounded by opTimeout, cancelled at the test's end.
func ctxFor(tb testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	tb.Cleanup(cancel)
	return ctx
}

// errClass is the class of an error a step returned.
type errClass uint8

const (
	classUnknown errClass = iota
	classTxn
	classFailStop
)

// String names the class.
func (c errClass) String() string {
	switch c {
	case classTxn:
		return "transaction-level"
	case classFailStop:
		return "fail-stop"
	}
	return "unclassified"
}

// txnLevel are the transaction-level sentinels of the classification table.
var txnLevel = []error{
	store.ErrIOFailure, store.ErrDiskFull, store.ErrCacheExhausted,
	memtrack.ErrPoolExhausted, memtrack.ErrStatementExceeded,
	mvcc.ErrSerializationConflict, mvcc.ErrSnapshotTooOld, paged.ErrTxTooLarge,
}

// classify returns the class of err per the classification table.
func classify(err error) errClass {
	if errors.Is(err, store.ErrStoreUnavailable) {
		return classFailStop
	}
	for _, s := range txnLevel {
		if errors.Is(err, s) {
			return classTxn
		}
	}
	return classUnknown
}

// closeErrAllowed reports whether err is an acceptable result of closing a
// fail-stopped store (see the file comment).
func closeErrAllowed(err error) bool {
	return errors.Is(err, store.ErrStoreUnavailable) || errors.Is(err, faultfs.ErrInjected) ||
		errors.Is(err, wal.ErrDurabilityFailed) || errors.Is(err, store.ErrIOFailure)
}

// findingPagerStop names the product defect a row's final close can meet:
// a page-cache fail-stop that transaction admission does not observe.
const findingPagerStop = "rmp #3742 (page-cache fail-stop not propagated to transaction admission)"

// findingUnwrappedDurability names the product defect of a WAL durability
// failure returned without store.ErrStoreUnavailable (seen from CreateIndex).
const findingUnwrappedDurability = "rmp #3743 (CreateIndex durability failure not wrapped as fail-stop)"

// findingFalseUnique names the unexplained UNIQUE violation of an operation
// the workload did not label as failing, seen after I/O faults.
const findingFalseUnique = "rmp #3746 (unexpected UNIQUE violation after I/O faults)"

// findingRecoveryStall names the product defect of a recovery after a
// data-file fail-stop that runs until its context expires.
const findingRecoveryStall = "rmp #3745 (recovery stalls after a data-file fail-stop)"

// errProbe rolls a probe write back.
var errProbe = errors.New("ioerr: probe rolled back")

// probeWrite runs a write transaction that creates one node and rolls back;
// it returns nil when the store accepted the write.
func probeWrite(ctx context.Context, g *paged.Graph[string, int64]) error {
	err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		if _, err := tx.CreateNode(ctx, []string{"Probe"}, nil); err != nil {
			return err
		}
		return errProbe
	})
	if errors.Is(err, errProbe) {
		return nil
	}
	return err
}

// rateFaults injects syscall.EIO into the operations of a store at
// per-class rates, through a faultfs FailOn function, while armed. It is
// safe for concurrent use.
type rateFaults struct {
	mu    sync.Mutex
	r     *rand.Rand // guarded by mu
	p     map[faultfs.Kind]float64
	armed atomic.Bool
}

// faultKinds are the operation classes faultfs.Rates covers.
var faultKinds = []faultfs.Kind{
	faultfs.KindOpen, faultfs.KindRead, faultfs.KindWrite, faultfs.KindSync,
	faultfs.KindSyncDir, faultfs.KindTruncate, faultfs.KindRename, faultfs.KindRemove,
}

// newRateFaults draws a non-empty set of operation classes, each with a rate
// in [minRate, maxRate], and wires the injector into c, disarmed.
func newRateFaults(env *testfw.Env, c *faultfs.Controller) *rateFaults {
	r := env.Rand()
	x := &rateFaults{r: env.Fork(), p: map[faultfs.Kind]float64{}}
	for len(x.p) == 0 {
		for _, k := range faultKinds {
			if r.IntN(2) == 0 {
				x.p[k] = minRate + r.Float64()*(maxRate-minRate)
			}
		}
	}
	var b strings.Builder
	for _, k := range faultKinds {
		if p, ok := x.p[k]; ok {
			fmt.Fprintf(&b, "%s=%.4f ", k, p)
		}
	}
	env.AddNote("ioerr.rates{" + strings.TrimSpace(b.String()) + "}")
	c.FailOn(x.check)
	return x
}

// check is the FailOn function.
func (x *rateFaults) check(op faultfs.Op) error {
	if !x.armed.Load() {
		return nil
	}
	p, ok := x.p[op.Kind]
	if !ok {
		return nil
	}
	x.mu.Lock()
	hit := x.r.Float64() < p
	x.mu.Unlock()
	if hit {
		return syscall.EIO
	}
	return nil
}

// loopStats counts the classified errors of one or more rows.
type loopStats struct {
	rows, txn, failStop, injected int
}

func (s *loopStats) add(o loopStats) {
	s.rows++
	s.txn += o.txn
	s.failStop += o.failStop
	s.injected += o.injected
}

// handleFault classifies err, which step i returned with outcome out while
// faults were armed (the caller has disarmed them), and checks the class's
// contract. It advances *i past a step the store holds.
func handleFault(ctx context.Context, tb testing.TB, s *storetest.Store[string, int64], mi *mirror, w []randgen.Tx, i *int, out outcome, err error, st *loopStats) {
	tb.Helper()
	switch classify(err) {
	case classFailStop:
		st.failStop++
		recoverFailStop(ctx, tb, s, mi, i, err)
	case classTxn:
		st.txn++
		if p := mi.pend; p != nil {
			// A transaction-level commit error leaves nothing: checked below
			// against the acknowledged version.
			mi.pend = nil
			p.drop()
		}
		if *i < len(w) {
			out2, err2 := mi.step(ctx, *i, &w[*i])
			if isMismatch(err2) {
				tb.Fatalf("%v", err2)
			}
			if out2 == committed || out2 == rolledBack {
				*i++
			}
			if err2 != nil {
				if classify(err2) != classFailStop {
					tb.Fatalf("step %d failed with the transaction-level error %v; with faults disarmed the next transaction failed with %v", *i, err, err2)
				}
				// A background operation (checkpoint, purge, rollback) met a
				// fault and stopped the store meanwhile.
				st.failStop++
				recoverFailStop(ctx, tb, s, mi, i, err2)
				return
			}
		}
		mi.resolve(ctx, tb, fmt.Sprintf("after the transaction-level error %v", err))
	default:
		if errors.Is(err, index.ErrConstraintViolation) {
			tb.Logf("step %d (%s): %v", *i, out, err)
			testfw.AwaitsFix(tb, findingFalseUnique)
		}
		if errors.Is(err, wal.ErrDurabilityFailed) {
			tb.Logf("step %d (%s): %v", *i, out, err)
			testfw.AwaitsFix(tb, findingUnwrappedDurability)
		}
		tb.Fatalf("step %d (%s) returned an error matching no documented class: %v", *i, out, err)
	}
}

// recoverFailStop checks the fail-stop contract after err, then closes and
// reopens the store and resolves the change in flight.
func recoverFailStop(ctx context.Context, tb testing.TB, s *storetest.Store[string, int64], mi *mirror, i *int, err error) {
	tb.Helper()
	for range 2 {
		if perr := probeWrite(ctx, mi.g); !errors.Is(perr, store.ErrStoreUnavailable) {
			tb.Fatalf("step %d failed with the fail-stop error %v, but a later write returned %v, want store.ErrStoreUnavailable", *i, err, perr)
		}
	}
	if cerr := s.Close(ctx); cerr != nil && !closeErrAllowed(cerr) {
		tb.Fatalf("close of the store fail-stopped by %v: %v", err, cerr)
	}
	if rerr := s.Reopen(ctx); rerr != nil {
		if errors.Is(rerr, context.DeadlineExceeded) {
			tb.Logf("reopen after the fail-stop %v: %v", err, rerr)
			testfw.AwaitsFix(tb, findingRecoveryStall)
		}
		tb.Fatalf("reopen after the fail-stop %v: %v", err, rerr)
	}
	mi.g = s.Graph()
	awaitRollbacks(ctx, tb, mi.g)
	if mi.resolve(ctx, tb, fmt.Sprintf("reopen after the fail-stop %v", err)) {
		*i++
	}
}

// finish ends a row: faults are disarmed; a store that a late fault stopped
// may fail its close as the fail-stop contract allows; the store is reopened,
// compared with the model and closed cleanly.
func finish(ctx context.Context, tb testing.TB, s *storetest.Store[string, int64], mi *mirror) {
	tb.Helper()
	perr := probeWrite(ctx, mi.g)
	stopped := errors.Is(perr, store.ErrStoreUnavailable)
	if perr != nil && !stopped {
		tb.Fatalf("probe write with faults disarmed: %v", perr)
	}
	if err := s.Close(ctx); err != nil && (!stopped || !closeErrAllowed(err)) {
		if !stopped && errors.Is(err, store.ErrStoreUnavailable) && len(s.Faults().Injected()) > 0 {
			// A background page write-back fault stopped the page cache, but
			// the graph kept admitting writes: the probe succeeded
			// (paged.Graph.Begin does not consult pagecache.Pager.Err).
			tb.Logf("close after a successful probe write: %v", err)
			testfw.AwaitsFix(tb, findingPagerStop)
		}
		tb.Fatalf("close (fail-stopped=%t): %v", stopped, err)
	}
	if err := s.Reopen(ctx); err != nil {
		tb.Fatalf("final reopen: %v", err)
	}
	mi.g = s.Graph()
	awaitRollbacks(ctx, tb, mi.g)
	mi.resolve(ctx, tb, "final reopen")
	if err := s.Close(ctx); err != nil {
		tb.Fatalf("final close: %v", err)
	}
}

// TestErrorLoop runs the error-loop cycles of the layer, at most maxParallel
// at once, and requires faults to have been injected.
func TestErrorLoop(t *testing.T) {
	testfw.Begin(t)
	n := loopCycles()
	var mu sync.Mutex
	var total loopStats
	t.Run("cycles", func(t *testing.T) {
		testfw.Begin(t)
		sem := make(chan struct{}, maxParallel)
		for c := range n {
			t.Run(fmt.Sprintf("cycle=%d", c), func(t *testing.T) {
				env := testfw.Begin(t)
				env.Parallel()
				sem <- struct{}{}
				t.Cleanup(func() { <-sem }) // after the store's epilogue
				var st loopStats
				runGated(t, func(tb testing.TB) { st = errorCycle(tb, env) })
				mu.Lock()
				total.add(st)
				mu.Unlock()
			})
		}
	})
	t.Logf("%d cycles: %d injected faults, %d transaction-level errors, %d fail-stops", total.rows, total.injected, total.txn, total.failStop)
	if !t.Failed() && total.rows >= 10 && total.txn+total.failStop == 0 {
		t.Errorf("no injected fault reached a transaction in %d cycles (%d injected)", total.rows, total.injected)
	}
}

// errorCycle is one error-loop cycle.
func errorCycle(t testing.TB, env *testfw.Env) loopStats {
	t.Helper()
	ctx := ctxFor(t)
	r := env.Rand()
	cp := int64(testfw.IntBetween(r, 16<<10, 256<<10))
	s := storetest.Open[string, int64](t, env, storetest.WithTune(func(o *paged.Options) { o.CheckpointWALBytes = cp }))
	x := newRateFaults(env, s.Faults())
	mi := newMirror()
	mi.g = s.Graph()
	w := workload(r, testfw.AtLeast(r, cycleTxs), maxValueBytes)
	var st loopStats
	x.armed.Store(true)
	for i := 0; i < len(w); {
		out, err := mi.step(ctx, i, &w[i])
		if isMismatch(err) {
			t.Fatalf("%v", err)
		}
		if out == committed || out == rolledBack {
			i++
		}
		if err == nil {
			continue
		}
		x.armed.Store(false)
		handleFault(ctx, t, s, mi, w, &i, out, err, &st)
		x.armed.Store(true)
	}
	x.armed.Store(false)
	st.injected = len(s.Faults().Injected())
	finish(ctx, t, s, mi)
	return st
}

// TestDiskFullLoop runs the disk-full cycles of the layer in rows of
// diskFullCyclesPerRow cycles, each row one store; each cycle grants the
// store its current usage plus a headroom that starts at 100–300 KiB and
// grows by 100–300 KiB per cycle.
func TestDiskFullLoop(t *testing.T) {
	testfw.Begin(t)
	rows := max(1, loopCycles()/diskFullCyclesPerRow)
	var mu sync.Mutex
	var total loopStats
	t.Run("rows", func(t *testing.T) {
		testfw.Begin(t)
		sem := make(chan struct{}, maxParallel)
		for row := range rows {
			t.Run(fmt.Sprintf("row=%d", row), func(t *testing.T) {
				env := testfw.Begin(t)
				env.Parallel()
				sem <- struct{}{}
				t.Cleanup(func() { <-sem }) // after the store's epilogue
				var st loopStats
				runGated(t, func(tb testing.TB) { st = diskFullRow(tb, env) })
				mu.Lock()
				total.add(st)
				mu.Unlock()
			})
		}
	})
	t.Logf("%d rows of %d cycles: %d disk-full faults, %d transaction-level errors, %d fail-stops",
		total.rows, diskFullCyclesPerRow, total.injected, total.txn, total.failStop)
	if !t.Failed() && total.rows >= 3 && total.injected == 0 {
		t.Errorf("no write reached the quota in %d cycles", total.rows*diskFullCyclesPerRow)
	}
}

// diskFullRow is one disk-full row.
func diskFullRow(t testing.TB, env *testfw.Env) loopStats {
	t.Helper()
	ctx := ctxFor(t)
	r := env.Rand()
	s := storetest.Open[string, int64](t, env)
	c := s.Faults()
	mi := newMirror()
	mi.g = s.Graph()
	w := workload(r, diskFullCyclesPerRow*diskFullTxsPerCycle, diskFullValueBytes)
	var st loopStats
	headroom := int64(testfw.IntBetween(r, 100, 300)) << 10
	i := 0
	for range diskFullCyclesPerRow {
		if i >= len(w) {
			break
		}
		c.SetDiskQuota(c.UsedBytes() + headroom)
		end := min(len(w), i+diskFullTxsPerCycle)
		for i < end {
			out, err := mi.step(ctx, i, &w[i])
			if isMismatch(err) {
				t.Fatalf("%v", err)
			}
			if out == committed || out == rolledBack {
				i++
			}
			if err == nil {
				continue
			}
			c.SetDiskQuota(0)
			handleFault(ctx, t, s, mi, w, &i, out, err, &st)
			break // the next cycle grants more headroom
		}
		c.SetDiskQuota(0)
		headroom += int64(testfw.IntBetween(r, 100, 300)) << 10
	}
	st.injected = len(c.Injected())
	t.Logf("disk usage: peak %d bytes, final %d bytes, final headroom %d bytes", c.PeakBytes(), c.UsedBytes(), headroom)
	finish(ctx, t, s, mi)
	return st
}

// TestWALSyncFailure: after a committed prefix of a workload, a failure
// injected into one fsync of a WAL segment makes the commit it covers
// unacknowledged (an error wrapping wal.ErrDurabilityFailed) and fail-stops
// the store (store.ErrStoreUnavailable); the reopened store equals the
// acknowledged model version, or that version plus the unacknowledged commit.
func TestWALSyncFailure(t *testing.T) {
	testfw.Begin(t)
	var inFlightRows, ran atomic.Int32
	t.Run("rows", func(t *testing.T) {
		testfw.Begin(t)
		for row := range walSyncRows {
			t.Run(fmt.Sprintf("row=%d", row), func(t *testing.T) {
				env := testfw.Begin(t)
				env.Parallel()
				ran.Add(1)
				runGated(t, func(tb testing.TB) {
					if walSyncRow(tb, env, row%2 == 0) {
						inFlightRows.Add(1)
					}
				})
			})
		}
	})
	if !t.Failed() && ran.Load() == walSyncRows && inFlightRows.Load() == 0 {
		t.Errorf("no WAL fsync failure hit a commit in %d rows", walSyncRows)
	}
}

// walSyncRow is one row; first selects the first WAL fsync after the prefix,
// otherwise a drawn later one. It reports whether a commit was in flight.
func walSyncRow(t testing.TB, env *testfw.Env, first bool) bool {
	t.Helper()
	ctx := ctxFor(t)
	r := env.Rand()
	// No background checkpoint: the commits are the WAL's only fsyncs.
	s := storetest.Open[string, int64](t, env, storetest.WithTune(func(o *paged.Options) {
		o.CheckpointWALBytes = 1 << 40
		o.CheckpointInterval = time.Hour
	}))
	mi := newMirror()
	mi.g = s.Graph()
	w := workload(r, testfw.AtLeast(r, cycleTxs), 500)
	prefix := testfw.IntBetween(r, 1, len(w)/2)
	for i := 0; i < prefix; i++ {
		if _, err := mi.step(ctx, i, &w[i]); err != nil {
			t.Fatalf("prefix step %d: %v", i, err)
		}
	}
	skip := 0
	if !first {
		skip = testfw.IntBetween(r, 1, 3)
	}
	env.AddNote(fmt.Sprintf("ioerr.walsync{prefix=%d skip=%d}", prefix, skip))
	segDir := wal.SegmentDir(filepath.Join(s.Dir(), paged.WALFileName)) + string(filepath.Separator)
	s.Faults().AddRule(faultfs.Rule{
		Path: func(p string) bool { return strings.HasPrefix(p, segDir) },
		Ops:  faultfs.KindsOf(faultfs.KindSync), Skip: skip, Times: 1, Err: syscall.EIO,
	})
	inFlightRow := false
	for i := prefix; i < len(w); {
		out, err := mi.step(ctx, i, &w[i])
		if isMismatch(err) {
			t.Fatalf("%v", err)
		}
		if out == committed || out == rolledBack {
			i++
		}
		if err == nil {
			continue
		}
		if !errors.Is(err, store.ErrStoreUnavailable) {
			t.Fatalf("step %d (%s): the injected WAL fsync failure returned %v, want a fail-stop (store.ErrStoreUnavailable)", i, out, err)
		}
		if out == inFlight {
			inFlightRow = true
			if !errors.Is(err, wal.ErrDurabilityFailed) {
				t.Fatalf("step %d: the commit whose WAL fsync failed returned %v, want wal.ErrDurabilityFailed", i, err)
			}
		}
		recoverFailStop(ctx, t, s, mi, &i, err)
		if err := s.Close(ctx); err != nil {
			t.Fatalf("close after recovery: %v", err)
		}
		return inFlightRow
	}
	if len(s.Faults().Injected()) == 0 {
		t.Fatalf("the WAL fsync rule (skip %d) never fired: the workload after step %d issued too few WAL fsyncs", skip, prefix)
	}
	t.Fatalf("the injected WAL fsync failure surfaced in no step: the store acknowledged every commit after it")
	return false
}
