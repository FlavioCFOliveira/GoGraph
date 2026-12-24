package server

// txregistry_terminate_3726_test.go — an operator's terminate must never reach
// the transaction a connection opens after the targeted one ended (rmp #3726).

import (
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestTxRegistryTerminate_TargetEndsBeforeSignal_NextTxSurvives drives the
// interleaving of rmp #3726 deterministically: txRegistry.terminate has found
// the entry of transaction 1, and at that instant the session tries to end
// transaction 1 and open transaction 2 on the same connection.
//
// The hook decides by r.mu.TryLock whether ending the transaction could proceed
// at that point without blocking. Before the fix the lookup's lock was already
// released, so the hook ends transaction 1 and opens transaction 2 right there,
// and the signal sent afterwards lands on transaction 2's channel. With the fix
// the lock is held across the send, so ending transaction 1 has to wait on its
// own goroutine until terminate returns, and the drain in unregisterTx removes
// the token.
//
// Either way the test then asserts that no terminate token is pending for
// transaction 2 and that transaction 2's context was not cancelled. A final
// terminate of transaction 2 checks that the signal path still works, so the
// empty channel is not the result of a terminate that delivers nothing.
func TestTxRegistryTerminate_TargetEndsBeforeSignal_NextTxSurvives(t *testing.T) {
	testfw.Begin(t)

	reg := newTxRegistry(clock.Real())
	s := &Session{id: "s3726", state: StateTxReady}
	s.setTxRegistry(reg, "127.0.0.1:0")

	// The cancel callbacks run on the terminating goroutine, hence atomics.
	var cancelled1, cancelled2 atomic.Bool
	s.registerTx("w", func() { cancelled1.Store(true) })
	id1 := s.txID

	reopened := make(chan struct{})
	var id2 string
	endAndReopen := func() {
		s.unregisterTx()
		s.registerTx("w", func() { cancelled2.Store(true) })
		id2 = s.txID
		close(reopened)
	}
	reg.beforeSignalForTest = func() {
		if reg.mu.TryLock() {
			// The registry lock is free: transaction 1 can end now, inside the gap.
			reg.mu.Unlock()
			endAndReopen()
			return
		}
		// The lock is held across the signal: ending transaction 1 blocks in
		// unregister until terminate returns, so it runs on its own goroutine.
		go endAndReopen()
	}

	errc := make(chan error, 1)
	go func() { errc <- reg.terminate(id1) }()
	if err := <-errc; err != nil {
		t.Fatalf("terminate(%q) = %v; want nil, the transaction was open", id1, err)
	}
	<-reopened
	reg.beforeSignalForTest = nil

	if id2 == "" || id2 == id1 {
		t.Fatalf("transaction 2 id = %q; want a fresh id distinct from %q", id2, id1)
	}
	if !cancelled1.Load() {
		t.Fatal("terminate did not cancel the targeted transaction's context")
	}
	select {
	case <-s.terminate:
		t.Fatalf("a terminate signal for transaction %q is pending against transaction %q; "+
			"the serve loop would roll back the wrong transaction", id1, id2)
	default:
	}
	if cancelled2.Load() {
		t.Fatalf("terminating transaction %q cancelled transaction %q's context", id1, id2)
	}

	// Control: a terminate aimed at transaction 2 is delivered.
	if err := reg.terminate(id2); err != nil {
		t.Fatalf("terminate(%q) = %v; want nil", id2, err)
	}
	select {
	case <-s.terminate:
	default:
		t.Fatalf("terminate(%q) delivered no signal", id2)
	}
	if !cancelled2.Load() {
		t.Fatalf("terminate(%q) did not cancel its context", id2)
	}
	s.unregisterTx()
}
