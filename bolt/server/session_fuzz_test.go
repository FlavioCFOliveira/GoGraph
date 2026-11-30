package server

// session_fuzz_test.go — structured fuzzing of Bolt message SEQUENCES (rmp #3041).
//
// The PackStream fuzzers stop at the decoder, so nothing drove the per-session
// state machine with orderings a correct driver never sends. FuzzSessionSequence
// decodes its input, through internal/fuzzconsume, into a Bolt protocol version
// and a sequence of up to fzMaxMessages messages — HELLO, LOGON, LOGOFF, RESET,
// GOODBYE, RUN, PULL, DISCARD, BEGIN, COMMIT, ROLLBACK, ROUTE and an unknown
// type — each with fuzzed fields, and feeds them to one Session in order,
// exactly as the serve loop would after framing and decoding.
//
// Invariants checked after every message (a message sent under a cancelled
// context must instead be refused with one RequestInterrupted FAILURE that
// leaves the session FAILED with its transaction reclaimed):
//
//  1. HandleMessage never panics and, with no record sink installed, never
//     returns an error.
//  2. The response is RECORD* followed by exactly one SUCCESS, FAILURE or
//     IGNORED; RECORDs only answer a PULL that SUCCEEDED. GOODBYE has no reply
//     and leaves the session DEFUNCT with no transaction and no cursor.
//  3. IGNORED is only returned by an authenticated session already in FAILED,
//     which stays there.
//  4. A FAILURE leaves the session in FAILED or DEFUNCT.
//  5. Only the one valid principal is ever authenticated; no
//     RUN/PULL/DISCARD/BEGIN/COMMIT/ROLLBACK/ROUTE SUCCEEDS on an
//     unauthenticated session; and no stream is open on one. (READY and
//     TX_READY are reachable unauthenticated through LOGOFF, by design.)
//  6. An explicit transaction is held exactly in TX_READY / TX_STREAMING, and
//     an open cursor only in STREAMING / TX_STREAMING.
//  7. RUN/PULL/DISCARD/BEGIN/COMMIT/ROLLBACK never SUCCEED in a state where the
//     protocol state machine ([Transition]) forbids them.
//
// Invariants checked once the sequence ends and the session is Closed (as the
// serve loop does on teardown):
//
//  8. Atomicity: the number of :F nodes lies between the CREATEs the session
//     acknowledged as committed and that number plus the CREATEs whose fate the
//     session never reported.
//  9. The writer serialisation is released: an autocommit write on the engine
//     completes within a bound.
//  10. No goroutine outlives the session and the engine.

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/fuzzconsume"
)

// fzMaxMessages bounds one sequence. Sixteen messages reach every state from
// NEGOTIATION and still leave room for out-of-order traffic around it.
const fzMaxMessages = 16

// The single principal the fuzzed server accepts.
const (
	fzPrincipal   = "u"
	fzCredentials = "p"
)

// fzVersions are the protocol versions the session is put in. The zero value is
// the white-box default; 5.1 and later defer authentication to LOGON.
var fzVersions = [...]proto.Version{{}, {Major: 4, Minor: 4}, {Major: 5, Minor: 0}, {Major: 5, Minor: 1}, {Major: 5, Minor: 4}}

// fzQueries is the statement vocabulary. Index fzQueryCreate is the only
// statement that writes :F nodes, one per execution; the atomicity invariant
// counts it.
var fzQueries = [...]string{
	"RETURN 1 AS x",
	"UNWIND range(1, 5) AS x RETURN x",
	"CREATE (:F)",
	"MATCH (n:F) RETURN count(n) AS c",
	"RETURN $p AS p",
	"UNWIND range(1, $n) AS x RETURN x",
	"RETURN 1 / 0 AS x",
	"THIS IS NOT CYPHER",
	"CREATE INDEX fz IF NOT EXISTS FOR (n:F) ON (n.v)",
}

const fzQueryCreate = 2

// fzStr draws a string from a small vocabulary, an absent key (ok=false), a
// non-string value, or a fuzzed string.
func fzStr(c *fuzzconsume.Consumer, vocab ...string) (packstream.Value, bool) {
	k := c.Intn(len(vocab) + 3)
	switch {
	case k < len(vocab):
		return vocab[k], true
	case k == len(vocab):
		return nil, false
	case k == len(vocab)+1:
		return c.Int64(), true // wrong type
	default:
		return c.String(12), true
	}
}

