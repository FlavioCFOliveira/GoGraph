package server_test

// reset_preauth_3713_test.go — RESET before READY over a real socket
// (rmp #3713). bolt/message.adoc, "Request message RESET", §Server response
// FAILURE: "If RESET message is received before the server enters a READY
// state, it should trigger a FAILURE followed by immediate closure of the
// connection."

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestReset_BeforeReady_FailsAndCloses sends RESET in NEGOTIATION (before
// HELLO, at an inline-auth and a deferred-auth version) and in AUTHENTICATION
// (after a credential-less HELLO, and after a LOGOFF): each answers FAILURE
// (Neo.ClientError.Request.Invalid) and the server closes the connection.
func TestReset_BeforeReady_FailsAndCloses(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	for _, tc := range []struct {
		name  string
		reach func(t *testing.T) *boltTestClient
	}{
		{"NEGOTIATION 4.4", func(t *testing.T) *boltTestClient {
			c := newBoltTestClient(t, addr)
			c.negotiateVersion(t, 4, 4)
			return c
		}},
		{"NEGOTIATION 5.4", func(t *testing.T) *boltTestClient {
			c := newBoltTestClient(t, addr)
			c.negotiateVersion(t, 5, 4)
			return c
		}},
		{"AUTHENTICATION after HELLO", func(t *testing.T) *boltTestClient {
			c := newBoltTestClient(t, addr)
			c.negotiateVersion(t, 5, 4)
			c.sendRequest(t, &proto.Hello{Extra: map[string]any{"user_agent": "test/1.0"}})
			c.recvSuccess(t)
			return c
		}},
		{"AUTHENTICATION after LOGOFF", func(t *testing.T) *boltTestClient {
			c := open51(t, addr)
			c.sendRequest(t, &proto.Logoff{})
			c.recvSuccess(t)
			return c
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.reach(t)
			defer c.close(t)
			c.sendRequest(t, &proto.Reset{})
			if f := c.recvFailure(t); f.Code != "Neo.ClientError.Request.Invalid" {
				t.Fatalf("RESET: FAILURE code %q, want Neo.ClientError.Request.Invalid", f.Code)
			}
			assertClosed(t, c)
		})
	}
}
