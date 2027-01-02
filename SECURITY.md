# Security Policy

This document is the canonical entry point for reporting vulnerabilities
in GoGraph. It complements the runtime contracts documented in
[CLAUDE.md](CLAUDE.md) and the validation pipeline documented in
[CONTRIBUTING.md](CONTRIBUTING.md).

## Supported versions

Security fixes are issued for the following release lines:

| Version line | Status                    | Receives security fixes      |
|--------------|---------------------------|------------------------------|
| v0.21.x      | Current (pre-1.0)         | Yes                          |
| v0.20.x      | Superseded by v0.21.x     | No                           |
| v0.19.x      | Superseded by v0.20.x     | No                           |
| v0.18.x      | Superseded by v0.19.x     | No                           |
| v0.17.x      | Superseded by v0.18.x     | No                           |
| v0.16.x      | Superseded by v0.17.x     | No                           |
| v0.15.x      | Superseded by v0.16.x     | No                           |
| v0.14.x      | Superseded by v0.15.x     | No                           |
| v0.13.x      | Superseded by v0.14.x     | No                           |
| v0.12.x      | Superseded by v0.13.x     | No                           |
| v0.11.x      | Superseded by v0.12.x     | No                           |
| v0.10.x      | Superseded by v0.11.x     | No                           |
| v0.9.x       | Superseded by v0.10.x     | No                           |
| v0.8.x       | Superseded by v0.9.x      | No                           |
| v0.7.x       | Superseded by v0.8.x      | No                           |
| v0.6.x       | Superseded by v0.7.x      | No                           |
| v0.5.x       | Superseded by v0.6.x      | No                           |
| v0.4.x       | Superseded by v0.5.x      | No                           |
| v0.3.x       | Superseded by v0.4.x      | No                           |
| v0.2.x       | Superseded by v0.3.x      | No                           |
| v0.1.x       | Superseded by v0.2.x      | No                           |

While the module is pre-1.0, only the latest minor line (`v0.y.x`)
receives security fixes; upgrade to the current line to stay covered.
A single patch release covers each fix; we do not publish out-of-band
security branches. The release process is documented in
[docs/release.md](docs/release.md).

## Reporting a vulnerability

**Do not** open a public GitHub Issue for a suspected vulnerability.
Report it privately through **GitHub Security Advisories**:

<https://github.com/FlavioCFOliveira/GoGraph/security/advisories/new>

The form lets you describe the issue, attach a proof of concept, and
propose a fix. Maintainers are notified privately and the advisory is
published only after a fix has been released. If you cannot use GitHub
Security Advisories, open a regular GitHub issue that contains **no
vulnerability details** — only a request for a maintainer to open a
private advisory and make contact.

Please include in your report:

- A clear description of the vulnerability and the security impact.
- The affected version (commit SHA or release tag).
- A minimal reproduction (Go test, shell script, packet capture, or
  Cypher query).
- Any known mitigations or workarounds.
- Whether you wish to be credited in the published advisory.

## Response timeline

The maintainer team commits to the following service-level objectives,
measured from the time the private report is received:

| Stage                                 | Target turnaround |
|---------------------------------------|-------------------|
| Acknowledgement of receipt            | 48 hours          |
| Initial triage and severity decision  | 5 business days   |
| Fix landed on `main` (under embargo)  | 30 days           |
| Coordinated disclosure (advisory + release) | 90 days     |

Critical vulnerabilities (CVSS 9.0+, exploitable in the default
configuration, no mitigation available) are expedited and may
ship inside 7 days.

## Embargo and disclosure

By default we ask reporters to honour a 90-day embargo from the date
of initial acknowledgement. The embargo may be shortened by mutual
agreement (for example, when the vulnerability is already being
exploited in the wild) or extended once if a fix proves more invasive
than the initial triage indicated. Reporters who disclose during the
embargo without coordination forfeit credit in the published advisory.

## Scope

In scope:

- Memory safety, race conditions, panics, deadlocks, and any issue
  surfaced by `go test -race`, `goleak`, `govulncheck`, or the soak
  harness against the default configuration.
- Cryptographic weaknesses in transport (Bolt over TLS), persistence
  (WAL, snapshot, CSR file), and any future authentication surface.
- Denial-of-service vectors against the Bolt server, including
  unbounded allocations, CPU exhaustion, and connection exhaustion.
- Supply-chain risks against the published release artefacts
  (goreleaser pipeline, SBOM, checksums).

Out of scope:

- Issues that require an attacker who already has filesystem write
  access to the database directory or process memory.
- Issues in third-party tools that consume GoGraph as a library
  unless they are caused by a GoGraph API contract violation.
- Performance regressions that do not cross a documented SLO.

## Hardening a Bolt server

`bolt/server` protects a host that sets nothing against clients that hold
connections without credentials:

| Bound | Default |
|---|---|
| Concurrent connections, `Options.MaxConnections` | 1024 |
| TLS handshake and version negotiation | 10 s |
| Time to authenticate, `Options.AuthTimeout` | 30 s |
| Message of a client that is not logged in, `Options.MaxUnauthenticatedMessageBytes` | 16 KiB |
| Client that stops in the middle of a message or stops reading, `Options.StallTimeout` | 15 min |
| Connections that do not end during `Shutdown` | closed when its context ends, after 30 s at most |

