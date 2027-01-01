package boltserver

// Random session scripts checked against a reference model of the Bolt 5.1+
// server state table (bolt/server-state.adoc; the table of
// internal/testfw/battery/boltwire) and against direct engine results.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// mState is a state of the Bolt 5.1+ server state table.
type mState int

const (
	stNegotiation mState = iota
	stAuthentication
	stReady
	stStreaming
	stTxReady
	stTxStreaming
	stFailed
	stDefunct
)

func (s mState) String() string {
	return [...]string{"NEGOTIATION", "AUTHENTICATION", "READY", "STREAMING", "TX_READY", "TX_STREAMING", "FAILED", "DEFUNCT"}[s]
}

// legalIn lists, per state, the requests the Bolt 5.1+ table defines there
// (GOODBYE, legal everywhere, is not listed).
var legalIn = map[mState][]string{
	stNegotiation:    {"HELLO"},
	stAuthentication: {"LOGON"},
	stReady:          {"RUN", "BEGIN", "LOGOFF", "ROUTE", "TELEMETRY", "RESET"},
	stStreaming:      {"PULL", "DISCARD", "RESET"},
	stTxReady:        {"RUN", "COMMIT", "ROLLBACK", "RESET"},
	stTxStreaming:    {"RUN", "PULL", "DISCARD", "RESET"},
	stFailed:         {"RUN", "PULL", "DISCARD", "BEGIN", "COMMIT", "ROLLBACK", "ROUTE", "TELEMETRY", "RESET"},
}

var requestNames = []string{"HELLO", "LOGON", "LOGOFF", "RUN", "PULL", "DISCARD", "BEGIN", "COMMIT", "ROLLBACK", "ROUTE", "RESET", "TELEMETRY"}

// ignoredInFailed are the requests FAILED answers with IGNORED.
var ignoredInFailed = []string{"RUN", "PULL", "DISCARD", "BEGIN", "COMMIT", "ROLLBACK", "ROUTE", "TELEMETRY"}

// fixedQuery is a read statement over the immutable :P/:R data with the
// columns and rows the engine returns when it runs the statement directly.
type fixedQuery struct {
	q      string
	params map[string]packstream.Value
	cols   []string
	rows   []string
}

// fixedQueries runs every fixed read statement directly on the engine.
func (f *fixture) fixedQueries(ctx context.Context, t testing.TB) []fixedQuery {
	t.Helper()
	type spec struct {
		q     string
		name  string
		vals  []int64
		param bool
	}
	specs := []spec{
		{q: "MATCH (p:P) RETURN p.id AS id ORDER BY id"},
		{q: "MATCH (p:P) WHERE p.g = $v RETURN p.id AS id ORDER BY id", name: "v", vals: []int64{0, 1, 4, 9}, param: true},
		{q: "MATCH (p:P) RETURN p.g AS g, count(*) AS c ORDER BY g"},
		{q: "UNWIND range(1, $v) AS x RETURN x, x * x AS sq", name: "v", vals: []int64{0, 1, 7, 30}, param: true},
		{q: "MATCH (a:P)-[:R]->(b:P) RETURN a.id AS a, b.id AS b ORDER BY a, b"},
		{q: "MATCH (p:P) WITH p ORDER BY p.id RETURN collect(p.id) AS ids, 'n' + toString(count(p)) AS s, 0.5 * count(p) AS h"},
	}
	var out []fixedQuery
	for _, s := range specs {
		vals := s.vals
		if !s.param {
			vals = []int64{0}
		}
		for _, v := range vals {
			fq := fixedQuery{q: s.q, params: map[string]packstream.Value{}}
			var ep map[string]expr.Value
			if s.param {
				fq.params[s.name] = v
				ep = map[string]expr.Value{s.name: expr.IntegerValue(v)}
			}
			cols, rows, err := f.query(ctx, s.q, ep)
			if err != nil {
				t.Fatal(err)
			}
			fq.cols, fq.rows = cols, rows
			out = append(out, fq)
		}
	}
	return out
}

// Statements of a script besides the fixed reads. %s is the script's own
// label.
const (
	countQuery    = "MATCH (w:%s) RETURN count(w) AS c"
	writeQuery    = "UNWIND range(1, $k) AS i CREATE (:%s) RETURN count(*) AS c"
	badQuery      = "THIS IS NOT CYPHER"
	pullFailQuery = "UNWIND [1, 1, 0] AS x RETURN 1 / x AS y"
)

