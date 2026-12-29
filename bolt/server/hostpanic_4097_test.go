package server_test

// A panic of the metrics backend or of the logger of the host ends one connection, not the
// process and not the server (rmp #4097).

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"maps"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// hostHooks is the metrics backend and the log handler of a host. It keeps what it is told, and
// panics when it is told armed.
type hostHooks struct {
	exit  bool // it ends the goroutine of a connection with runtime.Goexit instead (rmp #4150)
	mu    sync.Mutex
	armed string         // guarded by mu
	seen  map[string]int // guarded by mu
}

func (h *hostHooks) told(kind, what string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen[what]++
	if what == h.armed || kind == h.armed && strings.HasPrefix(what, "bolt") {
		if h.exit {
			buf := make([]byte, 64<<10)
			if strings.Contains(string(buf[:runtime.Stack(buf, false)]), "(*Server).Serve(") {
				return // the accept loop: a goroutine of the host
			}
			h.seen["Goexit"]++
			runtime.Goexit()
		}
		h.seen[kind]++
		panic("hook of the host: " + what)
	}
}

const everyMetric, everyRecord = "every metric", "every log record"

// arm makes the hook panic at what, which can be a kind ("": at nothing), and returns what it was told since the last call.
func (h *hostHooks) arm(what string) map[string]int {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := h.seen
	h.seen, h.armed = map[string]int{}, what
	return seen
}

func (h *hostHooks) times(what string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seen[what]
}

func (h *hostHooks) IncCounter(name string, _ uint64)            { h.told(everyMetric, name) }
func (h *hostHooks) ObserveLatency(name string, _ time.Duration) { h.told(everyMetric, name) }
func (h *hostHooks) SetGauge(name string, _ float64)             { h.told(everyMetric, name) }

func (h *hostHooks) Enabled(context.Context, slog.Level) bool { return true }
func (h *hostHooks) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *hostHooks) WithGroup(string) slog.Handler            { return h }
func (h *hostHooks) Handle(_ context.Context, r slog.Record) error { //nolint:gocritic // hugeParam: the signature of slog.Handler
	h.told(everyRecord, r.Message)
	return nil
}

// oneError is a listener whose Accept fails once, with an error that passes, for each token.
type oneError struct {
	net.Listener
	tokens chan struct{}
}

func (l oneError) Accept() (net.Conn, error) {
	select {
	case <-l.tokens:
		return nil, acceptError(syscall.EMFILE)
	default:
		return l.Listener.Accept()
	}
}

// handlers counts the connections that are being served.
func handlers() int {
	buf := make([]byte, 4<<20)
	return strings.Count(string(buf[:runtime.Stack(buf, true)]), "(*Server).handleConn(")
}

// visit makes the server call its hooks: clients that behave, vanish, talk nonsense, are too
// many, and an Accept that fails. A connection may end at any point.
func visit(t *testing.T, addr string, acceptFails chan struct{}) {
	t.Helper()
	open := func() *boltTestClient { return newBoltTestClient(t, addr) }
	greet := func(c *boltTestClient) bool {
		hs := make([]byte, 20)
		copy(hs, []byte{0x60, 0x60, 0xB0, 0x17, 0, 0, 0, 5})
		if _, err := c.conn.Write(hs); err != nil {
			return false
		}
		if _, err := io.ReadFull(c.conn, hs[:4]); err != nil {
			return false
		}
		_, err := c.roundTrip(&proto.Hello{Extra: map[string]packstream.Value{"scheme": "none", "agent": "test/1.0"}})
		return err == nil
	}
	c := open() // leaves a transaction open that has written
	if greet(c) {
		if _, err := c.pingTx(); err == nil {
			if _, err := c.roundTrip(&proto.Begin{Extra: map[string]packstream.Value{}}); err == nil {
				_, _ = c.roundTrip(&proto.Run{Query: "CREATE (:V)", Parameters: map[string]packstream.Value{}, Extra: map[string]packstream.Value{}})
			}
		}
	}
	c.close(t)
	c = open() // an error, then an orderly end
	if greet(c) {
		_, _ = c.roundTrip(&proto.Run{Query: "RETURN nothing", Parameters: map[string]packstream.Value{}, Extra: map[string]packstream.Value{}})
		_, _ = c.roundTrip(&proto.Goodbye{})
	}
	c.close(t)
	c = open() // no message of Bolt
	if greet(c) {
		_ = c.cw.WriteMessage([]byte{0xFF, 0xFF})
		_, _ = c.readResponse()
	}
	c.close(t)
	c = open() // no Bolt
	_, _ = c.conn.Write(bytes.Repeat([]byte{'x'}, 20))
	_, _ = c.conn.Read(make([]byte, 1))
	c.close(t)
	acceptFails <- struct{}{}
	many := []*boltTestClient{open(), open(), open(), open()}
	for _, c := range many {
		greet(c)
	}
	for _, c := range many {
		c.close(t)
	}
}

