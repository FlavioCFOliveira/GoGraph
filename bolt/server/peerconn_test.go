package server

// Internal tests of the bounds of rmp #3989, #3990 and #3991: what NewServer
// resolves them to, and peerConn and the accept retry on their own. The
// end-to-end tests are in internal/testfw/battery/boltserver/waits_test.go.

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestClientBounds_Defaults checks that a host that sets nothing is protected,
// and that only NoTimeout removes a bound. The values are literals, so that an
// unintended change of a constant fails.
func TestClientBounds_Defaults(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name string
		def  time.Duration
		set  func(*Options, time.Duration)
		get  func(*Server) time.Duration
	}{
		{"AuthTimeout", 30 * time.Second, func(o *Options, d time.Duration) { o.AuthTimeout = d }, func(s *Server) time.Duration { return s.opts.AuthTimeout }},
		{"StallTimeout", 15 * time.Minute, func(o *Options, d time.Duration) { o.StallTimeout = d }, func(s *Server) time.Duration { return s.opts.StallTimeout }},
	} {
		for _, v := range []struct{ in, want time.Duration }{{0, tc.def}, {7 * time.Second, 7 * time.Second}, {-1, -1}} {
			o := Options{Auth: NoAuthHandler{}}
			tc.set(&o, v.in)
			srv, err := NewServer(nil, o)
			if err != nil {
				t.Fatalf("%s = %v: %v", tc.name, v.in, err)
			}
			if got := tc.get(srv); got != v.want {
				t.Errorf("%s = %v resolves to %v, want %v", tc.name, v.in, got, v.want)
			}
		}
		o := Options{Auth: NoAuthHandler{}}
		tc.set(&o, -time.Second)
		var neg *NegativeTimeoutError
		if _, err := NewServer(nil, o); !errors.As(err, &neg) || neg.Field != tc.name {
			t.Errorf("%s = -1s: %v, want a NegativeTimeoutError naming the field", tc.name, err)
		}
	}
}

// pipe returns a peerConn with the given stall bound and the peer's end.
func pipe(t *testing.T, stall time.Duration) (*peerConn, net.Conn) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _, _ = a.Close(), b.Close() }) // pipes: Close cannot fail
	// A test whose write ends too early fails instead of hanging in a read.
	if err := b.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return &peerConn{Conn: a, stall: stall}, b
}

// TestPeerConn_WriteRenewsOnProgress reads one write in pieces for several times
// the stall bound: it completes. Then the peer stops: the write fails, with the
// bytes the peer read, and the reason is noted.
func TestPeerConn_WriteRenewsOnProgress(t *testing.T) {
	env := testfw.Begin(t)
	const stall = 200 * time.Millisecond
	c, peer := pipe(t, stall)
	b := make([]byte, 30)
	for i := range b {
		b[i] = byte(env.Rand().Uint32())
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	write := func() {
		n, err := c.Write(b)
		done <- result{n, err}
	}
	go write()
	var got []byte
	for len(got) < len(b) {
		time.Sleep(stall / 10)
		piece := make([]byte, 1)
		if _, err := io.ReadFull(peer, piece); err != nil {
			t.Fatalf("after %d bytes: %v", len(got), err)
		}
		got = append(got, piece...)
	}
	if r := <-done; r.err != nil || r.n != len(b) || !bytes.Equal(got, b) {
		t.Fatalf("a write read slowly: %d bytes, %v; the peer got % x of % x", r.n, r.err, got, b)
	}

	go write()
	if _, err := io.ReadFull(peer, make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	r := <-done
	if !errors.Is(r.err, os.ErrDeadlineExceeded) || r.n != 10 {
		t.Fatalf("a stalled write: %d bytes, %v; want 10 and a deadline error", r.n, r.err)
	}
	if got := closeReason(c.reason.Load()); got != closeWriteStall {
		t.Fatalf("reason %q, want writestall", closeReasonName[got])
	}
}

// TestPeerConn_DeadlineReachesWriteInProgress sets a deadline while another
// goroutine is blocked in a write, as the teardown does when crypto/tls is
// answering a KeyUpdate from inside Read. The write ends at that deadline, not
// at the stall bound, and is not counted as a stall.
func TestPeerConn_DeadlineReachesWriteInProgress(t *testing.T) {
	testfw.Begin(t)
	c, peer := pipe(t, time.Hour)
	done := make(chan error, 1)
	go func() {
		_, err := c.Write(make([]byte, 2))
		done <- err
	}()
	if _, err := io.ReadFull(peer, make([]byte, 1)); err != nil { // the write is in progress
		t.Fatal(err)
	}
	if err := c.SetWriteDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("the write ended with %v, want a deadline error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the write outlived the deadline")
	}
	if got := closeReason(c.reason.Load()); got != closeUnknown {
		t.Fatalf("reason %q, want none", closeReasonName[got])
	}
}

// TestIsTemporary_Errnos classifies accept(2) errors as net.Listener returns
// them.
func TestIsTemporary_Errnos(t *testing.T) {
	testfw.Begin(t)
	accept := func(errno syscall.Errno) error {
		return &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", errno)}
	}
	for _, errno := range []syscall.Errno{syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM, syscall.ECONNABORTED, syscall.EPROTO} {
		if !isTemporary(accept(errno)) {
			t.Errorf("%v is not temporary", errno)
		}
	}
	for _, errno := range []syscall.Errno{syscall.EBADF, syscall.EINVAL, syscall.ENOTSOCK} {
		if isTemporary(accept(errno)) {
			t.Errorf("%v is temporary; the listener itself is unusable", errno)
		}
	}
}