// fzPut sets key in m to a drawn string, or leaves it absent.
func fzPut(c *fuzzconsume.Consumer, m map[string]packstream.Value, key string, vocab ...string) {
	if v, ok := fzStr(c, vocab...); ok {
		m[key] = v
	}
}

// fzAuth draws the authentication fields of a HELLO or LOGON.
func fzAuth(c *fuzzconsume.Consumer, m map[string]packstream.Value) {
	fzPut(c, m, "scheme", "basic", "none", "", "kerberos")
	fzPut(c, m, "principal", fzPrincipal, "other")
	fzPut(c, m, "credentials", fzCredentials, "wrong")
}

// fzParam draws one PackStream-shaped parameter value: what the decoder hands a
// session (scalars, []any, map[string]any, Structs, bytes).
func fzParam(c *fuzzconsume.Consumer, depth int) packstream.Value {
	k := c.Intn(10)
	if depth >= 3 && k >= 6 {
		k %= 6
	}
	switch k {
	case 0:
		return nil
	case 1:
		return c.Bool()
	case 2:
		return c.Int64()
	case 3:
		return c.Float64()
	case 4:
		return c.String(12)
	case 5:
		return []byte(c.String(4)) // Bolt Bytes: refused by the binder
	case 6:
		n := c.Intn(4)
		l := make([]packstream.Value, n)
		for i := range l {
			l[i] = fzParam(c, depth+1)
		}
		return l
	case 7:
		n := c.Intn(4)
		m := make(map[string]packstream.Value, n)
		for range n {
			m[c.String(4)] = fzParam(c, depth+1)
		}
		return m
	case 8: // a temporal or spatial Struct as a driver would send it, or a malformed one
		if c.Bool() {
			return exprValueToPackstream(fzTemporalValue(c), uint8(4+c.Intn(2)))
		}
		return packstream.Struct{Tag: "DTtEXYfidIF"[c.Intn(11)], Fields: []packstream.Value{c.Int64()}}
	default:
		return expr.IntegerValue(c.Int64()) // not a decoder type; must still be handled
	}
}

// fzTemporalValue draws a well-formed expr temporal through its constructor.
func fzTemporalValue(c *fuzzconsume.Consumer) expr.Value {
	year := int(int16(c.Uint16()))
	h, mi, s, ns := c.Intn(24), c.Intn(60), c.Intn(60), int(c.Uint32()%1_000_000_000)
	off := (c.Intn(145) - 72) * 15 * 60
	switch c.Intn(6) {
	case 0:
		return expr.NewDate(year, c.Intn(12)+1, c.Intn(28)+1)
	case 1:
		return expr.NewLocalTime(h, mi, s, ns)
	case 2:
		return expr.NewTime(h, mi, s, ns, off)
	case 3:
		return expr.NewLocalDateTime(year, c.Intn(12)+1, c.Intn(28)+1, h, mi, s, ns)
	case 4:
		return expr.NewDateTime(year, c.Intn(12)+1, c.Intn(28)+1, h, mi, s, ns, time.FixedZone("", off))
	default:
		return expr.NewDuration(int64(int32(c.Uint32())), int64(int32(c.Uint32())), int64(int32(c.Uint32())), int32(c.Uint32()%1_000_000_000))
	}
}

// fzExtra draws the extra map of a RUN or BEGIN.
func fzExtra(c *fuzzconsume.Consumer) map[string]packstream.Value {
	m := map[string]packstream.Value{}
	fzPut(c, m, "mode", "r", "w", "x")
	fzPut(c, m, "db", "neo4j", "other", "")
	fzPut(c, m, "imp_user", "", "someone")
	switch c.Intn(6) {
	case 0: // absent
	case 1:
		m["tx_timeout"] = int64(60_000)
	case 2:
		m["tx_timeout"] = int64(0)
	case 3:
		m["tx_timeout"] = int64(-1)
	case 4:
		m["tx_timeout"] = int64(math.MaxInt64)
	default:
		m["tx_timeout"] = "soon" // wrong type
	}
	switch c.Intn(3) {
	case 0: // absent
	case 1:
		m["bookmarks"] = []packstream.Value{c.String(16)}
	default:
		m["bookmarks"] = c.Int64() // wrong type
	}
	if c.Bool() {
		m["tx_metadata"] = map[string]packstream.Value{"k": fzParam(c, 2)}
	}
	return m
}

