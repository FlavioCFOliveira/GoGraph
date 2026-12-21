package boltwire

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// The server states of bolt/server-state.adoc this battery reaches on the wire.
// INTERRUPTED is not listed: it lasts from the arrival of a RESET to its
// processing, and a server that reads messages in order (as GoGraph's does)
// may legitimately process every message queued ahead of the RESET, so no
// client-observable outcome distinguishes it.
const (
	stNegotiation    = "NEGOTIATION"
	stAuthentication = "AUTHENTICATION"
	stReady          = "READY"
	stStreaming      = "STREAMING"
	stTxReady        = "TX_READY"
	stTxStreaming    = "TX_STREAMING"
	stFailed         = "FAILED"
	stDefunct        = "DEFUNCT"
)

// Summary kinds a request can draw, plus closed for a connection the server
// ended and none for a request with no response (GOODBYE).
const (
	kSuccess = "SUCCESS"
	kFailure = "FAILURE"
	kIgnored = "IGNORED"
	kClosed  = "CLOSED"
	kNone    = "NONE"
)

const (
	principal   = "neo4j"
	credentials = "pw"
	// streamQuery yields 10 rows, so PULL {n: 1} leaves rows to stream.
	streamQuery = "UNWIND range(1, 10) AS x RETURN x"
	// badQuery fails at RUN.
	badQuery = "THIS IS NOT CYPHER"
	// pullFailQuery runs, then fails on its third row.
	pullFailQuery = "UNWIND [1, 1, 0] AS x RETURN 1 / x"
	wireTimeout   = 5 * time.Second
)

// startServer runs a bolt/server.Server with basic authentication on loopback
// and stops it when the test ends.
func startServer(t *testing.T) string {
	t.Helper()
	srv, err := server.NewServer(cypher.NewEngine(lpgtest.StringFloat64(t)), server.Options{
		Auth:        server.BasicAuthHandler{Validate: server.ConstantTimeValidate(principal, credentials)},
		Logger:      slog.New(slog.DiscardHandler),
		ConnTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Serve did not return within 10 s of cancellation")
		}
	})
	return ln.Addr().String()
}

// wire is one raw Bolt client connection.
type wire struct {
	t    *testing.T
	conn net.Conn
	cw   *proto.ChunkedWriter
	cr   *proto.ChunkedReader
	ver  proto.Version
}

// dial connects and negotiates exactly ver.
func dial(t *testing.T, addr string, ver proto.Version) *wire {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, wireTimeout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() }) // the server may already have closed it
	hs := binary.BigEndian.AppendUint32(nil, proto.Magic)
	hs = append(hs, 0, 0, ver.Minor, ver.Major)
	hs = append(hs, make([]byte, 12)...)
	if err := conn.SetDeadline(time.Now().Add(wireTimeout)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(hs); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 4)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("handshake reply: %v", err)
	}
	if reply[2] != ver.Minor || reply[3] != ver.Major {
		t.Fatalf("negotiated % x, offered %d.%d", reply, ver.Major, ver.Minor)
	}
	return &wire{t: t, conn: conn, cw: proto.NewChunkedWriter(conn), cr: proto.NewChunkedReader(conn), ver: ver}
}

// send writes one request message, or raw PackStream bytes for a message
// bolt/proto does not model. A write to a connection the server closed is not
// an error here: the following recv reports it as closed.
func (w *wire) send(msg any) {
	w.t.Helper()
	payload, ok := msg.([]byte)
	if !ok {
		var err error
		if payload, err = encodeMessage(msg, true); err != nil {
			w.t.Fatalf("encode %T: %v", msg, err)
		}
	}
	if err := w.conn.SetWriteDeadline(time.Now().Add(wireTimeout)); err != nil {
		w.t.Fatal(err)
	}
	_ = w.cw.WriteMessage(payload) // see the doc comment
}

// recv reads detail messages up to the next summary and returns its kind and
// metadata, or kClosed when the server ended the connection.
func (w *wire) recv() (string, map[string]packstream.Value) {
	w.t.Helper()
	if err := w.conn.SetReadDeadline(time.Now().Add(wireTimeout)); err != nil {
		w.t.Fatal(err)
	}
	for {
		b, err := w.cr.ReadMessage()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				w.t.Fatalf("no response within %v", wireTimeout)
			}
			return kClosed, nil
		}
		m, err := proto.DecodeResponse(packstream.NewDecoder(bytes.NewReader(b)))
		if err != nil {
			w.t.Fatalf("undecodable response % x: %v", head(b), err)
		}
		switch x := m.(type) {
		case *proto.Record:
			continue
		case *proto.Success:
			return kSuccess, x.Metadata
		case *proto.Failure:
			return kFailure, nil
		case *proto.Ignored:
			return kIgnored, nil
		}
	}
}

