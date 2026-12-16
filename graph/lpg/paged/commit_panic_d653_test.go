package paged_test

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// commitPanicBound bounds every wait of the D653 gates: the defect they guard
// is a wait that never ends, so each one fails instead of hanging the binary.
const commitPanicBound = 10 * time.Second

// commitPanicValue is the value the injected panics raise.
const commitPanicValue = "injected commit-path panic (D653)"

// panicOnce raises commitPanicValue the first time it is called while armed.
type panicOnce struct {
	armed atomic.Bool
	fired atomic.Bool
}

func (p *panicOnce) fire() {
	if p.armed.Load() && p.fired.CompareAndSwap(false, true) {
		panic(commitPanicValue)
	}
}

// panicBackend is a metrics backend that panics, through p, on a counter
// named in names, and only on a goroutine whose stack holds frame, so the
// store's background goroutines never meet it.
type panicBackend struct {
	p     *panicOnce
	names []string
	frame string
}

func (b panicBackend) IncCounter(name string, _ uint64) {
	if !b.p.armed.Load() || !slices.Contains(b.names, name) {
		return
	}
	buf := make([]byte, 64<<10)
	if strings.Contains(string(buf[:runtime.Stack(buf, false)]), b.frame) {
		b.p.fire()
	}
}

func (panicBackend) ObserveLatency(string, time.Duration) {}
func (panicBackend) SetGauge(string, float64)             {}

// installPanicBackend installs b as the process-wide metrics backend for the
// rest of the test. Tests that call it are not parallel.
func installPanicBackend(t *testing.T, b panicBackend) {
	t.Helper()
	metrics.SetBackend(b)
	t.Cleanup(func() { metrics.SetBackend(nil) })
}

// TestCommitPanicAfterDurablePublishesTheCommit is the engine gate of sprint
// 382 D653 (FINDING 5847, the paged analogue of rmp #2727). A panic raised
// after the COMMIT record is durable must not wedge the store: it reaches the
// caller, the commit is published with its index and count effects, the
// writer is released, a later write commits and Close completes.
//
// It runs two injection points for that window: the commit path's
// AfterDurable test seam, and the production route — a metrics backend called
// by the group commit after its fsync. Not parallel: the second case installs
// the process-wide metrics backend.
func TestCommitPanicAfterDurablePublishesTheCommit(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, p *panicOnce) *paged.Options
	}{
		{"AfterDurable hook", func(_ *testing.T, p *panicOnce) *paged.Options {
			return &paged.Options{CommitHooks: &commithold.Hooks{AfterDurable: func(uint64, uint64) { p.fire() }}}
		}},
		{"metrics backend in SyncGroup", func(t *testing.T, p *panicOnce) *paged.Options {
			// Both counters are emitted only once the caller's COMMIT record
			// is durable.
			installPanicBackend(t, panicBackend{p: p, frame: ").CommitTS(",
				names: []string{"store.wal.SyncGroup.leader", "store.wal.SyncGroup.coalesced"}})
			return &paged.Options{}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			p := &panicOnce{}
			pg, err := paged.OpenInMemory(ctx, intConfig(), c.setup(t, p))
			if err != nil {
				t.Fatal(err)
			}
			closed := false
			t.Cleanup(func() {
				if !closed {
					_ = closeBounded(pg) // best effort after a failed gate; the failure is already reported
				}
			})
			// One ordinary commit first: the doomed one is not the store's first.
			commitKeyed(t, pg, 1)

			tx, err := pg.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := tx.CreateKeyedNode(ctx, 2, []string{"L"}, nil); err != nil {
				t.Fatal(err)
			}
			p.armed.Store(true)
			recovered := commitRecovering(ctx, tx)
			p.armed.Store(false)

			if !p.fired.Load() {
				t.Fatal("the injected panic never fired: the commit did not reach its durable, unpublished window")
			}
			if recovered != commitPanicValue {
				t.Fatalf("Commit raised %v, want the injected panic re-raised to the caller", recovered)
			}
			if w := pg.WriteCounts().Writers; w != 0 {
				t.Fatalf("WriteCounts().Writers = %d after the panicked commit, want 0", w)
			}
			// The durable commit is published: visible through the user-key
			// index and counted in the label count, like a normal commit.
			if !keyVisible(t, pg, 2) {
				t.Fatal("the durable commit is not visible after its panic")
			}
			if n := nodesLabelled(t, pg, "L"); n != 2 {
				t.Fatalf("count of :L = %d, want 2 (the panicked commit's delta applied)", n)
			}
			// A later write commits, within the bound.
			commitKeyed(t, pg, 3)
			if !keyVisible(t, pg, 3) {
				t.Fatal("the later commit is not visible")
			}
			// And the store closes, within the bound.
			closed = true
			if err := closeBounded(pg); err != nil {
				t.Fatalf("Close after the panicked commit: %v", err)
			}
		})
	}
}

