# Design: schema objects, relationship and bit-sliced indexes, hints, parallel publish (sprint 376)

> **Historical (rmp task 3495, 2026-12-16).** This document records a design that predates the paged engine. It was not re-verified against the current code. Since sprint 382 index and constraint definitions are versioned records of the SCHEMA tree and indexes are B+trees of index.bin (`store/index`; [`storage-format-v1.md`](storage-format-v1.md) §12.3, §12.6).

Status: **design only, awaiting the user's decisions in §8**. No production code exists for any item below.

Tasks: #2202 (property-type constraints), #2166 (relationship-property and edge-type index), #3200 (bit-sliced
integer index), #2165 (`USING` hints), #1712 (bounded parallel checkpoint publish).

Base: `feature/376-bug-fixes-and-improvements` at `f5ccd096`.

## 0. Sources consulted

| Source | Version | Used for |
|---|---|---|
| Neo4j Cypher Manual 5, `constraints/syntax`, `indexes/syntax`, `planning-and-tuning/query-tuning/using` | fetched 2026-12-03 (selector: Cypher 5) | DDL and hint syntax |
| Neo4j Operations Manual 5, configuration settings | fetched 2026-12-03 | `dbms.cypher.hints_error` (boolean, default `false`) |
| Neo4j status codes, all notifications | fetched 2026-12-03 | `HintedIndexNotFound` (01N31), `JoinHintUnfulfillableWarning` (01N30) |
| neo4j/neo4j source (GPLv3, **insight only**) | `2994b43b` | `VerifyBestPlan.scala` (hint failure logic), `InvalidHintException` → `Statement.SemanticError`, `JoinHintException` → `Statement.ExecutionFailed`, `IndexHintException` → `Schema.IndexNotFound`, `LogicalPlan2PlanDescription.scala` (operator names) |
| memgraph/memgraph source (BSL 1.1, **insight only**) | master `196c1cf2` | `MemgraphCypher.g4` (constraint, edge index, hint grammar), `edge_type_property_index.hpp` (entry layout), `plan/cost_estimator.hpp` (hints as cost preference) |
| opencypher/openCypher | `677cbafa` | CIP2015-09-16 (type annotations `term :: TYPE`); no adopted CIP covers indexes, constraints or hints |
| RoaringBitmap/roaring (Apache-2.0) | v2.26.0, `roaring64/bsi64.go`, `roaringarray64.go` | BSI algorithms and the gaps in §5 |

openCypher defines no DDL and no hints. Every DDL and hint form below is therefore an extension. The TCK has no
index or constraint feature file (`docs/audit-2026-07-26-streams/s06-indexes.md`, verified), so the DDL is TCK-neutral.
The TCK risk lies in the `USING` grammar change (§4.1) and in result identity of every new access path.

## 1. Findings that change the task definitions

1. **#2202.** `graph/lpg/schema` is not wired into the engine: no `SetValidator` call exists in `cypher/` or
   `store/`. It is a closed-world, per-key schema (`Validate` returns `ErrUnknownProperty` for an unregistered
   key). A Cypher property-type constraint is per (label, property) and open-world. The constraint is therefore a
   new kind in `exec.ConstraintRegistry`, enforced at commit like NOT NULL. `graph/lpg/schema` stays unchanged.
2. **#2166.** `index.Change` has no edge-handle field. No `ChangeOp` exists for relationship deletion.
   `OpRemoveEdgeLabel` is constructed nowhere. Handles are global, monotone `uint64` values (0 = none). lpg has no
   handle-to-endpoints lookup. Raw Go-API `AddEdge` can create handle-less slots.
3. **#2165.** The skipped test was deleted in `5760e734` (#2617), and `docs/tck/DIVERGENCES.md` has no `USING`
   entry. Neo4j raises an error for an unfulfilled hint **only** when `dbms.cypher.hints_error=true`. By default a
   missing index or an unplannable join is a warning. A hint that is unusable by construction is always an error.
4. **#1712.** `writeSnapshotFullCore` no longer exists. Since rmp #2269, #2310 and #3144, all encoding happens in
   `snapshot.captureGraph`. That step is lock-free, reads at an MVCC instant, and is sequential by design: a forced
   GC at each component boundary bounds peak heap. `writeCaptureCore` only writes pre-serialised chunks and fsyncs
   them. The commit lock is not held during either phase.
5. **Shared.** Today an older binary would misread every new schema record silently. A new `ConstraintKind`
   would be enforced as NOT NULL. A new `IndexKind` would build a node btree on a relationship type. Every new
   schema record therefore needs a version gate that older builds refuse (§2.1).
6. **Shared.** The DDL parser (`cypher/ir/ddl_parser.go`) is hand-written. A DDL change needs **no** ANTLR
   regeneration. Only #2165 touches the ANTLR grammar.

## 2. Shared foundations

### 2.1 Schema-record versioning (WAL and snapshot)

| Artefact | Today | New |
|---|---|---|
| WAL op record | markers `0xFE` (v2) and `0xFD` (v3); frame version 4 | **marker `txn.OpRecordV4 = 0xFB`** on exactly the op records that carry a new schema record (type constraint now; relationship, lookup and BSI index records with their tasks). Its layout is byte-identical to v3; recovery decodes it as v3. Every other record keeps `0xFD`, and the WAL frame version stays 4 (decisions D6, Q2). |
| `txn.ConstraintKind` | 0 UNIQUE, 1 NOT NULL | **2 `ConstraintPropertyType`**; the body adds a trailing `uint16`-prefixed canonical type string (`txn.Op.PropertyType`) |
| `txn.IndexKind` | 0 hash, 1 btree | **2 `IndexKindRelHash`, 3 `IndexKindRelBTree`, 4 `IndexKindRelLookup`, 5 `IndexKindBSI`**. The kind byte encodes the entity, so the body layout is unchanged. |
| `constraints.bin` | format 1 | **format 2**: each record adds a `uint32`-prefixed type string, empty for kinds 0 and 1. Written only when a type constraint exists; otherwise format 1 is written byte-identically. |
| `indexdefs.bin` | format 1 | **format 2**: the kind byte takes the new values; layout unchanged. Written only when a new kind exists. |
| manifest | unchanged | no version bump: the component format words gate the change |

Reading old data: a version-5-capable build reads every frame version 2–5 and both component formats 1 and 2.
Format-1 components decode exactly as today.

Reading new data with an old build: an older build's `recovery.Decode` has no `0xFB` case, so the record reaches
its default branch and fails with `ErrUnsupportedRecordVersion`, which `tailErrIsOpenFatal` treats as fail-stop: the
store is refused, never misread. `ReadConstraints` and `ReadIndexDefs` of older builds reject format 2 as corrupted,
and `LoadSnapshotFull` returns that error, so the snapshot is refused too. A store with no new schema object
carries no `0xFB` record and no format-2 component and stays fully readable by older builds. Tested by
`store/recovery/op_record_v4_test.go`: the context switch `rejectOpRecordV4Key` makes a replay decode with the
pre-#2202 dispatch (`decodeWith(payload, false)`), and the open is refused with `ErrUnsupportedRecordVersion`.

Recovery decoders (`store/recovery`): `ConstraintRecord` gains `PropertyType string`. The graph's store-direct
constraint set keeps the type (`lpg.StoreConstraint.PropertyType`, `lpg.Graph.AddStoreConstraintTyped`), so the
engine's safety net, which auto-registers recovered constraints when the caller passed none, enforces the type too. `IndexRecord` keeps `Kind`,
and the engine maps the new kinds. The `constraintSet` key gains nothing: there is at most one type constraint per
(label, property) (D18).

### 2.2 Change fan-out for relationships (#2166, reused by #3200 only for node changes)

* `index.Change` gains `Edge uint64`, the per-instance handle; it is 0 for node changes. The struct grows from 64 to
  72 bytes. The `MaxBuildLogChanges` memory note (88 bytes per entry) is re-measured and its godoc updated.
* A new `ChangeOp` `OpRemoveEdge` carries `Node`, `Dst`, `Edge` and the relationship `Label`. It is emitted by every
  path that retires an instance: `DELETE r`, `DETACH DELETE`, `RemoveEdgeByHandle`, and the undo of a CREATE.
* `OpAddEdgeLabel` is emitted with `Edge` from `SetEdgeLabelByHandle`, the authoritative once-per-edge type hook.
  `OpSetEdgeProperty` and `OpDelEdgeProperty` carry `Edge` from the by-handle mutators
  (`cypher/api.go` `enqueueEdgePropertyChange` and its two call families).