// do sends msg and returns the summary kind.
func (w *wire) do(msg any) string {
	w.t.Helper()
	w.send(msg)
	k, _ := w.recv()
	return k
}

// closed reports whether the server ends the connection without sending
// anything further.
func (w *wire) closed() bool {
	w.t.Helper()
	if err := w.conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		w.t.Fatal(err)
	}
	_, err := w.cr.ReadMessage()
	var ne net.Error
	return err != nil && (!errors.As(err, &ne) || !ne.Timeout())
}

func authMap() map[string]packstream.Value {
	return map[string]packstream.Value{"scheme": "basic", "principal": principal, "credentials": credentials}
}

func (w *wire) hello() any {
	extra := map[string]packstream.Value{"user_agent": "boltwire/1.0"}
	if !versionAtLeast(w.ver, proto.Version{Major: 5, Minor: 1}) {
		for k, v := range authMap() {
			extra[k] = v
		}
	}
	return &proto.Hello{Extra: extra}
}

func run(q string) *proto.Run {
	return &proto.Run{Query: q, Parameters: map[string]packstream.Value{}, Extra: map[string]packstream.Value{}}
}

var (
	pullOne    = &proto.Pull{N: 1, QID: -1}
	pullAll    = &proto.Pull{N: -1, QID: -1}
	discardOne = &proto.Discard{N: 1, QID: -1}
	discardAll = &proto.Discard{N: -1, QID: -1}
	telemetry  = []byte{0xB1, tagTelemetry, 0x01}
)

// expect sends msg and fails the test unless it draws want.
func (w *wire) expect(step string, msg any, want string) {
	w.t.Helper()
	if got := w.do(msg); got != want {
		w.t.Fatalf("recipe step %s: %s, want %s", step, got, want)
	}
}

// reach drives a fresh connection into state, streaming q when the state
// holds a result.
func (w *wire) reach(state, q string) {
	w.t.Helper()
	deferred := versionAtLeast(w.ver, proto.Version{Major: 5, Minor: 1})
	if state == stNegotiation {
		return
	}
	w.expect("HELLO", w.hello(), kSuccess)
	if state == stAuthentication {
		return
	}
	if deferred {
		w.expect("LOGON", &proto.Logon{Auth: authMap()}, kSuccess)
	}
	switch state {
	case stStreaming:
		w.expect("RUN", run(q), kSuccess)
	case stTxReady, stTxStreaming:
		w.expect("BEGIN", &proto.Begin{Extra: map[string]packstream.Value{}}, kSuccess)
		if state == stTxStreaming {
			w.expect("RUN", run(q), kSuccess)
		}
	case stFailed:
		w.expect("RUN", run(badQuery), kFailure)
	}
}

// probe identifies the connection's state by a request sequence whose
// responses differ across the states, and returns a description of the
// mismatch, or "" when the connection is in want.
func (w *wire) probe(want string) string {
	w.t.Helper()
	type step struct {
		msg  any
		want string
	}
	var steps []step
	begin := &proto.Begin{Extra: map[string]packstream.Value{}}
	switch want {
	case stDefunct:
		if !w.closed() {
			return "connection still open"
		}
		return ""
	case stNegotiation:
		steps = []step{{w.hello(), kSuccess}}
	case stAuthentication:
		steps = []step{{&proto.Logon{Auth: authMap()}, kSuccess}}
	case stReady: // only READY accepts BEGIN
		steps = []step{{begin, kSuccess}, {&proto.Rollback{}, kSuccess}}
	case stStreaming: // the result drains to READY, which accepts BEGIN
		steps = []step{{pullAll, kSuccess}, {begin, kSuccess}, {&proto.Rollback{}, kSuccess}}
	case stTxReady: // only TX_READY accepts COMMIT
		steps = []step{{&proto.Commit{}, kSuccess}}
	case stTxStreaming: // the result drains to TX_READY, which accepts COMMIT
		steps = []step{{pullAll, kSuccess}, {&proto.Commit{}, kSuccess}}
	case stFailed:
		steps = []step{{run("RETURN 1"), kIgnored}, {&proto.Reset{}, kSuccess}}
	}
	for i, s := range steps {
		if got := w.do(s.msg); got != s.want {
			return fmt.Sprintf("probe step %d (%T): %s, want %s", i, s.msg, got, s.want)
		}
	}
	return ""
}

