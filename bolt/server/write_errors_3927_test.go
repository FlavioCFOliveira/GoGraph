package server

// write_errors_3927_test.go — a write that fails below a LIMIT 0 is a FAILURE over Bolt,
// and leaves nothing (rmp #3927).

import (
	"context"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestFailedWriteUnderLimitZero_3927(t *testing.T) {
	testfw.Begin(t)
	ctx := context.Background()
	const stmt = "UNWIND [1, 0] AS a CREATE (n:Zz {k: 1 / a}) RETURN 1 AS n LIMIT 0"
	begin, commit := &proto.Begin{Extra: map[string]any{}}, &proto.Commit{}
	run := &proto.Run{Query: stmt, Extra: map[string]any{}}
	pull, discard := &proto.Pull{N: -1, QID: -1}, &proto.Discard{N: -1, QID: -1}
	for name, msgs := range map[string][]any{
		"PULL":                      {run, pull},
		"PULL 1":                    {run, &proto.Pull{N: 1, QID: -1}},
		"DISCARD":                   {run, discard},
		"transaction, PULL, COMMIT": {begin, run, pull, commit},
		"transaction, DISCARD":      {begin, run, discard, commit},
	} {
		t.Run(name, func(t *testing.T) {
			eng := newTestEngine(t)
			sess := newSession(eng, NoAuthHandler{}, "")
			if _, err := sess.HandleMessage(ctx, helloMsg()); err != nil {
				t.Fatal(err)
			}
			var failure *proto.Failure
			for _, m := range msgs {
				resp, err := sess.HandleMessage(ctx, m)
				if err != nil {
					t.Fatalf("%T: %v", m, err)
				}
				if f, ok := resp[len(resp)-1].(*proto.Failure); ok && failure == nil {
					failure = f
				}
			}
			if failure == nil || !strings.Contains(failure.Message, "by zero") {
				t.Errorf("failure %+v, want one with %q", failure, "by zero")
			}
			res, err := eng.RunAny(ctx, "MATCH (n) RETURN n", nil)
			if err != nil {
				t.Fatal(err)
			}
			if res.Next() {
				t.Errorf("the failed statement left %v", res.ValueAt(0))
			}
			if err := res.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
