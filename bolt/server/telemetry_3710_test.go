package server_test

// telemetry_3710_test.go — TELEMETRY over a real socket (rmp #3710):
//
//   - bolt/message.adoc, "Request message TELEMETRY" (Bolt 5.4+, signature 54):
//     "The message may only be sent in the READY state"; a valid api answers
//     SUCCESS {} and the server "remains in its current state"; an invalid api
//     answers FAILURE and enters FAILED, and the wrong state is a protocol
//     error: FAILURE, then the connection closes (rmp #3717). "If the client
//     ignores the hint, the server must still accept the TELEMETRY message."
//   - Before Bolt 5.4 the message does not exist: it is refused exactly as an
//     unknown request tag is.

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// openReady negotiates exactly Bolt major.minor and authenticates, leaving the
// connection in READY: credential-less HELLO then LOGON on 5.1+, inline HELLO
// authentication before.
func openReady(t *testing.T, addr string, major, minor uint8) *boltTestClient {
	t.Helper()
	c := newBoltTestClient(t, addr)
	if v := c.negotiateVersion(t, major, minor); v != (proto.Version{Major: major, Minor: minor}) {
		t.Fatalf("negotiated %v, want %d.%d", v, major, minor)
	}
	if major > 5 || (major == 5 && minor >= 1) {
		c.sendRequest(t, &proto.Hello{Extra: map[string]any{"user_agent": "test/1.0"}})
		c.recvSuccess(t)
		if r, ok := c.logon51(t, "alice").(*proto.Success); !ok {
			t.Fatalf("LOGON: %T, want SUCCESS", r)
		}
		return c
	}
	c.hello(t)
	return c
}

// assertReady proves the connection is in READY: only READY accepts BEGIN.
func assertReady(t *testing.T, c *boltTestClient) {
	t.Helper()
	c.begin(t)
	c.rollback(t)
}

// TestTelemetry_Bolt54Plus_ReadyAnswersSuccess sends every defined api value in
// READY at 5.4, 5.5 and 5.6: each answers SUCCESS {} and the connection stays
// in READY.
func TestTelemetry_Bolt54Plus_ReadyAnswersSuccess(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	for _, minor := range []uint8{4, 5, 6} {
		t.Run(fmt.Sprintf("5.%d", minor), func(t *testing.T) {
			c := openReady(t, addr, 5, minor)
			defer c.close(t)
			for api := int64(0); api <= 3; api++ {
				c.sendRequest(t, &proto.Telemetry{API: api})
				if s := c.recvSuccess(t); len(s.Metadata) != 0 {
					t.Fatalf("TELEMETRY %d: SUCCESS %v, want SUCCESS {}", api, s.Metadata)
				}
			}
			assertReady(t, c)
		})
	}
}

// TestTelemetry_InvalidAPI_FailsIntoFailed sends an api value outside 0–3: the
// server answers FAILURE and enters FAILED, where a RUN is IGNORED until RESET.
func TestTelemetry_InvalidAPI_FailsIntoFailed(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	for _, api := range []int64{4, -1, 9001} {
		t.Run(fmt.Sprint(api), func(t *testing.T) {
			c := openReady(t, addr, 5, 4)
			defer c.close(t)
			c.sendRequest(t, &proto.Telemetry{API: api})
			if f := c.recvFailure(t); f.Code != "Neo.ClientError.Request.Invalid" {
				t.Fatalf("TELEMETRY %d: FAILURE code %q, want Neo.ClientError.Request.Invalid", api, f.Code)
			}
			c.sendRequest(t, &proto.Run{Query: "RETURN 1", Parameters: map[string]any{}, Extra: map[string]any{}})
			if r, ok := c.recvResponse(t).(*proto.Ignored); !ok {
				t.Fatalf("RUN after the refused TELEMETRY: %T, want IGNORED (FAILED)", r)
			}
			c.sendRequest(t, &proto.Reset{})
			c.recvSuccess(t)
			assertReady(t, c)
		})
	}
}