// transition is one row of the server state table (bolt/server-state.adoc and
// appendix/version-5.adoc, Bolt 5.1+).
type transition struct {
	from, name string
	query      string // the result streamed in a streaming from-state
	msg        func(w *wire) any
	want       string // summary kind
	hasMore    bool   // the SUCCESS must carry has_more: true
	to         string
	since      proto.Version
	awaits     string // a known divergence: the row runs under testfw.AwaitsFix
}

func constMsg(m any) func(*wire) any { return func(*wire) any { return m } }

var v51, v54 = proto.Version{Major: 5, Minor: 1}, proto.Version{Major: 5, Minor: 4}

// stateTable lists every transition of the Bolt 5.1+ table a client can
// trigger against a healthy server. Not triggerable, so not listed: HELLO
// failure (5.1+ HELLO carries no credentials), ROUTE, RESET, COMMIT, ROLLBACK
// and DISCARD failures, and the INTERRUPTED rows (see the state constants).
var stateTable = []transition{
	{from: stNegotiation, name: "HELLO", msg: (*wire).hello, want: kSuccess, to: stAuthentication},
	{from: stAuthentication, name: "LOGON", msg: constMsg(&proto.Logon{Auth: authMap()}), want: kSuccess, to: stReady},
	{from: stAuthentication, name: "LOGON bad credentials", msg: constMsg(&proto.Logon{Auth: map[string]packstream.Value{"scheme": "basic", "principal": principal, "credentials": "wrong"}}), want: kFailure, to: stDefunct},
	{from: stReady, name: "RUN", msg: constMsg(run(streamQuery)), want: kSuccess, to: stStreaming},
	{from: stReady, name: "RUN failing", msg: constMsg(run(badQuery)), want: kFailure, to: stFailed},
	{from: stReady, name: "BEGIN", msg: constMsg(&proto.Begin{Extra: map[string]packstream.Value{}}), want: kSuccess, to: stTxReady},
	{from: stReady, name: "BEGIN failing", msg: constMsg(&proto.Begin{Extra: map[string]packstream.Value{"mode": "x"}}), want: kFailure, to: stFailed},
	{from: stReady, name: "LOGOFF", msg: constMsg(&proto.Logoff{}), want: kSuccess, to: stAuthentication},
	{from: stReady, name: "ROUTE", msg: constMsg(&proto.Route{Routing: map[string]packstream.Value{"address": "127.0.0.1:7687"}}), want: kSuccess, to: stReady},
	{from: stReady, name: "TELEMETRY", msg: constMsg(telemetry), want: kSuccess, to: stReady, since: v54, awaits: "rmp #3710: TELEMETRY (Bolt 5.4+) is not accepted"},
	{from: stReady, name: "RESET", msg: constMsg(&proto.Reset{}), want: kSuccess, to: stReady},
	{from: stReady, name: "GOODBYE", msg: constMsg(&proto.Goodbye{}), want: kNone, to: stDefunct},
	{from: stStreaming, name: "PULL more", query: streamQuery, msg: constMsg(pullOne), want: kSuccess, hasMore: true, to: stStreaming},
	{from: stStreaming, name: "PULL complete", query: streamQuery, msg: constMsg(pullAll), want: kSuccess, to: stReady},
	{from: stStreaming, name: "PULL failing", query: pullFailQuery, msg: constMsg(pullAll), want: kFailure, to: stFailed},
	{from: stStreaming, name: "DISCARD more", query: streamQuery, msg: constMsg(discardOne), want: kSuccess, hasMore: true, to: stStreaming},
	{from: stStreaming, name: "DISCARD complete", query: streamQuery, msg: constMsg(discardAll), want: kSuccess, to: stReady},
	{from: stStreaming, name: "RESET", query: streamQuery, msg: constMsg(&proto.Reset{}), want: kSuccess, to: stReady},
	{from: stStreaming, name: "GOODBYE", query: streamQuery, msg: constMsg(&proto.Goodbye{}), want: kNone, to: stDefunct},
	{from: stTxReady, name: "RUN", msg: constMsg(run(streamQuery)), want: kSuccess, to: stTxStreaming},
	{from: stTxReady, name: "RUN failing", msg: constMsg(run(badQuery)), want: kFailure, to: stFailed},
	{from: stTxReady, name: "COMMIT", msg: constMsg(&proto.Commit{}), want: kSuccess, to: stReady},
	{from: stTxReady, name: "ROLLBACK", msg: constMsg(&proto.Rollback{}), want: kSuccess, to: stReady},
	{from: stTxReady, name: "RESET", msg: constMsg(&proto.Reset{}), want: kSuccess, to: stReady},
	{from: stTxReady, name: "GOODBYE", msg: constMsg(&proto.Goodbye{}), want: kNone, to: stDefunct},
	{from: stTxStreaming, name: "RUN", query: streamQuery, msg: constMsg(run(streamQuery)), want: kSuccess, to: stTxStreaming, awaits: "rmp #3709: RUN in TX_STREAMING is refused"},
	{from: stTxStreaming, name: "RUN failing", query: streamQuery, msg: constMsg(run(badQuery)), want: kFailure, to: stFailed},
	{from: stTxStreaming, name: "PULL more", query: streamQuery, msg: constMsg(pullOne), want: kSuccess, hasMore: true, to: stTxStreaming},
	{from: stTxStreaming, name: "PULL complete", query: streamQuery, msg: constMsg(pullAll), want: kSuccess, to: stTxReady},
	{from: stTxStreaming, name: "DISCARD more", query: streamQuery, msg: constMsg(discardOne), want: kSuccess, hasMore: true, to: stTxStreaming},
	{from: stTxStreaming, name: "DISCARD complete", query: streamQuery, msg: constMsg(discardAll), want: kSuccess, to: stTxReady},
	{from: stTxStreaming, name: "RESET", query: streamQuery, msg: constMsg(&proto.Reset{}), want: kSuccess, to: stReady},
	{from: stTxStreaming, name: "GOODBYE", query: streamQuery, msg: constMsg(&proto.Goodbye{}), want: kNone, to: stDefunct},
	{from: stFailed, name: "RUN", msg: constMsg(run("RETURN 1")), want: kIgnored, to: stFailed},
	{from: stFailed, name: "PULL", msg: constMsg(pullAll), want: kIgnored, to: stFailed},
	{from: stFailed, name: "DISCARD", msg: constMsg(discardAll), want: kIgnored, to: stFailed},
	{from: stFailed, name: "BEGIN", msg: constMsg(&proto.Begin{Extra: map[string]packstream.Value{}}), want: kIgnored, to: stFailed},
	{from: stFailed, name: "COMMIT", msg: constMsg(&proto.Commit{}), want: kIgnored, to: stFailed},
	{from: stFailed, name: "ROLLBACK", msg: constMsg(&proto.Rollback{}), want: kIgnored, to: stFailed},
	{from: stFailed, name: "ROUTE", msg: constMsg(&proto.Route{Routing: map[string]packstream.Value{}}), want: kIgnored, to: stFailed},
	{from: stFailed, name: "RESET", msg: constMsg(&proto.Reset{}), want: kSuccess, to: stReady},
	{from: stFailed, name: "GOODBYE", msg: constMsg(&proto.Goodbye{}), want: kNone, to: stDefunct},
}