// fzN draws the n of a PULL or DISCARD.
func fzN(c *fuzzconsume.Consumer) int64 {
	switch k := c.Intn(6); k {
	case 0:
		return -1
	case 5:
		return c.Int64()
	default:
		return int64(k - 1) // 0..3
	}
}

// fzUnknownMsg is a message type the session does not know.
type fzUnknownMsg struct{}

// fzMessage draws one message and, for a RUN, the vocabulary index of its query
// (-1 otherwise).
func fzMessage(c *fuzzconsume.Consumer) (any, int) {
	switch c.Intn(13) {
	case 0:
		extra := map[string]packstream.Value{}
		fzPut(c, extra, "user_agent", "fuzz/1.0")
		fzAuth(c, extra)
		return &proto.Hello{Extra: extra}, -1
	case 1:
		auth := map[string]packstream.Value{}
		fzAuth(c, auth)
		return &proto.Logon{Auth: auth}, -1
	case 2:
		return &proto.Logoff{}, -1
	case 3:
		return &proto.Reset{}, -1
	case 4:
		return &proto.Goodbye{}, -1
	case 5, 6: // RUN is drawn twice as often: it is the message that opens streams
		qi := c.Intn(len(fzQueries) + 1)
		var q string
		if qi < len(fzQueries) {
			q = fzQueries[qi]
		} else {
			q = c.String(24)
			qi = -1
		}
		params := map[string]packstream.Value{"n": int64(c.Intn(64))}
		if c.Bool() {
			params["p"] = fzParam(c, 0)
		}
		return &proto.Run{Query: q, Parameters: params, Extra: fzExtra(c)}, qi
	case 7:
		return &proto.Pull{N: fzN(c), QID: int64(c.Intn(3)) - 1}, -1
	case 8:
		return &proto.Discard{N: fzN(c), QID: int64(c.Intn(3)) - 1}, -1
	case 9:
		return &proto.Begin{Extra: fzExtra(c)}, -1
	case 10:
		if c.Bool() {
			return &proto.Commit{}, -1
		}
		return &proto.Rollback{}, -1
	case 11:
		var db packstream.Value
		if v, ok := fzStr(c, "neo4j", "other"); ok {
			db = v
		}
		return &proto.Route{Routing: map[string]packstream.Value{"address": "x:7687"}, Bookmarks: []packstream.Value{c.String(8)}, DB: db}, -1
	default:
		return fzUnknownMsg{}, -1
	}
}

// fzStreaming reports whether st holds an open cursor.
func fzStreaming(st State) bool { return st == StateStreaming || st == StateTxStreaming }

// fzInTx reports whether st holds an explicit transaction.
func fzInTx(st State) bool { return st == StateTxReady || st == StateTxStreaming }

// fzWriteLedger tracks the :F nodes the session acknowledged, for invariant 8.
type fzWriteLedger struct {
	committed   int // creates the session acknowledged as committed
	uncertain   int // creates whose outcome the session never reported
	autoPending bool
	txCreates   int
}

// observe updates the ledger after msg moved the session from prev to next.
// createRun is true when msg is a RUN of the CREATE statement that SUCCEEDED.
func (l *fzWriteLedger) observe(msg any, prev, next State, ok, createRun bool) {
	switch {
	case createRun && prev == StateReady:
		l.autoPending = true
	case createRun && prev == StateTxReady:
		l.txCreates++
	}
	// An autocommit CREATE commits during its drain: a PULL/DISCARD that ends the
	// stream with SUCCESS acknowledges it; any other exit leaves it unreported.
	if l.autoPending && prev == StateStreaming && next != StateStreaming {
		_, drain := msg.(*proto.Pull)
		_, discard := msg.(*proto.Discard)
		if ok && (drain || discard) && next == StateReady {
			l.committed++
		} else {
			l.uncertain++
		}
		l.autoPending = false
	}
	// Leaving the transaction: only a successful COMMIT acknowledges its creates.
	// A failed COMMIT is counted as unreported rather than as rolled back.
	if l.txCreates > 0 && fzInTx(prev) && !fzInTx(next) {
		_, commit := msg.(*proto.Commit)
		switch {
		case commit && ok:
			l.committed += l.txCreates
		case commit:
			l.uncertain += l.txCreates
		}
		l.txCreates = 0
	}
}

