package server_test

// A client that is not logged in cannot make the server hold a large message,
// and what a logged-in client sends stays in the inbound budget for as long as
// the server holds it (rmp #4051).

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

const codeInboundOOM = "Neo.TransientError.General.OutOfMemoryError"

// tokenAuth accepts the one bearer token.
type tokenAuth struct{ token string }

func (a tokenAuth) Authenticate(_, _, credentials string) (server.Identity, error) {
	if credentials != a.token {
		return server.Identity{}, server.ErrAuthFailed
	}
	return server.Identity{Principal: "bearer"}, nil
}

func encoded(t *testing.T, msg any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := packstream.NewEncoder(&buf)
	if err := proto.EncodeRequest(enc, msg); err != nil {
		t.Fatal(err)
	}
	if err := enc.Flush(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// helloOf returns a HELLO of exactly size bytes.
func helloOf(t *testing.T, size int) []byte {
	t.Helper()
	const probe = 1000 // a String of 256 to 65,535 bytes has one length of header
	of := func(n int) []byte {
		return encoded(t, &proto.Hello{Extra: map[string]any{"user_agent": strings.Repeat("a", n)}})
	}
	return of(probe + size - len(of(probe)))
}

// expectRefused reads the FAILURE of a message that is too large and then the end
// of the connection.
func expectRefused(t *testing.T, c *boltTestClient) {
	t.Helper()
	// The text tells it from the refusal of a message that is illegal in its state.
	if f := c.recvFailure(t); f.Code != "Neo.ClientError.Request.Invalid" || !strings.Contains(f.Message, "exceeds the limit") {
		t.Errorf("%s: %s, want Neo.ClientError.Request.Invalid for the limit", f.Code, f.Message)
	}
	if _, err := c.cr.ReadMessage(); !connDropped(err) && !errors.Is(err, io.EOF) {
		t.Errorf("after the FAILURE: %v, want the end of the connection", err)
	}
}

// TestUnauthenticatedLimit_EveryPhase sends a message one byte over the limit in
// each phase without a login, and one of exactly the limit.
func TestUnauthenticatedLimit_EveryPhase(t *testing.T) {
	testfw.Begin(t)
	for _, limit := range []int{0, 4 << 10} { // the default, and an explicit value
		addr := startTestServer(t, server.Options{MaxUnauthenticatedMessageBytes: limit})
		if limit == 0 {
			limit = server.DefaultMaxUnauthenticatedMessageBytes
		}
		open := func(minor uint8) *boltTestClient {
			c := newBoltTestClient(t, addr)
			t.Cleanup(func() { _ = c.conn.Close() })
			c.negotiateVersion(t, 5, minor)
			return c
		}
		send := func(c *boltTestClient, size int) {
			if err := c.cw.WriteMessage(helloOf(t, size)); err != nil {
				t.Fatal(err)
			}
		}

		c := open(4)
		send(c, limit+1)
		expectRefused(t, c)

		c = open(4)
		send(c, limit)
		c.recvSuccess(t)
		send(c, limit+1) // now before LOGON
		expectRefused(t, c)

		c = openReady(t, addr, 5, 4)
		c.sendRequest(t, &proto.Logoff{})
		send(c, limit+1) // sent before the answer to LOGOFF was read
		c.recvSuccess(t)
		expectRefused(t, c)
	}
}

// TestUnauthenticatedLimit_CapsAtMaxMessageBytes: a value above MaxMessageBytes
// does not raise the limit.
func TestUnauthenticatedLimit_CapsAtMaxMessageBytes(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{MaxMessageBytes: 2 << 10, MaxUnauthenticatedMessageBytes: 1 << 20})
	c := newBoltTestClient(t, addr)
	defer c.close(t)
	c.negotiateVersion(t, 5, 4)
	_ = c.cw.WriteMessage(helloOf(t, 2<<10+1)) // the server may end the connection first
	if _, err := c.cr.ReadMessage(); !connDropped(err) {
		t.Fatalf("a message over MaxMessageBytes: %v, want the end of the connection", err)
	}
}

// TestUnauthenticatedLimit_BearerTokenOf8KiB logs in with the default limit.
func TestUnauthenticatedLimit_BearerTokenOf8KiB(t *testing.T) {
	testfw.Begin(t)
	token := strings.Repeat("t", 8<<10)
	addr := startTestServer(t, server.Options{Auth: tokenAuth{token}})
	for _, minor := range []uint8{0, 4} { // credentials in HELLO, and in LOGON
		c := newBoltTestClient(t, addr)
		c.negotiateVersion(t, 5, minor)
		auth := map[string]any{"scheme": "bearer", "credentials": token}
		if minor == 0 {
			c.sendRequest(t, &proto.Hello{Extra: auth})
		} else {
			c.sendRequest(t, &proto.Hello{Extra: map[string]any{"user_agent": "test/1.0"}})
			c.recvSuccess(t)
			c.sendRequest(t, &proto.Logon{Auth: auth})
		}
		c.recvSuccess(t)
		c.run(t, "RETURN 1 AS x", nil)
		c.close(t)
	}
}

// TestUnauthenticatedLimit_LargeRunBehindLogon sends HELLO, LOGON and a RUN over
// the limit in one write: the RUN is judged by the state the LOGON leaves.
func TestUnauthenticatedLimit_LargeRunBehindLogon(t *testing.T) {
	testfw.Begin(t)
	const secret = "s"
	addr := startTestServer(t, server.Options{Auth: tokenAuth{secret}})
	text := strings.Repeat("x", 300<<10)
	for _, good := range []bool{true, false} {
		c := newBoltTestClient(t, addr)
		c.negotiateVersion(t, 5, 4)
		credentials := secret
		if !good {
			credentials = "wrong"
		}
		var wire bytes.Buffer
		w := proto.NewChunkedWriter(&wire)
		for _, m := range []any{
			&proto.Hello{Extra: map[string]any{"user_agent": "test/1.0"}},
			&proto.Logon{Auth: map[string]any{"scheme": "bearer", "credentials": credentials}},
			&proto.Run{Query: "RETURN size($s) AS n", Parameters: map[string]any{"s": text}, Extra: map[string]any{}},
			&proto.Pull{N: -1, QID: -1},
		} {
			if err := w.WriteMessage(encoded(t, m)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := c.conn.Write(wire.Bytes()); err != nil && good {
			t.Fatal(err)
		}
		c.recvSuccess(t) // HELLO
		if !good {
			if f := c.recvFailure(t); f.Code != "Neo.ClientError.Security.Unauthorized" {
				t.Errorf("a wrong LOGON: %q", f.Code)
			}
			if _, err := c.cr.ReadMessage(); err == nil {
				t.Error("a message was answered after a refused LOGON")
			}
			_ = c.conn.Close()
			continue
		}
		c.recvSuccess(t) // LOGON
		c.recvSuccess(t) // RUN
		if r, ok := c.recvResponse(t).(*proto.Record); !ok || r.Data[0] != int64(len(text)) {
			t.Errorf("RECORD %v, want %d", r, len(text))
		}
		c.recvSuccess(t) // PULL
		c.close(t)
	}
}

// waitInboundFree waits until nothing of the inbound budget is in use.
func waitInboundFree(t *testing.T, srv *server.Server, limit int64) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !srv.InboundFreeForTest(limit); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("a part of the inbound budget stays charged")
		}
	}
}

