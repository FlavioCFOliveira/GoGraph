package server

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// peerconn.go — the bounds on every wait of a connection that its peer controls
// (rmp #3989, #3990). docs/bolt.md § "Every wait a client controls" lists them.

// closeReason is why a connection ended: the label of
// bolt.server.conn.closures.
type closeReason uint32

const (
	closeUnknown          closeReason = iota
	closeClient                       // the client said GOODBYE or closed its side
	closeHandshake                    // the TLS or version negotiation failed
	closeHandshakeTimeout             // ... or outlasted DefaultHandshakeTimeout
	closeAuthTimeout                  // Options.AuthTimeout
	closeConnTimeout                  // Options.ConnTimeout
	closeReadStall                    // Options.StallTimeout, inside a message
	closeWriteStall                   // Options.StallTimeout, on a write
	closeProtocol                     // a refused message or a failed authentication
	closeIOError                      // any other network error
	closeShutdown                     // the server stopped
	closePanic                        // a recovered panic
	closeReasonCount
)

// closeReasonName holds each reason's label value.
var closeReasonName = [closeReasonCount]string{
	closeUnknown:          "ioerror", // a path that names no reason failed on I/O
	closeClient:           "client",
	closeHandshake:        "handshake",
	closeHandshakeTimeout: "handshaketimeout",
	closeAuthTimeout:      "authtimeout",
	closeConnTimeout:      "conntimeout",
	closeReadStall:        "readstall",
	closeWriteStall:       "writestall",
	closeProtocol:         "protocol",
	closeIOError:          "ioerror",
	closeShutdown:         "shutdown",
	closePanic:            "panic",
}

// closeReasonLabel holds each reason's label set, built once.
var closeReasonLabel = func() (l [closeReasonCount]metrics.Labels) {
	for r, name := range closeReasonName {
		l[r] = metrics.NewLabels(metrics.Label{Name: "reason", Value: name})
	}
	return l
}()

// peerConn is an accepted connection as the network delivers it, under any TLS
// layer. It bounds each write by progress, and keeps the reason the connection
// ended.
//
// The bound lives below TLS because crypto/tls does not report the part of a
// record that was sent and makes a timed-out write final, and because the TLS
// layer also writes on its own: it answers a KeyUpdate from inside Read, and
// sends close_notify from Close.
//
// Writes must not overlap (the TLS layer serialises its own). Every other method
// is safe for concurrent use.
type peerConn struct {
	net.Conn
	// authTimer closes the connection when the peer has not authenticated in
	// time; nil when Options.AuthTimeout is NoTimeout. Set before use.
	authTimer *time.Timer
	// limit is the absolute deadline the server set for writes; zero for none.
	limit time.Time // guarded by mu
	// stallAt is when the write in progress is given up unless a byte moves;
	// zero when no write is in progress or no bound applies.
	stallAt time.Time // guarded by mu
	// stall is the resolved Options.StallTimeout; 0 is no bound.
	stall  time.Duration
	mu     sync.Mutex
	reason atomic.Uint32 // a closeReason; the first one noted stays
	// writing reports a write in progress.
	writing bool // guarded by mu
}

// note records why the connection ends. The first reason wins: what follows it
// is a consequence.
func (c *peerConn) note(r closeReason) {
	c.reason.CompareAndSwap(uint32(closeUnknown), uint32(r))
}

// noteWriteError records the reason of a failed write. A stall was already noted
// by Write, so a timeout here is a deadline the server set, and after the
// handshake only Options.ConnTimeout sets one.
func (c *peerConn) noteWriteError(err error) {
	if isDeadline(err) {
		c.note(closeConnTimeout)
		return
	}
	c.note(closeIOError)
}

// abort closes the connection under the TLS layer, which ends at once any read
// or write in progress on it, whichever goroutine is in it.
func (c *peerConn) abort(r closeReason) {
	c.note(r)
	_ = c.Close() // the connection is given up; there is nothing to recover
}

