package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"runtime/debug"
	"runtime/pprof"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
	"github.com/FlavioCFOliveira/GoGraph/internal/memlimit"
)

const (
	// defaultMaxConnections is the default upper bound on concurrent connections.
	defaultMaxConnections = 1024

	// DefaultMaxInFlightPerConnection is the default value applied to
	// Options.MaxInFlightPerConnection when the caller leaves it at
	// zero. The count tracks all Result cursors appended to the
	// in-progress explicit transaction since BEGIN (both open and
	// already-drained), so it bounds the total number of RUN statements
	// a client may issue without committing. The default of 1024 allows
	// any legitimate workload while still bounding pathological
	// RUN-loop attacks that grow tx.results without bound. Operators
	// that need a stricter limit may lower this value explicitly.
	DefaultMaxInFlightPerConnection = 1024

	// shutdownDrainTimeout is the maximum time Shutdown waits for active
	// connections to finish after stopping the accept loop.
	shutdownDrainTimeout = 30 * time.Second

	// DefaultConnTimeout is the value applied to Options.ConnTimeout when the
	// caller leaves it at zero. It IS zero: the per-message idle read deadline is
	// DISABLED by default. See [Options.ConnTimeout] for what the field does when
	// an operator sets it, and for the three-way contract (0 disables, a positive
	// value bounds, a negative value is rejected by [NewServer]).
	//
	// # Why it is disabled (rmp #2807)
	//
	// The default was 30 s, and the bound was a read deadline armed before EVERY
	// read of the post-handshake message loop. The reader goroutine sits in that
	// read while the message loop executes the client's own statement, so the
	// deadline ran against a BUSY server rather than against an idle client: a
	// client waiting for the records it just asked for sends nothing, and this
	// deadline could not tell that apart from silence. Measured under rmp #2806:
	// with ConnTimeout 100 ms and a one-hour statement bound, an autocommit
	// statement of about 900 ms had its connection closed at 110 ms — the server
	// cutting itself off for being busy. Neither peer this module is measured
	// against does that.
	//
	// Both peers ship the equivalent bounds disabled. PostgreSQL ships
	// statement_timeout, transaction_timeout, idle_in_transaction_session_timeout
	// and idle_session_timeout all at 0 and advises against setting them globally
	// in postgresql.conf; its liveness check is TCP keepalive, never a read
	// deadline. Neo4j ships db.transaction.timeout at 0 and keeps connections
	// live with protocol-level NOOP chunks.
	//
	// # What replaces it
	//
	// TCP keepalive, enabled on every accepted connection — see
	// [DefaultKeepAliveIdle] for the budget and for what it does and does not
	// detect. A peer that is GONE (a pulled cable, a NAT that dropped its state,
	// a host that vanished without sending FIN) is reclaimed by the kernel within
	// that budget, which is what the read deadline was being misused to
	// approximate.
	//
	// The bounds on COUNT are untouched and are what bound the resource:
	// [Options.MaxConnections] (1024) and [DefaultMaxOpenTxPerPrincipal] (2048).
	// PostgreSQL bounds by count too; only
	// the time bound goes.
	//
	// THE COST, stated rather than glossed: a client that has AUTHENTICATED, is
	// ALIVE and is silent between two messages — its TCP stack answers keepalive
	// probes, its process simply never sends another Bolt message — is not
	// reclaimed. It holds one of the 1024 connection slots and its two goroutines
	// until it disconnects or the server shuts down, and where it left an explicit
	// transaction open, that transaction pins the MVCC reclamation horizon for
	// exactly as long. That is also what an idle pooled
	// connection of an official driver looks like, so it cannot be bounded by
	// default. The remedy is the operator's, and it is the one PostgreSQL offers
	// for the same exposure: set [Options.MaxTxIdleTime] to reclaim the transaction
	// and [Options.ConnTimeout] to reclaim the connection.
	//
	// A client that has NOT authenticated is bounded by [Options.AuthTimeout], and
	// one that stops in the middle of a message, or stops reading, by
	// [Options.StallTimeout]; both have a default.
	DefaultConnTimeout time.Duration = 0

	// DefaultTxTimeout is the value applied to Options.DefaultTxTimeout when the
	// caller leaves it at zero. It IS zero: an explicit transaction that supplies
	// no tx_timeout of its own gets NO total wall-clock bound by default.
	//
	// When an operator does set the field, it bounds an explicit transaction
	// (opened by BEGIN) however busy it is — [Options.MaxTxIdleTime] is the
	// separate bound on silence — and a client-supplied tx_timeout still takes
	// precedence, with Options.MaxStatementTimeout clamping the effective value
	// when it is set.
	//
	// # Why it is disabled (rmp #2807)
	//
	// The default was 30 s until rmp #2806 and 30 minutes after it. It is now 0,
	// matching PostgreSQL's transaction_timeout, which ships at 0 with the
	// documentation advising against setting it globally, and Neo4j's
	// db.transaction.timeout, which also ships at 0.
	//
	// A bounded default was defensible when an explicit transaction held the
	// engine's writer serialisation from BEGIN until COMMIT/ROLLBACK: one stalled
	// client then blocked every other writer on the server, a liveness denial of
	// service (#1302). rmp #2305 retired that hold. An unfinished transaction now
	// blocks no other client at once, but it pins the reclamation
	// horizon, so no version it could still read is freed while it lives. The
	// history grows until the store refuses every write (docs/bolt.md, Abandoned
	// transactions).
	//
	// THE COST, stated rather than glossed: a long-running transaction is no
	// longer killed for being long. A client looping RUN/PULL forever, or holding
	// a transaction open across unbounded think-time, holds its versions and its
	// horizon slot for as long as its connection lives. Nothing else reclaims it:
	// the idle bound is disabled too, and so is the connection read deadline. An
	// operator who wants a total bound sets Options.DefaultTxTimeout explicitly.
	DefaultTxTimeout time.Duration = 0

	// DefaultMaxTxIdleTime is the value applied to Options.MaxTxIdleTime when the
	// caller leaves it at zero. It IS zero: an OPEN explicit transaction that
	// stops receiving messages is NOT reclaimed by default.
	//
	// When an operator does set the field, it bounds how long an open explicit
	// transaction may go without the client sending a message, which is a
	// different bound from [Options.DefaultTxTimeout]: that one caps a
	// transaction's total life however busy, while this one reclaims one that has
	// been ABANDONED. Every inbound message pushes this deadline forward; a silent
	// client pushes nothing.
	//
	// # What it protected, and what changed
	//
	// Before rmp #2305 an open transaction held the global visibility barrier, so
	// one authenticated client that sent BEGIN and stopped talking turned a 4.7 ms
	// read on every other connection into a 30.001 s stall followed by a hard
	// TransactionTimedOut, repeatable indefinitely (rmp #2175). That outage is
	// GONE: an open transaction holds no barrier and no writer serialisation, and
	// the gates in this package's e2e_concurrent_write_tx_test.go assert exactly
	// that against the official driver.
	//
	// What an abandoned transaction still costs is history. It
	// pins the reclamation horizon, so no version it could still read is freed
	// while it lives, and in the end the store refuses every write. An immediate
	// availability failure became a slow one, which store.Opened.Health reports
	// (docs/bolt.md, Abandoned transactions).
	//
	// # Why it is disabled (rmp #2807)
	//
	// The default was 5 s until rmp #2806 and 30 minutes after it. It is now 0,
	// matching PostgreSQL's idle_in_transaction_session_timeout — the bound that
	// governs exactly this case, shipped at 0, with the documentation advising
	// against setting it globally in postgresql.conf.
	//
	// THE COST, stated rather than glossed: ONE abandoned transaction holds every
	// version it could still read, and one of the horizon's 1024 slots, for as
	// long as its connection lives — no longer for 5 s, nor for half an hour, but
	// indefinitely. N abandoned transactions hold N slots on the same terms, so
	// the horizon's capacity is exhaustible by silent clients alone, and
	// [Options.MaxConnections] (1024) is what bounds how many of them there can
	// be. Nothing reclaims them on a timer any more: [DefaultTxTimeout] is
	// disabled, and so is [DefaultConnTimeout], which used to tear the connection
	// down and roll the transaction back as a side effect.
	//
	// The remedy is the operator's, and it is PostgreSQL's posture exactly: set
	// Options.MaxTxIdleTime explicitly. Server.Transactions and
	// Server.TerminateTransaction remain the manual route for one transaction at
	// a time.
	//
	// The concurrency gates in e2e_concurrent_write_tx_test.go set ten minutes of
	// their own. That override is kept because it pins the value those gates
	// measure under instead of inheriting whatever this constant becomes.
	DefaultMaxTxIdleTime time.Duration = 0

	// DefaultMaxOpenTxPerPrincipal is the value applied to
	// Options.MaxOpenTxPerPrincipal when the caller leaves it at zero. It caps
	// how many explicit transactions one authenticated principal may hold open at
	// once, across all of its connections.
	//
	// # It binds on WRITE transactions too as of rmp #2305
	//
	// This note used to say the bound could never be the binding constraint for
	// write transactions, because one held the engine's writer serialisation for its
	// whole life and the engine therefore capped concurrently-open write
	// transactions at ONE server-wide. rmp #2305 retired that hold. Write
	// transactions now overlap freely, so this is a REAL limit for them, and a
	// client that opens more than the default 16 at once is refused with
	// LimitExceeded. Two goroutine-leak tests in this package had to raise it for
	// exactly that reason.
	//
	// A READ transaction (BEGIN with mode "r") has always been concurrent and
	// unbounded per principal without this; that is what it originally capped, along
	// with the session and cursor state each one holds — and, since rmp #2307, the
	// MVCC read snapshot each one pins for its lifetime, which holds the reclamation
	// horizon back until the handle finishes. A write transaction pins the horizon
	// the same way since rmp #2305, so both modes now cost the same thing.
	//
	// The count is of OPEN transactions, not of BEGINs waiting to be admitted: a
	// burst of concurrent BEGINs from one principal is bounded by MaxConnections,
	// not by this. Counting waiting BEGINs here would reject legitimate concurrent
	// traffic.
	//
	// # Why 2048, and what it gives up (rmp #2419)
	//
	// It was 16, defended here on the grounds that "a pool with more than sixteen
	// connections per principal should say so explicitly". The 2026-08-11
	// concurrency assessment recorded the consequence as finding F2: CLAUDE.md
	// publishes 1, 8, 64, 256 and 1024 goroutines as the levels this module
	// measures and reports at, and a single principal could not reach them through
	// explicit transactions without overriding this first. Every harness that got
	// there had already had to — bench/soak with 1200, bench/comparison/ggserver
	// with a flag — which is the shape of a default disagreeing with a published
	// contract rather than of two harnesses being unusual.
	//
	// 2048 is above the highest published level, so the default configuration now
	// reaches the concurrency the module publishes. Note what that means in
	// practice: a connection holds at most one open transaction and
	// [Options.MaxConnections] defaults to 1024, so under the default
	// configuration this quota CANNOT BIND — the connection ceiling is reached
	// first, and it is the connection ceiling that bounds the resource. This
	// quota binds again only for an operator who raises MaxConnections above
	// 2048, and it remains what isolates one principal from another.
	//
	// THE COST, stated rather than glossed: every open transaction pins an MVCC
	// read snapshot and holds the reclamation horizon back for its lifetime
	// (rmp #2305, #2307), so a higher ceiling is a weaker bound on that resource.
	// NOTHING limits the damage on a timer any more. [DefaultMaxTxIdleTime] was
	// 5 s when this ceiling was raised and 30 minutes after rmp #2806; since
	// rmp #2807 it is 0, so an abandoned transaction is held until its client
	// disconnects. This ceiling and [Options.MaxConnections] are therefore the
	// bounds that actually apply, and an embedder that wants a time bound as well
	// sets Options.MaxTxIdleTime explicitly. One that wants the old tight count
	// bound sets Options.MaxOpenTxPerPrincipal explicitly, which is the only way
	// to get it.
	//
	// Set a negative value to disable enforcement — which is a deliberate,
	// visible choice at the call site, not something reachable by accident.
	DefaultMaxOpenTxPerPrincipal = 2048

	// DefaultDatabaseName is the value applied to Options.DatabaseName when the
	// caller leaves it empty, and the name reported in the `db` field of result
	// metadata for a client that selected no database.
	//
	// It is "neo4j" because that is the database name every Bolt client assumes
	// when it is given none — the driver's own default, and what cypher-shell and
	// the Neo4j Browser display. Reporting it is a compatibility choice about a
	// label, not a claim about the product: the server identifies itself as
	// GoGraph in the `server` and `bolt_agent` fields of the HELLO response.
	// Operators serving a differently named graph may override it.
	//
	// GoGraph serves one graph per server, so the name selects nothing. An
	// unknown name from a client is echoed rather than rejected: Neo4j answers a
	// missing database with Neo.ClientError.Database.DatabaseNotFound, which
	// would be the stricter behaviour, but rejecting a name the server has always
	// accepted would break existing embedders and is a separate decision from
	// reporting the field at all.
	DefaultDatabaseName = "neo4j"

	// DefaultStatementTimeout is the value applied to
	// Options.DefaultStatementTimeout when the caller leaves it at zero. It IS
	// zero: an AUTOCOMMIT statement (a bare RUN outside an explicit transaction)
	// that supplies no per-statement timeout of its own gets NO wall-clock bound
	// by default.
	//
	// When an operator does set the field, a client-supplied `timeout` still takes
	// precedence, and Options.MaxStatementTimeout, when set, additionally clamps
	// the effective value.
	//
	// # Why it is disabled (rmp #2807)
	//
	// The default was 30 s until rmp #2806 and 30 minutes after it. It is now 0,
	// matching PostgreSQL's statement_timeout, which ships at 0 with the
	// documentation advising against setting it globally in postgresql.conf.
	//
	// THE COST, stated rather than glossed: a default-configured server has no
	// wall-clock bound on an autocommit statement, which is the state #1828
	// recorded as a defect when the alternative was an unbounded bound on an
	// otherwise bounded server. An authenticated client can submit a statement
	// whose runtime is super-linear in the graph size yet whose result collapses
	// to a single row — a disconnected multi-pattern Cartesian product such as
	// `MATCH (a),(b),(c),(d),(e) RETURN count(*)` — so the result-row and
	// result-byte caps never fire and the statement pins a CPU core until it
	// finishes or the client disconnects. [DefaultConnTimeout] no longer cuts it
	// short either, because it too is disabled.
	//
	// What still bounds it: the engine's own result caps
	// (cypher.EngineOptions.MaxResultRows and MaxResultBytes) for any statement
	// whose result actually grows, the connection ceiling for how many such
	// statements can run at once, and cancellation — a client that disconnects
	// cancels the connection context, which stops the statement. An operator who
	// wants a wall-clock bound sets Options.DefaultStatementTimeout, or the
	// server-wide Options.MaxStatementTimeout, explicitly.
	DefaultStatementTimeout time.Duration = 0

	// DefaultHandshakeTimeout is the deadline that bounds the unauthenticated
	// version-negotiation handshake — the cheapest phase for an attacker to
	// abuse, since it requires no valid protocol bytes (a client may open a
	// socket, send a single byte, and otherwise stall). The deadline is applied
	// to the connection before [proto.Negotiate] and cleared on success so it
	// never bleeds into normal operation. A legitimate client sends its 20-byte
	// handshake immediately, so 10 s is ample, while a stalled handshake is
	// reclaimed promptly. The handshake bound is fixed (not configurable via
	// Options) to keep the Options struct small; the package var handshakeTimeout
	// is seeded from this const and overridable only by tests.
	//
	// It covers the TLS handshake and the version negotiation. The time up to a
	// successful LOGON, this phase included, is bounded by [Options.AuthTimeout].
	DefaultHandshakeTimeout = 10 * time.Second

	// DefaultAuthTimeout is the value applied to Options.AuthTimeout when the
	// caller leaves it at zero. Neo4j applies the same 30 s
	// (internal.server.bolt.unauth_connection_timeout); PostgreSQL's
	// authentication_timeout is 1 minute.
	DefaultAuthTimeout = 30 * time.Second

	// DefaultStallTimeout is the value applied to Options.StallTimeout when the
	// caller leaves it at zero. It follows Neo4j, which aborts a connection whose
	// outbound buffer has been unwritable for 15 minutes
	// (internal.dbms.bolt.outbound_buffer_throttle.max_duration).
	//
	// It is long on purpose. The kernel tells the server that a slow client has
	// read something only after a good part of the socket buffers, which can hold
	// several MiB, is free again; a short bound would close clients that do read.
	DefaultStallTimeout = 15 * time.Minute

	// NoTimeout removes the bound when it is set in Options.AuthTimeout or
	// Options.StallTimeout. It is a named value because zero selects the default there; any other
	// negative duration is refused by [NewServer].
	NoTimeout time.Duration = -1

	// DefaultKeepAliveIdle is how long an accepted connection must be silent
	// before the kernel sends its first TCP keep-alive probe.
	//
	// It is one of three parameters — with [DefaultKeepAliveInterval] and
	// [DefaultKeepAliveCount] — that the server installs on every accepted
	// connection that is a *[net.TCPConn]. Together they bound how long a
	// connection whose peer has GONE (a pulled cable, a NAT or firewall that
	// silently dropped its state, a host that vanished without sending FIN)
	// survives: the first probe after this idle period, further probes every
	// interval, and the connection dropped after that many consecutive probes go
	// unanswered. 15 s + 3 x 5 s is 30 s, which is deliberately the reclamation
	// budget the 30 s [DefaultConnTimeout] used to give a dead connection before
	// rmp #2807 disabled it.
	//
	// This is the liveness mechanism PostgreSQL relies on, and it REPLACES the
	// read deadline rather than supplementing it. What it detects is a DEAD peer.
	// What it does NOT detect is a live client that is merely silent: its stack
	// answers every probe, so nothing here reclaims it. That is the exposure
	// [DefaultConnTimeout] documents, and Options.ConnTimeout is what closes it.
	//
	// The values are fixed rather than configurable, for the same reason
	// [DefaultHandshakeTimeout] is: the Options struct stays small. Go's own
	// listener default (15 s / 15 s / 9, so roughly 150 s) applies to a
	// connection accepted from a net.Listener the caller did not configure; the
	// server overrides it on every accepted connection so the budget does not
	// depend on how the embedder built the listener, nor on the platform default
	// (7200 s / 75 s / 8, measured on this project's development host) when the
	// embedder disabled the listener's own keep-alive.
	DefaultKeepAliveIdle = 15 * time.Second

	// DefaultKeepAliveInterval is the gap between successive TCP keep-alive
	// probes on an accepted connection. See [DefaultKeepAliveIdle].
	DefaultKeepAliveInterval = 5 * time.Second

	// DefaultKeepAliveCount is how many consecutive TCP keep-alive probes may go
	// unanswered before the kernel drops the connection. See
	// [DefaultKeepAliveIdle].
	DefaultKeepAliveCount = 3
)

