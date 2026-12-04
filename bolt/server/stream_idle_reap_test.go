package server_test

// stream_idle_reap_test.go — decision D4 (rmp #3224 step 3): MaxTxIdleTime
// reclaims an autocommit result stream its client left open and silent, which
// releases the stream's read snapshot, and the client's next message is told
// why its stream ended.

import (
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func TestIdleAutocommitStream_IsReaped(t *testing.T) {
	t.Parallel()
	const idleBound = 300 * time.Millisecond
	g := lpg.New[string, float64](adjlist.Config{})
	eng := cypher.NewEngine(g)
	addr := startTestServerWithEngine(t, eng, server.Options{
		ConnTimeout:   30 * time.Second,
		MaxTxIdleTime: idleBound,
	})

	c := newBoltTestClient(t, addr)
	defer c.close(t)
	c.negotiate(t)
	c.hello(t)
	c.run(t, "UNWIND range(1, 100) AS x RETURN x", nil)
	c.sendRequest(t, &proto.Pull{N: 1, QID: -1})
	if _, ok := c.recvResponse(t).(*proto.Record); !ok {
		t.Fatal("PULL 1 sent no RECORD")
	}
	if s := c.recvSuccess(t); s.Metadata["has_more"] != true {
		t.Fatalf("PULL 1 SUCCESS %v, want has_more", s.Metadata)
	}
	if got := g.MVCCStats().ActiveSnapshots; got != 1 {
		t.Fatalf("%d snapshots with an open stream, want 1: the stream holds none, so this test proves nothing", got)
	}

	deadline := time.Now().Add(idleBound * 20)
	for g.MVCCStats().ActiveSnapshots != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the idle stream still holds its snapshot after %v (idle bound %v)", idleBound*20, idleBound)
		}
		time.Sleep(10 * time.Millisecond)
	}

	c.sendRequest(t, &proto.Pull{N: -1, QID: -1})
	if f := c.recvFailure(t); f.Code != "Neo.ClientError.Transaction.TransactionTimedOut" {
		t.Fatalf("the next message after the reap: FAILURE %s, want TransactionTimedOut", f.Code)
	}
}
