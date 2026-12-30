# CLAUDE.md

Operating instructions for Claude Code in this repository. This file holds only
what must be in context on every turn: the mandates, the working rules, and the
engineering rules. Procedural detail lives in the documents it links:

| Document | Holds |
|---|---|
| [`docs/agent-workflow.md`](docs/agent-workflow.md) | Execution sequence, sub-agent briefs, `rmp` work log, git execution, synergy, token economy in detail |
| [`docs/prior-art.md`](docs/prior-art.md) | Reference projects, research method, inspiration protocol, copying rules |
| [`docs/test-layers.md`](docs/test-layers.md) | Test layers, gates, budgets, and the test medium (RAM drive, `/Volumes/BKUP`) |
| [`docs/isolation-design.md`](docs/isolation-design.md) | The isolation contract |
| [`examples/README.md`](examples/README.md) | The examples mandate |

## Purpose

GoGraph is a Go module that implements an **embedded** labelled-property-graph
engine: a library linked into the host process, not a server. It covers
persistence, manipulation, and above all fast search. The API stays small and
ergonomic; performance is a first-class concern.

## Compliance Mandates

Four non-negotiable invariants. Every change preserves all four.

### 1. 100% Cypher TCK Compliant

* Every scenario in `cypher/tck/features/` passes at execution level: no `failed`,
  `undefined`, or `pending` step.
* `const tckExecutionBaseline` in `cypher/tck/runner_test.go` equals the full
  scenario count; a change that lowers the passing count is not merged.
* Conformance is evidence-based: consult the openCypher 9 specification, the TCK
  feature file, or the openCypher reference implementation, never memory.
* Features outside the TCK are allowed only when they conflict with no TCK-covered
  semantics.

### 2. 100% ACID Compliant

Under the isolation contract of [`docs/isolation-design.md`](docs/isolation-design.md),
for the in-memory mode and the persistent store alike:

* **Atomicity** — a transaction is all-or-nothing; no partial application after a
  crash or an error.
* **Consistency** — every commit satisfies every declared invariant: schema
  constraints, uniqueness, typing, edge referential integrity, index correctness.
  Reads never observe a violating state.
* **Isolation** — snapshot isolation: one consistent snapshot per transaction;
  no uncommitted or partial writes visible; a write to an item written by a
  concurrent transaction (in flight, or committed after the snapshot) fails with
  `mvcc.ErrSerializationConflict`. Write skew is not prevented, except on UNIQUE
  values, where it is excluded (§10). Exception: the per-operation transaction of
  `store/txn/pagedcommit` runs at statement-level snapshot (READ COMMITTED).
* **Durability** — once a commit is acknowledged it survives process crash,
  `kill -9`, and host crash. Evidence: process crash by the crash-injection battery
  in `internal/crashinject/`; loss of unsynced writes by the WAL tests in
  `store/wal/` and the recovery tests in `store/recovery/`.

A code path that could break any of the four — a non-atomic multi-step write, a
read of partial state, a commit without a durable flush — is rejected.

### 3. Extreme Concurrency Ready

* Concurrent by design: every component is built for simultaneous use by a
  massive number of goroutines; correctness never depends on callers serialising
  access.
* Under sustained heavy load: no data race, deadlock, goroutine or memory leak,
  unbounded growth, latency cliff, or crash. Saturation yields backpressure or a
  typed error.
* Throughput scales with cores: a hot path serialised on a global lock is a defect.
* Every exported type states its concurrency contract in its godoc.
* Readiness is measured — race detector, leak detection, latency and throughput at
  1, 8, 64, 256, and 1024 goroutines — never asserted.

### 4. Ultra Efficient by Design

* Minimum CPU, RAM, disk, and I/O for the result. Saving one vector by spending
  another is justified and measured.
* Avoidable allocations, copies, recomputation, bytes written, and goroutines are
  defects.
* Efficiency claims rest on `benchstat`, `pprof`, allocation counts, and measured
  on-disk footprint.
* Never at the expense of correctness or security; an effective first version may
  be made efficient later.

## How Work Is Done

### Priorities

1. **Correct → secure → fast.** Correctness (objective, specification, openCypher,
   the ACID contract) outranks security, which outranks speed. Never trade a higher
   priority for a lower one.
2. **Effectiveness before efficiency.** Work fulfils its whole objective first;
   it is then done with the fewest cycles and resources.
3. **Evidence, never assumption.** Read the source for what is implemented;
   consult specifications, papers, and the source of reference projects for what is
   not. Decide performance, completeness, and correctness from measurements. When
   investigating a problem, choose the technique (profiling, tracing, metrics,
   logs) that locates it, and act only on a certain cause.

