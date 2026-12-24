package server_test

// logoff_spec_3188_test.go — LOGON/LOGOFF over a real socket against the Bolt
// 5.1 specification (rmp #3188):
//
//   - message spec, §"Request message LOGOFF": on success the server "enter[s]
//     the AUTHENTICATION state"; "If LOGOFF message is received while the server
//     is not in the READY state, it should trigger a FAILURE followed by
//     immediate closure of the connection."
//   - server-state spec, §"Version 5.1": LOGON "can only be received in the
//     AUTHENTICATION state".

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
)

// logon51 sends a LOGON with the none scheme as principal and returns the reply.
func (c *boltTestClient) logon51(t *testing.T, principal string) any {
	t.Helper()
	c.sendRequest(t, &proto.Logon{Auth: map[string]packstream.Value{
		"scheme": "none", "principal": principal, "credentials": "",
	}})
	return c.recvResponse(t)
}

// open51 negotiates Bolt 5.4 and completes the deferred-auth handshake
// (credential-less HELLO, then LOGON), leaving the connection in READY.
func open51(t *testing.T, addr string) *boltTestClient {
	t.Helper()
	c := newBoltTestClient(t, addr)
	if v := c.negotiateVersion(t, 5, 4); v.Major != 5 || v.Minor < 1 {
		t.Fatalf("negotiated %v, want 5.1 or later", v)
	}
	c.sendRequest(t, &proto.Hello{Extra: map[string]any{"user_agent": "test/1.0"}})
	c.recvSuccess(t)
	if r, ok := c.logon51(t, "alice").(*proto.Success); !ok {
		t.Fatalf("LOGON: %T, want SUCCESS", r)
	}
	return c
}

// assertClosed asserts the server has closed the connection: the next read
// ends in an error other than the read deadline, rather than in a message.
func assertClosed(t *testing.T, c *boltTestClient) {
	t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	raw, err := c.cr.ReadMessage()
	if err == nil {
		t.Fatalf("connection still open: read a %d-byte message after the FAILURE", len(raw))
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatal("connection still open: the read timed out instead of seeing the close")
	}
}

// TestLogoff_DriverFlow_LogoffLogonRun is the flow the official drivers use for
// re-authentication on a pooled connection: LOGOFF on an idle READY connection,
// LOGON with the new credentials, then RUN.
func TestLogoff_DriverFlow_LogoffLogonRun(t *testing.T) {
	t.Parallel()
	addr := startTestServer(t, server.Options{})
	c := open51(t, addr)
	defer c.close(t)

	c.sendRequest(t, &proto.Logoff{})
	c.recvSuccess(t)
	if r, ok := c.logon51(t, "bob").(*proto.Success); !ok {
		t.Fatalf("LOGON after LOGOFF: %T, want SUCCESS", r)
	}
	c.run(t, "RETURN 1 AS n", nil)
	recs, _ := c.pullAll(t)
	if len(recs) != 1 || len(recs[0]) != 1 || recs[0][0] != int64(1) {
		t.Fatalf("records = %v, want [[1]]", recs)
	}
}

// TestLogoff_OnlyLogonIsAcceptedAfterLogoff: after LOGOFF the connection is in
// AUTHENTICATION, where a RUN is refused.
func TestLogoff_OnlyLogonIsAcceptedAfterLogoff(t *testing.T) {
	t.Parallel()
	addr := startTestServer(t, server.Options{})
	c := open51(t, addr)
	defer c.close(t)

	c.sendRequest(t, &proto.Logoff{})
	c.recvSuccess(t)
	c.sendRequest(t, &proto.Run{Query: "RETURN 1", Parameters: map[string]any{}, Extra: map[string]any{}})
	if _, ok := c.recvResponse(t).(*proto.Failure); !ok {
		t.Fatal("RUN after LOGOFF was not refused")
	}
}

// TestLogoff_InTxReady_FailsClosesAndRollsBack: LOGOFF with an explicit
// transaction open is answered FAILURE, the connection is closed, and the
// transaction's write is rolled back (a new connection does not see it).
func TestLogoff_InTxReady_FailsClosesAndRollsBack(t *testing.T) {
	t.Parallel()
	addr := startTestServer(t, server.Options{})
	c := open51(t, addr)
	defer c.close(t)

	c.begin(t)
	c.run(t, "CREATE (:LogoffProbe)", nil)
	c.pullAll(t)
	c.sendRequest(t, &proto.Logoff{})
	c.recvFailure(t)
	assertClosed(t, c)

	probe := open51(t, addr)
	defer probe.close(t)
	probe.run(t, "MATCH (n:LogoffProbe) RETURN count(n) AS c", nil)
	recs, _ := probe.pullAll(t)
	if len(recs) != 1 || recs[0][0] != int64(0) {
		t.Fatalf("count after LOGOFF in TX_READY = %v, want [[0]]: the transaction was not rolled back", recs)
	}
}

// TestLogoff_OutsideReady_FailsAndCloses covers the remaining states of the
// table on the wire: AUTHENTICATION, STREAMING, TX_STREAMING and FAILED.
func TestLogoff_OutsideReady_FailsAndCloses(t *testing.T) {
	t.Parallel()
	addr := startTestServer(t, server.Options{})
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, c *boltTestClient)
	}{
		{"AUTHENTICATION", func(t *testing.T, c *boltTestClient) {
			c.sendRequest(t, &proto.Logoff{})
			c.recvSuccess(t)
		}},
		{"STREAMING", func(t *testing.T, c *boltTestClient) {
			c.run(t, "UNWIND [1, 2] AS x RETURN x", nil)
		}},
		{"TX_STREAMING", func(t *testing.T, c *boltTestClient) {
			c.begin(t)
			c.run(t, "RETURN 1", nil)
		}},
		{"FAILED", func(t *testing.T, c *boltTestClient) {
			// A failing query enters FAILED; an illegal message would close the
			// connection instead (rmp #3717).
			c.sendRequest(t, &proto.Run{Query: "THIS IS NOT CYPHER", Parameters: map[string]packstream.Value{}, Extra: map[string]packstream.Value{}})
			c.recvFailure(t)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := open51(t, addr)
			defer c.close(t)
			tc.setup(t, c)
			c.sendRequest(t, &proto.Logoff{})
			c.recvFailure(t)
			assertClosed(t, c)
		})
	}
}

// TestLogon_InReady_IsRefused: LOGON without a preceding LOGOFF is an illegal
// message in READY; it is refused and the session keeps its identity.
func TestLogon_InReady_IsRefused(t *testing.T) {
	t.Parallel()
	addr := startTestServer(t, server.Options{})
	c := open51(t, addr)
	defer c.close(t)

	if _, ok := c.logon51(t, "mallory").(*proto.Failure); !ok {
		t.Fatal("LOGON in READY was not refused")
	}
}