// handshakeTimeout holds, in nanoseconds, the effective deadline applied to the
// unauthenticated handshake in handleConn. It is seeded from the exported
// [DefaultHandshakeTimeout] const and is overridable only from within the
// package (see export_test.go) so that tests can drive the Slowloris reclaim
// path quickly and deterministically. Production code never mutates it. It is
// an atomic because handleConn reads it from per-connection worker goroutines
// while a test may overwrite it on the main goroutine; the atomic keeps the
// hot-path read lock-free and the race detector clean.
var handshakeTimeout atomic.Int64

// readerPanicHookForTest is a nil-by-default test seam invoked at the top of the
// per-connection reader goroutine's read loop. It lets the #1491 reader-panic
// boundary regression inject a recoverable panic onto that goroutine; no
// adversarial-byte path reaches a panic there today, so the seam exists solely
// for the test. It is set only from export_test.go, never by production code,
// and so requires no synchronisation (it is mutated before the server starts).
var readerPanicHookForTest func()

func init() { handshakeTimeout.Store(int64(DefaultHandshakeTimeout)) }

// Options configures a Server. It is a plain configuration value read once
// by [NewServer]; it is safe for concurrent read use once constructed, but
// must not be mutated after being passed to NewServer. The referenced
// TLSConfig, Auth, Logger, and Closer carry their own concurrency
// contracts.
type Options struct {
	// Auth is the authentication handler invoked during HELLO/LOGON. It is
	// the security boundary of the server: every client must satisfy it
	// before any Cypher statement executes.
	//
	// Auth must be set; leave it nil and [NewServer] returns
	// [ErrNoAuthHandler]. The server is secure-by-default: a nil Auth is NOT
	// silently replaced with an open, accept-everyone handler, so a careless
	// embedder writing Options{} cannot accidentally expose an
	// unauthenticated server. To enforce credentials, set Auth to a real
	// [AuthHandler] such as [BasicAuthHandler]. To run without authentication
	// (development or testing only) set Auth: [NoAuthHandler]{} explicitly:
	// the explicit NoAuthHandler value is itself the opt-in, it is
	// self-documenting at the call site, and it is impossible to set by
	// accident. In that case [NewServer] still emits a loud warning.
	Auth AuthHandler

	// Closer, when non-nil, is the store-level teardown owner for the
	// durability stack backing this server's engine — typically a
	// *[github.com/FlavioCFOliveira/GoGraph/store.DB] bundling the WAL writer
	// and the background checkpointer. The server closes it AFTER it has
	// drained every active connection, so it runs the one crash-safe teardown
	// order (stop the checkpoint goroutine, then close the WAL) only once no
	// in-flight transaction can still be writing. Both documented stop
	// mechanisms reach that teardown: [Server.Shutdown] closes it on its
	// drain-success branch, and [Server.Serve] closes it on its own exit path
	// once its connection drain completes (e.g. when the Serve context is
	// cancelled). The close is guarded by a [sync.Once] inside the server, so
	// the closer's Close runs exactly once regardless of which path wins or
	// whether both run; it need not be idempotent itself. Leave it nil for a
	// store-less engine or when the embedder tears the durability stack down
	// itself; the server then closes nothing beyond its connections.
	Closer io.Closer

	// TLSConfig, when non-nil, wraps accepted connections with TLS using
	// the given configuration verbatim. nil means plain TCP (no TLS).
	//
	// The server applies no MinVersion or cipher policy of its own: whatever
	// config is supplied here is used as-is. To start from a hardened baseline
	// (TLS 1.2 floor, modern AEAD/ECDHE cipher list), begin with
	// [DefaultTLSConfig] and add your own Certificates or GetCertificate before
	// assigning it here.
	TLSConfig *tls.Config

	// Logger is the structured logger for server events, per-connection and
	// per-session alike: accept-loop and handshake events, and every session-level
	// event (authentication outcomes, query, BEGIN and COMMIT failures, and the
	// transaction-quota refusal). When nil, the default slog handler is used.
	//
	// The log holds data. A failed statement is logged at Error with the text of
	// its error, which can carry values of parameters and literals: that of a
	// UNIQUE violation, the text given to date(), duration() or datetime(), the
	// pattern of =~. It can also quote parts of the statement, literals
	// included. Protect the log as you protect the data.
	//
	// The session half was added in rmp #2481: until then newSession hard-coded
	// slog.Default(), so an embedder that configured a logger still had the
	// majority of the server's events written to the process default.
	//
	// Of each kind of record above DEBUG that a client can cause, up to 64 are
	// written at once and then one each second, which says how many were left out;
	// the text of an error is cut at 1 KiB.
	Logger *slog.Logger

	// ServerAgent is the agent this server names in the SUCCESS of HELLO. Empty
	// defaults to [DefaultServerAgent].
	//
	// The official Java driver, and cypher-shell with it, refuses a server whose agent
	// does not begin with "Neo4j/", so another beginning keeps them out.
	ServerAgent string

	// DatabaseName is the name this server reports as the database serving a
	// result, in the `db` field of the RUN and terminal PULL/DISCARD SUCCESS
	// metadata. Empty defaults to [DefaultDatabaseName].
	//
	// GoGraph serves exactly one graph per server, so this is a label rather
	// than a selector: a client that names a database in its session config has
	// that name echoed back (so its own bookkeeping stays consistent), and a
	// client that names none is told this value. The name is not validated and
	// an unknown name is not rejected — see [DefaultDatabaseName].
	//
	// Sending it at all matters because the field is not optional in practice:
	// the official neo4j-go-driver returns a nil DatabaseInfo from
	// ResultSummary.Database() when `db` is absent, so the idiomatic
	// summary.Database().Name() panics with a nil dereference inside the driver
	// (rmp #2172).
	DatabaseName string

	// MaxTxIdleTime bounds how long an OPEN explicit transaction may go without
	// the client sending a message, after which it is rolled back and the MVCC read
	// snapshot it pinned is released.
	//
	// Three-way contract, the same for ConnTimeout, DefaultTxTimeout,
	// DefaultStatementTimeout and MaxTxIdleTime:
	//
	//   - 0 (the zero value) DISABLES the bound. This is the default — see
	//     [DefaultMaxTxIdleTime] for why, and for what leaving it disabled costs.
	//   - A positive value is used verbatim; nothing substitutes a default for it.
	//   - A NEGATIVE value is an error: [NewServer] refuses it with a
	//     [*NegativeTimeoutError] rather than coercing it to a default, because
	//     coercion hides the caller's mistake and installs a bound they never
	//     asked for.
	//
	// This is NOT DefaultTxTimeout. That bounds a transaction's total life however
	// active it is; this reclaims one that has stopped talking. A busy transaction
	// resets it on every message and is limited only by the total bound.
	MaxTxIdleTime time.Duration

	// MaxOpenTxPerPrincipal caps how many explicit transactions one authenticated
	// principal may hold open at once across all of its connections. Exceeding it
	// fails the BEGIN with Neo.TransientError.Transaction.MaximumTransactionLimitReached rather than
	// queueing. Zero defaults to [DefaultMaxOpenTxPerPrincipal]; a NEGATIVE value
	// disables enforcement, which is deliberate and visible at the call site.
	MaxOpenTxPerPrincipal int

	// MaxConnections is the upper bound on concurrent accepted connections.
	// Zero or negative values default to 1024.
	MaxConnections int

	// MaxMessageBytes caps the cumulative payload size of a single Bolt
	// message reassembled from per-chunk fragments. Zero or negative
	// values default to [proto.DefaultMaxMessageBytes] (16 MiB).
	// Bolt's wire format limits each chunk to 65535 bytes but the
	// chunk count is unbounded; this cap closes the Slowloris-style
	// DoS vector in which a malicious client streams non-zero chunks
	// indefinitely until the server OOMs. A larger message is discarded and
	// answered with Neo.ClientError.Request.Invalid; before the login the
	// connection is closed.
	MaxMessageBytes int

	// MaxUnauthenticatedMessageBytes is the limit that replaces MaxMessageBytes
	// while the client is not logged in: until its LOGON succeeds (HELLO before
	// Bolt 5.1), and again after a LOGOFF. A larger message is answered with
	// Neo.ClientError.Request.Invalid and the connection is closed.
	//
	// Zero or negative values default to [DefaultMaxUnauthenticatedMessageBytes]
	// (16 KiB). A value above MaxMessageBytes has the effect of MaxMessageBytes.
	// Raise it only for credentials that do not fit; MaxConnections times this
	// value is the memory that clients without credentials can hold.
	MaxUnauthenticatedMessageBytes int

	// MaxInboundDecodeBytes is the engine-wide ceiling, in bytes, on the memory
	// that messages received from ALL connections occupy: a message while it
	// arrives and until it is decoded, its collections while they are decoded, and
	// the parameters of a statement until its result ends. MaxMessageBytes bounds a single message and the decoder
	// bounds a single message's decoded collections, but without this aggregate
	// bound that per-message cap times MaxConnections is unbounded and reachable
	// before authentication — a memory-exhaustion DoS (CWE-770). When the pool is
	// drawn down, further inbound decodes fail fast with a retryable transient
	// error (backpressure) rather than allocating.
	//
	// Interpretation mirrors cypher.EngineOptions.GlobalMaxResultBytes:
	//   - 0 (the zero value) → one eighth of GOMEMLIMIT when the operator has set
	//     one (results already claim half, and inbound decode is transient).
	//     Otherwise one eighth of the cgroup memory limit, less the page cache,
	//     when that is below [DefaultMaxInboundDecodeBytes]; otherwise
	//     [DefaultMaxInboundDecodeBytes] (1 GiB). It is never unlimited.
	//   - [MaxInboundDecodeBytesUnlimited] (-1) → unlimited (explicit opt-out).
	//   - a positive value → used verbatim.
	//
	// The more a connection holds, the more of the ceiling it leaves to the others, so
	// that large messages nobody finishes do not refuse ordinary ones: one eighth, and
	// beside it 16 times what it holds, up to one quarter. One connection thus holds at
	// most five eighths. Each can hold one eighth divided by MaxConnections at any time,
	// 128 KiB with the defaults.
	//
	// GOMEMLIMIT alone cannot mitigate the DoS: in-flight decoded values are live,
	// non-collectable memory during decode, so the ceiling must gate before the
	// allocation.
	//
	// Scope: a result ends when its last row was pulled, when it is discarded, and
	// when its transaction ends or fails. A message of several chunks needs about
	// twice its size while its chunks are joined, and its encoded and decoded form
	// together while it is decoded. A waiting message or the parameters of a
	// statement of less than 4 KiB are not counted.
	MaxInboundDecodeBytes int64

	// MaxInFlightPerConnection caps the total number of RUN statements
	// that may be issued within a single explicit transaction before
	// COMMIT or ROLLBACK. Zero or negative values default to
	// [DefaultMaxInFlightPerConnection] (1024). The count includes both
	// open (not yet fully PULL'd) and already-drained cursors
	// accumulated in tx.results since BEGIN; auto-commit cursors are
	// not counted (the Bolt v5 state machine already prevents two
	// concurrent auto-commit streams).
	//
	// The cap surfaces as a typed Bolt FAILURE with code
	// "Neo.ClientError.General.LimitExceeded", and the session moves to FAILED —
	// both at the inFlightCount branch of the RUN handler in session.go, which
	// calls enterFailed before returning the FAILURE so the now-doomed transaction
	// is rolled back at once rather than held until the client's RESET (#1309,
	// #1312).
	//
	// THE CLASSIFICATION IS NOT RETRIABLE, and that is the part a driver acts on:
	// neo4j-go-driver v5.28.4 retries only on classification "TransientError"
	// (IsRetriableTransient, neo4j/db/errors.go) — the second of the code's four
	// dot-separated parts — so a ClientError is never retried. That is the correct
	// answer for this cap: it counts cursors accumulated inside ONE explicit
	// transaction, so re-issuing the same RUN on the same transaction meets the
	// same cap. The client must COMMIT or ROLLBACK, or PULL/DISCARD an open
	// cursor, before issuing more queries.
	//
	// rmp #2561 moved the PER-PRINCIPAL open-transaction cap
	// ([Options.MaxOpenTxPerPrincipal]) to a transient code and deliberately left
	// this one on LimitExceeded, because that cap frees itself as soon as a peer
	// transaction closes and this one does not. See [txQuotaRefusalCode] in
	// errors.go for that split.
	MaxInFlightPerConnection int

	// ConnTimeout is the per-connection idle read deadline applied throughout
	// the post-handshake message loop. When it is positive, the deadline is reset
	// to now+ConnTimeout before every read.
	//
	// Three-way contract, the same for ConnTimeout, DefaultTxTimeout,
	// DefaultStatementTimeout and MaxTxIdleTime:
	//
	//   - 0 (the zero value) DISABLES the deadline: reads carry no deadline at
	//     all. This is the default — see [DefaultConnTimeout] for why, and for
	//     what leaving it disabled costs. Liveness against a dead peer comes from
	//     TCP keep-alive instead (see [DefaultKeepAliveIdle]).
	//   - A positive value is used verbatim; nothing substitutes a default for it.
	//   - A NEGATIVE value is an error: [NewServer] refuses it with a
	//     [*NegativeTimeoutError].
	//
	// Read the name as an IDLE bound with care: the reader goroutine sits in the
	// read while the message loop executes the client's own statement, so a
	// positive value also bounds a single long statement — a client waiting for
	// the records it asked for is silent, and this deadline cannot tell that from
	// abandonment. Size it above the slowest statement the deployment expects,
	// not merely above its think-time.
	//
	// Three other bounds hold whether or not this one is set: the handshake
	// ([DefaultHandshakeTimeout]), the time to authenticate (AuthTimeout), and a
	// message or a response that stops half-way (StallTimeout).
	ConnTimeout time.Duration

	// AuthTimeout bounds the time from the accept of a connection to its
	// successful LOGON (HELLO before Bolt 5.1), the TLS handshake and the version
	// negotiation included, and the time from a LOGOFF to the next LOGON. It is
	// one deadline for the whole phase: no message renews it. When it passes the
	// connection is closed without a message.
	//
	//   - 0 applies [DefaultAuthTimeout] (30 s).
	//   - A positive value is used verbatim.
	//   - [NoTimeout] removes the bound; any other negative value is refused.
	//
	// The time the [AuthHandler] takes counts. A handler that asks a slow remote
	// service needs a larger value.
	AuthTimeout time.Duration

	// StallTimeout bounds how long the server waits, in the middle of a transfer,
	// for a client that neither sends nor reads one more byte: while it writes a
	// response, and while it reads a message whose first chunk has begun. Each
	// byte that moves starts the bound again, so a slow client is not closed; a
	// stalled one is closed between one and two times this value after the last
	// byte. A connection idle between two messages, or waiting for a long
	// statement, is not in the middle of a transfer and is not subject to it.
	//
	//   - 0 applies [DefaultStallTimeout] (15 min).
	//   - A positive value is used verbatim.
	//   - [NoTimeout] removes the bound; any other negative value is refused.
	//
	// The server learns that a client has read only when the kernel has room for
	// more output; see [DefaultStallTimeout] before lowering it.
	StallTimeout time.Duration

	// MaxStatementTimeout is the server-side upper bound on per-statement
	// execution time. When a client supplies a timeout via the RUN or BEGIN
	// extra metadata, it is silently clamped to MaxStatementTimeout. When
	// a client supplies no timeout and MaxStatementTimeout is positive, the
	// server applies MaxStatementTimeout unconditionally. Zero means no
	// server-side cap (client controls its own timeout).
	MaxStatementTimeout time.Duration

	// DefaultTxTimeout is the total wall-clock bound applied to an explicit
	// transaction (opened by BEGIN) when the client supplies no tx_timeout of its
	// own, however busy the transaction is.
	//
	// Three-way contract, the same for ConnTimeout, DefaultTxTimeout,
	// DefaultStatementTimeout and MaxTxIdleTime:
	//
	//   - 0 (the zero value) DISABLES the bound. This is the default — see
	//     [DefaultTxTimeout] for why, and for what leaving it disabled costs.
	//   - A positive value is used verbatim; nothing substitutes a default for it.
	//   - A NEGATIVE value is an error: [NewServer] refuses it with a
	//     [*NegativeTimeoutError].
	//
	// A client-supplied tx_timeout takes precedence; MaxStatementTimeout, when
	// set, additionally clamps the effective value.
	DefaultTxTimeout time.Duration

	// DefaultStatementTimeout is the wall-clock bound applied to an AUTOCOMMIT
	// statement (a bare RUN outside an explicit transaction) when the client
	// supplies no timeout of its own: the RUN extra `tx_timeout` (milliseconds,
	// per the Bolt specification), or, only when `tx_timeout` is absent, the
	// key `timeout` this server read before rmp #3771. It is the autocommit
	// counterpart of DefaultTxTimeout.
	//
	// Three-way contract, the same for ConnTimeout, DefaultTxTimeout,
	// DefaultStatementTimeout and MaxTxIdleTime:
	//
	//   - 0 (the zero value) DISABLES the bound. This is the default — see
	//     [DefaultStatementTimeout] for why, and for what leaving it disabled
	//     costs (#1828 is the defect report that argued for a finite floor here;
	//     read it before deciding a deployment can do without one).
	//   - A positive value is used verbatim; nothing substitutes a default for it.
	//   - A NEGATIVE value is an error: [NewServer] refuses it with a
	//     [*NegativeTimeoutError].
	//
	// A client-supplied `timeout` takes precedence; MaxStatementTimeout, when set,
	// additionally clamps the effective value.
	DefaultStatementTimeout time.Duration
}

