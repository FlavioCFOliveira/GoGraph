# Design: keep the built operators of a cached read statement

Status: steps 1 to 4 are in use (`cypher/read_tree.go`, `cypher/read_tree_shape.go`; steps 1 to 3 are measured in
[`benchmarks/engine-corrections-2026-12-31.md`](benchmarks/engine-corrections-2026-12-31.md)); step 5
is open. Tasks #4194 and #4212, sprint 388. Sections 1, 3 and 4 describe the code before the change, read at
commit `70f51273`. Symbols are cited as `file:symbol`, because lines move.

The boundary between what belongs to a plan and what belongs to an execution was drawn in
[`design-plan-pure-separation.md`](design-plan-pure-separation.md) §2. It still holds, with
three corrections: the index catalogue now has an epoch (`graph/index/manager.go:CatalogEpoch`),
the row layouts and bind programs are now memoised (`cypher/layout_memo.go:layoutMemo`), and the
seek is no longer built twice (`cypher/seek_probe_handoff.go`). Its step S6 (every operator split
into a plan part and a cursor) is the alternative rejected in section 4.

## 1. The needless work

The plan cache keeps the logical plan. Each execution of a cached statement tries the rewrites
again and allocates build options, column maps, bind plans, closures and operators
(`cypher/api.go:buildReadPhysicalNotes`, `buildOperatorRec`). Counts from
[`benchmarks/engine-profile-2026-12-30.md`](benchmarks/engine-profile-2026-12-30.md), where one
tree was kept and only the seek value was set:

| Statement | Allocations now | With the tree kept |
|---|---:|---:|
| `RETURN 1` | 15 | 6 |
| lookup of a string through an index | 26 | 9 |
| the same, and one hop | 49 | 26 |

The right column is a bound, not a forecast: the experiment froze the snapshot and `now()` and
did not return the row buffers. The design opens a view for each execution and gives away one
row buffer, so it stays some allocations above it.

## 2. Decision

**Keep whole built trees, in a pool on the plan-cache entry. One execution uses a tree at a time.
The tree reaches everything of an execution through one environment that it owns, and only a
short list of plan shapes is admitted. Every other statement is built as today, by the same code
and without one additional step for each row.**

Four rules carry the correctness:

1. **One environment.** Operators and closures of a kept tree hold pointers into the tree's own
   `readBuildScaffold`, never a value of one execution. `bind` fills the environment before use,
   `idle` empties it after use.
2. **Closed admission.** A plan is admitted by a list of plan nodes and expressions, a built tree
   by a list of operator types. What is not on the lists is not kept. A new operator is therefore
   refused until somebody adds it.
3. **Only a clean end gives a tree back.** The rows were read to their end, without error, panic,
   cancellation or revoked snapshot. Any other tree is left to the garbage collector.
4. **What leaves the statement is not part of the tree.** Rows, the `Result`, its lifecycle and
   its error belong to the execution. Nothing that a caller can still hold is written again.

A capture that is missed cannot read an earlier snapshot in silence: the view it holds is the
environment's, which is either that of the running execution or empty. An empty environment ends
in a nil dereference, which `recoverQueryPanic` turns into an error of the statement. What can still go
wrong is a *value* copied at build time. Section 6 lists these, section 9 finds them.

## 3. Where execution state is captured today

By mechanism, for the whole read build. "In the tree" says how step 1 supplies it.

