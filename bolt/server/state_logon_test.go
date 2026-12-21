package server

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
)

// logonMsg builds a LOGON proto message with the "none" scheme.
func logonMsg() *proto.Logon {
	return &proto.Logon{
		Auth: map[string]packstream.Value{
			"scheme":      "none",
			"principal":   "user",
			"credentials": "",
		},
	}
}

// TestLogon_WrongStartingStates covers T668 AC2:
// "Wrong starting state yields Defunct or a documented illegal-transition error."
//
// The Bolt 5.1 server-state specification admits LOGON only in AUTHENTICATION
// (rmp #3188). Every other state must produce a *proto.Failure and move the
// session to FAILED; READY and TX_READY are covered by
// TestSession_Logon_WrongState.
func TestLogon_WrongStartingStates(t *testing.T) {
	t.Parallel()

	states := []struct {
		name  string
		setup func(t *testing.T) *Session
	}{
		{
			name: "from_negotiation",
			setup: func(t *testing.T) *Session {
				t.Helper()
				return newSession(newTestEngine(t), NoAuthHandler{}, "")
				// starts in NEGOTIATION — no extra setup needed
			},
		},
		{
			name: "from_streaming",
			setup: func(t *testing.T) *Session {
				t.Helper()
				sess := newReadySession(t)
				if _, err := sess.HandleMessage(context.Background(), &proto.Run{
					Query: "MATCH (n) RETURN n",
					Extra: map[string]interface{}{},
				}); err != nil {
					t.Fatalf("RUN: %v", err)
				}
				if sess.state != StateStreaming {
					t.Fatalf("pre-condition: want STREAMING, got %v", sess.state)
				}
				return sess
			},
		},
		{
			name: "from_tx_streaming",
			setup: func(t *testing.T) *Session {
				t.Helper()
				sess := newReadySession(t)
				if _, err := sess.HandleMessage(context.Background(), &proto.Begin{
					Extra: map[string]interface{}{},
				}); err != nil {
					t.Fatalf("BEGIN: %v", err)
				}
				if _, err := sess.HandleMessage(context.Background(), &proto.Run{
					Query: "MATCH (n) RETURN n",
					Extra: map[string]interface{}{},
				}); err != nil {
					t.Fatalf("RUN in tx: %v", err)
				}
				if sess.state != StateTxStreaming {
					t.Fatalf("pre-condition: want TX_STREAMING, got %v", sess.state)
				}
				return sess
			},
		},
		{
			name: "from_failed",
			setup: func(t *testing.T) *Session {
				t.Helper()
				sess := newSession(newTestEngine(t), NoAuthHandler{}, "")
				sess.state = StateFailed
				return sess
			},
		},
	}

	for _, tc := range states {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := tc.setup(t)

			msgs, err := sess.HandleMessage(context.Background(), logonMsg())
			if err != nil {
				t.Fatalf("HandleMessage: %v", err)
			}
			if len(msgs) != 1 {
				t.Fatalf("response count: got %d, want 1", len(msgs))
			}
			if _, ok := msgs[0].(*proto.Failure); !ok {
				t.Fatalf("expected *proto.Failure, got %T", msgs[0])
			}
			// An illegal LOGON is a protocol error: DEFUNCT, the connection
			// closes (rmp #3717).
			if sess.state != StateDefunct {
				t.Fatalf("state after illegal Logon: got %v, want DEFUNCT", sess.state)
			}
		})
	}
}

// TestLogon_RefusedInTxReady: LOGON is illegal in TX_READY (rmp #3188). The
// protocol error closes the connection and reclaims the open transaction
// (#1312, rmp #3717).
func TestLogon_RefusedInTxReady(t *testing.T) {
	t.Parallel()
	sess := newReadySession(t)
	if _, err := sess.HandleMessage(context.Background(), &proto.Begin{
		Extra: map[string]interface{}{},
	}); err != nil {
		t.Fatalf("BEGIN: %v", err)
	}
	if sess.state != StateTxReady {
		t.Fatalf("pre-condition: want TX_READY, got %v", sess.state)
	}

	msgs, err := sess.HandleMessage(context.Background(), logonMsg())
	if err != nil {
		t.Fatalf("Logon in TX_READY: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("response count: got %d, want 1", len(msgs))
	}
	if _, ok := msgs[0].(*proto.Failure); !ok {
		t.Fatalf("expected *proto.Failure, got %T", msgs[0])
	}
	if sess.state != StateDefunct || sess.tx != nil {
		t.Fatalf("after Logon in TX_READY: state=%v tx open=%v, want DEFUNCT and no transaction", sess.state, sess.tx != nil)
	}
}
