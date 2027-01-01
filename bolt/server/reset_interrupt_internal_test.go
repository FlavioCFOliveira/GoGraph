package server

// reset_interrupt_internal_test.go — the session and reader halves of the RESET
// jump-ahead (rmp #3718), driven directly so each rule is checked without
// timing: what a message ahead of a pending RESET answers, which bytes the
// reader counts, and the FAILURE code of an interrupted statement.

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestInterruptedResponse_WhileResetPending sends each request to a READY
// session with one RESET pending: request-phase messages are IGNORED and not
// executed, authentication messages fail and close, and RESET itself answers
// SUCCESS {} and READY.
func TestInterruptedResponse_WhileResetPending(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name  string
		msg   any
		close bool // FAILURE Request.Invalid and DEFUNCT; else IGNORED
	}{
		{"RUN", &proto.Run{Query: "CREATE (:Ignored3718) RETURN 1", Parameters: map[string]packstream.Value{}, Extra: map[string]packstream.Value{}}, false},
		{"PULL", &proto.Pull{N: -1, QID: -1}, false},
		{"DISCARD", &proto.Discard{N: -1, QID: -1}, false},
		{"BEGIN", &proto.Begin{Extra: map[string]packstream.Value{}}, false},
		{"COMMIT", &proto.Commit{}, false},
		{"ROLLBACK", &proto.Rollback{}, false},
		{"ROUTE", &proto.Route{Routing: map[string]packstream.Value{}}, false},
		{"TELEMETRY", &proto.Telemetry{API: 1}, false},
		{"HELLO", helloMsg(), true},
		{"LOGON", &proto.Logon{Auth: map[string]packstream.Value{}}, true},
		{"LOGOFF", &proto.Logoff{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := newReadySession(t)
			sess.interrupt.pending.Store(1)
			msgs, err := sess.HandleMessage(context.Background(), tc.msg)
			if err != nil || len(msgs) != 1 {
				t.Fatalf("%s: msgs=%v err=%v", tc.name, msgs, err)
			}
			if tc.close {
				f, ok := msgs[0].(*proto.Failure)
				if !ok || f.Code != "Neo.ClientError.Request.Invalid" || sess.state != StateDefunct {
					t.Fatalf("%s while a RESET is pending: %v, state %s; want FAILURE Request.Invalid and DEFUNCT", tc.name, msgs[0], sess.state)
				}
				return
			}
			if _, ok := msgs[0].(*proto.Ignored); !ok || sess.state != StateReady {
				t.Fatalf("%s while a RESET is pending: %T, state %s; want IGNORED and READY unchanged", tc.name, msgs[0], sess.state)
			}
			mustSucceed(t, sess, &proto.Reset{})
			if sess.state != StateReady {
				t.Fatalf("state after RESET: %s, want READY", sess.state)
			}
			sess.interrupt.pending.Store(0)
			res, err := sess.eng.RunAny(context.Background(), "MATCH (n:Ignored3718) RETURN count(n) AS c", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Close() }()
			if !res.Next() || res.ValueAt(0).String() != "0" {
				t.Fatalf("%s while a RESET is pending was executed: count %v", tc.name, res.ValueAt(0))
			}
		})
	}
}

// TestResetInterrupt_Observe checks the reader half: only the exact bytes of a
// RESET on an armed (authenticated) connection are counted, and the work
// context is cancelled only while the loop is executing a message.
func TestResetInterrupt_Observe(t *testing.T) {
	testfw.Begin(t)
	var ri resetInterrupt
	cancelled := 0
	ri.setCancel(func() { cancelled++ })
	reset := []byte{0xB0, proto.TagReset}

	if ri.observe(reset) || ri.pending.Load() != 0 {
		t.Fatal("RESET before authentication was counted; it must stay in order (rmp #3713)")
	}
	ri.armed.Store(true)
	for _, raw := range [][]byte{{0xB0, proto.TagRun}, {0xB1, proto.TagReset, 0x01}, {0xB0}, nil} {
		if ri.observe(raw) {
			t.Fatalf("% x counted as a RESET", raw)
		}
	}
	if !ri.observe(reset) || ri.pending.Load() != 1 || cancelled != 0 {
		t.Fatalf("idle RESET: pending %d, cancelled %d; want 1 and 0", ri.pending.Load(), cancelled)
	}
	ri.busy.Store(true)
	if !ri.observe(reset) || ri.pending.Load() != 2 || cancelled != 1 {
		t.Fatalf("RESET while busy: pending %d, cancelled %d; want 2 and 1", ri.pending.Load(), cancelled)
	}
}

// TestErrFailure_InterruptCode checks the FAILURE code of a cancelled
// statement: RequestInterrupted while a RESET is pending, the operator
// termination code otherwise.
func TestErrFailure_InterruptCode(t *testing.T) {
	testfw.Begin(t)
	sess := newSession(newTestEngine(t), NoAuthHandler{}, "")
	err := fmt.Errorf("statement: %w", context.Canceled)
	if f := sess.errFailure(err); f.Code != "Neo.ClientError.Transaction.Terminated" {
		t.Fatalf("no RESET pending: code %q, want Neo.ClientError.Transaction.Terminated", f.Code)
	}
	sess.interrupt.pending.Store(1)
	if f := sess.errFailure(err); f.Code != codeRequestInterrupted {
		t.Fatalf("RESET pending: code %q, want %s", f.Code, codeRequestInterrupted)
	}
	if f := sess.errFailure(context.DeadlineExceeded); f.Code != "Neo.ClientError.Transaction.TransactionTimedOut" {
		t.Fatalf("deadline with a RESET pending: code %q, want TransactionTimedOut", f.Code)
	}
}

// TestResetBehindReset_4157: the reader sees the second of two RESETs when the loop has taken the first and
// has not looked at its context yet. The first one succeeds all the same. When no RESET waits, the context
// ended because the connection or the server does, and the RESET is refused.
func TestResetBehindReset_4157(t *testing.T) {
	testfw.Begin(t)
	for _, waiting := range []int32{1, 0} {
		sess := newSession(newTestEngine(t), NoAuthHandler{}, "")
		sess.authenticated, sess.state = true, StateReady
		sess.interrupt.pending.Store(waiting)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		resp, err := sess.HandleMessage(ctx, &proto.Reset{})
		if err != nil || len(resp) != 1 {
			t.Fatalf("%d waiting: %v, %v", waiting, resp, err)
		}
		if _, ok := resp[0].(*proto.Success); ok != (waiting > 0) || ok && sess.state != StateReady {
			t.Errorf("%d waiting: %#v in state %v", waiting, resp[0], sess.state)
		}
	}
}