* `ChangeFilter.Concerns` of node indexes ignores edge changes, as today. The pending-delta decline (rmp #2814)
  extends to relationship indexes through the same `Pending()` buffer.

### 2.3 DDL parser (one hand-written pass, no regeneration)

* `tokenise` additionally splits `[`, `]`, `<`, `>`, `|` and the `-` of a pattern arrow. Backtick-quoted identifiers
  are out of scope (reported in §9).
* A relationship pattern parser accepts `()-[r:T]-()`, `()-[r:T]->()` and `()<-[r:T]-()`. Direction is ignored, as
  in Neo4j.
* A type-expression parser covers the forms in §3.1.
* `parseIndexOptions` accepts `indexType: 'hash' | 'btree' | 'bsi'`.
* `IsDDL` gains the prefix `CREATE LOOKUP INDEX`.

### 2.4 Snapshot component table (#1712, used by the new index payloads)

`writeCaptureCore` repeats one block per component: write, fsync, `RemoveAll(tmp)` on error, `ctx.Err()`, and a
manifest entry. It becomes a table of `stagedComponent{name string; size int64; crc uint32; write func(io.Writer)
error}` built from the `Capture`, plus one executor. The executor runs the table sequentially (today's bytes and
order) or in parallel (§7.5). Manifest entries are appended in **table order**, never completion order, so the
manifest is byte-identical whichever executor runs.

## 3. #2202 — property-type constraints

### 3.1 Public surface

DDL. The first form is preferred by Neo4j 5 and shared by Memgraph:

```
CREATE CONSTRAINT [name] [IF NOT EXISTS] FOR (n:Label) REQUIRE n.prop IS :: <TYPE>
CREATE CONSTRAINT [name] [IF NOT EXISTS] FOR (n:Label) REQUIRE n.prop :: <TYPE>
CREATE CONSTRAINT [name] [IF NOT EXISTS] FOR (n:Label) REQUIRE n.prop IS TYPED <TYPE>
CREATE CONSTRAINT [name] ON (n:Label) ASSERT n.prop IS TYPED <TYPE> [IF NOT EXISTS]   -- legacy alias (Memgraph)
DROP CONSTRAINT name [IF EXISTS]                                                     -- unchanged
SHOW CONSTRAINTS [YIELD … | WHERE …]                                                 -- unchanged form
```

`<TYPE>` (Neo4j 5.9–5.11 set, decision D2) is one of:

* the scalars `BOOLEAN`, `STRING`, `INTEGER`, `FLOAT`, `DATE`, `LOCAL TIME`, `ZONED TIME`, `LOCAL DATETIME`,
  `ZONED DATETIME`, `DURATION`, `POINT`;
* `LIST<T NOT NULL>` for each scalar `T`;
* a closed union `T1 | T2 | …` of the above.

Neo4j's synonyms (`INT`, `BOOL`, `TIMESTAMP WITH TIME ZONE` and the like) are accepted and normalised. The persisted
and displayed form is canonical: Neo4j's spelling, union members in a fixed order, duplicates removed.

Rejected with a specific error:

* `NOT NULL` on the outer type;
* `ANY`, `NOTHING`, `NULL`, `MAP`, `NODE`, `RELATIONSHIP`, `PATH`;
* nested lists;
* relationship patterns (D3, node-only).

Semantics (Neo4j 5): a node carrying `Label` that **has** `prop` must hold a value of the type. An absent property
satisfies the constraint, so existence stays NOT NULL's concern. `LIST<T NOT NULL>` also accepts the empty list.
Lists cannot hold null (`exec.ErrNullListElement`).

Exported identifiers (D5, plus the Q1 carriers listed in §11):

* `ir.ConstraintPropertyType` (new `ConstraintKind` value); `ir.CreateConstraint.PropertyType string`;
* `exec.ConstraintPropertyType`; `txn.ConstraintPropertyType`;
* `cypher.ConstraintDef` gains `Kind ConstraintKind` and `PropertyType string`. `cypher.ConstraintKind` has
  `ConstraintKindUnique`, `ConstraintKindNotNull` and `ConstraintKindPropertyType`, numbered from 1: the zero
  value defers to `Unique`, so every existing `ConstraintDef` literal keeps its meaning.
* `recovery.ConstraintRecord.PropertyType`; `snapshot.ConstraintSpec.PropertyType`.

The type language is the internal package `internal/proptype` (`Parse`, `Type.String`, `Type.Accepts`). The
auto-generated name of a property-type constraint is `<label>_<property>_type`, following the existing
`_unique` and `_not_null` suffixes.

Errors:

* A violating write fails with `*exec.ConstraintViolationError{Kind: "PROPERTY TYPE", Detail: "<value type>
  is not <TYPE>"}`, which wraps `exec.ErrConstraintViolation`.
* CREATE over existing violating data fails with the same type, and nothing is registered.
* A second type constraint on the same (label, property) fails with `exec.ErrConstraintAlreadyExists`, whether
  the type is equal or different (D18).
* A name clash fails with `exec.ErrConstraintNameConflict`.

SHOW (D4): the constraint row has `type = "PROPERTY_TYPE"` (GoGraph vocabulary, `cypher/show.go`). A new
`propertyType` column (Neo4j 5 name) is added; it is `null` for UNIQUE and NOT NULL. `db.constraints()` gets the same
column.

### 3.2 Enforcement and ACID

* **Point.** Enforcement runs at commit, inside the visibility barrier, before the WAL fsync. It reads through
  `lpg.Graph.WriterViewOf` (the rmp #2350 rule), exactly like `touchedNodes.checkNotNullConstraints`. It is gated on
  a new `ConstraintRegistry.HasAnyPropertyType()` atomic.
* **Touched set.** Created nodes, nodes that gained a label, and nodes whose property was **set** (a non-null SET
  can now introduce a violation, which it cannot for NOT NULL). Recording a SET touch happens only while the gate
  is on, so a workload with no type constraint pays nothing.
* **Straddlers.** A transaction that began before the constraint and commits after it is validated through
  `exec.ConstraintRegistry.ValidateStraddler` / `straddleReader` (rmp #2936). That already covers property changes
  via the index buffer.
* **Atomic DDL.** CREATE takes the existing schema gate. It validates every live node of the label at one instant,
  then registers, records the definition, and commits the WAL frame. If the WAL commit fails,
  `unwindConstraintRegistration` (the existing path) runs. The checkpoint poison gate (rmp #1919) already covers
  constraint DDL.
* **Recovery.** Snapshot `constraints.bin` is merged with the WAL `OpCreateConstraint`/`OpDropConstraint` frames,
  last writer wins (`constraintSet`). The engine then re-registers. No reseed scan is needed because the check is
  stateless, as for NOT NULL.

## 4. #2165 — `USING` hints

### 4.1 Grammar (the only ANTLR change of the sprint)

Neo4j 5 places hints after a `MATCH` or `OPTIONAL MATCH` pattern and before `WHERE`. Forms:

```
USING INDEX [SEEK] v:LabelOrType(prop)          -- node or relationship; v's entity decides
USING SCAN v:LabelOrType
USING JOIN ON v [, v2 …]
```

`USING RANGE|TEXT|POINT INDEX` is rejected with a semantic error that names GoGraph's index kinds (D10).

Lexer: add `USING`, `INDEX`, `JOIN`, `SCAN`, `SEEK` after `COLLECT` and before `ID`. List all five in `symbol`, so
`MATCH (index) RETURN index` keeps parsing (the #2721 rule).

Parser: `matchSt : OPTIONAL? MATCH pattern (USING hintBody)* where?`, with the hint alternatives inlined. Rationale:

* `patternWhere` is shared with `EXISTS {}` and `COUNT {}`, which must not accept hints;
* a new rule would shift every rule index that `gen-patches.patch` pins.

`VisitMatchSt` reads `Pattern()` and `Where()` directly. After regeneration, `gen-patches.patch` is rebuilt with the
measured ATN state and decision offsets. The offsets are recorded in `cypher/parser/grammar/README.md`, as the five
prior entries were.

AST: `ast.Match.Hints []ast.Hint` and `ast.OptionalMatch.Hints`. `ast.Hint` is a closed interface implemented by
`*ast.IndexHint{Var, LabelOrType, Property string; Seek bool}`, `*ast.ScanHint{Var, LabelOrType}` and
`*ast.JoinHint{Vars []string}`. `String()` round-trips the text.

### 4.2 Semantics and failure behaviour (D9; mirrors Neo4j `2994b43b`)

| Condition | Neo4j | GoGraph design |
|---|---|---|
| Hinted variable not bound by that MATCH; property unused by any supported predicate on it (equality, range, `STARTS WITH`, `IN`, `IS NOT NULL`, inline map); predicate compares two properties; variable on an OPTIONAL-only path | `InvalidHintException`, `Statement.SemanticError` (42N76), always | `*cypher.HintError` wrapping `cypher.ErrInvalidHint`, at plan time; Bolt `Neo.ClientError.Statement.SemanticError` |
| Two leaf hints on one variable; hint on an already-bound variable | always an error | same `ErrInvalidHint` |
| No index matches (label or type, property) | warning `HintedIndexNotFound` (01N31); error `Schema.IndexNotFound` if `hints_error` | `Notification` `Neo.ClientNotification.Schema.HintedIndexNotFound`; with `EngineOptions.HintsError` an error wrapping `cypher.ErrHintedIndexNotFound` |
| Join cannot be planned | warning `JoinHintUnfulfillableWarning` (01N30); error if `hints_error` | `Notification` `Neo.ClientNotification.Statement.JoinHintUnfulfillableWarning`; with `HintsError` an error wrapping `cypher.ErrJoinHintUnfulfillable` |

A hint never changes a result multiset. It only selects among the result-identical plans the planner already
proves:

* `USING INDEX` forces the index access path for that variable, bypassing the selectivity gate
  (`rangeSeekMaxSelectivity`, `rangeSeekMinLabelPopulation`). The `DescribesSnapshot` proof and the pending-delta
  decline are **not** bypassed. When they fail, the operator falls back to its snapshot answer exactly as today, so
  the hint cannot cost correctness. `SEEK` additionally refuses a scan-shaped use.
* `USING SCAN` forces `NodeByLabelScan` (or `DirectedRelationshipTypeScan`) and disables every index path for that
  variable.
* `USING JOIN ON v` forces a `NodeHashJoin` at `v` (§4.3).
* `EngineOptions.Disable*` switches win over hints. A disabled path makes the hint unfulfilled, which produces the
  notification.

The plan cache key is the stripped query text (`f5ccd096`). Hints are part of that text, so hinted and unhinted
plans never share an entry.

### 4.3 `NodeHashJoin` (new operator, D11)

The scope is one connected MATCH path in which `v` is an interior node and each side can be planned from its own
leaf. Execution: build a hash table on node id from the smaller side (exact label counts), then probe with the
other side. The residual predicate is re-applied.

Relationship uniqueness across the two halves is checked with a residual `relationship ids distinct` filter, the
openCypher isomorphism rule inside one MATCH. EXPLAIN shows `NodeHashJoin`. When the shape does not qualify, the
hint is unfulfilled (§4.2).

### 4.4 Test artefacts named by the AC

`cypher/using_index_hint_test.go` gains real assertions: hinted vs unhinted Explain, notification, and error.
`docs/tck/DIVERGENCES.md` gains a resolved entry for hints (D17).

## 5. #3200 — bit-sliced integer index

### 5.1 Public surface (D12)

```
CREATE INDEX [name] [IF NOT EXISTS] FOR (n:Label) ON (n.prop) OPTIONS {indexType: 'bsi'}
DROP INDEX name [IF EXISTS]
SHOW INDEXES          -- type = "bsi", entityType = "NODE"
```

Exported identifiers:

* `ir.IndexTypeBSI`; `txn.IndexKindBSI`;
* new package `graph/index/bsi` with `bsi.Index`, `bsi.Binding`, `bsi.ErrSumOverflow`;
* `cypher.IndexDef.Kind IndexKind`, with `Hash` kept for compatibility.

The auto-generated name suffix is `_bsi`. Node scope only, `INTEGER` values only; floats and strings are out of
scope (TR).

### 5.2 Structure and the upstream gaps

The needed subset of `roaring64/bsi64.go` v2.26.0 is copied into `graph/index/bsi` (Apache-2.0; NOTICE entry with
repository, version and path). Wrapping is impossible because the planes are unexported. Each gap in the TR is
fixed as follows.

| Upstream gap (verified) | Fix |
|---|---|
| `Sum` count = `foundSet.GetCardinality()` | count = `|found ∧ eBM|` |
| `int64(card << j)` and `big.Int` narrowing | accumulate unsigned 128-bit (`math/bits.Mul64`/`Add64`) over sign-split candidate sets: `posSum` over `found ∧ eBM ∧ ¬sign`, `negSum` over `found ∧ eBM ∧ sign` |
| overflow wraps silently | the index's own `Sum` returns `bsi.ErrSumOverflow` when the exact total leaves int64. The planner reproduces the row path exactly (below). |
| `MinMax` on an empty set returns a sentinel | `MinMax` returns `(v, ok)`; `ok=false` maps to `NULL` |
| `SumBigValues` spawns one goroutine per plane | a sequential plane loop with no goroutines |
| "not thread safe" | immutable versions published through `atomic.Pointer`; writers serialised by a mutex no reader takes; godoc states the contract |
| `SetValue` via `math/big` | `uint64` two's-complement plane writes. Bit width grows with sign extension (the upstream algorithm). Backfill uses a bulk build per plane (`AddMany`). |

**Exact row-path identity of aggregates.** The row path's SUM checks overflow on each running sum, and AVG adds in
float64 in scan order. Both results are order-dependent. Because every prefix sum lies in `[negSum, posSum]`:

* SUM is served from the index only when `posSum ≤ MaxInt64` and `negSum ≥ MinInt64`, so no prefix can overflow.
* AVG is served only when both bounds are within `±2^53`, so every float64 prefix is exact.
* Otherwise the plan falls back to the row path, which then returns the identical value or the identical
  `ArithmeticOverflow` `EvalError`.

**Mixed types under one key.** The index keeps `others`: in-label nodes whose value is present but not INTEGER.

* A range or equality result is `BSI match ∪ others`, and the original predicate is always kept as a residual
  Filter. Float bounds are converted exactly (ceil/floor) when `|x| < 2^53`; otherwise, or for NaN, the path declines.
* An aggregate is served only when `others ∩ candidates = ∅`.
* `count(n.prop)` = `|candidates ∧ (eBM ∪ others)|`.

**Read path (D13, recommended option a).** An immutable base BSI plus an immutable, bounded delta: a sorted
`(node, value | tombstone)` run of at most 4096 entries. Both are published together as one `atomic.Pointer[version]`.

* A read computes on `base` restricted to `candidates \ delta.nodes`, then folds the delta entries in exactly.
* A commit batch copies the delta, which is O(delta) per commit.
* When the delta exceeds its bound, the committing writer folds it into a new base: planes are cloned only for
  the containers the delta touches.

Option b, per-commit roaring copy-on-write clones, relies on `roaringArray64.clone` mutating the source's
`needCopyOnWrite` flags. A spike under `-race` would have to prove that safe first.

**MVCC.** No versioned index. A read is valid only when `index.Manager.DescribesSnapshot(startTS)` holds; otherwise
the operator answers from the snapshot (rmp #2937). Inside a write transaction with a pending delta, the path
declines (rmp #2814).

### 5.3 Planner

* **Range.** `MATCH (n:L) WHERE <range or equality on n.p>` with a BSI index produces
  `NodeByIndexRangeScan` (D8: name reused; details show `index=<name> (bsi)`) over `CompareValue(found =
  label bitmap)` ∪ `others`, then the residual Filter. Gate: exact count `|match|` against the exact label count,
  the same rule as the btree (`rangeSeekMaxSelectivity`). When both a btree and a BSI index cover the pair, the
  btree serves the range seek and the BSI serves aggregates; a BSI serves range seeks only for a pair no btree
  covers (user decision, option a, after the §11 measurement).
* **Aggregation.** `MATCH (n:L) [WHERE <BSI-resolvable range on n.p>] RETURN agg(n.p) …` is served by a new
  single-row leaf `NodeIndexAggregation` (D8) when all of these hold:
  * no grouping key;
  * every aggregate is `sum`/`min`/`max`/`avg`/`count` over the same `n.p`;
  * no other reading clause;
  * the identity conditions of §5.2 hold at execution.

  Otherwise `EagerAggregation` (`agg_column_kernel.go`) runs as today. The kernels are reused for result boxing
  so that NULL and type semantics are shared.

### 5.4 Measurement plan (implementation phase, not this one)

Fixture: `1<<20` nodes, 50% carry the label, `GOGRAPH_FSYNC_LATENCY=off`, RAM drive for data, binaries and output
on `/Volumes/DataAUX`, old and new runs interleaved, `-count=10 -benchmem`, `benchstat`.

* **Distributions.**
  * uniform `[-2^20, 2^20)`;
  * Zipf (`math/rand/v2` `NewZipf`, s=1.1, v=1, imax=2^20, fixed seed);
  * low cardinality (16 distinct values);
  * a mixed-type variant (1% FLOAT under the key).
* **Read operations.** Range at 0.1%, 1%, 10% and 50%; range ∩ label; `sum`, `min`, `max`, `avg` and `count`, with
  and without a range. Each runs for the btree path, the BSI path and the scan.
* **Write maintenance.** `SET n.p = x` commits at batch sizes 1, 64 and 4096, with no index, a btree, and a BSI.
  Also measured: commit latency p50 and p99, and delta-fold cost and frequency.
* **Memory.** Bytes per indexed node from a pprof heap profile, plus the serialised size.
* **Concurrency.** Read throughput at 1, 8, 64, 256 and 1024 goroutines under one concurrent writer.

Differential tests (AC) compare every routed query with the btree and scan paths on random data, including
negatives, absent values, empty sets and the overflow edges.

## 6. #2166 — relationship-property and relationship-type index

### 6.1 Public surface

```
CREATE INDEX [name] [IF NOT EXISTS] FOR ()-[r:TYPE]-() ON (r.prop) [OPTIONS {indexType: 'hash'|'btree'}]
CREATE LOOKUP INDEX [name] [IF NOT EXISTS] FOR ()-[r]-() ON [EACH] type(r)      -- relationship-type index (D14)
DROP INDEX name [IF EXISTS]
SHOW INDEXES   -- entityType = "RELATIONSHIP"; type = "hash" | "btree" | "lookup"; properties = null for lookup
```

Direction in the pattern is accepted and ignored (Neo4j). Composite properties are rejected, as for nodes.

Auto names are `<type>_<prop>_rel_<hash|btree>` and `rel_type_lookup`. A collision returns `index.ErrIndexExists`;
the user can then name the index.

Exported identifiers:

* `ir.CreateIndex.Entity ir.EntityType` (`EntityNode`, `EntityRelationship`); `ir.IndexTypeLookup`;
* `txn.IndexKindRelHash`, `IndexKindRelBTree`, `IndexKindRelLookup`;
* `index.Change.Edge`, `index.OpRemoveEdge`;
* new package `graph/index/relprop` with `relprop.Index[V]` and `relprop.Binding[V]`;
* `cypher.IndexDef.Entity`.

### 6.2 Structure

* **Key and posting.** Keyed by value, like `graph/index/btree` and `hash`. A posting is an immutable, sorted
  slice of `(handle, src, dst)` triples, replaced whole on write (copy-on-write per key) and published by atomic
  store. The endpoints live in the entry because lpg has no handle-to-endpoints lookup; Memgraph `196c1cf2` stores
  `{value, from, to, edge, ts}` for the same reason. Parallel edges are distinct entries by handle.
* **Ordered variant.** Reuses the `bplus.go` copy-on-write tree with its lock-free reads (task #2683). The string
  tree and the float64 numeric companion mirror the node btree, so the planner's range builders apply unchanged.
* **Lookup index.** Holds one `roaring64` handle bitmap per type plus a handle → `(src, dst)` triple slice
  partitioned by type, both copy-on-write.
* **Handle-less slots.** Counted per index. A non-zero count makes the planner decline the seek, so results stay
  exact without inventing an identity.

### 6.3 Durability, backfill, recovery (storage-engine-auditor certification required by the AC)

* **DDL.** Same protocol as node indexes (`cypher/index_binding.go`):
  1. schema gate;
  2. `BeginBuild` with a `BuildResolver` that resolves by handle;
  3. backfill from `WalkEdgeHandlesAsOf` at one instant, reading type and property by handle;
  4. `FinishBuild` replays the concurrent-commit log and registers;
  5. `recordIndexDef`, then the version-5 WAL frame;
  6. unwind on WAL failure.
* **Backfill under concurrent writes.** Autocommit writers are excluded by the schema gate. Explicit transactions
  that commit in the window land in the `BuildLog`, which is bounded by `MaxBuildLogChanges`. On overflow the build
  returns `index.ErrIndexBuildOverflow` and nothing is registered.
* **Crash mid-backfill.** No WAL frame exists yet and the DDL was never acknowledged, so after recovery the index
  does not exist. A crash after the WAL fsync and before the acknowledgement means recovery rebuilds the index from
  its definition.
* **Checkpoint.** The definition set is read under the commit lock with the poison gate (rmp #1919) and written to
  `indexdefs.bin` format 2.
* **Recovery ordering.**
  1. snapshot graph components and the edgehandles component;
  2. `constraints.bin` and `indexdefs.bin`;
  3. WAL replay of graph frames, with schema frames accumulated last-writer-wins;
  4. edge-handle counter reseed;
  5. engine open: constraints registered, then every index rebuilt from the recovered graph;
  6. payload hydration where allowed (D7: none for the new kinds in this sprint).
* **Exact parity across checkpoint and reopen** is tested by comparing every posting before and after.

### 6.4 Planner

* **Seek.** When `r` is unbound, its endpoints are unbound, and a predicate on `r.p` (or an inline
  `{p: v}`) is covered, the plan leaf becomes `DirectedRelationshipIndexSeek` or `DirectedRelationshipIndexSeekByRange`
  (`Undirected…` for undirected patterns, which emits each instance in both orientations, as `Expand` does). The
  names follow Neo4j `LogicalPlan2PlanDescription.scala` (D8). The leaf binds `r`, `a` and `b`. Endpoint labels and
  any other conjuncts stay a residual Filter.
* **Gates.** The equality seek fires as the node equality seek does. A range uses the exact count against the
  exact `E(type)` from the count store (`graph/index/count`) with `rangeSeekMaxSelectivity`.
* **Type scan.** With a lookup index, `MATCH (a)-[r:T]->(b)` whose endpoints are unbound and unselective (no
  label on either side, or a label count above `E(T)`) becomes `DirectedRelationshipTypeScan`.
* **MVCC and pending deltas** are handled as in §5.2.

## 7. Concurrency

### 7.1 Read paths

* The relationship index uses copy-on-write tree and posting slices: one atomic load per structure and no lock.
* The BSI uses one `atomic.Pointer[version]` load per read; base and delta are immutable.
* The type-constraint check reads `HasAnyPropertyType` (an atomic) and the registry through the mechanism the NOT
  NULL lookup already uses.
* Readers never block writers, and writers block no reader.

### 7.2 DDL against in-flight transactions

* Autocommit writers are excluded by the schema gate for the duration of the DDL.
* Explicit transactions are handled as follows:
  * index builds use the `BuildLog` (§6.3), with `ErrIndexBuildOverflow` on saturation;
  * constraint creation validates straddlers at their commit (rmp #2936);
  * DROP takes the same gate and invalidates the plan cache (`ClearPlanCache`), as today.
* A query planned before a DROP and executed after it sees the catalog epoch change (`CatalogEpoch`) and replans.
  An index it already holds stays readable, because structures are immutable versions released by GC.

### 7.3 Write paths

* Index maintenance stays commit-time fan-out (`Manager.ApplyBatch`), called concurrently by committing goroutines
  under the manager's read lock.
* `relprop` posting replacement uses per-key copy-on-write with a per-key writer mutex.
* BSI version publication is serialised by one writer mutex per index. Commit batches amortise it. Its contention
  is measured at 1, 8, 64, 256 and 1024 writers before acceptance.

### 7.4 Hints

Hints are part of the plan. They hold no state and add no synchronisation.

### 7.5 #1712 parallel publish (D16)

* **Capability.** `fileSystem` gains an optional interface `concurrentWriter{ ConcurrentWriteSafe() bool }`.
  `osBackend` returns true. The DST `SimDisk` backend does not implement it, so it stays sequential and
  byte-reproducible under the same seed, which removes the 2026-06-24 blocker.
* **Bound.** `min(runtime.GOMAXPROCS(0), 4, len(components))` workers. Pool: a buffered-channel semaphore plus
  `sync.WaitGroup`; no new dependency (no `x/sync` in `go.mod`).
* **Errors.** The first error cancels a derived `context`. Every worker is joined before return. Then
  `RemoveAll(tmp)` runs once, and the first error by table order is returned. Workers check `ctx` before each
  component, and the caller's `ctx` cancellation takes the same path.
* **Invariants.** Every component fsync completes before the staging-directory fsync, the manifest and the
  publish rename (unchanged order). A crash mid-publish leaves the previous snapshot or no new one: the `.tmp` is
  never renamed. The watermark and WAL-truncation ordering is untouched (phase 3 is unchanged). goleak-clean by the
  join.
* **Capture-side encode (phase 1b)** stays sequential unless the measurement shows a peak-heap cost within the
  rmp #3144 bound (D16 b).

## 8. Open decisions for the user

Each decision lists options and a recommendation. They are to be put to the user one at a time.

| # | Decision | Options | Recommendation |
|---|---|---|---|
| D1 | #2202 syntax variants | a) the four forms of §3.1; b) only `IS ::`; c) `IS ::` and `IS TYPED` without the legacy `ON … ASSERT` alias | **a**: matches Neo4j 5 synonyms and the parser's existing legacy-alias policy |
| D2 | #2202 type set | a) Neo4j 5.11 set: scalars + `LIST<T NOT NULL>` + closed unions; b) scalars only; c) a plus Memgraph `MAP`/`ENUM` | **a**: GoGraph stores no maps as properties and has no ENUM |
| D3 | #2202 entity scope | a) node only; b) node and relationship | **a**: every existing constraint is node-only; relationship constraints are a separate task |
| D4 | #2202 SHOW shape | a) `type="PROPERTY_TYPE"` plus a new `propertyType` column; b) type string only, e.g. `PROPERTY_TYPE(INTEGER)` | **a**: Neo4j column name, no string parsing for clients |
| D5 | New exported identifiers | as listed in §3.1, §5.1, §6.1, §4.2 (`HintError`, `ErrInvalidHint`, `ErrHintedIndexNotFound`, `ErrJoinHintUnfulfillable`, `EngineOptions.HintsError`, `EngineOptions.DisableRelationshipIndexSeek`, `EngineOptions.DisableBitSliceIndex`, `index.Change.Edge`, `index.OpRemoveEdge`); a) additive only (keep `ConstraintDef.Unique`, `IndexDef.Hash`); b) replace the bools with kinds (breaking) | **a**: no caller breaks; v0.x SemVer still permits b later |
| D6 | Format bumps | a) WAL frame version 5 only on new schema frames, plus constraints.bin/indexdefs.bin format 2 written only when needed; b) global WAL version 5 for every frame (rmp #2048 precedent); c) new OpKinds with no version bump | **a**: older builds refuse exactly the stores that need it and keep reading the rest; c misreplays silently through the corrupt-op path |
| D7 | Payloads for the new index kinds | a) none: rebuild from the graph on open; b) serialise relprop and BSI payloads with hydration (rmp #2490) | **a** this sprint: indexes are derived, and hydration is a measured follow-up |
| D8 | EXPLAIN names | rel: a) Neo4j `DirectedRelationshipIndexSeek`, `…SeekByRange`, `Undirected…`, `DirectedRelationshipTypeScan`; b) GoGraph-style `RelationshipByIndexSeek`. BSI: c) reuse `NodeByIndexRangeScan` + new `NodeIndexAggregation`; d) `NodeByBitSliceRangeScan` + `BitSliceAggregation`. Join: `NodeHashJoin` | **a + c**: Neo4j names for new shapes; existing range name with the kind in the details |
| D9 | Hint failure | a) Neo4j default: semantic misuse always an error; missing index or unplannable join a warning `Notification`; `EngineOptions.HintsError` escalates; b) always an error; c) silently ignored (Memgraph) | **a**: verified Neo4j behaviour, and the notification channel already exists (`cypher/notification.go`) |
| D10 | Hint forms | a) `USING INDEX`, `USING INDEX SEEK`, `USING SCAN`, `USING JOIN ON`; typed `RANGE/TEXT/POINT` rejected; b) also accept `RANGE` mapped to btree or bsi | **a**: GoGraph has no RANGE/TEXT/POINT kinds |
| D11 | `USING JOIN` | a) new `NodeHashJoin` for the §4.3 shape; b) only steer the existing value hash join; c) parse only, always unfulfilled (fails the AC) | **a** |
| D12 | BSI declaration | a) `OPTIONS {indexType: 'bsi'}`; b) `OPTIONS {indexProvider: 'bsi-1.0'}`; c) a new keyword; d) chosen automatically for integer btree indexes | **a**: the existing `indexType` option already selects hash vs btree; d changes plans without the user asking |
| D13 | BSI read-path structure | a) immutable base + bounded delta overlay; b) per-commit roaring copy-on-write clone | **a**: bounded write cost, no reliance on roaring mutating its source; b only after a `-race` spike |
| D14 | Relationship-type index syntax | a) Neo4j `CREATE LOOKUP INDEX … ON [EACH] type(r)` (all types); b) Memgraph `CREATE EDGE INDEX ON :T` (per type); c) both | **a**: the DDL is grounded in Neo4j 5 everywhere else |
| D15 | Relationship property index syntax | a) Neo4j `FOR ()-[r:T]-() ON (r.p)` only; b) also Memgraph `CREATE EDGE INDEX ON :T(p)` | **a** |
| D16 | #1712 scope | a) parallel phase-2 write+fsync on the OS backend only (§7.5), kept only if it measures a win; b) a plus parallel capture-side encode of index payloads; c) close as superseded by rmp #2310/#3144 | **a** |
| D17 | #2165 AC artefacts | a) recreate the hint test with real assertions and add a resolved DIVERGENCES entry; b) amend the AC to drop both | **a** |
| D18 | Second type constraint on the same (label, property) | a) error `ErrConstraintAlreadyExists` (also for a different type); b) replace | **a** |
| D19 | Handle-less relationship slots | a) count them and decline the seek; b) index them under a synthetic identity | **a** |