### No wasted work

**Redundant work, repeated work, and work that produces neither an effect nor knowledge
are forbidden**, for the coordinator and for every sub-agent.

* **Before each action**, name the effect it has on the deliverable or the question it
  answers. An action with neither is not done.
* **Redundant:** two agents on the same problem, a second analysis of a settled fact, a
  test run whose claim another valid run already proves.
* **Repeated:** the same action on the same state. Repeat only when the code, the input,
  the environment, or the seed has changed, when the first result was invalid, or when the
  number of repetitions is itself the evidence (rare failures, benchmarks); fix that number
  beforehand.
* **Without effect or knowledge:** polling, waiting that a notification replaces, output
  nobody reads, reports that repeat an earlier one.
* Verification that the mandates and [Testing](#testing) require is never waste.

### Decision autonomy

* **Decide every choice that does not affect the architecture**: apply the
  priorities, choose the recommended option, record it as a `DECISION` in `rmp`
  (on the task, or on the sprint when it governs the sprint) with the options
  rejected, and report it in the next reply.
* **Ask the user before**: any architecture change (the layer table, a component's
  boundary or responsibility, the persistence composition, the public API shape);
  removing published API; copying code whose licence compatibility is in doubt;
  destructive, irreversible actions outside the working tree and scratch disks;
  and choices with no technical basis. Present options `a)`, `b)`, … with a
  recommendation, one question at a time.

### Delegation

* **Delegated to a specialist sub-agent:** development (code and tests),
  investigation, audits, and evaluations. Choose the specialist from the task
  (fields **and** comment log) and its sprint (title, description, comment log),
  and pass both as context.
* **Done directly by the coordinator:** reads and analyses, documentation-only
  changes, and trivial fixes (about 20 lines, no logic change).
* **One sub-agent at a time**, in series. Parallel sub-agents only with the user's
  explicit authorisation for a named task; it lapses when that task ends.
* **The coordinator always owns:** the brief, independent verification of the
  specialist's claims, git commits, `rmp` transitions and closing records, and
  every decision reserved to the user.
* A batch of similar tasks goes to **one** specialist. If no single specialist fits
  the batch, split the batch, not the delegation.
* Briefs, specialist selection, and the reporting duties are detailed in
  [`docs/agent-workflow.md`](docs/agent-workflow.md).

### Development loop

`PLANNING → IMPLEMENTATION → TESTS`, repeated until the objective is met, in the
fewest iterations.

* **Planning** fixes the files, symbols, decisions, and proving tests, so that
  implementation runs in one pass. Batch open tasks of similar scope into one
  iteration (one analysis, one code pass, one test pass); tasks stay separate in
  `rmp`.
* **Implementation** is one code-writing pass, never a trickle of edits each with
  its own test run.
* **Tests** run only what proves the change (see [Testing](#testing)).
* **Scope is closed.** Deliver exactly the task: no speculative feature, adjacent
  refactor, or unrequested improvement. A need outside scope becomes an `rmp` task
  with a `DECISION` on where it was placed; tell the user.
* **Complete, never partial.** A need the task's own objective requires is resolved
  in the same cycle, recorded as a task. No `t.Skip` or stub to pass off unfinished
  work; sanctioned layer gates and environment-precondition skips are allowed.
* **Bugs.** Fix small in-scope defects immediately; record large or risky ones as
  tasks and decide. Every fix carries a regression test that fails on the old
  behaviour.
* **Wrong data comes first.** Every defect (error or bug) in which data is created,
  stored, updated, deleted, queried, produced, projected, or returned wrongly is a bug
  of the highest severity and the highest priority. Wrong data is missing, extra,
  duplicated, stale, or incorrect rows or values, with or without an error, permanent or
  for a moment, however rare; so is a delete that removes too much, too little, or
  nothing in silence. Its task has type `BUG`, priority 9 and severity 9, and it is fixed
  before any other open work. No one lowers that rating, neither the coordinator nor a
  sub-agent, for a defect that is rare, old, or found in uncommitted code; nothing is
  committed or released while one is known to be open in it.
* **Production standard.** Every change is production-grade, never a prototype.

### Defect resolution policy

This policy applies to every kind of error, defect, bug, or problem, and to any behaviour
that is unwanted, inappropriate, or unforeseen.

* **No correction without a known cause.** When something is found that needs correcting,
  never apply a correction before its cause is known and understood: the correction may
  cause even more problems.
* **Find the cause objectively and empirically.** Always seek the cause of a defect through
  evidence, so that its resolution is surgical and, above all, definitive.

### Testing

* **Correctness evidence comes only from tests:** the GoGraph test framework
  (`internal/testfw`, built in sprint 384 on the model of the Apache Lucene test
  framework: seeded randomised tests with reproducible failures, randomised and
  fault-injecting components, reusable base suites, leak checks) and unit tests.
  Examples, benchmarks, and ad hoc runs never establish that GoGraph works. Once
  `internal/testfw` exists, every new test starts with `testfw.Begin(t)` and draws
  randomness only from the returned `Env`, and every new test package declares
  `func TestMain(m *testing.M) { testfw.Main(m) }`.
* **Per change:** run the tests of the changed code, with `-race`, plus direct
  dependents the change can foreseeably break. Every test run must be able to fail
  on the change; vacuous runs are forbidden. Re-testing one failure runs that one
  test.
* **Documentation-only changes run no tests.**
* **Decide without asking when the batteries run:** the full TCK
  (`go test ./cypher/tck/...`) after a change to Cypher semantics or execution; the
  crash/recovery battery (`make test-crashinject`) after a change to a commit, WAL,
  checkpoint, or recovery path; `make ci` (about 15 minutes) at sprint close, at
  release preparation, or after a module-wide change. Record each run as a `TEST`
  comment.
* **Gates:** correctness stages decide. Benchmarks, wall-clock, throughput, and
  test-time budgets are reported and never block a push or merge; a regression
  becomes an `rmp` task. Exception: in a task whose objective is performance, a
  measured regression blocks the merge.
* **Read the exit status from the log**, never from a pipeline wrapper: redirect the
  run to a file and append the exit code.
* **Test cost:** size every new test's workload, iterations, goroutines, and
  duration to the smallest that still proves its claim.
* **Test medium:** graph data files go on the RAM drive; build artefacts, caches,
  test binaries, profiles, and logs go on `/Volumes/BKUP`. Never repoint the Go
  cache variables to the internal disk. Mechanics and exceptions:
  [`docs/test-layers.md` § Test medium](docs/test-layers.md#test-medium-ram-drive-and-build-artefacts).
* **Layers:** `short` (default), `soak` (`soak` tag or `SOAK_FULL=1`), `nightly`
  (`nightly` tag or `GOGRAPH_NIGHTLY=1`). Gate with a `//go:build` header or
  `testlayers.RequireSoak` / `RequireNightly`. Budgets: [`docs/test-layers.md`](docs/test-layers.md);
  battery: [`docs/test-battery.md`](docs/test-battery.md).
* **Host-safety cap:** benchmark, sweep, and profiling runs on this host use at
  most 8 concurrent workers until per-query memory is bounded (a 256-worker sweep
  exhausted the 32 GB host into swap). The 1–1024 goroutine levels of the load
  report remain the target; runs above 8 need the user's approval.
* Name in each task's closing record what was run and what was left unverified.

### Skills, git, and `rmp`

| Skill | Owns |
|---|---|
| `gitflow` | Every git write: `add`, `commit`, `branch`, `checkout`/`switch`, `merge`, `tag`, `push` |
| `roadmap-manager` | Every `rmp` operation, reads included, by the coordinator and by sub-agents |
| `tpl` | Every `tpl` operation (code generation from a database schema) |

* **Read-only git** (`status`, `log`, `diff`, `show`, `blame`, `ls-remote`,
  `rev-parse`) needs no skill.
* **One git invocation per command execution**, never chained with `&&`, `||`, `;`,
  a pipeline, substitution, or a loop. The only allowed shaping is bounding the
  command's own output (`git log --oneline | head -20`).
* **`rmp` is the single source of truth** for plan, current work, and history. No
  plan files or side trackers.
* **Record events as they happen** as typed comments (`HYPOTHESIS`, `TEST`,
  `FINDING`, `DECISION`, `PROGRESS`, `UPDATE`, `NOTE`); sprint comments accept only
  `FINDING`, `DECISION`, `PROGRESS`, `UPDATE`. Read the log before resuming,
  investigating, editing, or closing. Meanings, the closing bar, and the brief
  wording: [`docs/agent-workflow.md`](docs/agent-workflow.md).
* **Commits:** conventional-commit format, created per unit of work before the next
  starts; one per task when changes separate by file, else one per batch with
  `Refs #<id>, #<id>`. Record only hashes read with `git rev-parse HEAD`.

### Writing

* Everything written — docs, `rmp` records, briefs, commit messages, comments,
  replies — is **explicit, objective, closed, and concise**.
* All project documentation is in English, at professional standard, and states
  only what is implemented.

### Token economy

Take the cheapest route **only when its result is identical** — same information,
scope, accuracy, and effect. If equivalence is in doubt, take the reliable route.
Never reduce scope, depth, tests, evidence, or verification to save tokens. Prefer
local CLIs over web or remote tools; clone a repository instead of fetching many of
its pages; read file ranges, not whole files; bound command output; never repeat
work already done. Details: [`docs/agent-workflow.md`](docs/agent-workflow.md).

## Engineering Rules

### Architecture

| Layer | Responsibility |
|---|---|
| `graph/` | Core types: `Graph`, `Node`, `Edge`, `Weight`. Every stored graph is a directed multigraph; undirected analytics read the `graph/csr` `BuildSymmetric` projection. |
| `search/` | Traversal and path finding: BFS, DFS, Dijkstra, A\*, Bellman-Ford. |
| `store/` | The paged storage engine, the only storage engine. `store.Open` / `store.OpenCtx` return a `store.Opened`, whose embedded `store.DB` owns shutdown; the legacy snapshot + WAL format is refused with `*store.LegacyFormatError`. Parts: `store/pagefile`, `pagecache`, `record`, `btree`, `index`, `undo`, `wal` (v5), `checkpoint`, `recovery`, `txn`, assembled by `graph/lpg/paged`. |

* Callers depend on interfaces (`graph.Graph`); hot paths use concrete types.
* No global state: every `Graph` is self-contained; concurrent reads need no
  external locking.
* Persistence is a fixed composition, not a pluggable backend: data pages in six
  files under `pages/`, a WAL v5 durable before any page it describes, fuzzy
  checkpoints, and recovery that redoes from the last checkpoint and rolls back
  unfinished transactions through undo records. `lpg.New` runs the same engine in a
  temporary directory, without fsync, deleted at `Close`. Layout:
  [`docs/storage-format-v1.md`](docs/storage-format-v1.md); operation:
  [`docs/persistence.md`](docs/persistence.md).
* Algorithms live one per file in `search/`, read a `*csr.CSR[W]`, a
  `search.AdjacencySource[W]`, a `storecsr.Source[W]`, or a `*csrfile.Reader`, and
  return typed results (never `any`). Each offers a one-shot function and a
  stateful struct for repeated queries.
* Every component states its responsibility and boundaries in its package
  documentation and collaborates only through its neighbours' interfaces; a leaked
  responsibility is a defect.
* A pattern is adopted because it serves GoGraph's purpose — small ergonomic API,
  fast search, ACID durability, reliability under concurrency — never because it is
  conventional or fashionable.

### Prior art

Before designing a component or fixing a non-trivial bug, research the open-source
projects that best solve the same problem — preferring licences that allow direct
copying, then study-only ones — and read their source, not only their docs. Neo4j
and Memgraph carry particular weight for graph behaviour; Pebble, bbolt, and Badger
for storage mechanics in Go. Copy only under a compatible licence (GoGraph is MIT),
with attribution. Never adopt an approach you cannot justify for GoGraph; measure
any claimed win in GoGraph. The specification and the TCK outrank every
implementation. Full list and protocol: [`docs/prior-art.md`](docs/prior-art.md).

### Performance

* Flat, cache-friendly structures (`[]Edge` with index arithmetic over
  `map[NodeID][]Edge`); no interface dispatch or `any` in inner loops; pre-size
  slices and maps when the bound is known.
* Pool per-query ephemeral buffers (priority queues, visited sets, path buffers)
  with `sync.Pool`.
* Zero heap allocations in search inner loops.
* **Performance is measured with the GoGraph benchmark framework** (`bench/perf`,
  `cmd/gograph-bench`; [`docs/benchmark-framework.md`](docs/benchmark-framework.md),
  modelled on the Apache Lucene benchmark module), with its `go test -bench` micro
  layer compared through `benchstat`. Each operation is observed with the technique
  that best attributes its cost: CPU and heap profiling (`pprof`), execution tracing
  (`runtime/trace`), logging, state dumps, allocation counts, on-disk footprint.
* Measure structural changes before and after (`-count=5`, `benchstat`); profile
  with `pprof` any algorithm over graphs above 10k nodes. Results are reported
  under the gate rule in [Testing](#testing).
* `unsafe` only when justified and documented.

### Idiomatic Go

* Return `(T, error)`; never panic on a recoverable condition; never swallow an
  error.
* Type parameters for node IDs and weights (`[N comparable, W ...]`).
* **Every public API that may block** on I/O, a lock, a channel, or a long
  computation accepts a `context.Context`. Context-free convenience wrappers exist
  only for calls that cannot block (pattern: `store.Open` / `store.OpenCtx`).
* **Synchronisation, in order of preference:** immutable snapshots swapped through
  `atomic.Pointer` and other atomics; sharded structures (`hash(key) mod N`);
  `sync.RWMutex` / `sync.Mutex` as last resort. Traversal of an immutable CSR uses
  no synchronisation. Channels coordinate goroutine lifecycles. A new global mutex
  requires written justification.
* **Package-level mutable state is forbidden**, except reviewed registries and
  package-level `sync.Pool` instances that hold ephemeral buffers with no logical
  state.
* Package names are one lowercase word and do not stutter.
* Table-driven tests with `t.Run`; property-based tests (`testing/quick`,
  `pgregory.net/rapid`) where invariants are generic.

### Reliability under load

* **Bounded resources:** every queue, pool of workers, semaphore, and cache declares
  its upper bound in its constructor. Saturation yields a typed error or blocking
  on a bounded channel; never a crash, deadlock, or silent drop.
* **No goroutine leaks:** every library goroutine ends on `Close`, `Shutdown`, or
  context cancellation, verified with `go.uber.org/goleak` in every package that
  spawns goroutines.
* **Graceful degradation** under memory pressure or saturation.
* **Fail-stop:** errors are returned, never hidden. On detected corruption the DB
  refuses further operations with a sentinel error; the library never terminates
  the host process.
* Validate external input once at the public boundary; internal code trusts its
  callers.
* No `recover()` to hide bugs. A library-owned goroutine may recover only to
  report the panic through the observability hooks and stop cleanly.
* Long operations yield (chunked work or `runtime.Gosched`) to bound latency tails.

### Observability (embedded)

* Metrics are exposed through a Go struct or interface: utilisation of every cache,
  pool, and bounded queue (size, capacity, hit ratio, evictions, blocked
  acquisitions), goroutine lifecycle counts, and latency histograms for public
  blocking APIs.
* Prometheus exposition and logging are optional adapters the host injects; the
  library writes no logs and imposes no metrics format by default.
* Long-lived goroutines carry `pprof` labels.

### Acceptance gates

* **Race and leak:** `-race` and `goleak` with every targeted run and in `make ci`.
* **Concurrency stress (short variant)** runs in the race-enabled short layer; it
  gates on correctness (no race, deadlock, lost or phantom write), never on timing.
* **Soak:** a multi-hour run under `GODEBUG=gctrace=1` showing no growth of heap,
  file descriptors, or goroutines after warm-up; periodic, not a release gate.
* **Load report:** each release records latency and throughput at 1, 8, 64, 256,
  and 1024 goroutines in `docs/benchmarks/`.

## Specialists

All available sub-agents form the team. These are consulted for the work below:

| Agent | Consult for |
|---|---|
| `graph-theory-expert` | Before choosing a graph representation or a search or traversal algorithm (mandatory) |
| `go-elite-developer` | Go implementation; validates idiom of all Go code before a task closes (mandatory) |
| `storage-elite-specialist` | Commit, WAL, checkpoint, recovery, and on-disk format changes |
| `concurrency-architect` | Concurrent design and whether to parallelise |
| `cypher-expert-consultant` | Cypher semantics questions not settled by the specification or the TCK |
| `extreme-code-profiler` | Attributing CPU or memory cost, verifying performance claims |
| `rust-elite-developer` | Cross-language insight: zero-copy, arena allocation, SIMD, lock-free structures, translated to Go |
| `rust-elite-perf-engineer` | Hot-path profiling method, cache behaviour, contention diagnosis, applied to Go benchmarks |
| `Plan` | Architectural options before a sprint, when stakes are high |

Specialist findings that drive a non-obvious decision are summarised in the task or
in a code comment.

## Common Commands

```bash
go build ./...
go test ./graph/...                     # one package tree (short layer)
go test -run TestBFS ./graph/...        # one test
go test -race ./pkg/...                 # race detector
go test -tags=soak ./pkg/...            # short + soak
go test -tags=nightly ./pkg/...         # short + soak + nightly
go test -bench=. -benchmem ./pkg/...    # benchmarks
go vet ./...
golangci-lint run ./...
gofmt -w . && goimports -w .
make ci                                 # full gate, only when warranted
make test-crashinject                   # crash/recovery battery
```

## Examples

Examples under `examples/` are not part of the module: they are exercise harnesses
that drive GoGraph features under realistic conditions and emit observations of
behaviour and resource use. Correctness guarantees rest on the test framework and
unit tests; performance measurements on the benchmark framework. Their mandate and tooling:
[`examples/README.md`](examples/README.md).