// ErrNegativeTimeout is the sentinel every negative-duration refusal from
// [NewServer] unwraps to, so a caller can classify one with
// errors.Is(err, [ErrNegativeTimeout]) without naming each field. The concrete
// error is a [*NegativeTimeoutError], which carries the field and the value;
// reach it with errors.As.
var ErrNegativeTimeout = errors.New("bolt: negative timeout")

// NegativeTimeoutError reports one Options timeout field that was given a
// negative duration. ConnTimeout, DefaultTxTimeout,
// DefaultStatementTimeout and MaxTxIdleTime read 0 as "disabled" and a
// positive value as "bounded at that value", which leaves a negative duration
// with no meaning at all. [NewServer] refuses it rather than coercing it:
// coercion would hide the caller's mistake and install a bound they never asked
// for, and the same field's zero value already expresses "no bound" precisely.
// AuthTimeout and StallTimeout read 0 as their default and accept [NoTimeout] as
// their only negative value.
//
// This is a construction-time refusal in the style of [ErrNoAuthHandler], not a
// panic: an invalid configuration value is a recoverable condition validated
// once at the public API boundary.
type NegativeTimeoutError struct {
	// Field is the Options field name, e.g. "ConnTimeout".
	Field string
	// Value is the negative duration the caller supplied.
	Value time.Duration
}

// Error implements error.
func (e *NegativeTimeoutError) Error() string {
	if e.Field == "AuthTimeout" || e.Field == "StallTimeout" {
		return fmt.Sprintf("bolt: Options.%s is %v: use 0 for the default, server.NoTimeout to remove the bound, or a positive duration to set it", e.Field, e.Value)
	}
	return fmt.Sprintf("bolt: Options.%s is %v: a negative timeout has no meaning; use 0 to disable the bound or a positive duration to set it", e.Field, e.Value)
}

// Unwrap makes errors.Is(err, [ErrNegativeTimeout]) report true.
func (e *NegativeTimeoutError) Unwrap() error { return ErrNegativeTimeout }

// validateTimeouts refuses a negative value in any timeout field, except
// [NoTimeout] in the two that accept it.
//
// It reports EVERY offending field, joined with [errors.Join], rather than the
// first: the checks are independent and cost nothing, so a caller that got two
// of them wrong should not have to fix them one round trip at a time.
// errors.Is still classifies the join as [ErrNegativeTimeout], and errors.As
// still reaches the first [*NegativeTimeoutError] in it.
//
// It deliberately does NOT validate the count bounds (MaxConnections,
// MaxInFlightPerConnection, MaxOpenTxPerPrincipal, MaxMessageBytes,
// MaxInboundDecodeBytes, MaxStatementTimeout): each of those already assigns a
// meaning to a non-positive value — a default, or a documented opt-out sentinel
// — and changing that is a separate decision.
//
//nolint:gocritic // hugeParam: mirrors NewServer's by-value Options signature; called once per server.
func validateTimeouts(opts Options) error {
	var errs []error
	for _, f := range [...]struct {
		name string
		val  time.Duration
	}{
		{"ConnTimeout", opts.ConnTimeout},
		{"DefaultTxTimeout", opts.DefaultTxTimeout},
		{"DefaultStatementTimeout", opts.DefaultStatementTimeout},
		{"MaxTxIdleTime", opts.MaxTxIdleTime},
	} {
		if f.val < 0 {
			errs = append(errs, &NegativeTimeoutError{Field: f.name, Value: f.val})
		}
	}
	if d := opts.AuthTimeout; d < 0 && d != NoTimeout {
		errs = append(errs, &NegativeTimeoutError{Field: "AuthTimeout", Value: d})
	}
	if d := opts.StallTimeout; d < 0 && d != NoTimeout {
		errs = append(errs, &NegativeTimeoutError{Field: "StallTimeout", Value: d})
	}
	return errors.Join(errs...)
}

// ErrNoAuthHandler is returned by [NewServer] when Options.Auth is nil. The
// server is secure-by-default: running without authentication must be an
// explicit opt-in, never an accidental default. Set Options.Auth to a real
// [AuthHandler] to require credentials, or set Options.Auth to a
// [NoAuthHandler]{} value to run the open-door handler on purpose
// (development and testing only).
var ErrNoAuthHandler = errors.New("bolt: no auth handler configured; set Options.Auth to a real AuthHandler, or to NoAuthHandler{} to run without authentication")

// DefaultMaxUnauthenticatedMessageBytes is the value of
// [Options.MaxUnauthenticatedMessageBytes] when it is left at zero.
//
// Neo4j allows 8 KiB (internal.server.bolt.unauth_max_inbound_bytes). Twice that
// leaves room for a bearer token of 8 KiB and the rest of its message, and keeps
// what 1024 connections without credentials can hold at 16 MiB.
const DefaultMaxUnauthenticatedMessageBytes = 16 << 10 // 16 KiB

// MaxInboundDecodeBytesUnlimited is the explicit opt-out sentinel for
// [Options.MaxInboundDecodeBytes]: set the field to this value to disable the
// engine-wide inbound-decode ceiling entirely. It is distinct from the zero
// value, which selects the finite default.
const MaxInboundDecodeBytesUnlimited int64 = -1

// DefaultMaxInboundDecodeBytes is the engine-wide inbound-decode ceiling applied
// when [Options.MaxInboundDecodeBytes] is left at zero AND the process has no
// Go soft memory limit to derive one from.
//
// It exists because the GOMEMLIMIT derivation below silently produced NO ceiling
// in the commonest deployment. An unset GOMEMLIMIT is the Go runtime's default —
// debug.SetMemoryLimit(-1) then reports math.MaxInt64 — so the documented
// "engine-wide inbound-memory ceiling" was inert unless the operator had
// separately set a memory limit, and the real bound was MaxConnections times the
// per-connection limits: 1024 x 16 MiB of reassembly buffers plus 1024 x 128 MiB
// of decoded collections. That allocation is reachable PRE-AUTHENTICATION,
// because a HELLO must be decoded before it can be authenticated. The
// bounded-resources mandate requires an explicit finite upper bound, and the
// existence of [MaxInboundDecodeBytesUnlimited] settles that zero was never
// meant to mean unlimited: an opt-out sentinel would be redundant if it did.
//
// The value is 1 GiB, matching [github.com/FlavioCFOliveira/GoGraph/cypher.DefaultMaxResultBytes]
// so the module's finite defaults share one scale. It is 64x the largest single
// message a client may send ([proto.DefaultMaxMessageBytes], 16 MiB) and 8x the
// worst-case decoded size of one message, so it admits several concurrent
// large-message decodes while bounding a hostile fleet's aggregate to something
// any production host survives. A deployment that sets GOMEMLIMIT keeps the
// derived one-eighth fraction and is unaffected.
const DefaultMaxInboundDecodeBytes int64 = 1 << 30 // 1 GiB

// resolveMaxInboundDecodeBytes maps [Options.MaxInboundDecodeBytes] to the
// concrete ceiling in bytes (0 = unlimited), mirroring
// cypher's resolveGlobalMaxResultBytes but with a one-eighth GOMEMLIMIT
// fraction (the result ceiling already claims half; inbound decode is
// transient).
func resolveMaxInboundDecodeBytes(opt int64) int64 {
	return resolveMaxInboundDecodeBytesReserved(opt, 0)
}

// resolveMaxInboundDecodeBytesReserved is [resolveMaxInboundDecodeBytes] for a
// server whose engine runs over a store with a page cache of pageCacheBytes
// (0 for none; cypher.Engine.PageCacheBytes). When the default is derived
// from a cgroup bound rather than from GOMEMLIMIT, the bound is
// memlimit.Remaining(pageCacheBytes): the arena is off-heap memory of the same
// process (sprint 382 D17a, task 3449), so it is subtracted, which can only
// lower the ceiling. A page cache at or above the bound leaves no memory to
// decode into: the ceiling is then 1 byte, so every inbound decode that needs
// budget is refused instead of the fixed default raising the ceiling.
func resolveMaxInboundDecodeBytesReserved(opt, pageCacheBytes int64) int64 {
	switch {
	case opt == MaxInboundDecodeBytesUnlimited:
		return 0
	case opt > 0:
		return opt
	default: // zero value → derive from the Go soft memory limit, if any
		lim := debug.SetMemoryLimit(-1) // read-only: -1 returns the current limit
		if lim > 0 && lim < math.MaxInt64 {
			return lim / 8
		}
		// No soft memory limit to derive from. This branch used to return 0,
		// i.e. no ceiling at all, which is the state of any process that has not
		// set GOMEMLIMIT — see [DefaultMaxInboundDecodeBytes].
		//
		// It then returned the fixed constant unconditionally, and inside a
		// container capped BELOW it that is a ceiling larger than the container,
		// which the OOM killer reaches first. See cypher's
		// resolveGlobalMaxResultBytes for the full reasoning (rmp #2421); this
		// keeps the one-eighth fraction, and like it can only ever LOWER the
		// ceiling.
		if avail, ok := memlimit.Remaining(pageCacheBytes); ok {
			if pageCacheBytes > 0 && avail/8 == 0 {
				return 1
			}
			return inboundCeilingFromAvailable(avail)
		}
		return DefaultMaxInboundDecodeBytes
	}
}

// enginePageCacheBytes returns the page-cache arena of eng's store, or 0 for a
// nil engine or one without a page cache.
func enginePageCacheBytes(eng *cypher.Engine) int64 {
	if eng == nil {
		return 0
	}
	return eng.PageCacheBytes()
}

// inboundCeilingFromAvailable derives the engine-wide inbound-decode ceiling from
// a bound on the memory this process may use, keeping the one-eighth fraction the
// GOMEMLIMIT branch uses. See cypher's globalCeilingFromAvailable for why the
// derivation is a separate function and why it may only ever lower the ceiling.
func inboundCeilingFromAvailable(avail int64) int64 {
	if eighth := avail / 8; eighth > 0 && eighth < DefaultMaxInboundDecodeBytes {
		return eighth
	}
	return DefaultMaxInboundDecodeBytes
}

