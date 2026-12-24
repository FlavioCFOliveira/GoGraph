# Bolt v5 Server

GoGraph includes a Bolt v5 server compatible with `neo4j-go-driver` v5 and `cypher-shell`.

## Quick start

```go
import (
    "context"
    "log"

    "github.com/FlavioCFOliveira/GoGraph/bolt/server"
    "github.com/FlavioCFOliveira/GoGraph/cypher"
    "github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
    "github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// Every graph is a directed multigraph, as openCypher semantics require:
// relationships are directed, and a CREATE always adds a relationship
// (including a parallel edge between an existing node pair). Weightless is the
// right choice here because Cypher has no edge-weight concept, so the per-node
// weight column carries no information; see docs/cypher.md "Graph
// configuration" for the full rationale and the one case that excludes it.
g := lpg.New[string, float64](adjlist.Config{Weightless: true})
eng := cypher.NewEngine(g)

// NewServer returns an error and is secure-by-default: it refuses a nil Auth
// with ErrNoAuthHandler rather than silently accepting every client. Use the
// explicit NoAuthHandler{} value to opt out, for development only — it logs a
// warning. See Authentication below for a real handler.
srv, err := server.NewServer(eng, server.Options{
    MaxConnections: 1024,
    Auth:           server.NoAuthHandler{},
})
if err != nil {
    log.Fatalf("bolt: %v", err)
}
go func() {
    if err := srv.ListenAndServe(context.Background(), ":7687"); err != nil {
        log.Printf("bolt: %v", err)
    }
}()
```

## Supported Bolt versions

- Bolt 5.0–5.6 (preferred)
- Bolt 4.4 (fallback)

The server selects from the client's first matching version slot, the highest
supported minor within that slot's range (rmp #3711).

## Authentication

```go
opts := server.Options{
    Auth: server.BasicAuthHandler{
        Validate: func(user, pass string) error {
            if user != "neo4j" || pass != "password" {
                return server.ErrAuthFailed
            }
            return nil
        },
    },
}
```

## TLS

The server wraps an accepted connection with whatever `*tls.Config` it is given,
verbatim: it imposes no minimum version and no cipher policy of its own, and a
nil `TLSConfig` means plain TCP (`NewServer` logs a warning in that case).
`DefaultTLSConfig` is the hardened starting point — a TLS 1.2 floor and an
AEAD-only ECDHE cipher list for the 1.2 handshake, with TLS 1.3 negotiated
automatically. It carries no certificate, so the caller must supply one:

```go
cfg := server.DefaultTLSConfig()
cfg.Certificates = []tls.Certificate{cert}
opts := server.Options{TLSConfig: cfg}
```

To rotate certificates without restarting the server, wire the on-disk
reloader instead of a fixed certificate. `CertReloader` swaps the live
certificate only once the new pair reads, parses, pairs, and its leaf is valid
at the current instant; a reload that fails any of those leaves the working
certificate in service and reports the error through `onError`:

```go
reloader, err := server.NewCertReloader("/etc/gograph/tls.crt", "/etc/gograph/tls.key", nil)
if err != nil {
    log.Fatalf("bolt: tls: %v", err)
}
go reloader.Watch(1*time.Minute, stop)

cfg := server.DefaultTLSConfig()
cfg.GetCertificate = reloader.GetCertificate
opts := server.Options{TLSConfig: cfg}
```

## Limits and backpressure

`Options` exposes the bounds that protect the server under load.

