// Package boltserver is the Bolt server battery of GoGraph's test framework:
// test-only, end-to-end checks of bolt/server, the module's network boundary,
// driven over loopback TCP against a real Server whose Cypher engine runs on a
// persistent test store (internal/testfw/storetest). It has no production
// surface; everything lives in its test files.
//
// # Responsibility
//
// The battery owns the session-level and server-level properties of
// bolt/server, as docs/bolt.md states them:
//
//   - Random session scripts: seeded sequences of HELLO, LOGON, LOGOFF, RUN,
//     PULL, DISCARD, BEGIN, COMMIT, ROLLBACK, ROUTE, TELEMETRY, RESET and
//     GOODBYE, in legal and illegal orders, plus malformed messages, checked
//     step by step against a reference model of the Bolt 5.1+ server state
//     table (the table of internal/testfw/battery/boltwire). Every record is
//     compared with the rows the engine returns for the same statement when
//     run directly, and every committed or discarded write is compared with a
//     count read directly from the engine.
//   - Authentication: BasicAuthHandler success and failure at every Bolt
//     version, custom AuthHandler errors and panics failing closed, failure
//     messages that disclose nothing of the handler's error.
//   - TLS: CertReloader hot reload while sessions are open, and refused
//     reloads that keep the certificate in service.
//   - One row per Options limit (MaxConnections, MaxMessageBytes,
//     MaxInboundDecodeBytes, MaxInFlightPerConnection, MaxOpenTxPerPrincipal,
//     MaxTxIdleTime, ConnTimeout, MaxStatementTimeout, DefaultTxTimeout,
//     DefaultStatementTimeout): the documented outcome when the limit is
//     exceeded, and a bystander session left unharmed.
//   - The decode caps of the inbound path (MaxMessageBytes, the engine-wide
//     MaxInboundDecodeBytes pool, the PackStream nesting cap and the parameter
//     bind-depth cap) answer distinguishably (rmp #2487, absorbed by rmp
//     #3675).
//   - Concurrent sessions equal to serial ones at the published stress levels
//     of the active layer (internal/testfw/stress).
//   - Bookmarks and ROUTE responses as docs/bolt.md documents them.
//   - Every wait a client controls: a client that does not authenticate, stops
//     inside a message or stops reading is closed at its bound, over TCP and
//     TLS, and its transaction rolled back; quiet and slow clients, and the
//     idle pool of the official driver, are kept.
//   - Shutdown: every session ends, those of clients that do not read
//     included, every open transaction is rolled back and no goroutine survives
//     (the per-test goroutine check of testfw.Begin).
//
// Assertions follow docs/bolt.md and the Bolt specification. A known
// divergence keeps its assertion, gated with testfw.AwaitsFix.
//
// # Concurrency contract
//
// The tests are not parallel. Each test owns its store, engine, servers and
// connections and stops them before it ends; the concurrent-sessions test owns
// the goroutines internal/testfw/stress starts for it.
package boltserver
