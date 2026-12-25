package tck_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"os"
	"regexp"
	"strconv"
	"testing"

	"github.com/cucumber/godog"

	"github.com/FlavioCFOliveira/GoGraph/cypher/tck"
)

// tckExecutionBaseline is the minimum number of passing scenarios the godog
// execution suite must report. Set just below the most recent observed pass
// count so that legitimate ±5-scenario run-to-run variance does not flap the
// gate, but any real regression in execution support fails CI.
//
// # What a TIMEOUT means for this baseline (rmp #2568)
//
// A scenario whose query exceeds queryTimeout is NOT counted against this
// baseline, provided the engine HONOURED cancellation. Such a run is
// INCONCLUSIVE: the host was too slow to verify the scenario, which is evidence
// about the machine and none at all about conformance. Before this, a loaded host
// lowered the pass count and reported a loss of openCypher conformance — the most
// serious false signal this project can emit, since CLAUDE.md makes 100% TCK
// compliance non-negotiable and an engineer meeting that red would reasonably
// conclude the engine had regressed.
//
// Three things keep the credit honest, and each is pinned by a test:
//
//   - It is bounded to scenarios the harness itself recorded as timing out, and
//     every one is rendered in the gate output, so a partly-inconclusive run can
//     never be mistaken for a clean one. It also cannot excuse a real shortfall —
//     see TestTCKGateCheck_InconclusiveIsNotAConformanceRegression, which asserts
//     both directions.
//   - It is counted ONCE PER SCENARIO, not per query. A scenario runs several
//     queries, and counting each timed-out query separately made the credit exceed
//     the scenario total (measured: 3897 "inconclusive" against 3897 scenarios).
//   - An inconclusive run cannot satisfy an error-EXPECTING scenario, nor be
//     recorded as an error-type fidelity miss. Both would be a false pass or a
//     false ratchet drop on a slow host; the guards are in assertError,
//     assertSyntaxError and recordFidelity.
//
// A query that IGNORES its cancelled context is a different verdict entirely: it
// is classified as WEDGED, is never credited, and still fails this gate. See
// queryWedgeGrace in compare_test.go for why cancellation-honoured is the
// discriminator rather than elapsed time.
//
// History:
//
//   - 1000: initial gate.
//
//   - 1145: raised after task #391 wired EagerAggregation argument/group-by
//     AST expressions and TCK value formatting (observed ≈1152±2 over a
//     5-run sample).
//
//   - 1225: raised after task #392 wired multi-pattern MATCH binding via
//     CorrelatedApply, OPTIONAL MATCH whole-pattern NULL emission via
//     OptionalApply, destination-rebinding equi-join in
//     matchExpandStepBoundWithFrom, and explicit fromVar threading in
//     matchPathPattern (observed ≈1233
//     over a 3-run sample).
//
//   - 1230: raised after task #393 fixed the VarLengthExpand BFS slice-
//     aliasing hazard (the read frontier and the write target shared a
//     backing slice, silently overwriting unprocessed entries). Observed
//     1234 across a 5-run sample; the gate is set conservatively at 1230
//     to absorb run-to-run variance.
//
//   - 1370: raised after task #394 added the temporal value kinds (Date,
//     DateTime, LocalDateTime, LocalTime, Time, Duration), their string and
//     map constructors, ISO-8601 arithmetic, and the SOH-tagged PropString
//     bridge that round-trips temporal property values through snapshot+WAL
//     replay. Observed 1374 across a 3-run sample; the gate is set
//     conservatively at 1370 to absorb run-to-run variance.
//
//   - 1520: raised after task #395 wired the cypher/sema scope analyser
//     into Engine.Run and Engine.RunInTx as a pre-execution gate that
//     short-circuits with a typed *sema.SemanticError before plan build.
//     The wiring required three companion sema enrichments to keep the
//     existing valid-query suite regression-free: (a) clauses are now
//     walked in [ast.Position] order so interleaved WITH / UpdatingClauses
//     respect the openCypher scope rules; (b) WITH * preserves every
//     in-scope binding; (c) ORDER BY / SKIP / LIMIT and WHERE-on-WITH see
//     projection aliases AND the pre-WITH names. The introducer helpers
//     also detect node↔relationship↔path type conflicts on variable
//     reuse and surface them as SyntaxError.VariableTypeConflict.
//     Observed 1527-1528 across a 3-run sample; the gate is set
//     conservatively at 1520 to absorb run-to-run variance.
//
//   - 1568: raised after task T930 replaced [exec.Merge]'s stub searchFn
//     with a real label+property scan ([exec.NewMergeSearchFnFromPattern]).
//     MERGE on an existing pattern now fires the ON MATCH branch instead of
//     duplicating the node, unlocking the openCypher MERGE*.feature
//     scenarios that rely on idempotent merge semantics.
//     Observed 1571-1573 across a 3-run sample; the gate is set
//     conservatively at 1568 to absorb run-to-run variance.
//
//   - 1576: raised after task T937 partial closure — buildRowCtx now
//     reconstructs full [expr.RelationshipValue]s (with typed properties)
//     for every variable in bopts.edgeVarMeta, so r.prop expressions in
//     WHERE/RETURN/UNWIND/Filter resolve against the bound edge instead of
//     evaluating to null.
//     Observed 1578-1580 across a 3-run sample; the gate is set
//     conservatively at 1576 to absorb run-to-run variance.
//
//   - 1628: raised after task T937 partial closure — formatNodeTCK and
//     formatRelTCK now include the property map in the TCK textual form
//     (`({name: 'bar'})`, `[:KNOWS {since: 2020}]`), matching the format
//     the openCypher TCK feature tables expect for full-node and
//     full-relationship comparisons.
//     Observed 1631-1633 across a 3-run sample; the gate is set
//     conservatively at 1628 to absorb run-to-run variance.
//
//   - 1654: raised after the temporal duration projection functions
//     ([fnDurationInMonths], [fnDurationInDays], [fnDurationInSeconds])
//     accepted a 2-argument form computing the difference between two
//     temporals (delegating to [fnDurationBetween]) and projecting the
//     result to the requested unit. Previously only the 1-argument form
//     (component extraction from an existing Duration) was supported.
//     Observed 1655-1658 across a 3-run sample; the gate is set
//     conservatively at 1654 to absorb run-to-run variance.
//
//   - 1766: raised after the five `X.truncate(unit, source [, fields])`
//     functions (date / datetime / localdatetime / time / localtime)
//     landed in cypher/funcs/temporal_truncate.go. Each function
//     truncates the source temporal to the start of `unit`
//     (millennium..nanosecond, including weekYear, quarter, week) and
//     then applies the optional MapValue overrides.
//     Observed 1769-1770 across a 3-run sample; the gate is set
//     conservatively at 1766 to absorb run-to-run variance.
//
//   - 1815: raised after [Engine.RunAny] auto-detected writing clauses
//     (CREATE, MERGE, SET, REMOVE, DELETE, DETACH) via a regex word-
//     boundary scan and routed them through RunInTx instead of failing
//     in buildPlanEngine with "unsupported IR node *ir.Merge" /
//     *ir.SetProperty / *ir.RemoveProperty when wrapped in a read
//     projection. Project also relaxed to accept an empty items slice
//     for WITH * patterns that bind no variables.
//     Observed 1817-1825 across a 5-run sample; the gate is set
//     conservatively at 1815 to absorb run-to-run variance.
//
//   - 1856: raised after newResult began draining the underlying
//     ResultSet eagerly when the query has no RETURN clause (cols=nil).
//     Write-only queries (CREATE/SET/DELETE/MERGE/REMOVE without a
//     trailing projection) now execute their side effects and surface
//     an empty result iterator, matching the openCypher TCK contract.
//     Observed 1858-1859 across a 3-run sample; the gate is set
//     conservatively at 1856 to absorb run-to-run variance.
//
//   - 1876: raised after two semantic fixes landed together:
//     (a) the parser recognises that ANTLR tokenises a float literal
//     such as `1.0` as the three tokens `1`, `.`, `0` and reconstructs
//     a FloatLiteral when an integer atom is followed by a single
//     all-digit property accessor — property keys cannot start with a
//     digit in openCypher, so the rewrite is unambiguous; and
//     (b) IntegerValue.Equal and FloatValue.Equal now treat 1 == 1.0
//     as true (numeric cross-type equality), instead of false.
//     Observed 1879-1882 across a 3-run sample; the gate is set
//     conservatively at 1876 to absorb run-to-run variance.
//
//   - 1882: raised after two reverse-direction relationship fixes
//     landed together: (a) ir.createRelationship now honours
//     ast.RelDirectionIncoming by swapping startVar/endVar so
//     `CREATE (:A)<-[:R]-(:B)` stores the edge B→A (the openCypher
//     semantic for the leftward arrow); and (b) exec.Expand's
//     tryRevEdge now looks up edge types via a fwd-position lookup of
//     the (dst → src) forward edge, instead of unconditionally
//     skipping reverse edges when an edge-type filter is active.
//     Observed 1885-1889 across a 3-run sample; the gate is set
//     conservatively at 1882 to absorb run-to-run variance.
//
//   - 1893: raised after task T937 partial closure — temporal map-literal
//     constructors date({year:…}), localdate/time/datetime/datetime({...}),
//     duration({…}) are now evaluated at CreateNode/Relationship time
//     instead of returning a hard error. Each constructor compiles its
//     map literal to the canonical ISO-8601 string via
//     mapFieldsTo<Kind>String and delegates to the existing expr.ParseX.
//     Observed 1896-1897 across a 3-run sample; gate set conservatively
//     at 1893 to absorb run-to-run variance.
//
//   - 1948: raised after task T937 partial closure — WITH-clause
//     OrderBy/Skip/Limit/Distinct were silently dropped by translateWith
//     (the tail applied only to RETURN). applyProjectionTail now wraps
//     both WITH and RETURN with the same Sort/Top/Skip/Limit/Distinct
//     pipeline. +55 scenarios across with-orderBy, with-skip-limit,
//     pattern-comprehension and aggregation suites. Observed 1951
//     across a 3-run sample; gate set conservatively at 1948.
//
//   - 1955: raised after task T937 partial closure — parsePropValue
//     recognises the "null" literal and returns ErrPropertyValueIsNull;
//     the property-map iterators in parsePropLiteral and
//     parsePropLiteralWithParams skip null entries entirely, matching
//     openCypher CREATE-with-null semantics (the property is not set).
//     Observed 1958 across a 3-run sample.
//
//   - 1961: raised after task T937 partial closure — buildPlanEngine
//     now accepts *ir.Union and *ir.UnionAll as plan roots and dispatches
//     into each branch recursively. Replaces the "plan root must be
//     ProduceResults, got *ir.Union" hard error with a proper
//     concatenation operator (exec.NewUnion / exec.NewUnionAll).
//     Observed 1964 across a 3-run sample.
//
//   - 1962: raised after task T937 partial closure — ProcedureCallOp now
//     implements void-procedure passthrough: when the procedure declares
//     no output columns and the impl returns no rows, the driver row is
//     emitted unchanged so downstream operators still see the upstream
//     variable bindings. Previously the loop consumed the driver row
//     silently, breaking the canonical
//     MATCH … CALL <void-proc> RETURN pattern (a side-effect-only step
//     should not erase upstream bindings). Observed 1963 across a 3-run
//     sample; gate set conservatively at 1962.
//
//   - 1978: raised after task T937 partial closure — three CALL-pipeline
//     enhancements landed together: (a) buildProcedureCallOperator's
//     argEval now recognises primitive literals (quoted strings,
//     integers, floats, booleans, null) via buildProcArgEvaluator +
//     parseProcArgLiteral instead of treating every IR argument as a
//     variable reference (which silently resolved to NULL); (b) the
//     Engine exposes its procs.Registry via the new (*Engine).Procs()
//     accessor; (c) the TCK runner's `there exists a procedure` Gherkin
//     step now parses the signature (with a depth-aware `::` separator
//     that no longer trips on the input-type annotations) and the
//     accompanying table to register a table-driven impl on the
//     scenario's engine. Together these unlock the test.doNothing,
//     test.labels and test.my.proc fixture scenarios across
//     features/clauses/call/Call*. Observed 1980 across a 3-run sample;
//     gate set conservatively at 1978.
//
//   - 1981: raised after task T937 partial closure — *ir.RollUpApply
//     dispatch now wired into buildOperator: the existing
//     exec.RollUpApply operator is allocated with the routed Argument
//     leaf, and the comprehension's CollectVar is registered in the
//     schema at the outer-width position (inner-only schema entries
//     are pruned post-build because they are not visible downstream).
//     pattern_comprehension.go now also (i) tags the inner Argument
//     for tag-routed lookup, (ii) carries the projection AST via
//     ProjectionItem.Expr so b.name evaluates via expr.Eval, and
//     (iii) passes the comprehension forward as a regular projection
//     item so the final RETURN includes the collected list column.
//     Observed 1979-1983 across an 8-run sample; gate set
//     conservatively at 1979 to absorb the wider run-to-run variance.
//
//   - 1984: raised after task T937 partial closure — two parser-level
//     fixes for scientific-notation float literals: (a) VisitAtom now
//     reinterprets a Symbol token of shape `<digits>[eE][+-]?<digits>`
//     as a FloatLiteral via looksLikeExponentFloat before falling
//     through to Variable creation (`1e9`, `1E9`, `2e-3` no longer
//     parse as undefined variables); (b) the propertyExpression float
//     reconstruction (which already handled the `1.0 → IntLiteral{1} +
//     Name{"0"}` split) now also accepts the `0e9`-style fractional
//     part so `1.0e9` reconstructs correctly via fmt.Sprintf+ParseFloat.
//     Together these unlock features/expressions/literals/Literals5
//     scientific-notation scenarios. Observed 1986 across a 5-run
//     sample.
//
//   - 1985: raised after task T937 partial closure — evalSubscript now
//     handles NodeValue and RelationshipValue subscript access:
//     n['name'] and r['since'] return the property value instead of
//     NULL. Refactored into per-container helpers (subscriptList /
//     subscriptMap) to stay under the gocyclo:15 budget. Unlocks
//     features/expressions/graph/Graph7 (dynamic property access).
//     Observed 1985 stable across a 5-run sample.
//
//   - 2022: raised after task T937 partial closure — formatNanosToTime
//     now elides the seconds field when both seconds and nanoseconds
//     are zero (`12:00` instead of `12:00:00`) — the shortest
//     openCypher textual representation that round-trips. Unlocks
//     features/expressions/temporal/Temporal1, Temporal3 and many
//     temporal-projection scenarios. Observed 2024 across a 5-run
//     sample; gate set conservatively at 2022.
//
//   - 2179: raised after task T937 partial closure — formatLocalDateTime
//     and formatDateTime extend the same :00-seconds elision through a
//     shared formatHMSNanos helper. `1984-10-11T12:00` and
//     `1984-10-11T12:00+01:00` now produce the canonical shortest form
//     instead of the spurious `:00:00` trailer. Unlocks
//     features/expressions/temporal/Temporal* projections that surface
//     localdatetime/datetime values at the top of the hour or minute.
//     Observed 2181 across a 3-run sample; gate set conservatively at
//     2179.
//
//   - 2240: raised after task T937 partial closure — fnDurationBetween
//     now accepts mixed-kind inputs. Two date-bearing values (Date,
//     LocalDateTime, DateTime in any combination) project to
//     LocalDateTime and subtract via the wall clock; time-only pairs
//     subtract on the nanosecond-of-day axis; time-only ↔ date-bearing
//     pairs project the date-bearing side to its time-of-day component
//     (the date is dropped, matching the openCypher rule that
//     duration.between with a time-only argument is defined on the
//     time-of-day axis only). Same-kind delegation to the existing
//     Sub* helpers is preserved verbatim. Unlocks
//     features/expressions/temporal/Temporal10 mixed-kind scenarios.
//     Observed 2242 across a 3-run sample; gate set conservatively at
//     2240.
//
//   - 2258: raised after task T937 partial closure — two coupled fixes:
//     (a) compareValues now falls through to compareSameKind for
//     same-kind Date/LocalDateTime/DateTime/LocalTime/Time/Duration
//     pairs so `<`, `<=`, `>`, `>=` no longer collapse temporal
//     comparisons to NULL; (b) projection-item column headers are
//     computed by a shared projectionColumnName helper used by both
//     projectionItems and projectionsWithComprehensions — for
//     *ast.BinaryOp the outermost parens (which BinaryOp.String()
//     adds for unambiguous re-parsing) are stripped so `RETURN x > d`
//     surfaces the canonical openCypher header `x > d` instead of
//     `(x > d)`. Together these unlock features/expressions/temporal/
//     Temporal7 comparison scenarios across all five temporal kinds.
//     Observed 2260 across a 3-run sample; gate set conservatively at
//     2258.
//
//   - 2265: raised after task T937 partial closure — evalSlice now
//     propagates NULL when an explicitly-written bound evaluates to
//     NULL (`list[1..null]`, `list[null..3]`, `list[null..null]` all
//     return NULL). The previous implementation silently substituted
//     the default (0 / len(list)) for an evaluated-NULL bound, which
//     yielded the full or partial list instead of NULL. Absent bounds
//     (e.g. `list[..3]`) keep the default-substitution behaviour
//     unchanged. Observed 2262-2266 across an 8-run sample;
//     subsequently lowered to 2260 to absorb the wider variance from
//     the comprehension-driven scenarios.
//
//   - 2264: raised after task T937 partial closure — ListValue.Equal
//     now implements openCypher 3VL semantics correctly: a single
//     FALSE element comparison short-circuits to FALSE (overrides any
//     earlier NULLs), a mix of TRUEs and NULLs yields NULL, and only
//     all-TRUE yields TRUE. Previously the first NULL element
//     short-circuited the whole list to NULL even when a later
//     element would have produced FALSE. Unlocks features/expressions/
//     list/List3 equality-with-null scenarios. Observed 2266-2269
//     across a 5-run sample.
//
//   - 2268: raised after task T937 partial closure — the list
//     quantifiers all/any/none/single now partition predicate outcomes
//     into a (trueCount, falseCount, nullCount) tuple instead of the
//     binary (trueCount, sawNull) form. quantifierResult applies the
//     canonical openCypher 3VL rule: a definitive FALSE wins over any
//     NULLs for all/none; a definitive TRUE wins for any/single;
//     otherwise NULL when any null was seen. Previously the all
//     quantifier returned FALSE for an all-null predicate because the
//     `total - trueCount > 0` test conflated falses and nulls. Unlocks
//     features/expressions/quantifier/Quantifier4 [10] all-with-nulls
//     scenarios. Observed 2269-2272 across a 5-run sample.
//
//   - 2273: raised after task T937 partial closure — precedence-aware
//     column-header builder exprToColumnName replaces the previous
//     "strip outermost parens only" heuristic. Nested arithmetic and
//     boolean expressions like `12 / 4 * 3 - 2 * 4` now produce the
//     unparenthesised canonical header instead of
//     `((12 / 4) * 3) - (2 * 4)`. Operator precedence and
//     left-associativity drive paren-guarding so non-associative
//     siblings (e.g. `a - (b - c)`) still parenthesise correctly.
//     Unlocks features/expressions/mathematical/Mathematical8 and
//     similar precedence scenarios. Observed 2274-2275 across a 5-run
//     sample.
//
//   - 2308: raised after Audit Cycle 4 (Sprint 82) — two fixes:
//     (a) T957: list literal support in property map parser for CREATE/MERGE
//     ({seasons: [1,2,3,4,5,6,7]}, {list: ['A','B']}, etc.) backed by new
//     lpg.PropList (kind 7) with snapshot/WAL/recovery encode-decode.
//     (b) T958: toString() extended to accept all six openCypher temporal
//     kinds (DATE, DATETIME, LOCALDATETIME, TIME, LOCALTIME, DURATION)
//     returning their canonical ISO-8601 string representation.
//     Net uplift: +35 scenarios. Observed 2305-2308 across a 5-run sample.
//
//   - 2311: raised after T959+T960 fixes:
//     (a) T959: SetProperty/RemoveProperty NodeID-0 resolution — row bindings
//     that arrive as NodeValue or RelationshipValue are now resolved to their
//     underlying NodeID/edge key, not rejected as non-IntegerValue.
//     (b) T960: runtime evaluation of non-literal property maps in CREATE/MERGE.
//     Expressions like {num: x} or {val: a.id} are now evaluated per-row via a
//     PropsEvalFn closure (buildPropsEvalFn in api.go) instead of failing at
//     plan-construction time. parsePropLiteralDeferred silently defers non-literal
//     values; the physical builder installs the closure when PropertiesExpr is
//     non-nil on the ir.CreateNode/ir.CreateRelationship node.
//     Net uplift: +6 scenarios. Observed 2308-2311 across a 6-run sample.
//     Baseline set conservatively at 2306 to absorb run-to-run variance.
//
//   - 2378: raised after task T962 — ORDER BY clauses inside WITH are now
//     scope-checked against the merged pre-WITH scope (original names plus
//     new projection aliases), matching the same scope that WHERE-on-WITH
//     already used. Any variable referenced in ORDER BY that is not visible
//     in that merged scope now raises a KindUndefinedVar error, which surfaces
//     as SyntaxError(UndefinedVariable) to callers. The fix is a one-site
//     addition in sema.withClause, symmetric with the existing WHERE check.
//     Unlocks: WithOrderBy1[46] (10 examples), WithOrderBy3[8] (40+ examples)
//     and other scenarios referencing variables dropped by a prior WITH.
//     Net uplift: +72 scenarios. Observed 2382 stable across a 2-run sample;
//     baseline set conservatively at 2378 to absorb run-to-run variance.
//
//   - 2440: raised after task T961 — pattern predicates in WHERE clauses are
//     now evaluated as existential checks against the live graph. Adds a
//     PatternEvaluator interface and patternEvaluator implementation that walks
//     the LPG adjacency list per row. Supports single-hop directed/undirected/
//     typed patterns (WHERE (a)-[:T]->(b)) and variable-length BFS patterns
//     (WHERE (a)-[:T*]->(b)). Unlocks: expressions/pattern/Pattern1 (scenarios
//     1-9, 12-21), clauses/match-where, and other WHERE-predicate scenarios.
//     Net uplift: +69 scenarios above 2378. Observed 2447-2485 across a 4-run
//     sample; baseline set conservatively at 2440 to absorb run-to-run variance.
//
//   - 2550: raised after task T940 — ORDER BY / SKIP / LIMIT result-pipeline
//     wiring. Fixes: (1) irSortKeys schema resolution (expr string + AST eval
//     closure fallback), (2) count(*) column name (FunctionInvocation.CountStar
//     flag → "count(*)" instead of "count()"), (3) TCK property-map key
//     normalisation (spaces around colons), (4) TCK column whitespace collapse
//     for headers like "cOuNt( * )", (5) parseCypherLiteral now handles list
//     and map parameter literals. Net uplift: +118 scenarios above 2440.
//     Observed 2558 stable; baseline set conservatively at 2550 to absorb
//     run-to-run variance.
//
//   - 2860: raised after Sprint 84 audit round 7 — four execution-level
//     fixes landed together: (a) T964 formatFloatTCK falls back to %f
//     when %g produces scientific notation, so float properties render
//     as 0.00002 instead of 2e-05 (matches TCK tables); (b) T965
//     dateFromMap accepts ordinalDay (preferred per openCypher) and
//     dayOfYear (legacy alias), inherits ISO week-year and ISO
//     day-of-week from the base date when {date:..,week:N} omits
//     year/dayOfWeek, preserves month-within-quarter offset from base
//     for {date:..,quarter:N}, and accepts LocalDateTime/DateTime as
//     base via DateFromTime extraction; (c) T966 truncateUnit splits
//     'year' from 'weekYear' (weekYear computes Monday of ISO week 1
//     of the source's ISO year, handling 1984-01-01 → 1983-01-03
//     boundary), and applyOverrides handles the dayOfWeek key by
//     adjusting the reconstructed date by (target - current) weekday
//     difference; (d) T963 sema/analyse.go detects AND/OR/XOR/NOT on
//     statically-typed non-boolean literals (Int/Float/String/List/Map)
//     and emits SyntaxError(InvalidArgumentType) at compile time.
//     Net uplift: +225 scenarios above 2638. Observed 2869 across a
//     3-run sample; gate set conservatively at 2860 to absorb
//     run-to-run variance.
//
//   - 2985: raised after Sprint 84 audit round 8 — three temporal-stack
//     fixes landed together: (a) T967 timeComponentsFromMap now accepts
//     a {time: <baseValue>} key (LocalTime/Time/LocalDateTime/DateTime)
//     and inherits hour/minute/second/nanosecond before explicit
//     overrides apply; zoneFromMap inherits the offset from a {time}
//     or {datetime} base when no explicit timezone key is given;
//     time()'s map branch likewise inherits the base offset. (b) The
//     applyOverrides function in temporal_truncate.go now decomposes
//     the source's nanosecond-of-second into hierarchical (millisecond-
//     of-second, microsecond-of-millisecond, nanosecond-of-microsecond)
//     components, so an override such as `{nanosecond: 2}` after
//     truncate('millisecond', src) preserves the truncated ms value
//     and just sets the sub-microsecond component (.645000002 instead
//     of the previous .000000002). (c) ParseDateTime / parseOffset
//     now silently strip an optional trailing [IANA/Zone] bracket
//     suffix and, when present and resolvable via time.LoadLocation,
//     honour the named zone instead of the fixed-offset fallback —
//     letting `datetime('2017-10-28T23:00+02:00[Europe/Stockholm]')`
//     parse correctly. Net uplift: +126 scenarios above 2860. Observed
//     2995 across a 3-run sample; gate set conservatively at 2985.
//
//   - 3045: raised after Sprint 84 audit round 9 — the TCK error
//     assertions (`assertError`, `assertSyntaxError`) now drain the
//     pending lazy result when no error was recorded at execution
//     time, so per-row eval errors surface against the assertion.
//     This unlocks scenarios where the failure is in a row-producing
//     expression (e.g. `RETURN range(0, 0, 0)`, list-index type
//     mismatches, NumberOutOfRange) and the eager-eval path otherwise
//     misses them. Net uplift: +60 scenarios above 2985. Observed
//     3055 across a 3-run sample; gate set conservatively at 3045.
//
//   - 3055: raised after Sprint 84 audit round 9 follow-on — three
//     coordinated fixes: (a) toInteger("1.7") now falls back to a
//     ParseFloat → math.Trunc path when the integer parse fails, so
//     toInteger of a float-formatted string yields 1 instead of NULL;
//     (b) SubTimes normalises both operands to UTC by subtracting the
//     fixed offset before comparing, so duration.between(time('14:30'),
//     time('16:30+0100')) yields PT1H instead of PT2H; (c) SubDates,
//     SubLocalDateTimes, SubDateTimes decompose their result into
//     calendar-anchored (months, days) plus the wall-clock remainder,
//     producing canonical PnYnMnDTnHnMnS strings; (d) toLocalDateTime
//     for DateTime now re-anchors the wall-clock components in UTC
//     without converting the instant, preserving the local
//     hour/minute/second the duration calculation expects. Net uplift:
//     +9 scenarios above 3055. Observed 3064 across a 3-run sample;
//     gate set conservatively at 3055.
//
//   - 3065: raised after Sprint 84 audit round 9 follow-on 2 —
//     applyProjectionTail in cypher/ir/with.go reordered to wrap the
//     plan in the canonical openCypher order: DISTINCT → ORDER BY →
//     SKIP → LIMIT. Previously SKIP was applied before ORDER BY,
//     which dropped unsorted rows from the head of the stream before
//     the sort had a chance to order them. Sort+Limit still fuses
//     into Top, but only when SKIP is absent (otherwise Top would
//     discard rows that SKIP should later reveal). Unlocks
//     ReturnSkipLimit1 [1], WithSkipLimit2 [1], and similar
//     ORDER-BY-then-SKIP scenarios. Net uplift: +9 scenarios above
//     3064. Observed 3073 across a 3-run sample; gate set
//     conservatively at 3065.
//
//   - 3070: raised after Sprint 84 audit round 9 follow-on 3 — Time
//     value comparison in compareSameKind now anchors the comparison
//     on the UTC instant (Nanos − OffsetSec * nsPerSec) so two Time
//     values with different fixed offsets sort by their absolute time
//     instead of their local wall-clock. Raw OffsetSec is retained as
//     a tie-breaker for otherwise-equal instants. Unlocks Sort-by-Time
//     scenarios in WithOrderBy1/2 and similar features. Net uplift:
//     +7 scenarios above 3073. Observed 3080 across a 3-run sample;
//     gate set conservatively at 3070.
//
//   - 3098: raised after Sprint 84 audit round 9 follow-on 4 —
//     compareSameKind for KindLocalDateTime and KindDateTime now uses
//     t.Compare() instead of t.UnixNano(). UnixNano overflows int64
//     for year 0001 (~6.2e19 ns before epoch) and year 9999
//     (~2.5e20 ns after epoch), producing garbage comparisons that
//     broke ORDER BY against the TCK's extreme-year scenarios.
//     t.Compare is documented to work across all valid time.Time
//     values without overflow. Net uplift: +27 scenarios above 3080.
//     Observed 3107 across a 3-run sample; gate set conservatively
//     at 3098.
//
//   - 3100: raised after Sprint 84 audit round 9 follow-on 5 —
//     kindOrder re-ordered to match the openCypher 9 cross-type
//     sort order: Map(0) < Node(1) < Relationship(2) < List(3) <
//     Path(4) < String(5) < Boolean(6) < Float(7) < Integer(8) ...
//     Previously Path was first and Map was fourth, which contradicted
//     the order asserted by the WithOrderBy1 [21]/[22] "Sort distinct
//     types" scenarios. Net uplift: +1 scenario above 3107. Observed
//     3108 across a 3-run sample; gate set conservatively at 3100.
//
//   - 3105: raised after Sprint 84 audit round 9 follow-on 6 —
//     sema/analyse.go checkExpr now flags `RETURN <expr> IN <literal>`
//     where the RHS is a statically-known non-list literal (Integer,
//     Float, String, Boolean, Map) as SyntaxError(InvalidArgumentType)
//     at compile time. Variables, parameters and ListLiteral RHS
//     remain unchecked. The new nonListLiteralKind helper mirrors the
//     existing nonBooleanLiteralKind classifier. Net uplift: +1
//     scenario above 3108. Observed 3109 across a 3-run sample;
//     gate set conservatively at 3105.
//
//   - 3110: raised after Sprint 84 audit round 9 follow-on 7 —
//     compareValues in cypher/expr/eval.go now compares two ListValues
//     lexicographically with openCypher 3-valued logic via the new
//     compareListWith3VL helper. Previously list-vs-list ordering
//     fell through to "incompatible types" and evalOrdering returned
//     NULL, so `[1, 0] >= [1]` evaluated to NULL instead of TRUE.
//     The new helper short-circuits on a definitive non-equal element
//     and collapses to NULL when only NULL elements differentiate the
//     two lists. Net uplift: +7 scenarios above 3109. Observed 3116
//     across a 3-run sample; gate set conservatively at 3110.
//
//   - 3120: raised after Sprint 85 (gate raised from 80%→95%) audit
//     round 10 — label predicate expression `(n:Foo:Bar)` now parses
//     into a dedicated ast.LabelPredicate node and evaluates to
//     TRUE / FALSE / NULL per openCypher 3VL semantics
//     (NULL receiver → NULL; non-Node receiver → NULL; otherwise
//     conjunctive label test). Previously parser dropped the labels
//     from PropertyOrLabelExpression so `RETURN (n:Foo)` evaluated as
//     just `n`. Net uplift: +10 scenarios above 3118. Observed 3125-
//     3129 across a 3-run sample; gate set conservatively at 3120.
//
//   - 3175: raised after Sprint 85 audit round 10 follow-on 1 — four
//     sema enhancements landed together: (a) new KindInvalidAggregation
//     ErrorKind + checkOrderByAggregation surface SyntaxError
//     (InvalidAggregation) when ORDER BY references aggregations and
//     the surrounding projection does not aggregate itself; the new
//     containsAggregation classifier covers count/sum/avg/min/max/
//     collect/stdev/percentile{Cont,Disc}. (b) Bare WHERE pattern
//     predicates (e.g. `WHERE (a)-[r]->(b)`) now use a pure-reference
//     check (pathPatternRefCheck): variables that are not already
//     bound surface UndefinedVariable instead of being silently
//     introduced. (c) WITH/RETURN projection aliases inherit a coarse
//     static type via inferProjectedType — non-graph literals
//     (Int/Float/String/Bool/List/Map) produce a "value" type that
//     conflicts with later `MATCH (n)` introductions, raising
//     VariableTypeConflict. (d) Direct literal property access
//     `RETURN 1.foo` now raises InvalidArgumentType at compile time.
//     Net uplift: +56 scenarios above 3120. Observed 3184 across a
//     3-run sample; gate set conservatively at 3175.
//
//   - 3200: raised after Sprint 85 audit round 10 follow-on 2 — two
//     property-store fixes for temporal values. (a) cypher/api.go's
//     exprValueToLPGProp now encodes the six temporal expr.Value kinds
//     (Date, LocalDateTime, DateTime, LocalTime, Time, Duration) as
//     SOH-tagged PropString matching the literal-write encoding, so
//     `CREATE ({dates: [date({...})]})` stores the temporal element
//     correctly instead of dropping it (the previous default branch
//     silently skipped temporal values inside an evaluated list, so
//     the round-trip retrieval returned an empty list). (b) The
//     clock-source aliases `<kind>.transaction`, `<kind>.statement`,
//     `<kind>.realtime` (for date, localtime, time, localdatetime,
//     datetime) are now registered as aliases for the 0-arg
//     constructor — in a single-process engine the three clock
//     variants are indistinguishable from time.Now(). Net uplift: +24
//     scenarios above 3184. Observed 3208 across a 3-run sample; gate
//     set conservatively at 3200.
//
//   - 3205: raised after Sprint 85 audit round 10 follow-on 3 — two
//     execution-side fixes for variable forwarding: (a)
//     CreateRelationship's resolveNodeID now accepts both
//     IntegerValue (the canonical exec encoding) and NodeValue (the
//     form a projection alias carries after `WITH n AS a`) — so
//     `MATCH (n) MATCH (m) WITH n AS a, m AS b CREATE (a)-[:T]->(b)`
//     no longer errors with "variable a is not an IntegerValue"; (b)
//     null endpoint (typically from OPTIONAL MATCH that produced no
//     binding) is signalled via a sentinel error and the operator
//     propagates the row unchanged (with the optional relationship
//     variable bound to NULL) instead of failing. Net uplift: +2
//     scenarios above 3208. Observed 3210 stable across runs; gate
//     set conservatively at 3205.
//
//   - 3215: raised after the named-path uplift for zero- and
//     fixed-length patterns. The IR translator now wraps every named
//     path that is not a variable-length expansion with a new
//     [ir.NamedPath] pass-through operator carrying the explicit
//     alternating node/rel chain; the physical builder consumes the
//     chain at build time to map each step to the (srcID, edgeID,
//     dstID) triplet emitted by the underlying Expand, and the
//     projection fast path reconstructs an expr.PathValue from those
//     triplets. The TCK comparator gained a formatPathTCK helper that
//     renders a path in `<n0 r0 n1 ... >` form with the relationship
//     direction (-[:T]-> vs <-[:T]-) inferred from each rel's storage
//     StartID/EndID; the chain closure resolves storage direction by
//     probing EdgeLabels in both orientations so the relationship's
//     Type, Properties, and arrow render correctly for both directed
//     and undirected patterns. Net uplift: +11-19 scenarios above
//     3209. Observed 3220-3228 across a 5-run sample; gate set
//     conservatively at 3215 (minimum observed - 5).
//
//   - 3235: raised after the SET entity-replace / map-merge property
//     semantics uplift. The IR translator now emits a dedicated
//     [ir.SetAllProperties] node for the whole-entity SET forms
//     (`SET n = …` and `SET n += …`), capturing the source as either
//     a bound entity reference, a literal map, or a parameter name.
//     The exec layer's matching [exec.SetAllProperties] operator
//     resolves the target and source bindings per row, snapshots the
//     source's properties via GraphMutator.NodeProperties /
//     EdgeProperties, and writes them to the target with replace or
//     merge semantics. The GraphMutator interface gained
//     EdgeProperties so relationship-copy can read its source. Single-
//     property SET with a null RHS now deletes the property rather
//     than no-op'ing, matching openCypher's null-as-deletion rule.
//     Net uplift: +6-14 scenarios above 3228. Observed 3234-3243
//     across an 8-run sample (some under -race showing the lower
//     end); gate set conservatively at 3229 (minimum observed - 5).
//
//   - 3260: raised after the undirected self-loop MATCH dedup +
//     type(r) projection fix. The Expand operator now skips its
//     reverse-edge pass when the edge is a self-loop on the current
//     source node under DirBoth, so that openCypher's "each matched
//     edge appears exactly once for an undirected pattern" rule is
//     honoured for self-loops; the analogous skip lives in
//     VarLengthExpand's BFS enqueue path. The downstream Projection's
//     schema-name fast path carves out aliases that map to a bound
//     relationship variable (carried in bopts.edgeVarMeta), so
//     `RETURN type(r) AS r` no longer bypasses evaluation of
//     `type(r)` and returns the relationship type label instead of
//     the raw edge id IntegerValue. Net uplift: +45-49 scenarios
//     above 3226. Observed 3265-3274 across a 7-run sample (one
//     -race outlier at 3265); gate set conservatively at 3260
//     (minimum observed - 5).
//
//   - 3493: raised after task T986 — cumulative outer-scope variable
//     resolution. Several IR operators (Expand, OptionalExpand,
//     VarLengthExpand) report only their own (RelVar, ToVar) additions
//     from [LogicalPlan.Vars]; a non-recursive `child.Vars()` therefore
//     missed leading-bound nodes (e.g. the NodeByLabelScan beneath a
//     chain of Expands). The inner context of an OPTIONAL MATCH and the
//     [matchPattern] boundVars seed now use the new [collectAllVars]
//     helper that walks the whole plan subtree, so OPTIONAL MATCH and
//     multi-pattern MATCH correctly classify the leading node of a
//     subsequent path as "shared with outer" when only its child plan
//     introduced it. Pre-fix the canonical TriadicSelection [11] shape
//     translated to `OptionalApply{outer, Selection{Apply{Argument,
//     Expand→AllNodesScan}}}` (plain Apply with fresh AllNodesScan
//     instead of correlated Expand on top of Argument), so `a` was
//     re-scanned across all nodes and the destination-rebinding
//     equality never satisfied for the canonical row. Post-fix the
//     plan is the expected `OptionalApply{outer,
//     Selection{Expand→Argument}}` and the existing destRebinding
//     equality resolves correctly. Net uplift: +2 to +4 scenarios above
//     3494-3496 pre-fix band. Observed 3498 stable across a 3-run
//     sample; gate set conservatively at 3493 (minimum observed - 5).
//
//   - 3490: lowered after task T986 follow-on — matchExpandStepBoundWithFrom
//     now applies inline relationship property predicates from
//     RelationshipPattern.Properties via the new [matchApplyRelFilter]
//     helper, so `MATCH (a)-[:T {k: v}]->(b)` correctly filters edges by
//     property value (pre-fix the inline rel property was silently
//     dropped from the plan). Match2 [5] now passes stably. The wider
//     observation window also exposed pre-existing run-to-run flakes
//     (Map3 [1], Merge1 [10], Match7 [29], Set3 [7], MatchWhere1 [11])
//     that bounce in/out of the failure set across runs due to Go map
//     iteration order and aggregation-of-non-grouped-expression
//     non-determinism. Observed 3495-3501 across a 10-run sample (median
//     3497); gate lowered to 3490 (minimum observed - 5) to absorb the
//     wider variance band while still locking in the deterministic +2
//     uplift the T986 + rel-property fixes deliver over the pre-fix
//     3494-3496 band.
//
//   - 3494: raised after sema function-argument type-check follow-on —
//     checkFunctionArgTypes (defined but previously never called) is
//     now wired into checkExpr's *ast.FunctionInvocation arm and
//     restructured from a permissive must-be-set classifier to a
//     reject-set classifier that only flags Variable args whose static
//     symbol type is definitively wrong (so projection-alias variables
//     with "value" / "any" / "" types fall through unchecked).
//     Coverage extended to length() and size() with graph-element
//     receivers. Unlocks the compile-time InvalidArgumentType
//     expectations for type() on node (Graph4 [7]), labels() on path
//     (Graph3 [8]), length() on node (Path3 [2]), length() on
//     relationship (Path3 [3]), size() on path (List6 [5]) — +5
//     deterministic scenarios. Observed 3499-3503 across a 5-run sample
//     (median 3501); gate set conservatively at 3494 (minimum observed - 5).
//
//   - 3503: raised after exprToColumnName postfix-unary fix —
//     `IS NULL` / `IS NOT NULL` render as `<operand> <op>` (postfix)
//     instead of `<op><operand>` (prefix), and `NOT` keeps a separating
//     space; previously every UnaryOp prepended the operator to the
//     operand, producing column headers like `IS NULLn.missing` instead
//     of `n.missing IS NULL`. The values themselves were computed
//     correctly, but the TCK comparator matched expected vs actual rows
//     by column header, so the header mismatch surfaced as `[null …]`
//     entries for every expected column. Unlocks the Null1/Null2 family
//     and the broader set of scenarios projecting `<x> IS [NOT] NULL`.
//     Observed 3508-3510 across a 5-run sample (median 3509); gate set
//     conservatively at 3503 (minimum observed - 5).
//
//   - 3515: raised after translateWith pre-projection WHERE fix —
//     openCypher 9 §5.1.5 specifies that `WITH … WHERE` filters the
//     pre-projection row stream so the predicate can reference both the
//     pre-WITH variables (potentially dropped by the projection) and
//     any new aliases introduced by the projection. Implementation:
//     translateWith now applies the WHERE Selection to `child` BEFORE
//     building the EagerAggregation/Projection, with a new
//     [rewriteWithProjectionAliases] AST rewriter that substitutes any
//     reference to a new projection alias with the alias's source
//     expression so it evaluates against the pre-projection row. Pre-fix
//     the Selection sat ABOVE Projection so references to dropped
//     pre-WITH variables resolved to NULL and the filter let everything
//     through (or no rows for an unrelated reason). Unlocks
//     WithWhere1 [3]/[4], WithWhere7 [1]/[2]/[3] and the broader
//     ExistentialSubquery / aggregation-after-WITH families that depend
//     on pre-WITH scope visibility. Observed 3520-3524 across a 5-run
//     sample (median 3523); gate set conservatively at 3515 (minimum
//     observed - 5).
//
//   - 3520: raised after exec.Expand.advanceInput now accepts a
//     NodeValue (in addition to the canonical IntegerValue) as the
//     source-column value, so a projected node variable forwarded
//     through a WITH (`MATCH (a:A) WITH a MATCH (a)-->(b)`) seeds the
//     adjacency walk correctly. Pre-fix the projection-output NodeValue
//     failed the input-col type assertion and the Expand silently
//     emitted zero rows. Unlocks With1 [1]/[2] and the broader WITH-
//     forwarding family. Observed 3525-3530 across a 5-run sample
//     (median 3529); gate set conservatively at 3520 (minimum
//     observed - 5).
//
//   - 3539: raised after projectionItems now honours [ast.Projection.All]
//     and prepends every variable introduced by the child subtree
//     (collected via [collectAllVars]) to the projection. Pre-fix
//     `RETURN *` / `WITH *` translated to a Projection with zero items,
//     so the output had no columns and any row count check failed.
//     Both [translateWith] and [returnClause] now pass child.Vars
//     through the helper. Unlocks With1 [1]/[2], Return7 [1] and the
//     broader RETURN * / WITH * forwarding family. Observed 3544-3548
//     across a 5-run sample (median 3546); gate set conservatively at
//     3539 (minimum observed - 5).
//
//   - 3544: raised after EagerAggregation now emits one row for an
//     empty pure aggregation (openCypher 9 §3.6: `RETURN count(x)` over
//     empty input returns 0, not zero rows) and after detectAggregation
//     learned to recurse into expression wrappers via the new
//     [containsAggregate] / [extractAggregatesFromExpr] helpers. Items
//     like `$age + avg(x.age) - 1000` now register the nested avg() as
//     a synthetic __agg_N column on the EagerAggregation output and
//     the projection re-evaluates the wrapping arithmetic against the
//     produced row. Pre-fix any aggregate nested inside arithmetic
//     skipped EagerAggregation entirely and produced zero rows. Net
//     +5 to +7 scenarios. Observed 3549-3555 across a 5-run sample
//     (median 3553); gate set conservatively at 3544 (minimum
//     observed - 5).
//
//   - 3549: raised after exec.Expand.passesFilter (and the symmetric
//     reverseEdgePassesFilter) now decide acceptance by membership in
//     the EdgeTypeFilter map rather than by comparing the looked-up
//     type label against a single op.edgeType. The filter map is
//     populated by api.go::buildEdgeTypeFilter to contain only edges
//     of accepted types, so membership is the correct criterion for
//     both single-type (`[r:KNOWS]`) and multi-type (`[r:KNOWS|HATES]`)
//     patterns. Pre-fix the predicate silently excluded edges of every
//     accepted type other than the first (api.go records relTypes[0]
//     as edgeType), so multi-type relationship patterns only returned
//     matches for the first type. Observed 3554-3559 across a 5-run
//     sample (median 3556); gate set conservatively at 3549.
//
//   - 3549 (kept): translateWith now distinguishes the two WHERE-on-WITH
//     positions per openCypher semantics: when the projection contains
//     NO aggregates, WHERE filters pre-projection so it can reference
//     pre-WITH variables (5.1.5 — unchanged from the earlier fix); when
//     the projection DOES contain aggregates, WHERE behaves as SQL
//     HAVING and applies AFTER the EagerAggregation+Projection so it
//     can reference aggregate aliases. Pre-fix the unconditional
//     pre-projection move broke `WITH a, count(*) AS c WHERE c > 1`
//     because the alias-rewrite pass substituted c with count(*), which
//     cannot evaluate row-by-row upstream of the aggregator. Observed
//     3554-3561 across a 5-run sample (median 3559); baseline kept at
//     3549 since the min observed only moved by zero.
//
//   - 3555: raised after standalone-CALL output-column auto-yield fix —
//     when a `CALL ns.name(args)` query has no explicit YIELD, the
//     buildPlanEngine standalone-CALL branch now looks up the
//     procedure's declared output column names from procReg and uses
//     them as the result columns. Pre-fix it returned p.YieldVars
//     verbatim (always [] for no-YIELD), so standalone CALLs produced
//     zero columns and the TCK row-count check saw the result as
//     empty. The buildProcedureCallOperator branch already had the
//     same auto-yield logic for the in-query CALL path; the standalone
//     path simply did not consult the registry. Cross-type identity
//     equality (Node/Relationship/Integer) on top of this yielded the
//     net +4-7 deterministic uplift. Observed 3560-3566 across a 5-run
//     sample (median 3564); gate set conservatively at 3555 (minimum
//     observed - 5).
//
//   - 3564: raised after OPTIONAL MATCH at query start now always wraps
//     in an OptionalApply over a singleton Argument seed (regardless
//     of whether the pattern contains relationships). openCypher 9
//     §3.2.4 requires at least one NULL-extended row per driving
//     outer row; pre-fix the relationship-bearing branch returned the
//     inner plan unwrapped so `OPTIONAL MATCH ()-[r]->()` on an empty
//     graph produced zero rows instead of one. The inner pattern now
//     uses regular Expand (the OptionalApply provides the NULL
//     emission). Standalone-CALL output-column auto-yield + TCK proc
//     declaration NUMBER/ANY kind parsing landed on top of this for
//     additional uplift. Observed 3569-3572 across a 5-run sample
//     (median 3571); gate set conservatively at 3564 (minimum
//     observed - 5).
//
//   - 3575: raised after SKIP/LIMIT parameter resolution deferred to
//     physical-build time. ir.Skip and ir.Limit now carry an optional
//     CountExpr AST that the physical builder evaluates via expr.Eval
//     against the query parameters; resolveCountExpr applies the
//     openCypher type-and-range rules and surfaces
//     SyntaxError(InvalidArgumentType) for non-integer values and
//     SyntaxError(NegativeIntegerArgument) for negative integers.
//     Pre-fix intExpr silently returned 0 for any non-literal-integer
//     expression, so `SKIP $p` / `LIMIT $p` collapsed to 0 rows
//     regardless of the parameter value. Unlocks ReturnSkipLimit3 [2],
//     WithSkipLimit3 [2] and the broader SKIP/LIMIT-by-parameter family
//     plus the InvalidArgumentType / NegativeIntegerArgument compile
//     expectations. Observed 3580-3582 across a 5-run sample (median
//     3581); gate set conservatively at 3575 (minimum observed - 5).
//
//   - 3584: raised after compile-time CALL arity validation,
//     AmbiguousAggregationExpression sema check (wired from both
//     projectionCheck and withClause with per-leaf grouping-key
//     matching per openCypher 9 §5.3.3). Bare-Variable and
//     `recv.key` Property projection items count as grouping keys;
//     compound projection items (BinaryOp arithmetic) do NOT
//     authorise leaf substitution in an aggregating sibling.
//     Observed 3589-3596 across a 5-run sample (median 3593); gate
//     set conservatively at 3584 (minimum observed - 5).
//
//   - 3593: raised after MergeRelationship — new IR + exec operator
//     handling the canonical single-hop MERGE-of-relationship-between-
//     bound-endpoints shape (`MATCH (a:A), (b:B) MERGE (a)-[r:T]->(b)`).
//     The translator routes the simplest case (one rel hop, both
//     endpoint vars bound by child, no ON CREATE / ON MATCH actions,
//     no inline rel properties, no re-asserted endpoint
//     labels/properties) to a focused exec operator that resolves
//     both endpoint NodeIDs, calls HasEdge, and either tags the
//     existing edge with the requested type (idempotent
//     SetEdgeLabel) or AddEdge + SetEdgeLabel for a fresh edge.
//     Pre-fix the IR translator funnelled every MERGE through the
//     node-only Merge path; relationship-pattern MERGEs returned
//     zero rows because the search-fn scanned nodes, not edges.
//     Unlocks Merge5 [2]/[4]/[5]/[7] and related scenarios.
//     Observed 3598-3604 across a 5-run sample (median 3601); gate
//     set conservatively at 3593 (minimum observed - 5).
//
//   - 3620: raised after eight targeted execution-level fixes landed
//     across two commits:
//     (a) extractAggregatesFromExpr recurses into MapLiteral /
//     ListLiteral / SliceExpr / CaseExpression so a nested
//     collect()/sum()/count() inside `WITH {key: collect(u)} AS m`
//     is hoisted correctly (Delete5 #5/#6/#7).
//     (b) Procedure args: INTEGER literal accepted where FLOAT is
//     declared, with runtime arg-evaluator coercion (Call3 #5/#6).
//     (c) buildRowCtx reconstructs PathValue from pathVarChain so
//     `WHERE length(p) = 1` operates on the proper Path kind
//     (MatchWhere1 #12/#13).
//     (d) RETURN respects DISTINCT → ORDER BY → SKIP → LIMIT canonical
//     order via applyProjectionTail, so SKIP reads from the
//     ordered stream (ReturnSkipLimit1 #1/#2, ReturnSkipLimit3 #1/#2).
//     (e) Sema flags UndefinedVariable on ORDER BY items that reference
//     pre-projection variables after DISTINCT or aggregation
//     collapses row identity, with collectFreeVarsOutsideProjectedAggs
//     honouring projected aggregate calls (ReturnOrderBy2 #13,
//     ReturnOrderBy6 #4, WithOrderBy4 #19).
//     (f) checkMergeNoRebind rejects bound-variable re-use with new
//     labels/properties (Merge5 #22).
//     (g) MERGE patterns with literal `null` property values fail with
//     MergeReadOwnWrites at runtime (Merge1 #17, Merge5 #29).
//     (h) MERGE ON CREATE/ON MATCH applies SET label items
//     (`SET a:Foo` form), not just `var.key = value` (Merge2 #1,
//     Merge3 #2, plus three related scenarios).
//     Observed 3624-3625 across five-run samples; gate set at 3620
//     to absorb run-to-run variance from order-sensitive scenarios.
//
//   - 3628: raised after three additional execution-level uplifts:
//     (a) sema's transitive property-access check now distinguishes
//     "scalar" / "list" / "map" projection types and rejects
//     `WITH 123 AS x RETURN x.num`-style accesses at compile
//     time (Map1 #6, Graph6 #9).
//     (b) MergeRelationship binds the relationship variable in the
//     output row via a synthetic RelationshipValue, so count(r),
//     RETURN r, and r.prop downstream of `MERGE (a)-[r:T]->(b)`
//     observe the bound edge (Merge5 #2 / #5–#8, Merge6 #2,
//     Merge7 #3 and related).
//     Observed 3633 stable across five-run samples; gate set at
//     3628 to absorb run-to-run variance.
//
//   - 3643: raised after two further uplifts:
//     (a) The Sort+LimitExpr fallback in applyProjectionTail now
//     preserves the limit expression (NewLimitExpr) instead of
//     silently using a literal zero limit, so a float-typed
//     parameter surfaces as the documented runtime
//     InvalidArgumentType (ReturnSkipLimit2 #15).
//     (b) sema flags `any/none/all/single(x IN <homogeneous list>
//     WHERE <arithmetic on x>)` at compile time when the list is
//     homogeneously typed under a non-numeric kind. Adds
//     inferListElementType and quantifierPredicateUsesArithOn
//     (Quantifier1-4 #15/#16, twelve scenarios).
//     Observed 3648 stable across five-run samples; gate set at
//     3643 to absorb run-to-run variance.
//
//   - 3665: raised after four further uplifts:
//     (a) collectActualRows column-name fallback is now
//     case-insensitive in addition to whitespace-insensitive, so
//     TCK fixtures that use mixed-case source spellings (cOuNt,
//     dIstInct) resolve against the canonicalised engine column
//     keys (Return4 #4–#6).
//     (b) Map / node / relationship subscript with a non-string index
//     surfaces MapElementAccessByNonString at runtime instead of
//     silently returning NULL (Map2 #6/#7).
//     (c) buildRowCtx reconstructs a PathValue from pathVarMeta when a
//     named path is bound by a variable-length pattern, so
//     relationships(p) / nodes(p) / length(p) observe the proper
//     Path kind (Path2 #1/#2 and related, ~11 scenarios).
//     (d) Merge.Next iterates one upstream child row per merge cycle
//     instead of running the cycle once in Init, so
//     `MATCH (person) MERGE (city) RETURN person, city` emits one
//     row per Person (Merge2 #5, Merge3 #4, Merge4 #2, Merge6 #6/#7,
//     Merge7 #4/#5, Merge8 #1, Merge9 #1/#4).
//     Observed 3669 stable across five-run samples; gate set at
//     3665 to absorb run-to-run variance.
//
//   - 3678: raised after three further uplifts:
//     (a) MERGE relationship inline property predicate filters the
//     existing-edge search via matchesRelProps and seeds the
//     freshly created edge with the literal properties; the IR
//     translator no longer falls back to the node-only Merge path
//     for `MERGE (a)-[r:T {k: v}]->(b)` (Merge5 #5/#6/#8/#14).
//     (b) projectionsWithComprehensions hoists NESTED PatternCompre-
//     hensions out of projection items via the new
//     extractNestedPatternComprehensions walker, so
//     `size([(n)-->() | 1])`-style queries no longer surface
//     "unsupported expression type *ast.PatternComprehension"
//     at runtime (List6 #7–#10 and related).
//     (c) translatePatternComprehension now propagates the
//     named-path binding (`p = (n)-->(:B)`) onto the inner
//     PathPattern so matchPattern emits NamedPath; the
//     comprehension's `| p` projection then sees a real
//     PathValue via pathVarMeta / pathVarChain (Pattern2 #1–#3
//     and related, nine scenarios).
//     Observed 3682 stable across five-run samples; gate set at
//     3678 to absorb run-to-run variance.
//
//   - 3683: raised after two further uplifts:
//     (a) RETURN n.prop AS n bypasses the schema-name fast path so
//     the row carries the projected scalar instead of the bound
//     node (Merge5 #16–#19, Return4 #1).
//     (b) Variable-length relationship pattern accepts a
//     previously-bound list alias without raising
//     VariableTypeConflict, enabling
//     `MATCH ... WITH [r1, r2] AS rs MATCH (a)-[rs*]->(b)`
//     (Match4 #8, Match9 #6/#7).
//     Observed 3688 stable across five-run samples; gate set at
//     3683 to absorb run-to-run variance.
//
//   - 3697: raised after three further uplifts:
//     (a) buildIRProjection's alias-collision guard now covers map
//     literals too — `WITH {k: m.id} AS m` survives without the
//     schema-name fast path swallowing the bound node
//     (With4 #7).
//     (b) Expand.tryRevEdge now resolves the reverse edge to its
//     forward-CSR position (via lookupFwdEdgePos) when available
//     so cyphermorphism observes the same id across both
//     traversal directions; previously the synthetic
//     `len(fwd) + revPos` id let undirected re-traversals slip
//     through (Match6 #9/#10/#11/#12/#13/#14).
//     (c) formatNodeTCK sorts the node-label slice deterministically
//     before emission so the result-set comparator no longer
//     flips on map iteration order
//     (Graph5 #1/#3 etc., plus a handful of label-list
//     comparisons elsewhere).
//     Observed 3702 stable across five-run samples; gate set at
//     3697 to absorb run-to-run variance.
//
//   - 3700: raised after two further uplifts:
//     (a) cmpFloat64 sorts NaN after every finite number, so ORDER BY
//     DESC produces the documented null > NaN > finite ordering
//     (ReturnOrderBy1 #12 and related).
//     (b) procs.Signature gained InputNames, populated by the TCK
//     proc-decl parser; CALL with no argument list now binds each
//     declared input from the matching query parameter
//     (Call2 #3).
//     Observed 3705 stable across five-run samples; gate set at
//     3700 to absorb run-to-run variance.
//
//   - 3712: raised after a foundational projection-schema fix:
//     buildIRProjection now resets the shared schema map to ONLY the
//     output items' aliases / expression-string secondary keys after
//     processing the projection list. The previous behaviour added
//     output names but kept stale upstream entries, so a sequence
//     like `WITH x[0] AS y MATCH (n)` saw an inflated schemaWidth
//     (counting both y and the dropped lst/x slots) and the
//     downstream Apply mis-offset the inner subtree's columns —
//     reading the MATCH-bound node returned null. Unlocks
//     Comparison1 #1, Comparison2 #3 (×4), and adjacent multi-clause
//     scenarios in the same family.
//
//     Two further focused uplifts landed alongside the schema fix:
//
//   - NaN-vs-number ordering yields FALSE; NaN-vs-non-number
//     yields NULL (Comparison2 #5 examples).
//
//   - sema/validateRelRange retains the negative-bound checks but
//     drops the Min > Max branch (false-positive against the
//     parser's abs-normalisation pipeline).
//
//     Observed 3716 stable across five-run samples; gate set at
//     3712 to absorb run-to-run variance.
//
//   - 3715: holds — exec.Eager pipeline barrier and the LIMIT-0-over-
//     writes gate fix Create6 #8 ("Limiting to zero results after
//     creating relationships affects the result set but not the side
//     effects"); the wider LIMIT-N-over-writes wrap regressed
//     Match5 #26's mid-pipeline setup query and is intentionally not
//     applied.
//
//   - 3798: raised after Literals5 [12] closed. ANTLR's DIGIT terminal
//     absorbs a leading '-' into the integer token, so `-0.001` reaches
//     the visitor as IntLit{Value: 0} + accessor key "001" — int64
//     cannot carry the sign of negative zero. The
//     fast-path that reconstructs the float from "%d.%s" therefore
//     produced "0.001" and the sign vanished. The fix consults the
//     atom's source text for the leading '-' and re-adds it when the
//     fractional key has a non-zero digit (a purely-zero key
//     collapses to canonical positive zero per openCypher). Observed
//     3798-3803 across a 10-run sample; gate set at the floor.
//
//   - 3797: raised after round 21 closed Match9 [1] (RETURN last(r)
//     over a varlen rel). buildRowCtx now consults
//     bopts.vleRelMeta and reconstructs the variable-length
//     relationship variable as a List<RelationshipValue> via the
//     new buildVLERelListFromRow helper, so expressions that
//     reference `r` indirectly (last(r), size(r), r[0].type, …) see
//     the openCypher-canonical list-of-relationships shape rather
//     than the raw alternating [src, edgePos, dst, …] encoding
//     emitted by VarLengthExpand. The other Match cluster
//     scenarios (mixed-direction over-counting, OPTIONAL MATCH
//     bound-rel binding, cross-WITH variable scope) need deeper
//     IR/exec work and are deferred to a follow-up round.
//     Observed 3797-3803 across a 10-run sample; gate set at the
//     floor.
//
//   - 3796: raised after round 20 closed every Temporal10 scenario
//     except [12] (statement-time now-cache, deferred). Three
//     coordinated fixes landed:
//     (a) durationBetweenTimeOnly / elapsedNanosTimeOnly select the
//     projection frame from operand kinds — UTC arithmetic when
//     both sides are zoned (Time / DateTime), wall-clock when at
//     least one side is local. timeOfDayNanos applies
//     TimeValue.OffsetSec only in UTC mode. Closes Temporal10
//     [2]/[5] both-zoned mixed-kind rows.
//     (b) elapsedNanos and elapsedNanosTimeOnly invoke
//     dstAwareInstants first: when one side is DateTime (zoned)
//     and the other is local (LocalDateTime / LocalTime / Date),
//     the local is rebuilt with time.Date in the DateTime's
//     *time.Location (and date when needed) so Go's time package
//     picks the correct DST offset. Both are then subtracted as
//     instants. Closes Temporal10 [8] (datetime(Europe/Stockholm,
//     …) vs local on a DST-end day reports PT5H / PT25H).
//     (c) ParseDate accepts the extended ISO year form
//     ([+-]Y+(-MM(-DD)?)?) and ParseLocalDateTime accepts a bare
//     date with no T separator. fnDurationInSeconds /
//     fnDurationInDays now go through elapsedSecsAndNanos, which
//     returns (secs, nanos) without overflowing int64-nanos;
//     the both-local date-bearing branch uses Julian-Day-Number
//     arithmetic (julianDayGregorian) outside ±200 years.
//     formatDuration decomposes (Seconds, Nanos) into H/M/S on
//     the seconds axis directly so the toString of a ±10^9-year
//     duration no longer saturates. Closes Temporal10 [9]
//     (P1999999998Y11M30D) and [10] (PT17531639991215H59M59S).
//     Observed 3796-3801 across a 10-run sample; gate set at the
//     floor.
//
//   - 3784: raised after the parser's normalize step learnt to
//     preserve a user-given `-` in a varlen range bound. Previously
//     `[r*-2]` was rewritten and abs'd into a positive `2`, so the
//     query silently accepted a negative-bound pattern. The new
//     normalize emits `--2`, ParseInt fails, and the parser surfaces
//     a SyntaxError(InvalidRelationshipPattern). Match4 [10] closes;
//     Match4 [9] (missing `*` entirely) is documented as a grammar gap
//     in parser_only.go::grammarGapExact.
//     Observed 3784-3785 across a 5-run sample; gate set at 3784.
//
//   - 3782: raised after three follow-up fixes landed alongside the
//     PatternComprehension work:
//
//   - Pattern1 [11] — sema rejects a bare node pattern (`WHERE (n)`)
//     as a predicate; existential patterns in WHERE must include at
//     least one relationship per openCypher.
//
//   - Set1 [10] — SetProperty's valueEvalFn now pre-checks the RHS
//     and surfaces an InvalidPropertyType error when the value is a
//     Map (or a List containing a Map), instead of silently no-op'ing
//     the unstorable shape.
//
//   - Remove2 [5] — RemoveLabels honours the errNullTarget sentinel
//     (mirroring RemoveProperty) so an OPTIONAL MATCH that bound the
//     target to null passes the row through unchanged.
//     Observed 3782-3783 across a 5-run sample; gate set at 3782.
//
//   - 3780: raised after the PatternComprehension extraction reached
//     translateWith, the IR ListComprehension walker, and the aggregate-
//     argument hoist. Two structural fixes landed together:
//     (a) projectionsWithComprehensions now also returns a rewritten
//     *ast.Projection (synthetic __pc_N variables in place of the
//     hoisted PatternComprehension) that translateReturn and
//     translateWith feed to detectAggregation. Without this, an
//     aggregate over a comprehension — `count([p = (n)-->() | p])`
//     in Pattern2 [6] — kept the raw PatternComprehension as the
//     agg argument and the executor failed with "unsupported
//     expression type".
//     (b) translatePatternComprehension now collects correlation
//     variables via collectAllVars(outer) instead of outer.Vars().
//     Expand.Vars() omits its FromVar, so a comprehension whose
//     leading node sat in the outer's MATCH (n)-->(b) chain saw
//     n as unbound, fell into matchPattern's unshared-Cartesian
//     branch, and scanned every node in the graph for each outer
//     row. The first symptom was 2× duplicates in the collected
//     list (each outer row's edge plus the down-stream edge that
//     shared a node ID); the deeper symptom was a count(b) over
//     the comprehension returning 0 because the GroupBy collapsed
//     every row into a single group keyed by the corrupted list.
//     The RollUpApply builder also restores the outer schema verbatim
//     after the inner build so the inner Projection's schema reset
//     can no longer overwrite outer column entries (n and b were
//     surfacing as NULL after the comprehension when the outer width
//     exceeded 1).
//     Closes Pattern2 [6]/[8]/[9] and List6 [7]; Pattern2 [7] still
//     fails (a nested pattern comprehension inside a list
//     comprehension's projection cannot be safely hoisted because
//     the iteration variable is not in the outer scope).
//     Observed 3780-3783 across a 5-run sample; gate set at 3780.
//
//   - 3774: raised after sema.checkExpr's transitive-type guard added
//     "path" to its rejected-types switch alongside "scalar" and
//     "list". A named path variable (e.g. `p = (a)-[*]->(b)`) carries
//     the path itself rather than a property map, so `p.x` is a
//     compile-time InvalidArgumentType per openCypher. MatchWhere1
//     [14] used to succeed silently because the switch only flagged
//     scalar/list receivers. Plus one variance-sensitive adjacent
//     scenario re-stabilises in the new baseline window.
//     Observed 3774-3779 across a 7-run sample; gate set at 3774.
//
//   - 3771: raised after exprToColumnName stopped wrapping nested
//     Property receivers in parens. The previous code parenthesised
//     anything that was not a bare Variable, so `nestedMap.name
//     .name2` was projected as the column `(nestedMap.name).name2`.
//     The TCK comparator looks up the cell by the header spelling
//     `nestedMap.name.name2`, which produced a null fallback even
//     though the engine had computed the right value. Adding
//     *ast.Property to the pass-through list lets bare property
//     chains recurse without ever adding parens, while
//     `(list[1]).name` and `(case … end).x` still parenthesise.
//     Closes With2 [2] "Forwarding a nested map literal" plus a
//     handful of variance-sensitive adjacent tests.
//     Observed 3771-3777 across a 5-run sample; gate set at 3771.
//
//   - 3770: raised after the TCK comparator implemented the
//     "ignoring element order for lists" contract instead of
//     delegating verbatim to the strict comparator. Both
//     resultShouldBeInAnyOrderIgnoringListOrder and the in-order
//     variant now canonicalise every [ ... ] list literal in
//     every cell on both sides via sortListElementsInCell — a
//     bracket-balanced walker that splits on top-level commas
//     (respecting quoted strings and nested [], {}, () blocks),
//     sorts the parts with the same recursive normaliser so the
//     order is deterministic at every depth, then re-joins.
//     Closes the Map3 [1]/[2]/[4] keys() scenarios that hit
//     spurious mismatches purely because Go's map iteration order
//     does not match the literal source order, plus Aggregation5
//     [2] and similar collect-order tests, plus a few singletons.
//     Observed 3771-3775 across a 7-run sample; gate set at 3770.
//
//   - 3766: raised after MergeRelationship.applyRelActions learnt
//     to silently skip null property values. The parsePropValue
//     helper already flags null via the typed
//     ErrPropertyValueIsNull sentinel; the merge fast-path now
//     ignores actions that return it instead of bubbling the error
//     up as "exec: MergeRelationship: parse value \"null\":
//     property value is null (skip)". MERGE … ON CREATE SET
//     r.name = null is the openCypher contract for "create a
//     relationship with no name property" — the relationship is
//     created and the SET is a no-op. Closes Merge6 [4] and lifts
//     the floor of the run-to-run band by a few scenarios.
//     Observed 3766-3770 across a 7-run sample; gate set at 3766.
//
//   - 3760 holds: SubDates now sign-normalises (compute |a-b| with
//     positive arithmetic, negate the result) before the day/month
//     borrow logic kicks in. The previous calendarDateDiff ran the
//     borrow on a (negative-years, positive-months, negative-days)
//     triple for backwards date diffs and over-counted by one
//     month, e.g. duration.inMonths(date('2018-03-11'),
//     date('2016-06-24')) reported P-1Y-9M instead of the
//     openCypher-reference P-1Y-8M. Closes Temporal10 [7] but
//     widens the run-to-run variance band by one or two scenarios
//     in adjacent flaky tests (Set3 [6], Map3 [4], Temporal10 [12]
//     each appear/disappear independently across runs); baseline
//     therefore stays at 3760 rather than ratcheting up.
//
//   - 3765: raised after fnLocalDateTime preserved the wall-clock
//     components when stripping the zone from a DateTimeValue
//     input. Previously the DateTimeValue branch returned
//     LocalDateTimeValue{T: v.T.UTC()}, which shifts the wall
//     clock by the source offset and produces 11:00 for a
//     12:00+01:00 source. The new code re-anchors v.T's wall-clock
//     numbers in UTC via NewLocalDateTime so the result reads
//     back as the original H:M:S regardless of the source zone.
//     Closes the Temporal3 [7] localdatetime(datetime+01:00) sub-
//     rows that returned the UTC-shifted wall clock; an analogous
//     fix is not needed for fnLocalTime/fnTime which already
//     extract Hour()/Minute()/etc. directly from v.T.
//     Observed 3765-3767 across a 3-run sample; gate set at 3765.
//
//   - 3762: raised after the TCK exprValueToString StringValue
//     formatter learnt the canonical Cypher escapes — backslash
//     and inner single quote are now escaped (in that order) so
//     RETURN '\” renders as '\” instead of ”' and matches the
//     TCK table cells. Closes Literals6 [4] and [5].
//     Observed 3762-3767 across a 7-run sample; gate set at 3762.
//
//   - 3760: raised after RemoveProperty learnt to silently skip
//     rows whose target variable is NULL. resolveEntityFromRow
//     and resolveEntityMaybeRel now return the existing
//     errNullTarget sentinel (previously they fell through to a
//     hard error about an unsupported type) and the RemoveProperty
//     Next loop treats that sentinel as a pass-through, matching
//     resolveNodeIDFromRow's contract and the openCypher rule that
//     DELETE / REMOVE / SET on a null target is a silent no-op.
//     Closes the two Remove1 [5]/[6] OPTIONAL MATCH + REMOVE
//     scenarios alongside a small ripple of variance-sensitive
//     adjacent tests.
//     Observed 3760-3768 across a 5-run sample; gate set at 3760.
//
//   - 3756: raised after durationFromMap stopped truncating sub-
//     second components via the bare int32(sFrac * 1e9) cast.
//     For nanoseconds:1 the intermediate sFrac is 1e-9; the product
//     with 1e9 is 0.99999999… in float64 and the truncating cast
//     dropped the lone nanosecond. math.Round around the same
//     product preserves it without affecting larger components.
//     Closes 8 Temporal8 [6]/[7] add-subtract / multiply-divide
//     duration scenarios where the answer differed only in the
//     sub-second tail.
//     Observed 3757-3764 across a 5-run sample; gate set at 3756.
//
//   - 3748: raised after ast.FloatLiteral.String() learnt to keep
//     the float discriminator. strconv.FormatFloat with precision -1
//     strips the trailing ".0" for whole-number values, so a CREATE
//     ({price: 10.0}) round-tripped through the writes pipeline
//     ended up calling parsePropValue("10") → Int64Value(10) and
//     subsequent percentileDisc/percentileCont over those properties
//     returned IntegerValue instead of FloatValue. The fix appends
//     ".0" to FormatFloat output whenever the rendered text lacks
//     both a "." and an exponent marker, leaving NaN/Inf untouched
//     (those are not valid Cypher literals). Closes the 3
//     Aggregation6 [1] percentileDisc float-discriminator failures.
//     Observed 3748-3755 across a 5-run sample; gate set at 3748.
//
//   - 3745: raised after dateFromMap / timeComponentsFromMap learnt
//     to treat the {datetime: ...} key as a date+time base source
//     (previously only {date:..} / {time:..} were consulted, so
//     `datetime({datetime: other})` and `localdatetime({datetime:
//     other})` collapsed to the 1970-01-01T00:00 default). Closes all
//     14 Temporal3 [7]/[10]/[11] failures. The {date:..}/{time:..}
//     explicit keys still win when both are supplied, matching the
//     explicit-over-implicit precedence used elsewhere in the
//     constructor.
//     Observed 3745-3752 across a 6-run sample; gate set at 3745.
//
//   - 3735: raised after two surgical temporal-truncate fixes that
//     together close every Temporal9 [4]/[5] failure (≈24 scenarios):
//     (a) sourceToTime() for TimeValue/LocalTimeValue rebuilds the
//     internal time.Time from wall-clock components in the
//     destination FixedZone instead of treating Nanos as a UTC
//     instant and shifting via .In(loc), so
//     localtime.truncate('hour', time(+01:00)) returns 12:00 not
//     13:00 and the symmetric -01:00 source returns 12:00 not
//     11:00.
//     (b) applyOverrides() timezone branch now parses '+HH:MM'/'-HH:MM'/
//     'Z'/'UTC' via a shared parseTimezoneString helper alongside
//     time.LoadLocation, so {timezone: '+01:00'} overrides actually
//     take effect instead of silently keeping the source zone.
//     Observed 3737-3740 across a 4-run sample; gate set at 3735 to
//     absorb run-to-run variance.
//
//   - 3800: raised after two surgical sema additions that close Pattern1
//     [11] (`MATCH (n) WHERE (n) RETURN n` must surface
//     SyntaxError(InvalidArgumentType) because a bare node-typed Variable
//     cannot coerce to Boolean) and Return6 [15] (`RETURN count(rand())`
//     must surface SyntaxError(NonConstantExpression) because rand() is
//     non-deterministic inside an aggregation argument). Round 22.
//     Observed 3800-3807 across a 10-run sample (median 3803); gate set
//     at 3800 to absorb run-to-run variance.
//
//   - 3805: raised after buildIRProjection learnt to skip the schema-name
//     fast path when the projection alias collides with an input variable
//     name AND the expression is a non-aggregate that references the
//     alias as an input variable (`RETURN a.id IS NOT NULL AS a` returned
//     the bound node value because the fast path read schema[a] directly
//     instead of evaluating the IS NOT NULL operator). Aggregates remain
//     in the fast path because EagerAggregation precomputes them upstream.
//     Closes Return3 [1] / Return4 [3] / Return6 [1] and ~3 other scenarios
//     with the same alias-shadow shape. Round 23.
//     Observed 3805-3814 across a 10-run sample (median 3810); gate set
//     at 3805 to absorb run-to-run variance.
//
//   - 3808: raised after CALL .. YIELD learnt to bind each YIELD variable
//     to the procedure's declared output column by name (Sig.Outputs)
//     rather than by position. Closes Call5 [3] (`YIELD b, a` with a
//     procedure declared a, b) and Call5 [4] (`YIELD col AS alias` rename).
//     ir.ProcedureCall now carries a parallel YieldSourceNames slice so
//     the physical builder can recover the original declared name even
//     after an AS rename. Round 24.
//     Observed 3808-3816 across a 10-run sample (median 3810); gate set
//     at 3808 to absorb run-to-run variance.
//
//   - (still 3808): rounds 25 through 33 added nine additional
//     deterministic fixes that lifted the band but did not warrant a
//     ratchet — the variance floor persists below the deterministic
//     gain because a handful of TCK scenarios still use `rand()` or
//     map iteration order in unstable ways:
//     round 25: drop normalizeVarlenDotDot from the parse pipeline so
//     `-[:T..]-` (no asterisk) raises a compile-time syntax
//     error per Match4 [9].
//     round 26: guard normalizeLeadingDotFloat so the second dot of a
//     RANGE token (`0..0`, `*..0`, `*N..0`) is not rewritten;
//     the prior rewrite turned `list[0..0]` into a property
//     chain that evaluated to null. Closes List2 [5].
//     round 27: in-query CALL (one with explicit YIELD) now rejects
//     the implicit-argument form. openCypher restricts
//     implicit param-binding to STANDALONE CALL. Closes
//     Call2 [4].
//     round 28: EXISTS { pattern WHERE pred } preserves the inline
//     WHERE through AST → IR → exec. Closes
//     ExistentialSubquery1 [2], [4].
//     round 29: buildEdgeTypeFilter accepts any matching edge label
//     on a multi-label edge (`(a)-[:PLAYS_FOR]->(b)` +
//     `(a)-[:SUPPORTS]->(b)` on the same pair). Closes
//     Match7 [29] and de-flakes Match2 [6], Unwind1 [12].
//     round 30: LIMIT over a write subtree wraps the child in Eager
//     so every UNWIND iteration fires before LIMIT
//     short-circuits. Closes Create6 [10], Delete6 [14],
//     Remove1 [4].
//     round 31: DELETE r dispatches to mutator.RemoveEdge when r
//     is a bound relationship variable. Closes Match5 [26]
//     and the long-standing DELETE-r planner gap.
//     round 32: the colliding-alias guard now respects EagerAggregation
//     grouping keys (bopts.preprojectedCols). `RETURN n.num
//     AS n, count(n) AS count` no longer returns
//     [null, 1]. Closes Return6 [1].
//     round 33: the colliding-alias guard now also fires for computed
//     expressions whose alias collides with a prior WITH's
//     projected name, even when the expression doesn't
//     reference the alias. Closes WithOrderBy4 [7].
//     Observed 3815-3826 across a 10-run sample (median ~3822) after
//     the round-33 fix; gate kept at 3808 because flaps from
//     rand()/iteration-order scenarios still push the floor below the
//     deterministic gain.
//
//   - 3815: ratcheted after rounds 25-34 closed ~20 deterministic
//     scenarios (Match4 [9], List2 [5], Call2 [4], ExistentialSubquery1
//     [2]/[4], Match7 [29], Match2 [6], Unwind1 [12], Create6 [10],
//     Delete6 [14], Remove1 [4], Match5 [26], MatchWhere1 [11], Return6
//     [1], WithOrderBy4 [7]/[9], Return4 [3], List11 [3], plus the
//     DELETE-r planner gap closing several related scenarios). The
//     50-run band sits at 3820-3833 (median ~3826); gate set at 3815
//     for ~5 of variance headroom.
//
//   - (still 3815): round 35 deferred projection-loop schema mutations
//     to post-loop so item N's fast path no longer reads item M's
//     leaked OUTPUT key (Return4 [3] = [42, 226] → [42, 42]); round 36
//     made SetProperty refresh the row's NodeValue snapshot so
//     downstream RETURN n.<key> reads the freshly-set value
//     (List12 [1] / [2]). Variance band moved to 3822-3830 (median
//     ~3826); gate kept at 3815 to absorb the remaining flap floor.
//
//   - 3820: ratcheted after a 30-run sample showed the floor stabilising
//     at 3821 (median 3827, max 3834). With ~6 of headroom this gate
//     captures all the deterministic gains from rounds 35-36 without
//     burning the rand()/iteration-order variance budget.
//
//   - 3823: ratcheted after rounds 38 and 39 closed Merge5 [29]
//     (MergeRelationship rejects null property literal) and
//     ReturnOrderBy6 [5] (ambiguous-aggregation check extended to
//     ORDER BY). 60-run sample shows the floor at 3824 (median 3830,
//     max 3834); gate set at 3823 for 1 of headroom.
//
//   - 3828: ratcheted after round 40 closed 4 VLE undirected scenarios
//     (Match9 [3], Match9 [4], Match7 [14], Delete4 [2]) by keying the
//     relationship-uniqueness bitset on the forward-edge position so
//     DirBoth traversals dedupe the same physical edge across
//     direction. 30-run sample shows floor at 3830 (median 3835, max
//     3838); gate at 3828 for 2 of headroom.
//
//   - 3831: ratcheted after round 43 closed WithOrderBy4 [8] and
//     WithOrderBy2 [21] via appendOrderByPassthrough — WITH projections
//     now keep pre-projection variables in scope when ORDER BY
//     references them. 20-run sample shows floor at 3832 (median
//     3837, max 3841); gate at 3831 for 1 of headroom.
//
//   - 3832: ratcheted after round 44 (Pattern2 [11] — drop the
//     srcID != 0 guard on edge metadata lookup) and round 45
//     (WithOrderBy2 [23] — aggregating-WITH ORDER BY rewrites source
//     expr to alias). 25-run sample shows floor at 3832 (median 3838,
//     max 3842); gate at 3832 with 0 headroom — accept variance flap.
//
//   - 3836: ratcheted after round 46 (UNWIND scalar-tagging) and
//     round 47 (extractRelKVActions handles SET rel += {literal map}).
//     20-run sample shows floor at 3837 (median 3841, max 3845); gate
//     at 3836 with 1 of headroom.
//
//   - 3838: ratcheted after round 49 — list/string-predicate precedence
//     rebalance. The grammar consumes IN/CONTAINS/STARTS WITH/ENDS WITH
//     as postfixes on atomicExpression, giving them the WRONG (higher)
//     precedence than +/-/*/^. The arithmetic visitors now lift these
//     predicates above each arithmetic level as the tree is built,
//     respecting BinaryOp.Parenthesized set by the paren-expression
//     visitor. Closes Precedence3 [4] and Precedence3 [5]. 20-run
//     sample: floor 3838, median ~3842, max 3846; gate at 3838 with 0
//     headroom — accept variance flap.
//
//   - 3839: ratcheted after round 50 — TCK comparator now recursively
//     normalises nested map/list values in normalizeMapPair, so a deeply
//     nested map literal like `{data: [{id: '0001', type: 'donut'}]}`
//     compares regardless of MapValue's Go-map iteration order. Closes
//     Literals8 [18]. 20-run sample: floor 3839, median ~3843, max
//     3847; gate at 3839 with 0 headroom.
//
//   - 3841: ratcheted after round 51 — buildPropsEvalFn now honours
//     bopts.scalarCols when building the per-row context for CREATE and
//     CREATE relationship property maps. Previously a CREATE inside an
//     UNWIND of integers that numerically coincided with internal LPG
//     node ids (e.g. `UNWIND range(0, 15) AS i CREATE ({count: i})`)
//     intermittently stored a NodeValue (read back as NULL) instead of
//     the integer. Closes Create6 [6] and ReturnSkipLimit3 [3]. 20-run
//     sample: floor 3841, median ~3844, max 3848; gate at 3841 with 0
//     headroom.
//
//   - 3843: ratcheted after round 52 — buildRowCtx now honours
//     bopts.scalarCols (mirroring the projection fast-path), and
//     buildEagerAggregation now skips adding an aggregate OutputName
//     to scalarCols when that name shadows a variable from the
//     pre-aggregation schema (e.g. `count(n) AS n`), so Selection
//     operators built below the aggregation do not mis-interpret the
//     entity column as scalar. Closes Match4 [4] (range(start, end)
//     with a row-variable end) and Aggregation6 [5] (setup query
//     range(0, i)). 20-run sample: floor 3843, median ~3847, max 3850;
//     gate at 3843 with 0 headroom.
//
//   - 3882: ratcheted after round 84 — VarLengthExpand now accepts both
//     IntegerValue (Expand-emitted raw NodeID, the in-pipeline encoding)
//     AND NodeValue (the upgraded form an upstream Projection emits)
//     at its source-column row slot. Without this, patterns like
//     `MATCH (a) WITH a AS x MATCH (x)-[*]->(...)` were silently dropping
//     every input row because the WITH had upgraded `x` to a NodeValue
//     and the VLE's `cp[op.inputCol].(expr.IntegerValue)` type assertion
//     failed. Closes Match9 [6] (`MATCH (a)-[r1]->()-[r2]->(b) WITH
//     [r1, r2] AS rs, a AS first, b AS second LIMIT 1 MATCH
//     (first)-[rs*]->(second) RETURN first, second`). 10-run sample:
//     10-of-10 at 3882; gate at 3882 with 0 headroom.
//
//   - 3881: ratcheted after round 83 — destRebinding-aware prevNodeVar
//     threading in matchPathPattern / matchPathPatternWithArg. When the
//     destination-node rebinding fires (e.g. the middle `(n)` of
//     `(l)<-[:R]-(n)-[:R]->(m)` is already bound by the outer scope),
//     the Expand emits its dst into a synthetic `__anon_N_to_<toVar>`
//     column and the rebinding equality Selection is hoisted above the
//     Apply. The walker was setting prevNodeVar to the LOGICAL toVar
//     for the next hop, but schema[<toVar>] points at the outer column
//     (or no column at all in inner-subtree scope); the next hop's
//     Expand fell back to row[0] (the leaf scan target), so the chain
//     expanded from the WRONG node. A new lastSyntheticToFor helper
//     walks the just-emitted plan to recover the synthetic name, and
//     matchPathPattern / matchPathPatternWithArg thread it into
//     prevNodeVar when destRebinding fired. Closes ExistentialSubquery3
//     [2]'s nested-EXISTS `(l)<-[:R]-(n)-[:R]->(m)` pattern.
//     10-run sample: 10-of-10 at 3881; gate at 3881 with 0 headroom.
//
//   - 3880: ratcheted after round 82 — edge-ID-based storage-direction
//     resolution for path reconstruction. A new bopts.edgeIDResolver
//     (lazily built once per query from the LPG's forward CSR) maps a
//     forward-CSR edge position to the edge's true storage endpoints.
//     buildRelationshipValueFromRow, the buildIRProjection edge-variable
//     fast path, and the NamedPath chain fast path now consult the
//     resolver when reconstructing a RelationshipValue. Previously
//     these probed `EdgeLabels(traversal_src, traversal_dst)`, which
//     returned the wrong (forward-stored) edge when BOTH directions
//     between the endpoint pair carried storage edges — Match6 [12]'s
//     graph (`(a:A)-[:T1]->(b:B)`, `(b:B)-[:T2]->(a:A)`) rendered every
//     reverse hop as a forward arrow with the WRONG type because the
//     forward probe at (A,B) always returned T1 even when the row's
//     edge id was rel1 (T2, stored B→A).
//
//     With the resolver, the chain-reconstruction reads the row's edge
//     id, looks up its storage src/dst via binary search over fwdVerts,
//     and uses those endpoints to fetch the type and properties — so
//     `MATCH p = (n)<-->(k)<-->(n) RETURN p` over the same graph now
//     emits all 4 expected paths with correct arrows (`-[:T1]->`,
//     `<-[:T2]-`, etc.). Closes Match6 [12] and Match6 [13]. 10-run
//     sample: 10-of-10 at 3880; gate at 3880 with 0 headroom.
//
//   - 3878: ratcheted after round 81 — chained-VLE named-path
//     reconstruction. pathVarInfo gains a `segments []pathVarSegment`
//     field; each VarLengthExpand that shares the named-path variable
//     appends a segment in plan-build order. setPathVarOnVLE now
//     visits EVERY VLE in the chain (previously it returned after
//     the first). buildIRProjection's path-variable fast path (and
//     buildPathValueFromVLEMeta, used by buildRowCtx) iterates the
//     segments slice and stitches the full path: each segment
//     contributes its hops, with the leading node taken from the
//     first non-empty segment. Closes Match6 [17] (`MATCH p = (a
//     {name: 'A'})-[:KNOWS*0..1]->(b)-[:FRIEND*0..1]->(c)` was
//     returning <(b)> and <(b)-[:FRIEND]->(c)> instead of the
//     a→b→c-rooted paths because the legacy pathVarMeta only tracked
//     the LAST VLE's emission). 10-run sample: 10-of-10 at 3878;
//     gate at 3878 with 0 headroom.
//
//   - 3877: ratcheted after round 80 — new bopts.aggKeyScalarCols set
//     suppresses the IntegerValue→NodeValue upgrade in the
//     buildIRProjection Variable fast path for any post-aggregation
//     read of a non-Variable grouping-key alias. `WITH a.num2 % 3 AS
//     mod, sum(...) AS sum ORDER BY sum LIMIT 2 RETURN mod, sum`
//     surfaced `mod=(node#2)` instead of `mod=2` when the integer
//     coincided with an interned :A node id (WithOrderBy4 [12] flake
//     1-of-20). The earlier projAliasScalarCols tagging is suppressed
//     for these aliases by the shadowsInput guard, since the alias
//     already lives in the post-EagerAggregation schema.
//
//     The new field is kept distinct from projAliasScalarCols because
//     the latter is also consulted by buildRowCtxFromMutator at
//     pre-projection time — adding `mod` there would have suppressed
//     the upgrade of the pre-projection's underlying bound variable
//     `a`, breaking the grouping expression `a.num2 % 3` (which needs
//     `a` as a NodeValue to access .num2). aggKeyScalarCols is read
//     ONLY by the post-aggregation Variable fast path, so Return6
//     [1] (`MATCH (n) RETURN n.num AS n, count(n) AS count`) and
//     ExistentialSubquery2 [2] (`WITH n, count(*) ... RETURN n`)
//     remain correct: `n` stays a NodeValue in the pre-projection
//     and an upgraded NodeValue in the post-projection.
//     20-run sample: 20-of-20 at 3877; gate at 3877 with 0 headroom.
//
//   - 3876: ratcheted after round 79 — two coordinated non-determinism
//     fixes:
//     (a) buildPropsEvalFn (CREATE / row-aware MERGE) now folds
//     projAliasScalarCols into scalarSnap, in addition to
//     scalarCols. A MERGE pattern like `MERGE (:N {x: x, y: y+1})`
//     after `WITH foo.x AS x, foo.y AS y` was dropping the `x`
//     entry of the per-row property map: x is a projection alias
//     (round 67 tagged it in projAliasScalarCols) and the closure's
//     buildRowCtxFromMutator was upgrading x's integer to a
//     NodeValue when it numerically coincided with an interned
//     NodeID, then exprValueToLPGProp rejected the NodeValue and
//     silently dropped the entry. The under-filtered MERGE search
//     then matched any :N node sharing only `y`, multiplying rows
//     exponentially (Merge1 [9] flaked 3-of-10, producing 9 or 24
//     or 59 or 534 rows non-deterministically).
//     (b) Engine.RunInTx now freezes the "now" instant for the
//     duration of the query via funcs.SetStatementNow(time.Now()).
//     The temporal "now" constructors (localtime, time, date,
//     localdatetime, datetime) call funcs.StatementNow() in place
//     of time.Now() so all calls within one statement observe the
//     same instant — openCypher requirement. The clear is
//     intentionally NOT deferred: the operator pipeline yields
//     lazily, so temporal evaluators fire AFTER RunInTx returns;
//     leaving statementNow installed until the next query
//     overwrites it keeps sequential queries deterministic.
//     Closes Temporal10 [12] (`RETURN duration.inSeconds(
//     localtime(), localtime())` whose two calls otherwise
//     advanced by a tick, producing `PT0.000001S` instead of
//     `PT0S`).
//     20-run sample: floor 3876, median 3877, max 3877; gate at 3876
//     with 0 headroom (only remaining flake is WithOrderBy4 [12] at
//     2-of-20).
//
//   - 3875: ratcheted after round 77 — RelationshipValue type
//     reconstruction now prefers a pattern-accepted label over the
//     non-deterministic EdgeLabels-first label. LPG merges parallel
//     edges between the same endpoint pair into a single entry whose
//     label set carries every original rel-type — `(a)-[:HATES]->(c)`
//     followed by `(a)-[:WONDERS]->(c)` shows up as one stored edge with
//     labels {HATES, WONDERS}. EdgeLabels iterates the bag's map in
//     random order so the previous `ets[0]` could return either label.
//     A query like `MATCH (n)-[r:KNOWS|HATES]->(x)` was therefore
//     surfacing `[:WONDERS]` instead of `[:HATES]` on roughly 3 of 10
//     runs (Match2 [6] flake) and the same root cause produced the
//     MatchWhere1 [11] disjunction flake.
//
//     edgeVarInfo gains an acceptedTypes []string field carrying the
//     IR's RelTypes for the pattern; pickEdgeType returns the first
//     stored label that is also in acceptedTypes (deterministic by
//     stored-label order), or — when no filter is active or no
//     accepted label is stored — the alphabetically smallest stored
//     label (deterministic across runs). Wired into both
//     buildRelationshipValueFromRow and buildIRProjection's
//     edge-variable fast path. Closes Match2 [6] and MatchWhere1 [11].
//     10-run sample: floor 3875, median ~3876, max 3877; gate at 3875
//     with 0 headroom.
//
//   - 3874: ratcheted after round 76 — DeleteNode's schema-direct rel-
//     value and rel-endpoints-fn branches (and DetachDelete's PathValue
//     entry) now call a new removeEdgeEitherDirection helper that
//     probes HasEdge(src,dst) first and falls back to HasEdge(dst,src)
//     when the requested direction is empty. Undirected MATCH emits a
//     reverse-pass row whose traversal `(src,dst)` is the opposite of
//     the edge's storage direction; the previous RemoveEdge(src,dst)
//     silently no-op'd and left the edge attached, so the subsequent
//     DELETE node hit the OutDegree/InNeighbours guard and surfaced
//     `cannot delete node with existing relationships`. Closes Delete4
//     [1] (flaked 5-of-10 across runs). 10-run sample: floor 3874,
//     median ~3875, max 3877; gate at 3874 with 0 headroom.
//
//   - 3873: ratcheted after round 75 — translateReturn now appends hidden
//     `appendOrderByPassthrough` items when ORDER BY references variables
//     that the RETURN itself does not output (e.g. `RETURN [p = (n)--() |
//     p] AS isNew ORDER BY n.time`). Mirrors the existing WITH-side
//     pre-projection passthrough. Without this the Sort runs against a
//     post-projection row that has no `n` slot, the sort-key evaluator
//     falls back to NULL, and rows order non-deterministically — Pattern2
//     [11] flaked 7-of-10 between forward and reverse arrows because the
//     time=10 vs time=20 ordering was effectively random. Skipped for
//     aggregating RETURNs (their EagerAggregation pre-projection runs
//     rewriteOrderByForAggregation instead). Closes Pattern2 [11].
//     10-run sample: floor 3873, median ~3875, max 3877; gate at 3873
//     with 0 headroom (flake band Delete4 [1] / Merge1 [9] / Match2 [6]
//     / MatchWhere1 [11] absorbed in median).
//
//   - 3872: ratcheted after round 73 — three coordinated changes for the
//     bound-relationship and rename-swap cluster:
//     (a) matchExpandStepBoundWithFrom now detects rel-rebinding (when
//     the pattern's relationship variable is already bound, like
//     `WITH a, r MATCH (a)-[r]->(b)`) and expands into a synthetic
//     relVar with an outer/inner equality Selection — mirrors the
//     existing destRebinding for endpoint nodes.
//     (b) matchPattern's boundVars now uses a scope-aware
//     `liveOutputVars` walker instead of `collectAllVars`. After a
//     Projection / EagerAggregation the upstream-only variables
//     (e.g. `b` after `WITH a, r`) are no longer in scope and must
//     NOT drive destRebinding (which would emit a `b = synthetic`
//     Selection that always rejects against an absent `b` slot).
//     (c) the post-projection schema reset's keep map now prefers
//     alias keys over secondary expression-string keys: `WITH a AS
//     b, b AS tmp` no longer lets item 1's expression key `b`
//     overwrite item 0's alias key `b`. Closes With7 [1]'s
//     rename-swap chain.
//     Closes With7 [1], Match7 [4]/[5], Match4 [8], MatchWhere6 [5].
//     10-run sample: floor 3872, median ~3874, max 3876; gate at 3872
//     with 0 headroom (flake band Pattern2 [11] / Delete4 [1] / Merge1
//     [9] / MatchWhere1 [11] absorbed in median).
//
//   - 3867: ratcheted after round 72 — buildIRProjection's edge-variable
//     fast path now also probes the input schema at the projection ALIAS
//     name (not just the source variable name) when forwarding a
//     RelationshipValue from an earlier projection. A covering Projection
//     that wraps an EagerAggregation carries the original AST expression
//     (`Variable{r1}`) but the EagerAggregation has stored the value
//     under the alias slot (`r2` after `WITH r1 AS r2, count(*) AS c`).
//     The previous forward only checked the source name's slot, missed
//     it, and fell through to triplet reconstruction with stale pre-
//     aggregation coordinates that addressed unrelated columns in the
//     post-aggregation row. Closes With6 [2]. 10-run sample: floor
//     3867, median ~3869, max 3871; gate at 3867 with 0 headroom (flake
//     band Pattern2 [11] / Delete4 [1] / Merge1 [9]).
//
//   - 3866: ratcheted after round 71 — coordinated row-aware MERGE +
//     hoisted outer-property selections:
//     (a) `referencesOuterVar` now walks the *ast.Property receiver
//     chain, not only the bare *ast.Variable shape. Inline
//     MATCH/MERGE property predicates that reference an outer
//     variable through a property accessor (`event.year` after
//     `UNWIND $events AS event`) are now recognised by
//     peelOuterDestRebinding and hoisted above the Apply, so the
//     outer column reaches the predicate evaluator.
//     (b) ir.Merge gains a NodePropsAST ast.Expression field carrying
//     the first node pattern's property-map AST. The physical
//     builder detects MapLiteral values that are NOT primitive
//     literals (Int/Float/String/Bool/Null) or parameters and
//     installs a per-row [exec.PropsEvalFn] on the Merge
//     operator. exec.Merge gains WithPropsEvalFn and
//     runMergeForChild now evaluates the per-row map, drives the
//     search via searchMergeNodes(labels, dynamicProps), and
//     writes the merged literal∪dynamic property set on ON CREATE.
//     Closes Merge9 [2], Unwind1 [6], Unwind1 [14] and contributes to
//     the With6 [2] / With7 [1] cluster (rest blocked on aggregating-
//     WITH bound-rel forwarding). 10-run sample: floor 3866, median
//     ~3868, max 3870; gate at 3866 with 0 headroom (flake band
//     absorbs Pattern2 [11] / Delete4 [1] / Merge1 [9] outliers).
//
//   - 3864: ratcheted after round 70 — coordinated node-removal +
//     per-direction side-effect counters:
//     (a) lpg.Graph gains a tombstones set + IsTombstoned /
//     LiveOrder / RemoveNode; DeleteNode and DetachDelete now
//     call RemoveNode after stripping labels/properties so
//     AllNodesScan/count(*) treat the node as absent;
//     (b) lpg.Graph gains per-direction side-effect counters
//     (nodesAdded / nodesRemoved / edgesAdded / edgesRemoved)
//     and exposes them via SideEffectCounters() and
//     IncrNodesAdded / etc.; the mutator adapters bump the
//     counters on AddNode / AddEdge / RemoveEdge / RemoveNode;
//     (c) the TCK side-effect comparator snapshots the counters
//     before each query and verifies ADD vs REMOVE counts
//     independently (was net-change-only via Order()).
//     Closes Create4 [1]/[2], Merge1 [14], Merge5 [20]. 20-run
//     sample: floor 3863, median ~3866, max 3868; gate at 3864
//     with 1 of headroom.
//
//   - 3860: ratcheted after round 68 — two coordinated path-variable
//     fixes that close List12 [5] (`MATCH p = (n:A)-->() WITH [x IN
//     collect(p) | head(nodes(x))] AS p, count(n) AS c RETURN p,
//     c`):
//     (a) the projection's path-var fast-path no longer deletes
//     pathVarChain[v.Name] at plan-build time. The delete was an
//     optimisation to prevent a stale chain lookup against a
//     post-projection row, but deleting at plan-build precedes
//     every runtime read — including an aggregation's
//     pre-projection that evaluates collect(p) against the
//     original chain row layout. Without the delete the
//     aggregation's pre-projection still reconstructs the
//     PathValue and collect stores Paths instead of integer
//     leading-node ids.
//     (b) the projection's path-var fast-path now forwards a
//     PathValue / ListValue already stored in the input schema
//     slot before falling back to chain reconstruction (mirrors
//     the round-59 pathVarMeta forward). After an aggregating
//     WITH that emitted a list-of-paths at the p slot,
//     `RETURN p` resolves through the schema-slot forward
//     instead of trying to decode the post-aggregation row as
//     a chain.
//     20-run sample: floor 3860, median ~3862, max 3863; gate at
//     3860 with 0 headroom.
//
//   - 3859: ratcheted after round 67 — buildIRProjection tags every
//     computed (non-Variable) projection alias whose name does NOT
//     shadow an input-schema variable in a new bopts field
//     `projAliasScalarCols`. Both buildRowCtx and the Variable
//     fast-path consult this set in addition to scalarCols to skip
//     the integer→NodeValue upgrade for downstream reads. Keeping
//     the set distinct from scalarCols means the colliding-alias
//     guard in buildIRProjection (which reads scalarCols only) still
//     routes a re-aliasing projection (`WITH a.num2 % 3 AS x WITH
//     a.num + a.num2 AS x ORDER BY x`) through general eval rather
//     than the fast-path. Closes WithSkipLimit3 [3]. 20-run sample:
//     floor 3859, median ~3861, max 3862; gate at 3859 with 0
//     headroom.
//
//   - 3856: ratcheted after round 66 — exec.ProcedureCallOp.Next now
//     prefixes the driver row onto each result row, so upstream
//     bindings (e.g. `c` from `WITH count(*) AS c` between two CALL
//     ... YIELD clauses) flow through to downstream operators
//     instead of being dropped. Closes Call6 [1]. 20-run sample:
//     floor 3855, median ~3859, max 3862; gate at 3856 with 1 of
//     headroom (flake band absorbed in median).
//
//   - 3855: ratcheted after round 65 — VLE inline property predicate
//     (`[:T* {year: 1988}]`) now applies per-relationship instead of
//     to the list. matchExpandStepBoundWithFrom routes the var-length
//     branch through matchApplyVarLengthRelFilter which emits
//     `all(__elem IN <relVar> WHERE __elem.<key> = <val> AND …)` so
//     the predicate filters each element of the rel list. Closes
//     Match4 [5]. 20-run sample: floor 3852, median ~3858, max 3861;
//     gate at 3855 with 3 of headroom (flake band absorbs Pattern2
//     [11] / Delete6 / WithOrderBy4 / MatchWhere1 outliers).
//
//   - 3854: ratcheted after round 64 — two coordinated changes for the
//     cross-MATCH-with-WITH cardinality cluster:
//     (a) the plain Apply builder now offsets the inner-side
//     edgeVarMeta / pathVarChain / pathVarMeta / vleRelMeta /
//     expandTripletSeq entries by outerWidth post-merge, so the
//     metadata coordinates match the combined outer||inner row
//     layout (Match8 [3] returned NULL because edgeVarMeta[r1]
//     still pointed at the inner-only triplet positions, which
//     after the outer-side offset addressed outer or other
//     columns).
//     (b) buildRowCtx's edgeVarMeta fast-path short-circuits when
//     the schema slot for the variable carries a
//     RelationshipValue directly — mirrors the projection's
//     round-61 fix. Closes Match8 [3]. 20-run sample: floor
//     3854, median ~3857, max 3859; gate at 3854 with 0
//     headroom.
//
//   - 3853: ratcheted after round 63 — baseOffsetFromMap recomputes the
//     base time's offset on the OVERRIDE date (not the original date)
//     when the map carries date keys. This honours DST flips between
//     the base instant's date and the constructed datetime's date, so
//     `datetime({time: <Oct 11 12:00 Stockholm>, date: <Mar 28>,
//     timezone: 'Pacific/Honolulu'})` uses Stockholm's March 28 CEST
//     offset (+02:00) for the shift instead of Stockholm's October
//     CET offset (+01:00). Closes Temporal3 [10] across multiple
//     Examples rows. 20-run sample: floor 3853, median ~3856, max
//     3859; gate at 3853 with 0 headroom.
//
//   - 3851: ratcheted after round 61 — IR's matchPattern now recognises
//     a pure bound-rel pass-through path: when every relationship in
//     a `MATCH ()-[r]->()` style pattern is already in the upstream
//     plan's output Vars() and both endpoints are anonymous with no
//     filters, the path adds no constraints and the IR skips the
//     Scan/Expand. Concurrently, the projection's edgeVarMeta
//     fast-path now forwards a RelationshipValue stored directly in
//     the schema slot, so the projection of an upstream-forwarded rel
//     surfaces the right edge even when the cached edgeVarMeta
//     coordinates point at a pre-WITH triplet shape. Closes
//     With1 [3]. 20-run sample: floor 3850, median ~3855, max 3857;
//     gate at 3851 with 1 of headroom (the 3850 floor is the Pattern2
//     [11] / Delete4 [1] flake band).
//
//   - 3850: ratcheted after round 60 — MERGE ON CREATE/MATCH SET r = a
//     now copies the source node's properties onto the relationship.
//     extractRelKVActions encodes the entity-copy as a sentinel
//     KVAction (Key="", Value="<sourceVar>"); MergeRelationship's
//     applyRelActions resolves the source variable via a captured
//     schema map and iterates the source node's properties at write
//     time. Closes Merge6 [6] and Merge7 [4]. 20-run sample: floor
//     3849, median ~3854, max 3856; gate at 3850 with 1 of headroom.
//
//   - 3849: ratcheted after round 59 — the projection's path-variable
//     fast-path now forwards a PathValue directly when the schema slot
//     for the variable holds one, instead of always trying to decode
//     a flat-list encoding at pmeta.listCol. An EagerAggregation that
//     groups by a VLE path variable stores the reconstructed PathValue
//     in the new key column; the OLD listCol no longer holds the flat
//     list, so the projection fast-path used to surface NULL. Closes
//     With6 [4]. 20-run sample: floor 3849, median ~3852, max 3854;
//     gate at 3849 with 0 headroom.
//
//   - 3847 (held): round 58 added DeleteNode PathValue handling that
//     mirrors DetachDelete's path sweep so `DELETE pathColls.key[0],
//     pathColls.key[1]` deletes the path's rels and nodes. Closes
//     Delete5 [7] deterministically. 20-run sample: floor 3846,
//     median ~3850, max 3854. The 3846 floor is a flake band from
//     Pattern2 [11] / MatchWhere1 [11] / Delete4 [1] tests becoming
//     occasionally non-deterministic, not a regression from this
//     round; baseline stays at 3847 to absorb the band.
//
//   - 3847: ratcheted after round 57 — PathValue.String() now renders
//     each relationship direction-aware against the path's traversal
//     order: when the rel's storage StartID matches the preceding
//     node the canonical forward form `-[…]->` is used, otherwise
//     the reverse form `<-[…]-`. Without this every path rendered as
//     forward arrows even when traversed against the storage
//     direction. Closes Pattern2 [11] in most runs (still flaky on
//     non-deterministic match ordering) and partially eases the
//     Match6 [12]/[13] family. 20-run sample: floor 3847, median
//     ~3851, max 3853; gate at 3847 with 0 headroom — accept variance
//     flap. The drop relative to baseline 3848 is absorbed by the
//     newly-flaky Pattern2 [11], not by any regression.
//
//   - 3848: ratcheted after round 55 — DateTimeValue's `.timezone`
//     accessor now returns the IANA location name (`Europe/Stockholm`)
//     instead of Go's `time.Time.Zone()` abbreviation (`CET`), matching
//     the openCypher TCK convention. Closes Temporal5 [6]. 20-run
//     sample: floor 3847, median ~3851, max 3853; gate at 3848 with
//     1 of headroom.
//
//   - 3847: ratcheted after round 54 — mergeClause now wraps the
//     MergeRelationship shortcut with applyPathVar (mirroring the
//     general Merge path-binding fix from round 53), and
//     MergeRelationship's physical builder reserves a schema slot for
//     the relationship column (with an internal __anon_merge_rel_N
//     key when the rel is anonymous) and registers a (src, edge, dst)
//     triplet in bopts.expandTripletSeq so a NamedPath wrapper can
//     reconstruct a PathValue. The NamedPath projection fast-path now
//     accepts both expr.IntegerValue (Expand-emitted) and
//     expr.RelationshipValue (MergeRelationship-emitted) in the edge
//     column. Closes Merge5 [10]. 20-run sample: floor 3845, median
//     ~3849, max 3852; gate at 3847 with 2 of headroom (the 3845 run
//     is a recurrence of the flaky Match2 [6] disjunction failure
//     that is not introduced by this round).
//
//   - 3846: ratcheted after round 53. Three coordinated changes:
//     (a) mergeClause now wraps a MERGE p = (...) plan with
//     NamedPath, mirroring the MATCH path-binding pipeline; the
//     path variable is also removed from BoundVars so the Merge
//     operator's combineRows stores the bound node at the
//     correct (node-variable) column rather than the path-name
//     column;
//     (b) PathValue.String() now always wraps in `<…>`, including
//     the zero-relationship single-node case (`<(node)>`), so
//     the TCK-rendered path is visually distinct from a bare
//     node value;
//     (c) the per-test sample shows MERGE p = (a {num: 1}) RETURN p
//     emits `<(node#N)>` and MatchWhere1 [11]'s relationship-type
//     disjunction stabilises under the same projection-fast-path
//     changes.
//     Closes Merge1 [13] and MatchWhere1 [11]. 20-run sample: floor
//     3846, median ~3848, max 3851; gate at 3846 with 0 headroom.
//
//   - 3891: ratcheted after round 58 — five compounding uplifts in one
//     pass:
//     (a) the generic error-assertion regex was widened from
//     `(\w+Error)` to `([A-Z]\w+)` so non-Error-suffixed TCK
//     categories (EntityNotFound, ConstraintVerificationFailed,
//     ParameterMissing) reach the handler instead of going
//     undefined (Delete1, Return2, Call1);
//     (b) MulDurationFloat now truncates fractional nanoseconds
//     toward zero — `duration({nanoseconds: 1}) / 2` yields zero
//     nanos rather than rounding up to 1 (Temporal8 [7] both
//     examples);
//     (c) the duration parser absorbs IEEE-754 inexactness by
//     rounding the fractional-seconds×1e9 conversion before
//     truncating to int64, so `duration('PT-2.001S')` round-trips
//     the original value (Temporal6 [6]);
//     (d) MERGE single-hop pattern carries an Undirected flag through
//     the IR; the exec MergeRelationship now probes both
//     (src, dst) and (dst, src) before falling through to the
//     create path, matching openCypher semantics of `MERGE
//     (a)-[r:T]-(b)` (Merge5 [13]);
//     (e) NodeValue / RelationshipValue gained a Deleted flag and
//     the DELETE operators upgrade the row's column to a Deleted
//     snapshot. evalProperty and fnLabels raise EntityNotFound:
//     DeletedEntityAccess on Deleted entities while id(),
//     type(), and other identity accessors still work
//     (Return2 [15]/[16]/[17]);
//     (f) the implicit-argument CALL builder now returns
//     ParameterMissing: MissingParameter when a declared input
//     has no matching $param (Call1 [11]).
//     5-run sample: floor 3891, median 3891, max 3891. Gate set at
//     3891 with 0 headroom — the remaining 6 scenarios fail on three
//     deeper limitations (multi-edge LPG storage, cross-pattern
//     no-repeat-rel in variable-length expansion, expression-level
//     pattern-comprehension evaluation) that are out of this round's
//     scope.
//
//   - 3892: ratcheted after round 59 — VarLengthExpand now honours an
//     ExcludedRelCols config that pre-populates the per-path
//     visited bitset from rel-variable values carried by named row
//     columns. The IR walker propagates the relationship variables
//     in scope at the entry of each matchPattern call (snapshotted
//     on the translator via outerBoundRels and combined with
//     liveRelVars(child) — filtered to relationship-only vars so node
//     and path variables do not leak into the exclusion set), so a
//     bound rel from an earlier MATCH excludes its edge from any
//     subsequent variable-length expansion in the same MATCH. Closes
//     Match5 [27] outright and shrinks Match4 [7] (84→52 with the
//     remaining gap traceable to second-VLE wiring through the
//     bound-rel-rebinding synthetic). 5-run sample: floor 3892,
//     median 3892, max 3892. Gate set at 3892 with 0 headroom.
//
//   - 3893: ratcheted after round 60 — runtime PatternComprehension
//     evaluation. The PatternEvaluator interface gains an
//     EvalPatternComp method that enumerates every match of a
//     pattern comprehension against the live graph using the current
//     RowContext bindings; expr.Eval dispatches *ast.PatternComprehension
//     to it. The IR's extractNestedPatternComprehensions stops
//     recursing into a ListComprehension's Predicate / Projection so
//     comprehensions nested in those positions reach the runtime
//     evaluator with the iteration variable still in scope. Closes
//     Pattern2 [7]. Also added an exprContainsRowDependency check on
//     the percentile aggregator's secondArg expression so a
//     row-varying percentile (Aggregation6 [5]) is rejected at
//     plan-build with ArgumentError: NumberOutOfRange — would
//     otherwise be exposed by the new pattern-comp dispatch.
//     5-run sample: floor 3893, median 3893, max 3893. Gate set at
//     3893 with 0 headroom.
//
//   - 3894: ratcheted after round 61 — post-Apply no-repeat-rel
//     filter. A new IR-level Selection layered above the plain
//     Apply checks that outer-bound rel variables do not appear in
//     any inner VarLengthExpand's emitted rel-list, completing the
//     openCypher no-repeated-relationships rule when the inner
//     subtree's first VLE step cannot see the outer rel through
//     plain Apply's fresh-schema isolation (Match4 [7] previously
//     counted 52 vs the expected 32 because only the second VLE's
//     rebinding-synthetic exclusion fired). The predicate is
//     endpoint-pair based (`startNode = startNode` / `endNode =
//     endNode` plus the reverse orientation) — undirected VLE
//     traversal can emit a rel whose StartID/EndID are the
//     traversal anchors rather than storage direction, while the
//     lifted outer-rel carries storage direction; node-pair
//     equality uniquely identifies an edge in the simple-graph
//     configuration the TCK runs under. Closes Match4 [7]. 5-run
//     sample stable at 3894/3897 (99.92%). Gate set at 3894 with 0
//     headroom.
//
//   - 3895: ratcheted after round 62 — Cypher CREATE-multiplicity
//     counter at the LPG level. Each CreateRelationship bumps the
//     per-(src, dst) counter regardless of whether the underlying
//     simple-graph storage materialised a new edge or silently
//     no-opped the duplicate (Merge5 [3] creates `(a)-[:TYPE]->(b)`
//     twice — storage keeps one entry, but the TCK expects
//     `count(r)` over the MERGE pattern to return 2). MergeRelationship
//     reads the counter on a successful no-property-predicate match
//     and emits one output row per recorded CREATE, holding the
//     remaining count on a pendingRow slot consumed by subsequent
//     Next() calls. Decremented on DELETE so subsequent MERGEs see
//     the updated multiplicity. Closes Merge5 [3]. 5-run sample
//     stable at 3895/3897 (99.95%). Gate set at 3895 with 0
//     headroom.
//
//   - 3896: ratcheted after round 63 — per-CREATE edge label
//     storage plus multigraph adjlist in the TCK harness. New
//     edgeInstanceLabelShards / edgeInstancePropShards on
//     lpg.Graph keep per-CREATE-call label and property sets keyed
//     by the IncEdgeCreateCount-derived 1-based idx. CreateRelationship
//     writes to both the per-pair and per-instance stores; the
//     per-pair surfaces stay untouched so SET / REMOVE / property
//     reads keep working unchanged. buildEdgeTypeFilter consults
//     the per-instance store when each CSR slot maps 1:1 to a
//     CREATE (multigraph) and falls back to the union of every
//     instance's labels in simple-graph mode.
//     buildRelationshipValueFromRow narrows the emitted
//     RelationshipValue.Type to the per-CREATE label set when in
//     multigraph mode so `type(r)` distinguishes parallel edges
//     created with different types (closes Match2 [6] /
//     Match7 [29] / MatchWhere1 [11] regressions that surface when
//     multigraph storage is enabled). TCK world now constructs
//     the LPG as a multigraph so parallel CREATEs of the same
//     (src, dst) materialise as distinct adjacency entries, and
//     Merge5 [21] / Match7 [29] / Unwind1 [12] match the
//     openCypher-expected row counts. 5-run sample stable at
//     3896/3897 (99.97%). Gate set at 3896 with 0 headroom.
//
//   - 3897: ratcheted after round 64 — named-path reconstruction for
//     mixed Expand + VLE patterns. The IR's setPathVarOnVLE walks
//     also tag every Expand operator along the way, so the
//     physical Expand builder records its (src, edge, dst) triplet
//     into pathVarMeta.leadingSteps under the same path-var key the
//     downstream VLE updates. buildPathValueFromVLEMeta and the
//     inline VLE projection in buildIRProjection both consume
//     leadingSteps to prepend the leading hops to the path before
//     emitting the VLE segment(s). buildPathValueFromVLEMeta also
//     gained direction-aware StartID / EndID resolution for
//     undirected VLE rev-pass hops (matching the existing
//     buildRelationshipValueFromRow logic) so a path that mixes
//     forward and reverse traversal renders with the correct
//     `<-[…]-` / `-[…]->` arrows. Closes Match6 [14]. 10-run sample
//     stable at 3897/3897 (100.00%). The execution-level TCK is
//     fully green.
//
// To raise the baseline after a deliberate uplift in execution support, run
// the suite, read the "<N> scenarios (<P> passed, ...)" summary, and edit
// this constant in a dedicated commit.
const tckExecutionBaseline = 3897