// errCloseWedged is closeBounded's report of a Close that did not end.
var errCloseWedged = errors.New("close did not end within the bound: the store is wedged")

// updateBounded runs pg.Update(fn), giving up after commitPanicBound: a
// write parked behind an unfinished commit does not end.
func updateBounded(pg *paged.Graph[int, int64], fn func(tx *paged.Tx[int, int64]) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), commitPanicBound)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- pg.Update(ctx, fn) }()
	select {
	case err := <-done:
		return err
	case <-time.After(commitPanicBound + time.Second):
		return errors.New("the write did not end within the bound: the store is wedged")
	}
}

// closeBounded closes pg, giving up after commitPanicBound: a wedged Close
// does not honour its context (FINDING 5847), so it runs on its own goroutine.
func closeBounded(pg *paged.Graph[int, int64]) error {
	ctx, cancel := context.WithTimeout(context.Background(), commitPanicBound)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- pg.Close(ctx) }()
	select {
	case err := <-done:
		return err
	case <-time.After(commitPanicBound + time.Second):
		return errCloseWedged
	}
}

// commitRecovering commits tx and returns the value of the panic Commit
// raised, or nil.
func commitRecovering(ctx context.Context, tx *paged.Tx[int, int64]) (r any) {
	defer func() { r = recover() }()
	_ = tx.Commit(ctx) // a panic is the expected outcome; an error is asserted through r == nil
	return nil
}

// commitKeyed commits a node with key and label L, failing the test when the
// commit does not end within commitPanicBound.
func commitKeyed(t *testing.T, pg *paged.Graph[int, int64], key int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), commitPanicBound)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			_, _, err := tx.CreateKeyedNode(ctx, key, []string{"L"}, nil)
			return err
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("commit of node %d: %v", key, err)
		}
	case <-time.After(commitPanicBound + time.Second):
		t.Fatalf("commit of node %d did not end within %v: the store is wedged", key, commitPanicBound)
	}
}

// keyVisible reports whether a new transaction sees the node with key.
func keyVisible(t *testing.T, pg *paged.Graph[int, int64], key int) bool {
	t.Helper()
	_, ok := nodeIDOf(t, pg, key)
	return ok
}

// nodesLabelled reads the count of nodes labelled label at the newest snapshot.
func nodesLabelled(t *testing.T, pg *paged.Graph[int, int64], label string) int64 {
	t.Helper()
	ctx := context.Background()
	id, found, err := pg.TokenIDs().Label(ctx, label)
	if err != nil || !found {
		t.Fatalf("label %s: found %v, err %v", label, found, err)
	}
	v, err := pg.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	s := v.(*paged.ReadView[int, int64]).PagedSnapshot().StartTS
	n, ok, err := pg.Components().Counts.Count(ctx, count.NodesByLabelKey(uint32(id)+1), s, nil)
	if err != nil || !ok {
		t.Fatalf("count of :%s: ok %v, err %v", label, ok, err)
	}
	return n
}

// panicErrCtx is a context whose Err raises the injected panic through p:
// paged.Tx.CommitTS's first context use is its commit-time count-read check
// (validateCountReads), which runs before the commit timestamp is allocated.
type panicErrCtx struct {
	context.Context //nolint:containedctx // the type IS a context: it wraps its parent to override Err
	p               *panicOnce
}