// Server is the Bolt v5 TCP server. It accepts connections from a
// net.Listener, negotiates the protocol version, and runs the Bolt message
// loop on each connection.
//
// Server is safe for concurrent use by multiple goroutines.
type Server struct {
	// clk is the wall-clock source for the explicit-transaction timeout reaper
	// (the per-session timeout logic). It defaults to [clock.Real] in
	// [NewServer] so production behaviour is unchanged; a test (notably the DST
	// harness) may inject a [clock.Fake] via [Server.setClock] to drive a
	// session timeout by virtual time deterministically. Note this governs only
	// the tx-reaper deadline computation/timer: the net.Conn read/write/handshake
	// deadlines remain real OS-socket deadlines (connection liveness, enforced by
	// the kernel against wall time, not session logic).
	clk      clock.Clock
	closer   io.Closer // optional store-level teardown owner; closed after drain by Serve's exit path or Shutdown
	closeErr error
	ln       net.Listener // guarded by mu; non-nil while Serve is running
	eng      *cypher.Engine
	sem      chan struct{} // capacity == MaxConnections
	log      *slog.Logger
	// events writes to log what a client can cause any number of times.
	events *clientLog
	// rejectLog bounds how often the accept loop's reject branch writes its
	// WARN, so a connection flood cannot become an unbounded log stream on the
	// goroutine the flood already contends for. Per-Server state, never package
	// state; safe for concurrent use.
	rejectLog rejectLogLimiter
	// acceptLog does the same for the accept loop's transient errors.
	acceptLog rejectLogLimiter
	// txReg tracks the explicit transactions currently open across every
	// connection, backing [Server.Transactions] and
	// [Server.TerminateTransaction]. Shared by every session; safe for concurrent
	// use.
	txReg *txRegistry

	// txQuota caps concurrently-open explicit transactions per authenticated
	// principal. It is shared by every connection — the cap is per principal, not
	// per session — and is created in [NewServer] from
	// Options.MaxOpenTxPerPrincipal.
	txQuota *txQuota

	// inbound is the engine-wide inbound-decode memory ceiling shared by every
	// connection's pooled decoder (nil-safe; disabled when the resolved limit is
	// <= 0). It bounds aggregate pre-auth decode memory across connections.
	inbound *packstream.InboundBudget
	// bookmarks numbers the bookmarks of every session of this Server, and of
	// no other Server (rmp #3772). Safe for concurrent use.
	bookmarks *bookmarkSeq
	conns     map[*peerConn]struct{} // guarded by mu; every open connection, at most MaxConnections
	opts      Options
	// loops holds the accept loops that run, one for each call of Serve, and handlers
	// counts the goroutines that serve a connection. Both are guarded by mu, and so is
	// stopping: Shutdown sets it for good before it waits, and neither grows after that.
	loops    map[*acceptLoop]struct{}
	handlers int
	// changed is closed, and forgotten, when a loop or a handler ends. It is guarded by
	// mu, and nil while nobody waits.
	changed chan struct{}
	// drainTimeout is shutdownDrainTimeout, except in tests.
	drainTimeout time.Duration
	// closeOnce guards the one-and-only Close of closer: Serve's drained-exit
	// path and Shutdown's drain-success branch may both reach closeOwned (ctx
	// cancellation plus an explicit Shutdown, or a double Shutdown), and the
	// closer must be torn down exactly once, race-free. closeErr caches the
	// result so every caller observes the same outcome; sync.Once's
	// happens-before guarantee makes the cached read race-free.
	closeOnce sync.Once
	mu        sync.Mutex
	closing   bool // guarded by mu; closeConns ran, so a late connection closes at once
	stopping  bool // guarded by mu; see loops
}

// acceptLoop is a running accept loop: what Shutdown needs to end it.
type acceptLoop struct {
	ln     net.Listener
	cancel context.CancelFunc
}

// ErrServerClosed is returned by [Server.Serve] and [Server.ListenAndServe] when
// [Server.Shutdown] was called before them: a server that was shut down serves no more.
var ErrServerClosed = errors.New("bolt: server closed")

// addLoop registers an accept loop on ln, or reports false when the server is stopping.
func (s *Server) addLoop(l *acceptLoop) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return false
	}
	s.loops[l] = struct{}{}
	s.ln = l.ln
	s.closing = false
	return true
}

// addHandler counts a goroutine that is about to serve a connection, or reports false
// when the server is stopping: the connection must then be closed. A sync.WaitGroup
// cannot do this, because its Add must not run beside a Wait that sees zero, and a client
// can connect at any moment of Shutdown (rmp #4088).
func (s *Server) addHandler() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return false
	}
	s.handlers++
	return true
}

// endLoop and endHandler undo addLoop and addHandler.
func (s *Server) endLoop(l *acceptLoop) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.loops, l)
	s.noteChange()
}

func (s *Server) endHandler() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers--
	s.noteChange()
}

// noteChange wakes those that wait in await. The caller holds mu.
func (s *Server) noteChange() {
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
}

// await waits until done, which it calls with mu held, reports true, or until stop is
// closed. It reports what done said last.
func (s *Server) await(done func() bool, stop <-chan struct{}) bool {
	for {
		s.mu.Lock()
		if done() {
			s.mu.Unlock()
			return true
		}
		if s.changed == nil {
			s.changed = make(chan struct{})
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-stop:
			s.mu.Lock()
			met := done() // both may have been ready
			s.mu.Unlock()
			return met
		}
	}
}

// noHandlers and noLoops are conditions of await.
func (s *Server) noHandlers() bool { return s.handlers == 0 }
func (s *Server) noLoops() bool    { return len(s.loops) == 0 }

// NewServer creates a Server backed by eng. Zero-value Options fields are
// filled with sensible defaults.
//
// NewServer is secure-by-default: it never silently installs an
// accept-everyone authentication handler. If Options.Auth is nil it fails
// closed and returns [ErrNoAuthHandler] so that an unauthenticated server is
// never started by accident. To run without authentication on purpose
// (development or testing), set Options.Auth to a [NoAuthHandler]{} value
// explicitly: NewServer then admits every client and logs a loud warning that
// the operator has knowingly disabled authentication. The explicit
// NoAuthHandler value is itself the opt-in — self-documenting at the call site
// and impossible to set by accident. When Options.Auth is any other
// (real) handler it is used as-is.
//
//nolint:gocritic // hugeParam: Options is passed by value intentionally; NewServer is the public constructor and the by-value signature is its stable contract.
func NewServer(eng *cypher.Engine, opts Options) (*Server, error) {
	// Validate before anything is filled in. A negative timeout is invalid
	// (except NoTimeout where it is accepted), so it is refused here rather than coerced into a default further
	// down — see [validateTimeouts] and [NegativeTimeoutError].
	if err := validateTimeouts(opts); err != nil {
		return nil, err
	}
	if opts.MaxConnections <= 0 {
		opts.MaxConnections = defaultMaxConnections
	}
	if opts.MaxInFlightPerConnection <= 0 {
		opts.MaxInFlightPerConnection = DefaultMaxInFlightPerConnection
	}
	if opts.MaxMessageBytes <= 0 {
		opts.MaxMessageBytes = proto.DefaultMaxMessageBytes
	}
	if opts.MaxUnauthenticatedMessageBytes <= 0 {
		opts.MaxUnauthenticatedMessageBytes = DefaultMaxUnauthenticatedMessageBytes
	}
	opts.MaxUnauthenticatedMessageBytes = min(opts.MaxUnauthenticatedMessageBytes, opts.MaxMessageBytes)
	if opts.AuthTimeout == 0 {
		opts.AuthTimeout = DefaultAuthTimeout
	}
	if opts.StallTimeout == 0 {
		opts.StallTimeout = DefaultStallTimeout
	}
	// The four other timeout fields are deliberately NOT defaulted here. Their
	// defaults are all zero (rmp #2807) and zero already means "disabled" at
	// every point of use — tx.go's newTx and session.go's handleRun both gate on
	// `> 0` — so a coercion clause would be a no-op that reads as if it did
	// something, and it is exactly the clause that used to swallow a negative.
	// [DefaultConnTimeout], [DefaultTxTimeout], [DefaultStatementTimeout] and
	// [DefaultMaxTxIdleTime] document the values and what disabling them costs.
	if opts.ServerAgent == "" {
		opts.ServerAgent = DefaultServerAgent
	}
	if opts.DatabaseName == "" {
		opts.DatabaseName = DefaultDatabaseName
	}
	if opts.MaxOpenTxPerPrincipal == 0 {
		opts.MaxOpenTxPerPrincipal = DefaultMaxOpenTxPerPrincipal
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	if opts.Auth == nil {
		// Secure-by-default: a missing auth handler is a hard error. A
		// zero-value Options can never accidentally run open.
		return nil, ErrNoAuthHandler
	}
	if _, ok := opts.Auth.(NoAuthHandler); ok {
		// Explicit opt-in: the embedder constructed NoAuthHandler{} on purpose.
		// Admit every client but warn loudly that authentication is disabled.
		log.Warn("bolt: server started with no authentication (Options.Auth is NoAuthHandler) — every client is admitted without credential validation; set Options.Auth to a real AuthHandler before exposing this server on a network")
	}
	if opts.TLSConfig == nil {
		// Plaintext transport: without a TLSConfig the server serves plain TCP,
		// so Bolt LOGON credentials and all query traffic travel unencrypted.
		// This is a deliberate default for an embeddable engine (the operator
		// owns the listener), but it must be a conscious choice — warn so it is
		// never a silent exposure, mirroring the NoAuthHandler warning above.
		log.Warn("bolt: server started with no TLS (Options.TLSConfig is nil) — connections are unencrypted and Bolt credentials travel in cleartext; set Options.TLSConfig (see DefaultTLSConfig) before exposing this server on a network")
	}
	if eng != nil && eng.ResultRowCap() == 0 {
		// The engine was built with cypher.MaxResultRowsUnlimited, so a single
		// authenticated RUN/PULL of a Cartesian product or whole-graph MATCH can
		// materialise an unbounded result set inside the engine's visibility
		// barrier and exhaust memory before the first RECORD is chunked out. Warn
		// loudly: the server cannot retrofit a bound onto a pre-built engine, so
		// the operator must rebuild it with a finite cypher.EngineOptions.MaxResultRows.
		log.Warn("bolt: server backed by an engine with no result-row cap (cypher.EngineOptions.MaxResultRows is unlimited) — a single client query can materialise an unbounded result set and exhaust server memory; rebuild the engine with a finite MaxResultRows before exposing this server on a network")
	}
	return &Server{
		eng:     eng,
		opts:    opts,
		sem:     make(chan struct{}, opts.MaxConnections),
		log:     log,
		events:  newClientLog(log),
		clk:     clock.Real(),
		closer:  opts.Closer,
		conns:   make(map[*peerConn]struct{}),
		loops:   make(map[*acceptLoop]struct{}),
		txQuota: newTxQuota(opts.MaxOpenTxPerPrincipal),
		txReg:   newTxRegistry(clock.Real()),
		inbound: packstream.NewInboundBudget(resolveMaxInboundDecodeBytesReserved(opts.MaxInboundDecodeBytes, enginePageCacheBytes(eng))),
		// The per-Server bookmark sequence (rmp #3772).
		bookmarks:    &bookmarkSeq{},
		drainTimeout: shutdownDrainTimeout,
	}, nil
}

// SetClock overrides the server's wall-clock source for the explicit-transaction
// timeout reaper and for the transaction registry's start and elapsed times, so a
// harness can drive both on virtual time. A nil clock is ignored. It must be
// called BEFORE [Server.Serve] starts accepting connections, because each
// connection captures the clock at session construction.
//
// # Why this is exported, and why it is still not a public API
//
// It is a MODULE-INTERNAL seam. [clock.Clock] lives under internal/ and its
// method set returns internal types ([clock.Timer], [clock.Ticker]), so no
// package outside this module can name the parameter type or structurally
// implement it: the method is unreachable from outside GoGraph even though its
// name is capitalised. The alternative — an Options.Clock field — would place an
// unusable internal type in the public configuration struct of every embedder.
//
// It was previously unexported, reachable only through an export_test.go wrapper
// whose godoc claimed the DST harness used it. That claim could not have been
// true: a _test.go file is compiled only into its own package's test binary, so
// the deterministic simulator could never reach it. rmp #2482 needs the seam for real — the
// idle-transaction reaper on a fake clock — and this is it.
func (s *Server) SetClock(clk clock.Clock) { s.setClock(clk) }

// setClock is the implementation behind [Server.SetClock], kept unexported so the
// in-package callers (the clock-injection tests) read unchanged.
func (s *Server) setClock(clk clock.Clock) {
	if clk != nil {
		s.clk = clk
		// The transaction registry reports start and elapsed times, so it must read
		// the SAME clock the reaper does or a test driving virtual time would see
		// elapsed values from the wall clock.
		s.txReg = newTxRegistry(clk)
	}
}

// Serve accepts connections from ln until ctx is cancelled or Shutdown is
// called. It blocks until all active connections have closed. The provided
// ln is closed by Serve when the accept loop exits.
//
// A transient Accept error — the process has no free file descriptor, a client
// gave up while it was queued — does not end Serve: it waits 5 ms, doubling up
// to 1 s, and accepts again. Any other Accept error is returned.
//
// When it stops, Serve gives the active connections the same 30 seconds as
// [Server.Shutdown] to end, and then closes those that remain.
//
// When [Server.Shutdown] was called before, Serve closes ln and returns
// [ErrServerClosed]. A Shutdown while Serve runs makes it return nil.
//
// Once every connection has drained, Serve also closes the owned
// [Options.Closer] (the store-level teardown owner for the durability stack,
// typically a *[github.com/FlavioCFOliveira/GoGraph/store.DB]), so stopping
// the server by cancelling ctx tears the WAL/checkpoint stack down in its
// crash-safe order exactly as [Server.Shutdown] does — no checkpoint goroutine
// or WAL handle outlives Serve. The close happens strictly after the drain, so
// it can never race an in-flight write, and it is once-guarded, so a
// subsequent (or concurrent) Shutdown does not close the closer again. With two
// calls of Serve on one Server, the first to end closes it under the other: stop
// such a server with Shutdown, which ends both first. A
// failed close is returned (joined with any accept error) rather than
// swallowed. After Serve returns, the durability stack is closed: the Server
// must not be reused to serve writes again.
func (s *Server) Serve(ctx context.Context, ln net.Listener) (err error) {
	acceptCtx, cancel := context.WithCancel(ctx)
	metrics.SetGauge(metricSlotsCapacity, float64(cap(s.sem)))
	noteSlots(s.sem)

	loop := &acceptLoop{ln: ln, cancel: cancel}
	if !s.addLoop(loop) {
		cancel()
		_ = ln.Close() // nobody will accept from it; the error is not actionable
		return ErrServerClosed
	}

	// Track the listener-close goroutine so we can wait for it in the deferred
	// cleanup and avoid spurious goroutine-leak reports.
	var closeWG sync.WaitGroup
	closeWG.Add(1)
	go pprof.Do(acceptCtx, pprof.Labels("component", "bolt-server-close-waiter"), func(_ context.Context) {
		defer closeWG.Done()
		<-acceptCtx.Done()
		_ = ln.Close() // closing to unblock Accept; error is not actionable
	})

	defer func() {
		cancel()       // signals the close goroutine to run
		closeWG.Wait() // wait for the close goroutine to finish
		s.endLoop(loop)
		// Wait for all connection goroutines to finish. A client that does not
		// read can hold one in a write, so what is left when the drain time ends
		// is closed (rmp #3990).
		force := time.AfterFunc(s.drainTimeout, s.closeConns)
		s.await(s.noHandlers, nil)
		force.Stop()
		// Every connection has finished, so no transaction can still be
		// writing: tear the owned durability stack down in its crash-safe
		// order (stop the checkpoint goroutine, then close the WAL). This is
		// the same post-drain point Shutdown's drain-success branch reaches;
		// the once-guard in closeOwned keeps the two paths from double-closing.
		// Without this, stopping the server via ctx cancellation (a documented
		// mechanism) leaked the checkpoint goroutine and never closed the WAL
		// (#1351). A close failure must surface, not be swallowed.
		err = errors.Join(err, s.closeOwned())
		s.mu.Lock()
		if s.ln == ln {
			s.ln = nil
		}
		s.mu.Unlock()
	}()

	var retryDelay time.Duration // the last wait after a transient Accept error; 0 after a success
	for {
		conn, err := ln.Accept()
		if err != nil {
			// Check if we were asked to stop (context cancelled or Shutdown).
			select {
			case <-acceptCtx.Done():
				return nil
			default:
			}
			// net.ErrClosed means the listener was closed (e.g. by the goroutine above
			// after context cancellation); treat as clean shutdown.
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			if isTemporary(err) {
				retryDelay = s.acceptFailed(acceptCtx, err, retryDelay)
				continue
			}
			return fmt.Errorf("bolt: accept: %w", err)
		}
		retryDelay = 0

		// Acquire semaphore slot — non-blocking; reject immediately if full.
		select {
		case s.sem <- struct{}{}:
		default:
			// Refused because the MaxConnections semaphore is full. Count it so an
			// operator can correlate a connection flood: a rejected connection never
			// becomes live, so the accepted/closed gauge alone cannot reveal it.
			s.contain("accept loop", conn, func() { incCounter(metricConnRejected) })
			// The COUNTER is exact and unsampled: it is the operator's ground
			// truth for how many connections were refused, and nothing below
			// touches it.
			//
			// The LOG LINE is bounded, because it must be. A flood refuses
			// connections as fast as the kernel can hand them over, and
			// formatting one 89-byte WARN per refusal costs 1.670 µs on THIS
			// goroutine — the accept loop, the single thing the flood is already
			// contending for — so an unbounded log turns an operational signal
			// into part of the attack, and writes 89 bytes of disk per refusal
			// while it does (rmp #2835). One line per rejectLogInterval survives,
			// carrying the number of refusals it stands for, so what is lost is
			// the per-connection detail and nothing else.
			//
			// Enabled is tested FIRST, for two distinct reasons. It makes
			// conn.RemoteAddr().String() — 45 ns, 32 B, 3 allocations, paid
			// eagerly by the old call site even when the record was discarded —
			// unreachable when the level is off. And it leaves the limiter
			// untouched in that case, so its suppressed tally is not silently
			// reset by a line that was never written.
			s.contain("accept loop", conn, func() {
				if s.log.Enabled(acceptCtx, slog.LevelWarn) {
					if emit, suppressed := s.rejectLog.allow(time.Now().UnixNano(), rejectLogInterval); emit {
						s.log.Warn("bolt: max connections reached, rejecting (log rate-limited)",
							slog.String("remote", conn.RemoteAddr().String()),
							slog.Uint64("suppressed_since_last_line", suppressed),
							slog.Duration("log_interval", rejectLogInterval))
					}
				}
			})
			_ = conn.Close() // best-effort close on rejection path
			continue
		}

		// The connection is admitted past the semaphore and will start a handler
		// goroutine below. Count it as accepted; the matching closed increment in
		// the goroutine's deferred cleanup balances the live-connection derivation
		// (accepted − closed) back to zero on every exit path.
		welcome := s.contain("accept loop", conn, func() {
			incCounter(metricConnAccepted)
			noteSlots(s.sem)

			// Liveness. Since rmp #2807 the per-message read deadline is disabled by
			// default, so TCP keep-alive is what reclaims a connection whose peer has
			// gone. It is configured on the RAW connection, before handleConn wraps
			// it, because the socket options live on the underlying *net.TCPConn.
			s.configureKeepAlive(conn)
		})
		// release undoes the admission. It pairs the accepted increment: the
		// live-connection gauge is derived as accepted − closed, so it runs on EVERY
		// exit (clean close, read/write error, idle timeout, recovered panic) to keep
		// the derivation balanced and free of a phantom live connection.
		release := func() {
			// Deferred, because runtime.Goexit in the metrics backend would keep the slot.
			defer func() {
				<-s.sem
				s.contain("accounting of the connection", conn, func() { noteSlots(s.sem) })
			}()
			s.contain("accounting of the connection", conn, func() { incCounter(metricConnClosed) })
		}
		if !welcome {
			_ = conn.Close() // the peer learns it from the closed connection
			release()
			continue
		}

		// Directly before the goroutine that calls endHandler: a panic between the
		// two would leave a connection counted that nobody ends, and Serve would wait
		// for it for ever.
		if !s.addHandler() {
			// Accepted just before Shutdown closed the listener. Nothing was read
			// from it, and Shutdown does not wait for it.
			_ = conn.Close() // the peer learns it from the closed connection
			release()
			return nil
		}
		go func(c net.Conn) {
			defer s.endHandler()
			defer release()
			returned := false
			defer func() {
				if !returned { // handleConn has contained a panic, and closed the connection in any case
					s.panicked(metrics.Ended(nil, returned), "connection handler", c.RemoteAddr().String())
				}
			}()
			s.handleConn(acceptCtx, c)
			returned = true
		}(conn)
	}
}

// ListenAndServe creates a TCP listener on addr and calls Serve. It blocks
// until the server stops. The listener is closed when Serve returns.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("bolt: listen %s: %w", addr, err)
	}
	defer ln.Close() //nolint:errcheck // listener close error is not actionable
	return s.Serve(ctx, ln)
}