| State | Captured by | Form | In the tree |
|---|---|---|---|
| Read view | every closure over `g`; `lpgNodeWalker.g`, `lpgLabelResolver.g`, `rowBindPlan.g`, `scalarPropFillItem.g`, `entityCell.g`, `graphAwareRegistry.g`, `seekSnapshot.view` | pointer to `readBuildScaffold.view` | same address, filled by `bind` |
| Paged source (snapshot, kernel, first read failure) | `pagedOf(g)` at build time: `exec.PagedExpand.src`, `PagedNodeScan.src`, `PagedPropIndex.src`, the other `Paged*` operators; `nodeReads.ps`, `nodeLabelMemo.ps`, `seekSnapshot.paged`, the fetch closures of `paged_seek.go` | interface **value**: the view of one snapshot | the value is the address of a `treeSource` in the tree; the real view stands behind it |
| Snapshot | operators take it in `Init`, readers for each read (`PagedSnapshot`). At build time only: `NewPagedNodeRanges`, `NewPagedLabelRanges` | value | the two are not admitted |
| Parameters | closures of `newRowPredicate`, `buildIRProjection`, `unfusedProjEval`; `projRowBinder.params`, `readBuildScaffold.params`, `rowTypedPredicate.params` | map | the map belongs to the tree; `bind` copies the parameters into it |
| **Values computed from parameters** | `NodeByIndexSeek.seek`; bounds and keys of range, set and relationship seeks; `typedPred.cv`, `.vals`; `resolveCountExpr` for `SKIP` and `LIMIT` | **value** | the seek of one equality, by string or number, the counts, and the constants of typed filters are set again; the rest is not admitted |
| Function registry, `now()`, folded calls | `reg` in all evaluating closures; `nowAwareRegistry.sites` | pointer | the registry is in the tree, bound with `nowAwareRegistry.bind` and emptied with `forget`; only functions of their arguments are admitted |
| Context | `buildOpts.queryCtx`, `lpgLabelResolver.ctx`, `nodeLabelMemo.ctx`; field `ctx` of the operators, set by `Init` | value | a `readfail.Statement` of the tree, filled by `bind` |
| Memory account | `buildOpts.memStmt`, `memtrack.FromContext` | pointer | set by `bind`; operators that hold rows take it from the context in `Init` and let go of it in `Close` |
| Evaluators of subqueries and patterns | `readBuildScaffold.evals`, made on first use | pointer, with memos | not admitted |
| **State that lasts across rows** | `nodeReads.own` (the nodes read last and those of a seek), `nodeLabelMemo` (verdicts, candidates, account), `projRowBinder`, `typedScratch`, `readAhead`, `subqueryApply`, aggregates, sorts, hash tables | field | `ReleaseReads` empties the first, `restart` with `idle` the second, `ReleaseRow` the third; `Init` sets the batch sizes back; `Close` empties sorts and aggregates; the rest is not admitted |
| **Choice of a path by cost** | `computeReorderSwaps`, `computeAnchorSwaps`, `rangeCountWinsFn`, `pickMinLabel`, `useParallelScan`, build side of a hash join | shape of the tree | the gate of a lookup by number is asked again before each use; the rest is not admitted |
| Choice by catalogue | `coveringHashIndexes`, `selectionUncovered` | shape of the tree | `CatalogEpoch` |
| Constant for the plan or the engine | options of `buildOpts`; layouts, `bindProgram`, `boundExprEntry`; items, columns, directions, types by name | any | kept: this is the gain |

The table can be made again, from `cypher/`:

```bash
rg -n 'func\((_|row) exec\.Row\)' -g '*.go' -g '!*_test.go' --max-depth 1                    # 68 row closures
rg -n 'pagedOf\(|pagedOfLabelSrc\(|pagedSeamOf\(|\.idxSnap' -g '*.go' -g '!*_test.go' --max-depth 1  # 106 lines
rg -n 'context\.Context +//nolint:containedctx' -g '!*_test.go' .                            # 87 kept contexts
rg -n 'PagedSnapshot\(\)|NewPaged(Node|Label)Ranges\(' -g '*.go' -g '!*_test.go' .           # who reads the snapshot, and when
rg -n 'columnarConst(Value|List)\(|astLiteralToValue\(|resolveSeekParam\(|resolveCountExpr\(' -g '*.go' -g '!*_test.go' .  # values from parameters
rg -n '^func \(\w+ \*?\w+\) Init\(\w* ?context\.Context\) error' -g '!*_test.go' .           # 86 operators
```

## 4. Alternatives

| Alternative | Verdict |
|---|---|
| (b) Compile the constant parts once, build the rest cheaper | Partly done: layouts, bind programs, access paths and scalar uses are memoised on the entry. What is left are the objects themselves (scaffold, maps, closures, operators), which a cheaper build still allocates. It stays the way for statements that no kept tree can serve |
| Copy a template tree | A closure cannot be copied with other captured variables, and each operator needs a deep copy that is right. It allocates what the pool saves |
| One shared tree without state, with a cursor for each execution (`S6` of the earlier study) | The cleanest form and the largest: 86 operators and 68 closures take a new signature. It changes the architecture and is the user's to decide. Nothing in step 1 stands in its way |
| Hand-written paths for the three short shapes | A second implementation of rows, values and errors beside the builder. Two places can disagree; a kept tree is the product of the one builder |
| Let operators take new sources through setters | Each setter that is forgotten is an old snapshot. One indirection in the source needs no change in any operator |

