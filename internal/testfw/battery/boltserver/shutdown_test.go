package boltserver

// Shutdown: every session ends, every open transaction is rolled back, the
// owned Closer is closed once, and no goroutine survives (the per-test
// goroutine check that testfw.Begin registers runs after the test's cleanups).

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// countingCloser counts its Close calls.
type countingCloser struct{ n atomic.Int32 }

func (c *countingCloser) Close() error {
	c.n.Add(1)
	return nil
}

// populate opens one session in each state a live server can hold at
// shutdown: negotiating, authenticating, READY, STREAMING, TX_READY with a
// write, TX_STREAMING, FAILED, and one executing a slow statement.
func populate(t *testing.T, addr string, ver proto.Version, label string) []*client {
	t.Helper()
	neg := dial(t, addr, ver, nil)
	auth := dial(t, addr, ver, nil)
	auth.expect("HELLO", helloFor(ver, nil), kSuccess)
	ready := login(t, addr, ver)
	streaming := login(t, addr, ver)
	streaming.expect("RUN", runMsg("UNWIND range(1, 100) AS x RETURN x", nil), kSuccess)
	txReady := login(t, addr, ver)
	txReady.expect("BEGIN", beginMsg(nil), kSuccess)
	txReady.value("CREATE (:" + label + ") RETURN 1")
	txStreaming := login(t, addr, ver)
	txStreaming.expect("BEGIN", beginMsg(nil), kSuccess)
	txStreaming.expect("RUN", runMsg("CREATE (:"+label+") WITH 1 AS one UNWIND range(1, 10) AS x RETURN x", nil), kSuccess)
	failed := login(t, addr, ver)
	failed.expect("RUN", runMsg(badQuery, nil), kFailure)
	busy := login(t, addr, ver)
	busy.expect("BEGIN", beginMsg(nil), kSuccess)
	if err := busy.send(runMsg(slowQuery, nil)); err != nil {
		t.Fatal(err)
	}
	return []*client{neg, auth, ready, streaming, txReady, txStreaming, failed, busy}
}

// TestShutdownEndsEverySession stops a server with a session in every state,
// once by cancelling Serve's context and once by Server.Shutdown: each
// connection ends, each open transaction is rolled back, the slow statement
// is interrupted, Serve returns nil, the Closer is closed exactly once, and no
// goroutine of the server survives.
func TestShutdownEndsEverySession(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	f := newFixture(t, env)
	ver := testfw.Pick(env.Rand(), modernVersions())
	env.AddNote(fmt.Sprintf("bolt=%d.%d", ver.Major, ver.Minor))
	for _, how := range []string{"cancel", "Shutdown"} {
		t.Run(how, func(t *testing.T) {
			closer := &countingCloser{}
			srv := startServer(t, f.eng, &server.Options{Closer: closer})
			label := "Shut" + how
			sessions := populate(t, srv.addr, ver, label)
			start := time.Now()
			if how == "Shutdown" {
				sctx, cancel := context.WithTimeout(ctx, boundWithin)
				err := srv.Shutdown(sctx)
				cancel()
				if err != nil {
					t.Fatalf("Shutdown: %v", err)
				}
			}
			if err := srv.stop(); err != nil {
				t.Fatalf("Serve: %v", err)
			}
			if d := time.Since(start); d > boundWithin {
				t.Fatalf("stopping took %v with a slow statement running, want it interrupted within %v", d, boundWithin)
			}
			for i, c := range sessions {
				closed, err := drainedToClose(c)
				if err != nil || !closed {
					t.Fatalf("session %d still open after the server stopped (err %v)", i, err)
				}
			}
			if n := f.mustCount(ctx, t, label); n != 0 {
				t.Fatalf("%d :%s nodes after shutdown, want 0 (open transactions rolled back)", n, label)
			}
			if n := closer.n.Load(); n != 1 {
				t.Fatalf("the Closer was closed %d times, want once", n)
			}
			if _, err := net.DialTimeout("tcp", srv.addr, time.Second); err == nil {
				t.Fatal("the listener still accepts connections after the server stopped")
			}
		})
	}
}

// drainedToClose reads whatever the server sent before closing (responses to
// requests already in flight) and reports whether the connection ended.
func drainedToClose(c *client) (bool, error) {
	if err := c.nc.SetReadDeadline(time.Now().Add(boundWithin)); err != nil {
		return false, err
	}
	for {
		if _, err := c.cr.ReadMessage(); err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return false, nil
			}
			return true, nil
		}
	}
}