// mStream is one open result stream of the model.
type mStream struct {
	qid     int64
	rows    []string // canonical rows still to stream
	failing bool     // the statement fails once its good rows are consumed
	created int      // nodes the statement created (its terminal stats)
}

// model is the reference state of one script: the session state machine and
// the script's committed and pending writes.
type model struct {
	state     mState
	committed int // :label nodes committed
	pending   int // :label nodes written by the open transaction
	readOnly  bool
	nextQID   int64
	streams   []*mStream // open streams, in RUN order
}

// openTx reports whether an explicit transaction is open.
func (m *model) openTx() bool { return m.state == stTxReady || m.state == stTxStreaming }

// fail enters FAILED; an open transaction is rolled back.
func (m *model) fail() {
	m.state, m.pending, m.streams = stFailed, 0, nil
}

// defunct ends the connection; an open transaction is rolled back.
func (m *model) defunct() {
	m.state, m.pending, m.streams = stDefunct, 0, nil
}

// reset returns to READY; an open transaction is rolled back.
func (m *model) reset() {
	m.state, m.pending, m.streams = stReady, 0, nil
}

// scriptEnv is what every script of one test shares.
type scriptEnv struct {
	addr  string
	f     *fixture
	fixed []fixedQuery
	// direct enables the per-step comparison of the committed count with a
	// count read directly from the engine. It is off when other scripts run
	// concurrently: docs/bolt.md promises nothing across connections beyond
	// snapshot isolation, so another connection's in-flight commit may delay
	// the visibility of an acknowledged one.
	direct bool
}

// runner plays one script.
type runner struct {
	se    *scriptEnv
	r     *rand.Rand
	label string
	m     model
	c     *boltConn
	log   []string
}

// scriptResult is the transcript of a script and the first violation.
type scriptResult struct {
	lines []string
	err   string
}

func equalResults(a, b scriptResult) bool {
	return a.err == b.err && slices.Equal(a.lines, b.lines)
}

// runScript plays steps random steps on the label's own nodes and returns the
// transcript. The script opens a new connection whenever the previous one
// ended.
func runScript(ctx context.Context, se *scriptEnv, r *rand.Rand, label string, steps int) scriptResult {
	ru := &runner{se: se, r: r, label: label, m: model{state: stDefunct}}
	err := ru.play(ctx, steps)
	if ru.c != nil {
		ru.c.close()
	}
	res := scriptResult{lines: ru.log}
	if err != nil {
		res.err = fmt.Sprintf("step %d: %v\ntranscript tail:\n%s", len(ru.log), err, strings.Join(ru.log[max(0, len(ru.log)-12):], "\n"))
	}
	return res
}

func (ru *runner) play(ctx context.Context, steps int) error {
	for range steps {
		if ru.m.state == stDefunct {
			if ru.c != nil {
				ru.c.close()
			}
			ver := testfw.Pick(ru.r, modernVersions())
			c, err := dialBolt(ru.se.addr, ver, nil)
			if err != nil {
				return err
			}
			ru.c = c
			ru.m.state = stNegotiation
			ru.logf("connect bolt %d.%d", ver.Major, ver.Minor)
		}
		if err := ru.step(); err != nil {
			return err
		}
		if err := ru.checkDirect(ctx); err != nil {
			return err
		}
	}
	if ru.m.state != stDefunct {
		if err := ru.goodbye(); err != nil {
			return err
		}
	}
	return ru.checkDirect(ctx)
}

func (ru *runner) logf(format string, args ...any) {
	ru.log = append(ru.log, fmt.Sprintf(format, args...))
}

// checkDirect compares the committed count with the engine's.
func (ru *runner) checkDirect(ctx context.Context) error {
	if !ru.se.direct {
		return nil
	}
	n, err := ru.se.f.count(ctx, ru.label)
	if err != nil {
		return err
	}
	if n != ru.m.committed {
		return fmt.Errorf("the engine holds %d :%s nodes, the model %d committed (state %s, %d pending)", n, ru.label, ru.m.committed, ru.m.state, ru.m.pending)
	}
	return nil
}

// weighted picks one of opts by weight; a zero weight disables an option.
func weighted(r *rand.Rand, opts []string, weights []int) string {
	total := 0
	for _, w := range weights {
		total += w
	}
	n := r.IntN(total)
	for i, w := range weights {
		if n < w {
			return opts[i]
		}
		n -= w
	}
	return opts[len(opts)-1]
}

