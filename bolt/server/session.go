package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/calendar"
	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// DefaultServerAgent is the agent of a server whose [Options.ServerAgent] is empty.
//
// The official Java driver ends the connection with an UntrustedServerException unless
// the agent begins with "Neo4j/", and cypher-shell uses that driver. The first part
// therefore names the release of Neo4j whose clients this server is compatible with,
// and the suffix the server that answers; the whole has the form of a Neo4j version,
// which older drivers parse. Memgraph does the same.
const DefaultServerAgent = "Neo4j/5.26.0-GoGraph"

// serverProduct is the product in the bolt_agent of the SUCCESS of HELLO.
const serverProduct = "GoGraph/1.0"

// Session holds all per-connection state for a single Bolt v5 client
// connection.
//
// Session is NOT safe for concurrent use. Each accepted TCP connection owns
// exactly one Session, and the message loop is single-threaded per connection.
type Session struct {
	// txDeadline is the absolute wall-clock deadline of the open explicit
	// transaction, set by [Session.handleBegin] from the effective transaction
	// timeout (zero when no finite timeout applies, or when no transaction is
	// open). The serve loop arms a reaper that closes the connection at this
	// instant so an idle-but-open transaction cannot hold the engine's global
	// writer lock indefinitely while the client keeps the connection alive with
	// no-op messages (task #1346). It is read only by the serve loop after
	// [Session.HandleMessage] returns, on the same goroutine, so it needs no
	// synchronisation.
	txDeadline time.Time

	// auth is the auth handler used during HELLO/LOGON.
	auth AuthHandler

	// clk is the wall-clock source for computing the explicit-transaction
	// deadline (txDeadline). It defaults to [clock.Real] in [newSession] and is
	// set by the server to the same clock its serve-loop reaper uses, so the
	// deadline and the reaper's countdown are coherent. A test may inject a
	// [clock.Fake] so a session timeout is driven by virtual time.
	clk clock.Clock

	// eng is the Cypher engine that executes queries.
	eng *cypher.Engine

	// csess is this CONNECTION's Cypher session (rmp #2329).
	//
	// A Bolt connection IS a session by definition — one client, one ordered
	// conversation — so it gets the read-your-own-writes guarantee: a statement run
	// here observes every commit this connection has already made, even when an
	// unrelated in-flight commit is holding the visible frontier back.
	//
	// Without it the engine's sessionless contract applies, which is correct snapshot
	// isolation but lets a client that writes and then reads miss its own write
	// (rmp #2328). It is per connection and never shared, which is what keeps one
	// client from waiting on another's commits.
	csess *cypher.Session

	// result is the open streaming cursor, non-nil only in STREAMING or
	// TX_STREAMING states.
	result *cypher.Result

	// inbound is the server's inbound-memory budget, nil for a session without
	// one. resultCharge is what the parameters of result hold of it; the streams
	// in parked carry their own (inbound.go).
	inbound      *packstream.InboundBudget
	resultCharge int64

	// resultStreamed reports that result is a STREAMED autocommit Result (rmp
	// #1826): it holds a revocable read snapshot and its operator tree across
	// PULL round trips. A materialised Result — a write, an explicit-transaction
	// statement, or a read past cypher.EngineOptions.MaxDeferredResults — holds
	// no snapshot, so MaxTxIdleTime does not bound it ([Session.idleBounded]).
	// Set with result by handleRun and cleared with it by drainResult.
	resultStreamed bool

	// resultCancel cancels the autocommit statement's deadline context (#1828).
	// The deadline (Options.DefaultStatementTimeout, or a client-supplied
	// timeout, clamped by MaxStatementTimeout) must bound the WHOLE autocommit
	// statement — RUN execution AND the subsequent PULL/DISCARD drain, during
	// which a write or DDL statement performs its commit — not just the RUN leg.
	// So handleRun stores the cancel here instead of deferring it, and
	// [Session.drainResult] fires it when the cursor closes. nil when no deadline
	// is installed (an explicit-transaction statement, whose deadline is the
	// tx-level reaper's, or a statement with no effective bound).
	resultCancel context.CancelFunc

	// peeked, when non-nil, holds a pre-fetched row from the cursor that has
	// been read ahead to determine has_more. It must be emitted before the next
	// result.Next() call.
	peeked *[]packstream.Value

	// parked holds the open result streams of the explicit transaction other
	// than the active one (result/peeked/columns), each with its qid (rmp
	// #3716). RUN in TX_STREAMING parks the active stream; a PULL or DISCARD
	// naming a parked qid swaps it back in ([Session.selectStream]). Always
	// empty outside an explicit transaction. Its length is bounded by
	// maxInFlight, since every stream is also one of tx.results.
	parked []txStream

	// resultQID is the qid of the active stream inside an explicit transaction;
	// meaningless when result is nil or no transaction is open.
	resultQID int64

	// nextQID is the qid the next RUN of the open explicit transaction is
	// assigned (0, 1, 2, … per transaction, as Neo4j's TransactionImpl#run),
	// and latestQID the qid of the most recent one, which a PULL or DISCARD
	// with qid -1 names; -1 when the transaction has run nothing.
	nextQID, latestQID int64

	// interrupt is the RESET jump-ahead state shared with the connection's
	// reader goroutine (rmp #3718). It is the only part of a Session another
	// goroutine touches, and every field of it is atomic.
	interrupt resetInterrupt

	// pendingTermErr, when non-nil, is a SERVER-INITIATED termination (the
	// tx-timeout reaper) whose typed FAILURE has not yet reached the client. The
	// reaper moves the session to FAILED asynchronously, so — unlike a
	// client-error FAILED, whose FAILURE was already sent — the client's NEXT
	// request-phase message must receive this typed FAILURE (once) before the
	// FAILED→IGNORED loop, so the client learns WHY its transaction ended (#1784).
	// Consumed by [Session.dispatch]; cleared on RESET.
	pendingTermErr *proto.Failure

	// records, when non-nil, is the per-connection sink that [Session.handlePull]
	// streams RECORD messages to as it iterates the result cursor, instead of
	// accumulating them in the returned response slice. The serve loop installs
	// a sink that encodes and writes each record to the client connection
	// immediately under the per-message write deadline, so a large PULL is
	// never duplicated into a second in-memory copy and a slow reader exerts
	// TCP backpressure on the producing loop (task #1350). When nil (a Session
	// driven directly through [Session.HandleMessage], without a serve loop),
	// handlePull falls back to buffering the records in the returned slice.
	// The sink is invoked only from the session's single message-handling
	// goroutine, so it needs no synchronisation.
	records recordSink

	// tx is the active explicit transaction, non-nil when txActive is true.
	tx *Tx

	// log is the session-scoped structured logger.
	log *slog.Logger
	// events writes to log what a client can cause any number of times.
	events *clientLog

	// id is a random hex string used in log messages to identify the connection.
	id string

	// identity is populated after a successful HELLO/LOGON.
	identity Identity

	// bookmark holds the last bookmark this session minted — on an explicit
	// COMMIT, or on the terminal SUCCESS of an autocommit statement.
	bookmark string

	// autocommitStmt records that the statement currently streaming was run in
	// AUTOCOMMIT mode rather than inside an explicit transaction.
	//
	// It exists because the Bolt specification puts the `bookmark` field of a
	// terminal PULL/DISCARD SUCCESS under "Autocommit Transaction only": inside an
	// explicit transaction the bookmark belongs on the COMMIT SUCCESS and must not
	// appear on the stream's terminal SUCCESS at all. Publishing it there
	// unconditionally is how a stale token reached the wire (rmp #2563).
	autocommitStmt bool
	// stored records that the RUN of an autocommit write has succeeded, and with it its
	// commit: from then on no answer may read as "nothing has happened" (stored.go). It
	// lasts until the request after the one that ended the result.
	stored bool

	// localAddr is the listener address of the server that accepted this
	// connection, connAddr the local address of the connection itself, and
	// routingAddr the address the client gave in HELLO, "" without a usable one.
	// [Session.advertisedAddr] chooses among them for ROUTE.
	localAddr, connAddr, routingAddr string

	// agent is the server agent of the SUCCESS of HELLO.
	agent string

	// connFilter is the notification filter of HELLO, and filter the one of the
	// transaction or autocommit statement in progress.
	connFilter, filter notificationFilter

	// hadRows records that a row of the active stream was sent or discarded.
	hadRows bool

	// bookmarks mints the bookmarks this session sends: its Server's sequence
	// (setBookmarkSeq), or a sequence of its own when constructed directly.
	bookmarks *bookmarkSeq
	// lineage names the store of eng in those bookmarks ([storePosition]).
	lineage uint64

	// columns holds the ordered column names of the current result, matching
	// result.Columns() at the time RUN was processed.
	columns []string

	// maxStmtTimeout is the server-side cap applied to client-supplied timeouts.
	// Zero means no cap.
	maxStmtTimeout time.Duration

	// maxInFlight bounds the total number of Result cursors that may be
	// registered against an explicit transaction before it must be
	// committed or rolled back. Defaults to
	// [DefaultMaxInFlightPerConnection]. RUN is rejected with
	// "Neo.ClientError.General.LimitExceeded" once the count reaches
	// this value. See [Options.MaxInFlightPerConnection] for the
	// rationale.
	maxInFlight int

	// defaultTxTimeout is the bounded transaction timeout applied to an explicit
	// transaction (BEGIN) when the client supplies no tx_timeout. A finite value
	// guarantees the engine writer serialisation an explicit transaction holds
	// can never be retained indefinitely (a client that BEGINs and then stalls
	// would otherwise block every other writer forever). Seeded from
	// [Options.DefaultTxTimeout] / [DefaultTxTimeout]. Zero means no default
	// bound (a client BEGIN with no tx_timeout is then unbounded — not used by
	// the production server, which always installs a finite default).
	defaultTxTimeout time.Duration

	// defaultStmtTimeout is the bounded timeout applied to an AUTOCOMMIT
	// statement (a bare RUN outside an explicit transaction) when the client
	// supplies no timeout of its own (see [runClientTimeout]). It is the autocommit
	// counterpart of defaultTxTimeout: a finite value guarantees an
	// authenticated client cannot pin a CPU core indefinitely with a
	// super-linear-runtime / single-row-result statement (a disconnected
	// multi-pattern Cartesian product whose result-row and byte caps never
	// fire). Seeded from [Options.DefaultStatementTimeout] /
	// [DefaultStatementTimeout]. A client-supplied timeout takes precedence;
	// maxStmtTimeout, when set, additionally clamps the effective value. Zero
	// means no default bound (not used by the production server, which always
	// installs a finite default).
	defaultStmtTimeout time.Duration

	// boltVersion is the Bolt protocol version negotiated during the handshake.
	// It is set once by setBoltVersion immediately after proto.Negotiate and is
	// read-only thereafter. Used by exprToPackstream to select the correct
	// PackStream encoding for temporal types (e.g. DateTime tag 0x46 for v4.4,
	// 0x49 for v5.0+).
	boltVersion proto.Version

	// authenticated reports whether this connection has completed a successful
	// HELLO or LOGON and has not since been de-authorized by LOGOFF. It is the
	// authoritative authentication gate, set true only on a successful
	// Authenticate and cleared on LOGOFF; query-bearing handlers (RUN, BEGIN,
	// ROUTE) and RESET consult it so that no credential-less connection can
	// reach a query-executing state. It is tracked as an explicit flag rather
	// than inferred from identity, because a NoAuthHandler legitimately yields a
	// zero-value Identity for a client that sent no principal — which must still
	// count as authenticated. (task #1345)
	authenticated bool

	// state is the current Bolt protocol state machine state.
	state State

	// txActive indicates that an explicit transaction is open (BEGIN called).
	txActive bool

	// txAccounted records whether the currently-open explicit transaction has
	// been counted by [metricTxOpened] but not yet counted closed by
	// [metricTxClosed]. It guards the open-transaction gauge derivation
	// (opened − closed) so that exactly one tx.closed is emitted per tx.opened,
	// regardless of which of the several teardown paths (COMMIT, ROLLBACK,
	// RESET, GOODBYE, FAILED-reclaim, connection teardown) ends the transaction.
	// It is set by [Session.txOpened] and cleared by the first [Session.txClosed]
	// for that transaction; a second close on the same transaction (e.g. the
	// idempotent teardown rollback after a prior COMMIT) finds it already false
	// and is a no-op. The Session is single-threaded per connection, so the flag
	// needs no synchronisation.
	txAccounted bool

	// serverDatabase is the database name this server reports when the client
	// selects none. It comes from Options.DatabaseName, defaulted to
	// [DefaultDatabaseName] by [NewServer].
	serverDatabase string

	// txIdleDeadline is the absolute wall-clock instant at which the OPEN explicit
	// transaction is reaped for having gone silent. It is recomputed from
	// maxTxIdle on every inbound message while a transaction is open, so a busy
	// transaction never reaches it and only an ABANDONED one does. Zero when no
	// transaction is open or when maxTxIdle is not positive.
	//
	// This is deliberately separate from txDeadline, which bounds total life: the
	// audit's outage was one client sending BEGIN and going quiet, which the total
	// bound can only shorten, never distinguish from legitimate long work
	// (rmp #2175).
	txIdleDeadline time.Time

	// maxTxIdle is the idle bound copied from Options.MaxTxIdleTime.
	maxTxIdle time.Duration

	// txReg is the server-wide open-transaction registry backing
	// Server.Transactions and Server.TerminateTransaction. nil in a session built
	// directly (unit tests), in which case nothing is registered.
	txReg *txRegistry

	// txID is the registry id of the currently-open transaction, empty when none
	// is open. It is minted at BEGIN and cleared by unregisterTx.
	txID string

	// txEnt is the registry entry this session registered for txID, held directly
	// so that reporting progress needs no lookup and therefore no registry lock.
	// It is nil exactly when txID is empty. See [Session.reportTx].
	txEnt *txEntry

	// remote is the client address reported in a transaction listing.
	remote string

	// terminate carries an operator's request to roll the open transaction back.
	// It is written by requestTerminate on the OPERATOR's goroutine and read by
	// the session's own message loop, which is where the rollback happens — a
	// Session is not safe to mutate from another goroutine. Buffered with one
	// slot: a second request while one is pending is redundant.
	terminate chan struct{}

	// txQuota caps concurrently-open transactions per principal, shared with
	// every other session on the server. nil in a session built directly (unit
	// tests), in which case no cap is enforced.
	txQuota *txQuota

	// txQuotaHeld records that this session holds one slot in txQuota for
	// txQuotaPrincipal, so the release happens exactly once however many teardown
	// paths run for one transaction. The principal is captured at BEGIN rather
	// than read at release time, because a LOGOFF between the two would otherwise
	// release a slot under the wrong name.
	txQuotaHeld      bool
	txQuotaPrincipal string

	// clientDatabase is the database name the client selected in the `db` extra
	// of the current RUN (autocommit) or BEGIN (explicit transaction), or empty
	// when it named none. GoGraph serves one graph per server, so this selects
	// nothing; it is retained only so the name is echoed back in result metadata
	// and the client's own bookkeeping stays consistent. The Session is
	// single-threaded per connection, so it needs no synchronisation.
	clientDatabase string
}

// newSession constructs an idle Session backed by eng, starting in
// StateNegotiation (version negotiation has already succeeded by the time
// newSession is called). localAddr is the listener address reported in ROUTE
// responses; it may be empty for sessions created without a listening address
// (e.g. unit tests).
func newSession(eng *cypher.Engine, auth AuthHandler, localAddr string) *Session {
	return &Session{
		id:                 randomID(),
		eng:                eng,
		csess:              eng.NewSession(),
		auth:               auth,
		state:              StateNegotiation,
		localAddr:          localAddr,
		log:                slog.Default(),
		events:             newClientLog(slog.Default()),
		maxInFlight:        DefaultMaxInFlightPerConnection,
		defaultTxTimeout:   DefaultTxTimeout,
		defaultStmtTimeout: DefaultStatementTimeout,
		clk:                clock.Real(),
		serverDatabase:     DefaultDatabaseName,
		agent:              DefaultServerAgent,
		bookmarks:          &bookmarkSeq{},
		lineage:            eng.StoreLineage(),
	}
}

