package contention

// boltpipe.go — the in-memory Bolt transport, client and server every Bolt
// workload of this package runs over.
//
// The code is a minimal copy of the in-memory Bolt harness of the former
// deterministic simulator (removed in rmp #3723): the bounded pipe, its
// listener, the wire client's request subset these workloads send, and the
// server constructor. It is kept byte-for-byte equivalent on the measured path
// so the published Bolt rows keep measuring the same thing: a genuine
// bolt/server handshake, framing and message loop over purely in-memory bytes,
// with no OS socket.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
)

// pipeBufferSize bounds the in-flight bytes one direction of a [pipeConn] pair
// may hold before a writer blocks (backpressure).
const pipeBufferSize = 64 << 10 // 64 KiB

// errPipeClosed is returned by [pipeConn] I/O and by [pipeListener] after
// they are closed.
var errPipeClosed = errors.New("contention: in-memory pipe is closed")

// pipeAddr is the [net.Addr] reported by both ends of a [pipeConn].
type pipeAddr struct{ name string }

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return a.name }

// halfPipe is one unidirectional, bounded byte channel between the two ends of
// a [pipeConn]. A writer blocks once buf holds [pipeBufferSize] bytes; a reader
// blocks until bytes are available, the pipe is closed, or a deadline elapses.
//
// A halfPipe is safe for concurrent use by exactly one reader and one writer:
// both take mu and coordinate through one sync.Cond.
type halfPipe struct {
	// readDeadline and writeDeadline are absolute instants on clk; the zero
	// Time means no deadline. They are read under mu.
	readDeadline  time.Time
	writeDeadline time.Time
	clk           clock.Clock
	cond          *sync.Cond
	buf           []byte
	mu            sync.Mutex
	closed        bool
}

func newHalfPipe(clk clock.Clock) *halfPipe {
	h := &halfPipe{clk: clk}
	h.cond = sync.NewCond(&h.mu)
	return h
}

// read copies available bytes into p, blocking until at least one byte is
// available, the pipe is closed (io.EOF once drained), or the read deadline
// elapses.
func (h *halfPipe) read(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for {
		if len(h.buf) > 0 {
			n := copy(p, h.buf)
			h.buf = h.buf[n:]
			h.cond.Broadcast() // space freed: wake a blocked writer
			return n, nil
		}
		if h.closed {
			return 0, io.EOF
		}
		if err := h.waitDeadline(&h.readDeadline); err != nil {
			return 0, err
		}
	}
}

// write appends p to the buffer in whatever increments fit, blocking while the
// buffer is full until space frees, the pipe closes, or the write deadline
// elapses.
func (h *halfPipe) write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	written := 0
	for written < len(p) {
		if h.closed {
			return written, errPipeClosed
		}
		if space := pipeBufferSize - len(h.buf); space > 0 {
			chunk := p[written:]
			if len(chunk) > space {
				chunk = chunk[:space]
			}
			h.buf = append(h.buf, chunk...)
			written += len(chunk)
			h.cond.Broadcast() // wake a blocked reader
			continue
		}
		if err := h.waitDeadline(&h.writeDeadline); err != nil {
			return written, err
		}
	}
	return written, nil
}

// waitDeadline blocks on the condition variable until woken, or returns a
// timeout error once the deadline has elapsed. With a deadline set it arms a
// clock timer whose goroutine broadcasts the cond, so a blocked goroutine wakes
// although no I/O occurred. The caller holds h.mu.
func (h *halfPipe) waitDeadline(deadline *time.Time) error {
	d := *deadline
	if d.IsZero() {
		h.cond.Wait()
		return nil
	}
	if !h.clk.Now().Before(d) {
		return pipeTimeoutErr{}
	}
	timer := h.clk.NewTimer(h.clk.Until(d))
	done := make(chan struct{})
	go func() {
		select {
		case <-timer.C():
		case <-done:
			return
		}
		h.mu.Lock()
		h.cond.Broadcast()
		h.mu.Unlock()
	}()
	h.cond.Wait()
	close(done)
	timer.Stop()
	if !h.clk.Now().Before(d) {
		return pipeTimeoutErr{}
	}
	return nil
}

// close marks the pipe closed and wakes every blocked reader and writer. It is
// idempotent.
func (h *halfPipe) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	h.cond.Broadcast()
}

func (h *halfPipe) setReadDeadline(t time.Time) {
	h.mu.Lock()
	h.readDeadline = t
	h.cond.Broadcast()
	h.mu.Unlock()
}

func (h *halfPipe) setWriteDeadline(t time.Time) {
	h.mu.Lock()
	h.writeDeadline = t
	h.cond.Broadcast()
	h.mu.Unlock()
}