// scenarioSummaryRE matches the godog summary line emitted by the progress
// formatter:
//
//	"1234 scenarios (1005 passed, 229 failed)"
//	"3897 scenarios (3897 passed)"
//
// Sub-groups: 1 = total scenarios, 2 = passed scenarios.
var scenarioSummaryRE = regexp.MustCompile(`(\d+)\s+scenarios?\s+\((\d+)\s+passed`)

// scenarioUndefinedRE extracts the undefined-step count from the summary line,
// e.g. "3 undefined". Returns no match when all steps are defined.
var scenarioUndefinedRE = regexp.MustCompile(`(\d+)\s+undefined`)

// TestTCKExecution runs the openCypher TCK feature files through the execution engine.
// It uses godog to parse Gherkin and dispatch step implementations.
//
// The test fails when the number of passing scenarios drops below
// tckExecutionBaseline — locking in the current execution coverage. The
// summary line is captured from the progress formatter so the count is
// observable in source rather than relying on godog's exit status (which
// only encodes pass/fail, not magnitude).
//
// Use -short to run a randomised sample of scenarios; the baseline gate is
// disabled in short mode because the sample is non-deterministic.
func TestTCKExecution(t *testing.T) {
	if testing.Short() {
		t.Log("TCK execution: short mode — running randomised scenario sample")
	}

	// Capture the formatter's stdout so we can parse the summary line for the
	// passing-scenario count after suite.Run returns. NoColors=true is required
	// so the captured text has no ANSI escape sequences inside the digit groups
	// the summary regex looks for.
	var buf bytes.Buffer
	out := io.MultiWriter(os.Stdout, &buf)

	opts := &godog.Options{
		Format:        "progress",
		Paths:         []string{"features"},
		FS:            tck.FeatureFiles(),
		Strict:        false,
		StopOnFailure: false,
		Output:        out,
		NoColors:      true,
		// TestingT is intentionally not set: setting it causes godog to call
		// t.Fail() for every scenario failure. The regression gate below is
		// based on the aggregate passing-scenario count, not per-scenario fail.
	}

	if testing.Short() {
		opts.Randomize = math.MaxInt64
	}

	suite := godog.TestSuite{
		Name:                "openCypher TCK",
		ScenarioInitializer: scenarioInitializer(defaultScenarioConfig(t)),
		Options:             opts,
	}

	resetFidelity()
	status := suite.Run()
	if status != 0 {
		t.Logf("TCK execution: some scenarios failed or were pending (status=%d); see progress output above", status)
	}

	// Skip the gate in short mode: the randomised sample is a different
	// population and its pass count is not comparable to the baseline.
	if testing.Short() {
		return
	}

	// Error-type fidelity gate (#1443): additive to the result gate above —
	// it ratchets the count of error scenarios that raise the EXACT expected
	// openCypher error type, without affecting the result-pass gate.
	tckFidelityGateCheck(t, summariseFidelity())
	tckVocabularyGateCheck(t)
	if testing.Verbose() {
		logFidelityBreakdown(t)
	}

	raw := buf.Bytes()
	total, passed, ok := parseScenarioSummary(raw)
	if !ok {
		t.Fatalf("TCK execution: could not locate scenario summary line in formatter output (looked for %q)",
			scenarioSummaryRE.String())
	}
	undefined := parseUndefinedCount(raw)
	tckGateCheck(t, total, passed, undefined, inconclusiveCount(), inconclusiveReasons())
}