// step draws and plays one operation.
func (ru *runner) step() error {
	r := ru.r
	// Operations that end the connection are rare, so a connection lives long
	// enough to build transactions.
	switch x := r.IntN(200); {
	case x < 4:
		return ru.illegal()
	case x < 8:
		return ru.malformed()
	case x < 9:
		return ru.goodbye()
	}
	telemetry := 0
	if versionAtLeast(ru.c.ver, v54) {
		telemetry = 3
	}
	switch ru.m.state {
	case stNegotiation:
		return ru.hello()
	case stAuthentication:
		return ru.logon(r.IntN(20) != 0)
	case stReady:
		switch weighted(r, []string{"read", "count", "write", "bad", "pullfail", "begin", "logoff", "route", "telemetry", "reset"},
			[]int{30, 8, 14, 4, 4, 20, 3, 4, telemetry, 4}) {
		case "read":
			return ru.runRead()
		case "count":
			return ru.runCount()
		case "write":
			return ru.write()
		case "bad":
			return ru.runBad()
		case "pullfail":
			return ru.runPullFail()
		case "begin":
			return ru.begin()
		case "logoff":
			return ru.logoff()
		case "route":
			return ru.route()
		case "telemetry":
			return ru.telemetry()
		default:
			return ru.reset()
		}
	case stStreaming, stTxStreaming:
		if ru.m.state == stTxStreaming {
			switch weighted(r, []string{"consume", "run", "badqid", "reset"}, []int{75, 18, 1, 2}) {
			case "run":
				return ru.txRun()
			case "badqid":
				return ru.badQID()
			case "reset":
				return ru.reset()
			}
			return ru.consume()
		}
		if r.IntN(8) == 0 {
			return ru.reset()
		}
		return ru.consume()
	case stTxReady:
		// A transaction with nothing pending rarely ends, so most COMMITs and
		// ROLLBACKs carry writes.
		end := 16
		if ru.m.pending == 0 {
			end = 4
		}
		switch weighted(r, []string{"run", "commit", "rollback", "reset"}, []int{60, end, end, 4}) {
		case "run":
			return ru.txRun()
		case "commit":
			return ru.commit()
		case "rollback":
			return ru.rollback()
		default:
			return ru.reset()
		}
	case stFailed:
		if r.IntN(5) < 2 {
			return ru.reset()
		}
		return ru.ignored()
	}
	return fmt.Errorf("no operation for state %s", ru.m.state)
}

// request builds a request of the given name valid in form (not necessarily
// in the current state).
func (ru *runner) request(name string) any {
	switch name {
	case "HELLO":
		return helloFor(ru.c.ver, nil)
	case "LOGON":
		return &proto.Logon{Auth: authMap(principal, credentials)}
	case "LOGOFF":
		return &proto.Logoff{}
	case "RUN":
		return runMsg("RETURN 1 AS one", nil)
	case "PULL":
		return pullAll
	case "DISCARD":
		return discardAll
	case "BEGIN":
		return beginMsg(nil)
	case "COMMIT":
		return &proto.Commit{}
	case "ROLLBACK":
		return &proto.Rollback{}
	case "ROUTE":
		return &proto.Route{Routing: map[string]packstream.Value{"address": ru.se.addr}}
	case "RESET":
		return &proto.Reset{}
	case "TELEMETRY":
		return telemetryMsg
	}
	panic("unknown request " + name)
}

// illegal sends a request the table does not define in the current state:
// a protocol error, answered with FAILURE (or the connection already closed)
// and DEFUNCT.
func (ru *runner) illegal() error {
	var names []string
	for _, n := range requestNames {
		if n == "TELEMETRY" && !versionAtLeast(ru.c.ver, v54) {
			continue
		}
		if !slices.Contains(legalIn[ru.m.state], n) {
			names = append(names, n)
		}
	}
	name := testfw.Pick(ru.r, names)
	rep, err := ru.c.roundTrip(ru.request(name))
	if err != nil {
		return err
	}
	// FAILURE and an already closed connection are equivalent here, so the
	// transcript records neither.
	ru.logf("%s in %s (illegal) -> refused", name, ru.m.state)
	if rep.kind != kClosed && (rep.kind != kFailure || rep.code != codeInvalid) {
		return fmt.Errorf("illegal %s in %s: %s, want FAILURE %s or a closed connection", name, ru.m.state, rep, codeInvalid)
	}
	return ru.expectClosed("illegal " + name)
}