// Shutdown gracefully stops the server, for good: it stops accepting connections and
// waits for the active ones to end. An idle connection ends at once, and a running
// statement is interrupted; a connection whose client does not read the response
// being sent holds the wait. A client that connects meanwhile is closed unserved.
//
// After a nil error no connection is served and none will be: nothing of the server
// uses the store any more. A Shutdown before [Server.Serve] is not forgotten: Serve then
// returns [ErrServerClosed].
//
// The wait ends when ctx does, and after 30 seconds at the latest. Shutdown then
// closes every connection that remains and returns an error, without waiting for
// them: their open transactions are rolled back by their own goroutines, after
// which [Server.Serve] returns.
//
// When the server was constructed with [Options.Closer] (the store-level
// teardown owner for the durability stack, typically a
// *[github.com/FlavioCFOliveira/GoGraph/store.DB]), Shutdown closes it AFTER
// every active connection has drained — so the WAL/checkpoint teardown runs in
// its crash-safe order only once no in-flight transaction can still be writing.
// Closing it before the drain could let a still-executing write race the WAL
// close. The closer is therefore NOT torn down when the wait ends early: Serve's
// own exit path closes it once the connections Shutdown closed have ended. The
// close is once-guarded: whichever of Serve or Shutdown drains first runs it, and
// the other observes the same cached result, so the closer is never closed twice
// (including on a double Shutdown). A failed WAL close is surfaced rather than
// swallowed.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	loops := make([]*acceptLoop, 0, len(s.loops))
	for l := range s.loops {
		loops = append(loops, l)
	}
	s.mu.Unlock()

	// Stop the accept loops.
	for _, l := range loops {
		l.cancel()
		// Unblock Accept so the accept loop can observe context cancellation.
		_ = l.ln.Close() // close error is not actionable during shutdown
	}

	// Wait for active connections with a drain timeout.
	wait, cancel := context.WithTimeout(ctx, s.drainTimeout)
	defer cancel()
	if !s.await(s.noHandlers, wait.Done()) {
		s.closeConns()
		if err := ctx.Err(); err != nil {
			return err
		}
		return errors.New("bolt: shutdown: drain timeout exceeded")
	}
	// Every connection has finished and none can start, so no transaction can still
	// be writing: it is now safe to tear the durability stack down in its crash-safe
	// order (the closer stops the checkpoint goroutine, then closes the WAL).
	err := s.closeOwned()
	// An accept loop ends as soon as its listener is closed. One whose listener ignores
	// that is left behind when the time is up: it can only close what it accepts.
	s.await(s.noLoops, wait.Done())
	return err
}

// closeOwned closes the optional store-level teardown owner ([Options.Closer]),
// if any. It is called only from fully-drained stop paths — Serve's deferred
// exit cleanup (after its connections have drained) and Shutdown's
// drain-success branch — where no connection, and therefore no transaction,
// can still be writing, so the closer's WAL teardown cannot race an in-flight
// write. A nil closer is a no-op. The close body runs exactly once under
// s.closeOnce (the two paths can both be reached: ctx cancellation plus an
// explicit Shutdown, or a double Shutdown); every call returns the same cached
// result, with sync.Once's happens-before edge making the cached read
// race-free. closeOwned is safe for concurrent use.
func (s *Server) closeOwned() error {
	if s.closer == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		if err := s.closer.Close(); err != nil {
			s.closeErr = fmt.Errorf("bolt: close owned store: %w", err)
		}
	})
	return s.closeErr
}