## 9. Implementation order and shared passes

1. **Pass F (foundations, one code pass, one test pass):**
   * §2.1 versioning: txn kinds, WAL frame version 5, both component formats, recovery records;
   * §2.2 `Change.Edge` and `OpRemoveEdge` emission;
   * §2.3 DDL tokenizer, relationship pattern, type expression, options;
   * §2.4 the component table, sequential executor only.

   All of it lands in `store/txn`, `store/recovery`, `store/snapshot`, `graph/index`, `cypher/ir` and the
   mutator adapters.
2. **#2202.** Constraint kind, enforcement, straddle, SHOW. It depends only on F.
3. **#2166.** `graph/index/relprop`, lookup index, backfill, the planner leaves, then storage-engine-auditor
   certification of §6.3.
4. **#3200.** `graph/index/bsi`, range and aggregate routing, then the §5.4 measurements.
5. **#2165.** **One** ANTLR grammar edit and **one** regeneration for all five tokens. Hint resolution over every
   access path, which therefore comes after 3 and 4. `NodeHashJoin`. The two AC artefacts.
6. **#1712.** Parallel executor over the §2.4 table, which by then includes the new index components, plus its
   measurement.
7. **Close.** The crash/recovery battery and the full TCK, once each, because ACs of #2166, #3200, #2165 and
   #1712 name them.