### Prior art

* **PostgreSQL** 18.0 keeps the plan, not its state. `plancache.c:GetCachedPlan` returns a
  read-only plan, checked again by `CheckCachedPlan` and made invalid by callbacks such as
  `PlanCacheRelCallback`; `execMain.c:InitPlan` builds the state of every node with `ExecInitNode`
  for each execution. That is GoGraph today. `choose_custom_plan` plans with the actual parameters
  five times before it considers a generic plan: a choice that depends on a value is not kept
  without a check. Taken from it: section 6 keeps no such choice.
* **SQLite** 3.50.4 keeps the program and its registers. `vdbeapi.c:sqlite3_reset` runs
  `sqlite3VdbeReset` and `sqlite3VdbeRewind`; parameters are bound into cells that the program
  reads; a statement in use is refused (`vdbeUnbind` checks `VDBE_READY_STATE`); each run compares
  the schema version (`vdbe.c`, `OP_Transaction`) and prepares again on `SQLITE_SCHEMA`. That is
  this design: exclusive use, reset, bind, compare the version. The difference: SQLite makes the
  caller keep one statement for each connection; here the pool does it.

## 5. The mechanism

`cypher/read_tree.go` holds it:

* `treePlan`, one for each admitted cache entry: the equality at the leaf, and pools
  (`sync.Pool`) of idle trees, apart for streamed and materialised builds and for a string, an
  integer and a float as the value of the seek, because these decide the operators.
* `readTree`: the operators, and the environment they point into: `readBuildScaffold`,
  `treeSource`, the registry, the parameter map.
* `treeSource`: the `exec.PagedSource` that `pagedOf` returns in a kept tree. It passes every call
  on to the view of the running execution, and its `Err` too, as
  `deleted_relationship.go:afterBatchesSource` does for another purpose. It counts the executions,
  so the kept nodes know when the snapshot can be another one
  ([`design-property-cells.md`](design-property-cells.md)).

No exported symbol is new.

**An execution** (`Engine.readPhysical`, `treeFor`), after the checks, the admission of memory and
the opening of the snapshot, all unchanged:

1. The plan has no `treePlan`: build as always.
2. Take the value of the seek with `extractSeekFromSelection`, the function of the builder. It is
   neither a string nor a number: build as always.
3. Read `CatalogEpoch`, then take a tree. One of another epoch is dropped.
4. No tree, and the builder would not seek in an index (`treePlan.served`): build as always, so a
   scan never pays for the indirection.
5. A number: ask the cost gate (`pagedNumericSeekWins`) for the value at this snapshot. It
   declines: build as always, without asking again; the tree goes back unused.
6. Set the constants of the filters. One is null: build as always. (The counts of `SKIP` and `LIMIT`
   were resolved in step 2; a value that is no count: build as always, which raises the error.)
7. `bind`, and for a tree that exists `setLeaf`; else build into the new environment with the
   ordinary builder, and let `inspect` decide whether the tree may be kept.
8. Run and read with the code that exists.
9. `stmtLife.endTree`: after a clean end, `idle` and back into the pool.

**`bind`** sets: source and view; context (a `readfail.Statement` of the tree over the caller's
context, always at one address); memory account, also that of the label tests; registry with a new
`now()`; the parameters that the plan reads, however many the caller gives; a new cell for each item that is a whole node of a streamed result.
`setLeaf` makes the seek or the range scan whole again with its constructor, so every field of it
is new. The lifecycle (`stmtLife.pv`) receives the **real** view, so a check after the tree was
given back asks the right one.

**`idle`** sets the same fields to nil or empty, with one exception: the view keeps pointing at
the `treeSource`, which is empty. A view without a source would make some readers answer "absent"
(`pagedOf` returns nil); an empty source makes every read panic.

**One change in `cypher/exec`:** `ResultSet.Close` lets go of the plan and the context, and the
last operator of its row (`giveRowOf`, for each `Project` of the plan); `Project.Init` makes a new one. The last row of a
streamed result stays readable after the end, as before, and no later execution writes into it. A
`Result` that the caller keeps for long neither holds a tree nor can reach one that is in use.