func (c panicErrCtx) Err() error {
	c.p.fire()
	return c.Context.Err()
}

// TestCommitPanicBeforeTimestampRollsBack is the D653 gate for the other side
// of the window: a panic raised inside CommitTS before the commit timestamp is
// allocated rolls the transaction back, reaches the caller, releases the
// writer, and leaves the store serving and closable.
func TestCommitPanicBeforeTimestampRollsBack(t *testing.T) {
	ctx := context.Background()
	pg, err := paged.OpenInMemory(ctx, intConfig(), &paged.Options{})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = closeBounded(pg) // best effort after a failed gate; the failure is already reported
		}
	})
	commitKeyed(t, pg, 1)
	commitKeyed(t, pg, 2)
	ids := make([]uint64, 0, 2)
	for _, k := range []int{1, 2} {
		id, ok := nodeIDOf(t, pg, k)
		if !ok {
			t.Fatalf("node %d not visible", k)
		}
		ids = append(ids, id)
	}

	tx, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// A relationship between committed nodes records count reads of both.
	if _, err := tx.CreateRel(ctx, ids[0], ids[1], "R", 0, nil); err != nil {
		t.Fatal(err)
	}
	p := &panicOnce{}
	p.armed.Store(true)
	recovered := commitRecovering(panicErrCtx{Context: ctx, p: p}, tx)
	p.armed.Store(false)

	if !p.fired.Load() {
		t.Fatal("the injected panic never fired: the commit did not reach its count-read check")
	}
	if recovered != commitPanicValue {
		t.Fatalf("Commit raised %v, want the injected panic re-raised to the caller", recovered)
	}
	if w := pg.WriteCounts().Writers; w != 0 {
		t.Fatalf("WriteCounts().Writers = %d after the panicked commit, want 0", w)
	}
	if hasEdge(t, pg, 1, 2) {
		t.Fatal("the relationship of the commit that panicked before its timestamp is visible")
	}
	commitKeyed(t, pg, 3)
	closed = true
	if err := closeBounded(pg); err != nil {
		t.Fatalf("Close after the panicked commit: %v", err)
	}
}

// nodeIDOf returns the id of the node with key, as a new transaction sees it.
func nodeIDOf(t *testing.T, pg *paged.Graph[int, int64], key int) (uint64, bool) {
	t.Helper()
	ctx := context.Background()
	tx, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // read-only: nothing to undo
	id, ok, err := tx.NodeID(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	return id, ok
}

// hasEdge reports whether the newest snapshot holds a relationship from the
// node keyed src to the node keyed dst.
func hasEdge(t *testing.T, pg *paged.Graph[int, int64], src, dst int) bool {
	t.Helper()
	ctx := context.Background()
	v, err := pg.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	ok, err := v.HasEdge(ctx, src, dst)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// TestCommitPanicBeforeDurableFailStops is the D653 gate for a panic inside
// the group commit before the COMMIT record is durable (FINDING 5847 open
// item 1): the record's fate is unknown — a later fsync may still make it
// durable — so the commit is neither published nor rolled back, the store
// fail-stops with its sentinel error, the panic reaches the caller and Close
// completes.
//
// The injection is the WAL's segment-rollover counter, emitted by the group
// commit's leader once the full segment was fsynced and the next one opened,
// before the frames past the boundary are written and fsynced. Commits of
// 256 KiB values fill the 16 MiB segment; the rollover the gate needs is the
// one that happens inside a commit. Not parallel: it installs the
// process-wide metrics backend.
func TestCommitPanicBeforeDurableFailStops(t *testing.T) {
	ctx := context.Background()
	p := &panicOnce{}
	installPanicBackend(t, panicBackend{p: p, frame: ").CommitTS(", names: []string{"store.wal.segment.rollover"}})
	pg, err := paged.OpenInMemory(ctx, intConfig(), &paged.Options{})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = closeBounded(pg) // best effort after a failed gate; the failure is already reported
		}
	})
	commitKeyed(t, pg, 1)
	id, _ := nodeIDOf(t, pg, 1)
	big := value.StringValue(strings.Repeat("x", 256<<10))
	// At most three segments' worth of commits; the first rollover inside a
	// commit fires.
	const maxCommits = 3 * (wal.DefaultSegmentSize / (256 << 10))
	var recovered any
	p.armed.Store(true)
	for i := int64(0); i < maxCommits && !p.fired.Load(); i++ {
		tx, err := pg.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.SetNodeProperty(ctx, id, "v", big); err != nil {
			t.Fatal(err)
		}
		recovered = commitRecovering(ctx, tx)
	}
	p.armed.Store(false)

	if !p.fired.Load() {
		t.Fatalf("no segment rollover happened inside a commit in %d commits", maxCommits)
	}
	if recovered != commitPanicValue {
		t.Fatalf("Commit raised %v, want the injected panic re-raised to the caller", recovered)
	}
	// The store fail-stopped: a new write is refused with its sentinel.
	uerr := updateBounded(pg, func(tx *paged.Tx[int, int64]) error {
		_, _, err := tx.CreateKeyedNode(ctx, 3, nil, nil)
		return err
	})
	if !errors.Is(uerr, pagefile.ErrStoreUnavailable) {
		t.Fatalf("write after the panicked commit: %v, want an error wrapping pagefile.ErrStoreUnavailable", uerr)
	}
	closed = true
	if err := closeBounded(pg); errors.Is(err, errCloseWedged) {
		t.Fatal(err)
	}
}

