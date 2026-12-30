# Test layers

GoGraph organises its test corpus into three layers ordered by runtime
budget. Every test belongs to exactly one layer; deeper layers are
strict supersets of the shallower ones.

| Layer | Budget | Selector | Default? |
|---|---|---|---|
| `short` | < 60 s per package soft, 240 s hard (**reported on `make ci`**, never blocking — see below) | none (default) | yes — the default local run |
| `soak` | minutes | `-tags=soak` or `SOAK_FULL=1` | no |
| `nightly` | hours | `-tags=soak,nightly` or `GOGRAPH_NIGHTLY=1` | no |

The mapping is monotonic: the `soak` layer always includes the `short`
layer; the `nightly` layer always includes both `short` and `soak`.
There is no way to run a deeper layer alone, by design — a regression
in the short layer must surface before the longer suites are even
considered.

The randomised test framework (`internal/testfw`), its seeds and its make targets are described in
[test-framework.md](test-framework.md).

### The `drivercompat` suite

One suite sits outside those three layers because it is not a duration
tier but a *capability* gate: the standing driver-compatibility suite
(`bolt/server/driver_compat_test.go`, task #2191). It drives the official
`neo4j-go-driver` against the in-process Bolt server and asserts 37
checks, reporting a pass/fail/degraded tally and **ratcheting** the
passing count — a check that regresses from pass to fail breaks the
build, exactly as the TCK execution baseline does for query results.

Run it explicitly:

```bash
go test -tags=drivercompat -run TestDriverCompatibility -v ./bolt/server/
```

It is tag-gated rather than layered because it stands up a server and a
real driver connection per check. It is excluded from the default run so
`make ci` keeps its short-layer budget; the current floor and the reason
each remaining check fails are recorded in the file's own header, which
is the authoritative list.

### Invariant build (`gograph_invariants`)

`-tags=gograph_invariants` compiles the `store/kernel` cursor state machine
(`store/kernel/invariants.go`): accessors of unpositioned, exhausted or closed
cursors and a second `Close` panic with `kernel: <Cursor>.<Method> in state
<State>`, closed cursors are not recycled, and bytes lent by `RelCursor.Weight`
and `PropertyCursor.Text` are overwritten with 0xA5 when the cursor moves.
It also compiles a check that every operator of a Cypher plan emits rows of as many
columns as the planner counted for it (`internal/widthseam`): one column too many or too
few puts the variables of the next clause on the wrong values. A row that differs ends
the statement with `exec: invariant: …`.
Default builds are unaffected. `make test-fw-invariants`, the last stage of `make ci`,
runs the packages of the Makefile's `TESTFW_INVARIANTS_PKGS` under the tag.

### The short-layer budget, and what reports it (rmp #2566, #2577, #2599, #3935)

The per-package cost budget is **reported on the routine gate and fails nothing**:
`test-short` pipes its output through `scripts/pkg_time_budget.sh`, so every
`make ci` reads it. A package above `SOFT_BUDGET` (60 s) is listed; one above
`HARD_BUDGET` (240 s) is listed again with its ceiling, and a regression becomes an
`rmp` task. The script still fails (exit 2) when it reads no timing at all. Until
2026-12-23 a package above `HARD_BUDGET` failed the run (rmp #3935); passages below
that say the gate fired, or that a ceiling was breached, describe runs of that time.

The script echoes the `go test` output through **verbatim** and reads the plain
`ok<TAB>pkg<TAB>0.330s` summary lines, so **what you see on `make test-short` is
unchanged**. It deliberately does not use `-json` on that path: `-json` implies
`-v` and would bury the routine run in per-test noise to obtain the identical
per-package numbers.

| Target | What it is |
|---|---|
| `make test-short` | the short layer **and** the budget check — one run, both outcomes |
| `make test-short-timings` | an alias for `test-short`, kept as the named entry point for ad-hoc exploration (`SOFT_BUDGET=30 make test-short-timings`) |
| `make test-timing` | a different gate entirely: the serial wall-clock phase (rmp #2517), not this |

`test-short-timings` is now an alias because its own copy of the command had
**drifted**: it omitted `GOGRAPH_PARALLEL_SUITE`, making it the one target that
ran the whole parallel suite with the quiet-machine gates *asserting* — exactly
the contention rmp #2517 removed everywhere else. Delegation makes that class of
drift impossible.

#### Measured cost, 2026-08-25

Whole suite, `GOGRAPH_PARALLEL_SUITE=1 go test -race -count=1 -timeout=30m ./...`,
darwin/arm64, 10 cores, **load average 2.33 before / 5.11 after**, 11 m 39 s wall,
exit 0: **124 packages, 2586.6 s summed**, eleven over the 60 s soft budget, two
over the 240 s hard ceiling.

**The budget is only meaningful with the pass named, and the difference is a
factor of 2.62.** When this was measured, `make ci` ran the suite **twice**:
`test-short` under `-race`, and `scripts/cover_gate.sh` under
`-coverpkg=./... -covermode=atomic` with **no** `-race`. The same tree, measured
the same day:

| Pass | Total | Packages over 60 s |
|---|---|---|
| `-race` (`test-short`) | 2586.6 s | **11** |
| coverage, no `-race` (`cover-gate`) | 988.7 s | **1** |

So every figure in this section is **under `-race`**, which is the stricter of the
two and the one the budget gates.

**Since 2026-09-15 the gate runs the suite ONCE.** `cover-gate` is no longer a
member of `make ci` (see [The `ci` gate: order, and why](#the-ci-gate-order-and-why)),
so the second, differently-instrumented whole-suite pass no longer happens
automatically. The table above is kept because it is the evidence that the budget
figures in this section are `-race` figures, and it stays the reference point if
`make cover-gate` is run deliberately.

#### The known exceptions

Every package over the soft budget is listed, with its measured cost and the
reason. The reason is the same for all of them and it is measured, not asserted:
**the race detector**, whose per-package amplification is what puts them over.
Under coverage instrumentation no package exceeded 60 s except the deterministic
simulator package, removed in rmp #3723. The
unmarked rows are the 2026-08-25 in-suite run; the marked rows are later
measurements explained under the table. Rows that name `examples/` are
dated measurements: that tree was removed from the module in `678ffd0e`.

| Package | `-race` | no `-race` | Amplification |
|---|---|---|---|
| `cypher` § | 1,486.9 s → **981.3 s** | 95.7 s (2026-12-17, not re-measured) | — |
| `cypher/exec` ‡‡ | 177.8 s → **18.1 s** | 3.0 s → **1.3 s** | 58.4× → **13.6×** |
| `bench/audit352` † | 180.6 s | 50.1 s | 3.6× |
| `examples/26_social_scale_bench` | 167.8 s | 20.5 s | 8.2× |
| `bench/csrorder` | 110.4 s | 30.2 s | 3.7× |
| `bench/cyclicjoin` | 96.9 s | 10.6 s | 9.1× |
| `bench/cypher_scale` | 89.2 s | 16.7 s | 5.4× |
| `examples/24_social_network_cli` | 86.5 s | 40.2 s | 2.2× |
| `search` | 71.4 s | 35.2 s | 2.0× |
| `cypher/tck` ¶ | 68.5 s → **121.9 s** | 7.9 s (not re-measured) | — |
| `store/recovery` | 66.3 s | 58.6 s | 1.1× |

Two packages exceed the 240 s hard ceiling — `cypher` and `bench/audit352` —
and each carries a named override below. `cypher/exec` was a
fourth breach and is **not** on that list: it was fixed rather than accommodated
(rmp #2672), and the reasoning is recorded under the table. `bench/audit352` is
the one whose breach is invisible in this table, because the figure shown for it
is standalone: its in-suite cost is recorded in the footnote. The other nine
**warn and pass**: they are over the soft budget, which is what a soft budget is
for.

¶ **`cypher/tck`: re-measured on 2026-12-21 (rmp #3707).** With one paged store
per scenario (rmp #3483) the package cost 216.2 s under `-race` at HEAD
`ca6177f4` (load 3.5→7.6), 82 % of it creating the per-scenario store (159.6 s of
the 194.7 s `TestTCKExecution`). The harness now creates one empty template
store per suite and opens a copy per scenario: **121.9 s** under `-race`, PASS,
3897/3897, `TestTCKExecution` 106.7 s, load 10.0 before / 7.6 after
(`go test -race -count=1 ./cypher/tck/...`, graph data on the RAM drive). Under
the 240 s hard ceiling, no override; warns against the 60 s soft budget.

§ **`cypher`: re-measured on 2026-12-17, standalone (rmp #3597).** Since every
test runs on the paged engine, the 2026-08-25 in-suite figures no longer describe
the package. Measured at HEAD `e4535f09` (Apple M4, 10 cores, go1.27.5): the test
binary prebuilt with `go test -race -c`, run alone with `GOGRAPH_PARALLEL_SUITE=1`,
`-test.count=1` and its graph data on the RAM drive, so no compile ran inside the
window. Under `-race`: **1,486.9 s** wall, PASS, load average 3.19 before / 9.51
after (the binary's own parallel phase), max RSS 15.7 GB, peak memory footprint
51.6 GB. Without `-race`, same procedure: **95.7 s**, PASS, load average 1.96
before / 5.36 after. A second `-race` run of the same commit, 1,531.4 s and PASS,
recorded no load average and is cited only (see "The override rule"). These are
standalone figures and therefore **lower bounds** on the in-suite cost. The
package took 5,004 s under `-race` at `632263ff` and 3,201 s after the rmp #3597
test cuts; the rest of the fall came from engine fixes (the B+tree per-word
atomic copy loops, the store-close release of rmp #3620).

**Half the CPU time since 2026-12-25 (rmp #3623).** Tests that touch nothing
process-wide run in parallel, tests that read the heap or a build counter run in a
child process (`InOwnProcess`), and the fixtures are smaller. On three processors of
the same host, beside other work, the package took 8,013 s of CPU under `-race`
before and 4,068 s after, and 4,586 s and 1,900 s of wall time.
`GOMAXPROCS=3 make test-short PACKAGES=./cypher` reported 2,801.4 s
at a load average between 14 and 26, with one test failed on a time limit that has
been raised since. These figures are for three processors and follow the load of the
host.

**Re-measured on 2026-12-29 with every processor (rmp #3623).** Tests added after the cut
above were serial again: at `16485365` the serial tests took 1,580 s, five of them 647 s.
The long ones are parallel now, those that read a counter, the allocations or the
descriptors of the process in a child process. A test that crosses several lists takes
a random part of the product in the short layer and all of it in the soak layer.
Fixtures of thousands of nodes are written in one transaction, not in three for each
node, and stores that a test opened are closed before it opens the next. Same procedure as on
2026-12-17, beside other work on the host: **963.0 s**, PASS, load average 4.38 8.25 9.36
before and 8.31 11.41 10.63 after; then, with the last changes, **981.3 s**, 4.11 5.50 7.55 before and
10.65 12.58 10.50 after, with one test failed after 0.03 s on contradictory options of
its store, corrected since. Max RSS 20.5 GB and 20.1 GB: the race detector keeps shadow
memory for every address the heap has used.

† `bench/audit352` did not exist on 2026-08-25 and its two figures were measured
**standalone**, not in-suite, on 2026-08-29 on the rmp #2645 tree (the commit this
footnote ships in) — same host, load average 1.94 before / 3.29 after (`-race`) and
2.93 / 3.20 (no `-race`). They replace the 174.4 s / 50.0 s measured earlier the
same day at commit `d7116485`: rmp #2645 added `schemawalk_hoist_test.go` and
`schemawalk_ab_test.go` to the package, which cost **+6.2 s under `-race`** and left
the no-`-race` column unmoved. A
standalone figure is a **lower bound** on the in-suite one, because it carries none
of the co-tenancy the parallel suite adds, so it is marked rather than silently
mixed with the rest of the column.

**The in-suite cost, measured at last (rmp #2670).** That lower bound was for a
while the only figure the package had, and the ceiling was inferred from it. It
was an inference, not a measurement: runs 1–3 below are the first in-suite
observations `bench/audit352` has ever had, all on 2026-08-29, all `make ci` on
the same tree, and they put the package at **1.76×** the standalone figure —
comfortably over the 240 s global ceiling it had never been tested against. Run 4
is the post-fix verification and is marked separately.

| Run | In-suite `-race` | Load average before | Load average after |
|---|---|---|---|
| 1 (12:06 → 12:16) | 321.5 s | 3.51 12.74 11.71 | 5.58 11.15 13.78 |
| 2 (12:46 → 12:56) | **328.7 s** | 1.34 2.00 5.05 | 4.92 10.24 11.21 |
| 3 (13:28 → 13:39) | 318.1 s | 2.40 2.32 4.38 | 4.45 9.08 9.69 |
| 4 (14:29 → 14:40) ‡ | 328.3 s | 2.19 8.54 9.79 | 4.13 9.96 12.55 |

Each run is bracketed by `uptime` before and after, so the load the figure was
taken under is auditable rather than asserted. The spread is **3.3 %** — narrow
for a mid-sized package, and narrower than `cypher`'s 16 % — and the worst,
328.7 s, is what the override rule below reads. Note that the run with the
**quietest** start (run 2, 1.34) produced the **worst** figure, which is why the
rule takes the worst observation rather than the one measured on the quietest
host: co-tenancy inside the suite, not ambient load, dominates here.

‡ Run 4 is the **verification** run, taken after the override landed: the package
came in at 328.3 s and the gate passed it. Its one-minute load at start was 2.19
but its five-minute load was 8.54 — the host was still shedding the load of an
earlier, interrupted run — so it is recorded as a **contended** observation. It
does not move the ceiling: 328.3 s < 328.7 s, so the worst observed is unchanged
and the derivation below stands as it was. It is kept because a fourth
independent figure landing within **0.4 s** of the worst of the first three is
worth having on the record: it is what makes the 3.3 % spread look like a
property of the package rather than an accident of three runs.

The package is the purpose-built exercise harness for the rmp #352 bottleneck
audit. Its **profiling sweeps are soak-gated** (`//go:build soak || nightly`) in
`sortprofile_soak_test.go` (rmp #2652), `gctax_soak_test.go` and
`relprops_soak_test.go` (rmp #2667); the 180.6 s above is what remains in the short
layer once they are gated. Ungated it measured **399.77 s**, over the hard ceiling,
and the four tests moved under #2667 accounted for 225.0 s of that:
`TestGCTax_ResidentGraph` 138.37 s, `TestRelationshipPropsPlans` 82.75 s,
`TestRelPropertyMaterialisationCount` 3.69 s and `TestSubqueryShapeRowCounts`
0.21 s. The last three share one fixture and had to move together: `buildRelGraph`
caches into a package-level variable, so ~82.5 s of that total is the fixture and
whichever consumer ran first paid it. None of the four asserts anything about the
quantity it measures. `TestScaling_SubqueryComplexity` (33.40 s) was
**deliberately left in the short layer**: it asserts that every subquery shape
ships exactly one row per outer row at every graph size, which is a check that can
catch a cardinality regression, and this document's own rule is that coverage is
not traded for a cost target. rmp #2618 kept that check and moved only the timing:
the row-count assertion runs in the short layer as `TestScaling_SubqueryRowCounts`
(one run per cell, 0.38 s), and the timed complexity fit, which is logged and never
asserted, is `TestScaling_SubqueryComplexity` in the soak layer. Most of the old
cost was the fixture: it was written through one Cypher `MATCH … CREATE` per
relationship, Θ(n²), and is now written through the lpg API.

‡‡ **`cypher/exec`: the 58.4× was ONE test, and it is now fixed (rmp #2672).**
The arrow figures above are before → after that task; the whole note below
replaces an earlier one that read the 58× as a property of the package and
guessed at "heavily shared mutable state under concurrent access". The guess was
directionally right about the mechanism and wrong about the scale and the
location, so it is corrected here rather than quietly amended.

The concentration was total. Measured standalone at HEAD `a136fcd0`, quiet host,
whole package, 580 top-level tests, 0 skips, all passing, per-test times from
`-v`: **177.621 s** under `-race` (1583 s of CPU at 889 %) against **1.334 s**
without it (2.16 s of CPU at 124 %). Of that 177.7 s summed `-race` cost,
**`TestIndexBuffer_ConcurrentStress` alone was 173.57 s — 97.7 %** — against
0.080 s for the same test without `-race`, an amplification of **2170×**. Every
other test in the package amplified 1× to 21×, which is ordinary for
ThreadSanitizer. So the true package amplification was 133× on wall and ~733× on
CPU, not 58.4×: the 3.0 s denominator in the table above is a *coverage-
instrumented* figure, which inflates it.

**What caused it.** That test started 100 writers plus **1000 reader
goroutines**, each spinning on `label.Index.Count`, which takes `i.mu.RLock()` on
one shared `sync.RWMutex` (`graph/index/label/index.go:206`). The cost is
ThreadSanitizer's per-sync-object happens-before bookkeeping: each acquire must
be ordered against every other goroutine participating in that object, so the
cost grows superlinearly in the number of distinct goroutines sharing it. Two
control arms, run under `-race` on a quiet host against a replica built outside
the repo, isolate it from the two obvious alternative explanations:

| Arm | Shape | Cost |
|---|---|---|
| A | 1000 readers, **shared** index | 82.22 s |
| B | 1000 readers, spinning but touching nothing | **0.00 s** |
| F | 1000 readers, each on its **own** `label.Index` | **0.24 s** |
| D / I / H / C / G | 10 / 25 / 50 / 100 / 200 readers, shared | 0.12 / 4.43 / 9.98 / 34.24 / 112.55 s |

Arm B rules out CPU starvation from spinning; arm F rules out the sheer volume
of instrumented work, since the identical reader work on private indexes is
**343×** cheaper. The sweep is superlinear: 10 → 200 readers is 20× the
goroutines for 938× the cost (~N^2.3). Those sweep arms are single observations
each, so the exponent is a characterisation rather than a precise measurement.

**It also explains the instability.** The same test, `-count=3` back to back on a
quiet host, measured **49.35 s, 76.59 s and 174.32 s — a 253 % spread**. A
package that is 97.7 % one test with a 253 % intrinsic spread cannot have a
stable in-suite figure, which is why its seven recorded in-suite observations
range from 154.8 s to 252.3 s. The swing was the test, not the host and not
co-tenancy.

**The fix relocates the cost; it removes no coverage.** The short-layer test
keeps its 100 writers and drops to the measured **50 readers** (the 9.98 s point
above, still oversubscribing all 10 cores 5×), and the 1024-goroutine level that
CLAUDE.md's EXTREME/MASSIVE Concurrent Ready mandate publishes (1, 8, 64, 256,
1024) moves to a soak-gated variant — see "The 1024-reader soak variant" below.
Trimming alone was rejected because dropping a published measurement level would
trade a mandate for a cost target; soak-gating the whole test was rejected
because it would leave the short layer with no concurrent index stress at all.

Detection power was not traded away, and this was verified against the shipped
test rather than argued. With the synchronisation it defends deliberately
removed — `i.mu.RLock()`/`RUnlock()` deleted from `label.Index.Count` — the
50-reader test reported **10 `WARNING: DATA RACE`** findings and failed (exit 1);
with the mutation reverted it passed clean. The race detector needs only two
conflicting accesses, so 1000 readers bought no detection power that 50 does not
have.

**Result, same host, quiet, `uptime` bracketed:** standalone `-race` **177.621 s
→ 18.092 s** (−89.8 %; CPU 1583 s → 132 s), with the dominant test at
173.57 s → 13.99 s and all 580 tests still passing.

#### The real-disk exception: `internal/largerthanram`

`internal/largerthanram` (sprint 382 task 3486, decisions D28 and D29) is the one
suite whose graph data must **not** be on the RAM drive. It proves that the paged
engine serves a store at least sixteen times its page cache while the process's
memory stays within the store's budget plus a fixed overhead. A store on the RAM
drive occupies the RAM the test must exceed, so the result would prove nothing.
Its data therefore lives on the real disk `/Volumes/BKUP`.

* **Layer:** soak. `TestLargerThanRAM` calls `testlayers.RequireSoak`, so the
  short layer skips it.
* **Data:** a 34 000-paper citation graph loaded through `store/txn`: about
  630 MiB of data files (about 19.5 times the 32 MiB serving cache), plus up to
  15 MiB of WAL, under `t.TempDir()`. The test removes it when it ends.
* **Invocation:** `TMPDIR` and `GOTMPDIR` of the test process both point to a
  real-disk directory, while the build artefacts stay on `/Volumes/BKUP` as
  usual. Run at most 8 workers (`GOMAXPROCS=8`) and one package at a time (`-p 1`):

  ```sh
  D=/Volumes/BKUP/<run>/data; mkdir -p "$D"
  SOAK_FULL=1 GOMAXPROCS=8 go test -p 1 -count=1 -timeout 15m \
    -exec "env TMPDIR=$D GOTMPDIR=$D" ./internal/largerthanram/...
  ```

* **Memory bound:** the test samples the process footprint every 10 ms (Darwin
  `ri_phys_footprint` through `proc_pid_rusage`; Linux `VmRSS`). It asserts the
  peak against budget plus overhead only in a build without `-race`, because the
  race detector's shadow memory lies outside the budget.
* **Linux cgroup run:** `cgroup_linux_test.go` runs a reader child process in a
  cgroup v2 child of `$GOGRAPH_LTR_CGROUP`, which must be a delegated directory
  whose `cgroup.subtree_control` enables `memory`. The child runs under
  `memory.max` = budget + overhead, with `memory.swap.max` = 0 and `GOMEMLIMIT`
  set to the budget's Go-heap share. Without that variable, or on another
  platform, the run is an environment-precondition skip, and the hard limit is
  unverified on that host.

#### The 1024-reader soak variant

`cypher/exec/index_stress_soak_test.go` (`//go:build soak || nightly`,
rmp #2672) runs `TestIndexBuffer_MassiveConcurrentStress` — the same driver and
the same assertion as the short-layer test — at **1024 readers**, so the
published EXTREME-concurrency level is still exercised. It joins the soak-gating
precedent set by `bench/audit352`'s `sortprofile_soak_test.go` (#2652),
`gctax_soak_test.go` and `relprops_soak_test.go` (#2667).

Measured cost, this host, `-tags=soak -race`, load average 2,29 5,22 5,66 before
/ 9,98 7,45 6,50 after: **157.28 s**, passing. It is *highly* variable for the
reason the arms above establish — an earlier attempt begun at a 1-minute load of
5,76 had not finished after **600 s** and was abandoned — so treat 157 s as a
quiet-host figure and not a ceiling. `SOAK_TIMEOUT` is 4 h, so it has ample room.
Both layers share one driver function, `runIndexBufferConcurrentStress`, declared
in the untagged file, so the two variants cannot drift apart in shape; only the
reader count differs. The two counts are **not** in the same file: the short-layer
`shortLayerStressReaders` is in `index_stress_test.go`, and the 1024 level's
`massiveConcurrencyStressReaders` is in `index_stress_soak_test.go`, because a
constant used only from a `soak || nightly` file is `unused` in the default build
and `golangci-lint` rejects it. The two files cross-reference each other so
neither count can be changed in ignorance of the other.

The driver reads the index **before** testing its stop channel, so every reader is
guaranteed at least one `Count`, and it rejects a reader count of zero or less.
Without that ordering a reader losing the race to `close(stop)` would perform no
reads at all and the test would still pass — the concurrent read pressure would be
absent while the gate stayed green.

#### `cypher/exec` gets NO per-package override, deliberately

`HARD_BUDGET` stays **240 s** and `PKG_HARD_BUDGET_OVERRIDES` gains **no fourth
entry**. Recorded here so it is not re-derived: the override rule would have read
the worst in-suite observation, 252.3 s, and produced 252.3 × 1.25 = 315.4 →
**360 s**. It was rejected on three measured grounds.

* It would have been a different *kind* of accommodation from the existing
  entries. `cypher` and `bench/audit352` are genuinely heavy
  packages doing real work; `cypher/exec` costs **1.334 s** without `-race`. Its
  budget problem was not size, it was one constant in one test.
* It would not even have bought reliability. A 360 s ceiling sits above a single
  test that varied 49.35–174.32 s on its own, with the upper tail unmeasured, so
  the gate would still have gone red intermittently.
* It would have blinded the gate. At 360 s the package's other 579 tests, which
  together cost ~4 s under `-race`, could have grown by two orders of magnitude
  unnoticed.

After the fix the package needs no accommodation: it lands at 18.1 s standalone,
comfortably inside the global 240 s ceiling. Its post-fix in-suite figure is
recorded as run 8 in the observation table above.

#### `cypher/exec` in-suite observations

The four figures the breach was filed on, and the three quiet-host `make ci` runs
taken under rmp #2672 to establish whether it was genuine at rest, in the same
run-table form #2670 used for `bench/audit352`. All on this host; runs 5–7 are on
HEAD `a136fcd0` with the tree clean and nothing else running; run 8 is the
post-fix verification.

| Run | In-suite `-race` | Load average before | Load average after |
|---|---|---|---|
| 1 | 223.5 s | not recorded | not recorded |
| 2 | 240.6 s | not recorded | not recorded |
| 3 | 224.0 s | not recorded | not recorded |
| 4 | **252.3 s** | 5-minute load 8.54 (contended) | not recorded |
| 5 (17:14 → 17:28) | 194.1 s | 1,75 1,72 1,80 | 4,28 8,57 9,68 |
| 6 (17:36 → 17:50) | 211.1 s | 1,20 2,83 6,13 | 4,89 8,16 10,85 |
| 7 (17:56 → 18:09) | 154.8 s | 2,48 3,70 7,63 | 4,73 7,37 9,97 |
| 8 (post-fix, 19:31 → 19:44) | **12.4 s** | 2,17 3,52 4,87 | 7,13 7,49 7,90 |
| 9 (post-fix, 19:51 → 20:04) † | **15.1 s** | 2,43 3,84 5,93 | 4,41 6,35 7,61 |

† Run 9 is the verification run for the fix: `make ci` exit 0, read from inside
the log, with no `FAIL` and no `--- FAIL:` line anywhere in it, and `test-timing`,
`lint` and `cover-gate` all reached and green (`cover_gate: OK (aggregate 88.4 %)`).
Run 8 is the run before it, which reached `test-short` green — hence its usable
figure — but stopped at `lint`. Both post-fix figures are single observations, and
they are reported as such: a drop from 154.8–252.3 s to 12.4–15.1 s is roughly an
order of magnitude, far outside any noise floor measured here, so it needs no
statistics to be believed.

Runs 5–7 did **not** breach the 240 s ceiling: worst 211.1 s, 12.0 % under it,
with a 36.4 % spread across the three. So the 2-of-4 breach was not reproducible
at rest, and it was not co-tenancy relief either — `bench/audit352` was fully
present alongside them at 309.6 / 314.7 / 294.6 s. What the runs did establish is
that the figure is unstable, and the note above identifies why.

**Reconciling the 177.8 s row.** This document recorded `cypher/exec` in-suite at
177.8 s on 2026-08-25, which is *below* four of the seven observations, so the
override rule as written would have read a figure beneath the observed cost. The
asymmetry resolves in an unexpected way: 177.8 s (in-suite, 2026-08-25) and
**177.621 s** (standalone at HEAD, measured under #2672) coincide almost exactly.
The usual reasoning that a standalone figure is a lower bound on the in-suite one
is therefore **weak for this package**, because its cost was one test that
saturates ~9 of 10 cores by itself: such a test is barely slowed by co-tenancy,
and its own 253 % run-to-run spread swamps whatever co-tenancy adds. The 177.8 s
row was not wrong; it was one draw from a very wide distribution.

#### The premise that did not reproduce

rmp #2585 was filed against a 2026-08-20 run reporting **16 packages over budget
and a 4699 s total**. Re-measured at HEAD, the suite totals **2586.6 s** — 55 % of
that — with **11** packages over. Individual packages diverge far more than the
whole: `cypher/exec` was cited at 295.0 s against 177.8 s here, and
`bench/cyclicjoin` at 306.3 s against 96.9 s.

Those figures carry **no recorded load average**, and a suite total 1.82× a
load-qualified measurement of the same tree is evidence about the machine rather
than about the code. They are therefore cited but **excluded** from the
worst-observed rule below. A measurement without its conditions cannot set a
threshold.

#### Why `cypher` and `bench/cypher_ldbc` cost more (rmp #3941)

Standalone `-race` runs, one after the other with no other test or build running,
on 2026-12-24 (file uploads overlapped the first two minutes of the first run,
`bench/cypher_ldbc` at `e4535f09`): darwin/arm64, 10 cores, `GOGRAPH_PARALLEL_SUITE=1`, data on the RAM
drive, exit 0 in all. From the second run on, the load average before a run is
what the run before it left.

| Package | Commit | Wall | Load average before | Load average after |
|---|---|---|---|---|
| `cypher` | `e4535f09` | 1,391.3 s | 2.76 3.14 3.66 | 7.27 7.88 5.72 |
| `cypher` | `e8d3e1ed` | 1,888.1 s | 7.27 7.88 5.72 | 8.29 8.33 6.20 |
| `cypher` | `e8d3e1ed`, without the 177 tests added since `e4535f09` | 1,400.2 s | 8.29 8.33 6.20 | 7.51 7.80 6.25 |
| `bench/cypher_ldbc` | `823230fa`, the engine before the paged one | 17.6 s | 3.41 3.50 4.91 | 2.93 3.39 4.84 |
| | | 17.5 s | 3.70 3.38 3.99 | 3.21 3.29 3.94 |
| `bench/cypher_ldbc` | `e4535f09` | 343.2 s | 4.32 6.70 7.17 | 3.01 4.21 5.80 |
| | | 342.6 s | 2.93 3.39 4.84 | 3.64 3.47 4.37 |
| `bench/cypher_ldbc` | `e8d3e1ed` | 344.6 s | 3.01 4.21 5.80 | 3.41 3.50 4.91 |
| | | 344.7 s | 3.64 3.47 4.37 | 3.70 3.38 3.99 |

* **`cypher`: the added tests are the whole increase.** They cost 488 s of the
  497 s; without them the package takes 0.6 % more than before, which one run of
  each cannot tell from noise. Two small engine costs measured on their own,
  planning an uncached statement and opening a store, are rmp #3963 and #3964.
* **`bench/cypher_ldbc`: the paged engine is the cause, not a later change.** The
  package has the same tests at both later commits and takes 0.5 % more. Its time
  is the building of its graphs, one implicit transaction per `AddNode`,
  `SetNodeLabel` and `SetNodeProperty` call. A CPU profile of the `-race` run gives
  33 % to system calls, 27 % to parking and waking threads and 29 % to the race
  detector.

`bench/cypher_ldbc` is therefore listed above the 240 s ceiling in every run. It has
no override: the report fails nothing. Neither do these figures change the ceiling
of `cypher`, which is derived as stated below.

#### The override rule

`PKG_HARD_BUDGET_OVERRIDES` entries are **one stated rule, not a number fitted
per package**: the **worst** in-suite figure ever recorded for that package in
this document × 1.25, rounded up to the whole minute.

| Package | Worst in-suite | × 1.25 | Ceiling |
|---|---|---|---|
| `cypher` § | 981.3 s | 1,226.6 s | **1,260 s** |
| `bench/audit352` | 328.7 s | 410.9 s | **420 s** |

There is deliberately **no `cypher/exec` entry**, though it breached the ceiling
in 2 of its first 4 in-suite runs. The rule would have produced 360 s; it was
rejected and the package was fixed instead. The full reasoning is under
"`cypher/exec` gets NO per-package override, deliberately" above — the short
version is that the package costs 1.334 s without `-race`, so an override would
have raised the ceiling for 579 cheap tests in order to accommodate one
expensive one.

**Worst-observed, not last-measured.** A ceiling fitted to whichever run
happened to be measured would report a false breach on a busier day; the rule reads the worst
recorded figure, and the × 1.25 margin still trips on a genuine 25 % cost
regression.

§ **The `cypher` entry is derived from a STANDALONE figure, explicitly (rmp
#3597).** The rule reads in-suite figures, and none exists for the package on the
paged engine: obtaining one requires a complete `make ci` run. The entry
therefore applies the rule to the worse of the two load-qualified standalone
measurements of 2026-12-29, 981.3 s × 1.25 = 1,226.6 s → **1,260 s**, and a
standalone figure is a lower bound on the in-suite one. The figures before that
day describe a package whose tests cost twice as much (rmp #3623), and do not count:
from 2026-12-17 the entry was 1,860 s, from 1,486.9 s. The first in-suite
`make ci` measurement replaces this figure under the rule, exactly as the
`bench/audit352` entry was corrected when its in-suite figures arrived.

The rule reads a figure taken with every processor of the reference host. The runs on
three processors, up to 2,801.4 s, and one on eight, 1,085.8 s, are cited only.

Before 2026-12-17 the `cypher` entry was 420 s, from 321.7 s. That figure was
**re-derived when its second observation arrived**, which is what the
single-observation caveat was for. Two in-suite runs on 2026-08-25,
both with load recorded, gave **276.4 s and 321.7 s** — a **16 %** swing, against
**0.3 %** for the largest package of that run across the same pair. Mid-sized
packages vary far more run to run than the biggest do, because their co-tenancy
changes with scheduling order. That is also why the global 240 s ceiling, not a
per-package one, is the right instrument for everything below these two.

`bench/audit352` was added under rmp #2670 and is the one entry here that
corrects **no regression**. The package had no entry, so it was gated by the
global 240 s ceiling — a ceiling nothing had ever measured it against, because its
only figures were standalone. When `make ci` was finally run to completion on this
tree the gate fired three times out of three, at 321.5 s, 328.7 s and 318.1 s;
the three observations and their load averages are tabulated in the footnote
above. The rule reads the worst, 328.7 s × 1.25 = 410.9 → **420 s**, which leaves
**27.8 %** headroom over it. The entry is named rather than absorbed into a raised
global ceiling for the reason the `Makefile` comment gives: an accommodation has
to stay visible per package, or it silently starts covering the next package to
drift over.

Two things about this entry are worth keeping in view. First, it coincided with
`cypher`'s former 420 s by arithmetic, not by kinship; neither ceiling ever
constrained the other, and `cypher`'s was 1,860 s from 2026-12-17 and is 1,260 s since 2026-12-29. Second, the package is a *purpose-built audit
harness*, so a cost regression in it is a regression in an instrument rather than
in the module; the right response to it drifting again is to gate more sweeps to
the soak layer, as #2652 and #2667 already did, not to raise this number.

Keys match as a **suffix** of the import path, not as a substring. This matters:
substring matching would have let `/cypher` also cover `cypher/tck`, `cypher/ir`
and `bench/cypher_scale`, handing an unrelated package a ceiling nobody measured
for it. `internal/scriptgate` asserts every key still names an existing package
directory, because a stale suffix left behind after a rename is not inert — it
starts covering whatever package later ends with it.

#### `cypher` short-layer cuts (rmp #3152, #2992)

Measured standalone under `-race` on 2026-11-26 (M4, 10 cores, RAM drive, load
average 5-8 from a concurrent run), with `go test -c -race` and
`-test.v=test2json`: the package took **317.0 s** wall and 713 s user CPU before
these cuts. The four largest short-layer costs were cut. Each of the three whose
assertions guard behaviour was checked with a production mutation applied through
`-overlay`: the short layer still fails 3/3 after the cut, as it did before.

| Test | Before | Change |
|---|---|---|
| `TestJoinReorderStats_AcceptanceScale` | 44.9 s | **soak layer** (`testlayers.RequireSoak`). Every assertion is also made at 20 000 :A by `TestJoinReorderStats_FilteredComponentDrives`, and the statistics are exact, so no code path depends on the 1 000 000 scale; only the literal #2766 scale is deferred. |
| `TestRelTypeResidentMemory` | 22.0 s | **soak layer**: a measurement whose output is a logged heap delta; it asserts only that the workload ran. |
| `TestUnwindBoundKey_StageWalkAgreesWithTheCounter` | 16.9 s | the `{N=2000, B=200000}` cell runs in the **soak layer** only (`testlayers.RequireSoak` per cell). The short layer covers B up to 10N with `{400, 4000}`; the B = 100N cell guards only a cost-gate change above B = 10N, so the layers together still cover it. |
| `TestRelTypeColumnSize` | 9.3 s | one size (25 000) instead of two: the assertion is an exact byte equality independent of n. |

The four together measured **92.8 s → 3.8 s** wall and **105 s → 3 s** CPU
(medians of 3 alternating runs).

#### `examples/` and `bench/` short-layer cuts (rmp #2618, #2992)

Historical record: `examples/` no longer exists (removed in `678ffd0e`); the
`examples/` rows below are the measurements of 2026-11-26.

Measured on 2026-11-26 (M4, 10 cores, RAM drive, shared host): each package's
`go test -race -c` binary run standalone, `GOGRAPH_PARALLEL_SUITE=1`, medians of 3
alternating before/after runs. Every reduced size or window was checked with a
mutation applied through `-overlay`; the short layer fails on it after the cut as
it did before. The moved tests run under
`-tags=soak`.

| Package | Wall | CPU | Change |
|---|---|---|---|
| `bench/csrorder` | 83.8 s → 3.4 s | 261 s → 11 s | The fixture guards build small fixtures with the benchmark fixtures' code: hub graphs of 8 192 arcs over 4 096 targets through `buildHubGraph`, Barabási–Albert n = 2 000, RMAT scale 11. The same guards on the benchmark-sized fixtures, and the `TestFixtureDegreeDistribution` report, are in `csrorder_soak_test.go`. |
| `bench/audit352` | 150.9 s → 99.7 s | 189 s → 138 s | `buildRelGraphN` writes through the lpg API instead of one Θ(n) Cypher `MATCH … CREATE` per relationship (result sets verified identical). The scaling fit and the logged row-count drains of the 120 000-node fixture (`TestScaling_SubqueryComplexity`, `TestProjectionShapeRowCounts`, `TestExpandShapeRowCounts`, `TestPaginationRowCounts`) are soak; `TestScaling_SubqueryRowCounts` and `TestHeadlineShapesRunOnSmallGraph` keep their assertions in the short layer. |
| `bench/contention` | 62.0 s → 40.9 s | 166 s → 88 s | `TestObserveTopSitesAreStable` (reproducibility of a measurement) is soak; `TestObserveAttributesModuleSites` keeps its non-vacuity check (one observation). |
| `examples/26_social_scale_bench` | 56.8 s → 24.5 s | 61 s → 27 s | `TestCyclicJoinExercise` runs at rings of 400 and 1 200 users; `TestCyclicJoinExerciseAtExampleScales` (soak) at 4 000 and 12 000. One shared run serves four tests that each drove an identical run. |
| `examples/24_social_network_cli` | 26.6 s → 13.7 s | 34 s → 13 s | The plandiff tests share two runs instead of three, at one timed run per scenario arm (`plandiffConfig.timingRuns`); the subcommand still times three. |
| `examples/20_concurrent_reads` | 13.3 s → 8.2 s | 56 s → 30 s | One shared default run serves `TestRun`, `TestDeterministic` and the 8-worker arm of `TestConcurrencyInvariant`. |
| `bench/cypher_ldbc` | 26.4 s → 19.0 s (345 s on the paged engine, rmp #3941) | 33 s → 23 s | `TestLabelIntersectBenchAgree` builds its 300 000-node fixture once for both engine arms. |

The seven together: **419.8 s → 209.4 s** wall and **800 s → 329 s** CPU (the `bench/contention` after-figure is the median of 3 later runs).

#### Second pass, and the examples leave the per-push gate (rmp #2618, #3172)

Historical record: the 38 packages named here were removed with `examples/`
(`678ffd0e`), and the `test-examples` target and the `./examples/...` filter of
`test-short` were removed from the Makefile with them (rmp #3561).

**Packages that left the per-push gate.** All 38 packages under `./examples/`.
`test-short` (and therefore `make ci`) now tests every package except
`./examples/...`; `make test-examples` runs them with the same flags, the same
`GOGRAPH_PARALLEL_SUITE` and the same per-package budget, and is not a member of
`ci`. Why: the examples are exercise harnesses and usage simulators outside the
module (CLAUDE.md, "Examples"); on 2026-08-25 they were 398 s of the gate's 2 417 s
summed package time. No test was deleted and no build tag was added, so
`go test ./examples/...` and `make test-soak` still run them. `cover-gate` is
unaffected: `scripts/cover_gate.sh` runs its own `go test -coverpkg=./... ./...`,
not `test-short`. On 2026-11-26 `make test-examples` passed (38 packages `ok`);
`examples/37_mvcc_write_contention` was over the 60 s soft budget at 83.2 s.

**No `bench/` package left the gate.** Moving one out of `test-short` would not
change `cover-gate` (above), but each holds short-layer correctness checks of its
own (plan and fixture guards, row counts, allocation wins); the costs were cut in
place instead.

In-place cuts, measured as in the previous section (medians of 3 alternating
runs, other agents' in-flight files pinned to HEAD with `-overlay`):

| Package | Wall | CPU | Change |
|---|---|---|---|
| `bench/cypher_scale` | 44.0 s → 2.9 s | 48.4 s → 2.2 s | The 120 000-node benchmark graph is built on first use by a benchmark (`benchGraph`), no longer in `TestMain`; it is unchanged. `TestCypherScale_QueriesRun` runs on `seedGraph(6000)`, built by the same code; every query shape profiles to the same physical plan at both sizes. `TestCypherScale_QueriesRunAtBenchmarkSize` (soak) runs the same checks at 120 000. |
| `bench/cyclicjoin` | 40.2 s → 16.8 s | 39.8 s → 16.5 s | `TestCyclicJoin_FusedArmAllocatesLess` asserts engagement and the per-point allocation win on the full sweep, untimed. `TestCyclicJoin_FittedExponents` (exponents, wall-clock guard) requires a quiet machine: it skips in the parallel run and asserts in `make test-timing`, the soak layer and any single-package run. |
| `bench/csrorder` | 3.5 s → 3.3 s | 9.8 s → 9.7 s | `TestUnorderedArrays_AreActuallyUnordered` bounds every hub run's inversion and descent fractions (rmp #3172); cost unchanged. |

Left as they are, each for a stated reason:

* `bench/audit352` `TestMain` fixture (120 000 nodes, about 30 s under `-race`):
  short-layer tests (`TestResultCapAB_Preconditions`, `TestSweepPreconditions`,
  `TestSchemaWalkIsNotPerRow*` and others) assert plans and preconditions of the benchmarks on
  this exact graph, and those plans depend on its size (the parallel-scan
  threshold is 50 000 nodes). Benchmark fixtures stay unchanged.
* `bench/audit352` `TestResultCapAB_Preconditions` (24 s): about 4 s per arm is
  `cypher.NewEngineWithOptions` on the 120 000-node graph, under 0.15 s the query.
  Each of the six benchmark arms needs its own engine for the single-variable
  claim, so there is no test-side excess.
* `examples/37_mvcc_write_contention` (57 s wall, 178 s CPU standalone):
  `TestDurability` 21 s and `TestLadder` 17 s are correctness gates at the
  published concurrency levels, already sized by rmp #3159 and #3162. It leaves
  the per-push gate with the other examples.

#### Quiet-host re-measurement of the three reported breaches (rmp #3067)

The sprint-365, -367 and -371 closing runs reported `internal/sim`, `cypher` and
`bench/csrorder` over their hard ceilings **in-suite**, at load averages of 5-7.
Each was re-measured **standalone** on 2026-12-02 (M4, 10 cores, `-race`,
`-count=1`, graph data on the RAM drive, test binary prebuilt so no compile ran
inside the window). Load is the 1-minute average; the figure after a run is the
run's own load.

| Package | Wall | Ceiling | loadavg before / after | Tree |
|---|---:|---:|---|---|
| `internal/sim` | **510.9 s** | 780 s | 2.02 / 4.46 | `fc7763b9` + rmp #3064, #2578, #2598 test changes |
| `cypher` | **238 s** (235 s at 2.75) | 420 s | 1.78 / 7.14 | `fc7763b9` |
| `bench/csrorder` | **4 s** | 240 s | 6.77 / 6.95 | `fc7763b9` |

**No ceiling changes and no test moves.** Every package is under its ceiling
standalone: `bench/csrorder` structurally, since `ac8ec00d` moved its
benchmark-sized fixture guards to `csrorder_soak_test.go` (60x headroom, so the
load at its window cannot change the verdict); `cypher` by 43 %, after the
rmp #3152 cuts; `internal/sim` by 34 %, after the rmp #3165 cuts. `cypher` and
`bench/csrorder` ran with `GOGRAPH_PARALLEL_SUITE=1`, `internal/sim` without it.
The `internal/sim` window opened at 2.02, marginally above the 2.0 quiet-host
mark.

**What this does not establish.** A standalone figure is a lower bound on the
in-suite one. The reported breaches were in-suite at load 5-7, where
`internal/sim` measured 1636.9-1762.6 s, 3.2-3.4x its standalone cost; whether
the in-suite figures now clear their ceilings needs an in-suite `make ci` run,
which was not run here.

#### What rmp #2566 found, kept as the record

Until rmp #2566 this section claimed the budget was "enforced, not merely
documented". All three of its supporting claims were untrue at HEAD, and each was
verified individually: `make ci` did not invoke the gate; `HARD_BUDGET` defaulted
to `0`, which the script documents as *disabled*; and `PKG_HARD_BUDGET_OVERRIDES`
was set nowhere, so the `internal/sim` override attributed to "the `build + test +
race` job" existed no more than that job did — the only workflow is `release.yml`.

That paragraph is kept because it names the failure mode this section now exists
to prevent: **a ceiling nothing reads is decoration, and it reports success in
exactly the same way as a passing one.** `internal/scriptgate` holds the
regression tests, which fail on the tree described above.

When a package approaches the budget, split it or move its slow cases to the
`soak` layer rather than relaxing the threshold — unless moving it would cost
coverage the layer exists to provide. Then re-baseline
deliberately, with the measurement recorded here.

## How a test selects its layer

Two mechanisms are supported. Prefer the first whenever practical.

### 1. Compile-time build tag (preferred)

Place layer-specific tests in their own file with a build-tag header
on the first line:

```go
//go:build soak

package myfeature
```

```go
//go:build nightly

package myfeature
```

Tests in such files are not compiled when the tag is absent, so they
have **zero runtime cost** outside their layer. This is the canonical
mechanism; the existing `internal/stress/` package uses the same
pattern with the `stress` tag (which is part of the soak family — see
below).

### 2. Runtime gate via `testlayers` helpers

When splitting a test into its own file is impractical — for example,
when a single test function mixes short-layer assertions with optional
soak-only steps — call one of the helpers in `internal/testlayers`:

```go
import "github.com/FlavioCFOliveira/GoGraph/internal/testlayers"

func TestSomething(t *testing.T) {
    testlayers.RequireSoak(t)
    // ... soak-only body ...
}

func TestSomethingHeavier(t *testing.T) {
    testlayers.RequireNightly(t)
    // ... nightly-only body ...
}
```

`RequireSoak` and `RequireNightly` call `t.Skip` with a descriptive
message when the corresponding layer is inactive. Skipped tests are
near-instant; the cost is the `t.Skip` call itself.

## Build tags and environment variables

| Variable / tag | Effect |
|---|---|
| `-tags=soak` | activates the soak layer at compile time |
| `-tags=nightly` | activates the nightly layer at compile time. `testlayers.RequireSoak` admits its tests too, but a file with `//go:build soak` is **not** compiled: pass `-tags=soak,nightly` for both |
| `SOAK_FULL=1` | activates the soak layer at runtime via the helpers |
| `GOGRAPH_NIGHTLY=1` | activates the nightly layer at runtime via the helpers (and implies soak) |
| `GOGRAPH_PARALLEL_SUITE=1` | declares that packages are being tested **in parallel**, so `testlayers.RequireQuietMachine` skips wall-clock/throughput/CPU-time assertions. Set by `test-short` and `cover-gate`; deliberately NOT set by `test-timing`. Detected by PRESENCE, not value — an empty expansion still counts as set, so a Makefile slip cannot silently re-enable a timing gate under load (rmp #2517) |

`SOAK_FULL` is preserved verbatim from the pre-existing toolchain so
existing scripts and developer aliases continue to work.
`GOGRAPH_NIGHTLY` is new; it pairs with the new `nightly` build tag.

### Diagnostic tags — not layers

One further tag selects an *assertion* build rather than a test layer. It
does not admit or exclude tests by workload cost; it compiles extra run-time
checks into the library itself, and the tests that pin those checks are
tagged to match.

| Tag | Effect |
|---|---|
| `-tags=gograph_debug` | compiles the development-only assertions into the library |

One assertion is gated this way: the **integer-distance overflow assertion**
in `search/` (`overflow_assert_enabled.go` / `_disabled.go`), which panics
when a Bellman-Ford or Johnson relaxation wraps around.

Reach for `-tags=gograph_debug` when diagnosing a wrapped path distance.

The two mechanisms are independent: build tags gate compilation, env
vars gate runtime behaviour of helpers. A test guarded by
`//go:build soak` is invisible to `SOAK_FULL=1 go test ./...` because
the file is not compiled into the binary in the first place. Conversely,
a test guarded by `testlayers.RequireSoak(t)` compiles in every layer
and is admitted at runtime when either the `soak` tag is set or the
env var is set.

## Makefile targets

The three layers are wired into named `make` targets so the layering
discipline is enforced by tooling, not folklore.

| Target | Layer | Equivalent command |
|---|---|---|
| `make test-short` | short | `GOGRAPH_PARALLEL_SUITE=1 go test -race -count=1 -timeout=$(SHORT_TIMEOUT) <every package> \| bash scripts/pkg_time_budget.sh` |
| `make test-timing` | short (serial phase) | `go test -race -count=1 -p 1 -timeout=$(TIMING_TIMEOUT) -run '$(TIMING_RUN)' $(TIMING_PKGS)` |
| `make test-uninstrumented` | short (uninstrumented phase) | `go test -count=1 -p 1 -timeout=$(UNINSTR_TIMEOUT) $(UNINSTR_PKGS)` |
| `make test-fw-invariants` | short (invariant build) | `go test -race -count=1 -timeout=$(SHORT_TIMEOUT) -tags=gograph_invariants $(TESTFW_INVARIANTS_PKGS)` |
| `make test-soak` | soak | `go test -race -count=1 -timeout=$(SOAK_TIMEOUT) -tags=soak ./...` |
| `make test-nightly` | nightly | `go test -race -count=1 -timeout=$(NIGHTLY_TIMEOUT) -tags=soak,nightly,soakfull ./...` |

`test-timing` is not a fourth layer. It is the **same** short layer re-run
serially for the subset of tests whose assertion is a duration, a rate, or a
ratio of them — the phase in which that measurement is valid. `make ci`,
`make ci-soak` and `make ci-nightly` all invoke it, so those assertions gate
every push. See [`RequireQuietMachine` and the `test-timing` phase](#requirequietmachine-and-the-test-timing-phase).
Set `TIMING_TMPDIR` to a directory on a real disk when `TMPDIR` is a RAM drive:
`TestWALWriteScalingGate` measures what group commit saves on `fsync`, which costs
nothing on a RAM drive.

`test-uninstrumented` is not a fourth layer either. It is the **same** short layer
re-run for the packages whose assertions are defeated by *either* instrumentation
the project applies — the race detector and coverage counters — so it applies
neither. Since 2026-09-15 it is also the only phase built **without** `-race`,
which makes it the only phase in which the repository's `//go:build !race` files
compile at all; its package list is chosen on that basis and the Makefile records
the measurement. `./cypher` alone takes about 3 minutes on a
quiet Apple M4 and has taken 7 on a busy one; the other seven packages take well
under a minute together.

### Why every layer passes an explicit `-timeout`

Go applies a default of **10 minutes per package** when no `-timeout` is given.
Every layer target therefore sets one explicitly, through an overridable
variable, so the timeout is a **backstop against a hung package** and never a
budget the suite is expected to approach.

| Variable | Default | Applied by |
|---|---|---|
| `SHORT_TIMEOUT` | `75m` | `test-short`, `test-short-timings`, `race` |
| `SOAK_TIMEOUT` | `4h` | `test-soak` |
| `NIGHTLY_TIMEOUT` | `12h` | `test-nightly` |
| `NIGHTLY_CI_TIMEOUT` | `4h` | `test-nightly-ci` |

All four are overridable on the command line, so a slower or faster host needs
no edit to the Makefile. `scripts/cover_gate.sh` carries its own hard-coded
`-timeout=20m` for the same reason; it was `make ci`'s *second* whole-suite pass
until 2026-09-15 and is now run deliberately, via `make cover-gate`.

**A `-timeout` is not a cost budget.** The per-package *cost* budget is a
separate concern with its own instrument, `scripts/pkg_time_budget.sh`, which
`test-short` pipes through on every run (60 s soft, 240 s hard, plus the two
measured overrides above). Raising a timeout must never be read as raising that
budget: a 75 m timeout catches a package that HUNG, the budget catches one that
merely grew.

#### The short layer: `SHORT_TIMEOUT` (rmp #2584)

`SHORT_TIMEOUT` defaults to **75m** (30m until 2026-12-17). Before it existed, `test-short` passed no
`-timeout` at all, so Go's 600 s default applied and two packages ran close
enough to it that ordinary machine load turned a green gate red.

Measured on the reference host (Apple M4, 10 cores, `darwin/arm64`, go1.26.6)
on **2026-08-20**:

| Observation | Result |
|---|---|
| Commit `147e28e4`, isolated worktree, `go test -race -count=1 ./...` | Whole suite green, exit 0 — but `ok internal/sim 545.794s`, i.e. only **~9% headroom** under the 600 s default, and `ok cypher 433.236s` |
| With the rmp #2488 work in the tree, two consecutive `make ci` runs | `FAIL internal/sim 600.705s` and `FAIL internal/sim 601.675s`, both `panic: test timed out after 10m0s` |
| Was it hung? | **No.** The second run was 3 s into `TestTypeCoverage_NonVacuous` when the alarm fired — cumulative budget exhaustion, not a deadlock |
| Run-to-run variance | `cypher`, which #2488 does not touch, measured **433.2 s / 589.5 s / 576.8 s** across three runs (**+33%**) |
| Parallel-package contention | `internal/sim` takes **487.6 s** in isolation against **545.8 s** inside `go test ./...`, which runs package binaries concurrently |

The variance alone (+33% on an untouched package) exceeds the headroom, so this
is a **headroom** problem, not an attribution problem: no amount of care in
apportioning the cost would make a 600 s ceiling survive it.

`make race` carries the same variable. It is not a gate — it is absent from
`CI_STAGES` — but it runs the same corpus under the same detector, so it has the
same exposure.

**Why 75m (rmp #3597, 2026-12-17).** The value was 30m: **3.05×** the slowest
package measured that actually completed (`cypher`, 589.5 s) and **1.5×** the
`-timeout=20m` that `scripts/cover_gate.sh` applies to its own instrumented run.
On the paged engine `cypher` took **1,486.9 s** under `-race`, standalone (§ under
"The known exceptions"), so 30m left it 1.21× of headroom and a lower bound at
that. 75m restored the same ratio — **3.03×** that figure — and is **3.6×**
`cypher`'s present cost ceiling of 1,260 s, so the per-package budget, not the timeout,
fires first on a package that merely grew. That margin is what makes a machine
under sustained competing load reach the same verdict as an idle one, while
still failing a genuinely hung package in bounded time. Check growth against
the measurements above: a package approaching 75m is a cost regression to
investigate, not a reason to raise the value.

#### The deferred layers: `SOAK_TIMEOUT`, `NIGHTLY_TIMEOUT`, `NIGHTLY_CI_TIMEOUT`

The soak layer cannot satisfy the 10-minute default at all.

Measured on an Apple M4 (10 cores, `darwin/arm64`, go1.26.5), in an isolated
worktree so machine contention could not be the explanation:

| Package | Under `-race`, `-tags=soak` | Verdict |
|---|---|---|
| `graph/io/csv` | **800.8 s — passes** | 1.33× the 10-minute default: could never finish inside it, on any machine |
| `cypher` | did not complete at **45 min** | slow, not hung — see below |
| `internal/shapegen` | did not complete at **45 min** | `TestStructured_Hypercube_Soak` still running at 40m19s |

**These packages are slow, not deadlocked.** The decisive check:
`cypher/TestDetachDelete_Hub1M_Soak` builds 1 000 000 nodes and 1 000 000 edges
and then issues one `DETACH DELETE`. With the race detector **off** it passes in
**724.2 s**; with it **on** it had not finished after 44m24s. The goroutine dumps
at timeout show the test bodies executing rather than blocked.

The defaults above are therefore chosen so that the timeout is **not the binding
constraint** — not to encode a known total runtime, because the long
packages have not been measured to completion under `-race`.

> **Open question, deliberately not decided here.** This layer is specified as
> "minutes-long workloads", yet two packages exceed 45 minutes under `-race`,
> which is nightly-class by that definition. Either those specific tests belong
> in the nightly layer, or the soak target should not use `-race`, or the layer
> definition should change. Moving a test between layers changes what each gate
> means, so it is recorded here rather than settled unilaterally.

Composite pipeline targets wrap these:

| Target | Purpose |
|---|---|
| `make ci` | The local gate: the seven cheap checks, then test-uninstrumented + test-timing + **test-short** + test-fw-invariants. See [The `ci` gate: order, and why](#the-ci-gate-order-and-why) |
| `make ci-resume` | `ci`, skipping only stages already green against **this exact tree** |
| `make ci-from STAGE=<stage>` | `ci` from `<stage>` onwards — an **unverified** shortcut |
| `make ci-stages` | Print the ordered stage list |
| `make ci-soak` | The cheap checks, then test-uninstrumented + test-timing + test-fw-testpoint (needs `TESTFW_RAM`) + **test-soak** + cover-gate |
| `make ci-nightly` | The same with **test-nightly** |
| `make cover-gate` | The coverage gate (aggregate ≥ 85 %, per-package ≥ 75 %) — run **deliberately**; not a member of `make ci` since 2026-09-15 |

## The `ci` gate: order, and why

`make ci` runs an **ordered** list of stages, stops at the first failure, and
prints each stage's wall clock. The order is the single definition in the
`Makefile`'s `CI_STAGES`, consumed by `ci`, `ci-resume` and `ci-from` alike, so
the three cannot drift apart. `make ci-stages` prints it.

| # | Stage | Measured cost | What it is |
|---|---|---|---|
| 1 | `shell-guard` | 0.4 s | asserts the recipe shell really carries `-e -u -o pipefail` (rmp #2672) |
| 2 | `tidy` | 0.5 s | `go mod tidy` |
| 3 | `fmt` | 7.0 s | `go fmt` + `goimports -w` |
| 4 | `vet` | 1.1 s | `go vet ./...` |
| 5 | `build` | 8.2 s | `go build ./...` |
| 6 | `vulncheck` | 2.7 s | `govulncheck` over the module (needs the network) |
| 7 | `lint` | 2.0 s warm / **252 s cold** | `golangci-lint run ./...` |
| 8 | `test-uninstrumented` | 50 s then; more than 3 min now (see above) | neither `-race` nor coverage — the only phase that compiles `//go:build !race` files |
| 9 | `test-timing` | ~100 s | the wall-clock gates, serial, on a quiet machine |
| 10 | `test-short` | ~25 min | `go test -race -count=1` over every package — the whole module suite, **once** |
| 11 | `test-fw-invariants` | not measured in `make ci` | the kernel cursor state machine, built with `-tags=gograph_invariants` — its only run |

Costs measured 2026-09-15 on the reference host (Apple M4, 10 cores, 32 GB,
`darwin/arm64`, go1.27.1, golangci-lint 2.13.2), each with the host's load
average recorded.

**Why the order is what it is.** Until v0.14.2 the list read
`shell-guard tidy fmt vet build vulncheck test-short test-timing
test-uninstrumented lint cover-gate`, followed by a knowledge-graph stage that has
since been removed, so `lint` ran **tenth** — after the ~25-minute race suite.
Publishing v0.14.2 paid for it: one `revive: context-as-argument` violation failed
the gate *after* the suite had run, and the two stages behind it never executed.
Everything that can conclude in seconds now concludes first; **~22 s of checks**
stand between `make ci` and the
first full-suite run.

`lint` is last of the cheap stages because it has the block's largest worst case:
2.0 s with a warm golangci-lint analysis cache, 252 s with an empty one. `fmt`
stays ahead of `vet`, `build` and `lint` because it **rewrites** sources and the
analysers must see the final text.

**The module suite runs exactly once.** `cover-gate` — which ran
`go test -coverpkg=./... -covermode=atomic ./...`, the whole corpus a second time
under different instrumentation — is no longer a member (user decision,
2026-09-15). Coverage is a quality metric, not a correctness gate. The `cover` and
`cover-gate` targets and `scripts/cover_gate.sh` are unchanged, thresholds
included; run `make cover-gate` when a coverage question is being asked.

**What left with it, and where it went.** That pass was the only phase of `ci`
built without `-race`, so it was the only one in which the `//go:build !race`
files compiled. Diffing `go test -list '.*'` against `go test -race -list '.*'`
across the seven packages carrying such a file measured **seven** tests present
only in the non-race build; six of them ran in no other stage. Two bound the
allocation a forged length prefix can provoke — security assertions — and three
pin the production form of the barrier guard. Their packages therefore joined
`UNINSTR_PKGS`, which took `test-uninstrumented` from 1 s to 50 s then. That
is a strengthening, not a like-for-like move: under `cover-gate` those allocation
assertions ran with coverage counters active, and coverage counters allocate on
their own account.

### Resuming after a correction

Each stage that passes is stamped with a **key** for the tree it passed against,
under `build/ci/`. `make ci-resume` skips a stage only when its stamp matches the
key **exactly**.

The key is a SHA-256 over the content of every file git does not ignore
(`git ls-files --cached --others --exclude-standard`, 4374 files here, 0.23–0.31 s
to compute), folded together with `go version` and `golangci-lint version`. The
invalidation rule is deliberately blunt:

> **Any change to any non-ignored file, or to either toolchain, invalidates every
> stamp.**

There is no per-stage reasoning about which files a stage "cares about", because
that is where a stamp comes to wrongly survive — and a stamp that wrongly survives
**silently skips a gate**, which is far worse than one that wrongly expires and
merely costs time. Every stage here reads Go sources, so no honest narrower rule
exists: edit a `.go` file and the race suite genuinely has to run again.

One stage is **never** stamped and always re-runs: `vulncheck`, because
<https://vuln.go.dev> can publish an advisory without any file changing. It costs
2.7 s.

A stage is stamped with the key as it stands when **that stage finishes**, not
when the gate started, because `tidy` and `fmt` rewrite the tree; stages that ran
before such a rewrite are correctly invalidated rather than silently trusted.

So what `ci-resume` buys is **not** "skip the suite after a code fix". It is the
case where the tree did not change: the network was down, the gate was
interrupted, the fix was outside the tree. For a fix that edits a file, everything
re-runs — and the **ordering** is what makes that cheap, because the failure now
happens in the first minutes instead of after the suite.

`make ci-from STAGE=<stage>` is the escape hatch for the case `ci-resume` cannot
certify: it skips every earlier stage on **your** assertion that they are
unaffected. The gate cannot verify that assertion, it says so in its output, and
it is never what `ci-resume` does.

`make clean` removes `build/`, and with it every stamp — deliberately: a stamp
surviving a clean would be a stamp wrongly surviving.

## What the soak layer asserts — and what it does not

**Running `-tags=soak` does not, on its own, certify no-growth or latency
stability.** The reliability instruments in `bench/soak/` fit a linear
regression over a measurement window, and the short layer's window is far too
small to hold one. This is a property of the layer's 60-second budget, not a
defect — but it must never again be read as evidence, because the 2026-08-10
certification did exactly that (rmp #2396): the layer reported `ok` while
neither slope check had evaluated anything.

| Instrument | Asserts in the short layer | Needs a longer window |
|---|---|---|
| `TestGCPause_Stable` | **max GC pause < 200 ms** — a ceiling needs no regression, so it asserts from a single sample | pause-slope regression |
| `TestNoGrowth_HeapFDGoroutine` | nothing; it exercises the workload and writes the CSV | heap / goroutine / fd slopes |
| `TestLatencyP99_Stable` | that round-trips succeeded at all (zero successes is an error) | p99-over-time slope |
| `TestBoltSoak_Smoke` (short layer; `TestBoltSoak_60s` is soak layer since rmp #3160), `TestBoltCypherMixed_Smoke`, `TestCypherRW_Analytics_Smoke` | success/failure counts, cap errors, goroutine deltas | — |

A slope check that cannot run **skips** rather than passing, so `go test -v`
shows `--- SKIP` and names the setting that would make it assert. Run the soak
layer with **`-v`**: without it `go test` prints only `ok` for the package, and
Go shows neither the skip nor its reason — so a non-verbose soak run still
cannot be read as evidence that anything was asserted. Skipping is
allowed *only* in the short layer at its default window: under `SOAK_FULL=1`,
`GOGRAPH_NIGHTLY=1`, or any explicit `SOAK_*` window override, too few samples
is a **failure**, because those configurations assert that the criterion will be
evaluated. The floor is `minRegressionPoints` = 6 samples
(`bench/soak/soakenv_test.go`): ordinary least squares spends two points on the
fit itself, so two points regress with zero residual degrees of freedom and
three leave one, while six leave four — the smallest count at which one
anomalous sample cannot dictate the slope.

Intermediate windows that make each slope check assert without paying for the
full multi-hour variant:

```bash
# Heap / fd / goroutine growth — 9 samples in ~95 s.
SOAK_NOGROWTH_MEASURE=90s go test -tags=soak -count=1 -v \
  -run TestNoGrowth_HeapFDGoroutine ./bench/soak/

# p99 stability — 10 windows, 8 post-warm-up, in ~100 s.
SOAK_P99_DURATION=100s SOAK_P99_WINDOW=10s go test -tags=soak -count=1 -v \
  -run TestLatencyP99_Stable ./bench/soak/

# GC pause slope — 12 samples in ~60 s.
SOAK_GCPAUSE_MEASURE=60s go test -tags=soak -count=1 -v \
  -run TestGCPause_Stable ./bench/soak/
```

The sample *interval* is deliberately not overridable. Shrinking it is the one
adjustment that manufactures samples without lengthening the observation, which
would convert the regression into a noise detector over a handful of adjacent
points. The window is what gets extended.

The release-grade variants remain `SOAK_FULL=1` (5 min warm-up + 55 min
measurement for no-growth, ~330 samples; 4 h at 64 goroutines for p99).

## Wall clock is not a short-layer instrument

The short layer is not a quiet machine. `make ci` runs `go test -race ./...`,
which executes package binaries concurrently, so a wall-clock measurement taken
there reads machine load as much as it reads the code.

**A last/first ratio is not a defence against this.** It cancels load that is
*constant* across the measurement, and `make ci` load is not constant — sibling
packages start and finish during a run. Measured on a 10-core `darwin/arm64`
host under `-race`, against the *flat* (post-fix) delete path of
`cypher/delete_scaling_test.go`, with `yes > /dev/null` workers as load:

| Load regime | Wall per cycle, first … last | Wall last/first | CPU last/first |
|---|---|---|---|
| idle | 239 ms … 240 ms | 1.00× | 1.03× |
| 300 workers, constant | 7.80 s … 9.10 s | 1.17× | 0.99× |
| 300 workers, ramping up during the run | 620 ms … 9.91 s | **15.98×** | 1.00× |
| idle at the first cycle, saturated at the last | 239 ms … 8.59 s | **35.88×** | 1.50× |

The defect these gates gate against moves the same statistic by 5.2×. Wall
clock in the short layer therefore carries up to 35.9× of noise against 5.2× of
signal, and it duly failed `make ci` on a flat engine.

An absolute **ceiling** — the shape recommended above, because it needs no
window — does not rescue the measurement. To survive constant saturation it
would have to sit above 9.10 s, while the regression it guards costs about
1.2 s on an idle machine: it would be blinder than the ratio, not safer. A
ceiling is the right short-layer shape only for a quantity the machine's load
cannot inflate.

### Resolution (rmp #2589): allocation volume is the instrument these gates needed

The delete-scaling gates no longer measure time at all, and therefore no longer
need `RequireQuietMachine`. They assert on **allocation volume**, which returned
all three to asserting in `test-short` on every push — strictly more coverage than
the serial phase gave them, and `cypher` left `TIMING_PKGS` entirely.

Allocation was previously rejected for these gates on a precise ground, recorded in
#2589: it is load-invariant here (mallocs differed 0.5% across a 35.9× wall
inflation) but *"nothing establishes that the pre-fix O(k·n) Mapper.Walk allocated
in proportion to the nodes it scanned. An oracle whose power against the actual
defect is unknown is cover, not a gate."* Invariance was established; **power was
not**.

The missing experiment was then run, using the method #2572 had supplied — model
the defect and measure whether the instrument sees it:

| workload | per-cycle allocated bytes, last/first |
|---|---|
| flat (healthy, fixed work per cycle) | **0.87×** |
| degrading (6× more work in the last cycle) | **8.66×** |

A 10× separation, with the existing 2.5× threshold sitting between them — 2.9× of
headroom below and 3.5× of margin above. Against the CPU ratio, which read 2.90× on
the *flat* workload (a false red) and 1.52× on the *degrading* one (a false pass).
The threshold did not change; only the instrument did.

**The general lesson.** When a load-invariant instrument is rejected for unknown
power, that is a missing measurement, not a dead end. Build a control that models
the defect and measure the separation.

### Correction (rmp #2517, 2026-08-25): process CPU time is NOT load-invariant

The rule below used to read "in the short layer, assert on an instrument load
cannot move — process CPU time is the load-invariant analogue of wall time",
and quoted a worst-case CPU noise of 1.50× from the table above. **That rule was
wrong, and following it is what produced rmp #2517 and #2589.**

Measured on the same flat engine under `make ci`:

| Test | Under `make ci` | In isolation |
|---|---|---|
| `TestDetachDeleteDoesNotDegradeAcrossCycles` | **2.90×** CPU ratio against a 2.5× limit; per-cycle 852 ms → 2.48 s | **0.94×**; per-cycle 19.3, 17.8, 18.5, 18.9, 18.2, 18.1 ms |

The cycles ran 45–130× slower under the gate, and 2.90× is well past the 1.50×
the table records as CPU's worst case — that figure was measured against
synthetic `yes` workers, not against sibling Go test binaries under `-race`,
which contend for cache, TLB, and the scheduler in ways that charge real CPU to
the measured goroutine. Its sibling power control fails the mirror way: contention
*compresses* the ratio it must exceed, so the control stops firing (#2589).

Contention inflates CPU time. There is no cheap load-invariant proxy for a
duration; the honest options are a genuinely invariant *different* quantity
(allocation counts, operation counts, a fitted complexity exponent) or a quiet
machine.

The rules this yields:

- **Assert on a duration, a rate, or a ratio of them only where the machine is
  quiet.** Two places qualify: the soak layer, and the `test-timing` phase
  described below.
- **In the short layer, prefer a quantity that is invariant by construction** —
  allocation counts, operation counts, fitted exponents — and only where its
  power against the actual defect is established. `bench/cyclicjoin` is the
  worked example: its per-point win is asserted in allocations (2.7×–27× margin,
  run-to-run spread below 0.01%) by `TestCyclicJoin_FusedArmAllocatesLess` in the
  short layer, while its fitted exponents and coarse wall-clock guard are in
  `TestCyclicJoin_FittedExponents`, which requires a quiet machine (rmp #2618).
- **Where no invariant quantity exists, guard the timing assertion with
  `testlayers.RequireQuietMachine`** rather than widening its tolerance. For
  roughly a third of the audited assertions — the plain "elapsed vs a constant"
  hang detectors — the duration *is* the claim, and there is nothing to substitute.

### `RequireQuietMachine` and the `test-timing` phase

`testlayers.RequireQuietMachine(tb, detail)` skips a timing assertion when
`GOGRAPH_PARALLEL_SUITE` is set. `test-short` and `cover-gate` set it, because
both run packages concurrently; `test-timing` deliberately does not.

**The default is to ASSERT.** The variable's presence is what causes a skip, so a
single-package run — `go test ./cypher/`, or a `-run` filter while investigating —
still checks the gate. No gate silently disappears from a developer's own runs.

**Nothing moves out of the pre-push gate.** `make ci` invokes `test-timing` as its
own phase, which re-runs exactly the guarded gates serially (`-p 1`) and without
the variable, so every one of them still gates every push — in the phase where the
measurement means something. Measured cost: **59 s** for the gates guarded so far,
against 193 s for the `cypher` package alone under `-race` in the same `make ci`.

`TIMING_PKGS` and `TIMING_RUN` in the `Makefile` list only the gates actually
guarded today. The complete inventory of affected assertions — 39 across 12
packages, with the measurement that motivated each — is
[`short-layer-wallclock-audit.md`](short-layer-wallclock-audit.md).

The skip is **loud by contract**: every caller passes the quantity it was about to
assert on, and the message names `test-timing` as the place the assertion still
runs, so a skipped gate can never be mistaken for a passing one. This is the same
contract `RequireUninstrumented` carries for coverage instrumentation, and the two
compose — `bench/mvccwrite`'s instrument controls call both, because the same
precondition is defeated by two different causes.

- **A test that measures process CPU must not call `t.Parallel()`.** `getrusage`
  is process-scoped, so a concurrent sibling is charged to the measurement. Go
  runs non-parallel top-level tests to completion before resuming any test that
  called `t.Parallel()`, which is what makes the measurement attributable. Load
  from *other packages* is irrelevant: that is a different process.
- **`runtime/metrics` `/cpu/classes/*` is not CPU time** for this purpose. It is
  derived from `GOMAXPROCS` × wall-clock accounting, so a goroutine descheduled
  by the OS still accrues it. In the very run where `getrusage` moved 1.50×,
  `/cpu/classes/user:cpu-seconds` moved 50.2× — it is wall clock wearing a CPU
  name, and substituting it would look like a fix while changing nothing.
- **A load-invariant instrument still needs proven power.** Allocation counts
  are perfectly invariant here (0.5% apart across a 35.9× wall inflation) but
  nothing establishes that the regression allocated in proportion to the work it
  did, so they are not asserted on. Where the defective build cannot be rebuilt,
  ship a control that drives a deliberately degrading workload and requires the
  gate to *fire*.

The delete-scaling gates are split accordingly:

| Test | Layer | Asserts |
|---|---|---|
| `TestDeleteDoesNotDegradeAcrossCycles`, `TestDetachDeleteDoesNotDegradeAcrossCycles` | short | last/first **ALLOCATION** ratio ≤ 2.5× (rmp #2400 / #2418, instrument changed by #2589). Measures 0.97× and 0.88×; **no guard needed** — see below |
| `TestDeleteCycleGateDetectsDegradation` | short | that the 2.5× gate still **fires** on a workload engineered to degrade: allocation ratio **8.84×** against the 2.5× limit |
| `TestDeleteWallTimeDoesNotDegradeAcrossCycles`, `TestDetachDeleteWallTimeDoesNotDegradeAcrossCycles` | soak | last/first **wall** ratio ≤ 2.5×, on a quiet machine |
| `TestSingleStatementDeleteOfNinetyThousandNodes` | soak | an absolute 10 s budget for a 90 000-node single-statement delete |

## Golden images: what is byte-stable, and what is not

Read this before writing a test that pins a durable byte image or byte count.
Determinism in this module is **logical**: the same input yields the same graph
and the same recovered state. A paged store is **not** byte-reproducible:

- **Store id.** `wal.control` creation draws a random non-zero 64-bit store id
  (`store/wal/control.go`, `newStoreID`). It is written into every WAL frame
  header and every data-file header (storage format §5.1), so the WAL and the
  file headers of two stores built from the same input differ.
- **Creation time.** Every data-file header carries `createdUnixNano`, the wall
  clock at creation (`pagefile.Create`).
- **Synthetic node keys.** A node a Cypher `CREATE` or `MERGE` makes gets a
  hidden key `__cx_<hex>` or `__cx_merge_<hex>` from a per-graph sequence that
  each undo stream takes in blocks of 1 024 values; a reopen skips the unused
  rest of every block (storage format §5.2). Which value a node gets therefore
  depends on the stream that wrote it and on earlier reopens.

**What a test may assert instead.**

- The logical content: the graph read back, the recovered state, counts.
- Relative WAL facts: record types and order, the durable position landing on a
  record boundary.
- Byte identity of a csrfile export: `csrfile.ExportFromStore` writes the file
  that `csrfile.WriteToFile` writes for the `storecsr.Build` projection of the
  same snapshot and filter.

## Sample invocations

```bash
# Short layer only (the default local run) — via make or directly.
make test-short
go test ./... -count=1 -race

# Short + soak.
make test-soak
go test -tags=soak ./... -count=1 -race
SOAK_FULL=1 go test ./... -count=1 -race

# Short + soak + nightly.
make test-nightly
go test -tags=soak,nightly,soakfull ./... -count=1 -race
GOGRAPH_NIGHTLY=1 go test ./... -count=1 -race
```

## How each layer is run

There is no per-push or scheduled CI; the only GitHub Actions workflow is
`.github/workflows/release.yml` (tag-triggered). Each layer is run locally
by developer discipline before pushing or tagging:

| Layer | When to run | Command |
|---|---|---|
| **short** | before every push (also folded into `make ci`) | `make test-short` |
| **soak** | periodically and before a major release | dedicated soak harness / `SOAK_FULL=1 make soak` |
| **nightly** | periodically | `make test-nightly` |

The nightly target can also run benchmarks with `-cpuprofile` and
`-memprofile` so nightly regressions can be investigated with
`go tool pprof`.

## Relationship to the existing `stress` tag

The `internal/stress/` package is gated by `//go:build stress` and was
introduced before the three-layer scheme. It runs a short concurrent
workload under `-race` to catch scheduler-dependent issues, run locally
via its `stress` build tag. The `stress` tag is considered part of the
**soak family**: anything gated by `stress` belongs conceptually to the
soak layer, even though it uses a distinct tag for historical reasons.
There is no plan to rename it; new soak-layer work should use the
`soak` tag or `SOAK_FULL=1` instead.

The longer-running 4-hour Bolt soak in `bench/soak/` continues to use
its own `soakfull` tag. Like `stress`, it is considered part of the
soak family.

The `make test-nightly-ci` subset passes only `-tags=soak,nightly`, so the
`soakfull` Bolt soak compiles out there, while the full `make test-nightly`
target passes `-tags=soak,nightly,soakfull` and runs it. This is the per-test
analogue of the package-level `search/extern` exclusion in `NIGHTLY_CI_PKGS`.

## Helpers reference

`github.com/FlavioCFOliveira/GoGraph/internal/testlayers` exposes the runtime API. The package is
internal: it is consumed from elsewhere in this module and is not part
of GoGraph's public surface.

| Symbol | Kind | Description |
|---|---|---|
| `RequireSoak(tb testing.TB)` | function | skips `tb` unless the soak layer is active |
| `RequireNightly(tb testing.TB)` | function | skips `tb` unless the nightly layer is active |
| `IsSoak` | constant `bool` | compile-time flag, true under `-tags=soak` |
| `IsNightly` | constant `bool` | compile-time flag, true under `-tags=nightly` |
| `RequireUninstrumented(tb, detail)` | function | skips `tb` when built with coverage instrumentation, which compresses the arms a concurrency-**effect control** compares. For controls only (rmp #2319) |
| `Instrumented() bool` | function | reports whether coverage instrumentation is active, for a caller that adjusts rather than skips |
| `RequireQuietMachine(tb, detail)` | function | skips `tb` when `GOGRAPH_PARALLEL_SUITE` is set, i.e. when packages are being tested in parallel and a **timing** assertion would measure machine load. Defaults to ASSERTING; the assertion still runs in `make test-timing` (rmp #2517) |
| `InParallelSuite() bool` | function | reports whether this is a parallel whole-suite run, for a test with BOTH load-independent and timing arms that must guard only the timing one |

`detail` is mandatory on both `Require*` guards above and must name the quantity
the caller was about to assert on. That is what makes a skip self-explaining, so a
skipped gate can never be mistaken for a passing one.

The two constants are useful when a test must branch its body on
layer membership rather than skip wholesale, for example to enlarge a
workload size from "hundreds of nodes" to "millions of nodes" under
the deeper layer.

## Test medium: RAM drive and build artefacts

Every test run puts the graph data files it creates on a RAM drive, unless that
would weaken what the test proves.

### Purpose

The RAM drive only accelerates I/O on graph data files, so that persistence,
durability, and MVCC scenarios run faster. It is never a realistic deployment: no
conclusion about production performance, latency, throughput, or durability cost is
drawn from a run on it. Such conclusions require a real disk.

### What goes where

* **RAM drive — graph data files only:** the directories and files created by
  `store.Open`, `graph/lpg`, and the persistence layer (store directories, WAL
  segments, snapshots, checkpoints, control and marker files) and the
  `t.TempDir()` / `os.MkdirTemp` directories created for them. The graph runs the
  real persistence path at RAM speed.
* **`/Volumes/BKUP` — everything else:** module cache, build cache, build
  temporaries, test binaries (`go test -c` output), `internal/testbin` child
  binaries, profiles, traces, logs, benchmark and `benchstat` output, scratch
  scripts. Never the internal disk, never the RAM drive.

Machine-wide settings (`go env -w`):

* `GOCACHE=/Volumes/BKUP/go/cache`
* `GOMODCACHE=/Volumes/BKUP/go/mod`
* `GOTMPDIR=/Volumes/BKUP/go/tmp`
* `~/Library/Caches/gograph-testbin` links to `/Volumes/BKUP/cache/gograph-testbin`.
* `~/.cache/gograph-campaign` (profiles and logs) links to
  `/Volumes/BKUP/cache/gograph-campaign`.

When `/Volumes/BKUP` is not mounted, Go commands fail by design
(`failed to initialize build cache`). Mount the disk; never repoint these variables
or links to the internal disk.

### Exceptions

A test stays on a real disk only when the RAM drive would weaken its finding: a test
that measures real-device fsync latency or throughput, or whose finding depends on
real-disk timing that injected latency cannot reproduce. CPU-bound suites (parser,
planner, algorithms) also use the RAM-drive environment; they neither gain nor lose.

* The RAM drive's microsecond fsync hides races that live in an fsync window.
  Concurrency tests therefore inject a seeded fsync latency
  (`internal/synclatency.ForTest`, `store.Options.SyncLatency`); it is switched off
  (`GOGRAPH_FSYNC_LATENCY=off`) for CPU and allocation benchmarks.
* Crash tests (`kill -9`, fault injection) remain valid on a RAM drive: a process
  kill loses no page cache on either medium.
* Tests whose workload is sized by elapsed time grow with the medium's speed and can
  exhaust the drive or time out. They are tracked and fixed as defects.
* Prove equivalence once before relying on the drive for a suite: a short slice on
  disk and on the RAM drive gives the same pass set.
* The medium relaxes no gate and changes no test.

### Mechanics on macOS

* **Reuse first.** If a RAM volume is mounted (`mount` output, or `diskutil info`
  showing `Virtual: Yes`), work in a fresh subdirectory on it. Create one only when
  none exists:
  `dev=$(hdiutil attach -nomount ram://<sectors>)`, then
  `diskutil erasevolume APFS <Name> $dev` (mounts it at `/Volumes/<Name>`).
  `newfs_apfs` followed by `mount -t apfs` fails (exit 66) and leaves images that
  cannot be detached until a reboot.
* **The build and the test process need different directories.** `t.TempDir()`
  follows `GOTMPDIR` when it is set in the test process's environment, and `TMPDIR`
  otherwise (measured). The value set with `go env -w GOTMPDIR` is not exported to
  the test process. Therefore:
  * `go`'s own environment keeps `GOTMPDIR` on `/Volumes/BKUP`, so build
    temporaries and test binaries stay there;
  * the test process gets the RAM drive for both variables through `-exec`:

    ```bash
    go test -exec "env TMPDIR=<ram>/<sub> GOTMPDIR=<ram>/<sub>" ./pkg/...
    ```

  * a binary built with `go test -c -o /Volumes/BKUP/<path>` runs the same way,
    with both variables on the RAM drive in its own environment only;
  * `internal/testbin` builds child binaries under
    `os.UserCacheDir()/gograph-testbin` (linked to `/Volumes/BKUP`), never under
    `TMPDIR` or `GOTMPDIR`.
* **Clean up:** delete the subdirectory; eject the drive (`diskutil eject $dev`)
  only if this run created it.

---

*Last reviewed: 2026-12-30 against commit `475e8eeb`: the external drive and its paths were compared with `Makefile`, `scripts/` and the Go settings; at `30a5e087`: the time, the override and the sampled tests of `./cypher`; the text on its CPU time was read at `67091c9b`; the layers, tags, timeouts, budgets, `make` targets and file names were compared at `e11ab547`; the measurements keep the dates they carry. This document's freshness is checked by `scripts/check_doc_freshness.sh`, run locally.*