// handleConn runs the full Bolt lifecycle for one accepted connection.
//
//nolint:gocyclo // the phases of one connection in order, each with its own way out; splitting them would hide the order
func (s *Server) handleConn(ctx context.Context, accepted net.Conn) {
	remote := accepted.RemoteAddr().String()
	// peer is the connection under TLS: it carries the bounds on what the client
	// controls, and why the connection ended. conn is what Bolt is spoken over.
	peer := s.track(accepted)
	defer s.untrack(peer, remote)
	var conn net.Conn = peer
	if s.opts.TLSConfig != nil {
		conn = tls.Server(peer, s.opts.TLSConfig)
	}
	defer conn.Close() //nolint:errcheck // close error is not actionable on teardown

	// Defence-in-depth panic boundary (H7). A recoverable panic raised while
	// decoding, dispatching, or executing a frame (e.g. an index-out-of-range
	// on a malformed message or a future bug) would otherwise unwind past this
	// goroutine and crash the whole process, taking down every other live
	// connection — a direct violation of the CLAUDE.md "the library must never
	// crash" mandate. Per the CLAUDE.md exception for goroutines the library
	// owns, we recover ONLY to (a) log the panic with session/remote labels and
	// a stack trace, (b) increment a metric counter, and (c) terminate this one
	// goroutine cleanly. The deferred conn.Close above (registered first, so it
	// runs after this recover) closes the offending connection; the accept-loop
	// wrapper's release of the semaphore and the count still runs because handleConn
	// returns normally. We do not swallow-and-continue: the connection dies.
	//
	// This guards RECOVERABLE panics only. A Go fatal runtime error (an
	// uncatchable stack overflow) cannot be recovered here; that class is
	// handled upstream by the depth/length guards in the PackStream decoder
	// and the Cypher parser.
	defer func() {
		if r := recover(); r != nil {
			peer.note(closePanic)
			s.panicked(r, "connection handler", remote)
		}
	}()

	s.log.Debug("bolt: connection accepted", slog.String("remote", remote))

	// Label the per-connection goroutine so pprof goroutine dumps
	// group connections by purpose and remote endpoint. Per CLAUDE.md,
	// every long-lived goroutine is observable; this is the cheapest
	// way to keep that promise for the Bolt server's per-conn workers.
	// The labels are visible in pprof's "goroutine?debug=2" output and
	// in goroutine profile listings.
	pprof.SetGoroutineLabels(
		pprof.WithLabels(ctx,
			pprof.Labels("component", "bolt-server-conn", "remote", remote)),
	)

	// ── 1. Version negotiation ───────────────────────────────────────────
	//
	// Bound the unauthenticated handshake with a dedicated deadline. This is
	// the cheapest phase for an attacker to abuse: a client may open a socket,
	// send a single byte, and otherwise stall, holding a connection slot and
	// goroutine forever (a Slowloris-style denial of service). The handshake
	// bound is a fixed package value (handshakeTimeout, seeded from
	// DefaultHandshakeTimeout) rather than a configurable Options field, so it
	// is always applied regardless of the accept context (which carries no
	// deadline) and independently of ConnTimeout. proto.Negotiate may install
	// its own deadline from ctx and clear it on return, but we do not rely on
	// that — we set the deadline here and clear it ourselves after a successful
	// handshake so it never bleeds into the post-handshake message loop, which
	// ConnTimeout governs.
	if hsTO := time.Duration(handshakeTimeout.Load()); hsTO > 0 {
		_ = conn.SetDeadline(time.Now().Add(hsTO)) //nolint:errcheck
	}

	// Nothing is worth draining before Bolt is spoken, so the server's end closes
	// a connection in this phase at once instead of waiting for the deadline.
	aborted := make(chan struct{})
	stopWatch := context.AfterFunc(ctx, func() {
		defer close(aborted)
		peer.abort(closeShutdown)
	})
	ver, err := proto.Negotiate(ctx, conn)
	if !stopWatch() {
		<-aborted // it runs: do not leave its goroutine behind (rmp #4088)
	}
	if err != nil {
		if isDeadline(err) {
			peer.note(closeHandshakeTimeout)
		} else {
			peer.note(closeHandshake)
		}
		s.events.write(recordHandshake, slog.LevelWarn, "bolt: handshake failed", err, slog.String("remote", remote))
		return
	}

	// Clear the handshake deadline so it does not constrain the message loop;
	// the loop resets the idle ConnTimeout before every read below.
	_ = conn.SetDeadline(time.Time{}) //nolint:errcheck
	s.log.Debug("bolt: negotiated",
		slog.String("remote", remote),
		slog.Uint64("major", uint64(ver.Major)),
		slog.Uint64("minor", uint64(ver.Minor)))

	// ── 2. Set up framing and session ────────────────────────────────────
	mr := &messageReader{conn: conn, stall: s.opts.StallTimeout}
	// Two framing readers with the two message limits share one buffer:
	// proto.NewChunkedReaderWithLimit uses a bufio.Reader it is given as it is.
	// The reader goroutine picks one between two messages.
	in := bufio.NewReader(mr)
	unauthenticated := proto.NewChunkedReaderWithLimit(in, s.opts.MaxUnauthenticatedMessageBytes)
	loggedIn := proto.NewChunkedReaderWithLimit(in, s.opts.MaxMessageBytes)
	// Charge the per-connection message-reassembly buffer against the same
	// engine-wide inbound-memory budget the decoder draws on, so aggregate
	// reassembly memory across ALL connections is centrally bounded
	// (not only implicitly by MaxConnections × MaxMessageBytes). A disabled
	// budget (MaxInboundDecodeBytesUnlimited) detaches the accounting.
	// Through a view of its own, which leaves the more to the others the more it holds.
	inbound := s.inbound.ForConnection(s.opts.MaxConnections)
	unauthenticated.SetInboundBudget(inbound)
	loggedIn.SetInboundBudget(inbound)
	// The connection's own response encoder and send buffer; see respBuf for why it
	// is not drawn from a shared pool (#3171). Every response accumulates in it
	// instead of costing a write syscall of its own. Delivery is this function's
	// responsibility from here on; see "The flush obligation" at the message loop
	// below.
	rb := newRespBuf(conn)
	// Pass the listener address so ROUTE responses can populate the routing table.
	localAddr := ""
	s.mu.Lock()
	if s.ln != nil {
		localAddr = s.ln.Addr().String()
	}
	s.mu.Unlock()
	sess := newSession(s.eng, s.opts.Auth, localAddr)
	sess.setLog(s.events)
	sess.setBoltVersion(ver)
	sess.setMaxInFlight(s.opts.MaxInFlightPerConnection)
	sess.setMaxStmtTimeout(s.opts.MaxStatementTimeout)
	sess.setDefaultTxTimeout(s.opts.DefaultTxTimeout)
	sess.setDefaultStmtTimeout(s.opts.DefaultStatementTimeout)
	sess.setClock(s.clk)
	sess.setDatabaseName(s.opts.DatabaseName)
	sess.agent = s.opts.ServerAgent
	if a := conn.LocalAddr(); a != nil {
		sess.connAddr = a.String()
	}
	sess.setMaxTxIdle(s.opts.MaxTxIdleTime)
	sess.setTxQuota(s.txQuota)
	sess.setTxRegistry(s.txReg, remote)
	sess.setBookmarkSeq(s.bookmarks)
	sess.setInboundBudget(inbound)

	// Stream RECORD messages incrementally: handlePull hands each record to
	// this sink, which encodes and writes it to the connection immediately
	// under the per-message write deadline — so a large PULL is written row by
	// row instead of being duplicated into a second in-memory copy, and a slow
	// reader exerts backpressure (the producing loop blocks on the TCP write)
	// until the write deadline trips for THIS connection only (task #1350).
	// Flushing per record adds no write amplification: the buffered path also
	// issued one chunked write per RECORD after the handler returned. A write
	// failure was already logged by respond; it makes handlePull stop streaming
	// and the message loop below tear the connection down. A row that PackStream
	// cannot carry (*encodeError) ends the stream with FAILURE instead.
	sess.setRecordSink(func(rec *proto.Record) error {
		return s.respond(rb, peer, rec, remote)
	})

	// Per-connection cancellable context. Cancelling it stops any in-flight
	// statement promptly (the engine honours context cancellation per result
	// row), so a long-running RUN/PULL no longer keeps consuming CPU/memory
	// after the client has vanished. It is cancelled on teardown AND as soon as
	// the reader goroutine below observes the client has gone — even while this
	// goroutine is blocked executing a statement (task #1348).
	connCtx, cancelConn := context.WithCancel(ctx)

	// workCtx is the context every message is handled under, so every statement
	// and every BEGIN's transaction derives from it. A RESET that jumps the queue
	// cancels it to stop the running work (rmp #3718, see resetInterrupt); the
	// loop then replaces it before the next message. It is replaced only after a
	// cancellation, so a connection allocates one per interrupting RESET, not one
	// per message.
	workCtx, workCancel := context.WithCancel(connCtx)
	sess.interrupt.setCancel(workCancel)

	// The reader goroutine reads the connection when the message loop cannot
	// (readTurn) and reports each framed message (or the terminal read error) to it;
	// readerDone is closed when it exits.
	//
	// msgCh holds ONE message, which is what lets the message loop tell "the
	// client has already sent more" from "the client is waiting for me" without
	// reaching across the goroutine boundary into the reader's buffer. With an
	// unbuffered channel the reader must be scheduled at exactly the right
	// instant for a pipelined pair to be visible as a pair; with one slot it can
	// deposit the second message and move on, so a steady pipeline keeps a
	// request in hand whenever one has arrived. The bound stays tight: at most
	// two framed messages are in flight per connection (one buffered, one in the
	// reader's hand), each already capped by MaxMessageBytes and charged to the
	// inbound budget until it is decoded.
	msgCh := make(chan readResultT, 1)
	readerDone := make(chan struct{})
	// answered tells the reader that the loop has dealt with a message it waits
	// for (readResultT.awaited). The reader waits for each one, so it holds at
	// most one value and the loop never blocks on it.
	answered := make(chan struct{}, 1)

	// Tear the connection down on EVERY exit path — clean GOODBYE, client
	// disconnect, read/write error, idle timeout, or a recovered panic. The
	// order matters: cancel the connection context first (stopping any in-flight
	// statement and signalling the reader), then close the socket (unblocking a
	// reader stuck in ReadMessage), then JOIN the reader goroutine (so it is
	// never left running at teardown — goleak-clean), then roll back any open
	// explicit transaction via sess.Close. Rolling back releases the engine's
	// transaction handle immediately rather than leaving it for GC to
	// reclaim from a leaked transaction (#1309). sess.Close is idempotent.
	defer func() {
		workCancel() // the current work context; each earlier one was cancelled when replaced
		cancelConn()
		_ = conn.Close() // close error is not actionable on teardown
		<-readerDone
		select {
		case res := <-msgCh: // read, and never handled
			inbound.Release(res.charged)
		default:
		}
		sess.Close()
	}()

	// The second half of the flush obligation: drain the buffer before the
	// connection is torn down. A FAILURE written on a path that then returns —
	// a decode error that defuncts the session, a handler error, a terminal
	// state transition — is still in the send buffer when the loop exits,
	// and this is the only thing that delivers it. Registered AFTER the teardown
	// defer above so it runs BEFORE it, while the socket is still open.
	//
	// It carries its own deadline, shorter than Options.StallTimeout: a peer that
	// has stopped reading must not pin this goroutine, and its semaphore slot, on
	// a teardown path where delivery is already best effort. A failure here
	// is not actionable — the connection is going away either way — so it is
	// logged at Debug and nowhere else.
	defer s.flushOnTeardown(rb, peer, remote)

	// turn says which of the two goroutines reads. waiting is set while the loop waits in
	// a read of its own, which only the end of the context may interrupt.
	turn := newReadTurn()
	defer turn.stop()
	var waiting atomic.Bool
	mr.interrupted = func() bool { return waiting.Load() && connCtx.Err() != nil }
	// Both belong to the holder of the turn: whether the message read last is a LOGOFF,
	// and how many RESETs the loop has counted that are still in the buffer.
	loggedOff, early := false, 0

	// readFailed records why reading ended. Whoever read does it, and not the loop, which
	// can see the end of connCtx before the error and return (rmp #4267). The teardown joins
	// the reader, so the record comes before that of the connection.
	readFailed := func(err error) {
		if errors.Is(err, io.EOF) {
			s.log.Debug("bolt: connection closed by client", slog.String("remote", remote))
		} else if !isConnClosed(err) && !isTimeout(err) {
			s.events.write(recordRead, slog.LevelWarn, "bolt: read error", err, slog.String("remote", remote))
		}
	}

	// read reads one message, for whoever holds the turn, and puts it into msgCh. It
	// reports whether there can be another, and what was delivered.
	read := func(byReader bool) (res readResultT, more bool) {
		// Test-only seam: a nil-by-default hook the reader-panic-boundary
		// regression installs to inject a recoverable panic into THIS
		// goroutine (production-reachable panics on the read/framing path do
		// not exist today; #1491 is defence-in-depth). The nil check is a
		// single branch per read iteration and is inert in production.
		if h := readerPanicHookForTest; h != nil {
			h()
		}
		// Idle ConnTimeout bound on the read. The transaction-timeout reaper
		// is handled by the message loop's timer below, so the reader only
		// enforces the idle bound here.
		//
		// readDeadlineAt returns the ZERO time when the bound is disabled,
		// which CLEARS the deadline. Passing time.Now().Add(0) instead would
		// arm an IMMEDIATE deadline — a deadline in the past by the time the
		// read starts — and every read on every connection would fail at
		// once. That distinction is the whole hazard of defaulting this bound
		// to zero, so it is expressed once, in one function, and asserted by
		// TestReadDeadlineAt_DisabledClearsRatherThanArms.
		// Once the message has begun, StallTimeout applies too (messageReader).
		if err := mr.startMessage(s.opts.ConnTimeout); err != nil {
			peer.note(mr.closeReasonOf(err))
			cancelConn()
			readFailed(err)
			sendRead(connCtx, msgCh, readResultT{err: err})
			return res, false
		}
		// armed is the authentication state the loop published after the last
		// message it handled. A LOGOFF read just before ends it, handled or not.
		authenticated := sess.interrupt.armed.Load() && !loggedOff
		cr := unauthenticated
		if authenticated {
			cr = loggedIn
		}
		mr.cr = cr
		raw, err := cr.ReadMessage()
		// A message refused for its size or for lack of memory, and read to its
		// end, is answered like any other; it does not end a login.
		var refused error
		switch {
		case errors.Is(err, packstream.ErrInboundBudgetExceeded) && !cr.InMessage():
			refused = err
		case authenticated && errors.Is(err, proto.ErrMessageTooLarge) && !isDeadline(err):
			if err = mr.skipMessage(in); err == nil {
				refused = proto.ErrMessageTooLarge
			}
		}
		if err != nil && refused == nil {
			peer.note(mr.closeReasonOf(err))
			if !authenticated && errors.Is(err, proto.ErrMessageTooLarge) &&
				s.opts.MaxUnauthenticatedMessageBytes < s.opts.MaxMessageBytes {
				// The loop tells the client before it ends the connection, so
				// its context must live. Only behind a LOGOFF can a statement
				// still run.
				sess.interrupt.stop()
				readFailed(errUnauthenticatedTooLarge)
				sendRead(connCtx, msgCh, readResultT{err: errUnauthenticatedTooLarge})
				return res, false
			}
			// Cancel the connection context so an in-flight statement in the
			// message loop stops promptly, then report the error.
			cancelConn()
			readFailed(err)
			sendRead(connCtx, msgCh, readResultT{err: err})
			return res, false
		}
		// A RESET on an authenticated connection jumps the queue: it is
		// counted and interrupts the running work here, before the
		// hand-off can block behind the message executing (rmp #3718).
		jumped := early > 0 && isReset(raw)
		if jumped {
			early-- // the loop has counted it
		} else {
			jumped = sess.interrupt.observe(raw)
		}
		res = readResultT{refused: refused}
		if refused == nil {
			res = chargeWaiting(inbound, raw)
		}
		res.jumpedReset = jumped
		// While the client is not logged in, whether the next message may be
		// large depends on what the server makes of this one. Drivers send
		// LOGON and the first RUN together, so the reader waits for the answer
		// instead of judging the next message by the state before it. It does
		// not wait for a LOGOFF: a RESET behind it still jumps the queue.
		res.awaited = !authenticated
		loggedOff = isLogoff(raw)
		// The loop takes the turn with a message that finds it idle.
		res.turn = byReader && turn.unsettled.Load() == 0 && turn.wanted
		turn.unsettled.Add(1)
		if !sendRead(connCtx, msgCh, res) {
			inbound.Release(res.charged)
			return res, false // connection torn down; stop reading
		}
		return res, true
	}
	// readOn is the reader goroutine: it reads while it holds the turn.
	readOn := func() {
		pprof.SetGoroutineLabels(
			pprof.WithLabels(connCtx,
				pprof.Labels("component", "bolt-server-reader", "remote", remote)),
		)
		for {
			res, more := read(true)
			if !more {
				return
			}
			if res.turn {
				select {
				case <-turn.toReader:
				case <-connCtx.Done():
					return
				}
			}
			if res.awaited {
				select {
				case <-answered:
				case <-connCtx.Done():
					return
				}
			}
		}
	}
	// A loop that waits in a read of its own does not see the end of the server.
	interrupted := make(chan struct{})
	stopInterrupt := context.AfterFunc(connCtx, func() {
		defer close(interrupted)
		if waiting.Load() {
			_ = conn.SetReadDeadline(time.Unix(1, 0)) // of a connection that ends now
		}
	})
	defer func() { // before the teardown, which ends the context
		if !stopInterrupt() {
			<-interrupted
		}
	}()
	go func() {
		// close(readerDone) is the FIRST deferred call so it ALWAYS runs — even
		// on a recovered panic below — and the teardown's `<-readerDone` join can
		// never hang. The recover boundary mirrors the handleConn handler's: the
		// reader is a goroutine the library owns, and per the CLAUDE.md "never
		// crash" mandate we recover ONLY to (a) increment the conn-panic metric,
		// (b) log the panic with remote + stack, and (c) cancel the connection so
		// the message loop tears it down. We do not swallow-and-continue: the
		// connection dies. Today ChunkedReader.ReadMessage / SetReadDeadline are
		// panic-free on adversarial bytes, so this is defence-in-depth against a
		// future framing/read-path change that could panic on crafted input —
		// without it, such a panic would unwind uncaught and crash the WHOLE
		// process, taking down every other live connection (#1491).
		defer close(readerDone)
		returned := false
		defer func() {
			// A runtime.Goexit too: without its reader the message loop would wait for ever.
			if r := metrics.Ended(recover(), returned); r != nil {
				peer.note(closePanic)
				s.panicked(r, "connection reader", remote)
				cancelConn()
			}
		}()
		readOn()
		returned = true
	}()

	// ── 3. Message loop ──────────────────────────────────────────────────
	//
	// txTimer reaps an idle-but-open explicit transaction at its wall-clock
	// deadline so it cannot hold the engine writer lock past the timeout while a
	// client keeps the connection alive with no-op messages (task #1346). It is
	// armed when a transaction with a finite deadline is open and stopped when
	// the transaction ends. The reap runs on THIS goroutine (no race with the
	// single-threaded session) and the connection survives so the client may
	// RESET — preserving the #1302 behaviour that a statement issued after the
	// timeout still receives a typed FAILURE.
	var txTimer clock.Timer
	var txTimerC <-chan time.Time
	// The connection's own request decoder; see reqDecoder for why it is not
	// drawn from a shared pool (#1517, #3173).
	reqDec := newReqDecoder()
	// authenticated is the state the authentication deadline was last set for.
	authenticated := false
	// txTimerAt is the instant txTimer is currently armed for, so the timer is
	// only rebuilt when the effective deadline actually moves. The IDLE deadline
	// moves on every message, so unlike the total-lifetime deadline it cannot be
	// armed once and left alone (rmp #2175).
	var txTimerAt time.Time
	// effectiveTxDeadline returns the earlier of the two bounds on an open
	// transaction: its total lifetime (txDeadline) and its silence
	// (txIdleDeadline). Either may be zero, meaning that bound is not in force;
	// the zero Time is returned when neither is.
	effectiveTxDeadline := func() time.Time {
		total, idle := sess.txDeadline, sess.txIdleDeadline
		switch {
		case total.IsZero():
			return idle
		case idle.IsZero():
			return total
		case idle.Before(total):
			return idle
		default:
			return total
		}
	}
	syncTxTimer := func() {
		at := effectiveTxDeadline()
		switch {
		case sess.idleBounded() && !at.IsZero():
			if txTimer != nil && at.Equal(txTimerAt) {
				return // already armed for exactly this instant
			}
			if txTimer != nil {
				txTimer.Stop()
			}
			d := s.clk.Until(at)
			if d < 0 {
				d = 0
			}
			txTimer = s.clk.NewTimer(d)
			txTimerC = txTimer.C()
			txTimerAt = at
		case txTimer != nil:
			txTimer.Stop()
			txTimer = nil
			txTimerC = nil
			txTimerAt = time.Time{}
		}
	}

	// ── The flush obligation ─────────────────────────────────────────────
	//
	// sendResponse only encodes, so a response reaches the client only when
	// this loop flushes. That buys one write(2) per exchange instead of one per
	// message, and it places one obligation on this goroutine, which is
	// absolute:
	//
	//	THE RESPONSE BUFFER MUST BE DRAINED BEFORE THIS GOROUTINE CAN BLOCK
	//	WAITING FOR THE CLIENT, AND BEFORE THE CONNECTION IS TORN DOWN.
	//
	// A buffered reply that reaches a blocking receive is not a slow reply. It
	// is a deadlock: the client waits for bytes the server is holding, and the
	// server waits for a request the client will not send until it has them.
	// Neither side times out, because neither side is idle by its own reckoning.
	//
	// The obligation is discharged by two functions and nowhere else:
	// flushUnlessRequestPending, called immediately below in front of the ONLY two
	// points in this loop that can block on the client (its own read and the
	// select), and flushOnTeardown, deferred above, which covers every return.
	// Both are named, both are next to writeResponse, and nothing else in the
	// server flushes this buffer, but for one that is full.
	//
	// This is Memgraph's rule, reimplemented for a design that reads on a
	// separate goroutine. Memgraph drains every decodable inbound chunk, then
	// flushes once, and only then arms the next read (session.hpp:124/167,
	// v2/session.hpp:383 at f8ab137e), so a session can never await the client
	// with finalized bytes buffered. Reading on its own goroutine means GoGraph
	// cannot inspect the decode buffer directly, so "input exhausted" is
	// approximated by "nothing in hand" — the approximation costs a syscall
	// when it is wrong and cannot cost correctness. PostgreSQL's alternative,
	// coalescing until the client's Sync (postgres.c:5140 at 04c4c1c3), has no
	// counterpart in Bolt, which defines no such landmark.
	awaited := false // the reader waits for the message handled last
	handled := false // a message was handled since the loop came by here
	done := connCtx.Done()
	for {
		if handled {
			handled = false
			// Outside a transaction and its bounds only the client has a word for the loop.
			turn.end(sess.authenticated && !sess.txActive && txTimer == nil)
		}
		if awaited {
			awaited = false
			answered <- struct{}{}
		}
		switch {
		case len(msgCh) > 0 || !turn.held():
		case !turn.wanted:
			turn.give()
		default:
			// The loop reads the next message itself, and finds it in msgCh below.
			whole := messageBuffered(in)
			if !whole {
				if !s.flushUnlessRequestPending(rb, peer, msgCh, remote) {
					return
				}
				if sess.stored && connCtx.Err() != nil {
					whole = mr.await(in, storedGrace)
				}
			}
			// Set before the look at the context, which the interruption does the other
			// way round. A read that cannot wait needs none, and is not refused.
			waiting.Store(!whole)
			if whole || connCtx.Err() == nil {
				read(false)
				// A RESET that came together with the message jumps ahead of it, but not of a
				// LOGOFF: it belongs to the login that follows.
				if n := resetsBuffered(in); n > early && !loggedOff && sess.interrupt.armed.Load() {
					sess.interrupt.pending.Add(int32(n - early)) //nolint:gosec // G115: the messages of one buffer
					early = n
				}
			}
			waiting.Store(false)
		}
		if !s.flushUnlessRequestPending(rb, peer, msgCh, remote) {
			return
		}
		select {
		case <-done:
			if sess.stored && len(msgCh) > 0 {
				// The request for the result of a write that is committed is here: the client
				// learns of the write before the connection ends (stored.go).
				done = nil
				continue
			}
			// Server shutdown or teardown: stop serving. The reader observes the
			// same cancellation and exits; the deferred cleanup joins it. When the
			// reader is what cancelled, it has noted its own reason first.
			peer.note(closeShutdown)
			return
		case <-sess.terminateSignal():
			// An operator called Server.TerminateTransaction for this session's
			// transaction. The rollback runs HERE, on the session's own goroutine,
			// because a Session is not safe to mutate from the caller's; the caller
			// has already cancelled the transaction's context, so any statement that
			// was executing has been interrupted (rmp #2176).
			if sess.txActive {
				s.log.Warn("bolt: explicit transaction terminated by operator request",
					slog.String("remote", remote))
				incCounter(metricTxTerminated)
				sess.terminateTxByOperator()
				syncTxTimer()
			}
			continue
		case <-txTimerC:
			// The open transaction reached whichever bound came first.
			txTimer = nil
			txTimerC = nil
			txTimerAt = time.Time{}
			if !sess.txActive && sess.idleBounded() {
				// An autocommit result stream left open and silent (design decision
				// D4): closing it releases its read snapshot. The client's next
				// message receives the TransactionTimedOut FAILURE.
				s.events.write(recordStreamIdle, slog.LevelWarn, "bolt: autocommit result stream idle too long; closed", nil,
					slog.String("remote", remote),
					slog.Duration("max_idle", s.opts.MaxTxIdleTime))
				incCounter(metricTxIdleReaped)
				sess.reapTimedOutTx()
			}
			if sess.txActive {
				// Which bound fired decides the log line and the metric: a SILENT
				// transaction and a merely long one are different operational
				// events, and conflating them hides the abandoned-BEGIN outage the
				// audit demonstrated (rmp #2175).
				idle := !sess.txIdleDeadline.IsZero() &&
					(sess.txDeadline.IsZero() || sess.txIdleDeadline.Before(sess.txDeadline))
				//
				// The metric is emitted HERE, not inside the teardown, for the
				// same reason the log line is: only this branch knows which bound
				// fired. metricTxTimedOut used to be incremented by the teardown
				// itself, which made it a superset of the idle reaps AND the
				// operator terminations and so erased the very distinction the
				// idle counter was added to draw (rmp #2560).
				//
				// Neither log line says "rolled back to release the writer lock"
				// any more: rmp #2305/#2306 retired that hold, and txregistry.go
				// records at length what an abandoned transaction actually costs
				// now — version memory, not other clients' progress.
				if idle {
					s.events.write(recordTxIdle, slog.LevelWarn, "bolt: explicit transaction idle too long; rolled back", nil,
						slog.String("remote", remote),
						slog.Duration("max_idle", s.opts.MaxTxIdleTime))
					incCounter(metricTxIdleReaped)
				} else {
					s.events.write(recordTxTimeout, slog.LevelWarn, "bolt: explicit transaction timed out; rolled back", nil,
						slog.String("remote", remote))
					incCounter(metricTxTimedOut)
				}
				sess.reapTimedOutTx()
			}
			continue
		case res := <-msgCh:
			done = connCtx.Done()
			awaited = res.awaited
			if res.err != nil {
				if errors.Is(res.err, errUnauthenticatedTooLarge) {
					// The answer of Neo4j (Status.Request.Invalid, then the
					// connection ends). A client still sending may see only the end.
					s.writeResponse(rb, peer, &proto.Failure{
						Code:    "Neo.ClientError.Request.Invalid",
						Message: fmt.Sprintf("message exceeds the limit of %d bytes before authentication", s.opts.MaxUnauthenticatedMessageBytes),
					}, remote)
				}
				return
			}
			// A RESET the reader counted has reached its position: the messages
			// ahead of it are answered, so it stops counting (rmp #3718).
			if res.jumpedReset {
				sess.interrupt.pending.Add(-1)
			}
			turn.begin(res.turn)
			handled = true

			// Decode request from PackStream bytes through the connection's own
			// reqDecoder (#1517, #3173). DecodeRequest fully materialises msg —
			// ReadString/ReadBytes copy into fresh allocations
			// (packstream/decoder.go), never aliasing the Decoder's bufio buffer —
			// so the decoder is free for the next message the moment it returns,
			// even on a decode error.
			msg, decErr := decodeWaiting(inbound, reqDec, res)
			if _, isTelemetry := msg.(*proto.Telemetry); isTelemetry && !telemetrySupported(ver) {
				// TELEMETRY exists from Bolt 5.4. proto.DecodeRequest accepts its
				// tag at every version, so an earlier connection refuses it here,
				// on the same path as any other unknown request tag (rmp #3710).
				msg, decErr = nil, errTelemetryBeforeV54
			}
			if decErr != nil {
				// The request was refused before the session saw it. The client
				// learns a fixed text: the decode error names framing internals
				// (task #1435).
				if !s.writeResponse(rb, peer, sess.refuse(s.refusal(decErr, remote)), remote) {
					return
				}
				// Before the login the state allows HELLO or LOGON alone, and any
				// other message is a protocol error, which ends the connection
				// (bolt/message.adoc, "Protocol errors"). A message the server had
				// no memory for may be one of the two, so the client can repeat it.
				if !sess.authenticated && !errors.Is(decErr, packstream.ErrInboundBudgetExceeded) {
					peer.note(closeProtocol)
					return
				}
				// The refusal may have ended a transaction.
				syncTxTimer()
				continue
			}

			// The client is demonstrably present, so push the open transaction's
			// idle deadline forward. This runs BEFORE dispatch and for EVERY
			// message, so any traffic counts — a message that goes on to fail still
			// proves the client has not abandoned the transaction (rmp #2175). It
			// deliberately does NOT extend the total-lifetime deadline, which is
			// what still bounds a transaction that keeps talking forever.
			sess.touchTx()

			// Dispatch to session. HandleMessage's error return is reserved for
			// internal-only failures (currently none: handlers surface
			// client-visible errors via *proto.Failure in 'responses'). The
			// defensive branch keeps a future internal-failure path from
			// disappearing silently.
			// A work context a RESET cancelled is replaced before the next
			// message runs; the RESET itself has cleared whatever ran under it.
			// The new cancel is published before busy is set: see the ordering
			// note on resetInterrupt.
			if workCtx.Err() != nil {
				workCancel()
				workCtx, workCancel = context.WithCancel(connCtx)
				sess.interrupt.setCancel(workCancel)
			}
			sess.interrupt.busy.Store(true)
			responses, handlerErr := sess.HandleMessage(workCtx, msg)
			sess.interrupt.busy.Store(false)
			if sess.authenticated != authenticated {
				authenticated = sess.authenticated
				peer.authChanged(authenticated, s.opts.AuthTimeout)
			}
			if handlerErr != nil {
				// A failed record-stream write means the wire may hold a partial
				// chunked message: no further well-formed message can be sent.
				// Tear the connection down; the write error was already logged
				// by writeResponse and the session has reclaimed its cursor and
				// any open transaction (see Session.abortStream).
				if errors.Is(handlerErr, errRecordWrite) {
					return
				}
				s.log.Error("bolt: handler error",
					slog.String("remote", remote),
					slog.String("err", handlerErr.Error()))
				if !s.writeResponse(rb, peer, &proto.Failure{
					Code: "Neo.DatabaseError.General.UnknownError",
					// Route through sanitiseErr so this branch upholds the same
					// no-internal-leak invariant as every other FAILURE path: a
					// future handler returning an unwrapped internal error must
					// not disclose Go internals/paths to the client (CWE-209).
					// The full error is already logged server-side just above.
					Message: sess.sanitiseErr(handlerErr),
				}, remote) {
					return
				}
			}

			// Send all response messages.
			over := false
			for _, resp := range responses {
				err := s.respond(rb, peer, resp, remote)
				if err == nil {
					continue
				}
				// The metadata of a SUCCESS that PackStream cannot carry, such as a
				// plan nested too deep, fail the request; nothing of the message was
				// sent (rmp #4067).
				var enc *encodeError
				over = !errors.As(err, &enc) || !s.writeResponse(rb, peer, sess.unencodable(enc.err), remote)
				break
			}
			if over {
				return
			}

			// A RUN that opened an autocommit result stream starts its idle bound
			// now, and a PULL that ended one clears it (design decision D4).
			sess.touchTx()
			// Re-arm or stop the transaction-timeout reaper to match the new state.
			syncTxTimer()

			// Refresh what a transaction listing shows: the session's new state and,
			// for a RUN, the statement now executing (rmp #2176).
			if run, isRun := msg.(*proto.Run); isRun {
				sess.reportTx(run.Query)
			} else {
				sess.reportTx("")
			}

			// Exit the loop when the session transitions to DEFUNCT.
			if sess.state == StateDefunct {
				if _, bye := msg.(*proto.Goodbye); bye {
					peer.note(closeClient)
				} else {
					peer.note(closeProtocol)
				}
				s.log.Debug("bolt: session defunct, closing", slog.String("remote", remote))
				return
			}
		}
	}
}