// setBookmarkSeq makes the session mint its bookmarks from q, the sequence of
// its Server, so every session of one Server shares one numbering and no two
// Servers share any. A nil q is ignored, leaving the session's own sequence
// (a session constructed directly, as in unit tests).
func (s *Session) setBookmarkSeq(q *bookmarkSeq) {
	if q != nil {
		s.bookmarks = q
	}
}

// setDatabaseName sets the database name this session reports when the client
// selects none. An empty name is ignored, leaving [DefaultDatabaseName] in
// place. Intended for the server bootstrap, which threads Options.DatabaseName
// through; a session constructed directly (unit tests) reports the default.
func (s *Session) setDatabaseName(name string) {
	if name != "" {
		s.serverDatabase = name
	}
}

// databaseName returns the name to report in result metadata: the database the
// client selected for the statement or transaction in flight, falling back to
// the server's own name. It never returns the empty string, because the official
// driver treats an absent or empty `db` as "no database info" and hands back a
// nil DatabaseInfo, so summary.Database().Name() panics on it (rmp #2172).
func (s *Session) databaseName() string {
	if s.clientDatabase != "" {
		return s.clientDatabase
	}
	if s.serverDatabase != "" {
		return s.serverDatabase
	}
	return DefaultDatabaseName
}

// selectDatabaseFrom records the `db` extra of a RUN or BEGIN as the client's
// database selection for the work that follows. A missing, non-string or empty
// value clears the selection, so the server's own name is reported instead.
func (s *Session) selectDatabaseFrom(extra map[string]packstream.Value) {
	s.clientDatabase, _ = extractString(extra, "db")
}

// impersonationRequested reports whether a RUN or BEGIN carries a non-empty `imp_user`,
// the Bolt field by which a client asks the server to execute as another user.
//
// GoGraph does not implement impersonation. It used to IGNORE the field, which is the
// dangerous failure mode: a client that believes it is running as a restricted user gets
// full authority instead, and nothing tells it otherwise. The round-3 audit flagged this
// as security-relevant precisely because it is silent (docs/audit-2026-07-26-streams/
// s09-protocol.md). Neo4j either honours impersonation or rejects the request; ignoring
// it is not one of the options.
//
// So the request now FAILS CLOSED — see [Session.failUnsupportedImpersonation] — which
// upholds the module's fail-stop, never-fail-silent contract: a capability the server
// cannot provide is refused, never faked.
func impersonationRequested(extra map[string]packstream.Value) bool {
	impUser, _ := extractString(extra, "imp_user")
	return impUser != ""
}

// failUnsupportedImpersonation returns the FAILURE for a request asking for
// impersonation, which this server does not support. The code is the one Neo4j uses for a
// request the server cannot satisfy, so a driver surfaces it as a Neo4jError rather than
// a transport fault.
func (s *Session) failUnsupportedImpersonation() []any {
	return s.failWith("Neo.ClientError.Request.Invalid",
		"user impersonation (imp_user) is not supported by this server; "+
			"the request was refused rather than executed with the connection's own identity")
}

// setLog routes this session's events through the logger of c instead of the process
// default. The server bootstrap threads [Options.Logger] here: without it every
// session-level event — a refused credential, a failed query, a failed commit,
// a quota refusal — bypassed the configured logger and went to slog.Default(),
// so an embedder that configured a logger still had the majority of the server's
// own events written somewhere it did not choose (rmp #2481). The sessions of a
// Server share c, and with it the limits of what their clients can write.
func (s *Session) setLog(c *clientLog) { s.log, s.events = c.log, c }

// setClock overrides the session's wall-clock source for the
// explicit-transaction deadline computation. A nil clock is ignored, leaving
// the default real clock in place. Intended for the server bootstrap (so the
// session and the serve-loop reaper share one clock) and for tests.
func (s *Session) setClock(clk clock.Clock) {
	if clk != nil {
		s.clk = clk
	}
}

// setMaxStmtTimeout sets the server-side statement timeout cap. Non-positive
// values are ignored.
func (s *Session) setMaxStmtTimeout(d time.Duration) {
	if d > 0 {
		s.maxStmtTimeout = d
	}
}

// setMaxInFlight overrides the session's per-connection in-flight
// cursor cap. Intended for use by the server bootstrap path so the
// operator-configured [Options.MaxInFlightPerConnection] takes
// effect; tests may use it to exercise alternative caps. A
// non-positive value is rejected and the cap is left unchanged.
func (s *Session) setMaxInFlight(n int) {
	if n > 0 {
		s.maxInFlight = n
	}
}

// setDefaultTxTimeout sets the total wall-clock bound applied to an explicit
// transaction when the client supplies no tx_timeout. Non-positive values are
// ignored, leaving [DefaultTxTimeout] in place — which since rmp #2807 is 0, so
// the bound stays DISABLED unless an operator sets a positive
// [Options.DefaultTxTimeout]. Intended for the server bootstrap path.
func (s *Session) setDefaultTxTimeout(d time.Duration) {
	if d > 0 {
		s.defaultTxTimeout = d
	}
}

// setDefaultStmtTimeout sets the wall-clock bound applied to an autocommit
// statement when the client supplies no timeout (see [runClientTimeout]). Non-positive
// values are ignored, leaving [DefaultStatementTimeout] in place — which since
// rmp #2807 is 0, so the bound stays DISABLED unless an operator sets a positive
// [Options.DefaultStatementTimeout]. Intended for the server bootstrap path.
func (s *Session) setDefaultStmtTimeout(d time.Duration) {
	if d > 0 {
		s.defaultStmtTimeout = d
	}
}

// resolveStmtTimeout computes the effective wall-clock bound for an autocommit
// statement from the three inputs, applying the server's timeout policy:
//
//   - a positive client-supplied timeout takes precedence;
//   - otherwise the server default (def) applies;
//   - the server-side cap (hardCap), when positive, additionally clamps the result
//     so a client can never request (nor the default grant) a longer bound than
//     the operator permits.
//
// A zero (or negative) return means NO bound is applied, and since rmp #2807
// that is the default outcome: def is seeded from [DefaultStatementTimeout],
// which is 0. #1828 added def as a mandatory finite floor; rmp #2807 removed the
// floor deliberately, to match PostgreSQL's statement_timeout (0) and Neo4j's
// db.transaction.timeout (0), and [DefaultStatementTimeout] documents what that
// costs. An autocommit statement is bounded now only when the client supplies a
// timeout, or the operator sets Options.DefaultStatementTimeout or
// Options.MaxStatementTimeout.
func resolveStmtTimeout(client, def, hardCap time.Duration) time.Duration {
	effective := client
	if effective <= 0 {
		effective = def
	}
	if hardCap > 0 && (effective <= 0 || effective > hardCap) {
		effective = hardCap
	}
	return effective
}

// runClientTimeout returns the timeout, in force for this statement only, that
// an autocommit RUN asks for, or 0 when it asks for none. The key is
// tx_timeout, in milliseconds (bolt/message.adoc, "Request message RUN": the
// auto-commit extra carries bookmarks, tx_timeout, tx_metadata, mode, db,
// imp_user and the notification filters), as the official drivers send it.
// The key "timeout", which this server read before rmp #3771, is honoured
// only when tx_timeout is absent. The value gets the checks BEGIN applies to
// its tx_timeout: anything but a positive Integer that converts to a Duration
// without overflow (#1484) is treated as unset, so the server default applies
// — and a tx_timeout that is present but unusable still suppresses the
// fallback key. Inside an explicit transaction the value is not used: the
// transaction carries the deadline installed at BEGIN.
func runClientTimeout(extra map[string]packstream.Value) time.Duration {
	v, ok := extra["tx_timeout"]
	if !ok {
		v, ok = extra["timeout"]
	}
	if !ok {
		return 0
	}
	ms, ok := v.(int64)
	if !ok {
		return 0
	}
	d, _ := clientMillisToDuration(ms)
	return d
}

// maxClientTimeoutMillis is the largest client-supplied timeout, in
// milliseconds, that converts to a positive [time.Duration] without overflowing
// the underlying int64 nanosecond count. time.Duration is an int64 of
// nanoseconds, so ms * int64(time.Millisecond) overflows once ms exceeds
// math.MaxInt64 / int64(time.Millisecond) (≈9.22e12 ms ≈ 2562047h). A hostile
// client can otherwise pick a value that wraps the product to zero (e.g.
// 1<<62 ms) or negative (e.g. math.MaxInt64 ms), defeating the timeout guard.
const maxClientTimeoutMillis = int64(math.MaxInt64) / int64(time.Millisecond)

// clientMillisToDuration converts a client-supplied timeout in milliseconds to
// a [time.Duration], overflow-safely. It returns (d, true) only when ms is
// strictly positive AND small enough that the nanosecond product does not
// overflow int64. A non-positive or overflowing ms returns (0, false), so the
// caller treats it as "unset" and falls back to the server default — never to a
// wrapped, non-positive duration (CWE-190). See #1484.
func clientMillisToDuration(ms int64) (time.Duration, bool) {
	if ms <= 0 || ms > maxClientTimeoutMillis {
		return 0, false
	}
	return time.Duration(ms) * time.Millisecond, true
}

// setBoltVersion records the Bolt protocol version agreed during handshake.
// Must be called once, immediately after proto.Negotiate, before any messages
// are processed. The version governs temporal-value encoding in RECORD messages
// (task #1434).
func (s *Session) setBoltVersion(v proto.Version) {
	s.boltVersion = v
}

// recordSink consumes one RECORD message produced by [Session.handlePull],
// encoding and writing it to the client connection immediately. An [*encodeError]
// reports a row that PackStream cannot carry: nothing of it was written, and the
// caller ends the stream with FAILURE. Any other error reports a failed or timed-out
// write; the failure is terminal for the connection — a partially written chunked
// message cannot be resumed — so the caller stops streaming and surfaces
// [errRecordWrite].
//
// Contract: a sink MUST consume the *proto.Record (and its Data slice)
// synchronously and retain no reference to either past its return. handlePull
// reuses one Record and one row buffer across the rows of a PULL (#1520), so a
// sink that buffered or deferred the record would observe it overwritten by the
// next row. The built-in sink (encode-and-write-now) honours this.
type recordSink func(*proto.Record) error

// errRecordWrite is the sentinel error returned by [Session.HandleMessage]
// when the installed record sink failed mid-stream. After a partial chunked
// write the connection framing is unrecoverable, so the serve loop must tear
// the connection down without attempting to write any further message.
var errRecordWrite = errors.New("bolt: record stream write failed")

// setRecordSink installs the per-connection record sink that
// [Session.handlePull] streams RECORD messages to (task #1350). It must be
// set before the session processes its first message and never changed
// afterwards; the session invokes the sink only from its single
// message-handling goroutine.
func (s *Session) setRecordSink(sink recordSink) {
	s.records = sink
}

// inFlightCount returns the number of Result cursors registered against this
// session that count toward the per-connection cap.
//
// Inside an explicit transaction the count is the total number of Result
// cursors appended to tx.results since BEGIN, regardless of whether they have
// been fully pulled (closed). Each RUN appends one cursor; the slice is only
// cleared on COMMIT or ROLLBACK. This bounds the total heap footprint of a
// transaction: a client that issues RUN+PULL in a tight loop without
// committing would otherwise accumulate an unbounded number of (closed but
// still referenced) Result objects.
//
// Outside a transaction there is at most one auto-commit cursor (s.result).
// The Bolt state machine already prevents a second auto-commit RUN before the
// first cursor is consumed, so the auto-commit path is not bounded by this
// counter; instead it returns 0 once s.result has been cleared by drainResult.
func (s *Session) inFlightCount() int {
	if s.txActive && s.tx != nil {
		return len(s.tx.results)
	}
	if s.result != nil {
		return 1
	}
	return 0
}

// randomID returns a 16-byte random hex string suitable for use as a session
// identifier in log messages.
func randomID() string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // rand.Read never fails on supported platforms
	return hex.EncodeToString(b[:])
}

// HandleMessage dispatches msg to the correct per-state handler and returns
// the response messages to send to the client.
//
// On an illegal state transition or internal error the session moves to
// FAILED and HandleMessage returns a single *proto.Failure response. The
// caller is responsible for encoding and sending all returned messages.
//
// When a record sink is installed (see [Session.setRecordSink]), the RECORD
// messages of a PULL are written through the sink as the cursor is iterated
// and are NOT part of the returned slice, which then carries only the
// trailing SUCCESS or FAILURE. A sink write failure is surfaced as an error
// wrapping [errRecordWrite]: the connection framing is unrecoverable and the
// caller must tear the connection down without writing anything further.
//
// # Observability
//
// Every call records a latency observation under
// "bolt.server.HandleMessage.message.<type>", the module's per-message Bolt
// histogram; see msgmetrics.go for the naming and for why the message type is
// carried in the name. The window is dispatch plus handler execution — it
// EXCLUDES the framing read that produced msg and the trailing response write
// the caller performs, and INCLUDES the RECORD writes a PULL streams through
// its own sink. It is emitted here, on the exported entry point, rather than in
// the serve loop, so a session driven directly through HandleMessage is
// observed on exactly the same terms as one driven over a socket.
func (s *Session) HandleMessage(ctx context.Context, msg any) ([]any, error) {
	// The observation covers every return path below, the context-cancellation
	// early return included. metrics.Time returns a value, so the deferred
	// value-receiver call is open-coded and allocates nothing.
	defer metrics.Time(msgLatencySeries[msgKindOf(msg)]).Stop()

	if s.state == StateReady {
		s.stored = false // the answer to the request before was sent
	}
	// A RESET that jumped the queue is pending (rmp #3718): every message ahead
	// of it is answered without being executed, before the context check, since
	// the jump-ahead may have cancelled ctx.
	if s.interrupt.pending.Load() > 0 {
		if resp, done := s.interruptedResponse(msg); done {
			return resp, nil
		}
	}

	// Propagate context cancellation before doing any work. failWith routes
	// through enterFailed, which reclaims any open explicit transaction even on
	// this early-return path that never reaches dispatch (#1312). A request for the
	// result of a write that is committed is served all the same (stored.go). So is a
	// RESET while another one waits: it needs no context, and the later one cancelled
	// this one (rmp #4157).
	_, isReset := msg.(*proto.Reset)
	overtaken := isReset && s.interrupt.pending.Load() > 0
	if err := ctx.Err(); err != nil && !overtaken && (!s.stored || s.state != StateStreaming) {
		return s.failWith("Neo.TransientError.General.RequestInterrupted", err.Error()), nil
	}

	// Every transition into FAILED reclaims any open explicit transaction at the
	// transition itself (see enterFailed): no further RUN/COMMIT can run in
	// FAILED, and RESET would discard the transaction anyway, so its writes — and
	// the engine writer serialisation it holds — must be released NOW rather than
	// lingering for the whole FAILED→RESET window (#1312). Reclaiming is funnelled
	// through enterFailed so it holds for every FAILED entry, including paths that
	// do not pass through here (the context-cancellation early return above) or
	// that set FAILED inline in a handler (the in-flight cap, a PULL cursor error,
	// a failed COMMIT). RESET/GOODBYE and the connection-teardown Close roll the
	// transaction back on their own idempotent paths.
	resp, err := s.dispatch(ctx, msg)
	s.syncInterruptArm()
	return resp, err
}

