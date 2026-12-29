package boltserver

// One row per Options limit: the documented outcome when the limit is
// exceeded, and a bystander session the limit leaves unharmed. Then the four
// decode caps of the inbound path, which must answer distinguishably.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

const (
	// slowQuery counts 10^10 rows: far longer than any bound below, and
	// interruptible.
	slowQuery = "WITH range(1, 100000) AS r UNWIND r AS a UNWIND r AS b RETURN count(*) AS c"
	// boundWithin bounds how long after its limit a timeout must fire.
	boundWithin = 5 * time.Second
	// timeBound is the time limit the timeout rows configure.
	timeBound = 300 * time.Millisecond
)

// twoUsers authenticates principal/credentials and other/otherPW.
type twoUsers struct{}

const (
	otherUser = "other"
	otherPW   = "pw2"
)

func (twoUsers) Authenticate(scheme, user, pass string) (server.Identity, error) {
	if scheme != "basic" {
		return server.Identity{}, server.ErrSchemeUnknown
	}
	if server.ConstantTimeValidate(principal, credentials)(user, pass) == nil ||
		server.ConstantTimeValidate(otherUser, otherPW)(user, pass) == nil {
		return server.Identity{Principal: user}, nil
	}
	return server.Identity{}, server.ErrAuthFailed
}

// limitRow is one Options limit.
type limitRow struct {
	name string
	opts server.Options
	// noBystander skips the READY bystander, for a limit that would end an
	// idle session by design (ConnTimeout); the row keeps its own.
	noBystander bool
	run         func(t *testing.T, f *fixture, srv *boltServer, ver proto.Version)
}

// TestOptionsLimits exceeds each Options limit once on its own server and
// checks the documented outcome (docs/bolt.md, Limits and backpressure), then
// that a session opened before the limit fired still works.
func TestOptionsLimits(t *testing.T) {
	env := testfw.Begin(t)
	f := newFixture(t, env)
	ver := testfw.Pick(env.Rand(), modernVersions())
	env.AddNote(fmt.Sprintf("bolt=%d.%d", ver.Major, ver.Minor))
	rows := []limitRow{
		{name: "MaxConnections", opts: server.Options{MaxConnections: 2}, run: limitMaxConnections},
		{name: "MaxMessageBytes", opts: server.Options{MaxMessageBytes: 4096}, run: limitMaxMessageBytes},
		{name: "MaxInboundDecodeBytes", opts: server.Options{MaxInboundDecodeBytes: 8192}, run: limitInboundDecode},
		{name: "MaxInFlightPerConnection", opts: server.Options{MaxInFlightPerConnection: 3}, run: limitInFlight},
		{name: "MaxOpenTxPerPrincipal", opts: server.Options{MaxOpenTxPerPrincipal: 1, Auth: twoUsers{}}, run: limitTxPerPrincipal},
		{name: "MaxTxIdleTime", opts: server.Options{MaxTxIdleTime: timeBound}, run: limitTxIdle},
		{name: "ConnTimeout", opts: server.Options{ConnTimeout: timeBound}, noBystander: true, run: limitConnTimeout},
		{name: "MaxStatementTimeout", opts: server.Options{MaxStatementTimeout: timeBound}, run: limitMaxStatementTimeout},
		{name: "DefaultTxTimeout", opts: server.Options{DefaultTxTimeout: timeBound}, run: limitDefaultTxTimeout},
		{name: "DefaultStatementTimeout", opts: server.Options{DefaultStatementTimeout: timeBound}, run: limitDefaultStatementTimeout},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			srv := startServer(t, f.eng, &row.opts)
			var by *client
			if !row.noBystander {
				by = login(t, srv.addr, ver)
				by.alive("bystander before the limit")
			}
			row.run(t, f, srv, ver)
			if by != nil {
				by.alive("bystander after the limit")
			}
		})
	}
}