// TestRollbackPanicReleasesTheWriter is the D653 gate for a panic inside the
// synchronous undo rollback (FINDING 5847 open item 2): the panic reaches the
// caller, the writer is released, the rest of the rollback finishes in the
// background, a later write of the same node commits and Close completes.
//
// The injection is the rollback's per-step counter, on the goroutine running
// Tx.Rollback. Not parallel: it installs the process-wide metrics backend.
func TestRollbackPanicReleasesTheWriter(t *testing.T) {
	ctx := context.Background()
	p := &panicOnce{}
	installPanicBackend(t, panicBackend{p: p, frame: ").Rollback(", names: []string{"undo.rollback.steps"}})
	pg, err := paged.OpenInMemory(ctx, intConfig(), &paged.Options{})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = closeBounded(pg) // best effort after a failed gate; the failure is already reported
		}
	})
	commitKeyed(t, pg, 1)
	id, _ := nodeIDOf(t, pg, 1)

	tx, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.SetNodeProperty(ctx, id, "v", value.Int64Value(1)); err != nil {
		t.Fatal(err)
	}
	p.armed.Store(true)
	recovered := rollbackRecovering(ctx, tx)
	p.armed.Store(false)

	if !p.fired.Load() {
		t.Fatal("the injected panic never fired: the rollback undid no record on the caller's goroutine")
	}
	if recovered != commitPanicValue {
		t.Fatalf("Rollback raised %v, want the injected panic re-raised to the caller", recovered)
	}
	if w := pg.WriteCounts().Writers; w != 0 {
		t.Fatalf("WriteCounts().Writers = %d after the panicked rollback, want 0", w)
	}
	// The node's next writer waits out the rolled-back one, then commits.
	wctx, cancel := context.WithTimeout(ctx, commitPanicBound)
	defer cancel()
	if err := pg.Update(wctx, func(tx *paged.Tx[int, int64]) error {
		return tx.SetNodeProperty(wctx, id, "v", value.Int64Value(2))
	}); err != nil {
		t.Fatalf("write of the node after the panicked rollback: %v", err)
	}
	closed = true
	if err := closeBounded(pg); err != nil {
		t.Fatalf("Close after the panicked rollback: %v", err)
	}
}

// rollbackRecovering rolls tx back and returns the value of the panic
// Rollback raised, or nil.
func rollbackRecovering(ctx context.Context, tx *paged.Tx[int, int64]) (r any) {
	defer func() { r = recover() }()
	_ = tx.Rollback(ctx) // a panic is the expected outcome; an error is asserted through r == nil
	return nil
}
