package server_test

// terminate_interrupt_3725_test.go — Server.TerminateTransaction interrupts a
// statement already executing when no transaction timeout is configured
// (rmp #3725).
//
// newTx used to install a no-op cancel when the transaction had no timeout, and
// DefaultTxTimeout is 0 by default (rmp #2807), so on a default-configured
// server the termination cancelled nothing: the statement ran to completion and
// only then was the transaction rolled back.
//
// The slow statement is a per-row CREATE over boltslow3718 (registered in
// reset_interrupt_3718_test.go, 1 ms per call): 200 000 rows run for about
// 200 s unless interrupted. Not parallel: it shares that call counter.

import (
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

const slowCreate3725 = "UNWIND range(1, 200000) AS x CREATE (:T3725 {v: boltslow3718(x)})"

// TestTerminateTransaction_InterruptsRunningStatementWithoutTimeout terminates
// an explicit transaction while its statement executes, with no transaction
// timeout configured: the statement stops within terminateBound, the client is
// told Neo.ClientError.Transaction.Terminated, nothing it wrote survives, and
// the connection recovers with RESET.
func TestTerminateTransaction_InterruptsRunningStatementWithoutTimeout(t *testing.T) {
	testfw.Begin(t)
	// terminateBound is how soon the statement's FAILURE must arrive once the
	// termination is requested; uninterrupted it would run for about 200 s.
	const terminateBound = 3 * time.Second
	// DefaultTxTimeout and MaxTxIdleTime are left at 0, so nothing bounds the
	// transaction and only the operator can end it.
	srv, addr := startTestServerHandle(t, server.Options{ConnTimeout: 30 * time.Second})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)

	c.begin(t)
	resetSlowCount.Store(0)
	c.sendRequest(t, run3717(slowCreate3725, nil))
	c.sendRequest(t, &proto.Pull{N: -1, QID: -1})
	deadline := time.Now().Add(3 * time.Second)
	for resetSlowCount.Load() < 5 {
		if time.Now().After(deadline) {
			t.Fatalf("the slow statement never started: %d calls", resetSlowCount.Load())
		}
		time.Sleep(2 * time.Millisecond)
	}

	infos := waitForTransactions(t, srv, 1)
	if err := srv.TerminateTransaction(infos[0].ID); err != nil {
		t.Fatalf("TerminateTransaction: %v", err)
	}
	if err := c.conn.SetReadDeadline(time.Now().Add(terminateBound)); err != nil {
		t.Fatal(err)
	}

	// A statement interrupted mid-pipeline answers RUN SUCCESS and delivers the
	// cancellation at PULL (Tx.Run); one interrupted before its pipeline ran
	// fails at RUN, and the queued PULL is then IGNORED. Both report the
	// operator-termination code (rmp #2560).
	const wantCode = "Neo.ClientError.Transaction.Terminated"
	switch r := c.recvResponse(t).(type) {
	case *proto.Success:
		if f := c.recvFailure(t); f.Code != wantCode {
			t.Fatalf("PULL of the terminated statement: FAILURE code %q, want %q", f.Code, wantCode)
		}
	case *proto.Failure:
		if r.Code != wantCode {
			t.Fatalf("RUN of the terminated statement: FAILURE code %q, want %q", r.Code, wantCode)
		}
		if p, ok := c.recvResponse(t).(*proto.Ignored); !ok {
			t.Fatalf("PULL after the failed RUN: %T, want IGNORED", p)
		}
	default:
		t.Fatalf("RUN of the terminated statement: %T, want SUCCESS or FAILURE", r)
	}

	c1 := resetSlowCount.Load()
	time.Sleep(100 * time.Millisecond)
	if d := resetSlowCount.Load() - c1; d > 2 {
		t.Fatalf("the terminated statement kept running: %d more calls in 100 ms", d)
	}
	waitForTransactions(t, srv, 0)

	c.sendRequest(t, &proto.Reset{})
	c.recvSuccess(t)
	c.run(t, "MATCH (n:T3725) RETURN count(n) AS c", nil)
	if records, _ := c.pullAll(t); len(records) != 1 || records[0][0] != int64(0) {
		t.Fatalf(":T3725 nodes after the termination: %v, want [[0]]", records)
	}
	assertReady(t, c)
}