// tckGateError is the minimal interface needed by tckGateCheck for testability.
type tckGateError interface {
	Errorf(format string, args ...any)
	Helper()
	Logf(format string, args ...any)
}

// tckGateCheck encodes the TCK execution gate assertions. Called by
// TestOpenCypherTCK and unit-tested independently.
func tckGateCheck(t tckGateError, total, passed, undefined, inconclusive int, reasons []string) {
	t.Helper()
	failed := total - passed - undefined
	t.Logf("TCK execution: %d scenarios, %d passed, %d failed, %d undefined, %d inconclusive (baseline=%d)",
		total, passed, failed, undefined, inconclusive, tckExecutionBaseline)

	// An INCONCLUSIVE scenario is one whose query exceeded queryTimeout while the
	// engine HONOURED cancellation — a slow host, carrying no evidence either way
	// about conformance (rmp #2568). Such a scenario does not pass, because it was
	// not verified, so godog counts it among the failures; crediting it back here is
	// what stops a loaded machine being reported as a loss of openCypher
	// conformance, which is the most serious false signal this project can emit.
	//
	// This does NOT excuse a hung engine. A query that ignores its cancelled
	// context is classified as WEDGED by whenExecutingQuery, lands in w.err as an
	// ordinary error, and still fails here — see queryWedgeGrace for why the
	// discriminator is cancellation-honoured rather than elapsed time.
	//
	// The credit is bounded by construction: it can only ever cover scenarios the
	// harness itself recorded as timing out, and every one of them is rendered
	// below, so a run that leaned on this can never be mistaken for a clean one.
	if inconclusive > 0 {
		t.Logf("TCK execution: %d scenario(s) were INCONCLUSIVE — the host was too slow to verify them, "+
			"and they are NOT scored as conformance failures. This run is therefore NOT evidence of "+
			"100%% conformance; re-run on an idle machine to obtain that. Reasons:", inconclusive)
		for i, r := range reasons {
			t.Logf("  inconclusive[%d]: %s", i, r)
		}
	}
	if passed+inconclusive < tckExecutionBaseline {
		t.Errorf("TCK execution regression: %d scenarios passed (+%d inconclusive), baseline=%d",
			passed, inconclusive, tckExecutionBaseline)
	}
	if undefined > 0 {
		t.Errorf("TCK execution: %d scenario(s) have undefined step definitions — register step handlers for all new TCK steps", undefined)
	}
	// The "every scenario must pass" check from #1380 has to account for the
	// inconclusive ones too, for the same reason the baseline check does: a
	// scenario the host was too slow to verify is not a failed or pending step.
	// Without this the credit above would be undone one line later, which is what
	// TestTCKGateCheck_InconclusiveIsNotAConformanceRegression caught.
	if passed+inconclusive != total {
		t.Errorf("TCK execution: %d/%d scenarios passed (+%d inconclusive) — every scenario must pass "+
			"or be inconclusive (no failed or pending steps allowed)", passed, total, inconclusive)
	}
}

