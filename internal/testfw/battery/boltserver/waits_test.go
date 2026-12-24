package boltserver

// Every wait of the server that a client controls is bounded (rmp #3989, #3990),
// and the clients that only look idle or slow are left alone. docs/bolt.md
// § "Every wait a client controls" is the table these tests follow.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// shortWait is the bound under test where the client must be closed.
const shortWait = 300 * time.Millisecond

// authWait is the AuthTimeout of the test in which every client must be closed
// for it. It is longer than shortWait because honest clients authenticate within
// it too, over TLS and under the race detector.
const authWait = time.Second

// closures counts bolt.server.conn.closures by reason; it is a
// [metrics.LabelledBackend].
type closures struct {
	mu       sync.Mutex
	byReason map[string]uint64
}

func (*closures) IncCounter(string, uint64)                                    {}
func (*closures) ObserveLatency(string, time.Duration)                         {}
func (*closures) SetGauge(string, float64)                                     {}
func (*closures) ObserveLatencyLabelled(string, metrics.Labels, time.Duration) {}
func (*closures) SetGaugeLabelled(string, metrics.Labels, float64)             {}

func (c *closures) IncCounterLabelled(name string, labels metrics.Labels, delta uint64) {
	if name != "bolt.server.conn.closures" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.byReason[labels.At(0).Value] += delta
}

func (c *closures) snapshot() map[string]uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return maps.Clone(c.byReason)
}