Shared passes: F carries the whole on-disk and DDL change for the three index and constraint tasks at once. The
ANTLR regeneration happens once. The component table serves #2166, #3200 and #1712.

Reported, not in scope: the DDL tokenizer does not handle backtick-quoted identifiers (`tokenise`,
`cypher/ir/ddl_parser.go`).

## 10. Test plan per acceptance criterion (targeted; `make ci` is not run)

Every run uses `-race`, the RAM drive for graph data through `-exec "env TMPDIR=<ram>/<sub> GOTMPDIR=<ram>/<sub>"`,
and build artefacts on `/Volumes/DataAUX`.

| Task | AC | Proof (new tests) | Packages run |
|---|---|---|---|
| F | formats refuse and accept correctly | WAL v5 round trip; v4 reader refuses v5 (a fixture frame); constraints.bin and indexdefs.bin v1 still read byte-identically; v2 round trip | `store/txn`, `store/recovery`, `store/snapshot`, `store/wal` |
| #2202 | declare, enforce, list, drop | DDL parse table (all forms, synonyms, rejections); enforcement on CREATE, MERGE, SET, SET label, union and list types; SHOW and `db.constraints()` rows | `cypher/ir`, `cypher`, `cypher/exec` |
| #2202 | typed error | `errors.As` on `*exec.ConstraintViolationError` with Kind `PROPERTY TYPE`; whole transaction rolled back | `cypher` |
| #2202 | survives checkpoint and recovery | checkpoint + reopen + violating write rejected; WAL-only reopen; straddler test | `cypher`, `store/checkpoint` |
| #2202 | TCK green | full TCK at close (step 7) | `cypher/tck` |
| #2166 | create, drop, list | DDL and SHOW tests for property and lookup forms | `cypher/ir`, `cypher` |
| #2166 | durable with exact parity | posting dump equal before and after checkpoint + reopen, and after WAL-only reopen | `cypher`, `store/checkpoint` |
| #2166 | backfill correct on existing graph | backfill vs scan differential, including concurrent explicit-transaction commits during the build and `ErrIndexBuildOverflow` | `cypher`, `graph/index` |
| #2166 | parallel edges per handle | two and three parallel edges with distinct values; delete one instance; seek result per handle | `cypher` |
| #2166 | plans the access path, identical results | Explain names the new leaf; rapid differential vs scan (directed, undirected, inline map, ranges, deletes) | `cypher`, `graph/index/relprop` |
| #2166 | auditor certification | storage-engine-auditor on §6.3 and the implementation diff | — |
| #2166 | crash battery, TCK, `-race` | close (step 7); touched packages under `-race` | `internal/crashinject`, `cypher/tck` |
| #3200 | differential vs btree path | rapid: random data with negatives, absent values, empty sets, mixed types, overflow edges; every routed query equals btree and scan | `graph/index/bsi`, `cypher` |
| #3200 | benchstat on uniform, Zipf, low cardinality; write cost | §5.4 harness extending `graph/index/btree/bsi_eval_test.go` and a commit benchmark in `cypher` | measurement, not gating |
| #3200 | crash/recovery battery for the new index; TCK | close (step 7) | `internal/crashinject`, `cypher/tck` |
| #3200 | `-race` with concurrent read/write | readers at all §5.4 levels under a writer; delta-fold race test | `graph/index/bsi` |
| #2165 | parse and influence the plan via Explain | hinted vs unhinted Explain for each form; grammar identifiers test (`MATCH (index) RETURN index`, `MATCH (join) …`) | `cypher/parser`, `cypher` |
| #2165 | unsatisfiable hint behaviour | notification present; `HintsError` escalation; `ErrInvalidHint` cases of §4.2 | `cypher` |
| #2165 | hint never changes the multiset | rapid differential: hinted vs unhinted across seeds and shapes, including `NodeHashJoin` uniqueness | `cypher` |
| #2165 | skipped test asserts; divergence closed; TCK | `cypher/using_index_hint_test.go`; DIVERGENCES entry; full TCK at close | `cypher`, `cypher/tck` |
| #1712 | shorter checkpoint window at scale | real-disk measurement of publish duration, old vs new, `benchstat` (not RAM drive: fsync cost is the point) | measurement |
| #1712 | atomic: crash mid-encode leaves previous or nothing; tmp removed on error | injected write and fsync error in worker k; crashpoint inside parallel writes; `.tmp` absent after every error | `store/snapshot`, `store/checkpoint` |
| #1712 | watermark/truncation order unchanged; bounded goroutines | existing checkpoint ordering tests; goroutine-count assertion ≤ bound; goleak | `store/checkpoint` |
| #1712 | DST determinism | same-seed SimDisk runs byte-identical (sequential executor selected) | `internal/sim` targeted test |
| #1712 | crash battery, TCK, `-race` | close (step 7) | `internal/crashinject`, `cypher/tck` |