For a streamed result the cancelling context is made first and the tree's `readfail.Statement`
is bound over it, so that no operator keeps a context of its own. What a streamed result has read
ahead, and its change to one row at a time when memory is refused, belong to its `streamChunks`,
which is new for each execution; `drop` takes the operator out of it.

### Every point of the brief

| Point | Answer |
|---|---|
| Exclusive use | `sync.Pool.Get` hands a tree to one caller. It goes back once, from the single place that ends the statement |
| The same statement many times at once | Each execution finds a tree or builds one. No lock, no wait, no shared cache line |
| Bound of idle memory | At most as many trees for a statement as ran at the same time, and the collector removes unused ones within two cycles. A tree is small: at most 16 items, 16 grouping keys and aggregates, 8 steps, id cells for 64 ids, one bind plan for each expression. No value, page, cursor or snapshot. The entry's `cacheBytes` does not count them; their size is not measured yet |
| References of idle trees | View, context, account and parameters are cleared by `idle`; cursors, the snapshot of an expansion and kept nodes by `Close` (`PagedExpand.Close`, `nodeReads.ReleaseReads`); row buffers are handed over |
| Schema and index changes | DDL empties the plan cache (`Engine.ClearPlanCache`), and the trees go with their entry. An execution that still holds the old entry compares the epoch. Should an index vanish after that, `PagedPropIndex` finds none at its snapshot and scans with a recheck: the rows are right, as today |
| Choices by cost | For a string no cost is asked: the builder tries the hash seek before the set, range, label and parallel paths. For a number the one gate is asked again before each use. Every other plan with a choice by cost is not admitted |
| Hints, `EXPLAIN`, `PROFILE`, writes, `IN TRANSACTIONS` | Not admitted |
| Engine options | Constant for an engine, and the cache belongs to one engine. The switches of tests that change what a build does turn reuse off (`Engine.treesOff`) |
| Error or panic in the middle | The tree is dropped |
| `Close` in the middle, a leaked result, cancellation | The tree is dropped. The finalizer never fills a pool |
| Revoked snapshot | The last check of the lifecycle fails, the rows are refused as today, and the tree is dropped |
| Streamed results | Served, from their own pool, because the builder builds them differently. The caller may hold the cell of a whole node (`Entity`), so each execution gets a new cell with a view of its own (`nodeSlot`). Relationships are not admitted |
| Eviction during an execution | The execution holds the entry; the tree goes into a pool that nobody reaches any more, and both are collected |
| Explicit read transaction | Served. The view is that of the transaction's snapshot; releasing it stays with the transaction |
| Data found damaged | Nothing changes: pages are checked by the same reads, and a failure recorded on the view ends the statement through `Err` |

## 6. What is admitted

`newTreePlan` (`cypher/read_tree_shape.go`) decides once, when the entry is made. All of this must hold:

* no write, hint, plan prefix, `IN TRANSACTIONS`, reorder candidate or anchor-swap candidate;
* `ProduceResults`, over a `LIMIT`, a `SKIP` and an `ORDER BY` or without them, over one `Projection`
  of 1 to 16 items. A count is a number in the text or a parameter;
* below it at most one aggregation, then at most one `UNWIND`;
* below these 0 to 8 expansions, filters and `OPTIONAL MATCH`. An expansion has no path variable and
  does not go into a bound node. The pattern of an `OPTIONAL MATCH` starts at a node of the row and has
  expansions and filters only;
* a filter is a test of labels, a comparison of a node property with a scalar constant or with
  another node property, a test for a prefix or for an element of a list of constants, or an AND or
  OR of those;
* the leaf is **either** a single row (no step above it then) **or** a `Selection` whose predicate
  is exactly one equality of a property with a constant, over a `NodeByLabelScan` with a label;
* each item is a node of the row or a *computed value*: constants, parameters, columns and properties of
  nodes under the operators and functions that `treeScope.scalar` lists. Sort keys, grouping keys, the
  arguments of aggregates and the list of an `UNWIND` are computed values too. `count(n)` takes a
  node, and a grouping key is never a variable alone;
* an aggregate is `count`, `sum`, `avg`, `min`, `max` or `collect`, with or without `DISTINCT`.