// pipeTimeoutErr is the net.Error a [pipeConn] returns when an I/O deadline
// elapses; Timeout reports true, as for an OS socket timeout.
type pipeTimeoutErr struct{}

func (pipeTimeoutErr) Error() string   { return "contention: in-memory pipe I/O deadline exceeded" }
func (pipeTimeoutErr) Timeout() bool   { return true }
func (pipeTimeoutErr) Temporary() bool { return true }

// pipeConn is one end of an in-memory, bounded-buffer [net.Conn] pair.
//
// One end is safe for use by one reader goroutine and one writer goroutine
// concurrently (the full-duplex net.Conn contract), not by several readers or
// several writers.
type pipeConn struct {
	rd        *halfPipe // bytes this end reads (peer writes)
	wr        *halfPipe // bytes this end writes (peer reads)
	localAddr pipeAddr
	peerAddr  pipeAddr
	closeOnce sync.Once
}

// newPipeConnPair returns the two ends of a connected in-memory pipe whose
// deadlines run on clk.
func newPipeConnPair(clk clock.Clock) (clientEnd, serverEnd *pipeConn) {
	c2s, s2c := newHalfPipe(clk), newHalfPipe(clk)
	clientEnd = &pipeConn{rd: s2c, wr: c2s, localAddr: pipeAddr{"pipe-client"}, peerAddr: pipeAddr{"pipe-server"}}
	serverEnd = &pipeConn{rd: c2s, wr: s2c, localAddr: pipeAddr{"pipe-server"}, peerAddr: pipeAddr{"pipe-client"}}
	return clientEnd, serverEnd
}

func (c *pipeConn) Read(p []byte) (int, error)  { return c.rd.read(p) }
func (c *pipeConn) Write(p []byte) (int, error) { return c.wr.write(p) }

// Close closes both directions of this end: a blocked peer read returns
// io.EOF and a blocked peer write returns [errPipeClosed]. It is idempotent.
func (c *pipeConn) Close() error {
	c.closeOnce.Do(func() {
		c.wr.close()
		c.rd.close()
	})
	return nil
}

func (c *pipeConn) LocalAddr() net.Addr  { return c.localAddr }
func (c *pipeConn) RemoteAddr() net.Addr { return c.peerAddr }

func (c *pipeConn) SetDeadline(t time.Time) error {
	c.rd.setReadDeadline(t)
	c.wr.setWriteDeadline(t)
	return nil
}

func (c *pipeConn) SetReadDeadline(t time.Time) error {
	c.rd.setReadDeadline(t)
	return nil
}

func (c *pipeConn) SetWriteDeadline(t time.Time) error {
	c.wr.setWriteDeadline(t)
	return nil
}

var _ net.Conn = (*pipeConn)(nil)

// pipeAcceptBacklog bounds the dialled-but-not-accepted connections a
// [pipeListener] queues before Dial blocks.
const pipeAcceptBacklog = 256

// pipeListener is an in-memory [net.Listener]: each Dial creates a connected
// [pipeConn] pair, queues the server end for Accept and returns the client end.
//
// It is safe for concurrent use: any number of goroutines may Dial while the
// server calls Accept.
type pipeListener struct {
	clk    clock.Clock
	accept chan *pipeConn
	done   chan struct{}
	mu     sync.Mutex
	closed bool
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		clk:    clock.Real(),
		accept: make(chan *pipeConn, pipeAcceptBacklog),
		done:   make(chan struct{}),
	}
}

// Accept returns the server end of the next dialled pair, or [errPipeClosed]
// after Close.
func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.accept:
		return c, nil
	case <-l.done:
		return nil, errPipeClosed
	}
}

// Close stops further Accept and Dial calls. It is idempotent.
func (l *pipeListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	close(l.done)
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{name: "pipe-listener"} }

// Dial creates a connected pair, queues its server end and returns its client
// end, blocking while the backlog is full.
func (l *pipeListener) Dial() (*pipeConn, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, errPipeClosed
	}
	l.mu.Unlock()
	clientEnd, serverEnd := newPipeConnPair(l.clk)
	select {
	case l.accept <- serverEnd:
		return clientEnd, nil
	case <-l.done:
		_ = clientEnd.Close() // never handed out: closing an in-memory pipe cannot fail
		_ = serverEnd.Close()
		return nil, errPipeClosed
	}
}

var _ net.Listener = (*pipeListener)(nil)

// maxRetainedSendBufCap bounds the request buffer a [wireClient] retains
// between requests.
const maxRetainedSendBufCap = 64 << 10 // 64 KiB