// pickModernVersion draws the Bolt version of a state-machine test from
// 5.1–5.6, the versions with the LOGON/LOGOFF state machine.
func pickModernVersion(env *testfw.Env) proto.Version {
	var vs []proto.Version
	for _, v := range proto.SupportedVersions {
		if versionAtLeast(v, v51) {
			vs = append(vs, v)
		}
	}
	v := testfw.Pick(env.Rand(), vs)
	env.AddNote(fmt.Sprintf("bolt=%d.%d", v.Major, v.Minor))
	return v
}

// runTransition plays one row on a fresh connection.
func runTransition(t *testing.T, addr string, ver proto.Version, tr *transition) {
	t.Helper()
	w := dial(t, addr, ver)
	w.reach(tr.from, tr.query)
	w.send(tr.msg(w))
	if tr.want != kNone {
		got, meta := w.recv()
		if got != tr.want {
			t.Fatalf("%s + %s: %s, want %s", tr.from, tr.name, got, tr.want)
		}
		if tr.hasMore && meta["has_more"] != true {
			t.Fatalf("%s + %s: SUCCESS %v, want has_more: true", tr.from, tr.name, meta)
		}
	}
	if msg := w.probe(tr.to); msg != "" {
		t.Fatalf("%s + %s: want %s: %s", tr.from, tr.name, tr.to, msg)
	}
}

