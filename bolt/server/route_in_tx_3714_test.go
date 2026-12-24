package server_test

// route_in_tx_3714_test.go — ROUTE inside an explicit transaction is a
// protocol error (rmp #3714).
//
//   - bolt/message.adoc, "Request message ROUTE": the message is allowed only
//     "after successful authentication and outside of transactions"; the state
//     table lists it in READY alone.
//   - Neo4j: the IN_TRANSACTION state has no RouteStateTransition, so ROUTE
//     there raises IllegalTransitionException, which is ConnectionTerminating:
//     FAILURE, then the connection closes (rmp #3709 FINDING 6636; the
//     protocol-error rule of rmp #3717).

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestRoute_InTransaction_FailsAndCloses sends ROUTE in TX_READY and in
// TX_STREAMING after a write: FAILURE Neo.ClientError.Request.Invalid, the
// connection closes, and the transaction's write is rolled back.
func TestRoute_InTransaction_FailsAndCloses(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	for _, tc := range []struct {
		name  string
		label string
		drain bool // pull the write's result first, leaving TX_READY
	}{
		{"TX_READY", "R3714Ready", true},
		{"TX_STREAMING", "R3714Streaming", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := openReady(t, addr, 5, 4)
			defer c.close(t)
			c.begin(t)
			c.run(t, "CREATE (:"+tc.label+") RETURN 1", nil)
			if tc.drain {
				c.pullAll(t)
			}
			c.sendRequest(t, &proto.Route{Routing: map[string]packstream.Value{}})
			if f := c.recvFailure(t); f.Code != "Neo.ClientError.Request.Invalid" {
				t.Fatalf("ROUTE in %s: FAILURE code %q, want Neo.ClientError.Request.Invalid", tc.name, f.Code)
			}
			assertClosed(t, c)

			c2 := openReady(t, addr, 5, 4)
			defer c2.close(t)
			c2.run(t, "MATCH (n:"+tc.label+") RETURN count(n) AS c", nil)
			records, _ := c2.pullAll(t)
			if len(records) != 1 || len(records[0]) != 1 || records[0][0] != int64(0) {
				t.Fatalf("nodes of the closed transaction: %v, want [[0]] (rolled back)", records)
			}
		})
	}
}

// TestRoute_InReady_StillAnswersRoutingTable guards the legal case: ROUTE in
// READY answers SUCCESS with a routing table and leaves the connection in READY.
func TestRoute_InReady_StillAnswersRoutingTable(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	if s := c.route(t); s.Metadata["rt"] == nil {
		t.Fatalf("ROUTE in READY: SUCCESS %v, want a routing table under \"rt\"", s.Metadata)
	}
	assertReady(t, c)
}
