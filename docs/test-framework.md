# Test framework

`internal/testfw` is the test framework of GoGraph: seeded random tests that reproduce from one printed
line, random engine configurations, crashes and I/O faults in ordinary tests, independent oracles, and
reusable conformance suites. It exists for tests only; no package a host imports depends on it.

This document says how to write a framework test and how to reproduce a failure. The layers and their
budgets are in [test-layers.md](test-layers.md), the rest of the test infrastructure in
[test-battery.md](test-battery.md). The godoc of each package is the full contract.

1. [Purpose and Lucene lineage](#1-purpose-and-lucene-lineage)
2. [Package layout](#2-package-layout)
3. [Knobs and the reproduce line](#3-knobs-and-the-reproduce-line)
4. [Layers](#4-layers)
5. [Writing a test](#5-writing-a-test)
6. [Persistence tests](#6-persistence-tests)
7. [Model and duels](#7-model-and-duels)
8. [Conformance suites](#8-conformance-suites)
9. [Algorithm oracles](#9-algorithm-oracles)
10. [Datasets](#10-datasets)
11. [Concurrency and isolation](#11-concurrency-and-isolation)
12. [Cypher and Bolt batteries](#12-cypher-and-bolt-batteries)
13. [Self-tests](#13-self-tests)
14. [Make targets](#14-make-targets)
15. [I/O seams](#15-io-seams)

## 1. Purpose and Lucene lineage

The framework follows the architecture of the Apache Lucene test framework, whose principle is that every
ordinary test is also a randomised test of the configuration, the storage and the failure paths beneath
it. Each principle has one mechanism here:

| Lucene principle | Mechanism | Package |
|---|---|---|
| One printed master seed; a seed per test, independent of order | `testfw.Main`, `testfw.Begin` | `internal/testfw` |
| A copy-paste reproduce line on every failure | printed when a test that called `testfw.Begin` fails | `internal/testfw` |
| Intensity scaled by layer; gates for known defects and huge tests | `testfw.AtLeast`, `testfw.Rarely`, `testfw.AwaitsFix`, `testfw.RequireMonster` | `internal/testfw` |
| Leaked threads, open files and temporary files fail the test | goroutine checks, `testfw.Env.RequireClosed`, `testfw.Env.TempDir` | `internal/testfw` |
| Random writer configuration | `engcfg.New`, `engcfg.Drawer.Paged` | `internal/testfw/engcfg` |
| Biased random values | `randgen.String`, `randgen.PropertyValue`, `randgen.Workload` | `internal/testfw/randgen` |
| A directory that forgets unsynced data at a crash | `simdisk.Disk.CrashHost`, `simdisk.Disk.CrashProcess` | `internal/testfw/simdisk` |
| Random I/O errors, a full disk, open-handle tracking | `faultfs.Controller` | `internal/testfw/faultfs` |
| Named test points inside protocols | `tpoint.Install` | `internal/testfw/tpoint` |
| The index is checked whenever a test closes it | the epilogue of `storetest.Open`, `storecheck.Check` | `internal/testfw/storetest`, `internal/storecheck` |
| A naive model duels the real implementation | `model.Driver`, `model.AssertEqual` | `internal/testfw/model` |
| One base test class per interface | the suites of section 8 | `internal/testfw/conform` |
| The same work serial and on many threads | `stress.SameAsSerial` | `internal/testfw/stress` |
| An optimised execution equals the naive one | the plan duel and the algorithm duels | `internal/testfw/battery/cyphereq`, `internal/testfw/oracle` |
| The framework tests itself with faulty tests | `TestDetectors` | `internal/testfw/selftest` |

## 2. Package layout

* `internal/testfw`: the core. It imports the standard library, goleak and `internal/testlayers` only.
* `internal/testfw/<name>`: one mechanism each, as the table above lists, plus `internal/testfw/cyphergen`
  (random Cypher and its reference evaluator), `internal/testfw/oracle`, `internal/testfw/golden` and
  `internal/testfw/datasets`.
* `internal/testfw/conform/<name>`: the conformance suites.
* `internal/testfw/battery/<component>`: tests of one component, in a package of their own.
* `internal/testfw/algo/<family>`: tests of one family of graph algorithms.

**Dependency rule.** Packages are split by what they import. A test inside a low-level package can use the
core and `internal/testfw/randgen`; it cannot import `internal/testfw/engcfg` or
`internal/testfw/storetest`, which import the store and the Cypher engine, because Go rejects the import
cycle. Such a test goes into an external test package (`package x_test`) or into a battery. Batteries have
their own packages for a second reason: their cost is budgeted apart from the subject's.

## 3. Knobs and the reproduce line

| Variable | Default | Effect |
|---|---|---|
| `GOGRAPH_TEST_SEED` | random, printed | hexadecimal `MASTER`, from which every test derives its seed, or `MASTER:SUB`, which gives every test the seed `SUB` |
| `GOGRAPH_TEST_MULTIPLIER` | 1 short, 2 soak, 4 nightly | scales `testfw.AtLeast` and `testfw.Rarely` |
| `GOGRAPH_TEST_ITERS` | 1 | iterations of `testfw.Iterate`, each with its own seed |
| `GOGRAPH_TEST_PIN` | empty | `key=value,…` fixes engine choices; the keys are in the package documentation of `internal/testfw/engcfg` |
| `GOGRAPH_TEST_MAXFAILURES` | 0, no limit | after that many failures the remaining tests of the process skip |
| `GOGRAPH_TEST_LEAVE_TEMP` | off | `1` keeps the temporary directories of passing tests |
| `GOGRAPH_TEST_VERBOSE` | off | `1` enables `testfw.Env.Logf` |
| `GOGRAPH_TEST_AWAITSFIX` | off | `1` runs the tests gated by `testfw.AwaitsFix` |
| `GOGRAPH_TEST_MONSTER` | off | `1` runs the tests gated by `testfw.RequireMonster` |
| `GOGRAPH_TEST_DATASETS` | `offline` | what a missing dataset does, section 10 |
| `GOGRAPH_TEST_DATASET_CACHE` | the user cache directory | directory of the parsed-dataset cache |

An invalid value never falls back to the default: it ends the process with status 2, or, for
`GOGRAPH_TEST_PIN` and `GOGRAPH_TEST_DATASETS`, fails the test that reads it, and names the variable.

A test binary prints `gograph test seed=<HEX>` when it starts. A failing test prints two lines on standard
error:

```
REPRODUCE: GOGRAPH_TEST_SEED=<MASTER>:<TESTSEED> go test -count=1 -race -run '^TestX$/^sub$' <import path>
NOTE: env <go version> <platform> cpus=<n> gomaxprocs=<n> tmp=<dir> | <drawn choices>
```

Knobs that differ from their defaults, `SOAK_FULL` or `GOGRAPH_NIGHTLY`, `-race` and `-tags` appear on the
first line when they were in force. The NOTE line names the choices the test drew: the engine options, the
backend, the crash kind. To reproduce, run the first line. For a log with many failures use
`make testfw-reproduce`.

**A repetition is not a seed sweep.** `go test -count=N` runs the test N times in one process with **one**
master seed: it shows whether a fixed seed gives a stable result, and finds what the seed does not
determine, such as scheduling. To cover N seeds, run N processes with distinct `GOGRAPH_TEST_SEED` values:
`make testfw-beast` does that. Without the variable, pass `-count=1`, or `go test` may replay a cached
result.

## 4. Layers

A framework test belongs to a layer like any other test; [test-layers.md](test-layers.md) defines the
layers, their budgets and how a test selects one. The framework adds three things:

* `testfw.Layer` reports the active layer, and `testfw.AtLeast` scales with it;
* `testfw.RequireMonster` gates tests that need resources beyond every layer;
* a test of a known open defect starts with `testfw.AwaitsFix` and the number of its task. It keeps its
  assertions and runs with `GOGRAPH_TEST_AWAITSFIX`.

Two build tags compile checks into production code for tests. `gograph_invariants` makes misuse of a kernel
cursor panic, and a Cypher statement fail when an operator emits rows of another width than its plan; `gograph_testpoint` lets a test act at the named test points. `make test-fw-invariants` and
`make test-fw-testpoint` run the packages that need them.

## 5. Writing a test

Every test package declares `TestMain`; every test and subtest that draws random values begins with
`testfw.Begin`:

```go
func TestMain(m *testing.M) { testfw.Main(m) }

func TestSomething(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 100) {
		s := randgen.String(r, randgen.ASCII, 64)
		// …
	}
}
```

* **Randomness comes from the Env only.** `testfw.Env.Rand` belongs to the test goroutine. Before starting a
  goroutine, call `testfw.Env.Fork` and give it the result. No global random source, no clock.
* **Counts scale.** Use `testfw.AtLeast` for the number of iterations, `testfw.Rarely` for costly branches and
  `testfw.Iterate` for a body worth repeating with fresh seeds.
* **Files** go into `testfw.Env.TempDir`, which is kept when the test fails. `testfw.Env.CloseAfter` and
  `testfw.Env.RequireClosed` track what must be closed.
* **Process settings** go through `testfw.Env.SetGOMAXPROCS`, `testfw.Env.SetMemoryLimit` and
  `testfw.Env.SetGCPercent`, which restore them.
* **Parallel tests** call `testfw.Env.Parallel` instead of the method of the test. It disables the goroutine
  check of that test; `testfw.Main` still checks the package.
* **Record drawn choices** that explain a failure with `testfw.Env.AddNote`.
* **No vacuous test.** Count what was compared and fail when a case was never exercised. Prove that the test
  can fail: run it against a deliberately broken copy of the code with `go test -overlay`.

Generators: `randgen.Int64`, `randgen.Float64`, `randgen.String`, `randgen.Bytes`, `randgen.Temporal` and
`randgen.Point` prefer boundary values; `randgen.Graph` draws a labelled property graph; `randgen.Workload`
draws transactions and labels the operations that must fail. `cyphergen.Gen` draws Cypher statements and
`cyphergen.GenInvalid` statements with one defect. `oracle.Generate` draws graphs for algorithms.

## 6. Persistence tests

`storetest.Open` returns a paged store whose environment comes from the seed:

```go
env := testfw.Begin(t)
s := storetest.Open[string, int64](t, env, storetest.WithModel())
if err := storetest.Driver(s).Run(ctx, randgen.Workload(env.Rand(), randgen.WorkloadSpec{Txs: 50})); err != nil {
	t.Fatal(err)
}
if err := s.Close(ctx); err != nil {
	t.Fatal(err)
}
```

* **Backends.** `storetest.BackendSim`, the crash-simulating memory disk, with probability 3/4;
  `storetest.BackendOS`, the operating system, with 1/4. `storetest.WithBackend` states a requirement,
  `GOGRAPH_TEST_PIN` with `fs=sim` or `fs=os` fixes the draw.
* **Engine options** come from `internal/testfw/engcfg`, which draws only options that must not change a
  result. `storetest.WithSuppress` excludes a choice the test cannot support, `storetest.WithTune` adjusts
  the options at every open.
* **Faults.** `storetest.WithFaults` sets random error rates and a disk quota (`faultfs.Config`).
  `storetest.Store.Faults` returns the controller: `faultfs.Controller.FailOn` for one chosen operation,
  `faultfs.Controller.LieOnSync` for an fsync that reports success and does nothing.
* **Crashes.** `storetest.Store.Crash` simulates a kill (`storetest.CrashProcess`) or a power loss
  (`storetest.CrashHost`, `storetest.CrashHostTorn`; memory disk only); `storetest.Store.Reopen` recovers.
  What a power loss may leave beyond the loss of all unsynced data is a `simdisk.Outcome`: an unsynced name
  that is there, changes of names in any order across directories, an older content of a sector, a part of an
  fsync in flight, and more. The seed draws them; `simdisk.Disk.SetOutcome` switches one off or on. All are on
  but `simdisk.OutcomeStaleBlocks`, which the storage format excludes (§14.8, A3). The package documentation
  names the file systems that have each. A rig that stops a process in an fsync tells the disk with
  `simdisk.Disk.SyncBegun`.
* **Test points.** Under `gograph_testpoint`, `tpoint.Install` runs actions at the names listed in the
  documentation of `internal/testfw/tpoint`: `tpoint.Yield`, `tpoint.FailAt`, `tpoint.Barrier`,
  `tpoint.Record`.

**The epilogue** runs when the test ends. A store left open fails the test with the stack of its open. After
a failure the image of the memory disk is written to files and kept. After a success the store is crashed
(none, kill or power loss, drawn; `storetest.WithEpilogueCrash` fixes it), recovered, compared with the
model when there is one, closed, and checked offline.

`storecheck.Check` is the offline check. `storecheck.LevelChecksum` verifies file headers, page checksums and
log frames; `storecheck.LevelStructure` adds every structure on its own (space maps, B+trees, undo, records);
`storecheck.LevelCrossRef` compares the structures with each other (adjacency, indexes, constraints, counts,
versions). Close a store cleanly before checking it.

## 7. Model and duels

`model.New` returns a labelled property graph held in maps. Every commit is an immutable version, read with
`model.Graph.At`.

* `model.Driver` applies a `randgen.Workload` to the store and to the model in lockstep and fails at the first
  operation whose outcome differs, by error class.
* `model.AssertEqual` compares a store snapshot with a model version through every read surface: scans, point
  reads, adjacency in both directions, counts and index seeks.
* `model.NewRegen` regenerates expected values from a seed, for stores too large for a model.

The Cypher equivalent of the model is `cyphergen.Evaluate`, a naive evaluator of a subset of openCypher.

## 8. Conformance suites

A suite checks one contract on any implementation. The package that owns the implementation calls it from its
own `conform_test.go`, so `go test` on that package proves its conformance.

| Suite | Contract | Entry points |
|---|---|---|
| `internal/testfw/conform/graphconf` | the interfaces of package `graph` | `graphconf.RunGraph`, `graphconf.RunGraphV2`, `graphconf.RunView` |
| `internal/testfw/conform/indexconf` | the in-memory indexes, counts and statistics | `indexconf.RunHash`, `indexconf.RunBTree`, `indexconf.RunBSI`, `indexconf.RunLabel`, `indexconf.RunCounts`, `indexconf.RunCountStore`, `indexconf.RunStats` |
| `internal/testfw/conform/btreeconf` | the B+trees of the paged store | `btreeconf.Run` |
| `internal/testfw/conform/cacheconf` | the page cache | `cacheconf.Run` |
| `internal/testfw/conform/walconf` | the write-ahead log over a filesystem | `walconf.Run` |
| `internal/testfw/conform/fsconf` | the two filesystem seams | `fsconf.RunPageFS`, `fsconf.RunWALFS` |
| `internal/testfw/conform/kernelconf` | the storage kernel's cursors | `kernelconf.Run` |
| `internal/testfw/conform/sourceconf` | `search.AdjacencySource` | `sourceconf.Run`, `sourceconf.Asserting` |
| `internal/testfw/conform/ioconf` | the import and export formats | `ioconf.Run` |

**To add an implementation:**

1. Create `conform_test.go` in its package, as an external test package. Name the test with `Conformance` in
   it: `make test-fw` selects these tests by that word.
2. Begin with `testfw.Begin` and call the suite with a factory that builds the implementation, and with the
   capabilities it claims.
3. When the implementation is unexported, export it to the tests in an `export_test.go`, as `store/wal` does
   with `wal.OSWALFSForTest`.
4. Add the package to `TESTFW_CONFORM_PKGS` in the `Makefile`; `TestTestfwPackageLists` fails until you do.

## 9. Algorithm oracles

Each family of algorithms has a package under `internal/testfw/algo`:

| Package | Algorithms |
|---|---|
| `internal/testfw/algo/traversal` | breadth-first and depth-first search, topological sort, strong and weak components, transitive closure |
| `internal/testfw/algo/sssp` | Dijkstra, Bellman–Ford, A\*, bidirectional Dijkstra, Floyd–Warshall, Johnson |
| `internal/testfw/algo/kshortest` | Yen, loopless k shortest paths |
| `internal/testfw/algo/distcentral` | closeness, harmonic centrality, diameter |
| `internal/testfw/algo/betweenness` | Brandes, unweighted and weighted |
| `internal/testfw/algo/spectral` | PageRank, personalised PageRank, eigenvector and Katz centrality |
| `internal/testfw/algo/structure` | k-core, triangles, biconnected components |
| `internal/testfw/algo/community` | Leiden, label propagation |
| `internal/testfw/algo/mst` | Prim, Kruskal |
| `internal/testfw/algo/euler` | Hierholzer, directed and undirected |
| `internal/testfw/algo/matching` | Hopcroft–Karp, Hungarian |
| `internal/testfw/algo/flow` | Dinic, Edmonds–Karp, push–relabel, minimum-cost flow, Stoer–Wagner |
| `internal/testfw/algo/cypherpaths` | the path operators of Cypher |

**Kinds of judgement.** A battery combines five:

* **reference**: a different algorithm or a brute force that reads the drawn arcs, never the CSR under test
  (`oracle.BellmanFord`, `oracle.MinCut`);
* **certificate**: proves an answer right without recomputing it (`oracle.CheckSSSP`, `oracle.CheckMatching`).
  Use one where several answers are right;
* **metamorphic**: a transformed input with a known effect on the answer (`oracle.Graph.Relabel`,
  `oracle.Graph.Union`);
* **duel**: the variants of one algorithm against each other (`oracle.Duel`, `oracle.DuelParallel`,
  `oracle.DuelStore`);
* **golden**: networkx, scipy or LDBC Graphalytics results.

`oracle.Generate` draws the input from a domain, a class of graphs with one property that breaks algorithms:
self-loops, parallel arcs, ghost ids, ties, negative cycles. `oracle.Errors` checks the error contract, and
`oracle.CheckPolls` that a cancelled run stops as early as documented.

**Two readings of a graph.** Undirected references read one drawn arc as one edge; production runs on the
symmetric projection of the same graph. Never pass `oracle.Graph.Symmetric` to an undirected reference: it
counts every edge twice.

**Tolerances are derived, not chosen.** Drawn weights are dyadic rationals, so sums are exact and distances
compare with `==`. Where rounding or an iteration makes a difference unavoidable, the bound comes from a
theorem the helper cites, for example `oracle.PageRankStepBound` and `oracle.HarmonicTol`.

**Goldens.** `internal/testfw/golden/testdata` holds results computed offline by networkx, scipy and numpy at
the versions `golden.NetworkXVersion`, `golden.SciPyVersion` and `golden.NumPyVersion`. Tests read them and
never run Python. After changing the manifest, a generator of `internal/testfw/oracle` or the script,
regenerate them in a virtual environment that holds those versions:

```bash
make testfw-goldens TESTFW_PYTHON=<venv>/bin/python
```

`TestGoldenCorpusDrift` fails when a generator no longer reproduces a stored graph. networkx and GoGraph
differ in conventions, which the script `internal/testfw/golden/gen/nx_goldens.py` aligns and lists in its
header. Those that matter most: networkx overwrites parallel arcs, so shortest paths collapse them to the
minimum weight and flows to the summed capacity; closeness and harmonic centrality are incoming there and
outgoing here; undirected betweenness must be multiplied by `golden.UndirectedFactor`; Euler trails ignore
nodes without an arc.

## 10. Datasets

`datasets.Catalogue` lists the datasets, each with its layer. A test calls `datasets.Require`, which skips it
outside that layer, then `datasets.CSR`, `datasets.Arcs` or `datasets.BuildStore`. `datasets.Subsample` draws
a part of a large graph, grown by breadth-first search, small enough for an exact oracle.

| Source | Datasets | Origin |
|---|---|---|
| `datasets.SourceGraphalytics` | `example-directed`, `example-undirected`, `kgs`, `dota-league`, `cit-Patents` | download, with reference outputs |
| `datasets.SourceSNAP` | `cit-HepPh`, `web-Google`, `soc-LiveJournal1` | download |
| `datasets.SourceCSRFix`, `datasets.SourceRMAT`, `datasets.SourceDIMACS9`, `datasets.SourceSNB`, `datasets.SourceLDBC` | synthetic graphs | generated, one fixed seed |
| `datasets.SourcePortalBase` | `portalbase-tiny`, `portalbase-full` | public contracts data |

`GOGRAPH_TEST_DATASETS` decides what a dataset that is not on disk does: `offline` skips the test, `fetch`
downloads it, `require` fails the test. Use `require` in a run that must prove coverage. Downloads stay in
`GOGRAPH_GRAPHALYTICS_DIR` and `GOGRAPH_SNAP_DIR`; their parsed form is cached in
`GOGRAPH_TEST_DATASET_CACHE`.

Runs on benchmark datasets in the soak and nightly layers:

| Test | Datasets | Judged by |
|---|---|---|
| `TestDatasetTraversal` | `kgs`, `cit-HepPh`, `web-Google`, `cit-Patents`, `soc-LiveJournal1`, synthetic | Graphalytics references, certificates |
| `TestDatasetSSSP` | `kgs`, synthetic | Graphalytics reference, certificate |
| `TestDatasetStore` | subsample of `kgs` in a paged store | duel with the CSR entry points |
| `TestDatasetPageRank` | as `TestDatasetTraversal` | Graphalytics reference, residual |
| `TestDatasetBetweenness` | subsample of `web-Google` | serial against parallel |
| `TestDatasetTriangles` | `kgs` | Graphalytics reference |
| `TestDatasetTrianglesParallel` | subsample of `kgs` | serial against parallel |
| `TestDatasetCDLP` | `kgs`, `dota-league` | Graphalytics references |
| `TestDatasetSpanningTree` | subsample of `dimacs9-24k` | certificate |
| `TestDatasetTrail` | generated Eulerian graphs | certificate |
| `TestDatasetSNB` | subsample of `snb-default` | enumeration of trails |

Several packages load the whole of `kgs`, and `soc-LiveJournal1` alone needs a heap of about 8 GiB: run the
soak and nightly targets with `TESTFW_P=1` on a host with little memory.

## 11. Concurrency and isolation

`stress.Run` drives workers at the levels of `stress.Levels`: 1 and 8 goroutines in the short layer, 64 more
in soak, 256 and 1024 in nightly. It reports the first error, a panic, a stall and a deadlock with every
stack. It judges no result: compare the end state with a serial model. `stress.SameAsSerial` requires that
work done on many goroutines equals the same seeded work done serially.

`internal/testfw/battery/isolation` records random concurrent histories (reads, writes, start and commit
instants) and classifies them with `anomaly.Check` at `anomaly.SnapshotIsolation`. **Write skew is reported as
permitted, not as a failure**: GoGraph guarantees snapshot isolation, under which two transactions may each
read what the other writes and both commit when they write different items. UNIQUE values are the exception.
[isolation-design.md](isolation-design.md) states the contract.

`TestEnginesHistory` in the same package records histories through Cypher: explicit, managed and autocommit
transactions of two engines and of Bolt sessions over one store. Cypher shows no commit instants, so the
order of the versions comes from the content: every write appends a value of its own to a list. The test
requires that nothing is lost, applied twice or read in part, that a session sees its own commits, and that no
cycle exists that snapshot isolation forbids. `TestEnginesHistoryDetector` lets reads go around the snapshot of
their transaction and requires a report.

## 12. Cypher and Bolt batteries

| Battery | Checks |
|---|---|
| `internal/testfw/battery/cypherdiff` | random statements against the reference evaluator, rows and stored state |
| `internal/testfw/battery/cyphereq` | the same statement under different planner options gives the same result |
| `internal/testfw/battery/cypherduel` | statements that nest freely against a second evaluator without a parser, at eight combinations of store, options and call, and many at once ([test-battery.md](test-battery.md#second-evaluator-internaltestfwbatterycypherduel)) |
| `internal/testfw/battery/cyphertck` | the scenarios of the openCypher TCK that expect rows, under rewrites that keep their result: every rewrite in the soak layer, a sample in the short one |
| `internal/testfw/battery/onerule` | every place that decides equality or order of two values gives one answer |
| `internal/testfw/battery/cypherfuncs` | every function and aggregator, value order, `db.*` procedures, EXPLAIN |
| `internal/testfw/battery/cypherfront` | parser, printer, semantic analysis and plan translation on untrusted text |
| `internal/testfw/battery/boltwire` | PackStream, message framing and the server state table against the Bolt specification |
| `internal/testfw/battery/boltserver` | random sessions, limits, authentication and shutdown of a running server |

They complement the openCypher TCK, which stays the authority on Cypher semantics. Where openCypher leaves an
outcome open, `cyphergen.Evaluate` returns `cyphergen.ErrUnsupported` and the battery skips the statement and
counts it. `make testfw-neo4jdiff` compares GoGraph with a running Neo4j server; `TestNeo4jDifferential` runs
the same campaign in the nightly layer.

The other batteries cover storage and the graph surfaces: `internal/testfw/battery/crash`,
`internal/testfw/battery/ioerr`, `internal/testfw/battery/lifecycle`, `internal/testfw/battery/txn`,
`internal/testfw/battery/index`, `internal/testfw/battery/records`, `internal/testfw/battery/pagerecord`,
`internal/testfw/battery/projection`, `internal/testfw/battery/memory`, `internal/testfw/battery/metrics`,
`internal/testfw/battery/concurrency`, `internal/testfw/battery/lpg` and `internal/testfw/battery/io`.

### Content under faults

`internal/testfw/battery/content` compares the whole content of a store, written through Cypher by concurrent
writers beside schema changes, with an exact model. Every check also reads by an index and by a scan, the
relationships from both ends, and counts by counters and by rows; a closed store must pass `storecheck` at
level 3.

| Test | What happens to the store |
|---|---|
| `TestPowerLoss` | kills, power failures, torn sectors and failed fsyncs on the simulated disk, some of them inside the recovery; backups made during the load are opened and compared |
| `TestNoRoom` | the data files have no room for a time while the log has; transactions larger than the page cache, and deadlines. The store must not stop, and must commit again by itself |
| `TestLargerThanCache` | a store many times larger than its page cache, long readers, a small undo space, reopens |
| `TestContentDetectors` | an fsync of the log that lies, a refused page write that reports success and a dropped page write must each be reported |

The short layer takes about 10 seconds. The soak layer took 42 minutes on a busy host, with outages of up to three
minutes: pass `-timeout`. Its files need up to 400 MB in `TMPDIR`; the simulated disk is in memory.

```bash
go test -tags=soak -count=1 -timeout=90m -v ./internal/testfw/battery/content
```

A seed fixes what the writers draw and which fault strikes, not the order in which goroutines meet: repeat a
failure with `make testfw-beast` and `GOGRAPH_TEST_SEED`.

### Endurance

`internal/testfw/battery/endurance` runs mixed load on a persistent store with fsync on: writers and readers
through Cypher and `store/txn`, UNIQUE and property indexes, long values, write conflicts, cancelled contexts
and long read transactions, over a working set of fixed size. The store is closed and opened again, and its
process killed with SIGKILL, many times. After each open the whole content is compared with the one that the
acknowledged operations give, each writer reads its item back after every operation, and `storecheck` checks the closed files at level 3. Samples of memory,
goroutines, files, undo, store and WAL size go to a CSV file; the run fails when one of them grows after the
warm-up.

It takes a few seconds in the short layer and two minutes in the soak layer. For hours:

```bash
GOGRAPH_ENDURANCE=4h GOGRAPH_ENDURANCE_MIX=write GOGRAPH_ENDURANCE_DIR=/data/endurance \
  go test -count=1 -timeout=6h -v -run '^TestEndurance$' ./internal/testfw/battery/endurance
```

The mixes are `write`, `read`, `smallcache` and `balanced`; without one the seed draws it. The directory must
be empty or absent. It keeps the store, `samples.csv`, `lives.log` and `verdict.txt`.
`GOGRAPH_ENDURANCE_MAXWRITE` limits what the run may write, in GiB: the writers slow down to spread it over the
duration, and the run ends when it is reached. Without it a run with small caches writes hundreds of GB.
It counts the writes of the test itself; the disk sees 14 to 19% more, so set it about 20% below the real limit.
`TestChecksDetectDefects` injects a lost write, a torn write, a snapshot that stays open and leaks of
goroutines, files and memory, and requires each to be reported.

## 13. Self-tests

A detector that never fires looks like a system without defects. `TestDetectors` runs each detector of the
framework on a healthy inner test, which it must accept, and on a deliberately faulty one, which it must
reject with its own message: the reproduce line, both leak checks, the store checker at every level, a
lying fsync, a dropped write, a read outside the snapshot, a changed golden generator and others. A new
detector gets a row in `internal/testfw/selftest`.

## 14. Make targets

| Target | Runs |
|---|---|
| `make test-fw` | the framework, its batteries and oracles, and every conformance suite |
| `make test-fw-soak`, `make test-fw-nightly` | the same in the deeper layers |
| `make test-fw-invariants` | the `gograph_invariants` build; a stage of `make ci` |
| `make test-fw-testpoint` | the `gograph_testpoint` build; part of `make ci-soak` and `make ci-nightly` |
| `make testfw-beast` | one selection of tests in N processes with fresh seeds |
| `make testfw-reproduce` | every REPRODUCE line of a log |
| `make testfw-goldens` | the golden generation |
| `make testfw-neo4jdiff` | the differential campaign against Neo4j |
| `make testfw-clean-kept` | removes kept directories older than 24 hours from `TMPDIR` |

`make test-short` runs the same tests as part of the whole module, with one printed seed.

The `test-fw` targets, except `make test-fw-invariants`, need `TESTFW_RAM`, a directory on a mounted RAM volume
for graph data; without it they fail and print how to mount one. They write a log whose last line is the
exit status to `TESTFW_LOG_DIR`, and run `TESTFW_P` test binaries at once.

```bash
make test-fw TESTFW_RAM=/Volumes/GGRam/fw
make testfw-beast PKG=./store/kernel RUN=TestConformance N=50 TESTFW_RAM=/Volumes/GGRam/beast
make testfw-reproduce LOG=<file>
```

With `GOGRAPH_TEST_SEED` set, `make testfw-beast` repeats that seed instead of drawing new ones. It fails when
the pattern selects no test.

## 15. I/O seams

A fault or a simulated crash reaches only the I/O that passes through a seam. The paged store has two:
`pagefile.FS` for data files and `paged.WALFS` for the log, both set in `paged.Options`. The remaining
file access of the module:

| Call site | Routed | Reason |
|---|---|---|
| `store/bulk` (staging, spill and run files) | yes, `bulk.BuildOptions.FS` | creating a store runs a bulk build, so its crashes and full disks must be reachable |
| `graph/lpg/paged/indexsort.go` (sort runs of an index build) | yes, through the data filesystem | an index build on a populated store spills there. A data filesystem without `pagefile.DirFS` falls back to the operating system |
| `store/csrfile` | yes, `csrfile.WriteToFileWith` and `csrfile.OpenWith` | the mapped reader is memory, not a seam |
| `graph/io/internal/storeio/builder.go` (import spool) | no | a transient file; `TestBuildStoreSpool` makes its creation fail with a read-only parent directory |
| `store/wal` and `store/pagefile` calls of package `os` | they are the default implementations of the seams | not used when a test supplies its own |
| `graph/lpg/paged/nosync.go` (in-memory mode) | no | not durable by contract |
| `store/snapshot` | only its writer | legacy format, read by the migration alone |

`TestNoBypass` proves the routing: a full store lifecycle on the memory disk, index spill included, creates
nothing on the operating system.
