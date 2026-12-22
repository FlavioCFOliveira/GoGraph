package boltserver

// Shared fixtures: the store and engine under the server, the server itself,
// and a raw Bolt client that reports every response instead of failing, so
// goroutines of the stress harness can use it too.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

const (
	principal   = "neo4j"
	credentials = "pw"
	// ioTimeout bounds one client read or write; a response slower than this
	// is a test failure, never a hang.
	ioTimeout = 10 * time.Second
	// opTimeout bounds the direct engine work of one test.
	opTimeout = 5 * time.Minute
	// seedNodes is the number of :P nodes the fixture creates.
	seedNodes = 40
)

// Summary kinds a request can draw, plus kClosed for a connection the server
// ended.
const (
	kSuccess = "SUCCESS"
	kFailure = "FAILURE"
	kIgnored = "IGNORED"
	kClosed  = "CLOSED"
)

// Failure codes docs/bolt.md documents and the battery asserts.
const (
	codeInvalid       = "Neo.ClientError.Request.Invalid"
	codeSyntax        = "Neo.ClientError.Statement.SyntaxError"
	codeArithmetic    = "Neo.ClientError.Statement.ArithmeticError"
	codeArgument      = "Neo.ClientError.Statement.ArgumentError"
	codeUnauthorized  = "Neo.ClientError.Security.Unauthorized"
	codeAuthProvider  = "Neo.ClientError.Security.AuthProviderFailed"
	codeTimedOut      = "Neo.ClientError.Transaction.TransactionTimedOut"
	codeLimitExceeded = "Neo.ClientError.General.LimitExceeded"
	codeTxQuota       = "Neo.TransientError.Transaction.MaximumTransactionLimitReached"
	codeInboundOOM    = "Neo.TransientError.General.OutOfMemoryError"
	authFailedMessage = "Authentication failed."
)

var (
	v51 = proto.Version{Major: 5, Minor: 1}
	v54 = proto.Version{Major: 5, Minor: 4}
	// telemetryMsg is TELEMETRY {api: 1} as raw PackStream.
	telemetryMsg = []byte{0xB1, proto.TagTelemetry, 0x01}
	// malformedMsg is a structure with an unknown request tag.
	malformedMsg = []byte{0xB0, 0x55}
)

func versionAtLeast(v, lo proto.Version) bool {
	return v.Major > lo.Major || v.Major == lo.Major && v.Minor >= lo.Minor
}

// modernVersions are the supported versions with the LOGON/LOGOFF state
// machine (5.1+).
func modernVersions() []proto.Version {
	var vs []proto.Version
	for _, v := range proto.SupportedVersions {
		if versionAtLeast(v, v51) {
			vs = append(vs, v)
		}
	}
	return vs
}

func ctxFor(tb testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	tb.Cleanup(cancel)
	return ctx
}

// fixture is the store and engine one test's servers run on. The engine holds
// seedNodes :P nodes {id: 1..seedNodes, g: id % 5} and :R relationships
// id -> id+1 and id -> 2*id; no test writes :P or :R afterwards.
type fixture struct {
	eng *cypher.Engine
}

// newFixture opens a test store with engcfg-drawn engine options, seeds it and
// registers the closes: the engine before the store, both after every server
// the test starts later (cleanups run in reverse order).
func newFixture(t *testing.T, env *testfw.Env) *fixture {
	t.Helper()
	ctx := ctxFor(t)
	s := storetest.Open[string, float64](t, env)
	t.Cleanup(func() {
		if err := s.Close(context.Background()); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	opts, _ := engcfg.New(t, env).Engine()
	eng := cypher.NewEngineWithOptions(s.Opened().Graph(), opts)
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	f := &fixture{eng: eng}
	f.mustWrite(ctx, t, fmt.Sprintf("UNWIND range(1, %d) AS i CREATE (:P {id: i, g: i %% 5})", seedNodes))
	f.mustWrite(ctx, t, "MATCH (a:P), (b:P) WHERE b.id = a.id + 1 OR b.id = 2 * a.id CREATE (a)-[:R]->(b)")
	return f
}

// write runs the write statement q in its own transaction and drains it.
func (f *fixture) write(ctx context.Context, q string) error {
	res, err := f.eng.RunInTx(ctx, q, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", q, err)
	}
	for res.Next() {
	}
	if err := res.Err(); err != nil {
		return errors.Join(fmt.Errorf("%s: %w", q, err), res.Close())
	}
	return res.Close()
}

func (f *fixture) mustWrite(ctx context.Context, t testing.TB, q string) {
	t.Helper()
	if err := f.write(ctx, q); err != nil {
		t.Fatal(err)
	}
}

// query runs q directly on the engine and returns its columns and its rows in
// the canonical form canonRecord produces for the same values over Bolt.
func (f *fixture) query(ctx context.Context, q string, params map[string]expr.Value) ([]string, []string, error) {
	res, err := f.eng.Run(ctx, q, params)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", q, err)
	}
	cols := slices.Clone(res.Columns())
	var rows []string
	for res.Next() {
		parts := make([]string, len(cols))
		for i := range parts {
			parts[i] = canonExpr(res.ValueAt(i))
		}
		rows = append(rows, "("+strings.Join(parts, ", ")+")")
	}
	if err := res.Err(); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("%s: %w", q, err), res.Close())
	}
	return cols, rows, res.Close()
}

