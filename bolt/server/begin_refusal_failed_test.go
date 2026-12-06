package server

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// TestBegin_RefusedModeFailsThePipeline guards rmp #3187.
//
// A driver pipelines BEGIN, RUN and PULL. A BEGIN refused for an unsupported
// access mode answered FAILURE but left the session in READY, so the pipelined
// RUN executed in AUTOCOMMIT and its write was committed outside the transaction
// the client had asked for. The refusal must enter FAILED: the RUN and PULL are
// IGNORED, nothing is written, and RESET recovers the session.
func TestBegin_RefusedModeFailsThePipeline(t *testing.T) {
	t.Parallel()
	sess := newReadySession(t)
	ctx := context.Background()

	pipeline := []struct {
		msg  any
		want string
	}{
		{&proto.Begin{Extra: map[string]packstream.Value{"mode": "x"}}, "FAILURE"},
		{&proto.Run{Query: "CREATE (:Leaked)", Parameters: map[string]packstream.Value{}, Extra: map[string]packstream.Value{}}, "IGNORED"},
		{&proto.Pull{N: -1, QID: -1}, "IGNORED"},
	}
	for _, step := range pipeline {
		msgs, err := sess.HandleMessage(ctx, step.msg)
		if err != nil {
			t.Fatalf("%T: %v", step.msg, err)
		}
		var got string
		switch msgs[len(msgs)-1].(type) {
		case *proto.Failure:
			got = "FAILURE"
		case *proto.Ignored:
			got = "IGNORED"
		case *proto.Success:
			got = "SUCCESS"
		}
		if got != step.want {
			t.Fatalf("%T after a refused BEGIN: %s (%#v), want %s; state %s",
				step.msg, got, msgs[len(msgs)-1], step.want, sess.state)
		}
		if sess.state != StateFailed {
			t.Fatalf("%T: state %s, want FAILED", step.msg, sess.state)
		}
	}

	res, err := sess.eng.RunAny(ctx, "MATCH (n:Leaked) RETURN count(n) AS c", nil)
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	defer func() { _ = res.Close() }() // read-only
	if !res.Next() {
		t.Fatalf("count: no row (%v)", res.Err())
	}
	if n := res.ValueAt(0); n != expr.IntegerValue(0) {
		t.Fatalf("the pipelined CREATE was executed: %v :Leaked nodes, want 0", n)
	}

	if _, err := sess.HandleMessage(ctx, &proto.Reset{}); err != nil || sess.state != StateReady {
		t.Fatalf("RESET: err %v, state %s, want READY", err, sess.state)
	}
}