**`ConnTimeout`, `MaxTxIdleTime`, `DefaultTxTimeout` and `DefaultStatementTimeout`
carry a three-way contract** (rmp #2807): `0` — the zero
value, and the default for all four — **disables** the bound; a positive value
applies it verbatim, with no default substituted; a **negative value is refused**
by `NewServer`, which returns a `*server.NegativeTimeoutError` naming the field
and the value (every offending field is reported at once, and
`errors.Is(err, server.ErrNegativeTimeout)` classifies it). Coercing a negative to
a default was the previous behaviour; it hid the caller's mistake and installed a
bound they never asked for.

Every other field below falls back to a default when left at the zero value. In
`AuthTimeout` and `StallTimeout`, `server.NoTimeout` (-1) removes the bound, and
any other negative value is refused with the same error.

| Field | Default | Effect |
|---|---|---|
| `MaxConnections` | 1024 | Upper bound on concurrent connections. When the limit is reached, a newly accepted connection is closed immediately rather than queued. |
| `MaxMessageBytes` | `proto.DefaultMaxMessageBytes` (16 MiB) | Caps the cumulative payload of one Bolt message reassembled across chunks, closing the Slowloris-style vector of an unbounded chunk stream. |
| `MaxInFlightPerConnection` | `DefaultMaxInFlightPerConnection` (1024) | Caps the number of `RUN` statements issued inside a single explicit transaction before `COMMIT`/`ROLLBACK`. Exceeding it returns a `Neo.ClientError.General.LimitExceeded` failure. Auto-commit cursors are not counted. |
| `ConnTimeout` | `DefaultConnTimeout` (**0 — disabled**) | Per-connection read deadline, reset before each message read when set. **Disabled by default since rmp #2807**: it was 30 s, and it ran while the message loop executed the client's own statement, so it closed BUSY connections — measured at 110 ms against a 100 ms bound on a 900 ms statement. Liveness against a peer that has vanished comes from TCP keep-alive instead (see [Liveness: TCP keep-alive](#liveness-tcp-keep-alive)). Set it to reclaim a connection that is alive but silent; note that it also bounds a single long statement, so size it above the slowest statement expected, not merely above think-time. It is not needed against clients that do not authenticate or stop half-way: `AuthTimeout` and `StallTimeout` bound those by default. |
| `AuthTimeout` | `DefaultAuthTimeout` (30 s) | Time from the accept of a connection to its successful `LOGON` (`HELLO` before Bolt 5.1), TLS handshake and version negotiation included, and from a `LOGOFF` to the next `LOGON`. One deadline for the whole phase: no message renews it. The connection is closed without a message. The time the `AuthHandler` takes counts, so a handler that asks a slow remote service needs a larger value. Neo4j applies the same 30 s (`internal.server.bolt.unauth_connection_timeout`). |
| `StallTimeout` | `DefaultStallTimeout` (15 min) | How long the server waits, in the middle of a transfer, for a client that neither reads nor sends one more byte: while it writes a response, and while it reads a message that has begun. Each byte that moves starts it again, so a slow client is not closed; a stalled one is closed between one and two times the value after the last byte. A connection idle between messages, or waiting for a long statement, is not subject to it. Neo4j applies the same 15 min to a client that does not read (`internal.dbms.bolt.outbound_buffer_throttle.max_duration`). The kernel reports progress only when a good part of the socket buffers (several MiB) is free again, so a much lower value closes slow clients that do read. |
| `DatabaseName` | `DefaultDatabaseName` (`neo4j`) | The name reported in result metadata for a client that selects no database. A client that names one has its own name echoed back. See the `db` note under [Protocol conformance notes](#protocol-conformance-notes). |
| `MaxTxIdleTime` | `DefaultMaxTxIdleTime` (**0 — disabled**) | How long an **open** explicit transaction, or an open autocommit result stream (see [Streamed results](#streamed-results)), may go without the client sending a message, after which the transaction is rolled back or the stream closed. Distinct from `DefaultTxTimeout`, which caps total lifetime however busy the transaction is. **Disabled by default since rmp #2807** — 5 s until rmp #2806, then 30 minutes — matching PostgreSQL's `idle_in_transaction_session_timeout`. Set it to reclaim an abandoned transaction; see [Abandoned transactions](#abandoned-transactions) for what leaving it disabled costs. |
| `MaxOpenTxPerPrincipal` | `DefaultMaxOpenTxPerPrincipal` (2048) | How many explicit transactions one authenticated principal may hold **open** at once, across all its connections. Exceeding it fails the `BEGIN` with `Neo.TransientError.Transaction.MaximumTransactionLimitReached` — Neo4j's own TRANSIENT code, so a driver retries — and the session enters **FAILED**, like every refused `BEGIN`, so a `RUN` pipelined behind it is `IGNORED`; the retry follows a `RESET` (rmp #3187, superseding the READY of rmp #2561). A negative value disables it. Under the default configuration the quota cannot bind: a connection holds at most one open transaction and `MaxConnections` defaults to 1024, so the connection ceiling is reached first. It binds again for an operator who raises `MaxConnections` above 2048, and it is what isolates one principal from another (rmp #2419). |
| `MaxInboundDecodeBytes` | derived, or `DefaultMaxInboundDecodeBytes` (1 GiB) | Engine-wide ceiling on the decoded-collection memory in flight across **all** connections while messages are being decoded, so the per-message cap multiplied by `MaxConnections` is not the real bound. Zero derives one eighth of `GOMEMLIMIT` when the operator has set one; otherwise it takes one eighth of the cgroup memory limit, less the page cache, when that is below 1 GiB, and 1 GiB when it is not; `MaxInboundDecodeBytesUnlimited` (-1) opts out. When the pool is drawn down, further inbound decodes fail fast with a retryable transient error rather than allocating. |
| `DefaultTxTimeout` | `DefaultTxTimeout` (**0 — disabled**) | Total wall-clock lifetime of an explicit transaction when the client sends no `tx_timeout` of its own, however busy it is. A client-supplied `tx_timeout` takes precedence. **Disabled by default since rmp #2807** — 30 s until rmp #2806, then 30 minutes — matching PostgreSQL's `transaction_timeout` and Neo4j's `db.transaction.timeout`, both of which also ship at 0. The cost is that a transaction which keeps talking but never finishes holds its versions and its horizon slot for as long as its connection lives. |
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

**An abandoned transaction no longer blocks anybody.** Until rmp #2305/#2306 an
open explicit **write** transaction held the engine's writer serialisation and its
global visibility barrier for its whole lifetime, so a client that sent `BEGIN` and
then stopped talking stalled every other reader and writer on the server; that is
the outage the bounds below were built for, and it is gone. Two gates in
`bolt/server/e2e_concurrent_write_tx_test.go` assert its absence against the
official driver: `TestE2E_TwoExplicitWriteTransactionsOverlap` and
`TestE2E_AnIdleExplicitTransactionDoesNotStallAnotherWriter`.

What an abandoned transaction still costs is **memory**, not other clients'
progress: it pins an MVCC read snapshot, so no version it could still reach is
reclaimable while it lives, and it occupies one of the reclamation horizon's fixed
number of slots. An availability failure became a memory-and-slot failure, so
raising — or removing — `MaxTxIdleTime` is now a memory-growth risk rather than an
availability one. That is the trade rmp #2807 took, and the next paragraphs state
its price.

**rmp #2806 raised those bounds; rmp #2807 removed them.** `MaxTxIdleTime` went
from 5 s to 30 minutes and then to **0**; `DefaultTxTimeout` and
`DefaultStatementTimeout` went from 30 s to 30 minutes and then to **0**;
`ConnTimeout` went from 30 s to **0**. Zero means disabled, and it is the posture
both peers ship: PostgreSQL's `statement_timeout`, `transaction_timeout`,
`idle_in_transaction_session_timeout` and `idle_session_timeout` are all 0, with
the documentation advising against setting them globally, and Neo4j's
`db.transaction.timeout` is 0.

THE COST, stated rather than glossed: **one abandoned transaction holds every
version it could still read, and one of the 1024 horizon slots, for as long as its
connection lives.** Not 5 s, not half an hour — indefinitely. *N* abandoned
transactions hold *N* slots on the same terms, so the horizon's capacity is
exhaustible by silent clients alone, and `MaxConnections` (1024) is what bounds how
many of them there can be. Nothing reclaims them on a timer: the idle bound, the
total bound and the connection read deadline are all disabled, and the read
deadline is what used to tear the connection down and roll the transaction back as
a side effect.

**The count bounds are untouched**, and they are what bounds the resource:
`MaxConnections` (1024), `MaxOpenTxPerPrincipal` (2048) and the reclamation
horizon's fixed 1024 slots. PostgreSQL bounds by count too; only the time bound
went.

**The remedy is the operator's**, and it is PostgreSQL's: set `MaxTxIdleTime` to
reclaim an abandoned transaction, `ConnTimeout` to reclaim the connection holding
it, and `DefaultTxTimeout` for a total bound. `Server.Transactions` and
`Server.TerminateTransaction` remain the manual route for one transaction at a
time. The end-to-end gates for the disabled defaults, each paired with a bounded
control arm, are `TestDefaults_NoWallClockBoundOnAnIdleConnectionOrItsTransaction`
and `TestDefaults_NoWallClockBoundOnAnAutocommitStatement`
(`bolt/server/default_timeouts_reach_test.go`).

`DefaultTxTimeout` alone cannot separate an abandoned transaction from legitimate
long work: lowering it shortens the exposure and kills slow-but-healthy
transactions at the same time. `MaxTxIdleTime` distinguishes the two, because a
working client sends messages and an abandoned one does not — every inbound
message pushes the idle deadline forward, while the total-lifetime deadline is
untouched.

`MaxOpenTxPerPrincipal` bounds the other dimension, and it binds on **both** modes.
It once could not be the binding constraint for a write transaction, because the
engine capped concurrently-open write transactions at one server-wide; rmp #2305
retired that hold, so write transactions now overlap freely and the quota is a real
limit for them too. It counts open transactions, not `BEGIN`s waiting to be
admitted — a burst of concurrent `BEGIN`s from one principal is bounded by
`MaxConnections`.

Since rmp #2307 a read transaction does hold one thing: an MVCC read snapshot,
pinned at `BEGIN` for its whole lifetime. That is what gives it **snapshot
isolation across all of its statements** — a commit landing between two `RUN`s is
invisible to the second — and it is also why the two bounds above matter more
than they did: while the handle is open, no version it can still reach may be
purged. Both reaps roll the transaction back, which releases the snapshot; a
leaked snapshot shows as growth of the gauge `undo.space.live_bytes`, because
it holds back the purge of the undo history it can still reach.

### Read-your-own-writes IS guaranteed per connection

**A statement run on a connection observes every commit already made on that
connection** — autocommit or explicit transaction, in either order. The server binds
one `cypher.Session` per connection (rmp #2329), a connection being a session by
definition: one client, one ordered conversation.

Without it a client could observe two things, and both were measured (rmp #2328):

- a write followed by a read on the same connection might not see the write;
- a connection writing repeatedly to one key might get a retriable serialization
  error with nothing else contending for it.

Both follow from the commit frontier being CONTIGUOUS: a commit is acknowledged at an
instant that may not have published yet, because an *earlier* in-flight commit holds
the frontier back, so the connection's next transaction could begin below its own
commit. The session closes it by making the connection's next operation wait for the
frontier to reach its own last commit before taking a snapshot.

**Across connections nothing is promised beyond snapshot isolation**, which is the
same contract any client-server database gives. A client that needs two connections
to agree must coordinate them itself.

The wait costs nothing when it is not needed — measured at 32.06 µs against 32.13 µs
sessionless on a read-after-write loop
([`benchmarks/session-ryow-2026-08-06.md`](benchmarks/session-ryow-2026-08-06.md)) —
because it returns after one atomic load whenever the frontier has already passed.
`lpg.mvcc.sessions.waiting` reports whether connections are actually waiting.

Both events are separately observable: `bolt.server.tx.idlereaped` counts
transactions reaped for silence, `bolt.server.tx.timedout` those that exceeded
their total lifetime, and `bolt.server.tx.quotarejected` the refused `BEGIN`s.

### Inspecting and terminating transactions

The automatic bounds above reclaim an abandoned transaction eventually. When an
operator needs to act sooner — or simply to find out *which* client is holding
the barrier — the server exposes the two primitives directly:

```go
for _, tx := range srv.Transactions() { // oldest first
    log.Printf("%s principal=%s mode=%s state=%s elapsed=%v query=%q",
        tx.ID, tx.Principal, tx.Mode, tx.State, tx.Elapsed, tx.Query)
}

if err := srv.TerminateTransaction(id); err != nil {
    // errors.Is(err, server.ErrNoSuchTransaction) when it already ended
}
```

`Transactions` returns a point-in-time snapshot of every open explicit
transaction, oldest first, so the one most likely to be blocking others comes
first. `TerminateTransaction` rolls one back atomically — every statement of it,
exactly as a client `ROLLBACK` would. It does **not** release a writer lock: the
engine's writer serialisation and visibility barrier were retired, so what an
abandoned transaction actually pins is version memory (no version it can still
reach is reclaimable while it lives), not other clients' progress.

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

(A 2026-07 measurement recorded here — a reader blocked behind an abandoned
`BEGIN` served 203 ms after an operator terminated it — described the pre-rmp
#2305 engine, in which an open write transaction blocked readers. On the current
engine there is no such reader to release, so the figure no longer measures
anything and has been withdrawn rather than restated.)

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
terms (a query error, an unsupported `BEGIN` mode or `imp_user`, the
open-transaction quota, an unknown `qid`, an invalid `TELEMETRY` `api`) answers
`FAILURE` and enters `FAILED`, which `RESET` recovers. A malformed or
undecodable message answers `FAILURE` and keeps the connection open.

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
- `MaxResultRows` and `MaxResultBytes` are enforced as rows are produced: a
  stream that reaches a cap sends the rows below it, then
  `Neo.ClientError.General.LimitExceeded`.
- An error raised while the rows are produced, including an internal fault,
  arrives as the `PULL` `FAILURE`; the `RUN` has already succeeded.
- `MaxTxIdleTime` also bounds an open stream: a client that stops pulling has
  its stream closed and its snapshot released after that long, and its next
  message receives `Neo.ClientError.Transaction.TransactionTimedOut`.
- At most `cypher.EngineOptions.MaxDeferredResults` streams (default 256) hold
  a snapshot at once; past that, a statement is executed in full at `RUN`.
- A streamed read that uses the parallel scan-and-project operator runs it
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
  `COMMIT` (rmp #2563). The token names work that is already durable. The server
  is single-host, so incoming bookmarks are logged and otherwise ignored.
  Each `Server` numbers its own bookmarks, starting at 1 (rmp #3772); two
  servers in one process do not share a sequence.
- **`notifications`** — sent when the statement produced any, in Neo4j's
  notification shape.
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
roles (WRITE, READ, ROUTE) at its own listener address, with a TTL of 300
seconds. This satisfies drivers that require a routing table before sending
queries.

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

```go
ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
defer cancel()
if err := srv.Shutdown(ctx); err != nil {
    log.Printf("shutdown: %v", err)
}
```

`Shutdown` stops accepting new connections and waits for all active connections
to end. An idle connection ends at once and a running statement is interrupted; a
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
`cmd/` entry-point:

```go
package main

import (
    "context"
    "log"
    "os"
    "os/signal"
    "syscall"
    "time"

    "github.com/FlavioCFOliveira/GoGraph/bolt/server"
    "github.com/FlavioCFOliveira/GoGraph/cypher"
    "github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
    "github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func main() {
    // Every graph is a directed multigraph (a CREATE always adds a
    // relationship, including a parallel edge between a pair). Weightless
    // drops the per-node edge-weight column, which carries no information for
    // the Cypher engine.
    g   := lpg.New[string, float64](adjlist.Config{Weightless: true})
    eng := cypher.NewEngine(g)
    srv, err := server.NewServer(eng, server.Options{
        MaxConnections: 1024,
        Auth: server.BasicAuthHandler{Validate: func(user, pass string) error {
            if user != os.Getenv("GOGRAPH_USER") || pass != os.Getenv("GOGRAPH_PASSWORD") {
                return server.ErrAuthFailed
            }
            return nil
        }},
    })
    if err != nil {
        log.Fatalf("bolt: %v", err)
    }

    ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
    defer stop()

    go func() {
        if err := srv.ListenAndServe(ctx, ":7687"); err != nil {
            log.Printf("bolt: %v", err)
        }
    }()

    <-ctx.Done()
    shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
    defer cancel()
    if err := srv.Shutdown(shutCtx); err != nil {
        log.Printf("shutdown: %v", err)
    }
}
```

The entry-point above embeds the in-memory engine, which owns no files. When the
engine is backed by the durable stack instead, hand the `*store.DB` to the server
as `Options.Closer` rather than closing it from the entry-point: the server then
closes it only after every connection has drained, which is the one teardown order
in which no in-flight transaction can still be writing. See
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
ExecStart=/usr/local/bin/gograph --addr :7687
Restart=on-failure
RestartSec=5s
LimitNOFILE=65536
# Environment=GOGRAPH_TLS_CERT=/etc/gograph/tls.crt
# Environment=GOGRAPH_TLS_KEY=/etc/gograph/tls.key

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

GoGraph emits latency histograms and counters via the `internal/metrics`
package. The default backend is a no-op; install a `metrics.Backend`
implementation to activate collection. See [docs/metrics.md](metrics.md) for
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
| `bolt.server.conn.panics` | Recovered panics in a connection handler goroutine (defence-in-depth boundary). |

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

Two of these quantities are conceptually gauges — the number of live
connections and the number of open transactions. The `metrics.Backend`
interface exposes only a monotonic, non-decrementing counter (`IncCounter`), so
each gauge is emitted as a pair of counters and the live value is the
derivation:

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

The Bolt server does not expose an HTTP health endpoint. To verify liveness,
open a Bolt connection and send a `HELLO` / `RESET` sequence; a `SUCCESS`
response confirms the server is ready.

With `cypher-shell`:

```bash
cypher-shell -a bolt://localhost:7687 -u neo4j -p password \
    "RETURN 1 AS ok"
```

With `neo4j-go-driver`:

```go
driver, _ := neo4j.NewDriverWithContext(
    "bolt://localhost:7687",
    neo4j.BasicAuth("neo4j", "password", ""),
)
if err := driver.VerifyConnectivity(ctx); err != nil {
    log.Fatalf("not reachable: %v", err)
}
```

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
| `cypher.ErrWriteInReadOnlyTx` | `Neo.ClientError.Request.Invalid` |
| `txn.ErrTransactionTooLarge`, `paged.ErrTxTooLarge` | `Neo.ClientError.General.TransactionOutOfMemoryError` |
| `txn.ErrTokenTooLong` (a label, relationship type, property key or schema identifier over 65535 bytes) | `Neo.ClientError.Schema.TokenLengthError` |
| `txn.ErrFieldTooLong` of any other kind: `txn.ErrValueTooLong` (a property value over a durable format's cap), or a per-edge-handle label or property count over the snapshot's per-record cap | `Neo.ClientError.Data.DataUnsupportedByStoreFormat` |
| `wal.ErrDurabilityFailed` | `Neo.DatabaseError.General.UnknownError` |
| `mvcc.ErrSerializationConflict` | `Neo.TransientError.Transaction.Outdated` |
| `mvcc.ErrSnapshotTooOld` (a snapshot revoked by the MVCC retention budget) | `Neo.TransientError.Transaction.Outdated` |
| `cypher.ErrMemoryPoolExhausted` (the statement memory pool, `EngineOptions.MemoryBudget`), `cypher.ErrGlobalMemoryExceeded` (the engine-wide result-byte ceiling, `EngineOptions.GlobalMaxResultBytes`) | `Neo.TransientError.General.MemoryPoolOutOfMemoryError` |
| `cypher.ErrStatementMemoryExceeded` (`EngineOptions.MaxStatementMemory`) | `Neo.ClientError.General.TransactionOutOfMemoryError` |
| `cypher.ErrResultRowsExceeded`, `cypher.ErrResultBytesExceeded`, `funcs.ErrCollectItemsExceeded`, `cypher.ErrAggregateDistinctMemoryExceeded`, and the operator memory caps `exec.ErrSortMemoryExceeded`, `exec.ErrDistinctMemoryExceeded`, `exec.ErrEagerMemoryExceeded`, `exec.ErrAggMemoryExceeded`, `exec.ErrHashJoinMemoryExceeded`, `exec.ErrProjectionRowTooLarge`, and the step cap of a variable-length pattern `exec.ErrVarLenCapExceeded` | `Neo.ClientError.General.LimitExceeded` |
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
| (any other error) | `Neo.DatabaseError.General.UnknownError` |

Two of these classifications are load-bearing for a driver's retry decision, and
both were chosen against the driver's own source rather than by appearance.
`mvcc.ErrSerializationConflict` is `TransientError` because a fresh snapshot
would include the change it collided with, and `neo4j-go-driver` v5.28.4 retries
on exactly that classification; `Neo.TransientError.Transaction.Terminated` was
rejected as the code for it, because the same driver rewrites that spelling to a
`ClientError` *before* reading the classification, so it would never be retried.
`wal.ErrDurabilityFailed` is deliberately **not** transient: the writer is
poisoned and the next attempt fails the same way.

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
store-less (in-memory) engine and a WAL-backed one both raise
`Neo.ClientError.Schema.TokenLengthError` for the same label, relationship type or
property key, before anything is written. A client can check a token before it
sends a statement: the limit is a byte length, not a character count.
`store/snapshot.ErrFieldTooLong` has no Bolt code of its own. Only the
checkpointer, bulk import and the offline tools write snapshots, so no Bolt
statement can return it; if one ever did, it would be a server fault and would
reach the client as `Neo.DatabaseError.General.UnknownError`.

A few codes are produced directly by the session handlers rather than by the
`FailureCode` map above:

| Condition | Neo4j error code |
|---|---|
| Malformed or undecodable message, or unrecognised message type (the connection stays open, in its state) | `Neo.ClientError.Request.Invalid` |
| Illegal state transition (protocol error: the connection closes) | `Neo.ClientError.Request.Invalid` |
| In-flight cursor cap exceeded (`MaxInFlightPerConnection`) | `Neo.ClientError.General.LimitExceeded` |
| Unknown auth scheme | `Neo.ClientError.Security.AuthProviderFailed` |
| Context cancelled mid-request or mid-`PULL`, or statement interrupted by `RESET` | `Neo.TransientError.General.RequestInterrupted` |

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
- Drivers that perform hostname verification require the certificate `CN` or a
  `SAN` entry to match the address used by the driver.
- For development, pass `neo4j.TrustAll()` (Go driver) or
  `--encryption=false` (cypher-shell) to skip certificate verification.

### Driver compatibility

| Driver | Supported versions |
|---|---|
| `neo4j-go-driver` | v5.x (pinned at v5.28.4 in `go.mod`) |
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

The position at the time of this review (2026-12-03, rmp #2048) is **PASS=32,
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
- [examples/23_bolt_server](../examples/23_bolt_server) — runnable embedding example (start + graceful shutdown)


---

*Last reviewed: 2026-10-13 against commit `e91d42b2`. If you edit code referenced by this document and do not update this footer, the doc-staleness lint will flag the PR.*