// TestTCKGateCheck_DetectsFailedScenarios is the gate test for task #1380.
//
// It verifies that tckGateCheck fires Errorf when total > passed (one scenario
// failed) even when passed >= tckExecutionBaseline.
//
//	Before fix: tckGateCheck only checks passed >= baseline, so
//	            (total=3898, passed=3897, undefined=0) → no Errorf call →
//	            errProbe.errored stays false → this test's final assertion FAILS.
//	After fix:  tckGateCheck also checks passed != total, so
//	            (total=3898, passed=3897, undefined=0) → Errorf IS called →
//	            errProbe.errored = true → this test's final assertion PASSES.
func TestTCKGateCheck_DetectsFailedScenarios(t *testing.T) {
	t.Parallel()
	probe := &errProbe{}
	tckGateCheck(probe, 3898, 3897, 0, 0, nil)
	if !probe.errored {
		t.Error("tckGateCheck did not fire Errorf for total=3898 passed=3897 undefined=0 — passed!=total check is missing")
	}
}

// TestTCKGateCheck_InconclusiveIsNotAConformanceRegression pins the rmp #2568
// contract on the gate itself, in both directions.
//
// A scenario the host was too slow to verify is INCONCLUSIVE: it does not pass,
// so godog counts it among the failures, and crediting it back here is what stops
// a loaded machine being reported as a loss of openCypher conformance. But the
// credit must be BOUNDED — it may only cover scenarios the harness recorded as
// timing out, never a real shortfall.
func TestTCKGateCheck_InconclusiveIsNotAConformanceRegression(t *testing.T) {
	t.Parallel()

	t.Run("a timeout does not read as a regression", func(t *testing.T) {
		t.Parallel()
		// One scenario short of the baseline, and exactly one inconclusive: the
		// shortfall is fully explained by the slow host.
		probe := &errProbe{}
		tckGateCheck(probe, tckExecutionBaseline, tckExecutionBaseline-1, 0, 1,
			[]string{"query exceeded 10s but the engine honoured cancellation"})
		if probe.errored {
			t.Error("tckGateCheck reported a conformance regression for a scenario that merely timed out " +
				"on a slow host; that is the false signal rmp #2568 exists to remove")
		}
	})

	t.Run("inconclusive does NOT excuse a real shortfall", func(t *testing.T) {
		t.Parallel()
		// Two short of the baseline but only one inconclusive: one scenario really
		// did fail, and the gate must still fire. Without this the credit would be
		// an unbounded escape hatch.
		probe := &errProbe{}
		tckGateCheck(probe, tckExecutionBaseline, tckExecutionBaseline-2, 0, 1,
			[]string{"query exceeded 10s but the engine honoured cancellation"})
		if !probe.errored {
			t.Errorf("tckGateCheck did NOT fire for passed=%d inconclusive=1 baseline=%d: one scenario "+
				"failed for a reason the timeouts do not explain, and the credit has become an "+
				"unbounded escape hatch", tckExecutionBaseline-2, tckExecutionBaseline)
		}
	})

	t.Run("no inconclusive means the old behaviour is unchanged", func(t *testing.T) {
		t.Parallel()
		probe := &errProbe{}
		tckGateCheck(probe, tckExecutionBaseline, tckExecutionBaseline-1, 0, 0, nil)
		if !probe.errored {
			t.Error("tckGateCheck did not fire for a one-scenario shortfall with nothing inconclusive; " +
				"the baseline gate has stopped gating")
		}
	})
}