// errTelemetryBeforeV54 is the decode error logged for a TELEMETRY message on a
// connection that negotiated a Bolt version below 5.4, where the message does
// not exist.
var errTelemetryBeforeV54 = errors.New("bolt: TELEMETRY (tag 0x54) is not defined before Bolt 5.4")

// readResultT is one outcome of a reader-goroutine read handed to the message
// loop: a framed message (raw, err == nil) or the terminal read error (err).
// jumpedReset marks a RESET that resetInterrupt.observe counted.
//
// charged is what raw holds of the inbound budget until it is decoded. refused is
// why a message was dropped before it was decoded: the loop answers it in its
// place. awaited asks the loop to signal the reader once it has dealt with the
// message. turn says that the reader reads no more until it is told to (readTurn).
type readResultT struct {
	err         error
	refused     error
	raw         []byte
	charged     int64
	jumpedReset bool
	awaited     bool
	turn        bool
}

// refusal logs why a request was refused before the session saw it and returns the
// FAILURE that says so.
func (s *Server) refusal(err error, remote string) *proto.Failure {
	switch {
	case errors.Is(err, packstream.ErrInboundBudgetExceeded):
		// Aggregate memory pressure, not a malformed message (#1845, CWE-770).
		var need int64
		if r, ok := errors.AsType[*packstream.InboundRefusal](err); ok {
			need = r.Need
		}
		s.events.write(recordInboundMemory, slog.LevelWarn, "bolt: inbound decode memory budget exceeded", nil,
			slog.String("remote", remote), slog.Int64("needed", need))
		return inboundFailure(s.inbound, need)
	case errors.Is(err, proto.ErrMessageTooLarge):
		s.events.write(recordTooLarge, slog.LevelWarn, "bolt: message exceeds Options.MaxMessageBytes", nil, slog.String("remote", remote))
		return &proto.Failure{
			Code:    "Neo.ClientError.Request.Invalid",
			Message: fmt.Sprintf("message exceeds the limit of %d bytes", s.opts.MaxMessageBytes),
		}
	default:
		s.events.write(recordMalformed, slog.LevelWarn, "bolt: decode error", err, slog.String("remote", remote))
		return &proto.Failure{Code: "Neo.ClientError.Request.Invalid", Message: "malformed Bolt message"}
	}
}

// errUnauthenticatedTooLarge ends a connection that sent a message larger than
// Options.MaxUnauthenticatedMessageBytes before it logged in.
var errUnauthenticatedTooLarge = errors.New("bolt: message exceeds Options.MaxUnauthenticatedMessageBytes before authentication")

// minInboundCharge is the size from which a waiting message, or the parameters of
// an open result, are charged to the inbound budget. Below it the charge would
// cost two updates of a counter shared by every connection for each message, and
// the memory is of the order of what a connection holds anyway.
const minInboundCharge = 4 << 10

// chargeWaiting returns raw as a read result, charged to the budget inbound until
// decodeWaiting takes it. The framing reader gave its own charge back when it
// returned raw.
func chargeWaiting(inbound *packstream.InboundBudget, raw []byte) readResultT {
	n := int64(cap(raw))
	switch {
	case n < minInboundCharge:
		return readResultT{raw: raw}
	case !inbound.TryReserve(n):
		return readResultT{refused: &packstream.InboundRefusal{Need: n}}
	default:
		return readResultT{raw: raw, charged: n}
	}
}

