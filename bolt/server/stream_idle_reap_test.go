package server_test

// stream_idle_reap_test.go — decision D4 (rmp #3224 step 3): MaxTxIdleTime
// reclaims an autocommit result stream its client left open and silent, which
// releases the stream's read snapshot, and the client's next message is told
// why its stream ended.

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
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

// timerCountingClock is a clock.Clock that counts the timers armed on it. Safe
// for concurrent use: the count is atomic and the embedded Fake is.
type timerCountingClock struct {
	clock.Clock
	timers atomic.Int64
}

func (c *timerCountingClock) NewTimer(d time.Duration) clock.Timer {
	c.timers.Add(1)
	return c.Clock.NewTimer(d)
}

// TestIdleBound_ArmsOnlyForAStreamedAutocommitResult pins the scope of decision
// D4: MaxTxIdleTime bounds an autocommit result that holds a read snapshot, which
// only a STREAMED Result does. A write is executed and committed in full at RUN,
// so its materialised Result holds no snapshot and must arm no reclaim timer.
// Before the fix every autocommit RUN armed one, which the internal/sim
// transaction-registry oracles caught as two timers per honest write window.
func TestIdleBound_ArmsOnlyForAStreamedAutocommitResult(t *testing.T) {
	t.Parallel()
	clk := &timerCountingClock{Clock: clock.NewFake(time.Unix(0, 0))}
	addr := startTestServerWithClock(t, server.Options{MaxTxIdleTime: time.Second}, clk)

	c := newBoltTestClient(t, addr)
	defer c.close(t)
	c.negotiate(t)
	c.hello(t)

	// The timer is armed after RUN's response is written, on the connection's
	// own goroutine, before it reads the PULL; so once the PULL is answered the
	// RUN's arming, if any, has happened.
	base := clk.timers.Load()
	c.run(t, "CREATE (n:IdleBoundWrite) RETURN n", nil)
	if recs, _ := c.pullAll(t); len(recs) != 1 {
		t.Fatalf("write returned %d record(s), want 1", len(recs))
	}
	if got := clk.timers.Load() - base; got != 0 {
		t.Fatalf("a materialised autocommit write armed %d reclaim timer(s), want 0: it holds no snapshot", got)
	}

	// Control: a streamed read must arm exactly one, or the check above is vacuous.
	c.run(t, "UNWIND range(1, 3) AS x RETURN x", nil)
	if recs, _ := c.pullAll(t); len(recs) != 3 {
		t.Fatalf("read returned %d record(s), want 3", len(recs))
	}
	if got := clk.timers.Load() - base; got != 1 {
		t.Fatalf("a streamed autocommit read armed %d reclaim timer(s), want 1", got)
	}
}