// dispatch routes msg to the correct per-state handler. It is the inner switch
// of [Session.HandleMessage].
func (s *Session) dispatch(ctx context.Context, msg any) ([]any, error) {
	// Before Bolt 5.4 TELEMETRY does not exist: answer as for any other message
	// the negotiated version does not define, in every state. The serve loop
	// never gets here — it refuses the message as undecodable (see
	// telemetrySupported) — but HandleMessage is exported. (rmp #3710)
	if _, ok := msg.(*proto.Telemetry); ok && !telemetrySupported(s.boltVersion) {
		return s.failWith("Neo.ClientError.Request.Invalid",
			fmt.Sprintf("unrecognised message type %T", msg)), nil
	}
	// Bolt v5: once an AUTHENTICATED connection is FAILED, a query/transaction
	// message is answered with IGNORED — not executed, not re-failed — until the
	// client RESETs (#1781). Scoped deliberately:
	//   - Only the request-phase messages (RUN/PULL/DISCARD/BEGIN/COMMIT/
	//     ROLLBACK/ROUTE, and TELEMETRY on 5.4+) are ignored. The specification
	//     is silent on TELEMETRY in FAILED; Neo4j's TelemetryMessage keeps the
	//     RequestMessage#isIgnoredWhenFailed default (true), and the Python and
	//     Java drivers pipeline TELEMETRY ahead of BEGIN/RUN (rmp #3710). The auth messages HELLO/LOGON/LOGOFF keep
	//     their dedicated handlers, which enforce the pre-auth/re-auth security
	//     gates (a failed HELLO / illegal LOGON in FAILED must FAIL, not be
	//     IGNORED — see the auth-bypass regression tests). RESET/GOODBYE escape
	//     FAILED (handled below and in Transition).
	//   - Only when s.authenticated: an UNAUTHENTICATED FAILED connection (e.g.
	//     a failed HELLO) keeps its hard FAILURE/terminal behaviour so a query
	//     can never be softly ignored into an auth bypass.
	// It also guarantees no write/DDL runs while an authenticated session is FAILED.
	if s.state == StateFailed && s.authenticated {
		switch msg.(type) {
		case *proto.Run, *proto.Pull, *proto.Discard, *proto.Begin,
			*proto.Commit, *proto.Rollback, *proto.Route, *proto.Telemetry:
			// A pending server-initiated termination (tx-timeout reap) is
			// delivered ONCE as a typed FAILURE on the first request-phase
			// message, so the client learns why the tx ended (#1784); subsequent
			// messages then IGNORE until RESET.
			if s.pendingTermErr != nil {
				f := s.pendingTermErr
				s.pendingTermErr = nil
				return []any{f}, nil
			}
			return []any{&proto.Ignored{}}, nil
		}
	}
	switch m := msg.(type) {
	case *proto.Hello:
		return s.handleHello(m)
	case *proto.Logon:
		return s.handleLogon(m)
	case *proto.Logoff:
		return s.handleLogoff()
	case *proto.Reset:
		return s.handleReset()
	case *proto.Goodbye:
		return s.handleGoodbye()
	case *proto.Run:
		return s.handleRun(ctx, m)
	case *proto.Pull:
		return s.handlePull(ctx, m)
	case *proto.Discard:
		return s.handleDiscard(m)
	case *proto.Begin:
		return s.handleBegin(ctx, m)
	case *proto.Commit:
		return s.handleCommit()
	case *proto.Rollback:
		return s.handleRollback()
	case *proto.Route:
		return s.handleRoute(m)
	case *proto.Telemetry:
		return s.handleTelemetry(m)
	default:
		return s.failWith("Neo.ClientError.Request.Invalid",
			fmt.Sprintf("unrecognised message type %T", msg)), nil
	}
}

// txOpened records that an explicit transaction has just been opened. It
// increments the [metricTxOpened] counter (the opened side of the
// open-transaction gauge derivation opened − closed) and arms [Session.txClosed]
// via the txAccounted flag so the transaction is counted closed exactly once.
// It is called once from [Session.handleBegin] at the single point a BEGIN
// successfully acquires the transaction.
func (s *Session) txOpened() {
	s.txAccounted = true
	incCounter(metricTxOpened)
}

// setMaxTxIdle sets the idle bound applied to an open explicit transaction.
// Non-positive values are ignored, which since rmp #2807 leaves the bound
// DISABLED: [DefaultMaxTxIdleTime] is 0 and a session starts with maxTxIdle at
// its zero value, so only an operator-supplied positive Options.MaxTxIdleTime
// arms the idle reaper. Intended for the server bootstrap.
func (s *Session) setMaxTxIdle(d time.Duration) {
	if d > 0 {
		s.maxTxIdle = d
	}
}

// setTxQuota installs the server-wide per-principal open-transaction cap. A nil
// quota leaves the session uncapped, which is the case for a session constructed
// directly in a unit test.
func (s *Session) setTxQuota(q *txQuota) { s.txQuota = q }

// setTxRegistry installs the server-wide open-transaction registry and records
// the client address to report in it. A nil registry leaves the session
// unregistered, which is the case for a session constructed directly in a unit
// test.
func (s *Session) setTxRegistry(r *txRegistry, remote string) {
	s.txReg = r
	s.remote = remote
}

// terminateSignal returns the channel the message loop selects on to learn that
// an operator has asked for the open transaction to be rolled back
// ([Server.TerminateTransaction]). It is created lazily so a session that is
// never registered allocates nothing.
func (s *Session) terminateSignal() <-chan struct{} {
	if s.terminate == nil {
		s.terminate = make(chan struct{}, 1)
	}
	return s.terminate
}

// requestTerminate is the callback the registry invokes for this session's
// transaction. It runs on the CALLER's goroutine — whichever one called
// Server.TerminateTransaction — and must therefore touch nothing a Session owns.
//
// It does exactly two things, both safe from another goroutine:
//
//   - cancels the transaction's context, which interrupts a statement already
//     executing rather than waiting for it to finish; and
//   - delivers a non-blocking signal that the session's own message loop selects
//     on, which is where the rollback actually happens.
//
// The split exists because a Session is single-threaded by contract: rolling
// back from the operator's goroutine would race the message loop. cancel is
// captured at BEGIN, so it is nil-safe here only if the transaction has already
// gone, in which case the signal is harmless.
func (s *Session) requestTerminate(cancel func()) {
	if cancel != nil {
		cancel()
	}
	select {
	case s.terminate <- struct{}{}:
	default: // a request is already pending; one rollback settles it
	}
}

// registerTx records the freshly-opened transaction in the server-wide registry
// and returns its id, or "" when no registry is installed. The id is stored on
// the session so every path that ends the transaction can unregister it.
func (s *Session) registerTx(mode string, cancel func()) {
	if s.txReg == nil {
		return
	}
	// Ensure the signal channel exists before the entry becomes reachable, so a
	// terminate arriving immediately cannot find a nil channel.
	_ = s.terminateSignal()
	id := s.txReg.nextID(s.id)
	s.txID = id
	// The entry is kept on the session as well as handed to the registry: it is how
	// reportTx reaches its own record without a map lookup under the registry's
	// process-global mutex.
	s.txEnt = newTxEntry(id, s.identity.Principal, s.remote, mode, s.state.String(),
		func() { s.requestTerminate(cancel) })
	s.txReg.register(s.txEnt)
}

// reportTx refreshes the registry's view of the open transaction: its state and,
// when query is non-empty, the statement it is running. Called after each
// message so a listing shows what the transaction is actually doing.
//
// It writes through the entry this session registered rather than looking the id
// up in the registry, so the highest-frequency operation on the registry — once
// per inbound message for as long as a transaction is open — takes no
// process-global lock and touches no cache line another session shares
// (rmp #2714). [txEntry.setStatus] then publishes nothing at all unless a field
// actually moved.
//
// This runs on the session's message loop and on no other goroutine, which is the
// single-writer discipline [txEntry] relies on.
func (s *Session) reportTx(query string) {
	if s.txEnt == nil {
		return
	}
	s.txEnt.setStatus(s.state.String(), query)
}

// unregisterTx removes the transaction from the registry. Idempotent, because
// several teardown paths may run for one transaction.
func (s *Session) unregisterTx() {
	if s.txReg == nil || s.txID == "" {
		return
	}
	s.txReg.unregister(s.txID)
	s.txID = ""
	s.txEnt = nil
	// Drain any terminate request that arrived for the transaction just ended, so
	// it cannot be observed against the NEXT one. The drain is complete because
	// txRegistry.terminate sends under the registry lock unregister just took: a
	// request for the ended transaction is already in the channel here, or was
	// never sent (rmp #3726).
	if s.terminate != nil {
		select {
		case <-s.terminate:
		default:
		}
	}
}

// idleBounded reports whether the session holds something MaxTxIdleTime reclaims:
// an open explicit transaction, or an open STREAMED autocommit result, which
// holds a read snapshot across PULL round trips (design decision D4). A
// materialised autocommit result holds no snapshot, so it arms no reclaim timer.
func (s *Session) idleBounded() bool {
	return s.txActive || (s.state == StateStreaming && s.result != nil && s.resultStreamed)
}

// touchTx pushes the idle deadline of an open explicit transaction forward by
// maxTxIdle. It is called once per inbound message, BEFORE dispatch, so that any
// message at all — not only one that succeeds — counts as the client still being
// present. A session with no open transaction clears the deadline instead.
func (s *Session) touchTx() {
	if !s.idleBounded() || s.maxTxIdle <= 0 {
		s.txIdleDeadline = time.Time{}
		return
	}
	s.txIdleDeadline = s.clk.Now().Add(s.maxTxIdle)
}

// acquireTxQuota reserves this session's per-principal open-transaction slot,
// returning an error when the principal is already at its cap. The slot is
// released by [Session.releaseTxQuota], which every transaction-teardown path
// reaches.
func (s *Session) acquireTxQuota() error {
	if s.txQuota == nil {
		return nil
	}
	principal := s.identity.Principal
	// Before acquire, which can take the slot and then panic in the metrics backend of
	// the host: the teardown gives it back.
	s.txQuotaHeld, s.txQuotaPrincipal = true, principal
	if err := s.txQuota.acquire(principal); err != nil {
		s.txQuotaHeld, s.txQuotaPrincipal = false, ""
		return err
	}
	return nil
}

// releaseTxQuota returns the slot acquired by [Session.acquireTxQuota]. It is
// idempotent, because one transaction may be torn down by several paths (a
// handler closing it followed by the connection-teardown rollback), and it
// releases under the principal captured at BEGIN so a LOGOFF in between cannot
// decrement the wrong name.
func (s *Session) releaseTxQuota() {
	if !s.txQuotaHeld {
		return
	}
	s.txQuotaHeld = false
	if s.txQuota != nil {
		s.txQuota.release(s.txQuotaPrincipal)
	}
	s.txQuotaPrincipal = ""
}

// txClosed records that the currently-open explicit transaction has ended,
// incrementing the [metricTxClosed] counter (the closed side of the
// open-transaction gauge derivation) exactly once per [Session.txOpened]. It is
// idempotent: it increments only when txAccounted is set, then clears the flag,
// so the several teardown paths that may run for one transaction (a handler
// closing it followed by the idempotent connection-teardown rollback) emit a
// single tx.closed. It is called from every path that ends an explicit
// transaction: COMMIT, ROLLBACK, RESET, GOODBYE, the FAILED-reclaim
// ([Session.abortTx]), and the connection teardown ([Session.Close]).
func (s *Session) txClosed() {
	// The quota slot, the registry entry and the idle deadline are released
	// unconditionally, not under the txAccounted guard: they must be freed even on
	// a path where the metric was already counted, and all three release
	// operations are idempotent. The quota comes last: it reports to the metrics
	// backend of the host, which can panic.
	s.unregisterTx()
	s.txIdleDeadline = time.Time{}
	// The transaction's parked streams end with it; their cursors are closed by
	// Tx.Commit/Rollback, which close every one of tx.results (rmp #3716).
	s.resetTxStreams()
	s.releaseTxQuota()
	if !s.txAccounted {
		return
	}
	s.txAccounted = false
	incCounter(metricTxClosed)
}

// abortTx drains any open result cursor and rolls back the session's explicit
// transaction, clearing all transaction state. It is the shared teardown for the
// FAILED-with-open-transaction path (post-dispatch) and the connection-teardown
// path ([Session.Close]). It is best-effort and idempotent: a nil tx is a no-op,
// and rolling back an already-finished engine transaction returns promptly. After
// abortTx the session holds no transaction and the engine writer serialisation is
// released.
//
// Each step runs also when the one before panics: all three report to the metrics
// backend of the host.
func (s *Session) abortTx() {
	defer func() {
		// Count the transaction closed (idempotent: a no-op when a prior COMMIT/
		// ROLLBACK/RESET/GOODBYE already counted it). This keeps the open-transaction
		// gauge balanced when abortTx is the path that ends the transaction (a FAILED
		// reclaim or a connection teardown that found the transaction still open).
		s.txActive = false
		s.txClosed()
	}()
	defer func() {
		if tx := s.tx; tx != nil {
			s.tx = nil
			_ = tx.Rollback() // best-effort rollback on failure/teardown; error not actionable
		}
	}()
	s.drainResult()
}