func (ru *runner) expectClosed(what string) error {
	closed, err := ru.c.closedWithin(5 * time.Second)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if !closed {
		return fmt.Errorf("%s: the connection stays open, want DEFUNCT", what)
	}
	ru.m.defunct()
	return nil
}

// malformed sends a structure with an unknown tag: docs/bolt.md, a message
// refused before it is a request answers FAILURE. After the login it enters
// FAILED, where a further one is IGNORED (rmp #4051); before, it ends the
// connection (rmp #4129).
func (ru *runner) malformed() error {
	rep, err := ru.c.roundTrip(malformedMsg)
	if err != nil {
		return err
	}
	ru.logf("malformed in %s -> %s", ru.m.state, rep.kind)
	if ru.m.state == stFailed {
		if rep.kind != kIgnored {
			return fmt.Errorf("malformed message in %s: %s, want IGNORED", ru.m.state, rep)
		}
		return nil
	}
	if rep.kind != kFailure || rep.code != codeInvalid {
		return fmt.Errorf("malformed message in %s: %s, want FAILURE %s", ru.m.state, rep, codeInvalid)
	}
	if ru.m.state == stNegotiation || ru.m.state == stAuthentication {
		return ru.expectClosed("malformed message before the login")
	}
	ru.m.fail()
	return nil
}

// goodbye sends GOODBYE: no response, the connection ends.
func (ru *runner) goodbye() error {
	if err := ru.c.send(&proto.Goodbye{}); err != nil {
		return err
	}
	ru.logf("GOODBYE in %s", ru.m.state)
	return ru.expectClosed("GOODBYE")
}

func (ru *runner) hello() error {
	rep, err := ru.c.roundTrip(helloFor(ru.c.ver, nil))
	if err != nil {
		return err
	}
	ru.logf("HELLO -> %s", rep.kind)
	if rep.kind != kSuccess {
		return fmt.Errorf("HELLO: %s, want SUCCESS", rep)
	}
	ru.m.state = stAuthentication
	return nil
}

func (ru *runner) logon(good bool) error {
	pass := credentials
	if !good {
		pass = "wrong"
	}
	rep, err := ru.c.roundTrip(&proto.Logon{Auth: authMap(principal, pass)})
	if err != nil {
		return err
	}
	ru.logf("LOGON good=%v -> %s", good, rep.kind)
	if good {
		if rep.kind != kSuccess {
			return fmt.Errorf("LOGON: %s, want SUCCESS", rep)
		}
		ru.m.state = stReady
		return nil
	}
	if rep.kind != kFailure || rep.code != codeUnauthorized || rep.message != authFailedMessage {
		return fmt.Errorf("LOGON with a wrong password: %s, want FAILURE %s %q", rep, codeUnauthorized, authFailedMessage)
	}
	return ru.expectClosed("failed LOGON")
}

func (ru *runner) logoff() error {
	rep, err := ru.c.roundTrip(&proto.Logoff{})
	if err != nil {
		return err
	}
	ru.logf("LOGOFF -> %s", rep.kind)
	if rep.kind != kSuccess {
		return fmt.Errorf("LOGOFF in READY: %s, want SUCCESS", rep)
	}
	ru.m.state = stAuthentication
	return nil
}

func (ru *runner) route() error {
	rep, err := ru.c.roundTrip(ru.request("ROUTE"))
	if err != nil {
		return err
	}
	ru.logf("ROUTE -> %s", rep.kind)
	if rep.kind != kSuccess {
		return fmt.Errorf("ROUTE in READY: %s, want SUCCESS", rep)
	}
	return checkRoutingTable(rep.meta, ru.se.addr)
}

func (ru *runner) telemetry() error {
	rep, err := ru.c.roundTrip(telemetryMsg)
	if err != nil {
		return err
	}
	ru.logf("TELEMETRY -> %s", rep.kind)
	if rep.kind != kSuccess {
		return fmt.Errorf("TELEMETRY in READY: %s, want SUCCESS", rep)
	}
	return nil
}

func (ru *runner) reset() error {
	rep, err := ru.c.roundTrip(&proto.Reset{})
	if err != nil {
		return err
	}
	ru.logf("RESET in %s -> %s", ru.m.state, rep.kind)
	if rep.kind != kSuccess {
		return fmt.Errorf("RESET in %s: %s, want SUCCESS", ru.m.state, rep)
	}
	ru.m.reset()
	return nil
}