// TestInboundBudget_ParametersOfOpenResults: the parameters of a statement stay
// charged while its result is open, in autocommit and in a transaction, and are
// given back however the result ends.
func TestInboundBudget_ParametersOfOpenResults(t *testing.T) {
	testfw.Begin(t)
	const (
		// A message of 300 KiB in chunks needs 512 KiB of segments and 300 KiB to
		// join them. That fits beside one open result, and not beside two: large
		// messages have five eighths of the limit together.
		limit = 1800 << 10
		q     = "UNWIND range(1, 100) AS i RETURN i, size($s) AS n"
		small = "UNWIND [1, 2] AS i RETURN i, size($s) AS n"
	)
	srv, addr := startTestServerHandle(t, server.Options{MaxInboundDecodeBytes: limit})
	params := map[string]any{"s": strings.Repeat("x", 300<<10)}
	refused := func(c *boltTestClient, query, when string) {
		t.Helper()
		c.sendRequest(t, &proto.Run{Query: query, Parameters: params, Extra: map[string]any{}})
		if f := c.recvFailure(t); f.Code != codeInboundOOM {
			t.Errorf("%s: %q, want %q", when, f.Code, codeInboundOOM)
		}
	}
	reset := func(c *boltTestClient) { // also ends a transaction
		t.Helper()
		c.sendRequest(t, &proto.Reset{})
		c.recvSuccess(t)
	}

	// Two results hold 600 KiB: a third statement does not fit, and does when one
	// of the two ends.
	a, b, c := openReady(t, addr, 5, 4), openReady(t, addr, 5, 4), openReady(t, addr, 5, 4)
	a.run(t, q, params)
	b.run(t, q, params)
	refused(c, q, "a third result")
	reset(c)
	a.sendRequest(t, &proto.Discard{N: -1, QID: -1})
	a.recvSuccess(t)
	c.run(t, q, params)
	reset(b)
	_ = c.conn.Close() // ends its result without a word
	waitInboundFree(t, srv, limit)

	// A transaction may run any number of statements whose results were read.
	b.begin(t)
	for range 8 {
		b.run(t, small, params)
		if rows, _ := b.pullAll(t); len(rows) != 2 {
			t.Fatalf("%d rows, want 2", len(rows))
		}
	}
	if !srv.InboundFreeForTest(limit) {
		t.Error("results that were read to their end hold a part of the budget")
	}
	// Open ones add up, until the transaction ends.
	b.run(t, small, params)
	b.run(t, small, params)
	refused(b, small, "a third open result of a transaction")
	reset(b)
	waitInboundFree(t, srv, limit)

	// So does COMMIT after the streams were read, in another order.
	b.begin(t)
	first := b.run(t, small, params).Metadata["qid"].(int64)
	second := b.run(t, small, params).Metadata["qid"].(int64)
	for _, qid := range []int64{first, second} {
		b.sendRequest(t, &proto.Discard{N: -1, QID: qid})
		b.recvSuccess(t)
	}
	b.commit(t)
	waitInboundFree(t, srv, limit)
	a.close(t)
	b.close(t)
}