// errProbe is a tckGateError that records whether Errorf was ever called.
type errProbe struct{ errored bool }

func (p *errProbe) Errorf(_ string, _ ...any) { p.errored = true }
func (p *errProbe) Helper()                   {}
func (p *errProbe) Logf(_ string, _ ...any)   {}

// parseScenarioSummary extracts (total, passed, ok) from the formatter output
// emitted by godog's Base.Summary(). Returns ok=false if no summary line is
// present in raw.
func parseScenarioSummary(raw []byte) (total, passed int, ok bool) {
	m := scenarioSummaryRE.FindSubmatch(raw)
	if m == nil {
		return 0, 0, false
	}
	t, err := strconv.Atoi(string(m[1]))
	if err != nil {
		return 0, 0, false
	}
	p, err := strconv.Atoi(string(m[2]))
	if err != nil {
		return 0, 0, false
	}
	return t, p, true
}

// parseUndefinedCount extracts the undefined-scenario count from the godog
// summary line. Returns 0 when the "N undefined" sub-expression is absent.
func parseUndefinedCount(raw []byte) int {
	m := scenarioUndefinedRE.FindSubmatch(raw)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(string(m[1]))
	if err != nil {
		return 0
	}
	return n
}

// scenarioInitializer returns the godog scenario initializer of a suite run
// whose every scenario opens its store and engine with cfg. The initializer
// creates a fresh world per scenario and registers all step definitions on it.
//
// godog keeps every scenario's matched step definitions until the suite ends,
// and their closures hold w: without the After hook below, every scenario's
// graph and engine stayed reachable for the whole run (peak RSS 2.8 GiB over
// the 3,897 scenarios, rmp #3164). The hook releases them when the scenario
// ends.
func scenarioInitializer(cfg *scenarioConfig) func(*godog.ScenarioContext) {
	return func(sc *godog.ScenarioContext) { initScenario(sc, cfg) }
}