// ignored sends a request FAILED answers with IGNORED.
func (ru *runner) ignored() error {
	names := ignoredInFailed
	if !versionAtLeast(ru.c.ver, v54) {
		names = names[:len(names)-1]
	}
	name := testfw.Pick(ru.r, names)
	rep, err := ru.c.roundTrip(ru.request(name))
	if err != nil {
		return err
	}
	ru.logf("%s in FAILED -> %s", name, rep.kind)
	if rep.kind != kIgnored {
		return fmt.Errorf("%s in FAILED: %s, want IGNORED", name, rep)
	}
	return nil
}

// checkRun checks the SUCCESS of a RUN: the fields, the qid inside a
// transaction (absent in autocommit) and the db name (docs/bolt.md, Protocol
// conformance notes).
func (ru *runner) checkRun(rep *reply, cols []string, qid int64) error {
	if rep.kind != kSuccess {
		return fmt.Errorf("RUN: %s, want SUCCESS", rep)
	}
	fields, _ := rep.meta["fields"].([]packstream.Value)
	got := make([]string, len(fields))
	for i, f := range fields {
		got[i], _ = f.(string)
	}
	// nil cols: the statement fails, so its columns are not compared.
	if cols != nil && !slices.Equal(got, cols) {
		return fmt.Errorf("RUN fields %v, the engine's columns %v", got, cols)
	}
	if q, ok := rep.meta["qid"]; ru.m.openTx() && q != qid || !ru.m.openTx() && ok {
		return fmt.Errorf("RUN qid %v (present %v), want %d inside a transaction and none in autocommit", q, ok, qid)
	}
	if db := rep.meta["db"]; db != "neo4j" {
		return fmt.Errorf("RUN db %v, want neo4j", db)
	}
	return nil
}

// openStream records a successful RUN.
func (ru *runner) openStream(rows []string, failing bool, created int) {
	s := &mStream{rows: rows, failing: failing, created: created}
	if ru.m.openTx() {
		s.qid = ru.m.nextQID
		ru.m.nextQID++
		ru.m.state = stTxStreaming
	} else {
		ru.m.state = stStreaming
	}
	ru.m.streams = append(ru.m.streams, s)
}

// runStatement sends a RUN and checks it against want: success opens a stream
// of rows; failure enters FAILED with code.
func (ru *runner) runStatement(desc, q string, params map[string]packstream.Value, cols, rows []string, created int, failCode string) error {
	rep, err := ru.c.roundTrip(runMsg(q, params))
	if err != nil {
		return err
	}
	ru.logf("RUN %s in %s -> %s", desc, ru.m.state, rep)
	if failCode != "" {
		if rep.kind != kFailure || rep.code != failCode {
			return fmt.Errorf("RUN %s: %s, want FAILURE %s", desc, rep, failCode)
		}
		ru.m.fail()
		return nil
	}
	if err := ru.checkRun(&rep, cols, ru.m.nextQID); err != nil {
		return fmt.Errorf("RUN %s: %w", desc, err)
	}
	ru.openStream(rows, false, created)
	return nil
}

func (ru *runner) runRead() error {
	fq := testfw.Pick(ru.r, ru.se.fixed)
	return ru.runStatement(fmt.Sprintf("%q %v", fq.q, fq.params), fq.q, fq.params, fq.cols, fq.rows, 0, "")
}

func (ru *runner) runCount() error {
	n := ru.m.committed + ru.m.pending
	return ru.runStatement("count", fmt.Sprintf(countQuery, ru.label), nil, []string{"c"}, []string{fmt.Sprintf("(i:%d)", n)}, 0, "")
}

func (ru *runner) runBad() error {
	return ru.runStatement("bad", badQuery, nil, nil, nil, 0, codeSyntax)
}

// runPullFail runs a statement that fails on its third row. The RUN succeeds
// and a PULL fails after at most the two good rows: in autocommit a reading
// statement is streamed (docs/bolt.md, Streamed results); inside a
// transaction the runtime error is reported through the cursor too (bolt/
// server Tx.Run), after the rows produced before it. Inside a transaction the
// RUN's fields are not compared: an error result may carry none.
func (ru *runner) runPullFail() error {
	rep, err := ru.c.roundTrip(runMsg(pullFailQuery, nil))
	if err != nil {
		return err
	}
	ru.logf("RUN pullfail in %s -> %s", ru.m.state, rep)
	cols := []string{"y"}
	if ru.m.openTx() {
		cols = nil
	}
	if err := ru.checkRun(&rep, cols, ru.m.nextQID); err != nil {
		return fmt.Errorf("RUN pullfail: %w", err)
	}
	ru.openStream([]string{"(i:1)", "(i:1)"}, true, 0)
	return nil
}