// Close tears the session down on connection teardown: it drains any open cursor
// and rolls back any open explicit transaction so the engine writer serialisation
// is released immediately rather than lingering until the GC finalises the
// leaked Result/transaction (#1309). It is safe to call exactly once from the
// connection handler's deferred cleanup on every exit path (clean close, read or
// write error, panic). Idempotent: a second call, or a call on a session with no
// open transaction, is a no-op.
//
// An explicit transaction still open at this point is an abnormal disconnect —
// the client dropped the connection (or hit an idle timeout, or the handler
// panicked) without sending COMMIT, ROLLBACK, or RESET. Close counts it as
// [metricTxAbandoned] before the rollback so an operator can distinguish a
// leaked transaction reclaimed here from one ended in an orderly way. This is
// the only site that emits tx.abandoned: a FAILED-transition reclaim (#1312)
// goes through [Session.abortTx] directly and is an in-session state change, not
// a disconnect, so it is not counted abandoned.
func (s *Session) Close() {
	defer s.abortTx() // also when the metrics backend of the host panics
	if s.tx != nil {
		incCounter(metricTxAbandoned)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Individual handlers
// ─────────────────────────────────────────────────────────────────────────────

func (s *Session) handleHello(m *proto.Hello) ([]any, error) {
	if s.state != StateNegotiation {
		return s.failTransition(&proto.Hello{})
	}

	// What the client says of the connection, whoever logs in on it.
	filter, err := notificationFilterOf(s.boltVersion, m.Extra, notificationFilter{})
	if err != nil {
		refused := s.failWith("Neo.ClientError.Request.Invalid", err.Error())
		s.state = StateDefunct // as after a failed login: HELLO is not repeated
		return refused, nil
	}
	s.connFilter = filter
	routing, _ := m.Extra["routing"].(map[string]packstream.Value)
	s.routingAddr = clientAddr(routing)

	// Bolt >= 5.1 split authentication out of HELLO into a dedicated LOGON
	// message: a 5.1+ driver sends a credential-less HELLO carrying only driver
	// metadata, then a LOGON carrying scheme/principal/credentials. Authenticating
	// the (empty) HELLO token against a credentialed AuthHandler would reject the
	// correctly-configured client before its LOGON is ever read. So on >= 5.1 the
	// server does NOT authenticate at HELLO and does NOT set authenticated;
	// HELLO(success) advances to the pre-LOGON StateAuthentication, from which only
	// LOGON/RESET/GOODBYE are legal and a successful LOGON reaches READY.
	// (task #1470)
	if authDeferredToLogon(s.boltVersion) {
		next, transErr := HelloTransition(s.state, s.boltVersion, true)
		if transErr != nil {
			return s.failTransition(m)
		}
		s.state = next
		return []any{&proto.Success{Metadata: s.helloSuccessMetadata()}}, nil
	}

	// Bolt <= 5.0 (and the white-box tests, which run at the zero-value version):
	// HELLO carries the credentials and authenticates inline, advancing to READY.
	scheme, _ := extractString(m.Extra, "scheme")
	principal, _ := extractString(m.Extra, "principal")
	credentials, _ := extractString(m.Extra, "credentials")
	m.Extra = nil // not kept while a slow handler runs: nobody is logged in yet

	id, err := s.auth.Authenticate(scheme, principal, credentials)
	if err != nil {
		// A failed HELLO terminates the connection: the client never reached an
		// authenticated state, so there is nothing to recover and no reason to
		// keep the socket open for a second attempt on the same connection. The
		// FAILURE is written by the serve loop before it observes DEFUNCT and
		// closes, so the client still learns why. Making the connection DEFUNCT
		// (rather than FAILED) also removes the historical "failed HELLO → RESET
		// → READY" bypass at its root. HELLO is legal only in NEGOTIATION before
		// any BEGIN, so no transaction or cursor can be open here; a raw state
		// set is correct (no enterFailed reclaim is needed). (task #1345)
		s.state = StateDefunct
		s.events.write(recordAuth, slog.LevelError, "bolt: authentication failed", err, slog.String("session", s.id))
		return []any{&proto.Failure{Code: authErrorCode(err), Message: s.sanitiseErr(err)}}, nil
	}
	s.identity = id
	s.authenticated = true

	next, transErr := HelloTransition(s.state, s.boltVersion, true)
	if transErr != nil {
		return s.failTransition(m)
	}
	s.state = next

	return []any{&proto.Success{Metadata: s.helloSuccessMetadata()}}, nil
}

// helloSuccessMetadata builds the SUCCESS metadata returned for a successful
// HELLO, identical for the inline-auth (<= 5.0) and deferred-auth (>= 5.1) paths.
func (s *Session) helloSuccessMetadata() map[string]packstream.Value {
	return map[string]packstream.Value{
		"server":        s.agent,
		"connection_id": s.id,
		"hints":         map[string]packstream.Value{},
		"bolt_agent":    map[string]packstream.Value{"product": serverProduct},
	}
}

func (s *Session) handleLogon(m *proto.Logon) ([]any, error) {
	// LOGON is legal only in the pre-LOGON StateAuthentication: after a
	// credential-less HELLO (Bolt >= 5.1) or after a LOGOFF. The Bolt 5.1
	// server-state specification admits LOGON in no other state, so a
	// re-authentication is LOGOFF then LOGON (tasks #1345, #1470, #3188).
	if s.state != StateAuthentication {
		return s.failTransition(m)
	}

	scheme, _ := extractString(m.Auth, "scheme")
	principal, _ := extractString(m.Auth, "principal")
	credentials, _ := extractString(m.Auth, "credentials")
	m.Auth = nil // as in handleHello

	id, err := s.auth.Authenticate(scheme, principal, credentials)
	if err != nil {
		// A failed authentication terminates the connection: the Bolt
		// specification's LOGON section says the server "responds with a FAILURE
		// message and immediately closes the connection". No transaction or cursor
		// can be open in StateAuthentication (LOGOFF reaches it only from READY),
		// so a raw state set is correct. The FAILURE is written by the serve loop
		// before it observes DEFUNCT and closes, so the client still learns why it
		// was rejected. (tasks #1470, #2556)
		s.identity = Identity{}
		s.authenticated = false
		s.state = StateDefunct
		s.events.write(recordAuth, slog.LevelError, "bolt: authentication failed", err, slog.String("session", s.id))
		return []any{&proto.Failure{Code: authErrorCode(err), Message: s.sanitiseErr(err)}}, nil
	}
	s.identity = id
	s.authenticated = true

	next, transErr := Transition(s.state, m, true)
	if transErr != nil {
		return s.failTransition(m)
	}
	s.state = next

	return []any{&proto.Success{Metadata: map[string]packstream.Value{}}}, nil
}

func (s *Session) handleLogoff() ([]any, error) {
	m := &proto.Logoff{}
	// LOGOFF is legal only in READY, where it logs the user off and enters
	// StateAuthentication to await a new LOGON. In any other state the Bolt 5.1
	// message specification (§"Request message LOGOFF") requires "a FAILURE
	// followed by immediate closure of the connection": enterFailed rolls back
	// any open transaction and drains any cursor (#1312), the session is
	// de-authorised, and DEFUNCT makes the serve loop write the FAILURE and
	// close. (tasks #1345, #1470, #3188)
	if s.state != StateReady {
		origin := s.state
		s.enterFailed()
		s.identity = Identity{}
		s.authenticated = false
		s.state = StateDefunct
		return []any{s.failure(&proto.Failure{
			Code:    "Neo.ClientError.Request.Invalid",
			Message: fmt.Sprintf("illegal message %T in state %s", m, origin),
		})}, nil
	}
	next, err := Transition(s.state, m, true)
	if err != nil {
		return s.failTransition(m)
	}
	s.state = next
	s.identity = Identity{}
	// LOGOFF de-authorizes the connection: a subsequent RUN/BEGIN/ROUTE must be
	// rejected until a fresh LOGON (or RESET+HELLO) re-authenticates. (task #1345)
	s.authenticated = false
	return []any{&proto.Success{Metadata: map[string]packstream.Value{}}}, nil
}

func (s *Session) handleReset() ([]any, error) {
	// RESET is valid from any non-DEFUNCT state.
	if s.state == StateDefunct {
		return s.failTransition(&proto.Reset{})
	}

	// RESET before the connection has reached READY — before HELLO
	// (NEGOTIATION) or before LOGON (AUTHENTICATION, after a credential-less
	// HELLO or a LOGOFF) — is refused: bolt/message.adoc, "Request message
	// RESET", §Server response FAILURE: "If RESET message is received before
	// the server enters a READY state, it should trigger a FAILURE followed by
	// immediate closure of the connection." No transaction or cursor can be
	// open in either state, and the connection is not authenticated there, so
	// DEFUNCT is set directly; the serve loop writes the FAILURE and closes
	// (the pattern of handleLogoff). (rmp #3713)
	if s.state == StateNegotiation || s.state == StateAuthentication {
		origin := s.state
		s.identity = Identity{}
		s.authenticated = false
		s.state = StateDefunct
		return []any{&proto.Failure{
			Code:    "Neo.ClientError.Request.Invalid",
			Message: fmt.Sprintf("illegal message %T in state %s", &proto.Reset{}, origin),
		}}, nil
	}

	// A RESET before the pending termination FAILURE was delivered discards it:
	// the client chose to recover rather than read the diagnostic (#1784).
	s.pendingTermErr = nil

	// Drain any open result cursor.
	s.drainResult()

	// Roll back and discard any active explicit transaction.
	if s.tx != nil {
		_ = s.tx.Rollback() // best-effort cleanup on reset
		s.tx = nil
		// Orderly end: count the transaction closed. Idempotent via txAccounted.
		s.txClosed()
	}

	s.txActive = false

	// RESET must never grant access that authentication has not. A connection
	// that has not completed a successful HELLO/LOGON and still reaches here —
	// one that entered FAILED before authenticating — returns to NEGOTIATION
	// — it awaits a successful HELLO and does NOT reach READY. Only an
	// authenticated connection clears, via the state machine, to READY. This
	// closes the pre-auth RESET authentication-bypass. (task #1345)
	if !s.authenticated {
		s.state = StateNegotiation
		return []any{&proto.Success{Metadata: map[string]packstream.Value{}}}, nil
	}

	next, err := Transition(s.state, &proto.Reset{}, true)
	if err != nil {
		return s.failTransition(&proto.Reset{})
	}
	s.state = next

	return []any{&proto.Success{Metadata: map[string]packstream.Value{}}}, nil
}

func (s *Session) handleGoodbye() ([]any, error) {
	s.drainResult()
	if s.tx != nil {
		_ = s.tx.Rollback() // best-effort cleanup on goodbye
		s.tx = nil
		// Orderly end: count the transaction closed. Idempotent via txAccounted.
		s.txClosed()
	}
	s.state = StateDefunct
	// No response is sent for GOODBYE.
	return nil, nil
}

func (s *Session) handleRun(ctx context.Context, m *proto.Run) ([]any, error) {
	// Authentication gate: a connection that has not completed a successful
	// HELLO/LOGON (or was de-authorized by LOGOFF) must never execute a query,
	// even if it has somehow reached a READY/TX_READY state. This is the
	// defence-in-depth complement to the state-machine and RESET fixes for the
	// pre-auth bypass (task #1345). failTransition answers FAILURE and closes
	// the connection, so the client is told the message was rejected.
	if !s.authenticated {
		return s.failTransition(m)
	}
	// RUN in TX_STREAMING opens a further stream of the transaction
	// (bolt/server-state.adoc §TX_STREAMING; rmp #3709 DECISION 6625, rmp
	// #3716). In STREAMING (autocommit) it stays a protocol error.
	if s.state != StateReady && s.state != StateTxReady && s.state != StateTxStreaming {
		return s.failTransition(m)
	}

	// Per-connection in-flight cursor cap. The Bolt v5 state machine
	// already prevents two auto-commit RUNs from co-existing (a
	// second RUN is illegal in StateStreaming), but inside an
	// explicit transaction every RUN appends a cursor to tx.results
	// that is not closed until COMMIT/ROLLBACK — streams left open by a RUN
	// in TX_STREAMING included. Without the cap a
	// long-running transaction can accumulate an unbounded number
	// of cursors, each holding operator state.
	if n := s.inFlightCount(); n >= s.maxInFlight {
		// The cap is only reachable inside an explicit transaction (it counts
		// cursors appended to tx.results); enterFailed reclaims that transaction
		// so the writer serialisation is not held until RESET (#1312).
		s.enterFailed()
		return []any{&proto.Failure{
			Code:    "Neo.ClientError.General.LimitExceeded",
			Message: fmt.Sprintf("bolt: per-connection in-flight cursor cap reached (cap=%d, open=%d); commit/rollback or pull/discard before issuing more queries", s.maxInFlight, n),
		}}, nil
	}

	if !s.txActive {
		if refused := s.checkBookmarks(m.Extra); refused != nil {
			return refused, nil
		}
	}

	// The client's timeout for this autocommit statement ([runClientTimeout]):
	// it applies to this RUN only, and the server-side cap (maxStmtTimeout)
	// clamps it. When the client supplies no timeout but maxStmtTimeout is set,
	// the cap is applied unconditionally.
	// Resolve the effective wall-clock bound for this autocommit statement. A
	// client-supplied timeout wins; otherwise the server default applies, which
	// since rmp #2807 is 0 — no bound. #1828 added that default as a mandatory
	// finite floor precisely because an authenticated client can pin a CPU core
	// with a super-linear-runtime / single-row-result query (e.g. a disconnected
	// multi-pattern Cartesian product) whose result-row and byte caps never fire;
	// rmp #2807 removed the floor to match PostgreSQL's statement_timeout, and
	// [DefaultStatementTimeout] records what that costs and what still bounds it.
	// The bound here governs only the autocommit RunAny path below (an explicit
	// transaction carries its own deadline installed at BEGIN and ignores
	// runCtx).
	effective := resolveStmtTimeout(runClientTimeout(m.Extra), s.defaultStmtTimeout, s.maxStmtTimeout)

	// The access mode, the notification filter and the database of an autocommit
	// statement. Inside an explicit transaction BEGIN already recorded them, and
	// what a RUN says of them counts for nothing (rmp #2172, #4161).
	readOnly := false
	if !s.txActive {
		mode, err := accessModeOf(m.Extra)
		if err != nil {
			return s.failWith("Neo.ClientError.Request.Invalid", err.Error()), nil
		}
		readOnly = mode == boltAccessModeRead
		filter, err := notificationFilterOf(s.boltVersion, m.Extra, s.connFilter)
		if err != nil {
			return s.failWith("Neo.ClientError.Request.Invalid", err.Error()), nil
		}
		s.filter = filter
		if impersonationRequested(m.Extra) {
			return s.failUnsupportedImpersonation(), nil
		}
		if impersonationRequested(m.Extra) {
			return s.failUnsupportedImpersonation(), nil
		}
		s.selectDatabaseFrom(m.Extra)
	}

	// Build execution context with optional deadline. The cancel is NOT deferred
	// here: the deadline must remain armed through the subsequent PULL/DISCARD
	// drain, because a streamed read runs there, so it is stored on the session and
	// fired by drainResult when the cursor closes. Cancelling at handleRun return —
	// as a defer would — ends the read early, surfacing a spurious "context
	// canceled" on PULL (#1828 follow-up). An autocommit write has ended by the
	// time its RUN is answered (stored.go).
	runCtx := ctx
	var cancel context.CancelFunc
	if effective > 0 {
		runCtx, cancel = context.WithTimeout(ctx, effective)
	}

	// m.Parameters is map[string]packstream.Value, and packstream.Value is an
	// alias of any, so it already IS a map[string]any — pass it straight to the
	// engine instead of copying it per RUN (#1521). RunAny and tx.Run consume it
	// read-only: BindParams converts it once into the engine's internal form and
	// retains no reference to the map, and no engine path writes to it. The map
	// is freshly decoded per message and used only on this single message-loop
	// goroutine, so there is no aliasing or concurrency hazard. The explicit
	// conversion fails to compile (flagging the maintainer) if Value ever stops
	// being an alias.
	// The parameters stay charged to the inbound budget until the result ends.
	charge := runCharge(m)
	if !s.inbound.TryReserve(charge) {
		if cancel != nil {
			cancel()
		}
		f := inboundFailure(s.inbound, charge)
		return s.failWith(f.Code, f.Message), nil
	}
	defer func() { s.inbound.Release(charge) }() // 0 once the open result has it
	if isShowDefaultDatabase(m.Query) {
		m.Query, m.Parameters = showDefaultDatabaseQuery, s.showDefaultDatabaseParams()
	}
	params := map[string]any(m.Parameters)
	// Temporal parameters arrive as PackStream Structs, which BindParams does not
	// know; convert them to expr temporals first (rmp #2200). In place, for the
	// same ownership reasons as above.
	decodeTemporalParams(m.Parameters)
	// The engine converts the parameters; nothing here may keep the original
	// reachable while the statement runs.
	m.Parameters = nil

	var (
		result   *cypher.Result
		runErr   error
		streamed bool
	)
	if s.txActive && s.tx != nil {
		// Run inside the explicit transaction so that index-buffer writes are
		// scoped to the transaction lifecycle (commit/rollback in tx.go).
		s.autocommitStmt = false
		result, runErr = s.tx.Run(m.Query, params)
	} else {
		s.autocommitStmt = true
		// Autocommit mode (or defensive fallback when txActive is unexpectedly
		// false in StateTxReady): route through RunAny so that reads take the
		// lock-free Engine.Run path and, since rmp #2306, not even writes acquire a single-writer
		// lock via Engine.RunInTx. Routing all autocommit queries through
		// RunInTxAny would block a read-only session behind any open explicit
		// write transaction, violating the 'readers do not block writers where
		// avoidable' mandate (task #1432).
		// A reading statement is streamed (rmp #1826): the Result keeps the
		// statement's snapshot and operator tree open across PULL round trips and
		// produces rows as they are pulled, so a large result is never held in
		// memory whole. A writing statement is materialised as before.
		// In access mode "r" a statement that writes is refused before it runs
		// (rmp #4161).
		if readOnly {
			result, runErr = s.csess.RunAnyReadStreamed(runCtx, m.Query, params)
		} else {
			result, runErr = s.csess.RunAnyStreamed(runCtx, m.Query, params)
		}
		if runErr == nil {
			// Encode nodes and relationships straight from the statement's
			// snapshot instead of boxing them per row (rmp #1825); every row is
			// then validated with CheckRow before it is sent.
			// It reports whether the Result is streamed, which decides whether
			// MaxTxIdleTime bounds it (design decision D4).
			streamed = result.ReadEntitiesDirectly()
		}
	}

	// A statement a RESET interrupted mid-pipeline carries the cancellation in
	// its Result, which would surface only at the PULL the RESET makes IGNORED;
	// it answers FAILURE here instead (rmp #3718).
	if runErr == nil {
		if err := s.interruptedRun(result); err != nil {
			_ = result.Close() // the statement was stopped; nothing will be pulled
			result, runErr = nil, err
		}
	}
	// So does an autocommit write that failed: it has ended, and nothing of it is stored but the
	// batches that its error names. The SUCCESS of its RUN therefore says that it is stored (stored.go).
	if runErr == nil && s.autocommitStmt && !streamed {
		if err := result.Err(); err != nil && cypher.QueryHasWritingClause(m.Query) {
			_ = result.Close() // nothing will be pulled
			result, runErr = nil, err
		}
	}

	next, transErr := Transition(s.state, m, runErr == nil)
	if transErr != nil {
		if result != nil {
			_ = result.Close() // best-effort close on unexpected path
		}
		if cancel != nil {
			cancel() // no PULL will follow; release the deadline now
		}
		return s.failTransition(m)
	}
	// A statement that failed to execute inside an explicit transaction computes
	// next == StateFailed; transitionTo routes that through enterFailed so the
	// transaction is rolled back and the writer serialisation released NOW rather
	// than held until the client's RESET (#1312).
	s.transitionTo(next)

	if runErr != nil {
		if cancel != nil {
			cancel() // statement failed; no PULL will follow, release the deadline
		}
		s.events.write(recordStatement, slog.LevelError, "bolt: query execution failed", runErr, slog.String("session", s.id))
		return []any{s.errFailure(runErr)}, nil
	}

	// Inside an explicit transaction a stream still open from an earlier RUN is
	// parked, and the new one gets the transaction's next qid (rmp #3716).
	if s.txActive {
		if s.result != nil {
			s.parkActive()
		}
		s.resultQID = s.nextQID
		s.latestQID = s.nextQID
		s.nextQID++
	}
	s.result = result
	s.resultCharge, charge = charge, 0
	s.resultStreamed = streamed
	s.columns = result.Columns()
	s.hadRows = false
	// A statement with counters is a write, or a schema change, and has ended.
	s.stored = s.autocommitStmt && result.Counters() != nil
	// Hand the deadline's cancel to the session so it stays armed across the
	// PULL/DISCARD drain and is fired by drainResult when the cursor closes.
	s.resultCancel = cancel

	meta := map[string]packstream.Value{
		"fields": stringsToValues(s.columns),
		// The driver reads `db` from the RUN SUCCESS to pin the connection's
		// home database, and from the terminal PULL/DISCARD SUCCESS to build
		// ResultSummary.Database(). Both are sent (rmp #2172).
		"db": s.databaseName(),
	}
	// qid is the server-assigned statement id of an explicit transaction
	// (bolt/message.adoc RUN §SUCCESS). An autocommit RUN omits it, as Neo4j
	// does (AbstractMetadataAwareResponseHandler#onStatementPrepared): -1 is a
	// PULL/DISCARD argument, not an id (rmp #3709 FINDING 6633).
	if s.txActive {
		meta["qid"] = s.resultQID
	}
	return []any{&proto.Success{Metadata: meta}}, nil
}

// pull loop has context cancellation, cursor error, has_more peek, and state transition branches; complexity is irreducible.
func (s *Session) handlePull(ctx context.Context, m *proto.Pull) ([]any, error) {
	if s.state != StateStreaming && s.state != StateTxStreaming {
		return s.failTransition(m)
	}
	// qid -1 names the latest stream; any other qid the stream RUN assigned it
	// (rmp #3716). A qid naming no open stream must FAIL rather than be served
	// against another one (#1783).
	if !s.selectStream(m.QID) {
		return s.failWith("Neo.ClientError.Request.Invalid",
			fmt.Sprintf("no such query: qid %d", m.QID)), nil
	}

	n := m.N
	if n == 0 {
		n = -1 // treat 0 as "pull all" for safety
	}

	var responses []any
	fetched := int64(0)

	// On the streaming-sink path the sink encodes-and-writes each RECORD
	// synchronously before handlePull advances to the next row (the serve loop's
	// task #1350 path: setRecordSink -> writeResponse -> sendResponse consumes
	// rec.Data on the calling goroutine and retains nothing). So a single row
	// buffer and Record can be reused across the whole PULL instead of
	// allocating both per row (#1520). The buffered path (no sink — sessions
	// driven directly through HandleMessage) retains every RECORD in responses,
	// so it must keep allocating a fresh row per record.
	streaming := s.records != nil
	var (
		rowBuf    []packstream.Value
		streamRec proto.Record
	)
	if streaming {
		rowBuf = make([]packstream.Value, len(s.columns))
	}

	// emit hands one RECORD to the streaming sink when one is installed, reusing
	// streamRec/rowBuf; otherwise it buffers a freshly-allocated RECORD.
	// Streaming per row adds no write amplification — the buffered path also
	// issued one chunked write per RECORD after the handler returned; only the
	// timing changes — and the blocking write is the backpressure that keeps a
	// slow reader from forcing the whole page into memory. See failRecord for
	// what a sink error means.
	emit := func(row []packstream.Value) error {
		if streaming {
			streamRec.Data = row
			return s.records(&streamRec)
		}
		responses = append(responses, &proto.Record{Data: row})
		return nil
	}

	// newRow returns the buffer to fill for the next streamed row: the reused
	// rowBuf when streaming, or a fresh slice when buffering (a buffered RECORD
	// is retained in responses, so it must not alias rowBuf). The has_more peek
	// below always allocates fresh because the peeked row outlives this PULL.
	newRow := func() []packstream.Value {
		if streaming {
			return rowBuf
		}
		return make([]packstream.Value, len(s.columns))
	}

	// Emit the pre-fetched row from a previous partial PULL, if any.
	if s.peeked != nil {
		row := *s.peeked
		s.peeked = nil
		if err := emit(row); err != nil {
			return s.failRecord(err)
		}
		fetched++
	}

	for n <= 0 || fetched < n {
		// The rows of a write that is committed are in memory; only a RESET of the client
		// itself stops them (stored.go).
		if ctx.Err() != nil && (!s.stored || s.interrupt.pending.Load() > 0) {
			// enterFailed drains the cursor and rolls back any open explicit
			// transaction (TX_STREAMING), releasing the writer serialisation (#1312).
			s.enterFailed()
			return []any{s.failure(&proto.Failure{Code: codeRequestInterrupted, Message: ctx.Err().Error()})}, nil
		}
		if !s.result.Next() {
			break
		}
		// Read the row positionally (#1499): the engine result is always
		// materialised, so ValueAt reads the column-oriented backing store
		// directly and never builds the per-row map that Record() would. row is
		// the reused streaming buffer or a fresh slice (#1520, see newRow).
		row := newRow()
		var fillErr error
		if streaming {
			// The sink consumes each row synchronously and retains nothing, so
			// an all-scalar row is stored raw and encoded via the typed writers,
			// skipping the per-cell any re-box (#1838; see fillRowRawScalar).
			fillErr = fillRowRawScalar(row, s.result, s.boltVersion.Major)
		} else {
			fillErr = fillPackRow(row, s.result, s.boltVersion.Major)
		}
		if fillErr != nil {
			// An entity's properties could not be read (rmp #3471): the row is
			// incomplete, so it is not sent and the stream ends with FAILURE.
			return s.streamFailure(fillErr), nil
		}
		// The row's entities were read after Next validated the snapshot;
		// validate again before the row leaves (rmp #1825). A failure ends the
		// stream and is reported by the Err check below.
		if s.result.CheckRow() != nil {
			break
		}
		if err := emit(row); err != nil {
			return s.failRecord(err)
		}
		fetched++
	}

	if err := s.result.Err(); err != nil {
		// enterFailed drains the cursor and rolls back any open explicit
		// transaction (TX_STREAMING), releasing the writer serialisation (#1312).
		s.enterFailed()
		s.events.write(recordStream, slog.LevelError, "bolt: result stream error", err, slog.String("session", s.id))
		return []any{s.errFailure(err)}, nil
	}

	// Peek ahead to determine has_more: attempt to read one more row from the
	// cursor. If the peek succeeds, we store it for the next PULL call and
	// report has_more=true. This is the approach specified in the Bolt v5 spec.
	var hasMore bool
	if n > 0 && fetched == n {
		// Only peek when we might have hit the n-row limit; pull-all (n≤0) or
		// early-termination (fetched < n) are always exhausted.
		if s.result.Next() {
			row := make([]packstream.Value, len(s.columns))
			if err := fillPackRow(row, s.result, s.boltVersion.Major); err != nil {
				return s.streamFailure(err), nil
			}
			if s.result.CheckRow() == nil {
				s.peeked = &row
				hasMore = true
			}
		}
		// A streamed result can fail on the row after the page (rmp #1826): a
		// runtime error, a cap or a revocation met by the peek must end the
		// stream with FAILURE, not with a SUCCESS that says nothing remains.
		if err := s.result.Err(); err != nil {
			s.enterFailed()
			s.events.write(recordStream, slog.LevelError, "bolt: result stream error", err, slog.String("session", s.id))
			return []any{s.errFailure(err)}, nil
		}
	}

	s.hadRows = s.hadRows || fetched > 0

	// Capture any plan-time notifications (e.g. a Cartesian-product warning,
	// #1483) before draining the cursor; they are reported in the terminal PULL
	// SUCCESS metadata, as Neo4j does.
	meta := map[string]packstream.Value{
		"has_more": hasMore,
	}
	var stats map[string]packstream.Value
	var planMeta, profileMeta map[string]packstream.Value
	if !hasMore && s.result != nil {
		s.notificationMeta(meta)
		// Capture the write statistics BEFORE drainResult nils the cursor (#2190).
		// This is the SUCCESS the driver turns into the ResultSummary, so it is the
		// only place the counters can reach the client.
		stats = resultStats(s.result.Counters())
		// Same window, same reason, for the plan an EXPLAIN / PROFILE statement
		// captured (rmp #2721): the driver builds ResultSummary.Plan()/Profile()
		// from THIS message, and drainResult is about to drop the cursor holding
		// the tree.
		planMeta, profileMeta = resultPlanMetadata(s.result)
	}

	// Transition state based on has_more.
	next, transErr := StreamingTransition(s.state, hasMore)
	if transErr != nil {
		return s.failTransition(m)
	}
	next = s.afterStreamEnd(next)
	if !hasMore {
		s.drainResult() // close and nil the cursor
		s.peeked = nil
	}
	s.state = next

	if !hasMore {
		// The bookmark is minted HERE for an autocommit statement, and OMITTED
		// inside an explicit transaction (rmp #2563).
		//
		// The Bolt specification puts this field under "Autocommit Transaction
		// only": for an explicit transaction the bookmark belongs on the COMMIT
		// SUCCESS. Publishing s.bookmark unconditionally produced two wrong
		// answers — the EMPTY string on a fresh session's autocommit write, since
		// nothing but handleCommit ever assigned it, and the PREVIOUS
		// transaction's token verbatim once an explicit commit had happened, which
		// is worse because a driver cannot tell it is stale and chains causality
		// on it.
		//
		// The autocommit statement has already committed by the time this SUCCESS
		// is written — csess.RunAny commits internally — so a token minted here
		// names work that is durable, not work in flight.
		if s.autocommitStmt {
			s.bookmark = s.nextBookmark()
			meta["bookmark"] = s.bookmark
		}
		// This is the SUCCESS the driver turns into the ResultSummary, so `db`
		// must be here or ResultSummary.Database() hands back a nil
		// DatabaseInfo and summary.Database().Name() panics (rmp #2172).
		meta["db"] = s.databaseName()
		// Omit stats entirely when the statement changed nothing, as Neo4j does: the
		// driver's successStats returns nil for an empty map, so a read-only query's
		// SUCCESS is unchanged by #2190.
		if len(stats) > 0 {
			meta["stats"] = stats
		}
		// At most one of the two is ever non-nil; a statement with no EXPLAIN /
		// PROFILE prefix publishes neither, leaving its SUCCESS byte-identical to
		// what it was before rmp #2721.
		if planMeta != nil {
			meta["plan"] = planMeta
		}
		if profileMeta != nil {
			meta["profile"] = profileMeta
		}
	}
	responses = append(responses, &proto.Success{Metadata: meta})
	return responses, nil
}

func (s *Session) handleDiscard(m *proto.Discard) ([]any, error) {
	if s.state != StateStreaming && s.state != StateTxStreaming {
		return s.failTransition(m)
	}
	// As in handlePull: qid -1 names the latest stream, any other qid the
	// stream RUN assigned it; a qid naming no open stream fails (#1783, #3716).
	if !s.selectStream(m.QID) {
		return s.failWith("Neo.ClientError.Request.Invalid",
			fmt.Sprintf("no such query: qid %d", m.QID)), nil
	}

	// Defense-in-depth: if the open cursor already carries a statement error,
	// treat DISCARD like a failure so the client is notified rather than
	// receiving a spurious SUCCESS. enterFailed drains the cursor and reclaims
	// any open explicit transaction.
	if s.result != nil {
		if stmtErr := s.result.Err(); stmtErr != nil {
			s.drainResult()
			s.enterFailed()
			return []any{s.errFailure(stmtErr)}, nil
		}
	}

	// Honour the n (fetch-size) field: discard up to n records and report
	// has_more if more remain, mirroring handlePull (#1787). n <= 0 means
	// "discard all". Records are dropped, not emitted.
	n := m.N
	if n == 0 {
		n = -1
	}
	discarded := int64(0)
	if s.peeked != nil { // a row pre-fetched by a prior PULL/DISCARD counts as discarded
		s.peeked = nil
		discarded++
	}
	for n <= 0 || discarded < n {
		if !s.result.Next() {
			break
		}
		discarded++
	}
	if err := s.result.Err(); err != nil {
		s.enterFailed()
		s.events.write(recordStream, slog.LevelError, "bolt: result stream error", err, slog.String("session", s.id))
		return []any{s.errFailure(err)}, nil
	}

	// Peek ahead to determine has_more only when we stopped at the n limit
	// (n <= 0 discarded everything). The peeked row is retained for the next
	// PULL/DISCARD, exactly as handlePull does.
	var hasMore bool
	if n > 0 && discarded == n {
		if s.result.Next() {
			row := make([]packstream.Value, len(s.columns))
			if err := fillPackRow(row, s.result, s.boltVersion.Major); err != nil {
				return s.streamFailure(err), nil
			}
			if s.result.CheckRow() == nil {
				s.peeked = &row
				hasMore = true
			}
		}
		// As in handlePull: an error met by the peek ends the stream with FAILURE.
		if err := s.result.Err(); err != nil {
			s.enterFailed()
			s.events.write(recordStream, slog.LevelError, "bolt: result stream error", err, slog.String("session", s.id))
			return []any{s.errFailure(err)}, nil
		}
	}

	s.hadRows = s.hadRows || discarded > 0

	next, transErr := StreamingTransition(s.state, hasMore)
	if transErr != nil {
		return s.failTransition(m)
	}
	next = s.afterStreamEnd(next)
	meta := map[string]packstream.Value{"has_more": hasMore}
	// Capture the write statistics BEFORE drainResult nils the cursor (#2190). A
	// DISCARD still applied the statement's writes — it only discards the ROWS — so its
	// terminal SUCCESS must report them, exactly as a PULL's does.
	var stats map[string]packstream.Value
	var planMeta, profileMeta map[string]packstream.Value
	if !hasMore && s.result != nil {
		// A DISCARD before Bolt 5.6 never carried `notifications`.
		if statusesSupported(s.boltVersion) {
			s.notificationMeta(meta)
		}
		stats = resultStats(s.result.Counters())
		// A DISCARD terminates the stream, so the driver builds its ResultSummary
		// from this SUCCESS: the captured plan must reach it here too, or a client
		// that DISCARDed a PROFILE would get a summary with no profile in it
		// (rmp #2721).
		planMeta, profileMeta = resultPlanMetadata(s.result)
	}
	if !hasMore {
		s.drainResult()
		s.peeked = nil
	}
	s.state = next

	if !hasMore {
		// Same contract as the PULL terminal SUCCESS; see the note there (rmp #2563).
		if s.autocommitStmt {
			s.bookmark = s.nextBookmark()
			meta["bookmark"] = s.bookmark
		}
		// A DISCARD terminates the stream just as a PULL does, and the driver
		// builds its ResultSummary from whichever SUCCESS ends it (rmp #2172).
		meta["db"] = s.databaseName()
		if len(stats) > 0 {
			meta["stats"] = stats
		}
		if planMeta != nil {
			meta["plan"] = planMeta
		}
		if profileMeta != nil {
			meta["profile"] = profileMeta
		}
	}
	return []any{&proto.Success{Metadata: meta}}, nil
}

func (s *Session) handleBegin(ctx context.Context, m *proto.Begin) ([]any, error) {
	// Authentication gate (see handleRun): an unauthenticated connection must
	// not open a transaction. (task #1345)
	if !s.authenticated {
		return s.failTransition(m)
	}
	if s.state != StateReady {
		return s.failTransition(m)
	}
	// Nested BEGIN (txActive already true) must be rejected.
	// Every refusal below enters FAILED through failWith (rmp #3187): a driver
	// pipelines BEGIN, RUN and PULL, and a refused BEGIN that left the session in
	// READY let the RUN execute and commit in autocommit, outside the transaction
	// the client asked for. FAILED makes that RUN IGNORED until RESET. The
	// transaction-quota refusal further down does the same.
	if s.txActive {
		return s.failWith("Neo.ClientError.Statement.SemanticError",
			"nested transactions are not supported"), nil
	}

	if refused := s.checkBookmarks(m.Extra); refused != nil {
		return refused, nil
	}

	// Determine the effective transaction timeout. Precedence: the
	// client-supplied tx_timeout if present, else the server default
	// (defaultTxTimeout). The server-side statement cap (maxStmtTimeout), when
	// set, clamps the result so a client can never request a longer hold than the
	// operator permits.
	//
	// The result may legitimately be ZERO — no total bound at all — and since
	// rmp #2807 that is the DEFAULT: defaultTxTimeout is seeded from
	// [DefaultTxTimeout], which is 0. A finite bound was mandatory when an
	// explicit transaction held the engine's writer serialisation from BEGIN
	// until COMMIT/ROLLBACK and one stalled client blocked every other writer
	// (#1302); rmp #2305 retired that hold, so what an unfinished transaction now
	// costs is memory and one reclamation-horizon slot. See [DefaultTxTimeout].
	effective := s.defaultTxTimeout
	if v, ok := m.Extra["tx_timeout"]; ok {
		if ms, ok := v.(int64); ok {
			// Convert overflow-safely (#1484). A non-positive or overflowing
			// tx_timeout (e.g. 1<<62 → product 0, or math.MaxInt64 → negative)
			// is treated as "unset" and leaves the server default in place,
			// rather than wrapping to a non-positive duration that would leave
			// txDeadline zero and disarm the writer-lock reaper.
			if d, ok := clientMillisToDuration(ms); ok {
				effective = d
			}
		}
	}
	if s.maxStmtTimeout > 0 && (effective <= 0 || effective > s.maxStmtTimeout) {
		effective = s.maxStmtTimeout
	}

	// Determine transaction mode (default: "w" when the key is absent).
	//
	// AN UNRECOGNISED VALUE IS REFUSED, NOT COERCED (rmp #2564). This read used
	// to be `if modeStr == "r" { mode = "r" }`, so every other value — "R",
	// "read", or a non-string — fell through to the WRITE default: a client that
	// asked for read-only silently received write authority and its writes
	// succeeded. That is a fail-open coercion on a field this server treats as a
	// capability restriction, and the project's fail-stop-never-fail-silent rule
	// forbids it.
	//
	// The Bolt specification is SILENT on invalid mode values, and frames `mode`
	// as a routing hint — "what kind of server the RUN message is targeting" —
	// rather than as authorisation. GoGraph gives it the stronger meaning: mode
	// "r" makes the transaction read-only and refuses writes. A token this server
	// does not understand therefore must not be resolved in the MORE privileged
	// direction, and refusing is what tells the client at the BEGIN rather than
	// through a puzzling write refusal later.
	//
	// Compatibility risk is low by construction: the official drivers send
	// exactly "r" or "w", so a refusal can only reach a client that is today
	// receiving write authority it did not ask for.
	mode, err := accessModeOf(m.Extra)
	if err != nil {
		return s.failWith("Neo.ClientError.Request.Invalid", err.Error()), nil
	}
	filter, err := notificationFilterOf(s.boltVersion, m.Extra, s.connFilter)
	if err != nil {
		return s.failWith("Neo.ClientError.Request.Invalid", err.Error()), nil
	}
	s.filter = filter

	// Record the client's database selection for the whole transaction: inside an
	// explicit transaction the driver sends `db` on BEGIN only, never on the
	// subsequent RUNs (rmp #2172).
	s.selectDatabaseFrom(m.Extra)

	// Open the engine transaction rooted at the CONNECTION context (so a dropped
	// connection or a server shutdown cancels an in-flight statement) bounded by
	// the effective timeout. A failure here (e.g. an already-cancelled context)
	// leaves the session in READY with no open transaction.
	//
	// This used to say "BeginTx acquires the engine writer serialisation". It does
	// not, and has not since rmp #2306: Engine.beginTxSession acquires no writer
	// mutex (cypher/exectx.go, "NO writer serialisation is acquired"), because
	// holding one across client think-time made a paused client block every other
	// writer in the process. Concurrency control is MVCC — two transactions
	// overlap and a genuine collision is refused by per-object detection rather
	// than prevented by exclusion.
	tx, err := newTx(ctx, s.eng, s.csess, mode, effective)
	if err != nil {
		// newTx failed before acquiring any resources (s.tx is still nil), so
		// enterFailed has no transaction to reclaim here; it is used for the single
		// FAILED-entry invariant (#1312).
		s.enterFailed()
		s.events.write(recordBegin, slog.LevelError, "bolt: begin transaction failed", err, slog.String("session", s.id))
		return []any{&proto.Failure{
			Code:    FailureCode(err),
			Message: s.sanitiseErr(err),
		}}, nil
	}

	s.tx = tx // from here on Close ends it, also after a panic of a hook of the host

	// Reserve this principal's open-transaction slot now that the transaction is
	// genuinely OPEN. The order matters: reserving BEFORE newTx would count BEGINs
	// merely QUEUED on the writer serialisation, which is a different quantity
	// from the one Options.MaxOpenTxPerPrincipal documents and would reject a
	// legitimate burst of concurrent BEGINs from one principal (rmp #2175). The
	// slot is released by txClosed, which every teardown path reaches.
	if qerr := s.acquireTxQuota(); qerr != nil {
		_ = tx.Rollback() // best-effort cleanup; error not actionable
		s.tx = nil
		incCounter(metricTxQuotaRejected)
		s.events.write(recordTxQuota, slog.LevelWarn, "bolt: BEGIN refused; principal is at its open-transaction cap", qerr,
			slog.String("session", s.id))
		// The refusal ENTERS FAILED, like every other BEGIN refusal (rmp #3187,
		// superseding rmp #2561's READY). A driver pipelines BEGIN, RUN and PULL; a
		// refusal that left the session in READY let the RUN execute and commit in
		// autocommit, outside the transaction the client asked for. In FAILED that
		// RUN is IGNORED, and the retry costs the client one RESET.
		//
		// The code stays TRANSIENT (rmp #2561): a cap is back-pressure that frees
		// itself when another of the principal's transactions closes, so a driver
		// must retry. Neo.TransientError.Transaction.MaximumTransactionLimitReached is
		// Neo4j's own code for exactly this ("unable to start new transaction since
		// the maximum number of concurrently executing transactions is reached");
		// Neo.ClientError.General.LimitExceeded, used before, does not exist in Neo4j
		// and its ClientError class tells a driver NOT to retry. The in-flight CURSOR
		// cap keeps LimitExceeded: it is a different limit, reached inside one
		// transaction.
		return s.failWith(txQuotaRefusalCode, qerr.Error()), nil
	}

	next, transErr := Transition(s.state, m, true)
	if transErr != nil {
		// Roll back the just-opened transaction so the writer serialisation is not
		// leaked on the (unreachable in practice) illegal-transition path, and give
		// back the quota slot with it.
		_ = tx.Rollback() // best-effort cleanup; error not actionable
		s.tx = nil
		s.releaseTxQuota()
		return s.failTransition(m)
	}
	s.state = next
	s.txActive = true
	// qids restart at 0 in every transaction (rmp #3716).
	s.resetTxStreams()
	// Record the transaction's absolute wall-clock deadline so the serve loop can
	// reap an idle-but-open transaction at the timeout even if the client keeps
	// the connection alive with no-op messages (task #1346). A non-positive
	// effective timeout leaves the deadline ZERO, i.e. no reaper — which since
	// rmp #2807 is what a default-configured server produces, because
	// [DefaultTxTimeout] is 0. Options.DefaultTxTimeout is what arms it.
	if effective > 0 {
		s.txDeadline = s.clk.Now().Add(effective)
	} else {
		s.txDeadline = time.Time{}
	}
	// Start the idle clock. BEGIN itself counts as activity, so an abandoned
	// transaction is reaped maxTxIdle after the BEGIN rather than immediately
	// (rmp #2175). touchTx is a no-op while maxTxIdle is non-positive, which is
	// the default since rmp #2807.
	s.touchTx()
	// Publish the transaction so an operator can see and end it (rmp #2176). The
	// registered terminate callback cancels tx's context and signals this
	// session's message loop; the rollback itself runs there, never on the
	// operator's goroutine.
	s.registerTx(mode, tx.cancel)
	// Count the transaction opened (the opened side of the open-transaction gauge
	// derivation opened − closed). The matching txClosed runs on whichever path
	// ends it, keeping the derived gauge balanced.
	s.txOpened()
	return []any{&proto.Success{Metadata: map[string]packstream.Value{}}}, nil
}

func (s *Session) handleCommit() ([]any, error) {
	m := &proto.Commit{}
	if s.state != StateTxReady {
		return s.failTransition(m)
	}
	// Defence in depth (CWE-306): an unauthenticated session must not finalise a
	// transaction. RUN/BEGIN/ROUTE are already auth-gated; gate the
	// transaction-finalising transitions the same way (audit 2026-07-13 security
	// F5). Since rmp #3188 a LOGOFF with a transaction open closes the
	// connection, so LOGOFF no longer reaches this gate; it stays.
	if !s.authenticated {
		return s.failTransition(m)
	}

	// Commit the transaction if one is active.
	if s.tx != nil {
		if err := s.tx.Commit(); err != nil {
			// A failed Commit has already ended the engine transaction: a
			// commit failure rolls it back, and so does a Commit of a poisoned
			// transaction (cypher.ExplicitTx.Commit, task 3557). enterFailed
			// clears the finished s.tx; its abortTx→Rollback is a no-op
			// (ErrTxFinished, or nil after a poisoned Commit), never a double
			// rollback (#1312).
			s.enterFailed()
			s.events.write(recordCommit, slog.LevelError, "bolt: commit failed", err, slog.String("session", s.id))
			return []any{s.errFailure(err)}, nil
		}
		s.tx = nil
		// Orderly end: count the transaction closed (the closed side of the
		// open-transaction gauge derivation). Idempotent via txAccounted.
		s.txClosed()
	}

	next, err := Transition(s.state, m, true)
	if err != nil {
		return s.failTransition(m)
	}
	s.state = next
	s.txActive = false
	s.bookmark = s.nextBookmark()
	return []any{&proto.Success{Metadata: map[string]packstream.Value{
		"bookmark": s.bookmark,
	}}}, nil
}

func (s *Session) handleRollback() ([]any, error) {
	m := &proto.Rollback{}
	if s.state != StateTxReady {
		return s.failTransition(m)
	}
	// See handleCommit: an unauthenticated (post-LOGOFF) session must not drive
	// a transaction transition (CWE-306, audit 2026-07-13 security F5).
	if !s.authenticated {
		return s.failTransition(m)
	}

	// Roll back the transaction if one is active.
	if s.tx != nil {
		_ = s.tx.Rollback() // rollback errors are not actionable; best-effort cleanup
		s.tx = nil
		// Orderly end: count the transaction closed. Idempotent via txAccounted.
		s.txClosed()
	}

	next, err := Transition(s.state, m, true)
	if err != nil {
		return s.failTransition(m)
	}
	s.state = next
	s.txActive = false
	return []any{&proto.Success{Metadata: map[string]packstream.Value{}}}, nil
}

// handleTelemetry answers TELEMETRY on a Bolt 5.4+ connection
// (bolt/message.adoc, "Request message TELEMETRY"). It is legal only in READY,
// where a valid api value answers SUCCESS {} and leaves the state unchanged.
// GoGraph records no telemetry: the specification obliges the server to accept
// the message, not to store it. An api value outside the four the
// specification defines answers FAILURE and enters FAILED. The message in any
// other state is a protocol error (FAILURE, then the connection closes) —
// except FAILED on an authenticated connection, where dispatch answers IGNORED
// before this handler runs. (rmp #3710, rmp #3717)
func (s *Session) handleTelemetry(m *proto.Telemetry) ([]any, error) {
	next, err := Transition(s.state, m, true)
	if err != nil {
		return s.failTransition(m)
	}
	if m.API < telemetryAPIMin || m.API > telemetryAPIMax {
		return s.failWith("Neo.ClientError.Request.Invalid",
			fmt.Sprintf("invalid TELEMETRY api value %d", m.API)), nil
	}
	s.state = next
	return []any{&proto.Success{Metadata: map[string]packstream.Value{}}}, nil
}

// telemetryAPIMin and telemetryAPIMax bound the TELEMETRY api values the
// specification defines: 0 managed transaction, 1 explicit transaction,
// 2 implicit transaction, 3 driver-level execute_query.
const (
	telemetryAPIMin = 0
	telemetryAPIMax = 3
)

func (s *Session) handleRoute(m *proto.Route) ([]any, error) {
	// ROUTE is valid only once the session has completed HELLO (and LOGON on
	// Bolt >= 5.1), and only in READY: bolt/message.adoc, "Request message
	// ROUTE", allows it "after successful authentication and outside of
	// transactions", and the state table lists it in READY alone. In TX_READY
	// or TX_STREAMING it is a protocol error — FAILURE, the transaction rolled
	// back, the connection closed — as in Neo4j, whose IN_TRANSACTION state has
	// no RouteStateTransition (rmp #3714, rmp #3709 FINDING 6636). An
	// unauthenticated client in StateNegotiation must not elicit any server
	// response beyond the handshake/auth exchange; ROUTE in StateNegotiation is
	// rejected as an illegal transition (Neo.ClientError.Request.Invalid via
	// failTransition).
	//
	// This is wire-compatible with the official Neo4j Go driver: in routing
	// mode it completes HELLO (and LOGON for Bolt >= 5.1) before issuing ROUTE.
	// The driver's bolt4/bolt5 GetRoutingTable both assert the Ready state
	// before sending ROUTE, so a legitimate driver is never in StateNegotiation
	// when it sends ROUTE.
	//
	// Authentication gate (see handleRun): an unauthenticated connection must
	// not receive a routing table. Checking authentication first also keeps a
	// pre-HELLO ROUTE rejected with the same failTransition response as before
	// (the connection is in NEGOTIATION, !authenticated). (task #1345)
	if !s.authenticated {
		return s.failTransition(m)
	}
	if s.state != StateReady {
		return s.failTransition(m)
	}
	meta := RoutingTable(s.advertisedAddr(m.Routing))
	if rt, ok := meta["rt"].(map[string]packstream.Value); ok {
		rt["db"] = s.routedDatabase(m.DB)
	}
	return []any{&proto.Success{Metadata: meta}}, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────────────────────────────────────────

// failRecord ends a PULL whose record sink failed. A row that PackStream cannot carry
// is a statement that failed: FAILURE, and FAILED until RESET; the records before it
// have been delivered (rmp #4067). A failed write ends the connection
// ([Session.abortStream]).
func (s *Session) failRecord(err error) ([]any, error) {
	var enc *encodeError
	if errors.As(err, &enc) {
		return s.streamFailure(enc.err), nil
	}
	return s.abortStream(err)
}

// unencodable answers in the place of a response that PackStream cannot carry: err is
// the error of the encoder. The request failed, so the session enters FAILED, unless
// the message was the last one of a session that is over.
func (s *Session) unencodable(err error) *proto.Failure {
	s.events.write(recordEncode, slog.LevelError, "bolt: response not encodable", err, slog.String("session", s.id))
	if s.state != StateDefunct {
		s.enterFailed()
	}
	return s.errFailure(err)
}

// abortStream handles a record-sink write failure mid-PULL: the client
// connection can no longer carry a well-formed message (the failed write may
// have left a partial chunk on the wire), so the session enters FAILED —
// draining the cursor and rolling back any open explicit transaction, which
// releases the engine writer serialisation NOW (#1312) — and the error is
// surfaced wrapped in [errRecordWrite] so the serve loop tears the connection
// down without writing anything further.
func (s *Session) abortStream(err error) ([]any, error) {
	s.enterFailed()
	return nil, fmt.Errorf("%w: %w", errRecordWrite, err)
}

// drainResult closes and nils the current result cursor if one is open. It
// also discards any pre-fetched peek row.
func (s *Session) drainResult() {
	defer func() { // also when Close panics in the metrics backend of the host
		charge := s.resultCharge
		s.resultCharge = 0 // first: the release can panic, and is not repeated
		defer s.inbound.Release(charge)
		// Fire the autocommit statement's deadline cancel now that the cursor is
		// closed (the statement — RUN plus its drain/commit — is complete). Idempotent
		// and safe when nil (explicit-tx statements install no per-statement cancel).
		if s.resultCancel != nil {
			s.resultCancel()
			s.resultCancel = nil
		}
	}()
	s.peeked = nil
	if s.result != nil {
		_ = s.result.Close() // best-effort drain; error is not actionable here
		if s.tx != nil {
			s.tx.forget(s.result)
		}
		s.result = nil
		s.resultStreamed = false
		s.columns = nil
	}
}

// enterFailed is the single funnel for every transition into FAILED. It moves
// the session to FAILED and, if an explicit transaction is still open, rolls it
// back NOW via [Session.abortTx] rather than waiting for the client's RESET.
//
// Entering FAILED means no further RUN/COMMIT can run until RESET, and RESET
// itself discards the transaction; a FAILED session can therefore never legally
// resume the open transaction. Holding its writes for the whole FAILED→RESET window
// would keep a partial transaction live for that entire window (or forever, if the
// client never sends RESET and the connection is not torn down). Reclaiming at the
// FAILED transition ends it immediately (#1312).
//
// This used to add "and the engine's single-writer serialisation the transaction
// acquired at BEGIN … would block every other writer". rmp #2305 retired that hold
// and rmp #2306 the serialisation itself, so an abandoned transaction blocks no
// writer today (rmp #2345). What it still costs is real and is the reason this
// remains: its versions pin the reclamation horizon, and its writes stay
// unpublished, so the case for reclaiming early is unchanged.
//
// abortTx is idempotent: a subsequent RESET (or the connection-teardown
// [Session.Close]) finds tx already nil and does not double-roll-back. Every
// transition into FAILED is routed through this one helper, so "entering FAILED
// reclaims any open transaction" is an invariant of the state machine rather
// than a property of a single call site. The routes are:
//   - the failure helper [Session.failWith] (the context-cancellation early
//     return, an unrecognised message, a legal request refused on its own
//     terms), and [Session.failTransition] on its way to DEFUNCT for a protocol
//     error;
//   - the handler-inline FAILED entries (the in-flight cursor cap, a PULL cursor
//     error or context-cancellation, a failed LOGON re-authentication, a failed
//     COMMIT);
//   - [Session.transitionTo], for a statement that failed to execute and whose
//     [Transition]-computed next state is therefore StateFailed.
//
// In particular the context-cancellation early return in [Session.HandleMessage]
// — which never reaches a handler — still reclaims the transaction.
// The two reasons a server-initiated termination gives the client. They are
// SEPARATE because the two events are separate, and telling them apart from the
// failure alone is the whole point (rmp #2560): an expired bound and a
// deliberate human intervention need different responses from whoever reads the
// client's logs.
//
// CLASSIFICATION. Both are ClientError rather than TransientError, and for
// Terminated that is a deliberate, evidence-backed choice rather than the
// obvious-looking one. github.com/neo4j/neo4j-go-driver/v5 v5.28.4 — the version
// in go.mod — carries a reclassify() (neo4j/db/errors.go:132-139) whose stated
// job is to classify "errors coming from pre-5.x servers into their 5.x
// classifications", and one of its two entries is exactly:
//
//	Neo.TransientError.Transaction.Terminated -> Neo.ClientError.Transaction.Terminated
//
// So Neo.ClientError.Transaction.Terminated IS the modern classification for
// this condition, the Transient spelling is the legacy one the driver rewrites
// forward, and because reclassify() runs BEFORE IsRetriableTransient() reads the
// classification, emitting the Transient form would NOT make a driver retry —
// it would only put a code on the wire that claims a retriability the driver
// does not honour.
//
// It is also the code [FailureCode] already returns for context.Canceled, which
// makes one operator termination report ONE reason rather than two: Server
// .TerminateTransaction cancels the transaction's context, so a statement caught
// in flight is failed through that path while the next request-phase message
// gets the armed reason below. Two different codes for one event would be
// distinguishable only by timing.
const (
	txTimedOutCode    = "Neo.ClientError.Transaction.TransactionTimedOut"
	txTimedOutMessage = "the transaction has been terminated because it exceeded its timeout"

	txTerminatedCode    = "Neo.ClientError.Transaction.Terminated"
	txTerminatedMessage = "the transaction has been terminated by an operator request"
)

// endTxWithReason is the shared server-initiated-termination teardown: it moves
// the session to FAILED — which drains any cursor and rolls the transaction back,
// clearing txActive — clears txDeadline so the serve loop stops tightening the
// read deadline, and arms reason as the typed FAILURE the client's next
// request-phase message receives instead of a silent IGNORED (#1784). The armed
// failure is cleared when delivered (dispatch) or on RESET.
//
// The REASON is the caller's, not this function's. Three distinct events end a
// transaction from the server side — the total bound, the idle bound, and an
// operator's [Server.TerminateTransaction] — and the serve loop is where they are
// already told apart, because that is where each one's log line and metric live.
// Before rmp #2560 this teardown chose the reason itself, so all three told the
// client the same thing: that it had timed out. Two thirds of the time that was
// simply false.
//
// Called on the session's own goroutine, so it never races the single-threaded
// session. (task #1346)
func (s *Session) endTxWithReason(reason *proto.Failure) {
	s.enterFailed()
	s.txDeadline = time.Time{}
	s.pendingTermErr = reason
}

// reapTimedOutTx ends an explicit transaction that has exceeded one of its
// wall-clock bounds while the connection was kept alive (idle, or by no-op
// pings). The client's next request-phase message is told it timed out.
//
// It does NOT increment metricTxTimedOut. That counter is the serve loop's,
// because only the serve loop knows WHICH bound fired: metricTxTimedOut is
// documented as counting transactions that exceeded their total lifetime
// "however busy they were", as distinct from metricTxIdleReaped. Incrementing it
// here made it a superset of all three termination events, which defeated the
// separation the idle counter exists to provide (rmp #2175, corrected by #2560).
func (s *Session) reapTimedOutTx() {
	s.endTxWithReason(&proto.Failure{Code: txTimedOutCode, Message: txTimedOutMessage})
}

// terminateTxByOperator ends an explicit transaction because an operator called
// [Server.TerminateTransaction]. The client's next request-phase message is told
// exactly that, rather than being told about a timeout that never elapsed.
func (s *Session) terminateTxByOperator() {
	s.endTxWithReason(&proto.Failure{Code: txTerminatedCode, Message: txTerminatedMessage})
}

func (s *Session) enterFailed() {
	s.state = StateFailed
	// Entering FAILED invalidates any in-flight cursor: no PULL/DISCARD can
	// continue until RESET. Drain it unconditionally (this also discards a
	// pending peek row) so an auto-commit stream's cursor is closed promptly, not
	// only on RESET/teardown.
	s.drainResult()
	// Roll back any open explicit transaction so the engine writer serialisation
	// it holds is released NOW. abortTx is idempotent (a nil tx is a no-op) and
	// drains the cursor again harmlessly.
	if s.tx != nil {
		s.abortTx()
	}
}

// transitionTo applies the next state computed by [Transition] for a legal
// message. A statement that FAILED to execute (a RUN/PULL/COMMIT/ROLLBACK whose
// operation returned an error) is a legal transition whose computed next state
// is StateFailed; routing that case through [Session.enterFailed] reclaims any
// open explicit transaction, so this — like the failure helpers and the
// handler-inline FAILED entries — preserves the "entering FAILED reclaims the
// open transaction" invariant (#1312). Every other computed state is applied
// verbatim.
func (s *Session) transitionTo(next State) {
	if next == StateFailed {
		s.enterFailed()
		return
	}
	s.state = next
}

// failTransition answers a protocol error: a request the state table does not
// define in the current state. bolt/message.adoc, §"Protocol errors": "Protocol
// errors are fatal and should immediately transition the server state to
// DEFUNCT, closing any open connections." It rolls back any open transaction and
// drains any cursor (through [Session.enterFailed], as on GOODBYE) and enters
// StateDefunct, which no message leaves; the serve loop writes the returned
// FAILURE Neo.ClientError.Request.Invalid, flushes it, and closes the
// connection. Neo4j does the same: IllegalTransitionException is
// ConnectionTerminating, so StateMachineImpl#process sends FAILURE and
// AtomicSchedulingConnection#executeJob closes (rmp #3709 DECISION 6626,
// rmp #3717).
//
// A legal request that fails on its own terms — a query error, a bad BEGIN
// mode, imp_user, the open-transaction quota, an unknown qid, an invalid
// TELEMETRY api — is not a protocol error: it goes through [Session.failWith]
// and enters FAILED, which RESET recovers.
//
// The FAILURE message reports the state the message was illegal IN (captured
// before the transition): reporting the originating state is the actionable
// diagnostic for a client that sent, say, a PULL with no active stream (the
// message then reads "in state READY").
func (s *Session) failTransition(msg any) ([]any, error) {
	origin := s.state
	s.enterFailed()
	s.state = StateDefunct
	return []any{s.failure(&proto.Failure{
		Code:    "Neo.ClientError.Request.Invalid",
		Message: fmt.Sprintf("illegal message %T in state %s", msg, origin),
	})}, nil
}

// failWith moves the session to FAILED (reclaiming any open transaction) and
// returns a FAILURE response.
func (s *Session) failWith(code, message string) []any {
	s.enterFailed()
	return []any{s.failure(&proto.Failure{Code: code, Message: message})}
}

// refuse returns the answer to a request that was refused before it could be
// dispatched: too large, no memory for it, or not decodable. What it asked for is
// not known.
//
// On an authenticated connection it is a request that failed: f, and FAILED, so
// that the requests the driver sent behind it, a PULL behind a RUN, are IGNORED
// until RESET and an open transaction can only be rolled back (rmp #4051). In
// FAILED, and ahead of a RESET that jumped the queue, it is IGNORED like any other.
// Before a login the answer is f, and the serve loop ends the connection when the
// message was at fault (rmp #4129).
func (s *Session) refuse(f *proto.Failure) any {
	if !s.authenticated {
		return f
	}
	if s.interrupt.pending.Load() > 0 {
		return &proto.Ignored{}
	}
	if s.state == StateFailed {
		if t := s.pendingTermErr; t != nil { // why the transaction ended, told once (#1784)
			s.pendingTermErr = nil
			return t
		}
		return &proto.Ignored{}
	}
	if s.state == StateReady {
		s.stored = false // as in HandleMessage
	}
	s.enterFailed()
	return s.failure(f)
}

// authErrorCode maps an auth error to a Neo4j-compatible error code string.
func authErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrSchemeUnknown):
		return "Neo.ClientError.Security.AuthProviderFailed"
	default:
		return "Neo.ClientError.Security.Unauthorized"
	}
}