// count returns the number of nodes labelled label, read directly from the
// engine in its own snapshot.
func (f *fixture) count(ctx context.Context, label string) (int, error) {
	_, rows, err := f.query(ctx, "MATCH (w:"+label+") RETURN count(w) AS c", nil)
	if err != nil {
		return 0, err
	}
	if len(rows) != 1 {
		return 0, fmt.Errorf("count(:%s) returned %d rows", label, len(rows))
	}
	return strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rows[0], "(i:"), ")"))
}

func (f *fixture) mustCount(ctx context.Context, t testing.TB, label string) int {
	t.Helper()
	n, err := f.count(ctx, label)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// canonExpr renders an engine value in the canonical form of canonValue.
func canonExpr(v expr.Value) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case expr.IntegerValue:
		return "i:" + strconv.FormatInt(int64(x), 10)
	case expr.FloatValue:
		return "f:" + strconv.FormatFloat(float64(x), 'g', -1, 64)
	case expr.StringValue:
		return "s:" + strconv.Quote(string(x))
	case expr.BoolValue:
		return "b:" + strconv.FormatBool(bool(x))
	case expr.ListValue:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = canonExpr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	}
	if v.Kind() == expr.KindNull {
		return "null"
	}
	return fmt.Sprintf("?%T:%s", v, v.String())
}