// TestTelemetry_OutsideReady_Fails sends TELEMETRY inside an explicit
// transaction: a protocol error, so FAILURE and the connection closes
// (bolt/message.adoc §"Protocol errors", rmp #3717).
func TestTelemetry_OutsideReady_Fails(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	c := openReady(t, addr, 5, 6)
	defer c.close(t)
	c.begin(t)
	c.sendRequest(t, &proto.Telemetry{API: 1})
	if f := c.recvFailure(t); f.Code != "Neo.ClientError.Request.Invalid" {
		t.Fatalf("TELEMETRY in TX_READY: FAILURE code %q, want Neo.ClientError.Request.Invalid", f.Code)
	}
	assertClosed(t, c)
}

// TestTelemetry_InFailed_IsIgnored sends TELEMETRY on an authenticated FAILED
// connection: IGNORED, and the connection stays FAILED until RESET. The
// specification is silent; Neo4j ignores it (TelemetryMessage keeps the
// RequestMessage#isIgnoredWhenFailed default), and drivers pipeline TELEMETRY
// ahead of BEGIN/RUN.
func TestTelemetry_InFailed_IsIgnored(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	c := openReady(t, addr, 5, 4)
	defer c.close(t)
	c.sendRequest(t, &proto.Run{Query: "THIS IS NOT CYPHER", Parameters: map[string]any{}, Extra: map[string]any{}})
	c.recvFailure(t)
	c.sendRequest(t, &proto.Telemetry{API: 1})
	if r, ok := c.recvResponse(t).(*proto.Ignored); !ok {
		t.Fatalf("TELEMETRY in FAILED: %T, want IGNORED", r)
	}
	c.sendRequest(t, &proto.Begin{Extra: map[string]any{}})
	if r, ok := c.recvResponse(t).(*proto.Ignored); !ok {
		t.Fatalf("BEGIN after TELEMETRY in FAILED: %T, want IGNORED (still FAILED)", r)
	}
	c.sendRequest(t, &proto.Reset{})
	c.recvSuccess(t)
	assertReady(t, c)
}

// TestTelemetry_BeforeBolt54_IsUnknown sends TELEMETRY at 4.4, 5.0 and 5.3 and,
// on the same connection, a request with the unassigned tag 0x55: both draw
// the same FAILURE, and the connection is FAILED until RESET (rmp #4051).
func TestTelemetry_BeforeBolt54_IsUnknown(t *testing.T) {
	testfw.Begin(t)
	addr := startTestServer(t, server.Options{})
	for _, v := range []proto.Version{{Major: 4, Minor: 4}, {Major: 5, Minor: 0}, {Major: 5, Minor: 3}} {
		t.Run(fmt.Sprintf("%d.%d", v.Major, v.Minor), func(t *testing.T) {
			c := openReady(t, addr, v.Major, v.Minor)
			defer c.close(t)
			c.sendRequest(t, &proto.Telemetry{API: 1})
			telemetry := c.recvFailure(t)
			recovered := func() {
				t.Helper()
				c.sendRequest(t, &proto.Begin{Extra: map[string]any{}})
				if r, ok := c.recvResponse(t).(*proto.Ignored); !ok {
					t.Fatalf("BEGIN after the refusal: %T, want IGNORED", r)
				}
				c.sendRequest(t, &proto.Reset{})
				c.recvSuccess(t)
				assertReady(t, c)
			}
			recovered()
			if err := c.cw.WriteMessage([]byte{0xB1, 0x55, 0x01}); err != nil {
				t.Fatal(err)
			}
			unknown := c.recvFailure(t)
			recovered()
			if *telemetry != *unknown {
				t.Fatalf("TELEMETRY at %d.%d: FAILURE %+v; an unknown tag draws %+v", v.Major, v.Minor, *telemetry, *unknown)
			}
		})
	}
}