// sanitiseErr returns a safe client-visible error message for err, suppressing
// internal Go type names, file paths, and stack details. The real error is
// logged server-side by the caller using the session ID for correlation.
//
// Mapping:
//   - Auth errors → "Authentication failed." (never reveal the cause).
//   - Client-fault errors (parse/semantic/type errors, constraint violations,
//     resource caps, transaction-too-large, index/procedure misuse — see
//     [isClientFaultErr]) → the error text, which is the client's own
//     diagnostic (task #1353).
//   - A serialization conflict → the conflict's own message.
//   - A [cypher.InTransactionsError] → its prefix (failed batch, committed
//     batches), ": ", and its cause sanitised by these same rules (rmp #3364).
//   - All other errors → a generic message with a session ID for log correlation, after
//     what became of the writes when they are stored, or may be.
func (s *Session) sanitiseErr(err error) string {
	if err == nil {
		return ""
	}
	// Auth errors: never reveal the underlying cause to the client.
	if isAuthRefusal(err) {
		return "Authentication failed."
	}
	// Client-fault errors carry diagnostics about the client's own request
	// (the parse position, the undefined variable, the violated constraint,
	// the tripped cap) — replacing them with the generic internal-error text
	// would break debuggability without protecting anything internal.
	if isClientFaultErr(err) {
		return err.Error()
	}
	// An MVCC write-write conflict is not a client fault and not an internal
	// error: it is the expected outcome of two transactions colliding, and the
	// client's driver is going to RETRY it. Its message names the store the
	// collision was detected in and nothing else — no timestamps, no ids, no
	// internal state — so forwarding it costs no disclosure and gives an operator
	// reading driver logs the one fact worth having (rmp #2300).
	if errors.Is(err, mvcc.ErrSerializationConflict) {
		return err.Error()
	}
	// A failed CALL { … } IN TRANSACTIONS batch (rmp #3364): the batch it hit and
	// the count of committed batches are the client's to know — earlier batches
	// stay committed and a blind retry would apply them twice. The prefix is the
	// engine's own ([cypher.InTransactionsError.Prefix]) and names no internal
	// state; the cause passes through every rule above, so an internal cause is
	// still replaced by the generic text.
	var ite *cypher.InTransactionsError
	if errors.As(err, &ite) {
		return ite.Prefix() + ": " + s.sanitiseErr(ite.Err)
	}
	// All other errors (internal engine, storage, unexpected): generic + session ID, after
	// what became of the writes (rmp #4147).
	fate := ""
	for _, e := range []error{cypher.ErrCommitted, cypher.ErrCommitUnknown} {
		if errors.Is(err, e) {
			fate = e.Error() + ". "
		}
	}
	return fate + fmt.Sprintf("An internal error occurred. See server logs for details (session: %s).", s.id)
}