// decodeWaiting decodes a message the reader delivered and gives its charge back,
// whatever the outcome.
func decodeWaiting(inbound *packstream.InboundBudget, dec *reqDecoder, res readResultT) (any, error) {
	defer inbound.Release(res.charged)
	if res.refused != nil {
		return nil, res.refused
	}
	if isResultRequest(res.raw) {
		inbound = nil // as small as what chargeWaiting leaves out, and it can ask for a stored write
	}
	msg, err := dec.decodeRequestBudgeted(res.raw, inbound)
	if r, ok := errors.AsType[*packstream.InboundRefusal](err); ok {
		r.Need += res.charged // the message holds both forms at once
	}
	return msg, err
}

// isLogoff reports whether raw is a LOGOFF request: a TINY_STRUCT marker with no
// fields and its tag.
func isLogoff(raw []byte) bool {
	return len(raw) == 2 && raw[0] == 0xB0 && raw[1] == proto.TagLogoff
}

// sendRead delivers a read result to the message loop, or returns false if the
// connection context was cancelled first (the loop has gone away). It is the
// reader goroutine's single hand-off point.
func sendRead(ctx context.Context, ch chan<- readResultT, res readResultT) bool {
	select {
	case ch <- res: // also when ctx has ended: the loop may still answer it (stored.go)
		return true
	default:
	}
	select {
	case ch <- res:
		return true
	case <-ctx.Done():
		return false
	}
}

// readDeadlineAt converts the configured idle bound into the absolute deadline
// to install on the connection before a read or a write.
//
// A non-positive bound yields the ZERO time, which [net.Conn.SetReadDeadline]
// documents as "no deadline". The alternative — time.Now().Add(d) with d == 0 —
// is an IMMEDIATE deadline that has already expired by the time the read
// begins, so every read would fail with os.ErrDeadlineExceeded and no
// connection could complete a single message. Since rmp #2807 made zero the
// DEFAULT for Options.ConnTimeout, that distinction is on the path every
// default-configured server takes, which is why it is a named function with its
// own test rather than an inline branch.
func readDeadlineAt(d time.Duration) time.Time {
	if d <= 0 {
		return time.Time{} // clear: no deadline at all
	}
	return time.Now().Add(d)
}

// flushUnlessRequestPending is the FIRST of the two places that discharge the
// flush obligation stated in handleConn's message loop, and the only one that
// covers the loop going to sleep. It reports whether the connection may
// continue; false means the write side is broken and the caller must tear down.
//
// It flushes unless a request is already in hand. len(msgCh) > 0 is positive
// proof that the loop's receive cannot block — the loop is that channel's only
// receiver, so a buffered value cannot be taken by anyone else — and therefore
// that the client is not waiting on bytes this server is holding. Reading zero
// costs one flush, which is exactly the behaviour before rmp #2834; the test is
// conservative in the safe direction and cannot deadlock.
//
// No deadline is set here: each write carries the stall bound of peerConn, and
// writeResponse sets that of Options.ConnTimeout. The buffer can only be dirty because a
// response was written during this iteration, and every response goes through
// writeResponse. On the iterations that wrote nothing the buffer
// is empty and Flush is a no-op.
func (s *Server) flushUnlessRequestPending(rb *respBuf, peer *peerConn, msgCh <-chan readResultT, remote string) bool {
	if len(msgCh) > 0 {
		return true
	}
	if err := rb.flush(); err != nil {
		peer.noteWriteError(err)
		s.events.write(recordWrite, slog.LevelWarn, "bolt: write error", err, slog.String("remote", remote))
		return false
	}
	return true
}

// flushOnTeardown is the SECOND of the two places that discharge the flush
// obligation, and the only one that covers a return out of the message loop. A
// FAILURE written on a path that then tears the connection down — a decode
// error, a handler error, a terminal state transition — is still in the
// writer's buffer when the loop exits, and this is what delivers it.
//
// It carries its own deadline, shorter than Options.StallTimeout: a peer that has
// stopped reading must not pin this goroutine, and its MaxConnections semaphore
// slot, on a
// path where delivery is already best effort. A failure here is not actionable —
// the connection is going away either way — so it is logged at Debug.
func (s *Server) flushOnTeardown(rb *respBuf, peer *peerConn, remote string) {
	_ = peer.SetWriteDeadline(time.Now().Add(teardownFlushTimeout))
	if err := rb.flush(); err != nil && !isConnClosed(err) {
		s.log.Debug("bolt: final response flush failed on teardown",
			slog.String("remote", remote),
			slog.String("err", err.Error()))
	}
}

// writeResponse is [Server.respond] for a message that always encodes, a FAILURE. It
// returns false when the caller must tear the connection down.
func (s *Server) writeResponse(rb *respBuf, peer *peerConn, msg any, remote string) bool {
	err := s.respond(rb, peer, msg, remote)
	var enc *encodeError
	if errors.As(err, &enc) {
		s.events.write(recordEncode, slog.LevelError, "bolt: response not encodable", err, slog.String("remote", remote))
	}
	return err == nil
}

// respond sets the per-message write deadline (idle ConnTimeout) and writes one
// response. It centralises the write-deadline handling the per-read deadline (now
// owned by the reader goroutine) no longer covers.
//
// An [*encodeError] means that the message cannot be encoded: nothing of it was
// written, the framing is intact, and the caller answers with FAILURE. Every other
// error is a failed write, logged here, after which the caller tears the connection
// down.
func (s *Server) respond(rb *respBuf, peer *peerConn, msg any, remote string) error {
	// Zero ConnTimeout CLEARS the write deadline rather than arming an immediate
	// one; see readDeadlineAt.
	_ = peer.SetWriteDeadline(readDeadlineAt(s.opts.ConnTimeout)) // a write error below tears the conn down anyway
	if f, ok := msg.(*proto.Failure); ok {
		noteFailure(f.Code)
	}
	err := sendResponse(rb, msg)
	if err == nil {
		return nil
	}
	var enc *encodeError
	if errors.As(err, &enc) {
		return err
	}
	peer.noteWriteError(err)
	s.events.write(recordWrite, slog.LevelWarn, "bolt: write error", err, slog.String("remote", remote))
	return err
}

// encodeError reports a response that PackStream cannot carry: a value nested deeper
// than the limit, a length above 32 bits, or a type without an encoding. The message
// was encoded into the buffer of the connection only, so none of it is on the wire.
type encodeError struct {
	msg any // the response
	err error
}

// Error implements error.
func (e *encodeError) Error() string {
	return fmt.Sprintf("bolt: encode response %T: %v", e.msg, e.err)
}

// Unwrap returns the error of the encoder.
func (e *encodeError) Unwrap() error { return e.err }

// reqDecoder bundles a reusable bytes.Reader with the packstream Decoder
// permanently bound to it, so the per-message request read path allocates
// neither a Decoder (with its 4 KiB bufio.Reader) nor a bytes.Reader for every
// inbound Bolt message (#1517).
//
// Ownership: each connection owns exactly one reqDecoder, created by handleConn
// and dropped with the connection; there is no shared pool. A package-level
// sync.Pool here allocated a fresh Decoder on every miss, and under the race
// detector sync.Pool.Put drops one value in four by design, so a race-enabled
// run built a new decoder for about one request in four (rmp #3173, the same
// cause as the response encoder in #3171; see respBuf).
//
// Bound: one reqDecoder per live connection, so at most MaxConnections in
// total; each retains a fixed ~4.2 KiB (the Decoder, its 4 KiB bufio.Reader and
// the bytes.Reader header). It retains no message bytes: the reader is pointed
// at each frame only for the duration of its decode.
//
// Concurrency: a reqDecoder is NOT safe for concurrent use. It is used only by
// its connection's single message-handling goroutine, which decodes one request
// at a time.
type reqDecoder struct {
	rd  bytes.Reader
	dec *packstream.Decoder
}

// newReqDecoder returns a reqDecoder whose Decoder reads from its own reader.
func newReqDecoder() *reqDecoder {
	rq := &reqDecoder{}
	rq.dec = packstream.NewDecoder(&rq.rd)
	return rq
}

// decodeRequestBudgeted decodes one Bolt request from raw, charging its decoded
// collections against the engine-wide inbound budget so aggregate pre-auth
// decode memory is bounded across connections (#1845). The reserved bytes are
// returned when decoding completes — on the normal, error, and panic paths
// alike — via a deferred release. A nil/disabled budget makes this a plain
// decode with no extra accounting.
func (rq *reqDecoder) decodeRequestBudgeted(raw []byte, budget *packstream.InboundBudget) (any, error) {
	rq.rd.Reset(raw)
	// Reset discards any bytes a prior decode left buffered, detaches a stale
	// budget, and recomputes the message byte bound from the new frame.
	rq.dec.Reset(&rq.rd)
	rq.dec.SetInboundBudget(budget)
	defer func() {
		rq.dec.ReleaseInboundBudget()
		// Drop the reference to the frame so an idle connection does not pin
		// the last request's bytes.
		rq.rd.Reset(nil)
	}()
	return proto.DecodeRequest(rq.dec)
}

// respBuf is the send buffer of a connection with the packstream Encoder bound to
// it (#1518). A message is encoded where it is sent from: behind room for its chunk
// header, which is filled in once the length is known (rmp #4189). It used to go
// through a buffer of the encoder, one of the message and one of the connection.
//
// Ownership: each connection owns exactly one respBuf, created by handleConn
// and dropped with the connection; there is no shared pool. A package-level
// sync.Pool here allocated a fresh respBuf on every miss, and under the race
// detector sync.Pool.Put drops one value in four by design, so a race-enabled
// run allocated a new encoder for about one message in four (5.5 GB in the
// production profile of the former deterministic simulator (removed in rmp #3723), rmp #3171). Binding the encoder to the
// connection is also what the reference Bolt implementations do: the
// neo4j-go-driver keeps one chunker buffer and packer per connection
// (neo4j/internal/bolt/bolt5.go, chunker.go), and the Neo4j server installs its
// PackStream encoders per Netty channel (PackstreamStructEncoder,
// ChunkFrameEncoder).
//
// Bound: one respBuf per live connection, so at most MaxConnections in total;
// each holds at most respFlushAt bytes and one message, and keeps no more than
// maxRetainedRespBufCap once they are sent.
//
// Concurrency: a respBuf is NOT safe for concurrent use. It is used only by its
// connection's single message-handling goroutine.
type respBuf struct {
	w   io.Writer
	enc *packstream.Encoder // writes into buf
	err error               // of the first failed write: nothing is sent after it
	buf bytes.Buffer        // whole messages in their chunks, not yet sent
}

// newRespBuf returns a respBuf that sends to w.
func newRespBuf(w io.Writer) *respBuf {
	rb := &respBuf{w: w}
	rb.enc = packstream.NewEncoder(&rb.buf)
	return rb
}

// maxRetainedRespBufCap bounds the backing array a respBuf may retain between
// messages: a single oversized RECORD (a large string/list property) must not
// pin a big buffer for the rest of the connection's life. A buffer that grew
// past this is released once it is sent, and the next message starts from an
// empty buffer.
const maxRetainedRespBufCap = 64 << 10 // 64 KiB

// respFlushAt is the number of waiting bytes from which a respBuf sends them on its own.
const respFlushAt = 4 << 10

// maxChunkBytes is the most that the two bytes of a chunk header can announce.
const maxChunkBytes = math.MaxUint16

// sendResponse encodes one response message, in its chunks, behind those that wait in
// rb, which must be the calling connection's own (#1518, #3171). It returns an
// [*encodeError] when msg cannot be encoded: nothing of it is then left in rb. Any
// other error is a failed write.
//
// It ENCODES; it does not deliver. The message loop sends what waits at the one point
// where its goroutine could otherwise block waiting for the client. See "The flush
// obligation" in handleConn for the invariant and the argument that it holds.
//
// That division is what makes both savings possible at once. A K-row result
// costs O(bytes/respFlushAt) writes instead of K — flushing per RECORD measured
// 70% of all server CPU in write(2) under a row-returning query
// (docs/cpu-vs-neo4j-memgraph-2026-08-11.md §4) — and a pipelined RUN+PULL,
// which the client delivers in ONE write, is answered in one write instead of
// two (rmp #2834). respFlushAt remains the ceiling underneath both.
func sendResponse(rb *respBuf, msg any) error {
	if rb.err != nil {
		return fmt.Errorf("bolt: write response %T: %w", msg, rb.err)
	}
	start := rb.buf.Len()
	rb.buf.Write([]byte{0, 0}) // the header of the first chunk; a bytes.Buffer does not fail
	if err := encodeResponse(rb.enc, msg); err != nil {
		rb.buf.Truncate(start)
		return &encodeError{msg: msg, err: err}
	}
	rb.buf.Write([]byte{0, 0}) // the end of the message
	n := rb.buf.Len() - start - 4
	var err error
	switch {
	case n > maxChunkBytes:
		err = rb.sendChunks(start, n)
	default:
		binary.BigEndian.PutUint16(rb.buf.Bytes()[start:], uint16(n)) //nolint:gosec // G115: n is at most maxChunkBytes here
		if rb.buf.Len() >= respFlushAt {
			err = rb.flush()
		}
	}
	if err != nil {
		return fmt.Errorf("bolt: write response %T: %w", msg, err)
	}
	return nil
}

// encodeResponse writes msg to enc, which writes into the buffer of a respBuf and has
// nothing to flush.
func encodeResponse(enc *packstream.Encoder, msg any) error {
	if rec, ok := msg.(*proto.Record); ok {
		// RECORD rows take the typed-scalar fast path, which skips the per-cell
		// any-box on an all-scalar row and is byte-identical to EncodeResponse
		// otherwise (#1838). Every other message type uses the generic encoder.
		return encodeRecordFast(enc, rec.Data)
	}
	return proto.EncodeResponse(enc, msg)
}

// flush sends what waits in rb. After a failed write it returns that error and sends
// nothing more: the client may have a part of a message.
func (rb *respBuf) flush() error {
	if rb.err != nil {
		return rb.err
	}
	if rb.buf.Len() == 0 {
		return nil
	}
	_, rb.err = rb.w.Write(rb.buf.Bytes())
	rb.sent()
	return rb.err
}

// sendChunks sends everything in rb, whose last message has n bytes, too many for one
// chunk, behind the room for a header at start. The header of each later chunk goes over the
// two bytes in front of it, which are sent by then, so that nothing is moved.
func (rb *respBuf) sendChunks(start, n int) error {
	b := rb.buf.Bytes()
	from, header := 0, start // what waits in front goes with the first chunk
	for n > 0 && rb.err == nil {
		size := min(n, maxChunkBytes)
		n -= size
		binary.BigEndian.PutUint16(b[header:], uint16(size))
		to := header + 2 + size
		if n == 0 {
			to += 2 // the end of the message
		}
		_, rb.err = rb.w.Write(b[from:to])
		header = to - 2
		from = header
	}
	rb.sent()
	return rb.err
}

// sent empties the buffer, and lets go of a large one.
func (rb *respBuf) sent() {
	if rb.buf.Cap() > maxRetainedRespBufCap {
		rb.buf = bytes.Buffer{}
		return
	}
	rb.buf.Reset()
}

// isTimeout reports whether err is an I/O deadline (timeout) error, e.g. the
// read deadline set before each message firing. It is used to distinguish a
// transaction-timeout reap from a hard read error in the message loop.
func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// isConnClosed reports whether an error is a benign connection-closed error
// (used to suppress noisy log lines on clean teardown).
func isConnClosed(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe)
}