## 11. Changes during implementation

| Date | Change | Status |
|---|---|---|
| 2026-12-03 | User approved D1–D19 as recommended. | — |
| 2026-12-03 | **Backtick-quoted DDL identifiers** (the §9 note), added to #2202. `tokenise` keeps a backtick-quoted run inside its token with the quotes. `unquoteIdent` unquotes a name, label or key (a doubled backtick is one literal backtick; an unterminated run is an error). `propKeyFromAccess` splits on the last dot outside quotes. A quoted keyword is a name. Tests: `cypher/ir/ddl_backtick_test.go`. | built, tests green |
| 2026-12-03 | **Version gate mechanism (Q2 = a).** Op-record marker `txn.OpRecordV4` instead of WAL frame version 5; §2.1 updated. **The approved value 0xFC is already `wal.ControlRecordTag`** (store/wal/control.go), so recovery decoded every id-reservation control record as an op (measured: 8 `store/txn` and `store/recovery` tests failed). The marker is **0xFB**, the next unused payload tag; an older build refuses it through the same default branch. | built, tests green |
| 2026-12-03 | **Exported carriers beyond D5 (Q1 = a), #2202:** `txn.Op.PropertyType`, `txn.(*Tx).CreatePropertyTypeConstraint`, `txn.OpRecordV4`; `lpg.StoreConstraint.PropertyType`, `lpg.(*Graph).AddStoreConstraintTyped`; `exec.ConstraintInfo.Kind`, `exec.ConstraintInfo.PropertyType`, `exec.(*ConstraintRegistry).RegisterPropertyType`, `.UnregisterPropertyType`, `.PropertyTypeOf`, `.HasAnyPropertyType`, `.PropertyTypeProperties`, `.CheckPropertyType`, `.SetConstraintNameOfKind`, `exec.(*CreateConstraintOp).WithPropertyType`; `cypher.ConstraintKindUnique`, `ConstraintKindNotNull`, `ConstraintKindPropertyType`. New internal package `internal/proptype`. | built |
| 2026-12-03 | **Foundation pass F split by consumer.** The constraint half of §2.1 and the DDL tokenizer landed with #2202. The index-kind half of §2.1 (`IndexKind` values, `indexdefs.bin` format 2) and §2.2 (`Change.Edge`, `OpRemoveEdge`) land with #2166, their first user. §2.4 (component table) lands with #1712. This keeps each task's commit self-contained; the design's content is unchanged. | — |
| 2026-12-03 | **`db.constraints()` and SHOW CONSTRAINTS** gain a fifth column, `propertyType` (D4). It is null for UNIQUE and NOT NULL. | built, tests green |
| 2026-12-03 | **#2202 delivered.** Gates at this boundary: crash battery ok; TCK 3897/3897 scenarios, 16006/16006 steps; golangci-lint 0 issues. #2166, #3200, #2165 and #1712 are not started; their sections above are unchanged design. | stopped at task boundary |
| 2026-12-03 | **#2166 built — deviations from §2.2, §6.2, §6.3, §6.4, each internal or narrowing, none changing an approved format or name.** (1) **No `Change.Edge`:** an index re-reads EVERY instance of the changed (start, end) pair from the commit state and reconciles its entries ("per-pair reconciliation", `graph/index/relprop`), exact for parallel edges and idempotent; `OpRemoveEdge` carries the pair only, and relationship writes now also enqueue `OpAddEdgeLabel` from `SetEdgeLabelByHandle` and `OpRemoveEdge` from every removal path. (2) **Postings are handles in the existing `graph/index/btree` trees** (string keys and float64 keys, lock-free copy-on-write reads) plus a per-index handle → endpoints `sync.Map`, instead of triple-slices in a new tree: same lock-free read contract, no new ordered structure. Both `hash` and `btree` kinds use this structure; `hash` admits equality seeks only. (3) ~~Build under the exclusive barrier, no build log~~ — **withdrawn** after the storage audit (finding F5); see the audit row below. (4) **Planner scope:** one directed hop whose start node is the plan's first leaf (`AllNodesScan` or `NodeByLabelScan`), single type, no named path, no sibling relationship variables; undirected hops, `ExpandInto`, variable-length hops and write-path builds decline. The LOOKUP type scan fires only under a `Selection` (a predicate-free `MATCH ()-[r:T]->()` keeps `Expand`). (5) **Commit-time state:** `relprop.PairState`, implemented by the engine's commit-apply state, replaces the `index.EdgeState` sketched in §2.2. | built, tests green |
| 2026-12-03 | **Exported carriers beyond D5 (Q1 = a), #2166:** `index.OpRemoveEdge`; package `graph/index/relprop` (`Index`, `New`, `Binding`, `Instance`, `Resolver`, `PairState`, `Hit`, `Kind` with `KindHash`, `KindBTree`, `KindLookup`, and the index's methods); `txn.IndexKindRelHash`, `IndexKindRelBTree`, `IndexKindRelLookup`; `ir.EntityType` with `EntityNode`, `EntityRelationship`, `ir.CreateIndex.Entity`, `ir.IndexTypeLookup`; `exec.RelIndexHit`, `exec.RelIndexScanConfig`, `exec.DirectedRelationshipIndexSeek`, `exec.DirectedRelationshipIndexSeekByRange`, `exec.DirectedRelationshipTypeScan` and their constructors; `cypher.IndexDef.Kind`, `cypher.IndexKind` with `IndexKindHash`, `IndexKindBTree`, `IndexKindRelationshipHash`, `IndexKindRelationshipBTree`, `IndexKindRelationshipLookup` (numbered from 1, zero defers to `IndexDef.Hash`); `cypher.EngineOptions.DisableRelationshipIndexSeek`. `IndexDef.Entity` (§6.1) is not added: `IndexDef.Kind` names the entity. | built |
| 2026-12-03 | **indexdefs.bin format 2** written only when an index kind above 1 exists; relationship index CREATE frames carry `OpRecordV4`; DROP INDEX frames (by name) stay v3. SHOW INDEXES: `entityType` RELATIONSHIP; a LOOKUP index reports `labelsOrTypes` and `properties` null. Auto names: `<type>_<prop>_rel_<hash|btree>`, `rel_type_lookup`. | built, tests green |
| 2026-12-03 | **#2166 storage audit: NOT CERTIFIED; fixes F1–F6.** **F1** `commitApplyShards` also locks the shard of a relationship change's end node (unless private), so every commit that reconciles one unordered pair serialises and the later snapshot holds the earlier commit. **F2** the relationship seeks read the index FIRST and ask the snapshot proof after, discarding the hits and running the fallback on a decline. **F3** relationship removals and per-handle typings are queued whenever a change buffer exists; `index.Manager.Concerns` drops them when nothing is concerned (an explicit transaction can span a CREATE INDEX). **F4** the raw `lpg.Graph` edge mutators (and so `store/bulkimport`) refuse with `ErrIndexedRawWrite` while an edge-consuming index is registered or being built (`index.Manager.EdgeActive`, `index.EdgeConsumer`). **F5** relationship CREATE INDEX now uses the catch-up build protocol: the schema gate is held only to start the recording (`index.Manager.BeginEdgeBuild`, which records relationship changes resolved from each commit's state through `relprop.Index.Capture`) and again to register; the backfill runs with no gate, and `FinishBuild` replays the recorded pairs (idempotent re-reconciliation) under the manager's exclusive lock. **F6** unknown index kinds are refused: `recovery.Decode` fails stop with `ErrUnsupportedRecordVersion` for a CREATE INDEX kind above `IndexKindRelLookup`; `indexdefs.bin` rejects a kind above 4, or above 1 in format 1; `IndexDefsFromRecovery` skips (with a warning) a kind it does not know instead of reading it as a node btree. | built, tests green; re-audit CERTIFIED WITH CONDITIONS R1–R3 (row below) |
| 2026-12-03 | **Exported carriers beyond D5 (Q1 = a), audit fixes:** `index.Manager.BeginEdgeBuild`, `index.Manager.EdgeActive`, `index.EdgeConsumer`; `relprop.Index.ConsumesEdgeChanges`, `relprop.Index.Capture`, `relprop.Index.ApplyResolved`. | built |
| 2026-12-03 | **Re-audit conditions.** **R1 (#3225):** once the WAL DROP record is durable, `runDropIndex` unregisters through `index.Manager.DropIndex` and `ClearPlanCache` directly, with no cancellable operator, and reports success; a context that expires during the fsync no longer leaves the index registered. **R2 (#2166):** a relationship-index build log keeps ONE record per unordered pair, the latest (replay is last writer wins per pair, F1 orders the commits), so `MaxBuildLogChanges` bounds distinct pairs, not writes. **R3 (#2166):** the zero-transaction `WriteView.AddEdgeLabeledWithProperty` writes directly like its siblings instead of delegating to the refused raw mutator. | built, tests green |
| 2026-12-03 | **#3225** DROP INDEX is durable before it is published: the WAL DROP record commits while the index stays registered; only then does the index leave the manager (directly through `index.Manager.DropIndex`, re-audit R1). The definition is forgotten before the WAL commit (#F-STORE1 ordering) and restored if it fails. Node and relationship indexes. | built, tests green |
| 2026-12-03 | **#3226 REFUTED.** A Cypher node removal strips the node's labels and properties through the mutator choke points first, and those changes are queued whenever a change buffer exists, so a node deleted by a transaction that spans a CREATE INDEX leaves the new index. The straddle test is kept (`cypher/node_index_straddle_3226_test.go`); it fails if label removals are gated on the write-time index count. No code change. | refuted, test kept |
| 2026-12-03 | **#3200 built — deviations from §5.2 and §5.3, each internal, none changing an approved format or name.** (1) **Structure:** the node-id space is cut into parts of 2^16 ids (one roaring container); each part is an independent two's-complement BSI with its own plane count, and a delta fold rebuilds only the parts it touches. This is how "planes are cloned only for the containers the delta touches" is realised, since roaring64 exposes no container-level copy-on-write. (2) **Delta:** an immutable linked list, newest first, O(1) per write, resolved to newest states once per view (`sync.Once`), instead of a sorted run copied per commit: the Manager delivers per change, so a per-change O(delta) copy would cost up to 4096 entries per change. Bound and fold at 4096 are as designed. (3) **Sum:** `bsi.Sums` carries the exact 128-bit positive and negative parts; `Sums.Int64` returns `bsi.ErrSumOverflow`; `Sums.NoPartialOverflow` and `Sums.FloatExact` are the SUM and AVG identity conditions. (4) **Range memo:** the index keeps its last planner range result keyed on (view, lo, hi), so the seek gate's `RangeCount` and the scan's `Range` in one statement evaluate the range once. (5) **Index nested-loop join** keeps the btree point probe; `findBoundNumericRange` chooses the index for the range seek, the intersection seek and its EXPLAIN estimate (btree first since the decision row below). (6) **EXPLAIN:** the physical plan shows `NodeIndexAggregation (index=<name> (bsi))` over its fallback pipeline, and a BSI range seek's detail ends in `(bsi)`; the range detail carries no index name, as the btree's does not. (7) **Read path only:** the aggregation leaf is built on pinned-snapshot reads only; a writer's view has no snapshot, so its proof could never hold. (8) **No `EngineOptions` switch:** the differential compares separate engines holding a BSI, a btree and no index. | built, tests green |
| 2026-12-03 | **Exported carriers beyond §5.1 (Q1 = a), #3200:** `cypher.IndexKindBSI`; package `graph/index/bsi` beyond `Index`, `Binding`, `ErrSumOverflow`: `New`, `MaxDelta`, `Kind` with `Absent`, `Int`, `Other`, `State`, `View` (`Range`, `Others`, `HasOthers`, `Sum`, `MinMax`, `Count`), `Sums` (`Int64`, `NoPartialOverflow`, `FloatExact`), `U128` (`LE`), `IntRange`, and the index's methods (`Kind`, `BoundNode`, `View`, `Concerns`, `Apply`, `ApplyInState`, `ApplyResolved`, `Set`, `Load`, `Range`, `RangeCount`); `exec.IndexAggregateSource`, `exec.NodeIndexAggregation`, `exec.NewNodeIndexAggregation` and its methods (`AtSnapshot`, `FellBack`, `PlanDetail`, `PlanChildren`). | built |
| 2026-12-03 | **#3200 durability = definition only (D7).** CREATE INDEX of kind `txn.IndexKindBSI` (5) is framed with `OpRecordV4`; `indexdefs.bin` accepts kind 5 in format 2 only; recovery and `indexdefs.bin` refuse kinds above 5. `bsi.Index` implements no `index.Serializer`, so no payload is checkpointed and recovery rebuilds the index from the graph. Attribution: `THIRD_PARTY_NOTICES` (RoaringBitmap/roaring v2.26.0, `roaring64/bsi64.go`, Apache-2.0). | built, tests green |
| 2026-12-03 | **Profile corpus gap from #2166 closed with #3200.** `TestProfile_DerivedCorpusCoversEveryRenderableOperator` failed on the three relationship-index operators since #2166 (not run at that boundary) and on `NodeIndexAggregation`. A `schema-indexes` corpus arm over a Cypher-written graph (relationships with handles), with a relationship-property index, a LOOKUP index and a BSI index, and six corpus queries now reach all four. The db-hits census records `NodeIndexAggregation` as unknown ("?"), the rows-removed census as silent. | built, tests green |
| 2026-12-03 | **#3200 measurement (§5.4), base f5ccd096 vs new, interleaved, n=5, `GOGRAPH_FSYNC_LATENCY=off`; raw output in `/Volumes/DataAUX/cache/u28/`.** Shared arms (scan, btree, writes without a BSI): no regression. **Aggregates:** the BSI answers sum/min/max/avg/count over 2^19 :L nodes in 1.3–2.0 ms against 177–190 ms on the btree path (−98.9 to −99.3 %), and under a 10 % range in 5.7–24.0 ms against 118–123 ms. With 1 % FLOAT values under the key the identity rule declines and the result equals the scan's. **Selective range seeks:** the BSI is slower than the btree at every distribution: uniform 0.1 % 2.08 ms vs 0.54 ms, Zipf 0.1 % 9.6 ms vs 0.19 ms, low-cardinality 0.1 % 9.5 ms vs 6.5 ms. It is still −90 to −98 % against the scan. A BSI range costs O(n · planes / 64); a btree range costs O(log n + k). **Write maintenance** (SET, 2^16-node label): batch 4096 7.75 ms with a BSI, 10.27 ms with a btree, 6.34 ms with no index; batch 64 p99 1.51 ms with a BSI against 0.57 ms with a btree, the cost of the delta fold every 4096 changes. **§5.3's rule that the BSI wins ranges when both kinds cover a pair is refuted for the selective ranges the seek gate admits;** resolved by the row below. Not run: the §5.4 memory and 1–1024-goroutine read items. | measured |
| 2026-12-03 | **Range-seek preference (user decision, option a).** When a btree and a BSI cover the same (label, property), `findBoundNumericRange` returns the btree companion for the range seek, the intersection seek and the EXPLAIN estimate; the BSI serves range seeks only when no btree covers the pair, and serves aggregates (`NodeIndexAggregation`) in both cases. The logical EXPLAIN detail `(bsi)` follows the same rule. Test: `TestBSIIndex_BTreeServesRangesWhenBothExist` (fails with the previous BSI-first order). §5.3 updated. | built, tests green |
| 2026-12-03 | **#2165 built — grammar (§4.1).** One edit, one regeneration: tokens `USING`, `INDEX`, `JOIN`, `SCAN`, `SEEK` (94–98) after `COLLECT`, all five in `symbol`; `matchSt` spells `pattern (USING …)* where?` inline. The index form takes an optional symbol before `INDEX` so `USING RANGE|TEXT|POINT INDEX` parses and the visitor refuses it with a message naming GoGraph's kinds (D10). ATN states +39 and decisions +6 after `matchSt`; `gen-patches.patch` regenerated from the raw output and verified to reproduce `cypher/parser/gen/` byte for byte; offsets recorded in `cypher/parser/grammar/README.md`. | built, tests green |
| 2026-12-03 | **#2165 built — semantics and deviations from §4.2–§4.3, none changing an approved name or behaviour class.** (1) **Preparation pass** (`cypher/hints.go`, compile time, plan not yet published): the translator lifts WHERE above the whole pattern, so for a hinted variable only, the deterministic conjuncts that read it alone move down onto its leaf (the hinted property's first); a hinted node that is the destination of a single edge is re-rooted onto that edge (the mirror the translator emits for the reversed pattern); a hinted relationship gets its conjuncts (index) or a `true` Selection (scan) directly above its Expand. All moves are result-identical within a chain of plain Expands; the pass stops at any other operator. (2) **`USING JOIN ON v`** is planned as a Selection over a plain Apply: the left arm is the plan up to the hop into v, the right arm scans the far end of the path and walks the later hops reversed, binding v as `__join_v`; the Selection holds `id(v) = id(__join_v)`, `id(l) <> id(r)` for every left and right relationship (isomorphism across the arms), and the chain's conjuncts that read both. No new IR node: the builder recognises the Selection and builds `exec.NodeHashJoin` on the arm with the smaller exact leading-scan count; with `DisableHashJoin` the Selection runs as written and the hint is unfulfilled. Only a single-variable join is planned. (3) **IS NOT NULL**: GoGraph has no index-scan operator, so `USING INDEX` whose only predicate is `IS NOT NULL` is valid but unfulfilled (notification), and `USING INDEX SEEK` on it is `ErrInvalidHint`. (4) **Disjunctions of equalities** count as an IN list for validation. (5) **Hinted variables keep their path**: the anchor swap, the min-label re-anchor, the label intersection, the index nested-loop join (inner arm) and the columnar expand chain decline a hinted variable; a node `USING SCAN` is fulfilled when its leaf is a label scan of the hinted label. (6) **Notifications** carry severity WARNING, category HINT; `HintedIndexNotFound` also reports an index that exists but no access path can use in that plan. (7) `ErrHintedIndexNotFound` wraps `index.ErrIndexNotFound` (Bolt `Neo.ClientError.Schema.IndexNotFound`); `ErrInvalidHint` and `ErrJoinHintUnfulfillable` render as `cypher: SemanticError.…` (Bolt `Statement.SemanticError`). (8) The logical renderers (`ExplainLogical`, `ExplainTable`) do not apply the hint gate bypass; `Explain` (the physical plan) is the hint-aware view. | built, tests green |
| 2026-12-03 | **Exported carriers beyond §4.1 (Q1 = a), #2165:** `ast.Hint`, `ast.IndexHint`, `ast.ScanHint`, `ast.JoinHint`, `ast.Match.Hints`, `ast.OptionalMatch.Hints`; `cypher.HintError` (fields `Hint`, `Reason`; `Unwrap`), `cypher.ErrInvalidHint`, `cypher.ErrHintedIndexNotFound`, `cypher.ErrJoinHintUnfulfillable`, `cypher.EngineOptions.HintsError`; `exec.NodeHashJoin`, `exec.NewNodeHashJoin`, `(*exec.NodeHashJoin).WithByteBudget`; the regenerated `gen` constants and accessors (`CypherLexerUSING` … `CypherLexerSEEK`, `MatchStContext.USING`, `INDEX`, `SCAN`, `JOIN`, `SEEK`, …). | built |
| 2026-12-03 | **#3227 fixed (found in #2166, reported from #2165).** (1) The relationship index access path matches through stacked Selections: `relIndexSite` takes a Selection over any Selections over the Expand, offers the conjunction of all their predicates to `chooseRelSeek`, and re-applies the inner Selections as filters above the access path; before, a far-endpoint Selection (`(b:B)`) between a WHERE and its Expand hid the relationship predicate, so the inner Selection planned a type scan instead of the property seek. (2) Both columnar expand recognisers (`tryBuildColumnarExpandFilterChain`, the expand arm of `tryBuildColumnarAggSource`) decline when `relIndexPathApplies`: the LOOKUP type scan of an unlabelled leaf was pre-empted by the columnar chain. The #2166 guards are unchanged (read-path switch, planner hints, unresolved instances, selectivity gate, snapshot proof and fallback). Test: `cypher/rel_index_columnar_3227_test.go`. | built, tests green |
| 2026-12-03 | **#1712 measured, no significant win, reverted (D16a).** Built as designed (§2.4 component table, §7.5 executor: min(GOMAXPROCS, 4, components) writers on the OS backend only, the simulated disk sequential, cancel and join on error with one staging removal, earliest error by table order, encoding unchanged) and tested green (writer bound, error path, publish atomicity with a component failing part-way, executor byte identity, goleak). A/B on a real disk (`/Volumes/DataAUX`, external volume, not the RAM drive): `BenchmarkPublishCapture` (WriteCapture of a capture taken outside the loop), base 0b43adda vs new, interleaved, 5 runs each, `-benchtime 5x`: 50k accounts 202.4 ms → 181.4 ms (~, p=0.095), 200k accounts 630.0 ms → 577.3 ms (~, p=0.421); allocs +17% / +25%. Run-to-run spread on the base (176–283 ms, 573–767 ms) exceeds the difference. The code was reverted; the tree is unchanged by #1712. | measured, reverted |
| 2026-12-29 | **`graph/index/relprop` describes an index and holds none (rmp #3616).** Since the paged engine (D645) the store keeps the relationship indexes and serves their seeks; the entries, the maintenance from changes, the seeks and the build-log capture of §6 are removed. `index.Manager.BeginEdgeBuild`, `EdgeActive` and `index.EdgeConsumer` stay, without a caller. | built |
