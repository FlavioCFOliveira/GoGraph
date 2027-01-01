package server_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// pipeListener is a listener without ports: Accept returns what the test sends to conns.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
	deaf  bool // Close does not end Accept, against the contract of net.Listener
	stop  chan struct{}
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{}), stop: make(chan struct{})}
}

func (p *pipeListener) Accept() (net.Conn, error) {
	done := p.done
	if p.deaf {
		done = p.stop
	}
	select {
	case c := <-p.conns:
		return c, nil
	case <-done:
		return nil, net.ErrClosed
	}
}

func (p *pipeListener) Close() error   { p.once.Do(func() { close(p.done) }); return nil }
func (p *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// connect gives the listener one end of a new connection and returns the other.
func (p *pipeListener) connect(t *testing.T) net.Conn {
	t.Helper()
	here, there := net.Pipe()
	select {
	case p.conns <- there:
	case <-time.After(10 * time.Second):
		t.Fatal("nobody accepts")
	}
	return here
}

// closeCounter counts its calls and can take its time.
type closeCounter struct {
	n     atomic.Int64
	delay time.Duration
}

func (c *closeCounter) Close() error {
	time.Sleep(c.delay)
	c.n.Add(1)
	return nil
}

func quietServer(t *testing.T, e *cypher.Engine, closer *closeCounter) *server.Server {
	t.Helper()
	opts := server.Options{Auth: server.NoAuthHandler{}, Logger: slog.New(slog.DiscardHandler)}
	if closer != nil {
		opts.Closer = closer
	}
	srv, err := server.NewServer(e, opts)
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

// serving returns the stacks of the goroutines that serve a connection or accept one, by
// the number of the goroutine. A helper of a handler can be on its last instruction after
// the handler has joined it; the leak check of testfw covers those.
func serving() map[string]string {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	found := map[string]string{}
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "(*Server).handleConn(") || strings.Contains(g, ".Accept(") {
			id, _, _ := strings.Cut(g, " [")
			found[id] = g
		}
	}
	return found
}

func ended(t *testing.T, done <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatalf("%s has not ended", what)
		return nil
	}
}

// TestShutdownUnderConnects: clients go on connecting while the server shuts down. The
// host survives, and when Shutdown returns nobody is served and nobody accepts (rmp #4088).
func TestShutdownUnderConnects(t *testing.T) {
	env := testfw.Begin(t)
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	rounds := testfw.AtLeast(env.Rand(), 300)
	others := serving() // the server that other tests of the package share
	for round := range rounds {
		closer := &closeCounter{}
		srv, ln := quietServer(t, e, closer), newPipeListener()
		done := make(chan error, 1)
		go func() { done <- srv.Serve(context.Background(), ln) }()
		var clients sync.WaitGroup
		for range 6 {
			clients.Add(1)
			go func() {
				defer clients.Done()
				for {
					here, there := net.Pipe()
					select {
					case ln.conns <- there:
						_ = here.Close()
					case <-ln.done:
						return
					}
				}
			}()
		}
		_ = ln.connect(t).Close() // Serve is at work
		time.Sleep(time.Duration(env.Rand().IntN(400)) * time.Microsecond)
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		for id, stack := range serving() {
			if others[id] == "" {
				t.Fatalf("round %d: still accepts or serves after Shutdown:\n%s", round, stack)
			}
		}
		if n := closer.n.Load(); n != 1 {
			t.Fatalf("round %d: the store was closed %d times", round, n)
		}
		if err := ended(t, done, "Serve"); err != nil {
			t.Fatal(err)
		}
		clients.Wait()
	}
}

// TestShutdownBeforeServe: a Shutdown is not forgotten: a later Serve closes its listener
// and accepts nobody, also when it is called again.
func TestShutdownBeforeServe(t *testing.T) {
	testfw.Begin(t)
	closer := &closeCounter{}
	srv := quietServer(t, cypher.NewEngine(lpgtest.StringFloat64(t)), closer)
	for range 2 {
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		ln, done := newPipeListener(), make(chan error, 1)
		go func() { done <- srv.Serve(context.Background(), ln) }()
		if err := ended(t, done, "Serve"); !errors.Is(err, server.ErrServerClosed) {
			t.Errorf("Serve after Shutdown: %v, want ErrServerClosed", err)
		}
		select {
		case <-ln.done:
		default:
			t.Error("Serve left its listener open")
		}
	}
	if err := srv.ListenAndServe(context.Background(), "127.0.0.1:0"); !errors.Is(err, server.ErrServerClosed) {
		t.Errorf("ListenAndServe after Shutdown: %v, want ErrServerClosed", err)
	}
	if n := closer.n.Load(); n != 1 {
		t.Errorf("the store was closed %d times", n)
	}
}

