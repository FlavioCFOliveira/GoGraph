package server_test

// protocol_error_close_3717_test.go — protocol errors close the connection
// (rmp #3717, ruling rmp #3709 DECISION 6626).
//
//   - bolt/message.adoc §"Protocol errors": "Protocol errors are fatal and should
//     immediately transition the server state to DEFUNCT, closing any open
//     connections." A request the state table does not define in the current
//     state answers FAILURE Neo.ClientError.Request.Invalid, any open
//     transaction is rolled back, and the server closes the connection. Neo4j
//     does the same (IllegalTransitionException is ConnectionTerminating).
//   - A legal request that fails on its own terms is not a protocol error: it
//     answers FAILURE, enters FAILED, and RESET recovers the connection.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func run3717(query string, extra map[string]packstream.Value) *proto.Run {
	if extra == nil {
		extra = map[string]packstream.Value{}
	}
	return &proto.Run{Query: query, Parameters: map[string]packstream.Value{}, Extra: extra}
}

// TestProtocolError_FailsAndCloses sends one request illegal in each reachable
// state: the server answers FAILURE Neo.ClientError.Request.Invalid and then
// closes the connection.
func TestProtocolError_FailsAndCloses(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, c *boltTestClient)
		msg   any
	}{
		{"AUTHENTICATION/RUN", func(t *testing.T, c *boltTestClient) {
			c.sendRequest(t, &proto.Logoff{})
			c.recvSuccess(t)
		}, run3717("RETURN 1", nil)},
		{"READY/PULL", func(*testing.T, *boltTestClient) {}, &proto.Pull{N: -1, QID: -1}},
		{"READY/COMMIT", func(*testing.T, *boltTestClient) {}, &proto.Commit{}},
		{"READY/HELLO", func(*testing.T, *boltTestClient) {}, &proto.Hello{Extra: map[string]packstream.Value{"user_agent": "test/1.0"}}},
		{"STREAMING/BEGIN", func(t *testing.T, c *boltTestClient) {
			c.run(t, "UNWIND [1, 2] AS x RETURN x", nil)
		}, &proto.Begin{Extra: map[string]packstream.Value{}}},
		{"STREAMING/RUN", func(t *testing.T, c *boltTestClient) {
			c.run(t, "UNWIND [1, 2] AS x RETURN x", nil)
		}, run3717("RETURN 1", nil)},
		{"TX_READY/PULL", func(t *testing.T, c *boltTestClient) {
			c.begin(t)
		}, &proto.Pull{N: -1, QID: -1}},
		{"TX_READY/BEGIN", func(t *testing.T, c *boltTestClient) {
			c.begin(t)
		}, &proto.Begin{Extra: map[string]packstream.Value{}}},
		{"TX_STREAMING/COMMIT", func(t *testing.T, c *boltTestClient) {
			c.begin(t)
			c.run(t, "UNWIND [1, 2] AS x RETURN x", nil)
		}, &proto.Commit{}},
		{"TX_STREAMING/ROLLBACK", func(t *testing.T, c *boltTestClient) {
			c.begin(t)
			c.run(t, "UNWIND [1, 2] AS x RETURN x", nil)
		}, &proto.Rollback{}},
		{"FAILED/HELLO", func(t *testing.T, c *boltTestClient) {
			c.sendRequest(t, run3717("THIS IS NOT CYPHER", nil))
			c.recvFailure(t)
		}, &proto.Hello{Extra: map[string]packstream.Value{"user_agent": "test/1.0"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := openReady(t, addr, 5, 4)
			defer c.close(t)
			tc.setup(t, c)
			c.sendRequest(t, tc.msg)
			if f := c.recvFailure(t); f.Code != "Neo.ClientError.Request.Invalid" {
				t.Fatalf("FAILURE code %q, want Neo.ClientError.Request.Invalid", f.Code)
			}
			assertClosed(t, c)
		})
	}
}

// TestProtocolError_RollsBackOpenTx sends COMMIT in TX_STREAMING after a write:
// the protocol error closes the connection, and the write is rolled back, not
// committed.
func TestProtocolError_RollsBackOpenTx(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	c.begin(t)
	c.run(t, "CREATE (:P3717) RETURN 1", nil)
	c.sendRequest(t, &proto.Commit{})
	if f := c.recvFailure(t); f.Code != "Neo.ClientError.Request.Invalid" {
		t.Fatalf("COMMIT in TX_STREAMING: FAILURE code %q, want Neo.ClientError.Request.Invalid", f.Code)
	}
	assertClosed(t, c)

	c2 := openReady(t, addr, 5, 4)
	defer c2.close(t)
	c2.run(t, "MATCH (n:P3717) RETURN count(n) AS c", nil)
	records, _ := c2.pullAll(t)
	if len(records) != 1 || len(records[0]) != 1 || records[0][0] != int64(0) {
		t.Fatalf("nodes of the closed transaction: %v, want [[0]] (rolled back)", records)
	}
}

// TestLegalRequestFailure_StaysOpen sends legal requests that fail on their own
// terms: each answers FAILURE and enters FAILED (a RUN is IGNORED), and RESET
// returns the connection to READY.
func TestLegalRequestFailure_StaysOpen(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, c *boltTestClient)
		msg   any
	}{
		{"query error", func(*testing.T, *boltTestClient) {}, run3717("THIS IS NOT CYPHER", nil)},
		{"BEGIN bad mode", func(*testing.T, *boltTestClient) {}, &proto.Begin{Extra: map[string]packstream.Value{"mode": "x"}}},
		{"RUN imp_user", func(*testing.T, *boltTestClient) {}, run3717("RETURN 1", map[string]packstream.Value{"imp_user": "someone"})},
		{"PULL unknown qid", func(t *testing.T, c *boltTestClient) {
			c.run(t, "UNWIND [1, 2] AS x RETURN x", nil)
		}, &proto.Pull{N: -1, QID: 5}},
		{"TELEMETRY invalid api", func(*testing.T, *boltTestClient) {}, &proto.Telemetry{API: 99}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := openReady(t, addr, 5, 4)
			defer c.close(t)
			tc.setup(t, c)
			c.sendRequest(t, tc.msg)
			c.recvFailure(t)
			c.sendRequest(t, run3717("RETURN 1", nil))
			if r, ok := c.recvResponse(t).(*proto.Ignored); !ok {
				t.Fatalf("RUN after the failure: %T, want IGNORED (FAILED)", r)
			}
			c.sendRequest(t, &proto.Reset{})
			c.recvSuccess(t)
			assertReady(t, c)
		})
	}
}