// TestHostPanicEndsOneConnection_4097: each call that the server makes to its metrics backend and
// to its logger panics, one kind at a time, while clients come and go.
func TestHostPanicEndsOneConnection_4097(t *testing.T) {
	testfw.Begin(t)
	calls := slices.Sorted(maps.Keys(hostPanics(t, "", false)))
	calls = slices.DeleteFunc(calls, func(s string) bool { return !strings.HasPrefix(s, "bolt") })
	t.Logf("%d kinds of calls: %q", len(calls), calls)
	if len(calls) < 25 {
		t.Errorf("only %d kinds of calls", len(calls))
	}
	ended := 0
	defer func() {
		t.Logf("%d goroutines were ended", ended)
		if !t.Failed() && ended < len(calls)/2 {
			t.Errorf("only %d goroutines were ended", ended)
		}
	}()
	for _, what := range append(calls, everyMetric, everyRecord) {
		t.Run(what, func(t *testing.T) {
			testfw.Begin(t)
			seen := hostPanics(t, what, false)
			if seen[what] == 0 {
				t.Error("not called")
			}
			logged := false
			for m := range seen {
				logged = logged || strings.HasPrefix(m, "bolt: recovered panic in ")
			}
			// Each was tried, also the one that panics.
			if !logged || seen["bolt.server.conn.panics"] == 0 {
				t.Errorf("the panic was not reported: logged %v, counted %d", logged, seen["bolt.server.conn.panics"])
			}
		})
		t.Run("Goexit at "+what, func(t *testing.T) {
			testfw.Begin(t)
			seen := hostPanics(t, what, true)
			if seen["Goexit"] != 0 && seen["bolt.server.conn.panics"] == 0 {
				t.Error("the end of a goroutine was not reported")
			}
			ended += seen["Goexit"]
		})
	}
}

// hostPanics serves a bystander and the clients of [visit] while the hooks of the host panic at
// what, or end the goroutine of a connection there when exit is set, checks what is left, and returns what the hooks were told during the visit.
func hostPanics(t *testing.T, what string, exit bool) map[string]int {
	t.Helper()
	const slots = 3
	const budget = 1 << 20
	hooks := &hostHooks{seen: map[string]int{}, exit: exit}
	srv, err := server.NewServer(newEngine(t), server.Options{
		Auth: server.NoAuthHandler{}, Logger: slog.New(hooks), MaxConnections: slots, MaxInboundDecodeBytes: budget,
	})
	if err != nil {
		t.Fatal(err)
	}
	metrics.SetBackend(hooks)
	defer metrics.SetBackend(nil)
	ln := oneError{listen(t), make(chan struct{}, 1)}
	addr := ln.Addr().String()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(context.Background(), ln) }()

	settle := func(n int) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); handlers() > n; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("connections are still served")
			}
		}
	}
	others := handlers()
	bystander := openReady(t, addr, 5, 0)
	hooks.arm(what)
	visit(t, addr, ln.tokens)
	settle(others + 1)
	seen := hooks.arm("")

	if tx := srv.Transactions(); len(tx) != 0 {
		t.Errorf("transactions left: %+v", tx)
	}
	// The index waits for every open transaction that wrote.
	bystander.run(t, "CREATE INDEX v FOR (n:V) ON (n.i)", nil)
	bystander.pullAll(t)
	more := make([]*boltTestClient, 0, slots)
	for range slots - 1 { // every slot was given back
		more = append(more, openReady(t, addr, 5, 0))
	}
	for _, c := range append(more, bystander) {
		c.close(t)
	}
	settle(others)
	if !srv.InboundFreeForTest(budget) {
		t.Error("memory of a message is still counted")
	}
	if err := srv.Shutdown(t.Context()); err != nil {
		t.Error(err)
	}
	if err := waitServe(t, done); err != nil {
		t.Error(err)
	}
	return seen
}

// TestHostPanicOnTimer_4097: the logger panics on the goroutine of the timer that closes what is
// left when a server stops.
func TestHostPanicOnTimer_4097(t *testing.T) {
	testfw.Begin(t)
	const record = "bolt: connections closed because they did not end in time during shutdown"
	hooks := &hostHooks{seen: map[string]int{}}
	srv, err := server.NewServer(newEngine(t), server.Options{Auth: server.NoAuthHandler{}, Logger: slog.New(hooks)})
	if err != nil {
		t.Fatal(err)
	}
	srv.SetDrainTimeoutForTest(200 * time.Millisecond)
	ln := listen(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	c := openReady(t, ln.Addr().String(), 5, 0)
	defer c.close(t)
	c.run(t, "UNWIND range(1, 10000) AS i RETURN reduce(s = 'text', x IN range(1, 12) | s + s)", nil)
	c.sendRequest(t, &proto.Pull{N: -1, QID: -1}) // and never reads: the server is held in a write
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		buf := make([]byte, 4<<20)
		if strings.Contains(string(buf[:runtime.Stack(buf, true)]), "(*peerConn).Write(") {
			break
		}
	}
	time.Sleep(200 * time.Millisecond) // the buffers of the socket fill
	hooks.arm(record)
	stop()
	if err := waitServe(t, done); err != nil {
		t.Error(err)
	}
	const report = "bolt: recovered panic in shutdown; closing connection"
	for end := time.Now().Add(10 * time.Second); hooks.times(report) == 0 && time.Now().Before(end); time.Sleep(time.Millisecond) {
		continue // Serve does not wait for the timer
	}
	if hooks.times(record) != 1 || hooks.times(report) != 1 {
		t.Errorf("the hook was told %v", hooks.arm(""))
	}
}

// TestClosedStoreCode_4097: a client of a store that the host closed is told that the database is
// unavailable.
func TestClosedStoreCode_4097(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	addr := startTestServerWithEngine(t, cypher.NewEngine(g), server.Options{Auth: server.NoAuthHandler{}})
	c := openReady(t, addr, 5, 0)
	defer c.close(t)
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"RETURN 1", "CREATE (:N)", "SHOW INDEXES"} {
		c.sendRequest(t, &proto.Run{Query: q, Parameters: map[string]packstream.Value{}, Extra: map[string]packstream.Value{}})
		if f := c.recvFailure(t); f.Code != "Neo.TransientError.General.DatabaseUnavailable" {
			t.Errorf("%s: %s: %s", q, f.Code, f.Message)
		}
		c.sendRequest(t, &proto.Reset{})
		c.recvSuccess(t)
	}
}
