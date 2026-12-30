# Bolt v5 Server

GoGraph includes a Bolt v5 server compatible with the official Neo4j drivers
and `cypher-shell`; see [Driver compatibility](#driver-compatibility).

## Quick start

A program that serves an in-memory graph. For a store on disk, see
[Deployment](#deployment).

```go
package main

import (
	"context"
	"log"

	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func main() {
	// Cypher has no edge weights, so the graph is weightless; see
	// docs/cypher.md, "Graph configuration".
	g, err := lpg.New[string, float64](lpg.Config{Weightless: true}, codec.String(), nil)
	if err != nil {
		log.Fatalf("graph: %v", err)
	}
	eng := cypher.NewEngine(g)

	// NewServer refuses a nil Auth with ErrNoAuthHandler. NoAuthHandler accepts
	// every client and is for development only; see Authentication below.
	// Closer closes the graph after the last connection has ended.
	srv, err := server.NewServer(eng, server.Options{
		Auth:   server.NoAuthHandler{},
		Closer: g,
	})
	if err != nil {
		log.Fatalf("bolt: %v", err)
	}
	if err := srv.ListenAndServe(context.Background(), "127.0.0.1:7687"); err != nil {
		log.Fatalf("bolt: %v", err)
	}
}
```

## Supported Bolt versions

- Bolt 5.0–5.6 (preferred)
- Bolt 4.4 (fallback)

The server selects from the client's first matching version slot, the highest
supported minor within that slot's range (rmp #3711).

## Authentication

```go gate:given=
opts := server.Options{
    Auth: server.BasicAuthHandler{
        Validate: server.ConstantTimeValidate("neo4j", "password"),
    },
}
```

`ConstantTimeValidate` accepts one principal and compares in constant time. A
`Validate` function of your own must return `server.ErrAuthFailed` (or another
error) to refuse, and must not compare secrets with `==`.

## TLS

The server wraps an accepted connection with whatever `*tls.Config` it is given,
verbatim: it imposes no minimum version and no cipher policy of its own, and a
nil `TLSConfig` means plain TCP (`NewServer` logs a warning in that case).
`DefaultTLSConfig` is the hardened starting point — a TLS 1.2 floor and an
AEAD-only ECDHE cipher list for the 1.2 handshake, with TLS 1.3 negotiated
automatically. It carries no certificate, so the caller must supply one:

```go gate:given=cert
cfg := server.DefaultTLSConfig()
cfg.Certificates = []tls.Certificate{cert}
opts := server.Options{TLSConfig: cfg}
```

To rotate certificates without restarting the server, wire the on-disk
reloader instead of a fixed certificate. `CertReloader` swaps the live
certificate only once the new pair reads, parses, pairs, and its leaf is valid
at the current instant; a reload that fails any of those leaves the working
certificate in service and reports the error through `onError`:

```go gate:given=stop
reloader, err := server.NewCertReloader("/etc/gograph/tls.crt", "/etc/gograph/tls.key", nil)
if err != nil {
    log.Fatalf("bolt: tls: %v", err)
}
go reloader.Watch(1*time.Minute, stop)

cfg := server.DefaultTLSConfig()
cfg.GetCertificate = reloader.GetCertificate
opts := server.Options{TLSConfig: cfg}
```

To require a certificate from each client (mutual TLS), set `ClientAuth` and the
CAs that issue the client certificates:

```go
import (
	"crypto/tls"
	"crypto/x509"
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
)

func mutualTLS(cert tls.Certificate, clientCAs []byte) (*tls.Config, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(clientCAs) {
		return nil, errors.New("no CA certificate for clients")
	}
	cfg := server.DefaultTLSConfig()
	cfg.Certificates = []tls.Certificate{cert}
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	cfg.ClientCAs = pool
	return cfg, nil
}
```

A client must send its leaf certificate and every intermediate that is not in
`ClientCAs`. A client that is refused gets no Bolt session. With TLS 1.3 it sees the
refusal at its first read, after its own handshake has succeeded. A valid
certificate does not replace the login: the `Auth` handler still decides, and it is
not given the certificate. `CertReloader` changes the certificate of the server only,
never `ClientCAs`.

## Limits and backpressure

`Options` exposes the bounds that protect the server under load.

**`ConnTimeout`, `MaxTxIdleTime`, `DefaultTxTimeout` and `DefaultStatementTimeout`
carry a three-way contract** (rmp #2807): `0` — the zero
value, and the default for all four — **disables** the bound; a positive value
applies it verbatim, with no default substituted; a **negative value is refused**
by `NewServer`, which returns a `*server.NegativeTimeoutError` naming the field
and the value (every offending field is reported at once, and
`errors.Is(err, server.ErrNegativeTimeout)` classifies it).

Every other field below falls back to a default when left at the zero value. In
`AuthTimeout` and `StallTimeout`, `server.NoTimeout` (-1) removes the bound, and
any other negative value is refused with the same error.

| Field | Default | Effect |
|---|---|---|
| `MaxConnections` | 1024 | Upper bound on concurrent connections. When the limit is reached, a newly accepted connection is closed immediately rather than queued. |
| `MaxMessageBytes` | `proto.DefaultMaxMessageBytes` (16 MiB) | Caps the cumulative payload of one Bolt message reassembled across chunks, closing the Slowloris-style vector of an unbounded chunk stream. A larger message is discarded and answered with `Neo.ClientError.Request.Invalid`, which drivers do not retry. |
| `MaxUnauthenticatedMessageBytes` | `DefaultMaxUnauthenticatedMessageBytes` (16 KiB) | Replaces `MaxMessageBytes` while the client is not logged in: until its `LOGON` succeeds (`HELLO` before Bolt 5.1), and after a `LOGOFF`. A larger message is answered with `Neo.ClientError.Request.Invalid` and the connection is closed. It bounds what clients without credentials can hold together: `MaxConnections` times this value. A bearer token of 8 KiB fits; raise the limit for larger credentials, such as Kerberos tickets with many groups. Neo4j has the same limit at 8 KiB (`internal.server.bolt.unauth_max_inbound_bytes`). |
| `MaxInFlightPerConnection` | `DefaultMaxInFlightPerConnection` (1024) | Caps the number of `RUN` statements issued inside a single explicit transaction before `COMMIT`/`ROLLBACK`. Exceeding it returns a `Neo.ClientError.General.LimitExceeded` failure. Auto-commit cursors are not counted. |
| `ConnTimeout` | `DefaultConnTimeout` (**0 — disabled**) | Per-connection read deadline, reset before each message read when set. It is off by default because it also runs while the server executes the client's own statement, and so closes busy connections. Liveness against a peer that has vanished comes from TCP keep-alive instead (see [Liveness: TCP keep-alive](#liveness-tcp-keep-alive)). Set it to reclaim a connection that is alive but silent; note that it also bounds a single long statement, so size it above the slowest statement expected, not merely above think-time. It is not needed against clients that do not authenticate or stop half-way: `AuthTimeout` and `StallTimeout` bound those by default. |
| `AuthTimeout` | `DefaultAuthTimeout` (30 s) | Time from the accept of a connection to its successful `LOGON` (`HELLO` before Bolt 5.1), TLS handshake and version negotiation included, and from a `LOGOFF` to the next `LOGON`. One deadline for the whole phase: no message renews it. The connection is closed without a message. The time the `AuthHandler` takes counts, so a handler that asks a slow remote service needs a larger value. Neo4j applies the same 30 s (`internal.server.bolt.unauth_connection_timeout`). |
| `StallTimeout` | `DefaultStallTimeout` (15 min) | How long the server waits, in the middle of a transfer, for a client that neither reads nor sends one more byte: while it writes a response, and while it reads a message that has begun. Each byte that moves starts it again, so a slow client is not closed; a stalled one is closed between one and two times the value after the last byte. A connection idle between messages, or waiting for a long statement, is not subject to it. Neo4j applies the same 15 min to a client that does not read (`internal.dbms.bolt.outbound_buffer_throttle.max_duration`). The kernel reports progress only when a good part of the socket buffers (several MiB) is free again, so a much lower value closes slow clients that do read. |
| `ServerAgent` | `DefaultServerAgent` (`Neo4j/5.26.0-GoGraph`) | The `server` agent in the `SUCCESS` of `HELLO`. The official Java driver, and `cypher-shell` with it, refuses a server whose agent does not begin with `Neo4j/`. The default therefore names the Neo4j release whose clients the server is compatible with, and GoGraph behind it. It does not promise every feature of that release. Another beginning keeps those clients out. |
| `DatabaseName` | `DefaultDatabaseName` (`neo4j`) | The name reported in result metadata for a client that selects no database. A client that names one has its own name echoed back. See the `db` note under [Protocol conformance notes](#protocol-conformance-notes). |
| `MaxTxIdleTime` | `DefaultMaxTxIdleTime` (**0 — disabled**) | How long an **open** explicit transaction, or an open autocommit result stream (see [Streamed results](#streamed-results)), may go without the client sending a message, after which the transaction is rolled back or the stream closed. Distinct from `DefaultTxTimeout`, which caps total lifetime however busy the transaction is. **Disabled by default since rmp #2807** — 5 s until rmp #2806, then 30 minutes — matching PostgreSQL's `idle_in_transaction_session_timeout`. Set it to reclaim an abandoned transaction; see [Abandoned transactions](#abandoned-transactions) for what leaving it disabled costs. |
| `MaxOpenTxPerPrincipal` | `DefaultMaxOpenTxPerPrincipal` (2048) | How many explicit transactions one authenticated principal may hold **open** at once, across all its connections. Exceeding it fails the `BEGIN` with `Neo.TransientError.Transaction.MaximumTransactionLimitReached` — Neo4j's own TRANSIENT code, so a driver retries — and the session enters **FAILED**, like every refused `BEGIN`, so a `RUN` pipelined behind it is `IGNORED`; the retry follows a `RESET` (rmp #3187, superseding the READY of rmp #2561). A negative value disables it. Under the default configuration the quota cannot bind: a connection holds at most one open transaction and `MaxConnections` defaults to 1024, so the connection ceiling is reached first. It binds again for an operator who raises `MaxConnections` above 2048, and it is what isolates one principal from another (rmp #2419). |
| `MaxInboundDecodeBytes` | derived, or `DefaultMaxInboundDecodeBytes` (1 GiB) | Engine-wide ceiling on the memory that messages received from **all** connections occupy: a message while it arrives and until it is decoded, its collections and texts while they are decoded, and the text and parameters of a `RUN` until its result ends — read to its last row, discarded, or closed with its transaction. Waiting messages and parameters below 4 KiB are not counted. A message of several chunks needs about twice its size for the moment in which its chunks are joined, and its encoded and decoded form together while it is decoded. Zero derives one eighth of `GOMEMLIMIT` when the operator has set one; otherwise it takes one eighth of the cgroup memory limit, less the page cache, when that is below 1 GiB, and 1 GiB when it is not; `MaxInboundDecodeBytesUnlimited` (-1) opts out. The more a connection holds, the more of the pool it leaves to the others: one eighth, and beside it 16 times what it holds, up to one quarter. So ordinary requests, batches of some thousand rows with the default pool included, go through while other connections hold large messages they do not finish; one connection holds at most five eighths, and all large messages together no more. One eighth divided by `MaxConnections`, 128 KiB with the defaults, is there for each connection at any time. When the pool is drawn down, a message is discarded and answered with the retryable `Neo.TransientError.General.OutOfMemoryError`; the session enters `FAILED`, and the driver retries on the same connection. A message that needs more than five eighths of the pool does not fit an empty one either, and is answered with `Neo.ClientError.Request.Invalid`, which no driver repeats: so a message of up to five sixteenths of the pool passes when it holds large texts, 10 MiB with a pool of 32 MiB, and much less when it holds many small values, which take up to 1 KiB for each row of a batch. While others hold the pool, a message whose decoded form alone is too large can get the retryable code first. The ceiling bounds live memory. The process can occupy more, because Go collects unused memory late: set `GOMEMLIMIT` for a bound on the process. |
| `DefaultTxTimeout` | `DefaultTxTimeout` (**0 — disabled**) | Total wall-clock lifetime of an explicit transaction when the client sends no `tx_timeout` of its own, however busy it is. A client-supplied `tx_timeout` takes precedence. PostgreSQL's `transaction_timeout` and Neo4j's `db.transaction.timeout` are also 0 by default. Without it, a transaction that keeps talking and never ends holds undo space and, once it has written, a write slot for as long as its connection lives. |
| `DefaultStatementTimeout` | `DefaultStatementTimeout` (**0 — disabled**) | The autocommit counterpart: the bound applied to a bare `RUN` outside an explicit transaction when the client supplies no timeout: the `RUN` extra `tx_timeout` in milliseconds (the key the Bolt specification defines and the official drivers send), or, only when `tx_timeout` is absent, the legacy key `timeout`. A client timeout binds that one statement only. A `tx_timeout` that is not a positive Integer within range counts as unset and still disables the `timeout` fallback. Inside an explicit transaction a `RUN` timeout is not used; the transaction's own deadline, set at `BEGIN`, applies. **Disabled by default since rmp #2807** — 30 s until rmp #2806, then 30 minutes — matching PostgreSQL's `statement_timeout`. THE COST, stated plainly: a default server has no wall-clock bound on an autocommit statement, which is the state #1828 recorded as a defect. A super-linear query whose result collapses to a single row (a disconnected Cartesian product such as `MATCH (a),(b),(c),(d),(e) RETURN count(*)`) never trips the row or byte caps and pins a CPU core until it finishes or the client disconnects. What still bounds it: the engine's result caps for any statement whose result actually grows, `MaxConnections` for how many can run at once, and cancellation on disconnect. Set this field, or `MaxStatementTimeout`, to bound it by the clock. |
| `MaxStatementTimeout` | 0 (no server-side cap) | Server-side ceiling on per-statement execution time. A client-supplied timeout (`tx_timeout`, or `timeout` when `tx_timeout` is absent) is silently clamped to it, and when positive it is applied unconditionally to a client that supplies none. |

### Every wait a client controls

Each wait of the server that ends only when a client acts has a bound:

| Wait | Bound | Default |
|---|---|---|
| A free connection slot | None is waited for: a connection past `MaxConnections` is closed at once | 1024 slots |
| TLS handshake and version negotiation | `DefaultHandshakeTimeout`, fixed; ended at once when the server stops | 10 s |
| Accept to `LOGON`, and `LOGOFF` to `LOGON`, whatever is sent meanwhile | `AuthTimeout` | 30 s |
| The rest of a message that has begun | `StallTimeout` without a byte, and `ConnTimeout` for the whole message | 15 min, and none |
| The client to read a response | `StallTimeout` without a byte, and `ConnTimeout` for one message | 15 min, and none |
| The next message, after `LOGON` | `ConnTimeout`; TCP keep-alive when the client's host is gone | none; 30 s |
| The next message, in an open transaction or result stream | `MaxTxIdleTime`, `DefaultTxTimeout` | none |
| The last response, when a connection ends | Fixed | 2 s |
| The TLS `close_notify`, when a connection ends | Fixed, in `crypto/tls` | 5 s |
| Connections to end, in `Shutdown` and when the context of `Serve` ends | The context of `Shutdown`, at most 30 s; then they are closed | 30 s |

**An authenticated client may stay idle for ever by default, and that is the one
wait without a limit.** The official drivers depend on it: `neo4j-go-driver` keeps
a pooled connection for one hour (`MaxConnectionLifetime`) and by default does not
test it before use (`ConnectionLivenessCheckTimeout`). A host that wants a limit
sets `ConnTimeout`.

These bounds limit how long a client can hold a slot, not how often it can come
back. Limit connections per address in front of a server that untrusted networks
can reach.

Whichever bound ends a connection, its open transaction is rolled back and its
slot is freed, and `bolt.server.conn.closures` counts it by reason (see
[Metrics](#metrics)).

**Errors of `Accept`.** When the process has no free file descriptor (`EMFILE`,
`ENFILE`), or a queued client gave up, `Serve` waits 5 ms, doubling up to 1 s, and
accepts again. `bolt.server.accept.errors` counts these errors, and a warning is
logged at most once per second. An error of the listener itself ends `Serve`,
which returns it.

The four remaining fields are not bounds and so are not in the table: `Auth`
(required — see [Authentication](#authentication)), `TLSConfig` (see [TLS](#tls)),
`Closer` (see [Deployment](#deployment)), and `Logger`, the structured logger that
receives both accept-loop and session-level events; leave it nil for the default
`slog` handler.

**What clients can write to the log is bounded.** Of each kind of `WARN` and `ERROR`
record that a client can cause, such as a malformed message, a failed statement or a
refused password, the server writes up to 64 at once and then one each second; the
next one it writes says in `suppressed_since_last_line` how many it left out. Errors
that a client can cause at will (a statement at fault, also inside
`CALL { … } IN TRANSACTIONS`, a refused password, a write conflict, write slots that
open transactions hold, an exhausted memory pool) and faults of the server (its storage, the backend of an `AuthHandler`)
have separate limits, so a flood of the first does not hide the second. The text of an error is cut at 1 KiB. The
[metrics](#metrics) count every `FAILURE` by its class and every connection by the reason
of its end, without a limit. `DEBUG` records have no limit either.

### Liveness: TCP keep-alive

**The server enables TCP keep-alive on every accepted connection**, and since
rmp #2807 that is its only automatic liveness check on a connection idle after
`LOGON`.
The parameters are fixed, not configurable:

| Constant | Value | Meaning |
|---|---|---|
| `DefaultKeepAliveIdle` | 15 s | Silence before the first probe is sent. |
| `DefaultKeepAliveInterval` | 5 s | Gap between probes. |
| `DefaultKeepAliveCount` | 3 | Unanswered probes before the kernel drops the connection. |

That is a **30-second budget** to notice a peer that has gone — deliberately the
same reclamation budget the 30 s `ConnTimeout` used to give a dead connection,
which is what it was really being used for.

**What it detects:** a peer that has VANISHED — a pulled cable, a NAT or firewall
that silently dropped its state, a client host that went away without sending
`FIN`. The kernel probes and closes the connection, the server's read fails, and
the teardown rolls back any open transaction.

**What it does not detect:** a client that is alive and merely silent. Its stack
answers every probe, so keep-alive holds the connection open indefinitely. Nor
does the kernel probe while data it sent is unacknowledged; `StallTimeout` covers
that case. Set `Options.ConnTimeout` if a silent client matters — this is exactly PostgreSQL's split
between TCP keep-alive for liveness and `idle_session_timeout` for policy.

The parameters are set on the accepted connection, not on the listener, so the
budget does not depend on how the embedder built the `net.Listener` passed to
`Serve`. A connection that is not a `*net.TCPConn` — a `net.Pipe`, a Unix socket,
an embedder's own transport — is left alone, because keep-alive is a TCP-level
concept. The gate is
`TestKeepAlive_IsEnabledOnAcceptedConnections` (`bolt/server/keepalive_test.go`),
which reads the socket options back out of the kernel on a connection accepted
from a listener built with keep-alive **off**, so it can actually fail.

### Abandoned transactions

**One client that opens a transaction and goes silent can stop every write of the
server.** With the default options nothing ends the transaction while its
connection lives. Reads go on. There are two ways:

* **History.** An open explicit transaction, read or write, holds a snapshot from
  its `BEGIN`. No version that the snapshot can still reach is purged, and neither is
  the entry of any later transaction, so both grow with the writes of all clients.
  After 65,536 write transactions (256 for each undo stream), or at `UndoSpaceLimit`
  (8 GiB by default), whichever comes first, every write fails with
  `Neo.TransientError.Request.ResourceExhaustion`, until the transaction ends
  ([persistence.md §5.5](persistence.md#55-undo-space-and-retention)). A
  write transaction (`BEGIN` without mode `r`) is never revoked to make room. A
  read-only one and the stream of an autocommit statement are, unless
  `UndoRetentionBytes` is negative.
* **Write admission.** A write transaction holds one of the slots of the store from its
  first write to its end: 256 by default, fewer with a memory budget
  ([persistence.md §5.2](persistence.md#52-admission)). A client that opens that many
  connections, writes once on each and goes silent holds them all. Every write of the
  other clients then fails with
  `Neo.TransientError.Transaction.MaximumTransactionLimitReached` once no write
  transaction has ended for 5 s (`paged.DefaultAdmissionWait`), or when its own
  timeout ends. While write transactions do end, a write waits for its turn, however
  long the queue is.

It also keeps what it wrote: a write to the same node or relationship is refused with
`Neo.TransientError.Transaction.Outdated`.

**The host can see it.** `store.Opened.Health` returns an error that wraps
`store.ErrWritesRefused` while writes are refused, with the age of the oldest snapshot
([persistence.md §12](persistence.md#12-detecting-a-stopped-store)). Before that, the gauge
`undo.purge.held_seconds` says for how long one snapshot has held purge back.

An open transaction does not otherwise block
other readers and writers (`TestE2E_TwoExplicitWriteTransactionsOverlap`,
`TestE2E_AnIdleExplicitTransactionDoesNotStallAnotherWriter`).

**Set `MaxTxIdleTime` on every server whose clients you do not control**, to more than
the longest pause a client makes inside a transaction. It ends a silent transaction
and frees all it holds. Set `DefaultTxTimeout` too, against a client that keeps
sending messages and never commits, and `cypher.EngineOptions` and `MaxStatementTimeout`
against long statements. To end one transaction by hand, see
[Inspecting and terminating transactions](#inspecting-and-terminating-transactions).

All four time limits are 0, which means off, as in PostgreSQL and Neo4j. **One silent
client can therefore stop every write**: its transaction keeps the history it could
still read and its entry in the commit-status rings, until the undo space
(`UndoSpaceLimit`, 8 GiB by default) or the 65,536 entries are used up.
`MaxConnections` (1024) and `MaxOpenTxPerPrincipal` (2048) limit how many transactions
are open, not what one of them costs.

`DefaultTxTimeout` alone cannot separate an abandoned transaction from legitimate
long work: lowering it shortens the exposure and kills slow-but-healthy
transactions at the same time. `MaxTxIdleTime` distinguishes the two, because a
working client sends messages and an abandoned one does not — every inbound
message pushes the idle deadline forward, while the total-lifetime deadline is
untouched.

`MaxOpenTxPerPrincipal` limits the open transactions of one principal, reading and
writing ones alike. It counts open transactions, not `BEGIN`s that wait; those are
bounded by `MaxConnections`.

The metrics tell the cases apart: `bolt.server.tx.idlereaped` counts
transactions reaped for silence, `bolt.server.tx.timedout` those that exceeded
their total lifetime, and `bolt.server.tx.quotarejected` the refused `BEGIN`s.

A read transaction holds one snapshot from its `BEGIN` to its end, so all its statements
see the same state, whatever others commit meanwhile.

### Every statement sees what was acknowledged before it

**A statement, and a transaction from its `BEGIN` on, sees every commit that the server has
acknowledged before the request arrived, to any client and over any connection** (rmp #4148).
So a session of a driver sees its own writes also when its statements take different
connections of the pool, and one client sees what another one tells it is written.

A write is acknowledged only once it is visible: the `RUN` of an autocommit write, and
`COMMIT`, are answered when the commits before them have reached the disk too. A reader never
waits for that.

**Bookmarks** of this server are satisfied when they arrive. The server looks at those of a `RUN` or a
`BEGIN` all the same:

* one of this store that names a commit the store does not have, because it lost commits that
  a client was told of, fails the request with
  `Neo.TransientError.Transaction.BookmarkTimeout`, as Neo4j does for a bookmark that the
  database does not reach. It fails at once: a single server has nothing to wait for;
* one of another store, a backup that was put back and a graph in memory of an earlier process
  included, or of another form, says nothing about this store and is passed over, as Neo4j
  does with the bookmark of another database. The log has a `WARN`.

### Inspecting and terminating transactions

The bounds above, once set, end an abandoned transaction. When an operator needs to
act sooner, or to find out *which* client holds a transaction open, the server exposes the two primitives directly:

```go gate:given=srv,txID
for _, tx := range srv.Transactions() { // oldest first
    log.Printf("%s principal=%s mode=%s state=%s elapsed=%v query=%q",
        tx.ID, tx.Principal, tx.Mode, tx.State, tx.Elapsed, tx.Query)
}

if err := srv.TerminateTransaction(txID); err != nil {
    // errors.Is(err, server.ErrNoSuchTransaction) when it already ended
}
```

`Transactions` returns a point-in-time snapshot of every open explicit
transaction, oldest first, so the one most likely to be blocking others comes
first. `TerminateTransaction` rolls one back atomically — every statement of it,
exactly as a client `ROLLBACK` would. What an
abandoned transaction holds is undo space, and a write admission slot once it has
written (see [Abandoned transactions](#abandoned-transactions)); both are free once
it has ended.

**What the client is told.** On its next request-phase message the terminated
connection receives `Neo.ClientError.Transaction.Terminated` — "the transaction has
been terminated by an operator request". That is deliberately *not* the code an
expired bound produces (`Neo.ClientError.Transaction.TransactionTimedOut`), so an
operator who terminates a transaction and then reads the client's logs sees what
actually happened. A statement caught in flight is failed through the same code,
because the termination cancels the transaction's context; one termination
therefore reports one reason regardless of timing.

The code is a `ClientError` rather than a `TransientError` on purpose. Neo4j's
own Go driver rewrites `Neo.TransientError.Transaction.Terminated` to exactly this
code as part of mapping pre-5.x classifications forward, and it does so *before*
reading the classification — so the `TransientError` spelling is both the legacy
one and one no driver would actually retry.

Termination is delivered rather than performed inline: a `Session` is
single-threaded by contract, so the rollback runs on the owning connection's own
goroutine. The transaction's context is cancelled synchronously, whether or not
a transaction timeout is configured, so a statement already executing is
interrupted immediately: the client receives `Neo.ClientError.Transaction.Terminated`
at the RUN or at the PULL that follows it, and none of the statement's writes
survive. Call `Transactions` again to confirm
it has gone. Both calls are safe from any goroutine while the server is serving.

Neo4j offers the equivalent as `SHOW TRANSACTIONS` and `TERMINATE TRANSACTIONS`
in Community, and Memgraph offers both; the Go API is the embeddable form of the
same capability. Terminations are counted by `bolt.server.tx.terminated`, kept
separate from the automatic reaps because a deliberate intervention and an
expired bound are different operational events.

## Message support

| Message    | Direction       | Notes                                   |
|------------|-----------------|-----------------------------------------|
| HELLO      | Client → Server | Authenticates the session               |
| LOGON      | Client → Server | Authenticates (Bolt 5.1+); AUTHENTICATION only |
| LOGOFF     | Client → Server | Logs off; READY only                    |
| GOODBYE    | Client → Server | Orderly teardown                        |
| RESET      | Client → Server | Returns connection to READY state. On an authenticated connection it jumps the queue: the running statement is interrupted (FAILURE `Neo.TransientError.General.RequestInterrupted`) and requests queued ahead of it answer IGNORED. Before READY (NEGOTIATION/AUTHENTICATION) answers FAILURE and closes the connection |
| RUN        | Client → Server | Executes a Cypher query                 |
| PULL       | Client → Server | Fetches rows from an open cursor        |
| DISCARD    | Client → Server | Discards rows without streaming them    |
| BEGIN      | Client → Server | Opens an explicit transaction           |
| COMMIT     | Client → Server | Commits an explicit transaction         |
| ROLLBACK   | Client → Server | Rolls back an explicit transaction      |
| ROUTE      | Client → Server | Requests the routing table; READY only  |
| TELEMETRY  | Client → Server | Driver API hint (Bolt 5.4+); READY only, answers SUCCESS {}; IGNORED in FAILED |
| SUCCESS    | Server → Client | Request succeeded                       |
| FAILURE    | Server → Client | Request failed (typed error code)       |
| IGNORED    | Server → Client | Request was ignored (failed state)      |
| RECORD     | Server → Client | One row of result data                  |

`IGNORED` is emitted for a request-phase message (RUN/PULL/DISCARD/BEGIN/
COMMIT/ROLLBACK/ROUTE, and TELEMETRY on Bolt 5.4+) received on an authenticated connection that is in the
FAILED state, until the client sends `RESET` (per the Bolt v5 spec).

A request the state table does not define in the current state is a protocol
error (bolt/message.adoc, "Protocol errors"): the server answers `FAILURE`
(`Neo.ClientError.Request.Invalid`), rolls back any open transaction, and closes
the connection (DEFUNCT), as Neo4j does. A legal request that fails on its own
terms (a query error, an unsupported access `mode`, notification filter or `imp_user`, the
open-transaction quota, an unknown `qid`, an invalid `TELEMETRY` `api`) answers
`FAILURE` and enters `FAILED`, which `RESET` recovers. So
does a message that is refused before it is a request: larger than
`MaxMessageBytes`, refused by `MaxInboundDecodeBytes`, nested too deeply, or not
decodable. What was sent behind it, such as the `PULL` that drivers send with a
`RUN`, is `IGNORED`, the open transaction is rolled back, and the connection stays
usable. (Neo4j answers `FAILURE` to a message it cannot decode without entering
`FAILED`, and closes the connection at the `PULL`.) Before the login only `HELLO` or
`LOGON` is legal, so a message that is too large or not decodable answers `FAILURE` and
closes the connection; one refused for lack of memory can be repeated, unless its code says that it never fits.

On an authenticated connection a `RESET` jumps ahead of the messages queued
before it (bolt/message.adoc, "Request message RESET"). The statement executing
when it arrives is stopped and answers `FAILURE`
(`Neo.TransientError.General.RequestInterrupted`), or its normal outcome if it
had already finished. Until the `RESET` is reached, `RUN`, `PULL`, `DISCARD`,
`BEGIN`, `COMMIT`, `ROLLBACK`, `ROUTE` and `TELEMETRY` answer `IGNORED` without
executing, and `HELLO`, `LOGON` and `LOGOFF` answer `FAILURE` and close the
connection. Every `RESET` answers `SUCCESS {}` and returns the connection to
`READY`. The server sees a `RESET` early only when at most one message sits
between it and the message executing, as in the `RUN`, `PULL`, `RESET` sequence
drivers send; a `RESET` further back is processed in order. Before
authentication `RESET` is always processed in order.

`LOGON` and `LOGOFF` follow the Bolt 5.1 specification (rmp #3188):

* `LOGON` is accepted only in `AUTHENTICATION`: after a credential-less `HELLO`,
  or after a `LOGOFF`. In any other state it is a protocol error: `FAILURE`
  (`Neo.ClientError.Request.Invalid`), with no credential checked, and the
  connection closes. A failed authentication answers `FAILURE` and closes the
  connection.
* `LOGOFF` is accepted only in `READY`: it logs the user off and moves the
  connection to `AUTHENTICATION`, where only `LOGON` and `GOODBYE` are
  legal; any other request, `RESET` included, answers `FAILURE`
  (`Neo.ClientError.Request.Invalid`) and closes the connection. In any other state it answers `FAILURE`
  (`Neo.ClientError.Request.Invalid`), rolls back any open transaction, and
  closes the connection.
* Re-authentication is therefore `LOGOFF` then `LOGON`, the sequence the official
  drivers send on an idle pooled connection.

### Streamed results

An autocommit `RUN` of a reading statement is **streamed** (rmp #1826): the
server keeps the statement's MVCC snapshot and its operator tree open across
`PULL` round trips and produces each row when it is pulled, so a large result
is never held in memory whole. A writing statement, and every statement of an
explicit transaction, is executed in full at `RUN`, as before.
A runtime error raised by such a statement inside an explicit transaction is still
reported through its result: the `RUN` answers `SUCCESS`, and a following `PULL`
or `DISCARD` answers `FAILURE`, possibly after some records.

- Every row is read at the statement's single instant and checked before it is
  sent. If the MVCC retention budget revokes an open stream's snapshot, the
  stream ends with `Neo.TransientError.Transaction.Outdated` after the rows
  already sent.
- `MaxResultRows` and `MaxResultBytes` are enforced over the whole stream as rows are
  produced, the bytes by the size of the values as data ([Resource budgets](cypher.md#resource-budgets)): a
  stream that reaches a cap sends the rows below it, then
  `Neo.ClientError.General.LimitExceeded`.
- An error raised while the rows are produced, including an internal fault,
  arrives as the `PULL` `FAILURE`; the `RUN` has already succeeded.
- A row with a value nested deeper than 128 levels cannot be encoded. The stream sends the rows before it,
  then `Neo.ClientError.General.LimitExceeded`, whose message names the limit. The connection goes on after
  `RESET`. A writing statement outside an explicit transaction has been committed at `RUN` by then; inside one
  the transaction is rolled back.
- `MaxTxIdleTime` also bounds an open stream: a client that stops pulling has
  its stream closed and its snapshot released after that long, and its next
  message receives `Neo.ClientError.Transaction.TransactionTimedOut`.
- At most `cypher.EngineOptions.MaxDeferredResults` streams (default 256) hold
  a snapshot at once; past that, a statement is executed in full at `RUN`.
- A read that uses the parallel scan-and-project operator runs it
  through a bounded, in-order window of morsels (rmp #3228): workers scan ahead
  by at most two morsels each, and stop when the client stops pulling.
- Nodes and relationships returned by the statement's `RETURN` are encoded
  straight from the statement's snapshot, without building the intermediate
  Cypher value (rmp #1825); every row is checked against the snapshot after its
  entities are read and before it is sent. The RECORD bytes are unchanged.

### Protocol conformance notes

An explicit transaction may hold several result streams: a `RUN` in
`TX_STREAMING` opens another one and the connection stays in `TX_STREAMING`
until every stream is finished (bolt/server-state.adoc). Autocommit stays
single-stream.

- **`qid`** — inside an explicit transaction each `RUN` `SUCCESS` carries the
  statement's `qid`, 0, 1, 2 … per transaction. `PULL` and `DISCARD` with
  `qid = -1` address the latest stream, and any other `qid` the stream it names.
  A `qid` that names no open stream (never assigned, or already finished)
  answers `Neo.ClientError.Request.Invalid` and enters `FAILED`. An autocommit
  `RUN` `SUCCESS` carries no `qid`, and its stream is addressed only with
  `qid = -1`. `MaxInFlightPerConnection` bounds the streams of one transaction.
- **`tx_metadata`** — accepted in `BEGIN`/`RUN` extras and silently ignored; the
  server stores and echoes no transaction metadata.
- **`db`** — reported in the `RUN` and terminal `PULL`/`DISCARD` `SUCCESS`
  metadata, so `ResultSummary.Database().Name()` is populated. GoGraph serves one
  graph per server, so the name is a label and not a selector: a client that
  names a database has that name echoed back, and one that names none is told
  `Options.DatabaseName` (default `neo4j`). An unknown name is echoed rather than
  refused, where Neo4j would answer
  `Neo.ClientError.Database.DatabaseNotFound`.
- **`stats`** — sent on the terminal `PULL`/`DISCARD` `SUCCESS` of a statement
  that changed something (rmp #2190), so the driver's `ResultSummary` write
  counters and `ContainsUpdates()` are populated. Only non-zero counters are
  sent, as Neo4j does, so a read-only statement's `SUCCESS` is unchanged. One
  mapping is lossy at the protocol boundary: openCypher counts a property
  removal as its own `-properties` effect and Bolt has no `properties-removed`,
  so removals are summed into `properties-set`. See
  [Declared divergence: `properties-set` carries removals too](#declared-divergence-properties-set-carries-removals-too).
- **`bookmark`** — minted on the terminal `SUCCESS` of an **autocommit**
  statement and on the `COMMIT` `SUCCESS`, and omitted on a statement inside an
  explicit transaction, where the Bolt specification puts the bookmark on the
  `COMMIT` (rmp #2563). The token names work that is already durable: a number of
  the `Server`, starting at 1 (rmp #3772), the store and the instant,
  `FB:k0000002a:<store>:<instant>`. Treat it as opaque. See
  [what a statement sees](#every-statement-sees-what-was-acknowledged-before-it).
- **`mode`** — the access mode of a `BEGIN` or of an auto-commit `RUN`. With `"r"` a
  statement that would change data or the schema is refused with
  `Neo.ClientError.Statement.AccessMode` before any of it runs; reads, `SHOW` and
  `EXPLAIN` go on. A procedure counts as a read: none of the built-in ones changes data or
  the schema, and the server cannot tell what one that the host registered does. Any value
  but `"r"` and `"w"` answers `Neo.ClientError.Request.Invalid`.
- **`notifications`** — up to Bolt 5.5, on the terminal `PULL` `SUCCESS` when the statement
  produced any, in Neo4j's notification shape, in a transaction as in auto-commit.
- **`statuses`** — from Bolt 5.6 on, in the place of `notifications`, on the terminal
  `SUCCESS` of every `PULL` and `DISCARD`. One object is the result: `00000` when there
  were rows (sent or discarded), `02000` when there were none, `00001` for a statement
  without columns and for an `EXPLAIN`. Each notification adds one with `gql_status`
  (`03N90` cartesian product, `01N31` missing hinted index, `01N30` join hint not
  followed), `status_description`, `neo4j_code`, `title`, `description` and a
  `diagnostic_record` with `_classification` and `_severity`. The fields of the
  `diagnostic_record` that have their default value are left out, as the specification
  allows. `_position` is not sent. A `FAILURE` keeps the form of Bolt 5.6: `code` and
  `message`.
- **`notifications_minimum_severity`**, **`notifications_disabled_classifications`**
  (before Bolt 5.6 `notifications_disabled_categories`; both names are read) — from Bolt
  5.2 on, in `HELLO` for the connection and in `BEGIN` or an auto-commit `RUN` for that
  transaction or statement, where a field that is absent keeps the value of `HELLO`. A
  severity other than `OFF`, `WARNING` and `INFORMATION`, or a value of the wrong type,
  answers `Neo.ClientError.Request.Invalid`; in `HELLO` it also closes the connection. An
  unknown classification is ignored.
- **`SHOW DEFAULT DATABASE`** — answered with one row that names `Options.DatabaseName`
  and the address of the server, in Neo4j's columns: the Java driver sends it in
  `verifyAuthentication`. No clause may follow it, and no other statement about databases
  is supported.
- **`plan`** / **`profile`** — sent when the statement carried an `EXPLAIN` or a
  `PROFILE` prefix, never both, so `ResultSummary.Plan()` and `Profile()` are
  populated (rmp #2721). Alongside the operator tree, `args` carries `Details`,
  `EstimatedRows` and its provenance, and — for a `PROFILE` — `RowsRemovedByFilter`.
  The page-cache figures Neo4j reports are absent because GoGraph measures none of
  them, and a fabricated zero would read as a measurement. A writing `PROFILE`
  executes and commits exactly as the unprefixed statement does — in its own
  transaction on an autocommit RUN, inside the open transaction otherwise — with
  the same write counters (rmp #2790). Neither prefix may precede a schema
  statement.
- **`type`** — not sent, so `ResultSummary.StatementType` reads
  `StatementTypeUnknown`.
- **`t_first`** / **`t_last`** — not sent; the server does not measure them, so
  the driver reports -1 ms.

#### Declared divergence: `properties-set` carries removals too

A Bolt client cannot tell a property assignment from a property removal. Both
land in `properties-set`, so two statements with different effects are
byte-identical on the wire. Measured over a real socket at commit `df0b1866`:

| statement | `stats` on the terminal `SUCCESS` |
|---|---|
| `MATCH (g:G {id: 1}) SET g.a = 1 SET g.b = 2` | `properties-set: 2`, `contains-updates: true` |
| `MATCH (g:G {id: 1}) SET g.c = 3 REMOVE g.a` | `properties-set: 2`, `contains-updates: true` |
| `MATCH (g:G {id: 1}) REMOVE g.b REMOVE g.c` | `properties-set: 2`, `contains-updates: true` |

The third row is the clearest statement of it: two removals and no assignment at
all still report `properties-set: 2`.

**This is protocol conformance, not a defect, and the collapse is deliberate.**
Bolt has no `properties-removed` counter to carry the distinction, and neither
does Neo4j, which is the protocol's reference implementation:

- The official driver's `Counters` interface
  (`neo4j-go-driver` v5.28.4, `neo4j/resultsummary.go:104-133`, the version
  pinned in `go.mod`) declares fourteen fixed accessors — `ContainsUpdates`,
  `NodesCreated`, `NodesDeleted`, `RelationshipsCreated`,
  `RelationshipsDeleted`, `PropertiesSet`, `LabelsAdded`, `LabelsRemoved`,
  `IndexesAdded`, `IndexesRemoved`, `ConstraintsAdded`, `ConstraintsRemoved`,
  `SystemUpdates`, `ContainsSystemUpdates` — with no `PropertiesRemoved()` and
  no generic accessor. The string `properties-removed` does not occur anywhere
  in that module, so no Neo4j server could deliver such a counter to a Go client
  even if it maintained one.
- Neo4j maintains none. In `neo4j/neo4j` at commit
  `f213380f812b820a1b312e2ea52cb3d8f1931ccc`,
  `UpdateCountingQueryContext.scala:57` declares only `propertiesSet`, and
  `CountingOps.removeProperty` (`:362-368`) increments that same counter — the
  identical collapse, in the engine rather than at the encoder (read under
  rmp #2791).

GoGraph is in fact *more* faithful than the wire format underneath it: the
engine keeps openCypher's two effects apart as `+properties` and `-properties`
throughout, and folds them only at the Bolt boundary, in
`bolt/server/result_stats.go`. Nothing is lost inside the engine.

**An embedder keeps the two apart.** `cypher.Result.Counters()` returns the
`*exec.QueryCounters` the statement actually produced, whose `PropertiesSet` and
`PropertiesRemoved` fields are separate and faithful to the specification. A
caller that needs the distinction reads it there rather than over Bolt. A Bolt
client that needs it has no protocol-level route to it and must derive it from
the statement it sent.

### Values: what is exact and what is refused

Integers, floats, strings and booleans cross the wire bit for bit, NaN and invalid UTF-8 included.
A value that GoGraph cannot hold is refused, never changed:

| Parameter | Result |
|---|---|
| Bytes | `Neo.ClientError.Statement.TypeError`; Cypher has no such value here |
| Date, LocalDateTime or DateTime outside the years -999,999,999 to 999,999,999 | `TypeError` |
| time of day, nanosecond or offset (beyond ±18:00) out of range; unknown time zone name | `TypeError` |
| Duration of `-2^63` seconds with negative nanoseconds | `TypeError` |
| a map that repeats a key | the last value counts, as the PackStream specification says ("Dictionary") |

A DateTime keeps its zone name when the zone is one of the time zone database, with or without a
slash (`Europe/Lisbon`, `CET`); any other location is sent as an offset. Under Bolt 4.4 the
Structure `DateTimeZoneId` (`0x66`) carries no offset, so the two instants of an hour that the zone
repeats are the same bytes. That is a limit of the protocol (Bolt structure semantics, "Known
Limitations"); Bolt 5 sends the instant. A stored `lpg.TimeValue` or `lpg.BytesValue`, which Cypher
cannot read, is sent as null.

## Auto-commit and explicit transactions

Both read and write queries may run in auto-commit mode (no `BEGIN`/`COMMIT`).
Each auto-commit `RUN` is executed as its own atomic transaction through the
write-aware planner, so `CREATE`, `MERGE`, `SET`, and `DELETE` are durable
without an enclosing `BEGIN`/`COMMIT`:

```text
RUN  CREATE (n:Person {name: "Alice"})
PULL
```

Use an explicit transaction to group several statements so they commit or roll
back together:

```text
BEGIN
RUN  CREATE (n:Person {name: "Alice"})
PULL
RUN  CREATE (m:Person {name: "Bob"})
PULL
COMMIT
```

Nested transactions are not supported: a `BEGIN` while a transaction is already
open is rejected with `Neo.ClientError.Statement.SemanticError`.

## Routing

The server responds to `ROUTE` with a single-host routing table pointing all
roles (WRITE, READ, ROUTE) at one address, with a TTL of 300
seconds. This satisfies drivers that require a routing table before sending
queries.

The table's `db` is the database that the `ROUTE` names, or that of the server
(`Options.DatabaseName`) when it names none. A driver looks a table up by that name.

The address is the one of the listener, when the host chose one
(`ListenAndServe(ctx, "10.0.0.5:7687")`). A listener on every interface (`":7687"`,
`"0.0.0.0:7687"`, `"[::]:7687"`) has none that a client could use. Then it is the first of
these that names a host and a port:

1. the `address` in the routing map of `ROUTE`, which drivers fill with the address the
   application gave them;
2. the `address` in the routing map of `HELLO`;
3. the local address of the connection. Behind address translation a client may not reach
   it.

`ROUTE` is gated on authentication and on session state: an unauthenticated
connection is answered with `Neo.ClientError.Request.Invalid` and receives no
routing table. `ROUTE` is legal only in READY: inside a transaction (TX_READY or
TX_STREAMING) it is a protocol error, so the server answers `FAILURE`, rolls the
transaction back and closes the connection, as Neo4j does. That is
wire-compatible with the official driver, which completes `HELLO` (and `LOGON`
on Bolt 5.1 and above) before issuing `ROUTE`.

## Concurrency contract

`Server` is safe for concurrent use. Each accepted connection runs in its own
goroutine backed by an independent `Session`. `Session` is NOT safe for
concurrent use; the per-connection message loop is single-threaded.

## Graceful shutdown

```go gate:given=srv
ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
defer cancel()
if err := srv.Shutdown(ctx); err != nil {
    log.Printf("shutdown: %v", err)
}
```

`Shutdown` stops accepting new connections and waits for all active connections
to end. A client that connects meanwhile is closed unserved. The stop is final: a
`Serve` or `ListenAndServe` after it, also one that was about to start, returns
`server.ErrServerClosed`; a `Serve` that was running returns nil. An idle connection ends at once and a running statement is interrupted; a
client that does not read the response being sent holds the wait. The wait is the
**shorter** of the context deadline and a fixed 30 s drain timeout, so a context
deadline longer than 30 s does not extend it. If the drain does not complete,
`Shutdown` closes the connections that remain and returns an error without waiting
for them. Their transactions are rolled back, and `Serve` then performs the
post-drain teardown and returns.

Stopping the server by cancelling the context of `Serve` does the same after the
fixed 30 s.

When `Options.Closer` is set, the drain-success path also closes it — exactly
once, whichever of `Serve` or `Shutdown` gets there first — so the durability
stack is torn down in its crash-safe order only after no in-flight transaction
can still be writing. A failed close is returned, not swallowed.

---

## Deployment

### Standalone binary

There is no standalone binary in this repository. Embed the server in your own
`cmd/` entry-point. This one serves the store in the directory `GOGRAPH_STORE`,
which it creates when it is absent:

```go
package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	dir, user, password := os.Getenv("GOGRAPH_STORE"), os.Getenv("GOGRAPH_USER"), os.Getenv("GOGRAPH_PASSWORD")
	if dir == "" || user == "" || password == "" {
		return errors.New("set GOGRAPH_STORE, GOGRAPH_USER and GOGRAPH_PASSWORD")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	opened, err := store.OpenCtx(ctx, dir, store.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	})
	if err != nil {
		return err
	}
	srv, err := server.NewServer(cypher.NewEngineWithOpened(opened), server.Options{
		Auth:   server.BasicAuthHandler{Validate: server.ConstantTimeValidate(user, password)},
		Closer: opened, // closed after the last connection has ended
	})
	if err != nil {
		return errors.Join(err, opened.Close())
	}

	served := make(chan error, 1)
	go func() {
		served <- srv.ListenAndServe(ctx, ":7687")
		stop() // when the server cannot listen, end the program
	}()

	<-ctx.Done()
	shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		return err // connections are still open, or the store did not close cleanly
	}
	if err := <-served; !errors.Is(err, server.ErrServerClosed) {
		return err // nil, or why the server could not listen
	}
	return nil // the signal came before the server had started
}
```

`Options.Closer` is what closes the store. Do not close it from the entry-point
while the server runs: the server closes it only after every connection has
drained, when no transaction can still be writing. See
[Graceful shutdown](#graceful-shutdown).

### Docker

Build a minimal image from your entry-point binary:

```dockerfile
FROM golang:1.27-alpine AS builder
WORKDIR /src
COPY . .
RUN go build -o /gograph ./cmd/server

FROM alpine:3.21
COPY --from=builder /gograph /usr/local/bin/gograph
EXPOSE 7687
ENTRYPOINT ["/usr/local/bin/gograph"]
```

Pass TLS certificates and configuration via environment variables or mounted
volumes; do not bake secrets into the image.

### systemd unit

```ini
[Unit]
Description=GoGraph Bolt server
After=network.target

[Service]
ExecStart=/usr/local/bin/gograph
Environment=GOGRAPH_STORE=/var/lib/gograph/store
# GOGRAPH_USER and GOGRAPH_PASSWORD, readable by root only
EnvironmentFile=/etc/gograph/credentials
StateDirectory=gograph
Restart=on-failure
RestartSec=5s
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
```

Place the unit file at `/etc/systemd/system/gograph.service`, then:

```bash
systemctl daemon-reload
systemctl enable --now gograph
```

---

## Observability

### Metrics

GoGraph emits latency histograms and counters through the public `metrics`
package. The default backend is a no-op; install a `metrics.Backend`
with `metrics.SetBackend` to activate collection. See [docs/metrics.md](metrics.md) for
the full metric inventory.

The Bolt server emits the following server-level counters, which give an
operator the signals needed to correlate a connection flood or a transaction
leak:

| Metric | Meaning |
|---|---|
| `bolt.server.conn.accepted` | Connections admitted past the `MaxConnections` semaphore (one per per-connection handler goroutine started). |
| `bolt.server.conn.closed` | Per-connection handler goroutines that have exited, for any reason. |
| `bolt.server.conn.closures{reason}` | The same endings as `conn.closed`, by reason; the reasons are listed in [docs/metrics.md](metrics.md#boltserver). `authtimeout`, `readstall` and `writestall` are the ones to watch for hostile clients. |
| `bolt.server.accept.errors` | `Accept` errors after which the server waited and tried again. A rising count usually means that the process is out of file descriptors. |
| `bolt.server.conn.rejected` | Connections refused because the `MaxConnections` semaphore was already full. |
| `bolt.server.tx.opened` | Explicit transactions opened by a `BEGIN` that was admitted. Paired with `tx.closed` it derives the number of open transactions. |
| `bolt.server.tx.closed` | Explicit transactions that ended — committed, rolled back, discarded by `RESET`/`GOODBYE`, or rolled back on connection teardown. |
| `bolt.server.tx.abandoned` | Explicit transactions still open at an abnormal disconnect (the client dropped the connection, hit the idle timeout, or the handler recovered a panic) without sending `COMMIT`, `ROLLBACK`, or `RESET`. A strict subset of `tx.closed`. |
| `bolt.server.tx.timedout` | Explicit transactions reaped for exceeding their **total** wall-clock deadline (`DefaultTxTimeout` or a client `tx_timeout`) while the connection stayed alive. A strict subset of `tx.closed`. |
| `bolt.server.tx.idlereaped` | Explicit transactions reaped for **silence** — no inbound message for `MaxTxIdleTime`. Separated from `tx.timedout` so an abandoned `BEGIN` is distinguishable from a legitimately long transaction. A strict subset of `tx.closed`. |
| `bolt.server.tx.quotarejected` | `BEGIN`s refused because the authenticated principal already held `MaxOpenTxPerPrincipal` open transactions. A rising count means one principal is monopolising transactions. |
| `bolt.server.tx.terminated` | Explicit transactions rolled back because an operator called `Server.TerminateTransaction`. Kept separate from the automatic reaps: only this one means a human had to intervene. A strict subset of `tx.closed`. |
| `bolt.server.conn.panics` | Panics that ended a connection, or the report of its end: of the server, or of the host's `AuthHandler` or `Options.Logger`. A panic of the metrics backend loses one event and ends nothing ([docs/metrics.md](metrics.md#backend-integration)). Each is counted here and logged with its stack; when the logger is what panics, the counter still reports it. The other connections and the process go on. |

The three server-initiated endings — `tx.timedout`, `tx.idlereaped`, and
`tx.terminated` — are mutually **disjoint**: exactly one of them counts any given
transaction. Until rmp #2560 `tx.timedout` was incremented by the shared teardown and
was therefore a superset of the other two, which silently undid the separation the
other two exist to provide.

The server also publishes a **per-message latency histogram** (rmp #2715), so a
Bolt latency regression is visible to the module itself rather than only to an
example's own instrumentation. The `metrics.Backend` interface has no label
dimension, so the message type is part of the series name:

```
bolt.server.HandleMessage.message.<kind>
```

where `<kind>` is one of `hello`, `logon`, `logoff`, `goodbye`, `reset`, `run`,
`pull`, `discard`, `begin`, `commit`, `rollback`, `route`, `telemetry`, and `other`.
Cardinality is bounded by construction: the label is chosen by a type switch over
the message types `bolt/proto` defines, never taken from the wire, and the
fourteen names are built once at init so an emission allocates nothing.

The gauges `bolt.server.conn.slots.in_use` and `bolt.server.conn.slots.capacity` show
the live connections against `MaxConnections`. The number of open transactions is the
difference of two counters, as is the number of connections:

```
live connections   = bolt.server.conn.accepted − bolt.server.conn.closed
open transactions  = bolt.server.tx.opened     − bolt.server.tx.closed
```

This is the standard Prometheus "created/closed → in-use = created − closed"
pattern. Each pair is balanced by construction: every increment of an
opened-side counter has exactly one matching increment of its closed-side
counter on every exit path (clean close, read/write error, idle timeout,
recovered panic), so each derived gauge returns to zero once the server is
quiescent. A derivation that stays persistently above zero is itself the leak
signal — a phantom live connection or an unreleased open transaction.

### Health check

The Bolt server exposes no HTTP health endpoint. A check has to reach the store,
because a server goes on answering after its store has stopped
([persistence.md §12](persistence.md#12-detecting-a-stopped-store)):

| Check | Store stopped by a data-file error | Store stopped by a WAL error |
|---|---|---|
| `VerifyConnectivity`, `RETURN 1` | succeeds | succeeds |
| `MATCH (n) RETURN count(n)` | `Neo.TransientError.General.DatabaseUnavailable` | succeeds |
| `BEGIN` of a write transaction | `Neo.TransientError.General.DatabaseUnavailable` | `Neo.TransientError.General.DatabaseUnavailable` |

So open a write transaction, read in it, and roll it back. It writes nothing:

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := check(ctx, "bolt://localhost:7687", os.Getenv("GOGRAPH_USER"), os.Getenv("GOGRAPH_PASSWORD")); err != nil {
		log.Fatalf("unhealthy: %v", err)
	}
	fmt.Println("healthy")
}

func check(ctx context.Context, uri, user, password string) error {
	driver, err := neo4j.NewDriverWithContext(uri, neo4j.BasicAuth(user, password, ""))
	if err != nil {
		return err
	}
	defer func() { _ = driver.Close(ctx) }()
	session := driver.NewSession(ctx, neo4j.SessionConfig{AccessMode: neo4j.AccessModeWrite})
	defer func() { _ = session.Close(ctx) }()

	// BeginTransaction, not ExecuteWrite: a managed transaction retries a
	// TransientError and would hide the answer until the deadline.
	tx, err := session.BeginTransaction(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Close(ctx) }() // rolls back
	res, err := tx.Run(ctx, "MATCH (n) RETURN count(n)", nil)
	if err != nil {
		return err
	}
	_, err = res.Single(ctx)
	return err
}
```

For a client that sends one autocommit statement, such as `cypher-shell`, use a
write that matches nothing. Both kinds of stopped store refuse it with
`DatabaseUnavailable`:

```bash
cypher-shell -a bolt://localhost:7687 -u neo4j -p password \
    "MATCH (h:HealthCheck) REMOVE h.unused"
```

Neither check finds a store that refuses writes only: no space left for undo records
or on the disk, or every write slot held. It accepts the transaction and refuses the
first change with a `Neo.TransientError` code. Watch the errors of the
application's own writes. A host that embeds the server asks the store with
`Opened.Health`, which returns `store.ErrWritesRefused` for used-up undo space, rings
and slots, and reports a background service that keeps failing
([persistence.md §12](persistence.md#12-detecting-a-stopped-store)).

---

## Troubleshooting

### Common error codes

The server maps internal errors to Neo4j-style dot-delimited error codes sent
in `FAILURE` messages. The mapping (from `bolt/server/errors.go`) is:

The rules are tested in the order below; the first match wins.

| Go error | Neo4j error code |
|---|---|
| `*cypher.InTransactionsError` (a failed `IN TRANSACTIONS` batch) | `Neo.DatabaseError.Statement.ExecutionFailed` |
| `cypher.ErrInTransactionsNotAutocommit` (`CALL { … } IN TRANSACTIONS` outside an autocommit statement) | `Neo.ClientError.Transaction.ForbiddenDueToTransactionType` |
| `context.DeadlineExceeded` | `Neo.ClientError.Transaction.TransactionTimedOut` |
| `context.Canceled` | `Neo.ClientError.Transaction.Terminated` |
| `store.ErrStoreUnavailable` (the store has stopped and must be closed and opened again), `lpg.ErrClosed` (the host closed the store under the server) | `Neo.TransientError.General.DatabaseUnavailable` |
| `store.ErrCorruption`, `store.ErrIOFailure` | `Neo.DatabaseError.General.UnknownError` |
| `store.ErrCacheExhausted`, `store.ErrDiskFull`, `undo.ErrUndoSpace`, `mvcc.ErrNoUndoStream` (a resource of the store is used up) | `Neo.TransientError.Request.ResourceExhaustion` |
| `store.ErrNoWriteSlot` (every write slot of the store is held by a transaction that stays open) | `Neo.TransientError.Transaction.MaximumTransactionLimitReached` |
| `undo.ErrTxUndoLimit` (one transaction over `MaxTxUndoBytes`) | `Neo.ClientError.General.TransactionOutOfMemoryError` |
| `server.ErrAuthFailed` | `Neo.ClientError.Security.Unauthorized` |
| `server.ErrInvalidTransition` | `Neo.ClientError.Request.InvalidFormat` |
| `*parser.ParseError` | `Neo.ClientError.Statement.SyntaxError` |
| `*parser.SemaError` | `Neo.ClientError.Statement.SemanticError` |
| `*sema.SemanticError` | `Neo.ClientError.Statement.SyntaxError`, `.TypeError` or `.SemanticError`, from its TCK-pinned `Category` |
| `*expr.EvalError` | `Neo.ClientError.Statement.TypeError`, `.EntityNotFound`, `.ArgumentError` or `.ArithmeticError`, from its message's TCK-pinned prefix |
| `*funcs.TypeError` (an argument of a built-in function has the wrong type) | `Neo.ClientError.Statement.TypeError` |
| `*funcs.ArityError` (a built-in function called with the wrong number of arguments) | `Neo.ClientError.Statement.SyntaxError` |
| `*sema.ErrParamMissing` (a statement run without one of its parameters) | `Neo.ClientError.Statement.ParameterMissing` |
| `*sema.ParamTypeError` | `Neo.ClientError.Statement.TypeError` |
| `cypher.ErrUnsupportedParamType` | `Neo.ClientError.Statement.TypeError` |
| `lpg.ErrInvalidTemporal` (a stored date or time outside the supported years) | `Neo.ClientError.Statement.ArgumentError` |
| `cypher.ErrWriteInReadOnlyTx` | `Neo.ClientError.Statement.AccessMode` |
| `txn.ErrTransactionTooLarge`, `paged.ErrTxTooLarge` | `Neo.ClientError.General.TransactionOutOfMemoryError` |
| `txn.ErrTokenTooLong` (a label, relationship type, property key or schema identifier over 65535 bytes) | `Neo.ClientError.Schema.TokenLengthError` |
| `txn.ErrFieldTooLong` of any other kind: `txn.ErrValueTooLong` (a property value over a durable format's cap), or a per-edge-handle label or property count over the snapshot's per-record cap; `lpg.ErrTooManyLabels` (more than 65,535 labels on one node) | `Neo.ClientError.Data.DataUnsupportedByStoreFormat` |
| `wal.ErrDurabilityFailed` | `Neo.DatabaseError.General.UnknownError` |
| `mvcc.ErrSerializationConflict` | `Neo.TransientError.Transaction.Outdated` |
| `mvcc.ErrSnapshotTooOld` (a snapshot revoked by the MVCC retention budget) | `Neo.TransientError.Transaction.Outdated` |
| `cypher.ErrMemoryPoolExhausted` (the statement memory pool, `EngineOptions.MemoryBudget`), `cypher.ErrGlobalMemoryExceeded` (the engine-wide result-byte ceiling, `EngineOptions.GlobalMaxResultBytes`) | `Neo.TransientError.General.MemoryPoolOutOfMemoryError` |
| `cypher.ErrStatementMemoryExceeded` (`EngineOptions.MaxStatementMemory`) | `Neo.ClientError.General.TransactionOutOfMemoryError` |
| `cypher.ErrResultRowsExceeded`, `cypher.ErrResultBytesExceeded`, `funcs.ErrCollectItemsExceeded`, `cypher.ErrAggregateDistinctMemoryExceeded`, and the operator memory caps `exec.ErrSortMemoryExceeded`, `exec.ErrDistinctMemoryExceeded`, `exec.ErrEagerMemoryExceeded`, `exec.ErrAggMemoryExceeded`, `exec.ErrHashJoinMemoryExceeded`, `exec.ErrProjectionRowTooLarge`, the step cap of a variable-length pattern `exec.ErrVarLenCapExceeded`, and the size limit of a pattern of `=~`, `cypher.ErrRegexTooLarge` | `Neo.ClientError.General.LimitExceeded` |
| `packstream.ErrNestingTooDeep`: a value of the result, or the plan of an `EXPLAIN` or `PROFILE`, nested deeper than 128 levels. The records before it are delivered; the session enters `FAILED` | `Neo.ClientError.General.LimitExceeded` |
| `*exec.ConstraintViolationError` | `Neo.ClientError.Schema.ConstraintValidationFailed` |
| `exec.ErrConstraintViolation` (the sentinel alone, with no typed error to recover) | `Neo.ClientError.Schema.ConstraintValidationFailed` |
| `exec.ErrDeleteNodeHasRelationships`, and `schema.ErrTypeMismatch`, `schema.ErrMissingRequired`, `schema.ErrUnknownProperty` of a schema the host declared | `Neo.ClientError.Schema.ConstraintValidationFailed` |
| `exec.ErrConstraintNotFound` | `Neo.ClientError.Schema.ConstraintDropFailed` |
| `exec.ErrConstraintAlreadyExists` | `Neo.ClientError.Schema.ConstraintAlreadyExists` |
| `exec.ErrConstraintNameConflict` | `Neo.ClientError.Schema.ConstraintWithNameAlreadyExists` |
| `index.ErrIndexExists` | `Neo.ClientError.Schema.IndexAlreadyExists` |
| `index.ErrIndexNotFound` | `Neo.ClientError.Schema.IndexNotFound` |
| `procs.ErrProcNotFound` | `Neo.ClientError.Procedure.ProcedureNotFound` |
| an untyped engine error whose message carries a TCK category (`cypher: SyntaxError.`, `SemanticError.`, `TypeError.`, `ArgumentError.`, `ParameterMissing: `) | the matching `Neo.ClientError.Statement.*` code |
| schema DDL inside an explicit transaction | `Neo.ClientError.Transaction.ForbiddenDueToTransactionType` |
| `EXPLAIN` or `PROFILE` of `CALL { … } IN TRANSACTIONS` | `Neo.ClientError.Statement.SyntaxError` |
| any refusal from the hand-written DDL parser, wrapped as `cypher: DDL parse: …` | `Neo.ClientError.Statement.SyntaxError` |
| `cypher.ErrCommitted`: an error met behind the commit; tested before every rule above but `InTransactionsError` | `Neo.DatabaseError.Statement.ExecutionFailed` |
| `cypher.ErrCommitUnknown`: a commit that the disk did not confirm; tested in the same place | `Neo.DatabaseError.Transaction.TransactionCommitFailed` |
| (any other error) | `Neo.DatabaseError.General.UnknownError` |

Two of these classifications are load-bearing for a driver's retry decision, and
both were chosen against the driver's own source rather than by appearance.
`mvcc.ErrSerializationConflict` is `TransientError` because a fresh snapshot
would include the change it collided with, and `neo4j-go-driver` v5.28.4 retries
on exactly that classification; `Neo.TransientError.Transaction.Terminated` was
rejected as the code for it, because the same driver rewrites that spelling to a
`ClientError` *before* reading the classification, so it would never be retried.
`wal.ErrDurabilityFailed` alone is deliberately **not** transient: the writer is
poisoned and the next attempt fails the same way. A commit whose WAL fsync fails
stops the store, and nobody knows whether it is stored: the client receives
`Neo.DatabaseError.Transaction.TransactionCommitFailed`, which no driver retries.
Every later request to the stopped store receives
`Neo.TransientError.General.DatabaseUnavailable`; the drivers retry that code in a
managed transaction, and the retries succeed only once the host has closed the store
and opened it again.

Error matching uses `errors.Is` and `errors.As`, so wrapped errors are matched
correctly.

#### Failure messages

The `message` of a `FAILURE` is chosen by `Session.sanitiseErr`
(`bolt/server/session.go`); the real error is logged server-side with the
session id. The rules are tested in this order:

| Error | Message sent to the client |
|---|---|
| `server.ErrSchemeUnknown`, `server.ErrAuthFailed` | `Authentication failed.` |
| an error whose code is `Neo.ClientError.*` other than `Neo.ClientError.Security.*` | the error's own text |
| `mvcc.ErrSerializationConflict` | the error's own text |
| `cypher.ErrCommitted`, `cypher.ErrCommitUnknown` | what became of the writes, then the generic text of the last row |
| `*cypher.InTransactionsError` (a failed `CALL { … } IN TRANSACTIONS` statement) | `<prefix>: <cause>`, where `<prefix>` is `InTransactionsError.Prefix()` and `<cause>` is the cause's message chosen by these same rules |
| any other error | `An internal error occurred. See server logs for details (session: <id>).` |

The `IN TRANSACTIONS` prefix names the batch that failed and how many batches
stay committed:

- `cypher: CALL { … } IN TRANSACTIONS failed in batch <k>, which was rolled back; <m> earlier batch(es) remain committed`
  when batch `k` failed;
- `cypher: CALL { … } IN TRANSACTIONS failed after the last batch; <m> earlier batch(es) remain committed`
  when the failure lies after the last batch, in the clauses that follow the
  `CALL`.

For example, an autocommit `RUN` of
`UNWIND [1,2,3,0,5] AS i CALL { WITH i CREATE (:Probe {v: 10/i}) } IN TRANSACTIONS OF 1 ROWS`
fails with code `Neo.DatabaseError.Statement.ExecutionFailed` and message
`cypher: CALL { … } IN TRANSACTIONS failed in batch 4, which was rolled back; 3 earlier batch(es) remain committed: eval: ArithmeticError: / by zero`,
and the three `:Probe` nodes of batches 1 to 3 stay committed. An internal
cause keeps the prefix and is replaced by the generic text above.

The 65535-byte token limit (`lpg.MaxTokenLen`) is enforced by every engine, so a
graph in memory and a store on disk both raise
`Neo.ClientError.Schema.TokenLengthError` for the same label, relationship type or
property key, before anything is written. A client can check a token before it
sends a statement: the limit is a byte length, not a character count.
`store/snapshot.ErrFieldTooLong` has no Bolt code of its own. Only
the migration of old stores uses that package, so no Bolt statement can return it.

A few codes are produced directly by the session handlers rather than by the
`FailureCode` map above:

| Condition | Neo4j error code |
|---|---|
| Message larger than `MaxMessageBytes`, or than an empty `MaxInboundDecodeBytes` has room for, malformed or undecodable message, or unrecognised message type (the session enters `FAILED`; before the login it closes the connection) | `Neo.ClientError.Request.Invalid` |
| Illegal state transition (protocol error: the connection closes) | `Neo.ClientError.Request.Invalid` |
| In-flight cursor cap exceeded (`MaxInFlightPerConnection`) | `Neo.ClientError.General.LimitExceeded` |
| Unknown auth scheme | `Neo.ClientError.Security.AuthProviderFailed` |
| Context cancelled mid-request or mid-`PULL`, or statement interrupted by `RESET`; never behind the commit of a write, see below | `Neo.TransientError.General.RequestInterrupted` |

#### What a client may conclude about a write

A driver repeats a request that failed with a `TransientError`. So that code is sent only
when nothing of the write is stored.

| What the client gets | The write |
|---|---|
| `SUCCESS` for the `RUN` of an autocommit write, or for `COMMIT` | is stored |
| `SUCCESS` for a `RUN` or `PULL` within a transaction | is not stored before the `SUCCESS` for its `COMMIT` |
| any `TransientError` or `ClientError` for a `RUN`, `BEGIN` or `COMMIT` | is not stored; a `TransientError` may be repeated |
| any failure for a `PULL` or `DISCARD` of an autocommit write | is stored; the message says so |
| any failure for a `PULL` or `DISCARD` within a transaction | is not stored: the transaction is rolled back |
| `Neo.DatabaseError.Statement.ExecutionFailed` | is stored. For `CALL { … } IN TRANSACTIONS` the batches that the message counts are, which can be none. Do not repeat it |
| `Neo.DatabaseError.Transaction.TransactionCommitFailed` | is stored or not: the disk did not confirm the commit, and the store has stopped. Look for the data once the store is open again |
| any other `DatabaseError` for a `RUN` or `COMMIT` | is not stored |
| the end of the connection before the `SUCCESS` | is stored or not, as with every database: look for the data, or write with `MERGE` on a unique key |

An autocommit write has ended before its `RUN` is answered. One that failed, for a UNIQUE
value, a conflict, an error in a row or a limit for example, fails its `RUN`, and none of its rows
is sent; a statement that only reads can fail at the `PULL`.

The rows and counters of an autocommit write are ready when its `RUN` succeeds. Its `PULL`
or `DISCARD` is therefore served also while the server shuts down, until the drain timeout
of `Shutdown` closes the connection, and when `MaxInboundDecodeBytes` is used up. A failure
behind the commit all the same, a value that PackStream cannot carry or a request at fault
for example, begins with `the statement is committed, do not repeat it`, and has the code
`Neo.DatabaseError.Statement.ExecutionFailed` or that of the client's fault. When the server
ends before the `PULL` is there, the connection ends without an answer to it.

### Connection refused

- Verify the server is running and listening on the expected port
  (`netstat -tlnp | grep 7687` or `ss -tlnp | grep 7687`).
- Check that `ListenAndServe` has not returned early; the goroutine may have
  exited due to a bind error (port in use, permission denied).
- Confirm the `MaxConnections` semaphore is not exhausted: the accept loop
  acquires a slot without blocking, so when all slots are occupied a newly
  accepted connection is closed immediately (a warning is logged with the
  remote address). The client sees the connection dropped right after the TCP
  accept, not a slow response.
- A connection dropped 30 s after it was opened had not authenticated by then; see
  `AuthTimeout` under [Limits and backpressure](#limits-and-backpressure).

### TLS certificate errors

- The server accepts any `*tls.Config` in `Options.TLSConfig`. Ensure the
  certificate chain is complete (leaf + intermediates).
- Drivers that verify the host name need a `subjectAltName` entry that matches the
  address the driver uses. The Go driver ignores the `CN`.
- For development, connect with the scheme `bolt+ssc://` (or `neo4j+ssc://`),
  which encrypts and does not verify the certificate. `bolt+s://` verifies it.

### Driver compatibility

| Driver | Supported versions |
|---|---|
| `neo4j-go-driver` | v5.x (pinned at v5.28.4 in `go.mod`) |
| Neo4j drivers for Python, JavaScript, .NET and Java | those that offer Bolt 4.4 to 5.6 |
| `cypher-shell` | 5.x (ships with Neo4j 5) |
| Bolt 4.4 clients | Supported via the Bolt 4.4 fallback handshake |

Drivers that negotiate Bolt 3.x or earlier are not supported.

Compatibility is measured, not asserted. `bolt/server/driver_compat_test.go` is a
standing, ratcheted suite that drives the official driver against an in-process
server across 37 checks and fails if the passing count drops below a recorded
floor. It is slower than the short test layer's budget allows, so it is gated
behind a build tag:

```bash
go test -tags=drivercompat -run TestDriverCompatibility -v ./bolt/server/
```

The position at the time of this review (2026-12-29, commit `b146f72d`) is **PASS=32,
FAIL=4, DEGRADED=1** against a floor of 32. Temporal (rmp #2200) and `Point2D`
(rmp #2048) parameters round-trip. Each remaining failure is a known gap with a
cause:

- `[]byte` **parameter** round-trip — `cypher.BindParams` rejects `[]uint8`: Bolt
  Bytes has no Cypher value kind.
- `ResultSummary.StatementType` — the server does not send the `type` field.
- `SHOW TRANSACTIONS` — the DDL parser has no such form; the operator API above
  is the reachable equivalent.
- `CALL dbms.components()` — the `dbms.*` procedure namespace is not implemented.
- DEGRADED: `ResultSummary` timing (`t_first` / `t_last`) — not measured, so the
  driver reports -1 ms. A missing feature, not a defect.

---

## See also

- [docs/cypher.md](cypher.md) — Cypher language reference
- [docs/benchmarks/cypher.md](benchmarks/cypher.md) — IC1–IC14 benchmark results
- [docs/metrics.md](metrics.md) — observability metrics
- [docs/production.md](production.md) — a complete server with limits, health, metrics and backups


---

*Last reviewed: 2026-12-29 against commit `90faacfd`: the server agent, the routing address, the access mode, `statuses`, the notification filters and `SHOW DEFAULT DATABASE` were compared with the code and with the sources of the drivers (rmp #4161); at `da50eb08` the refusal of messages that never fit was compared with the code; at `b146f72d` the text was read again, and what changed since `67091c9b` (visibility, bookmarks, the answers to a write, the inbound memory, the log, the codes) was compared with `bolt/server`; the driver suite was run again. The programs were compiled, and last run at `67091c9b`. The other statements were last compared at `e11ab547`. If you edit code referenced by this document and do not update this footer, the doc-staleness lint will flag the PR.*
