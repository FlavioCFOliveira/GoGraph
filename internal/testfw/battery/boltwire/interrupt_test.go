package boltwire

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// slowQuery counts 10^10 rows. Inside an explicit transaction it executes in
// full at RUN, for far longer than resetWithin even on a fast host.
const slowQuery = "WITH range(1, 100000) AS r UNWIND r AS a UNWIND r AS b RETURN count(*) AS c"

// resetWithin bounds how soon the RESET SUCCESS must arrive once the pipeline
// is sent.
const resetWithin = 2 * time.Second

// TestServerStateResetInterruptsRunningWork pipelines RUN of a slow query,
// PULL and RESET inside an explicit transaction. bolt/message.adoc ("Request
// message RESET"): RESET "jumps ahead in the message queue, stopping any unit
// of work that happens to be executing. All the queued messages originally in
// front of the RESET message will then be IGNORED until the RESET position is
// reached." So the RUN answers FAILURE (interrupted) or IGNORED (not yet
// started), the PULL FAILURE or IGNORED, the RESET SUCCESS well before the
// query could finish, and the connection is READY.
func TestServerStateResetInterruptsRunningWork(t *testing.T) {
	env := testfw.Begin(t)
	addr := startServer(t)
	w := dial(t, addr, pickModernVersion(env))
	w.reach(stTxReady, "")
	start := time.Now()
	w.send(run(slowQuery))
	w.send(pullAll)
	w.send(&proto.Reset{})
	if err := w.conn.SetReadDeadline(start.Add(resetWithin)); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"RUN", "PULL"} {
		if got := w.recvBounded(); got != kFailure && got != kIgnored {
			t.Fatalf("%s queued ahead of the RESET: %s, want FAILURE or IGNORED", step, got)
		}
	}
	if got := w.recvBounded(); got != kSuccess {
		t.Fatalf("RESET: %s, want SUCCESS", got)
	}
	env.AddNote(fmt.Sprintf("reset_after=%s", time.Since(start).Round(time.Millisecond)))
	if msg := w.probe(stReady); msg != "" {
		t.Fatalf("after the RESET: want READY: %s", msg)
	}
}

// recvBounded is recv under the read deadline the caller armed: a timeout is a
// test failure naming that bound rather than recv's own.
func (w *wire) recvBounded() string {
	w.t.Helper()
	for {
		b, err := w.cr.ReadMessage()
		if err != nil {
			w.t.Fatalf("no response within %v of the pipeline: %v", resetWithin, err)
		}
		m, err := proto.DecodeResponse(packstream.NewDecoder(bytes.NewReader(b)))
		if err != nil {
			w.t.Fatalf("undecodable response % x: %v", head(b), err)
		}
		switch m.(type) {
		case *proto.Record:
			continue
		case *proto.Success:
			return kSuccess
		case *proto.Failure:
			return kFailure
		case *proto.Ignored:
			return kIgnored
		}
	}
}