// wireClient speaks the Bolt v5 wire protocol over a [net.Conn] with the
// genuine bolt/proto and bolt/packstream codecs: the 20-byte handshake, then
// chunked request/response messages.
//
// A wireClient is NOT safe for concurrent use: Bolt is single-flight per
// connection, so one goroutine drives one client.
type wireClient struct {
	conn net.Conn
	cr   *proto.ChunkedReader
	cw   *proto.ChunkedWriter
	ver  proto.Version
	// rd, dec, wbuf and enc are reused by every request and response.
	rd   bytes.Reader
	dec  *packstream.Decoder
	wbuf bytes.Buffer
	enc  *packstream.Encoder
}

func newWireClient(conn net.Conn) *wireClient {
	return &wireClient{conn: conn, cr: proto.NewChunkedReader(conn), cw: proto.NewChunkedWriter(conn)}
}

// Connect drives the handshake, a HELLO and, on Bolt 5.1+, a LOGON, each of
// which must answer SUCCESS.
func (c *wireClient) Connect(_ context.Context) error {
	if err := c.handshake(); err != nil {
		return err
	}
	hello, err := c.request(&proto.Hello{Extra: map[string]packstream.Value{
		"scheme": "none", "principal": "contention", "credentials": "", "user_agent": "gograph-contention/1.0",
	}})
	if err != nil {
		return err
	}
	if f, ok := hello.(*proto.Failure); ok {
		return fmt.Errorf("contention: HELLO failed: %s %s", f.Code, f.Message)
	}
	if c.ver.Major > 5 || (c.ver.Major == 5 && c.ver.Minor >= 1) {
		logon, err := c.request(&proto.Logon{Auth: map[string]packstream.Value{"scheme": "none"}})
		if err != nil {
			return err
		}
		if f, ok := logon.(*proto.Failure); ok {
			return fmt.Errorf("contention: LOGON failed: %s %s", f.Code, f.Message)
		}
	}
	return nil
}

// handshake offers 5.6 with a minor range down to 5.0 in slot 0 and 4.4 in
// slot 1, and records the negotiated version.
func (c *wireClient) handshake() error {
	var buf [20]byte
	binary.BigEndian.PutUint32(buf[:4], proto.Magic)
	buf[4], buf[5], buf[6], buf[7] = 0, 6, 6, 5
	buf[8], buf[9], buf[10], buf[11] = 0, 0, 4, 4
	if _, err := c.conn.Write(buf[:]); err != nil {
		return fmt.Errorf("contention: handshake write: %w", err)
	}
	var resp [4]byte
	if _, err := io.ReadFull(c.conn, resp[:]); err != nil {
		return fmt.Errorf("contention: handshake read: %w", err)
	}
	if resp[2] == 0 && resp[3] == 0 {
		return errors.New("contention: server rejected version negotiation")
	}
	c.ver = proto.Version{Major: resp[3], Minor: resp[2]}
	return nil
}

// Run sends a parameterless RUN and returns the reply (*proto.Success or
// *proto.Failure); it pulls nothing.
func (c *wireClient) Run(query string) (any, error) {
	return c.request(&proto.Run{
		Query:      query,
		Parameters: map[string]packstream.Value{},
		Extra:      map[string]packstream.Value{},
	})
}

// PullAll sends PULL {n:-1} and reads every RECORD up to the terminal SUCCESS,
// FAILURE or IGNORED.
func (c *wireClient) PullAll() (records []*proto.Record, terminal any, err error) {
	if err := c.send(&proto.Pull{N: -1, QID: -1}); err != nil {
		return nil, nil, err
	}
	for {
		m, err := c.recv()
		if err != nil {
			return records, nil, err
		}
		switch t := m.(type) {
		case *proto.Record:
			records = append(records, t)
		case *proto.Success, *proto.Failure, *proto.Ignored:
			return records, t, nil
		default:
			return records, nil, fmt.Errorf("contention: PullAll: unexpected message %T", m)
		}
	}
}

// BeginMode sends BEGIN with the given access mode ("" omits the key).
func (c *wireClient) BeginMode(mode string) (any, error) {
	extra := map[string]packstream.Value{}
	if mode != "" {
		extra["mode"] = mode
	}
	return c.request(&proto.Begin{Extra: extra})
}

// Commit sends COMMIT and returns the reply.
func (c *wireClient) Commit() (any, error) { return c.request(&proto.Commit{}) }

// Close closes the connection.
func (c *wireClient) Close() error { return c.conn.Close() }

// request sends one message and reads exactly one reply.
func (c *wireClient) request(msg any) (any, error) {
	if err := c.send(msg); err != nil {
		return nil, err
	}
	return c.recv()
}