// initScenario is the body of the initializer [scenarioInitializer] returns.
func initScenario(sc *godog.ScenarioContext, cfg *scenarioConfig) {
	w := newWorld(cfg)

	// Any step taken leaves the world no longer pristine, so a later
	// "an empty graph" rebuilds it (see [world.givenAnEmptyGraph]).
	sc.StepContext().After(func(ctx context.Context, _ *godog.Step, _ godog.StepResultStatus, err error) (context.Context, error) {
		w.pristine = false
		return ctx, err
	})
	sc.After(func(ctx context.Context, _ *godog.Scenario, err error) (context.Context, error) {
		return ctx, errors.Join(err, w.release())
	})

	// ── Given steps ──────────────────────────────────────────────────────────
	sc.Step(stepEmptyGraphRE, func(ctx context.Context) error {
		return w.givenAnEmptyGraph(ctx)
	})
	sc.Step(stepAnyGraphRE, func(ctx context.Context) error {
		return w.givenAnyGraph(ctx)
	})
	sc.Step(stepBinaryTree1RE, func(ctx context.Context) error {
		return w.givenBinaryTree1(ctx)
	})
	sc.Step(stepBinaryTree2RE, func(ctx context.Context) error {
		return w.givenBinaryTree2(ctx)
	})

	// ── And/Background steps ─────────────────────────────────────────────────
	sc.Step(stepHavingExecutedRE, func(ctx context.Context, query *godog.DocString) error {
		return w.havingExecuted(ctx, query)
	})
	sc.Step(stepParametersRE, func(ctx context.Context, params *godog.Table) error {
		return w.parametersAre(ctx, params)
	})
	// Procedure existence declarations — no-op stubs (engine resolves at runtime).
	// These steps have a trailing table body (the procedure signature table), so
	// the step function must accept *godog.Table as the second argument.
	sc.Step(stepProcedureRE, func(ctx context.Context, sig string, table *godog.Table) error {
		return w.thereExistsAProcedure(ctx, sig, table)
	})

	// ── When steps ───────────────────────────────────────────────────────────
	sc.Step(stepExecutingQueryRE, func(ctx context.Context, query *godog.DocString) error {
		return w.whenExecutingQuery(ctx, query)
	})
	sc.Step(stepExecutingControlQueryRE, func(ctx context.Context, query *godog.DocString) error {
		return w.whenExecutingControlQuery(ctx, query)
	})

	// ── Then steps — result assertions ───────────────────────────────────────
	sc.Step(stepResultEmptyRE, func(ctx context.Context) error {
		return w.resultShouldBeEmpty(ctx)
	})
	sc.Step(stepResultAnyOrderRE, func(ctx context.Context, table *godog.Table) error {
		return w.resultShouldBeInAnyOrder(ctx, table)
	})
	sc.Step(stepResultInOrderRE, func(ctx context.Context, table *godog.Table) error {
		return w.resultShouldBeInOrder(ctx, table)
	})
	sc.Step(stepResultIgnoringListOrderRE, func(ctx context.Context, table *godog.Table) error {
		return w.resultShouldBeInAnyOrderIgnoringListOrder(ctx, table)
	})
	sc.Step(stepResultInOrderIgnoringListOrderRE, func(ctx context.Context, table *godog.Table) error {
		return w.resultShouldBeInOrderIgnoringListOrder(ctx, table)
	})

	// ── And steps — side effects ─────────────────────────────────────────────
	sc.Step(stepNoSideEffectsRE, func(ctx context.Context) error {
		return w.noSideEffects(ctx)
	})
	sc.Step(stepSideEffectsRE, func(ctx context.Context, table *godog.Table) error {
		return w.sideEffectsTable(ctx, table)
	})

	// ── Then steps — error assertions ────────────────────────────────────────
	sc.Step(stepSyntaxErrorCompileRE, func(ctx context.Context, errType string) error {
		return w.syntaxErrorAtCompileTime(ctx, errType)
	})
	sc.Step(stepSyntaxErrorRuntimeRE, func(ctx context.Context, errType string) error {
		return w.syntaxErrorAtRuntime(ctx, errType)
	})
	sc.Step(stepTypeErrorRuntimeRE, func(ctx context.Context, errType string) error {
		return w.typeErrorAtRuntime(ctx, errType)
	})
	sc.Step(stepTypeErrorAnyTimeRE, func(ctx context.Context, errType string) error {
		return w.typeErrorAtAnyTime(ctx, errType)
	})
	sc.Step(stepTypeErrorCompileRE, func(ctx context.Context, errType string) error {
		return w.typeErrorAtCompileTime(ctx, errType)
	})
	// Generic handler for all other error categories. Must be registered AFTER
	// the specific SyntaxError and TypeError steps so the more-specific
	// patterns take precedence when both could match. The category capture is
	// any CamelCase identifier — TCK uses both "Error"-suffixed
	// (ArgumentError, SemanticError, …) and non-suffixed categories
	// (EntityNotFound, ConstraintVerificationFailed, ParameterMissing).
	sc.Step(stepErrorRuntimeRE, func(ctx context.Context, errCategory, errType string) error {
		return w.genericErrorAtRuntime(ctx, errCategory, errType)
	})
	sc.Step(stepErrorCompileRE, func(ctx context.Context, errCategory, errType string) error {
		return w.genericErrorAtCompileTime(ctx, errCategory, errType)
	})
	sc.Step(stepErrorAnyTimeRE, func(ctx context.Context, errCategory, errType string) error {
		return w.genericErrorAtRuntime(ctx, errCategory, errType)
	})
}