// close accounts for work still open when the session is torn down.
func (l *fzWriteLedger) close() {
	if l.autoPending {
		l.uncertain++
	}
	l.txCreates = 0 // Close rolls an open transaction back
}

// fzCheckResponse asserts invariants 2-7 for one message.
func fzCheckResponse(t *testing.T, sess *Session, msg any, prev State, prevAuth, cancelled bool, resp []any) bool {
	t.Helper()
	if cancelled {
		// A cancelled context is refused before dispatch, whatever the message:
		// one FAILURE, FAILED, and any open transaction reclaimed.
		f, isFailure := resp[0].(*proto.Failure)
		if len(resp) != 1 || !isFailure || f.Code != "Neo.TransientError.General.RequestInterrupted" ||
			sess.state != StateFailed || sess.tx != nil || sess.result != nil {
			t.Fatalf("%T in %s with a cancelled context: %d messages %v, state %s, tx=%v, cursor=%v",
				msg, prev, len(resp), resp, sess.state, sess.tx != nil, sess.result != nil)
		}
		return false
	}
	if _, bye := msg.(*proto.Goodbye); bye {
		// GOODBYE has no reply: the server closes the connection.
		if len(resp) != 0 || sess.state != StateDefunct || sess.tx != nil || sess.result != nil {
			t.Fatalf("GOODBYE in %s: %d messages, state %s, tx=%v, cursor=%v",
				prev, len(resp), sess.state, sess.tx != nil, sess.result != nil)
		}
		return false
	}
	if len(resp) == 0 {
		t.Fatalf("%T in %s: empty response", msg, prev)
	}
	last := resp[len(resp)-1]
	for i, r := range resp[:len(resp)-1] {
		if _, ok := r.(*proto.Record); !ok {
			t.Fatalf("%T in %s: response[%d] = %T before the summary, want *proto.Record", msg, prev, i, r)
		}
	}
	next := sess.state
	var success bool
	switch r := last.(type) {
	case *proto.Success:
		success = true
		if len(resp) > 1 {
			if _, isPull := msg.(*proto.Pull); !isPull {
				t.Fatalf("%T in %s: RECORDs in the response of a non-PULL message", msg, prev)
			}
		}
	case *proto.Failure:
		if len(resp) > 1 {
			t.Fatalf("%T in %s: RECORDs before a FAILURE", msg, prev)
		}
		if next != StateFailed && next != StateDefunct {
			t.Fatalf("%T in %s: FAILURE %s left the session in %s, want FAILED or DEFUNCT", msg, prev, r.Code, next)
		}
	case *proto.Ignored:
		if len(resp) > 1 || prev != StateFailed || next != StateFailed || !prevAuth {
			t.Fatalf("%T: IGNORED in %s -> %s (authenticated=%v, %d messages)", msg, prev, next, prevAuth, len(resp))
		}
	default:
		t.Fatalf("%T in %s: summary %T, want SUCCESS, FAILURE or IGNORED", msg, prev, last)
	}

	if sess.authenticated && sess.identity.Principal != fzPrincipal {
		t.Fatalf("%T: authenticated as %q, want %q", msg, sess.identity.Principal, fzPrincipal)
	}
	// LOGOFF de-authorises a session in READY / TX_READY without leaving that
	// state; every statement is then gated on Session.authenticated (handleLogoff,
	// rmp #1345). A stream, however, is never open on an unauthenticated session.
	if fzStreaming(next) && !sess.authenticated {
		t.Fatalf("%T: %s reached unauthenticated from %s", msg, next, prev)
	}
	if fzInTx(next) != (sess.tx != nil) || fzInTx(next) != sess.txActive {
		t.Fatalf("%T: state %s with tx=%v txActive=%v", msg, next, sess.tx != nil, sess.txActive)
	}
	if sess.result != nil && !fzStreaming(next) {
		t.Fatalf("%T: state %s holds an open cursor", msg, next)
	}
	if success {
		switch msg.(type) {
		case *proto.Route:
			if !prevAuth {
				t.Fatalf("ROUTE SUCCEEDED in %s on an unauthenticated session", prev)
			}
		case *proto.Run, *proto.Pull, *proto.Discard, *proto.Begin, *proto.Commit, *proto.Rollback:
			if !prevAuth {
				t.Fatalf("%T SUCCEEDED in %s on an unauthenticated session", msg, prev)
			}
			if _, err := Transition(prev, msg, true); errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("%T SUCCEEDED in %s, where the state machine forbids it", msg, prev)
			}
		}
	}
	return success
}