// TestServerStateTransitions plays every client-triggerable row of the Bolt
// 5.1+ server state table against a real server at a Bolt version drawn from
// 5.1–5.6.
func TestServerStateTransitions(t *testing.T) {
	env := testfw.Begin(t)
	addr := startServer(t)
	ver := pickModernVersion(env)
	for _, tr := range stateTable {
		if !versionAtLeast(ver, tr.since) {
			continue
		}
		t.Run(tr.from+"/"+tr.name, func(t *testing.T) {
			if tr.awaits != "" {
				testfw.AwaitsFix(t, tr.awaits)
			}
			runTransition(t, addr, ver, &tr)
		})
	}
}

// TestServerStateInlineAuth plays the Bolt 4.4/5.0 authentication rows, where
// HELLO carries the credentials: success enters READY, failure answers FAILURE
// and ends the connection (DEFUNCT).
func TestServerStateInlineAuth(t *testing.T) {
	env := testfw.Begin(t)
	addr := startServer(t)
	ver := testfw.Pick(env.Rand(), []proto.Version{{Major: 4, Minor: 4}, {Major: 5, Minor: 0}})
	env.AddNote(fmt.Sprintf("bolt=%d.%d", ver.Major, ver.Minor))
	runTransition(t, addr, ver, &transition{from: stNegotiation, name: "HELLO", msg: (*wire).hello, want: kSuccess, to: stReady})
	bad := &proto.Hello{Extra: map[string]packstream.Value{"user_agent": "boltwire/1.0", "scheme": "basic", "principal": principal, "credentials": "wrong"}}
	runTransition(t, addr, ver, &transition{from: stNegotiation, name: "HELLO bad credentials", msg: constMsg(bad), want: kFailure, to: stDefunct})
}

// legalIn lists, per state, the requests the Bolt 5.1+ table defines there
// (GOODBYE, the disconnect signal, is legal everywhere and not listed).
var legalIn = map[string][]string{
	stNegotiation:    {"HELLO"},
	stAuthentication: {"LOGON"},
	stReady:          {"RUN", "BEGIN", "LOGOFF", "ROUTE", "TELEMETRY", "RESET"},
	stStreaming:      {"PULL", "DISCARD", "RESET"},
	stTxReady:        {"RUN", "COMMIT", "ROLLBACK", "RESET"},
	stTxStreaming:    {"RUN", "PULL", "DISCARD", "RESET"},
	stFailed:         {"LOGOFF", "RUN", "PULL", "DISCARD", "BEGIN", "COMMIT", "ROLLBACK", "ROUTE", "RESET"},
}

// requests are the request messages of Bolt 5.1+, by name.
func requests(w *wire) map[string]any {
	return map[string]any{
		"HELLO":     w.hello(),
		"LOGON":     &proto.Logon{Auth: authMap()},
		"LOGOFF":    &proto.Logoff{},
		"RUN":       run("RETURN 1"),
		"PULL":      pullAll,
		"DISCARD":   discardAll,
		"BEGIN":     &proto.Begin{Extra: map[string]packstream.Value{}},
		"COMMIT":    &proto.Commit{},
		"ROLLBACK":  &proto.Rollback{},
		"ROUTE":     &proto.Route{Routing: map[string]packstream.Value{}},
		"RESET":     &proto.Reset{},
		"TELEMETRY": telemetry,
	}
}

// illegalCases enumerates every (state, request) pair the table does not
// define, at version ver.
func illegalCases(ver proto.Version) [][2]string {
	var out [][2]string
	names := []string{"HELLO", "LOGON", "LOGOFF", "RUN", "PULL", "DISCARD", "BEGIN", "COMMIT", "ROLLBACK", "ROUTE", "RESET", "TELEMETRY"}
	for _, st := range []string{stNegotiation, stAuthentication, stReady, stStreaming, stTxReady, stTxStreaming, stFailed} {
	next:
		for _, n := range names {
			if n == "TELEMETRY" && !versionAtLeast(ver, v54) {
				continue
			}
			for _, l := range legalIn[st] {
				if l == n {
					continue next
				}
			}
			out = append(out, [2]string{st, n})
		}
	}
	return out
}