// write runs a writing statement. In autocommit it is RUN followed by PULL or
// DISCARD of everything, after which the write is committed; inside a
// transaction it is one RUN whose write is pending until COMMIT.
func (ru *runner) write() error {
	k := int64(1 + ru.r.IntN(3))
	q := fmt.Sprintf(writeQuery, ru.label)
	params := map[string]packstream.Value{"k": k}
	if ru.m.openTx() {
		if ru.m.readOnly {
			return ru.runStatement("write", q, params, nil, nil, 0, codeAccessMode)
		}
		if err := ru.runStatement("write", q, params, []string{"c"}, []string{fmt.Sprintf("(i:%d)", k)}, int(k), ""); err != nil {
			return err
		}
		if ru.m.state != stFailed {
			ru.m.pending += int(k)
		}
		return nil
	}
	if err := ru.runStatement("write", q, params, []string{"c"}, []string{fmt.Sprintf("(i:%d)", k)}, int(k), ""); err != nil {
		return err
	}
	if err := ru.consumeStream(ru.m.streams[0], -1, -1, ru.r.IntN(3) == 0); err != nil {
		return err
	}
	ru.m.committed += int(k)
	return nil
}

func (ru *runner) txRun() error {
	write := 45
	if ru.m.readOnly {
		write = 2 // refused in a read transaction, which it then fails
	}
	switch weighted(ru.r, []string{"read", "count", "write", "bad", "pullfail"}, []int{30, 20, write, 2, 2}) {
	case "read":
		return ru.runRead()
	case "count":
		return ru.runCount()
	case "write":
		return ru.write()
	case "bad":
		return ru.runBad()
	default:
		return ru.runPullFail()
	}
}

func (ru *runner) begin() error {
	extra := map[string]packstream.Value{}
	desc := "plain"
	readOnly := false
	switch ru.r.IntN(20) {
	case 0, 1, 2:
		extra["mode"], desc, readOnly = "r", "read", true
	case 3:
		// docs/bolt.md: the server is single-host, so incoming bookmarks are
		// logged and otherwise ignored.
		extra["bookmarks"], desc = []packstream.Value{"FB:not-a-bookmark"}, "bookmark"
	case 4:
		extra["mode"], desc = "x", "badmode"
	}
	rep, err := ru.c.roundTrip(beginMsg(extra))
	if err != nil {
		return err
	}
	ru.logf("BEGIN %s -> %s", desc, rep.kind)
	if desc == "badmode" {
		if rep.kind != kFailure {
			return fmt.Errorf("BEGIN {mode: x}: %s, want FAILURE", rep)
		}
		ru.m.fail()
		return nil
	}
	if rep.kind != kSuccess {
		return fmt.Errorf("BEGIN %s: %s, want SUCCESS", desc, rep)
	}
	ru.m.state, ru.m.readOnly, ru.m.nextQID, ru.m.pending = stTxReady, readOnly, 0, 0
	return nil
}

// endTx sends COMMIT or ROLLBACK in TX_READY.
func (ru *runner) endTx(commit bool) error {
	var msg any = &proto.Rollback{}
	name := "ROLLBACK"
	if commit {
		msg, name = &proto.Commit{}, "COMMIT"
	}
	rep, err := ru.c.roundTrip(msg)
	if err != nil {
		return err
	}
	ru.logf("%s pending=%d -> %s", name, ru.m.pending, rep.kind)
	if rep.kind != kSuccess {
		return fmt.Errorf("%s in TX_READY: %s, want SUCCESS", name, rep)
	}
	if bm, _ := rep.meta["bookmark"].(string); commit && bm == "" {
		return fmt.Errorf("COMMIT SUCCESS %v carries no bookmark", rep.meta)
	}
	if commit {
		ru.m.committed += ru.m.pending
	}
	ru.m.reset()
	return nil
}

func (ru *runner) commit() error   { return ru.endTx(true) }
func (ru *runner) rollback() error { return ru.endTx(false) }

// consume pulls or discards from an open stream.
func (ru *runner) consume() error {
	// Mostly everything, so streams of 40 rows do not monopolise a script.
	n := testfw.Pick(ru.r, []int64{1, 2, 5, -1, -1, -1})
	discard := ru.r.IntN(4) == 0
	open := ru.m.streams
	s := open[len(open)-1]
	qid := int64(-1)
	if ru.m.state == stTxStreaming {
		// qid -1 addresses the latest statement; it is used only while that
		// statement's stream is open (it is the last one opened, and the last
		// open one). Otherwise a random open stream is named.
		latest := s.qid == ru.m.nextQID-1
		if !latest || ru.r.IntN(2) == 0 {
			s = testfw.Pick(ru.r, open)
			qid = s.qid
		}
	}
	return ru.consumeStream(s, n, qid, discard)
}