After the build, `inspect` accepts a tree of `SingleRow`, `NodeByIndexSeek` (string),
`NodeByIndexRangeScan` (number), `PagedExpand`, `Filter`, `Project`, `ColumnarProject`, `Limit`,
`ColumnarLimit`, `Skip`, `Sort`, `Top`, `EagerAggregation`, `GlobalAggregateAdapter`, `CountRows`,
`Unwind`, `OptionalApply` and `Argument`. Each `Filter` must have its typed form, whose constants can
be set (`typedPred.refresh`). A tree that fails runs once, which is right because it is bound, and is
not kept. When it fails for its operators, the plan makes no further tree for that kind of seek
(`treePlan.refused`).

### What each addition of step 4 keeps, and who empties it

| Part | State between two executions | Emptied or set by |
|---|---|---|
| `LIMIT`, `SKIP`, bound of `ORDER BY` | the count, a value of the parameters | `treePlan.countsFor`, `setLeaf` (`planseam.SetRowCount`). A value that is no count goes to the builder, which raises the error |
| computed values | functions resolved for the statement, and calls folded to their value, in the registry | `nowAwareRegistry.forget` in `idle`, `bind` |
| `Sort`, `Top`, `EagerAggregation` | rows, keys, groups | `Close`; `Init` sets the rest. The memory account is unbound by `Close` |
| memory account | an operator that holds rows charges one only when the build had one | a tree serves only statements that agree with its build (`readTree.accounted`) |
| last row of a `Project` below another operator | the values of that row, which the reader may hold behind a `LIMIT` | `giveRowOf` at the end of the result |
| `Unwind`, `OptionalApply`, `Argument` | the row in hand and its list | `Close` |
| a list in a filter | its values | `typedPred.refresh`, `forget` |

### Examples

| Served | Not served, and why |
|---|---|
| `RETURN 1`, `RETURN size($x) + 1 AS x` | functions of time, `rand()`, functions of the host, `=~`, `CASE`, maps, comprehensions, patterns, subqueries: not judged, or they make evaluators with memos |
| `MATCH (p:Person {name: $n}) RETURN p.age, p.firstName` | relationships as values, paths, variable length: their cells and memos are not judged |
| the same with a number, when the cost gate chooses the index | a lookup among other conditions in one `WHERE` (`p.id = $i AND p.age > 3`): the builder answers it by a scan or by an intersection of indexes, a choice by cost |
| | `p.id IN [$i, 1]` as the lookup: its keys are values, and its gate depends on them |
| hops, with the label of the far node, with `WHERE f.age > $x OR f.name IN ['a', $n]` | `IN $list`, dates of the row, `NOT`, null tests in a filter: there is no typed form, or it keeps a memo |
| `RETURN p`, embedded and streamed | |
| `ORDER BY`, `SKIP`, `LIMIT` | a count that is computed (`LIMIT $a + 1`) |
| `count(*)`, `count(p)`, `collect(f.name)`, `RETURN f.age, count(*)` | a node as the grouping key: its evaluator keeps the node of the last row (`newAggregationNodeKeyEval`); `collect(p)`: its list holds nodes that are read later; percentiles: a value of the build |
| `UNWIND` over the last pattern, `OPTIONAL MATCH` from a bound node | `WITH`, `DISTINCT` of rows, `UNION`, a pattern after an `UNWIND`: not judged |

## 7. Cost of the change

An admitted statement reads through one more interface call for each use of the source. It is paid
only where a tree is kept. Copying the parameters costs no allocation once the map has its size.
A hit writes no counter; `cypher.plan_tree.builds` and `cypher.plan_tree.dropped` count the
trees made and the trees refused after use.

## 8. Write statements

Not included. Their builder (`buildPlanWithMutatorFull`, `write_build_scaffold.go`) binds a
mutator, a storage transaction, a reader of entities created in the statement, and buffers of
`Eager`. Reads inside a write transaction must see its own writes. The share of the build is also
smaller there, as a commit has to be made durable. Reading statements run through a write
transaction use that builder and are not served.

## 9. How a missed capture is found