// waitCharged waits until a part of the inbound budget is in use and stays so. One
// look is not enough: a message is also charged for the moment in which it is read
// and decoded.
func waitCharged(t *testing.T, srv *server.Server, limit int64, what string) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		seen := 0
		for ; seen < 20 && !srv.InboundFreeForTest(limit); seen++ {
			time.Sleep(time.Millisecond)
		}
		if seen == 20 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%s is not charged to the inbound budget", what)
		}
	}
}

// slowCount occupies the message loop until the connection ends: at PULL in
// autocommit, at RUN in a transaction.
const slowCount = "UNWIND range(1, 100000) AS i UNWIND range(1, 100000) AS j RETURN count(*) AS n"

// TestInboundBudget_WaitingMessages: a message that waits behind a running
// statement is charged, and given back when the connection ends before the
// message is handled.
func TestInboundBudget_WaitingMessages(t *testing.T) {
	testfw.Begin(t)
	const limit = 1 << 20
	srv, addr := startTestServerHandle(t, server.Options{MaxInboundDecodeBytes: limit})
	// The loop ends before or after it takes the message, by chance.
	for range 8 {
		c := openReady(t, addr, 5, 4)
		c.run(t, slowCount, nil)
		c.sendRequest(t, &proto.Pull{N: -1, QID: -1})
		c.sendRequest(t, &proto.Run{
			Query: "RETURN 1", Parameters: map[string]any{"s": strings.Repeat("x", 200<<10)}, Extra: map[string]any{},
		})
		waitCharged(t, srv, limit, "a waiting message")
		_ = c.conn.Close()
		waitInboundFree(t, srv, limit)
	}
}

// TestInboundBudget_RunningStatement: the parameters are charged while the
// statement runs, before there is a result, and given back when it is stopped.
func TestInboundBudget_RunningStatement(t *testing.T) {
	testfw.Begin(t)
	const limit = 1 << 20
	srv, addr := startTestServerHandle(t, server.Options{MaxInboundDecodeBytes: limit})
	c := openReady(t, addr, 5, 4)
	c.begin(t)
	c.sendRequest(t, &proto.Run{
		Query: slowCount, Parameters: map[string]any{"s": strings.Repeat("x", 200<<10)}, Extra: map[string]any{},
	})
	waitCharged(t, srv, limit, "a running statement")
	_ = c.conn.Close()
	waitInboundFree(t, srv, limit)
}