// acceptedIllegal lists the illegal (state, request) pairs GoGraph answers with
// SUCCESS, each a recorded divergence:
//
//   - RESET before READY: bolt/message.adoc ("Request message RESET") requires
//     "a FAILURE followed by immediate closure of the connection"; GoGraph
//     answers SUCCESS and stays before authentication.
//   - ROUTE in TX_READY: bolt/message.adoc ("Request message ROUTE") allows it
//     only "after successful authentication and outside of transactions", and
//     the state table lists it in READY only; GoGraph returns a routing table.
var acceptedIllegal = map[string]string{
	stNegotiation + "/RESET":    "rmp #3713: RESET before READY answers SUCCESS",
	stAuthentication + "/RESET": "rmp #3713: RESET before READY answers SUCCESS",
	stTxReady + "/ROUTE":        "rmp #3714: ROUTE inside a transaction answers SUCCESS",
}

// TestServerStateIllegalMessagesRefused sends every request the table does not
// define in a state: the server must refuse it — FAILURE, or the connection
// ended — and never answer SUCCESS or IGNORED.
func TestServerStateIllegalMessagesRefused(t *testing.T) {
	env := testfw.Begin(t)
	addr := startServer(t)
	ver := pickModernVersion(env)
	for _, c := range illegalCases(ver) {
		t.Run(c[0]+"/"+c[1], func(t *testing.T) {
			if ref, ok := acceptedIllegal[c[0]+"/"+c[1]]; ok {
				testfw.AwaitsFix(t, ref)
			}
			w := dial(t, addr, ver)
			w.reach(c[0], streamQuery)
			if got := w.do(requests(w)[c[1]]); got != kFailure && got != kClosed {
				t.Fatalf("%s in %s: %s, want FAILURE or a closed connection", c[1], c[0], got)
			}
		})
	}
}

// TestServerStateIllegalMessagesDefunct requires the protocol-error handling of
// bolt/message.adoc §Protocol errors: "Protocol errors are fatal and should
// immediately transition the server state to DEFUNCT, closing any open
// connections." GoGraph answers most of them with FAILURE and enters FAILED.
func TestServerStateIllegalMessagesDefunct(t *testing.T) {
	env := testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3709: protocol errors enter FAILED instead of DEFUNCT")
	addr := startServer(t)
	ver := pickModernVersion(env)
	for _, c := range illegalCases(ver) {
		t.Run(c[0]+"/"+c[1], func(t *testing.T) {
			w := dial(t, addr, ver)
			w.reach(c[0], streamQuery)
			w.send(requests(w)[c[1]])
			if got, _ := w.recv(); got != kClosed && !w.closed() {
				t.Fatalf("%s in %s: %s and the connection stays open; want DEFUNCT", c[1], c[0], got)
			}
		})
	}
}

// TestServerStateFailedLogoff sends LOGOFF in FAILED. The specification
// contradicts itself: appendix/version-5.adoc lists IGNORED and FAILED, while
// bolt/message.adoc ("Request message LOGOFF") requires "a FAILURE followed by
// immediate closure of the connection" outside READY. Either outcome passes.
func TestServerStateFailedLogoff(t *testing.T) {
	env := testfw.Begin(t)
	addr := startServer(t)
	w := dial(t, addr, pickModernVersion(env))
	w.reach(stFailed, "")
	switch got := w.do(&proto.Logoff{}); got {
	case kIgnored:
		if msg := w.probe(stFailed); msg != "" {
			t.Fatalf("LOGOFF in FAILED answered IGNORED but left FAILED: %s", msg)
		}
	case kFailure, kClosed:
		if msg := w.probe(stDefunct); msg != "" {
			t.Fatalf("LOGOFF in FAILED answered %s but the connection stays open", got)
		}
	default:
		t.Fatalf("LOGOFF in FAILED: %s, want IGNORED or FAILURE", got)
	}
}

// TestServerStateTelemetry sends TELEMETRY {api: 1} in READY at a version drawn
// from 5.4–5.6: bolt/message.adoc requires SUCCESS ("If the client ignores the
// hint, the server must still accept the TELEMETRY message") and READY.
func TestServerStateTelemetry(t *testing.T) {
	env := testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3710: TELEMETRY (Bolt 5.4+) is not accepted")
	addr := startServer(t)
	ver := testfw.Pick(env.Rand(), []proto.Version{{Major: 5, Minor: 4}, {Major: 5, Minor: 5}, {Major: 5, Minor: 6}})
	env.AddNote(fmt.Sprintf("bolt=%d.%d", ver.Major, ver.Minor))
	runTransition(t, addr, ver, &transition{from: stReady, name: "TELEMETRY", msg: constMsg(telemetry), want: kSuccess, to: stReady})
}