// limitMaxConnections: a connection past the bound is closed at once, without
// a handshake reply; a freed slot admits a new connection.
func limitMaxConnections(t *testing.T, _ *fixture, srv *boltServer, ver proto.Version) {
	second := login(t, srv.addr, ver) // the bystander holds the first slot
	nc, err := net.DialTimeout("tcp", srv.addr, ioTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nc.Close() }() // already closed by the server
	if err := nc.SetDeadline(time.Now().Add(ioTimeout)); err != nil {
		t.Fatal(err)
	}
	hs := make([]byte, 20)
	copy(hs, []byte{0x60, 0x60, 0xB0, 0x17, 0, 0, ver.Minor, ver.Major})
	_, _ = nc.Write(hs) // the server may close before the write lands
	var buf [4]byte
	if n, err := io.ReadFull(nc, buf[:]); err == nil || n != 0 {
		t.Fatalf("a connection past MaxConnections read %d handshake bytes (err %v), want an immediate close", n, err)
	}
	second.alive("second connection")
	if err := second.send(&proto.Goodbye{}); err != nil {
		t.Fatal(err)
	}
	second.mustClose("GOODBYE", ioTimeout)
	deadline := time.Now().Add(boundWithin)
	for {
		c, err := dialBolt(srv.addr, ver, nil)
		if err == nil {
			rep, aerr := c.authenticate(authMap(principal, credentials))
			c.close()
			if aerr == nil && rep.kind == kSuccess {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no connection admitted within %v of a slot being freed (last: %v)", boundWithin, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// bigString returns a string parameter of n bytes.
func bigString(n int) map[string]packstream.Value {
	return map[string]packstream.Value{"s": strings.Repeat("x", n)}
}

// limitMaxMessageBytes: a message over the cap is refused and leaves the session
// FAILED until RESET; one just under it is served.
func limitMaxMessageBytes(t *testing.T, _ *fixture, srv *boltServer, ver proto.Version) {
	c := login(t, srv.addr, ver)
	c.expect("RUN under MaxMessageBytes", runMsg("RETURN size($s) AS n", bigString(3000)), kSuccess)
	if rep := c.expect("PULL", pullAll, kSuccess); rep.records[0][0] != int64(3000) {
		t.Fatalf("size of a 3000-byte string: %v", rep.records)
	}
	c.expectFailure("a message over MaxMessageBytes", runMsg("RETURN size($s) AS n", bigString(8192)), codeInvalid)
	c.expect("RUN behind it", runMsg("RETURN 1", nil), kIgnored)
	c.expect("RESET", &proto.Reset{}, kSuccess)
	c.alive("the session after RESET")
}

// intList returns a list parameter of n integers.
func intList(n int) map[string]packstream.Value {
	l := make([]packstream.Value, n)
	for i := range l {
		l[i] = int64(i)
	}
	return map[string]packstream.Value{"l": l}
}

// limitInboundDecode: a message whose decoded collections exceed the whole
// engine-wide pool is refused as one that no repetition helps (rmp #4152), and the session
// is FAILED until RESET; the pool returns to full after repeated refusals; an
// unlimited pool decodes the same message.
func limitInboundDecode(t *testing.T, f *fixture, srv *boltServer, ver proto.Version) {
	c := login(t, srv.addr, ver)
	for i := range 3 {
		c.expectFailure(fmt.Sprintf("decode %d over the inbound pool", i), runMsg("RETURN size($l) AS n", intList(1000)), codeInvalid)
		c.expect("RESET", &proto.Reset{}, kSuccess)
		c.alive("the session after an inbound-pool refusal")
	}
	c.expect("RUN within the pool", runMsg("RETURN size($l) AS n", intList(50)), kSuccess)
	if rep := c.expect("PULL", pullAll, kSuccess); rep.records[0][0] != int64(50) {
		t.Fatalf("size of a 50-element list: %v", rep.records)
	}
	unlimited := startServer(t, f.eng, &server.Options{MaxInboundDecodeBytes: server.MaxInboundDecodeBytesUnlimited})
	u := login(t, unlimited.addr, ver)
	if v := u.valueWith("RETURN size($l) AS n", intList(1000)); v != int64(1000) {
		t.Fatalf("an unlimited pool: size %v, want 1000", v)
	}
}

// valueWith is value with parameters.
func (c *client) valueWith(q string, params map[string]packstream.Value) packstream.Value {
	c.t.Helper()
	c.expect("RUN "+q, runMsg(q, params), kSuccess)
	rep := c.expect("PULL "+q, pullAll, kSuccess)
	if len(rep.records) != 1 || len(rep.records[0]) != 1 {
		c.t.Fatalf("%s: records %v, want one row of one value", q, rep.records)
	}
	return rep.records[0][0]
}

// limitInFlight: the RUN past the cap inside one transaction fails with
// LimitExceeded and the transaction is rolled back; autocommit RUNs are not
// counted, and the count restarts with each transaction.
func limitInFlight(t *testing.T, f *fixture, srv *boltServer, ver proto.Version) {
	ctx := ctxFor(t)
	c := login(t, srv.addr, ver)
	for range 5 {
		c.alive("autocommit RUN under MaxInFlightPerConnection")
	}
	c.expect("BEGIN", beginMsg(nil), kSuccess)
	for i := range 3 {
		c.value(fmt.Sprintf("CREATE (:InFlight {i: %d}) RETURN 1", i))
	}
	c.expectFailure("the fourth RUN of the transaction", runMsg("RETURN 1", nil), codeLimitExceeded)
	c.expect("RUN after the refusal", runMsg("RETURN 1", nil), kIgnored)
	c.expect("RESET", &proto.Reset{}, kSuccess)
	if n := f.mustCount(ctx, t, "InFlight"); n != 0 {
		t.Fatalf("%d :InFlight nodes after the refused transaction, want 0 (rolled back)", n)
	}
	c.expect("BEGIN", beginMsg(nil), kSuccess)
	for i := range 3 {
		c.value(fmt.Sprintf("CREATE (:InFlight {i: %d}) RETURN 1", i))
	}
	c.expect("COMMIT", &proto.Commit{}, kSuccess)
	if n := f.mustCount(ctx, t, "InFlight"); n != 3 {
		t.Fatalf("%d :InFlight nodes after a committed transaction of 3 RUNs, want 3", n)
	}
}

// limitTxPerPrincipal: a principal's BEGIN past the quota fails with the
// transient MaximumTransactionLimitReached and enters FAILED, so a pipelined
// RUN is IGNORED; another principal is unaffected; RESET then BEGIN succeeds
// once a slot is free.
func limitTxPerPrincipal(t *testing.T, _ *fixture, srv *boltServer, ver proto.Version) {
	a := login(t, srv.addr, ver)
	a.expect("BEGIN within the quota", beginMsg(nil), kSuccess)
	b := login(t, srv.addr, ver)
	if err := b.send(beginMsg(nil)); err != nil {
		t.Fatal(err)
	}
	if err := b.send(runMsg("CREATE (:QuotaLeak)", nil)); err != nil {
		t.Fatal(err)
	}
	if rep, err := b.recv(); err != nil || rep.kind != kFailure || rep.code != codeTxQuota {
		t.Fatalf("BEGIN past MaxOpenTxPerPrincipal: %s (%v), want FAILURE %s", rep, err, codeTxQuota)
	}
	if rep, err := b.recv(); err != nil || rep.kind != kIgnored {
		t.Fatalf("RUN pipelined behind the refused BEGIN: %s (%v), want IGNORED", rep, err)
	}
	o := dial(t, srv.addr, ver, nil)
	o.mustAuth(otherUser, otherPW)
	o.expect("another principal's BEGIN", beginMsg(nil), kSuccess)
	o.expect("ROLLBACK", &proto.Rollback{}, kSuccess)
	a.expect("COMMIT", &proto.Commit{}, kSuccess)
	b.expect("RESET", &proto.Reset{}, kSuccess)
	b.expect("BEGIN after the slot is free", beginMsg(nil), kSuccess)
	b.expect("ROLLBACK", &proto.Rollback{}, kSuccess)
}

// awaitNoTransactions waits until the server lists no open transaction.
func awaitNoTransactions(t *testing.T, srv *boltServer, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for len(srv.Transactions()) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("transactions still open after %v: %+v", within, srv.Transactions())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// pingUntilFailure sends RUN RETURN 1 and PULL every interval until a reply
// is not SUCCESS or until stop, and returns that reply (SUCCESS when none
// failed) and the time it arrived.
func (c *client) pingUntilFailure(interval time.Duration, stop time.Time) (reply, time.Time) {
	c.t.Helper()
	for time.Now().Before(stop) {
		for _, msg := range []any{runMsg("RETURN 1", nil), pullAll} {
			if rep := c.do(msg); rep.kind != kSuccess {
				return rep, time.Now()
			}
		}
		time.Sleep(interval)
	}
	return reply{kind: kSuccess}, time.Now()
}

// limitTxIdle: a silent transaction is rolled back after MaxTxIdleTime and
// its next message is told TransactionTimedOut; a transaction that keeps
// talking outlives the bound; a silent autocommit stream is closed too.
func limitTxIdle(t *testing.T, f *fixture, srv *boltServer, ver proto.Version) {
	ctx := ctxFor(t)
	c := login(t, srv.addr, ver)
	c.expect("BEGIN", beginMsg(nil), kSuccess)
	c.value("CREATE (:Idle) RETURN 1")
	awaitNoTransactions(t, srv, boundWithin)
	c.expectFailure("the first message after the idle reap", runMsg("RETURN 1", nil), codeTimedOut)
	c.expect("the next message", runMsg("RETURN 1", nil), kIgnored)
	c.expect("RESET", &proto.Reset{}, kSuccess)
	if n := f.mustCount(ctx, t, "Idle"); n != 0 {
		t.Fatalf("%d :Idle nodes after the idle reap, want 0", n)
	}

	busy := login(t, srv.addr, ver)
	busy.expect("BEGIN", beginMsg(nil), kSuccess)
	busy.value("CREATE (:Busy) RETURN 1")
	if rep, _ := busy.pingUntilFailure(timeBound/3, time.Now().Add(4*timeBound)); rep.kind != kSuccess {
		t.Fatalf("a talking transaction past MaxTxIdleTime: %s", rep)
	}
	busy.expect("COMMIT", &proto.Commit{}, kSuccess)
	if n := f.mustCount(ctx, t, "Busy"); n != 1 {
		t.Fatalf("%d :Busy nodes after the talking transaction committed, want 1", n)
	}

	s := login(t, srv.addr, ver)
	s.expect("RUN", runMsg("UNWIND range(1, 10) AS x RETURN x", nil), kSuccess)
	if rep := s.expect("PULL {n: 1}", &proto.Pull{N: 1, QID: -1}, kSuccess); rep.meta["has_more"] != true {
		t.Fatalf("PULL {n: 1} of 10 rows: %v, want has_more", rep.meta)
	}
	time.Sleep(4 * timeBound)
	s.expectFailure("PULL of a stream idle past MaxTxIdleTime", pullAll, codeTimedOut)
}

// limitConnTimeout: a silent authenticated connection is closed after
// ConnTimeout; one that keeps sending messages is not. The talking connection
// is the row's bystander.
func limitConnTimeout(t *testing.T, _ *fixture, srv *boltServer, ver proto.Version) {
	talker := login(t, srv.addr, ver)
	silent := login(t, srv.addr, ver)
	start := time.Now()
	var wg sync.WaitGroup
	var closed bool
	var cerr error
	var elapsed time.Duration
	wg.Go(func() {
		closed, cerr = silent.closedWithin(boundWithin)
		elapsed = time.Since(start)
	})
	rep, _ := talker.pingUntilFailure(timeBound/3, time.Now().Add(4*timeBound))
	wg.Wait()
	if rep.kind != kSuccess {
		t.Fatalf("a talking connection past ConnTimeout: %s", rep)
	}
	if cerr != nil || !closed {
		t.Fatalf("a silent connection was not closed within %v of ConnTimeout (err %v)", boundWithin, cerr)
	}
	if elapsed < timeBound {
		t.Fatalf("the silent connection closed after %v, before ConnTimeout %v", elapsed, timeBound)
	}
	talker.alive("the talking connection")
}

// expectTimedOut sends a slow RUN and PULL; the first non-SUCCESS reply must
// be FAILURE TransactionTimedOut, within boundWithin.
func (c *client) expectTimedOut(what string, run *proto.Run) {
	c.t.Helper()
	start := time.Now()
	for _, msg := range []any{run, pullAll} {
		rep := c.do(msg)
		if rep.kind == kSuccess {
			continue
		}
		if rep.kind != kFailure || rep.code != codeTimedOut {
			c.t.Fatalf("%s: %s, want FAILURE %s", what, rep, codeTimedOut)
		}
		if d := time.Since(start); d > boundWithin {
			c.t.Fatalf("%s: timed out after %v, the bound is %v", what, d, timeBound)
		}
		c.expect("RESET after the timeout", &proto.Reset{}, kSuccess)
		return
	}
	c.t.Fatalf("%s: the slow statement completed", what)
}

// limitMaxStatementTimeout: the cap applies to a statement with no client
// timeout and clamps a larger client timeout.
func limitMaxStatementTimeout(t *testing.T, _ *fixture, srv *boltServer, ver proto.Version) {
	c := login(t, srv.addr, ver)
	c.expectTimedOut("a slow statement with no client timeout", runMsg(slowQuery, nil))
	clamped := runMsg(slowQuery, nil)
	clamped.Extra["timeout"] = int64(10 * 60 * 1000)
	c.expectTimedOut("a slow statement with a 10-minute client timeout", clamped)
	c.alive("the session after the timeouts")
}

// limitDefaultStatementTimeout: the default bounds an autocommit statement
// whose client supplies no timeout.
func limitDefaultStatementTimeout(t *testing.T, _ *fixture, srv *boltServer, ver proto.Version) {
	c := login(t, srv.addr, ver)
	c.expectTimedOut("a slow statement with no client timeout", runMsg(slowQuery, nil))
	c.alive("the session after the timeout")
}

// limitDefaultTxTimeout: a transaction is rolled back after DefaultTxTimeout
// however busy it is, and told TransactionTimedOut; a client tx_timeout takes
// precedence.
func limitDefaultTxTimeout(t *testing.T, f *fixture, srv *boltServer, ver proto.Version) {
	ctx := ctxFor(t)
	c := login(t, srv.addr, ver)
	c.expect("BEGIN", beginMsg(nil), kSuccess)
	begun := time.Now()
	c.value("CREATE (:TxTimeout) RETURN 1")
	rep, at := c.pingUntilFailure(timeBound/6, begun.Add(boundWithin))
	if rep.kind != kFailure || rep.code != codeTimedOut {
		t.Fatalf("a busy transaction past DefaultTxTimeout: %s, want FAILURE %s", rep, codeTimedOut)
	}
	if d := at.Sub(begun); d < timeBound {
		t.Fatalf("the transaction timed out %v after BEGIN, before DefaultTxTimeout %v", d, timeBound)
	}
	c.expect("the next message", runMsg("RETURN 1", nil), kIgnored)
	c.expect("RESET", &proto.Reset{}, kSuccess)
	if n := f.mustCount(ctx, t, "TxTimeout"); n != 0 {
		t.Fatalf("%d :TxTimeout nodes after the timeout, want 0", n)
	}
	c.expect("BEGIN {tx_timeout: 60000}", beginMsg(map[string]packstream.Value{"tx_timeout": int64(60000)}), kSuccess)
	c.value("CREATE (:TxTimeout) RETURN 1")
	if rep, _ := c.pingUntilFailure(timeBound/3, time.Now().Add(4*timeBound)); rep.kind != kSuccess {
		t.Fatalf("a transaction with tx_timeout 60 s past DefaultTxTimeout: %s", rep)
	}
	c.expect("COMMIT", &proto.Commit{}, kSuccess)
	if n := f.mustCount(ctx, t, "TxTimeout"); n != 1 {
		t.Fatalf("%d :TxTimeout nodes after the commit, want 1", n)
	}
}

// stillRunning sends msgs (a slow statement and its PULL) and requires that no
// FAILURE and no completion arrive within d; it then interrupts the statement
// with RESET and drains to the RESET SUCCESS. RESET jumps the queue here: at
// most one message sits between it and the one executing (docs/bolt.md,
// Message support).
func (c *client) stillRunning(what string, d time.Duration, msgs ...any) {
	c.t.Helper()
	for _, m := range msgs {
		if err := c.send(m); err != nil {
			c.t.Fatal(err)
		}
	}
	if err := c.nc.SetReadDeadline(time.Now().Add(d)); err != nil {
		c.t.Fatal(err)
	}
	replies := 0
	for {
		b, err := c.cr.ReadMessage()
		if err != nil {
			var ne net.Error
			if !errors.As(err, &ne) || !ne.Timeout() {
				c.t.Fatalf("%s: connection ended: %v", what, err)
			}
			break
		}
		m, err := proto.DecodeResponse(packstream.NewDecoder(bytes.NewReader(b)))
		if err != nil {
			c.t.Fatal(err)
		}
		switch x := m.(type) {
		case *proto.Failure:
			c.t.Fatalf("%s: FAILURE %s %q within %v, want the statement still running", what, x.Code, x.Message, d)
		case *proto.Success:
			replies++
			if replies == len(msgs) {
				c.t.Fatalf("%s: the slow statement completed", what)
			}
		}
	}
	if err := c.send(&proto.Reset{}); err != nil {
		c.t.Fatal(err)
	}
	// The requests still unanswered draw FAILURE (interrupted) or IGNORED;
	// the RESET draws SUCCESS {} (docs/bolt.md, Message support).
	for {
		rep, err := c.recv()
		if err != nil {
			c.t.Fatalf("%s: draining after RESET: %v", what, err)
		}
		switch {
		case rep.kind == kClosed:
			c.t.Fatalf("%s: connection closed after RESET", what)
		case rep.kind == kSuccess && len(rep.meta) == 0:
			return
		}
	}
}

// slowRun is RUN slowQuery with the given extra entries.
func slowRun(extra map[string]packstream.Value) *proto.Run {
	r := runMsg(slowQuery, nil)
	for k, v := range extra {
		r.Extra[k] = v
	}
	return r
}

// TestAutocommitTxTimeoutKey checks the timeout of an autocommit RUN (rmp
// #3771). The key is tx_timeout, in milliseconds (bolt/message.adoc,
// "Request message RUN": extra::Dictionary(bookmarks, tx_timeout, ...); the
// official Go driver v6.4.0 sends it, neo4j/internal/bolt/bolt5.go toMeta);
// the key "timeout" is honoured only when tx_timeout is absent; a tx_timeout
// that is not a positive Integer within the Duration range counts as unset
// (the server default applies) and still suppresses the fallback; the value
// binds one RUN only; and inside an explicit transaction it is not used.
func TestAutocommitTxTimeoutKey(t *testing.T) {
	env := testfw.Begin(t)
	f := newFixture(t, env)
	ver := testfw.Pick(env.Rand(), modernVersions())
	env.AddNote(fmt.Sprintf("bolt=%d.%d", ver.Major, ver.Minor))
	ms := int64(timeBound / time.Millisecond)
	long := int64(10 * 60 * 1000)
	// runFor stays below boundWithin and far above timeBound, so a statement
	// bounded by timeBound would have failed long before.
	const runFor = 1500 * time.Millisecond
	unbounded := startServer(t, f.eng, &server.Options{})
	defaulted := startServer(t, f.eng, &server.Options{DefaultStatementTimeout: timeBound})
	rows := []struct {
		name  string
		srv   *boltServer
		extra map[string]packstream.Value
		bound bool // the statement must time out at timeBound
	}{
		{"tx_timeout", unbounded, map[string]packstream.Value{"tx_timeout": ms}, true},
		{"tx_timeout over timeout", unbounded, map[string]packstream.Value{"tx_timeout": ms, "timeout": long}, true},
		{"timeout fallback", unbounded, map[string]packstream.Value{"timeout": ms}, true},
		{"unusable tx_timeout suppresses the fallback", unbounded, map[string]packstream.Value{"tx_timeout": "300", "timeout": ms}, false},
		{"overflowing tx_timeout leaves the default", defaulted, map[string]packstream.Value{"tx_timeout": int64(math.MaxInt64)}, true},
		{"wrapping tx_timeout leaves the default", defaulted, map[string]packstream.Value{"tx_timeout": int64(1 << 62)}, true},
		{"negative tx_timeout leaves the default", defaulted, map[string]packstream.Value{"tx_timeout": int64(-1)}, true},
		{"no timeout, no default", unbounded, nil, false},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			c := login(t, row.srv.addr, ver)
			if row.bound {
				c.expectTimedOut(row.name, slowRun(row.extra))
			} else {
				c.stillRunning(row.name, runFor, slowRun(row.extra), pullAll)
			}
			c.alive("the session after the statement")
		})
	}
	t.Run("binds one RUN only", func(t *testing.T) {
		c := login(t, unbounded.addr, ver)
		// Both keys: a timeout must not stick to the connection.
		c.expectTimedOut("RUN with timeout", slowRun(map[string]packstream.Value{"timeout": ms}))
		c.stillRunning("the next RUN, without a timeout", runFor, slowRun(nil), pullAll)
		c.expectTimedOut("RUN with tx_timeout", slowRun(map[string]packstream.Value{"tx_timeout": ms}))
		c.stillRunning("the next RUN, without a timeout", runFor, slowRun(nil), pullAll)
	})
	t.Run("not used inside a transaction", func(t *testing.T) {
		c := login(t, unbounded.addr, ver)
		c.expect("BEGIN", beginMsg(nil), kSuccess)
		c.stillRunning("RUN with tx_timeout inside BEGIN", runFor, slowRun(map[string]packstream.Value{"tx_timeout": ms}), pullAll)
		c.alive("the session after RESET")
	})
}

// nestedList returns depth nested single-element lists around 1.
func nestedList(depth int) packstream.Value {
	var v packstream.Value = int64(1)
	for range depth {
		v = []packstream.Value{v}
	}
	return v
}

// nestedRunBytes is RUN "RETURN 1" {p: <depth nested lists>} {} as raw
// PackStream, deeper than the client's encoder will write.
func nestedRunBytes(depth int) []byte {
	b := []byte{0xB3, proto.TagRun, 0x88}
	b = append(b, "RETURN 1"...)
	b = append(b, 0xA1, 0x81, 'p')
	for range depth {
		b = append(b, 0x91)
	}
	return append(b, 0x01, 0xA0)
}

// capOutcome is how the server answered one decode-cap vector.
type capOutcome struct {
	code   string // FAILURE code, "" when there was none
	text   string // FAILURE message
	closed bool   // the connection ended
	after  string // the reply kind of RUN RETURN 1 that follows, "" when closed
}

// TestDecodeCapsAnswerDistinctly drives the four caps of the inbound path
// against one server — the per-message MaxMessageBytes, the engine-wide
// MaxInboundDecodeBytes pool, the PackStream nesting cap (128 levels) and the
// parameter bind-depth cap (32 levels) — and requires each documented
// outcome, all four distinct: the texts tell them apart. The message for the pool
// does not fit an empty one, so it is not retryable either (rmp #4152). Every one leaves the session FAILED (rmp #2487, absorbed by rmp
// #3675; rmp #4051).
func TestDecodeCapsAnswerDistinctly(t *testing.T) {
	env := testfw.Begin(t)
	f := newFixture(t, env)
	ver := testfw.Pick(env.Rand(), modernVersions())
	env.AddNote(fmt.Sprintf("bolt=%d.%d", ver.Major, ver.Minor))
	srv := startServer(t, f.eng, &server.Options{MaxMessageBytes: 64 << 10, MaxInboundDecodeBytes: 128 << 10})
	by := login(t, srv.addr, ver)
	vectors := []struct {
		name string
		msg  any
		want capOutcome
	}{
		{"MaxMessageBytes", runMsg("RETURN size($s) AS n", bigString(80<<10)), capOutcome{code: codeInvalid, text: "message exceeds the limit of 65536 bytes", after: kIgnored}},
		{"MaxInboundDecodeBytes", runMsg("RETURN size($l) AS n", intList(5000)), capOutcome{code: codeInvalid, text: "message too large for the inbound memory of the server: it needs at least 255628 bytes, and one connection can hold 81920 (MaxInboundDecodeBytes)", after: kIgnored}},
		{"PackStream nesting", nestedRunBytes(140), capOutcome{code: codeInvalid, text: "malformed Bolt message", after: kIgnored}},
		{"parameter bind depth", runMsg("RETURN $p AS p", map[string]packstream.Value{"p": nestedList(33)}), capOutcome{code: codeArgument, text: "cypher: ArgumentError.ParameterNestedTooDeep: parameter \"p\" is nested deeper than the supported limit of 32 levels", after: kIgnored}},
	}
	seen := map[capOutcome]string{}
	for _, v := range vectors {
		c := login(t, srv.addr, ver)
		rep := c.do(v.msg)
		var got capOutcome
		switch rep.kind {
		case kClosed:
			got.closed = true
		case kFailure:
			got.code, got.text = rep.code, rep.message
			if after := c.do(runMsg("RETURN 1", nil)); after.kind == kClosed {
				got.closed = true
			} else {
				got.after = after.kind
			}
		default:
			t.Fatalf("%s: %s, want a refusal", v.name, rep)
		}
		if got != v.want {
			t.Errorf("%s: outcome %+v, want %+v", v.name, got, v.want)
		}
		if prev, dup := seen[got]; dup {
			t.Errorf("%s answers like %s (%+v): the caps must stay distinguishable", v.name, prev, got)
		}
		seen[got] = v.name
	}
	by.alive("bystander after the four caps")
}