// canonValue renders a PackStream value received over Bolt.
func canonValue(v packstream.Value) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case int64:
		return "i:" + strconv.FormatInt(x, 10)
	case float64:
		return "f:" + strconv.FormatFloat(x, 'g', -1, 64)
	case string:
		return "s:" + strconv.Quote(x)
	case bool:
		return "b:" + strconv.FormatBool(x)
	case []packstream.Value:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = canonValue(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case map[string]packstream.Value:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = k + ": " + canonValue(x[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return fmt.Sprintf("?%T:%v", v, v)
}

func canonRecord(rec []packstream.Value) string {
	parts := make([]string, len(rec))
	for i, v := range rec {
		parts[i] = canonValue(v)
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

// boltServer is one running bolt/server.Server on a loopback listener.
type boltServer struct {
	*server.Server
	addr string
	stop func() error
}

// startServer runs a Server over eng with opts on 127.0.0.1 and stops it when
// the test ends. A nil opts.Auth installs basic authentication of
// principal/credentials; a nil Logger discards the log.
func startServer(t *testing.T, eng *cypher.Engine, o *server.Options) *boltServer {
	t.Helper()
	opts := *o
	if opts.Auth == nil {
		opts.Auth = server.BasicAuthHandler{Validate: server.ConstantTimeValidate(principal, credentials)}
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	srv, err := server.NewServer(eng, opts)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return serveOn(t, srv, ln)
}

// serveOn runs srv.Serve on ln; stop cancels it and waits for Serve to return.
func serveOn(t *testing.T, srv *server.Server, ln net.Listener) *boltServer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()
	var stopped bool
	var serveErr error
	stop := func() error {
		if stopped {
			return serveErr
		}
		stopped = true
		cancel()
		select {
		case serveErr = <-done:
		case <-time.After(30 * time.Second):
			serveErr = errors.New("Serve did not return within 30 s of cancellation")
		}
		return serveErr
	}
	t.Cleanup(func() {
		if err := stop(); err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return &boltServer{Server: srv, addr: ln.Addr().String(), stop: stop}
}

// reply is one summary response with the records that preceded it.
type reply struct {
	kind    string
	meta    map[string]packstream.Value
	code    string
	message string
	records [][]packstream.Value
}

func (r reply) String() string {
	if r.kind == kFailure {
		return fmt.Sprintf("FAILURE %s %q", r.code, r.message)
	}
	return r.kind
}

// boltConn is one raw Bolt client connection. Its methods return errors rather
// than failing a test, so stress workers may use it.
type boltConn struct {
	nc  net.Conn
	cw  *proto.ChunkedWriter
	cr  *proto.ChunkedReader
	ver proto.Version
}

// dialBolt connects to addr, over TLS when tlsCfg is not nil, and negotiates
// exactly ver.
func dialBolt(addr string, ver proto.Version, tlsCfg *tls.Config) (*boltConn, error) {
	nc, err := net.DialTimeout("tcp", addr, ioTimeout)
	if err != nil {
		return nil, err
	}
	if err := nc.SetDeadline(time.Now().Add(ioTimeout)); err != nil {
		return nil, errors.Join(err, nc.Close())
	}
	if tlsCfg != nil {
		tc := tls.Client(nc, tlsCfg)
		if err := tc.Handshake(); err != nil {
			return nil, errors.Join(fmt.Errorf("tls handshake: %w", err), nc.Close())
		}
		nc = tc
	}
	hs := binary.BigEndian.AppendUint32(nil, proto.Magic)
	hs = append(hs, 0, 0, ver.Minor, ver.Major)
	hs = append(hs, make([]byte, 12)...)
	if _, err := nc.Write(hs); err != nil {
		return nil, errors.Join(fmt.Errorf("handshake write: %w", err), nc.Close())
	}
	var got [4]byte
	if _, err := io.ReadFull(nc, got[:]); err != nil {
		return nil, errors.Join(fmt.Errorf("handshake reply: %w", err), nc.Close())
	}
	if got[2] != ver.Minor || got[3] != ver.Major {
		return nil, errors.Join(fmt.Errorf("negotiated % x, offered %d.%d", got, ver.Major, ver.Minor), nc.Close())
	}
	return &boltConn{nc: nc, cw: proto.NewChunkedWriter(nc), cr: proto.NewChunkedReader(nc), ver: ver}, nil
}

func (c *boltConn) close() {
	_ = c.nc.Close() // the server may already have closed it
}

func encodeRequest(msg any) ([]byte, error) {
	var buf bytes.Buffer
	enc := packstream.NewEncoder(&buf)
	if err := proto.EncodeRequest(enc, msg); err != nil {
		return nil, err
	}
	if err := enc.Flush(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// send writes one request, or raw PackStream bytes. A write to a connection
// the server closed is not an error: the following recv reports kClosed.
func (c *boltConn) send(msg any) error {
	payload, ok := msg.([]byte)
	if !ok {
		var err error
		if payload, err = encodeRequest(msg); err != nil {
			return fmt.Errorf("encode %T: %w", msg, err)
		}
	}
	if err := c.nc.SetWriteDeadline(time.Now().Add(ioTimeout)); err != nil {
		return err
	}
	_ = c.cw.WriteMessage(payload) // see the doc comment
	return nil
}

// recv reads the records up to the next summary. A closed connection is
// reply{kind: kClosed}; a timeout or an undecodable response is an error.
func (c *boltConn) recv() (reply, error) {
	if err := c.nc.SetReadDeadline(time.Now().Add(ioTimeout)); err != nil {
		return reply{}, err
	}
	var recs [][]packstream.Value
	for {
		b, err := c.cr.ReadMessage()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return reply{}, fmt.Errorf("no response within %v", ioTimeout)
			}
			return reply{kind: kClosed, records: recs}, nil
		}
		m, err := proto.DecodeResponse(packstream.NewDecoder(bytes.NewReader(b)))
		if err != nil {
			return reply{}, fmt.Errorf("undecodable response % x: %w", b[:min(len(b), 24)], err)
		}
		switch x := m.(type) {
		case *proto.Record:
			recs = append(recs, x.Data)
		case *proto.Success:
			return reply{kind: kSuccess, meta: x.Metadata, records: recs}, nil
		case *proto.Failure:
			return reply{kind: kFailure, code: x.Code, message: x.Message, records: recs}, nil
		case *proto.Ignored:
			return reply{kind: kIgnored, records: recs}, nil
		default:
			return reply{}, fmt.Errorf("unexpected response %T", m)
		}
	}
}

func (c *boltConn) roundTrip(msg any) (reply, error) {
	if err := c.send(msg); err != nil {
		return reply{}, err
	}
	return c.recv()
}

// closedWithin reports whether the server ends the connection within d
// without sending anything further.
func (c *boltConn) closedWithin(d time.Duration) (bool, error) {
	if err := c.nc.SetReadDeadline(time.Now().Add(d)); err != nil {
		return false, err
	}
	_, err := c.cr.ReadMessage()
	if err == nil {
		return false, errors.New("the server sent a message where the connection should have closed")
	}
	var ne net.Error
	return !errors.As(err, &ne) || !ne.Timeout(), nil
}

func authMap(user, pass string) map[string]packstream.Value {
	return map[string]packstream.Value{"scheme": "basic", "principal": user, "credentials": pass}
}

// helloFor is the HELLO of ver: with the credentials before 5.1, without them
// from 5.1 (they travel in LOGON).
func helloFor(ver proto.Version, auth map[string]packstream.Value) *proto.Hello {
	extra := map[string]packstream.Value{"user_agent": "boltserver-battery/1.0"}
	if !versionAtLeast(ver, v51) {
		for k, v := range auth {
			extra[k] = v
		}
	}
	return &proto.Hello{Extra: extra}
}

// authenticate sends HELLO, and LOGON from 5.1, and returns the reply that
// decides the authentication.
func (c *boltConn) authenticate(auth map[string]packstream.Value) (reply, error) {
	rep, err := c.roundTrip(helloFor(c.ver, auth))
	if err != nil || !versionAtLeast(c.ver, v51) || rep.kind != kSuccess {
		return rep, err
	}
	return c.roundTrip(&proto.Logon{Auth: auth})
}

func runMsg(q string, params map[string]packstream.Value) *proto.Run {
	if params == nil {
		params = map[string]packstream.Value{}
	}
	return &proto.Run{Query: q, Parameters: params, Extra: map[string]packstream.Value{}}
}

func beginMsg(extra map[string]packstream.Value) *proto.Begin {
	if extra == nil {
		extra = map[string]packstream.Value{}
	}
	return &proto.Begin{Extra: extra}
}

var (
	pullAll    = &proto.Pull{N: -1, QID: -1}
	discardAll = &proto.Discard{N: -1, QID: -1}
)

// client is a boltConn bound to a test: every helper fails the test on an
// unexpected outcome. It is for the test goroutine only.
type client struct {
	*boltConn
	t testing.TB
}

// dial connects at ver (over TLS when tlsCfg is set) and closes the connection
// when the test ends.
func dial(t testing.TB, addr string, ver proto.Version, tlsCfg *tls.Config) *client {
	t.Helper()
	c, err := dialBolt(addr, ver, tlsCfg)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(c.close)
	return &client{boltConn: c, t: t}
}

// login dials at ver and authenticates as principal/credentials.
func login(t testing.TB, addr string, ver proto.Version) *client {
	t.Helper()
	c := dial(t, addr, ver, nil)
	c.mustAuth(principal, credentials)
	return c
}

func (c *client) mustAuth(user, pass string) {
	c.t.Helper()
	rep, err := c.authenticate(authMap(user, pass))
	if err != nil {
		c.t.Fatal(err)
	}
	if rep.kind != kSuccess {
		c.t.Fatalf("authentication as %q: %s", user, rep)
	}
}

// do sends msg and returns its reply, failing the test on a transport error.
func (c *client) do(msg any) reply {
	c.t.Helper()
	rep, err := c.roundTrip(msg)
	if err != nil {
		c.t.Fatalf("%T: %v", msg, err)
	}
	return rep
}

// expect sends msg and fails the test unless the reply is of kind want.
func (c *client) expect(what string, msg any, want string) reply {
	c.t.Helper()
	rep := c.do(msg)
	if rep.kind != want {
		c.t.Fatalf("%s: %s, want %s", what, rep, want)
	}
	return rep
}

// expectFailure sends msg and fails the test unless it draws FAILURE code.
func (c *client) expectFailure(what string, msg any, code string) reply {
	c.t.Helper()
	rep := c.do(msg)
	if rep.kind != kFailure || rep.code != code {
		c.t.Fatalf("%s: %s, want FAILURE %s", what, rep, code)
	}
	return rep
}

// value runs q in autocommit (or in the open transaction), pulls all and
// returns the single value of its single row.
func (c *client) value(q string) packstream.Value {
	c.t.Helper()
	c.expect("RUN "+q, runMsg(q, nil), kSuccess)
	rep := c.expect("PULL "+q, pullAll, kSuccess)
	if len(rep.records) != 1 || len(rep.records[0]) != 1 {
		c.t.Fatalf("%s: records %v, want one row of one value", q, rep.records)
	}
	return rep.records[0][0]
}

// alive fails the test unless the session answers RETURN 1 with 1.
func (c *client) alive(who string) {
	c.t.Helper()
	if v := c.value("RETURN 1 AS one"); v != int64(1) {
		c.t.Fatalf("%s: RETURN 1 gave %v", who, v)
	}
}

// mustClose fails the test unless the server ends the connection within d.
func (c *client) mustClose(what string, d time.Duration) {
	c.t.Helper()
	closed, err := c.closedWithin(d)
	if err != nil {
		c.t.Fatalf("%s: %v", what, err)
	}
	if !closed {
		c.t.Fatalf("%s: the connection is still open after %v", what, d)
	}
}
