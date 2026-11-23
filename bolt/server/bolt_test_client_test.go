package server_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
)

// boltTestClient wraps the low-level Bolt wire protocol for test convenience.
// It is NOT safe for concurrent use; each test must own its own instance.
type boltTestClient struct {
	conn net.Conn
	cr   *proto.ChunkedReader
	cw   *proto.ChunkedWriter
}

// newBoltTestClient dials addr and returns a client ready to negotiate.
// The caller must call c.close(t) when done.
func newBoltTestClient(t *testing.T, addr string) *boltTestClient {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("boltTestClient dial %s: %v", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	return &boltTestClient{
		conn: conn,
		cr:   proto.NewChunkedReader(conn),
		cw:   proto.NewChunkedWriter(conn),
	}
}

// negotiate performs the 20-byte Bolt client handshake, offering version 5.0
// in slot 0 and zeros in slots 1–3. It returns the negotiated Version.
//
// Bolt wire slot format (big-endian): [0x00, minor_range, minor, major].
// Bolt wire response format (big-endian): [0x00, 0x00, minor, major].
func (c *boltTestClient) negotiate(t *testing.T) proto.Version {
	t.Helper()
	return c.negotiateVersion(t, 5, 0)
}

// negotiateVersion is [boltTestClient.negotiate] with the offered version under
// the caller's control, offering exactly major.minor in slot 0 and nothing else.
// It is how a test pins behaviour that branches on the negotiated version — the
// entity and temporal encodings differ between Bolt 4.4 and 5.x.
func (c *boltTestClient) negotiateVersion(t *testing.T, major, minor uint8) proto.Version {
	t.Helper()
	var buf [20]byte
	binary.BigEndian.PutUint32(buf[:4], proto.Magic)
	// Slot 0 — [pad=0x00, minor_range=0, minor, major]
	buf[4] = 0 // pad
	buf[5] = 0 // minor_range
	buf[6] = minor
	buf[7] = major
	// Slots 1–3: zero (not offered)
	if _, err := c.conn.Write(buf[:]); err != nil {
		t.Fatalf("negotiate write: %v", err)
	}
	var resp [4]byte
	if _, err := io.ReadFull(c.conn, resp[:]); err != nil {
		t.Fatalf("negotiate read response: %v", err)
	}
	// Response format: [0x00, 0x00, minor, major].
	if resp[3] == 0 && resp[2] == 0 {
		t.Fatal("server rejected version negotiation")
	}
	return proto.Version{Major: resp[3], Minor: resp[2]}
}

// hello sends a HELLO with scheme="none" and reads back the SUCCESS.
func (c *boltTestClient) hello(t *testing.T) *proto.Success {
	t.Helper()
	c.sendRequest(t, &proto.Hello{
		Extra: map[string]interface{}{
			"scheme":      "none",
			"principal":   "test",
			"credentials": "",
			"agent":       "test/1.0",
		},
	})
	return c.recvSuccess(t)
}

// run sends RUN with query and params and reads the SUCCESS.
func (c *boltTestClient) run(t *testing.T, query string, params map[string]any) *proto.Success {
	t.Helper()
	psParams := make(map[string]packstream.Value, len(params))
	for k, v := range params {
		psParams[k] = v
	}
	c.sendRequest(t, &proto.Run{
		Query:      query,
		Parameters: psParams,
		Extra:      map[string]interface{}{},
	})
	return c.recvSuccess(t)
}

// pullAll sends PULL {n:-1} and reads all RECORD messages followed by the
// final SUCCESS. It returns the records and the final SUCCESS.
func (c *boltTestClient) pullAll(t *testing.T) (records [][]packstream.Value, _ *proto.Success) {
	t.Helper()
	c.sendRequest(t, &proto.Pull{N: -1, QID: -1})
	for {
		msg := c.recvResponse(t)
		switch m := msg.(type) {
		case *proto.Record:
			records = append(records, m.Data)
		case *proto.Success:
			return records, m
		case *proto.Failure:
			t.Fatalf("pullAll received FAILURE: code=%s message=%s", m.Code, m.Message)
		default:
			t.Fatalf("pullAll: unexpected message type %T", msg)
		}
	}
}

// helloAs is [boltTestClient.hello] with an explicit principal, so a test can
// drive two distinct identities against a per-principal limit (rmp #2175).
func (c *boltTestClient) helloAs(t *testing.T, principal string) *proto.Success {
	t.Helper()
	c.sendRequest(t, &proto.Hello{
		Extra: map[string]interface{}{
			"scheme":      "none",
			"principal":   principal,
			"credentials": "",
			"agent":       "test/1.0",
		},
	})
	return c.recvSuccess(t)
}

// begin sends BEGIN and reads the SUCCESS.
func (c *boltTestClient) begin(t *testing.T) *proto.Success {
	t.Helper()
	c.sendRequest(t, &proto.Begin{Extra: map[string]interface{}{}})
	return c.recvSuccess(t)
}

// beginRead sends BEGIN with mode "r" and reads the SUCCESS. A read transaction
// acquires no writer serialisation and no visibility barrier, so several may be
// genuinely open at once — which is what makes a per-principal cap on OPEN
// transactions observable (rmp #2175).
func (c *boltTestClient) beginRead(t *testing.T) *proto.Success {
	t.Helper()
	c.sendRequest(t, &proto.Begin{Extra: map[string]interface{}{"mode": "r"}})
	return c.recvSuccess(t)
}

// beginReadExpectFailure sends a read-mode BEGIN and requires a FAILURE, which
// it returns for the caller to assert on.
func (c *boltTestClient) beginReadExpectFailure(t *testing.T) *proto.Failure {
	t.Helper()
	c.sendRequest(t, &proto.Begin{Extra: map[string]interface{}{"mode": "r"}})
	return c.recvFailure(t)
}

// commit sends COMMIT and reads the SUCCESS.
func (c *boltTestClient) commit(t *testing.T) *proto.Success {
	t.Helper()
	c.sendRequest(t, &proto.Commit{})
	return c.recvSuccess(t)
}

// rollback sends ROLLBACK and reads the SUCCESS.
func (c *boltTestClient) rollback(t *testing.T) *proto.Success {
	t.Helper()
	c.sendRequest(t, &proto.Rollback{})
	return c.recvSuccess(t)
}

// route sends ROUTE and reads the SUCCESS.
func (c *boltTestClient) route(t *testing.T) *proto.Success {
	t.Helper()
	c.sendRequest(t, &proto.Route{
		Routing:   map[string]packstream.Value{},
		Bookmarks: nil,
		DB:        nil,
	})
	return c.recvSuccess(t)
}

// goodbye sends GOODBYE. No response is expected.
func (c *boltTestClient) goodbye(t *testing.T) {
	t.Helper()
	c.sendRequest(t, &proto.Goodbye{})
}

// close closes the underlying connection.
func (c *boltTestClient) close(t *testing.T) {
	t.Helper()
	if err := c.conn.Close(); err != nil {
		t.Logf("boltTestClient close: %v", err)
	}
}

// recvFailure reads a response and asserts it is a FAILURE, returning it.
func (c *boltTestClient) recvFailure(t *testing.T) *proto.Failure {
	t.Helper()
	msg := c.recvResponse(t)
	f, ok := msg.(*proto.Failure)
	if !ok {
		t.Fatalf("expected *proto.Failure, got %T", msg)
	}
	return f
}

// ─────────────────────────────────────────────────────────────────────────────
// Low-level helpers
// ─────────────────────────────────────────────────────────────────────────────

// sendRequest encodes msg as a PackStream request and writes it as one chunked
// Bolt message.
func (c *boltTestClient) sendRequest(t *testing.T, msg any) {
	t.Helper()
	var buf bytes.Buffer
	enc := packstream.NewEncoder(&buf)
	if err := proto.EncodeRequest(enc, msg); err != nil {
		t.Fatalf("sendRequest encode %T: %v", msg, err)
	}
	if err := enc.Flush(); err != nil {
		t.Fatalf("sendRequest flush %T: %v", msg, err)
	}
	if err := c.cw.WriteMessage(buf.Bytes()); err != nil {
		t.Fatalf("sendRequest write %T: %v", msg, err)
	}
}

// recvResponse reads one raw chunked message and decodes it as a Bolt
// response (Success, Failure, Ignored, or Record).
func (c *boltTestClient) recvResponse(t *testing.T) any {
	t.Helper()
	raw, err := c.cr.ReadMessage()
	if err != nil {
		t.Fatalf("recvResponse read: %v", err)
	}
	dec := packstream.NewDecoder(bytes.NewReader(raw))
	msg, err := proto.DecodeResponse(dec)
	if err != nil {
		t.Fatalf("recvResponse decode: %v", err)
	}
	return msg
}

// recvSuccess reads the next response and asserts it is a SUCCESS.
func (c *boltTestClient) recvSuccess(t *testing.T) *proto.Success {
	t.Helper()
	msg := c.recvResponse(t)
	s, ok := msg.(*proto.Success)
	if !ok {
		if f, isFail := msg.(*proto.Failure); isFail {
			t.Fatalf("expected *proto.Success, got FAILURE: code=%s message=%s", f.Code, f.Message)
		}
		t.Fatalf("expected *proto.Success, got %T", msg)
	}
	return s
}

// ─────────────────────────────────────────────────────────────────────────────
// startTestServer helper
// ─────────────────────────────────────────────────────────────────────────────

// startTestServer starts a Server on a random port with the given options.
// It registers a t.Cleanup that cancels the server context and drains the
// Serve goroutine. Goroutine leak checking is handled by goleak.Find in
// TestMain after all servers have been shut down.
//
//nolint:gocritic // hugeParam: test helper takes Options by value to mirror the public NewServer signature; not a hot path.
func startTestServer(t *testing.T, opts server.Options) string {
	t.Helper()
	_, addr := startTestServerHandle(t, opts)
	return addr
}

// startTestServerHandle is [startTestServer] returning the *Server as well, for
// tests that drive its operator API — Server.Transactions and
// Server.TerminateTransaction (rmp #2176).
//
//nolint:gocritic // hugeParam: test helper takes Options by value to mirror the public NewServer signature; not a hot path.
func startTestServerHandle(t *testing.T, opts server.Options) (*server.Server, string) {
	t.Helper()
	// A zero ConnTimeout DISABLES the idle read deadline since rmp #2807, so a
	// test that leaves the field alone would run with no deadline at all and a
	// hung connection would hold a goroutine until the test binary exits. Keep
	// the historic 5 s substitution for every caller that does not care. A test
	// that must exercise the real default calls startTestServerVerbatimHandle,
	// which substitutes nothing.
	if opts.ConnTimeout == 0 {
		opts.ConnTimeout = 5 * time.Second
	}
	return startTestServerVerbatimHandle(t, opts)
}

// startTestServerVerbatimHandle is [startTestServerHandle] with NO option
// substituted: the Options reach [server.NewServer] exactly as the caller wrote
// them, save for the NoAuthHandler opt-in. It exists for the rmp #2807 gates,
// which assert what a DEFAULT-configured server does and therefore cannot have
// the helper quietly install a 5 s ConnTimeout the operator never asked for.
//
//nolint:gocritic // hugeParam: test helper takes Options by value to mirror the public NewServer signature; not a hot path.
func startTestServerVerbatimHandle(t *testing.T, opts server.Options) (*server.Server, string) {
	t.Helper()
	eng := newEngine(t)
	// Test servers run without credentials by default. The production server
	// is secure-by-default and refuses a nil Auth handler, so opt in here with
	// the explicit NoAuthHandler{} value unless the caller supplied a real
	// handler (e.g. the panic-boundary test).
	if opts.Auth == nil {
		opts.Auth = server.NoAuthHandler{}
	}
	srv, err := server.NewServer(eng, opts)
	if err != nil {
		t.Fatalf("startTestServer NewServer: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("startTestServer listen: %v", err)
	}
	addr := ln.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.Serve(ctx, ln)
	}()

	t.Cleanup(func() {
		cancel()
		select {
		case err := <-serveErr:
			if err != nil {
				t.Errorf("Serve returned %v at teardown, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Log("startTestServer: Serve goroutine did not exit in cleanup")
		}
	})

	// Give the server a brief moment to start accepting.
	time.Sleep(10 * time.Millisecond)
	return srv, addr
}
