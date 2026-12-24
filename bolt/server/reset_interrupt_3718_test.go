package server_test

// reset_interrupt_3718_test.go — RESET interrupts running work (rmp #3718,
// ruling rmp #3709 DECISION 6632).
//
//   - bolt/message.adoc, "Request message RESET": "on arrival at the server, it
//     jumps ahead in the message queue, stopping any unit of work that happens
//     to be executing. All the queued messages originally in front of the RESET
//     message will then be IGNORED until the RESET position is reached."
//   - The interrupted statement answers FAILURE
//     Neo.TransientError.General.RequestInterrupted; every RESET answers
//     SUCCESS {} and the connection returns to READY.
//
// The slow statement is a per-row CREATE over boltslow3718, which sleeps 1 ms
// per call: 200 000 rows run for about 200 s unless interrupted. Each test
// waits until the statement is demonstrably executing before sending RESET, so
// the outcome is deterministic. Not parallel: the tests share the call counter.

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// resetSlowCount counts boltslow3718 calls.
var resetSlowCount atomic.Int64

func init() {
	funcs.DefaultRegistry.Register("boltslow3718", func(args []expr.Value) (expr.Value, error) {
		resetSlowCount.Add(1)
		time.Sleep(time.Millisecond)
		if len(args) > 0 {
			return args[0], nil
		}
		return expr.IntegerValue(1), nil
	})
}

const (
	slowCreate3718 = "UNWIND range(1, 200000) AS x CREATE (:I3718 {v: boltslow3718(x)})"
	// resetBound is how soon the RESET SUCCESS must arrive once sent; the
	// statement would run for about 200 s.
	resetBound = 3 * time.Second
)

// startSlow3718 sends RUN of the slow statement and PULL without reading, and
// returns once the statement is executing.
func startSlow3718(t *testing.T, c *boltTestClient) {
	t.Helper()
	resetSlowCount.Store(0)
	c.sendRequest(t, run3717(slowCreate3718, nil))
	c.sendRequest(t, &proto.Pull{N: -1, QID: -1})
	deadline := time.Now().Add(3 * time.Second)
	for resetSlowCount.Load() < 5 {
		if time.Now().After(deadline) {
			t.Fatalf("the slow statement never started: %d calls", resetSlowCount.Load())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// expectInterrupted reads the RUN and PULL responses of startSlow3718 after a
// RESET was sent: the RUN FAILURE RequestInterrupted, the PULL IGNORED.
func expectInterrupted(t *testing.T, c *boltTestClient) {
	t.Helper()
	if err := c.conn.SetReadDeadline(time.Now().Add(resetBound)); err != nil {
		t.Fatal(err)
	}
	if f := c.recvFailure(t); f.Code != "Neo.TransientError.General.RequestInterrupted" {
		t.Fatalf("interrupted RUN: FAILURE code %q, want Neo.TransientError.General.RequestInterrupted", f.Code)
	}
	if r, ok := c.recvResponse(t).(*proto.Ignored); !ok {
		t.Fatalf("PULL queued ahead of the RESET: %T, want IGNORED", r)
	}
}

// expectStopped asserts the statement does no more work and wrote nothing.
func expectStopped(t *testing.T, c *boltTestClient) {
	t.Helper()
	c1 := resetSlowCount.Load()
	time.Sleep(100 * time.Millisecond)
	if d := resetSlowCount.Load() - c1; d > 2 {
		t.Fatalf("the interrupted statement kept running: %d more calls in 100 ms", d)
	}
	c.run(t, "MATCH (n:I3718) RETURN count(n) AS c", nil)
	if records, _ := c.pullAll(t); len(records) != 1 || records[0][0] != int64(0) {
		t.Fatalf(":I3718 nodes after the interrupt: %v, want [[0]]", records)
	}
}

// TestResetInterrupt_AutocommitRun interrupts an executing autocommit RUN.
func TestResetInterrupt_AutocommitRun(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{ConnTimeout: 30 * time.Second})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	startSlow3718(t, c)
	c.sendRequest(t, &proto.Reset{})
	expectInterrupted(t, c)
	c.recvSuccess(t)
	expectStopped(t, c)
	assertReady(t, c)
}

// TestResetInterrupt_ExplicitTx interrupts a RUN executing in an explicit
// transaction: the transaction is rolled back.
func TestResetInterrupt_ExplicitTx(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{ConnTimeout: 30 * time.Second})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	c.begin(t)
	startSlow3718(t, c)
	c.sendRequest(t, &proto.Reset{})
	expectInterrupted(t, c)
	c.recvSuccess(t)
	expectStopped(t, c)
	assertReady(t, c)
}

// TestResetInterrupt_TwoResets pipelines two RESETs behind the executing RUN:
// each answers SUCCESS {}, as the appendix requires (Neo4j's IGNORED for all
// but the last is not copied: the Go driver treats it as a protocol violation).
func TestResetInterrupt_TwoResets(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{ConnTimeout: 30 * time.Second})
	c := newBoltTestClient(t, addr)
	defer c.close(t)
	c.negotiateVersion(t, 5, 0)
	c.hello(t)
	resetSlowCount.Store(0)
	c.sendRequest(t, run3717(slowCreate3718, nil))
	deadline := time.Now().Add(3 * time.Second)
	for resetSlowCount.Load() < 5 {
		if time.Now().After(deadline) {
			t.Fatalf("the slow statement never started: %d calls", resetSlowCount.Load())
		}
		time.Sleep(2 * time.Millisecond)
	}
	c.sendRequest(t, &proto.Reset{})
	c.sendRequest(t, &proto.Reset{})
	if err := c.conn.SetReadDeadline(time.Now().Add(resetBound)); err != nil {
		t.Fatal(err)
	}
	if f := c.recvFailure(t); f.Code != "Neo.TransientError.General.RequestInterrupted" {
		t.Fatalf("interrupted RUN: FAILURE code %q, want Neo.TransientError.General.RequestInterrupted", f.Code)
	}
	for i := 1; i <= 2; i++ {
		if s := c.recvSuccess(t); len(s.Metadata) != 0 {
			t.Fatalf("RESET %d: SUCCESS %v, want SUCCESS {}", i, s.Metadata)
		}
	}
	expectStopped(t, c)
	assertReady(t, c)
}