// SetDeadline implements [net.Conn].
func (c *peerConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.limit = t
	err := c.Conn.SetDeadline(t)
	if c.writing {
		err = errors.Join(err, c.Conn.SetWriteDeadline(earlier(c.limit, c.stallAt)))
	}
	return err
}

// SetWriteDeadline implements [net.Conn]. It also applies to a write already in
// progress, whose stall bound stays in force.
func (c *peerConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.limit = t
	if !c.writing {
		return nil // Write arms it
	}
	return c.Conn.SetWriteDeadline(earlier(c.limit, c.stallAt))
}

// Write implements [net.Conn]. It gives up at the deadline the server set, or
// when no byte of b was accepted for the stall bound. Each time some bytes were,
// the bound starts again, so a slow reader is not closed however long b takes.
func (c *peerConn) Write(b []byte) (int, error) {
	defer func() {
		c.mu.Lock()
		c.writing = false
		c.mu.Unlock()
	}()
	sent := 0
	for {
		if err := c.armWrite(); err != nil {
			return sent, err
		}
		n, err := c.Conn.Write(b[sent:])
		sent += n
		if err == nil || !isDeadline(err) || c.limitPassed() {
			return sent, err
		}
		if n == 0 {
			c.note(closeWriteStall)
			return sent, err
		}
	}
}

// armWrite starts one stall period of a write.
func (c *peerConn) armWrite() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writing = true
	c.stallAt = readDeadlineAt(c.stall)
	return c.Conn.SetWriteDeadline(earlier(c.limit, c.stallAt))
}

// isDeadline reports whether err is a deadline the server set. [isTimeout] is
// wider: it also accepts ETIMEDOUT, with which the kernel reports that a peer
// stopped answering keep-alive probes or retransmissions.
func isDeadline(err error) bool { return errors.Is(err, os.ErrDeadlineExceeded) }

// limitPassed reports whether the server's own write deadline has passed.
func (c *peerConn) limitPassed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.limit.IsZero() && !time.Now().Before(c.limit)
}

// earlier returns the earlier of two deadlines, where the zero time is none.
func earlier(a, b time.Time) time.Time {
	if a.IsZero() || !b.IsZero() && b.Before(a) {
		return b
	}
	return a
}

// messageReader is what a connection's [proto.ChunkedReader] reads from. While a
// message is in progress every read has the stall bound; between messages only
// limit applies, so an idle connection has none by default.
//
// It belongs to the reader goroutine.
type messageReader struct {
	conn  net.Conn
	cr    *proto.ChunkedReader // the one reading the current message
	limit time.Time            // the Options.ConnTimeout deadline of this message; zero for none
	stall time.Duration
	// clear reports that no read deadline is set on conn. It is false until the first
	// message, because the handshake set one.
	clear bool
	// interrupted, when set, reports that nobody waits for a message any more. It is
	// asked after each deadline that is set, which may have replaced the one that was to
	// end the read.
	interrupted func() bool
	// skipping reports that the rest of a message over the limit is being read,
	// which cr knows nothing of.
	skipping bool
}

// skipMessage discards the rest of a message that cr refused for its size, from in,
// the buffer cr reads through. cr stopped between two chunks.
func (r *messageReader) skipMessage(in *bufio.Reader) error {
	r.skipping = true
	defer func() { r.skipping = false }()
	var hdr [2]byte
	for {
		if _, err := io.ReadFull(in, hdr[:]); err != nil {
			return err
		}
		n := int(binary.BigEndian.Uint16(hdr[:]))
		if n == 0 {
			return nil
		}
		if _, err := in.Discard(n); err != nil {
			return err
		}
	}
}

// startMessage installs the deadline of the next message. With no deadline to install and
// none left by the message before, it does nothing (rmp #4179): only the reader goroutine
// sets the read deadline once the message loop runs.
func (r *messageReader) startMessage(connTimeout time.Duration) error {
	r.limit = readDeadlineAt(connTimeout)
	if r.limit.IsZero() && r.clear {
		return nil
	}
	r.clear = r.limit.IsZero()
	return r.setDeadline(r.limit)
}