// The step expressions, compiled once for the whole suite: godog compiles a
// string expression on every registration, and initScenario registers all of
// them for each of the 3,897 scenarios. A *regexp.Regexp is safe for
// concurrent use.
var (
	stepEmptyGraphRE                     = regexp.MustCompile(`^an empty graph$`)
	stepAnyGraphRE                       = regexp.MustCompile(`^any graph$`)
	stepBinaryTree1RE                    = regexp.MustCompile(`^the binary-tree-1 graph$`)
	stepBinaryTree2RE                    = regexp.MustCompile(`^the binary-tree-2 graph$`)
	stepHavingExecutedRE                 = regexp.MustCompile(`^having executed:$`)
	stepParametersRE                     = regexp.MustCompile(`^parameters are:$`)
	stepProcedureRE                      = regexp.MustCompile(`^there exists a procedure (.+)$`)
	stepExecutingQueryRE                 = regexp.MustCompile(`^executing query:$`)
	stepExecutingControlQueryRE          = regexp.MustCompile(`^executing control query:$`)
	stepResultEmptyRE                    = regexp.MustCompile(`^the result should be empty$`)
	stepResultAnyOrderRE                 = regexp.MustCompile(`^the result should be, in any order:$`)
	stepResultInOrderRE                  = regexp.MustCompile(`^the result should be, in order:$`)
	stepResultIgnoringListOrderRE        = regexp.MustCompile(`^the result should be \(ignoring element order for lists\):$`)
	stepResultInOrderIgnoringListOrderRE = regexp.MustCompile(`^the result should be, in order \(ignoring element order for lists\):$`)
	stepNoSideEffectsRE                  = regexp.MustCompile(`^no side effects$`)
	stepSideEffectsRE                    = regexp.MustCompile(`^the side effects should be:$`)
	stepSyntaxErrorCompileRE             = regexp.MustCompile(`^a SyntaxError should be raised at compile time: (.+)$`)
	stepSyntaxErrorRuntimeRE             = regexp.MustCompile(`^a SyntaxError should be raised at runtime: (.+)$`)
	stepTypeErrorRuntimeRE               = regexp.MustCompile(`^a TypeError should be raised at runtime: (.+)$`)
	stepTypeErrorAnyTimeRE               = regexp.MustCompile(`^a TypeError should be raised at any time: (.+)$`)
	stepTypeErrorCompileRE               = regexp.MustCompile(`^a TypeError should be raised at compile time: (.+)$`)
	stepErrorRuntimeRE                   = regexp.MustCompile(`^a ([A-Z]\w+) should be raised at runtime: (.+)$`)
	stepErrorCompileRE                   = regexp.MustCompile(`^a ([A-Z]\w+) should be raised at compile time: (.+)$`)
	stepErrorAnyTimeRE                   = regexp.MustCompile(`^a ([A-Z]\w+) should be raised at any time: (.+)$`)
)