An authenticated client may stay idle, and keep a transaction open, without a time
limit, because the connection pools of the official drivers do. **One transaction
left open can end in every write being refused**
([docs/bolt.md](docs/bolt.md#abandoned-transactions)). Where
authenticated clients are not trusted, set `Options.ConnTimeout`,
`Options.MaxTxIdleTime` and `Options.DefaultStatementTimeout`.

**Memory.** The memory that clients can make the process use together is bounded by
default:

| Bound | Default when `GOMEMLIMIT` is set | Default when it is not |
|---|---|---|
| Requests being received and decoded, and the parameters of open results, `Options.MaxInboundDecodeBytes` | 1/8 of it | 1 GiB, or 1/8 of the container's memory limit less the page cache when that is lower |
| Results held in memory, `cypher.EngineOptions.GlobalMaxResultBytes` | 1/2 of it | 4 GiB, or 1/2 of the same remainder when that is lower |

Both count live memory. Without `GOMEMLIMIT` the process can occupy about twice as
much before Go collects what is no longer used.

These defaults do not know the memory of a host outside a container. For a server
that hostile or many tenants share:

- Set `GOMEMLIMIT` to the memory the process may use, less the page cache
  (`store.Options.PageCacheBytes`), which it does not count. Both defaults then
  follow it. Setting the two options to explicit values has the same effect.
- Set `cypher.EngineOptions.MemoryBudget` and `MaxStatementMemory`. They bound what
  running statements retain, and by default they only measure it, unless the store
  has a finite memory budget.
- Do not use `MaxInboundDecodeBytesUnlimited` or `GlobalMaxResultBytesUnlimited`:
  each removes its bound.

The server does not limit connections per address: do that in front of it.
[docs/bolt.md](docs/bolt.md#every-wait-a-client-controls) lists every bound.

## Checklist for production

The values fit a host with 8 GiB of memory. [docs/production.md](docs/production.md) has a program
that sets them all.

**Without a memory limit nothing is refused.** `store.Options.MemoryBudgetBytes`,
`cypher.EngineOptions.MemoryBudget` and `MaxStatementMemory` are 0 by default: the engine then
counts the memory of statements and never stops one for it. The caps that are on by default limit
the size of one string, list or result, not what a sort, a grouping or a join holds. One statement
of an authenticated client can then end the process. Two limits hold without any setting: a plan
may need at most 1 GiB, and the columns the `*` of a statement stand for at most 128 MiB, which is
174,762 columns. `MaxStatementMemory`, when it is set, replaces both, also with a higher value.

| Set | To | Default |
|---|---|---|
| `store.Options.MemoryBudgetBytes` | 5 GiB, page cache included | 0: nothing is refused |
| `store.Options.PageCacheBytes` | 2 GiB | from the size of the store |
| `cypher.EngineOptions.MaxStatementMemory` | 512 MiB | 0 without a store budget: nothing is refused |
| `cypher.EngineOptions.MemoryBudget` | 3 GiB, only for a store without a budget | 0: nothing is refused |
| `GOMEMLIMIT` | 5 GiB | none |
| `server.Options.TLSConfig` | `server.DefaultTLSConfig()` with your certificate | nil: no encryption |
| `server.Options.Auth` | `server.BasicAuthHandler` with `server.ConstantTimeValidate` | nil: `NewServer` refuses to start |
| `server.Options.MaxTxIdleTime` | 1 min | 0: no limit |
| `server.Options.DefaultTxTimeout` | 5 min | 0: no limit |
| `server.Options.DefaultStatementTimeout` | 1 min | 0: no limit |
| `server.Options.MaxStatementTimeout` | 5 min | 0: a client may ask for any time |
| `server.Options.ConnTimeout` | 65 min | 0: no limit |
| `server.Options.MaxConnections` | 256 | 1024 |
| `server.Options.MaxOpenTxPerPrincipal` | 64 | 2048 |

- A program that calls the engine itself passes a context with a deadline to every call.
- Pass values as parameters, never as part of the text of a statement.
- Limit the connections of one address in front of the server.
- Keep the metrics and health endpoints away from the clients' network.

**Files.** GoGraph does not encrypt. Give the store and its backups to one user, on an encrypted disk
where the data needs it. These directories hold data too:

| Directory | Holds | Left behind |
|---|---|---|
| `.gograph-import-*`, beside the store that `gograph-import` builds | the keys of the nodes, and sorted parts of the CSV data, in clear text (directory `0700`, files `0600`) | after `SIGKILL` or a power failure. No later run removes it: delete it, and the unfinished store, by hand. An error, `SIGINT` and `SIGTERM` remove it |
| `gograph-mem-*`, in `$TMPDIR` | a graph in memory of `lpg.New` | after `SIGKILL`; the next `lpg.New` of the same user removes it ([persistence.md §4](docs/persistence.md#4-in-memory-graphs)) |
| `<store>.v2-backup` | the store before its migration | always: delete it when you no longer need the way back |

## Credit

We acknowledge reporters in the published advisory and in the
CHANGELOG.md entry for the release that ships the fix (when consented).
Anonymous reports are accepted; we will honour requests to omit a name
from the public record.
