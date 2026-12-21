package server

// telemetry_reset_internal_test.go — white-box gates for the session and
// state-machine side of TELEMETRY (rmp #3710) and of RESET before READY
// (rmp #3713). The wire behaviour is covered by telemetry_3710_test.go and
// reset_preauth_3713_test.go.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestSession_TelemetryVersionGate drives the exported HandleMessage: at Bolt
// 5.4 TELEMETRY in READY answers SUCCESS and stays in READY; below 5.4 (the
// zero-value version) it is an unrecognised message and enters FAILED.
func TestSession_TelemetryVersionGate(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name    string
		ver     proto.Version
		success bool
		want    State
	}{
		{"5.4", proto.Version{Major: 5, Minor: 4}, true, StateReady},
		{"6.0", proto.Version{Major: 6, Minor: 0}, true, StateReady},
		{"5.3", proto.Version{Major: 5, Minor: 3}, false, StateFailed},
		{"zero", proto.Version{}, false, StateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := newSession(newTestEngine(t), NoAuthHandler{}, "")
			sess.setBoltVersion(tc.ver)
			sess.state, sess.authenticated = StateReady, true
			msgs, err := sess.HandleMessage(context.Background(), &proto.Telemetry{API: 0})
			if err != nil || len(msgs) != 1 {
				t.Fatalf("HandleMessage: %v, %d responses", err, len(msgs))
			}
			if _, ok := msgs[0].(*proto.Success); ok != tc.success {
				t.Fatalf("response %T, want success=%v", msgs[0], tc.success)
			}
			if sess.state != tc.want {
				t.Fatalf("state %s, want %s", sess.state, tc.want)
			}
		})
	}
}

// TestSession_TelemetryInFailedIsIgnored: on an authenticated FAILED session at
// 5.4 TELEMETRY answers IGNORED and the state stays FAILED.
func TestSession_TelemetryInFailedIsIgnored(t *testing.T) {
	testfw.Begin(t)
	sess := newSession(newTestEngine(t), NoAuthHandler{}, "")
	sess.setBoltVersion(proto.Version{Major: 5, Minor: 4})
	sess.state, sess.authenticated = StateFailed, true
	msgs, err := sess.HandleMessage(context.Background(), &proto.Telemetry{API: 1})
	if err != nil || len(msgs) != 1 {
		t.Fatalf("HandleMessage: %v, %d responses", err, len(msgs))
	}
	if _, ok := msgs[0].(*proto.Ignored); !ok || sess.state != StateFailed {
		t.Fatalf("response %T state %s, want IGNORED and FAILED", msgs[0], sess.state)
	}
}

// TestSession_ResetBeforeReadyIsDefunct sends RESET in NEGOTIATION and in
// AUTHENTICATION: FAILURE (Neo.ClientError.Request.Invalid) and DEFUNCT, the
// state on which the serve loop closes the connection.
func TestSession_ResetBeforeReadyIsDefunct(t *testing.T) {
	testfw.Begin(t)
	for _, st := range []State{StateNegotiation, StateAuthentication} {
		t.Run(st.String(), func(t *testing.T) {
			sess := newSession(newTestEngine(t), NoAuthHandler{}, "")
			sess.setBoltVersion(proto.Version{Major: 5, Minor: 4})
			sess.state = st
			msgs, err := sess.HandleMessage(context.Background(), &proto.Reset{})
			if err != nil || len(msgs) != 1 {
				t.Fatalf("HandleMessage: %v, %d responses", err, len(msgs))
			}
			f, ok := msgs[0].(*proto.Failure)
			if !ok || f.Code != "Neo.ClientError.Request.Invalid" {
				t.Fatalf("response %#v, want FAILURE Neo.ClientError.Request.Invalid", msgs[0])
			}
			if sess.state != StateDefunct || sess.authenticated {
				t.Fatalf("state %s authenticated %v, want DEFUNCT and unauthenticated", sess.state, sess.authenticated)
			}
		})
	}
}

// TestTransition_TelemetryAndPreReadyReset pins the state-machine rows: READY +
// TELEMETRY stays READY, TELEMETRY elsewhere is illegal, and RESET before READY
// is illegal with DEFUNCT as the next state.
func TestTransition_TelemetryAndPreReadyReset(t *testing.T) {
	testfw.Begin(t)
	if next, err := Transition(StateReady, &proto.Telemetry{}, true); next != StateReady || err != nil {
		t.Fatalf("READY + TELEMETRY = %s, %v; want READY", next, err)
	}
	for _, st := range []State{StateNegotiation, StateAuthentication, StateStreaming, StateTxReady, StateTxStreaming, StateFailed} {
		if _, err := Transition(st, &proto.Telemetry{}, true); !errors.Is(err, ErrInvalidTransition) {
			t.Fatalf("%s + TELEMETRY: err %v, want ErrInvalidTransition", st, err)
		}
	}
	for _, st := range []State{StateConnected, StateNegotiation, StateAuthentication} {
		if next, err := Transition(st, &proto.Reset{}, true); next != StateDefunct || !errors.Is(err, ErrInvalidTransition) {
			t.Fatalf("%s + RESET = %s, %v; want DEFUNCT, ErrInvalidTransition", st, next, err)
		}
	}
}