| Check | Finds | Fails when |
|---|---|---|
| **List of operators** (`TestOperatorsAreJudged_4194`). It reads the source of `cypher` and `cypher/exec`, collects each type with `Init`, `Next` and `Close`, and compares it with a table: kept, or not kept and why | an operator nobody has judged | a type is added or missing in the table |
| **List of fields** (`TestReadTreeFields_4194`). For the kept operators and for `readBuildScaffold`, `buildOpts`, `rowBindPlan`, `projRowBinder`, `nodeReads`, `scalarPropFillItem`, `PagedPropIndex`, reflection compares each field with a table: constant, environment, set by `bind`, reset by `Init`, released by `Close` | a new field, for example from another task, that holds state | a field has no row in the table |
| **Reachability.** Run, give back, hold the idle tree, collect garbage. Weak pointers to the context, the parameter values and the entity cell must be nil. Snapshots and their views are not asked, because the store uses them again: the list of fields says for each who clears it (`PagedExpand.snap` in `Close`). This sees into closures, which reflection cannot | any reference to an ended execution | one line of `idle`, or one capture past the environment |
| **Two runs in one.** `planseam.CheckKeptTrees`, read when an engine is made, makes each admitted execution run three times more at the same snapshot (`cypher/read_tree_check.go`): a kept tree with **other** parameters of the same kinds, the same tree with the true ones, and a new build. Rows, order, and error must be equal for the last two, or the statement fails. The TCK always runs with it; the package `cypher` does with `GOGRAPH_CHECK_KEPT_TREES=1`, where tests that count work then count the comparison too | copied values | the seek, a parameter or a memo is not set again |
| **Random histories.** A seeded generator draws statements from the grammar of section 6, on a small graph with string indexes, between writes, deletes, label changes, DDL and older open snapshots. The oracle is an engine with reuse off, at the same snapshot | a stale snapshot, a stale index choice | the source or the epoch is not set or compared |
| **Many at once.** 64 goroutines run the same statements with own parameters under `-race`, with DDL, eviction, `Close` in the middle and cancellation | shared use, a tree given back twice, a row written after its end | a tree goes back twice, or before its last read |
| **Ends that are not clean** (`TestOnlyACleanEndKeepsATree_4194`). Panic of a read, failed read, `Close` after one row, cancelled context, exceeded row limit: the tree is not emptied for the pool, and the next execution is right. A revoked snapshot ends a statement by the same check as a failed read | rule 3 | a tree goes back on such a path |

The switch alone is not enough for the seek: few TCK scenarios make an index. The random
histories (`TestTreeHistories_4194`) carry that part. Each test asserts that kept trees were used, so that it cannot pass
without testing anything. Before the task is closed, each line of `bind` and `idle` is taken out in
turn; every one must fail a test.

## 10. Invariants

| Invariant | Proof |
|---|---|
| Same rows, values, order and errors as a new build | two runs in one; random histories; full TCK |
| One snapshot for each execution, that of the execution | random histories with older open snapshots |
| `now()` is one instant for each statement | functions of time are not admitted; the registry is bound again all the same |
| No version is kept from the vacuum by an idle tree | reachability; `EndRead` is called as today, for each execution |
| A failed read fails its own statement, and no later one | injected failures, then the same statement again |
| No growth | reachability; pool empty after two collections |

## 11. Steps

| Step | Content | State |
|---|---|---|
| **1** | Environment, pool, admission, the tests of section 9 | written |
| 2 | Label of the far node (`nodeLabelMemo` emptied by `idle`); whole nodes, with a new cell for each streamed execution | written |
| 3 | Lookup by number behind its cost gate; filters with constants that can be set | written |
| 4 | Operators and pure functions, `LIMIT`, `SKIP`, `ORDER BY`, aggregates, `UNWIND`, `OPTIONAL MATCH`, lists in filters (task #4212) | written |
| 5 | Decide with new measurements whether the split into plan and cursor (`S6`) is still worth its price; the user decides | open |

Each step is of use alone and can be taken back alone. Deleting `entry.trees` turns all off.

## 12. State of the evidence

* The code of step 4 and its tests build and pass `go vet`. They have not been run yet.
* The changes of the reads batch were judged: the kept nodes and the nodes of a seek
  (`nodeReads.own`, `soughtNodes`) are given back by `ReleaseReads`; the label test keeps verdicts,
  candidates and an account, which `restart`, `idle` and `bind` handle; `PagedExpand.cErr` and the
  batch sizes are set by `Init`; the rows read ahead belong to the result; a tree is closed after its
  last row, before it goes back; the finalizers never reach a pool.
* Not measured: the allocations and the time, and the size of an idle tree.