// consumeStream sends PULL or DISCARD {n, qid} for s and checks the records,
// has_more and the terminal metadata against the model.
func (ru *runner) consumeStream(s *mStream, n, qid int64, discard bool) error {
	var msg any = &proto.Pull{N: n, QID: qid}
	name := "PULL"
	if discard {
		msg, name = &proto.Discard{N: n, QID: qid}, "DISCARD"
	}
	rep, err := ru.c.roundTrip(msg)
	if err != nil {
		return err
	}
	take := len(s.rows)
	if n >= 0 {
		take = min(int(n), take)
	}
	got := make([]string, len(rep.records))
	for i, rec := range rep.records {
		got[i] = canonRecord(rec)
	}
	more, _ := rep.meta["has_more"].(bool)
	ru.logf("%s n=%d qid=%d in %s -> %s records=%v has_more=%v", name, n, qid, ru.m.state, rep, got, more)
	if discard && len(got) != 0 {
		return fmt.Errorf("DISCARD streamed %d records", len(got))
	}
	if s.failing {
		switch rep.kind {
		case kFailure:
			if rep.code != codeArithmetic || !slices.Equal(got, s.rows[:min(len(got), take)]) || len(got) > take {
				return fmt.Errorf("%s of a failing stream: %s with records %v, want FAILURE %s after a prefix of %v", name, rep, got, codeArithmetic, s.rows[:take])
			}
			ru.m.fail()
			return nil
		case kSuccess:
			// A DISCARD that covers the remaining good rows may close the
			// stream without evaluating the failing row.
			if discard && !more && (n < 0 || int(n) >= len(s.rows)) {
				return ru.finishStream(s, rep.meta)
			}
			if !more || !discard && !slices.Equal(got, s.rows[:take]) {
				return fmt.Errorf("%s of a failing stream: SUCCESS records %v has_more %v, want records %v and has_more true", name, got, more, s.rows[:take])
			}
			s.rows = s.rows[take:]
			return nil
		default:
			return fmt.Errorf("%s of a failing stream: %s", name, rep)
		}
	}
	if rep.kind != kSuccess {
		return fmt.Errorf("%s n=%d qid=%d: %s, want SUCCESS", name, n, qid, rep)
	}
	if !discard && !slices.Equal(got, s.rows[:take]) {
		return fmt.Errorf("%s n=%d: records %v, the engine's rows %v", name, n, got, s.rows[:take])
	}
	s.rows = s.rows[take:]
	if wantMore := len(s.rows) > 0; more != wantMore {
		return fmt.Errorf("%s n=%d: has_more %v with %d rows left", name, n, more, len(s.rows))
	}
	if more {
		return nil
	}
	return ru.finishStream(s, rep.meta)
}

// finishStream checks the terminal SUCCESS of s and closes it in the model.
func (ru *runner) finishStream(s *mStream, meta map[string]packstream.Value) error {
	bm, hasBM := meta["bookmark"]
	if ru.m.openTx() && hasBM {
		return fmt.Errorf("terminal SUCCESS inside a transaction carries bookmark %v; it belongs on the COMMIT", bm)
	}
	if b, _ := bm.(string); !ru.m.openTx() && b == "" {
		return fmt.Errorf("terminal autocommit SUCCESS %v carries no bookmark", meta)
	}
	if s.created > 0 {
		stats, _ := meta["stats"].(map[string]packstream.Value)
		if stats["nodes-created"] != int64(s.created) {
			return fmt.Errorf("terminal SUCCESS stats %v, want nodes-created %d", meta["stats"], s.created)
		}
	}
	i := slices.Index(ru.m.streams, s)
	ru.m.streams = slices.Delete(ru.m.streams, i, i+1)
	if len(ru.m.streams) > 0 {
		return nil
	}
	if ru.m.openTx() {
		ru.m.state = stTxReady
	} else {
		ru.m.state = stReady
	}
	return nil
}

