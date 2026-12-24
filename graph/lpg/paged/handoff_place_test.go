package paged_test

// handoff_place_test.go — task 3550 (rmp 3532 FINDINGs 5907, 5913): a writer
// woken by a hand-off keeps its place when a newcomer that outlasted the
// barge deferral commits first, and a writer refused for its whole wait
// budget gets the typed mvcc.ErrWaitBudgetExceeded.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// TestWokenWriterKeepsItsPlace drives the interleaving that starved implicit
// writers: holder H writes the hub; writer W is refused and parks behind H;
// H commits and its hand-off wakes W; W's woken attempt takes its snapshot,
// then — standing in for an attempt slower than the defer limit
// (mvcc.WaitTable.DeferLimit) — waits while newcomer N, past its deferral,
// writes the hub and commits. W's write
// is then refused by a version committed after its snapshot. W must run again
// at once and commit within the same Update, its hand-off token retired.
// Not parallel: it installs the process-wide metrics backend, whose
// lpg.mvcc.commit_waits counter shows that W has parked.
func TestWokenWriterKeepsItsPlace(t *testing.T) {
	waits := &countingBackend{counts: map[string]uint64{}}
	metrics.SetBackend(waits)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	pg, markClosed := openPanicFamily(t, &paged.Options{})
	ctx := context.Background()
	commitKeyed(t, pg, 1)
	hub, _ := nodeIDOf(t, pg, 1)
	set := func(tx *paged.Tx[int, int64], v int64) error {
		return tx.SetNodeProperty(ctx, hub, "v", value.Int64Value(v))
	}

	holding, release := make(chan struct{}), make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			if err := set(tx, 1); err != nil {
				return err
			}
			close(holding)
			<-release
			return nil
		})
	}()
	<-holding

	wokenAttempt, newcomerDone := make(chan struct{}), make(chan struct{})
	var attempts atomic.Int32
	writer := make(chan error, 1)
	go func() {
		_, err := pg.UpdateTS(ctx, func(tx *paged.Tx[int, int64]) error {
			if attempts.Add(1) == 2 { // the attempt the hand-off woke it for
				close(wokenAttempt)
				<-newcomerDone
			}
			return set(tx, 2)
		})
		writer <- err
	}()
	awaitCond(t, "the writer parking behind the holder", func() bool { return waits.count("lpg.mvcc.commit_waits") > 0 })
	close(release)
	if err := <-holder; err != nil {
		t.Fatalf("holder: %v", err)
	}
	<-wokenAttempt
	if err := pg.Update(ctx, func(tx *paged.Tx[int, int64]) error { return set(tx, 3) }); err != nil {
		t.Fatalf("newcomer: %v", err)
	}
	close(newcomerDone)

	var werr error
	select {
	case werr = <-writer:
	case <-time.After(commitPanicBound):
		t.Fatal("the woken writer did not end")
	}
	if werr != nil {
		t.Fatalf("woken writer: %v, want it to keep its place and commit", werr)
	}
	if n := attempts.Load(); n != 3 {
		t.Fatalf("woken writer ran %d attempts, want 3 (refused, woken and refused by the newcomer, committed)", n)
	}
	if n := pg.Components().Waits.Handoffs(); n != 0 {
		t.Fatalf("WaitTable.Handoffs() = %d, want 0", n)
	}
	markClosed()
	if err := closeBounded(pg); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestImplicitWriteWaitBudgetExceeded: an implicit single write blocked by a
// writer that holds its object longer than mvcc.DefaultWaitBudget returns an
// error wrapping mvcc.ErrWaitBudgetExceeded and the last refusal, and writes
// nothing.
func TestImplicitWriteWaitBudgetExceeded(t *testing.T) {
	t.Parallel()
	pg, markClosed := openPanicFamily(t, &paged.Options{})
	ctx := context.Background()
	if err := pg.AddEdge(0, 1, 1); err != nil {
		t.Fatal(err)
	}
	holding, release := make(chan struct{}), make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			hub, _, err := tx.NodeID(ctx, 0)
			if err != nil {
				return err
			}
			leaf, _, err := tx.MergeNode(ctx, 2)
			if err != nil {
				return err
			}
			if _, err := tx.CreateRel(ctx, hub, leaf, paged.DefaultRelType, 2, nil); err != nil {
				return err
			}
			close(holding)
			<-release
			return nil
		})
	}()
	<-holding
	start := time.Now()
	err := pg.AddEdge(0, 3, 3)
	close(release)
	if herr := <-holder; herr != nil {
		t.Fatalf("holder: %v", herr)
	}
	var c *mvcc.Conflict
	if !errors.Is(err, mvcc.ErrWaitBudgetExceeded) || !errors.Is(err, mvcc.ErrSerializationConflict) || !errors.As(err, &c) {
		t.Fatalf("AddEdge = %v, want mvcc.ErrWaitBudgetExceeded wrapping the conflict", err)
	}
	if d := time.Since(start); d < mvcc.DefaultWaitBudget {
		t.Fatalf("AddEdge gave up after %v, before the %v budget", d, mvcc.DefaultWaitBudget)
	}
	if ok, herr := hasEdgeOK(ctx, pg, 0, 3); herr != nil || ok {
		t.Fatalf("the refused write is visible (edge 0->3 %v, err %v)", ok, herr)
	}
	markClosed()
	if err := closeBounded(pg); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// hasEdgeOK reports whether the newest snapshot holds a relationship from