func FuzzSessionSequence(f *testing.F) {
	// Seeds live in testdata/fuzz/FuzzSessionSequence; one HELLO -> RUN -> PULL ->
	// GOODBYE program is also added inline so the target runs without them.
	// Every message is followed by one byte that cancels its context when it is
	// 0 mod 16; the 1s below keep the contexts live.
	f.Add([]byte{
		0,             // version {}: HELLO authenticates inline
		0, 0, 0, 0, 0, // HELLO: user_agent, scheme "basic", principal u, credentials p
		1,
		5, 2, 0, 0, 3, 3, 2, 0, 0, 0, // RUN "CREATE (:F)", n=0, no p, every extra absent
		1,
		7, 0, 0, // PULL n=-1 qid=-1
		1,
		4, // GOODBYE
		1,
	})
	if fzQueries[fzQueryCreate] != "CREATE (:F)" {
		f.Fatalf("fzQueryCreate indexes %q, want the CREATE (:F) statement", fzQueries[fzQueryCreate])
	}

	logger := slog.New(slog.DiscardHandler)
	auth := BasicAuthHandler{Validate: ConstantTimeValidate(fzPrincipal, fzCredentials)}

	f.Fuzz(func(t *testing.T, data []byte) {
		leakOpts := []goleak.Option{goleak.IgnoreCurrent()}
		c := fuzzconsume.New(data)

		eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
		sess := newSession(eng, auth, "127.0.0.1:7687")
		sess.setLogger(logger)
		sess.setBoltVersion(fzVersions[c.Intn(len(fzVersions))])

		var ledger fzWriteLedger
		for i := 0; i < fzMaxMessages && !c.Exhausted() && sess.state != StateDefunct; i++ {
			msg, qi := fzMessage(c)
			ctx := context.Background()
			cancelled := c.Intn(16) == 0
			if cancelled {
				cctx, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cctx
			}
			prev, prevAuth := sess.state, sess.authenticated
			resp, err := sess.HandleMessage(ctx, msg)
			if err != nil {
				t.Fatalf("%T in %s: HandleMessage error with no record sink: %v", msg, prev, err)
			}
			ok := fzCheckResponse(t, sess, msg, prev, prevAuth, cancelled, resp)
			ledger.observe(msg, prev, sess.state, ok, ok && qi == fzQueryCreate)
		}
		sess.Close()
		ledger.close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := eng.RunInTxAny(ctx, "CREATE (:Probe)", nil)
		if err == nil {
			err = res.Close()
		}
		if err != nil {
			t.Fatalf("autocommit write after Close: %v (writer serialisation not released?)", err)
		}
		res, err = eng.RunAny(ctx, "MATCH (n:F) RETURN count(n) AS c", nil)
		if err != nil {
			t.Fatalf("count :F: %v", err)
		}
		if !res.Next() {
			t.Fatalf("count :F: no row (%v)", res.Err())
		}
		n, _ := res.ValueAt(0).(expr.IntegerValue)
		_ = res.Close() // read-only drain
		if int(n) < ledger.committed || int(n) > ledger.committed+ledger.uncertain {
			t.Fatalf(":F count %d outside [%d, %d] (acknowledged committed, plus unreported)",
				n, ledger.committed, ledger.committed+ledger.uncertain)
		}

		if err := eng.Close(); err != nil {
			t.Fatalf("engine Close: %v", err)
		}
		if err := goleak.Find(leakOpts...); err != nil {
			t.Fatalf("goroutine outlived the session and engine: %v", err)
		}
	})
}
