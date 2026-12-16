package cypher_test

// commit_apply_gate_panic_wedge_test.go — full-stack gate for rmp #2727, ported
// to the paged engine (rmp #3532): a panic AFTER the commit has been handed to
// the storage layer, between the moment the COMMIT record is durable and the
// moment the commit is published, must not wedge the store.
//
// On the old engine the window lay between the WAL sequence mint and the apply
// gate. The paged engine has no apply gate; its equivalent window is the one
// between paged.Tx.CommitTS's durable COMMIT record and its publication
// (commit status, clock publication, writer gauge), which later commits wait on
// because the clock publishes commits in order. The injection point is the
// paged commit path's test seam for exactly that window, the AfterDurable hook
// of internal/commithold (D591).
//
// The injection is POST-durable, which is what makes this gate independent of
// commit_finish_panic_writer_leak_test.go, whose injection is pre-commit.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
)

// panicOnceAfterDurable is an AfterDurable hook that raises exactly one panic,
// the first time it runs while armed, and is a no-op otherwise.
type panicOnceAfterDurable struct {
	armed atomic.Bool
	fired atomic.Bool
}

func (h *panicOnceAfterDurable) afterDurable(uint64, uint64) {
	if h.armed.Load() && h.fired.CompareAndSwap(false, true) {
		panic("injected commit-path panic for rmp #2727")
	}
}

// TestCommit_PanicAfterSequenceMint_DoesNotWedgeTheStore is the gate.
//
// Gate invariant: the panic is converted to cypher.ErrInternalPanic, no write
// transaction is left registered, a subsequent ordinary write completes (its
// commit is not parked behind the panicked commit's unpublished timestamp), and
// the store closes.
//
// It runs no other committing goroutine while the hook is armed, so the panic
// can only strike the transaction under test.
func TestCommit_PanicAfterSequenceMint_DoesNotWedgeTheStore(t *testing.T) {
	quietLogs(t)
	hook := &panicOnceAfterDurable{}
	o, eng, closeStore := openPanicStore(t, &paged.Options{
		CommitHooks: &commithold.Hooks{AfterDurable: hook.afterDurable},
	})
	ctx := context.Background()

	// One ordinary write first, so the doomed transaction below is not the
	// store's first commit.
	assertWriteCompletes(t, eng)

	tx, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	execPanicTx(t, tx, "CREATE (:Wedge2)")

	hook.armed.Store(true)
	commitErr := tx.Commit()
	hook.armed.Store(false)

	// (a) The injection must have landed where the test claims. Without this the
	// gate could pass vacuously on a build where the hook moved.
	if !hook.fired.Load() {
		t.Fatal("the AfterDurable hook never fired: the commit did not reach its durable, " +
			"unpublished window, so this test proves nothing")
	}
	// (b) The panic must have been CONTAINED and converted, not propagated.
	if !errors.Is(commitErr, cypher.ErrInternalPanic) {
		t.Fatalf("Commit error %v does not wrap cypher.ErrInternalPanic", commitErr)
	}
	// (c) No write transaction is left registered.
	assertNoWriterRemains(t, o, "after a panic between the durable COMMIT record and its publication")
	// (d) THE rmp #2727 GATE. A subsequent write must complete.
	assertWriteCompletes(t, eng)
	// (e) And the store shuts down.
	assertCloseCompletes(t, closeStore)
}