// mustReach waits until exactly want was counted.
func (c *closures) mustReach(t *testing.T, want map[string]uint64) {
	t.Helper()
	deadline := time.Now().Add(boundWithin)
	for !maps.Equal(c.snapshot(), want) {
		if time.Now().After(deadline) {
			t.Errorf("closures by reason: %v, want %v", c.snapshot(), want)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func recordClosures(t *testing.T) *closures {
	t.Helper()
	c := &closures{byReason: map[string]uint64{}}
	metrics.SetBackend(c)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	return c
}

// frame is the chunked encoding of msg.
func frame(t *testing.T, msg any) []byte {
	t.Helper()
	payload, ok := msg.([]byte)
	if !ok {
		var err error
		if payload, err = encodeRequest(msg); err != nil {
			t.Fatal(err)
		}
	}
	var b bytes.Buffer
	if err := proto.NewChunkedWriter(&b).WriteMessage(payload); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// rawDial opens a TCP connection and sends nothing.
func rawDial(t *testing.T, addr string) net.Conn {
	t.Helper()
	nc, err := net.DialTimeout("tcp", addr, ioTimeout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = nc.Close() }) // the server may already have closed it
	return nc
}

// mustEnd fails the test unless the server ends nc within boundWithin, whatever
// it sends before that.
func mustEnd(t *testing.T, what string, nc net.Conn) {
	t.Helper()
	if err := nc.SetReadDeadline(time.Now().Add(boundWithin)); err != nil {
		t.Fatal(err)
	}
	_, err := io.Copy(io.Discard, nc)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Errorf("%s: still open after %v", what, boundWithin)
	}
}

// drip writes b one byte at a time, pausing between bytes, until it is sent or
// the server closes the connection. It reports whether all of b was sent.
func drip(nc net.Conn, b []byte, pause time.Duration) bool {
	for i := range b {
		if _, err := nc.Write(b[i : i+1]); err != nil {
			return false
		}
		time.Sleep(pause)
	}
	return true
}

// flood writes b until the server stops reading, or closes the connection.
func flood(t *testing.T, nc net.Conn, b []byte) {
	t.Helper()
	for {
		if err := nc.SetWriteDeadline(time.Now().Add(shortWait / 2)); err != nil {
			t.Fatal(err)
		}
		if _, err := nc.Write(b); err != nil {
			return
		}
	}
}

// malformedFlood is many messages that each draw a FAILURE.
func malformedFlood(t *testing.T) []byte { return bytes.Repeat(frame(t, malformedMsg), 1<<14) }

// serverTLS returns the configurations of a TLS server and of its client.
func serverTLS(t *testing.T) (srv, cli *tls.Config) {
	t.Helper()
	ca := newTestCA(t)
	certPEM, keyPEM := ca.leaf(t, 1, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	srv = server.DefaultTLSConfig()
	srv.Certificates = []tls.Certificate{cert}
	return srv, &tls.Config{RootCAs: ca.pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
}

// TestAuthTimeoutFreesEverySlot fills MaxConnections with clients that never
// authenticate, one for each way to do so, over TCP and over TLS. Each is closed
// for the authentication deadline, and an honest client is then admitted.
func TestAuthTimeoutFreesEverySlot(t *testing.T) {
	env := testfw.Begin(t)
	f := newFixture(t, env)
	ver := testfw.Pick(env.Rand(), modernVersions())
	env.AddNote(fmt.Sprintf("bolt=%d.%d", ver.Major, ver.Minor))
	srvTLS, cliTLS := serverTLS(t)
	hello := helloFor(ver, nil)

	type peer struct {
		name string
		// unread marks a peer whose data the server leaves unread. The kernel then
		// ends the connection with a reset, which macOS can deliver 15 s late, so
		// only the server's own count tells when it was closed.
		unread bool
		open   func(t *testing.T, addr string, tc *tls.Config) net.Conn
	}
	peers := []peer{
		{"sends nothing", false, func(t *testing.T, addr string, _ *tls.Config) net.Conn { return rawDial(t, addr) }},
		{"stops inside the first bytes", false, func(t *testing.T, addr string, tc *tls.Config) net.Conn {
			nc := rawDial(t, addr)
			first := []byte{0x60, 0x60, 0xB0}
			if tc != nil {
				first = []byte{0x16, 0x03, 0x01, 0x02, 0x00, 0x01} // the start of a ClientHello
			}
			if _, err := nc.Write(first); err != nil {
				t.Fatal(err)
			}
			return nc
		}},
		{"negotiates and stops", false, func(t *testing.T, addr string, tc *tls.Config) net.Conn { return dial(t, addr, ver, tc).nc }},
		{"sends HELLO and stops", false, func(t *testing.T, addr string, tc *tls.Config) net.Conn {
			c := dial(t, addr, ver, tc)
			c.expect("HELLO", hello, kSuccess)
			return c.nc
		}},
		{"sends HELLO one byte at a time", false, func(t *testing.T, addr string, tc *tls.Config) net.Conn {
			c := dial(t, addr, ver, tc)
			b := frame(t, hello)
			if drip(c.nc, b, 3*authWait/2/time.Duration(len(b))) {
				// Sent within the write buffers of a closing socket; the reads tell.
				t.Log("the whole HELLO was sent")
			}
			return c.nc
		}},
		{"sends malformed messages and does not read", true, func(t *testing.T, addr string, tc *tls.Config) net.Conn {
			c := dial(t, addr, ver, tc)
			flood(t, c.nc, malformedFlood(t))
			return c.nc
		}},
		{"logs off and stops", false, func(t *testing.T, addr string, tc *tls.Config) net.Conn {
			c := dial(t, addr, ver, tc)
			c.mustAuth(principal, credentials)
			c.expect("LOGOFF", &proto.Logoff{}, kSuccess)
			return c.nc
		}},
	}
	for _, secure := range []bool{false, true} {
		t.Run(fmt.Sprintf("tls=%v", secure), func(t *testing.T) {
			counted := recordClosures(t)
			opts := &server.Options{MaxConnections: len(peers), AuthTimeout: authWait}
			var tc *tls.Config
			if secure {
				opts.TLSConfig, tc = srvTLS, cliTLS
			}
			srv := startServer(t, f.eng, opts)
			conns := make([]net.Conn, len(peers))
			for i, p := range peers {
				conns[i] = p.open(t, srv.addr, tc)
			}
			counted.mustReach(t, map[string]uint64{"authtimeout": uint64(len(peers))})
			for i, p := range peers {
				if !p.unread {
					mustEnd(t, p.name, conns[i])
				}
			}
			c := dial(t, srv.addr, ver, tc)
			c.mustAuth(principal, credentials)
			c.alive("an honest client after the silent ones")
		})
	}
}

// bigQuery returns 64 rows of 256 KiB, more than the socket buffers hold.
const bigQuery = "UNWIND range(1, 64) AS i RETURN $s AS s"

func bigParams() map[string]packstream.Value { return bigString(256 << 10) }

// TestStallTimeoutClosesStalledClients opens a transaction with a write, and
// then stops in the middle of a transfer: of a response the client does not
// read, and of a request it does not finish. Each connection is closed, counted
// by its reason, and its transaction rolled back.
func TestStallTimeoutClosesStalledClients(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	f := newFixture(t, env)
	ver := testfw.Pick(env.Rand(), modernVersions())
	env.AddNote(fmt.Sprintf("bolt=%d.%d", ver.Major, ver.Minor))
	srvTLS, cliTLS := serverTLS(t)
	for _, secure := range []bool{false, true} {
		for _, way := range []string{"writestall", "readstall"} {
			t.Run(fmt.Sprintf("%s/tls=%v", way, secure), func(t *testing.T) {
				counted := recordClosures(t)
				opts := &server.Options{StallTimeout: shortWait}
				var tc *tls.Config
				if secure {
					opts.TLSConfig, tc = srvTLS, cliTLS
				}
				srv := startServer(t, f.eng, opts)
				c := dial(t, srv.addr, ver, tc)
				c.mustAuth(principal, credentials)
				c.expect("BEGIN", beginMsg(nil), kSuccess)
				c.value("CREATE (:Stalled) RETURN 1")
				if way == "writestall" {
					if err := errors.Join(c.send(runMsg(bigQuery, bigParams())), c.send(pullAll)); err != nil {
						t.Fatal(err)
					}
				} else {
					b := frame(t, runMsg("CREATE (:Stalled) RETURN 1", nil))
					if _, err := c.nc.Write(b[:len(b)/2]); err != nil {
						t.Fatal(err)
					}
				}
				counted.mustReach(t, map[string]uint64{way: 1})
				mustEnd(t, way, c.nc)
				if open := srv.Transactions(); len(open) != 0 {
					t.Errorf("%d transactions still open", len(open))
				}
				if n := f.mustCount(ctx, t, "Stalled"); n != 0 {
					t.Errorf("%d :Stalled nodes, want 0 (rolled back)", n)
				}
			})
		}
	}
}

// TestQuietAndSlowClientsAreKept sets both bounds low and checks that they close
// none of the clients they are not about: idle after LOGON, idle in a
// transaction, idle after a NOOP, waiting for a long statement, sending or
// reading slowly, and the idle pool of the official driver.
func TestQuietAndSlowClientsAreKept(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	f := newFixture(t, env)
	ver := testfw.Pick(env.Rand(), modernVersions())
	env.AddNote(fmt.Sprintf("bolt=%d.%d", ver.Major, ver.Minor))
	const (
		bound = 750 * time.Millisecond
		quiet = 5 * bound / 2 // a stalled client is closed after twice the bound at the latest
	)
	counted := recordClosures(t)
	srv := startServer(t, f.eng, &server.Options{AuthTimeout: bound, StallTimeout: bound})

	idle := login(t, srv.addr, ver)
	noop := login(t, srv.addr, ver)
	if _, err := noop.nc.Write([]byte{0, 0}); err != nil {
		t.Fatal(err)
	}
	relogged := login(t, srv.addr, ver)
	relogged.expect("LOGOFF", &proto.Logoff{}, kSuccess)
	relogged.expect("LOGON", &proto.Logon{Auth: authMap(principal, credentials)}, kSuccess)
	inTx := login(t, srv.addr, ver)
	inTx.expect("BEGIN", beginMsg(nil), kSuccess)
	inTx.value("CREATE (:Kept) RETURN 1")

	driver, err := neo4j.NewDriverWithContext("bolt://"+srv.addr, neo4j.BasicAuth(principal, credentials, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := driver.Close(ctx); err != nil {
			t.Errorf("driver close: %v", err)
		}
	}()
	if err := driver.VerifyConnectivity(ctx); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	var wg sync.WaitGroup
	busy := login(t, srv.addr, ver)
	busy.expect("BEGIN", beginMsg(nil), kSuccess) // in a transaction RUN runs the statement in full
	wg.Go(func() {
		// A statement that runs for longer than quiet, ended by RESET.
		if err := busy.send(runMsg(slowQuery, nil)); err != nil {
			t.Error(err)
		}
	})
	sender := login(t, srv.addr, ver)
	request := frame(t, runMsg("RETURN 7 AS n", nil))
	wg.Go(func() {
		if !drip(sender.nc, request, quiet/time.Duration(len(request))) {
			t.Error("a client that sends one byte at a time was closed")
		}
	})
	reader := login(t, srv.addr, ver)
	wg.Go(func() {
		if err := errors.Join(reader.send(runMsg(bigQuery, bigParams())), reader.send(pullAll)); err != nil {
			t.Error(err)
			return
		}
		if n, err := readSlowly(reader, 64, quiet); err != nil {
			t.Errorf("a client that reads slowly: %v after %d records", err, n)
		}
	})
	wg.Wait()
	if d := quiet - time.Since(start); d > 0 {
		time.Sleep(d)
	}

	idle.alive("idle after LOGON")
	noop.alive("idle after a NOOP")
	relogged.alive("idle after LOGOFF and LOGON")
	if got := inTx.value("MATCH (k:Kept) RETURN count(k)"); got != int64(1) {
		t.Errorf("an idle transaction sees %v of its nodes, want 1", got)
	}
	if rep, err := sender.recv(); err != nil || rep.kind != kSuccess {
		t.Errorf("RUN sent one byte at a time: %s (%v)", rep, err)
	}
	if err := busy.send(&proto.Reset{}); err != nil {
		t.Fatal(err)
	}
	if rep, err := busy.recv(); err != nil || rep.kind != kFailure {
		t.Errorf("a statement still running, interrupted: %s (%v), want its FAILURE", rep, err)
	}
	if rep, err := busy.recv(); err != nil || rep.kind != kSuccess {
		t.Errorf("RESET: %s (%v)", rep, err)
	}
	if _, err := neo4j.ExecuteQuery(ctx, driver, "RETURN 1", nil, neo4j.EagerResultTransformer); err != nil {
		t.Errorf("the driver after its pool was idle: %v", err)
	}
	if got := counted.snapshot(); len(got) != 0 {
		t.Errorf("connections closed by reason %v, want none", got)
	}
}

// readSlowly reads the reply to a RUN and a PULL of n records, spreading the
// records evenly over total.
func readSlowly(c *client, n int, total time.Duration) (int, error) {
	for i := range n + 1 {
		if err := c.nc.SetReadDeadline(time.Now().Add(ioTimeout)); err != nil {
			return i, err
		}
		if _, err := c.cr.ReadMessage(); err != nil {
			return i, err
		}
		time.Sleep(total / time.Duration(n))
	}
	rep, err := c.recv()
	if err == nil && rep.kind != kSuccess {
		err = fmt.Errorf("PULL ended with %s", rep)
	}
	return n, err
}

// TestHalfClosedClientEnds closes the sending side of a connection in each
// phase. The server ends the connection at once, as the client's own doing, and
// rolls its transaction back.
func TestHalfClosedClientEnds(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	f := newFixture(t, env)
	ver := testfw.Pick(env.Rand(), modernVersions())
	counted := recordClosures(t)
	srv := startServer(t, f.eng, &server.Options{})
	silent := rawDial(t, srv.addr)
	negotiated := dial(t, srv.addr, ver, nil)
	inTx := login(t, srv.addr, ver)
	inTx.expect("BEGIN", beginMsg(nil), kSuccess)
	inTx.value("CREATE (:Half) RETURN 1")
	for what, nc := range map[string]net.Conn{"before the handshake": silent, "before LOGON": negotiated.nc, "in a transaction": inTx.nc} {
		if err := nc.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}
		mustEnd(t, what, nc)
	}
	counted.mustReach(t, map[string]uint64{"handshake": 1, "client": 2})
	if n := f.mustCount(ctx, t, "Half"); n != 0 {
		t.Errorf("%d :Half nodes, want 0 (rolled back)", n)
	}
}

// TestShutdownClosesStuckClients stops a server while clients hold it in a write
// and in a read, with the default bounds. Shutdown returns when its context ends;
// the connections are closed, Serve returns, the transaction is rolled back, and
// only then is the Closer closed.
func TestShutdownClosesStuckClients(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	f := newFixture(t, env)
	ver := testfw.Pick(env.Rand(), modernVersions())
	srvTLS, cliTLS := serverTLS(t)
	for _, secure := range []bool{false, true} {
		t.Run(fmt.Sprintf("tls=%v", secure), func(t *testing.T) {
			counted := recordClosures(t)
			closer := &countingCloser{}
			opts := &server.Options{Closer: closer}
			var tc *tls.Config
			if secure {
				opts.TLSConfig, tc = srvTLS, cliTLS
			}
			srv := startServer(t, f.eng, opts)
			stranger := dial(t, srv.addr, ver, tc)
			flood(t, stranger.nc, malformedFlood(t))
			c := dial(t, srv.addr, ver, tc)
			c.mustAuth(principal, credentials)
			c.expect("BEGIN", beginMsg(nil), kSuccess)
			c.value("CREATE (:Stuck) RETURN 1")
			if err := errors.Join(c.send(runMsg(bigQuery, bigParams())), c.send(pullAll)); err != nil {
				t.Fatal(err)
			}
			half := dial(t, srv.addr, ver, tc)
			if _, err := half.nc.Write([]byte{0, 9, 1}); err != nil {
				t.Fatal(err)
			}
			time.Sleep(shortWait) // the server fills the socket buffers of c

			sctx, cancel := context.WithTimeout(ctx, shortWait)
			defer cancel()
			if err := srv.Shutdown(sctx); err == nil {
				t.Error("Shutdown returned nil while clients held connections")
			}
			start := time.Now()
			if err := srv.stop(); err != nil {
				t.Fatalf("Serve: %v", err)
			}
			if d := time.Since(start); d > boundWithin {
				t.Errorf("Serve returned %v after Shutdown, want at most %v", d, boundWithin)
			}
			if n := closer.n.Load(); n != 1 {
				t.Errorf("the Closer was closed %d times, want once", n)
			}
			counted.mustReach(t, map[string]uint64{"shutdown": 3})
			if n := f.mustCount(ctx, t, "Stuck"); n != 0 {
				t.Errorf("%d :Stuck nodes, want 0 (rolled back)", n)
			}
		})
	}
}

// TestShutdownDoesNotWaitForHandshakes stops a server while clients are silent
// before the Bolt handshake ends: they have nothing to drain, so Shutdown
// succeeds at once.
func TestShutdownDoesNotWaitForHandshakes(t *testing.T) {
	env := testfw.Begin(t)
	f := newFixture(t, env)
	srvTLS, _ := serverTLS(t)
	for _, secure := range []bool{false, true} {
		t.Run(fmt.Sprintf("tls=%v", secure), func(t *testing.T) {
			counted := recordClosures(t)
			opts := &server.Options{}
			if secure {
				opts.TLSConfig = srvTLS
			}
			srv := startServer(t, f.eng, opts)
			nc := rawDial(t, srv.addr)
			var magic [4]byte
			binary.BigEndian.PutUint32(magic[:], proto.Magic)
			if _, err := nc.Write(magic[:2]); err != nil {
				t.Fatal(err)
			}
			time.Sleep(shortWait / 3) // let the server accept it
			sctx, cancel := context.WithTimeout(ctxFor(t), boundWithin)
			defer cancel()
			if err := srv.Shutdown(sctx); err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
			counted.mustReach(t, map[string]uint64{"shutdown": 1})
		})
	}
}