// badQID pulls a qid no stream carries: FAILURE Request.Invalid and FAILED
// (docs/bolt.md, Protocol conformance notes, qid).
func (ru *runner) badQID() error {
	rep, err := ru.c.roundTrip(&proto.Pull{N: -1, QID: 1000})
	if err != nil {
		return err
	}
	ru.logf("PULL qid=1000 -> %s", rep)
	if rep.kind != kFailure || rep.code != codeInvalid {
		return fmt.Errorf("PULL of an unknown qid: %s, want FAILURE %s", rep, codeInvalid)
	}
	ru.m.fail()
	return nil
}

// checkRoutingTable checks a ROUTE SUCCESS against docs/bolt.md, Routing: a
// single-host table pointing WRITE, READ and ROUTE at the server's listener
// address, with a TTL of 300 seconds.
func checkRoutingTable(meta map[string]packstream.Value, addr string) error {
	rt, ok := meta["rt"].(map[string]packstream.Value)
	if !ok {
		return fmt.Errorf("ROUTE SUCCESS %v has no rt map", meta)
	}
	if rt["ttl"] != int64(300) {
		return fmt.Errorf("rt.ttl %v, want 300", rt["ttl"])
	}
	if rt["db"] != "neo4j" {
		return fmt.Errorf("rt.db %v, want neo4j", rt["db"])
	}
	servers, _ := rt["servers"].([]packstream.Value)
	roles := map[string]bool{}
	for _, s := range servers {
		m, _ := s.(map[string]packstream.Value)
		role, _ := m["role"].(string)
		addrs, _ := m["addresses"].([]packstream.Value)
		if len(addrs) != 1 || addrs[0] != addr {
			return fmt.Errorf("rt role %s addresses %v, want [%s]", role, m["addresses"], addr)
		}
		if roles[role] {
			return fmt.Errorf("rt lists role %s twice", role)
		}
		roles[role] = true
	}
	if len(roles) != 3 || !roles["WRITE"] || !roles["READ"] || !roles["ROUTE"] {
		return fmt.Errorf("rt roles %v, want exactly WRITE, READ and ROUTE", roles)
	}
	return nil
}

// TestSessionScripts plays random session scripts, one at a time, against the
// model; after every step the script's committed writes are compared with a
// count read directly from the engine.
func TestSessionScripts(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	f := newFixture(t, env)
	srv := startServer(t, f.eng, &server.Options{})
	se := &scriptEnv{addr: srv.addr, f: f, fixed: f.fixedQueries(ctx, t), direct: true}
	scripts := testfw.AtLeast(env.Rand(), 6)
	for i := range scripts {
		steps := testfw.AtLeast(env.Rand(), 80)
		res := runScript(ctx, se, env.Rand(), fmt.Sprintf("S%d", i), steps)
		if res.err != "" {
			t.Fatalf("script %d (%d steps): %s", i, steps, res.err)
		}
	}
}

// TestConcurrentSessionsEqualSerial runs, at each published stress level of
// the layer ({1, 8} short), that many scripts first serially and then on one
// connection each at once: every concurrent transcript must equal its serial
// one, and each must hold against the model.
func TestConcurrentSessionsEqualSerial(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	f := newFixture(t, env)
	srv := startServer(t, f.eng, &server.Options{})
	se := &scriptEnv{addr: srv.addr, f: f, fixed: f.fixedQueries(ctx, t)}
	levels := stress.Levels(env)
	total := 0
	for _, l := range levels {
		total += 2 * l
	}
	// Every run writes to a fresh label. The label tokens are created up
	// front, so concurrent scripts never race to create a token.
	labels := make([]string, total)
	for i := range labels {
		labels[i] = fmt.Sprintf("C%d", i)
		f.mustWrite(ctx, t, "CREATE (:"+labels[i]+")")
		f.mustWrite(ctx, t, "MATCH (n:"+labels[i]+") DELETE n")
	}
	steps := testfw.AtLeast(env.Rand(), 60)
	var (
		next atomic.Int64
		mu   sync.Mutex
		errs []string
	)
	for _, level := range levels {
		stress.SameAsSerial(t, env, level, func(r *rand.Rand, part int) scriptResult {
			i := int(next.Add(1)) - 1
			if i >= len(labels) {
				return scriptResult{err: "more runs than labels"}
			}
			res := runScript(ctx, se, r, labels[i], steps)
			if res.err != "" {
				mu.Lock()
				errs = append(errs, fmt.Sprintf("level %d part %d: %s", level, part, res.err))
				mu.Unlock()
			}
			return res
		}, equalResults)
	}
	if len(errs) > 0 {
		t.Fatal(errors.New(strings.Join(errs, "\n")))
	}
}
