package index_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
)

// A UNIQUE insert blocked by a transaction that is committing waits for it
// and resolves again (rmp #3532, FINDINGs 5783 and 5820, decision D651):
// the holder committing makes the insert a duplicate violation, the holder
// rolling back lets it proceed; the wait honours ctx; two committers that
// would wait for each other's value are not both parked.

// stillBlocked fails t when res delivers within settle: the insert did not
// wait for the committing holder.
func stillBlocked(t *testing.T, res <-chan error) {
	t.Helper()
	const settle = 50 * time.Millisecond
	select {
	case err := <-res:
		t.Fatalf("the insert did not wait for the committing holder: %v", err)
	case <-time.After(settle):
	}
}

// createIn creates one node labelled label with prop = v in tx.
func createIn(ctx context.Context, tx *paged.Tx[int, float64], label, prop string, v value.PropertyValue) error {
	_, err := tx.CreateNode(ctx, []string{label}, []paged.Property{{Key: prop, Value: v}})
	return err
}

// TestUniqueWaitsForCommittingHolder: an explicit holder is held inside its
// commit after its COMMIT record is durable (the fsync window of FINDING
// 5783); a second explicit transaction writing the same value waits for it
// and then gets the duplicate violation, never the serialization conflict.
// Before D651 the second write was refused at once with
// mvcc.ErrSerializationConflict.
func TestUniqueWaitsForCommittingHolder(t *testing.T) {
	ctx := context.Background()
	reached, release := make(chan struct{}), make(chan struct{})
	var armed atomic.Bool
	hooks := &commithold.Hooks{AfterDurable: func(uint64, uint64) {
		if armed.CompareAndSwap(true, false) { // the holder's commit only
			close(reached)
			<-release
		}
	}}
	g := openGraphOpts(t, &paged.Options{CommitHooks: hooks})
	createConstraint(ctx, t, g, "uc", "UC", "k", index.ConstraintUnique, "")

	holder, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := createIn(ctx, holder, "UC", "k", iv(1)); err != nil {
		t.Fatal(err)
	}
	committed := make(chan error, 1)
	armed.Store(true)
	go func() { committed <- holder.Commit(ctx) }()
	<-reached
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	defer free() // a failing check must not leave the holder parked

	second, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Rollback(ctx) }() // ends the refused transaction; not under test
	res := make(chan error, 1)
	go func() { res <- createIn(ctx, second, "UC", "k", iv(1)) }()
	stillBlocked(t, res)
	free()
	if err := <-committed; err != nil {
		t.Fatalf("holder Commit: %v", err)
	}
	err = <-res
	if ce := violation(err); ce == nil || ce.Reason != index.ReasonDuplicate {
		t.Fatalf("second insert = %v, want a duplicate violation", err)
	}
	if errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("second insert = %v, also a serialization conflict", err)
	}
}

// TestUniqueCommittingHolderRollsBack: a holder marked committing whose
// commit-time check then refuses it (it rolls back) releases the value: the
// waiting insert proceeds and its transaction commits.
func TestUniqueCommittingHolderRollsBack(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	createConstraint(ctx, t, g, "ur", "UR", "k", index.ConstraintUnique, "")
	holder, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := createIn(ctx, holder, "UR", "k", iv(2)); err != nil {
		t.Fatal(err)
	}
	if err := holder.MarkCommitting(); err != nil {
		t.Fatalf("MarkCommitting: %v", err)
	}
	second, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() { res <- createIn(ctx, second, "UR", "k", iv(2)) }()
	stillBlocked(t, res)
	if err := holder.Rollback(ctx); err != nil {
		t.Fatalf("holder Rollback: %v", err)
	}
	if err := <-res; err != nil {
		t.Fatalf("insert after the holder rolled back: %v", err)
	}
	if err := second.Commit(ctx); err != nil {
		t.Fatalf("second Commit: %v", err)
	}
	if err := createWith(ctx, g, "UR", "k", iv(2)); violation(err) == nil {
		t.Fatalf("a third holder of the value = %v, want a violation", err)
	}
}

// TestUniqueCommittingWaitHonoursCtx: the wait for a committing holder ends
// with ctx's error when ctx is cancelled.
func TestUniqueCommittingWaitHonoursCtx(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	createConstraint(ctx, t, g, "ux", "UX", "k", index.ConstraintUnique, "")
	holder, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }() // ends the holder; its outcome is not under test
	if err := createIn(ctx, holder, "UX", "k", iv(3)); err != nil {
		t.Fatal(err)
	}
	if err := holder.MarkCommitting(); err != nil {
		t.Fatalf("MarkCommitting: %v", err)
	}
	second, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Rollback(ctx) }() // ends the cancelled transaction
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	res := make(chan error, 1)
	go func() { res <- createIn(wctx, second, "UX", "k", iv(3)) }()
	stillBlocked(t, res)
	cancel()
	select {
	case err := <-res:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled insert = %v, want context.Canceled", err)
		}
	case <-time.After(mvcc.DefaultWaitBudget / 2):
		t.Fatal("the insert did not return on cancellation")
	}
}

// TestUniqueCommittersCrossedValuesNoDeadlock: two committing transactions
// each insert the value the other holds. The first waits for the second; the
// second would close the cycle and is refused at once with the serialization
// conflict (the deadlock victim), well before the wait budget; once it rolls
// back the first proceeds.
func TestUniqueCommittersCrossedValuesNoDeadlock(t *testing.T) {
	ctx := context.Background()
	g := openGraph(t)
	createConstraint(ctx, t, g, "uy", "UY", "k", index.ConstraintUnique, "")
	a, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Rollback(ctx) }() // ends A if a check fails first
	if err := createIn(ctx, a, "UY", "k", iv(10)); err != nil {
		t.Fatal(err)
	}
	if err := createIn(ctx, b, "UY", "k", iv(11)); err != nil {
		t.Fatal(err)
	}
	for _, tx := range []*paged.Tx[int, float64]{a, b} {
		if err := tx.MarkCommitting(); err != nil {
			t.Fatalf("MarkCommitting: %v", err)
		}
	}
	resA := make(chan error, 1)
	go func() { resA <- createIn(ctx, a, "UY", "k", iv(11)) }()
	stillBlocked(t, resA)
	start := time.Now()
	errB := createIn(ctx, b, "UY", "k", iv(10))
	if !errors.Is(errB, mvcc.ErrSerializationConflict) {
		t.Fatalf("B's crossed insert = %v, want the serialization conflict of the cycle", errB)
	}
	if d := time.Since(start); d >= mvcc.DefaultWaitBudget/2 {
		t.Fatalf("B was refused after %v: it waited instead of detecting the cycle", d)
	}
	if err := b.Rollback(ctx); err != nil {
		t.Fatalf("B Rollback: %v", err)
	}
	if err := <-resA; err != nil {
		t.Fatalf("A's insert after B rolled back: %v", err)
	}
	if err := a.Commit(ctx); err != nil {
		t.Fatalf("A Commit: %v", err)
	}
}