// the node keyed src to the node keyed dst.
func hasEdgeOK(ctx context.Context, pg *paged.Graph[int, int64], src, dst int) (bool, error) {
	v, err := pg.View(ctx)
	if err != nil {
		return false, err
	}
	defer v.Close()
	return v.HasEdge(ctx, src, dst)
}

// TestRefusedWriterKeepsItsPlace (task 3553): a writer refused by a version a
// newcomer committed after its snapshot is not handed back the refusal to
// retry blind. It runs again at once inside the same Update, holding a
// hand-off token, and a second newcomer that arrives during that attempt
// defers to it for the adaptive limit instead of committing first. The
// writer commits on its second attempt, before the second newcomer.
//
// The deferral is bounded by design (mvcc.MaxBargeDefer, "a priority hint,
// not an exclusion"): when the host deschedules the re-run for longer than
// the limit, the newcomer commits first after deferring the whole limit, and
// the writer runs a third attempt. That outcome is accepted only with that
// proof of deferral (rmp #3760); a newcomer that commits first sooner fails.
func TestRefusedWriterKeepsItsPlace(t *testing.T) {
	t.Parallel()
	pg, markClosed := openPanicFamily(t, &paged.Options{})
	ctx := context.Background()
	commitKeyed(t, pg, 1)
	hub, _ := nodeIDOf(t, pg, 1)
	set := func(tx *paged.Tx[int, int64], v int64) error {
		return tx.SetNodeProperty(ctx, hub, "v", value.Int64Value(v))
	}
	newcomer := func(v int64) (uint64, error) {
		return pg.UpdateTS(ctx, func(tx *paged.Tx[int, int64]) error { return set(tx, v) })
	}
	// Protected attempts measured slow: newcomers defer for the cap.
	waits := pg.Components().Waits
	for range mvcc.BargeDeferSamples {
		waits.ObserveHandoff(time.Second)
	}
	if got := waits.DeferLimit(); got != mvcc.MaxBargeDefer {
		t.Fatalf("DeferLimit = %v, want %v", got, mvcc.MaxBargeDefer)
	}

	type step struct{ snapshot, write chan struct{} }
	steps := [2]step{{make(chan struct{}), make(chan struct{})}, {make(chan struct{}), make(chan struct{})}}
	var attempts atomic.Int32
	type result struct {
		ts  uint64
		err error
	}
	writer := make(chan result, 1)
	go func() {
		ts, err := pg.UpdateTS(ctx, func(tx *paged.Tx[int, int64]) error {
			if k := int(attempts.Add(1)); k <= len(steps) {
				close(steps[k-1].snapshot) // the attempt has its snapshot
				<-steps[k-1].write
			}
			return set(tx, 2)
		})
		writer <- result{ts, err}
	}()
	awaitStep := func(ch chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case r := <-writer:
			t.Fatalf("the writer ended (%v) before %s", r.err, what)
		case <-time.After(commitPanicBound):
			t.Fatalf("%s did not happen", what)
		}
	}
	// Attempt 1: a newcomer commits the hub after the writer's snapshot.
	awaitStep(steps[0].snapshot, "the first attempt")
	if _, err := newcomer(3); err != nil {
		t.Fatalf("first newcomer: %v", err)
	}
	close(steps[0].write)
	// Attempt 2 (the re-run): a second newcomer arrives and must defer.
	awaitStep(steps[1].snapshot, "the re-run")
	second := make(chan result, 1)
	var deferred atomic.Int64 // the second newcomer's arrival to its commit, in ns
	go func() {
		start := time.Now()
		ts, err := newcomer(4)
		deferred.Store(int64(time.Since(start)))
		second <- result{ts, err}
	}()
	time.Sleep(2 * time.Millisecond) // well inside the 50 ms deferral
	close(steps[1].write)

	var w, n result
	select {
	case w = <-writer:
	case <-time.After(commitPanicBound):
		t.Fatal("the refused writer did not end")
	}
	select {
	case n = <-second:
	case <-time.After(commitPanicBound):
		t.Fatal("the second newcomer did not end")
	}
	if w.err != nil {
		t.Fatalf("refused writer: %v, want it to keep its place and commit", w.err)
	}
	if n.err != nil {
		t.Fatalf("second newcomer: %v", n.err)
	}
	k := attempts.Load()
	if n.ts < w.ts {
		// The newcomer went first: legitimate only once its deferral expired,
		// and then the writer's re-run was refused by it and ran once more.
		if d := time.Duration(deferred.Load()); d < mvcc.MaxBargeDefer {
			t.Fatalf("second newcomer committed at %d, before the writer's %d, after %v: it did not defer for %v", n.ts, w.ts, d, mvcc.MaxBargeDefer)
		}
		if k != 3 {
			t.Fatalf("refused writer ran %d attempts after the newcomer's expired deferral, want 3", k)
		}
		t.Logf("the re-run outlasted the %v deferral (host load): newcomer at %d, writer at %d after 3 attempts", mvcc.MaxBargeDefer, n.ts, w.ts)
	} else if k != 2 {
		t.Fatalf("refused writer ran %d attempts, want 2 (refused once, then committed)", k)
	}
	if h := waits.Handoffs(); h != 0 {
		t.Fatalf("WaitTable.Handoffs() = %d, want 0", h)
	}
	markClosed()
	if err := closeBounded(pg); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
