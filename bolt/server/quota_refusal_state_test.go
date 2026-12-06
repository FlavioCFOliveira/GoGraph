package server

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// TestQuotaRefusedBegin_EntersFailed guards rmp #3187, which supersedes the
// READY of rmp #2561.
//
// A driver pipelines BEGIN, RUN and PULL. A quota-refused BEGIN that left the
// session in READY let the pipelined RUN execute and COMMIT in autocommit,
// outside the transaction the client asked for. The refusal now enters FAILED:
// the RUN and PULL are IGNORED and nothing is written. The code stays Neo4j's
// TRANSIENT one (rmp #2561), so a driver retries — after a RESET, which this test
// also proves is enough once a slot frees.
func TestQuotaRefusedBegin_EntersFailed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	s := newReadySession(t)
	s.setTxQuota(newTxQuota(1))
	// The quota keys on the principal, so it must be non-empty for the cap to
	// count anything; an empty one would make this test pass vacuously.
	s.identity = Identity{Principal: "alice"}

	// First BEGIN takes the only slot.
	if msgs, err := s.HandleMessage(ctx, &proto.Begin{Extra: map[string]interface{}{}}); err != nil {
		t.Fatalf("first BEGIN: %v", err)
	} else if f := failureOf(msgs); f != nil {
		t.Fatalf("first BEGIN was refused (%s: %s); the cap is 1 and this is the first",
			f.Code, f.Message)
	}
	// A second session of the same principal is the real shape: one principal,
	// two connections sharing the quota.
	s2 := newReadySession(t)
	s2.setTxQuota(s.txQuota)
	s2.identity = Identity{Principal: "alice"}

	msgs, err := s2.HandleMessage(ctx, &proto.Begin{Extra: map[string]interface{}{}})
	if err != nil {
		t.Fatalf("second BEGIN: %v", err)
	}
	f := failureOf(msgs)
	if f == nil {
		t.Fatalf("the second BEGIN for the same principal was ACCEPTED at a cap of 1: %#v", msgs)
	}
	if f.Code != txQuotaRefusalCode {
		t.Errorf("refusal code = %q, want %q: a cap frees itself, so the class must be "+
			"TRANSIENT for a driver to retry (rmp #2561)", f.Code, txQuotaRefusalCode)
	}
	if s2.state != StateFailed {
		t.Fatalf("state after a quota-refused BEGIN = %v, want FAILED (rmp #3187)", s2.state)
	}
	if s2.txActive || s2.tx != nil {
		t.Errorf("a refused BEGIN left a transaction attached to the session")
	}

	// The pipelined RUN and PULL must be IGNORED, and nothing written.
	for _, m := range []any{
		&proto.Run{Query: "CREATE (:Leaked)", Parameters: map[string]packstream.Value{}, Extra: map[string]packstream.Value{}},
		&proto.Pull{N: -1, QID: -1},
	} {
		got, err := s2.HandleMessage(ctx, m)
		if err != nil {
			t.Fatalf("%T: %v", m, err)
		}
		if _, ignored := got[len(got)-1].(*proto.Ignored); !ignored {
			t.Fatalf("%T after a quota-refused BEGIN answered %#v, want IGNORED", m, got[len(got)-1])
		}
	}
	res, err := s2.eng.RunAny(ctx, "MATCH (n:Leaked) RETURN count(n) AS c", nil)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if !res.Next() {
		t.Fatalf("count: no row (%v)", res.Err())
	}
	if n := res.ValueAt(0); n != expr.IntegerValue(0) {
		t.Fatalf("the pipelined CREATE was executed: %v :Leaked nodes, want 0", n)
	}
	_ = res.Close() // read-only

	// The retry the TRANSIENT code invites: free the slot, RESET, BEGIN again.
	if _, err := s.HandleMessage(ctx, &proto.Rollback{}); err != nil {
		t.Fatalf("ROLLBACK on the first session: %v", err)
	}
	if _, err := s2.HandleMessage(ctx, &proto.Reset{}); err != nil || s2.state != StateReady {
		t.Fatalf("RESET: err %v, state %s, want READY", err, s2.state)
	}
	retry, err := s2.HandleMessage(ctx, &proto.Begin{Extra: map[string]interface{}{}})
	if err != nil {
		t.Fatalf("retry BEGIN: %v", err)
	}
	if rf := failureOf(retry); rf != nil {
		t.Errorf("the retry BEGIN after RESET was refused (%s: %s) although the slot was freed",
			rf.Code, rf.Message)
	}
}

// TestNewTxFailurePathStillEntersFailed pins that the newTx failure path, the
// quota refusal's neighbour, enters FAILED too.
//
// It is driven by cancelling the context, which makes newTx fail before any
// resource is acquired.
func TestNewTxFailurePathStillEntersFailed(t *testing.T) {
	t.Parallel()
	s := newReadySession(t)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	msgs, err := s.HandleMessage(cancelled, &proto.Begin{Extra: map[string]interface{}{}})
	if err != nil {
		t.Fatalf("BEGIN on a cancelled context: %v", err)
	}
	if failureOf(msgs) == nil {
		t.Skipf("BEGIN on a cancelled context was accepted (%#v); this path cannot be driven "+
			"this way on this build, so the contrast is not asserted here", msgs)
	}
	if s.state != StateFailed {
		t.Errorf("state after a newTx failure = %v, want FAILED. This path is a genuine "+
			"failure to open a transaction", s.state)
	}
}