// TestResetInterrupt_LogoffQueuedFailsAndCloses queues LOGOFF between the
// executing RUN and the RESET: the RUN is interrupted, and LOGOFF, an
// authentication message, is a protocol error while the RESET is pending.
func TestResetInterrupt_LogoffQueuedFailsAndCloses(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{ConnTimeout: 30 * time.Second})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	resetSlowCount.Store(0)
	c.sendRequest(t, run3717(slowCreate3718, nil))
	deadline := time.Now().Add(3 * time.Second)
	for resetSlowCount.Load() < 5 {
		if time.Now().After(deadline) {
			t.Fatalf("the slow statement never started: %d calls", resetSlowCount.Load())
		}
		time.Sleep(2 * time.Millisecond)
	}
	c.sendRequest(t, &proto.Logoff{})
	c.sendRequest(t, &proto.Reset{})
	if err := c.conn.SetReadDeadline(time.Now().Add(resetBound)); err != nil {
		t.Fatal(err)
	}
	if f := c.recvFailure(t); f.Code != "Neo.TransientError.General.RequestInterrupted" {
		t.Fatalf("interrupted RUN: FAILURE code %q, want Neo.TransientError.General.RequestInterrupted", f.Code)
	}
	if f := c.recvFailure(t); f.Code != "Neo.ClientError.Request.Invalid" {
		t.Fatalf("LOGOFF while the RESET is pending: FAILURE code %q, want Neo.ClientError.Request.Invalid", f.Code)
	}
	assertClosed(t, c)
}

// TestResetInterrupt_IdleResetKeepsConnectionUsable sends RESET with nothing
// executing, repeatedly, between statements: each answers SUCCESS {} and the
// following statement runs normally (the jump-ahead interrupts nothing).
func TestResetInterrupt_IdleResetKeepsConnectionUsable(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	for i := range 3 {
		c.sendRequest(t, &proto.Reset{})
		c.recvSuccess(t)
		c.run(t, "RETURN $i AS i", map[string]any{"i": int64(i)})
		if records, _ := c.pullAll(t); len(records) != 1 || records[0][0] != packstream.Value(int64(i)) {
			t.Fatalf("statement %d after RESET: %v, want [[%d]]", i, records, i)
		}
	}
}