// extractString retrieves a string value from a packstream map by key.
func extractString(m map[string]packstream.Value, key string) (string, bool) {
	v, ok := m[key]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

// stringsToValues converts a []string to []packstream.Value ([]any containing
// strings) for use in SUCCESS metadata.
func stringsToValues(ss []string) []packstream.Value {
	out := make([]packstream.Value, len(ss))
	for i, s := range ss {
		out[i] = packstream.Value(s)
	}
	return out
}

// notificationsToValues encodes the engine's plan-time notifications as the
// Bolt SUCCESS "notifications" metadata: a list of maps with the Neo4j-style
// keys (code, title, description, severity, category). It returns nil when there
// are no notifications so the metadata key is omitted entirely (#1483).
func notificationsToValues(ns []cypher.Notification) []packstream.Value {
	if len(ns) == 0 {
		return nil
	}
	out := make([]packstream.Value, len(ns))
	for i, n := range ns {
		out[i] = map[string]packstream.Value{
			"code":        packstream.Value(n.Code),
			"title":       packstream.Value(n.Title),
			"description": packstream.Value(n.Description),
			"severity":    packstream.Value(n.Severity),
			"category":    packstream.Value(n.Category),
		}
	}
	return out
}

// isFastScalar reports whether v is one of the four scalar Cypher value kinds
// that [encodeRecordFast] can write directly through the packstream Encoder's
// typed writers, without the intermediate any-box that [exprToPackstream] mints
// for a non-tiny int64/float64 (#1838).
func isFastScalar(v any) bool {
	switch v.(type) {
	case expr.IntegerValue, expr.FloatValue, expr.StringValue, expr.BoolValue:
		return true
	default:
		return false
	}
}

// fillRowRawScalar fills dst with the current materialised result row for the
// streaming RECORD path (#1838). When every column is a scalar (see
// [isFastScalar]) the cells are stored raw — a plain interface copy of the
// boxed value the result already holds, incurring no fresh allocation — and
// [encodeRecordFast] writes them through the Encoder's typed scalar writers,
// skipping the per-cell any re-box that [exprToPackstream] would mint. If any
// column is a composite, temporal, or Null value the whole row is converted to
// self-contained packstream values, so [encodeRecordFast] takes its
// byte-identical baseline path. dst must have len equal to the column count.
//
// Storing cells raw is sound only because the streaming [recordSink] consumes
// each row synchronously and retains no reference to it past encoding: a raw
// cell aliases the value owned by the materialised result, which is immutable
// for the result's lifetime. The buffered and peeked paths, which retain rows,
// keep calling [exprToPackstream] and never use this helper.
//
// The error is [fillPackRow]'s.
func fillRowRawScalar(dst []packstream.Value, r *cypher.Result, boltMajor uint8) error {
	for i := range dst {
		if _, entity := r.EntityAt(i); entity || !isFastScalar(r.ValueAt(i)) {
			return fillPackRow(dst, r, boltMajor)
		}
	}
	for i := range dst {
		dst[i] = r.ValueAt(i)
	}
	return nil
}

// fillPackRow fills dst with the current result row as self-contained
// packstream values: an entity of a result switched to direct entity reads is
// encoded straight from the statement's snapshot ([entityToStruct]), every other
// cell through [exprToPackstream].
//
// The error is an entity's storage read failure ([entityToStruct]); dst is
// then incomplete and must not be sent.
func fillPackRow(dst []packstream.Value, r *cypher.Result, boltMajor uint8) error {
	for i := range dst {
		if e, ok := r.EntityAt(i); ok {
			st, err := entityToStruct(e, boltMajor)
			if err != nil {
				return err
			}
			dst[i] = st
			continue
		}
		dst[i] = exprToPackstream(r.ValueAt(i), boltMajor)
	}
	return nil
}

// streamFailure ends a result stream that failed while a row was being read:
// it fails the session (draining the cursor and rolling back an open explicit
// transaction, as every other stream failure does), logs err server-side, and
// returns the FAILURE response, classified by [FailureCode] and with the
// client-visible message filtered by [Session.sanitiseErr].
func (s *Session) streamFailure(err error) []any {
	s.enterFailed()
	s.events.write(recordStream, slog.LevelError, "bolt: result stream error", err, slog.String("session", s.id))
	return []any{s.errFailure(err)}
}

// encodeRecordFast encodes a RECORD message into enc. When every cell is a raw
// scalar expr value it writes the row through the Encoder's typed scalar writers
// (WriteInt/WriteFloat/WriteString/WriteBool), avoiding the per-cell any-box the
// generic [packstream.Encoder.WriteValue] path incurs for a []packstream.Value
// of boxed scalars, plus the []Value→any box that [proto.EncodeResponse] adds
// (#1838). For any other cell shape — a composite/temporal value, a Null, or an
// already-converted packstream value — it falls back to the exact encoding
// [proto.EncodeResponse] uses for a Record, so the wire bytes and the WriteValue
// nesting-depth budget are byte-for-byte identical in every case.
//
// Invariant: a row that reaches the typed branch contains only raw expr scalars.
// [fillRowRawScalar] guarantees this — it converts the whole row whenever any
// cell is non-scalar — so the baseline branch never receives a raw expr value
// (which packstream.WriteValue cannot encode). An empty row takes the typed
// branch and emits the same bytes the baseline branch would.
func encodeRecordFast(enc *packstream.Encoder, data []packstream.Value) error {
	for _, cell := range data {
		if !isFastScalar(cell) {
			// Baseline: identical to proto.encodeRecord (struct header + the
			// whole []Value written via WriteValue at the same nesting depth).
			if err := enc.WriteStructHeader(proto.TagRecord, 1); err != nil {
				return err
			}
			return enc.WriteValue(packstream.Value(data))
		}
	}
	if err := enc.WriteStructHeader(proto.TagRecord, 1); err != nil {
		return err
	}
	if err := enc.WriteListHeader(len(data)); err != nil {
		return err
	}
	for _, cell := range data {
		var err error
		switch x := cell.(type) {
		case expr.IntegerValue:
			err = enc.WriteInt(int64(x))
		case expr.FloatValue:
			err = enc.WriteFloat(float64(x))
		case expr.StringValue:
			err = enc.WriteString(string(x))
		case expr.BoolValue:
			err = enc.WriteBool(bool(x))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// exprToPackstream converts an expr.Value (or any interface{} from exec.Record)
// to a packstream.Value suitable for inclusion in a RECORD message.
// boltMajor is the negotiated Bolt protocol major version; it governs the
// encoding of temporal types (e.g. DateTime tag selection, task #1434).
//
// Handles: nil, expr.Null, expr.IntegerValue, expr.FloatValue, expr.BoolValue,
// expr.StringValue, expr.NodeValue, expr.RelationshipValue, expr.ListValue,
// expr.MapValue, and all six temporal expr.Value kinds. Unknown types are
// converted to their string representation.
func exprToPackstream(v any, boltMajor uint8) packstream.Value {
	if v == nil {
		return nil
	}

	switch x := v.(type) {
	case expr.Value:
		return exprValueToPackstream(x, boltMajor)
	case int64:
		return x
	case float64:
		return x
	case bool:
		return x
	case string:
		return x
	default:
		return fmt.Sprintf("%v", v)
	}
}

// exprValueToPackstream converts a typed expr.Value to packstream.Value.
// boltMajor is the negotiated Bolt major version; for temporal values the
// correct PackStream Struct tag depends on whether the client speaks Bolt v4.4
// or v5.0+ (task #1434), and for entities on whether the element_id fields are
// carried (see entity_struct.go).
//
// Containers (List, Map) recurse element-wise with boltMajor threaded through,
// so a nested container, and any entity or temporal inside one, encodes
// structurally under both negotiated versions. Nesting is NOT bounded here:
// [expr.MaxValueDepth] caps construction at 1000 levels while the wire caps
// encoding at packstream.maxValueDepth (128), so an over-deep value is refused
// by [packstream.Encoder.WriteValue] with the typed packstream.ErrNestingTooDeep,
// which ends the stream with FAILURE ([Session.failRecord]), rather than being
// silently truncated here.
//
// dispatch over all expr.Value kinds; complexity is irreducible
func exprValueToPackstream(v expr.Value, boltMajor uint8) packstream.Value {
	if v == nil {
		return nil
	}

	switch x := v.(type) {
	case expr.IntegerValue:
		return int64(x)
	case expr.FloatValue:
		return float64(x)
	case expr.BoolValue:
		return bool(x)
	case expr.StringValue:
		return string(x)
	case expr.NodeValue:
		return nodeToStruct(x, boltMajor)
	case expr.RelationshipValue:
		return relationshipToStruct(x, boltMajor)
	case expr.PathValue:
		return pathToStruct(x, boltMajor)
	case expr.ListValue:
		// A PackStream List, encoded element-wise (rmp #2513). The list markers
		// themselves are version-independent, but the ELEMENTS are not — an
		// entity or temporal element branches on the negotiated version — so
		// boltMajor is threaded down rather than dropped. A nil or empty
		// ListValue yields a non-nil empty List, never NULL.
		l := make([]packstream.Value, len(x))
		for i, ev := range x {
			l[i] = exprValueToPackstream(ev, boltMajor)
		}
		return l
	case expr.MapValue:
		m := make(map[string]packstream.Value, len(x))
		for k, mv := range x {
			m[k] = exprValueToPackstream(mv, boltMajor)
		}
		return m

	// ── Temporal types (task #1434) ──────────────────────────────────────────
	// PackStream Struct tags and field layouts per the Bolt protocol and the
	// neo4j-go-driver v5 hydrator (internal/bolt/hydrator.go), which is the
	// authoritative decoder contract:
	//   DateValue          → 'D' 0x44  [epochDay int64]
	//   LocalTimeValue     → 't' 0x74  [nanosOfDay int64]
	//   TimeValue          → 'T' 0x54  [nanosOfDay int64, tzOffsetSec int64]
	//   LocalDateTimeValue → 'd' 0x64  [epochSecond int64, nano int64]
	//   DurationValue      → 'E' 0x45  [months int64, days int64, seconds int64, nanos int64]
	//
	// DateTimeValue depends on the negotiated version (UTC mode for Bolt v5.0+,
	// legacy mode for v4.4) and on whether the zone carries an IANA name:
	//   v5.0+ offset zone  → 'I' 0x49  [utcEpochSec int64, nano int64, tzOffsetSec int64]
	//   v5.0+ named zone   → 'i' 0x69  [utcEpochSec int64, nano int64, tzId string]
	//   v4.4  offset zone  → 'F' 0x46  [localEpochSec int64, nano int64, tzOffsetSec int64]
	//   v4.4  named zone   → 'f' 0x66  [localEpochSec int64, nano int64, tzId string]
	// (legacy "local" seconds are the wall-clock instant expressed as if UTC,
	//  i.e. utcEpochSec + tzOffsetSec — see hydrator.dateTimeOffset).
	case expr.DateValue:
		epochDay := x.ToTime().Unix() / 86400
		return packstream.Struct{Tag: 0x44, Fields: []packstream.Value{epochDay}}
	case expr.LocalTimeValue:
		return packstream.Struct{Tag: 0x74, Fields: []packstream.Value{x.Nanos}}
	case expr.TimeValue:
		return packstream.Struct{Tag: 0x54, Fields: []packstream.Value{x.Nanos, int64(x.OffsetSec)}}
	case expr.LocalDateTimeValue:
		return packstream.Struct{Tag: 0x64, Fields: []packstream.Value{
			x.T.Unix(),
			int64(x.T.Nanosecond()),
		}}
	case expr.DateTimeValue:
		return dateTimeToPackstream(x, boltMajor)
	case expr.DurationValue:
		return packstream.Struct{Tag: 0x45, Fields: []packstream.Value{
			x.Months,
			x.Days,
			x.Seconds,
			int64(x.Nanos),
		}}

	// ── Spatial (rmp #2048) ──────────────────────────────────────────────────
	// Bolt structure semantics (neo4j.com/docs/bolt/current/bolt/structure-semantics/):
	//   Point2D → 'X' 0x58  [srid Integer, x Float, y Float]
	//   Point3D → 'Y' 0x59  [srid Integer, x Float, y Float, z Float]
	case expr.PointValue:
		if pointIs3D(x.SRID) {
			return packstream.Struct{Tag: tagPoint3D, Fields: []packstream.Value{x.SRID, x.X, x.Y, x.Z}}
		}
		return packstream.Struct{Tag: tagPoint2D, Fields: []packstream.Value{x.SRID, x.X, x.Y}}

	default:
		// expr.Null, expr.nullValue, or any unknown value kind.
		if x == nil || x == expr.Null {
			return nil
		}
		return x.String()
	}
}

// dateTimeToPackstream encodes a [expr.DateTimeValue] as the PackStream Struct
// the negotiated Bolt version expects. Bolt v5.0+ uses the UTC convention (the
// epoch second is the true UTC instant); Bolt v4.4 uses the legacy convention
// (the seconds field is the wall-clock instant expressed as if UTC). A zone
// carrying an IANA name ([calendar.ZoneName], the rule of
// [expr.DateTimeValue.String] and of the store) is encoded as a named-zone
// Struct; any other zone (UTC or fixed offset) is encoded as an offset Struct
// (task #1434).
//
// The legacy named-zone Struct carries no offset, so it cannot tell the two
// instants of an hour that the zone repeats apart. That is a limit of the
// protocol (Bolt structure semantics, "Known Limitations"), which v5 lifts.
func dateTimeToPackstream(x expr.DateTimeValue, boltMajor uint8) packstream.Value {
	utcEpochSec := x.T.Unix()
	nano := int64(x.T.Nanosecond())
	_, offsetSec := x.T.Zone()
	locName := calendar.ZoneName(x.T)
	named := locName != ""

	if boltMajor >= 5 {
		// UTC mode: the seconds field is the true UTC epoch second.
		if named {
			return packstream.Struct{Tag: 0x69, Fields: []packstream.Value{utcEpochSec, nano, locName}}
		}
		return packstream.Struct{Tag: 0x49, Fields: []packstream.Value{utcEpochSec, nano, int64(offsetSec)}}
	}
	// Legacy mode (v4.4 and earlier without the UTC patch): the seconds field is
	// the local wall-clock instant expressed as if it were UTC.
	localEpochSec := utcEpochSec + int64(offsetSec)
	if named {
		return packstream.Struct{Tag: 0x66, Fields: []packstream.Value{localEpochSec, nano, locName}}
	}
	return packstream.Struct{Tag: 0x46, Fields: []packstream.Value{localEpochSec, nano, int64(offsetSec)}}
}

// The two access-mode tokens the `mode` extra of a Bolt BEGIN or RUN accepts. They are named
// rather than spelled inline so the accepted spelling lives in one place; rmp
// #2564 was reachable partly because the comparison and the default were written
// as separate literals.
const (
	boltAccessModeRead  = "r"
	boltAccessModeWrite = "w"
)

// accessModeOf returns the access mode in the extras of a BEGIN or an autocommit RUN,
// "w" when there is none, or an error for a value that is neither mode.
func accessModeOf(extra map[string]packstream.Value) (string, error) {
	v, ok := extra["mode"]
	if !ok {
		return boltAccessModeWrite, nil
	}
	if mode, _ := v.(string); mode == boltAccessModeRead || mode == boltAccessModeWrite {
		return mode, nil
	}
	return "", errors.New(unsupportedAccessModeMessage(v))
}

// unsupportedAccessModeMessage renders the refusal for a BEGIN or RUN whose `mode` extra
// the server does not recognise.
//
// It NAMES the offending value, so a client can fix its own request without
// guessing, and includes the Go type for a non-string because a driver sending
// an integer 0 would otherwise read the message as being about the string "0".
// The value is the client's own input, so echoing it discloses nothing internal.
func unsupportedAccessModeMessage(v any) string {
	if s, ok := v.(string); ok {
		return fmt.Sprintf("unsupported access mode %q: the `mode` extra accepts only %q or %q",
			s, boltAccessModeRead, boltAccessModeWrite)
	}
	return fmt.Sprintf("unsupported access mode of type %T: the `mode` extra accepts only "+
		"the strings %q or %q", v, boltAccessModeRead, boltAccessModeWrite)
}