// send encodes msg and writes it as one chunked Bolt message.
func (c *wireClient) send(msg any) error {
	if c.enc == nil {
		c.enc = packstream.NewEncoder(&c.wbuf)
	} else {
		c.enc.Reset(&c.wbuf) // discard bytes a prior failed encode left behind
	}
	c.wbuf.Reset()
	defer func() {
		if c.wbuf.Cap() > maxRetainedSendBufCap {
			c.wbuf = bytes.Buffer{}
		}
	}()
	if err := proto.EncodeRequest(c.enc, msg); err != nil {
		return fmt.Errorf("contention: encode %T: %w", msg, err)
	}
	if err := c.enc.Flush(); err != nil {
		return fmt.Errorf("contention: flush %T: %w", msg, err)
	}
	if err := c.cw.WriteMessage(c.wbuf.Bytes()); err != nil {
		return fmt.Errorf("contention: write %T: %w", msg, err)
	}
	return nil
}

// recv reads one chunked message and decodes it as a Bolt response.
func (c *wireClient) recv() (any, error) {
	raw, err := c.cr.ReadMessage()
	if err != nil {
		return nil, err
	}
	c.rd.Reset(raw)
	if c.dec == nil {
		c.dec = packstream.NewDecoder(&c.rd)
	} else {
		c.dec.Reset(&c.rd)
	}
	msg, err := proto.DecodeResponse(c.dec)
	if err != nil {
		return nil, fmt.Errorf("contention: decode response: %w", err)
	}
	return msg, nil
}

// pipeResultRowCap is the result-row cap of the engine [newPipeEngine] builds.
const pipeResultRowCap = 100_000

// newPipeEngine returns a cypher engine over a fresh, empty in-memory
// [string, float64] graph. Closing the engine closes the graph.
func newPipeEngine() (*cypher.Engine, error) {
	g, err := lpg.New[string, float64](lpg.Config{}, codec.String(), codec.Float64Weight())
	if err != nil {
		return nil, fmt.Errorf("contention: new graph: %w", err)
	}
	return cypher.NewEngineWithOptions(g, cypher.EngineOptions{MaxResultRows: pipeResultRowCap}), nil
}

// discardLogger returns a logger that writes nothing.
func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// pipeServerOptions are the server options a Bolt workload may set; the zero
// value takes the server defaults.
type pipeServerOptions struct {
	// log is the server's logger; nil falls through to slog.Default.
	log *slog.Logger
	// maxConnections is server.Options.MaxConnections.
	maxConnections int
	// maxOpenTxPerPrincipal is server.Options.MaxOpenTxPerPrincipal.
	maxOpenTxPerPrincipal int
}

// pipeServer runs a real bolt/server, over its own [newPipeEngine] engine, on
// a [pipeListener].
//
// It is safe for concurrent use: Dial may be called from many goroutines while
// the server's accept loop runs. Close is idempotent and drains the server
// before closing the engine.
type pipeServer struct {
	srv       *server.Server
	eng       *cypher.Engine
	ln        *pipeListener
	cancel    context.CancelFunc
	serveErr  chan error
	closeErr  error
	closeOnce sync.Once
}

// newPipeServer starts a bolt/server with server.NoAuthHandler and a 30 s
// ConnTimeout on a fresh in-memory listener.
func newPipeServer(o pipeServerOptions) (*pipeServer, error) {
	eng, err := newPipeEngine()
	if err != nil {
		return nil, err
	}
	srv, err := server.NewServer(eng, server.Options{
		Auth:                  server.NoAuthHandler{},
		ConnTimeout:           30 * time.Second,
		Logger:                o.log,
		MaxOpenTxPerPrincipal: o.maxOpenTxPerPrincipal,
		MaxConnections:        o.maxConnections,
	})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("contention: new bolt server: %w", err), eng.Close())
	}
	ln := newPipeListener()
	ctx, cancel := context.WithCancel(context.Background())
	s := &pipeServer{srv: srv, eng: eng, ln: ln, cancel: cancel, serveErr: make(chan error, 1)}
	go func() { s.serveErr <- srv.Serve(ctx, ln) }()
	return s, nil
}

// Dial opens a new in-memory connection to the server and returns its client,
// not yet connected.
func (s *pipeServer) Dial() (*wireClient, error) {
	conn, err := s.ln.Dial()
	if err != nil {
		return nil, err
	}
	return newWireClient(conn), nil
}

// Close stops accepting, cancels the serve context, waits for the server to
// drain and closes the engine.
func (s *pipeServer) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		_ = s.ln.Close() // idempotent and cannot fail
		select {
		case err := <-s.serveErr:
			s.closeErr = err
		case <-time.After(10 * time.Second):
			s.closeErr = errors.New("contention: bolt server: serve goroutine did not exit")
		}
		s.closeErr = errors.Join(s.closeErr, s.eng.Close())
	})
	return s.closeErr
}