// errInterrupted ends a read that the end of the server interrupted.
var errInterrupted = errors.New("bolt: the read was interrupted by the end of the server")

func (r *messageReader) setDeadline(t time.Time) error {
	if err := r.conn.SetReadDeadline(t); err != nil {
		return err
	}
	if r.interrupted != nil && r.interrupted() {
		return errInterrupted
	}
	return nil
}

// await waits until in, the buffer cr reads through, holds a whole message, for at most d.
func (r *messageReader) await(in *bufio.Reader, d time.Duration) bool {
	r.clear = false
	if r.conn.SetReadDeadline(time.Now().Add(d)) != nil {
		return false
	}
	for !messageBuffered(in) {
		if _, err := in.Peek(in.Buffered() + 1); err != nil {
			return false
		}
	}
	return true
}

// Read implements [io.Reader].
func (r *messageReader) Read(p []byte) (int, error) {
	if r.stall > 0 && (r.skipping || r.cr.InMessage()) {
		r.clear = false
		if err := r.setDeadline(earlier(r.limit, readDeadlineAt(r.stall))); err != nil {
			return 0, err
		}
	}
	return r.conn.Read(p)
}

// closeReasonOf classifies the error that ended reading.
func (r *messageReader) closeReasonOf(err error) closeReason {
	switch {
	case r.interrupted != nil && r.interrupted():
		return closeShutdown
	case errors.Is(err, io.EOF):
		return closeClient
	case isDeadline(err):
		if !r.limit.IsZero() && !time.Now().Before(r.limit) {
			return closeConnTimeout
		}
		return closeReadStall
	case errors.Is(err, proto.ErrMessageTooLarge), errors.Is(err, packstream.ErrInboundBudgetExceeded):
		return closeProtocol
	default:
		return closeIOError
	}
}

// track wraps an accepted connection, starts its authentication deadline, and
// registers it so that closeConns can reach it. The caller must call untrack.
//
// The registry shares Server.mu, which is taken twice in the life of a
// connection and never per message.
func (s *Server) track(conn net.Conn) *peerConn {
	c := &peerConn{Conn: conn, stall: s.opts.StallTimeout}
	if d := s.opts.AuthTimeout; d > 0 {
		c.authTimer = time.AfterFunc(d, func() { c.abort(closeAuthTimeout) })
	}
	s.mu.Lock()
	closing := s.closing
	s.conns[c] = struct{}{}
	s.mu.Unlock()
	if closing {
		c.abort(closeShutdown)
	}
	return c
}

// untrack forgets a connection that has ended and counts why it did.
func (s *Server) untrack(c *peerConn, remote string) {
	if c.authTimer != nil {
		c.authTimer.Stop()
	}
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
	r := closeReason(c.reason.Load())
	const in = "accounting of the connection"
	s.contain(in, c, func() { metrics.IncCounterLabelled(metricConnClosures, closeReasonLabel[r], 1) })
	s.contain(in, c, func() {
		s.log.Debug("bolt: connection ended",
			slog.String("remote", remote),
			slog.String("reason", closeReasonName[r]))
	})
}

// closeConns closes every connection still open once the drain has run out of
// time, and any that is still being admitted. Each handler then ends through its
// normal teardown, which rolls back an open transaction.
func (s *Server) closeConns() {
	s.mu.Lock()
	s.closing = true
	n := len(s.conns)
	for c := range s.conns {
		c.abort(closeShutdown)
	}
	s.mu.Unlock()
	if n > 0 {
		s.contain("shutdown", nil, func() { // it can be on the goroutine of a timer
			s.log.Warn("bolt: connections closed because they did not end in time during shutdown", slog.Int("connections", n))
		})
	}
}

// authChanged moves the authentication deadline when a message logs the peer on
// or off: it stops at a successful HELLO or LOGON, and starts afresh at LOGOFF.
func (c *peerConn) authChanged(authenticated bool, d time.Duration) {
	switch {
	case c.authTimer == nil:
	case authenticated:
		c.authTimer.Stop()
	default:
		c.authTimer.Reset(d)
	}
}