// TestShutdownStopsEveryLoop: a server that serves two listeners stops both.
func TestShutdownStopsEveryLoop(t *testing.T) {
	testfw.Begin(t)
	srv := quietServer(t, cypher.NewEngine(lpgtest.StringFloat64(t)), nil)
	done := make(chan error, 2)
	for range 2 {
		ln := newPipeListener()
		go func() { done <- srv.Serve(context.Background(), ln) }()
		_ = ln.connect(t).Close()
	}
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := ended(t, done, "a Serve"); err != nil {
			t.Error(err)
		}
	}
}

// TestShutdownDeadline: with a connection that does not end, Shutdown keeps the deadline of
// its context, says why, and leaves the store to Serve; the next Shutdown succeeds.
func TestShutdownDeadline(t *testing.T) {
	testfw.Begin(t)
	closer := &closeCounter{}
	srv, ln := quietServer(t, cypher.NewEngine(lpgtest.StringFloat64(t)), closer), newPipeListener()
	// The seam holds the reader of the connection, so its handler cannot end.
	release := make(chan struct{})
	held := make(chan struct{})
	var once sync.Once
	restore := server.SetReaderPanicHookForTest(func() {
		once.Do(func() { close(held) })
		<-release
	})
	defer restore()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(context.Background(), ln) }()
	conn := ln.connect(t)
	defer func() { _ = conn.Close() }()
	boltHandshake(t, conn)
	<-held

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := srv.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown with a connection that stays: %v, want the error of its context", err)
	}
	if n := closer.n.Load(); n != 0 {
		t.Error("the store was closed under a connection that is served")
	}
	close(release)
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Errorf("the second Shutdown: %v", err)
	}
	if err := ended(t, done, "Serve"); err != nil {
		t.Error(err)
	}
	if n := closer.n.Load(); n != 1 {
		t.Errorf("the store was closed %d times", n)
	}
}

// TestShutdownDeafListener: a listener whose Close does not end Accept does not keep the
// store open, and what it still accepts is closed unserved.
func TestShutdownDeafListener(t *testing.T) {
	testfw.Begin(t)
	closer := &closeCounter{}
	srv, ln := quietServer(t, cypher.NewEngine(lpgtest.StringFloat64(t)), closer), newPipeListener()
	ln.deaf = true
	defer close(ln.stop)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(context.Background(), ln) }()
	first := ln.connect(t)
	boltHandshake(t, first) // it is served: the loop is on its way to the next Accept
	_ = first.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	conn := ln.connect(t)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if n, err := conn.Read(make([]byte, 1)); n != 0 || isTimeoutErr(err) {
		t.Errorf("a client after Shutdown: %d bytes, %v; want a closed connection", n, err)
	}
	if err := ended(t, done, "Serve"); err != nil {
		t.Error(err)
	}
	if n := closer.n.Load(); n != 1 {
		t.Errorf("the store was closed %d times", n)
	}
}

// panickyBackend is a metrics backend of the host that panics in the accept loop, once:
// when a connection is counted as accepted, or at the gauge set after that.
type panickyBackend struct {
	atGauge         bool
	accepted, fired atomic.Bool
}

func (b *panickyBackend) IncCounter(name string, _ uint64) {
	if strings.Contains(name, "conn.accepted") {
		b.accepted.Store(true)
		if !b.atGauge && b.fired.CompareAndSwap(false, true) {
			panic("metrics backend")
		}
	}
}
func (b *panickyBackend) SetGauge(string, float64) {
	if b.atGauge && b.accepted.Load() && b.fired.CompareAndSwap(false, true) {
		panic("metrics backend")
	}
}
func (*panickyBackend) ObserveLatency(string, time.Duration) {}

// TestAcceptLoopPanic: a panic of the metrics backend in the accept loop closes the connection
// it was about, and the next one is served (rmp #4097). The backend is set below the guard of
// metrics.SetBackend, which contains such a panic (rmp #4147). Serve does not wait for the handler of a
// connection that never got one, and the store is closed.
func TestAcceptLoopPanic(t *testing.T) {
	testfw.Begin(t)
	for _, atGauge := range []bool{false, true} {
		closer := &closeCounter{}
		srv, ln := quietServer(t, cypher.NewEngine(lpgtest.StringFloat64(t)), closer), newPipeListener()
		backend := &panickyBackend{atGauge: atGauge}
		cmetrics.SetBackend(backend)
		done := make(chan error, 1)
		go func() { done <- srv.Serve(context.Background(), ln) }()
		conn := ln.connect(t)
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := conn.Read(make([]byte, 1)); err == nil || isTimeoutErr(err) || !backend.fired.Load() {
			t.Errorf("at the gauge %t: the connection is not closed: %v", atGauge, err)
		}
		next := ln.connect(t)
		boltHandshake(t, next)
		_ = next.Close()
		cmetrics.SetBackend(nil)
		_ = conn.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("at the gauge %t: Shutdown: %v", atGauge, err)
		}
		cancel()
		if err := ended(t, done, "Serve"); err != nil {
			t.Errorf("at the gauge %t: Serve: %v", atGauge, err)
		}
		if n := closer.n.Load(); n != 1 {
			t.Errorf("at the gauge %t: the store was closed %d times", atGauge, n)
		}
	}
}

func isTimeoutErr(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
