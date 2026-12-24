package server_test

// The accept loop survives transient errors (rmp #3991), and Serve closes what
// remains when its own drain ends (rmp #3990).

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// failingListener fails its first Accept calls with err, for as many as fails.
type failingListener struct {
	net.Listener
	err   error
	calls atomic.Int64
	fails int64
}

func (l *failingListener) Accept() (net.Conn, error) {
	if l.calls.Add(1) <= l.fails {
		return nil, l.err
	}
	return l.Listener.Accept()
}

func acceptError(errno syscall.Errno) error {
	return &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", errno)}
}

// serveListener runs a default-configured server on ln.
func serveListener(t *testing.T, ln net.Listener, setup func(*server.Server)) (cancel func(), done <-chan error) {
	t.Helper()
	srv, err := server.NewServer(newEngine(t), server.Options{
		Auth: server.NoAuthHandler{},
		// A slow log would keep the server busy where a test needs it blocked.
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	if setup != nil {
		setup(srv)
	}
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	ch := make(chan error, 1)
	go func() { ch <- srv.Serve(ctx, ln) }()
	return stop, ch
}

func waitServe(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Serve has not returned after 5 s")
		return nil
	}
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() }) // Serve has usually closed it
	return ln
}

// TestAcceptRetry_ServesAfterTransientErrors runs out of descriptors a few times
// and then accepts: the client is served, and each error is counted.
func TestAcceptRetry_ServesAfterTransientErrors(t *testing.T) {
	testfw.Begin(t)
	probe := newServerMetricsProbe()
	metrics.SetBackend(probe)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	const fails = 3
	ln := &failingListener{Listener: listen(t), err: acceptError(syscall.EMFILE), fails: fails}
	stop, done := serveListener(t, ln, nil)
	c := openReady(t, ln.Addr().String(), 5, 4)
	defer c.close(t)
	c.run(t, "RETURN 1 AS x", nil)
	if n := probe.get("bolt.server.accept.errors"); n != fails {
		t.Errorf("bolt.server.accept.errors = %d, want %d", n, fails)
	}
	stop()
	if err := waitServe(t, done); err != nil {
		t.Errorf("Serve: %v", err)
	}
}

// TestAcceptRetry_BacksOffAndStops keeps the listener failing: the loop does not
// spin, and the server still stops at once.
func TestAcceptRetry_BacksOffAndStops(t *testing.T) {
	testfw.Begin(t)
	ln := &failingListener{Listener: listen(t), err: acceptError(syscall.ENFILE), fails: 1 << 62}
	stop, done := serveListener(t, ln, nil)
	select {
	case err := <-done:
		t.Fatalf("Serve ended on a transient error: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	// Waits of 5, 10, 20, 40, 80 and 160 ms: the seventh call is the last one
	// that fits. A late timer only lowers the count.
	if n := ln.calls.Load(); n < 2 || n > 7 {
		t.Errorf("%d Accept calls in 300 ms, want 2 to 7", n)
	}
	stop()
	if err := waitServe(t, done); err != nil {
		t.Errorf("Serve: %v", err)
	}
}

// TestAcceptRetry_ReportsALostListener keeps the old outcome of an error that
// waiting cannot cure.
func TestAcceptRetry_ReportsALostListener(t *testing.T) {
	testfw.Begin(t)
	_, done := serveListener(t, &failingListener{Listener: listen(t), err: acceptError(syscall.EBADF), fails: 1 << 62}, nil)
	if err := waitServe(t, done); !errors.Is(err, syscall.EBADF) {
		t.Errorf("Serve: %v, want EBADF", err)
	}
}

// TestServeCancel_ClosesStuckClient cancels Serve's context, without Shutdown,
// while a client that does not read holds its connection in a write.
func TestServeCancel_ClosesStuckClient(t *testing.T) {
	testfw.Begin(t)
	ln := listen(t)
	stop, done := serveListener(t, ln, func(s *server.Server) { s.SetDrainTimeoutForTest(200 * time.Millisecond) })
	nc, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nc.Close() }() // the server has closed it
	boltHandshake(t, nc)
	malformed := bytes.Repeat([]byte{0, 2, 0xB0, 0x55, 0, 0}, 1<<14)
	for err == nil {
		if err = nc.SetWriteDeadline(time.Now().Add(150 * time.Millisecond)); err == nil {
			_, err = nc.Write(malformed)
		}
	}
	stop()
	if err := waitServe(t, done); err != nil {
		t.Errorf("Serve: %v", err)
	}
}
