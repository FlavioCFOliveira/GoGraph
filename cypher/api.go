// Package cypher provides the public query engine API for the GoGraph Cypher
// executor.
//
// # Usage
//
// Storage is a directed multigraph, as openCypher's data model requires: every
// relationship has a stored direction, and a CREATE always adds a relationship,
// including a parallel edge between an existing node pair. An undirected
// pattern is resolved by traversing both directions. Weightless is the right
// choice because Cypher has no
// edge-weight concept: the engine records the zero weight for every
// relationship, and the one path that reads a weight back (transaction undo)
// only ever reads that same zero, so the per-node weight column carries no
// information. Leave Weightless unset on a graph that is also queried with a
// weight-consuming search algorithm (Dijkstra, A*, Bellman-Ford); see
// adjlist.Config.Weightless for that contract.
//
//	g := lpg.New[string, float64](adjlist.Config{
//		Weightless: true,
//	})
//	// ... populate graph ...
//
//	engine := cypher.NewEngine(g)
//	result, err := engine.Run(ctx, "MATCH (n) RETURN n", nil)
//	if err != nil { ... }
//	defer result.Close()
//	for result.Next() {
//	    rec := result.Record()
//	    _ = rec
//	}
//
// # Plan cache
//
// Engine caches parsed and translated logical plans together with the
// semantic-analysis verdict in a bounded cache keyed by the query string. The
// cached entry is a *planCacheEntry; the physical build step runs per
// Engine.Run call so that per-call executor state is fresh. Semantically
// invalid queries are also cached (with the typed error) so that repeated
// runs of the same bad query short-circuit without re-parsing.
//
// The default capacity is [DefaultPlanCacheCapacity] (1024 entries). Configure
// a different bound via [EngineOptions.PlanCacheCapacity] and the [NewEngineWithOptions]
// constructor. Eviction is S3-FIFO WITHIN EACH SHARD of the sharded cache: a
// new query text enters a small FIFO and is dropped from it unless it is reused,
// so texts executed once do not displace the plans a workload repeats. The
// entry dropped at capacity is chosen by the queues of the shard the new key
// hashes to alone, never by another shard's. The declared capacity remains an
// exact bound on the TOTAL number of entries.
// Eviction emits the cypher.plan_cache.evictions counter on the global metrics
// surface; hits and misses are reported under cypher.plan_cache.hits and
// cypher.plan_cache.misses.
//
// # Concurrency
//
// Engine is safe for concurrent use. Each Run call creates an independent
// physical operator tree. The plan cache is SHARDED: each shard owns its own
// mutex, S3-FIFO queues and map, so lookups of query texts that hash to different
// shards proceed concurrently and only same-shard lookups serialise. Every
// field of the cached *planCacheEntry that the cache itself publishes is
// written before it is installed and never again, so callers operate on the
// returned pointer without further synchronisation; the two memos lazily
// filled on it afterwards (scalarUse, countVarRewrite) carry their own.
//
// Write queries DO NOT serialise. Concurrency control is MVCC and nothing else
// (rmp #2306): independent writers run concurrently on both wirings, and a
// write-write conflict between them is DETECTED at commit — surfaced as a
// serialization conflict — rather than prevented by holding a lock. The two locks
// that used to serialise them, the engine's own writer mutex and the backing
// [txn.Store]'s capacity-one semaphore, are gone.
//
// What remains, and what each excludes:
//
//   - Engine.schemaMu — an RWMutex a DDL statement (CREATE/DROP INDEX or
//     CONSTRAINT) takes EXCLUSIVELY and an ordinary write takes SHARED. It makes
//     a DDL's validate-then-register sequence atomic against concurrent writes,
//     which is what keeps a constraint from being registered over data that
//     violates it. It does not order two ordinary writers against each other.
//   - the graph schema barrier (visMu) — taken SHARED inside
//     [lpg.Graph.ApplyVersioned] by every ordinary write since rmp #2320, and
//     exclusively only by DDL and an explicit transaction.
//
// Reads ([Engine.Run]) take neither. The lock order is schemaMu (outermost) →
// the store's writer admission → visMu; both wirings share it, so no deadlock is
// possible across them.
//
// # Transactions
//
// [Engine.RunInTx] is autocommit: each call is its own all-or-nothing,
// durable-then-visible transaction. [Engine.BeginTx] opens an explicit,
// multi-statement transaction ([ExplicitTx]) whose statements commit or roll
// back together — the engine substrate for the Bolt BEGIN/RUN/COMMIT/ROLLBACK
// protocol. Both apply writes eagerly to the in-memory graph and roll back via
// the in-memory undo log on error; a concurrent reader can therefore observe an
// open transaction's not-yet-committed writes (read-uncommitted for readers).
// See [ExplicitTx] (exectx.go) for the full transaction and isolation contract.
package cypher

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/RoaringBitmap/roaring/v2/roaring64"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memlimit"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/planseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/scalarseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/temporalprop"
	"github.com/FlavioCFOliveira/GoGraph/internal/waitstate"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// init wires the cross-package hook that lets sema reject calls to
// non-existent functions at compile time. The hook is consulted from
// sema's *ast.FunctionInvocation check; aggregates are recognised by
// sema independently.
func init() {
	sema.IsKnownFunction = func(qualifiedLower string) bool {
		_, ok := funcs.DefaultRegistry.Resolve(qualifiedLower)
		return ok
	}
}

// buildOpts carries the query-scope, optional state threaded through
// [buildOperator] alongside the per-call positional arguments. A nil
// *buildOpts is equivalent to the legacy build path: no SubqueryEvaluator,
// background context. Each Engine.Run / Engine.RunInTx invocation allocates
// its own *buildOpts so closures created during the build observe a stable
// per-run snapshot.
// edgeVarInfo records the schema columns emitted by an Expand operator for a
// named relationship variable. The triple (srcCol, edgeCol, dstCol) allows
// buildIRProjection to reconstruct a RelationshipValue from the raw
// IntegerValue columns in the executor row.
type edgeVarInfo struct {
	edgeType      string   // first element of RelTypes, or empty
	acceptedTypes []string // full RelTypes list; used to disambiguate when
	// the stored edge carries multiple labels (e.g. (a)-[:HATES]->(c) and
	// (a)-[:WONDERS]->(c) merge in LPG as one edge with labels {HATES,
	// WONDERS}). For a pattern `(n)-[r:KNOWS|HATES]->(x)` we record
	// [KNOWS, HATES] here, and the projection's RelationshipValue
	// reconstruction prefers a matching label from acceptedTypes over the
	// non-deterministic map-iteration first label. Closes Match2 [6] flake.
	srcCol  int
	edgeCol int
	dstCol  int
	// dir is the TRAVERSAL direction of the Expand hop that binds this
	// variable, when that direction decides the relationship's STORED
	// orientation outright (DirOut: never inverted; DirIn: always inverted),
	// and [relDirUnresolved] — the zero value — when it does not. See
	// rel_stored_dir.go for what it replaces, why DirBoth is excluded, and why
	// a name registered twice with disagreeing directions is demoted back to
	// the sentinel instead of trusting the last writer.
	dir exec.Direction
	// dirCol is the schema column of the per-row stored-direction cell an
	// UNDIRECTED hop emits ([exec.ExpandConfig.EmitStoredDir]), or -1 when the
	// hop emits none — which is every directed hop, every anonymous
	// relationship, and every entry a disagreeing re-registration demoted.
	//
	// It is NOT the zero value, deliberately: 0 is a valid column index, so a
	// zero-value edgeVarInfo would point at the row's first cell. The
	// consumer's BoolValue assertion would still refuse it, but a sentinel
	// that is also a legal value is one guard away from a wrong answer.
	dirCol int
}

// pathVarInfo records the schema column that holds the flat alternating path
// list emitted by a VarLengthExpand operator for a named path variable. The
// listCol column contains an expr.ListValue of the form
//
//	[srcNodeID, fwdPos0, dstNode0, dir0, fwdPos1, dstNode1, dir1, ...]
//
// (stride [exec.VLEHopStride] — one (forward edge position, destination,
// direction marker) triple per hop). buildIRProjection uses this to
// reconstruct an expr.PathValue.
//
// For a chained-VLE path pattern (`MATCH p = (a)-[*]->(b)-[*]->(c)`),
// each VLE in the chain registers a segment in the `segments` field
// (in plan-build order, which is bottom-up, so the leftmost VLE in
// the pattern is appended FIRST). The projection iterates segments in
// reverse plan-build order to stitch the path left-to-right. When
// only one VLE contributes to the path (the common case), segments
// has length 1 — equivalent to the legacy (listCol, edgeType)
// shape — and the projection reads it identically.
type pathVarInfo struct {
	edgeType string           // first segment's edgeType (legacy shape)
	segments []pathVarSegment // chained-VLE segments in plan-build order
	// leadingSteps captures fixed-length Expand hops that precede the
	// VLE within the same named path (Match6 [14]'s `MATCH p =
	// (:Start)<-[:CONNECTED_TO]-()-[:CONNECTED_TO*3..3]-(:End)` has
	// one leading Expand and one VLE — the path reconstruction must
	// prepend the leading hop's (src, edge, dst) triplet before
	// iterating the VLE list). Recorded in plan-build order with the
	// leading-most hop at index 0.
	leadingSteps []pathChainStep
	listCol      int // first segment's listCol (legacy shape)
}

// pathVarSegment captures one VarLengthExpand's contribution to a
// chained-VLE named path. listCol points at the flat alternating
// ListValue this VLE emits ([srcID, fwdPos0, dst0, dir0, ...], stride
// [exec.VLEHopStride]); edgeType is the first declared RelTypes filter or
// empty and acceptedTypes is the full RelTypes list, used to disambiguate
// which stored label to surface when an edge carries more than one accepted
// type (rmp #1685, mirrors [edgeVarInfo.acceptedTypes]).
type pathVarSegment struct {
	edgeType      string
	acceptedTypes []string
	listCol       int
}

// pathChainStep describes one (relationship, destination-node) hop of a
// fixed-length named path. The (srcCol, edgeCol, dstCol) triplet matches the
// layout emitted by [exec.Expand]; edgeType is the relationship-type filter
// declared in the AST and acts as a fallback when the live-graph lookup
// cannot resolve one.
type pathChainStep struct {
	edgeType string
	srcCol   int
	edgeCol  int
	dstCol   int
}

// pathChainInfo describes a named path bound by a zero- or fixed-length
// (possibly chained) pattern. leadingCol is the schema column that carries
// the IntegerValue of the path's leading node. Each step extends the path by
// one relationship and one destination node, in document order.
// buildIRProjection consumes this to reconstruct an [expr.PathValue].
type pathChainInfo struct {
	steps      []pathChainStep
	leadingCol int
}

// vleRelInfo describes the schema column and edge-type filter for a
// VarLengthExpand relationship variable. The column holds a flat
// alternating ListValue [srcID, fwdPos0, dst0, dir0, fwdPos1, dst1, dir1, …]
// (stride [exec.VLEHopStride]); buildIRProjection extracts each
// (forward edge position, dst, direction) triple and reconstructs a
// RelationshipValue per hop so `RETURN r` for variable-length r projects
// [[:T], [:T], …] instead of the raw integer list. acceptedTypes is the full
// declared RelTypes list, used to surface the correct per-instance type when
// a parallel edge carries one of several accepted types (rmp #1685).
type vleRelInfo struct {
	edgeType      string
	acceptedTypes []string
	listCol       int
}

type buildOpts struct {
	// streamed marks the build of a streamed read ([Engine.RunStreamed]).
	streamed bool
	// memStmt is the statement's memory account (rmp #3378), nil when the
	// statement is not accounted. When set, the breakers receive the row
	// estimator even with no result-byte cap, and buffering aggregators are
	// wrapped so their values are charged.
	memStmt *memtrack.Stmt
	// lazyRoot is the RETURN projection of a streamed read — the projection the
	// result root passes through — and lazyEntities is set while it is built: its
	// node and relationship columns then emit reusable entity cells instead of
	// boxed values (rmp #1825, entity_cell.go). Both are nil/false elsewhere.
	lazyRoot     *ir.Projection
	lazyEntities bool
	// rootProjItems is &Items[0] of the Projection that is the direct child of the
	// plan's ProduceResults, nil when the root is anything else (rmp #3355). Only
	// the final column passthrough reads the schema after that projection, and it
	// reads aliases only, so the projection's reset writes no expression keys
	// ([resetProjectionSchema]). Set and restored by [buildPlanEngine] per plan,
	// so a UNION branch has its own; [buildOpts.forSubquery] does not carry it.
	rootProjItems *ir.ProjectionItem
	// inTx carries the state of a `CALL { … } IN TRANSACTIONS` statement's
	// builds between the engine and the CallSubquery cases of both builders
	// (rmp #3201); nil on every other build. See [inTxBuild].
	inTx *inTxBuild
	// profiler, when non-nil, instruments every operator the builder returns so a
	// PROFILE run can report per-operator rows and time. It is nil for every
	// ordinary query, and nil is the only state the normal path ever sees: no
	// wrapper is built and no operator executes any instrumentation, so profiling
	// costs nothing when it is off (rmp #2222 AC 3).
	//
	// Wrapping happens in exactly one place — [buildOperator], which every node
	// passes through on its way out of the recursion — so a node cannot be missed
	// and cannot be wrapped twice.
	profiler *exec.Profiler

	// estimates, when non-nil, collects the planner's cardinality estimate for the
	// logical node behind each operator the builder returns, so a rendered PHYSICAL
	// plan can show the prediction beside the measurement (rmp #2765). It is nil for
	// every ordinary query and non-nil only on the three plan-RENDERING build paths
	// ([Engine.explainPhysical], [Engine.runExplainPrefixed],
	// [Engine.profileMaterialised]).
	//
	// It is ONE pointer rather than the map and resolver it holds, because the query
	// path pays for every word of this struct on every execution and this field is
	// dead weight on all of them. Measured on cypher-read-label-small: carrying it as
	// two fields cost +1.00% on the build phase against HEAD with the recording branch
	// removed, which is the same +1.13% the whole change cost — i.e. the fields, not
	// the work.
	//
	// Like profiler it is consulted in exactly one place — [buildOperator] — and like
	// profiler it MUST be cleared by [buildOpts.forWorker]: it holds a map shared by a
	// value copy, and a morsel-parallel build writes it from every worker goroutine,
	// which is `fatal error: concurrent map writes` rather than a data race the
	// detector would merely report (the shape of rmp #2664).
	estimates *planEstimateCollector

	// nodeResolver backs [expr.LazyNodeValue] for the lazy node-materialisation
	// fast path. It is created once per build (it depends only on the graph) and
	// shared across every row and every node column, so the lazy path costs no
	// per-row resolver allocation. nil until first use; see [bopts.lazyResolver].
	nodeResolver expr.NodeResolver
	// relResolver backs [expr.LazyRelationshipValue] for the lazy
	// relationship-materialisation fast path (rmp #2388). Like nodeResolver it
	// depends only on the pinned read view, so it is created once per build and
	// shared across every row and every relationship column. nil until first use;
	// see [lazyRelResolverFor].
	relResolver expr.RelationshipResolver
	// subEval handles [ast.ExistsSubquery] and [ast.CountSubquery] expressions
	// encountered inside Filter/Project closures. May be nil; in that case
	// subquery expressions surface as [expr.EvalError] at runtime.
	subEval expr.SubqueryEvaluator
	// patEval handles [ast.PathPattern] existential predicates inside WHERE
	// clauses. May be nil; in that case pattern predicates surface as
	// [expr.EvalError] at runtime.
	patEval expr.PatternEvaluator
	// queryCtx is the context.Context attached to the enclosing Engine.Run
	// call. It is threaded into [expr.EvalWith] so subquery drives observe
	// cancellation and deadlines from the outer query.
	queryCtx context.Context //nolint:containedctx // per-query state owned by the buildOpts holder, not a long-lived field
	// writeFallback, when non-nil, is invoked by [buildOperator]'s default
	// branch on encountering a write IR node ([ir.CreateNode],
	// [ir.SetProperty], …). [buildPlanWithMutatorFull] sets it so that a
	// read wrapper such as [ir.Projection] above a write subtree (the
	// canonical lowering for `CREATE … RETURN`) recurses through the
	// write-aware planner rather than failing with
	// "unsupported IR node *ir.CreateNode". Leaving the field nil
	// preserves the original error for read-only call sites.
	writeFallback func(ir.LogicalPlan) (exec.Operator, error)
	// writeDeferred is the plan node [buildOperatorWriteRec]'s default branch
	// is currently handing to [buildOperator]. writeFallback refuses to take
	// that same node back: a node neither builder handles used to bounce
	// between the two until the goroutine stack overflowed (rmp #3207).
	writeDeferred ir.LogicalPlan
	// fresh serves reads of node values nested in lists and maps after this
	// statement has written them (rmp #3222); nil on the read path.
	fresh *freshNodeReader
	// edgeVarMeta maps a relationship variable name (e.g. "r" from
	// `MATCH (a)-[r:R]->(b)`) to the triplet of schema columns that the Expand
	// operator places in each output row. Used by buildIRProjection to
	// reconstruct a RelationshipValue when the variable is projected directly.
	edgeVarMeta map[string]edgeVarInfo
	// pathVarMeta maps a named path variable (e.g. "p" from `MATCH p=(a)-[*]->(b)`)
	// to the schema column that the VarLengthExpand operator populates with a flat
	// alternating ListValue. Used by buildIRProjection to reconstruct a PathValue.
	pathVarMeta map[string]pathVarInfo
	// pathVarChain maps a named path variable bound by a zero- or
	// fixed-length pattern (no variable-length expansion) to the explicit
	// alternating triplet description emitted by the underlying Expand
	// chain. Used by buildIRProjection to reconstruct an expr.PathValue
	// without the flat ListValue encoding used by VarLengthExpand.
	pathVarChain map[string]pathChainInfo
	// vleRelMeta maps a VarLengthExpand relationship variable name (e.g. "r"
	// from `MATCH (a)-[r*]->(b)`) to the flat-list column it occupies plus
	// the optional edge-type filter. Used by buildIRProjection to render the
	// variable as a list of RelationshipValues rather than the raw
	// alternating ListValue emitted by the VLE operator.
	vleRelMeta map[string]vleRelInfo
	// scalarCols is the set of schema variable names whose row values must NOT be
	// upgraded from IntegerValue(NodeID) to NodeValue. Aggregate output columns
	// (e.g. the output of count(*), sum, avg) are always scalars; their integer
	// values can coincide with real NodeIDs and must pass through as-is to prevent
	// mis-upgrading a count result into a graph node. buildEagerAggregation
	// populates this set for every aggregate output name it registers in the schema.
	scalarCols map[string]struct{}
	// pendingBindPlans logs every [rowBindPlan] made since the last scope
	// boundary, so [buildOpts.flushBindPlans] can resolve them before the
	// boundary rewrites the maps they resolve from (see rowbind.go). It is the
	// head of a list linked through [rowBindPlan.nextPending], newest first, so
	// logging costs no allocation. Build-time state of one goroutine; forWorker
	// clears it.
	pendingBindPlans *rowBindPlan
	// bindPlanSlab holds the not-yet-used [rowBindPlan]s of this build's slab,
	// bindPlanHint the plan count the slab is sized for (the entry's
	// [layoutMemo.bindPlanHint], 0 for no slab) and bindPlansMade the plans made
	// so far (rmp #3345). See [buildOpts.allocBindPlan]. Build-time state of one
	// goroutine; forWorker clears it.
	bindPlanSlab  []rowBindPlan
	bindPlanHint  int
	bindPlansMade int
	// seekProbe is the access path [indexSeekWouldFire] built for a Selection,
	// pending adoption by that Selection's build (rmp #3096). Build-time state of
	// one goroutine; forWorker clears it and forSubquery does not carry it.
	seekProbe seekProbeVerdict
	// projAliasScalarCols mirrors scalarCols for the BUILDROWCTX / Variable
	// fast-path upgrade-bypass only. Distinct from scalarCols so the
	// colliding-alias guard in buildIRProjection still routes a
	// re-aliasing projection (`WITH a.num%3 AS x WITH a.num+a.num2 AS x`)
	// through general eval — the prior alias is here, not in scalarCols,
	// and the guard reads only scalarCols. Closes WithSkipLimit3 [3]
	// without re-breaking WithOrderBy4 [7]/[9]/[10].
	projAliasScalarCols map[string]struct{}
	// aggKeyScalarCols tracks EagerAggregation grouping-key alias names
	// whose value at the post-aggregation row slot is a scalar (the
	// grouping expression evaluated against the pre-aggregation row).
	// Read ONLY by the buildIRProjection Variable fast path's upgrade
	// guard, NOT by buildRowCtx — the pre-projection's
	// buildRowCtxFromMutator must keep upgrading the underlying bound
	// variable so the grouping expression `a.num2 % 3` can evaluate
	// against the NodeValue `a`. Closes WithOrderBy4 [12] without
	// regressing Return6 [1] / ExistentialSubquery2 [2] (which both
	// rely on the pre-projection's `a`/`n` staying a NodeValue).
	aggKeyScalarCols map[string]struct{}
	// procReg is the Engine's procedure registry, carried here rather than as a
	// parameter because the WRITE-path builder ([buildOperatorWrite]) needs it
	// only to hand back to [buildOperator] at its fall-through branch, and
	// threading a twelfth parameter through that function's eighteen recursive
	// call sites would oblige every write operator to route something none of
	// them use (rmp #2229).
	//
	// Before #2229 that fall-through passed a literal nil, so a `CALL db.*` in
	// any statement the classifier deemed a write failed to PLAN: Run/RunAny
	// resolved db.labels() and RunInTx/RunInTxAny did not. Because
	// [QueryHasWritingClause] matches writing keywords inside comments and string
	// literals too (rmp #2230), that also broke read-only statements — adding the
	// comment `// CREATE nothing here` above a working `CALL db.labels()` was
	// enough to make it fail.
	//
	// nil on the public BuildPlanWithMutator path (no Engine behind the build),
	// which therefore resolves no procedures — the behaviour that path has always
	// had. [procs.Registry] is internally RWMutex-guarded, so sharing the
	// Engine's instance across concurrent builds needs no per-query snapshot.
	procReg *procs.Registry
	// preprojectedCols is the set of schema variable names whose row column
	// already holds the projection-equivalent value (e.g. an EagerAggregation
	// grouping-key column carries the pre-evaluated grouping expression, not
	// the original variable). The colliding-alias guard in buildIRProjection
	// skips when a name is in this set because the fast path is sound — the
	// slot value is already the result the projection expression would
	// compute. Without this Return6 [1] returns NULL for the first column of
	// `RETURN n.num AS n, count(n) AS count` because the guard routes through
	// general eval which interprets `n` as the original NodeValue rather
	// than the pre-projected n.num.
	preprojectedCols map[string]struct{}
	// parallelGov is the engine-shared adaptive worker-budget governor (#1705),
	// set from the Engine field on the read-path build and handed to every
	// morsel-parallel leaf constructed for this query. nil on every other build
	// path (write path, public BuildPlanWithMutator, tests), which means the leaf
	// gets the full unbounded GOMAXPROCS budget — the prior behaviour.
	parallelGov *exec.ParallelGovernor
	// pendingPathPred maps a named path variable to a whole-path predicate that a
	// WHERE Selection above a shortestPath()/allShortestPaths() binding wants
	// fused INTO the operator (#1786). The Selection registers the predicate
	// keyed on the path variable before building its child; the ShortestPath
	// physical builder consumes a matching entry (deleting it) and runs an
	// exhaustive search returning the shortest SATISFYING path. consumedPathPred
	// records which keys were consumed so the Selection can drop its now-redundant
	// post-filter. This indirection is needed because the path-binding operator is
	// not the Selection's direct child: an outer MATCH (a),(c) binds the endpoints,
	// so the ShortestPath sits inside a CorrelatedApply below the WHERE Selection.
	pendingPathPred  map[string]ast.Expression
	consumedPathPred map[string]struct{}
	// expandTripletSeq is the ordered list of (srcCol, edgeCol, dstCol)
	// triplets registered by each [exec.Expand] operator as its physical
	// builder runs. A [*ir.NamedPath] wrapper above an Expand subtree
	// captures the slice length before recursing into its child, then
	// consumes the triplets appended during the child build to associate
	// IR chain elements with row slots.
	expandTripletSeq []pathChainStep
	// maxCollectItems carries the Engine's per-group element budget for
	// buffering aggregators (collect / percentileCont / percentileDisc) into
	// buildEagerAggregation. The encoding mirrors EngineOptions.MaxCollectItems:
	// 0 means "unset" (apply DefaultMaxCollectItems), a negative value is the
	// explicit opt-out (no cap), and a positive value is an active budget. Only
	// the Engine-internal build paths set it; the public BuildPlanWithMutator
	// path leaves it zero and so inherits the finite default.
	maxCollectItems int
	// parallelScanThreshold is the live-node-count gate (strict >) for the
	// parallel count fast path (#1672). The read-path build sets it from the
	// Engine field; it is compared against the live node count of the graph
	// backing the build's nodeWalker. Zero leaves the parallel count path
	// disabled even when parallelScanEnabled is true, since no live count exceeds
	// zero only when the graph is empty — so the resolved Engine value is always
	// positive.
	parallelScanThreshold int
	// maxResultRows / maxResultBytes mirror the Engine's per-query result-memory
	// budget (e.maxResultRows / e.maxResultBytes; 0 = unbounded). They are set on
	// the read-path build and threaded into a morsel-parallel scan leaf via
	// [exec.ParallelScanProject.WithResultBudget] so its workers stop accumulating
	// once the fleet-wide total exceeds the budget. Without this the parallel path
	// materialises the whole result set before the Result drain's incremental caps
	// can bound peak memory (#1830). Zero on other build paths leaves the leaf
	// unbounded — the prior behaviour.
	maxResultRows  int64
	maxResultBytes int64
	// hashJoinEnabled gates the disconnected-equi-join hash-join physical
	// optimisation (#1506). The read-path build (buildPlanEngine) sets it from
	// the Engine field, and the write-path build from [planGates.hashJoin]
	// (#2225 part B); it is consulted in buildOperator's *ir.Selection case
	// together with the order-safety and size-floor guards. Left false by the
	// public BuildPlanWithMutator, which therefore always builds the legacy
	// nested-loop plan.
	hashJoinEnabled bool
	// forceColumnarChainDecline makes [tryBuildColumnarFilterChain],
	// [tryBuildColumnarExpandFilterChain] and [tryBuildColumnarAggSource] take their
	// post-build decline path, so the [buildStateSnapshot] restore on it is
	// exercised. Set only from the Engine test seam of the same name; every other
	// build path leaves it false.
	forceColumnarChainDecline bool
	// indexNestedLoopEnabled gates the index nested-loop join (#2233), the
	// Θ(B·log N) plan for the same disconnected-equi-join shape the hash join
	// serves at Θ(N+B). Both paths set it from the same source as
	// hashJoinEnabled: the two plans are alternatives chosen by a cost gate
	// (indexNestedLoopWins), not independently switchable optimisations, and the
	// substitution is order-PRESERVING so it needs no order guard either.
	indexNestedLoopEnabled bool
	// rangeSeekEnabled gates the range-predicate btree index seek (#1505). The
	// read-path build sets it from the Engine field; it is consulted in
	// buildOperator's *ir.Selection case. Left false by every other build path,
	// which therefore always builds the legacy NodeByLabelScan+Filter plan.
	rangeSeekEnabled bool
	// bitmapIntersectEnabled gates the set-at-a-time multi-label conjunction
	// (#2133). The read and write build paths set it from the Engine field; left
	// false elsewhere, which keeps a multi-label pattern on the scan-and-filter
	// plan.
	bitmapIntersectEnabled bool
	// prefixSeekEnabled gates the STARTS WITH prefix rewrite (#2127) inside the
	// range seek. Set from the Engine field by the read and write build paths
	// alongside rangeSeekEnabled; left false elsewhere, which keeps a prefix
	// predicate on the legacy scan+filter plan.
	prefixSeekEnabled bool
	// minLabelScanEnabled gates the min-cardinality multi-label anchor scan
	// (#2077). The read-path build sets it from the Engine field; it is consulted
	// in buildOperator's *ir.Selection case (buildMinLabelScanIfEnabled). Left
	// false by every other build path, which therefore always anchors a
	// multi-label node scan on Labels[0] as today.
	minLabelScanEnabled bool
	// countMinLabelScanForTest makes the re-anchor count itself in
	// [minLabelScanBuildCount] (rmp #3370). Set from [Engine.countMemoHitsForTest]
	// by the read and write build paths; false in production, where the counter
	// is never written.
	countMinLabelScanForTest bool
	// indexSeekEnabled gates the EQUALITY hash seek ([tryBuildIndexSeekFromSelection])
	// and the key-set seek ([tryBuildIndexSeekSetFromSelection]). It is the kill
	// switch those two rewrites shipped without: until rmp #2814 the equality seek's
	// only gate was idxMgr != nil, so a caller who found it answering wrongly had no
	// way to turn it off. Set from EngineOptions.DisableIndexSeek by the read and
	// write build paths.
	//
	// It is a POSITIVE flag like its neighbours, so an unset buildOpts disables the
	// seek. That is the safe default for a new field, but it means every build path
	// that wants the seek must set it — including the public
	// [BuildPlanWithMutator], which does.
	indexSeekEnabled bool
	// relIndexSeekEnabled gates the relationship index access paths (rmp #2166);
	// set on the read path only, see rel_index_plan.go.
	relIndexSeekEnabled bool
	// pendingIdx names the (label, property) coordinates the enclosing WRITE
	// transaction has already mutated in the graph without the property indexes
	// having been told, so a property-index access path on those coordinates
	// declines and the plan falls back to the scan+filter that reads the writer
	// view (rmp #2814). nil — the state of every read-only build — means nothing is
	// pending, and costs one nil check per guarded access path.
	//
	// See [pendingIndexDelta] for the measured defect this closes and for why the
	// two-dimensional key is exactly as tight as the change buffer allows.
	pendingIdx *pendingIndexDelta
	// idxSnap is the proof every property-index access path of this build asks
	// for after its lookup, and the reader's start instant: when the index cannot
	// be proved to describe the snapshot the build reads at, the access path
	// answers from the snapshot instead (rmp #2937, see index_snapshot_read.go).
	// Resolved once per build from the view the build reads through. The zero
	// value asks for nothing.
	idxSnap seekSnapshot
	// reorderSwap is the set of plain Apply nodes whose arms the disjoint-
	// component ordering peephole (#2091) has decided to swap for THIS query,
	// keyed by the exact *ir.Apply pointer buildOperator will visit. The read-path
	// build populates it (computeReorderSwaps) after the count gate; every other
	// build path leaves it nil, so buildOperator's *ir.Apply case reads it as an
	// always-false lookup and builds the written order. A swapped Apply drives its
	// smaller component and re-runs the larger inner side fewer times, with an
	// identical result multiset.
	reorderSwap map[*ir.Apply]bool
	// seekHint is entry.pushedSeekHints, carried into the build so a hint no seek
	// claimed can be dropped rather than evaluated. See pushedSeekHints.
	seekHint map[*ir.Selection]bool
	// anchorSwap is the set of single-edge Expand nodes the anchor-swap peephole
	// (#2090) has decided to re-root for THIS query, keyed by the exact *ir.Expand
	// pointer. The read-path build populates it (computeAnchorSwaps) after the
	// count-store cost gate; every other build path leaves it nil, so
	// tryBuildAnchorSwap is an always-false lookup there and the written order is
	// built. A swapped pattern is re-rooted onto its other endpoint with an
	// identical result multiset — see anchor_swap_plan.go. The value is the name
	// the mirror binds the from-endpoint under, never empty (rmp #2604).
	anchorSwap map[*ir.Expand]string
	// pruneVLE is the set of variable-length expands the read-path build plans
	// with the endpoint-pruning traversal (rmp #2164): entry.pruneVLE when the
	// Engine permits it, nil on every other build path, which therefore keeps the
	// path-enumerating plan.
	pruneVLE map[*ir.VarLengthExpand]bool
	// expandIntoSeekDisabled turns OFF the bound-destination seek (#2149) for THIS
	// build. The polarity is deliberately negative so the zero value ENABLES the
	// seek: a build path that never sets it still gets the optimisation, which is
	// safe because the seek is result- and order-identical. Only the read path sets
	// it, from EngineOptions.DisableExpandIntoSeek.
	expandIntoSeekDisabled bool
	// expandLabelPushEnabled gates the far-endpoint label push (#2629) for THIS
	// build. Only the read path sets it, from EngineOptions.DisableExpandLabelPush;
	// every other build path leaves it false and keeps the Selection above the
	// Expand. The polarity is POSITIVE — unlike expandIntoSeekDisabled — because
	// the rewrite drops an operator the write path's own recognisers may expect to
	// find, so a build path has to opt in rather than inherit it.
	expandLabelPushEnabled bool
	// cyclicIntersectEnabled turns ON the fused cyclic expand (#2157) for THIS
	// build. Positive polarity, so every build path that never sets it — the write
	// path, the public BuildPlanWithMutator — keeps today's two-Expand plan.
	cyclicIntersectEnabled bool
	// parallelScanEnabled gates the morsel-parallel count fast path (#1672). The
	// read-path build sets it from the Engine field; it is consulted in
	// buildEagerAggregation's count fast path (tryBuildParallelCountScan). Left
	// false by every other build path (write path, public BuildPlanWithMutator),
	// which therefore always build the serial EagerAggregation pipeline.
	parallelScanEnabled bool
	// labelCountPushdownDisabled turns OFF the constant-time labelled count
	// pushdown ([tryBuildLabelCountScan]) for THIS build, forcing the serial
	// NodeByLabelScan + EagerAggregation pipeline.
	//
	// It is a DIFFERENTIAL-TEST SEAM, not a tuning knob, and it is deliberately
	// unexported with no EngineOptions counterpart. The pushdown answers from the
	// same snapshot-aware source the serial scan reads (see the "No size gate"
	// section of [tryBuildLabelCountScan]), so there is no workload for which a
	// user should want it off — the unlabelled counterpart
	// [tryBuildAllNodesCountScan] has no knob either, for the same reason.
	//
	// What it does buy is a control arm. label_count_scan_diff_test.go proves the
	// pushdown returns what the serial pipeline returns, and that needs two
	// engines differing in exactly one variable. Before rmp #2654 the control was
	// EngineOptions{DisableParallelScan: true}, which worked only because the
	// pushdown was (wrongly) wired to that flag; un-gating it collapsed both arms
	// onto the fast path and would have left the differential comparing the
	// pushdown with itself. The polarity is negative so every build path that
	// never sets it keeps the pushdown.
	labelCountPushdownDisabled bool
	// hints is this build's planner-hint state (rmp #2165): which USING hints
	// constrain the access paths, and which ones a path honoured. nil when the
	// statement carries no hint, which every method accepts.
	hints *hintState
	// bsiAggSkip is the aggregation whose NodeIndexAggregation fallback is being
	// built (rmp #3200): [tryBuildBSIAggregation] builds the ordinary pipeline for
	// the same plan node and must not recognise it a second time.
	bsiAggSkip *ir.EagerAggregation
	// pinnedRead is true when the statement is read-only and reads a pinned
	// snapshot, so every read of a node id within the statement observes the same
	// state. It is set by [readBuildScaffold.init] and carried into subqueries by
	// [buildOpts.forSubquery]; every write build leaves it false. It licenses
	// reusing one materialised node value for consecutive rows carrying the same
	// node id (see [newAggregationNodeKeyEval], rmp #2732): on a writing statement a
	// later row may observe a write an earlier row's value predates.
	pinnedRead bool
	// nodeIDCarriers are the Projection and EagerAggregation nodes of the plan
	// being built that carry a plain node as its id on a pinned read (rmp #3326,
	// node_id_carry.go): [collectNodeIDCarriers] of the plan root, set by
	// [buildPlanEngine] for the plan it builds. Read-only after it is set; nil on
	// every build that sets none, which carries nothing.
	nodeIDCarriers []ir.LogicalPlan
	// carryNodeIDProj is set while a carrier projection is built: its bare node
	// items then forward the row's node id instead of materialising the node
	// (see [buildIRProjection]). False everywhere else.
	carryNodeIDProj bool
	// scalarUseMemo is the plan-cache entry's cross-execution memo for
	// [analyseNodeScalarUse] (rmp #2383). The read-path build points it at the
	// entry serving this query; every other build path leaves it nil, and
	// [analyseNodeScalarUseFor] then runs the analysis directly.
	//
	// It is a pointer INTO the shared entry, not per-build state, so unlike every
	// other field here it outlives the build and is reached concurrently — which is
	// the whole point, and why [nodeScalarUseMemo] is itself safe for concurrent
	// use.
	scalarUseMemo *nodeScalarUseMemo
	// countVarMemo is the plan-cache entry's cross-execution memo for
	// [rewriteCountVarToCountStar] (rmp #2693). Same provenance and same
	// nil-means-no-memo contract as scalarUseMemo above; see [countVarRewriteMemo]
	// for what it holds and why it is bounded, and
	// [rewriteCountVarToCountStarFor] for the routing.
	countVarMemo *countVarRewriteMemo
	// layoutMemo is the plan-cache entry's cross-execution memo of row-layout
	// snapshots (rmp #3097). A pointer INTO the shared entry, like scalarUseMemo,
	// and set only on a plain read execution where no reorder or anchor swap
	// fired; nil means no memo. See [layoutMemo] for why it is exact and safe for
	// concurrent use.
	layoutMemo *layoutMemo
	// accessMemo is the plan-cache entry's cross-execution memo of Selections no
	// index can serve (rmp #3099); minLabelMemo holds the min-label re-anchor's
	// stable residual predicates (rmp #2390). Both are pointers INTO the shared
	// entry, set with scalarUseMemo and nil on every other build path, which then
	// runs without them.
	accessMemo   *accessPathMemo
	minLabelMemo *minLabelResidualMemo
	// unreadRelMemo is the plan-cache entry's memo of the Expand nodes whose
	// relationship column nothing reads (rmp #3334), and unreadRelRoot the plan
	// it describes. A pointer INTO the shared entry, set only on an ordinary
	// read build of the cached plan with no hint, reorder or anchor swap; nil
	// everywhere else, where every hop keeps boxing its edge id.
	unreadRelMemo *unreadRelMemo
	unreadRelRoot ir.LogicalPlan
	// idListMemo is the plan-cache entry's memo of the collected lists that may
	// carry node ids (rmp #3335; collect_id_carry.go), and idListRoot the plan it
	// describes. Set under exactly the conditions unreadRelMemo is; nil
	// everywhere else, where every list is built whole.
	idListMemo *idListMemo
	idListRoot ir.LogicalPlan
	// idElementLists names the collected lists of this build that hold node ids
	// and are unwound: the UNWIND element of such a list is a node column
	// ([buildOpts.unwindsIDList]). Written only by the serial build of the
	// collect() aggregate, before the UNWIND above it is built.
	idElementLists map[string]struct{}
	// relTypeIndexDisabled keeps every typed hop on the full scan. It is set only
	// from [Engine.disableRelTypeIndexForTest], so a differential test can obtain
	// the scan's answer for the same graph and query (rmp #3332).
	relTypeIndexDisabled bool
	// lazyNodeListsDisabled makes every collect(n) list hold whole nodes, as
	// before rmp #3339 (lazy_node_list.go). It is set only from
	// [Engine.disableLazyNodeListsForTest], so a differential test can obtain
	// the whole-node answer for the same statement.
	lazyNodeListsDisabled bool
	// boundExprDisabled makes every row plan evaluate its expression by name
	// lookup, as before rmp #3348 ([rowBindPlan.boundExpr]). It is set only from
	// [Engine.disableBoundExprForTest], so a differential test can obtain the
	// name-lookup answer for the same statement.
	boundExprDisabled bool
}

// relColumnUnread reports whether nothing reads exp's relationship column, so
// its Expand may leave the edge id unboxed (rmp #3334; expand_unread_rel.go).
func (b *buildOpts) relColumnUnread(exp *ir.Expand) bool {
	if b == nil || b.unreadRelMemo == nil {
		return false
	}
	return b.unreadRelMemo.unread(b.unreadRelRoot, exp)
}

// evalRow is the canonical bridge from a per-row closure to [expr.Eval] /
// [expr.EvalWith]. When bopts is non-nil and carries a SubqueryEvaluator or
// PatternEvaluator, [expr.EvalWith] is used so EXISTS/COUNT subquery dispatch
// and pattern predicate dispatch are enabled; otherwise the call degrades to
// [expr.Eval], preserving exact backward compatibility.
func evalRow(bopts *buildOpts, e ast.Expression, row expr.RowContext, params map[string]expr.Value, reg expr.FunctionRegistry) (expr.Value, error) {
	v, err := evalRowExpr(bopts, e, row, params, reg)
	// A detached lazy node never leaves an expression bare (rmp #3339,
	// lazy_node_list.go): every row cell an expression fills holds a whole
	// node, as every cell consumer expects.
	if lz, ok := v.(*expr.LazyNodeValue); ok {
		if nv, built := lz.Materialize(); built {
			v = nv
		}
	}
	return v, err
}

// evalRowExpr is the evaluation [evalRow] performs before it resolves a bare
// detached lazy node.
func evalRowExpr(bopts *buildOpts, e ast.Expression, row expr.RowContext, params map[string]expr.Value, reg expr.FunctionRegistry) (expr.Value, error) {
	if bopts != nil && bopts.fresh != nil {
		e, reg = bopts.fresh.prepare(e, reg)
	}
	if bopts == nil || (bopts.subEval == nil && bopts.patEval == nil) {
		return expr.Eval(e, row, params, reg)
	}
	ctx := bopts.queryCtx
	if ctx == nil {
		ctx = context.Background()
	}
	return expr.EvalWith(ctx, e, row, params, reg, bopts.subEval, bopts.patEval)
}

// rollUpItemsFromBopts returns the per-list element budget a RollUpApply
// operator should enforce, in the EngineOptions.MaxCollectItems encoding
// ([exec.NewRollUpApplyN] resolves 0 → default, <0 → unlimited, >0 → verbatim).
// A nil bopts (and the public BuildPlanWithMutator path, where maxCollectItems
// is 0) yields the finite default, so a pattern comprehension is never built
// unbounded — matching how the buffering aggregators are bounded (#1294, #1298).
func rollUpItemsFromBopts(bopts *buildOpts) int {
	if bopts == nil {
		return 0 // resolves to funcs.DefaultMaxCollectItems
	}
	return bopts.maxCollectItems
}

// ─────────────────────────────────────────────────────────────────────────────
// Engine
// ─────────────────────────────────────────────────────────────────────────────

// EngineOptions configures an [Engine]. The zero value is valid: it selects
// the default function registry ([funcs.DefaultRegistry]), no WAL-backed
// store, and the default plan cache capacity ([DefaultPlanCacheCapacity]).
// Use [NewEngineWithOptions] to construct an Engine from this struct.
//
// EngineOptions is a plain configuration value read once by the constructor.
// It is safe for concurrent read use once constructed; do not mutate it
// after passing it to [NewEngineWithOptions] (the constructor copies the
// fields it needs, but the shared Registry and Store it references carry
// their own concurrency contracts).
//
// # Paged engine
//
// Every graph is backed by the paged storage engine (graph/lpg/paged, D645):
// the schema, the counts and the statistics are durable in the store, and the
// following fields configure structures that engine does not build; they are
// ignored: Store (the paged graph is its own durable store, and schema changes
// go through it), MaxLabelRecountEdges (counts come from the durable count
// store) and DisableParallelBackfill (no index is backfilled by the engine).
type EngineOptions struct {
	// Registry, when non-nil, overrides the default built-in function
	// registry used to resolve scalar function calls.
	Registry expr.FunctionRegistry

	// Store is ignored: the paged graph is its own durable store (see
	// "Paged engine" above). It is kept so existing callers compile.
	Store *txn.Store[string, float64]

	// RecoveredConstraints, when non-empty, are the durable schema constraints
	// recovered from disk (the [store/recovery.Result.Constraints] of the open
	// that produced Store/Graph). The constructor re-registers each one in the
	// engine's constraint registry and re-seeds every UNIQUE value-set by
	// scanning the recovered graph, so a constraint declared before a crash is
	// enforced again after recovery — without this, the registry is rebuilt
	// empty on every open and duplicates are silently accepted (audit gap H1).
	// A caller recovering a WAL-backed store from disk MUST pass these (or use
	// [NewEngineWithStoreAndConstraints]); a store-less in-memory engine leaves
	// the field nil.
	RecoveredConstraints []ConstraintDef
	// RecoveredIndexes, when non-empty, are the durable index definitions
	// recovered from the WAL (the [store/recovery.Result.Indexes] of the open
	// that produced Store/Graph). The constructor re-registers and re-backfills
	// each one in the index.Manager so a user-created index survives a crash and
	// a restart — without this, every CREATE INDEX is silently absent after
	// recovery and the planner would serve 0-row results for indexed queries
	// (audit gap: CREATE INDEX not durable). A caller recovering a WAL-backed
	// store from disk MUST pass these (or use [NewEngineWithStoreAndSchema]);
	// a store-less in-memory engine leaves the field nil.
	RecoveredIndexes []IndexDef

	// PlanCacheCapacity bounds the number of cached plans. Zero
	// selects [DefaultPlanCacheCapacity]; positive values override
	// it. A negative value is treated as misconfiguration and is
	// clamped to the default by the constructor.
	PlanCacheCapacity int

	// EdgeTypeFilterCacheCapacity used to bound the number of distinct
	// relationship-type combinations whose filter map the Engine kept cached.
	//
	// Deprecated: it has no effect. The per-relationship-type-set filter cache it
	// bounded was retired by rmp #2251, which replaced the position-keyed filter
	// map with a slot-aligned relationship-type column stored beside the CSR pair
	// it describes. That column records what each arc IS rather than whether some
	// pattern accepts it, so it is built once per graph state and shared by every
	// type set — there is no per-type-set population left to bound, and therefore
	// no replacement option.
	//
	// The field is retained so code written against an earlier release keeps
	// compiling. It is read on NO path: whatever value is set — zero, negative, or
	// any positive capacity — the Engine allocates nothing for it and behaves
	// identically. Pinned by TestEdgeTypeFilterCacheCapacityOptionIsInert.
	EdgeTypeFilterCacheCapacity int

	// MaxResultRows limits the number of rows a single [Engine.Run] or
	// [Engine.RunInTx] call may materialise. If a query produces more rows than
	// the limit, the [Result] iterator returns [ErrResultRowsExceeded] from
	// [Result.Next] when the limit is hit, and [Result.Err] reports the same
	// error.
	//
	// The value is interpreted as follows:
	//
	//   - Zero (the default) selects [DefaultMaxResultRows], a finite cap that
	//     prevents an unintentional whole-graph scan or Cartesian-product query
	//     from materialising an unbounded number of rows — and holding the
	//     graph's visibility barrier — until memory is exhausted.
	//   - A positive value overrides the default. Set it to a value appropriate
	//     for the operational environment (e.g. 1_000_000 for a shared
	//     multi-tenant server).
	//   - [MaxResultRowsUnlimited] (-1) disables the cap entirely; use it only
	//     when memory is bounded by another means.
	MaxResultRows int64

	// MaxResultBytes is a coarse aggregate-BYTE budget on a single [Engine.Run]
	// or [Engine.RunInTx] result, complementing [MaxResultRows]. The row cap
	// bounds the number of rows; a small number of rows carrying very large
	// values (a node with megabyte-scale string properties) can still consume
	// large memory inside the visibility barrier under that cap. When the
	// cumulative *estimated* encoded size of the materialised rows exceeds this
	// budget, [Result.Err] reports [ErrResultBytesExceeded].
	//
	// The estimate is intentionally coarse and cheap (O(columns) per row, no
	// allocation, no serialisation): a fixed per-value overhead plus the lengths
	// of string/[]byte payloads and the element counts of lists/maps. It is a
	// guard against pathological memory use, not an exact accounting of heap
	// bytes.
	//
	// The value is interpreted as follows:
	//
	//   - Zero (the default) selects [DefaultMaxResultBytes], a finite budget.
	//   - A positive value overrides the default (a byte count).
	//   - [MaxResultBytesUnlimited] (-1) disables the budget entirely; use it
	//     only when memory is bounded by another means.
	MaxResultBytes int64

	// GlobalMaxResultBytes is the engine-wide ceiling on the SUM of estimated
	// bytes held by all concurrently-materialised results, complementing the
	// per-result [MaxResultBytes]. The per-result cap bounds ONE query; this
	// bounds the AGGREGATE across every connection sharing the engine, so N
	// concurrent clients each running a per-query-capped-but-large result cannot
	// sum to an out-of-memory condition (the residual load-dependent memory-DoS
	// #1842). When materialising a result would push the engine-wide total over
	// this ceiling, [Result.Err] reports [ErrGlobalMemoryExceeded] and that
	// result serves no rows; results that close first free their charge, so the
	// query succeeds on retry — hence a transient, not a permanent, error.
	//
	// The value is interpreted as follows:
	//
	//   - Zero (the default) derives the ceiling from the Go soft memory limit:
	//     half of GOMEMLIMIT when the operator has set one (the recommended
	//     practice under memory pressure), else unlimited. This gives default-on
	//     protection sized to the operator's own declared budget, and never
	//     rejects a legitimate workload on a host whose total memory the module
	//     cannot know. Operators deploying under extreme concurrency should set
	//     GOMEMLIMIT (whereupon this activates automatically) or a positive value.
	//   - A positive value overrides the default (a byte count).
	//   - [GlobalMaxResultBytesUnlimited] (-1) disables the ceiling entirely.
	GlobalMaxResultBytes int64

	// MaxDeferredResults caps how many streamed Results ([Engine.RunStreamed],
	// [Session.RunAnyStreamed]) may hold a read snapshot open at once, engine-wide
	// (docs/design-statement-lifecycle.md, decision D3). Each one occupies a
	// reader slot of the MVCC horizon until it is exhausted or closed, and the
	// horizon has [mvcc.HorizonCapacity] slots shared by every reader; past
	// them reclamation suspends. When the cap is reached a streamed call
	// degrades to the materialised path: it drains the statement and releases
	// its snapshot before returning, exactly as [Engine.Run] does, so saturation
	// costs memory and latency, never an error.
	//
	//   - Zero (the default) selects [DefaultMaxDeferredResults].
	//   - A positive value overrides it.
	//   - A negative value disables streaming: every streamed call materialises.
	MaxDeferredResults int

	// MaxCollectItems bounds the number of values a single buffering aggregator
	// — collect(), collect(DISTINCT …), percentileCont(), percentileDisc() —
	// retains in one group. A grouping-key-free aggregate such as
	// `RETURN collect(n)` forms exactly one group, so the group-count cap never
	// fires; without this per-aggregator budget, `MATCH (n) RETURN collect(n)`
	// would build an unbounded list inside the graph's visibility barrier.
	//
	// The value is interpreted as follows:
	//
	//   - Zero (the default) selects [funcs.DefaultMaxCollectItems], a finite cap
	//     that prevents an unbounded collect/percentile buffer from exhausting
	//     memory and holding the visibility barrier.
	//   - A positive value overrides the default.
	//   - [MaxCollectItemsUnlimited] (-1) disables the cap entirely; use it only
	//     when memory is bounded by another means.
	//
	// When the budget is exceeded the aggregator returns
	// [funcs.ErrCollectItemsExceeded], which the executor surfaces through
	// [Result.Err] (the aggregation buffers during materialisation inside the
	// barrier, so the cap trips before the whole list is built).
	MaxCollectItems int

	// MemoryBudget is the engine-wide bound, in bytes, on the memory concurrently
	// executing statements retain: the rows a Sort, Top, Distinct, Eager or hash
	// join buffers, the groups and DISTINCT/collect state of an aggregation, the
	// lists a pattern comprehension builds, and the rows a result materialises
	// while its statement runs (rmp #3378). Sizes are heap-oriented estimates,
	// not exact heap accounting.
	//
	// A statement whose plan retains memory is admitted only when the pool can
	// reserve the peak the same cached plan reached on its previous execution,
	// waiting in arrival order for at most [MemoryAdmissionWait]; a statement
	// that grows past what the pool can supply during execution fails at once.
	// Both refusals report [ErrMemoryPoolExhausted]; a failed write is rolled
	// back completely. Statements whose plans retain nothing (index point
	// lookups, plain projections) are never admitted, accounted or refused.
	//
	// The value is interpreted as follows:
	//
	//   - Zero (the default) tracks usage without ever refusing or waiting.
	//   - A positive value is the bound in bytes.
	//   - A negative value switches tracking off; [MaxStatementMemory] is then
	//     not enforced either.
	//
	// When the graph carries a shared memory budget (a store with a page cache,
	// sprint 382 decision D17a), MemoryBudget is ignored: statements are
	// admitted against the budget's shared remainder, the memory the page cache
	// leaves to query memory and RAM metadata together, and tracking cannot be
	// switched off.
	MemoryBudget int64

	// MaxStatementMemory bounds, in bytes, the memory a single statement may
	// retain, measured as [MemoryBudget] measures it. A statement that needs more
	// fails with [ErrStatementMemoryExceeded], and a failed write is rolled back
	// completely. Zero or a negative value sets no per-statement bound. It is
	// enforced whenever tracking is on, including when MemoryBudget is zero.
	//
	// When the graph carries a shared memory budget with a finite remainder,
	// zero or a negative value selects half of that remainder instead of no
	// bound, so one statement cannot take the memory the store's RAM metadata
	// also draws from.
	MaxStatementMemory int64

	// MemoryAdmissionWait is the longest a statement waits to be admitted
	// against [MemoryBudget] before it fails with [ErrMemoryPoolExhausted]; the
	// statement's context can end the wait sooner. Zero selects five seconds; a
	// negative value fails at once instead of waiting. It has no effect unless
	// MemoryBudget is positive.
	MemoryAdmissionWait time.Duration

	// ParallelScanThreshold is the minimum live node count above which the
	// planner prefers the morsel-parallel count reduce over the serial
	// EagerAggregation pipeline (#1672). Zero (the default) selects
	// [DefaultParallelScanThreshold]. The gate is strict (>): a graph whose live
	// node count is at or below the threshold always uses the serial path, so
	// spawning workers only happens when there is enough work to amortise it.
	// Ignored when [DisableParallelScan] is true.
	ParallelScanThreshold int

	// DisableHashJoin turns OFF the disconnected-equi-join hash-join physical
	// optimisation (#1506). When false (the default) the planner may replace a
	// nested-loop Cartesian product over two disconnected pattern parts joined
	// by an equality predicate (`MATCH (a:A),(b:B) WHERE a.x = b.y …`) with an
	// order-insensitive hash join, under the structural and order-safety guards
	// in hash_join_plan.go. Setting it true forces the legacy nested-loop plan;
	// it exists for the differential test that proves both plans return an
	// identical result multiset, and as an operational escape hatch.
	DisableHashJoin bool

	// DisableRangeIndexSeek turns OFF the range-predicate B+tree index seek
	// (#1505). When false (the default) the planner may replace a
	// NodeByLabelScan+Filter for a range predicate (`n.p > x`, `n.p >= x`,
	// `n.p < x`, `n.p <= x`, or a two-sided AND) on a property backed by a
	// bound string btree index with a NodeByIndexRangeScan, under the
	// comparability + selectivity guards in range_seek_plan.go. Setting it true
	// forces the legacy scan+filter plan; it exists for the differential test
	// that proves both plans return an identical result multiset, and as an
	// operational escape hatch.
	DisableRangeIndexSeek bool

	// DisableIndexSeek turns OFF the EQUALITY hash index seek (the
	// `n.prop = value` rewrite in tryBuildIndexSeekFromSelection) and the key-set
	// seek built on top of it (seek_set_plan.go). When false (the default) an
	// equality predicate on a property backed by a hash index is answered by a
	// NodeByIndexSeek that SUBSUMES the Selection it replaces, keeping only a
	// label residual.
	//
	// It also turns OFF the property-index probe of the node MERGE match phase
	// (rmp #2812, merge_index_probe.go), which then walks the label posting list:
	// both are equality lookups answered from the same indexes.
	//
	// It exists because that rewrite shipped without a kill switch of any kind: its
	// only gate was `idxMgr != nil` — no population floor, no cost model, no knob —
	// unlike every other index access path, which meant the one access path capable
	// of returning a row the graph does not contain could not be turned off (rmp
	// #2814). Setting it true forces the scan+filter plan, which is what the
	// mutation arm of TestIndexPendingDelta_* toggles to prove the regression test
	// can fail, and what an operator reaches for if a seek is ever suspected again.
	//
	// It does NOT govern the range/prefix seek (DisableRangeIndexSeek,
	// DisablePrefixIndexSeek), the bitmap intersection (DisableBitmapIntersection)
	// or the index nested-loop join (DisableHashJoin): those have their own knobs,
	// and a caller disabling one does not mean to disable the others.
	DisableIndexSeek bool

	// DisableRelationshipIndexSeek turns OFF the relationship index access paths
	// (rmp #2166): the relationship-property seeks and the LOOKUP type scan. A
	// relationship index is still maintained; only the planner stops using it.
	DisableRelationshipIndexSeek bool

	// HintsError turns an unfulfilled USING hint (rmp #2165) from a warning
	// Notification into an error: an index hint no access path could honour
	// fails with an error wrapping ErrHintedIndexNotFound, and a join hint the
	// planner could not plan with one wrapping ErrJoinHintUnfulfillable. It is
	// Neo4j's dbms.cypher.hints_error. A hint unusable by construction is an
	// error wrapping ErrInvalidHint whatever this says.
	HintsError bool

	// DisablePrefixIndexSeek turns OFF the STARTS WITH prefix range seek (#2127)
	// while leaving the rest of the range seek in place. When false (the default)
	// the planner rewrites `n.p STARTS WITH 'x'` on a property backed by a bound
	// string btree index into a NodeByIndexRangeScan over [x, succ(x)) — a prefix
	// IS a range under the byte-lexicographic order the btree is laid out in — with
	// the original predicate retained as the residual Filter, under the same
	// exact-count selectivity gate the other range predicates use.
	//
	// It is a SEPARATE knob from DisableRangeIndexSeek, not a reuse of it, so the
	// differential test can toggle the prefix rewrite ALONE and keep the `>=`/`<`
	// seek active in both arms — two arms that differ in exactly one variable.
	// Setting it true forces the legacy scan+filter plan for a prefix predicate; it
	// also serves as an operational escape hatch.
	DisablePrefixIndexSeek bool

	// DisableBitmapIntersection turns OFF the set-at-a-time multi-label
	// conjunction (#2133). When false (the default) the planner answers
	// `MATCH (n:A:B)` by intersecting the labels' Roaring bitmaps — one k-way AND
	// under a single index read-lock — and drops the residual label Filter, which
	// the intersected bitmap subsumes. Gated on the EXACT intersection cardinality
	// (roaring64.AndCardinality, which allocates nothing), so the decision needs no
	// new statistic; when it vetoes, control falls through to the min-label anchor
	// scan below, never to something worse.
	//
	// It is a SEPARATE knob from DisableMinLabelScan so the differential test can
	// toggle the intersection alone and keep the shipped min-label plan active in
	// both arms — two arms differing in exactly one variable. Setting it true forces
	// the scan-and-filter plan; it is also an operational escape hatch.
	DisableBitmapIntersection bool

	// DisableMinLabelScan turns OFF the min-cardinality multi-label anchor scan
	// (#2077). When false (the default) the planner anchors a multi-label node
	// pattern (`MATCH (n:A:B) …`) on the smallest exact-cardinality label and
	// re-checks the rest as a residual LabelPredicate Filter, instead of always
	// anchoring on the first syntactic label. A label conjunction is commutative,
	// so the substitution is result-identical and never scans more rows than the
	// Labels[0] plan (min_i|Lᵢ| ≤ |Labels[0]|), with no statistics dependency —
	// see min_label_scan_plan.go. Setting it true forces the legacy Labels[0]
	// plan; it exists for the differential test that proves both plans return an
	// identical result multiset, and as an operational escape hatch.
	DisableMinLabelScan bool

	// DisableExpandLabelPush turns OFF pushing a far-endpoint label INTO the
	// expansion (#2629). When false (the default) a lone bare label predicate on an
	// Expand's own destination variable is enforced inside the traversal
	// ([exec.Expand.WithDstAdmit]) and the Selection that carried it is not built,
	// so a slot whose destination lacks the label never becomes a row. When true the
	// Selection is built as before and every matched slot pays a separate per-row
	// predicate plus the row compaction the filter performs to hand it upwards.
	//
	// The push is result-identical: the gate calls the SAME
	// [lpg.ReadView.HasNodeLabelByID] accessor both forms of the replaced predicate
	// resolve to, and applying a conjunct earlier cannot change a multiset. Emission
	// ORDER is preserved too — the gate drops slots in place and reorders nothing —
	// so no order-safety companion is needed. It exists for the differential test
	// that proves both plans return an identical result multiset, and as an
	// operational escape hatch. See expand_dst_label_plan.go.
	DisableExpandLabelPush bool

	// DisableExpandIntoSeek turns OFF the O(log d) seek for a hop whose destination
	// variable is already bound — cycle closing, triangles, mutual-relationship
	// detection (#2149). When false (the default) such a hop binary-searches the
	// bound destination's contiguous run in the destination-ordered CSR and walks
	// only the matching slots; when true it keeps the #2206 expand-into FILTER and
	// walks the source's whole neighbour run, paying the edge-type filter's map
	// lookup and the cyphermorphism check on every slot.
	//
	// The seek is result-identical AND order-identical — the slots sharing a
	// destination are contiguous and handle-ordered, so the seeked block is exactly
	// the subsequence the filter would have emitted, in the same order — so this
	// knob changes performance only. It exists for the differential test that proves
	// the two agree row for row, and as an operational escape hatch. See
	// docs/design-expand-into-symmetric-swap.md §3, §4.
	DisableExpandIntoSeek bool

	// EnableCyclicIntersect turns ON the fused cyclic expand (#2157): for a pattern
	// that closes a cycle, the open middle hop and the closing seek are replaced by
	// one [exec.ExpandIntersect] driven by a sorted-set intersection over ordered CSR
	// runs, so a candidate that does not close the cycle is never built into a row.
	//
	// The polarity is POSITIVE — unlike every Disable* knob here — so the zero value
	// leaves the operator OFF. That is deliberate and is what SPIKE #2155 required:
	// the operator is new rather than a peephole, the openCypher TCK contains no
	// directed cycle over three or more distinct node variables and therefore cannot
	// gate it at all, and the recogniser changes which operators a plan is built
	// from. Opting in explicitly keeps every existing plan byte-identical until the
	// benchmark task has measured each qualifying shape.
	//
	// Result- and order-identical when on: see docs/design-wcoj-cyclic-patterns.md.
	EnableCyclicIntersect bool

	// DisableJoinReorder turns OFF the count-store-gated disjoint-component
	// ordering peephole (#2091). When false (the default) the planner may reorder
	// a plain uncorrelated Apply that joins two disjoint single-scan components
	// (`MATCH (a:A),(b:B) …`, a nested-loop Cartesian with no equi-join predicate)
	// so the component with the smaller EXACT base cardinality drives, cutting the
	// re-executions of the larger inner side. The swap changes only the emission
	// order (a bag) and the internal column layout, never the multiset — see
	// join_reorder_plan.go — and is admitted only when every base count is exact
	// and the reorder is order-safe (SuppressReorder). Setting it true forces the
	// written-order plan; it exists for the differential test that proves both
	// plans return an identical result multiset, and as an operational escape
	// hatch.
	DisableJoinReorder bool

	// DisableAnchorSwap turns OFF the count-store-gated single-edge anchor-swap
	// peephole (#2090). When false (the default) the planner may re-root a
	// single-edge pattern onto its other endpoint — flipping a written DirIn
	// expand into a DirOut expand — when the count-store's exact D(label,relType,
	// dir) degree statistics say that examines fewer edges (`MATCH (a:A)<-[:R]-(b:B)`
	// re-rooted onto b). The swap is result-identical (it is the plan for the
	// openCypher-mirror pattern; only emission order changes, proven unobserved by
	// SuppressReorder) and, per the #2089a reverse-expand measurement, fires ONLY
	// in the OUT-ward direction so it never introduces a reverse expand whose
	// per-edge cost the aggregate counts cannot see — see anchor_swap_plan.go and
	// docs/reordering-design.md §5.1. It is admitted only when every count is exact
	// and non-dirty (a relabel-dirtied D cell vetoes) and the reorder is order-safe.
	// Setting it true forces the written-order plan; it exists for the differential
	// test that proves both plans return an identical result multiset, and as an
	// operational escape hatch.
	DisableAnchorSwap bool

	// DisableVarLengthPruning turns OFF the endpoint-pruning variable-length
	// expand (rmp #2164). When false (the default) a variable-length pattern whose
	// paths, relationship list and row multiplicity are all unobservable — `MATCH
	// (a)-[*1..3]->(b) RETURN DISTINCT b`, or an aggregation using only
	// count(DISTINCT …), min and max — with a lower bound of at most 1 visits each
	// reachable node once instead of enumerating every path, so its cost follows
	// the number of reachable nodes rather than the number of paths. The result
	// multiset is identical; only the emission order below the DISTINCT or
	// aggregation changes, and the rewrite fires only where no operator above
	// observes that order (see cypher/vle_prune_plan.go). Setting it true forces
	// the path-enumerating plan; it exists for the differential test that proves
	// both plans return an identical result multiset, and as an operational
	// escape hatch.
	DisableVarLengthPruning bool

	// DisableParallelScan turns OFF the morsel-parallel count fast path (#1672).
	// When false (the default) the planner serves a group-by-less count(*) /
	// count(<scan-var>) over a bare full-node scan with a parallel reduce —
	// summing per-worker partial counters over up to GOMAXPROCS worker
	// goroutines — in place of the serial EagerAggregation pipeline, once the
	// live node count exceeds [ParallelScanThreshold]. The parallel reduce
	// produces a bit-identical count (int64 addition is associative and
	// partition-invariant). Setting it true forces the serial path; it exists for
	// the differential test that proves both plans return an identical result,
	// and as an operational escape hatch. Small queries (at or below the
	// threshold) always use the serial path regardless of this field, so they pay
	// no goroutine-spawn cost. The full-node scan itself always runs serially: the
	// morsel-parallel full-scan funnel was benchmarked as a regression and is not
	// wired into the planner.
	DisableParallelScan bool

	// DisableParallelBackfill turns OFF the morsel-parallel phase-2 of a
	// CREATE INDEX backfill ([Engine.backfillNodeHashIndex]). When false (the
	// default) a backfill over at least backfillParallelMinNodes nodes is
	// partitioned across a bounded worker pool (capped at GOMAXPROCS); setting it
	// true forces the serial single-goroutine backfill. The two paths populate
	// byte-identical index contents (insertion is set-semantic and
	// order-independent), so this exists for the differential test that proves
	// serial and parallel backfill agree, and as an operational escape hatch. It
	// never changes durability or the registered index — only the backfill's
	// internal concurrency.
	DisableParallelBackfill bool

	// DisableAdjacencyCountRewrites turns OFF both runtime rewrites that answer a
	// count-or-existence question from the anchor's adjacency instead of by driving
	// a compiled inner plan once per outer row: the degree rewrite (#2232, Neo4j's
	// getDegreeRewriter — see degree_rewrite.go) and the labelled single-hop count
	// (#2235, see labelled_hop_count.go). One field covers both because they are
	// two implementations of one idea, they are selected by the same shape family,
	// and a caller who wants the unrewritten reading of a query wants neither.
	//
	// It gates the four dispatch sites and nothing else, so the answers are
	// unchanged in both settings — every gated shape falls through to the inner
	// plan (or, for `size([ … ])`, to building the list and taking its length),
	// which is the same path the shape took before either rewrite existed:
	//
	//   - [subqueryEvaluator.degreeShapeFor] — EXISTS/COUNT via the degree
	//   - [subqueryEvaluator.countLabelledHop] — EXISTS/COUNT via one labelled walk
	//   - [patternEvaluator.CountPatternComp] — `size([ (a)-[:K]->(x) | … ])`
	//   - [patternEvaluator.labelledHopShapeFor] — `WHERE (a)-[:K]->(:P)`
	//
	// When false (the default) both rewrites are live. Setting it true exists for
	// two reasons, in this order:
	//
	//  1. AS AN UNREWRITABLE-BY-CONSTRUCTION ORACLE (rmp #2647). The differential
	//     suites for both rewrites need an arm that provably does NOT take them.
	//     Until this field existed the arm was a hand-written `COUNT { MATCH … }`
	//     block form, chosen because no recogniser accepted that spelling — an
	//     oracle resting on a LIMITATION rather than on a decision. rmp #2648 makes
	//     the block form rewritable, at which point both arms would have taken the
	//     same path and every such differential would have gone silently vacuous
	//     while staying green. An explicit gate cannot be removed by a later
	//     widening: the arm is unrewritten because it was told to be.
	//  2. As an operational escape hatch, matching [DisableAnchorSwap] and
	//     [DisableParallelScan]. Both rewrites strictly reduce work for the shapes
	//     they admit, so there is no workload for which off is faster; the hatch is
	//     for isolating a suspected defect, not for tuning.
	//
	// The planner is NOT gated. [ir.DegreeCountableShape] still decides whether a
	// projected pattern comprehension is left unhoisted, so the plan SHAPE is
	// identical in both settings and the two arms of a differential differ in
	// exactly one variable — whether the evaluator may answer from the adjacency.
	DisableAdjacencyCountRewrites bool

	// MaxLabelRecountEdges bounds the per-relabel OUT-side fan-out the
	// relationship count-store (#2082) recounts exactly when a node gains or
	// loses a label (SET / REMOVE n:X). A relabel of a node with more than this
	// many out-edges marks the affected OUT X-scoped D/T cells dirty (a veto to
	// today's default plan, never a wrong exact) instead of recounting them,
	// keeping per-commit work bounded on a hub relabel (design §3.3/§3.3.1). The
	// IN side is always dirty-and-heal because GoGraph stores no reverse
	// adjacency. E(relType) and N(label) are never dirty.
	//
	//   - Zero (the default) selects [DefaultMaxLabelRecountEdges].
	//   - A positive value overrides it.
	//   - [MaxLabelRecountEdgesUnlimited] (-1) disables the ceiling, so the OUT
	//     side is always recounted exactly regardless of degree.
	MaxLabelRecountEdges int
}

// DefaultMaxLabelRecountEdges is the default per-relabel OUT-side recount ceiling
// for the relationship count-store (design §3.3). A relabel of a node with more
// out-edges than this dirties the OUT X-scoped cells rather than recounting them.
const DefaultMaxLabelRecountEdges = 4096

// MaxLabelRecountEdgesUnlimited disables the per-relabel OUT-side recount ceiling
// when passed as [EngineOptions.MaxLabelRecountEdges]: the OUT side is always
// recounted exactly, whatever the node's out-degree.
const MaxLabelRecountEdgesUnlimited = -1

// resolveMaxLabelRecountEdges maps the public EngineOptions field onto the count
// store's internal budget: 0 → the finite default, the unlimited sentinel → 0
// (the store treats 0/negative as no ceiling), and any other value verbatim.
func resolveMaxLabelRecountEdges(v int) int {
	switch {
	case v == 0:
		return DefaultMaxLabelRecountEdges
	case v == MaxLabelRecountEdgesUnlimited:
		return 0
	case v < 0:
		return DefaultMaxLabelRecountEdges
	default:
		return v
	}
}

// DefaultParallelScanThreshold is the default minimum live node count above
// which the planner prefers the morsel-parallel count reduce over the serial
// EagerAggregation pipeline (#1672). It is set well above one morsel
// ([exec.DefaultMorselSize] = 1024) so that the parallel path engages only when
// several morsels of work exist to spread across workers; below it the
// goroutine-spawn overhead would dominate and a small-query count stays serial
// and unaffected.
const DefaultParallelScanThreshold = 50_000

// IndexDef is a durable index definition handed to the engine on open so it
// can re-register an index recovered from disk. It mirrors
// [store/recovery.IndexRecord] without coupling callers to the recovery
// package's wire types; [IndexDefsFromRecovery] converts a recovery result.
type IndexDef struct {
	// Name is the user-defined index name.
	Name string
	// Label is the indexed node label.
	Label string
	// Property is the indexed property key.
	Property string
	// Hash is true for a hash index, false for a btree index. It is the whole
	// kind when Kind is zero, which is how every IndexDef written before Kind
	// existed selects a node hash (true) or node btree (false) index.
	Hash bool
	// Kind names the index kind (rmp #2166). The zero value defers to Hash. For
	// a relationship kind, Label holds the relationship type, and Property is
	// empty for [IndexKindRelationshipLookup].
	Kind IndexKind
}

// IndexKind names the kind of an [IndexDef] (rmp #2166). The zero value means
// "not set": the kind is then a node hash or node btree index according to
// [IndexDef.Hash], which keeps every literal written before this type existed
// meaning what it meant.
type IndexKind uint8

const (
	// IndexKindHash is a node-property hash index.
	IndexKindHash IndexKind = iota + 1
	// IndexKindBTree is a node-property btree index.
	IndexKindBTree
	// IndexKindRelationshipHash is a relationship-property index served by
	// equality.
	IndexKindRelationshipHash
	// IndexKindRelationshipBTree is a relationship-property index served by
	// equality and range.
	IndexKindRelationshipBTree
	// IndexKindRelationshipLookup is the relationship-type (LOOKUP) index.
	IndexKindRelationshipLookup
	// IndexKindBSI is a bit-sliced index over an INTEGER node property (rmp
	// #3200).
	IndexKindBSI
)

// ConstraintDef is a durable constraint definition handed to the engine on
// open so it can re-register a constraint recovered from disk. It mirrors
// [store/recovery.ConstraintRecord] without coupling callers to the recovery
// package's wire types; [ConstraintDefsFromRecovery] converts a recovery
// result into this form.
type ConstraintDef struct {
	// Label is the constrained node label.
	Label string
	// Property is the constrained property key.
	Property string
	// Name is the user-defined constraint name.
	Name string
	// PropertyType is the canonical type text of a property-type constraint
	// (rmp #2202), and the empty string for every other kind.
	PropertyType string
	// Unique is true for a UNIQUE constraint. It is the whole kind when Kind is
	// zero, which is how every ConstraintDef written before Kind existed
	// selects UNIQUE (true) or NOT NULL (false).
	Unique bool
	// Kind names the constraint kind. The zero value defers to Unique.
	Kind ConstraintKind
}

// ConstraintKind names the kind of a [ConstraintDef] (rmp #2202). The zero value
// means "not set": the kind is then UNIQUE or NOT NULL according to
// [ConstraintDef.Unique], which keeps every literal written before this type
// existed meaning what it meant.
type ConstraintKind uint8

const (
	// ConstraintKindUnique is a UNIQUE constraint.
	ConstraintKindUnique ConstraintKind = iota + 1
	// ConstraintKindNotNull is a NOT NULL (property-existence) constraint.
	ConstraintKindNotNull
	// ConstraintKindPropertyType is a property-type constraint; its type is
	// [ConstraintDef.PropertyType].
	ConstraintKindPropertyType
)

// Engine is the public query engine. It binds a graph, a function registry,
// and a plan cache, and exposes a single Run method for query execution.
//
// Engine is safe for concurrent use. A single Engine may serve any number of
// concurrent [Engine.Run] readers together with concurrent [Engine.RunInTx]
// writers: each call builds its own operator tree, the plan cache is
// internally synchronised, and the physical-plan build and execution of a WRITE
// run under [lpg.Graph.ApplyVersioned], which holds the schema barrier shared
// (rmp #2320). A reader takes a snapshot and no lock at all (rmp #2290). A writer
// that grows the node space can therefore never tear a concurrent reader's plan
// build, and readers never observe a partially-applied write transaction — the
// second guarantee now coming from the transaction's shared commit record rather
// than from exclusion (#1077, audit gap F3).
//
// Write queries remain subject to the underlying store's writer-admission
// constraint: when the Engine is backed by a [txn.Store], concurrent
// [Engine.RunInTx] calls serialise on the store's writer mutex.
//
// # Write-path contract (secondary indexes)
//
// Secondary indexes the Engine maintains (via CREATE INDEX, and the backing
// indexes of UNIQUE constraints) are updated ONLY by writes that go through the
// Engine — [Engine.RunInTx] / [Engine.RunAny]. When an Engine maintains such
// indexes over a [txn.Store], DO NOT also issue raw writes directly against the
// same store (txn.Tx AddNode / SetNodeLabel / SetNodeProperty / …): those bypass
// the Engine's index maintenance, so the secondary indexes go stale relative to
// the graph (an index-accelerated MATCH may miss nodes a label scan still finds)
// until the next restart, which rebuilds them. This is an intentional layering
// boundary — [txn.Store] is deliberately agnostic of Engine-maintained indexes.
// Pick one write path per graph: either drive all writes through the Engine, or
// use the raw txn.Store API on a graph without Engine-maintained indexes. The
// desync is never durable corruption (recovery rebuilds indexes from the
// WAL-correct graph), and it cannot occur for constraints/indexes declared
// through the store-direct DDL path (audit 2026-07-13 #1980).
type Engine struct {
	g             *lpg.Graph[string, float64]
	reg           expr.FunctionRegistry
	constraintReg *exec.ConstraintRegistry
	// indexDefReg is the engine's live registry of USER secondary-index
	// definitions (label/property/kind/name), the index analogue of
	// constraintReg. It is the single durable source IndexSpecsForSnapshot reads
	// to thread index definitions into a checkpoint (checkpoint.WithIndexSpecs),
	// so an index survives a checkpoint that truncates the WAL prefix which first
	// declared it (#1755). The internal numeric companion (numericBTreeName /
	// "_btree_num") and the UNIQUE constraint backing indexes
	// (exec.UniqueIndexName) are NEVER recorded here — they are re-derived on
	// recovery from the user index def / constraint def respectively, and the
	// index.Manager (which holds them) exposes no label/property anyway.
	//
	// It is internally synchronised (its own mutex) so IndexSpecsForSnapshot can
	// read it concurrently with the checkpointer while a write query mutates it
	// under the engine's DDL exclusion. Every mutation
	// (recordIndexDef / forgetIndexDef) is followed by syncIndexCount under that
	// same write lock so the graph's lock-free HasIndexes gate stays in step.
	indexDefReg *indexDefRegistry
	// idxMgr is the planner's index catalogue: one descriptor per index or
	// constraint-backing index this engine knows, never populated with entries
	// (the paged store serves every seek, D645). It is engine-owned; engines
	// over one store converge through the store's schema (syncPagedSchema).
	idxMgr  *index.Manager
	procReg *procs.Registry
	cache   *planCache
	// planBuilds collapses the concurrent compilations of one cache key into
	// one, so that N goroutines racing the first execution of a query perform
	// one parse between them rather than N. See [planBuildGroup]; it holds no
	// state between builds and is not a second cache.
	planBuilds *planBuildGroup
	// literalExtractionOff disables plan-cache literal extraction (rmp #2399),
	// so every statement is keyed on its raw text. It is a TEST seam only — the
	// differential tests compare results with extraction on and off — and is
	// written before the engine is used, never concurrently with a query.
	literalExtractionOff bool
	// globalMem is the engine-wide ceiling on the aggregate estimated size of all
	// concurrently-materialised results (EngineOptions.GlobalMaxResultBytes,
	// #1842). A single instance is shared by every Result the engine produces, so
	// it bounds memory across all connections of a Bolt server sharing this
	// engine. nil when the ceiling is unlimited (the resolved limit is <= 0).
	globalMem *globalMemBudget

	// memPool is the statement memory pool (EngineOptions.MemoryBudget, rmp
	// #3378), or the shared pool of the graph's memory budget when the graph
	// has one (newStmtMemoryPool); nil when tracking is off. memAdmissionWait
	// and maxStmtMemory are the resolved EngineOptions.MemoryAdmissionWait and
	// MaxStatementMemory.
	memPool          *memtrack.Pool
	memAdmissionWait time.Duration
	maxStmtMemory    int64

	// parallelGov is the engine-shared adaptive worker-budget governor (#1705)
	// passed to every morsel-parallel leaf (ParallelCountScan, ParallelScanProject)
	// this engine builds. It divides the GOMAXPROCS worker pool across the parallel
	// queries currently in flight so concurrent scans do not oversubscribe the
	// cores. Created once per Engine; safe for concurrent use.
	parallelGov *exec.ParallelGovernor

	maxResultRows int64 // zero means no limit; from EngineOptions.MaxResultRows
	// maxResultBytes is the aggregate-byte budget for a single result, threaded
	// to the Result drain alongside maxResultRows. Zero means no budget (the
	// convention the drain checks with maxBytes > 0); the public
	// EngineOptions.MaxResultBytes field is mapped onto it by resolveMaxResultBytes
	// (0 → DefaultMaxResultBytes, MaxResultBytesUnlimited → 0, positive verbatim).
	maxResultBytes int64
	// maxCollectItems is the per-group element budget for buffering aggregators,
	// threaded into every plan build via buildOpts. The encoding mirrors the
	// public EngineOptions.MaxCollectItems field (0 → default, <0 → no cap,
	// >0 → active) rather than the resolved internal form, because
	// buildEagerAggregation performs the final resolution at the build boundary.
	maxCollectItems int

	// parallelScanThreshold is the minimum live node count (strict >) above which
	// the planner prefers the parallel count reduce over the serial
	// EagerAggregation pipeline (#1672). Resolved from
	// EngineOptions.ParallelScanThreshold (0 → DefaultParallelScanThreshold) by
	// the constructor.
	parallelScanThreshold int

	// schemaMu keeps a SCHEMA change exclusive of every concurrent write and of every
	// other schema change: CREATE/DROP INDEX and CREATE/DROP CONSTRAINT take it
	// exclusively, an autocommit write takes it shared.
	//
	// # What it used to be, and why that had to go (rmp #2306)
	//
	// It was `writeMu`, the engine's DDL exclusion, and it was held for
	// the whole duration of every autocommit statement and — worse — from BEGIN to
	// COMMIT of every explicit transaction. That made the engine single-writer by
	// construction on a store-less wiring, exactly as the store semaphore did on a
	// WAL-backed one, and it survived rmp #2320's removal of the visibility barrier:
	// the barrier stopped serialising writers and this took over.
	//
	// It was also the source of an unbounded stall. [Engine.lockWriter] took it with
	// a plain Lock and was NOT context-aware, so an autocommit write blocked for the
	// entire tenure of an open explicit transaction with the caller's deadline
	// IGNORED — measured at ten minutes against a 200 ms deadline, the unfixed
	// sibling of the defect rmp #2174 closed for BeginTx. Retiring the lock removes
	// the wait rather than bounding it.
	//
	// Concurrency control is now MVCC and only MVCC: two writers overlap, and a
	// genuine collision is REFUSED by per-object first-updater-wins detection
	// (rmp #2300) instead of being prevented by exclusion.
	//
	// # Why DDL still needs it, and why it now covers both wirings
	//
	// A schema change is not one atomic step: it scans, validates, then registers,
	// and the registration alone runs under the exclusive schema barrier
	// ([lpg.Graph.ApplyAtomically]). Two concurrent DDLs could therefore both scan,
	// both validate against a state neither will still see, and both register. The
	// barrier cannot prevent that — it is held only for the last phase — so the whole
	// sequence needs one lock, and this is it.
	//
	// It is taken in BOTH wirings now. The WAL-backed DDL paths used to lean on
	// [txn.Store.BeginCtx]'s semaphore for the same mutual exclusion; that semaphore
	// is ceasing to be a serialiser, so DDL must not depend on it.
	//
	// # Why ordinary writes take it SHARED, and why that is not a step backwards
	//
	// A DDL must also exclude ordinary WRITES, not merely other DDLs, and the first
	// draft of this change missed that: with the lock taken by DDL alone, a write landing
	// between an index's backfill scan and its registration was seen by NEITHER — the
	// scan had already passed it and the index was not yet live to catch it
	// incrementally. `TestCreateIndexBackfill_ConcurrentWrites` caught it under -race
	// (`w3_22: want 1 row, got []`); `backfillNodeHashIndex` walks the mapper
	// lock-free, so the old writeMu hold was the only thing excluding the writer.
	//
	// So it is an RWMutex: a DDL takes it EXCLUSIVELY for its whole scan-and-register
	// sequence, an autocommit write takes it SHARED for its statement. That keeps the
	// property writeMu gave — DDL excludes writes — while removing the one that made
	// the engine single-writer, because two writes holding it shared do not exclude
	// each other.
	//
	// # Can this collapse into the graph's own visibility gate? The obstacle is gone,
	// and the answer is still NO (rmp #2344 AC5)
	//
	// This used to read: "visMu cannot do this job on its own even though it has the
	// same shape: the DDL's exclusive hold covers only the registration, and extending
	// it over the backfill would mean the scan could no longer use lpg.Graph.View
	// (visMu is not re-entrant)."
	//
	// THAT OBSTACLE NO LONGER EXISTS. rmp #2344 removed Graph.View outright, and the
	// DDL scan takes no barrier at all. So the two gates COULD now be collapsed.
	//
	// They are not, and the reason is that the payoff was measured and is nil. An
	// ordinary write currently takes two weak acquisitions; rmp #2337 measured a weak
	// acquisition at 0.434 ns at ten cores, so collapsing saves ~0.4 ns of a 2892 ns
	// commit — 0.014%, which is below the noise of any benchmark this module has. And
	// rmp #2338 established that the write ceiling is set by the commit's ALLOCATION
	// RATE (56 objects, 4.2 KB) and not by lock acquisitions at all: a lock-free
	// workload allocating at that rate ceilings at ~2.6x on this host and the engine
	// already reaches 86% of it.
	//
	// Against nil gain, collapsing would make a DDL hold the GRAPH's visibility gate
	// strongly across its whole backfill scan rather than only across registration —
	// widening a correctness-sensitive exclusion window to buy nothing. Keeping the
	// two levels separate keeps the DDL's long phase out of the graph's gate.
	//
	// Lock order: schemaGate (outermost) → the store's writer admission → visMu.
	// Readers take none of them.
	//
	// # Why this is an mvcc.Gate and not a sync.RWMutex (rmp #2337)
	//
	// It was a sync.RWMutex, and the shared acquisition an ordinary write takes was
	// an atomic add on that mutex's ONE readerCount word — a coherence miss on a
	// shared cache line, paid by every write on every core, purely to announce a
	// NON-conflict. rmp #2203 measured that shape degrading 17.6× from 1 to 10 cores.
	//
	// [mvcc.Gate] expresses the same weak/strong contract — many weak holders
	// together, a strong holder excluding all of them — with the weak side striped
	// over padded per-slot counters and the strong flag read-mostly, so an
	// uncontended weak acquisition touches no globally shared line. Measured on an
	// Apple M4, 10 cores, both arms in one invocation: the gate goes 3.77 ns at 1
	// core to 0.434 ns at 10 (it SCALES), where sync.RWMutex goes 3.75 ns to 89.5 ns
	// (it DEGRADES 23.9×). See docs/benchmarks/mvcc-weak-strong-gate-2026-08-07.md.
	//
	// The semantics are unchanged and that is deliberate: this is an implementation
	// substitution, not a contract change. MVCC cannot subsume this barrier, because
	// what it guards is the CATALOG, which is not versioned; Memgraph and PostgreSQL
	// both keep the identical weak/strong split for the same reason.
	schemaGate mvcc.Gate

	// hashJoinEnabled gates the disconnected-equi-join hash-join optimisation
	// (#1506). True by default; set false by EngineOptions.DisableHashJoin. When
	// false the planner always builds the legacy nested-loop Cartesian plan.
	hashJoinEnabled bool
	// disableIndexNestedLoopForTest suppresses the #2233 index nested-loop join
	// substitution only, leaving the hash join in place. It is a TEST SEAM, not an
	// option: the two plans are mutually exclusive by cost, so the differential
	// suite cannot otherwise observe both answers for one query. No public setter
	// exists and production never sets it.
	disableIndexNestedLoopForTest bool
	// trustIndexSnapshotForTest makes every property-index access path treat the
	// index as describing its reader's snapshot without asking, which is the
	// behaviour before rmp #2937. It is a TEST SEAM for the negative controls of
	// that task's regression tests; no public setter exists and production never
	// sets it.
	trustIndexSnapshotForTest bool
	// mergeRaceRetryHookForTest is a TEST SEAM for rmp #2987, set only by
	// in-package tests before the engine is shared. When non-nil it runs in
	// [Engine.runInTxMergeRaceRetry] after attempt number attempt lost a MERGE
	// UNIQUE creation race and before the pause that precedes the re-run, so a
	// test can CONSTRUCT the holder's outcome between two attempts. Production
	// never sets it.
	mergeRaceRetryHookForTest func(attempt int)
	// maxDeferred is the resolved [EngineOptions.MaxDeferredResults]: the cap on
	// streamed Results holding a snapshot, or a negative value when streaming is
	// disabled. deferred counts the streamed Results holding one now.
	maxDeferred int64
	deferred    atomic.Int64
	// inTxBatchCommittedHookForTest is a TEST SEAM for rmp #3201, set only by
	// tests before the engine is shared: [Engine.runInTransactions] calls it, on
	// the statement's goroutine, after batch k has committed and before batch k+1
	// opens, so a test can observe the committed batches from another reader.
	inTxBatchCommittedHookForTest func(batch int64)
	// disableRelTypeIndexForTest keeps every typed hop of a read on the full
	// scan instead of the shared type index (rmp #3332). Written only by the
	// in-package differential tests, before the engine is shared.
	disableRelTypeIndexForTest bool
	// disableLazyNodeListsForTest makes collect(n) build whole nodes on every
	// read (rmp #3339). Written only by the in-package differential tests,
	// before the engine is shared.
	disableLazyNodeListsForTest bool
	// disableBoundExprForTest makes every row plan read its variables by name
	// (rmp #3348). Written only by the in-package differential tests, before
	// the engine is shared.
	disableBoundExprForTest bool
	// countMemoHitsForTest makes the plan-cache entries this engine creates count
	// their memo hits and misses (rmp #3363), and the plans it builds count their
	// min-label re-anchors in [minLabelScanBuildCount] (rmp #3370), so a test can
	// prove a memo is consulted or a rewrite fired. Production leaves it false and
	// the counters are never written.
	// Written only by in-package tests, before the engine is shared.
	countMemoHitsForTest bool

	// forceColumnarChainDeclineForTest makes all three columnar read-chain
	// recognisers — the two shipping ones and [tryBuildColumnarAggSource] (#2655) —
	// take their POST-BUILD decline path — the one that runs after buildOperator has
	// already written the schema — so the state restore that path performs can be
	// exercised end to end. It is a TEST SEAM, not an option, and there is no other
	// way to reach the branch: with the rmp #2665 assertion fixed, the whole
	// cypher test corpus (TCK included) reaches it zero times, measured with a
	// counter on the branch itself.
	//
	// What it buys is a differential. With it set the query must return exactly what
	// the columnar chain returns, because declining is supposed to fall back to the
	// byte-identical serial build. Before #2665 it returned nothing at all.
	forceColumnarChainDeclineForTest bool // written only by the in-package differential test; see profile_plan_parity_test.go

	// rangeSeekEnabled gates the range-predicate btree index seek (#1505). True
	// by default; set false by EngineOptions.DisableRangeIndexSeek. When false
	// the planner always builds the legacy NodeByLabelScan+Filter plan.
	rangeSeekEnabled bool

	// prefixSeekEnabled gates the STARTS WITH prefix rewrite (#2127) within the
	// range seek. True by default; set false by
	// EngineOptions.DisablePrefixIndexSeek. When false a prefix predicate is not
	// recognised as a range at all and keeps the legacy scan+filter plan, while
	// the other range predicates continue to seek.
	prefixSeekEnabled bool

	// indexSeekEnabled gates the equality hash seek and the key-set seek. True by
	// default; set false by EngineOptions.DisableIndexSeek (rmp #2814). When false
	// an equality predicate on an indexed property keeps the scan+filter plan.
	indexSeekEnabled bool
	// relIndexSeekEnabled mirrors EngineOptions.DisableRelationshipIndexSeek,
	// inverted (rmp #2166).
	relIndexSeekEnabled bool
	// hintsError mirrors EngineOptions.HintsError (rmp #2165).
	hintsError bool

	// minLabelScanEnabled gates the min-cardinality multi-label anchor scan
	// (#2077). True by default; set false by EngineOptions.DisableMinLabelScan.
	// When false the planner always anchors a multi-label node scan on Labels[0].
	minLabelScanEnabled bool

	// expandIntoSeekEnabled gates the O(log d) bound-destination seek (#2149). True
	// by default; set false by EngineOptions.DisableExpandIntoSeek, which returns
	// an expand-into hop to walking the whole neighbour run.
	expandIntoSeekEnabled bool

	// expandLabelPushEnabled gates pushing a far-endpoint label into the expansion
	// (#2629). True by default; set false by EngineOptions.DisableExpandLabelPush,
	// which returns the destination label to a Selection above the Expand.
	expandLabelPushEnabled bool

	// cyclicIntersectEnabled gates the fused cyclic expand (#2157). FALSE by
	// default — positive polarity — and set only by
	// EngineOptions.EnableCyclicIntersect.
	cyclicIntersectEnabled bool

	// bitmapIntersectEnabled gates the set-at-a-time multi-label conjunction
	// (#2133). True by default; set false by
	// EngineOptions.DisableBitmapIntersection. When false a multi-label pattern
	// falls through to the min-label anchor scan and its residual label Filter.
	bitmapIntersectEnabled bool

	// joinReorderEnabled gates the disjoint-component ordering peephole (#2091).
	// True by default; set false by EngineOptions.DisableJoinReorder. When false the
	// planner always builds the written-order Cartesian.
	//
	// It is no longer only count-store-gated, which is what this comment said until
	// rmp #2766: a component carrying a property predicate is now estimated from the
	// (label, property) statistics as well, so the gate reads two estimate sources.
	// The trustworthiness veto over both is unchanged.
	joinReorderEnabled bool

	// anchorSwapEnabled gates the count-store-gated single-edge anchor-swap
	// peephole (#2090). True by default; set false by EngineOptions.DisableAnchorSwap.
	// When false the planner always builds the written-order single-edge plan.
	anchorSwapEnabled bool

	// vlePruneEnabled gates the endpoint-pruning variable-length expand (rmp
	// #2164). True by default; set false by EngineOptions.DisableVarLengthPruning.
	vlePruneEnabled bool

	// parallelScanEnabled gates the morsel-parallel count fast path (#1672). True
	// by default; set false by EngineOptions.DisableParallelScan. When false the
	// planner always builds the serial EagerAggregation pipeline.
	parallelScanEnabled bool

	// labelCountPushdownDisabled carries [buildOpts.labelCountPushdownDisabled]
	// onto every plan this Engine builds. It is the DIFFERENTIAL-TEST SEAM
	// documented there and has no EngineOptions counterpart by design: it is set
	// only by the in-package helper the label-count differential test uses to
	// obtain a serial control arm. False on every Engine a caller can construct.
	labelCountPushdownDisabled bool

	// parallelBackfillEnabled gates the morsel-parallel phase-2 of a CREATE INDEX
	// backfill. True by default; set false by EngineOptions.DisableParallelBackfill.
	// When false the backfill always runs serially. Both paths produce identical
	// index contents.
	parallelBackfillEnabled bool

	// adjacencyCountRewritesEnabled gates BOTH adjacency-answered count rewrites —
	// the degree rewrite (#2232) and the labelled single-hop count (#2235). True by
	// default; set false by EngineOptions.DisableAdjacencyCountRewrites. When false
	// every eligible shape drives its inner plan instead, which is the same answer
	// by the pre-rewrite path. See [EngineOptions.DisableAdjacencyCountRewrites] for
	// the four dispatch sites it gates and why one field covers two rewrites.
	adjacencyCountRewritesEnabled bool

	// countStore is the derived, non-durable relationship count-store (task
	// #2082, docs/count-store-design.md). It maintains exact E(relType) /
	// D(label,relType,dir) / T(labelA,relType,labelB) statistics from the write
	// path (via the mutator adapters' CountBuffer, flushed in commitUnderBarrier
	// after the WAL fsync) and feeds estExact estimates to the planner via the
	// count-estimate provider (task #2083). It is always non-nil.
	//
	// The provider is NOT inert, and the three statistics differ. D is consumed on
	// the query path by the anchor swap ([swapCandidate.gate]), so a count-store
	// read can change a plan. E and T have no non-test consumer: their providers
	// ([relCardinalityEstimate], [tripleCardinalityEstimate]) are proven correct in
	// isolation and wired to nothing. The blanket "inert" this comment carried was
	// already false when D reached the anchor swap, and is corrected here rather
	// than left to be believed (rmp #2768).
	countStore *count.Store

	// statsCollector holds the best-effort approximate planner statistics (NDV /
	// MCV / equi-depth histograms per (label, property), tasks #2097/#2098,
	// docs/statistics-design.md). It is LAZY: the pointer starts nil and no
	// collector is allocated until [Engine.RefreshStatistics] first runs its
	// off-write-path rebuild scan (via [Engine.statsCollectorOrInit]), so a
	// stats-free engine — the default — pays nothing, neither the one-off
	// allocation nor any write-path bookkeeping (a nil load short-circuits the
	// SetNodeProperty / DelNodeProperty guard before any [statsCollector.Tracking]
	// atomic, task #2101). It is an [atomic.Pointer] because the install
	// ([RefreshStatistics]) races the lock-free reads on the write path (adapter
	// construction) and the read path (resolver construction). Absence stays
	// harmless: a consumer falls back to its exact-count plan, and the
	// trustworthiness veto ([planStaysDefault]) keeps the default plan rather than
	// acting on a missing statistic. The statistics shipped INERT from #2097/#2098
	// until rmp #2766, which wired them to the join reorder; they are no longer
	// display-only.
	statsCollector atomic.Pointer[statsCollector]

	// pagedStats is the durable statistics set of a store-backed engine
	// (task 3458): loaded into statsCollector on the planner's first use
	// ([stats.Store.EnsureLoaded]) and replaced by [Engine.RefreshStatistics]
	// (persisted, then published). nil on an in-memory engine, and on a paged
	// engine whose statistics account could not be opened (the planner then
	// runs without statistics).
	pagedStats *stats.Store[expr.Value]
	// pagedDDL serialises the schema statements of a store-backed engine
	// (capacity 1; the wait honours ctx): the name checks, the store's online
	// build and the catalogue registration of one statement form one step
	// against the others. It excludes no reader and no writer. nil on an
	// in-memory engine.
	pagedDDL chan struct{}
	// pagedDDLHolder is the wait state of the schema statement holding pagedDDL
	// (pagedDDLAnon when its context carries none), nil while none does. It is
	// what a parked schema statement's waitstate predicate reads ([Engine.lockPagedDDL]).
	pagedDDLHolder atomic.Pointer[waitstate.Session]
	pagedDDLAnon   waitstate.Session
	// pagedSchemaSeen is the paged schema generation
	// (paged.Graph.SchemaGeneration) the planner catalogue of a store-backed
	// engine was last reconciled at; a statement that sees another reconciles
	// first ([Engine.syncPagedSchema]). Unused on an in-memory engine.
	pagedSchemaSeen atomic.Uint64

	// misestimated is the set of tracked (label, property) pairs a PROFILE has
	// caught predicting badly (rmp #2767, [Engine.StatsMisestimatedPairs]). It is
	// written only from the PROFILE path and cleared by a successful
	// [Engine.RefreshStatistics], so it is the answer to "is a refresh overdue,
	// and for what?" rather than a lifetime tally. See [misestimatedPairs].
	misestimated misestimatedPairs
}

// statsCollectorOrInit returns the engine's approximate-statistics collector,
// allocating it on first use. It is the SOLE allocation trigger for the
// collector: a stats-free engine (the default) never constructs one, so its
// write path pays only a nil pointer load. The install is a single
// compare-and-swap, so concurrent first [Engine.RefreshStatistics] calls agree
// on one collector.
func (e *Engine) statsCollectorOrInit() *statsCollector {
	if c := e.statsCollector.Load(); c != nil {
		return c
	}
	nc := stats.NewCollector[expr.Value]()
	if e.statsCollector.CompareAndSwap(nil, nc) {
		return nc
	}
	return e.statsCollector.Load()
}

// Close releases the background resources the engine's graph owns — currently the
// MVCC vacuum goroutine — and waits for them to terminate. It is the [io.Closer]
// the engine's owner calls at shutdown.
//
// # Why the engine has this at all (rmp #2308)
//
// The graph owns a goroutine now: reclamation moved off the commit path onto a
// demand-started background vacuum. That vacuum exits on its own once there is
// nothing left to reclaim, so an owner that never closes leaks nothing — but an
// owner that wants the goroutine gone at a KNOWN instant had no way to say so,
// because the engine holds the only reference to its graph. `internal/sim`'s
// metrics oracle found the gap immediately: it certifies that a workload returns
// to its exact goroutine baseline with zero slack, and it had no teardown to call.
//
// It closes the GRAPH and nothing else. The engine's own state — the plan cache,
// the registries, the statistics collector — spawns no goroutine and needs no
// teardown, and the durable store's pieces belong to [store.DB.Close], which the
// embedder owns separately.
//
// Idempotent and safe to call concurrently with any other operation. The engine
// stays usable afterwards; what stops is reclamation, so an owner that closes and
// then keeps writing accumulates versions with nothing to release them.
func (e *Engine) Close() error { return e.g.Close() }

// CloseCtx is [Engine.Close] with a deadline on the join; see [lpg.Graph.CloseCtx]
// for what the context does and does not bound.
func (e *Engine) CloseCtx(ctx context.Context) error { return e.g.CloseCtx(ctx) }

// NewEngine creates an Engine backed by g. The default built-in function
// registry ([funcs.DefaultRegistry]) and the default plan cache capacity
// ([DefaultPlanCacheCapacity]) are used. Use [NewEngineWithOptions] when a
// non-default function registry or plan cache capacity is required.
//
// If g has no [index.Manager] attached yet, NewEngine installs a new empty one
// so that DDL statements (CREATE INDEX / DROP INDEX) work out of the box.
func NewEngine(g *lpg.Graph[string, float64]) *Engine {
	return NewEngineWithOptions(g, EngineOptions{})
}

// NewEngineWithRegistry creates an Engine backed by g using a custom function
// registry and the default plan cache capacity.
//
// If g has no [index.Manager] attached yet, a new empty one is installed.
func NewEngineWithRegistry(g *lpg.Graph[string, float64], reg expr.FunctionRegistry) *Engine {
	return NewEngineWithOptions(g, EngineOptions{Registry: reg})
}

// NewEngineWithStore creates an Engine backed by a WAL-enabled [txn.Store]
// using the default plan cache capacity.
//
// All write queries routed through [Engine.RunInTx] use a single [txn.Tx] for
// atomicity and WAL durability: mutations are applied eagerly to the in-memory
// graph (so reads within the same transaction see the writes) and the WAL is
// fsynced on [Result.Close] when no pipeline error occurred.
//
// The underlying graph is taken from store.Graph(). If the graph has no
// [index.Manager] attached yet, a new empty one is installed.
//
// Recovered constraints: when store was produced by opening a persisted database
// that had UNIQUE / NOT NULL constraints, this constructor AUTO-REGISTERS them
// from the graph's durable store-direct set so they are enforced (a duplicate or
// null is rejected) — enforcement is never silently disabled (#1981). Because the
// store-direct set does not retain the original user-defined constraint names,
// the auto-registered names are synthesised deterministically. For the ORIGINAL
// names, and to also re-register secondary INDEX definitions (which the
// store-direct set cannot reconstruct and which otherwise repopulate only from
// live-WAL index events), open with [NewEngineWithStoreAndConstraints] or
// [NewEngineWithStoreAndSchema], passing the recovery result's schema. The engine
// logs a warning at construction when it auto-registers.
func NewEngineWithStore(store *txn.Store[string, float64]) *Engine {
	return NewEngineWithOptions(store.Graph(), EngineOptions{Store: store})
}

// resolveMaxResultRows maps the public [EngineOptions.MaxResultRows] value to
// the Engine's internal cap, where a positive value is an active limit and zero
// disables it (the convention the [Result] drain checks with maxRows > 0):
//
//   - 0 (the zero value)        → [DefaultMaxResultRows] (a finite default cap)
//   - [MaxResultRowsUnlimited]  → 0 (unlimited, the explicit opt-out)
//   - any positive value        → that value, verbatim
//
// Centralising the policy here means every constructor that routes through
// [NewEngineWithOptions] — [NewEngine], [NewEngineWithRegistry], and the
// WAL-backed [NewEngineWithStore] — inherits the finite default, closing the
// previously-unbounded default that let a whole-graph MATCH materialise every
// row inside the visibility barrier.
func resolveMaxResultRows(opt int64) int64 {
	switch opt {
	case 0:
		return DefaultMaxResultRows
	case MaxResultRowsUnlimited:
		return 0
	default:
		return opt
	}
}

// resolveParallelScanThreshold maps the public
// [EngineOptions.ParallelScanThreshold] value to the Engine's internal
// threshold: zero (the zero value) selects [DefaultParallelScanThreshold]; a
// positive value is used verbatim. A negative value is clamped to zero, which
// makes the planner prefer the parallel scan for any non-empty graph (subject to
// [EngineOptions.DisableParallelScan]).
func resolveParallelScanThreshold(opt int) int {
	switch {
	case opt == 0:
		return DefaultParallelScanThreshold
	case opt < 0:
		return 0
	default:
		return opt
	}
}

// resolveMaxResultBytes maps the public [EngineOptions.MaxResultBytes] value to
// the Engine's internal aggregate-byte budget, where a positive value is an
// active budget and zero disables it (the convention the [Result] drain checks
// with maxBytes > 0):
//
//   - 0 (the zero value)         → [DefaultMaxResultBytes] (a finite default)
//   - [MaxResultBytesUnlimited]  → 0 (unlimited, the explicit opt-out)
//   - any positive value         → that value, verbatim
//
// It mirrors [resolveMaxResultRows] so every constructor that routes through
// [NewEngineWithOptions] inherits the finite default byte budget alongside the
// finite default row cap.
func resolveMaxResultBytes(opt int64) int64 {
	switch opt {
	case 0:
		return DefaultMaxResultBytes
	case MaxResultBytesUnlimited:
		return 0
	default:
		return opt
	}
}

// NewEngineWithOptions creates an Engine backed by g with explicit options.
// Zero-valued fields are filled with their documented defaults. When
// opts.Store is non-nil, the Engine is bound to that WAL-enabled
// [txn.Store] in addition to g.
//
// If g has no [index.Manager] attached yet, a new empty one is installed.
//
//nolint:gocritic // public API: EngineOptions is passed by value to preserve every existing call site; the constructor only reads from it.
func NewEngineWithOptions(g *lpg.Graph[string, float64], opts EngineOptions) *Engine {
	reg := opts.Registry
	if reg == nil {
		reg = funcs.DefaultRegistry
	}
	// The graph-aware startnode / endnode overrides are bound per statement to
	// the statement's view (pagedStatementRegistry).
	// The graph is backed by the paged engine (graph/lpg/paged), which is its
	// own durable store: every write path goes through it, so the engine keeps
	// no WAL store and EngineOptions.Store is ignored (D645).
	pg := pagedGraphOf(g)
	e := &Engine{
		g:                      g,
		reg:                    reg,
		constraintReg:          exec.NewConstraintRegistry(),
		indexDefReg:            newIndexDefRegistry(),
		idxMgr:                 index.NewManager(),
		procReg:                procs.NewRegistry(),
		cache:                  newPlanCache(opts.PlanCacheCapacity),
		planBuilds:             newPlanBuildGroup(),
		maxResultRows:          resolveMaxResultRows(opts.MaxResultRows),
		maxResultBytes:         resolveMaxResultBytes(opts.MaxResultBytes),
		maxDeferred:            resolveMaxDeferredResults(opts.MaxDeferredResults),
		maxCollectItems:        opts.MaxCollectItems,
		hashJoinEnabled:        !opts.DisableHashJoin,
		rangeSeekEnabled:       !opts.DisableRangeIndexSeek,
		prefixSeekEnabled:      !opts.DisablePrefixIndexSeek,
		indexSeekEnabled:       !opts.DisableIndexSeek,
		relIndexSeekEnabled:    !opts.DisableRelationshipIndexSeek,
		hintsError:             opts.HintsError,
		bitmapIntersectEnabled: !opts.DisableBitmapIntersection,
		minLabelScanEnabled:    !opts.DisableMinLabelScan,
		expandIntoSeekEnabled:  !opts.DisableExpandIntoSeek,
		expandLabelPushEnabled: !opts.DisableExpandLabelPush,
		cyclicIntersectEnabled: opts.EnableCyclicIntersect,
		joinReorderEnabled:     !opts.DisableJoinReorder,
		anchorSwapEnabled:      !opts.DisableAnchorSwap,
		vlePruneEnabled:        !opts.DisableVarLengthPruning,

		parallelScanEnabled:     !opts.DisableParallelScan,
		parallelBackfillEnabled: !opts.DisableParallelBackfill,

		adjacencyCountRewritesEnabled: !opts.DisableAdjacencyCountRewrites,
		parallelScanThreshold:         resolveParallelScanThreshold(opts.ParallelScanThreshold),
		parallelGov:                   &exec.ParallelGovernor{},
		countStore:                    count.New(resolveMaxLabelRecountEdges(opts.MaxLabelRecountEdges)),
	}
	// On a store-backed graph the lpg skeleton holds nothing: the name
	// procedures read the paged store instead (task 3458, same in-use
	// semantics; see paged_introspect.go).
	var labelsCtx, relTypesCtx, propKeysCtx func(context.Context) ([]string, error)
	if pg != nil {
		pi := pagedIntrospect{g: g, pg: pg}
		labelsCtx, relTypesCtx, propKeysCtx = pi.labels, pi.relationshipTypes, pi.propertyKeys
	}
	procs.RegisterBuiltins(e.procReg, e.idxMgr, procs.BuiltinSources{
		ListConstraints:      func() [][]expr.Value { return e.constraintReg.ListConstraintRows() },
		LabelsCtx:            labelsCtx,
		RelationshipTypesCtx: relTypesCtx,
		PropertyKeysCtx:      propKeysCtx,
		// db.stats.refresh() (#2196): the statistics maintenance entry point has
		// existed since #2098 but was reachable only from Go, so a Bolt client could
		// not refresh them at all. The procedure is rate-limited (see
		// procs.statsRefreshMinInterval) because the rebuild is a full scan and the
		// call is reachable by any client; Engine.RefreshStatistics is not, because an
		// embedded caller is already inside the trust boundary.
		//
		// It binds the LOCKED variant, which acquires nothing and scans the present
		// stored state (see [Engine.scanStatsLocked]). The split dates from when query
		// execution ran inside Graph.View, a non-re-entrant read barrier that a nested
		// acquisition would have deadlocked; rmp #2344 removed Graph.View, and neither
		// refresh entry point takes a barrier now.
		RefreshStatistics: func(ctx context.Context) error { return e.RefreshStatisticsLocked(ctx) },
	})
	if pg != nil {
		// Store-backed engine (task 3458): construction reads no graph data.
		// The planner catalogue is loaded from the store's schema definitions
		// (O(definitions)), the statistics are bound to the store's persisted
		// set and loaded on first use, and the counts are the durable count
		// store's; no constraint is re-registered from recovery, no index is
		// backfilled and no count is recomputed.
		e.initPaged(pg)
	}
	if gl := resolveGlobalMaxResultBytesReserved(opts.GlobalMaxResultBytes, pageCacheBytes(g)); gl > 0 {
		e.globalMem = &globalMemBudget{limit: gl}
	}
	e.memPool, e.maxStmtMemory = newStmtMemoryPool(any(g), &opts)
	if e.memPool != nil {
		e.memAdmissionWait = opts.MemoryAdmissionWait
		if e.memAdmissionWait == 0 {
			e.memAdmissionWait = defaultMemoryAdmissionWait
		}
	}
	return e
}

// ResultRowCap reports the effective per-query result-row cap this Engine
// enforces, after [EngineOptions.MaxResultRows] has been resolved by the
// constructor:
//
//   - A positive value is the active cap. A single [Engine.Run] or
//     [Engine.RunInTx] call materialising more than this many rows trips
//     [ErrResultRowsExceeded] during the in-barrier drain, before the surplus
//     rows are ever handed to the caller.
//   - Zero means the cap is disabled (the engine was built with
//     [MaxResultRowsUnlimited]). Such an engine offers no upper bound on the
//     rows a single query materialises, so an embedder exposing it to untrusted
//     callers — for example behind the Bolt server — should bound memory by
//     another means.
//
// The accessor lets an embedder that receives a pre-built Engine observe its
// memory-safety posture without reaching into unexported state; the Bolt server
// uses it to warn when handed an uncapped engine.
func (e *Engine) ResultRowCap() int64 {
	return e.maxResultRows
}

// PageCacheBytes returns the page-cache arena size in bytes of the store the
// engine runs over (the paged engine's one memory budget, D17a), or 0 when
// the engine's graph has no page cache. The Bolt server subtracts it from the
// process memory bound when it derives its default inbound-decode ceiling.
// Safe for concurrent use: the value is fixed when the store is opened.
func (e *Engine) PageCacheBytes() int64 { return pageCacheBytes(e.g) }

// pageCacheBytes returns the page-cache arena of g's storage backend, or 0
// for a graph without one.
func pageCacheBytes(g *lpg.Graph[string, float64]) int64 {
	if g == nil {
		return 0
	}
	if b := g.SharedMemoryBudget(); b != nil {
		return b.PageCacheBytes()
	}
	return 0
}

// Constraints returns a structured snapshot of every schema constraint
// currently registered on the engine, in deterministic order (UNIQUE before
// NOT NULL, then by label, property, name). It is the source a checkpointer
// passes to [store/snapshot.WriteSnapshotFullWithConstraints] (via
// [ConstraintSpecsForSnapshot]) so the constraint set survives a checkpoint
// that truncates the WAL prefix which first declared a constraint (audit gap
// H1, the checkpoint-survival half).
//
// Constraints is safe for concurrent use.
func (e *Engine) Constraints() []ConstraintDef {
	infos := e.constraintReg.Constraints()
	if len(infos) == 0 {
		return nil
	}
	out := make([]ConstraintDef, 0, len(infos))
	for i := range infos {
		kind := ConstraintKindNotNull
		switch infos[i].Kind {
		case exec.ConstraintUnique:
			kind = ConstraintKindUnique
		case exec.ConstraintPropertyType:
			kind = ConstraintKindPropertyType
		}
		out = append(out, ConstraintDef{
			Unique:       infos[i].KindUnique,
			Kind:         kind,
			Label:        infos[i].Label,
			Property:     infos[i].Property,
			Name:         infos[i].Name,
			PropertyType: infos[i].PropertyType,
		})
	}
	return out
}

// ListIndexes returns the names of every secondary index in the engine's
// planner catalogue, in unspecified order: every ONLINE index of the store the
// engine has reconciled, including UNIQUE backing indexes and numeric
// companions. It is safe for concurrent use.
func (e *Engine) ListIndexes() []string {
	return e.idxMgr.ListIndexes()
}

// graphAwareRegistry overlays a small set of graph-bound functions on top of
// a delegate FunctionRegistry. The overlay currently covers startnode and
// endnode: both look up the bound RelationshipValue's StartID / EndID in the
// graph and return a NodeValue carrying labels and properties so that
// downstream property access works.
type graphAwareRegistry struct {
	delegate expr.FunctionRegistry
	// g is a view with NO snapshot, because this registry is built once per
	// ENGINE and outlives every query: there is no one instant it could be
	// bound to. So startNode()/endNode() hydrate against the current value,
	// which is exactly what they did before MVCC. Binding them to the calling
	// query's snapshot would need a per-query registry; it is recorded on
	// rmp #2290 rather than left implicit here.
	g *lpg.ReadView[string, float64]
}

// newGraphAwareRegistry wraps delegate with graph-aware startnode and
// endnode implementations. Other function lookups pass through unchanged.
func newGraphAwareRegistry(delegate expr.FunctionRegistry, g *lpg.ReadView[string, float64]) expr.FunctionRegistry {
	return &graphAwareRegistry{delegate: delegate, g: g}
}

// Resolve implements [expr.FunctionRegistry].
func (r *graphAwareRegistry) Resolve(name string) (expr.BuiltinFn, bool) {
	switch name {
	case "startnode":
		fn := r.g
		return func(args []expr.Value) (expr.Value, error) {
			if len(args) != 1 {
				return nil, fmt.Errorf("funcs: startNode() takes exactly 1 argument(s), got %d", len(args))
			}
			if expr.IsNull(args[0]) {
				return expr.Null, nil
			}
			rv, ok := args[0].(expr.RelationshipValue)
			if !ok {
				return nil, fmt.Errorf("funcs: startNode() argument 0: got %s, want Relationship", args[0].Kind())
			}
			return buildNodeValueFromID(graph.NodeID(rv.StartID), fn), nil
		}, true
	case "endnode":
		fn := r.g
		return func(args []expr.Value) (expr.Value, error) {
			if len(args) != 1 {
				return nil, fmt.Errorf("funcs: endNode() takes exactly 1 argument(s), got %d", len(args))
			}
			if expr.IsNull(args[0]) {
				return expr.Null, nil
			}
			rv, ok := args[0].(expr.RelationshipValue)
			if !ok {
				return nil, fmt.Errorf("funcs: endNode() argument 0: got %s, want Relationship", args[0].Kind())
			}
			return buildNodeValueFromID(graph.NodeID(rv.EndID), fn), nil
		}, true
	}
	return r.delegate.Resolve(name)
}

// ClearPlanCache drops every cached plan and increments the
// cypher.plan_cache.invalidations counter exactly once. It is the
// operator-facing invalidation hook installed on every DDL operator
// (CREATE/DROP INDEX, CREATE/DROP CONSTRAINT) — successful schema
// mutations call it so that subsequent queries re-plan against the
// new index / constraint topology rather than reusing stale plans
// built before the schema changed.
//
// ClearPlanCache is also safe to invoke directly as a user-facing
// manual reset (e.g. from operational tooling after an out-of-band
// index swap on the underlying graph).
//
// ClearPlanCache is idempotent and safe for concurrent use; each call
// emits exactly one invalidations counter increment regardless of the
// cache's prior size.
func (e *Engine) ClearPlanCache() {
	e.cache.clear()
}

// Procs returns the engine's procedure registry so callers can register
// custom procedures alongside the built-in db.* set. The returned
// [*procs.Registry] is the live, owning registry — mutations are
// observed immediately by every subsequent CALL <ns>.<name>() in any
// query parsed by this engine.
//
// Returned registry is non-nil. Safe for concurrent use; see
// [procs.Registry] for the concurrency contract.
func (e *Engine) Procs() *procs.Registry {
	return e.procReg
}

// Run executes query against the engine's graph and returns a streaming
// [Result]. The caller must call [Result.Close] when done.
//
// A wrapped [*parser.ParseError] is returned when the query has a syntax
// error; the error includes line and column information.
//
// Semantic violations detected by the scope analyser (undefined variables,
// variable-type conflicts, scope leaks) are returned as a [*sema.SemanticError]
// before plan execution begins — see [sema.MapToBolt] for the
// ErrorKind→Bolt mapping used. Callers may use [errors.As] to recover the
// typed error and inspect Category / SubType.
//
// checkParamTypesCached validates the supplied params against the per-parameter
// types memoised on entry by [Engine.parseAndAnalyse]: inferred once from the
// plan and the index schema (an int64 index proves an Integer property, a string
// index a String property; absent an index the inference defaults to String),
// and invalidated with the entry by [Engine.ClearPlanCache] on any schema
// change. Using the memoised map avoids repeating the InferParamTypes walk on
// every Run. It is a no-op when params is empty (entry.paramTypes is then nil,
// which CheckParams treats as no inferred constraints — identical behaviour).
func checkParamTypesCached(entry *planCacheEntry, params map[string]expr.Value) error {
	if len(params) == 0 {
		return nil
	}
	// An AUTO-parameter is a literal the engine hoisted out of the query text
	// (see [parser.StripLiterals]), so it must behave like the literal it
	// replaced. This check exists to tell a caller that the value THEY supplied
	// has the wrong type; openCypher says a type-incompatible LITERAL simply
	// compares false and yields zero rows. Applying the check to a hoisted
	// literal would turn `MATCH (n:Person {age: 'thirty'})` from an empty result
	// into an error purely because of an internal rewrite.
	inferred := entry.paramTypes
	for name := range inferred {
		if !parser.IsAutoParam(name) {
			continue
		}
		filtered := make(map[string]expr.Kind, len(inferred))
		for k, v := range inferred {
			if !parser.IsAutoParam(k) {
				filtered[k] = v
			}
		}
		inferred = filtered
		break
	}
	return sema.CheckParams(inferred, params)
}

// checkParamPresence validates that every parameter name referenced by the
// query is present in the caller-supplied params map. refs is the deduplicated
// list collected at parse time ([sema.CollectParamNames]); params may be nil
// (treated as empty). A missing parameter is reported as [*sema.ErrParamMissing]
// rather than silently resolving to NULL (#1431).
func checkParamPresence(refs []string, params map[string]expr.Value) error {
	if len(refs) == 0 {
		return nil
	}
	if params == nil {
		if len(refs) > 0 {
			return &sema.ErrParamMissing{Name: refs[0]}
		}
		return nil
	}
	return sema.CheckParamPresence(refs, params)
}

// ErrInternalPanic wraps a recoverable panic that occurred while planning or
// executing a query on behalf of a single caller. The engine's query
// entrypoints ([Engine.Run], [Engine.RunInTx], [Engine.RunAny],
// [Engine.RunInTxAny]) install a recover boundary so that such a panic — an
// index-out-of-range on a malformed plan, a nil dereference, a future bug — is
// converted into this error and returned to the caller instead of unwinding
// past the engine and crashing the embedding process. Callers may match it
// with [errors.Is].
//
// The returned error deliberately carries only the panic value, never a stack
// trace: the full trace (via [runtime/debug.Stack]) is logged to the default
// [slog] handler so internal details are not leaked to the caller. This is
// defence-in-depth against recoverable panics; a Go fatal runtime error (an
// uncatchable stack overflow) cannot be intercepted here and is instead
// prevented upstream by the parser's length/nesting guards.
var ErrInternalPanic = errors.New("cypher: internal panic")

// recoverQueryPanic is the deferred recover boundary shared by the engine's
// read-only query entrypoints. When a recoverable panic is in flight it logs
// the panic value together with a full stack trace, increments the named
// metric counter, and writes a sanitised typed error (wrapping
// [ErrInternalPanic]) through errp — the caller's named return — so the
// embedder receives an inspectable error rather than a process crash. When no
// panic is in flight it is a no-op, so the happy path is unaffected.
//
// It must be called as `defer recoverQueryPanic(&err, "<entrypoint>", "<metric>")`
// from a function with a named error return. Write entrypoints that hold a WAL
// transaction must roll it back before delegating to [convertQueryPanic]; see
// [Engine.RunInTx].
//
// errp must be a pointer: the deferred recover writes through the caller's
// named return on the caller's stack frame, so this is structurally required,
// not the style choice gocritic's ptrToRefParam assumes.
//
//nolint:gocritic // ptrToRefParam: errp must be the caller's named-return pointer
func recoverQueryPanic(errp *error, entrypoint, counter string) {
	if r := recover(); r != nil {
		convertQueryPanic(r, errp, entrypoint, counter)
	}
}

// convertQueryPanic performs the log+count+convert half of the panic boundary.
// It is split out from [recoverQueryPanic] so that a write entrypoint can call
// recover() itself, roll back its in-flight WAL transaction (releasing the
// store's writer registration so future writes are not deadlocked), and only
// then funnel the recovered value through the same logging, counting, and
// typed-error conversion. The stack trace is logged, never returned, so engine
// internals are not leaked to the caller.
//
// errp must be a pointer: it is the caller's named return, written through on
// the caller's stack frame (gocritic's ptrToRefParam is a false positive here).
//
//nolint:gocritic // ptrToRefParam: errp must be the caller's named-return pointer
func convertQueryPanic(r any, errp *error, entrypoint, counter string) {
	cmetrics.IncCounter(counter, 1)
	slog.Default().Error("cypher: recovered panic during query execution",
		slog.String("entrypoint", entrypoint),
		slog.Any("panic", r),
		slog.String("stack", string(debug.Stack())))
	*errp = fmt.Errorf("%w: %v", ErrInternalPanic, r)
}

// checkContext returns a wrapped context error when ctx is already cancelled or
// its deadline has expired, and nil otherwise. The engine's query entrypoints
// call it once, before any synchronous parse/plan work, so a caller that has
// already given up (a cancelled context, an elapsed deadline, the Bolt
// statement-timeout) is answered promptly instead of paying for an
// expensive-to-parse-but-valid query whose worst case the parser's
// length/nesting guards only bound, not eliminate.
//
// The returned error wraps ctx.Err() with the package "cypher:" prefix, so it
// reads consistently with the engine's other errors while remaining matchable
// via errors.Is(err, context.Canceled) / errors.Is(err, context.DeadlineExceeded).
//
// It is O(1) and allocation-free on the happy path: ctx.Err() on a live context
// is a single atomic/struct read returning nil, and the fmt.Errorf branch is
// taken only when the context is already done.
func checkContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("cypher: %w", err)
	}
	return nil
}

// pinnedView carries a caller-owned read view into the read path.
//
// A nil *pinnedView means "open your own snapshot and release it when the
// statement finishes" — the autocommit contract, one instant per statement. A
// non-nil one means "execute at THIS instant and do not release it", which is
// what gives an explicit read transaction one instant for all of its statements
// (rmp #2307).
//
// The wrapper exists because the snapshot itself cannot carry that distinction:
// [lpg.Graph.BeginRead] legitimately returns nil when versioning is disarmed,
// so a nil *lpg.Snapshot cannot be told apart from "no view supplied".
type pinnedView struct{ snap *lpg.Snapshot }

// Run parses, analyses, plans, and executes query, returning a materialised
// [Result]. The query is built and drained at ONE read instant — a snapshot
// opened here and released when the statement finishes — so it observes a
// consistent, partial-transaction-free view. DDL statements take a dedicated
// fast path. Parameters are bound from params and type-checked against the plan
// before execution.
//
// If ctx is already cancelled or its deadline has elapsed when Run is called,
// it returns promptly — before any parse, plan, or execution work — with an
// error wrapping the context error (matchable via [errors.Is] against
// [context.Canceled] / [context.DeadlineExceeded]).
//
// A recoverable panic raised while planning or executing the query is
// intercepted and returned as an error wrapping [ErrInternalPanic]; it never
// unwinds past this method to crash the embedding process.
//
// # Cross-statement visibility: no read-your-own-writes (rmp #2626)
//
// Run gives each statement snapshot isolation and promises nothing ACROSS
// statements; in particular it does NOT give read-your-own-writes. A statement's
// snapshot is taken at the contiguous commit frontier ([mvcc.Clock.ReadTS]),
// which cannot pass an older commit that is still in flight. A caller that
// committed through [Engine.RunInTx] and then reads through Run can therefore
// miss its own acknowledged commit while an earlier, unrelated commit is still
// in flight — measured at 1 to 4 of every 4,000 reads under 16
// concurrent writers (docs/mvcc-frontier-visibility.md). This DIVERGES from the
// default of PostgreSQL and InnoDB, whose snapshot carries the set of in-flight
// transactions, and of Memgraph, which reads its start timestamp under the
// engine lock: all three show a connection its own commits. A caller that must
// observe its own writes runs its statements through a [Session]
// ([Engine.NewSession]), which waits for the frontier to reach its latest commit
// before taking the next snapshot.
func (e *Engine) Run(ctx context.Context, query string, params map[string]expr.Value) (res *Result, err error) {
	q := beginQuery(queryAPIRun)
	defer func() { q.end(res, err) }()
	return e.runRead(ctx, query, params, nil)
}

// errRunWrite returns the refusal [Engine.Run] gives a writing statement, with
// or without a PROFILE prefix (rmp #2790): one constructor, so the two surfaces
// cannot drift.
func errRunWrite() error {
	return fmt.Errorf("cypher: Run does not execute write or DDL statements; use RunInTx or RunAny instead: %w", ErrWriteInReadOnlyTx)
}

// runRead is the single read-execution path. It is [Engine.Run] with the read
// view made explicit: at is nil for an autocommit statement, which opens and
// releases its own snapshot, and non-nil for a statement of an explicit read
// transaction, which executes at the transaction's instant and leaves releasing
// it to [ExplicitTx.Commit] / [ExplicitTx.Rollback].
func (e *Engine) runRead(ctx context.Context, query string, params map[string]expr.Value, at *pinnedView) (res *Result, err error) {
	return e.runReadMode(ctx, query, params, at, false)
}

// runReadMode is [Engine.runRead] with the result's lifetime made explicit:
// streamed asks for a Result that reads as it is iterated, holding the
// statement's snapshot until it is exhausted or closed ([Engine.RunStreamed]).
// It is honoured only for an autocommit statement that builds a plan, and only
// while the deferred-result quota has room; otherwise the statement is
// materialised exactly as runRead does.
func (e *Engine) runReadMode(ctx context.Context, query string, params map[string]expr.Value, at *pinnedView, streamed bool) (res *Result, err error) {
	defer cmetrics.Time("cypher.Run").Stop()
	defer func() {
		if err != nil {
			cmetrics.IncCounter("cypher.Run.errors", 1)
		}
	}()
	// Registered last so it runs first on unwind: a recovered panic sets err
	// before the cypher.Run.errors counter defer above observes it.
	defer recoverQueryPanic(&err, "cypher.Run", "cypher.Run.panics")
	// ── 0. Honour an already-cancelled/expired context before any synchronous
	// parse or plan work. Placed after the metrics/recover defers so a
	// cancellation is still timed and counted (cypher.Run.errors) consistently,
	// but before parseAndAnalyse so a caller that has already given up never
	// pays for the parse. O(1) and allocation-free on the happy path. ─────────
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := e.failStopped(); err != nil {
		return nil, err
	}
	// ── 1. DDL fast-path ─────────────────────────────────────────────────────
	if ir.IsDDL(query) {
		return e.runDDL(ctx, query, params)
	}

	// ── 1. Parse, analyse, and retrieve from plan cache ──────────────────────
	entry, autoParams, err := e.parseAndAnalyseContext(ctx, query)
	params = mergeAutoParams(params, autoParams)
	if err != nil {
		return nil, err
	}

	// ── 1a. Sema fast-path: skip planning when scope violations were found ───
	if entry.semaErr != nil {
		return nil, entry.semaErr
	}
	if entry.hintErr != nil {
		return nil, entry.hintErr
	}
	// CALL { … } IN TRANSACTIONS commits batches of its own, which only an
	// autocommit statement may do (rmp #3201). Refused before any snapshot or
	// build, with or without a plan prefix.
	if entry.inTx != nil {
		return nil, ErrInTransactionsNotAutocommit
	}

	// ── 1a-1. EXPLAIN / PROFILE prefix (rmp #2721) ───────────────────────────
	// Diverted HERE, before the write rejection below and before any build: an
	// EXPLAIN must execute nothing, and a prefixed WRITING statement must reach
	// the plan path rather than be refused as a write Run cannot execute — it is
	// not going to execute it either. See cypher/plan_prefix.go.
	if entry.planMode != parser.PlanModeNone {
		return e.runPlanPrefixed(ctx, entry, params, at)
	}
	plan := entry.plan

	// ── 1a-2. Reject a write/DDL query up front, with a clear, actionable
	// error. Run has no writer lock, no visibility barrier, and no WAL
	// transaction to record into (buildPlanWithMutatorFull, which wires the
	// write-capable operator builder, is only invoked by RunInTx), so
	// without this check a write clause reached the physical builder and
	// failed several calls deeper with an opaque "unsupported IR node"
	// error that named an internal type and gave the caller no indication
	// that Run itself was the wrong entry point. Checked structurally
	// (ir.ContainsWrite on the already-built plan) rather than by
	// re-scanning the query text, since the plan is already available and
	// authoritative.
	//
	// Read from the entry's memo rather than walked here (rmp #2693): the walk
	// allocates one slice per plan node through ir.LogicalPlan.Children, and the
	// answer is a pure function of a plan the cache holds immutable. See
	// [planCacheEntry.containsWrite].
	if entry.containsWrite {
		return nil, errRunWrite()
	}

	// ── 1b. Parameter presence + type check ─────────────────────────────────
	if err := checkParamPresence(entry.paramRefs, params); err != nil {
		return nil, err
	}
	if err := checkParamTypesCached(entry, params); err != nil {
		return nil, err
	}

	// ── 2+3. Build the physical operator tree AND execute it AT ONE MVCC INSTANT ──
	// The physical build snapshots derived structures (the forward CSR in
	// buildEdgeTypeFilter, the per-edge label/instance lookups). They cannot be torn
	// by a concurrent writer because every one of them resolves against the read view
	// opened below — one start timestamp for the whole query, registered with the
	// reclamation horizon so nothing it can still reach is freed while it runs. That
	// is what gives the read a consistent, partial-transaction-free view.
	//
	// (This described a VISIBILITY BARRIER until rmp #2314 corrected it: "Running it
	// inside Graph.View (visMu.RLock) means a concurrent writer ... cannot tear those
	// snapshots mid-build. Draining the whole query inside the same barrier also gives
	// the read a consistent view". Sprint 334 removed the barrier from the read path —
	// a read takes no visMu at all — so a reader who believed that sentence would look
	// for exclusion that is not there and would misjudge what makes the build sound.
	// The guarantee is unchanged; its mechanism is the instant, not the lock.)
	//
	// Nothing here may call g.ApplyAtomically: it takes the graph's schema barrier
	// (visGate, an mvcc.Gate) exclusively, and the barrier's re-entrancy guard panics
	// on a nested acquisition in a debug or race build. A read itself takes no
	// barrier: lpg.Graph.View, its former read side, was removed by rmp #2344.
	var (
		r        *Result
		buildErr error
	)
	// Freeze a per-query "now" so all temporal constructors (date(), time(),
	// localtime(), datetime(), localdatetime()) observe the same instant within
	// this statement — openCypher requirement. The registry wrapper captures
	// the frozen time and overrides only the zero-argument forms of those five
	// functions; all other functions and all non-zero-argument calls are
	// delegated unchanged. Using a per-query registry avoids touching the
	// process-global statementNow in funcs, so concurrent Engine.Run calls
	// never race on it.
	queryReg := newNowAwareRegistry(e.reg, time.Now())
	// ── 1c. Open the read view (rmp #2289, MVCC P4b) ─────────────────────────
	// One start timestamp for the whole query, registered with the reclamation
	// horizon so no version this read can still reach is freed while it runs.
	// EndRead runs from a deferred closure so it also fires on the error and
	// panic paths — a snapshot that is never released holds the watermark for
	// the life of the process.
	//
	// THE VISIBILITY BARRIER IS GONE FROM THE READ PATH (rmp #2274, #2290).
	//
	// It was what made a read safe, and it was also what made a read STARVE.
	// Engine.Run held it across build and drain, a write took it exclusively,
	// and Go's sync.RWMutex prefers a waiting writer — so once a writer queued
	// behind a long analytical read, every short reader arriving after it
	// parked until that read finished. Measured at head: a 95-second read plus
	// a writer at 10/s collapsed short-read throughput 50.2× at one reader and
	// 59.0× at eight, with a worst-case latency of 1m36s on a 4.5 µs point
	// query. Neither ingredient alone cost anything.
	//
	// What replaces it is the whole MVCC programme, and every part is load-
	// bearing: the versioned stores give the read the right CONTENT of each
	// object (P1–P3c), the snapshot gives it ONE instant to read them at (P4b),
	// versioned node existence and deferred index removal give it the right
	// CANDIDATE SET (P4c), and the horizon keeps reclamation from freeing what
	// it can still reach.
	//
	// WRITES STILL TAKE THE BARRIER EXCLUSIVELY. Moving the fsync out from
	// under it, so several committers can be in flight at once, is P5 (#2193).
	// Neither incumbent takes a global exclusive latch for an ordinary write —
	// Memgraph takes `main_lock_` SHARED and reserves UNIQUE for global
	// operations such as index creation — but a writer blocking writers is not
	// what starved anybody.
	//
	// AN EXPLICIT READ TRANSACTION SUPPLIES ITS OWN (rmp #2307). When at is
	// non-nil the statement executes at the transaction's instant instead of
	// opening a fresh one, which is what turns read-committed-across-statements
	// into snapshot isolation for the whole transaction. The horizon slot is
	// then owned by the handle, so it is NOT released here — releasing a
	// snapshot the caller still holds would let reclamation free versions the
	// next statement of that transaction can still reach.
	//
	// The statement's own snapshot is REVOCABLE (rmp #3141): every row is
	// materialised below while the snapshot is held, and the snapshot is validated
	// after the drain, so a statement whose snapshot the retention budget revoked
	// returns ErrSnapshotTooOld and never a row read after its versions were freed.
	// A streamed statement hands its snapshot, operator tree and quota unit to
	// the Result it returns (docs/design-statement-lifecycle.md Part A).
	//
	// Memory admission (rmp #3378) precedes the snapshot: a statement that waits
	// for the pool must not hold a horizon slot meanwhile. The account is
	// returned when this call returns, or, for a streamed Result, when it closes.
	ctx, memSt, err := e.beginStmtMemory(ctx, entry)
	if err != nil {
		return nil, err
	}
	if streamed && at == nil && e.acquireDeferred() {
		return e.runReadStreamed(ctx, entry, plan, params, queryReg, memSt)
	}
	defer endStmtMemory(entry, memSt)
	// The snapshot is held by the statement's lifecycle ([stmtLife]), which
	// releases it exactly once when this call returns, and only when the
	// statement opened it.
	life := stmtLife{g: e.g}
	if at != nil {
		life.borrow(at.snap)
	} else {
		life.own(e.g.BeginReadRevocable())
	}
	defer life.release()
	snap := life.snap
	// NO SWEEP HERE (rmp #2308). This used to call lpg.Graph.ReclaimIdle, which
	// swept the version chains inline on the query's own goroutine — once per
	// query, but still on the read path, and still O(objects carrying history).
	// Reclamation is now the background vacuum's, and the trigger that used to
	// live here lives at the end of the read view instead: lpg.Graph.EndRead
	// wakes the vacuum when a departing reader lets the watermark advance. Same
	// throttle, same convergence, none of it on the query.
	func() {
		var hintNotes []Notification
		op, cols, err := e.buildReadPhysicalNotes(ctx, entry, plan, params, queryReg, nil, snap, nil, &hintNotes, nil, false, &life)
		if err != nil {
			buildErr = err
			return
		}
		rs := exec.Run(ctx, op, cols)
		r = newResultWithLimit(rs, cols, e.maxResultRows, e.maxResultBytes)
		r.globalMem = e.globalMem
		r.mem.Bind(memSt)
		r.notifications = withHintNotes(entry.notifications, hintNotes)
		r.materialize()
		learnResultSize(entry, r)
	}()
	if buildErr != nil {
		return nil, fmt.Errorf("cypher: build plan: %w", buildErr)
	}
	// Validated AFTER the drain: a nil result proves every row was read before any
	// version this snapshot needed could be freed (rmp #3141).
	if serr := life.check(); serr != nil {
		_ = r.Close() // releases the engine-wide memory charge; the rows are discarded
		cmetrics.IncCounter("cypher.snapshotTooOld", 1)
		return nil, fmt.Errorf("cypher: %w", serr)
	}
	return r, nil
}

// buildReadPhysical assembles the PHYSICAL operator tree for a read plan, with
// every optimisation gate resolved exactly as the execution path resolves it:
// hash-join substitution and its order-safety companion, range seeks, the
// min-label scan, the disjoint-component reorder, the single-edge anchor swap,
// the parallel tier, and the result-memory budget.
//
// It is the SINGLE build path for reads. [Engine.Run] calls it to execute, and
// the plan-rendering surfaces ([Engine.ExplainPhysical], [Engine.Profile]) call
// it to render, so a rendered plan cannot diverge from the plan that runs. That
// divergence was a real defect in both directions (rmp #2222): the old
// IR-based rendering reported NodeByIndexSeek where a label scan ran, and
// printed CartesianProduct for a query the runtime counter proves executes as a
// HashJoin — O(n·m) shown where O(n+m) runs. Deriving both from one builder is
// what makes that class of defect unrepresentable, so DO NOT reintroduce a
// second gate-resolution site for rendering.
//
// The caller must already have pinned a snapshot ([lpg.Graph.BeginRead] plus
// [lpg.Graph.ReadAt]): every read the operator tree binds resolves at its start
// timestamp. The cost gates do NOT all read at that instant: label counts resolve
// at the snapshot, but the node total (LiveOrderStored) and the count-store cells
// are read from the present, each cell by one atomic load. A skewed gate input
// can only choose between plans with identical results. (This used to say "must
// already hold the graph's read barrier"; rmp #2344 removed lpg.Graph.View and a
// read takes no barrier at all.)
//
// prof is nil for an ordinary execution and non-nil only for [Engine.Profile];
// it is threaded onto the build options so the single wrapping point in
// [buildOperator] instruments every node. Passing nil is what makes profiling
// free when it is off.
//
// estimates is nil for an ordinary execution and non-nil only for a build whose
// plan will be RENDERED — the two EXPLAIN paths and the PROFILE one. It is threaded
// onto the same build options and filled at the same single point, so the caller
// gets back, in the sink it supplied, the planner's cardinality estimate for every
// operator a logical node claimed (rmp #2765) and the (label, property) statistic
// each estimate was read from where there is one (rmp #2767). Passing nil is what
// keeps the estimate providers off the query path entirely.
func (e *Engine) buildReadPhysical(
	ctx context.Context,
	entry *planCacheEntry,
	plan ir.LogicalPlan,
	params map[string]expr.Value,
	queryReg expr.FunctionRegistry,
	prof *exec.Profiler,
	snap *lpg.Snapshot,
	estimates *planEstimateSink,
) (exec.Operator, []string, error) {
	return e.buildReadPhysicalNotes(ctx, entry, plan, params, queryReg, prof, snap, estimates, nil, nil, false, nil)
}

// buildReadPhysicalNotes is [Engine.buildReadPhysical] that also reports, into
// notes when it is non-nil, the notifications of the statement's unfulfilled
// USING hints (rmp #2165). Under EngineOptions.HintsError an unfulfilled hint
// fails the build instead.
//
// inTx is nil except for the two read builds of a `CALL { … } IN TRANSACTIONS`
// statement (rmp #3201). With inTx.outerPhase set, plan is the subtree that
// drives the batches: it is built without a result root, and its row layout and
// scope facts are recorded on inTx for the batch builds. Otherwise plan is the
// whole statement, built after the last batch, and its IN TRANSACTIONS node
// emits the batches' rows. Neither build uses the entry's memos, which are
// keyed to whole-plan builds, and both share the statement's one hint state.
//
// life, when non-nil, is the statement's lifecycle: it receives the paged read
// seam of the view every read of the build goes through (nil on the in-memory
// engine, task 3458) and checks it for the read failures the materialisers
// record on it ([stmtLife.check]).
func (e *Engine) buildReadPhysicalNotes(
	ctx context.Context,
	entry *planCacheEntry,
	plan ir.LogicalPlan,
	params map[string]expr.Value,
	queryReg expr.FunctionRegistry,
	prof *exec.Profiler,
	snap *lpg.Snapshot,
	estimates *planEstimateSink,
	notes *[]Notification,
	inTx *inTxBuild,
	streamed bool,
	life *stmtLife,
) (exec.Operator, []string, error) {
	// EVERY read this build binds goes through rv, so the whole query observes
	// ONE instant (rmp #2289). A nil snapshot yields a view of the current
	// value, which is what the rendering paths pass and what a writer needs.
	rv := e.g.ReadAt(snap)
	if life != nil {
		life.pv = pagedOf(rv)
	}
	queryReg = pagedStatementRegistry(queryReg, rv)
	// ONE heap object for the per-execution build objects (rmp #2693): the
	// walker, the label resolver and the build options, which have exactly the
	// same lifetime and are mutually reachable. The subquery evaluator (EXISTS { … }
	// / COUNT { … } inside Filter/Project closures, task-396) and the pattern
	// evaluator (WHERE (a)-[:T]->(b) predicates and pattern comprehensions,
	// task-961, carrying the Engine's per-query element budget, #1294, #1298) are
	// built on first use, so a statement that holds neither does not pay for them
	// (rmp #3100). See [readBuildScaffold] for why that is safe and why it is not
	// pooled.
	var sc readBuildScaffold
	walker, labelSrc, bopts := (&sc).init(ctx, e, rv, queryReg)
	// Hand the evaluators this query's parameters, so an inner plan is compiled
	// in a scope that can resolve them and an inline property map can match a
	// hoisted string literal (rmp #2507). The evaluators themselves are built on
	// first use (rmp #3100); see [readBuildScaffold.evaluators], which also sets
	// their adjacency-count gating (#2232 / #2235, rmp #2647).
	sc.bind(params)
	bopts.profiler = prof
	if estimates != nil {
		// The collector, with the LIVE resolver built exactly as
		// [Engine.explainInputsFor] builds the one the logical walk reads, so the
		// estimate a physical operator carries is the same number the logical table
		// prints for the node it came from. Two allocations on a rendering build; none
		// at all on the query path, which passes no sink.
		// On the paged engine the build's own view is that resolver: the store has
		// no view of the present ([Engine.liveEstimateView]), and its durable
		// counters are exact at the snapshot, so the reason the in-memory engine
		// reads live (an exact count that declines under MVCC history) does not
		// arise there (D575).
		estView := rv
		bopts.estimates = &planEstimateCollector{
			into: estimates,
			src:  &lpgLabelResolver{g: estView, eng: e, ctx: ctx},
		}
	}
	// Point the build at this plan's cross-execution analysis memo (rmp #2383).
	// entry is nil on no read path today, but the guard keeps the coupling
	// one-directional: a future caller without an entry loses the memo, not the
	// build.
	if entry != nil && inTx == nil {
		bopts.scalarUseMemo = &entry.scalarUse
		bopts.countVarMemo = &entry.countVarRewrite
		bopts.accessMemo = &entry.accessPaths
		bopts.minLabelMemo = &entry.minLabelResiduals
	}
	// Hash-join optimisation gating (#1506): the Engine flag alone. There is no
	// order-safety companion — the substitution emits the nested loop's row
	// SEQUENCE, not merely its multiset, so no operator above the join can observe
	// a difference. The whole-query IR scan that used to qualify this was retired
	// in rmp #2234 once that was proved; see [hashJoinBuildOnLeft] for the argument
	// and TestHashJoinOrder_SequenceMatchesNestedLoop for its empirical half.
	bopts.hashJoinEnabled = e.hashJoinEnabled
	// The index nested-loop join is the same optimisation under a different cost
	// regime, so it rides the same Engine flag rather than adding a second knob a
	// caller could set inconsistently. The test-only suppression exists so the
	// differential suite can obtain the HASH-JOIN answer for a shape the cost gate
	// awards to the seek — the two plans are exclusive, so there is no other way to
	// see both for one query.
	bopts.indexNestedLoopEnabled = e.hashJoinEnabled && !e.disableIndexNestedLoopForTest
	bopts.forceColumnarChainDecline = e.forceColumnarChainDeclineForTest
	bopts.rangeSeekEnabled = e.rangeSeekEnabled
	bopts.prefixSeekEnabled = e.prefixSeekEnabled
	// Equality / key-set seek gating (rmp #2814). This build path is the READ path,
	// so bopts.pendingIdx is deliberately left nil: a read-only statement enqueues
	// no index change, and the transaction it reads through — if any — cannot have
	// an unflushed delta of its own. A statement inside an OPEN write transaction
	// does not come through here; it comes through [Engine.execUnderBarrier].
	bopts.indexSeekEnabled = e.indexSeekEnabled
	// Relationship index access paths (rmp #2166) are built on this read path
	// only; see rel_index_plan.go.
	bopts.relIndexSeekEnabled = e.relIndexSeekEnabled
	// The snapshot proof every property-index access path asks for (rmp #2937),
	// resolved from the ONE view this whole build reads through.
	bopts.idxSnap = indexSeekSnapshotOf(rv, e.trustIndexSnapshotForTest)
	// Min-label scan gating (#2077): enable the smallest-cardinality
	// multi-label anchor substitution when the Engine permits it. The
	// substitution is result-identical (a label conjunction is commutative)
	// and never scans more rows than the Labels[0] plan, so it needs no
	// order-safety companion.
	bopts.minLabelScanEnabled = e.minLabelScanEnabled
	bopts.countMinLabelScanForTest = e.countMemoHitsForTest
	// Bound-destination seek (#2149): negative polarity, so leaving this unset on
	// any other build path enables the seek.
	bopts.expandIntoSeekDisabled = !e.expandIntoSeekEnabled
	// Far-endpoint label push (#2629): positive polarity, so it is confined to the
	// read path. The push is result- and order-identical, so it needs no
	// order-safety companion.
	bopts.expandLabelPushEnabled = e.expandLabelPushEnabled
	// Fused cyclic expand (#2157): positive polarity, off unless opted into.
	bopts.cyclicIntersectEnabled = e.cyclicIntersectEnabled
	// Set-at-a-time multi-label conjunction (#2133): strictly dominates the
	// min-label re-anchor when its exact gate admits, and falls through to it when
	// it vetoes, so enabling both is the intended configuration.
	bopts.bitmapIntersectEnabled = e.bitmapIntersectEnabled
	// Disjoint-component reorder gating (#2091): when the Engine permits it and
	// the plan has memoised order-safe candidates, apply the live cardinality
	// gate. The inputs do NOT come from one instant, and no barrier makes them:
	// every label count resolves at this query's snapshot through labelSrc (exact,
	// or an upper bound when the label's history backlog is large), while the node
	// total for AllNodesScan components is LiveOrderStored, the present stored
	// count. A skewed input can only pick the other of two plans whose results are
	// identical, so it costs performance, never correctness.
	//
	// params is passed because a FILTERED component's row estimate depends on the
	// bound operand (rmp #2766): `(a:A {x: $p})` and `(a:A {x: 1})` are the same
	// memoised candidate but not the same selectivity. The structural candidate
	// set stays parameter-independent and memoised; only this per-query gate reads
	// a value, so a swap decided for one binding is never reused for another. The swap
	// changes only emission order and internal column layout, never the
	// multiset; SuppressReorder (baked into the candidate set) guarantees no
	// downstream operator observes the change.
	if e.joinReorderEnabled && len(entry.reorderCandidates) > 0 {
		swaps, err := computeReorderSwaps(ctx, entry.reorderCandidates, labelSrc, params, liveNodeTotal(ctx, rv))
		if err != nil {
			return nil, nil, err
		}
		bopts.reorderSwap = swaps
	}
	bopts.seekHint = entry.pushedSeekHints
	// Single-edge anchor-swap gating (#2090): when the Engine permits it and
	// the plan has memoised order-safe single-edge sites, apply the live
	// count-store cost gate. Its inputs do NOT come from one instant, and no
	// barrier makes them: N(label) resolves at this query's snapshot through
	// labelSrc, while every D(label,relType,dir) cell and its dirty flag are read
	// from the PRESENT count store, each cell by one atomic load, with writers
	// committing concurrently (graph/index/count). A skewed input can only choose
	// between two plans with identical results, so it costs performance, never
	// correctness. The swap re-roots the pattern
	// onto its other endpoint (OUT-ward only) with an identical multiset;
	// SuppressReorder (baked into the candidate set) guarantees no downstream
	// operator observes the emission-order change.
	if e.anchorSwapEnabled && len(entry.anchorSwapCandidates) > 0 {
		bopts.anchorSwap = computeAnchorSwaps(entry.anchorSwapCandidates, labelSrc)
	}
	if e.vlePruneEnabled {
		bopts.pruneVLE = entry.pruneVLE
	}
	// Parallel-count gating (#1672): the parallel count reduce replaces the
	// serial EagerAggregation pipeline only when the Engine permits it AND the
	// live node count exceeds the threshold (checked at the build site against
	// the live graph). Both must hold; otherwise the planner builds the serial
	// pipeline.
	bopts.parallelScanEnabled = e.parallelScanEnabled
	bopts.parallelScanThreshold = e.parallelScanThreshold
	bopts.parallelGov = e.parallelGov
	// The labelled-count differential test's serial control arm (rmp #2654). False
	// on every Engine a caller can construct; see
	// [buildOpts.labelCountPushdownDisabled].
	bopts.labelCountPushdownDisabled = e.labelCountPushdownDisabled
	// Thread the same result-memory budget the Result drain enforces so the
	// morsel-parallel scan leaf bounds peak memory instead of materialising
	// the whole result set (#1830).
	bopts.maxResultRows = e.maxResultRows
	bopts.maxResultBytes = e.maxResultBytes
	bopts.memStmt = memtrack.FromContext(ctx)
	// Row-layout memo (rmp #3097): only on an ordinary execution — not a
	// rendering or profiled build — and only when no swap gate fired, so the
	// executions sharing the memo share their layouts. Content equality inside
	// the memo keeps it exact regardless (see [layoutMemo]).
	if entry != nil && inTx == nil && prof == nil && estimates == nil && len(bopts.reorderSwap) == 0 && len(bopts.anchorSwap) == 0 {
		bopts.layoutMemo = &entry.layouts
		bopts.bindPlanHint = int(entry.layouts.bindPlanHint.Load())
	}
	bopts.relTypeIndexDisabled = e.disableRelTypeIndexForTest
	bopts.lazyNodeListsDisabled = e.disableLazyNodeListsForTest
	bopts.boundExprDisabled = e.disableBoundExprForTest
	// Unread relationship columns (rmp #3334): only for a build of the cached
	// plan itself that no rewrite re-shapes — a USING hint, a reorder or an
	// anchor swap builds hops the cached plan does not contain.
	if entry != nil && inTx == nil && plan == entry.plan && len(entry.hints) == 0 &&
		len(entry.hintJoins) == 0 && len(bopts.reorderSwap) == 0 && len(bopts.anchorSwap) == 0 {
		bopts.unreadRelMemo, bopts.unreadRelRoot = &entry.unreadRels, entry.plan
		bopts.idListMemo, bopts.idListRoot = &entry.idLists, entry.plan
	}
	bopts.streamed = streamed
	switch {
	case inTx != nil:
		bopts.inTx, bopts.hints = inTx, inTx.hints
	case entry != nil:
		bopts.hints = newHintState(entry.hints, entry.hintJoins)
	}
	if inTx != nil && inTx.outerPhase {
		op, err := buildInTxOuter(plan, walker, labelSrc, queryReg, params, e.idxMgr, e.procReg, bopts)
		return op, nil, err
	}
	op, cols, err := buildPlanEngine(plan, walker, labelSrc, queryReg, params, e.idxMgr, e.procReg, bopts)
	if err == nil {
		bopts.layoutMemo.noteBindPlans(bopts.bindPlansMade)
	}
	if err == nil && bopts.hints != nil {
		hn, herr := bopts.hints.outcome(e.hintsError)
		if herr != nil {
			_ = op.Close()
			return nil, nil, herr
		}
		if notes != nil {
			*notes = hn
		}
	}
	if err == nil && estimates != nil {
		// A rendering build reads exact statistics populations through the
		// collector's resolver, which DEMOTES an estimate rather than fail when the
		// statement is cancelled mid-correction ([resolveLabelPopulation]). Such a
		// rendering must not be returned as if it were complete (rmp #3010).
		if cerr := ctx.Err(); cerr != nil {
			_ = op.Close()
			return nil, nil, cerr
		}
	}
	return op, cols, err
}

// Explain returns a textual representation of the plan that executes query with
// the given params. No rows are produced and the graph is not modified.
//
// For a READING statement the rendering is the PHYSICAL plan: the operator tree
// the builder actually produced, walked node by node, with each node named after
// its concrete operator type. Hash-join substitution, columnar and parallel tier
// engagement and the chosen access path are therefore visible, and cannot
// disagree with what runs — a HashJoin is named HashJoin because it IS one.
//
// Before rmp #2222 this rendered the logical IR instead, and was wrong in BOTH
// directions: it reported NodeByIndexSeek where a label scan ran, and printed
// CartesianProduct for
//
//	MATCH (a:P), (b:P) WHERE a.age = b.age RETURN count(*)
//
// which the runtime counter proves executes as a HashJoin — showing a reader
// O(n·m) where O(n+m) runs.
//
// For a WRITING statement it renders the logical plan and says so on the first
// line. A write's physical tree cannot be built without a live mutator (the
// operators bind to an open transaction), so there is nothing faithful to walk
// outside one; the honest label is preferable to silently returning a different
// kind of plan. Use [Engine.Profile] on a read to inspect a physical tree with
// measurements.
//
// Explain is [Engine.ExplainCtx] with [context.Background]: it cannot be
// cancelled and has no deadline. Use ExplainCtx to bound it.
func (e *Engine) Explain(query string, params map[string]expr.Value) (string, error) {
	return e.ExplainCtx(context.Background(), query, params)
}

// ExplainCtx is [Engine.Explain] bounded by ctx (rmp #3380): it renders the same
// plan, and stops planning when ctx is cancelled or its deadline passes.
//
// ctx is checked before any work, is passed to the parser on a plan-cache miss
// and to the physical-plan build (whose label resolution observes it), and is
// checked again once the plan is built, so a context done at any point before
// ExplainCtx returns its rendering yields an error that matches ctx.Err() under
// [errors.Is] and no plan. A plan-cache hit skips the parse, so on a hit the
// checks before and after the build are where cancellation is observed.
//
// ExplainCtx is safe for concurrent use by multiple goroutines, on the same
// terms as [Engine.Run]: it takes no lock on the graph, reads one snapshot, and
// neither produces rows nor modifies the graph.
func (e *Engine) ExplainCtx(ctx context.Context, query string, params map[string]expr.Value) (s string, err error) {
	defer recoverQueryPanic(&err, "cypher.Explain", "cypher.Explain.panics")
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if ir.IsDDL(query) {
		return "(DDL — no query plan)", nil
	}
	entry, autoParams, err := e.parseAndAnalyseContext(ctx, query)
	params = mergeAutoParams(params, autoParams)
	if err != nil {
		return "", err
	}
	if !queryHasWritingClause(query) {
		return e.explainPhysical(ctx, entry, params)
	}
	plan := e.explainLogical(entry, params)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return "(logical plan — a writing statement has no physical tree outside a transaction)\n" + plan, nil
}

// explainPhysical builds the physical operator tree exactly as the read path
// builds it ([Engine.buildReadPhysical]) and renders it.
//
// The tree is thrown away without Init or Close: no operator has acquired
// anything at construction time, and Init — which is what starts goroutines and
// allocates working buffers — is never called, so there is nothing to release.
//
// ctx bounds the build; a ctx done by the end of the build fails the call with
// ctx.Err() rather than rendering a plan built under a cancelled context.
func (e *Engine) explainPhysical(ctx context.Context, entry *planCacheEntry, params map[string]expr.Value) (string, error) {
	queryReg := newNowAwareRegistry(e.reg, time.Now())
	// A SNAPSHOT, not the barrier (rmp #2304). EXPLAIN reads the same label
	// cardinalities and index metadata Run reads to choose a plan, so it should
	// read them the way Run does — and Run has taken no lock since rmp #2290.
	// (This path once went through Graph.View, which rmp #2304 had made stop every
	// writer for the duration of a diagnostic; rmp #2344 removed Graph.View.)
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	// The estimates the planner derived, collected during the build and rendered
	// beside the operators they were derived for. EXPLAIN measures nothing, so they
	// are the only figures this rendering has (rmp #2765).
	est := planEstimatesFor(entry.plan)
	op, _, err := e.buildReadPhysical(ctx, entry, entry.plan, params, queryReg, nil, snap, est)
	if err != nil {
		return "", fmt.Errorf("cypher: build plan: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	tree := exec.PlanTreeWithEstimates(op, est.est)
	return exec.RenderPlanNode(&tree), nil
}

// Profile executes query with the given params and returns the PHYSICAL plan
// annotated with each operator's emitted row count and the wall-clock time
// attributed to it — GoGraph's equivalent of the PROFILE both incumbents expose
// (Neo4j adds db-hits, Memgraph relative time).
//
// The query really runs: rows are produced and discarded. A WRITING statement
// therefore really writes (rmp #2790): it executes exactly as [Engine.RunInTx]
// executes it — one transaction, committed on success and rolled back on error,
// its writes applied exactly once and its write counters unchanged — with the
// measuring wrapper installed by the write builder, so the tree covers the write
// operators too. The Cypher `PROFILE` prefix follows the same rule on
// [Engine.RunInTx] and [ExplicitTx.Exec]; on [Engine.Run], which never writes, a
// writing PROFILE is refused exactly as the unprefixed statement is.
//
// Times are INCLUSIVE of an operator's children, because a pipelined operator's
// Next pulls from them. Subtract a node's children to obtain its exclusive cost —
// the same arithmetic a reader of Neo4j's PROFILE performs.
//
// A `dbhits=?` in the rendered line is not a zero and not an error: it means
// nothing counted that operator's storage accesses. Rows and time are measured
// for every operator; db-hits are measured, derived, or absent, and the "?" is
// how the absence is said. [exec.PlanNode.DbHitsKnown] carries the state and
// names which operators fall in which class.
//
// Profiling is off unless this method is called: the instrumentation is a wrapper
// installed by the builder, so an ordinary [Engine.Run] executes code identical to
// a build in which profiling does not exist (rmp #2222 AC 3).
func (e *Engine) Profile(ctx context.Context, query string, params map[string]expr.Value) (s string, err error) {
	defer recoverQueryPanic(&err, "cypher.Profile", "cypher.Profile.panics")
	tree, err := e.profilePlanTree(ctx, query, params)
	if err != nil {
		return "", err
	}
	return exec.RenderPlanNode(&tree), nil
}

// profilePlanTree executes query with profiling installed and returns the
// captured physical plan tree with its per-operator measurements.
//
// It is the whole of PROFILE except the rendering, shared by [Engine.Profile]
// (indented tree) and [Engine.ProfileTable] (columnar table) so the two describe
// the same run of the same plan rather than two independent executions. It
// installs no panic recovery of its own: both callers install theirs before
// calling in.
func (e *Engine) profilePlanTree(ctx context.Context, query string, params map[string]expr.Value) (exec.PlanNode, error) {
	if ir.IsDDL(query) {
		return exec.PlanNode{}, fmt.Errorf("cypher: Profile: DDL has no query plan")
	}
	// A writing statement is profiled on the transactional write path, by the
	// classifier [Engine.RunAny] uses to route the same statement (rmp #2790).
	if queryHasWritingClause(query) {
		return e.profileWritePlanTree(ctx, query, params)
	}
	entry, autoParams, err := e.parseAndAnalyseContext(ctx, query)
	params = mergeAutoParams(params, autoParams)
	if err != nil {
		return exec.PlanNode{}, err
	}
	if entry.semaErr != nil {
		return exec.PlanNode{}, entry.semaErr
	}
	if entry.hintErr != nil {
		return exec.PlanNode{}, entry.hintErr
	}
	if err := checkParamPresence(entry.paramRefs, params); err != nil {
		return exec.PlanNode{}, err
	}

	r, tree, err := e.profileMaterialised(ctx, entry, params, nil)
	if err != nil {
		return exec.PlanNode{}, err
	}
	for r.Next() {
		// Drain: the measurements are the product, the rows are not. The rows are
		// already materialised at this point, so this walks a buffer and touches no
		// operator — which is why capturing the tree before it (inside
		// profileMaterialised) reports the same measurements the capture after it
		// used to.
	}
	drainErr := r.Err()
	if cerr := r.Close(); cerr != nil && drainErr == nil {
		drainErr = cerr
	}
	if drainErr != nil {
		return exec.PlanNode{}, drainErr
	}
	return tree, nil
}

// profileWritePlanTree is [Engine.profilePlanTree] for a writing statement (rmp
// #2790). It executes query on the [Engine.RunInTx] path with a profiler in the
// write builder, drains and closes the Result — which is where an error the
// statement raised surfaces, after the transaction was rolled back — and returns
// the measured tree captured before the commit.
func (e *Engine) profileWritePlanTree(ctx context.Context, query string, params map[string]expr.Value) (exec.PlanNode, error) {
	r, err := e.runInTxSessionProfiled(ctx, nil, query, params, true)
	if err != nil {
		return exec.PlanNode{}, err
	}
	node := r.Profile()
	for r.Next() {
		// Drain: the measurements are the product, the rows are not.
	}
	drainErr := r.Err()
	if cerr := r.Close(); cerr != nil && drainErr == nil {
		drainErr = cerr
	}
	if drainErr != nil {
		return exec.PlanNode{}, drainErr
	}
	if node == nil {
		// Reached only for a statement the transactional path diverted rather than
		// executed, such as one written with an EXPLAIN prefix.
		return exec.PlanNode{}, fmt.Errorf("cypher: Profile: the statement produced no measured plan")
	}
	return *node, nil
}

// profileMaterialised builds entry's plan with the profiling instrumentation
// installed, drains it into a materialised [Result] under one read instant, and
// captures the measured plan tree.
//
// It is the shared half of PROFILE: [Engine.profilePlanTree] (and through it
// [Engine.Profile] and [Engine.ProfileTable]) discards the rows because the
// measurements are its product, while the PROFILE statement prefix returns them
// because a client that prefixed a statement still asked for its answer. Both
// therefore describe ONE run of ONE plan built by the one builder, which is the
// property that keeps the Cypher surface and the Go surface from disagreeing.
//
// The returned Result is OPEN and belongs to the caller, which must Close it.
// The returned tree is a value copy, so it survives that Close.
//
// at is the caller's pinned read view when one exists and nil otherwise, in
// which case this opens and releases its own snapshot. The error is the BUILD
// error only; a drain error stays on the Result, exactly as [Engine.Run] leaves
// it, so both callers report it the way their own contract requires.
func (e *Engine) profileMaterialised(
	ctx context.Context,
	entry *planCacheEntry,
	params map[string]expr.Value,
	at *pinnedView,
) (res *Result, tree exec.PlanNode, err error) {
	var buildErr error
	queryReg := newNowAwareRegistry(e.reg, time.Now())
	// PROFILE executes, so it is accounted and admitted exactly as Run is
	// (rmp #3378).
	ctx, memSt, err := e.beginStmtMemory(ctx, entry)
	if err != nil {
		return nil, exec.PlanNode{}, err
	}
	defer endStmtMemory(entry, memSt)
	// PROFILE executes the query, so it must read EXACTLY as Run does or its
	// measurements describe a query nobody runs. Run takes a snapshot and no lock
	// (rmp #2290), so this takes a snapshot and no lock too.
	//
	// It used to wrap the whole thing in Graph.View as well, which by #2290 was
	// already measuring a stricter isolation than Run's, and which rmp #2304 turned
	// into a writer stall for the length of a diagnostic query. Removing it makes
	// the two paths agree again — which was the stated intent of the comment that
	// stood here.
	var snap *lpg.Snapshot
	if at != nil {
		snap = at.snap
	} else {
		snap = e.g.BeginReadRevocable() // validated after the drain (rmp #3141)
		defer e.g.EndRead(snap)
	}
	// life borrows snap so the post-drain validation is runRead's own
	// (stmtLife.check): on the paged engine it also surfaces the first read
	// failure recorded on the statement's view (task 3458).
	life := stmtLife{g: e.g}
	life.borrow(snap)
	func() {
		prof := exec.NewProfiler()
		est := planEstimatesFor(entry.plan)
		op, cols, berr := e.buildReadPhysicalNotes(ctx, entry, entry.plan, params, queryReg, prof, snap, est, nil, nil, false, &life)
		if berr != nil {
			buildErr = berr
			return
		}
		rs := exec.Run(ctx, op, cols)
		r := newResultWithLimit(rs, cols, e.maxResultRows, e.maxResultBytes)
		r.globalMem = e.globalMem
		r.mem.Bind(memSt)
		r.materialize()
		// Capture the tree BEFORE any Close, while the wrappers still hold their
		// counters, so the rendering survives teardown. materialize has already
		// driven every operator to exhaustion, so the counters are final here.
		tree = exec.PlanTreeWithEstimates(op, est.est)
		// The estimate quality this run turned out to have (rmp #2767). It is the
		// ONE call site: the comparison needs a measurement, and a measurement exists
		// only where a Profiler was installed — which is here and nowhere else.
		// TestQError_ObservationIsReachableOnlyFromTheProfilePath is the gate.
		e.observeEstimateQuality(op, est)
		res = r
	}()
	if buildErr != nil {
		return nil, exec.PlanNode{}, fmt.Errorf("cypher: build plan: %w", buildErr)
	}
	if serr := life.check(); serr != nil {
		_ = res.Close()
		cmetrics.IncCounter("cypher.snapshotTooOld", 1)
		return nil, exec.PlanNode{}, fmt.Errorf("cypher: %w", serr)
	}
	return res, tree, nil
}

// ExplainLogical returns the LOGICAL plan for query, annotated with the index
// seeks and the count-store-gated reorderings the read path would apply, and with
// each operator's estimated row count.
//
// It is the companion to [Engine.Explain], not a lesser version of it, and the two
// answer different questions:
//
//   - Explain answers "what runs?" — the physical operator tree, named after the
//     operators themselves, so it cannot misreport the access path, the join, or
//     the tier.
//   - ExplainLogical answers "what did the planner think?" — the logical shape
//     plus the CARDINALITY ESTIMATES that drove the physical choices. Those
//     estimates belong to the logical nodes and have no counterpart on a built
//     operator, so they are only visible here.
//
// Reach for this one when an estimate looks wrong (a plan chosen on a bad guess);
// reach for Explain when you need to know what actually executes.
//
// ExplainLogical is [Engine.ExplainLogicalCtx] with [context.Background]: it
// cannot be cancelled and has no deadline. Use ExplainLogicalCtx to bound it.
func (e *Engine) ExplainLogical(query string, params map[string]expr.Value) (s string, err error) {
	return e.ExplainLogicalCtx(context.Background(), query, params)
}

// ExplainLogicalCtx is [Engine.ExplainLogical] bounded by ctx (rmp #3383): it
// renders the same plan, and stops planning when ctx is cancelled or its
// deadline passes.
//
// ctx is checked before any work, is passed to the parser on a plan-cache miss
// and to the count-store-gated reorder gate, and is checked again once the plan
// is rendered, so a context done at any point before ExplainLogicalCtx returns
// its rendering yields an error that matches ctx.Err() under [errors.Is] and no
// plan.
//
// ExplainLogicalCtx is safe for concurrent use by multiple goroutines, on the
// same terms as [Engine.ExplainCtx]: it executes nothing and modifies nothing.
func (e *Engine) ExplainLogicalCtx(ctx context.Context, query string, params map[string]expr.Value) (s string, err error) {
	defer recoverQueryPanic(&err, "cypher.ExplainLogical", "cypher.ExplainLogical.panics")
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if ir.IsDDL(query) {
		return "(DDL — no query plan)", nil
	}
	entry, autoParams, perr := e.parseAndAnalyseContext(ctx, query)
	params = mergeAutoParams(params, autoParams)
	if perr != nil {
		return "", perr
	}
	in, err := e.explainInputsForCtx(ctx, entry, params)
	if err != nil {
		return "", err
	}
	defer in.close()
	plan := in.render(params)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return plan, nil
}

// explainLogical renders the logical IR, annotated with the index seeks, the
// count-store-gated reorderings the read path would apply, and the cardinality
// estimates. It backs [Engine.ExplainLogical] and is what [Engine.Explain] falls
// back to for a writing statement, whose physical tree is unreachable outside a
// transaction.
func (e *Engine) explainLogical(entry *planCacheEntry, params map[string]expr.Value) string {
	in := e.explainInputsFor(entry, params)
	defer in.close()
	return in.render(params)
}

// render renders the logical plan the inputs describe as a tree.
func (in explainInputs) render(params map[string]expr.Value) string {
	return explainWithIndexes(in.plan, in.idxMgr, params, in.graph, in.labelSrc,
		in.reorderSwaps, in.anchorSwaps, in.seekHints, in.prefixSeek)
}

// explainInputsFor gathers the live planner state the logical-plan walk reads:
// the index manager and graph view it probes for access-path rewrites, the label
// resolver behind the estimates, and the count-store-gated swap sets.
//
// It is shared by [Engine.explainLogical] (which renders a tree) and
// [Engine.ExplainTable] (which renders a table) so both read the same providers
// under the same gates; before rmp #2701 this body was inline in explainLogical
// and a second renderer would have had to assemble its own copy.
// params is this render's parameter binding. It reaches the reorder gate because a
// FILTERED component's selectivity depends on the bound operand (rmp #2766); the
// rendered plan must be the plan the read path would build for THESE parameters,
// or EXPLAIN names a drive order the engine does not take.
func (e *Engine) explainInputsFor(entry *planCacheEntry, params map[string]expr.Value) explainInputs {
	// A background context can be neither cancelled nor expired, so the gate
	// cannot fail here.
	in, _ := e.explainInputsForCtx(context.Background(), entry, params)
	return in
}

// explainInputsForCtx is [Engine.explainInputsFor] with the reorder gate bounded
// by ctx (rmp #3383); it fails only with ctx's error.
func (e *Engine) explainInputsForCtx(ctx context.Context, entry *planCacheEntry, params map[string]expr.Value) (explainInputs, error) {
	plan := entry.plan
	// Reflect the count-store-gated reordering peepholes in the rendered plan so
	// EXPLAIN shows the physically-built shape, not just the written logical order:
	// the disjoint-component reorder (#2091) reverses a CartesianProduct's drive
	// order, and the single-edge anchor swap (#2090) re-roots a pattern onto its
	// other endpoint (flipping the expand direction and the scanned label). Both
	// swap sets are computed here EXACTLY as the read path computes them — the same
	// candidate collectors and the same live count-store cost gate, gated by the
	// same Engine flags — so an anchor-swap/reorder-ENABLED engine and a -DISABLED
	// engine render different trees. That is the plan-diff example 24 surfaces
	// (task #2119) and the EXPLAIN requirement of task #2095. The counts are read
	// live (no View barrier), matching the min-label EXPLAIN path: EXPLAIN is a
	// diagnostic, so a consistent snapshot is not required for its rendering.
	view, release := e.liveEstimateView()
	labelSrc := &lpgLabelResolver{g: view, eng: e}
	var reorderSwaps map[*ir.Apply]bool
	var anchorSwaps map[*ir.Expand]string
	if e.joinReorderEnabled {
		if cands := collectReorderCandidates(plan); len(cands) > 0 {
			var err error
			reorderSwaps, err = computeReorderSwaps(ctx, cands, labelSrc, params, liveNodeTotal(ctx, view))
			if err != nil {
				release()
				return explainInputs{}, err
			}
		}
	}
	if e.anchorSwapEnabled {
		if sites := collectAnchorSwapCandidates(plan); len(sites) > 0 {
			anchorSwaps = computeAnchorSwaps(sites, labelSrc)
		}
	}
	return explainInputs{
		plan:         plan,
		idxMgr:       e.idxMgr,
		graph:        view,
		labelSrc:     labelSrc,
		reorderSwaps: reorderSwaps,
		anchorSwaps:  anchorSwaps,
		seekHints:    entry.pushedSeekHints,
		prefixSeek:   e.prefixSeekEnabled,
		release:      release,
	}, nil
}

// liveEstimateView returns the view the EXPLAIN renderings and the plan-estimate
// collector read the estimate providers through, and the function that releases
// it: a read snapshot at the newest committed state, because the paged backend
// binds a view only to a registered snapshot (paged.Graph.PagedView, D575). The
// caller calls release once, after its last read through the view.
func (e *Engine) liveEstimateView() (*lpg.ReadView[string, float64], func()) {
	snap := e.g.BeginRead()
	return e.g.ReadAt(snap), func() { e.g.EndRead(snap) }
}

// liveNodeTotal is the live node count the disjoint-component reorder reads for an
// AllNodesScan component: the in-memory engine's stored live order, or on the
// paged engine the durable node counter at v's snapshot. A paged counter that
// declines (D24) yields -1, which the reorder gate reads as an unknown count and
// keeps the written order ([reorderComponentCardinality]).
func liveNodeTotal(ctx context.Context, v *lpg.ReadView[string, float64]) int64 {
	ps := pagedOf(v)
	if n, ok := pagedNodeCount(ctx, ps, ""); ok {
		return n
	}
	return -1
}

// explainWithIndexes walks plan and renders operator names, substituting
// Selection→{AllNodesScan|NodeByLabelScan} pairs with "NodeByIndexSeek" when
// tryBuildIndexSeekFromSelection would succeed given idxMgr and params, and
// rendering a "NodeByIndexRangeScan" leaf in place of the scan child when the
// range seek (#1505) would fire given the live graph statistics. reorderSwaps and
// anchorSwaps carry the count-store-gated reordering decisions (#2091 / #2090) so
// the rendered tree matches the physically-built plan; both are nil when the
// respective peephole is disabled or fires nowhere.
//
// labelSrc is the engine's resolver (count store + statistics collector), used to
// annotate each operator with a cardinality estimate and its provenance (task
// #2099). It is DISPLAY-ONLY — see [explainWithIndexesNode] and explain_estimate.go.
// prefixSeek carries the Engine's STARTS WITH prefix-rewrite gate (#2127) so a
// prefix-DISABLED engine does not render a range seek its physical plan would
// not build.
func explainWithIndexes(plan ir.LogicalPlan, idxMgr *index.Manager, params map[string]expr.Value, g *lpg.ReadView[string, float64], labelSrc *lpgLabelResolver, reorderSwaps map[*ir.Apply]bool, anchorSwaps map[*ir.Expand]string, seekHints map[*ir.Selection]bool, prefixSeek bool) string {
	var b strings.Builder
	in := explainInputs{
		plan:         plan,
		idxMgr:       idxMgr,
		graph:        g,
		labelSrc:     labelSrc,
		reorderSwaps: reorderSwaps,
		anchorSwaps:  anchorSwaps,
		seekHints:    seekHints,
		prefixSeek:   prefixSeek,
	}
	// The tree sink writes the line's parts back to back, which is exactly the
	// byte sequence this renderer wrote before the walk was split from the
	// rendering (rmp #2701). [Engine.ExplainTable] drives the same walk with a
	// sink that builds table rows instead.
	in.walk(func(l planLine) {
		b.WriteString(l.prefix)
		b.WriteString(l.connector)
		b.WriteString(l.text)
		b.WriteString(l.annot)
		b.WriteByte('\n')
	}, params)
	return b.String()
}

// physicalExpandLabel renders an Expand's traversed pattern with its direction in
// Cypher relationship-arrow syntax — "(from)-[:R]->(to)" outgoing, "(from)<-[:R]-(to)"
// incoming, "(from)-[:R]-(to)" undirected — so EXPLAIN surfaces the expand
// DIRECTION, the signal the single-edge anchor swap (#2090) flips when it re-roots
// a pattern. An empty relationship-type list renders as a bare "[]".
func physicalExpandLabel(e *ir.Expand) string {
	rel := "[" + strings.Join(e.RelTypes, "|") + "]"
	if len(e.RelTypes) > 0 {
		rel = "[:" + strings.Join(e.RelTypes, "|") + "]"
	}
	var left, right string
	switch e.Direction {
	case ir.DirectionOutgoing:
		left, right = "-", "->"
	case ir.DirectionIncoming:
		left, right = "<-", "-"
	default:
		left, right = "-", "-"
	}
	return "(" + e.FromVar + ")" + left + rel + right + "(" + e.ToVar + ")"
}

// labelSrc carries the count store and statistics collector so each operator line
// is annotated with a cardinality estimate and its provenance tag (task #2099).
// The annotation is DISPLAY-ONLY: it is appended to a line that would be printed
// regardless, reads the estimate providers live (see explain_estimate.go), and
// never changes the rendered plan shape, the executed plan, or any result.
func explainWithIndexesNode(
	emit planLineSink,
	plan ir.LogicalPlan,
	idxMgr *index.Manager,
	params map[string]expr.Value,
	explainGraph *lpg.ReadView[string, float64],
	labelSrc *lpgLabelResolver,
	reorderSwaps map[*ir.Apply]bool,
	anchorSwaps map[*ir.Expand]string,
	seekHints map[*ir.Selection]bool,
	prefixSeek bool,
	prefix string,
	isRoot, isLast bool,
) {
	if plan == nil {
		return
	}
	// An unclaimed seek hint is dropped by the build (#2183), so EXPLAIN must not
	// render it: this file's contract is that the rendered tree is the physically-
	// built shape. Render the hint's child in its place. A hint a seek DOES claim
	// is left to the seek-name substitution below, which renders it as the seek.
	if sel, ok := plan.(*ir.Selection); ok && seekHints[sel] && !seekClaimsHint(sel, params, idxMgr, explainGraph) {
		explainWithIndexesNode(emit, sel.Child, idxMgr, params, explainGraph,
			labelSrc, reorderSwaps, anchorSwaps, seekHints, prefixSeek, prefix, isRoot, isLast)
		return
	}
	// Single-edge anchor swap (#2090): when this Selection tops a matched single-
	// edge site whose Expand was chosen for a swap, render the re-rooted MIRROR
	// plan (scan the other endpoint, expand the same relationship in the flipped
	// direction) — the physical shape the read path builds. The mirror allocates a
	// fresh Expand not present in anchorSwaps, so the recursion never re-fires.
	if sel, ok := plan.(*ir.Selection); ok && len(anchorSwaps) > 0 {
		if site, ok := matchAnchorSite(sel); ok && anchorSwaps[site.exp] != "" {
			site.mirrorFrom = anchorSwaps[site.exp]
			explainWithIndexesNode(emit, mirrorAnchorSite(&site), idxMgr, params, explainGraph,
				labelSrc, reorderSwaps, anchorSwaps, seekHints, prefixSeek, prefix, isRoot, isLast)
			return
		}
	}
	var connector, childCont string
	if isRoot {
		connector = ""
		childCont = ""
	} else if isLast {
		connector = "└─ "
		childCont = "   "
	} else {
		connector = "├─ "
		childCont = "│  "
	}

	// Check whether a Selection→scan rewrite would fire.
	opName := ir.OperatorName(plan)
	rangeSeek := false
	if sel, ok := plan.(*ir.Selection); ok && idxMgr != nil {
		schema := make(map[string]int)
		// EXPLAIN rendering only asks WHETHER the rewrite fires. It passes the same
		// label source the build would, so the answer it renders is the plan the build
		// would choose — including a DECLINE when the label cannot be verified
		// (rmp #2423).
		//
		// rmp #2814 adds two inputs the build reads and this renderer cannot: the
		// DisableIndexSeek kill switch and the enclosing transaction's unflushed index
		// delta. It passes indexSeekEnabled: true and a nil delta — i.e. it renders the
		// access path the plan WOULD take with nothing pending — because this renderer
		// is reached from the EXPLAIN paths, which plan against a fresh COMMITTED
		// snapshot in the first place ([Engine.explainPrefixed] passes a nil pinned view
		// for a statement inside an open write transaction, cypher/exectx.go). Making
		// the rendered access path depend on a delta the rendering does not read the
		// graph through would make the tree disagree with itself, not agree with the
		// build. Assert plan choice from behaviour or a counter, never from EXPLAIN
		// inside a write transaction.
		renderOpts := &buildOpts{indexSeekEnabled: true}
		if op, fired, err := tryBuildIndexSeekFromSelection(sel, params, schema, idxMgr, labelSrc, renderOpts); err == nil && fired && op != nil {
			opName = "NodeByIndexSeek"
		} else if _, fired := tryBuildIndexSeekSetFromSelection(sel, params, make(map[string]int), idxMgr, explainGraph, renderOpts); fired {
			// A key-set seek SUBSUMES the pushed Selection exactly as the single-key
			// seek does — both replace the Selection and its scan child — so it
			// renders in the Selection's place (#2183).
			opName = "NodeByIndexSeekSet"
		} else if _, fired := tryBuildRangeSeekChild(sel, make(map[string]int), idxMgr, explainGraph, params, prefixSeek, true, nil, seekSnapshot{}, nil); fired {
			// A range seek REPLACES the scan child but the original Selection
			// Filter is retained on top, so the node renders as Selection over
			// NodeByIndexRangeScan (not subsumed like the equality seek).
			rangeSeek = true
		}
	}

	// Min-cardinality multi-label anchor scan (#2077): when a bare LabelPredicate
	// Selection over a NodeByLabelScan would be re-anchored on a smaller label,
	// the Selection keeps its residual Filter on top but its scan child is
	// rebuilt over the chosen (smaller) label. Show the chosen label so EXPLAIN
	// reflects the physical target — analogous to the range-seek child above.
	minLabelVar, minLabel := "", ""
	minLabelFired := false
	if sel, ok := plan.(*ir.Selection); ok && explainGraph != nil &&
		opName != "NodeByIndexSeek" && opName != "NodeByIndexSeekSet" && !rangeSeek {
		if nv, chosen, _, ok := pickMinLabel(sel, &lpgLabelResolver{g: explainGraph}); ok {
			minLabelVar, minLabel, minLabelFired = nv, chosen, true
		}
	}

	// Cardinality-estimate annotation for this operator's own line (task #2099).
	// DISPLAY-ONLY: computed from the estimate providers via labelSrc, appended
	// after the operator detail, never affecting the rendered shape. The rewritten
	// range-scan / min-label LEAF lines carry their own annotations below.
	var annot string
	var est estimate
	var hasEst bool
	switch opName {
	case "NodeByIndexSeek", "NodeByIndexSeekSet", "Selection":
		// A Selection — whether left as a Selection, subsumed into a hash index
		// seek, or topping a range/min-label rewrite — is estimated from its
		// predicate over the scanned label (equality: MCV-exact / 1-over-NDV;
		// single range: equi-depth histogram + certified error). A bare label
		// predicate or any other shape yields no annotation.
		if sel, ok := plan.(*ir.Selection); ok {
			est, annot, hasEst = selectionEstimate(sel, labelSrc, params)
		}
	case "NodeByLabelScan":
		if scan, ok := plan.(*ir.NodeByLabelScan); ok {
			est, annot, hasEst = labelScanEstimate(labelSrc, scan.Label)
		}
	case "AllNodesScan":
		est, annot, hasEst = scanEstimate(plan, labelSrc, explainGraph)
	case "Expand", "ExpandInto":
		// Both names denote an *ir.Expand — "ExpandInto" is the display name for one
		// whose destination is already bound (#2149) — so both get the same
		// cardinality annotation.
		if exp, ok := plan.(*ir.Expand); ok {
			est, annot, hasEst = expandEstimate(exp, labelSrc)
		}
	}

	var text strings.Builder
	text.WriteString(opName)
	// Surface the scanned label and the expand direction so a re-rooted single-edge
	// pattern (#2090 — different scanned label AND flipped direction) and a swapped
	// CartesianProduct drive order (#2091 — the anchored-label order changes) are
	// legible in the plan-diff. Only the general (non-rewritten) scan reaches here;
	// the index/range/min-label rewrites below render their own leaf line.
	if opName == "NodeByLabelScan" {
		if scan, ok := plan.(*ir.NodeByLabelScan); ok {
			text.WriteString(" [")
			text.WriteString(scan.NodeVar)
			text.WriteByte(':')
			text.WriteString(scan.Label)
			text.WriteByte(']')
		}
	}
	if exp, ok := plan.(*ir.Expand); ok {
		text.WriteByte(' ')
		text.WriteString(physicalExpandLabel(exp))
	}
	emit(planLine{
		prefix:    prefix,
		connector: connector,
		text:      text.String(),
		annot:     annot,
		est:       est,
		hasEst:    hasEst,
		node:      plan,
	})

	// When a Selection was rewritten to an index seek, skip its scan child
	// (the child would be NodeByLabelScan which is subsumed by the seek). A
	// key-set seek (#2183) subsumes it identically.
	if opName == "NodeByIndexSeek" || opName == "NodeByIndexSeekSet" {
		return
	}

	nextPrefix := prefix + childCont

	// When a range seek fires, the Selection keeps its Filter on top but its
	// NodeByLabelScan child is replaced by a NodeByIndexRangeScan leaf.
	if rangeSeek {
		leaf := planLine{prefix: nextPrefix, connector: "└─ ", text: "NodeByIndexRangeScan"}
		if sel, ok := plan.(*ir.Selection); ok {
			leaf.text += bsiRangeDetail(sel, idxMgr, params)
		}
		// The range scan produces exactly the in-range index rows (an exact
		// count the seek already established is selective) — an estExact estimate.
		if sel, ok := plan.(*ir.Selection); ok {
			leaf.est, leaf.annot, leaf.hasEst = rangeSeekLeafEstimate(sel, idxMgr, explainGraph, params, prefixSeek)
			// The leaf REPLACES the Selection's scan child, so it exposes that
			// child's variables — the rewrite changes the access path, not the
			// bindings.
			leaf.node = sel.Child
		}
		emit(leaf)
		return
	}

	// When the min-label scan fires, the Selection keeps its residual Filter on
	// top but its NodeByLabelScan child is re-anchored on the smaller label.
	if minLabelFired {
		leaf := planLine{
			prefix:    nextPrefix,
			connector: "└─ ",
			text:      "NodeByLabelScan [" + minLabelVar + ":" + minLabel + "]",
		}
		// The re-anchored scan produces the exact live count of the chosen label.
		leaf.est, leaf.annot, leaf.hasEst = labelScanEstimate(labelSrc, minLabel)
		if sel, ok := plan.(*ir.Selection); ok {
			// Re-anchoring changes which label is scanned, not which variable the
			// scan binds, so the leaf exposes the replaced child's variables.
			leaf.node = sel.Child
		}
		emit(leaf)
		return
	}

	children := plan.Children()
	// Disjoint-component reorder (#2091): when this plain Apply (CartesianProduct)
	// was chosen for a swap, render its two children in SWAPPED order (the smaller
	// inner arm drives first), so EXPLAIN reflects the physically-built drive order.
	if ap, ok := plan.(*ir.Apply); ok && reorderSwaps[ap] && len(children) == 2 {
		children = []ir.LogicalPlan{children[1], children[0]}
	}
	for i, child := range children {
		explainWithIndexesNode(emit, child, idxMgr, params, explainGraph, labelSrc, reorderSwaps, anchorSwaps, seekHints, prefixSeek, nextPrefix, false, i == len(children)-1)
	}
}

// guardDDLLength rejects an over-length DDL query with the same "query too
// large" error the DML parse path raises, restoring the byte-length cap the
// DDL route (ir.ParseDDL) bypasses (audit gap H7). It delegates to
// [parser.CheckQueryLength] so the limit and message live in one place.
func guardDDLLength(query string) error {
	if err := parser.CheckQueryLength(query); err != nil {
		return fmt.Errorf("cypher: DDL parse: %w", err)
	}
	return nil
}

// runDDL executes a DDL statement (CREATE INDEX / DROP INDEX / CREATE
// CONSTRAINT / DROP CONSTRAINT) eagerly. DDL operators emit no rows and are
// fully executed during runDDL — callers receive errors immediately rather
// than lazily during Result.Next.
//
// A CREATE/DROP CONSTRAINT on a WAL-backed engine is made durable: after the
// in-memory registry change succeeds, a typed constraint op is appended to the
// WAL and fsynced, so the schema change survives a crash and is re-registered
// by [store/recovery.Open] (audit gap H1). A CREATE CONSTRAINT also validates
// the pre-existing data and seeds the UNIQUE value-set by scanning the graph,
// so a constraint added to a non-empty dataset is enforced rather than silently
// inert (audit gap H2). The whole constraint sequence runs under the engine's
// writer serialisation, and a registration whose WAL append fails is unwound,
// so the in-memory registry never diverges from the durable state (task
// #1341: registered ⇔ durable).
func (e *Engine) runDDL(ctx context.Context, query string, params map[string]expr.Value) (*Result, error) {
	// Apply the same byte-length guard the DML parse path enforces: DDL routes
	// through ir.ParseDDL, which predates the parser's pre-parse guard, so an
	// oversize DDL query would otherwise bypass the cap (audit gap H7).
	if err := guardDDLLength(query); err != nil {
		return nil, err
	}
	ddlPlan, err := ir.ParseDDL(query)
	if err != nil {
		return nil, fmt.Errorf("cypher: DDL parse: %w", err)
	}
	// A store-backed engine (task 3458) changes and lists the store's schema;
	// see paged_ddl.go.
	pg := pagedGraphOf(e.g)
	if pg == nil {
		return nil, errNotPagedEngine
	}
	return e.runPagedDDL(ctx, pg, ddlPlan, params)
}

// runDDLOpCounted is [Engine.runDDLOp] with the schema effect this statement applied
// (#2212). record, when non-nil, is invoked on the returned Result's counters after the
// DDL has succeeded, so Bolt can report indexes-added / constraints-added and the
// driver's ContainsUpdates is true for a schema write.
//
// WHAT IT GUARANTEES, AND WHAT IT LEAVES TO ITS CALLER (rmp #2824). It applies the
// recorder the caller supplied, and nothing besides:
//
//   - a nil record builds no counter set at all, so the Result reports nothing;
//   - a non-nil record is invoked exactly once, on a fresh zero counter set;
//   - either way the recording happens only on SUCCESS, because a DDL whose operator
//     errors returns before this point.
//
// It does NOT decide whether a statement that resolved to a no-op counts. The CALLER
// chooses the recorder, so the caller owns that decision. This godoc used to claim the
// opposite — that "an IF NOT EXISTS / IF EXISTS statement that resolved to a no-op is
// counted by its operator reporting nothing to count" — and DROP INDEX was the standing
// counter-example: both branches of [Engine.runDropIndex] passed the indexes-removed
// bump unconditionally, so `DROP INDEX <missing> IF EXISTS` reported indexesRemoved: 1
// across an index listing that was identical before and after (rmp #2818). The operator
// absorbed the IF EXISTS; it reported nothing to this function either way.
//
// [dropIndexCounter] is the worked example of a caller that suppresses the count: it
// returns nil — which records NOTHING — when the index did not exist, and the bump when
// it did.
//
// openCypher's side-effect vocabulary does not name schema effects at all, so unlike
// the data counters these have no TCK table to match — they exist because Bolt reports
// them.
func (e *Engine) runDDLOpCounted(ctx context.Context, op exec.Operator, record func(*exec.QueryCounters)) (*Result, error) {
	if err := applyDDLOp(ctx, op); err != nil {
		return nil, err
	}
	r := emptyDDLResult()
	if record != nil {
		r.counters = &exec.QueryCounters{}
		record(r.counters)
	}
	return r, nil
}

// applyDDLOp drives a DDL operator for its side effect alone and returns only
// the error. It is what a caller that is INSIDE a larger DDL sequence wants:
// the sequence builds the statement's single [Result] itself, at the end.
//
// It exists because [Engine.runDDLOpCounted] returns a fresh [Result], and four
// intra-sequence callers used to discard it with `_`. A Result arms a
// runtime.SetFinalizer that increments the `cypher.result.leaked` counter when
// it is collected unclosed, so every CREATE CONSTRAINT, DROP CONSTRAINT and
// constraint unwind reported a leak against the library's own metric — and, in
// the test binary, tripped TestResult_Close_DisarmsFinalizer from whichever
// test happened to force the next GC. Closing the unwanted Result would also
// have worked; not building it is better, since none of these callers ever
// wanted one. Found while fixing rmp #2229.
func applyDDLOp(ctx context.Context, op exec.Operator) error {
	if err := op.Init(ctx); err != nil {
		return fmt.Errorf("cypher: DDL init: %w", err)
	}
	var dummy exec.Row
	if _, err := op.Next(&dummy); err != nil {
		_ = op.Close()
		return err
	}
	if err := op.Close(); err != nil {
		return fmt.Errorf("cypher: DDL close: %w", err)
	}
	return nil
}

// countedDDLResult is [emptyDDLResult] carrying the schema effect the statement applied
// (#2212), so Bolt reports indexes-added / indexes-removed / constraints-added /
// constraints-removed and a driver's ContainsUpdates is true for a schema write.
//
// It records UNCONDITIONALLY: record is invoked on every call. That is correct only
// where the caller has ALREADY established that the schema changed, so — exactly as for
// [Engine.runDDLOpCounted] — the applied-not-attempted rule is a property of the CALL
// SITES, not of this helper (rmp #2824). Every site was re-read when this was written,
// and each reaches this function only on a branch that applied the effect:
//
//   - [Engine.runCreateBTreeIndex] and [Engine.runCreateHashIndex] return
//     [emptyDDLResult] on an IF NOT EXISTS absorbed by an existing index;
//   - [Engine.runCreateConstraint] does the same for an already-registered constraint;
//   - [Engine.dropConstraintLocked] resolves the NAME first and returns [emptyDDLResult]
//     when it resolves to no constraint, so its IF EXISTS absorption never reaches here
//     (which is why DROP CONSTRAINT never had the #2818 defect — rmp #2820).
//
// [Engine.runDropIndex] is the one path that could not be written this way: its operator
// absorbs IF EXISTS internally, so the statement cannot be diverted before the operator
// runs. It takes the [Engine.runDDLOpCounted] route with [dropIndexCounter] instead,
// which suppresses the counter for the same outcome (rmp #2818).
func countedDDLResult(record func(*exec.QueryCounters)) *Result {
	r := emptyDDLResult()
	r.counters = &exec.QueryCounters{}
	record(r.counters)
	return r
}

// dropIndexCounter returns the [Engine.runDDLOpCounted] recorder for a DROP
// INDEX: the indexes-removed bump when an index was actually removed, and nil —
// which records NOTHING — when it was not (rmp #2818).
//
// Both branches of [Engine.runDropIndex] used to pass the bump unconditionally,
// so `DROP INDEX <missing> IF EXISTS` reported indexesRemoved: 1 while the index
// listing was byte-identical before and after. The counter is the statement's
// report of the effect it APPLIED, so an absorbed IF EXISTS reports nothing —
// exactly as CREATE INDEX … IF NOT EXISTS already does on an existing index, and
// as the durability side already did by emitting no WAL record.
//
// existed is read BEFORE the operator runs, under the exclusive DDL lock, so the
// decision is race-free.
func dropIndexCounter(existed bool) func(*exec.QueryCounters) {
	if !existed {
		return nil
	}
	return func(c *exec.QueryCounters) { c.IndexesRemoved++ }
}

// lockSchemaForDDL takes [Engine.schemaGate] exclusively for a DDL statement,
// with the wait bounded by ctx. On success the caller owns the gate and releases
// it with StrongUnlock. On failure the caller owns nothing, and the returned error
// wraps ctx's error (matchable with [errors.Is] against [context.Canceled] or
// [context.DeadlineExceeded]).
//
// Every DDL path calls it BEFORE it opens a store transaction, appends to the WAL
// or touches the index manager or the constraint registry, so a refused
// acquisition leaves no schema state behind.
//
// An autocommit write holds the gate shared for its whole statement, so a DDL
// can wait behind an in-flight statement for as long as that statement runs
// (rmp #2982). Before this helper every DDL path took the gate with the
// context-free StrongLock: a CREATE INDEX with a 50 ms deadline stayed blocked
// behind a parked write and reported its deadline only once the write ended.
func (e *Engine) lockSchemaForDDL(ctx context.Context) error {
	if err := e.schemaGate.StrongLockCtx(ctx); err != nil {
		return fmt.Errorf("cypher: DDL: acquire schema gate: %w", err)
	}
	return nil
}

// emptyDDLResult returns the canonical zero-row Result that every DDL
// statement yields once its side effect has already been applied.
//
// Deliberately drives its trivial confirmation row through context.Background
// rather than the caller's query ctx (rmp #1869): every caller constructs this
// AFTER the DDL's outcome is already settled — either the real work (the
// backfill scan, the WAL append and fsync) has unconditionally completed and
// committed, or the statement resolved to a no-op (an IF NOT EXISTS/IF EXISTS
// absorption, or a barrier race loss) that never had any work pending in the
// first place. Either way nothing remains to interrupt. The single-row
// exec.NewArgument operator this wraps can never block, so there is no
// liveness reason to honour cancellation here either.
// Before this fix, a cancellation landing in the (arbitrarily small) window
// between the real work finishing and this confirmation Result draining was
// observed via Result.Err() as context.Canceled on a statement that had
// already durably committed — measured at 53/60 trials for CREATE INDEX
// cancelled near its commit boundary. A caller that reasonably retries on a
// reported cancellation then risks double-applying an already-successful
// write. Genuinely-cancellable DDL work (the backfill scan itself, gated
// well before this point) is unaffected: it still observes and honours the
// real query ctx passed to it directly.
func emptyDDLResult() *Result {
	return newResult(exec.Run(context.Background(), exec.NewArgument(), nil), nil)
}

// indexCoverage returns the (label, property) a bound index named name covers,
// with ok reporting whether name resolves to a bound index at all. Used by DROP
// INDEX to decide whether a numeric companion is still needed (#1652). An
// unbound index or a missing name reports ok == false.
//
// BOTH kinds count. A hash index owns a numeric companion too (#2226), so a
// btree-only view of coverage would let DROP INDEX on one of two indexes over
// the same (label, property) strip a companion the surviving one still relies
// on — silently turning its numeric point lookups back into full scans.
func indexCoverage(idxMgr *index.Manager, name string) (label, property string, ok bool) {
	sub, err := idxMgr.GetIndex(name)
	if err != nil {
		return "", "", false
	}
	if k := sub.Kind(); k != "btree" && k != "hash" {
		return "", "", false
	}
	br, ok := sub.(interface {
		BoundNode() (label, property string, ok bool)
	})
	if !ok {
		return "", "", false
	}
	return br.BoundNode()
}

// dropNumericCompanionIfOrphaned drops the internal numeric companion for
// (label, property) when no SURVIVING user-named btree still covers that pair
// (#1652). Two CREATE INDEX statements on the same (label, property) under
// different names share one companion, so dropping one user index must not
// remove a companion the other still relies on. The companion's own internal
// name (the "_btree_num" suffix) is never counted as a covering user index.
// Callers hold the engine's writer serialisation.
func dropNumericCompanionIfOrphaned(idxMgr *index.Manager, label, property string) {
	numName := numericBTreeName(label, property)
	for _, name := range idxMgr.ListIndexes() {
		if name == numName || strings.HasSuffix(name, numericCompanionSuffix) {
			continue
		}
		if l, p, ok := indexCoverage(idxMgr, name); ok && l == label && p == property {
			// Another user btree still covers this pair: keep the companion.
			return
		}
	}
	_ = idxMgr.DropIndex(numName) // absorb ErrIndexNotFound (no companion was built)
}

// dropConstraintLocked removes constraint p.Name from the planner catalogue:
// the constraint registry entry and, for UNIQUE, its backing index descriptor.
// The paged store holds the durable definition; the caller drops it there.
//
//   - constraint present → removed; the Result counts one constraint removed.
//   - constraint absent + IF EXISTS → clean no-op, no counter (rmp #2820).
//   - constraint absent, no IF EXISTS → error wrapping exec.ErrConstraintNotFound.
func (e *Engine) dropConstraintLocked(ctx context.Context, p *ir.DropConstraint, idxMgr *index.Manager) (*Result, error) {
	kind, label, prop, found := e.constraintReg.ResolveByName(p.Name)
	if !found {
		if p.IfExists {
			return emptyDDLResult(), nil // clean no-op: nothing removed
		}
		return nil, fmt.Errorf("cypher: DROP CONSTRAINT %q: %w", p.Name, exec.ErrConstraintNotFound)
	}
	op := exec.NewDropConstraintOp(p.Name, label, prop, kind, false, idxMgr, e.constraintReg, e.ClearPlanCache)
	if err := applyDDLOp(ctx, op); err != nil {
		return nil, err
	}
	return countedDDLResult(func(c *exec.QueryCounters) { c.ConstraintsRemoved++ }), nil
}

// execConstraintKind maps the IR constraint kind to the exec kind.
func execConstraintKind(k ir.ConstraintKind) exec.ConstraintKind {
	switch k {
	case ir.ConstraintNotNull:
		return exec.ConstraintNotNull
	case ir.ConstraintPropertyType:
		return exec.ConstraintPropertyType
	}
	return exec.ConstraintUnique
}

// constraintKindString renders a constraint kind for a client-facing message
// ("UNIQUE" / "NOT NULL"), without leaking any internal identifier.
func constraintKindString(k exec.ConstraintKind) string {
	switch k {
	case exec.ConstraintNotNull:
		return "NOT NULL"
	case exec.ConstraintPropertyType:
		return "PROPERTY TYPE"
	}
	return "UNIQUE"
}

// constraintAlreadyRegistered reports whether a constraint of the given kind is
// already registered for (label, prop).
func (e *Engine) constraintAlreadyRegistered(kind exec.ConstraintKind, label, prop string) bool {
	switch kind {
	case exec.ConstraintNotNull:
		return e.constraintReg.HasNotNull(label, prop)
	case exec.ConstraintPropertyType:
		// One property-type constraint per (label, property), whatever its type
		// (design D18): a second one is "already exists", not a replacement.
		_, ok := e.constraintReg.PropertyTypeOf(label, prop)
		return ok
	}
	return e.constraintReg.HasUnique(label, prop)
}

// RunAny executes query with params expressed as map[string]any, automatically
// converting Go native types to [expr.Value]. See [BindParams] for the
// supported conversions.
//
// RunAny auto-detects whether the query contains writing clauses (CREATE,
// MERGE, SET, REMOVE, DELETE, DETACH DELETE) and routes through
// [Engine.RunInTx] when so, or [Engine.Run] otherwise. Callers that need
// an explicit choice should invoke [Engine.Run] / [Engine.RunInTx]
// directly.
func (e *Engine) RunAny(ctx context.Context, query string, params map[string]any) (*Result, error) {
	converted, err := BindParams(params)
	if err != nil {
		return nil, err
	}
	// The panic boundary (ErrInternalPanic) is inherited transitively: this
	// method delegates to Run/RunInTx, which each install their own recover.
	if queryHasWritingClause(query) {
		return e.RunInTx(ctx, query, converted)
	}
	return e.Run(ctx, query, converted)
}

// QueryHasWritingClause reports whether the query string contains any
// writing keyword (CREATE, MERGE, SET, REMOVE, DELETE, DETACH) outside a
// DDL prefix, i.e. whether it must be routed through [Engine.RunInTx]
// rather than [Engine.Run]. This is a textual heuristic: it avoids
// triggering the plan-cache machinery on a second pass, which would
// otherwise double-count hits and misses in concurrency tests.
//
// External front-ends that classify queries as read vs write (for example,
// to serialise writers or pick a read replica) should call this rather than
// re-deriving the keyword set, so the classification stays in lockstep with
// [Engine.RunAny].
//
// The heuristic is intentionally permissive — false positives (writing
// keywords inside string literals or backtick identifiers) merely cause a
// read-only query to be routed through RunInTx, which executes identical
// semantics with the same correctness guarantees, only with the cost of
// opening and committing a write transaction.
func QueryHasWritingClause(query string) bool {
	if ir.IsDDL(query) {
		return false
	}
	// Mask the regions that cannot hold a clause before matching, so a keyword
	// inside a comment or a quoted string does not route a READ onto the write
	// path — where it would serialise on the store's single writer (rmp #2230).
	// The mask is allocation-free for a query containing no comment or quote.
	//
	// The keyword test is a plain word scan rather than a regexp (rmp #2240): the
	// regexp cost 2.69-2.73 us and one allocation per dispatch, against roughly
	// 5 us for the indexed point lookup it was gating. Composing the scan over
	// the mask — rather than fusing them into one walk — keeps a SINGLE
	// definition of where the unmaskable regions are, so the classifier and the
	// mask cannot drift apart; on the common path the mask returns query
	// unchanged, so both walks are over the original string and neither
	// allocates.
	//
	// The word TRANSACTIONS also routes to the write path: a
	// `CALL { … } IN TRANSACTIONS` statement commits batches of its own, which
	// only the autocommit write path does, even when its body reads only
	// (rmp #3201).
	masked := maskNonClauseRegions(query)
	return containsWritingKeyword(masked) || containsTransactionsWord(masked)
}

// queryWritesGraph reports whether query contains a writing-clause keyword
// outside a DDL prefix, comments and quoted text. It is [QueryHasWritingClause]
// without the TRANSACTIONS routing word, for the explicit read transaction,
// which refuses a write rather than routing it.
func queryWritesGraph(query string) bool {
	if ir.IsDDL(query) {
		return false
	}
	return containsWritingKeyword(maskNonClauseRegions(query))
}

// queryHasWritingClause is the internal alias for [QueryHasWritingClause],
// retained so existing call sites read naturally.
func queryHasWritingClause(query string) bool {
	return QueryHasWritingClause(query)
}

// ErrResultRowsExceeded is returned by [Result.Next] and [Result.Err] when the
// number of materialised rows exceeds [EngineOptions.MaxResultRows]. It is a
// permanent error: once set, subsequent Next calls return false.
var ErrResultRowsExceeded = errors.New("cypher: result row limit exceeded")

// DefaultMaxResultRows is the default upper bound on the number of rows a single
// [Engine.Run] or [Engine.RunInTx] call materialises when [EngineOptions.MaxResultRows]
// is left at its zero value. It bounds the worst case — an unintentional
// whole-graph scan or Cartesian product — so the engine never materialises an
// unbounded number of rows into memory inside the visibility barrier. It matches
// the sibling pipeline-breaker caps ([exec.DefaultMaxSortRows], [exec.DefaultMaxDistinct])
// and is set high enough that ordinary queries, the openCypher TCK, and all
// examples stay well below it; callers that genuinely need an unbounded result
// must opt out explicitly with [MaxResultRowsUnlimited].
const DefaultMaxResultRows int64 = 10_000_000

// MaxResultRowsUnlimited is the explicit opt-out sentinel for
// [EngineOptions.MaxResultRows]: set the field to this value to disable the
// row cap entirely and allow an unbounded result. It is distinct from the zero
// value, which selects [DefaultMaxResultRows]. Use it only when the caller can
// bound memory by another means (e.g. streaming the result and closing it
// promptly), because an unbounded MATCH then materialises every row under the
// graph's visibility barrier.
const MaxResultRowsUnlimited int64 = -1

// ErrResultBytesExceeded is returned by [Result.Err] when the cumulative
// estimated encoded size of the materialised rows exceeds
// [EngineOptions.MaxResultBytes]. It complements [ErrResultRowsExceeded]: the
// row cap bounds the *number* of rows, but a handful of rows carrying very large
// values (a node with megabyte-scale string properties) can dwarf a high row
// count, so the byte budget bounds that residual case. Like the row cap it is a
// permanent error tripped inside the visibility barrier during materialisation,
// before the surplus reaches the caller.
var ErrResultBytesExceeded = errors.New("cypher: result byte budget exceeded")

// DefaultMaxResultBytes is the default upper bound on the aggregate estimated
// encoded size of the rows a single [Engine.Run] or [Engine.RunInTx] call
// materialises when [EngineOptions.MaxResultBytes] is left at its zero value.
// It is a coarse budget against the worst case the row cap alone cannot catch —
// a result that stays under [DefaultMaxResultRows] yet carries enough bytes per
// row to exhaust memory inside the visibility barrier. The default (1 GiB) is
// set high enough that ordinary queries, the openCypher TCK, and all examples
// stay well below it; callers that genuinely need an unbounded result size must
// opt out explicitly with [MaxResultBytesUnlimited].
const DefaultMaxResultBytes int64 = 1 << 30 // 1 GiB

// MaxResultBytesUnlimited is the explicit opt-out sentinel for
// [EngineOptions.MaxResultBytes]: set the field to this value to disable the
// aggregate-byte budget entirely. It is distinct from the zero value, which
// selects [DefaultMaxResultBytes]. Use it only when memory is bounded by another
// means, because an unbounded wide-row result then materialises every byte under
// the graph's visibility barrier.
const MaxResultBytesUnlimited int64 = -1

// ErrGlobalMemoryExceeded is returned by [Result.Err] when materialising this
// result would push the engine-wide sum of concurrently-materialised result
// bytes over [EngineOptions.GlobalMaxResultBytes]. Where [ErrResultBytesExceeded]
// bounds ONE result, this bounds the AGGREGATE across all in-flight results on
// the engine — the residual memory-DoS the per-query cap alone cannot stop, in
// which N concurrent connections each materialise a per-query-capped result and
// their sum exhausts the host (#1842). It is a transient, load-dependent
// condition: the same query succeeds once other results close and free their
// charge, so it maps to a Neo.TransientError rather than a client error.
var ErrGlobalMemoryExceeded = errors.New("cypher: global result memory budget exceeded")

// ErrMemoryPoolExhausted is returned when the engine's statement memory pool
// ([EngineOptions.MemoryBudget]) cannot supply what a statement needs: at
// admission, once [EngineOptions.MemoryAdmissionWait] has passed, or during
// execution, at once. It is transient — the same statement can succeed once
// other statements release their memory — and the Bolt server reports it as
// Neo.TransientError.General.MemoryPoolOutOfMemoryError. A write that fails
// with it is rolled back completely. Matchable with [errors.Is].
var ErrMemoryPoolExhausted = memtrack.ErrPoolExhausted

// ErrStatementMemoryExceeded is returned when one statement needs more memory
// than [EngineOptions.MaxStatementMemory] allows. The same statement over the
// same data fails the same way, so it is a client error: the Bolt server reports
// it as Neo.ClientError.General.TransactionOutOfMemoryError. A write that fails
// with it is rolled back completely. Matchable with [errors.Is].
var ErrStatementMemoryExceeded = memtrack.ErrStatementExceeded

// defaultMemoryAdmissionWait is the admission wait applied when
// [EngineOptions.MemoryAdmissionWait] is zero. Five seconds follows ClickHouse's
// bounded overcommit wait (src/Common/OvercommitTracker.cpp at d7dc812c).
const defaultMemoryAdmissionWait = 5 * time.Second

// GlobalMaxResultBytesUnlimited is the explicit opt-out sentinel for
// [EngineOptions.GlobalMaxResultBytes]: set the field to this value to disable
// the engine-wide aggregate ceiling. It is distinct from the zero value, which
// selects the GOMEMLIMIT-derived default (see [EngineOptions.GlobalMaxResultBytes]).
const GlobalMaxResultBytesUnlimited int64 = -1

// globalMemChargeChunk is the granularity at which [Result.materialize] flushes
// its estimated size to the shared engine counter. Charging every row would
// contend a single atomic across every concurrent materialising query on the hot
// read path; charging in ~1 MiB chunks bounds both the atomic traffic and the
// worst-case overshoot beyond the ceiling to one chunk per in-flight query.
const globalMemChargeChunk int64 = 1 << 20 // 1 MiB

// globalMemBudget is the engine-wide running total of estimated bytes held by
// concurrently-materialised results, bounded by limit. A single instance is
// shared by every [Result] the engine produces, so it spans all connections of a
// Bolt server that share one engine. It is safe for concurrent use; limit is
// immutable after construction and used is atomic. A nil *globalMemBudget, or one
// with limit <= 0, disables the ceiling.
type globalMemBudget struct {
	limit int64
	used  atomic.Int64
}

// charge adds n to the running total and reports whether the ceiling is now
// exceeded. The caller must still [globalMemBudget.release] n even when this
// returns true, so the counter stays balanced. A no-op returning false when the
// budget is disabled.
func (b *globalMemBudget) charge(n int64) bool {
	if b == nil || b.limit <= 0 || n <= 0 {
		return false
	}
	return b.used.Add(n) > b.limit
}

// release returns n bytes to the budget when a result closes.
func (b *globalMemBudget) release(n int64) {
	if b == nil || b.limit <= 0 || n <= 0 {
		return
	}
	b.used.Add(-n)
}

// resolveGlobalMaxResultBytes maps the public [EngineOptions.GlobalMaxResultBytes]
// value to the engine-internal ceiling (0 = unlimited):
//
//   - 0 (the zero value)               → the GOMEMLIMIT-derived default: half of
//     the Go soft memory limit when the operator has set one (via GOMEMLIMIT or
//     [runtime/debug.SetMemoryLimit]), else [DefaultGlobalMaxResultBytes]. Tying
//     the default to the operator's own declared memory budget gives protection
//     scaled to that budget precisely when one exists; when none does, the
//     absolute default applies rather than no ceiling at all.
//   - [GlobalMaxResultBytesUnlimited]  → 0 (unlimited, the explicit opt-out)
//   - a positive value                 → used verbatim (bytes)
func resolveGlobalMaxResultBytes(opt int64) int64 {
	return resolveGlobalMaxResultBytesReserved(opt, 0)
}

// resolveGlobalMaxResultBytesReserved is [resolveGlobalMaxResultBytes] for an
// engine over a store with a page cache of pageCacheBytes (0 for none). When
// the default is derived from a cgroup bound rather than from GOMEMLIMIT, the
// bound is memlimit.Remaining(pageCacheBytes): the arena is an anonymous
// mapping outside the Go heap that occupies the same process memory (sprint
// 382 D17a, task 3449), so it is subtracted, which can only lower the
// ceiling. A page cache at or above the bound leaves no memory for results:
// the ceiling is then 1 byte, so every result is refused with a typed error
// instead of the fixed default raising the ceiling above the container.
func resolveGlobalMaxResultBytesReserved(opt, pageCacheBytes int64) int64 {
	switch {
	case opt == GlobalMaxResultBytesUnlimited:
		return 0
	case opt > 0:
		return opt
	default: // zero value → derive from the Go soft memory limit, if any
		lim := debug.SetMemoryLimit(-1) // read-only: -1 returns the current limit
		if lim > 0 && lim < math.MaxInt64 {
			return lim / 2
		}
		// No soft memory limit to derive from. This branch used to return 0, i.e.
		// no engine-wide ceiling, which is the state of any process that has not
		// set GOMEMLIMIT — see [DefaultGlobalMaxResultBytes].
		//
		// It then returned the fixed constant unconditionally, and inside a
		// container capped BELOW that constant a ceiling larger than the whole
		// container is no ceiling at all: the kernel's OOM killer binds first, so
		// the process dies where it should have returned a typed error (rmp #2421).
		// A cgroup limit, when there is one, is a real bound on this process and
		// takes precedence — but only ever to LOWER the ceiling, never to raise it
		// above what an unconstrained host already gets.
		if avail, ok := memlimit.Remaining(pageCacheBytes); ok {
			if pageCacheBytes > 0 && avail/2 == 0 {
				return 1
			}
			return globalCeilingFromAvailable(avail)
		}
		return DefaultGlobalMaxResultBytes
	}
}

// globalCeilingFromAvailable derives the engine-wide result ceiling from a bound
// on the memory this process may use, keeping the same one-half fraction the
// GOMEMLIMIT branch uses.
//
// It is a separate function so the derivation can be tested against injected
// limits rather than against whatever the host running the tests happens to
// report — which is neither deterministic nor, on a developer machine,
// constrained at all.
//
// It may only ever LOWER the ceiling. A bound larger than twice the fixed default
// says nothing new: the default already survives on any host that big, and
// raising it there would widen an aggregate bound that exists to be narrow.
func globalCeilingFromAvailable(avail int64) int64 {
	if half := avail / 2; half > 0 && half < DefaultGlobalMaxResultBytes {
		return half
	}
	return DefaultGlobalMaxResultBytes
}

// DefaultGlobalMaxResultBytes is the engine-wide result-byte ceiling applied when
// [EngineOptions.GlobalMaxResultBytes] is left at zero AND the process has no Go
// soft memory limit to derive one from.
//
// The per-query budget is finite by default ([DefaultMaxResultBytes], 1 GiB), but
// a per-query bound says nothing about the sum: N concurrent clients each staying
// inside their own 1 GiB may still materialise N GiB, and the engine-wide ceiling
// is the only bound that governs that. Because the GOMEMLIMIT derivation above
// yields nothing when no memory limit is set — the Go runtime's default state —
// that ceiling was absent in the commonest deployment, so the aggregate was
// bounded only by the concurrency the caller admitted. Under the extreme
// concurrency this module targets, the aggregate is the bound that matters.
//
// The value is 4 GiB: 4x the per-query default, so a workload that legitimately
// runs several large results concurrently is unaffected, while a fleet of
// concurrent large-result queries is bounded. A deployment that sets GOMEMLIMIT
// keeps the derived half and is unaffected; [GlobalMaxResultBytesUnlimited]
// remains the explicit opt-out.
const DefaultGlobalMaxResultBytes int64 = 4 << 30 // 4 GiB

// MaxCollectItemsUnlimited is the explicit opt-out sentinel for
// [EngineOptions.MaxCollectItems]: set the field to this value to disable the
// per-group element budget entirely and allow an unbounded buffering aggregator
// (collect / percentile). It is distinct from the zero value, which selects
// [funcs.DefaultMaxCollectItems]. Use it only when memory is bounded by another
// means, because an unbounded `collect(n)` over a whole-graph scan then
// materialises every value into one list under the graph's visibility barrier.
const MaxCollectItemsUnlimited = -1

// RunInTxAny executes a write query with params expressed as map[string]any,
// automatically converting Go native types to [expr.Value]. See [BindParams].
func (e *Engine) RunInTxAny(ctx context.Context, query string, params map[string]any) (*Result, error) {
	converted, err := BindParams(params)
	if err != nil {
		return nil, err
	}
	return e.RunInTx(ctx, query, converted)
}

// ErrUnsupportedParamType is the sentinel wrapped by [BindParams] when a
// parameter value's Go type cannot be converted to an [expr.Value] (for
// example, a Bolt Point Struct sent as a raw parameter). It is a
// CLIENT fault — the request carried a value the engine cannot bind — so a
// front-end can classify it via [errors.Is] and map it to the appropriate
// client-error status (the Bolt server maps it to
// Neo.ClientError.Statement.TypeError). The wrapped message names only the
// offending Go type, which is the caller's own input and discloses nothing
// about internal server state.
var ErrUnsupportedParamType = errors.New("cypher: unsupported parameter type")

// ErrParamNestedTooDeep is the sentinel wrapped by [BindParams] when a parameter
// nests lists or maps deeper than [maxParamBindDepth]. Like
// [ErrUnsupportedParamType] it is a CLIENT fault — the request carried a value the
// engine will not bind — and a front-end classifies it via [errors.Is]. The Bolt
// server maps it to Neo.ClientError.Statement.ArgumentError: the payload decoded
// correctly and the statement was dispatched, so what is wrong is the statement's
// ARGUMENT, not the form of the request (rmp #2570).
//
// It is deliberately NOT the packstream wire nesting cap, which is a separate and
// much higher bound enforced during decode, before a message reaches a session at
// all. The two are different limits at different layers and answer differently by
// design.
var ErrParamNestedTooDeep = errors.New("nested deeper than the supported limit")

// BindParams converts a map[string]any to map[string]expr.Value using the
// following type mapping:
//
//   - nil, and a nil pointer     → expr.Null
//   - bool                       → expr.BoolValue
//   - int, int8, int16, int32, int64 → expr.IntegerValue
//   - uint, uint8, uint16, uint32, uint64 → expr.IntegerValue (a uint or uint64 above
//     math.MaxInt64 wraps to a negative int64)
//   - float32, float64           → expr.FloatValue
//   - string                     → expr.StringValue
//   - a named type whose underlying type is one of the scalars above (for
//     example `type Label string`) → the same value as its underlying type
//   - time.Time                  → expr.DateTimeValue, keeping the instant and
//     the location (the monotonic clock reading is dropped)
//   - time.Duration              → expr.DurationValue of seconds and nanoseconds
//   - expr.Value (including the expr temporal values the engine returns) →
//     passed through unchanged
//   - any slice or array, []any included → expr.ListValue (recursively converted)
//   - any map with string keys, map[string]any included → expr.MapValue
//     (recursively converted)
//   - a non-nil pointer          → the value it points to
//
// Returns an error wrapping [ErrUnsupportedParamType] for any other value: a
// slice or array of a uint8-kind element, []byte and [N]byte included (Cypher
// has no bytes value), a map whose key type is not a
// string kind, and a channel, function, struct (other than time.Time),
// complex number, uintptr or unsafe pointer. Returns an error wrapping
// [ErrParamNestedTooDeep] when containers or pointers nest more than 32 levels.
func BindParams(params map[string]any) (map[string]expr.Value, error) {
	if len(params) == 0 {
		return nil, nil
	}
	out := make(map[string]expr.Value, len(params))
	for k, v := range params {
		converted, err := bindAny(v)
		if err != nil {
			// A DEPTH refusal is reported without the accumulated path. Every other
			// bind error names the position that offended — which element of which
			// list carried the wrong type — and that position is what makes it
			// actionable. For a depth refusal the path IS the depth, so carrying it
			// restates the same limit once per level: measured 405 bytes for a
			// 33-deep map chain, of which 396 were `map["k"]:` framing, all of it
			// forwarded to the client because a ClientError code bypasses the
			// sanitiser (rmp #2570). The key and the limit are the whole actionable
			// content.
			//
			// The "cypher: ArgumentError." prefix is what the Bolt layer classifies
			// on — the module's TCK-pinned convention for an engine error that
			// carries its own category (bolt/server/errors.go) — so this message
			// shape is load-bearing, not decoration.
			if errors.Is(err, ErrParamNestedTooDeep) {
				return nil, fmt.Errorf("cypher: ArgumentError.ParameterNestedTooDeep: parameter %q is %w of %d levels",
					k, ErrParamNestedTooDeep, maxParamBindDepth)
			}
			return nil, fmt.Errorf("cypher: BindParams: key %q: %w", k, err)
		}
		out[k] = converted
	}
	return out, nil
}

// bindAny converts a single Go value to an expr.Value.
// Numeric types (int*, uint*, float*) are handled by bindNumeric.
func bindAny(v any) (expr.Value, error) { return bindAnyDepth(v, 0) }

// bindAnyDepth is [bindAny] carrying the nesting depth. Every recursion in the
// parameter binder passes through here so the bound applies to the concrete
// []any / map[string]any paths as well as to the reflected ones — a parameter is
// external input, and only one of the two paths being bounded would leave the
// class open through the other.
func bindAnyDepth(v any, depth int) (expr.Value, error) {
	if depth > maxParamBindDepth {
		return nil, ErrParamNestedTooDeep
	}
	if v == nil {
		return expr.Null, nil
	}
	switch t := v.(type) {
	case expr.Value:
		return t, nil
	case bool:
		return expr.BoolValue(t), nil
	case string:
		return expr.StringValue(t), nil
	case time.Time:
		// A Go time.Time is a zoned instant: DateTime, as the official drivers map
		// it (rmp #2200). Round(0) drops the monotonic reading, which is process
		// local and would make two equal instants compare unequal.
		return expr.DateTimeValue{T: t.Round(0)}, nil
	case time.Duration:
		// Matched before the reflection fallback, which would otherwise bind this
		// named int64 as an INTEGER of nanoseconds.
		return expr.NewDuration(0, 0, int64(t/time.Second), int32(t%time.Second)), nil
	case []any:
		list := make(expr.ListValue, len(t))
		for i, elem := range t {
			converted, err := bindAnyDepth(elem, depth+1)
			if err != nil {
				return nil, fmt.Errorf("list[%d]: %w", i, err)
			}
			list[i] = converted
		}
		return list, nil
	case map[string]any:
		m := make(expr.MapValue, len(t))
		for k, elem := range t {
			converted, err := bindAnyDepth(elem, depth+1)
			if err != nil {
				return nil, fmt.Errorf("map[%q]: %w", k, err)
			}
			m[k] = converted
		}
		return m, nil
	default:
		if num, ok := bindNumeric(v); ok {
			return num, nil
		}
		return bindReflect(v, depth)
	}
}

// maxParamBindDepth bounds the nesting bindReflect will follow. A parameter is
// external input, and this module has already had to fix one stack overflow
// reached through deeply nested values, so the recursion is bounded and reports
// a typed error rather than growing the stack until the runtime kills the
// process. The limit is far above any realistic parameter: the deepest shape in
// common use is a list of maps of lists, at depth 3.
const maxParamBindDepth = 32

// bindReflect is [bindAny]'s fallback for the container types the type switch
// cannot enumerate (rmp #2219). Before it, BindParams accepted []any and
// map[string]any but rejected every TYPED slice and map — so []string, []int and
// []map[string]any were all "unsupported parameter type", which is a sharp edge
// for a Go library: those are the shapes a Go caller naturally holds, and
// `UNWIND $rows AS r` — the idiom every driver's documentation teaches for bulk
// work — needs []map[string]any specifically. Callers had to hand-box into
// []any first.
//
// Slices become [expr.ListValue] and string-keyed maps become [expr.MapValue],
// recursively, so arbitrary typed nestings bind. depth bounds that recursion.
//
// # Why []byte is still rejected
//
// Bolt has a distinct Bytes wire type, and expr has no value kind for it.
// Binding []byte as a list of integers would bind SOMETHING, but it would not
// round-trip: a driver that sent Bytes would read back a list. Accepting it on
// those terms is worse than rejecting it, because the failure would move from a
// clear error at bind time to a silent type change at the far end. Giving
// GoGraph a real bytes value is a type-system change and is tracked separately.
func bindReflect(v any, depth int) (expr.Value, error) {
	if depth > maxParamBindDepth {
		return nil, ErrParamNestedTooDeep
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		// []byte is deliberately NOT bound; see the note above.
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return nil, fmt.Errorf("%w %T (Bolt Bytes has no expr value kind; pass a []any of integers if a list is what you mean)", ErrUnsupportedParamType, v)
		}
		list := make(expr.ListValue, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			elem, err := bindReflectElem(rv.Index(i), depth+1)
			if err != nil {
				return nil, fmt.Errorf("list[%d]: %w", i, err)
			}
			list[i] = elem
		}
		return list, nil
	case reflect.Map:
		if rv.Type().Key().Kind() != reflect.String {
			return nil, fmt.Errorf("%w %T (a Cypher map needs string keys)", ErrUnsupportedParamType, v)
		}
		m := make(expr.MapValue, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			elem, err := bindReflectElem(iter.Value(), depth+1)
			if err != nil {
				return nil, fmt.Errorf("map[%q]: %w", iter.Key().String(), err)
			}
			m[iter.Key().String()] = elem
		}
		return m, nil
	case reflect.Pointer:
		if rv.IsNil() {
			return expr.Null, nil
		}
		return bindReflectElem(rv.Elem(), depth+1)
	// A named scalar type (`type Label string`, `type Score float32`) binds as its
	// underlying type (rmp #2200). The concrete type switch in [bindAnyDepth] only
	// matches the unnamed types, so these arrive here.
	case reflect.Bool:
		return expr.BoolValue(rv.Bool()), nil
	case reflect.String:
		return expr.StringValue(rv.String()), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return expr.IntegerValue(rv.Int()), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return expr.IntegerValue(int64(rv.Uint())), nil // documented wrap, as for the unnamed uint64
	case reflect.Float32, reflect.Float64:
		return expr.FloatValue(rv.Float()), nil
	default:
		return nil, fmt.Errorf("%w %T", ErrUnsupportedParamType, v)
	}
}

// bindReflectElem binds one reflected element, routing back through [bindAny] so
// the fast concrete-type switch still serves every element it can and only
// genuinely unknown containers pay for reflection.
func bindReflectElem(rv reflect.Value, depth int) (expr.Value, error) {
	if depth > maxParamBindDepth {
		return nil, ErrParamNestedTooDeep
	}
	if !rv.IsValid() {
		return expr.Null, nil
	}
	// An interface element (the []any / map[string]any case) must be unwrapped
	// before Interface(), or every element looks like the interface type.
	if rv.Kind() == reflect.Interface {
		if rv.IsNil() {
			return expr.Null, nil
		}
		rv = rv.Elem()
	}
	iv := rv.Interface()
	if iv == nil {
		return expr.Null, nil
	}
	switch t := iv.(type) {
	case expr.Value:
		return t, nil
	case bool:
		return expr.BoolValue(t), nil
	case string:
		return expr.StringValue(t), nil
	}
	if num, ok := bindNumeric(iv); ok {
		return num, nil
	}
	return bindAnyDepth(iv, depth)
}

// bindNumeric converts Go numeric primitives to expr.Value.
// Returns (value, true) on match, (nil, false) if v is not a numeric type.
func bindNumeric(v any) (expr.Value, bool) {
	switch t := v.(type) {
	case int:
		return expr.IntegerValue(int64(t)), true
	case int8:
		return expr.IntegerValue(int64(t)), true
	case int16:
		return expr.IntegerValue(int64(t)), true
	case int32:
		return expr.IntegerValue(int64(t)), true
	case int64:
		return expr.IntegerValue(t), true
	case uint:
		return expr.IntegerValue(int64(t)), true // intentional truncation documented
	case uint8:
		return expr.IntegerValue(int64(t)), true
	case uint16:
		return expr.IntegerValue(int64(t)), true
	case uint32:
		return expr.IntegerValue(int64(t)), true
	case uint64:
		return expr.IntegerValue(int64(t)), true // intentional truncation documented
	case float32:
		return expr.FloatValue(float64(t)), true
	case float64:
		return expr.FloatValue(t), true
	default:
		return nil, false
	}
}

// planCacheEntry is the value stored in [Engine.cache] for a successfully
// parsed query. It bundles the translated logical plan with the semantic
// analyser's verdict so that both lookups (the plan, semaCheckCached) hit a
// single cache slot.
//
// The semaErr field is non-nil when [sema.Analyse] reported violations;
// callers consult it before plan execution to short-circuit with a typed
// [*sema.SemanticError]. The logical plan is still cached even when semaErr
// is non-nil so that [Engine.Explain] can render the plan tree for
// diagnostic purposes without re-parsing.
type planCacheEntry struct {
	plan    ir.LogicalPlan
	semaErr *sema.SemanticError
	// literalSensitive is set when the entry's key is a [parser.StripLiterals]
	// rewrite that may NOT be shared by the statements rewriting to it: the
	// rewrite failed to compile (compileErr), or [parser.AutoParamsAdmitted]
	// refused a placeholder position (rmp #2399; design
	// docs/design-plan-cache-literal-extraction.md §1.1). A statement whose
	// rewrite hits such an entry is keyed and compiled on its RAW text instead,
	// so the decision is taken once per shape. The rest of the entry is still the
	// compilation of its own key text, which is what a caller whose query IS that
	// text gets. Written before publication and never again.
	literalSensitive bool
	// compileErr is the error compiling the key text produced, on a
	// literalSensitive entry stored because the rewrite did not compile. plan is
	// nil on such an entry, and it is never returned as an entry.
	compileErr error
	// planMode records the EXPLAIN / PROFILE prefix the statement was written
	// with, as the GRAMMAR recognised it (rmp #2721). It is a property of the
	// statement rather than of the plan, and it lives on the entry because the
	// entry is the one thing every execution path already holds after parsing —
	// so no path can execute a prefixed statement without having seen it.
	//
	// It does not contaminate the cache: entries are keyed on query TEXT, so
	// "MATCH (n) RETURN n" and "EXPLAIN MATCH (n) RETURN n" are different keys
	// with different entries, and the plan under each is byte-identical because
	// the prefix produces no AST node. See cypher/plan_prefix.go.
	planMode parser.PlanMode
	// paramTypes memoises sema.InferParamTypesWithResolver(plan, …) — the
	// per-parameter type inference. It depends on the plan AND the index schema,
	// so it is valid only while this entry lives; every schema mutation
	// (CREATE/DROP INDEX|CONSTRAINT) calls [Engine.ClearPlanCache], dropping the
	// entry and forcing a recompute on the next miss. nil for parameter-less
	// queries (len(paramRefs) == 0), where the inference is the empty map anyway.
	paramTypes map[string]expr.Kind
	paramRefs  []string // parameter names referenced by the query, collected at parse time
	// notifications are out-of-band advisories computed once at parse time and
	// attached to every Result for this query (e.g. a Cartesian-product warning,
	// #1483). nil when the query produces none.
	notifications []Notification
	// hints are the statement's validated USING hints (rmp #2165), and hintJoins
	// the join Selections prepareHints built for its JOIN hints; nil when the
	// statement carries none. Each build tracks which ones a path honoured.
	hints     []planHint
	hintJoins map[*ir.Selection]int
	// hintErr is the statement's invalid-hint error (a *HintError wrapping
	// ErrInvalidHint), returned when it runs, after any semantic error.
	hintErr error
	// reorderCandidates memoises the structurally-qualifying, ORDER-SAFE
	// disjoint-component reorder points (#2091) — a pure function of the immutable
	// plan, computed once at entry creation. The per-query read-path build applies
	// the live cardinality gate (computeReorderSwaps) to just these candidates,
	// so a query with no disjoint Cartesian pays nothing at build time. nil when
	// the query has no candidate.
	reorderCandidates []*ir.Apply
	// pushedSeekHints is the set of Selections that foldBoundSeekKeys ADDED to the
	// inner arm of an Apply as a seek hint (#2182/#2183). Each one is strictly
	// IMPLIED by the Selection retained above the Apply, so when no seek claims it
	// the build drops it instead of evaluating it: for a key SET the hint is a
	// k-term disjunction, and leaving it behind would cost Θ(k·N) predicate
	// evaluations for no change in the result. Pure function of the plan, so
	// memoised here; whether a seek claims it is decided per query at build time.
	pushedSeekHints map[*ir.Selection]bool
	// anchorSwapCandidates memoises the structurally-qualifying, ORDER-SAFE
	// single-edge anchor sites (#2090) — a pure function of the immutable plan,
	// computed once at entry creation. The per-query read-path build applies the
	// live count-store cost gate (computeAnchorSwaps) to just these sites, so a
	// query with no single-edge pattern pays nothing at build time. nil when the
	// query has no candidate.
	anchorSwapCandidates []anchorSite
	// pruneVLE memoises the variable-length expands that may use the
	// endpoint-pruning traversal (rmp #2164) — a pure function of the immutable
	// plan, computed once at entry creation. nil when none qualifies.
	pruneVLE map[*ir.VarLengthExpand]bool
	// containsWrite memoises [ir.ContainsWrite] on this plan — whether the query
	// mutates the graph, which is what decides whether [Engine.Run] rejects it. It
	// is the same class as the fields above (a pure function of the immutable plan,
	// computed once at entry creation), and it is here because the walk is NOT
	// free: ContainsWrite descends through [ir.LogicalPlan.Children], and every
	// implementation of Children builds a fresh slice, so the check cost one heap
	// allocation per plan node on EVERY execution of an already-cached plan.
	//
	// Measured on bench/contention's cypher-read-label-small
	// ("MATCH (n:N) RETURN count(n)", whose plan has three nodes) with
	// -memprofilerate=1: 3 of the 4 allocations the read path made BEFORE it even
	// opened its snapshot were these Children slices, out of 33 for the whole read
	// (rmp #2693). The cost grows with plan size, so a wide plan paid more.
	//
	// A bool needs no lazy filling and no concurrency argument beyond the entry's
	// own: it is written before loadOrStore publishes the entry, and never again.
	containsWrite bool
	// inTx is the statement's `CALL { … } IN TRANSACTIONS` node (rmp #3201), or
	// nil when it has none. Computed once at entry creation, like containsWrite;
	// every entry point but the autocommit write path refuses a non-nil one.
	inTx *ir.CallSubquery
	// memRetains memoises [planRetainsMemory] (rmp #3378): whether executing the
	// plan can retain memory that grows with its input, which makes every
	// execution accounted by the statement memory pool. Computed once at entry
	// creation, like containsWrite.
	memRetains bool
	// memBigResult is set once an execution of a plan that retains nothing
	// materialised a large result ([learnResultSize]); from then on its
	// executions are accounted too. memPeak is the peak the previous accounted
	// execution reached, the reservation the next one is admitted with
	// ([Engine.beginStmtMemory]). Both are written by concurrent executions, so
	// they are atomic; a lost update only makes one admission less informed.
	memBigResult atomic.Bool
	memPeak      atomic.Int64
	// scalarUse memoises [analyseNodeScalarUse] across executions of this plan
	// (rmp #2383). It is the same class as the four fields above — a pure function
	// of the immutable plan — but it is filled LAZILY rather than at entry
	// creation, and that difference is deliberate.
	//
	// Eager population would have to walk the plan and predict which expressions
	// the build will analyse, duplicating knowledge that lives in the builder; a
	// position missed by that walk is silently never memoised. Filling it from the
	// build's own call sites cannot drift.
	//
	// It is therefore the one field that is written after loadOrStore, which is
	// why it is a [nodeScalarUseMemo] rather than a plain map — see that type for
	// the concurrency argument and for the ceiling that keeps it bounded. Every
	// value it holds is immutable once stored, so concurrent readers observe a
	// fully built analysis or none.
	scalarUse nodeScalarUseMemo
	// countVarRewrite memoises [rewriteCountVarToCountStar] across executions of
	// this plan (rmp #2693). Filled lazily from the build's own call site for the
	// same reason scalarUse is: predicting which aggregation nodes the build will
	// reach would duplicate knowledge that lives in the builder. See
	// [countVarRewriteMemo].
	countVarRewrite countVarRewriteMemo
	// layouts memoises the build's row-layout snapshots across executions of this
	// plan (rmp #3097). Filled lazily from the build's own call sites, like
	// scalarUse; see [layoutMemo] for the concurrency contract.
	layouts layoutMemo
	// accessPaths memoises, per Selection, that no registered index can serve it,
	// keyed on the index catalog's epoch (rmp #3099). See [accessPathMemo].
	accessPaths accessPathMemo
	// minLabelResiduals holds the min-label re-anchor's residual label predicates
	// per Selection, so the predicate is one stable pointer across executions
	// (rmp #2390). See [minLabelResidualMemo].
	minLabelResiduals minLabelResidualMemo
	// unreadRels memoises the Expand nodes of plan whose relationship column
	// nothing reads (rmp #3334). See [unreadRelMemo].
	unreadRels unreadRelMemo
	// idLists memoises the collected lists of plan that may carry node ids (rmp
	// #3335). See [idListMemo].
	idLists idListMemo
}

// nodeScalarUseMemo memoises [analyseNodeScalarUse] per AST expression for the
// lifetime of one [planCacheEntry].
//
// # Why it exists
//
// The analysis is a pure function of an immutable [ast.Expression], yet it ran on
// EVERY execution at three build sites. Measured on
// examples/35_mvcc_mixed_workload (an indexed point lookup at ~780k ops/s), it was
// 18.63% of all heap allocation in the process — it builds a map plus two sets per
// node variable, and then the build throws the whole thing away when the query
// ends. Memgraph derives the analogous per-plan fact once at plan construction and
// reuses it for every execution served from that plan
// (src/query/cypher_query_interpreter.hpp: "A pure function of the plan, so it is
// derived once at construction and reused … every time this plan is served").
//
// # Concurrency
//
// Safe for concurrent use. A [planCacheEntry] is shared by every concurrent
// execution of the same query text, so this is a read-mostly cache reached from
// many goroutines: [sync.Map] is used because after the first execution there are
// no more stores at all, and its read path is then an atomic load with no lock.
//
// Two properties make sharing sound, and both are load-bearing:
//
//   - Stores go through LoadOrStore, so every caller for a given expression
//     receives the SAME analysis. A concurrent double-compute wastes one analysis
//     and stores one of them; it cannot produce two divergent answers, because the
//     function is pure.
//   - A stored analysis is IMMUTABLE. No consumer writes to the returned map, to a
//     *nodeScalarUse in it, or to the sets inside one — the same invariant rmp
//     #2386 already relies on when it hands presenceMaps to concurrent row workers
//     without synchronisation. A consumer that mutated one would now corrupt every
//     later execution of the query, so [TestNodeScalarUseMemoValueIsNotMutated]
//     pins it.
//
// # Bound — and why an explicit ceiling is REQUIRED, not belt-and-braces
//
// The obvious argument is that the table is bounded by the number of distinct
// expressions in one query, since every execution of one cached plan runs the same
// build over the same plan. **That argument is false, and assuming it would make
// this an unbounded cache.** A build path that synthesises a FRESH ast node on
// every execution hands it straight to the analyser: the single-edge anchor swap
// builds one in anchor_swap_plan.go and wraps it in a fresh ir.Selection reached
// through the ordinary Selection build. (The min-label re-anchor did the same until
// rmp #2390 made its residual one pointer per plan; see [minLabelResidualMemo].)
//
// For such a shape a pointer key can never hit, so each execution would add an
// entry for as long as the plan stayed cached. [scalarUseMemoMaxEntries] is the
// ceiling that makes that impossible: past it the memo stops storing and simply
// answers from the live analysis, which is exactly today's behaviour. Bounded also
// by the entry's own lifetime — the table is dropped with the entry, including by
// ClearPlanCache on any schema-changing DDL.
//
// The stable shapes are unaffected: their expressions are read straight off the
// cached IR, so they are stored once, well inside the ceiling, and hit forever.
type nodeScalarUseMemo struct {
	m sync.Map // ast.Expression (always a pointer type) -> *nodeScalarAnalysis

	// entries counts what has been stored, so the ceiling can be enforced without
	// walking the sync.Map (which has no Len). It is only ever incremented, and it
	// may overshoot the ceiling slightly under a concurrent burst of first-time
	// stores — which is harmless: the bound it enforces is a ceiling on unbounded
	// GROWTH, not an exact quota.
	entries atomic.Int64

	// hits and misses exist so a test can prove the memo is CONSULTED rather than
	// merely present — a memo that is populated but never read is invisible to a
	// result-identical differential test. They count only when counting is set,
	// so production never writes them (rmp #3363); counting is set from
	// [Engine.countMemoHitsForTest] before the entry is published, never written
	// after.
	counting bool
	hits     atomic.Int64
	misses   atomic.Int64

	// refs memoises [nodeRefsUse] per expression (rmp #3326), under the same
	// ceiling as m, counted by refsEntries. ast.Expression -> *nodeRefsAnalysis.
	refs        sync.Map
	refsEntries atomic.Int64
	// caseRefs memoises [countCaseRefUse] the same way, counted by
	// caseRefsEntries. ast.Expression -> *nodeRefsAnalysis.
	caseRefs        sync.Map
	caseRefsEntries atomic.Int64
}

// nodeRefsAnalysis is one memoised [nodeRefsUse] result. Immutable once stored.
type nodeRefsAnalysis struct {
	uses map[string]*nodeScalarUse
}

// getRefs returns the memoised [nodeRefsUse] of x, computing and storing it on a
// miss, exactly as [nodeScalarUseMemo.get] does for the scalar-use analysis.
func (m *nodeScalarUseMemo) getRefs(x ast.Expression) map[string]*nodeScalarUse {
	if x == nil {
		return nodeRefsUse(x)
	}
	if v, ok := m.refs.Load(x); ok {
		//nolint:forcetypeassert // the refs cache only ever stores *nodeRefsAnalysis
		return v.(*nodeRefsAnalysis).uses
	}
	uses := nodeRefsUse(x)
	if m.refsEntries.Load() >= scalarUseMemoMaxEntries {
		return uses
	}
	actual, loaded := m.refs.LoadOrStore(x, &nodeRefsAnalysis{uses: uses})
	if !loaded {
		m.refsEntries.Add(1)
	}
	//nolint:forcetypeassert // LoadOrStore returns the value already in the refs cache, which only stores *nodeRefsAnalysis
	return actual.(*nodeRefsAnalysis).uses
}

// getCaseRefs returns the memoised [countCaseRefUse] of x, computing and storing
// it on a miss, exactly as [nodeScalarUseMemo.getRefs] does.
func (m *nodeScalarUseMemo) getCaseRefs(x ast.Expression) map[string]*nodeScalarUse {
	if x == nil {
		return countCaseRefUse(x)
	}
	if v, ok := m.caseRefs.Load(x); ok {
		//nolint:forcetypeassert // the case-refs cache only ever stores *nodeRefsAnalysis
		return v.(*nodeRefsAnalysis).uses
	}
	uses := countCaseRefUse(x)
	if m.caseRefsEntries.Load() >= scalarUseMemoMaxEntries {
		return uses
	}
	actual, loaded := m.caseRefs.LoadOrStore(x, &nodeRefsAnalysis{uses: uses})
	if !loaded {
		m.caseRefsEntries.Add(1)
	}
	//nolint:forcetypeassert // LoadOrStore returns the value already in the case-refs cache, which only stores *nodeRefsAnalysis
	return actual.(*nodeRefsAnalysis).uses
}

// countCaseRefUseFor routes [countCaseRefUse] of x through the memo on bopts
// when there is one, exactly as [analyseNodeScalarUseFor] does.
func countCaseRefUseFor(bopts *buildOpts, x ast.Expression) map[string]*nodeScalarUse {
	if bopts == nil || bopts.scalarUseMemo == nil {
		return countCaseRefUse(x)
	}
	return bopts.scalarUseMemo.getCaseRefs(x)
}

// nodeRefsUseFor routes [nodeRefsUse] of x through the memo on bopts when there
// is one, exactly as [analyseNodeScalarUseFor] does.
func nodeRefsUseFor(bopts *buildOpts, x ast.Expression) map[string]*nodeScalarUse {
	if bopts == nil || bopts.scalarUseMemo == nil {
		return nodeRefsUse(x)
	}
	return bopts.scalarUseMemo.getRefs(x)
}

// scalarUseMemoMaxEntries is the ceiling on entries in one [nodeScalarUseMemo].
//
// It exists because a build path synthesises a fresh predicate per execution
// (see [nodeScalarUseMemo]), so the table would otherwise grow with the execution
// count. 256 is chosen to sit far above the number of distinct expressions any
// realistic single query analyses — the shapes measured for rmp #2383 store
// between 1 and 4 — while capping the worst case at a few hundred small maps per
// cached plan.
const scalarUseMemoMaxEntries = 256

// nodeScalarAnalysis is one memoised [analyseNodeScalarUse] result: the pair it
// returns, kept together so a single map lookup answers both. Immutable once
// stored in a [nodeScalarUseMemo].
type nodeScalarAnalysis struct {
	uses    map[string]*nodeScalarUse
	bailout bool
}

// get returns the memoised analysis of x, computing and storing it on a miss.
//
// The (uses, bailout) pair is returned RAW, exactly as [analyseNodeScalarUse]
// produced it: the three call sites apply different gates to a bailout — two null
// the analysis outright, the projection builder folds it together with
// needsWholeNode — so the memo must not pre-apply any of them.
func (m *nodeScalarUseMemo) get(x ast.Expression) (map[string]*nodeScalarUse, bool) {
	if x == nil {
		// Not memoised: a nil expression is not a valid map key here and the
		// analysis of one is trivially empty.
		return analyseNodeScalarUse(x)
	}
	if v, ok := m.m.Load(x); ok {
		if m.counting {
			m.hits.Add(1)
		}
		//nolint:forcetypeassert // the analysis cache is unexported and only ever stores *nodeScalarAnalysis
		a := v.(*nodeScalarAnalysis)
		return a.uses, a.bailout
	}
	if m.counting {
		m.misses.Add(1)
	}
	uses, bailout := analyseNodeScalarUse(x)
	if m.entries.Load() >= scalarUseMemoMaxEntries {
		// Ceiling reached: answer from the live analysis and store nothing. This is
		// the path a per-execution synthesised predicate settles into, and it is
		// exactly the behaviour that preceded the memo.
		return uses, bailout
	}
	actual, loaded := m.m.LoadOrStore(x, &nodeScalarAnalysis{uses: uses, bailout: bailout})
	if !loaded {
		m.entries.Add(1)
	}
	//nolint:forcetypeassert // LoadOrStore returns the value already in the analysis cache, which only stores *nodeScalarAnalysis
	a := actual.(*nodeScalarAnalysis)
	return a.uses, a.bailout
}

// analyseNodeScalarUseFor routes the analysis of x through the memo on bopts when
// there is one, and calls [analyseNodeScalarUse] directly when there is not.
//
// The fallback is not dead code: buildOpts is also built on paths that have no
// plan-cache entry to memoise against — the plan-rendering paths and the write
// path's own builder — and those must keep working, just without the memo.
func analyseNodeScalarUseFor(bopts *buildOpts, x ast.Expression) (map[string]*nodeScalarUse, bool) {
	if bopts == nil || bopts.scalarUseMemo == nil {
		return analyseNodeScalarUse(x)
	}
	return bopts.scalarUseMemo.get(x)
}

// parseAndAnalyse parses, runs the scope analyser, and translates query into
// a logical plan. The full result (plan + sema verdict) is cached so that
// subsequent calls with the same query string skip every stage above plan
// execution.
//
// A non-nil error is returned only for parse or translation failures, and for a
// fail-stopped engine ([ErrEngineFailStopped]), refused before parsing so that
// every query entry point planning through here refuses too; a semantically
// invalid (but parseable) query yields a cache entry whose semaErr field is set,
// and parseAndAnalyse returns (entry, nil).
func (e *Engine) parseAndAnalyse(query string) (*planCacheEntry, []parser.AutoParam, error) {
	return e.parseAndAnalyseContext(context.Background(), query)
}

// parseAndAnalyseContext is [Engine.parseAndAnalyse] whose parse stops when ctx
// is done (rmp #3205): a cache miss is parsed with [parser.ParseStatementContext],
// and the error then wraps ctx.Err(). A cache hit does not parse and ignores
// ctx. The callers that hold a statement context use this form, [Engine.ExplainCtx]
// included; the EXPLAIN siblings that take none ([Engine.ExplainLogical],
// [Engine.ExplainTable]) use [Engine.parseAndAnalyse].
//
// # Literal extraction (rmp #2399)
//
// The cache is keyed on query text, so a query that inlines a rotating literal
// would miss on every execution and pay a full parse — a miss measured 1.61× the
// latency of a hit (docs/benchmarks/plan-cache-literal-miss-2026-08-10.md).
// [parser.StripLiterals] rewrites the hoistable string and integer literals to
// reserved parameters, collapsing every spelling onto one key, and the returned
// values are bound by [mergeAutoParams] per execution.
//
// A rewrite is shared only when the compilation of its text proved it safe
// ([parser.AutoParamsAdmitted]). Otherwise its entry is a literalSensitive
// marker and the statement is keyed on its raw text, exactly as without
// extraction. Design: docs/design-plan-cache-literal-extraction.md.
//
// Each call records exactly ONE plan-cache hit or miss: the outcome of the
// lookup that finally serves the statement. A lookup that only finds a marker is
// not counted, so the hit ratio describes statements, not probes.
func (e *Engine) parseAndAnalyseContext(ctx context.Context, query string) (*planCacheEntry, []parser.AutoParam, error) {
	if err := e.failStopped(); err != nil {
		return nil, nil, err
	}
	// A store-backed engine first catches up with schema changes made through
	// other engines over the same store (task 3458): one atomic load when
	// there are none.
	e.syncPagedSchema(ctx)
	if !e.literalExtractionOff {
		if stripped, hoisted, ok := parser.StripLiterals(query); ok {
			if v, hit := e.cache.lookup(stripped); hit {
				if !v.literalSensitive {
					e.cache.recordHit()
					return v, hoisted, nil
				}
				return e.rawEntry(ctx, query)
			}
			gen := e.cache.generation()
			entry, err := e.buildPlanCacheEntryContext(ctx, stripped)
			if err != nil {
				if ctx.Err() != nil {
					e.cache.recordMiss()
					return nil, nil, err
				}
				// The rewrite does not compile. Remember that for the shape, then
				// key the statement on its raw text: the scanner may forgo an
				// optimisation, never turn a working query into a failing one.
				e.cache.loadOrStoreAt(stripped, &planCacheEntry{literalSensitive: true, compileErr: err}, gen)
				return e.rawEntry(ctx, query)
			}
			if entry.literalSensitive {
				return e.rawEntry(ctx, query)
			}
			e.cache.recordMiss()
			return entry, hoisted, nil
		}
	}
	return e.rawEntry(ctx, query)
}

// rawEntry returns the entry for query keyed on its own text, compiling it on a
// miss. It records the one hit or miss of [Engine.parseAndAnalyseContext]. An
// entry found under query is the compilation of query itself, so it serves the
// caller even when it is marked literalSensitive — a flag that concerns only
// statements whose REWRITE is that text; one stored because that text did not
// compile returns the same error compiling it again would.
func (e *Engine) rawEntry(ctx context.Context, query string) (*planCacheEntry, []parser.AutoParam, error) {
	if v, hit := e.cache.lookup(query); hit {
		e.cache.recordHit()
		if v.compileErr != nil {
			return nil, nil, v.compileErr
		}
		return v, nil, nil
	}
	e.cache.recordMiss()
	entry, err := e.buildPlanCacheEntryContext(ctx, query)
	return entry, nil, err
}

// buildPlanCacheEntry parses, analyses and translates query, then publishes the
// result under query's own text. It is the cache-miss half of
// [Engine.parseAndAnalyse], split out so the literal-hoisting path can build an
// entry for the rewritten text and fall back to the original when the rewrite
// does not parse.
//
// Concurrent misses on the SAME text are collapsed into one compilation by
// [planBuildGroup]: the first caller compiles, the rest wait and share its
// result. This is a change of who runs the parser, never of what it produces —
// the entry is a pure function of the query text and the index schema, and is
// immutable once published, which is already why the LRU hands one pointer to
// every later caller.
//
// Without it, N goroutines starting together each miss and each parse, and
// those parses are not independent: they contend on the ONE ATN the generated
// ANTLR lexer and parser share process-wide. Measured at rmp #2740, that was a
// median 762.68 s of mutex delay at concurrency 1024 on cypher-read-scan-large,
// out of 762.90 s process-wide; with this collapse it is 0.
func (e *Engine) buildPlanCacheEntry(query string) (*planCacheEntry, error) {
	return e.buildPlanCacheEntryContext(context.Background(), query)
}

// buildPlanCacheEntryContext is [Engine.buildPlanCacheEntry] whose compilation
// parses under ctx. A waiter that shares the compilation does not inherit the
// leader's cancellation: [planBuildGroup.do] makes it compile again under its
// own context.
func (e *Engine) buildPlanCacheEntryContext(ctx context.Context, query string) (*planCacheEntry, error) {
	return e.planBuilds.do(query, e.cache.generation(), func(q string) (*planCacheEntry, error) {
		return e.compilePlanCacheEntryContext(ctx, q)
	})
}

// compilePlanCacheEntry is the body of [Engine.buildPlanCacheEntry], run by
// exactly one goroutine per query text at a time.
func (e *Engine) compilePlanCacheEntry(query string) (*planCacheEntry, error) {
	return e.compilePlanCacheEntryContext(context.Background(), query)
}

// compilePlanCacheEntryContext is [Engine.compilePlanCacheEntry] whose parse
// stops when ctx is done.
func (e *Engine) compilePlanCacheEntryContext(ctx context.Context, query string) (*planCacheEntry, error) {
	// Read before anything below reads the index catalog: the entry is
	// published only if no DDL has cleared the cache since (rmp #2854).
	gen := e.cache.generation()
	astNode, planMode, err := parser.ParseStatementContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("cypher: parse: %w", err)
	}
	semaErr := sema.MapToBolt(sema.Analyse(astNode))
	// A rewritten text is shared by every statement that rewrites to it only if
	// each placeholder sits where the literal's value alone decides the meaning
	// (rmp #2399). A text with no placeholder is admitted trivially.
	literalSensitive := parser.HasAutoParams(query) && !parser.AutoParamsAdmitted(astNode, query)
	paramRefs := sema.CollectParamNames(astNode)
	plan, err := ir.FromAST(astNode)
	if err != nil {
		return nil, fmt.Errorf("cypher: translate: %w", err)
	}
	// USING hints (rmp #2165): validated over the AST, then the plan is prepared
	// so the hinted access paths can see their predicates. An invalid hint is the
	// statement's error, surfaced when it runs, like a semantic error.
	var hints []planHint
	var hintJoins map[*ir.Selection]int
	var hintErr error
	if hs, herr := analyseHints(astNode); herr != nil {
		hintErr = herr
	} else if len(hs) > 0 && semaErr == nil {
		hp := prepareHints(plan, hs)
		plan, hints, hintJoins = hp.plan, hs, hp.joinSels
	}
	// Push a constant-bound key equality into the inner arm of an Apply so a key
	// written as a bound variable — WITH 'x' AS k MATCH (n:L {p: k}) — reaches the
	// index instead of a full label scan (#2182). Done here, once per cached plan,
	// and params-independent by construction: the pass moves the *ast.Parameter
	// node rather than its value, so one cached plan stays correct for every
	// invocation's parameters. See correlated_seek_plan.go.
	pushedSeekHints := foldBoundSeekKeys(plan)
	// Plan-time advisories: a disconnected Cartesian product is surfaced as a
	// notification so an embedder or Bolt driver can warn the user that the
	// query may stream Nᵏ intermediate tuples (#1483). Notifications are out of
	// band and never change the result rows.
	var notifications []Notification
	if note := analyseCartesianProductQuery(astNode); note != nil {
		notifications = []Notification{*note}
	}
	// Memoise the computations the execution path otherwise repeats on every Run:
	// the reorder/anchor-swap candidate sets and, for parameterised queries,
	// InferParamTypes. All are pure functions of the plan (paramTypes additionally
	// of the index schema). The entry is immutable after loadOrStore, so this is
	// safe for concurrent cache readers; paramTypes is invalidated with the entry
	// by ClearPlanCache on any schema-changing DDL. Skipped for
	// semantically-invalid entries, which never reach execution.
	//
	// The hash join's order-safety walk used to be memoised here too. It is gone
	// rather than cached: rmp #2234 proved the substitution order-preserving, so
	// there was nothing left for the walk to decide (#1719 had made it cheap; #2234
	// made it unnecessary).
	var reorderCandidates []*ir.Apply
	var anchorSwapCandidates []anchorSite
	var pruneVLE map[*ir.VarLengthExpand]bool
	var paramTypes map[string]expr.Kind
	if semaErr == nil {
		// Disjoint-component reorder candidates (#2091): the structurally-
		// qualifying, order-safe reorder points. Pure function of the plan, so
		// memoised here; the live cardinality gate runs per query at build time.
		reorderCandidates = collectReorderCandidates(plan)
		// Single-edge anchor-swap candidates (#2090): the structurally-qualifying,
		// order-safe single-edge sites. Pure function of the plan, so memoised
		// here; the live count-store cost gate runs per query at build time.
		anchorSwapCandidates = collectAnchorSwapCandidates(plan)
		// Endpoint-pruning variable-length expands (#2164): structural and
		// order-safe, with no per-query gate, so the memo is the decision.
		pruneVLE = collectPruneVLE(plan)
		if len(paramRefs) > 0 {
			idxMgr := e.idxMgr
			resolve := func(label, property string) (expr.Kind, bool) {
				return indexedPropKind(idxMgr, label, property)
			}
			paramTypes = sema.InferParamTypesWithResolver(plan, resolve)
		}
	}
	entry := &planCacheEntry{
		plan: plan, semaErr: semaErr, paramRefs: paramRefs, notifications: notifications,
		hints: hints, hintJoins: hintJoins, hintErr: hintErr,
		planMode:             planMode,
		reorderCandidates:    reorderCandidates,
		anchorSwapCandidates: anchorSwapCandidates, paramTypes: paramTypes,
		pruneVLE:        pruneVLE,
		pushedSeekHints: pushedSeekHints,
		// Computed OUTSIDE the semaErr == nil guard above, unlike its neighbours: a
		// semantically-invalid entry never reaches execution today, but a memo whose
		// validity depends on a caller's check order is a trap, and this one costs a
		// single plan walk on a cache miss. See [planCacheEntry.containsWrite].
		containsWrite:    ir.ContainsWrite(plan),
		inTx:             ir.FindInTransactions(plan),
		memRetains:       planRetainsMemory(plan),
		literalSensitive: literalSensitive,
	}
	if e.countMemoHitsForTest {
		entry.scalarUse.counting = true
		entry.countVarRewrite.counting = true
		entry.layouts.counting = true
		entry.accessPaths.counting = true
	}
	actual, _ := e.cache.loadOrStoreAt(query, entry, gen)
	return actual, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Result
// ─────────────────────────────────────────────────────────────────────────────

// Result is a forward-only streaming result set returned by [Engine.Run] /
// [Engine.RunInTx]. It wraps [exec.ResultSet] and exposes the same iterator
// contract.
//
// # Lifecycle contract
//
// Every Result returned from a successful Run/RunInTx call MUST be closed
// by the caller via [Result.Close], even if [Result.Err] is non-nil and even
// if the caller stops iterating before exhaustion. Close releases the
// physical operator tree, drains any goroutines spawned by parallel operators,
// commits or rolls back buffered index mutations for write queries, and (for
// WAL-backed engines) fsyncs the WAL or rolls the transaction back.
//
// The typical pattern is:
//
//	res, err := engine.Run(ctx, query, params)
//	if err != nil {
//	    return err
//	}
//	defer res.Close()
//	for res.Next() {
//	    rec := res.Record()
//	    // ... consume rec ...
//	}
//	return res.Err()
//
// # Safety net
//
// Result installs a [runtime.SetFinalizer] that detects callers who forget
// to Close. When the garbage collector reclaims an unclosed Result, the
// finalizer:
//
//  1. Increments the metric "cypher.result.leaked" so operators see the
//     incidence count in their monitoring; and
//  2. Best-effort closes the underlying resources to limit damage on a
//     long-running server.
//
// The finalizer is a fail-stop diagnostic, NOT a substitute for an explicit
// Close. In particular, the finalizer runs at an unpredictable time after
// the leak (it depends on the GC schedule) and CANNOT report errors back to
// the caller. For a write [Result] from [Engine.RunInTx] the WAL transaction
// is already committed (fsynced) or rolled back under the barrier before
// RunInTx returns (#1281), so the store's writer registration is cleared at
// that point — a leaked, unclosed Result leaks only the ResultSet, not the
// write lock. Callers that need predictable resource release MUST still call
// Close themselves.
//
// Result is NOT safe for concurrent use.
type Result struct {
	rs   *exec.ResultSet
	cols []string

	// matRows holds the rows drained at creation (audit gap F3,
	// docs/isolation-design.md). A read drains through one MVCC snapshot and takes
	// no barrier; a write drains inside its bracket, which holds the schema
	// barrier SHARED, and its writes stay invisible to other readers until the
	// transaction's commit record is published. Once materialised the Result
	// serves these buffered rows and holds NO lock while the caller iterates, so a
	// long-open Result can never hold a writer's bracket open. matOn
	// distinguishes a materialised Result (serve matRows) from a raw streaming
	// one (delegate to rs).
	// matRows holds the materialised rows column-oriented (struct-of-arrays):
	// instead of one map[string]Value per row (the dominant allocation on the
	// read path — ~32% of allocs on LDBC IC1, #1499), every row's positional
	// values are copied into a single flat backing slice, sub-sliced per row.
	// The public per-row map is built lazily and reused only when Record() is
	// actually called; a caller that drains positionally (or never reads a row,
	// like a count drain or the Bolt PULL via RowAt) pays no map allocation at
	// all. matRowLen is the per-row width (len(cols)); matRows has length
	// rowCount*matRowLen. recScratch is the single reused map backing Record(),
	// allocated lazily on the first Record() call so a positional/never-read
	// drain pays no map allocation (#1499 follow-up).
	matRows    []expr.Value
	matRowLen  int
	matRecords int // number of materialised rows
	recScratch exec.Record
	matIdx     int

	// matChunk holds the materialised rows column-major and UNBOXED when the plan
	// exposes a columnar producer (a terminal [exec.ColumnarProject] over a
	// scalar-property projection, #1704 P2). Its typed columns are boxed to
	// [expr.Value] lazily at the API boundary ([Result.RowAt]/[Result.Record]/
	// [Result.ValueAt]) — never during the drain — so a query that discards its
	// result (or drains it positionally) never pays the per-cell box that the
	// row-oriented matRows path does. It is nil for the row-oriented drain, which
	// remains the fallback for every non-columnar shape. matChunk and matRows are
	// mutually exclusive; matRecords/matRowLen/matIdx describe both. rowScratch is
	// the reused row buffer [Result.RowAt] boxes a whole chunk row into.
	matChunk   *exec.Chunk
	rowScratch []expr.Value

	// matOn distinguishes a materialised Result from a streaming one; see matRows.
	// It is declared beside the other flags so they share one word.
	matOn bool

	// maxRows, when positive, caps the total number of rows Next() may return.
	// Set from EngineOptions.MaxResultRows at result construction time.
	maxRows  int64
	rowCount int64 // incremented by Next(); never reset
	rowsErr  error // ErrResultRowsExceeded or ErrResultBytesExceeded when a cap trips
	// matErr holds a child-pipeline error captured during the columnar drain
	// ([Result.materializeColumnar]). Unlike rowsErr it does not make Next refuse
	// rows — the rows drained before the error are still served — but it is
	// surfaced by [Result.Err] after the drained prefix, mirroring how the row
	// drain surfaces a mid-drain pipeline error via the underlying ResultSet.
	matErr error

	// maxBytes, when positive, caps the cumulative estimated encoded size of the
	// materialised rows (EngineOptions.MaxResultBytes). It complements maxRows:
	// the row cap bounds the row count, the byte budget bounds the residual
	// wide-row case a high row cap cannot catch. Both are enforced in
	// materialize() under the visibility barrier. rowsErr is shared by both caps
	// (set to ErrResultBytesExceeded when the byte budget trips) because it is the
	// "result was truncated by a bounded-resource guard" signal Next/Err already
	// honour.
	maxBytes int64

	// globalMem is the engine-wide aggregate-memory ceiling shared by every
	// Result of the engine (EngineOptions.GlobalMaxResultBytes, #1842); nil when
	// unlimited. globalCharged is the number of bytes this Result has charged
	// against it during materialisation, released in closeLocked so the shared
	// counter stays balanced across the Result's whole lifetime (charge on
	// materialise, hold while the caller drains, release on Close).
	globalMem     *globalMemBudget
	globalCharged int64

	// mem is the statement memory account the materialisation charges each row
	// to (rmp #3378), bound to the statement's account by the execution path and
	// unbound when the statement is not accounted. The account is returned when
	// the execution call returns, so it bounds the rows while the statement
	// runs; the retained result is bounded by globalMem.
	mem memtrack.Local

	// life is the lifecycle of a STREAMED Result ([Engine.RunStreamed]): the
	// snapshot, operator tree and quota unit the Result reads through while it
	// is iterated, released on exhaustion, on Close or by the finalizer. nil for
	// every materialised Result. streamRows counts the rows delivered, so RowAt
	// can tell the current row; streamBytes accumulates their estimated size for
	// the byte cap, which a streamed Result enforces row by row.
	life        *stmtLife
	streamRows  int64
	streamBytes int64
	// direct is set by [Result.ReadEntitiesDirectly]: Next leaves the current
	// row's entity cells unboxed and the reader validates with CheckRow.
	// entityBytes accumulates what the reader read of them, for the byte cap.
	direct      bool
	entityBytes int64

	// notifications holds the out-of-band plan-time advisories for this query
	// (e.g. a Cartesian-product warning, #1483). They are exposed verbatim via
	// [Result.Notifications] and never affect the rows iterated.
	notifications []Notification

	// counters holds this statement's openCypher write effects (#2212), exposed via
	// [Result.Counters]. nil for a read-only statement, which is what lets a caller
	// distinguish "no writes attempted" from "writes attempted that changed nothing".
	counters *exec.QueryCounters

	// planNode holds the query plan captured for a statement written with an
	// EXPLAIN or PROFILE prefix (rmp #2721), and planMode says which of the two —
	// which is what decides whether the figures on it are the planner's ESTIMATES
	// or measurements of a run that happened. Both are the zero value for an
	// ordinary statement, so [Result.Plan] and [Result.Profile] return nil.
	// See cypher/plan_prefix.go.
	planNode *exec.PlanNode
	planMode parser.PlanMode

	closed atomic.Bool // tripped by Close; checked by the finalizer
}

// Notifications returns the out-of-band advisories attached to this result by
// the planner — for example a Cartesian-product warning when the query builds a
// cross product between disconnected patterns (#1483). Notifications are NOT
// result rows and never affect iteration; a caller (or a Bolt driver via the
// SUCCESS "notifications" metadata) may surface them to warn the user. The
// returned slice is nil when the query produced no notifications.
func (r *Result) Notifications() []Notification { return r.notifications }

// Counters returns the write effects this statement actually applied — nodes and
// relationships created and deleted, properties set and removed, labels added and
// removed, and index and constraint DDL (#2212).
//
// It returns nil for a read-only statement. That is a meaningful distinction, not an
// absence: nil means the statement had no write surface at all, whereas a non-nil
// all-zero result means writes were attempted and changed nothing — the difference
// between a MATCH and a MERGE that matched.
//
// The counts reflect what was APPLIED, so removing an absent property counts nothing.
// The nodes and relationships counters are what the openCypher TCK comparator
// verifies.
//
// A FAILED STATEMENT REPORTS NOTHING (rmp #2823). Most failure paths never hand back a
// Result at all: [ExplicitTx.Exec] returns the error alone, and [Engine.RunInTx] does
// the same for a commit-time violation, a serialization conflict or a storage failure.
// The one path that does is an autocommit statement whose pipeline errored mid-drain,
// which carries its error on [Result.Err]; its storage transaction was rolled back,
// and the Result carries no counter set, so this returns nil.
//
// The returned pointer is owned by the Result; treat it as read-only.
func (r *Result) Counters() *exec.QueryCounters { return r.counters }

// Next advances to the next result row. Returns true when a row is available.
// If [EngineOptions.MaxResultRows] is set and the limit is reached, Next sets
// the result's error to [ErrResultRowsExceeded] and returns false.
func (r *Result) Next() bool {
	if r.rowsErr != nil {
		return false
	}
	if r.matOn {
		if r.matIdx < r.matRecords {
			r.matIdx++
			return true
		}
		return false
	}
	if !r.rsNext() {
		r.endStream()
		return false
	}
	if r.maxRows > 0 {
		r.rowCount++
		if r.rowCount > r.maxRows {
			r.rowsErr = ErrResultRowsExceeded
			r.endStream()
			return false
		}
	}
	if r.life != nil {
		return r.nextStreamed()
	}
	return true
}

// Record returns the current row as a map from column name to value.
// Must only be called after a successful [Next].
//
// For a materialised result the map is built lazily from the column-oriented
// backing store into a single reused scratch map (#1499): the returned map is
// owned by the Result and is overwritten on the next Record call, mirroring the
// streaming [exec.ResultSet.Record] contract. Callers that need to retain a row
// must copy it. Use [Result.RowAt]/[Result.ValueAt] to read values positionally
// without materialising the map.
func (r *Result) Record() exec.Record {
	if r.matOn {
		if r.recScratch == nil {
			// Allocated lazily on the first Record call (#1499 follow-up): a
			// caller that drains positionally via RowAt/ValueAt (the Bolt PULL
			// path) or never reads a row (a count drain) never pays for this
			// scratch map, which restored the small-result alloc count to its
			// pre-column-oriented baseline.
			r.recScratch = make(exec.Record, r.matRowLen)
		}
		row := r.rowSlice(r.matIdx - 1)
		for i, col := range r.cols {
			if i < len(row) {
				r.recScratch[col] = row[i]
			} else {
				r.recScratch[col] = nil
			}
		}
		return r.recScratch
	}
	if r.direct {
		boxEntityCells(r.rs.Row())
	}
	return r.rs.Record()
}

// RowAt returns the materialised row at index i as a positional slice of values
// whose indices correspond to [Result.Columns]. The returned slice aliases the
// Result's backing store and must not be mutated or retained beyond the
// Result's lifetime. It is only valid for a materialised result (every read
// query and every RunInTx result is materialised under the visibility barrier);
// it panics if i is out of range. This is the allocation-free row accessor: it
// never builds the per-row map that [Result.Record] returns.
func (r *Result) RowAt(i int) []expr.Value {
	if r.life != nil {
		// A streamed Result holds only its current row (design decision D2).
		if i != int(r.streamRows)-1 || r.streamRows == 0 {
			panic(fmt.Sprintf("cypher: Result.RowAt(%d) on a streamed result, whose only readable row is the current one", i))
		}
		if r.direct {
			boxEntityCells(r.rs.Row())
		}
		return r.rs.Row()
	}
	return r.rowSlice(i)
}

// ValueAt returns the value at column index col of the current row. It must
// only be called after a successful [Next], and is the allocation-free
// positional accessor used by hot consumers (the Bolt PULL path) that read every
// column by index and discard the row. Out-of-range indices return nil.
//
// It serves BOTH a materialised result and a streaming one. That distinction
// used to matter and silently produced wrong answers (#2215): SHOW INDEXES and
// SHOW CONSTRAINTS build a streaming result over static rows
// ([Engine.newShowResult]), while this accessor read only the materialised
// backing store — whose matRowLen is zero for a streaming result, so every
// column came back as a bare nil. bolt/server reads each column with ValueAt on
// the premise that an engine result is always materialised, so `SHOW INDEXES`
// over Bolt answered with a well-formed row of nulls and no error: fail-silent,
// which the failure-handling rule forbids outright. Record() was unaffected,
// which is why the in-tree tests missed it.
//
// The streaming branch is served from the ResultSet's positional row, so it
// costs no allocation and no map lookup, and it fixes the whole class rather
// than the one instance — any future non-materialised plan is now safe here.
func (r *Result) ValueAt(col int) expr.Value {
	if !r.matOn {
		// Streaming result: read the positional view the ResultSet already holds
		// for the current row. Next() has advanced it; Row() does not re-project.
		row := r.rs.Row()
		if col < 0 || col >= len(row) {
			return nil
		}
		if c, ok := row[col].(*entityCell); ok {
			// A direct reader's unboxed entity cell, asked for as a value.
			return c.box()
		}
		return row[col]
	}
	if r.matChunk != nil {
		// Columnar drain: box just the requested cell at the sink — the Bolt PULL
		// path reads every column by index, so a whole-row box would be wasteful.
		// The boxed value is identical to what the row drain stored in matRows.
		if col < 0 || col >= r.matRowLen {
			return nil
		}
		return r.matChunk.BoxCell(col, r.matIdx-1)
	}
	row := r.rowSlice(r.matIdx - 1)
	if col < 0 || col >= len(row) {
		return nil
	}
	return row[col]
}

// rowSlice returns the values of materialised row i. For the row-oriented drain
// it is a zero-copy sub-slice of the flat matRows backing. For the columnar drain
// it boxes the chunk's row i into the reused rowScratch buffer at the sink (the
// only place a columnar cell is boxed); the returned slice therefore aliases
// rowScratch and is overwritten on the next rowSlice call, so a caller that
// retains it across calls must copy — consistent with the "must not be retained"
// contract of [Result.RowAt].
func (r *Result) rowSlice(i int) []expr.Value {
	if r.matChunk != nil {
		if cap(r.rowScratch) < r.matRowLen {
			r.rowScratch = make([]expr.Value, r.matRowLen)
		}
		r.rowScratch = r.rowScratch[:r.matRowLen]
		for j := 0; j < r.matRowLen; j++ {
			r.rowScratch[j] = r.matChunk.BoxCell(j, i)
		}
		return r.rowScratch
	}
	start := i * r.matRowLen
	return r.matRows[start : start+r.matRowLen : start+r.matRowLen]
}

// materialize drains the underlying ResultSet fully into matRows. Each row is
// retained by taking ownership of the ResultSet's per-row map (TakeRecord
// installs a fresh map for the next Next), which avoids the extra shallow copy
// that re-hashing every column into a new map would cost — the alloc count is
// unchanged (one map per retained row either way) but the per-row copy loop is
// removed. A read query calls it with its reads bound to one MVCC snapshot and no
// barrier held; a write query calls it inside its write bracket (the schema
// barrier held SHARED), where every eager write is stamped with the
// transaction's commit record. A concurrent reader therefore observes the
// query's writes all at once, when that record is published, and the query
// itself observes one consistent instant. After materialize
// returns, the Result holds no lock; iteration is served from matRows. Errors
// encountered during the drain are recorded on the ResultSet and surfaced via
// Result.Err(); Close still commits/rolls back.
func (r *Result) materialize() {
	r.matRowLen = len(r.cols)

	// Columnar late-materialisation fast path (#1704 P2): when the plan produces
	// its output column-major (a terminal [exec.ColumnarProject]), drain into a
	// typed Chunk and box only at the API boundary. materializeColumnar enforces
	// the same row-count / byte / engine-wide caps as the row drain below, using an
	// allocation-free typed estimate, so every bounded-resource guard still holds.
	// The typed scalars copied into the chunk are value copies (int64/float64/bool
	// and immutable string headers) or freshly built boxed temporals, so they alias
	// no graph-internal state and the whole drain still runs under the visibility
	// barrier exactly as the row drain does.
	if r.matRowLen > 0 {
		if cp, ok := r.rs.ColumnarProducer(); ok {
			r.materializeColumnar(cp)
			r.matOn = true
			return
		}
	}
	// recScratch (the reused map backing Record()) is allocated lazily on the
	// first Record() call, not here: a result drained positionally (RowAt/
	// ValueAt — the Bolt PULL path) or never read at all must not pay for a map
	// it never uses (#1499 follow-up).
	//
	// Presize the flat matRows backing slice when the plan exposes a sound upper
	// bound on its output cardinality (#1720). A full-node scan (and a label
	// scan) materialises its candidate set in Init, so the row count is knowable
	// before the drain begins; the hint propagates up through the strict 1:1
	// final projection BuildPlan wraps every plan in. Allocating the backing
	// array once removes the O(log N) geometric reallocation/copy that an
	// un-presized append pays across a large scan. The hint is an UPPER BOUND,
	// not an exact count, so it never changes which rows materialise; a wrong or
	// missing hint only affects how much capacity is reserved. When a row cap is
	// active the drain stops early, so the reservation is clamped to maxRows+1
	// (the cap check trips one row past the limit) to avoid over-reserving for a
	// capped query that touches only a prefix of a huge scan.
	if r.matRowLen > 0 {
		if hint, ok := r.rs.RowCountHint(); ok && hint > 0 {
			if r.maxRows > 0 && int64(hint) > r.maxRows {
				hint = int(r.maxRows) + 1
			}
			// hint*matRowLen is the total flat-slice length for a full drain.
			// Guard against a pathological overflow on 32-bit platforms by only
			// presizing when the product stays within int range.
			if total := hint * r.matRowLen; total/r.matRowLen == hint && total > cap(r.matRows) {
				r.matRows = make([]expr.Value, 0, total)
			}
		}
	}
	var byteCount int64
	// pendingGlobal accumulates this result's estimated bytes not yet flushed to
	// the shared engine-wide counter; it is charged in ~1 MiB chunks to bound
	// atomic contention on the hot read path (#1842).
	var pendingGlobal int64
	for r.rs.Next() {
		// Read the row positionally — no per-row map allocation. Each value is
		// copied into the flat backing slice because the operator tree reuses the
		// row's backing array on the next Next (Project.outBuf etc.). append grows
		// the single backing slice amortised, turning N per-row map allocations
		// into O(log N) slice-grow allocations.
		//
		// Every detached lazy node a cell holds is resolved to the node it stands
		// for here, while the statement's snapshot is still held (rmp #3339): no
		// value leaves the statement lazy, and the byte estimate below measures
		// the row the caller receives.
		start := len(r.matRows)
		row := r.rs.Row()
		for i := 0; i < r.matRowLen; i++ {
			if i < len(row) {
				r.matRows = append(r.matRows, expr.ResolveLazyNodes(row[i]))
			} else {
				r.matRows = append(r.matRows, nil)
			}
		}
		// The estimate reads the resolved cells in place of the row's own, and
		// every cell the row holds beyond them, exactly as it read the row.
		var rowExtra []expr.Value
		if n := len(row); n <= r.matRowLen {
			row = r.matRows[start : start+n]
		} else {
			row, rowExtra = r.matRows[start:], row[r.matRowLen:]
		}
		r.matRecords++
		if r.maxRows > 0 && int64(r.matRecords) > r.maxRows {
			r.rowsErr = ErrResultRowsExceeded
			break
		}
		// Aggregate-byte budget (#1328): the row cap bounds the *number* of rows
		// but a handful of rows carrying very large values (a node with
		// megabyte-scale string properties) can still dwarf a high row cap. A
		// coarse, allocation-free size estimate (estimateRowSize: O(columns) per
		// row, no serialisation) accumulates here alongside the row check and
		// trips ErrResultBytesExceeded when the budget is exceeded. byteCount can
		// saturate for a pathological result, which only makes the budget trip
		// sooner — never miss — so the additions are deliberately unguarded against
		// overflow. With the column-oriented store (#1499) the estimate reads the
		// positional row slice directly — no map lookup per column.
		if r.maxBytes > 0 || r.globalMem != nil || r.mem.Active() {
			sz := estimateRowSize(row) + estimateRowSize(rowExtra)
			// Statement memory account (rmp #3378): the row's values plus its
			// share of the flat backing slice's growth slack.
			if r.mem.Active() {
				if err := r.mem.Grow(sz + memMatRowBytes(r.matRowLen)); err != nil {
					r.rowsErr = err
					break
				}
			}
			if r.maxBytes > 0 {
				byteCount += sz
				if byteCount > r.maxBytes {
					r.rowsErr = ErrResultBytesExceeded
					break
				}
			}
			// Engine-wide aggregate ceiling (#1842): flush this result's estimate
			// to the shared counter in ~1 MiB chunks. When the chunk pushes the
			// engine-wide total over the ceiling, stop — the charge stays booked
			// (released in closeLocked) so the counter is balanced, and the result
			// serves no rows, exactly like the per-query caps above.
			if r.globalMem != nil {
				pendingGlobal += sz
				if pendingGlobal >= globalMemChargeChunk {
					r.globalCharged += pendingGlobal
					over := r.globalMem.charge(pendingGlobal)
					pendingGlobal = 0
					if over {
						r.rowsErr = ErrGlobalMemoryExceeded
						break
					}
				}
			}
		}
	}
	// Flush the final sub-chunk of this result's global charge (only when the
	// drain completed without a cap tripping; a break above already booked its
	// pending chunk into globalCharged before setting rowsErr).
	if r.globalMem != nil && pendingGlobal > 0 && r.rowsErr == nil {
		r.globalCharged += pendingGlobal
		if r.globalMem.charge(pendingGlobal) {
			r.rowsErr = ErrGlobalMemoryExceeded
		}
	}
	r.matOn = true
}

// estimateExprValueSize adapts [estimateValueSize] to a func(expr.Value) int64 so
// it can be threaded into [exec.Chunk.RowByteEstimate] as a plain top-level
// function value (no per-call closure allocation) for the columnar drain's byte
// accounting. It boxes nothing beyond what the value already carries.
func estimateExprValueSize(v expr.Value) int64 { return estimateValueSize(v) }

// materializeColumnar drains the columnar producer cp into r.matChunk, filling
// the typed Chunk in batches. It is the column-major counterpart of the row drain
// in [Result.materialize]: no value is boxed here — box-at-sink happens lazily in
// [Result.RowAt]/[Result.Record]/[Result.ValueAt], so a query that discards its
// result never pays the per-cell box the row drain does.
//
// It enforces the same bounded-resource guards as the row drain, using the
// allocation-free [exec.Chunk.RowByteEstimate] (which matches [estimateRowSize]
// applied to the boxed row) so a cap trips at the identical point: the row-count
// cap (#1292), the per-result byte budget (#1328), and the engine-wide ceiling
// charged in ~1 MiB chunks (#1842). A cap trip sets rowsErr and refuses the whole
// result, exactly as the row drain does. A child-pipeline error keeps the rows
// already drained and is surfaced via [Result.Err] (recorded in matErr, not
// rowsErr, so the drained prefix is still served), matching the row drain's
// partial-prefix-then-error behaviour.
func (r *Result) materializeColumnar(cp exec.ChunkProducer) {
	// Presize the chunk from the plan's row-count hint (#1720), clamped to the row
	// cap so a capped query over a huge scan does not over-reserve.
	capHint := 0
	if hint, ok := r.rs.RowCountHint(); ok && hint > 0 {
		capHint = hint
		if r.maxRows > 0 && int64(capHint) > r.maxRows {
			capHint = int(r.maxRows) + 1
		}
	}
	r.matChunk = cp.NewOutputChunk(capHint)

	var byteCount int64
	// pendingGlobal mirrors the row drain: this result's estimated bytes not yet
	// flushed to the shared engine-wide counter, charged in ~1 MiB chunks.
	var pendingGlobal int64
	const batch = exec.DefaultChunkCapacity
	for {
		want := batch
		if r.maxRows > 0 {
			// Fill at most one row past the cap so a capped query over a huge scan
			// stops within a batch of the limit rather than materialising it whole.
			remaining := r.maxRows + 1 - int64(r.matRecords)
			if remaining <= 0 {
				break
			}
			if remaining < int64(want) {
				want = int(remaining)
			}
		}
		before := r.matRecords
		n, err := cp.FillChunk(r.matChunk, want)
		if err != nil {
			r.matRecords += n
			r.matErr = err
			return
		}
		// Apply the caps per newly-added row, mirroring the row drain exactly so a
		// cap trips at the same row and the globalMem charge stays balanced.
		for i := before; i < before+n; i++ {
			r.matRecords++
			if r.maxRows > 0 && int64(r.matRecords) > r.maxRows {
				r.rowsErr = ErrResultRowsExceeded
				return
			}
			if r.maxBytes <= 0 && r.globalMem == nil && !r.mem.Active() {
				continue
			}
			sz := r.matChunk.RowByteEstimate(i, perValueOverhead, estimateExprValueSize)
			if r.mem.Active() {
				if err := r.mem.Grow(sz); err != nil {
					r.rowsErr = err
					return
				}
			}
			if r.maxBytes > 0 {
				byteCount += sz
				if byteCount > r.maxBytes {
					r.rowsErr = ErrResultBytesExceeded
					return
				}
			}
			if r.globalMem != nil {
				pendingGlobal += sz
				if pendingGlobal >= globalMemChargeChunk {
					r.globalCharged += pendingGlobal
					over := r.globalMem.charge(pendingGlobal)
					pendingGlobal = 0
					if over {
						r.rowsErr = ErrGlobalMemoryExceeded
						return
					}
				}
			}
		}
		if n < want {
			break // child exhausted
		}
	}
	// Flush the final sub-chunk of this result's global charge (only on a clean
	// drain; a cap trip above already returned with its pending chunk booked).
	if r.globalMem != nil && pendingGlobal > 0 && r.rowsErr == nil {
		r.globalCharged += pendingGlobal
		if r.globalMem.charge(pendingGlobal) {
			r.rowsErr = ErrGlobalMemoryExceeded
		}
	}
}

// perValueOverhead is the flat byte charge attributed to every value regardless
// of kind, covering the interface header, kind tag, and (for scalars) the small
// fixed payload of an integer / float / bool / temporal / point value. It is a
// coarse constant, not a measurement: the byte budget is a guard against
// pathological memory use, not an exact heap accounting.
const perValueOverhead int64 = 16

// estimateRecordSize returns a coarse, allocation-free estimate of the encoded
// size of one result row, summing estimateValueSize over the row's column
// values. It is the per-row term of the aggregate-byte budget (#1328) and is
// called once per materialised row inside the visibility barrier, so cheapness
// is load-bearing.
//
// It iterates the ordered column list (a slice) and indexes the record map by
// column name, rather than ranging the map directly. A map range pays Go's
// per-iteration iterator setup (a randomised hash-seed init) on every call; over
// a multi-row drain that fixed cost dominates the trivial per-value arithmetic
// and measurably regresses the common small-result path. Ranging the cols slice
// and doing one map lookup per column avoids that setup and keeps the accounting
// within noise of the un-accounted drain (verified by BenchmarkResultMaterialize*
// in result_bytes_cap_bench_test.go). cols always lists exactly the record's
// keys, so the two traversals are equivalent. The estimate never allocates or
// serialises.
func estimateRecordSize(cols []string, rec exec.Record) int64 {
	var total int64
	for _, k := range cols {
		total += estimateValueSize(rec[k])
	}
	return total
}

// estimateRowSize is the column-oriented counterpart of [estimateRecordSize]: it
// sums [estimateValueSize] over a positional row slice (the materialised row
// layout introduced in #1499) rather than over a map. It is the per-row term of
// the aggregate-byte budget on the column-oriented drain path; reading the slice
// directly drops the per-column map lookup the record-based estimate paid, and
// like its sibling it never allocates or serialises.
func estimateRowSize(row []expr.Value) int64 {
	var total int64
	for _, v := range row {
		total += estimateValueSize(v)
	}
	return total
}

// resultByteBudget returns the per-query result-byte budget and the row-size
// estimator to thread into a pipeline-breaking operator (Sort, Distinct, Eager,
// EagerAggregation, HashJoin) via its WithByteBudget method (#1841). It returns
// (0, nil) — leaving the byte dimension disabled, so the breaker is bounded only
// by its count cap — when bopts is nil or the byte budget is not configured. The
// estimator reuses [estimateRowSize] so a breaker's byte accounting matches the
// drain's exactly.
func resultByteBudget(bopts *buildOpts) (int64, func(exec.Row) int64) {
	if bopts == nil {
		return 0, nil
	}
	if bopts.maxResultBytes <= 0 {
		if bopts.memStmt == nil {
			return 0, nil
		}
		// No cap, but an accounted statement: the estimator feeds the statement
		// memory tracker alone (rmp #3378).
		return 0, estimateRowSizeFn
	}
	return bopts.maxResultBytes, estimateRowSizeFn
}

// estimateRowSizeFn is [estimateRowSize] as a func(exec.Row) int64 value, so
// threading it into a breaker allocates no closure.
func estimateRowSizeFn(r exec.Row) int64 { return estimateRowSize(r) }

// applyProjectionRowBudget threads the per-row byte guard (#1852) into a Project
// built at an expression-evaluating projection site (the RETURN/WITH projection
// and the aggregation pre-projection), reusing the same maxResultBytes ceiling
// and estimateValueSize deep-counter as the drain's aggregate result budget. It
// bounds the transient peak of a single row's construction — closing the
// multi-column range() memory-exhaustion (RETURN range(1,1e7), range(1,1e7), …)
// where each column is under the per-evaluation list budget but their sum is
// not. It is TCK-neutral: every conforming result already fits the drain's
// per-result byte budget, so no single conforming row can exceed that same
// ceiling. A nil/unbudgeted bopts leaves the guard disabled (the bare BuildPlan
// path is unaffected).
func applyProjectionRowBudget(p *exec.Project, bopts *buildOpts) *exec.Project {
	if p == nil || bopts == nil || bopts.maxResultBytes <= 0 {
		return p
	}
	return p.WithRowByteBudget(bopts.maxResultBytes, func(v expr.Value) int64 { return estimateValueSize(v) })
}

// applyColumnarAggRowBudget threads the SAME per-row byte ceiling
// [applyProjectionRowBudget] gives the row-at-a-time aggregation pre-projection into
// the COLUMNAR one, on both of its paths: the embedded [exec.Project] guards the
// row-at-a-time fallback ([exec.ColumnarProject.Next], taken when the aggregation
// declines chunk input), and the chunk budget guards
// [exec.ColumnarProject.FillChunk].
//
// Without it the two pre-projections disagreed about the ceiling, and the disagreement
// was observable (rmp #2655). MEASURED at HEAD with MaxResultBytes=100000 over a node
// carrying a 20 000-element list property, whose estimate is 320 016 bytes:
//
//	MATCH (n:P) RETURN count(n.big)                    -- columnar -> succeeded
//	MATCH (n:P) WHERE n.tag = 1 RETURN count(n.big)    -- row      -> ErrProjectionRowTooLarge
//
// The aggregation's own [exec.EagerAggregation.WithByteBudget] does not subsume this:
// it charges the RETAINED GROUP KEYS once per NEW GROUP (#1841) and never charges an
// aggregate ARGUMENT column at all, so the two arms above differ only in which
// pre-projection ran. A nil/unbudgeted bopts leaves both guards disabled, exactly as
// the row path does.
func applyColumnarAggRowBudget(cp *exec.ColumnarProject, bopts *buildOpts) *exec.ColumnarProject {
	if cp == nil || bopts == nil || bopts.maxResultBytes <= 0 {
		return cp
	}
	_ = applyProjectionRowBudget(cp.Project, bopts)
	return cp.WithChunkRowByteBudget(bopts.maxResultBytes, perValueOverhead,
		func(v expr.Value) int64 { return estimateValueSize(v) })
}

// applyWorkerAggRowBudget threads the SAME per-row byte ceiling
// [applyProjectionRowBudget] gives the serial row-at-a-time aggregation
// pre-projection — and [applyColumnarAggRowBudget] gives the columnar one — into the
// PER-WORKER pre-projection that [tryBuildParallelAggregateScan]'s sub-plan factory
// rebuilds for every morsel. It goes through [applyProjectionRowBudget] rather than
// configuring [exec.Project.WithRowByteBudget] itself, so all three sites raise
// [exec.ErrProjectionRowTooLarge] from the one guard inside [exec.Project.Next]: a
// caller cannot tell from the error which pre-projection ran.
//
// This was the THIRD instance of the gap #2655 closed for the other two (rmp #2668).
// It survived #2655 because this path requires a BARE scan, so any WHERE excludes it
// and #2655 never routed here. [exec.ParallelAggregateScan.WithByteBudget] does not
// subsume it, for the reason [applyColumnarAggRowBudget] records: that budget charges
// the RETAINED GROUP KEYS once per NEW GROUP (#1841) and never charges an aggregate
// ARGUMENT column at all.
//
// # The cap is PER WORKER, and its value is NOT divided
//
// Every worker builds its own [exec.Project] for the morsel it is running and every
// one of them gets maxResultBytes in full. The bound on rows under construction, at
// any instant, is therefore
//
//	W * (maxResultBytes + the single column that crossed the ceiling)
//
// where W is the worker count [exec.ParallelGovernor.Enter] granted — at most
// GOMAXPROCS, and never more than the morsel count. The "+ one column" is the
// row-at-a-time guard's own overshoot: it charges incrementally and refuses the row
// after the crossing column is built, which is exactly the bound
// [exec.Project.WithRowByteBudget] documents for either serial arm. Numerically, at
// the 100 000-byte ceiling of the #2655 measurement and GOMAXPROCS=10, this path may
// hold 1 000 000 bytes plus ten columns in flight where the serial arms hold 100 000
// plus one.
//
// A SHARED cap — maxResultBytes/W per worker, or one atomic counter across all of
// them — was rejected. The ceiling is a per-ROW construction bound, so making it
// depend on W would make the VERDICT depend on how many workers the governor happened
// to grant and on how morsels were distributed: the same query under the same cap
// would refuse on a 10-core host and complete on a 2-core one, and a shared counter
// would additionally put contention on the per-row path. A per-worker cap keeps the
// refusal a property of the row, so all three pre-projections refuse exactly the same
// rows. The price is that the in-flight peak scales with W, which is the trade the
// parallel path already makes for every other per-worker buffer (each worker's
// morsel, output row, and partial group state).
//
// A nil/unbudgeted bopts leaves the guard disabled, exactly as both serial arms do.
func applyWorkerAggRowBudget(p *exec.Project, bopts *buildOpts) *exec.Project {
	return applyProjectionRowBudget(p, bopts)
}

// estimateValueSize returns a coarse, allocation-free byte estimate for a single
// column value. It takes any because a materialised [exec.Record] is a
// map[string]interface{} (its values are [expr.Value] instances boxed as the
// empty interface); a type switch over the empty interface adds no allocation
// because the operand is already an interface value.
//
// The estimate is deliberately cheap: a fixed per-value overhead plus the
// lengths of variable-size payloads (string bytes, list and map element counts,
// node/relationship/path element counts). It NEVER fully encodes or serialises
// the value — String() would allocate, defeating the point of a barrier-held
// budget. The structural types (node/relationship/path) are unfolded inline
// rather than recursing through the any boundary so iterating their by-value
// element slices ([]NodeValue, []RelationshipValue) does not box each element.
// List and map elements are already [expr.Value] interface values, so recursing
// on them is a no-op conversion. Cypher values are acyclic, so the recursion is
// bounded and the whole estimate is O(total elements in the row), allocation-free.
func estimateValueSize(v any) int64 {
	switch t := v.(type) {
	case expr.StringValue:
		return perValueOverhead + int64(len(t))
	case expr.ListValue:
		// Per-element overhead (carried by each element's own estimate) plus the
		// recursive size of each element, so a long list of tiny scalars still
		// counts against the budget rather than estimating near zero.
		total := perValueOverhead
		for _, e := range t {
			total += estimateValueSize(e)
		}
		return total
	case expr.MapValue:
		return estimateMapSize(t)
	case expr.NodeValue:
		return estimateNodeSize(t)
	case expr.RelationshipValue:
		return estimateRelSize(t)
	case expr.PathValue:
		total := perValueOverhead
		for i := range t.Nodes {
			total += estimateNodeSize(t.Nodes[i])
		}
		for i := range t.Relationships {
			total += estimateRelSize(t.Relationships[i])
		}
		return total
	default:
		// Integer, Float, Bool, Null, the temporal / point scalars, and any
		// non-expr.Value a caller might place in a Record: a fixed, small
		// footprint covered entirely by the per-value overhead.
		return perValueOverhead
	}
}

// estimateMapSize sums the per-value overhead, key lengths, and recursive value
// sizes of a property map. Split out so the node/relationship paths can reuse it
// without re-boxing the map through estimateValueSize's any parameter.
func estimateMapSize(m expr.MapValue) int64 {
	total := perValueOverhead
	for k, e := range m {
		total += int64(len(k)) + estimateValueSize(e)
	}
	return total
}

// estimateNodeSize accounts a node's label byte-lengths plus its property map.
func estimateNodeSize(n expr.NodeValue) int64 {
	total := perValueOverhead
	for _, lbl := range n.Labels {
		total += int64(len(lbl))
	}
	return total + estimateMapSize(n.Properties)
}

// estimateRelSize accounts a relationship's type byte-length plus its property map.
func estimateRelSize(r expr.RelationshipValue) int64 {
	return perValueOverhead + int64(len(r.Type)) + estimateMapSize(r.Properties)
}

// Err returns the first error encountered during iteration, or nil.
//
// When a bounded-resource guard truncated the result during materialisation, Err
// returns the guard's sentinel: [ErrResultRowsExceeded] when the row cap
// ([EngineOptions.MaxResultRows]) was hit, or [ErrResultBytesExceeded] when the
// aggregate-byte budget ([EngineOptions.MaxResultBytes]) was hit. Either is
// matchable with [errors.Is]. For an autocommit write statement a tripped guard
// is a failed statement: its eager mutations were rolled back atomically inside
// the barrier and nothing was made durable (#1338).
//
// When the query was a write that failed and the subsequent in-memory undo
// replay ALSO failed (an inverse panicked, [ErrUndoFailed]), Err returns the
// pipeline error wrapped together with ErrUndoFailed so the caller learns both
// that the statement failed and that the rollback could not fully restore the
// graph; either is matchable with [errors.Is].
//
// When the in-barrier WAL fsync failed (#1281), Err returns that error. RunInTx
// already surfaces it directly and does not hand such a Result back, so this is
// a defensive backstop for any caller that nonetheless holds the Result: it
// reports that the write did not become durable (and was therefore rolled back).
func (r *Result) Err() error {
	if r.rowsErr != nil {
		return r.rowsErr
	}
	pipeErr := r.rs.Err()
	if pipeErr == nil {
		// A columnar drain bypasses rs.Next, so a child-pipeline error it hit is on
		// matErr, not the ResultSet. Surface it with the same precedence a row
		// drain's rs.Err() would have.
		pipeErr = r.matErr
	}
	return pipeErr
}

// Columns returns the ordered list of output column names.
func (r *Result) Columns() []string { return r.cols }

// IsClosed reports whether Close has been called on this Result.
func (r *Result) IsClosed() bool { return r.closed.Load() }

// Close releases all resources held by the result set.
//
// For a write [Result] created by [Engine.RunInTx], the buffered index changes
// and the WAL transaction were already committed (durably, fsync first) or
// rolled back inside the write query's [lpg.Graph.ApplyAtomically] window
// (commitUnderBarrier, #1281). Close therefore only releases the underlying
// ResultSet for such a result — the durability and visibility decision is made
// and finalised before RunInTx returns, never deferred to Close. The
// commit/rollback branches below survive only as a fallback for a Result that
// reached Close without that in-barrier finalisation (e.g. one that was never
// materialised), preserving the historical contract for that path.
//
// Close is idempotent: a second invocation returns nil without re-entering
// the underlying ResultSet. The finalizer safety net also relies on this
// idempotence — see the type-level documentation.
func (r *Result) Close() error {
	if !r.closed.CompareAndSwap(false, true) {
		return nil
	}
	// Disarm the finalizer: we are about to release the resources ourselves
	// and there is no point in the GC calling us back later.
	runtime.SetFinalizer(r, nil)
	return r.closeLocked()
}

// closeLocked performs the actual resource release. Callers must hold the
// closed flag (set via CompareAndSwap by [Result.Close] or by the finalizer)
// to ensure exactly-once semantics across both call sites.
func (r *Result) closeLocked() error {
	// Return this result's engine-wide memory charge so the shared ceiling frees
	// up as soon as the caller closes (or the finalizer reclaims) the result
	// (#1842). Idempotent via the zero-out; closeLocked runs exactly once.
	if r.globalMem != nil && r.globalCharged > 0 {
		r.globalMem.release(r.globalCharged)
		r.globalCharged = 0
	}
	err := r.rs.Close()
	if r.life != nil {
		// A streamed Result: its operator tree is closed above, so no read can
		// follow the snapshot's release.
		r.life.release()
	}
	return err
}

// newResult wraps the construction of every Result returned by Run/RunInTx,
// installing the leak-detection finalizer on the freshly built value. The
// finalizer is the only safety net against callers that forget Close; it
// emits cypher.result.leaked and performs a best-effort release.
//
// When cols is empty the query has no RETURN clause and the caller cares
// only about side effects (CREATE/SET/DELETE/MERGE/REMOVE without a
// trailing projection). In that case newResult drains the underlying
// [exec.ResultSet] eagerly so the writes execute and the iterator becomes
// immediately exhausted — TCK-conformant write-only semantics.
func newResultWithLimit(rs *exec.ResultSet, cols []string, maxRows, maxBytes int64) *Result {
	r := &Result{rs: rs, cols: cols, maxRows: maxRows, maxBytes: maxBytes}
	if len(cols) == 0 {
		var rowCount int64
		for rs.Next() {
			// discard the row; write side effects execute as a side effect
			rowCount++
			if maxRows > 0 && rowCount > maxRows {
				r.rowsErr = ErrResultRowsExceeded
				break
			}
		}
	}
	runtime.SetFinalizer(r, finalizeResult)
	return r
}

func newResult(rs *exec.ResultSet, cols []string) *Result {
	return newResultWithLimit(rs, cols, 0, 0)
}

// NewErrResult returns a zero-row [Result] whose [Result.Err] reports err
// immediately. It is intended for callers that need to represent a failed
// query as a Result rather than as an error return — for example, the Bolt
// server layer, which needs to store a per-statement error in a cursor so it
// surfaces at PULL time rather than at RUN time, preserving the Bolt v5
// state-machine contract that a TX_STREAMING cursor is always drained before
// the session transitions back to TX_READY or FAILED.
//
// Next always returns false and Err returns err.
func NewErrResult(err error) *Result {
	r := newResult(exec.Run(context.Background(), exec.NewArgument(), nil), nil)
	r.rowsErr = err
	return r
}

// finalizeResult is the runtime.SetFinalizer callback invoked by the GC
// when an unclosed Result becomes unreachable. It increments the leak
// counter and runs the same close path Close() would, ignoring its error
// (the caller is no longer there to receive it). See [Result] for the full
// contract.
func finalizeResult(r *Result) {
	if !r.closed.CompareAndSwap(false, true) {
		return
	}
	cmetrics.IncCounter("cypher.result.leaked", 1)
	if r.life != nil {
		// A streamed Result's close joins its operator workers, and the runtime
		// runs finalizers on one goroutine that must not block, so the close runs
		// on a goroutine of its own (docs/design-statement-lifecycle.md §A.2.2).
		// Until it ends the snapshot stays registered — revocable, so bounded by
		// the retention budget — and the quota unit stays held.
		go func() { _ = r.closeLocked() }()
		return
	}
	_ = r.closeLocked()
}

// ─────────────────────────────────────────────────────────────────────────────
// Graph adapters
// ─────────────────────────────────────────────────────────────────────────────

// lpgNodeWalker adapts *lpg.ReadView[string, float64] to the exec.nodeWalker
// interface expected by [exec.AllNodesScan].
//
// morsel, when non-nil, restricts WalkNodeIDs to that caller-owned slice of
// NodeIDs instead of walking the whole graph. It is set only on the per-worker
// walkers the morsel-parallel fused scan builds (#1682): each worker reruns the
// normal physical build over its own *lpgNodeWalker{g, morsel}, so the resulting
// AllNodesScan→Filter→Projection subtree is byte-for-byte the serial build except
// that it scans only the morsel. The g field still points at the real graph, so
// the Filter/Projection builders' `walker.(*lpgNodeWalker)` graph lookups resolve
// the live graph exactly as on the serial path. A morsel walker is only ever
// passed to [buildOperator] (the subtree rebuild); it is never the recognizer's
// live walker, so [useParallelScan]'s LiveOrder read never sees a morsel.
type lpgNodeWalker struct {
	// g is the graph BOUND TO THIS QUERY'S READ SNAPSHOT (rmp #2289). Its type
	// is what makes the snapshot impossible to forget: every read the physical
	// builder makes through this field is already as-of, and a read with no
	// versioned form fails to compile rather than quietly observing a later
	// instant than the rest of its query. A write path builds it with a nil
	// snapshot, which reads the current value — the only correct answer for a
	// writer that applies eagerly and must see its own work. Reach the unbound
	// graph with g.Raw().
	g      *lpg.ReadView[string, float64]
	morsel []graph.NodeID // nil = walk the whole graph; non-nil = scan this slice only
	// stream is set only by the READ build ([readBuildScaffold.init]) and only at
	// a pinned snapshot (rmp #3081). It lets [exec.AllNodesScan] pull ids in
	// bounded batches instead of materialising every id in Init. That is sound
	// only there: node existence is resolved AS OF the snapshot, so whether an id
	// is visited at Init or later in the drain cannot change the answer, and an id
	// interned after the snapshot began is born after it and reads as absent. A
	// write path's view also sees its own statement's creations and deletions as
	// they happen, so it keeps the Init-time materialisation (stream false).
	stream bool
}

// StreamsNodeIDs reports whether [lpgNodeWalker.NextNodeIDs] may be used instead
// of WalkNodeIDs: a whole-graph walker on the read path at a pinned snapshot.
func (w *lpgNodeWalker) StreamsNodeIDs() bool {
	// A paged whole-graph scan is built as exec.PagedNodeScan, never as an
	// AllNodesScan over this walker (task 3451); the Mapper cursor of
	// NextNodeIDs does not exist there.
	return false
}

// NodeIDUpperBound returns the number of ids currently interned, holes excluded:
// an upper bound on what a streamed walk at the snapshot can yield, because every
// id visible at the snapshot was interned before it began.
func (w *lpgNodeWalker) NodeIDUpperBound() int {
	ps := pagedOf(w.g)
	return w.pagedOrderHint(ps)
}

// pagedOrderHint is the paged pre-sizing hint of a whole-graph walk: the
// durable node count when it is exact for the snapshot, else 0 (no hint).
func (w *lpgNodeWalker) pagedOrderHint(ps exec.PagedSource) int {
	if n, ok := pagedNodeCount(context.Background(), ps, ""); ok && n > 0 {
		return int(n)
	}
	return 0
}

// LiveOrderHint returns an upper-bound estimate of how many NodeIDs
// WalkNodeIDs will yield, for pre-sizing collection slices on the scan path.
// For a morsel-restricted walker it is the morsel length; otherwise it is the
// graph's live (tombstone-excluded) node count. It is a hint only — tombstones
// make the whole-graph figure an over-estimate at worst, never an under-count,
// so a caller that pre-sizes to it never re-grows.
func (w *lpgNodeWalker) LiveOrderHint() int {
	if w.morsel != nil {
		return len(w.morsel)
	}
	ps := pagedOf(w.g)
	return w.pagedOrderHint(ps)
}

// LiveNodeCount returns the exact number of live (tombstone-excluded) nodes a
// whole-graph WalkNodeIDs would yield, for the O(1) count pushdown (#2113 /
// #2066). ok is false for a morsel-restricted walker (whose figure is the morsel
// length, not a whole-graph count), so the count pushdown declines to the serial
// scan there. It reads [lpg.Graph.LiveOrder], which the build already observes
// under the visibility-barrier RLock, so it is stable for the query's lifetime and
// bit-identical to the number of rows a bare AllNodesScan emits.
func (w *lpgNodeWalker) LiveNodeCount() (int64, bool) {
	if w.morsel != nil {
		return 0, false
	}
	ps := pagedOf(w.g)
	// The durable counter, exact for the snapshot or declined (D24).
	return pagedNodeCount(context.Background(), ps, "")
}

// WalkNodeIDs implements nodeWalkerIface: every node visible at the view's
// snapshot, or the morsel's ids when a morsel is set (task 3451). A morsel holds
// ids its leader collected at the statement's snapshot, which does not move
// while the statement reads, so they need no second visibility check; a
// whole-graph walk is one kernel node scan in ascending id (page) order.
func (w *lpgNodeWalker) WalkNodeIDs(fn func(graph.NodeID) bool) {
	if w.morsel != nil {
		for _, id := range w.morsel {
			if !fn(id) {
				return
			}
		}
		return
	}
	pagedWalkNodeIDs(pagedOf(w.g), fn)
}

// lpgLabelWalker is the partitioned-label-scan source (#2187). It yields exactly the
// NodeIDs a serial [exec.NodeByLabelScan] would emit for one label — the members of
// that label's roaring bitmap, in the same ascending order — so a morsel-parallel leaf
// anchored on it splits the same row set the serial scan would produce.
//
// Every intra-query parallel leaf used to require the IR leaf to be a bare, unlabelled
// [ir.AllNodesScan], and real Cypher almost always carries a label, so parallelism
// never engaged in practice: the round-3 audit measured adding a label that every node
// already carried at 2.0x-3.7x, with causality confirmed by toggling
// DisableParallelScan. Both incumbents partition the label scan (Neo4j's
// PartitionedNodeByLabelScan, Memgraph's ScanParallelByLabel).
//
// No tombstone filter is applied, and none is needed: the label index strips deleted
// nodes at delete time (see [lpgLabelResolver.ResolveLabelCount]), so the bitmap is
// already live-only, and the whole build observes one stable snapshot under the
// visibility barrier. This is what makes the row set bit-identical to the serial scan
// rather than merely equivalent.
type lpgLabelWalker struct {
	bm   *roaring64.Bitmap
	card int
	// paged and label, set instead of bm on the paged engine (task 3451), walk the
	// label through the token index at the statement's snapshot.
	paged exec.PagedSource
	label string
}

// WalkNodeIDs calls fn with every NodeID carrying the label, in ascending order,
// stopping early when fn returns false. It implements [nodeWalkerIface].
func (w *lpgLabelWalker) WalkNodeIDs(fn func(graph.NodeID) bool) {
	if w.paged != nil {
		pagedWalkLabel(w.paged, w.label, fn)
		return
	}
	if w.bm == nil {
		return
	}
	it := w.bm.Iterator()
	for it.HasNext() {
		if !fn(graph.NodeID(it.Next())) {
			return
		}
	}
}

// LiveOrderHint returns the label's exact cardinality, which is both the row count and
// the pre-sizing hint for the collecting slice.
func (w *lpgLabelWalker) LiveOrderHint() int { return w.card }

// newLabelWalker resolves labelName through labelSrc and returns the walker plus the
// label's exact cardinality. A labelSrc that cannot resolve bitmaps yields ok=false, so
// the caller keeps the serial build.
func newLabelWalker(labelName string, labelSrc labelResolverIface) (*lpgLabelWalker, uint64, bool) {
	if labelSrc == nil || labelName == "" {
		return nil, 0, false
	}
	ps := pagedOfLabelSrc(labelSrc)
	// Paged engine (task 3451): the cardinality that gates the parallel leaf is
	// the durable counter; a declined counter keeps the serial build rather
	// than paying a whole label scan to decide.
	n, exact := pagedNodeCount(context.Background(), ps, labelName)
	if !exact {
		return nil, 0, false
	}
	return &lpgLabelWalker{paged: ps, label: labelName, card: int(n)}, uint64(n), true
}

// parallelScanLeaf reports whether plan is a leaf a morsel-parallel builder can anchor
// on, returning the bound node variable and — for a label scan — the label name (empty
// for a bare all-nodes scan). It is the single definition of "parallelisable leaf",
// shared by [tryBuildParallelScanProject] and [tryBuildParallelAggregateScan] so the
// two cannot admit different shapes.
func parallelScanLeaf(plan ir.LogicalPlan) (nodeVar, labelName string, ok bool) {
	switch s := plan.(type) {
	case *ir.AllNodesScan:
		return s.NodeVar, "", true
	case *ir.NodeByLabelScan:
		if s.Label == "" {
			return "", "", false
		}
		return s.NodeVar, s.Label, true
	default:
		return "", "", false
	}
}

// lpgLabelResolver adapts *lpg.ReadView[string, float64] to the exec.labelResolver
// interface expected by [exec.NodeByLabelScan].
type lpgLabelResolver struct {
	g *lpg.ReadView[string, float64]
	// eng is the owning engine, threaded so the resolver can reach the exact
	// relationship count-store (#2082) and the lazily-installed approximate
	// statistics collector (#2097/#2098) WITHOUT carrying a separate pointer for
	// each: folding both into this single back-pointer keeps the per-query
	// resolver at its pre-statistics two-word footprint (task #2101). It is nil
	// for resolver instances built without an engine (the write-path build at
	// execUnderBarrier, and some tests), in which case both Counts and Statistics
	// report absence and every estimate provider falls back to estFallback.
	// Absence is harmless because estFallback is untrustworthy by construction, so
	// the veto ([planStaysDefault]) keeps today's default plan. Since rmp #2766 the
	// query path DOES gate on these estimates — the join reorder consumes them —
	// so the claim that they are inert or display-only no longer holds.
	eng *Engine
	// ctx is the statement's context, consulted ONLY where an interface carries
	// none of its own — the statistics population fallback of the rendering
	// paths ([resolveLabelPopulation]). nil means the resolution cannot be
	// cancelled. Every other cancellable resolution takes its context as an
	// argument (rmp #3010).
	ctx context.Context //nolint:containedctx // per-statement scope, mirrors buildOpts.queryCtx
}

// Counts returns the relationship count-store this resolver reads, or nil when
// the resolver was built without an engine.
func (s *lpgLabelResolver) Counts() *count.Store {
	if s.eng == nil {
		return nil
	}
	return s.eng.countStore
}

// Statistics returns the approximate-statistics collector this resolver reads,
// or nil when the resolver has no engine or the engine never enabled statistics
// (the lazy collector is unallocated). It implements the statsSource capability
// the statistics providers consume; a nil result makes them fall back.
func (s *lpgLabelResolver) Statistics() *statsCollector {
	if s.eng == nil {
		return nil
	}
	// Store-backed engine (task 3458): the persisted statistics are loaded
	// on the planner's first lookup.
	return s.eng.pagedStatisticsCollector(s.resolverCtx())
}

// pagedStatistics reports whether the resolver reads a store-backed engine,
// whose statistics are the paged store's durable set ([durableStats]).
func (s *lpgLabelResolver) pagedStatistics() bool { return pagedOf(s.g) != nil }

// ResolvePropertyID reports the stable interned id of a property-key name, used by
// the statistics providers to key into the collector. The lookup is non-mutating
// (it never interns a new id), so it is safe on the read path; ok is false for a
// property key that was never interned (which necessarily has no statistics).
func (s *lpgLabelResolver) ResolvePropertyID(name string) (uint32, bool) {
	ps := pagedOf(s.g)
	// Paged engine (task 3458): the statistics are keyed by the store's
	// property-key token.
	return s.pagedTokenID(ps, record.TokenPropKey, name)
}

// ResolveLabelBitmap implements exec.labelResolver. It cannot be cancelled; a
// caller holding the statement's context uses
// [lpgLabelResolver.ResolveLabelBitmapContext].
func (s *lpgLabelResolver) ResolveLabelBitmap(name string) *roaring64.Bitmap {
	// context.Background is never cancelled, so the error is always nil.
	bm, _ := s.ResolveLabelBitmapContext(context.Background(), name)
	return bm
}

// ResolveLabelBitmapContext is [lpgLabelResolver.ResolveLabelBitmap] under ctx:
// the same snapshot-corrected bitmap, or ctx's error when the statement is
// cancelled while it is corrected — never a partially corrected bitmap (rmp
// #3010). A label already resolved by this statement is answered from the memo
// (rmp #3011).
func (s *lpgLabelResolver) ResolveLabelBitmapContext(ctx context.Context, name string) (*roaring64.Bitmap, error) {
	ps := pagedOf(s.g)
	// Paged engine (task 3451): the token-index scan at the snapshot, every
	// candidate rechecked (D9a), for the consumers that still take a bitmap.
	return pagedLabelBitmap(ctx, ps, []string{name})
}

// resolverCtx returns the statement context the resolver carries, or one that
// is never cancelled for a resolver built without one.
func (s *lpgLabelResolver) resolverCtx() context.Context {
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

// pagedTokenID resolves name to its token of kind in the paged store; ok is
// false for a name never created or a token read that failed (recorded on the
// view, which fails the statement).
func (s *lpgLabelResolver) pagedTokenID(ps exec.PagedSource, kind record.TokenKind, name string) (uint32, bool) {
	id, ok, err := ps.PagedTokens().Lookup(s.resolverCtx(), kind, name)
	if err != nil {
		ps.PagedReadFailed(fmt.Errorf("cypher: resolve %s token %q: %w", kind, name, err))
		return 0, false
	}
	return id, ok
}

// pagedExactLabelCount returns the exact number of nodes carrying name at the
// view's snapshot on the paged engine: the durable counter when it answers,
// otherwise the cardinality of the label's rechecked token-index scan, read
// under ctx. It never declines; ctx's error or a read failure is returned.
func (s *lpgLabelResolver) pagedExactLabelCount(ctx context.Context, ps exec.PagedSource, name string) (int64, bool, error) {
	if n, ok := pagedNodeCount(ctx, ps, name); ok {
		return n, true, nil
	}
	bm, err := pagedLabelBitmap(ctx, ps, []string{name})
	if err != nil {
		return 0, false, err
	}
	return int64(bm.GetCardinality()), true, nil
}

// statementLabelBitmap resolves name under the statement context the resolver
// carries ([lpgLabelResolver.ctx]), for a caller whose interface has no context
// of its own. A resolver without one cannot be cancelled.
func (s *lpgLabelResolver) statementLabelBitmap(name string) (*roaring64.Bitmap, error) {
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return s.ResolveLabelBitmapContext(ctx, name)
}

// HasLabelByID reports whether the node identified by id carries name AT THIS
// VIEW'S INSTANT, which is the residual check an index-driven rewrite owes when it
// replaces a labelled scan leaf (rmp #2423).
//
// It resolves through the same snapshot-aware accessor
// [ResolveLabelBitmap] uses, so a seek and a scan cannot disagree about
// membership. The label index over-reports while a removal is deferred, and this is
// the only thing that filters it on the seek path.
func (s *lpgLabelResolver) HasLabelByID(id uint64, name string) bool {
	ps := pagedOf(s.g)
	// Paged engine (task 3455): the node version the snapshot sees.
	r := pagedReader(ps)
	ok, err := r.nodeHasLabel(id, name)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		return false
	}
	return ok
}

// ResolveLabelsCardinality reports the size of the labels' intersection,
// backing the planner's gate (#2133): exact when no MVCC history is live or the
// history backlog is at most [planExactBacklog] (then through the statement's
// cancellable correction), otherwise an O(1) UPPER BOUND.
//
// It was the EXACT size until rmp #3010, and exactness cost a full correction of
// the conjunction bitmap whenever history was live — an O(suspects) walk in
// planning that the statement could not cancel. The gate only CHOOSES between two
// result-identical plans, and because the bound adds the same churn term to the
// conjunction as to each label's own bound ([labelCardinalityEstimate]), the gate
// decides under churn as it would on the raw index. See
// [lpg.Graph.LabelsCountBound].
//
// It delegates to label.Index.IntersectCardinality, which runs roaring's
// allocation-free AndCardinality against the LIVE bitmaps under one read-lock.
// Going through ResolveLabelsBitmap instead would clone both labels purely to count
// them, and measurement showed that costing +85.8% B/op on a query the gate then
// DECLINED — the gate has to be cheaper than the decision it informs.
//
// ok is false when fewer than two labels are supplied or a name is unknown to the
// registry, in which case the caller must not treat the count as authoritative.
func (s *lpgLabelResolver) ResolveLabelsCardinality(names []string) (uint64, bool) {
	if len(names) < 2 {
		return 0, false
	}
	// Paged engine (task 3458): the count store holds no conjunction count,
	// and the paged intersection scans the first label and rechecks the
	// others — the min-label scan's own work — so no intersection saves
	// rows. Declining keeps the min-label plan.
	return 0, false
}

// ResolveLabelsBitmap implements [exec.LabelIntersectResolver]: the set-at-a-time
// answer to a multi-label node pattern (#2133).
//
// It resolves every name to its label id and hands the whole list to
// label.Index.Intersect, which performs the k-way AND under ONE index read-lock —
// so the conjunction is decided against a single consistent image of the label
// index, not k independently sampled bitmaps
// (docs/design-bitmap-intersection.md §6).
//
// names is intersected in the order given. That order is the planner's, chosen by
// ascending exact cardinality, because Intersect clones the FIRST label's bitmap:
// smallest-first is measured 6.0× faster and 7.5× lighter than largest-first (§4).
//
// An unknown label makes the conjunction empty by definition, so it short-circuits
// to an empty bitmap without touching the index.
func (s *lpgLabelResolver) ResolveLabelsBitmap(names []string) *roaring64.Bitmap {
	// context.Background is never cancelled, so the error is always nil.
	bm, _ := s.ResolveLabelsBitmapContext(context.Background(), names)
	return bm
}

// ResolveLabelsBitmapContext is [lpgLabelResolver.ResolveLabelsBitmap] under ctx,
// with the cancellation contract of [lpgLabelResolver.ResolveLabelBitmapContext].
func (s *lpgLabelResolver) ResolveLabelsBitmapContext(ctx context.Context, names []string) (*roaring64.Bitmap, error) {
	if len(names) == 0 {
		return roaring64.New(), nil
	}
	ps := pagedOf(s.g)
	// Paged engine (task 3451): the first label's token-index scan, the others
	// rechecked per candidate.
	return pagedLabelBitmap(ctx, ps, names)
}

// ResolveLabelCount reports the number of live nodes that carry name, read
// directly from the label index's cardinality without materialising a bitmap. It
// backs the zero-alloc [exec.LabelCountScan] fast path (#2004). ok is always
// true for the live LPG resolver: an unknown label yields (0, true), matching
// the empty bitmap [lpgLabelResolver.ResolveLabelBitmap] would return. The
// label index strips deleted nodes at delete time, so the cardinality counts
// only live nodes — the exact number of rows a [exec.NodeByLabelScan] over the
// same label would emit.
func (s *lpgLabelResolver) ResolveLabelCount(name string) (int64, bool) {
	ps := pagedOf(s.g)
	// Paged engine (task 3458): the durable N(label) counter at the view's
	// snapshot; a declined counter (D24) declines.
	return pagedNodeCount(s.resolverCtx(), ps, name)
}

// ResolveLabelCountAsOf reports the number of live nodes that carry name as of
// this resolver's snapshot, ALWAYS exactly — it never declines.
//
// It backs [exec.LabelCountScan]'s second choice (rmp #2773). The first choice
// stays [lpgLabelResolver.ResolveLabelCount], which is exact-or-nothing and
// costs three atomic loads when it answers; this one exists for the decline,
// which used to send the operator to [lpgLabelResolver.ResolveLabelBitmap] and
// so made a bare labelled count CLONE the whole label bitmap purely to read its
// cardinality. See [lpg.Graph.LabelCountAsOf] for why the clone was vacuous
// whenever the churn that caused the decline concerned some other label, and for
// the measurement.
//
// An unknown label yields (0, true), matching the empty bitmap
// [lpgLabelResolver.ResolveLabelBitmap] would return. The bool is never false; it
// is present so the optional interface has the same shape as the exact-or-nothing
// one and so a resolver that cannot answer can say so.
func (s *lpgLabelResolver) ResolveLabelCountAsOf(name string) (int64, bool) {
	// context.Background is never cancelled, so the error is always nil.
	n, ok, _ := s.ResolveLabelCountAsOfContext(context.Background(), name)
	return n, ok
}

// ResolveLabelCountAsOfContext is [lpgLabelResolver.ResolveLabelCountAsOf] under
// ctx: a cancelled statement gets ctx's error instead of waiting for the count's
// correction (rmp #3010). A label this statement has already resolved is counted
// from the memoised bitmap (rmp #3011).
func (s *lpgLabelResolver) ResolveLabelCountAsOfContext(ctx context.Context, name string) (int64, bool, error) {
	ps := pagedOf(s.g)
	return s.pagedExactLabelCount(ctx, ps, name)
}

// ResolveLabelCountPlan implements [labelPlanCounter]: the count a plan-choice site
// reads (rmp #3010). It is the O(1) exact count when that answers; otherwise the
// exact snapshot count through the statement's cancellable, memoised correction
// while the graph's history backlog is at most [planExactBacklog]; otherwise —
// or when the statement is cancelled meanwhile — the O(1) upper bound.
func (s *lpgLabelResolver) ResolveLabelCountPlan(name string) (int64, bool) {
	ps := pagedOf(s.g)
	// Paged engine (task 3458): the durable counter, or — when it declines
	// (its RAM log was trimmed above the snapshot, D24, which is rare) — the
	// exact count of the label's token-index scan; a scan that fails or is
	// cancelled reports an unbounded, inexact figure.
	n, ok, err := s.pagedExactLabelCount(s.resolverCtx(), ps, name)
	if err != nil || !ok {
		return math.MaxInt64, false
	}
	return n, true
}

// ResolveLabelCountBound reports an UPPER BOUND on the number of live nodes that
// carry name, allocating nothing, together with whether that bound is exact.
//
// It backs the planner's cheap threshold screens, which ask only whether a
// cardinality can EXCEED a threshold — a question a bound answers and an exact
// count is not needed for. [lpgLabelResolver.ResolveLabelCount] declines the
// moment any history is live, which in a mixed read/write workload is always, and
// that forced the screens to materialise a bitmap to learn what they could have
// bounded for three atomic loads (rmp #2392). An unknown label yields (0, true),
// matching [lpgLabelResolver.ResolveLabelBitmap]'s empty bitmap.
//
// See [lpg.Graph.LabelCountBound] for why the bound is sound.
func (s *lpgLabelResolver) ResolveLabelCountBound(name string) (int64, bool) {
	ps := pagedOf(s.g)
	// Paged engine (task 3458): the durable counter is exact; when it
	// declines no cheap bound exists, and the sound answer is unbounded.
	if n, ok := pagedNodeCount(s.resolverCtx(), ps, name); ok {
		return n, true
	}
	return math.MaxInt64, false
}

// ResolveLabelID reports the stable interned id of name, used only to break
// ties between equal-cardinality labels deterministically (#2077). ok is false
// for a label that was never interned (which necessarily has zero live nodes),
// in which case the min-label planner treats it as id-less and falls back to its
// syntactic-index tie-break. The lookup is non-mutating (it never interns a new
// id), so it is safe on the read path.
func (s *lpgLabelResolver) ResolveLabelID(name string) (uint32, bool) {
	ps := pagedOf(s.g)
	// Paged engine (task 3458): the store's label token, which also keys
	// the paged statistics.
	return s.pagedTokenID(ps, record.TokenLabel, name)
}

// parallelCountScanBuildCount counts how many times the planner has emitted the
// parallel-reduce count scan in place of the serial EagerAggregation pipeline
// (#1672). It is a diagnostic seam read only by the in-package differential test
// to assert the structural trigger actually fired (or, under a guard, did not).
// It is process-global and monotonic; tests snapshot it before/after a query
// rather than resetting it, so concurrent tests do not interfere.
var parallelCountScanBuildCount atomic.Uint64

// useParallelScan reports whether the planner should engage the morsel-parallel
// reduce in place of the serial path for the build's node source (#1672). It
// returns true only when the parallel count path is enabled on the build
// (bopts.parallelScanEnabled), the node source is the live LPG walker (the only
// source whose live node count is known), and that live count strictly exceeds
// bopts.parallelScanThreshold. Every other build path (write path, public
// BuildPlanWithMutator, test stubs) leaves bopts nil or parallelScanEnabled
// false and therefore keeps the serial path.
//
// The live count is read via [lpg.Graph.LiveOrder], which the build already
// observes through the query's pinned snapshot; it is stable for the query's
// lifetime. (This used to say "under the visibility-barrier RLock"; rmp #2344
// removed lpg.Graph.View and the stability now comes from the snapshot's start
// timestamp rather than from holding a lock.)
func useParallelScan(walker nodeWalkerIface, bopts *buildOpts) bool {
	if bopts == nil || !bopts.parallelScanEnabled {
		return false
	}
	lw, ok := walker.(*lpgNodeWalker)
	if !ok {
		return false
	}
	ps := pagedOf(lw.g)
	// The paged gate reads the durable node count (task 3451); a declined
	// counter keeps the serial path.
	n, exact := pagedNodeCount(context.Background(), ps, "")
	return exact && n > 0 && useParallelScanForRows(uint64(n), bopts)
}

// useParallelScanForRows is [useParallelScan] against an EXPLICIT row count, for a leaf
// whose row count is not the graph's live order — a partitioned label scan, whose row
// count is the label's cardinality (#2187). Gating a labelled scan on the graph order
// would spawn workers for a ten-node label in a million-node graph; gating it on the
// label's own cardinality applies the same "several morsels of work must exist"
// reasoning the whole-graph threshold encodes.
func useParallelScanForRows(rows uint64, bopts *buildOpts) bool {
	if bopts == nil || !bopts.parallelScanEnabled {
		return false
	}
	return rows > uint64(bopts.parallelScanThreshold)
}

// ─────────────────────────────────────────────────────────────────────────────
// BuildPlan — IR → physical operator tree
// ─────────────────────────────────────────────────────────────────────────────

// parallelScanCheapDeclineCount counts how many times the single-label
// parallel-scan gate declined on the ZERO-ALLOCATION cardinality screen, i.e.
// without materialising the label's bitmap (rmp #2380).
//
// It is a diagnostic seam read only by the in-package regression test: an
// allocation pin alone cannot distinguish "the screen worked" from "the shape
// never reached the gate", and that distinction is the whole finding.
// Process-global and monotonic; tests snapshot it around a query rather than
// resetting it.
var parallelScanCheapDeclineCount atomic.Uint64

// nodeWalkerIface is the minimal interface needed from a node source.
type nodeWalkerIface interface {
	WalkNodeIDs(fn func(graph.NodeID) bool)
}

// labelResolverIface is the interface for label bitmap resolution, matching
// exec.labelResolver without importing the unexported type.
type labelResolverIface interface {
	ResolveLabelBitmap(name string) *roaring64.Bitmap
}

// labelSrcFromView adapts a read view to the label resolver the seek rewrites need,
// returning an UNTYPED nil when there is no view — a typed nil inside the interface
// would pass the non-nil test and then panic on first use.
//
// It exists for the EXPLAIN and probe paths, which hold a view rather than the
// build's resolver and must ask the same question the build asks (rmp #2423).
func labelSrcFromView(g *lpg.ReadView[string, float64]) labelResolverIface {
	if g == nil {
		return nil
	}
	return &lpgLabelResolver{g: g}
}

// labelMembership is the per-node label check an index-driven rewrite must have
// before it may replace a labelled scan leaf (rmp #2423). It is asserted rather
// than required, and a resolver that lacks it makes the rewrite DECLINE, so the
// plan falls back to the scan that filters correctly.
type labelMembership interface {
	HasLabelByID(id uint64, name string) bool
}

// labelAdmitFn returns the residual label predicate for an index-driven rewrite
// over a labelled scan leaf, and false when src cannot supply one.
//
// An empty label means the leaf was an unlabelled AllNodesScan, which qualifies
// nothing and therefore needs no residual check.
func labelAdmitFn(src labelResolverIface, label string) (func(uint64) bool, bool) {
	if label == "" {
		return nil, true
	}
	h, ok := src.(labelMembership)
	if !ok {
		return nil, false
	}
	return func(id uint64) bool { return h.HasLabelByID(id, label) }, true
}

// mergeLabelSource adapts the build-time label resolver to the
// [exec.MergeLabelSource] the MERGE search consumes, so a MERGE narrows its
// candidate set to a label posting list instead of walking every interned node
// (#2217).
//
// It returns an untyped nil when src is nil, rather than an interface value
// holding a nil pointer: the search tests its argument against nil to decide
// whether to fall back to the full walk, and a non-nil interface wrapping nil
// would pass that test and then panic on first use.
//
// The concrete [lpgLabelResolver] also implements ResolveLabelCount, which the
// search picks up by assertion to drive from the smallest of several labels.
func mergeLabelSource(src labelResolverIface) exec.MergeLabelSource {
	if src == nil {
		return nil
	}
	return src
}

// BuildPlanWithMutator converts an IR [ir.LogicalPlan] tree into a physical
// [exec.Operator] tree, supporting both read and write IR operators. The
// mutator provides the write surface for CREATE, SET, REMOVE, DELETE, and
// MERGE operators.
//
// For read-only plans the behaviour is identical to [BuildPlan]; the mutator
// is only invoked when a write IR node is encountered.
func BuildPlanWithMutator(
	plan ir.LogicalPlan,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	mutator exec.GraphMutator,
) (op exec.Operator, cols []string, err error) {
	// The public entry point applies the finite default per-group element budget
	// (maxCollectItems == 0 → DefaultMaxCollectItems in buildEagerAggregation) so
	// a collect on this path is never unbounded either. It has no Engine-owned
	// adjacency cache to share, so a relationship-type-filtered pattern on this
	// path always rebuilds its type column — correct, just unamortised.
	//
	// It also passes the zero [planGates] for the ORDER-NEUTRAL substitutions, so
	// the public entry point keeps the unoptimised access paths it has always had.
	// Only the Engine, which owns the EngineOptions that gate each substitution,
	// enables them.
	//
	// It passes a nil [writeEvalScaffold] for the same reason: it has no Engine and
	// no writer view to evaluate an EXISTS { … }, a COUNT { … } or a pattern
	// predicate against, so this path keeps the bare [expr.Eval] behaviour
	// documented on [buildOpts] (rmp #2660).
	//
	// indexSeek is set TRUE because the equality hash seek was never gated by
	// planGates: its only condition was `idxMgr != nil`.
	return buildPlanWithMutatorFull(plan, walker, labelSrc, reg, params, mutator, nil, nil, 0, nil,
		planGates{indexSeek: true}, nil, nil)
}

// planGates carries the ORDER-NEUTRAL planner substitutions the write-path build
// is allowed to make (rmp #2225). It exists because [buildPlanWithMutatorFull]
// previously constructed its [buildOpts] with none of the Engine's optimisation
// gates set, so every statement containing a write clause was planned by the
// unoptimised planner — measured at 178× the cost of the identical MATCH with a
// scalar RETURN, and the reason a 20 000-node bulk load took 35 minutes.
//
// # Why each gate is admissible here
//
// Every substitution below is result-identical AND leaves the emitted row order
// alone, so no consumer — read or write — can observe that it happened:
//
//   - rangeSeek replaces a label scan plus residual filter with an index seek
//     over the same rows; the residual predicate is re-applied above it, so the
//     seek only ever narrows the candidate set (see [tryBuildRangeSeekChild]).
//   - minLabelScan re-anchors a multi-label pattern on the smallest label. A
//     label conjunction is commutative and the substitution never scans more
//     rows than the Labels[0] plan, so it needs no order-safety companion — the
//     same reasoning the read path records at its own gate.
//   - hashJoin replaces the nested-loop Cartesian product under an equi-join
//     Selection with a hash join (#2225 part B). This one needed a proof, because
//     a hash join that self-selected its build side at runtime WOULD reorder rows,
//     and a write is not always order-insensitive: `SET` is last-write-wins, so
//     two rows targeting the same node with different values depend on arrival
//     order. The proof is that GoGraph's hash join never self-selects — the
//     PLANNER pins build=inner, probe=outer at the single construction site
//     (hash_join_plan.go), the probe streams the outer arm in its own order, and
//     within a bucket the build rows stay in build-insertion (inner-scan) order.
//     The emitted sequence is therefore row-for-row identical to the nested loop,
//     not merely multiset-identical — pinned by [TestHashJoinOrder_SequenceMatchesNestedLoop]
//     and, for the write case specifically, by [TestWritePathGates_HashJoinPreservesOrder].
//     See also [hashJoinBuildOnLeft] for why no order guard accompanies it.
type planGates struct {
	// inTx is the batch build state of a `CALL { … } IN TRANSACTIONS` statement
	// (rmp #3201), nil otherwise; it is copied onto the build options.
	inTx            *inTxBuild
	rangeSeek       bool
	prefixSeek      bool
	minLabelScan    bool
	bitmapIntersect bool
	hashJoin        bool
	// countMinLabelScan carries [Engine.countMemoHitsForTest] to the write-path
	// build (rmp #3370); see buildOpts.countMinLabelScanForTest.
	countMinLabelScan bool
	// indexSeek gates the EQUALITY hash seek and the key-set seek. Unlike the
	// gates above it is not an order-neutrality question: the equality rewrite
	// shipped with no kill switch of its own — its only gate was idxMgr != nil —
	// so there was no way to turn it off when it answered wrongly (rmp #2814).
	// Wired from EngineOptions.DisableIndexSeek.
	indexSeek bool
	// pendingIdx names the (label, property) coordinates this transaction has
	// already mutated in the graph without the property indexes having been told,
	// so every property-index access path can decline on them and fall back to
	// the scan+filter that reads the writer view (rmp #2814). nil means nothing
	// is pending, which is the state of every read-only build.
	pendingIdx *pendingIndexDelta
	// trustIndexSnapshot is the engine's rmp #2937 test seam
	// ([Engine.trustIndexSnapshotForTest]) carried to the write-path build.
	trustIndexSnapshot bool
	// hints is the statement's planner-hint state (rmp #2165); nil when none.
	hints *hintState
	// memStmt is the statement's memory account (rmp #3378), copied onto the
	// build options; nil when the statement is not accounted.
	memStmt *memtrack.Stmt
}

// buildPlanWithMutatorFull is the engine-internal variant of
// BuildPlanWithMutator that also threads constraint enforcement through write
// operators. constraintReg and idxMgr may both be nil (no enforcement).
//
// maxCollectItems carries the Engine's per-group element budget for buffering
// aggregators into the write-path build, using the EngineOptions.MaxCollectItems
// encoding (0 → default, <0 → no cap, >0 → active).
//
// evals carries the statement's expression-level evaluators (rmp #2660) and is
// nil on the public [BuildPlanWithMutator] path, which keeps the bare
// [expr.Eval] behaviour it has always had. See [writeEvalScaffold] for what was
// broken while this was unconditionally absent.
func buildPlanWithMutatorFull(
	plan ir.LogicalPlan,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	mutator exec.GraphMutator,
	constraintReg *exec.ConstraintRegistry,
	idxMgr *index.Manager,
	maxCollectItems int,
	procReg *procs.Registry,
	gates planGates,
	evals *writeEvalScaffold,
	prof *exec.Profiler,
) (op exec.Operator, cols []string, err error) {
	schema := make(map[string]int)
	argByTag := make(map[uint32]*exec.Argument)

	// bopts carries the writeFallback closure that lets read-side operator
	// builders (Projection / Selection / Sort / Limit / EagerAggregation
	// over a write subtree) recurse back into [buildOperatorWrite] when
	// they encounter a write IR node. Without this, the canonical lowering
	// of `CREATE (n) RETURN n.x` — ProduceResults → Projection → CreateNode
	// — falls through to [buildOperator]'s default branch and errors with
	// "unsupported IR node *ir.CreateNode".
	bopts := &buildOpts{maxCollectItems: maxCollectItems, procReg: procReg, memStmt: gates.memStmt}
	// The PROFILE instrumentation of a WRITING statement (rmp #2790). nil — and
	// therefore absent from the built tree — on every unprofiled run, exactly as on
	// the read path (rmp #2222 AC 3). Installed HERE, in the write builder, so the
	// write operators it wraps are the ones bound to this statement's live
	// mutator; see [buildOperatorWrite] for the wrap point.
	bopts.profiler = prof
	// Order-neutral planner substitutions (#2225). Before this, the write path
	// left every gate at its zero value, so a statement carrying any write clause
	// was planned without the seek, without the min-label re-anchor and without
	// the hash join that the identical read statement gets. See [planGates] for
	// why each one is admissible on a path that writes.
	bopts.rangeSeekEnabled = gates.rangeSeek
	// The prefix rewrite (#2127) is admissible on a writing path for exactly the
	// reason the rest of the range seek is: it substitutes the scan child, keeps
	// the original predicate as the residual Filter, and preserves the emitted
	// order the btree already guarantees.
	bopts.prefixSeekEnabled = gates.prefixSeek
	bopts.minLabelScanEnabled = gates.minLabelScan
	bopts.countMinLabelScanForTest = gates.countMinLabelScan
	// Admissible on a writing path for the same reason the min-label re-anchor is:
	// a label conjunction is commutative, the intersected bitmap yields the same
	// node set, and the scan's emission order is the bitmap's ascending NodeID
	// order either way.
	bopts.bitmapIntersectEnabled = gates.bitmapIntersect
	// #2225 part B admitted the hash join here with no order-safety companion,
	// because the substitution is order-PRESERVING, not merely order-insensitive:
	// the build side is pinned by the planner, so nothing above the join can
	// observe it — which a writing statement needs, `SET` being last-write-wins.
	// The read path has since been brought to the same footing (rmp #2234), so both
	// paths now gate on this one flag and neither runs a per-query order scan.
	bopts.hashJoinEnabled = gates.hashJoin
	bopts.indexNestedLoopEnabled = gates.hashJoin
	// Equality / key-set seek gating and the pending-index-delta decline (rmp
	// #2814). BOTH must be threaded here, and this is the ONLY place the write
	// path can thread them: the equality seek's sole gate used to be
	// `idxMgr != nil`, so it fired on every write build — including the public
	// [BuildPlanWithMutator], which passes an all-false planGates — while the
	// property indexes it reads still described the graph as it was before the
	// transaction started.
	bopts.indexSeekEnabled = gates.indexSeek
	bopts.pendingIdx = gates.pendingIdx
	bopts.hints = gates.hints
	if gates.inTx != nil {
		// One hint state spans the statement's builds; its outcome is judged once,
		// after the last of them (see [Engine.runInTransactions]).
		bopts.inTx, bopts.hints = gates.inTx, gates.inTx.hints
	}
	// The snapshot proof (rmp #2937), from the view the label resolver reads
	// through — the writing transaction's own view on the engine's write path. A
	// caller-supplied resolver carries no view, and its build reads unguarded.
	if r, ok := labelSrc.(*lpgLabelResolver); ok {
		bopts.idxSnap = indexSeekSnapshotOf(r.g, gates.trustIndexSnapshot)
	}
	// The expression-level evaluators (rmp #2660). Without them [evalRow] saw two
	// nil fields and degraded to the bare [expr.Eval] path for every expression in
	// a writing statement, so a pattern predicate, an EXISTS { … } outside WHERE
	// position and a COUNT { … } anywhere all failed with a typed "not supported in
	// this evaluation context" error that the identical read-only statement does
	// not raise. Bound HERE, after the gates, because [subqueryEvaluator.bind]
	// stores THIS bopts back on the evaluator; the remaining assignments below are
	// nonetheless visible to it, since what it stores is the pointer.
	evals.bindInto(bopts, params)
	bopts.writeFallback = func(child ir.LogicalPlan) (exec.Operator, error) {
		if child == bopts.writeDeferred {
			return nil, fmt.Errorf("cypher: unsupported IR node %T", child)
		}
		return buildOperatorWrite(child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
	}
	bopts.fresh = newFreshNodeReader(mutator)

	// buildWriteRoot builds a plan root that produces result columns: a
	// ProduceResults, or a UNION / UNION ALL of such roots. Each UNION branch
	// gets a fresh schema and Argument table — writeFallback reads the two
	// variables, not their values, so it follows the reassignment — and starts
	// from the scope facts the statement started with, as on the read path.
	var buildWriteRoot func(plan ir.LogicalPlan) (exec.Operator, []string, error)
	buildWriteRoot = func(plan ir.LogicalPlan) (exec.Operator, []string, error) {
		var left, right ir.LogicalPlan
		distinct := false
		switch u := plan.(type) {
		case *ir.UnionAll:
			left, right = u.Left, u.Right
		case *ir.Union:
			left, right, distinct = u.Left, u.Right, true
		case *ir.ProduceResults:
			return buildWriteProduceResults(u, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		default:
			return nil, nil, fmt.Errorf("cypher: UNION branch root must be ProduceResults, got %T", plan)
		}
		preFacts := bopts.snapshotScopeFacts()
		schema, argByTag = make(map[string]int), make(map[uint32]*exec.Argument)
		leftOp, leftCols, err := buildWriteRoot(left)
		if err != nil {
			return nil, nil, err
		}
		bopts.restoreScopeFacts(preFacts)
		schema, argByTag = make(map[string]int), make(map[uint32]*exec.Argument)
		rightOp, _, err := buildWriteRoot(right)
		if err != nil {
			return nil, nil, err
		}
		var op exec.Operator = &sequentialUnionAll{left: leftOp, right: rightOp}
		if distinct {
			op = profileIntermediate(bopts, op)
			op = exec.NewDistinct(op, 0)
		}
		return profileIntermediate(bopts, op), leftCols, nil
	}

	// A top-level UNION used to reach buildOperatorWrite, which has no case for
	// it, and bounce between the two builders until the goroutine stack
	// overflowed (rmp #3207). Each branch is now a top-level plan of its own,
	// built by buildWriteRoot below against a fresh schema, and the branches are
	// concatenated exactly as the read path concatenates them (buildPlanEngine).
	//
	// A branch may write: the openCypher grammar admits an updating clause in a
	// UNION operand (677cbafa grammar/openCypher.bnf, <composite statement> over
	// <linear statement>, which includes <primitive data update statement>).
	// Neither the specification nor the TCK states how the branches interleave,
	// and the user decided the semantics GoGraph already gives a UNION inside
	// CALL { … }: the branches run left to right — sequentialUnionAll does not
	// even initialise its right operand before the left one is exhausted — so a
	// branch reads every write an earlier branch made, and the statement is one transaction, so an error in
	// any branch rolls every branch back.
	if _, isUnion := plan.(*ir.Union); isUnion {
		return buildWriteRoot(plan)
	}
	if _, isUnion := plan.(*ir.UnionAll); isUnion {
		return buildWriteRoot(plan)
	}
	if pr, ok := plan.(*ir.ProduceResults); ok {
		return buildWriteRoot(pr)
	}

	// Write-only query (no RETURN clause): build the write operator tree
	// directly and wrap in a single pass-through projection so the result
	// set can be drained to trigger side effects.
	child, buildErr := buildOperatorWrite(plan, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
	if buildErr != nil {
		return nil, nil, buildErr
	}
	// Emit a single synthetic "__write__" column so the result set is non-empty
	// and can be drained. Callers that only care about side effects can ignore
	// the column.
	cols = nil // no output columns for write-only queries
	if gates.inTx != nil {
		// A batch of `CALL { … } IN TRANSACTIONS`: the rows are positional, and
		// the batch build named one column per position (see [buildInTxBatch]).
		cols = gates.inTx.outCols
	}
	return child, cols, nil
}

// sequentialUnionAll concatenates two UNION branches on the write path, running
// the right branch only after the left one is exhausted (rmp #3207).
//
// [exec.UnionAll] initialises both children in Init, before any row is pulled,
// and a leading scan fixes the node set it will walk when it is initialised, so
// a right branch such as `MATCH (w:W) RETURN w` did not see the node a left
// branch `CREATE (:W)` wrote. Deferring the right child's Init to the moment
// the left child is exhausted gives each branch every write of the branches to
// its left, which is the semantics decided for a writing UNION. Rows of the
// two branches have the same width: both are projected onto the same columns.
//
// sequentialUnionAll is NOT safe for concurrent use, like every operator.
type sequentialUnionAll struct {
	left, right exec.Operator
	//nolint:containedctx // stored by Init for the deferred right-hand Init, as exec operators store theirs
	ctx       context.Context
	leftDone  bool
	rightInit bool
}

// Init initialises the left branch only; see [sequentialUnionAll].
func (u *sequentialUnionAll) Init(ctx context.Context) error {
	u.ctx = ctx
	u.leftDone, u.rightInit = false, false
	if err := u.left.Init(ctx); err != nil {
		return fmt.Errorf("cypher: UNION left init: %w", err)
	}
	return nil
}

// Next emits the left branch's rows, then initialises the right branch and
// emits its rows.
func (u *sequentialUnionAll) Next(out *exec.Row) (bool, error) {
	if err := u.ctx.Err(); err != nil {
		return false, err
	}
	if !u.leftDone {
		ok, err := u.left.Next(out)
		if err != nil || ok {
			return ok, err
		}
		u.leftDone = true
	}
	if !u.rightInit {
		u.rightInit = true
		if err := u.right.Init(u.ctx); err != nil {
			return false, fmt.Errorf("cypher: UNION right init: %w", err)
		}
	}
	return u.right.Next(out)
}

// Close closes both branches, the right one even when it was never
// initialised, and joins their errors.
func (u *sequentialUnionAll) Close() error {
	return errors.Join(u.left.Close(), u.right.Close())
}

// buildWriteProduceResults builds a ProduceResults root on the write path: the
// write operator tree beneath it, topped by the projection onto its declared
// columns.
func buildWriteProduceResults(
	pr *ir.ProduceResults,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	mutator exec.GraphMutator,
	constraintReg *exec.ConstraintRegistry,
	idxMgr *index.Manager,
	argByTag map[uint32]*exec.Argument,
	bopts *buildOpts,
) (exec.Operator, []string, error) {
	cols := pr.Columns
	child, buildErr := buildOperatorWrite(pr.Child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
	if buildErr != nil {
		return nil, nil, buildErr
	}
	items := make([]exec.ProjectionItem, len(cols))
	for i, col := range cols {
		if colIdx, exists := schema[col]; exists {
			idx := colIdx
			items[i] = exec.ProjectionItem{
				Alias: col,
				Eval: func(row exec.Row) (expr.Value, error) {
					if idx < len(row) {
						return row[idx], nil
					}
					return expr.Null, nil
				},
			}
		} else {
			items[i] = exec.ProjectionItem{
				Alias: col,
				Eval:  func(_ exec.Row) (expr.Value, error) { return expr.Null, nil },
			}
		}
	}
	proj, projErr := exec.NewProject(child, items)
	if projErr != nil {
		return nil, nil, fmt.Errorf("cypher: build final projection: %w", projErr)
	}
	// The final projection is built ABOVE buildOperatorWrite's recursion, so
	// the wrap point there never sees it; without this a profiled write
	// rendered its root as "(not measured)". A no-op when unprofiled.
	return profileIntermediate(bopts, proj), cols, nil
}

// buildOperatorWrite extends buildOperator with handling for write IR nodes.
// When mutator is nil, write nodes fall through to the default error case.
// constraintReg and idxMgr are optional (nil means no enforcement).
//
// argByTag is forwarded to buildOperator for [*ir.Argument] resolution; pass
// nil when no Apply-family operator is in scope.
func buildOperatorWrite(
	plan ir.LogicalPlan,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	mutator exec.GraphMutator,
	constraintReg *exec.ConstraintRegistry,
	idxMgr *index.Manager,
	argByTag map[uint32]*exec.Argument,
	bopts *buildOpts,
) (exec.Operator, error) {
	op, err := buildOperatorWriteRec(plan, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
	// The write-path counterpart of [buildOperator]'s single wrap point (rmp
	// #2790): every node buildOperatorWriteRec produces passes through here on the
	// way out of the recursion, because the recursion calls this function, not
	// itself. A node the switch hands to [buildOperator] comes back wrapped
	// already, and [exec.Profiler.Wrap] returns a wrapped operator unchanged, so no
	// node is measured twice. With no profiler — every unprofiled run — the
	// operator is returned exactly as built.
	if err != nil || bopts == nil || bopts.profiler == nil {
		return op, err
	}
	return bopts.profiler.Wrap(op), nil
}

// buildOperatorWriteRec is the body of [buildOperatorWrite]: the physical build
// of one write-path plan node. It recurses through buildOperatorWrite, never
// around it, so the profiling wrap point sees every node.
//
//nolint:gocyclo // large switch — one case per write IR node, no hidden branches
func buildOperatorWriteRec(
	plan ir.LogicalPlan,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	mutator exec.GraphMutator,
	constraintReg *exec.ConstraintRegistry,
	idxMgr *index.Manager,
	argByTag map[uint32]*exec.Argument,
	bopts *buildOpts,
) (exec.Operator, error) {
	if plan == nil {
		// A nil plan arises when a write clause has no driving subplan (e.g.
		// CREATE without a leading MATCH). Return a single-row operator that
		// drives the write operator exactly once.
		return exec.NewSingleRowOperator(), nil
	}

	switch p := plan.(type) {

	case *ir.CreateNode:
		child, err := buildOperatorWrite(p.Child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		// Snapshot schema before adding NodeVar: the propsExprFn must see the
		// input row layout (which does not include the newly created node).
		propsSchema := copySchema(schema)
		if p.NodeVar != "" {
			schema[p.NodeVar] = schemaWidth(schema)
		}
		cn, buildErr := exec.NewCreateNode(p.NodeVar, p.Labels, p.Properties, child, mutator)
		if buildErr != nil {
			return nil, buildErr
		}
		if len(params) > 0 {
			if cn, buildErr = cn.WithParams(params); buildErr != nil {
				return nil, buildErr
			}
		}
		if p.PropertiesExpr != nil {
			if ml, ok := p.PropertiesExpr.(*ast.MapLiteral); ok {
				if fn := buildPropsEvalFn(ml, propsSchema, params, reg, mutator, bopts, false); fn != nil {
					cn.WithPropsEvalFn(fn)
				}
			}
		}
		if constraintReg != nil {
			cn.WithConstraints(constraintReg, idxMgr)
		}
		return cn, nil

	case *ir.CreateRelationship:
		child, err := buildOperatorWrite(p.Child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		if p.RelVar != "" {
			schema[p.RelVar] = schemaWidth(schema)
		}
		// Pass a copy of schema so the operator captures the current state.
		schemaCopy := make(map[string]int, len(schema))
		for k, v := range schema {
			schemaCopy[k] = v
		}
		cr, buildErr := exec.NewCreateRelationship(p.StartVar, p.EndVar, p.RelVar, p.RelType, p.Properties, schemaCopy, child, mutator)
		if buildErr != nil {
			return nil, buildErr
		}
		if len(params) > 0 {
			if cr, buildErr = cr.WithParams(params); buildErr != nil {
				return nil, buildErr
			}
		}
		if p.PropertiesExpr != nil {
			if ml, ok := p.PropertiesExpr.(*ast.MapLiteral); ok {
				// Use schemaCopy (which captures relationship endpoints) for
				// property expression evaluation.
				relPropsSchema := copySchema(schemaCopy)
				if p.RelVar != "" {
					delete(relPropsSchema, p.RelVar)
				}
				if fn := buildPropsEvalFn(ml, relPropsSchema, params, reg, mutator, bopts, false); fn != nil {
					cr.WithPropsEvalFn(fn)
				}
			}
		}
		return cr, nil

	case *ir.SetProperty:
		child, err := buildOperatorWrite(p.Child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		child = guardWriteTarget(child, p.EntityVar, schema, bopts)
		schemaCopy := copySchema(schema)
		sp, buildErr := exec.NewSetProperty(p.EntityVar, p.PropertyKey, p.Value, schemaCopy, child, mutator)
		if buildErr != nil {
			return nil, buildErr
		}
		if len(params) > 0 {
			sp.WithParams(params)
		}
		if constraintReg != nil {
			sp.WithConstraints(constraintReg, idxMgr)
		}
		if bopts != nil {
			if info, isRel := bopts.edgeVarMeta[p.EntityVar]; isRel {
				sp.WithRelCols(exec.RelCols{SrcCol: info.srcCol, DstCol: info.dstCol, EdgeCol: info.edgeCol})
			}
		}
		// AST-eval path for non-literal RHS expressions (SET n.num = n.num + 1,
		// SET n.name = a.name, etc.). When the IR carries a parsed expression,
		// build a per-row closure that evaluates it and converts the result to
		// an lpg.PropertyValue. The closure short-circuits to ('no value') for
		// expr.Eval errors or unsupported value kinds so the operator skips
		// the write without aborting the pipeline.
		if p.ValueExpr != nil && p.PropertyKey != "" {
			schemaSnap := newRowSchema(schemaCopy)
			capturedExpr := p.ValueExpr
			capturedParams := params
			capturedReg := reg
			capturedBopts := bopts
			capturedScalarSnap := scalarColSnapshot(bopts)
			var capturedG *lpg.ReadView[string, float64]
			if lw, ok := walker.(*lpgNodeWalker); ok {
				capturedG = lw.g
			}
			setValuePlan := newRowBindPlan(schemaSnap, capturedBopts, capturedG, nil)
			sp.WithValueEvalFn(func(row exec.Row) (lpg.PropertyValue, bool, bool, error) {
				rowCtx := buildRowCtx(row, setValuePlan)
				v, evalErr := evalRow(capturedBopts, capturedExpr, rowCtx, capturedParams, capturedReg)
				if evalErr != nil {
					// Fail-stop: a runtime error evaluating the SET RHS (arithmetic,
					// type, an out-of-domain index, …) must fail the statement so it
					// rolls back atomically — never be swallowed into a silent no-op.
					// Swallowing it left the property unset with no diagnostic at all,
					// while the same RHS raises loudly in RETURN/WHERE (audit
					// 2026-07-13 cypher F1). The example this comment used to give —
					// `SET n.p = COUNT { (n)-->() }` — stopped being one when rmp #2660
					// wired the write path's evaluators: that RHS now evaluates and
					// stores the count. TestSet_EvalErrorRHS_FailStop drives this
					// branch with `n.name[0]` instead.
					return lpg.PropertyValue{}, false, false, evalErr
				}
				if v == nil || expr.IsNull(v) {
					return lpg.PropertyValue{}, true, false, nil
				}
				// Reject property values whose shape is not storable: a Map,
				// a List containing a Map, or any deeper nesting of either.
				// Per openCypher these surface as InvalidPropertyType at
				// runtime (Set1 [10]).
				if !isStorableProperty(v) {
					return lpg.PropertyValue{}, false, false, fmt.Errorf("exec: SET %s: maps cannot be stored as property values: %w", p.PropertyKey, exec.ErrNestedPropertyValue)
				}
				// A node-, relationship- or path-valued RHS is equally
				// unstorable and must be REFUSED, not dropped into the
				// !hasValue no-op below that reported success and wrote
				// nothing (rmp #2816). The scalar-column escape hatch applies
				// here for the same reason it does in buildPropsEvalFn: a
				// scalar integer column can be mis-upgraded to a NodeValue when
				// it coincides with a live node id, and that mis-upgrade must
				// stay a drop rather than become a spurious error.
				if isEntityPropertyValue(v) {
					if !valueExprIsScalarCol(capturedExpr, capturedScalarSnap) {
						return lpg.PropertyValue{}, false, false, errEntityPropertyValue("SET", p.PropertyKey)
					}
					return lpg.PropertyValue{}, false, false, nil
				}
				// A list with a null element is refused, not dropped into the
				// !ok no-op below that reported success and kept the old value
				// (rmp #2941).
				if listHasNullElement(v) {
					return lpg.PropertyValue{}, false, false, errNullListElementProperty("SET", p.PropertyKey)
				}
				pv, ok := exprValueToLPGProp(v)
				if !ok {
					return lpg.PropertyValue{}, false, false, errUnstorablePropertyValue("SET", p.PropertyKey)
				}
				return pv, false, true, nil
			})
		}
		return sp, nil

	case *ir.SetAllProperties:
		child, err := buildOperatorWrite(p.Child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		child = guardWriteTarget(child, p.EntityVar, schema, bopts)
		schemaCopy := copySchema(schema)
		var sap *exec.SetAllProperties
		switch {
		case p.SourceVar != "":
			sap = exec.NewSetAllPropertiesFromEntity(p.EntityVar, p.SourceVar, p.IsReplace, schemaCopy, child, mutator)
		case p.ParamName != "":
			sap = exec.NewSetAllPropertiesFromParam(p.EntityVar, p.ParamName, p.IsReplace, schemaCopy, child, mutator)
		case p.ExprAST != nil:
			// A whole map-valued RHS expression (properties(m), a map
			// projection, coalesce, a subscript, …). Evaluated per row; the
			// operator dispatches on the value's runtime kind. #2027.
			sap = exec.NewSetAllPropertiesFromExpr(p.EntityVar, p.IsReplace, schemaCopy, child, mutator)
			sap = sap.WithExprEvalFn(buildExprMapEvalFn(p.ExprAST, schemaCopy, params, reg, mutator, bopts))
		default:
			var bErr error
			sap, bErr = exec.NewSetAllPropertiesFromMap(p.EntityVar, p.MapLiteral, p.IsReplace, schemaCopy, child, mutator)
			if bErr != nil {
				return nil, bErr
			}
			// Row-aware source map: when it carries a non-literal value (a
			// variable reference, property access, or arithmetic — e.g.
			// `SET n += {x: row.y}`), install a per-row evaluator so the value
			// is written (and null-valued keys removed) rather than silently
			// dropped by the literal-only parser — a fail-silent Consistency
			// defect. The schema includes the entity var, so a self-reference
			// like `SET n += {x: n.id + 1}` resolves against the pre-SET state.
			if fn := maybeMapEvalFn(p.MapAST, schemaCopy, params, reg, mutator, bopts); fn != nil {
				sap = sap.WithMapEvalFn(fn)
			}
		}
		if len(params) > 0 {
			var pErr error
			sap, pErr = sap.WithParams(params)
			if pErr != nil {
				return nil, pErr
			}
		}
		if constraintReg != nil {
			sap.WithConstraints(constraintReg, idxMgr)
		}
		if bopts != nil {
			if info, isRel := bopts.edgeVarMeta[p.EntityVar]; isRel {
				sap.WithRelCols(exec.RelCols{SrcCol: info.srcCol, DstCol: info.dstCol, EdgeCol: info.edgeCol})
			}
			if p.SourceVar != "" {
				if info, isRel := bopts.edgeVarMeta[p.SourceVar]; isRel {
					sap.WithSourceRelCols(exec.RelCols{SrcCol: info.srcCol, DstCol: info.dstCol, EdgeCol: info.edgeCol})
				}
			}
		}
		return sap, nil

	case *ir.SetLabels:
		child, err := buildOperatorWrite(p.Child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		child = guardWriteTarget(child, p.NodeVar, schema, bopts)
		schemaCopy := copySchema(schema)
		sl := exec.NewSetLabels(p.NodeVar, p.Labels, schemaCopy, child, mutator)
		if constraintReg != nil {
			// Attaching a label puts the node under that label's UNIQUE
			// constraints; without this the label write bypassed them entirely
			// (rmp #2352).
			sl.WithConstraints(constraintReg, idxMgr)
		}
		return sl, nil

	case *ir.RemoveProperty:
		child, err := buildOperatorWrite(p.Child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		child = guardWriteTarget(child, p.EntityVar, schema, bopts)
		schemaCopy := copySchema(schema)
		rp := exec.NewRemoveProperty(p.EntityVar, p.PropertyKey, schemaCopy, child, mutator)
		if constraintReg != nil {
			rp.WithConstraintRegistry(constraintReg)
		}
		if bopts != nil {
			if info, isRel := bopts.edgeVarMeta[p.EntityVar]; isRel {
				rp.WithRelCols(exec.RelCols{SrcCol: info.srcCol, DstCol: info.dstCol, EdgeCol: info.edgeCol})
			}
		}
		return rp, nil

	case *ir.RemoveLabels:
		child, err := buildOperatorWrite(p.Child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		child = guardWriteTarget(child, p.NodeVar, schema, bopts)
		schemaCopy := copySchema(schema)
		rl := exec.NewRemoveLabels(p.NodeVar, p.Labels, schemaCopy, child, mutator)
		if constraintReg != nil {
			// Detaching a label frees that label's UNIQUE reservations; without
			// this they would linger as phantoms (rmp #2352).
			rl.WithConstraintRegistry(constraintReg)
		}
		return rl, nil

	case *ir.DeleteNode:
		child, err := buildOperatorWrite(p.Child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		child = guardEntityTarget(child, p.NodeVar, schema, bopts, true)
		schemaCopy := copySchema(schema)
		// Redirect: if the bare-variable target names a relationship variable
		// emitted by an upstream Expand, install an edge-ID → endpoint
		// lookup so DeleteNode's schema-direct path dispatches to the
		// edge-removal branch instead of treating the IntegerValue edge
		// id as a node id. Without this `DELETE r` would either fail
		// (ErrDeleteNodeHasRelationships when the colliding node still
		// has incident edges) or silently delete the wrong entity.
		var deleteRelEndpoints func(row exec.Row) (uint64, uint64, bool)
		if p.TargetExpr != nil {
			if v, isVar := p.TargetExpr.(*ast.Variable); isVar && bopts != nil && bopts.edgeVarMeta != nil {
				if meta, isRel := bopts.edgeVarMeta[v.Name]; isRel {
					srcCol, dstCol := meta.srcCol, meta.dstCol
					deleteRelEndpoints = func(row exec.Row) (uint64, uint64, bool) {
						if srcCol >= len(row) || dstCol >= len(row) {
							return 0, 0, false
						}
						srcID, srcOk := nodeIDOrNodeValue(row[srcCol])
						dstID, dstOk := nodeIDOrNodeValue(row[dstCol])
						if !srcOk || !dstOk {
							return 0, 0, false
						}
						return srcID, dstID, true
					}
				}
			}
		}
		dn := exec.NewDeleteNode(p.NodeVar, schemaCopy, child, mutator)
		if constraintReg != nil {
			dn.WithConstraintRegistry(constraintReg)
		}
		if deleteRelEndpoints != nil {
			dn.WithRelEndpoints(deleteRelEndpoints)
		}
		if p.TargetExpr != nil {
			_, isVar := p.TargetExpr.(*ast.Variable)
			// A bare variable that names a path carries the path's leading node id
			// in its row slot, not a PathValue, so the schema-direct branch would
			// treat `DELETE p` as a DELETE of that node and refuse it for the
			// path's own relationship. Evaluate it into the reconstructed path, as
			// DETACH DELETE does (rmp #2950).
			if isVar && bopts != nil {
				if _, isChainPath := bopts.pathVarChain[p.NodeVar]; isChainPath {
					isVar = false
				} else if _, isVLEPath := bopts.pathVarMeta[p.NodeVar]; isVLEPath {
					isVar = false
				}
			}
			if !isVar {
				schemaSnap := newRowSchema(schemaCopy)
				capturedExpr := p.TargetExpr
				capturedParams := params
				capturedReg := reg
				capturedBopts := bopts
				var capturedG *lpg.ReadView[string, float64]
				if lw, ok := walker.(*lpgNodeWalker); ok {
					capturedG = lw.g
				}
				delTargetPlan := newRowBindPlan(schemaSnap, capturedBopts, capturedG, nil)
				dn.WithTargetEvalFn(checkedDeleteTarget(func(row exec.Row) (expr.Value, error) {
					rowCtx := buildRowCtx(row, delTargetPlan)
					return evalRow(capturedBopts, capturedExpr, rowCtx, capturedParams, capturedReg)
				}))
			}
		}
		return dn, nil

	case *ir.DeleteRelationship:
		child, err := buildOperatorWrite(p.Child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		schemaCopy := copySchema(schema)
		dr := exec.NewDeleteRelationship(p.RelVar, schemaCopy, child, mutator)
		// Wire the bound relationship's endpoint/edge-position columns so DELETE
		// removes the EXACT bound parallel-edge instance by handle in a
		// multigraph, not the first-match slot (rmp #2018). Mirrors the SET/
		// REMOVE RelCols wiring. (The IR translator currently lowers every DELETE
		// target to DeleteNode, so this case is not on the live path today; the
		// wiring keeps DeleteRelationship correct-by-construction if it is ever
		// emitted.)
		if info, isRel := bopts.edgeVarMeta[p.RelVar]; isRel {
			dr.WithRelCols(exec.RelCols{SrcCol: info.srcCol, DstCol: info.dstCol, EdgeCol: info.edgeCol})
		}
		return dr, nil

	case *ir.DetachDelete:
		child, err := buildOperatorWrite(p.Child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		child = guardEntityTarget(child, p.NodeVar, schema, bopts, true)
		schemaCopy := copySchema(schema)
		dd := exec.NewDetachDelete(p.NodeVar, schemaCopy, child, mutator)
		if constraintReg != nil {
			dd.WithConstraintRegistry(constraintReg)
		}
		needTargetEval := false
		if p.TargetExpr != nil {
			if _, isVar := p.TargetExpr.(*ast.Variable); !isVar {
				needTargetEval = true
			} else if bopts != nil {
				// Bare-Variable target that names a path: the row slot
				// carries the leading node id, not a PathValue, so the
				// schema-direct branch in DetachDelete would only
				// delete the leading node. Route through buildRowCtx
				// instead so the evaluator returns a reconstructed
				// PathValue that the operator walks node-by-node.
				if _, isChainPath := bopts.pathVarChain[p.NodeVar]; isChainPath {
					needTargetEval = true
				} else if _, isVLEPath := bopts.pathVarMeta[p.NodeVar]; isVLEPath {
					needTargetEval = true
				}
			}
		}
		if needTargetEval {
			schemaSnap := newRowSchema(schemaCopy)
			capturedExpr := p.TargetExpr
			capturedParams := params
			capturedReg := reg
			capturedBopts := bopts
			var capturedG *lpg.ReadView[string, float64]
			if lw, ok := walker.(*lpgNodeWalker); ok {
				capturedG = lw.g
			}
			ddTargetPlan := newRowBindPlan(schemaSnap, capturedBopts, capturedG, nil)
			dd.WithTargetEvalFn(checkedDeleteTarget(func(row exec.Row) (expr.Value, error) {
				rowCtx := buildRowCtx(row, ddTargetPlan)
				return evalRow(capturedBopts, capturedExpr, rowCtx, capturedParams, capturedReg)
			}))
		}
		return dd, nil

	case *ir.MergeRelationship:
		child, err := buildOperatorWrite(p.Child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		srcCol, srcOk := schema[p.SrcVar]
		dstCol, dstOk := schema[p.DstVar]
		if !srcOk || !dstOk {
			return nil, fmt.Errorf("cypher: MergeRelationship: src=%q (in schema=%v) dst=%q (in schema=%v) unresolved",
				p.SrcVar, srcOk, p.DstVar, dstOk)
		}
		// openCypher rejects MERGE patterns whose property maps contain a
		// null literal — null comparisons are tri-valued false, so the
		// pattern can never match its own write and MergeReadOwnWrites is
		// the canonical compile-time/runtime error. The general Merge
		// branch above already enforces this; mirror the check here so
		// the single-relationship MergeRelationship fast path does not
		// silently accept `(a)-[r:X {num: null}]->(b)`. Closes
		// Merge5 [29].
		if exec.PropMapHasNullLiteral(p.RelProps) {
			return nil, fmt.Errorf("cypher: SemanticError.MergeReadOwnWrites: MERGE pattern contains a null property literal")
		}
		// Snapshot the driving-row schema BEFORE this operator's own relationship
		// column is added: an inline relationship property map (`{kind: r.pk}`)
		// references outer/driving variables (the endpoints, an UNWIND element),
		// never the relationship being created, and the operator evaluates it
		// against the child row (which has no relationship column yet).
		relPropsSchema := copySchema(schema)
		op := exec.NewMergeRelationship(child, srcCol, dstCol, p.RelType, mutator)
		if p.RelProps != nil {
			op = op.WithRelProperties(p.RelProps)
		}
		// Resolve $param references in the inline relationship property map once,
		// at build time (constant for the whole execution), into concrete literal
		// predicates. Without this a parameterised inline property such as
		// `MERGE (a)-[r:T {kind: $pk}]->(b)` is silently dropped — the literal-only
		// parser skips $param references — so the created edge stores null.
		if len(params) > 0 {
			var wpErr error
			if op, wpErr = op.WithParams(params); wpErr != nil {
				return nil, wpErr
			}
		}
		// Row-aware inline relationship property map: when it carries a
		// non-literal value (a variable reference, property access, or
		// arithmetic — e.g. `{kind: r.pk}`), install a per-row evaluator so the
		// value drives both the existing-edge search predicate and the created
		// edge's properties. Without it the literal-only parser drops the entry
		// and the edge is created with a null property — a fail-silent
		// Consistency defect on this both-endpoints-bound MERGE fast path.
		if fn := maybePropsEvalFn(p.RelPropsAST, relPropsSchema, params, reg, mutator, bopts); fn != nil {
			op = op.WithRelPropsEvalFn(fn)
		}
		if p.Undirected {
			op = op.WithUndirected(true)
		}
		// Allocate a schema column for the relationship variable so
		// downstream operators (RETURN r, count(r), …) see the bound
		// edge. Anonymous relationships still get a slot so a NamedPath
		// wrapper above can reconstruct the edge id when reconstructing
		// the path — but the slot must be reserved in the schema map so
		// subsequent operators do not allocate over it (Create3 [12]
		// regression: a CREATE following an anonymous-rel MERGE picked
		// the same column for its new node and read the
		// RelationshipValue back as the bound node).
		relCol := schemaWidth(schema)
		relKey := p.RelVar
		if relKey == "" {
			relKey = fmt.Sprintf("__anon_merge_rel_%d", relCol)
		}
		schema[relKey] = relCol
		op = op.WithRelColumn(relCol).WithSchema(copySchema(schema))
		// Register the (srcCol, edgeCol, dstCol) triplet so a NamedPath
		// wrapper above the MergeRelationship can reconstruct a PathValue
		// for `MERGE p = (a)-[:R]->(b) RETURN p`. Without this hook the
		// projection fast-path only sees the leading-node column and emits
		// a single-node path (Merge5 [10]).
		if bopts != nil {
			step := pathChainStep{srcCol: srcCol, edgeCol: relCol, dstCol: dstCol, edgeType: p.RelType}
			bopts.expandTripletSeq = append(bopts.expandTripletSeq, step)
		}
		if len(p.OnCreate) > 0 {
			actions := make([]exec.MergeRelAction, 0, len(p.OnCreate))
			for _, kv := range p.OnCreate {
				actions = append(actions, exec.MergeRelActionReplaceFromKV(kv.Key, kv.Value, kv.Replace, kv.RetainKeys).At(kv.Ord))
			}
			op = op.WithOnCreate(p.RelVar, actions)
		}
		if len(p.OnMatch) > 0 {
			actions := make([]exec.MergeRelAction, 0, len(p.OnMatch))
			for _, kv := range p.OnMatch {
				actions = append(actions, exec.MergeRelActionReplaceFromKV(kv.Key, kv.Value, kv.Replace, kv.RetainKeys).At(kv.Ord))
			}
			op = op.WithOnMatch(p.RelVar, actions)
		}
		// Per-row evaluators for non-literal ON CREATE / ON MATCH SET RHS on
		// the relationship variable (e.g. `ON MATCH SET r.n = r.n + 1`).
		// Without these this fast path surfaced a literal-parse error instead
		// of evaluating the expression (#1965). The schema (copied for
		// WithSchema above) includes the relationship column so the evaluator
		// row binds `r` as a RelationshipValue carrying its current properties.
		relSchema := copySchema(schema)
		op = op.WithActionEvals(
			buildMergeActionEvals(p.OnCreateExprs, relSchema, params, reg, mutator, bopts),
			buildMergeActionEvals(p.OnMatchExprs, relSchema, params, reg, mutator, bopts),
		)
		return op, nil

	case *ir.MergePattern:
		child, err := buildOperatorWrite(p.Child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		// Each fresh node's / hop's inline-property evaluator is built against a
		// schema snapshot taken at its own point in the loops below, so it
		// includes the pattern node columns assigned to its left and can
		// reference a fresh same-pattern node (#2024). The operator widens the
		// row with those bindings at runtime (bindingEvalRow).
		// p.Child == nil is the LEADING-clause plan shape: the MERGE has no
		// driving clause, so buildOperatorWrite gave it a SingleRow leaf above
		// and it owns the query's one initial empty row. Any other shape is
		// driven by a real subplan and must fire once per row that subplan
		// delivers — zero rows, zero firings (rmp #2512).
		mp := exec.NewMergePattern(child, mutator).
			WithLabelSource(mergeLabelSource(labelSrc)).
			WithLeadingClause(p.Child == nil)
		nodeCols := make([]int, len(p.Nodes))
		patternCols := make(map[string]int, len(p.Nodes))
		for i, n := range p.Nodes {
			if exec.PropMapHasNullLiteral(n.Props) {
				return nil, fmt.Errorf("cypher: SemanticError.MergeReadOwnWrites: MERGE pattern contains a null property literal")
			}
			if n.Bound {
				col, ok := schema[n.Var]
				if !ok {
					return nil, fmt.Errorf("cypher: MergePattern: bound variable %q unresolved", n.Var)
				}
				nodeCols[i] = col
				mp.AddBoundNode(n.Var, col)
				continue
			}
			// Every fresh position gets a real column, named or synthetic,
			// so a later hop's path-triplet registration (below) always has
			// a column to read — mirrors how CREATE's ensureNodeVar gives
			// every anonymous node a synthetic name and MergeRelationship
			// gives an anonymous relationship a synthetic schema key.
			//
			// A fresh variable repeated later in the same pattern (a cyclic
			// MERGE, rmp #3209) names one node, so the repeat shares the first
			// occurrence's column; the operator recognises the repeat by name.
			outCol := schemaWidth(schema)
			if prev, repeated := patternCols[n.Var]; repeated && n.Var != "" {
				outCol = prev
			} else {
				nodeKey := n.Var
				if nodeKey == "" {
					nodeKey = fmt.Sprintf("__anon_merge_pattern_node_%d_%d", i, outCol)
				} else {
					patternCols[n.Var] = outCol
				}
				schema[nodeKey] = outCol
			}
			nodeCols[i] = outCol
			mp.AddFreshNode(n.Var, n.Labels, n.Props, outCol)
			// Evaluate against a schema that includes the pattern's own node
			// columns assigned so far (this position and every earlier one), so
			// an inline property can reference a fresh same-pattern node to its
			// left — e.g. `(a {id:1})-[:R]->(b {k: a.id})`. The operator widens
			// the row with those bindings at runtime (bindingEvalRow, #2024). A
			// driving-row reference still resolves: the driving columns are a
			// subset of this schema.
			if fn := maybePropsEvalFn(n.PropsAST, copySchema(schema), params, reg, mutator, bopts); fn != nil {
				mp.WithNodePropsEvalFn(fn)
			}
		}
		for i, h := range p.Hops {
			if exec.PropMapHasNullLiteral(h.RelProps) {
				return nil, fmt.Errorf("cypher: SemanticError.MergeReadOwnWrites: MERGE pattern contains a null property literal")
			}
			relCol := schemaWidth(schema)
			relKey := h.RelVar
			if relKey == "" {
				relKey = fmt.Sprintf("__anon_merge_pattern_rel_%d_%d", i, relCol)
			}
			schema[relKey] = relCol
			mp.AddHop(h.RelVar, relCol, h.RelType, h.RelProps, h.Undirected, h.Reversed)
			// Row-aware inline relationship property map on this hop: when it
			// carries a non-literal value (a variable reference, property access,
			// or arithmetic — e.g. `{kind: row.pk}`), install a per-row evaluator
			// so the value drives BOTH the whole-pattern search predicate and the
			// created edge's properties, on par with the both-endpoints-bound
			// MergeRelationship fast path. Evaluated against propsSchema (the
			// driving-row snapshot taken before any of this pattern's own columns
			// were added), matching the row the operator hands the evaluator. A
			// $param value needs no evaluator — WithParams below resolves it to a
			// literal. Attaches to the hop just added via AddHop. Without this the
			// value would be silently dropped from both the search and the write.
			// Evaluate against the schema including every node column (assigned
			// above) plus earlier hop columns, so a hop's inline property can
			// reference a fresh same-pattern node — e.g. `(a)-[:R {k: a.id}]->(b)`
			// (#2024). Driving-row references still resolve (subset).
			if fn := maybePropsEvalFn(h.RelPropsAST, copySchema(schema), params, reg, mutator, bopts); fn != nil {
				mp.WithHopPropsEvalFn(fn)
				// A hop whose inline property map references a fresh same-pattern
				// node must be evaluated per binding, not via the once-per-row
				// precompute that runs before any position is bound (#2024).
				if exprRefsAnyVar(h.RelPropsAST, mergePatternNodeVars(p)) {
					mp.MarkHopRefsPatternNode()
				}
			}
			if bopts != nil {
				// A path step runs in pattern order, from position i to position
				// i+1, whatever the stored direction of the hop: the path's next
				// node is position i+1, and the reconstruction resolves the stored
				// orientation from the edge itself (pathHopStoredInverted). The
				// step used to be swapped for an incoming hop, which made
				// `MERGE p = (a)<-[:R]-(b) …` repeat a and drop b from nodes(p)
				// (rmp #3217).
				srcCol, dstCol := nodeCols[i], nodeCols[i+1]
				step := pathChainStep{srcCol: srcCol, edgeCol: relCol, dstCol: dstCol, edgeType: h.RelType}
				bopts.expandTripletSeq = append(bopts.expandTripletSeq, step)
			}
		}
		if len(params) > 0 {
			if mp, err = mp.WithParams(params); err != nil {
				return nil, err
			}
		}
		if mp, err = mp.WithActions(p.OnCreate, p.OnMatch); err != nil {
			return nil, err
		}
		// Per-row evaluators for non-literal ON CREATE / ON MATCH SET RHS on
		// any chain node or relationship variable (#1965). The schema is
		// captured AFTER every pattern column was assigned above, so it
		// matches the emitted row the operator hands the evaluator (nodes at
		// their output columns, relationships at theirs).
		actionSchema := copySchema(schema)
		// The same snapshot is the operator's full row scope, so an ON CREATE /
		// ON MATCH action may name a variable a PRECEDING clause bound and not
		// only one this pattern introduces (rmp #2511). Without it such a target
		// resolved to nothing and its write was dropped silently.
		mp.WithSchema(actionSchema).WithOuterRelCols(mergeOuterRelCols(actionSchema, bopts))
		mp.WithActionEvals(
			buildMergeActionEvals(p.OnCreateExprs, actionSchema, params, reg, mutator, bopts),
			buildMergeActionEvals(p.OnMatchExprs, actionSchema, params, reg, mutator, bopts),
		)
		mp.WithSetAllActions(
			buildMergeSetAllActions(p.OnCreateSetAll, actionSchema, params, reg, mutator, bopts),
			buildMergeSetAllActions(p.OnMatchSetAll, actionSchema, params, reg, mutator, bopts),
		)
		if constraintReg != nil {
			mp.WithConstraints(constraintReg, idxMgr)
		}
		return mp, nil

	case *ir.Merge:
		child, err := buildOperatorWrite(p.Child, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		// Extract the labels from the pattern string; the property map is the
		// parsed head-node map (p.NodePropsAST), whose keys are never re-read
		// from text (rmp #3180). The bound vars become the output schema
		// columns.
		for _, v := range p.BoundVars {
			if v != "" {
				schema[v] = schemaWidth(schema)
			}
		}
		schemaCopy := copySchema(schema)
		labels := parseNodePatternLabels(p.Pattern)
		props := p.NodePropsAST
		// MERGE with a null property literal can never match its own write —
		// null property comparisons are tri-valued false — so the spec
		// rejects the pattern as MergeReadOwnWrites at runtime. A pattern
		// with a relationship never reaches this lone-node operator (the IR
		// routes it to MergeRelationship or MergePattern, which run the same
		// check), so the head node's map is the only one.
		if exec.PropMapHasNullLiteral(props) {
			return nil, fmt.Errorf("cypher: SemanticError.MergeReadOwnWrites: MERGE pattern contains a null property literal")
		}
		// Real MERGE search (T930): scan the live graph for a node whose
		// labels are a superset of `labels` AND whose properties equal every
		// (key, value) parsed from `props`. When matches are found the ON
		// MATCH branch fires; only zero matches drives the ON CREATE branch.
		// Single-writer serialisation in the engine keeps concurrent MERGE
		// callers from racing to a phantom zero-match result.
		// The property-index access path (rmp #2812), under the same kill switch as
		// the equality seek: with an index covering a (label, property) of the
		// pattern the candidates come from that index, re-checked in full, and the
		// probe itself declines whenever it cannot prove its answer complete for
		// this transaction (see merge_index_probe.go).
		// The MERGE lookup is the paged seek with its recheck at the
		// transaction's current snapshot (task 3455).
		var prober exec.MergeIndexProber
		if ps := pagedOfLabelSrc(labelSrc); ps != nil {
			prober = pagedMergeProber{ps: ps}
		}
		searchFn, sfErr := exec.NewMergeSearchFnWithProbe(labels, props, params, mutator, mergeLabelSource(labelSrc), prober)
		if sfErr != nil {
			return nil, sfErr
		}
		m, buildErr := exec.NewMerge(
			firstVar(p.BoundVars),
			labels,
			props,
			p.OnCreate, p.OnMatch,
			searchFn,
			schemaCopy,
			child,
			mutator,
		)
		if buildErr != nil {
			return nil, buildErr
		}
		if len(params) > 0 {
			if m, buildErr = m.WithParams(params); buildErr != nil {
				return nil, buildErr
			}
		}
		if constraintReg != nil {
			m.WithConstraints(constraintReg, idxMgr)
		}
		// Label posting list for the row-aware search, so a per-row MERGE key
		// examines the label's population instead of the whole graph (#2217).
		m.WithLabelSource(mergeLabelSource(labelSrc))
		// The same index access path for the row-aware search (rmp #2812), which is
		// the one the UNWIND-MERGE bulk-ingest idiom drives.
		m.WithIndexProber(prober)
		// p.Child == nil is the LEADING-clause plan shape: the MERGE has no
		// driving clause, so buildOperatorWrite gave it a SingleRow leaf above
		// and it owns the query's one initial empty row. Any other shape fires
		// once per row its subplan delivers — zero rows, zero firings (#2512).
		m.WithLeadingClause(p.Child == nil)
		// An ON CREATE / ON MATCH action may target a RELATIONSHIP bound by a
		// preceding clause. The operator resolves a node target through
		// schemaCopy already; a relationship needs its endpoint/handle triplet
		// too, and without it the write was dropped silently (rmp #2511).
		m.WithOuterRelCols(mergeOuterRelCols(schemaCopy, bopts))
		// Row-aware property map: when the IR carried a *ast.MapLiteral whose
		// values include non-literal expressions (variable references,
		// property accesses, parameter forms outside `$name`), install a
		// PropsEvalFn that resolves them per row. The closure draws its
		// schema from the snapshot taken right after the boundvars were
		// added (schemaCopy), which mirrors the row layout the Merge
		// operator sees at runtime.
		if fn := maybePropsEvalFn(p.NodePropsAST, schemaCopy, params, reg, mutator, bopts); fn != nil {
			m.WithPropsEvalFn(fn)
		}
		// Per-row evaluators for non-literal ON CREATE / ON MATCH SET RHS
		// (e.g. `ON MATCH SET n.num = n.num + 1`). Without these the operator
		// silently drops the assignment (#1965). schemaCopy matches the
		// combined row the operator hands the evaluator.
		m.WithActionEvals(
			buildMergeActionEvals(p.OnCreateExprs, schemaCopy, params, reg, mutator, bopts),
			buildMergeActionEvals(p.OnMatchExprs, schemaCopy, params, reg, mutator, bopts),
		)
		m.WithSetAllActions(
			buildMergeSetAllActions(p.OnCreateSetAll, schemaCopy, params, reg, mutator, bopts),
			buildMergeSetAllActions(p.OnMatchSetAll, schemaCopy, params, reg, mutator, bopts),
		)
		return m, nil

	case *ir.CallSubquery:
		// CALL { … } in a writing statement (rmp #2046). Both sides are built by
		// this builder, which hands every read node to [buildOperator], so a body
		// that writes gets its write operators and a read-only body is unchanged.
		cb := &callSubqueryChildBuilder{
			walker: walker, labelSrc: labelSrc, reg: reg, params: params, idxMgr: idxMgr, bopts: bopts,
			write: true, mutator: mutator, constraintReg: constraintReg,
		}
		if p.InTransactions {
			// One batch of CALL { … } IN TRANSACTIONS (rmp #3201).
			return buildInTxBatch(p, schema, argByTag, bopts, cb)
		}
		return buildCallSubquery(p, schema, argByTag, bopts, cb)

	case *ir.Foreach:
		// Build the outer (driving) plan first; its vars enter the schema.
		outer, err := buildOperatorWrite(p.Outer, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		// Snapshot the outer schema keys: the loop variable and any variable the
		// body introduces are scoped to the FOREACH body and must NOT remain
		// visible after it. The body sub-plan is correlated (it reads the outer
		// row via the Argument leaf), so it is built against the SAME schema; the
		// keys it adds are removed again below.
		preKeys := make(map[string]struct{}, len(schema))
		for k := range schema {
			preKeys[k] = struct{}{}
		}
		outerFacts := bopts.snapshotScopeFacts()
		arg := exec.NewArgument()
		if argByTag != nil {
			argByTag[p.ArgTag] = arg
		}
		inner, err := buildOperatorWrite(p.Inner, walker, labelSrc, reg, params, schema, mutator, constraintReg, idxMgr, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		if argByTag != nil {
			delete(argByTag, p.ArgTag)
		}
		// Restore the schema to the outer-only set: the FOREACH operator emits
		// the outer row unchanged, so downstream must not see the body's columns.
		for k := range schema {
			if _, was := preKeys[k]; !was {
				delete(schema, k)
			}
		}
		bopts.restoreScopeFacts(outerFacts)
		return exec.NewForeach(outer, inner, arg), nil

	default:
		// Fall through to the read-operator builder, handing it the procedure
		// registry the write path now carries on bopts (rmp #2229). Passing nil
		// here made a `CALL db.*` unresolvable in any statement the classifier
		// deemed a write, including a read-only one misclassified by a comment.
		// writeDeferred stops the read builder handing this same node straight
		// back through writeFallback (rmp #3207).
		prev := bopts.writeDeferred
		bopts.writeDeferred = plan
		op, err := buildOperator(plan, walker, labelSrc, reg, params, schema, idxMgr, bopts.procReg, argByTag, bopts)
		bopts.writeDeferred = prev
		return op, err
	}
}

// setSnap returns the set of keys present in m as a struct{} map. Used by
// the plain-Apply builder to remember which metadata entries existed
// before the inner-side build so newly-added entries can be offset by
// outerWidth post-merge.
func setSnap[V any](m map[string]V) map[string]struct{} {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(m))
	for k := range m {
		out[k] = struct{}{}
	}
	return out
}

// buildStateSnapshot is the builder state a plan-shape recogniser has to be able
// to put back when it BUILDS a subtree and then declines it.
//
// A recogniser that declines BEFORE building costs nothing to unwind, which is why
// both columnar recognisers run every check they can against a hypothetical schema
// first. One that declines AFTER — because the operator it got back is not the one
// it needed — leaves behind the schema columns and the per-query metadata the build
// already recorded, and buildOperatorRec then re-builds the SAME subtree from
// scratch on top of them. The second build appends its columns PAST the first's, so
// every variable's recorded column points beyond the end of the row the operators
// actually emit. [exec.Expand] answers an out-of-range source column by skipping the
// row silently, so the query runs, returns no error, and yields ZERO rows.
//
// That is not hypothetical: it is the second half of rmp #2665. Installing a
// Profiler made [tryBuildColumnarExpandFilterChain] decline after its build, and
// `MATCH (a:Person)-[:KNOWS]->(b:Person) RETURN b.salary` — 960000 rows under Run —
// reported rows=0 at every level above the leaf, as a SUCCESS. Measured on the
// 300-node fixture: schema went from {a:0, a__dup:1, __anon_0:2, b:3} to
// {a:4, a__dup:5, __anon_0:6, b:7} over a row four columns wide.
//
// Fixing the assertion (see [exec.UnwrapProfiled]) removes the only decline that was
// reachable; this restores the property both recognisers already DOCUMENT — that a
// non-match never half-mutates the real schema — for the defensive fall-throughs
// that remain, so a future one cannot reopen the same silent-wrong-answer hole.
//
// The maps are copied whole rather than diffed, so a key the build OVERWROTE is put
// back with its previous value and not merely deleted. Nothing is allocated when
// there is nothing to remember: both recognisers require an EMPTY schema to run at
// all, and the metadata maps are usually empty at that point too, so
// [copyMetaMap] returns nil and the snapshot costs one struct on the stack.
type buildStateSnapshot struct {
	schema       map[string]int
	edgeVarMeta  map[string]edgeVarInfo
	pathVarMeta  map[string]pathVarInfo
	pathVarChain map[string]pathChainInfo
	vleRelMeta   map[string]vleRelInfo
	tripletLen   int
}

// snapshotBuildState captures schema and the bopts state a read subtree build
// records, so [buildStateSnapshot.restore] can undo it. bopts may be nil.
//
// The covered set is what a Projection → Selection* → Expand → scan build writes:
// the schema, the relationship- and path-variable metadata
// buildIRProjection later reads back, and the append-only expand triplet
// sequence. The remaining per-build maps (the scalar-column sets, the pending
// path predicates) are written only by aggregation, shortest-path and named-path
// lowerings, none of which can appear inside a subtree these recognisers admit.
func snapshotBuildState(schema map[string]int, bopts *buildOpts) buildStateSnapshot {
	snap := buildStateSnapshot{schema: copyMetaMap(schema)}
	if bopts == nil {
		return snap
	}
	snap.edgeVarMeta = copyMetaMap(bopts.edgeVarMeta)
	snap.pathVarMeta = copyMetaMap(bopts.pathVarMeta)
	snap.pathVarChain = copyMetaMap(bopts.pathVarChain)
	snap.vleRelMeta = copyMetaMap(bopts.vleRelMeta)
	snap.tripletLen = len(bopts.expandTripletSeq)
	return snap
}

// restore puts schema and the bopts state back as they were when the snapshot was
// taken. schema is restored IN PLACE because the caller holds the same map.
//
// A metadata map that did not exist before the build is left as an empty map
// rather than set back to nil: the builder creates these lazily and only ever
// reads them through an ordinary lookup, so an empty map and a nil one are
// indistinguishable to every reader, and assigning nil back would differ from the
// pre-build state only in a way no code can observe.
func (s buildStateSnapshot) restore(schema map[string]int, bopts *buildOpts) {
	restoreMetaMap(schema, s.schema)
	if bopts == nil {
		return
	}
	restoreMetaMap(bopts.edgeVarMeta, s.edgeVarMeta)
	restoreMetaMap(bopts.pathVarMeta, s.pathVarMeta)
	restoreMetaMap(bopts.pathVarChain, s.pathVarChain)
	restoreMetaMap(bopts.vleRelMeta, s.vleRelMeta)
	if s.tripletLen <= len(bopts.expandTripletSeq) {
		bopts.expandTripletSeq = bopts.expandTripletSeq[:s.tripletLen]
	}
}

// copyMetaMap returns a shallow copy of m, or nil when m is nil or empty.
func copyMetaMap[V any](m map[string]V) map[string]V {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]V, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// restoreMetaMap resets live to hold exactly the entries of snap. live may be nil
// (the build never created it), in which case there is nothing to undo.
func restoreMetaMap[V any](live, snap map[string]V) {
	if live == nil {
		return
	}
	clear(live)
	for k, v := range snap {
		live[k] = v
	}
}

// schemaBinding is one variable's place in a row: its name and its column.
type schemaBinding struct {
	name string
	col  int
}

// schemaWalk is a query's schema flattened into a fixed traversal order.
//
// populateRowCtx runs once per ROW and used to obtain that order by ranging the
// schema map, so every row paid a Go map iteration — `internal/runtime/maps.
// (*Iter).Next` measured 7.18% of all engine CPU on a scan-and-filter workload,
// with the string hashing beneath it on top (docs/cpu-vs-neo4j-memgraph-2026-08-11.md
// §5). The order is a pure function of the schema, which is fixed for a whole
// execution, so it is derived once and walked as a slice thereafter.
//
// Bindings are ordered by COLUMN, not by name, so the walk reads the row left to
// right instead of jumping around it.
//
// The walk's order is also the slot order of the [expr.RowContext] a plan builds
// ([newWalkLayout]): variable i of the walk is stored in slot i, so the per-row
// path writes no map at all (rmp #2876).
type schemaWalk []schemaBinding

// newSchemaWalk flattens schema into a column-ordered walk.
func newSchemaWalk(schema map[string]int) schemaWalk {
	w := make(schemaWalk, 0, len(schema))
	for name, col := range schema {
		w = append(w, schemaBinding{name: name, col: col})
	}
	slices.SortFunc(w, func(a, b schemaBinding) int { return a.col - b.col })
	return w
}

// rowSchema is a row layout frozen at plan-build time: the schema snapshot, the
// column-ordered walk derived from it, and the width a [expr.RowContext] built
// against it must be sized to. It is the plan-time carrier that keeps
// [newSchemaWalk] off the per-row path.
//
// Every ingredient a per-row RowContext build needs is a pure function of a
// schema that is fixed for the whole execution, yet the row-context builders
// used to re-derive them from a bare map on EVERY ROW — one slice allocation and
// one slices.SortFunc per row. Measured on this tree with exact
// (MemProfileRate=1) bracketed allocation profiles (bench/audit352,
// schemawalk_hoist_test.go), the walk was 64.57% of all objects allocated by
// `RETURN DISTINCT p.bucket`, 17.75% by `RETURN p.bucket + 1, count(*)` and
// 15.70% by an UNWIND over a scan.
//
// Both reference engines make the per-row form unrepresentable rather than
// merely discouraged: Memgraph assigns Symbol::position_ once in
// SymbolTable::CreateSymbol and reads elems_[symbol.position()]; Neo4j allocates
// slots once in SlotAllocation.allocateSlots and addresses two flat arrays.
// Neither derives a binding order at runtime, and neither sorts per row. Taking
// the bare map out of the builders' signatures is what applies the same
// discipline here: the per-row path can no longer be reached with a map, so the
// derivation cannot silently return to it.
//
// # Concurrency
//
// A rowSchema is WRITTEN ONCE, by [newRowSchema], before the closure that
// captures it exists, and is READ-ONLY from then on. That is what makes it safe
// to share across the parallel scan/project workers, which call a single
// captured closure from several goroutines at once: they only read cols, walk
// and width, and no code path mutates any of the three after construction.
// Neither the struct nor the map it carries may be mutated once it has been
// handed to a closure.
type rowSchema struct {
	// cols is the snapshot walk and width were derived from. Holding it here is
	// what makes the three mutually consistent BY CONSTRUCTION: a caller cannot
	// pair a walk taken from one map with a width taken from another, because
	// only [newRowSchema] can build the triple. It is also the map a caller
	// consults for a direct column lookup against the same snapshot.
	cols map[string]int
	// walk is cols flattened into column order — the traversal [populateRowCtx]
	// runs per row.
	walk schemaWalk
	// width sizes the RowContext slots and selects pooled-vs-fresh in
	// [acquireRowCtx]. It is len(cols), deliberately NOT [schemaWidth]: the two
	// differ whenever buildIRProjection has registered secondary
	// expression-string keys, and swapping one for the other would change which
	// rows take the pooled path. That is a behaviour change, not a tidy-up.
	width int
}

// newRowSchema freezes schema into a [rowSchema]. It is the ONLY caller of
// [newSchemaWalk], and it must be called at plan-build time — never from inside
// a per-row closure, which is the whole point of the type.
//
// schema is retained, not copied: callers that need a snapshot independent of a
// later mutation pass a [copySchema] result, exactly as they did when they
// captured the bare map.
func newRowSchema(schema map[string]int) rowSchema {
	return rowSchema{cols: schema, walk: newSchemaWalk(schema), width: len(schema)}
}

// copySchema returns a shallow copy of the schema map.
func copySchema(schema map[string]int) map[string]int {
	cp := make(map[string]int, len(schema))
	for k, v := range schema {
		cp[k] = v
	}
	return cp
}

// restoreSchema overwrites schema in place so it holds exactly snap's entries.
//
// It is the counterpart of [copySchema] for an Apply-family operator whose
// output row is its OUTER row unchanged: the inner subtree is built against the
// same shared map — it must resolve the correlation variables at their outer
// column indices — and every column it registers there is private to it. Both
// directions matter, so a plain re-add would not do: entries the inner build
// ADDED have to go (they inflate schemaWidth past the forwarded row's real
// width) and entries it DELETED or REBASED, which buildIRProjection's
// post-projection reset does to the whole map, have to come back. The map is
// mutated rather than replaced because callers up the recursion hold the same
// reference.
//
// Used by the SemiApply and AntiSemiApply builders (rmp #2779). The
// *ir.RollUpApply case performs the same restore inline and then registers the
// one extra column that operator adds.
func restoreSchema(schema, snap map[string]int) {
	for k := range schema {
		if _, keep := snap[k]; !keep {
			delete(schema, k)
		}
	}
	for k, v := range snap {
		schema[k] = v
	}
}

// schemaWidth returns the actual row width implied by schema: the maximum
// column index present plus one. This is the correct "next available column
// index" to use when appending a new column to the row.
//
// Using len(schema) directly is incorrect when buildIRProjection has registered
// secondary expression-string keys (e.g. schema["[1,2,3]"] == schema["lst"] ==
// 0 for "WITH [1,2,3] AS lst"), because those secondary entries inflate
// len(schema) without adding real row columns.
func schemaWidth(schema map[string]int) int {
	maxIdx := -1
	for _, idx := range schema {
		if idx > maxIdx {
			maxIdx = idx
		}
	}
	return maxIdx + 1
}

// mapLiteralHasNonLiteralValue reports whether ml carries at least one value
// whose evaluation requires a row context — anything other than a primitive
// literal (Int / Float / String / Bool / Null) or a parameter reference
// (`$name`). Used by the MERGE physical builder to decide whether to install
// a per-row [exec.PropsEvalFn].
func mapLiteralHasNonLiteralValue(ml *ast.MapLiteral) bool {
	if ml == nil {
		return false
	}
	for _, v := range ml.Values {
		switch v.(type) {
		case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral,
			*ast.BoolLiteral, *ast.NullLiteral, *ast.Parameter:
			continue
		}
		return true
	}
	return false
}

// buildPropsEvalFn constructs a [exec.PropsEvalFn] closure that evaluates the
// key→expression pairs in ml against each incoming row at runtime. It is used
// when the property map for a CreateNode or CreateRelationship contains
// non-literal values (variable references, property accesses, arithmetic) that
// cannot be resolved at plan-construction time.
//
// The closure:
//  1. Builds an [expr.RowContext] from the current row using the captured schema
//     and mutator (for upgrading IntegerValue(NodeID) → NodeValue with properties).
//  2. Calls [evalRow] on each value expression in ml, so a value that is an
//     EXISTS { … }, a COUNT { … } or a pattern predicate is evaluated rather
//     than refused (rmp #2781).
//  3. Converts the resulting [expr.Value] to [lpg.PropertyValue]; entries that
//     evaluate to Null or to an unsupported type are silently omitted — except
//     that, when mergeContext is true, a value that evaluates to null instead
//     fails the statement with SemanticError.MergeReadOwnWrites (see below).
//
// mergeContext distinguishes a CREATE property map from a MERGE property
// predicate. On CREATE, assigning a null value to a property is a no-op, so a
// null-evaluated entry is omitted. On MERGE the property map is also the search
// predicate, and openCypher forbids merging on a null property value (it can
// never match its own write); the literal case is rejected at build time via
// [exec.PropMapHasNullLiteral], and this raises the same
// MergeReadOwnWrites error for a value that only evaluates to null at runtime
// (e.g. `MERGE (n:L {p: row.missing})`) rather than silently merging with the
// key omitted (#2023).
//
// A nil ml produces a nil closure (no-op).
func buildPropsEvalFn(
	ml *ast.MapLiteral,
	schemaCopy map[string]int,
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	mutator exec.GraphMutator,
	bopts *buildOpts,
	mergeContext bool,
) exec.PropsEvalFn {
	if ml == nil {
		return nil
	}
	// Snapshot keys and value expressions so the closure is self-contained.
	keys := make([]string, len(ml.Keys))
	copy(keys, ml.Keys)
	vals := make([]ast.Expression, len(ml.Values))
	copy(vals, ml.Values)
	// Snapshot the scalar-column set: any column that flows from an UNWIND
	// element variable or an aggregate output is numeric and must NOT be
	// upgraded to a NodeValue when it numerically coincides with an internal
	// node id. Without this guard a CREATE that consumes the unwound element
	// as a property value (e.g. `UNWIND range(0, 15) AS i CREATE ({count:
	// i})`) intermittently stores a NodeValue (which reads back as null) for
	// whichever element happens to match a freshly-allocated node id.
	var scalarSnap map[string]struct{}
	if bopts != nil {
		nScalar := len(bopts.scalarCols)
		nAlias := len(bopts.projAliasScalarCols)
		if nScalar+nAlias > 0 {
			scalarSnap = make(map[string]struct{}, nScalar+nAlias)
			for k := range bopts.scalarCols {
				scalarSnap[k] = struct{}{}
			}
			// projAliasScalarCols also covers integer-typed projection
			// aliases (e.g. `WITH foo.x AS x`) whose integer value can
			// numerically coincide with a real NodeID. Without folding
			// it into scalarSnap, the closure's buildRowCtxFromMutator
			// upgrades `x` to a NodeValue and the downstream property
			// evaluation (`{x: x}` in a MERGE pattern) drops the entry
			// because exprValueToLPGProp rejects NodeValue — leaving
			// the MERGE search predicate under-filtered and matching
			// every :N node regardless of `x`. Closes Merge1 [9] flake.
			for k := range bopts.projAliasScalarCols {
				scalarSnap[k] = struct{}{}
			}
		}
	}

	schemaCopy = writeEvalRowSchema(schemaCopy, vals...)
	relSnap := edgeVarSnapshot(bopts, schemaCopy)
	mrs := newMutatorRowSchema(schemaCopy)
	return func(row exec.Row) ([]exec.PropEntry, error) {
		// Build a RowContext that can resolve variable bindings and node
		// property accesses from the current row.
		rowCtx := buildRowCtxFromMutator(row, mrs, mutator, scalarSnap, relSnap)

		var out []exec.PropEntry
		for i, k := range keys {
			// evalRow, not expr.Eval: a property VALUE is an ordinary
			// expression and may be an EXISTS { … }, a COUNT { … } or a
			// pattern predicate, exactly as the same expression may be in a
			// RETURN item. Calling expr.Eval here bypassed buildOpts entirely,
			// so the two evaluators #2660 wired onto the write path never
			// reached this closure and every such value failed with
			// "not supported in this evaluation context" (rmp #2781). evalRow
			// degrades to expr.Eval by itself when bopts carries no evaluator
			// — the public BuildPlanWithMutator path — so that path is
			// unchanged.
			v, evalErr := evalRow(bopts, vals[i], rowCtx, params, reg)
			if evalErr != nil {
				// Fail-stop: a runtime error evaluating a property value fails
				// the statement rather than being swallowed into a silently
				// dropped property (audit 2026-07-13 cypher/security F3).
				return nil, evalErr
			}
			if v == nil || expr.IsNull(v) {
				if mergeContext {
					// A MERGE property that evaluates to null at runtime can
					// never match its own write; openCypher raises
					// MergeReadOwnWrites, matching the literal-null build-time
					// guard rather than silently merging with the key omitted.
					return nil, fmt.Errorf("cypher: SemanticError.MergeReadOwnWrites: MERGE property %q evaluates to null", k)
				}
				continue // openCypher: assigning null to a property is a no-op
			}
			if !isStorableProperty(v) {
				// A map or a nested collection is InvalidPropertyType — reject
				// rather than store an unserialisable value or drop it silently.
				return nil, fmt.Errorf("exec: property %s: %w", k, exec.ErrNestedPropertyValue)
			}
			if listHasNullElement(v) {
				// A stored list cannot contain null: refuse rather than drop the
				// key (rmp #2941).
				return nil, errNullListElementProperty("property", k)
			}
			pv, ok := exprValueToLPGProp(v)
			if !ok {
				// A node- or relationship-valued property is InvalidPropertyType
				// (property values are primitives or homogeneous lists of
				// primitives) — raise rather than silently drop the key (#2025).
				//
				// The lone exception is the scalar-vs-NodeID mis-upgrade: a
				// scalar integer from a known scalar column (an UNWIND element,
				// an aggregate output, or an integer projection alias) can be
				// upgraded to a NodeValue by buildRowCtxFromMutator when it
				// coincides with a live node id. scalarSnap normally prevents
				// that upgrade; when the source expression is a bare reference
				// to such a column, drop the mis-upgrade rather than error
				// (Merge1 flake guard) — a genuine entity reference is never a
				// scalar column.
				//
				// A PATH is equally unstorable and equally silent when dropped,
				// so the guard classifies by [isEntityPropertyValue] — which also
				// reaches an entity nested inside a list (rmp #2816).
				if isEntityPropertyValue(v) {
					if !valueExprIsScalarCol(vals[i], scalarSnap) {
						return nil, errEntityPropertyValue("property", k)
					}
					continue // scalar-vs-NodeID mis-upgrade: drop, as before
				}
				return nil, errUnstorablePropertyValue("property", k)
			}
			out = append(out, exec.PropEntry{Key: k, Value: pv})
		}
		return out, nil
	}
}

// valueExprIsScalarCol reports whether e is a bare reference to a known scalar
// column (an UNWIND element, aggregate output, or integer projection alias, per
// scalarSnap). Such a column's integer value can be mis-upgraded to a NodeValue
// by buildRowCtxFromMutator when it coincides with a live node id; a genuine
// node/relationship variable is never a scalar column. Used to distinguish a
// mis-upgrade (drop) from a real entity-valued property (InvalidPropertyType).
func valueExprIsScalarCol(e ast.Expression, scalarSnap map[string]struct{}) bool {
	if scalarSnap == nil {
		return false
	}
	v, ok := e.(*ast.Variable)
	if !ok {
		return false
	}
	_, isScalar := scalarSnap[v.Name]
	return isScalar
}

// maybePropsEvalFn returns a per-row property evaluator for propsAST when it is
// a *ast.MapLiteral carrying at least one non-literal value, or nil otherwise
// (an absent map, a non-map expression, or an all-literal / $param-only map that
// needs no per-row evaluation — $param references are resolved once at build
// time via the operator's WithParams). It centralises the "type-assert
// *ast.MapLiteral, gate on mapLiteralHasNonLiteralValue, build the evaluator"
// sequence shared by every MERGE property-map call site — the relationship fast
// path, the compound pattern's fresh nodes and hops, and the lone-node path — so
// the non-literal detection and evaluator construction stay in one place and
// cannot drift apart across sites. schema is the row layout the evaluator
// resolves against (the caller snapshots it for the row the operator will hand
// the evaluator).
// maybePropsEvalFn is the MERGE property-map entry point, so it builds the
// evaluator in merge context: a value that evaluates to null at runtime raises
// SemanticError.MergeReadOwnWrites rather than being omitted (#2023).
func maybePropsEvalFn(
	propsAST ast.Expression,
	schema map[string]int,
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	mutator exec.GraphMutator,
	bopts *buildOpts,
) exec.PropsEvalFn {
	ml, ok := propsAST.(*ast.MapLiteral)
	if !ok || ml == nil || !mapLiteralHasNonLiteralValue(ml) {
		return nil
	}
	return buildPropsEvalFn(ml, schema, params, reg, mutator, bopts, true)
}

// maybeMapEvalFn returns a per-row [exec.MapEvalFn] for the SET-map source map
// mapAST when it is a *ast.MapLiteral carrying at least one non-literal value,
// or nil otherwise (an absent map, a non-map expression, or an all-literal /
// $param-only map that WithParams resolves at build time). It is the SET-map
// analogue of [maybePropsEvalFn]; the difference is that its evaluator reports
// null-valued keys (see [buildMapEvalFn]) because SET-map semantics REMOVE such
// keys rather than omit them.
func maybeMapEvalFn(
	mapAST ast.Expression,
	schema map[string]int,
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	mutator exec.GraphMutator,
	bopts *buildOpts,
) exec.MapEvalFn {
	ml, ok := mapAST.(*ast.MapLiteral)
	if !ok || ml == nil || !mapLiteralHasNonLiteralValue(ml) {
		return nil
	}
	return buildMapEvalFn(ml, schema, params, reg, mutator, bopts)
}

// buildMapEvalFn constructs an [exec.MapEvalFn] closure that evaluates the
// key→expression pairs in ml against each incoming row for a `SET x = {…}` /
// `SET x += {…}` operator. It mirrors [buildPropsEvalFn] but, instead of
// silently omitting a key whose value evaluates to null, it reports that key in
// nullKeys — SET-map semantics delete such keys from the target (openCypher:
// `SET n += {k: null}` removes k). Runtime evaluation errors and every invalid
// property type fail-stop; only the shared scalar-vs-NodeID mis-upgrade is
// dropped. A nil ml produces a nil closure.
func buildMapEvalFn(
	ml *ast.MapLiteral,
	schemaCopy map[string]int,
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	mutator exec.GraphMutator,
	bopts *buildOpts,
) exec.MapEvalFn {
	if ml == nil {
		return nil
	}
	keys := make([]string, len(ml.Keys))
	copy(keys, ml.Keys)
	vals := make([]ast.Expression, len(ml.Values))
	copy(vals, ml.Values)
	scalarSnap := scalarColSnapshot(bopts)
	schemaCopy = writeEvalRowSchema(schemaCopy, vals...)
	relSnap := edgeVarSnapshot(bopts, schemaCopy)
	mrs := newMutatorRowSchema(schemaCopy)

	return func(row exec.Row) ([]exec.PropEntry, []string, error) {
		rowCtx := buildRowCtxFromMutator(row, mrs, mutator, scalarSnap, relSnap)
		var entries []exec.PropEntry
		var nullKeys []string
		for i, k := range keys {
			// evalRow, not expr.Eval — same reason as [buildPropsEvalFn]:
			// a SET-map value is an ordinary expression and may carry a
			// subquery or a pattern predicate (rmp #2781).
			v, evalErr := evalRow(bopts, vals[i], rowCtx, params, reg)
			if evalErr != nil {
				return nil, nil, evalErr
			}
			if v == nil || expr.IsNull(v) {
				// SET-map null: mark the key for removal (not a silent omit).
				nullKeys = append(nullKeys, k)
				continue
			}
			if !isStorableProperty(v) {
				return nil, nil, fmt.Errorf("exec: property %s: %w", k, exec.ErrNestedPropertyValue)
			}
			// An entity-valued entry is InvalidPropertyType and is REFUSED, not
			// dropped (rmp #2816). Dropping it made `SET n = {k: b}` report
			// success while writing nothing — and, because `=` is a REPLACE, the
			// dropped entry still cleared every key the entity already carried.
			if isEntityPropertyValue(v) {
				if !valueExprIsScalarCol(vals[i], scalarSnap) {
					return nil, nil, errEntityPropertyValue("property", k)
				}
				continue // scalar-vs-NodeID mis-upgrade: drop, as before
			}
			// A list with a null element is refused, not dropped: dropping it
			// made `SET n += {k: [1, null]}` report success and keep the old
			// value (rmp #2941).
			if listHasNullElement(v) {
				return nil, nil, errNullListElementProperty("property", k)
			}
			pv, ok := exprValueToLPGProp(v)
			if !ok {
				return nil, nil, errUnstorablePropertyValue("property", k)
			}
			entries = append(entries, exec.PropEntry{Key: k, Value: pv})
		}
		return entries, nullKeys, nil
	}
}

// buildExprMapEvalFn constructs an [exec.ExprValueEvalFn] closure that
// evaluates a whole map-valued RHS expression (exprAST) against each incoming
// row for a `SET n = <expr>` / `SET n += <expr>` operator. It returns the raw
// evaluated value; the exec operator dispatches on its runtime kind (map →
// write entries, node/relationship → copy properties, null → clear for `=` /
// no-op for `+=`, any other kind → TypeError). The schema includes the entity
// var, so a self-reference resolves against the pre-SET state. A nil exprAST
// yields a closure returning null (the empty/clear case).
func buildExprMapEvalFn(
	exprAST ast.Expression,
	schemaCopy map[string]int,
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	mutator exec.GraphMutator,
	bopts *buildOpts,
) exec.ExprValueEvalFn {
	scalarSnap := scalarColSnapshot(bopts)
	schemaCopy = writeEvalRowSchema(schemaCopy, exprAST)
	relSnap := edgeVarSnapshot(bopts, schemaCopy)
	mrs := newMutatorRowSchema(schemaCopy)
	if key, value, ok := dynamicPropertyEntryArgs(exprAST); ok {
		return func(row exec.Row) (expr.Value, error) {
			rowCtx := buildRowCtxFromMutator(row, mrs, mutator, scalarSnap, relSnap)
			return evalDynamicPropertyEntry(bopts, key, value, rowCtx, params, reg)
		}
	}
	return func(row exec.Row) (expr.Value, error) {
		if exprAST == nil {
			return expr.Null, nil
		}
		rowCtx := buildRowCtxFromMutator(row, mrs, mutator, scalarSnap, relSnap)
		// evalRow, not expr.Eval — same reason as [buildPropsEvalFn]. The RHS
		// here is a whole map-valued expression (a CASE, a coalesce, a map
		// projection), any sub-expression of which may be a subquery or a
		// pattern predicate (rmp #2781).
		return evalRow(bopts, exprAST, rowCtx, params, reg)
	}
}

// dynamicPropertyEntryFunctionName mirrors the cypher/ir translator's internal
// function name for a dynamic-key SET or REMOVE target (rmp #3223); the two
// are pinned together by TestDynamicPropertyKeys_3223, which fails when they
// diverge.
const dynamicPropertyEntryFunctionName = "__dynamic_property_entry"

// dynamicPropertyEntryArgs reports whether e is the translator's dynamic-key
// entry call, and returns its key and value expressions.
func dynamicPropertyEntryArgs(e ast.Expression) (key, value ast.Expression, ok bool) {
	fi, isCall := e.(*ast.FunctionInvocation)
	if !isCall || fi.Name != dynamicPropertyEntryFunctionName || len(fi.Namespace) != 0 || len(fi.Args) != 2 {
		return nil, nil, false
	}
	return fi.Args[0], fi.Args[1], true
}

// evalDynamicPropertyEntry evaluates a dynamic-key SET or REMOVE target's key
// and value to the one-entry map {key: value} the SetAllProperties operator
// merges (rmp #3223). The key must be a STRING — "the dynamically calculated
// key must evaluate to a STRING value" (Neo4j Cypher Manual 5, SET and REMOVE,
// introduced in 5.24) — so any other kind, null included, is an
// InvalidArgumentType. A null value removes the property, as `SET n.k = null`
// does.
func evalDynamicPropertyEntry(bopts *buildOpts, key, value ast.Expression, rowCtx expr.RowContext, params map[string]expr.Value, reg expr.FunctionRegistry) (expr.Value, error) {
	k, err := evalRow(bopts, key, rowCtx, params, reg)
	if err != nil {
		return nil, err
	}
	ks, isString := k.(expr.StringValue)
	if !isString {
		kind := "Null"
		if k != nil && !expr.IsNull(k) {
			kind = k.Kind().String()
		}
		return nil, &expr.EvalError{Msg: "InvalidArgumentType: a dynamic property key must be a String, got " + kind}
	}
	v, err := evalRow(bopts, value, rowCtx, params, reg)
	if err != nil {
		return nil, err
	}
	if v == nil {
		v = expr.Null
	}
	return expr.MapValue{string(ks): v}, nil
}

// buildMergeSetAllActions builds the per-row whole-entity ON CREATE / ON MATCH
// SET actions (`SET n = <expr>` / `SET n += <expr>`) for a node Merge or
// MergePattern operator. Each carries the target variable, the `=`/`+=` flag,
// and a per-row evaluator for the RHS expression (via [buildExprMapEvalFn]);
// the operator dispatches on the evaluated value's runtime kind. Returns nil
// when there are no whole-entity items (the common case), keeping the literal
// fast path untouched. #2031.
func buildMergeSetAllActions(
	items []ir.MergeSetAll,
	schemaCopy map[string]int,
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	mutator exec.GraphMutator,
	bopts *buildOpts,
) []exec.MergeSetAllAction {
	if len(items) == 0 {
		return nil
	}
	out := make([]exec.MergeSetAllAction, 0, len(items))
	for _, it := range items {
		out = append(out, exec.MergeSetAllAction{
			TargetVar: it.TargetVar,
			IsReplace: it.IsReplace,
			Ord:       it.Ord,
			Eval:      buildExprMapEvalFn(it.Value, schemaCopy, params, reg, mutator, bopts),
		})
	}
	return out
}

// mergeOuterRelCols returns, for every relationship variable that is visible in
// schema and was bound by an [exec.Expand] in the child plan, the (src, edge,
// dst) column triplet that Expand writes into each row.
//
// A MERGE ON CREATE / ON MATCH action may target such a variable, and the merge
// operators need the triplet to resolve it: the variable's own column holds a
// bare edge handle, indistinguishable from a NodeID without this map. Before rmp
// #2511 no merge operator was given it and every such action was silently
// dropped. Returns nil when the child bound no relationship variable, which
// leaves the operators on their pattern-local dispatch.
func mergeOuterRelCols(schema map[string]int, bopts *buildOpts) map[string]exec.RelCols {
	if bopts == nil || len(bopts.edgeVarMeta) == 0 {
		return nil
	}
	out := make(map[string]exec.RelCols, len(bopts.edgeVarMeta))
	for name, info := range bopts.edgeVarMeta {
		if _, visible := schema[name]; !visible {
			continue
		}
		out[name] = exec.RelCols{SrcCol: info.srcCol, DstCol: info.dstCol, EdgeCol: info.edgeCol}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// mergePatternNodeVars returns the set of FRESH node variable names in a
// MergePattern (those the pattern itself introduces). Only fresh nodes need the
// per-binding property evaluation of #2024: a bound node's value already rides
// along in the driving row, so an inline property referencing it resolves under
// the once-per-row precomputation. Anonymous (unnamed) positions are excluded.
func mergePatternNodeVars(p *ir.MergePattern) map[string]struct{} {
	out := make(map[string]struct{}, len(p.Nodes))
	for _, n := range p.Nodes {
		if !n.Bound && n.Var != "" {
			out[n.Var] = struct{}{}
		}
	}
	return out
}

// exprRefsAnyVar reports whether e references any variable named in vars. It
// walks the expression tree over the node kinds that can carry a variable
// reference (mirroring the semantic analyser's variable collector). Used to
// detect an inline property map that references a fresh same-pattern node
// (#2024). An empty vars set short-circuits to false.
func exprRefsAnyVar(e ast.Expression, vars map[string]struct{}) bool {
	if e == nil || len(vars) == 0 {
		return false
	}
	found := false
	var walk func(x ast.Expression)
	walk = func(x ast.Expression) {
		if x == nil || found {
			return
		}
		switch v := x.(type) {
		case *ast.Variable:
			if _, ok := vars[v.Name]; ok {
				found = true
			}
		case *ast.Property:
			walk(v.Receiver)
		case *ast.LabelPredicate:
			walk(v.Receiver)
		case *ast.BinaryOp:
			walk(v.Left)
			walk(v.Right)
		case *ast.UnaryOp:
			walk(v.Operand)
		case *ast.FunctionInvocation:
			for _, arg := range v.Args {
				walk(arg)
			}
		case *ast.SubscriptExpr:
			walk(v.Expr)
			walk(v.Index)
		case *ast.SliceExpr:
			walk(v.Expr)
			walk(v.From)
			walk(v.To)
		case *ast.ListLiteral:
			for _, el := range v.Elements {
				walk(el)
			}
		case *ast.MapLiteral:
			for _, val := range v.Values {
				walk(val)
			}
		case *ast.CaseExpression:
			walk(v.Subject)
			for _, alt := range v.Alternatives {
				walk(alt.Condition)
				walk(alt.Consequent)
			}
			walk(v.ElseExpr)
		case *ast.ReduceExpr:
			walk(v.Init)
			walk(v.Source)
			walk(v.Projection)
		case *ast.ListComprehension:
			walk(v.Source)
			walk(v.Predicate)
			walk(v.Projection)
		case *ast.PatternComprehension:
			walk(v.Predicate)
			walk(v.Projection)
		}
	}
	walk(e)
	return found
}

// scalarColSnapshot copies the scalar-column set (UNWIND element variables,
// aggregate outputs, and integer-typed projection aliases) from bopts so a
// per-row RowContext builder does not upgrade a scalar integer that happens to
// coincide with an internal node id to a NodeValue. Returns nil when there are
// no scalar columns. Shared by the CREATE/MERGE property evaluators.
func scalarColSnapshot(bopts *buildOpts) map[string]struct{} {
	if bopts == nil {
		return nil
	}
	n := len(bopts.scalarCols) + len(bopts.projAliasScalarCols)
	if n == 0 {
		return nil
	}
	out := make(map[string]struct{}, n)
	for k := range bopts.scalarCols {
		out[k] = struct{}{}
	}
	for k := range bopts.projAliasScalarCols {
		out[k] = struct{}{}
	}
	return out
}

// edgeVarSnapshot copies, from bopts, the column triplets of the relationship
// variables in schema, for a per-row write-path evaluator, so
// [buildRowCtxFromMutator] resolves each to its value (rmp #2960). The copy is
// taken when the evaluator is built because bopts.edgeVarMeta is cleared at the
// next scope boundary, before the evaluator runs. schema is the evaluator's
// pruned layout ([writeEvalRowSchema]), so a relationship no expression reads
// is left out and costs nothing per row. Returns nil when none remains.
func edgeVarSnapshot(bopts *buildOpts, schema map[string]int) map[string]edgeVarInfo {
	if bopts == nil || len(bopts.edgeVarMeta) == 0 {
		return nil
	}
	var out map[string]edgeVarInfo
	for k, v := range bopts.edgeVarMeta {
		if _, inSchema := schema[k]; !inSchema {
			continue
		}
		if out == nil {
			out = make(map[string]edgeVarInfo, len(schema))
		}
		out[k] = v
	}
	return out
}

// writeEvalRowSchema restricts schema to the variables exprs reference, so a
// write-path evaluator's per-row context materialises only what it reads: a
// node's property bag or a relationship's endpoints, type and properties cost
// a read per row each, and an entity no expression names was paid for and then
// discarded. When any expression carries a construct whose variable use the
// walk cannot see ([exprVarRefs]), the full schema is kept.
func writeEvalRowSchema(schema map[string]int, exprs ...ast.Expression) map[string]int {
	refs := make(map[string]struct{}, 4)
	for _, e := range exprs {
		if !exprVarRefs(e, refs) {
			return schema
		}
	}
	out := make(map[string]int, len(refs))
	for name := range refs {
		if col, ok := schema[name]; ok {
			out[name] = col
		}
	}
	return out
}

// exprVarRefs adds to refs the name of every variable e references, and
// reports whether the walk saw all of them. It is conservative by
// construction: a subquery, a pattern predicate, a pattern comprehension, or any
// node kind it does not know reports false, because such a construct reads row
// variables through a pattern rather than through a *ast.Variable. A name bound
// locally by a comprehension or reduce may be added as well; an extra name only
// keeps a column that would otherwise have been pruned.
func exprVarRefs(e ast.Expression, refs map[string]struct{}) bool {
	switch n := e.(type) {
	case nil:
		return true
	case *ast.Variable:
		refs[n.Name] = struct{}{}
		return true
	case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral,
		*ast.OverflowIntLit, *ast.NullLiteral, *ast.StarLiteral, *ast.Parameter:
		return true
	case *ast.Property:
		return exprVarRefs(n.Receiver, refs)
	case *ast.LabelPredicate:
		return exprVarRefs(n.Receiver, refs)
	case *ast.UnaryOp:
		return exprVarRefs(n.Operand, refs)
	case *ast.BinaryOp:
		return exprVarRefs(n.Left, refs) && exprVarRefs(n.Right, refs)
	case *ast.FunctionInvocation:
		return exprVarRefsAll(n.Args, refs)
	case *ast.ListLiteral:
		return exprVarRefsAll(n.Elements, refs)
	case *ast.MapLiteral:
		return exprVarRefsAll(n.Values, refs)
	case *ast.SubscriptExpr:
		return exprVarRefs(n.Expr, refs) && exprVarRefs(n.Index, refs)
	case *ast.SliceExpr:
		return exprVarRefs(n.Expr, refs) && exprVarRefs(n.From, refs) && exprVarRefs(n.To, refs)
	case *ast.CaseExpression:
		if !exprVarRefs(n.Subject, refs) || !exprVarRefs(n.ElseExpr, refs) {
			return false
		}
		for _, alt := range n.Alternatives {
			if alt != nil && (!exprVarRefs(alt.Condition, refs) || !exprVarRefs(alt.Consequent, refs)) {
				return false
			}
		}
		return true
	case *ast.ListComprehension:
		return exprVarRefs(n.Source, refs) && exprVarRefs(n.Predicate, refs) && exprVarRefs(n.Projection, refs)
	case *ast.ReduceExpr:
		return exprVarRefs(n.Init, refs) && exprVarRefs(n.Source, refs) && exprVarRefs(n.Projection, refs)
	case *ast.MapProjection:
		if !exprVarRefs(n.Subject, refs) {
			return false
		}
		for _, it := range n.Items {
			if it != nil && !exprVarRefs(it.Value, refs) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// exprVarRefsAll is [exprVarRefs] over a list of expressions.
func exprVarRefsAll(es []ast.Expression, refs map[string]struct{}) bool {
	for _, e := range es {
		if !exprVarRefs(e, refs) {
			return false
		}
	}
	return true
}

// relValueFromMutator resolves the relationship the Expand triplet info binds
// in row to its [expr.RelationshipValue], through the mutator so a write path
// reads its own pending writes. The type is the stored type the pattern
// accepted, as on the read path ([pickEdgeType]). When the triplet does not
// resolve, the value still carries the handle and the declared type, so it
// stays a relationship: refused as a property value, never stored as an
// integer.
func relValueFromMutator(row exec.Row, info *edgeVarInfo, mutator exec.GraphMutator, handle expr.IntegerValue) expr.Value {
	rv, types, ok := exec.RelationshipValueFromCols(mutator, exec.RelCols{SrcCol: info.srcCol, DstCol: info.dstCol, EdgeCol: info.edgeCol}, row)
	if !ok {
		return expr.RelationshipValue{ID: uint64(handle), Type: info.edgeType}
	}
	rv.Type = info.edgeType
	if len(types) > 0 {
		rv.Type = pickEdgeType(types, info.acceptedTypes)
	}
	return rv
}

// buildMergeActionEvals builds the per-row RHS evaluator map for a MERGE
// operator's ON CREATE / ON MATCH property-set items whose right-hand side is a
// non-literal expression (e.g. `ON MATCH SET n.num = n.num + 1`). Each
// evaluator mirrors the regular SetProperty evaluator (see the *ir.SetProperty
// build case): it builds a RowContext from the matched/created row, evaluates
// the value expression, and converts the result to an lpg.PropertyValue —
// degrading to a no-op on an evaluation error or unstorable type exactly as
// regular SET does, and reporting an unstorable map RHS as InvalidPropertyType.
//
// The returned map is keyed by [exec.MergeActionEvalKey] on the item's position,
// target variable and property key, the same key the merge operators look up at apply
// time. Returns nil when exprs is empty (all-literal action set), which keeps
// the literal fast path byte-identical. #1965.
func buildMergeActionEvals(
	exprs []ir.MergeSetExpr,
	schemaCopy map[string]int,
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	mutator exec.GraphMutator,
	bopts *buildOpts,
) map[string]exec.ValueEvalFn {
	if len(exprs) == 0 {
		return nil
	}
	scalarSnap := scalarColSnapshot(bopts)
	out := make(map[string]exec.ValueEvalFn, len(exprs))
	for _, e := range exprs {
		valAST := e.Value
		propKey := e.Key
		itemSchema := writeEvalRowSchema(schemaCopy, valAST)
		relSnap := edgeVarSnapshot(bopts, itemSchema)
		mrs := newMutatorRowSchema(itemSchema)
		out[exec.MergeActionEvalKey(e.Ord, e.TargetVar, e.Key)] = func(row exec.Row) (lpg.PropertyValue, bool, bool, error) {
			rowCtx := buildRowCtxFromMutator(row, mrs, mutator, scalarSnap, relSnap)
			// evalRow, not expr.Eval — same reason as [buildPropsEvalFn]: a
			// MERGE ON CREATE / ON MATCH SET right-hand side is an ordinary
			// expression and may carry a subquery or a pattern predicate
			// (rmp #2781).
			v, evalErr := evalRow(bopts, valAST, rowCtx, params, reg)
			if evalErr != nil {
				// Fail-stop, matching regular SET: a MERGE ON CREATE/ON MATCH SET
				// RHS runtime error fails the statement rather than being swallowed
				// into a silent no-op (audit 2026-07-13 cypher F1).
				return lpg.PropertyValue{}, false, false, evalErr
			}
			if v == nil || expr.IsNull(v) {
				return lpg.PropertyValue{}, true, false, nil
			}
			if !isStorableProperty(v) {
				return lpg.PropertyValue{}, false, false, fmt.Errorf("exec: MERGE SET %s: maps cannot be stored as property values: %w", propKey, exec.ErrNestedPropertyValue)
			}
			// Entity-valued RHS: refuse, matching regular SET, rather than fall
			// into the !hasValue no-op that reported success and wrote nothing
			// (rmp #2816).
			if isEntityPropertyValue(v) {
				if !valueExprIsScalarCol(valAST, scalarSnap) {
					return lpg.PropertyValue{}, false, false, errEntityPropertyValue("MERGE SET", propKey)
				}
				return lpg.PropertyValue{}, false, false, nil
			}
			// A list with a null element is refused, matching regular SET
			// (rmp #2941).
			if listHasNullElement(v) {
				return lpg.PropertyValue{}, false, false, errNullListElementProperty("MERGE SET", propKey)
			}
			pv, ok := exprValueToLPGProp(v)
			if !ok {
				return lpg.PropertyValue{}, false, false, errUnstorablePropertyValue("MERGE SET", propKey)
			}
			return pv, false, true, nil
		}
	}
	return out
}

// buildRowCtxFromMutator builds an [expr.RowContext] from a row using the
// captured schema. For each column that holds an IntegerValue, it attempts to
// resolve the corresponding node from the mutator and upgrade it to a NodeValue
// carrying properties — enabling property-access expressions like `a.id` when
// `a` is a bound node variable in the row.
//
// When no mutator is available, or when the integer cannot be resolved to a
// node, the raw IntegerValue is kept.
//
// ms is the row layout restricted to the variables the evaluated expressions
// reference ([writeEvalRowSchema]), so a bound entity no expression reads is
// never materialised. It is frozen at plan time by [newMutatorRowSchema]; the
// context it builds holds variable i of its walk in slot i (rmp #2876).
//
// rels, when non-nil, maps each relationship variable bound by an Expand to
// its column triplet ([edgeVarInfo], snapshot by [edgeVarSnapshot]). Such a
// variable's column holds the relationship's handle, so it is resolved to the
// full [expr.RelationshipValue] a read produces (type, stored orientation and
// the instance's own properties) rather than left as an integer that r.p,
// type(r) and properties(r) cannot read and a property write would store
// (rmp #2960).
//
// scalarCols, when non-nil, lists variable names whose row values must pass
// through unchanged: UNWIND element variables and EagerAggregation outputs
// are scalar by construction and may numerically coincide with internal node
// ids — upgrading them would silently corrupt downstream CREATE/SET property
// writes.
func buildRowCtxFromMutator(row exec.Row, ms mutatorRowSchema, mutator exec.GraphMutator, scalarCols map[string]struct{}, rels map[string]edgeVarInfo) expr.RowContext {
	slots := make([]expr.Value, len(ms.rs.walk))
	// A bound node's labels and properties are read through the writing
	// transaction's view when the mutator carries one, exactly as a RETURN or a
	// SET right-hand side in the same statement reads them (rmp #2974). The
	// mutator's plain accessors read the PRESENT, so an explicit transaction
	// evaluating `CREATE (r {date: c.date})` stored a value another transaction
	// committed after BEGIN — a read outside the transaction's snapshot. A
	// mutator without a view carries no transaction; for it the present IS its
	// view.
	var view *lpg.ReadView[string, float64]
	if tv, ok := mutator.(txReadViewer); ok {
		view = tv.txReadView()
	}
	if pagedOf(view) != nil {
		// A paged statement (task 3458): the view's lpg accessors read the
		// in-memory skeleton, which holds nothing; the paged mutator's own
		// accessors read the transaction's state, so they serve the reads.
		view = nil
	}
	for i, w := range ms.rs.walk {
		varName, colIdx := w.name, w.col
		if colIdx >= len(row) || row[colIdx] == nil {
			continue
		}
		v := row[colIdx]
		if scalarCols != nil {
			if _, isScalar := scalarCols[varName]; isScalar {
				slots[i] = v
				continue
			}
		}
		if mutator != nil {
			if iv, ok := v.(expr.IntegerValue); ok {
				// A relationship variable's column holds its handle, not a
				// node id: resolve it to the relationship value before the node
				// upgrade below can mistake the handle for a node (rmp #2960).
				if info, isRel := rels[varName]; isRel {
					relMut := mutator
					if view != nil {
						relMut = txViewRelMutator{GraphMutator: mutator, view: view}
					}
					slots[i] = relValueFromMutator(row, &info, relMut, iv)
					continue
				}
				nodeID := graph.NodeID(iv)
				if key, resolved := mutator.ResolveNodeLabel(nodeID); resolved {
					var rawProps map[string]lpg.PropertyValue
					var labels []string
					if view != nil {
						rawProps, labels = view.NodeProperties(key), view.NodeLabels(key)
					} else {
						rawProps, labels = mutator.NodeProperties(key), mutator.NodeLabels(key)
					}
					props := make(expr.MapValue, len(rawProps))
					for k, pv := range rawProps {
						props[k] = lpgPropToExpr(pv)
					}
					slots[i] = expr.NodeValue{
						ID:         uint64(nodeID),
						Labels:     labels,
						Properties: props,
					}
					continue
				}
			}
		}
		slots[i] = v
	}
	return expr.NewRowContext(ms.layout, slots)
}

// mutatorRowSchema is the plan-time form of the schema a write-side evaluation
// closure binds per row through [buildRowCtxFromMutator]: the column-ordered walk
// and the [expr.RowLayout] that names its slots, both frozen once when the
// closure is built instead of re-derived from the map on every row.
type mutatorRowSchema struct {
	rs     rowSchema
	layout *expr.RowLayout
}

// newMutatorRowSchema freezes schema, which the caller must not mutate
// afterwards, into a [mutatorRowSchema].
func newMutatorRowSchema(schema map[string]int) mutatorRowSchema {
	rs := newRowSchema(schema)
	return mutatorRowSchema{rs: rs, layout: newWalkLayout(rs.walk)}
}

// txReadViewer is the optional mutator capability [buildRowCtxFromMutator] uses
// to read a bound entity as the writing transaction sees it: its own writes
// included, no commit later than its snapshot, and no other transaction's
// unpublished work. Both engine mutator adapters implement it.
type txReadViewer interface {
	txReadView() *lpg.ReadView[string, float64]
}

// txViewRelMutator is a mutator whose relationship READS resolve through the
// writing transaction's view (rmp #2974). It wraps the statement's mutator only
// for the duration of resolving one relationship variable into an
// [expr.RelationshipValue] for expression evaluation; every other method is the
// wrapped mutator's own. Not safe for concurrent use beyond what the wrapped
// mutator allows.
type txViewRelMutator struct {
	exec.GraphMutator
	view *lpg.ReadView[string, float64]
}

// HasEdge reports whether the pair holds an edge in the transaction's view.
func (m txViewRelMutator) HasEdge(src, dst string) bool { return m.view.HasEdge(src, dst) }

// EdgeLabels returns the pair's types in the transaction's view.
func (m txViewRelMutator) EdgeLabels(src, dst string) []string { return m.view.EdgeLabels(src, dst) }

// EdgeLabelsByHandle returns one instance's types in the transaction's view.
func (m txViewRelMutator) EdgeLabelsByHandle(src, dst string, handle uint64) []string {
	return m.view.EdgeLabelsByHandle(src, dst, handle)
}

// EdgeSlotTypesByHandle returns, in the transaction's view, the types of a
// relationship without a by-handle record read from its own slot (rmp #3356).
func (m txViewRelMutator) EdgeSlotTypesByHandle(src, dst string, handle uint64) ([]string, bool) {
	return edgeSlotTypesByHandle(m.view.Raw(), m.view, src, dst, handle)
}

// EdgeProperties returns the pair's properties in the transaction's view.
func (m txViewRelMutator) EdgeProperties(src, dst string) map[string]lpg.PropertyValue {
	return m.view.EdgeProperties(src, dst)
}

// EdgePropertiesByHandle returns one instance's properties in the transaction's
// view.
func (m txViewRelMutator) EdgePropertiesByHandle(src, dst string, handle uint64) map[string]lpg.PropertyValue {
	return m.view.EdgePropertiesByHandle(src, dst, handle)
}

// exprValueToLPGProp converts an [expr.Value] to an [lpg.PropertyValue].
// Returns (zero, false) when the value type has no natural property encoding
// (e.g. NodeValue, RelationshipValue, PathValue).
//
// Temporal values (Date, LocalDateTime, DateTime, LocalTime, Time,
// Duration) are stored as [lpg.PropTemporal] (rmp #3186); see
// [temporalprop.Property].
// isStorableProperty reports whether v can be stored as a node or
// relationship property value. Maps and lists-containing-maps are
// rejected; openCypher classifies an attempt to set such a value as
// InvalidPropertyType at runtime.
func isStorableProperty(v expr.Value) bool {
	switch val := v.(type) {
	case expr.MapValue:
		return false
	case expr.ListValue:
		// openCypher restricts a property value to a primitive or a flat
		// (homogeneous) list of primitives; a nested list or a map element is
		// InvalidPropertyType. Rejecting it here keeps the write path aligned
		// with the storage layer (which cannot serialise a nested PropList) and
		// with the spec, rather than accepting a value that later stalls a
		// checkpoint (audit 2026-07-13 security F3).
		for _, el := range val {
			switch el.(type) {
			case expr.ListValue, expr.MapValue:
				return false
			}
		}
	}
	return true
}

// isEntityPropertyValue reports whether v is a graph ENTITY — a node, a
// relationship, or a path — or a list carrying one at any depth.
//
// openCypher 9 restricts a property value to a primitive or a homogeneous list
// of primitives (§3.2 "Property types"), so an entity is InvalidPropertyType.
// [exprValueToLPGProp] already refuses to convert one, but it reports the
// refusal as `ok == false`, which every SET write path read as "no value
// produced" and turned into a SILENT no-op: the statement returned success and
// stored nothing, while the identical statement with a map right-hand side
// raised InvalidPropertyType (rmp #2816). Worse, on the REPLACE forms the
// dropped entry still cleared the entity's existing keys, so `SET a = {k: b}`
// reported success and DESTROYED a's properties.
//
// Classifying the value here lets each write path raise the same
// InvalidPropertyType the map case already raises, so no statement reports an
// effect it did not apply. It never makes an entity storable — refusing is the
// spec-mandated outcome; the defect was refusing SILENTLY.
func isEntityPropertyValue(v expr.Value) bool {
	switch val := v.(type) {
	case expr.NodeValue, *expr.LazyNodeValue, expr.RelationshipValue, *expr.LazyRelationshipValue, expr.PathValue:
		return true
	case expr.ListValue:
		for _, el := range val {
			if isEntityPropertyValue(el) {
				return true
			}
		}
	}
	return false
}

// errEntityPropertyValue builds the InvalidPropertyType error a write path
// raises for an entity-valued property, naming the clause and the key so the
// diagnostic matches the shape the map case already produces (rmp #2816). It
// wraps [exec.ErrEntityPropertyValue], so a caller classifies it with
// errors.Is rather than by its text.
func errEntityPropertyValue(clause, key string) error {
	return fmt.Errorf("exec: %s %s: %w", clause, key, exec.ErrEntityPropertyValue)
}

// errUnstorablePropertyValue builds the InvalidPropertyType error a write path
// raises when [exprValueToLPGProp] cannot encode a value that no earlier check
// classified. Every write path used to read that case as "no value produced" and
// skip the key silently (rmp #2958); it is refused instead, in the shape
// [errEntityPropertyValue] uses.
func errUnstorablePropertyValue(clause, key string) error {
	return fmt.Errorf("exec: %s %s: %w", clause, key, exec.ErrUnsupportedPropertyValue)
}

// listHasNullElement reports whether v is a list with a null element.
//
// A stored list cannot contain null (rmp #2941; TCK Set1 [10] classifies an
// unstorable list as InvalidPropertyType). [exprValueToLPGProp] already refuses
// to convert such a list, but reports the refusal as ok == false, which every
// SET write path read as "no value produced" and turned into a silent no-op
// that kept the old value. Each write path tests this first and raises
// [exec.ErrNullListElement] instead. Nested lists are refused earlier by
// [isStorableProperty], so only the top-level elements are inspected.
func listHasNullElement(v expr.Value) bool {
	lv, ok := v.(expr.ListValue)
	if !ok {
		return false
	}
	for _, el := range lv {
		if el == nil || expr.IsNull(el) {
			return true
		}
	}
	return false
}

// errNullListElementProperty builds the InvalidPropertyType error a write path
// raises for a list-valued property with a null element, naming the clause and
// the key in the shape [errEntityPropertyValue] uses.
func errNullListElementProperty(clause, key string) error {
	return fmt.Errorf("exec: %s %s: %w", clause, key, exec.ErrNullListElement)
}

func exprValueToLPGProp(v expr.Value) (lpg.PropertyValue, bool) {
	switch val := v.(type) {
	case expr.StringValue:
		return lpg.StringValue(string(val)), true
	case expr.IntegerValue:
		return lpg.Int64Value(int64(val)), true
	case expr.FloatValue:
		return lpg.Float64Value(float64(val)), true
	case expr.BoolValue:
		return lpg.BoolValue(bool(val)), true
	case expr.DateValue, expr.LocalDateTimeValue, expr.DateTimeValue,
		expr.LocalTimeValue, expr.TimeValue, expr.DurationValue:
		return temporalprop.Property(val)
	case expr.PointValue:
		return lpg.PointValue(lpg.Point{SRID: val.SRID, X: val.X, Y: val.Y, Z: val.Z}), true
	case expr.ListValue:
		elems := make([]lpg.PropertyValue, 0, len(val))
		for _, el := range val {
			// A nested list or map element makes the whole list unstorable
			// (openCypher InvalidPropertyType); reject rather than silently
			// dropping the element or building a nested PropList the storage
			// layer cannot serialise (audit 2026-07-13 security F3).
			switch el.(type) {
			case expr.ListValue, expr.MapValue:
				return lpg.PropertyValue{}, false
			}
			pv, ok := exprValueToLPGProp(el)
			if !ok {
				return lpg.PropertyValue{}, false
			}
			elems = append(elems, pv)
		}
		return lpg.ListValue(elems), true
	default:
		return lpg.PropertyValue{}, false
	}
}

// firstVar returns the first non-empty string from vars, or empty string.
func firstVar(vars []string) string {
	for _, v := range vars {
		if v != "" {
			return v
		}
	}
	return ""
}

// parseNodePatternLabels extracts the labels from an opaque IR node-pattern
// string of the form "(var:Label1:Label2 {key:'val',...})". The output is
// empty when the pattern is absent or unparseable. The property map is not
// read from this text: the caller takes the parsed map from the IR (rmp #3180).
//
// When the source pattern is a relationship MERGE such as
// "(a)-[r:T {k:'v'}]->(b)", the head-node prefix has no labels or
// properties, the leading "(...)" closes before the relationship body,
// and the embedded "{...}" belongs to the relationship — not to the
// head node. Both cases are handled defensively: only the head "(...)"
// segment is scanned, and the property map is cut off by a
// brace-balanced cursor so trailing pattern syntax never bleeds into
// the labels.
func parseNodePatternLabels(pattern string) (labels []string) {
	s := strings.TrimSpace(pattern)
	s = leadingParenSegment(s)
	if len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		s = s[1 : len(s)-1]
	}
	s, _ = extractBracedSuffix(s)

	// Remaining: "var:Label1:Label2" — split on ':' and discard first token (var).
	parts := strings.Split(s, ":")
	for _, p := range parts[1:] {
		lbl := strings.TrimSpace(p)
		if lbl != "" {
			labels = append(labels, lbl)
		}
	}
	return
}

// leadingParenSegment returns the leading "(...)" segment of s using
// paren-depth tracking so a relationship pattern "(a)-[...]->(b)"
// resolves to "(a)" instead of consuming the entire string. Strings
// that do not start with '(' or have unbalanced parens are returned
// unchanged.
func leadingParenSegment(s string) string {
	if s == "" || s[0] != '(' {
		return s
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[:i+1]
			}
		}
	}
	return s
}

// extractBracedSuffix splits the first balanced "{...}" suffix out of
// s. Returns the head (everything before the opening brace) and the
// balanced "{...}" substring. When s contains no '{', or the braces
// are unbalanced, the head is s unchanged and props is empty.
func extractBracedSuffix(s string) (head, props string) {
	braceIdx := strings.IndexByte(s, '{')
	if braceIdx < 0 {
		return s, ""
	}
	depth := 0
	end := -1
	for i := braceIdx; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	if end > braceIdx {
		props = strings.TrimSpace(s[braceIdx : end+1])
	}
	return s[:braceIdx], props
}

// BuildPlan converts an IR [ir.LogicalPlan] tree into a physical [exec.Operator]
// tree together with the ordered output column names.
//
// walker provides node enumeration; labelSrc provides label-filtered scans;
// reg provides the built-in function registry; params are the query parameters.
//
// Sprint 25 support matrix:
//   - [ir.AllNodesScan]
//   - [ir.NodeByLabelScan]
//   - [ir.Selection] (predicate is an always-true stub)
//   - [ir.Projection]
//   - [ir.ProduceResults] (required as root)
//   - [ir.Expand] (stub; child rows pass through, rel/dst vars bound to NULL)
func BuildPlan(
	plan ir.LogicalPlan,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
) (op exec.Operator, cols []string, err error) {
	pr, ok := plan.(*ir.ProduceResults)
	if !ok {
		return nil, nil, fmt.Errorf("cypher: plan root must be ProduceResults, got %T", plan)
	}
	cols = pr.Columns

	// schema maps variable name → column index in the current row.
	schema := make(map[string]int)
	argByTag := make(map[uint32]*exec.Argument)
	child, err := buildOperator(pr.Child, walker, labelSrc, reg, params, schema, nil, nil, argByTag, nil)
	if err != nil {
		return nil, nil, err
	}

	// Wrap in a final projection that maps the schema to the output column order.
	items := make([]exec.ProjectionItem, len(cols))
	for i, col := range cols {
		if colIdx, exists := schema[col]; exists {
			idx := colIdx
			items[i] = exec.ProjectionItem{
				Alias: col,
				Eval: func(row exec.Row) (expr.Value, error) {
					if idx < len(row) {
						return row[idx], nil
					}
					return expr.Null, nil
				},
			}
		} else {
			items[i] = exec.ProjectionItem{
				Alias: col,
				Eval:  func(_ exec.Row) (expr.Value, error) { return expr.Null, nil },
			}
		}
	}

	proj, err := exec.NewProject(child, items)
	if err != nil {
		return nil, nil, fmt.Errorf("cypher: build final projection: %w", err)
	}
	// Not instrumented: BuildPlan is the public plan-building entry point and never
	// carries a profiler (PROFILE goes through buildPlanEngine).
	return proj, cols, nil
}

// isIdentityPassthrough reports whether the final column passthrough over cols is
// a strict identity — every output column i reads input column i (schema[cols[i]]
// == i) — so wrapping the child in it is a no-op that can be elided. A missing or
// reordered column makes it false.
func isIdentityPassthrough(cols []string, schema map[string]int) bool {
	for i, col := range cols {
		if idx, ok := schema[col]; !ok || idx != i {
			return false
		}
	}
	return true
}

// buildPlanEngine is the Engine-internal variant of BuildPlan that threads the
// index manager and procedure registry through so that NodeByIndexSeek and
// ProcedureCall IR nodes can be resolved at build time. idxMgr and procReg
// may both be nil. bopts carries the query-scope SubqueryEvaluator and
// queryCtx for [ast.ExistsSubquery] / [ast.CountSubquery] expressions; pass
// nil when no subquery support is needed.
func buildPlanEngine(
	plan ir.LogicalPlan,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	bopts *buildOpts,
) (op exec.Operator, cols []string, err error) {
	// Standalone CALL (root is *ir.ProcedureCall): treat YieldVars as columns.
	// When YieldVars is empty (no explicit YIELD), openCypher specifies the
	// procedure's declared output columns become the result columns.
	if p, ok := plan.(*ir.ProcedureCall); ok {
		schema := make(map[string]int)
		argByTag := make(map[uint32]*exec.Argument)
		child, buildErr := buildOperator(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if buildErr != nil {
			return nil, nil, buildErr
		}
		outCols := p.YieldVars
		if len(outCols) == 0 && procReg != nil {
			if entry, lookupErr := procReg.Lookup(p.Namespace, p.Name); lookupErr == nil {
				outCols = make([]string, len(entry.Sig.Outputs))
				for i, out := range entry.Sig.Outputs {
					outCols[i] = out.Name
				}
			}
		}
		return child, outCols, nil
	}

	// UNION / UNION ALL: each branch is itself a top-level plan (typically
	// a ProduceResults). Recursively build each side, then concatenate via
	// exec.NewUnionAll (preserves duplicates) or exec.NewUnion (with a
	// Distinct cap to deduplicate). The left branch's column names are
	// returned as the union's output schema — openCypher requires every
	// branch of a UNION to expose the same column names in the same order.
	if u, ok := plan.(*ir.UnionAll); ok {
		// Each branch is a scope of its own: the right one must not inherit the
		// facts of the left one's variables (see rowbind.go).
		preFacts := bopts.snapshotScopeFacts()
		leftOp, leftCols, lerr := buildPlanEngine(u.Left, walker, labelSrc, reg, params, idxMgr, procReg, bopts)
		if lerr != nil {
			return nil, nil, lerr
		}
		bopts.restoreScopeFacts(preFacts)
		rightOp, _, rerr := buildPlanEngine(u.Right, walker, labelSrc, reg, params, idxMgr, procReg, bopts)
		if rerr != nil {
			return nil, nil, rerr
		}
		// profileIntermediate, because this operator is the plan ROOT and is built
		// ABOVE buildOperator's recursion — the single wrap point never sees it, so
		// without this a profiled UNION ALL rendered its root as "(not measured)"
		// (rmp #2665, found by the derived-corpus parity gate). The branches are
		// recursive buildPlanEngine calls, so each branch root is wrapped already.
		return profileIntermediate(bopts, exec.NewUnionAll(leftOp, rightOp)), leftCols, nil
	}
	if u, ok := plan.(*ir.Union); ok {
		// Each branch is a scope of its own: the right one must not inherit the
		// facts of the left one's variables (see rowbind.go).
		preFacts := bopts.snapshotScopeFacts()
		leftOp, leftCols, lerr := buildPlanEngine(u.Left, walker, labelSrc, reg, params, idxMgr, procReg, bopts)
		if lerr != nil {
			return nil, nil, lerr
		}
		bopts.restoreScopeFacts(preFacts)
		rightOp, _, rerr := buildPlanEngine(u.Right, walker, labelSrc, reg, params, idxMgr, procReg, bopts)
		if rerr != nil {
			return nil, nil, rerr
		}
		// Wrapped for the same reason as UNION ALL above — and built through
		// NewUnionInstrumented, because UNION lowers to THREE operators and the two
		// below the root are inside exec, out of profileIntermediate's reach.
		u := exec.NewUnionInstrumented(leftOp, rightOp, 0, profileHook(bopts))
		return profileIntermediate(bopts, u), leftCols, nil
	}

	pr, ok := plan.(*ir.ProduceResults)
	if !ok {
		return nil, nil, fmt.Errorf("cypher: plan root must be ProduceResults, got %T", plan)
	}
	cols = pr.Columns
	schema := make(map[string]int)
	argByTag := make(map[uint32]*exec.Argument)

	// The projections and aggregations of this plan that carry a node as its id
	// (rmp #3326, node_id_carry.go). Restored on return: a UNION branch and a
	// subquery body are plans of their own.
	if bopts != nil && bopts.pinnedRead {
		prevCarriers := bopts.nodeIDCarriers
		bopts.nodeIDCarriers = collectNodeIDCarriers(pr.Child)
		defer func() { bopts.nodeIDCarriers = prevCarriers }()
	}

	// A streamed read whose result root is its RETURN projection lets that
	// projection emit lazy entity cells (rmp #1825): nothing between the
	// projection and the Result can observe them.
	if bopts != nil && bopts.streamed {
		if p, ok := pr.Child.(*ir.Projection); ok {
			bopts.lazyRoot = p
		}
	}
	// The RETURN projection directly under the result root (rmp #3355): see
	// [buildOpts.rootProjItems]. Restored on return, like the carriers above.
	if bopts != nil {
		prevRoot := bopts.rootProjItems
		bopts.rootProjItems = nil
		if p, ok := pr.Child.(*ir.Projection); ok && len(p.Items) > 0 {
			bopts.rootProjItems = &p.Items[0]
		}
		defer func() { bopts.rootProjItems = prevRoot }()
	}
	child, err := buildOperator(pr.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
	if err != nil {
		return nil, nil, err
	}
	return wrapWithColumnPassthrough(child, cols, schema, bopts)
}

// wrapWithColumnPassthrough builds the final result projection that selects the
// declared output columns cols from child's rows by their schema index. A column
// absent from schema projects Null. It is the shared tail of [buildPlanEngine]'s
// ProduceResults handling for both the serial and the morsel-parallel (#1682)
// build paths.
// bopts carries the PROFILE profiler: the projection this function builds sits
// ABOVE buildOperator's recursion, so it is the one operator the single wrap point
// structurally cannot reach, and it rendered "(not measured)" as the plan ROOT
// until rmp #2237 threaded bopts here.
func wrapWithColumnPassthrough(child exec.Operator, cols []string, schema map[string]int, bopts *buildOpts) (exec.Operator, []string, error) {
	// Elide the final passthrough when the child's own projection already emits
	// exactly cols, in order (rmp #2239). The physical build used to layer this
	// projection on top of the one it had just built for the ir.Project node, so
	// a plain `MATCH (n:P) RETURN n` rendered — and ran — two stacked Project
	// operators for one RETURN.
	//
	// The win is in plan CONSTRUCTION, not per row: the elided operator was an
	// identity projection reusing its outBuf, so a second pass over an
	// already-materialised row is lost in the noise of value boxing. Measured at
	// -12.9% allocs on a single-row query and indistinguishable from zero on
	// large result sets — docs/benchmarks/project-elision-2026-07-28.md records
	// the numbers and corrects the finding's stronger claim. What the fix buys
	// unconditionally is a truthful plan surface: EXPLAIN and PROFILE no longer
	// report an operator that does no work.
	//
	// Asking the child what it emits — rather than inferring it from schema — is
	// what makes the elision safe, and [exec.EmitsExactly] documents why: schema
	// records where a column SITS, not how WIDE the row is.
	//
	// The outer projection carries no per-row byte budget — applyProjectionRowBudget
	// is threaded only into the expression-evaluating sites (#1852) — so dropping
	// it removes no guard.
	if exec.EmitsExactly(child, cols) {
		return child, cols, nil
	}
	// Elide the final passthrough when it would be a strict identity over a
	// columnar producer (#1704 P2): the child (a terminal [exec.ColumnarProject])
	// already emits exactly cols in order, so wrapping it in another Project would
	// only pull its output row-at-a-time and re-box every cell, defeating the
	// late materialisation. Returning the child as the plan root lets the result
	// drain pull its typed columns and box only at the sink. The reported column
	// names come from cols (threaded into the ResultSet separately), so eliding the
	// projection does not change the result schema. Non-columnar children, or any
	// non-identity mapping (reordering, a dropped/absent column), keep the explicit
	// projection below.
	if _, columnar := child.(exec.ChunkProducer); columnar && isIdentityPassthrough(cols, schema) {
		return child, cols, nil
	}
	items := make([]exec.ProjectionItem, len(cols))
	for i, col := range cols {
		if colIdx, exists := schema[col]; exists {
			idx := colIdx
			items[i] = exec.ProjectionItem{
				Alias: col,
				Eval: func(row exec.Row) (expr.Value, error) {
					if idx < len(row) {
						return row[idx], nil
					}
					return expr.Null, nil
				},
			}
		} else {
			items[i] = exec.ProjectionItem{
				Alias: col,
				Eval:  func(_ exec.Row) (expr.Value, error) { return expr.Null, nil },
			}
		}
	}
	proj, err := exec.NewProject(child, items)
	if err != nil {
		return nil, nil, fmt.Errorf("cypher: build final projection: %w", err)
	}
	return profileIntermediate(bopts, proj), cols, nil
}

// buildOperator recursively converts an IR plan node to a physical operator.
// schema accumulates variable→column-index bindings as operators are visited
// top-down (left-to-right for children). idxMgr and procReg may both be nil.
//
// argByTag routes [*ir.Argument] nodes to a specific [*exec.Argument] instance
// pre-allocated by an enclosing Apply-family operator (CorrelatedApply or
// OptionalApply). It may be nil when no Apply is in scope; missing tags fall
// back to a fresh exec.Argument so isolated Argument nodes still work.
//
// buildOperator builds the physical operator for plan and, when a PROFILE run
// installed a profiler on bopts, instruments it.
//
// It is the ONE place instrumentation is applied. Every node of the physical tree
// is produced by this function — buildOperatorRec recurses through it, not around
// it — so wrapping the single return value here covers the whole tree exactly
// once, with no per-operator edits and no cost at all when bopts.profiler is nil.
//
// The wrapper is applied on the way OUT of the recursion, so a parent is
// constructed with its child already wrapped and runs its capability
// type-assertions against the wrapper. [exec.Profiler.Wrap] therefore preserves
// whatever the child exposes; see its documentation for why that is load-bearing.
//
// It is also the one place a logical node and the operator built from it are both
// in hand, which is why the cardinality-estimate attribution happens here too
// (rmp #2765). See plan_estimate_physical.go for the attribution rule and for the
// shapes it deliberately declines to map.
func buildOperator(
	plan ir.LogicalPlan,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	argByTag map[uint32]*exec.Argument,
	bopts *buildOpts,
) (exec.Operator, error) {
	op, err := buildOperatorRec(plan, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
	if err == nil && bopts != nil {
		endScopeAt(plan, bopts)
	}
	// ONE early-out for the ordinary query, which has neither an estimate collector
	// nor a profiler. Keeping the common case on a single short-circuit chain is not
	// cosmetic: this function runs once per operator of every query, and splitting
	// the chain into two sequential guards was MEASURED at +1.0% on the build phase
	// of cypher-read-label-small (rmp #2765). Anything added here must stay behind
	// this line.
	if err != nil || bopts == nil || (bopts.estimates == nil && bopts.profiler == nil) {
		return op, err
	}
	// Claim the operator for this logical node and record the planner's estimate for
	// it (rmp #2765). Recorded on the UNWRAPPED operator, before the profiling
	// wrapper below, because that identity survives an unwrap-and-rebuild
	// substitution while the wrapper's does not — see [exec.PlanTreeWithEstimates].
	// The claim is written on the way OUT of the recursion, so a child has always
	// claimed its operator before its parent sees it, which is what makes
	// "the deepest node owns it" true by construction rather than by inspection.
	if bopts.estimates != nil {
		recordPlanEstimate(bopts.estimates, plan, op, walker, params)
	}
	if bopts.profiler == nil {
		return op, err
	}
	return bopts.profiler.Wrap(op), nil
}

// endScopeAt closes the variable scope plan ends, when it ends one: a Projection
// (WITH / RETURN) carries only its item aliases into the next scope, and an
// EagerAggregation only its grouping keys and aggregate outputs, exactly as the
// schema reset each one performs. Every other node is a no-op. See
// [buildOpts.endScope] and rowbind.go.
func endScopeAt(plan ir.LogicalPlan, bopts *buildOpts) {
	switch p := plan.(type) {
	case *ir.Projection:
		// The outputs are decided before endScope drops the input facts they are
		// read from, and registered by it after; the buffer keeps an ordinary
		// projection off the heap on the per-execution read path.
		var buf [8]string
		scalarOut := buf[:0]
		carrying := bopts.carriesNodeIDs(p) || bopts.rollUpCarriesIDs(p)
		for i := range p.Items {
			if caseItemCarriesID(carrying, p.Items[i].Expr, p.Items[i].Name, bopts) {
				// Carries a node as its id (rmp #3335): a node column.
				continue
			}
			if boundaryItemIsScalar(p.Items[i].Expr, p.Items[i].Name, bopts) {
				scalarOut = append(scalarOut, p.Items[i].Name)
			}
		}
		bopts.endScope(func(name string) bool {
			for i := range p.Items {
				if p.Items[i].Name == name {
					return true
				}
			}
			return false
		}, scalarOut)
	case *ir.EagerAggregation:
		var buf [8]string
		scalarOut := buf[:0]
		for i := range p.Aggregates {
			scalarOut = append(scalarOut, p.Aggregates[i].OutputName)
		}
		for i, name := range p.GroupBy {
			if i < len(p.GroupByExprs) && boundaryItemIsScalar(p.GroupByExprs[i], name, bopts) {
				scalarOut = append(scalarOut, name)
			}
		}
		bopts.endScope(func(name string) bool {
			if slices.Contains(p.GroupBy, name) {
				return true
			}
			for i := range p.Aggregates {
				if p.Aggregates[i].OutputName == name {
					return true
				}
			}
			return false
		}, scalarOut)
	}
}

// boundaryItemIsScalar reports whether the output column name of a projection
// item or grouping key, computed by e, holds a scalar. It must be asked BEFORE
// [buildOpts.endScope] drops the input scope's facts. A computed expression is a
// scalar: the evaluator returns a node or a relationship as a self-describing
// value, never as a bare id. A variable is a scalar exactly when its input column
// is one, which is what carries the fact across a rename such as `WITH y AS x`.
// A nil e — a legacy string-only item — asserts nothing.
func boundaryItemIsScalar(e ast.Expression, name string, bopts *buildOpts) bool {
	switch v := e.(type) {
	case nil:
		return false
	case *ast.Variable:
		return v.Name != name && isScalarColumn(v.Name, bopts)
	default:
		return true
	}
}

// profileIntermediate instruments an operator that [buildOperator]'s single wrap
// point cannot reach: an INTERMEDIATE built inside a composite lowering, where one
// logical node becomes several physical operators and only the outermost is
// returned (rmp #2237).
//
// Five such operators rendered "(not measured)" before this existed — the
// EagerAggregation beneath a GlobalAggregateAdapter, the columnar and row-mode
// aggregation pre-projections, a ColumnarFilter beneath a ColumnarProject, and the
// final result projection, which is built outside buildOperator entirely. A
// profile that silently omits operators is worse than no profile: it invites the
// reader to attribute their cost to whichever ancestor did get measured.
//
// Three properties make this safe to sprinkle at composite sites:
//
//   - COST WHEN OFF IS ZERO. With no profiler installed it returns op untouched,
//     so no wrapper is allocated and no operator executes instrumentation.
//   - DOUBLE-WRAPPING IS SAFE. [exec.Profiler.Wrap] is idempotent, so a site that
//     both wraps an intermediate and later returns it through buildOperator cannot
//     double-count.
//   - CAPABILITIES SURVIVE. Wrap re-implements ChunkProducer and
//     NodeIDColumnProducer, so a parent constructed over the wrapper still sees
//     what it needs. That is load-bearing HERE in a way it is not at the single
//     wrap point: an intermediate is wrapped BEFORE its parent is constructed, so
//     the parent's capability type-assertions run against the wrapper. Wrapping the
//     columnar aggregation pre-projection is exactly that case —
//     EagerAggregation.WithChunkInput must still recognise it.
func profileIntermediate(bopts *buildOpts, op exec.Operator) exec.Operator {
	if bopts == nil || bopts.profiler == nil || op == nil {
		return op
	}
	return bopts.profiler.Wrap(op)
}

// profileHook returns profileIntermediate as a function value for an exec-side
// composite constructor to apply to the operators it builds internally, or nil
// when no profiler is installed — so an ordinary build allocates no closure and
// the constructor takes its uninstrumented path.
func profileHook(bopts *buildOpts) func(exec.Operator) exec.Operator {
	if bopts == nil || bopts.profiler == nil {
		return nil
	}
	return bopts.profiler.Wrap
}

// profileIntermediateChunk is [profileIntermediate] for an intermediate the caller
// must keep as an [exec.ChunkProducer] — a columnar operator a plan-shape
// recogniser substituted for the one buildOperator returned. Without a profiler it
// returns cp unchanged, so the ordinary build path is untouched.
func profileIntermediateChunk(bopts *buildOpts, cp exec.ChunkProducer) exec.ChunkProducer {
	if bopts == nil || bopts.profiler == nil || cp == nil {
		return cp
	}
	return bopts.profiler.WrapChunk(cp)
}

// buildOperatorRec is the recursive read-plan lowering: one case per read IR node
// type. Instrumentation is applied by [buildOperator], which every node passes
// through on its way out, so this function is unaware of profiling.
//
//nolint:gocyclo // large switch — one case per read IR node type; no hidden branches
func buildOperatorRec(
	plan ir.LogicalPlan,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	argByTag map[uint32]*exec.Argument,
	bopts *buildOpts,
) (exec.Operator, error) {
	if plan == nil {
		// A nil read plan drives a single-row empty operator (e.g. bare RETURN
		// without a preceding MATCH).
		return exec.NewSingleRowOperator(), nil
	}
	switch p := plan.(type) {

	case *ir.AllNodesScan:
		schema[p.NodeVar] = schemaWidth(schema)
		// A full-node scan always lowers to the serial AllNodesScan. The
		// morsel-parallel full-scan funnel (exec.ParallelScan) is deliberately not
		// wired here: it funnels every row through a single channel and runs the
		// downstream filter/projection serially in the lone consumer, which
		// benchmarked as a regression rather than a win. Only the group-by-less
		// count fast path is parallelised, in buildEagerAggregation via
		// tryBuildParallelCountScan (#1672).
		//
		// The paged engine (sprint 382 task 3451) scans through a kernel node
		// cursor; a morsel walker keeps its id list, which a worker owns.
		if lw, ok := walker.(*lpgNodeWalker); ok && lw.morsel == nil {
			ps := pagedOf(lw.g)
			return exec.NewPagedAllNodesScan(ps), nil
		}
		return exec.NewAllNodesScan(walker), nil

	case *ir.NodeByLabelScan:
		schema[p.NodeVar] = schemaWidth(schema)
		// The paged engine scans the token index (task 3451, D9a recheck).
		if ps := pagedOfLabelSrc(labelSrc); ps != nil && p.Label != "" {
			return exec.NewPagedLabelScan(ps, []string{p.Label}), nil
		}
		// Adapt lpgLabelResolver to exec.labelResolver; both have the same
		// method signature so a direct wrapper suffices.
		src := &execLabelAdapter{labelSrc: labelSrc}
		return exec.NewNodeByLabelScan(p.Label, src), nil

	case *ir.NodeByIndexSeek:
		return buildIndexSeekOperator(p, params, schema, idxMgr, labelSrc)

	case *ir.Selection:
		// A USING JOIN ON hint's join (rmp #2165): this Selection over a plain
		// Apply was built by prepareHints to be joined on node identity.
		if op, ok, err := tryBuildNodeHashJoin(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts); err != nil {
			return nil, err
		} else if ok {
			return op, nil
		}
		// Single-edge anchor swap (#2090): when this Selection is the top of a
		// matched single-edge site (Selection[(to:L)] → Expand → NodeByLabelScan)
		// whose Expand was chosen for an OUT-ward re-root by the count-store cost
		// gate (computeAnchorSwaps), build the mirror plan — the same edge rooted
		// at the other endpoint, an identical multiset. The swap map is keyed on
		// the original Expand pointer and the mirror allocates a fresh one, so the
		// recursive build never re-fires. Tried first because it fully rewrites the
		// subtree; inert (map nil) on every non-read build path.
		if op, ok, err := tryBuildAnchorSwap(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts); err != nil {
			return nil, err
		} else if ok {
			return op, nil
		}
		// Whole-path predicate fused onto shortestPath/allShortestPaths (#1786):
		// when this Selection sits directly above a ShortestPath node and its
		// predicate references the path variable, the unconstrained shortest path
		// may fail the predicate even though a longer SATISFYING path exists
		// (e.g. `shortestPath((a)-[*]->(c)) WHERE length(p) > 1` with a direct
		// a->c edge plus a->b->c). Neo4j answers this with an exhaustive search
		// returning the shortest path that satisfies the predicate. Push the
		// predicate INTO the operator so it returns the shortest satisfying path
		// rather than the unconstrained shortest post-filtered away.
		if op, ok, err := tryBuildShortestPathWithPredicate(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts); err != nil {
			return nil, err
		} else if ok {
			return op, nil
		}
		// Index nested-loop join (#2233): the SAME structural shape as the hash join
		// below, at Θ(B·log N) instead of Θ(N+B). Tried first because it is admitted
		// only in the regime where it is the cheaper of the two (see
		// indexNestedLoopWins), so the hash join is the right fallback for everything
		// it declines — including every shape with no covering numeric index, which is
		// the majority.
		if op, ok, err := tryBuildIndexNestedLoopJoin(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts); err != nil {
			return nil, err
		} else if ok {
			return op, nil
		}
		// Disconnected-equi-join hash join (#1506): when this Selection sits
		// directly above a plain Apply and carries an equi-join predicate
		// straddling the two arms, replace the nested-loop Cartesian product with
		// an order-insensitive hash join under the structural + size-floor guards
		// (see hash_join_plan.go). Falls through to the normal Selection build when
		// the pattern is not eligible.
		if op, ok, err := tryBuildHashJoin(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts); err != nil {
			return nil, err
		} else if ok {
			return op, nil
		}
		// Opportunistic index-seek rewrite: if the predicate is a simple equality
		// n.prop = $name and a hash index is available, produce NodeByIndexSeek
		// directly without first building the scan child.
		//
		// A columnar recogniser that declined this Selection because a seek would
		// fire has already built that seek; adopt it rather than build it again, and
		// skip the builders it proved decline (rmp #3096, [seekProbeVerdict]).
		probe, probed := bopts.takeSeekProbe(p, schema)
		if probed && (probe.kind == seekProbeHash || probe.kind == seekProbeSet) {
			return probe.adopt(schema), nil
		}
		if idxMgr != nil {
			if !probed || !probe.skipsHash() {
				if op, ok, err := tryBuildIndexSeekFromSelection(p, params, schema, idxMgr, labelSrc, bopts); err != nil {
					probe.release()
					return nil, err
				} else if ok {
					probe.release()
					return op, nil
				}
			}
			// Key-SET seek (#2183): the predicate is a disjunction of equalities on
			// one property — what an UNWIND-bound key becomes once
			// correlated_seek_plan.go has pushed it into the inner arm. Tried after
			// the single-key seek, which is cheaper for the one-key case, and gated
			// on the EXACT merged posting count so a wide key set keeps the scan.
			var seekSetG *lpg.ReadView[string, float64]
			if lw, ok := walker.(*lpgNodeWalker); ok {
				seekSetG = lw.g
			}
			if !probed || !probe.skipsSet() {
				if op, ok := tryBuildIndexSeekSetFromSelection(p, params, schema, idxMgr, seekSetG, bopts); ok {
					probe.release()
					return op, nil
				}
			}
		}
		// An unclaimed seek hint is DROPPED rather than evaluated (#2183). The hint
		// was added by foldBoundSeekKeys purely so an access path could recognise
		// it, and it is strictly implied by the Selection retained above the
		// enclosing Apply, so dropping it cannot change the result. Evaluating it
		// would: a key-set hint is a k-term disjunction, costing Θ(k·N) predicate
		// evaluations to re-establish what the retained Selection already
		// establishes — measured at 2 952 ms for k=2001, N=20 000, against ~12 ms
		// for the original hint-free plan.
		if bopts != nil && bopts.seekHint[p] {
			probe.release()
			return buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		}
		// Set-at-a-time multi-label conjunction (#2133): the SAME shape the
		// min-label re-anchor below recognises, answered by intersecting the labels'
		// Roaring bitmaps instead of scanning one label and re-checking the rest per
		// row. It is tried FIRST of the two because it strictly dominates the
		// re-anchor when its exact gate admits — same rows, and the residual label
		// Filter is dropped because the intersected bitmap subsumes it — and because
		// when the gate vetoes, control falls straight through to the re-anchor, so
		// the worst case is exactly today's plan. Still AFTER the equality and
		// key-set seeks, which subsume the Selection outright and are more selective
		// (see label_intersect_plan.go).
		if op, ok, err := buildLabelIntersectionIfEnabled(p, labelSrc, schema, bopts); err != nil {
			probe.release()
			return nil, err
		} else if ok {
			probe.release()
			return op, nil
		}
		// Min-cardinality multi-label anchor scan (#2077): when this Selection is
		// a bare LabelPredicate over a NodeByLabelScan of the same node — the shape
		// the IR translator emits for a multi-label pattern `(n:A:B)` — re-anchor
		// the scan on the smallest exact-cardinality label and re-check the rest as
		// the residual Filter. Tried AFTER the equality index seek so a seek always
		// wins; the substitution is result-identical (a label conjunction is
		// commutative) and never scans more rows than the Labels[0] plan. Falls
		// through to the default Labels[0] build when disabled or not eligible (see
		// min_label_scan_plan.go).
		if op, ok, err := buildMinLabelScanIfEnabled(p, walker, labelSrc, reg, params, schema, bopts); err != nil {
			probe.release()
			return nil, err
		} else if ok {
			probe.release()
			return op, nil
		}
		// Opportunistic range-index seek (#1505): when the predicate is a range
		// (n.prop > x, >=, <, <=, or a two-sided AND) on a property backed by a
		// BOUND string btree index, and the exact in-range cardinality is a
		// provable, selective win, replace the NodeByLabelScan child with a
		// NodeByIndexRangeScan and let the ORIGINAL predicate Filter wrap it
		// unchanged (seek-superset + residual refilter — unconditionally
		// result-identical, cypher-expert + storage-engine-auditor). The seek
		// only narrows the candidate stream; the Filter remains the
		// source-of-truth predicate, so null/NaN/cross-type are still excluded
		// exactly as the full scan would.
		var child exec.Operator
		var err error
		var rangeG *lpg.ReadView[string, float64]
		if lw, ok := walker.(*lpgNodeWalker); ok {
			rangeG = lw.g
		}
		if probed && probe.kind == seekProbeRange {
			rangeChild := probe.adopt(schema)
			claimRangeSeekLeaf(bopts, p, rangeChild, idxMgr, params)
			child = profileIntermediate(bopts, rangeChild)
		} else if rangeChild, ok := buildRangeSeekIfEnabled(bopts, p, schema, idxMgr, rangeG, params); ok {
			claimRangeSeekLeaf(bopts, p, rangeChild, idxMgr, params)
			// profileIntermediate, because the seek is built HERE rather than by the
			// recursion, so buildOperator's single wrap point never sees it and a
			// profiled plan rendered the access path as "(not measured)" — the one
			// node whose cost a reader of PROFILE most wants (rmp #2665, found by the
			// derived-corpus completeness gate).
			child = profileIntermediate(bopts, rangeChild)
		} else if relChild, ok, rerr := tryBuildRelIndexChild(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts); rerr != nil {
			return nil, rerr
		} else if ok {
			// A relationship index access path (rmp #2166): it replaces the leaf and
			// the Expand, and this Selection stays on top as the residual.
			child = profileIntermediate(bopts, relChild)
		} else {
			child, err = buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
			if err != nil {
				return nil, err
			}
			// Far-endpoint label push, row mode (rmp #3333): a Selection that is
			// exactly a bare label test on the ToVar of the Expand below it
			// becomes that Expand's destination gate and is not built. See
			// expand_dst_label_plan.go.
			if pushDstLabelIntoExpand(p, child, walker, labelSrc, bopts) {
				return child, nil
			}
		}
		if p.PredicateExpr != nil {
			var selG *lpg.ReadView[string, float64]
			if lw, ok := walker.(*lpgNodeWalker); ok {
				selG = lw.g
			}
			if selG != nil {
				return exec.NewFilter(child, newRowPredicate(p.PredicateExpr, schema, selG, params, reg, bopts)), nil
			}
		}
		// Fallback: no AST or no graph available — pass-through filter.
		return exec.NewFilter(child, func(_ exec.Row) (expr.Value, error) {
			return expr.BoolValue(true), nil
		}), nil

	case *ir.Projection:
		// Serial columnar read chain (#1704 P3): a scalar-property projection over a
		// filter over a single-node scan is built as scan → ColumnarFilter →
		// chunk-input ColumnarProject, unboxing the scan and filter per-row boxes.
		// Only fires when the projection will consume the filter column-major, so a
		// filter feeding an aggregation keeps the plain boxed Filter.
		//
		// Tried BEFORE the morsel-parallel fused scan (#2065): the columnar chain is
		// a ChunkProducer at the plan root, so the engine drains it column-major
		// (materializeColumnar) with no per-row boxing — measured at 118 allocs/op at
		// 60k nodes versus ~179k for the boxed ParallelScanProject. Under the
		// high-concurrency regime the parallel path targets, the ParallelGovernor
		// grants each concurrent query a single worker, so the parallel path degrades
		// to serial-but-boxed and the columnar chain strictly dominates it there. The
		// parallel build below still claims the broader scalar shapes the columnar
		// chain declines (e.g. items that are not plain property access). Falls
		// through to the serial build for every non-matching shape (byte-identical).
		if op, ok, cerr := tryBuildColumnarFilterChain(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, bopts); cerr != nil {
			return nil, cerr
		} else if ok {
			return op, nil
		}
		// Columnar read chain over a single-hop traversal (#2106): a scalar-property
		// projection over a post-traversal WHERE (`MATCH (n)-[r]->(p) WHERE p.x > k
		// RETURN p.y`) is built as scan → columnar Expand → ColumnarFilter →
		// chunk-input ColumnarProject, unboxing the far-node property read for every
		// emitted edge. Keeps the Expand in the chunk chain (the enabler). Falls
		// through to the serial build (byte-identical) for every non-matching shape.
		if op, ok, cerr := tryBuildColumnarExpandFilterChain(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, bopts); cerr != nil {
			return nil, cerr
		} else if ok {
			return op, nil
		}
		// Morsel-parallel fused scan (#1682): for a scalar projection over an
		// optional Selection over a bare AllNodesScan whose live node count exceeds
		// the threshold and which the columnar chain above did NOT take, replace the
		// serial scan→filter→project subtree with a ParallelScanProject that runs an
		// independent copy of the subtree per worker across up to GOMAXPROCS
		// goroutines. It populates schema exactly as the serial buildIRProjection
		// would, so any operator above (Sort, Limit, the final column passthrough)
		// consumes its rows unchanged. Falls through to the serial build for every
		// non-eligible shape.
		if op, ok, perr := tryBuildParallelScanProject(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, bopts); perr != nil {
			return nil, perr
		} else if ok {
			return op, nil
		}
		child, err := buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		var projG *lpg.ReadView[string, float64]
		if lw, ok := walker.(*lpgNodeWalker); ok {
			projG = lw.g
		}
		// Projection-position COUNT { } / EXISTS { } lift (rmp #3197).
		child, lifted := liftProjectionSubqueries(p.Items, child, schema, projG, bopts)
		if bopts != nil && bopts.lazyRoot == p {
			bopts.lazyEntities = true
			defer func() { bopts.lazyEntities = false }()
		}
		// A carrier projection forwards its bare node items as ids (rmp #3326),
		// and so does the inner projection of a pattern comprehension whose
		// list carries ids (rmp #3335, collect_id_carry.go).
		if bopts.carriesNodeIDs(p) || bopts.rollUpCarriesIDs(p) {
			bopts.carryNodeIDProj = true
			defer func() { bopts.carryNodeIDProj = false }()
		}
		return buildIRProjection(p.Items, child, schema, projG, params, reg, bopts, lifted)

	case *ir.Expand:
		child, err := buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}

		// Record the column index of the source var BEFORE we add new columns so
		// that inputCol correctly points at the source node in the child row.
		fromCol := 0
		if col, ok := schema[p.FromVar]; ok {
			fromCol = col
		}

		// Expand.buildRow emits: inputRow... || srcID || edgeID || dstID
		// The srcID duplicate occupies one slot with no variable bound (the source
		// is already in the schema via FromVar); RelVar maps to the edgeID slot;
		// ToVar maps to the dstID slot.
		//
		// We advance the schema counter by 3 for the (srcID, edgeID, dstID)
		// triplet emitted by Expand. Each slot gets a stable key in the schema
		// map even when no user-visible variable is bound, so schemaWidth(schema)
		// matches the actual row width — critical for downstream operators (e.g.
		// a sibling AllNodesScan inside an Apply) that allocate schema slots
		// based on the row width.
		schemaBase := schemaWidth(schema)
		// srcID dup — anonymous internal slot. Its key is the same string on every
		// execution, so a cached plan takes it from the entry's memo (rmp #3345).
		var dupMemo *layoutMemo
		if bopts != nil {
			dupMemo = bopts.layoutMemo
		}
		schema[dupMemo.dupKey(p.FromVar)] = schemaBase
		relKey := p.RelVar
		if relKey == "" {
			relKey = fmt.Sprintf("__anon_rel_%d", schemaBase+1)
		}
		schema[relKey] = schemaBase + 1
		toKey := p.ToVar
		if toKey == "" {
			toKey = fmt.Sprintf("__anon_to_%d", schemaBase+2)
		}
		schema[toKey] = schemaBase + 2

		// An UNDIRECTED hop's stored orientation varies row by row, so the plan
		// cannot record it; when the hop binds a NAMED relationship variable
		// the operator carries it in a fourth column instead (rmp #2864). The
		// key is anonymous and unique per hop, and it exists so schemaWidth
		// keeps tracking the ACTUAL row width — an operator emitting four
		// columns under a schema that advanced by three puts every later
		// column one slot out.
		hopDir := irDirToExec(p.Direction)
		dirCol := -1
		if p.RelVar != "" && relDirColumnAdmits(hopDir) {
			dirCol = schemaBase + 3
			schema[fmt.Sprintf("__anon_reldir_%d", dirCol)] = dirCol
		}

		// Record the triplet in chain order so a *ir.NamedPath wrapper above
		// this subtree can map its IR chain elements to the slots emitted by
		// this Expand. Done for both named and anonymous relationships — the
		// chain may include either.
		if bopts != nil {
			step := pathChainStep{
				srcCol:  schemaBase,
				edgeCol: schemaBase + 1,
				dstCol:  schemaBase + 2,
			}
			if len(p.RelTypes) > 0 {
				step.edgeType = p.RelTypes[0]
			}
			bopts.expandTripletSeq = append(bopts.expandTripletSeq, step)
			// When this Expand participates in a named path that also
			// has a VLE (set by the IR's setPathVarOnVLE tagging),
			// record the triplet as a leading hop in pathVarMeta so
			// buildPathValueFromVLEMeta can prepend it to the
			// VLE-emitted node list (Match6 [14]).
			if p.PathVar != "" {
				if bopts.pathVarMeta == nil {
					bopts.pathVarMeta = make(map[string]pathVarInfo)
				}
				info := bopts.pathVarMeta[p.PathVar]
				info.leadingSteps = append(info.leadingSteps, step)
				bopts.pathVarMeta[p.PathVar] = info
			}
		}

		// Record edge variable metadata so buildIRProjection can reconstruct
		// a RelationshipValue when the variable is projected directly.
		if p.RelVar != "" && bopts != nil {
			if bopts.edgeVarMeta == nil {
				bopts.edgeVarMeta = make(map[string]edgeVarInfo)
			}
			info := edgeVarInfo{
				srcCol:  schemaBase,     // srcID dup column
				edgeCol: schemaBase + 1, // edgeID column (= schema[relKey])
				dstCol:  schemaBase + 2, // dstID column  (= schema[toKey])
				// The hop's own direction, taken from the IR node rather than
				// from the query text — mirrorAnchorSite re-roots a
				// written-forward hop as a NEW ir.Expand with the reversed
				// direction, so the node is the only place the executed
				// direction is true (rmp #2864).
				dir:    resolveHopStoredDir(hopDir),
				dirCol: dirCol,
			}
			if len(p.RelTypes) > 0 {
				info.edgeType = p.RelTypes[0]
				// The cached plan's own list, read-only for every consumer: no
				// reader writes an element, and a bind program takes its own copy
				// ([bindMeta.owned]), so the per-execution copy bought nothing
				// (rmp #3338).
				info.acceptedTypes = p.RelTypes
			}
			// edgeVarMeta is read PER ROW and keyed by NAME, so a second hop
			// binding the same name serves the first hop's rows too. A resolved
			// direction is therefore asserted only while every hop agrees.
			if prev, registered := bopts.edgeVarMeta[p.RelVar]; registered {
				info = demoteRelDirOnDisagreement(&info, &prev)
			}
			bopts.edgeVarMeta[p.RelVar] = info
		}

		var g *lpg.ReadView[string, float64]
		if lw, ok := walker.(*lpgNodeWalker); ok {
			g = lw.g
		}
		if g == nil {
			// No graph available (e.g. schema-only planning) — return child with
			// NULL columns so downstream projections can reference the vars.
			return child, nil
		}

		dir := hopDir

		cfg := exec.ExpandConfig{
			Direction:     dir,
			InputCol:      fromCol,
			EmitStoredDir: dirCol >= 0,
			// rmp #3334: no box for an edge id nothing reads.
			EdgeIDUnread: bopts.relColumnUnread(p),
		}
		if len(p.RelTypes) > 0 {
			cfg.EdgeType = p.RelTypes[0]
			// The FILTER is not set here: it travels with the adjacency, resolved at
			// execution time by [expandAdjacencySource], because it is keyed to that
			// adjacency's edge positions (rmp #2317).
		}
		// Cyphermorphism: pass the schema columns of every sibling
		// relationship variable already bound in this MATCH pattern so
		// the Expand operator excludes those edges from its emissions.
		// Resolving names here keeps the IR free of schema-index
		// concerns; SiblingRelVars carries the names attached by
		// matchPathPattern when the chain was built.
		for _, name := range p.SiblingRelVars {
			if col, ok := schema[name]; ok {
				cfg.RelCols = append(cfg.RelCols, col)
			}
		}
		// The paged engine (task 3453) expands through a relationship-traversal
		// cursor per source node: no CSR pair, no live-topology journal. A hop
		// whose destination is already bound seeks that neighbour's run with
		// InitInto instead of walking the adjacency. The closing hop of a cycle
		// over its open middle hop is fused into one PagedExpandIntersect when
		// the engine enables it (D575), as the old engine fuses it over the CSR.
		ps := pagedOf(g)
		if fused := tryFuseCyclicIntersect(p, child, g, schema, bopts); fused != nil {
			return fused, nil
		}
		pexp := exec.NewPagedExpand(child, ps, exec.PagedExpandConfig{
			Types:         p.RelTypes,
			RelCols:       cfg.RelCols,
			InputCol:      fromCol,
			Direction:     dir,
			EmitStoredDir: cfg.EmitStoredDir,
			EdgeIDUnread:  cfg.EdgeIDUnread,
		})
		if p.IntoVar != "" {
			if intoCol, bound := schema[p.IntoVar]; bound {
				pexp = pexp.WithExpandInto(intoCol)
				if bopts != nil && bopts.expandIntoSeekDisabled {
					pexp = pexp.WithExpandIntoSeek(false)
				}
			}
		}
		return pexp, nil
	case *ir.Apply:
		// Disjoint-component reorder (#2091): when this exact Apply was chosen for
		// a swap (order-safe + smaller inner + exact counts, decided in
		// computeReorderSwaps), drive the SMALLER component. Exchanging the two
		// arms of a plain uncorrelated Apply produces the same Cartesian multiset
		// (only emission order and internal column layout change; downstream reads
		// by name), and re-runs the larger inner side fewer times. reorderSwap is
		// nil on every non-read build path, so this lookup is false there.
		outerNode, innerNode := p.Outer, p.Inner
		if bopts != nil && bopts.reorderSwap[p] {
			outerNode, innerNode = p.Inner, p.Outer
			joinReorderBuildCount.Add(1)
		}
		// Build the outer plan first so its vars enter the schema.
		outer, err := buildOperator(outerNode, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		// The inner subtree of a plain (non-correlated) Apply runs in
		// isolation — it does not consume the outer row, so inner rows are
		// inner-columns-only. Build the inner with a FRESH schema so its
		// operators index columns from 0. After the build, merge the inner
		// schema back into the shared schema with each column offset by the
		// outer's width so the post-Apply combined row layout (outer||inner)
		// stays addressable downstream.
		outerWidth := schemaWidth(schema)
		innerSchema := map[string]int{}
		// Snapshot bopts state that records inner-relative column positions
		// (edgeVarMeta / pathVarMeta / vleRelMeta / pathVarChain /
		// expandTripletSeq). The inner build adds new entries indexed
		// against innerSchema's 0-based positions; once the inner schema
		// is merged with the outer offset those entries become stale, so
		// we shift every metadata column by outerWidth post-merge. Closes
		// Match8 [3] (`MATCH ()-->() WITH 1 AS x MATCH ()-[r1]->()<--()
		// RETURN sum(r1.times)` returned NULL because edgeVarMeta[r1]
		// still pointed at the inner-only triplet positions, which after
		// the outer-side offset belonged to outer-or-other columns).
		var preEdgeKeys, prePathChainKeys, prePathMetaKeys, preVLEKeys map[string]struct{}
		var preTripletLen int
		if bopts != nil {
			preEdgeKeys = setSnap(bopts.edgeVarMeta)
			prePathChainKeys = setSnap(bopts.pathVarChain)
			prePathMetaKeys = setSnap(bopts.pathVarMeta)
			preVLEKeys = setSnap(bopts.vleRelMeta)
			preTripletLen = len(bopts.expandTripletSeq)
		}
		arg := exec.NewArgument()
		inner, err := buildOperator(innerNode, walker, labelSrc, reg, params, innerSchema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		// Resolve the arm's plans before the rebase below (see rowbind.go).
		bopts.flushBindPlans()
		for k, v := range innerSchema {
			schema[k] = v + outerWidth
		}
		// The helper shifts every inner-relative metadata column, including the
		// named-path segments and leading hops (rmp #3311). It is nil-safe.
		shiftApplyMetaColumns(bopts, outerWidth, preEdgeKeys, prePathChainKeys, prePathMetaKeys, preVLEKeys, preTripletLen)
		return exec.NewApply(outer, inner, arg), nil

	case *ir.CorrelatedApply:
		// Build outer first; its vars enter the schema and define the outer width.
		outer, err := buildOperator(p.Outer, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		// Pre-allocate the exec.Argument and register it under the IR Argument's
		// tag so the inner subtree's matching Argument leaf resolves to this
		// instance.
		arg := exec.NewArgument()
		if argByTag != nil {
			argByTag[p.ArgTag] = arg
		}
		inner, err := buildOperator(p.Inner, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		if argByTag != nil {
			delete(argByTag, p.ArgTag)
		}
		return exec.NewCorrelatedApply(outer, inner, arg), nil

	case *ir.OptionalApply:
		// Build outer first; record its width so the NULL-extension row has the
		// correct padding when the inner pipeline emits zero rows.
		outer, err := buildOperator(p.Outer, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		outerWidth := schemaWidth(schema)
		arg := exec.NewArgument()
		if argByTag != nil {
			argByTag[p.ArgTag] = arg
		}
		inner, err := buildOperator(p.Inner, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		if argByTag != nil {
			delete(argByTag, p.ArgTag)
		}
		// paddedWidth = outerWidth + (inner-added columns). schemaWidth captures
		// the real row width (max index + 1) so secondary expression-string keys
		// (e.g. schema["date({…})"] sharing schema["x"]'s slot) do not inflate
		// the count.
		paddedWidth := schemaWidth(schema)
		if paddedWidth < outerWidth {
			paddedWidth = outerWidth
		}
		return exec.NewOptionalApply(outer, inner, arg, paddedWidth), nil

	case *ir.SemiApply:
		outer, err := buildOperator(p.Outer, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		// SCHEMA ISOLATION on the inner side (rmp #2779). [exec.SemiApply] emits
		// the OUTER row unchanged and discards the inner row entirely, so the
		// inner pipeline's column layout is PRIVATE: nothing above this operator
		// may observe it, and the schema this build leaves behind must be exactly
		// the outer one.
		//
		// The shared `schema` map does not give that by itself. It is threaded
		// through the whole build, and two inner-side operators write to it in
		// ways that corrupt the outer layout:
		//
		//  1. A Projection is DESTRUCTIVE. buildIRProjection's post-projection
		//     reset deletes every key it does not keep and rebases the survivors
		//     to 0..len(items)-1, so a body ending in a RETURN (which
		//     [ir.existsSubPlan] must translate — the other half of #2779) wipes
		//     the outer variables out of the map, or rebinds one of their names to
		//     an inner-side index. Downstream reads of an outer variable then land
		//     on a slot the forwarded outer row does not carry, and evaluate to
		//     null. That is the exact refutation #2675 recorded when it tried the
		//     translator half alone: the TCK fell 3897 → 3892 with `RETURN n`
		//     yielding [null] (ExistentialSubquery2 [1] [2], ExistentialSubquery3
		//     [1] [2] [3]).
		//  2. Every inner scan and Expand APPENDS columns at schemaWidth(schema),
		//     which survives the inner build and inflates the width the map
		//     implies. An operator built ABOVE this one then allocates its own
		//     fresh columns past that inflated width while the row it actually
		//     receives is only outerWidth wide, so its bindings mis-offset. This
		//     needed no RETURN in the body at all:
		//     `MATCH (a:Anchor {id: 0}) WHERE EXISTS { MATCH (a)-[:K]->(x) }
		//     MATCH (a)-[:K]->(y) RETURN a.id, y.ord` read y.ord as null on every
		//     row, while the same query without the EXISTS answered correctly.
		//
		// Snapshotting the outer schema and restoring it verbatim closes both. It
		// is the same remedy the *ir.RollUpApply case below already applies, for
		// defect (1) and in the same words — SemiApply is the simpler of the two,
		// because it adds no column of its own to register after the restore.
		//
		// Inner-only bindings are DROPPED rather than kept, which is what
		// openCypher requires: CIP2015-05-13-EXISTS states that "any variables
		// introduced in an <ExistentialSubquery> are not available outside the
		// subquery context".
		outerSchemaSnap := copySchema(schema)
		outerFacts := bopts.snapshotScopeFacts()
		// Pre-allocate the exec.Argument and register it under the IR
		// SemiApply's ArgTag so the inner subtree's matching Argument leaf
		// resolves to this instance and receives the outer row per iteration.
		arg := exec.NewArgument()
		if argByTag != nil {
			argByTag[p.ArgTag] = arg
		}
		inner, err := buildOperator(p.Inner, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		if argByTag != nil {
			delete(argByTag, p.ArgTag)
		}
		restoreSchema(schema, outerSchemaSnap)
		bopts.restoreScopeFacts(outerFacts)
		return exec.NewSemiApply(outer, inner, arg), nil

	case *ir.AntiSemiApply:
		outer, err := buildOperator(p.Outer, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		// Schema isolation on the inner side, identically to *ir.SemiApply above
		// and for the same two reasons — [exec.AntiSemiApply] likewise forwards the
		// outer row unchanged and discards the inner one. See that case's comment.
		outerSchemaSnap := copySchema(schema)
		outerFacts := bopts.snapshotScopeFacts()
		arg := exec.NewArgument()
		if argByTag != nil {
			argByTag[p.ArgTag] = arg
		}
		inner, err := buildOperator(p.Inner, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		if argByTag != nil {
			delete(argByTag, p.ArgTag)
		}
		restoreSchema(schema, outerSchemaSnap)
		bopts.restoreScopeFacts(outerFacts)
		return exec.NewAntiSemiApply(outer, inner, arg), nil

	case *ir.CallSubquery:
		// CALL { … } with a read-only body (rmp #2046); a body that writes
		// reaches the write builder's case instead.
		if p.InTransactions {
			// The read build that follows the last batch of CALL { … } IN
			// TRANSACTIONS (rmp #3201): the node is the batches' output rows.
			return buildInTxRows(schema, bopts)
		}
		return buildCallSubquery(p, schema, argByTag, bopts, &callSubqueryChildBuilder{
			walker: walker, labelSrc: labelSrc, reg: reg, params: params, idxMgr: idxMgr, bopts: bopts,
			procReg: procReg,
		})

	case *ir.RollUpApply:
		// Pattern-comprehension execution. Build outer first; its
		// columns enter the schema and define the outer width that
		// the RollUpApply output preserves.
		outer, err := buildOperator(p.Outer, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		// Snapshot the outer schema verbatim so we can restore it after
		// the inner build. The inner subplan ends with a Projection that
		// wipes-and-rewrites the shared schema map (buildIRProjection's
		// post-projection schema reset) — any outer entry at idx < outerWidth
		// would otherwise be lost or overwritten by an inner-only column
		// name. Without this snapshot, downstream lookups for outer
		// variables (n, b, …) miss the schema and return NULL.
		outerSchemaSnap := copySchema(schema)
		outerFacts := bopts.snapshotScopeFacts()
		outerWidth := schemaWidth(schema)
		// Pre-allocate the exec.Argument and register it under the IR
		// RollUpApply's ArgTag so the inner subtree's matching
		// Argument leaf resolves to this instance and receives the
		// outer row per iteration.
		arg := exec.NewArgument()
		if argByTag != nil {
			argByTag[p.ArgTag] = arg
		}
		inner, err := buildOperator(p.Inner, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		if argByTag != nil {
			delete(argByTag, p.ArgTag)
		}
		// The RollUpApply output is (outer columns…, collected list).
		// Restore the outer schema verbatim, then register CollectVar at
		// outerWidth so the final-projection lookup resolves to the list
		// column. Inner-built variables (and any names the inner Projection
		// rebound to outer slots) are dropped — only outer columns and the
		// collected list survive downstream.
		for k := range schema {
			delete(schema, k)
		}
		for k, v := range outerSchemaSnap {
			schema[k] = v
		}
		bopts.restoreScopeFacts(outerFacts)
		schema[p.CollectVar] = outerWidth
		// listEval is left nil — the inner subplan ends with a
		// Projection that puts the comprehension's projected value at
		// the row's first column, which is the default collection
		// extractor. The collected list shares the buffering-aggregator
		// element budget (EngineOptions.MaxCollectItems) so a pattern
		// comprehension over a supernode anchor cannot build an unbounded
		// in-memory list — the same bound collect() enforces (#1294, #1298).
		return exec.NewRollUpApplyN(outer, inner, arg, nil, rollUpItemsFromBopts(bopts)), nil

	case *ir.Argument:
		// Argument is the leaf of an Apply-family inner plan. At runtime the exec
		// Argument operator re-emits the outer row that was injected by the Apply
		// loop. The IR vars are already in schema from the outer build; no new
		// column registrations are needed here.
		//
		// When p.Tag is registered in argByTag (by an enclosing CorrelatedApply
		// or OptionalApply), reuse the same exec.Argument instance so the Apply
		// driver and the leaf share state. Otherwise allocate a fresh, unbound
		// Argument for standalone use.
		if argByTag != nil {
			if a, ok := argByTag[p.Tag]; ok {
				return a, nil
			}
		}
		return exec.NewArgument(), nil

	case *ir.EagerAggregation:
		// count(<bare non-null pattern-bound variable>) → count(*) (#2657). Applied
		// FIRST, so every recogniser below and the serial build all see the same
		// normalised aggregate: count(v) counts non-null bindings and count(*) counts
		// rows, which are the same integer exactly when v cannot be null, and the
		// engine's cheap count paths are keyed on the count(*) spelling. The three leaf
		// pushdowns already admitted count(<scan-var>) themselves; what this reaches is
		// tryBuildCountRows and the columnar countStarKernel, for the Selection- and
		// Expand-child shapes no leaf pushdown can serve. Returns p unchanged unless
		// the null-safety walk passes; never mutates the cached logical plan.
		//
		// Routed through the plan-cache entry's memo (rmp #2693): the rewrite is a
		// pure function of an immutable plan node, and when it fires it allocates the
		// EagerAggregation copy and its Aggregates slice — twice per execution of a
		// plan whose answer cannot change. See [rewriteCountVarToCountStarFor], which
		// falls back to the direct call on any build with no entry behind it.
		p = rewriteCountVarToCountStarFor(bopts, p)
		// Bit-sliced index aggregation (rmp #3200): sum/avg/min/max/count of one
		// indexed integer property over a label, optionally under an integer range,
		// answered from the index with the ordinary pipeline as its fallback.
		if op, ok, berr := tryBuildBSIAggregation(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts); berr != nil {
			return nil, berr
		} else if ok {
			return op, nil
		}
		// Full-node count pushdown (#2113 / #2066): a group-by-less count(*) /
		// count(<scan-var>) over a bare full-node scan reads the maintained live-node
		// count in O(1) via an AllNodesCountScan instead of an O(N) scan. Bit-identical
		// because WalkNodeIDs skips tombstones, so a bare scan emits exactly
		// LiveOrder() rows.
		//
		// Tried BEFORE the parallel count reduce (rmp #3192). Both recognisers admit the
		// same shape, and the reduce walks every node with N workers where this reads
		// one counter: tried first, the reduce claimed every bare count above the
		// parallel threshold and turned an O(1) read into an O(N) walk on exactly the
		// graphs where that costs most. A cardinality-free answer beats any number of
		// workers — the same argument that orders tryBuildLabelCountScan ahead of the
		// parallel aggregate scan below.
		//
		// When the counter declines at run time (an uncommitted create or delete in
		// another transaction), the leaf's fallback walk runs through the parallel
		// count reduce above the threshold (rmp #3195).
		if op, ok := tryBuildAllNodesCountScan(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, bopts); ok {
			return op, nil
		}
		// Parallel-reduce fast path (#1672): a group-by-less count(*) /
		// count(<scan-var>) over a bare full-node scan is served by a
		// ParallelCountScan that sums per-worker partial counters. It is reached only
		// when the O(1) pushdown above declined for the walker, since the two admit the
		// same shape (rmp #3192). The result is bit-identical to the serial
		// EagerAggregation (int64 count addition is associative and
		// partition-invariant). Any other shape — a second aggregate,
		// sum/avg/min/max/collect, a grouping key, a DISTINCT, a non-trivial count
		// argument, or a graph at or below the threshold — falls through.
		if op, ok := tryBuildParallelCountScan(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, bopts); ok {
			return op, nil
		}
		// Label-scan count pushdown (#2004): a group-by-less count(*) /
		// count(<scan-var>) over a bare single-label scan is served by a
		// LabelCountScan that reads the label's live-node count directly (O(1) from
		// the label index) instead of iterating one row per node. Bit-identical to
		// the serial EagerAggregation because the label scan emits exactly one row
		// per labelled node. Declines (falls through to the serial build) for every
		// other shape.
		//
		// Tried BEFORE the parallel aggregate scan: since #2187 that path accepts a
		// labelled leaf, and count is one of its admitted reducers, so it would
		// otherwise claim this shape and replace an O(1) index read with an O(n)
		// parallel walk. A cardinality-free answer beats any number of workers.
		if op, ok := tryBuildLabelCountScan(p, walker, labelSrc, schema, bopts); ok {
			return op, nil
		}
		// Parallel aggregate fast path (#2111): min / max, multi-aggregate,
		// count(<expr>), and every GROUP BY form over a bare full-node scan — above
		// the threshold — are served by a ParallelAggregateScan whose per-worker
		// partials combine deterministically and byte-identically to serial (min/max
		// position-carrying; count int64 add; group-by merge under the exact grouping
		// comparator). Only count / min / max are admitted; every other aggregate
		// stays serial by construction.
		if op, ok, perr := tryBuildParallelAggregateScan(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, bopts); perr != nil {
			return nil, perr
		} else if ok {
			return op, nil
		}
		// Columnar read source (#2655 F1): a WHERE under an aggregate built a row
		// exec.Filter, which is not a ChunkProducer, so tryBuildColumnarAggInput
		// declined and the aggregate fell back to the fully boxed row pipeline. Build
		// the ColumnarFilter chain instead where the shape and every access-path
		// decline admit it — or, when the only predicate is an endpoint label the
		// traversal can enforce itself, no filter at all (#2629). Declining costs
		// nothing: the ordinary build follows.
		var child exec.Operator
		var err error
		if colSrc, colOK, colErr := tryBuildColumnarAggSource(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, bopts); colErr != nil {
			return nil, colErr
		} else if colOK {
			child = colSrc
		} else if child, err = buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts); err != nil {
			return nil, err
		}
		// General count(*) row count (#2625). Tried LAST, after every pushdown
		// above has declined, because those answer in O(1) from a maintained
		// counter while this still visits every row — it only stops BUILDING rows
		// nobody reads. For a group-by-less, non-DISTINCT count(*) the
		// pre-projection's sole item is the constant sentinel expr.BoolValue(true)
		// (see aggArgItem), so the serial pipeline materialises one fresh
		// single-column row per input row purely so CountAgg can null-check a
		// value that is never null. Worth about 40% on a bare typed expansion and
		// very little once a per-row endpoint-label Filter dominates — see
		// [exec.CountRows] for both measurements.
		if op, ok := tryBuildCountRows(p, child, schema, bopts); ok {
			return op, nil
		}
		var aggG *lpg.ReadView[string, float64]
		if lw, ok := walker.(*lpgNodeWalker); ok {
			aggG = lw.g
		}
		return buildEagerAggregation(p, child, schema, aggG, params, reg, bopts)

	case *ir.Sort:
		child, err := buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		var sortG *lpg.ReadView[string, float64]
		if lw, ok := walker.(*lpgNodeWalker); ok {
			sortG = lw.g
		}
		keys := irSortKeys(p.SortItems, schema, sortG, params, reg, bopts)
		if len(keys) == 0 {
			// No resolvable sort keys — pass through without sorting.
			return child, nil
		}
		sortOp, serr := exec.NewSort(child, keys, 0)
		if serr != nil {
			return nil, serr
		}
		sortMB, sortEst := resultByteBudget(bopts)
		return sortOp.WithByteBudget(sortMB, sortEst), nil

	case *ir.Top:
		child, err := buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		var topG *lpg.ReadView[string, float64]
		if lw, ok := walker.(*lpgNodeWalker); ok {
			topG = lw.g
		}
		keys := irSortKeys(p.SortItems, schema, topG, params, reg, bopts)
		// Resolve the OFFSET before the LIMIT. The unfused shape builds Skip
		// BELOW Limit, so buildOperator reaches Skip's expression first and a
		// query whose SKIP and LIMIT are both ill-typed reports the SKIP error.
		// Resolving in the same order here keeps the fused plan reporting the
		// same one (#2509).
		offset := p.Offset
		if p.OffsetExpr != nil {
			v, rerr := resolveCountExpr(p.OffsetExpr, params, reg, "SKIP")
			if rerr != nil {
				return nil, rerr
			}
			offset = v
		}
		limit := p.Limit
		if p.LimitExpr != nil {
			v, rerr := resolveCountExpr(p.LimitExpr, params, reg, "LIMIT")
			if rerr != nil {
				return nil, rerr
			}
			limit = v
		}
		if limit < 0 {
			// Negative no-limit sentinel — return child unchanged. (LIMIT 0 is
			// NOT degenerate; it must yield an empty result — see #1801.)
			return child, nil
		}
		n := topBoundRows(offset, limit)
		if len(keys) == 0 {
			// No resolvable sort key: there is nothing to order, but the BOUND
			// still applies. Returning the child unchanged here would drop the
			// caller's LIMIT. With no ordering, Limit(s+k) below the Skip(s)
			// above this node yields rows [s, s+k) — the same rows Skip(s) then
			// Limit(k) yields — so the bound survives with the same semantics.
			// A write subtree needs the Eager barrier for the same reason
			// [ir.Limit] does: every write below must run before the truncation.
			if ir.ContainsWrite(p.Child) {
				degMB, degEst := resultByteBudget(bopts)
				return exec.NewLimit(exec.NewEager(child, 0).WithByteBudget(degMB, degEst), int64(n))
			}
			return exec.NewLimit(child, int64(n))
		}
		topOp, terr := exec.NewTop(child, keys, n, 0)
		if terr != nil {
			return nil, terr
		}
		// Both memory dimensions are wired, exactly as for Sort. n is s+k and
		// both may be parameters, so an unbounded Top would turn a hostile $skip
		// into an out-of-memory kill instead of a typed error (#2509).
		topMB, topEst := resultByteBudget(bopts)
		return topOp.WithByteBudget(topMB, topEst), nil

	case *ir.Eager:
		child, err := buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		eagerMB, eagerEst := resultByteBudget(bopts)
		return exec.NewEager(child, 0).WithByteBudget(eagerMB, eagerEst), nil

	case *ir.Limit:
		child, err := buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		limitN := p.Count
		if p.CountExpr != nil {
			n, rerr := resolveCountExpr(p.CountExpr, params, reg, "LIMIT")
			if rerr != nil {
				return nil, rerr
			}
			limitN = n
		}
		// LIMIT over a write subtree: drain the child via an Eager
		// barrier so the write operators below run to completion
		// before LIMIT short-circuits the output stream. openCypher
		// 9 §3.6.2 requires the write side effects to occur
		// regardless of how many rows the projection finally returns
		// — `UNWIND $list AS x CREATE (...) RETURN ... LIMIT 2` must
		// still create one node/relationship per UNWIND element even
		// though only 2 rows make it past LIMIT. The Eager wrapper
		// materialises every input row (firing every write) before
		// LIMIT begins consuming. Closes Create6 [10] and similar
		// SKIP/LIMIT-truncated CREATE scenarios.
		if ir.ContainsWrite(p.Child) {
			limitEagerMB, limitEagerEst := resultByteBudget(bopts)
			return exec.NewLimit(exec.NewEager(child, 0).WithByteBudget(limitEagerMB, limitEagerEst), limitN)
		}
		lim, lerr := exec.NewLimit(child, limitN)
		if lerr != nil {
			return nil, lerr
		}
		// Keep the chunk chain unbroken through the LIMIT when the child is a
		// ChunkProducer (#2186): plain Limit is not one, so a LIMIT at the plan root
		// forced the whole columnar suffix below it into row mode — measured at 4.3x
		// the time and 2414x the allocations for a semantically inert LIMIT. The
		// columnar form only clamps the child's FillChunk row budget; its Next path is
		// the SAME promoted Limit.Next, over the same counter, so a row-at-a-time
		// parent sees byte-identical behaviour.
		if colLim, wrapped := exec.NewColumnarLimit(lim); wrapped {
			return colLim, nil
		}
		return lim, nil

	case *ir.Skip:
		child, err := buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		skipN := p.Count
		if p.CountExpr != nil {
			n, rerr := resolveCountExpr(p.CountExpr, params, reg, "SKIP")
			if rerr != nil {
				return nil, rerr
			}
			skipN = n
		}
		return exec.NewSkip(child, skipN)

	case *ir.Unwind:
		child, err := buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		// Use schemaWidth (max column index + 1) rather than len(schema) to
		// determine the element column index.  buildIRProjection registers
		// secondary expression-string keys that share an existing column index
		// (e.g. schema["[1,2,3]"] == schema["lst"] == 0), which inflates
		// len(schema) without widening the actual row.
		schema[p.ElementVar] = schemaWidth(schema)
		// Tag the UNWIND element as a scalar column so buildIRProjection's
		// Variable fast path does NOT upgrade an IntegerValue element into
		// a NodeValue when the integer numerically equals a real NodeID.
		// Without this, `UNWIND range(0, 20) AS i` would project i=14 as
		// node#14 whenever a node with internal id 14 happened to exist —
		// breaking downstream `list[i]` (Match4 [4] setup query).
		//
		// The one exception is a collected list that carries node ids (rmp
		// #3335, collect_id_carry.go): its elements are the ids of plain nodes,
		// so the element column is a node column, read as a MATCH-bound node is.
		if bopts.unwindsIDList(p) && p.ElementVar != "" {
			delete(bopts.scalarCols, p.ElementVar)
			delete(bopts.projAliasScalarCols, p.ElementVar)
			delete(bopts.aggKeyScalarCols, p.ElementVar)
		} else if bopts != nil && p.ElementVar != "" {
			if bopts.scalarCols == nil {
				bopts.scalarCols = make(map[string]struct{})
			}
			bopts.scalarCols[p.ElementVar] = struct{}{}
		}
		return buildUnwindOperator(p, child, schema, walker, params, reg, bopts)

	case *ir.Distinct:
		child, err := buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		distinctMB, distinctEst := resultByteBudget(bopts)
		return exec.NewDistinct(child, 0).WithByteBudget(distinctMB, distinctEst), nil

	case *ir.OptionalExpand:
		child, err := buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}

		fromCol := 0
		if col, ok := schema[p.FromVar]; ok {
			fromCol = col
		}

		// Same output layout as Expand: inputRow... || srcID || edgeID || dstID.
		// Always advance the schema by 3 (including anonymous slots) so that
		// schemaWidth(schema) tracks the actual row width — see the Expand case
		// for rationale.
		schemaBase := schemaWidth(schema)
		schema[p.FromVar+"__opt_dup"] = schemaBase
		relKey := p.RelVar
		if relKey == "" {
			relKey = fmt.Sprintf("__anon_opt_rel_%d", schemaBase+1)
		}
		schema[relKey] = schemaBase + 1
		toKey := p.ToVar
		if toKey == "" {
			toKey = fmt.Sprintf("__anon_opt_to_%d", schemaBase+2)
		}
		schema[toKey] = schemaBase + 2

		// Mirror the Expand triplet bookkeeping so a *ir.NamedPath wrapper can
		// reconstruct a PathValue across OPTIONAL hops as well. The PathValue
		// closure tolerates NULL slots (returns Null when any expected column
		// is missing).
		if bopts != nil {
			step := pathChainStep{
				srcCol:  schemaBase,
				edgeCol: schemaBase + 1,
				dstCol:  schemaBase + 2,
			}
			if len(p.RelTypes) > 0 {
				step.edgeType = p.RelTypes[0]
			}
			bopts.expandTripletSeq = append(bopts.expandTripletSeq, step)
		}

		var g *lpg.ReadView[string, float64]
		if lw, ok := walker.(*lpgNodeWalker); ok {
			g = lw.g
		}
		if g == nil {
			return child, nil
		}

		dir := irDirToExec(p.Direction)

		// The paged engine expands through a relationship-traversal cursor per
		// source node, NULL-extending a row with no match (task 3453).
		ps := pagedOf(g)
		return exec.NewPagedExpand(child, ps, exec.PagedExpandConfig{
			Types:     p.RelTypes,
			InputCol:  fromCol,
			Direction: dir,
			Optional:  true,
		}), nil
	case *ir.ShortestPath:
		return buildShortestPath(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)

	case *ir.VarLengthExpand:
		child, err := buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}

		fromCol := 0
		if col, ok := schema[p.FromVar]; ok {
			fromCol = col
		}

		// VarLengthExpand emits: inputRow... || pathList || dstNodeID.
		// pathList is a flat alternating ListValue
		// [srcID, fwdPos0, dst0, dir0, ...] (stride [exec.VLEHopStride]).
		// Always advance schema by 2 — the two emitted COLUMNS (pathList and
		// dstNodeID), independent of the per-hop list stride; anonymous slots
		// receive synthetic keys so schemaWidth(schema) matches the row width.
		schemaBaseVLE := schemaWidth(schema)
		relKey := p.RelVar
		if relKey == "" {
			relKey = fmt.Sprintf("__anon_vlrel_%d", schemaBaseVLE)
		}
		schema[relKey] = schemaBaseVLE
		toKey := p.ToVar
		if toKey == "" {
			toKey = fmt.Sprintf("__anon_vlto_%d", schemaBaseVLE+1)
		}
		schema[toKey] = schemaBaseVLE + 1

		// Record path variable metadata for buildIRProjection. For a
		// chained-VLE pattern (multiple VLEs sharing the same PathVar)
		// each VLE registers a segment in plan-build order; the
		// projection iterates segments to stitch the full path. The
		// single-VLE case is unchanged: segments has length 1 and the
		// legacy listCol/edgeType fields mirror the first segment.
		if p.PathVar != "" && bopts != nil {
			if bopts.pathVarMeta == nil {
				bopts.pathVarMeta = make(map[string]pathVarInfo)
			}
			seg := pathVarSegment{listCol: schemaBaseVLE}
			if len(p.RelTypes) > 0 {
				seg.edgeType = p.RelTypes[0]
				seg.acceptedTypes = append([]string(nil), p.RelTypes...)
			}
			info, exists := bopts.pathVarMeta[p.PathVar]
			if !exists {
				info = pathVarInfo{listCol: seg.listCol, edgeType: seg.edgeType}
			}
			info.segments = append(info.segments, seg)
			bopts.pathVarMeta[p.PathVar] = info
			// Also register in schema so variable is accessible.
			if !exists {
				schema[p.PathVar] = schemaBaseVLE
			}
		}
		// Record the VLE relationship variable so the projection renders it
		// as a list of RelationshipValues instead of the raw flat list.
		if p.RelVar != "" && bopts != nil {
			if bopts.vleRelMeta == nil {
				bopts.vleRelMeta = make(map[string]vleRelInfo)
			}
			info := vleRelInfo{listCol: schemaBaseVLE}
			if len(p.RelTypes) > 0 {
				info.edgeType = p.RelTypes[0]
				info.acceptedTypes = append([]string(nil), p.RelTypes...)
			}
			bopts.vleRelMeta[p.RelVar] = info
		}

		var g *lpg.ReadView[string, float64]
		if lw, ok := walker.(*lpgNodeWalker); ok {
			g = lw.g
		}
		if g == nil {
			return child, nil
		}

		dir := irDirToExec(p.Direction)
		minHops := p.MinDepth
		maxHops := p.MaxDepth
		// ir.VarLengthExpand.MaxDepth carries math.MaxInt for an unbounded
		// upper bound and a real integer otherwise (including 0 for the
		// degenerate "*0" quantifier). The exec.VarLengthExpand operator
		// honours MaxHops==0 as "no expansion beyond the source", which is
		// exactly the desired semantics for *0 / *0..0 / *N..M (N>M).

		// Resolve excluded rel-variable names to row column indices via
		// the current schema. Variables not in schema (not yet bound at
		// this point in the plan) are silently dropped — the exec op
		// reads the row column at runtime and skips non-edge values, so
		// passing a wrong col is also a soft no-op.
		var excludedCols []int
		for _, v := range p.ExcludedRelVars {
			if col, ok := schema[v]; ok {
				excludedCols = append(excludedCols, col)
			}
		}

		// The paged engine (task 3454) expands through relationship-traversal
		// cursors over the whole type set, with its state charged to the
		// statement's memory account; no CSR pair or position table is built.
		ps := pagedOf(g)
		return exec.NewPagedVarLengthExpand(child, ps, &exec.PagedVarLengthConfig{
			Types:            p.RelTypes,
			ExcludedRelCols:  excludedCols,
			InputCol:         fromCol,
			MinHops:          minHops,
			MaxHops:          maxHops,
			Direction:        dir,
			PruneToEndpoints: bopts != nil && bopts.pruneVLE[p],
		}), nil
	case *ir.NamedPath:
		// NamedPath is a pure pass-through: build the child, then register
		// the alternating-chain metadata so that buildIRProjection can
		// reconstruct an expr.PathValue for this path variable.
		//
		// Approach: each non-leading IR chain element corresponds to one
		// Expand operator emitted by the child subtree. Expand registers its
		// (srcCol, edgeCol, dstCol) triplet into bopts.expandTripletSeq in
		// build order, so we capture the slice length before recursing and
		// consume the entries appended during the child build.
		var startIdx int
		if bopts != nil {
			startIdx = len(bopts.expandTripletSeq)
		}
		child, err := buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
		if bopts == nil || p.PathName == "" {
			return child, nil
		}

		// Map IR chain to triplets. The leading element's NodeVar must be
		// resolvable in the current schema (an anonymous leading node would
		// have been registered under its synthetic key by AllNodesScan /
		// NodeByLabelScan); when the lookup fails we fall back to column 0,
		// which matches the legacy behaviour of the VLE pathway when the
		// FromVar lookup fails.
		var info pathChainInfo
		if leadingChain := p.Chain; len(leadingChain) > 0 && leadingChain[0].IsLeading {
			if col, ok := schema[leadingChain[0].NodeVar]; ok {
				info.leadingCol = col
			}
		}
		// A path bound by CREATE (`CREATE p = (a)-[:T]->(b)`, rmp #3212) has
		// no Expand triplets: every element of its chain is a variable the
		// CREATE operators wrote into the schema (the IR names anonymous
		// elements of a named CREATE path), so the steps are read from the
		// chain directly, in document order.
		if steps, ok := createPathChainSteps(p, schema); ok {
			info.steps = steps
			if bopts.pathVarChain == nil {
				bopts.pathVarChain = make(map[string]pathChainInfo)
			}
			bopts.pathVarChain[p.PathName] = info
			if _, exists := schema[p.PathName]; !exists {
				schema[p.PathName] = info.leadingCol
			}
			return child, nil
		}
		// Collect the triplets registered during the child build.
		added := bopts.expandTripletSeq[startIdx:]
		// Count non-leading IR chain elements to bound the iteration.
		nSteps := 0
		for i := range p.Chain {
			if !p.Chain[i].IsLeading {
				nSteps++
			}
		}
		if nSteps > len(added) {
			nSteps = len(added)
		}
		info.steps = make([]pathChainStep, 0, nSteps)
		chainIdx := 0
		prevCol := info.leadingCol
		for i := 0; i < nSteps && chainIdx < len(p.Chain); {
			if p.Chain[chainIdx].IsLeading {
				chainIdx++
				continue
			}
			step := added[i]
			// A step must run from the node the path has reached to the next
			// one. A write operator may register its hop in stored order — a
			// MergeRelationship over two bound endpoints of an incoming
			// pattern `(a)<-[:R]-(b)` registers (b, r, a) — which made the
			// path repeat a and drop b (rmp #3217). Orient it from the
			// previous node; the stored direction of the relationship itself
			// is resolved from the edge (pathHopStoredInverted).
			if step.srcCol != prevCol && step.dstCol == prevCol {
				step.srcCol, step.dstCol = step.dstCol, step.srcCol
			}
			prevCol = step.dstCol
			// Prefer the AST-declared rel type when present; the live-graph
			// lookup in buildIRProjection takes precedence at row time.
			if len(p.Chain[chainIdx].RelTypes) > 0 && step.edgeType == "" {
				step.edgeType = p.Chain[chainIdx].RelTypes[0]
			}
			info.steps = append(info.steps, step)
			chainIdx++
			i++
		}

		if bopts.pathVarChain == nil {
			bopts.pathVarChain = make(map[string]pathChainInfo)
		}
		bopts.pathVarChain[p.PathName] = info
		// Register the path variable in the schema so downstream operators
		// that resolve "p" via column lookup (e.g. after a projection that
		// emits PathValue into a slot) keep working. We map it to the
		// leading-node column as a stable, harmless placeholder: the
		// projection fast path keys off pathVarChain before falling back to
		// schema, and any post-projection read of "p" looks up the slot
		// allocated by buildIRProjection itself rather than this one.
		if _, exists := schema[p.PathName]; !exists {
			schema[p.PathName] = info.leadingCol
		}
		return child, nil

	case *ir.ProcedureCall:
		return buildProcedureCallOperator(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)

	default:
		// When the engine is running inside a transactional write call
		// ([Engine.RunInTx]), buildPlanWithMutatorFull installs a
		// writeFallback closure on bopts so that write IR nodes
		// encountered as children of read wrappers (Projection over
		// CreateNode, Sort over SetProperty, …) recurse through the
		// write-aware planner instead of failing here. Read-only
		// callers leave the field nil and fall through to the original
		// "unsupported IR node" error.
		if bopts != nil && bopts.writeFallback != nil {
			return bopts.writeFallback(plan)
		}
		return nil, fmt.Errorf("cypher: unsupported IR node %T", plan)
	}
}

// guardWriteTarget makes a SET or REMOVE whose target variable holds a scalar
// raise openCypher's InvalidArgumentType instead of writing to a node (rmp
// #3214).
//
// A row carries a node as the IntegerValue of its NodeID, so an integer the
// query produced — `CALL { RETURN 1 AS x } WITH * SET x.v = 1`, `UNWIND [1] AS
// x SET x.v = 1` — is indistinguishable from a node at the write operator, which
// looked NodeID 1 up instead. The planner knows which variables are scalars
// ([scalarColSnapshot]: UNWIND elements, computed projection aliases, aggregate
// outputs, and the columns a CALL subquery returns as such), so the guard is
// installed for exactly those, and costs nothing on any other SET.
//
// Per row: null passes (SET and REMOVE on null are no-ops, TCK Set1 [8],
// Remove1 [5]); a node or relationship value passes; any other value — the
// integer included — fails with InvalidArgumentType, the kind the compile-time
// check raises for a literal target and the TCK uses for a non-entity write
// target (Delete5 [x] `InvalidArgumentType`).
func guardWriteTarget(child exec.Operator, varName string, schema map[string]int, bopts *buildOpts) exec.Operator {
	return guardEntityTarget(child, varName, schema, bopts, false)
}

// guardEntityTarget is [guardWriteTarget] with the target kinds made explicit:
// allowPath admits a path value too, which DELETE and DETACH DELETE accept
// (they delete the path's relationships and nodes) and SET and REMOVE do not.
func guardEntityTarget(child exec.Operator, varName string, schema map[string]int, bopts *buildOpts, allowPath bool) exec.Operator {
	if bopts == nil {
		return child
	}
	_, scalar := bopts.scalarCols[varName]
	if !scalar {
		_, scalar = bopts.projAliasScalarCols[varName]
	}
	col, inSchema := schema[varName]
	if !scalar || !inSchema {
		return child
	}
	return exec.NewFilter(child, func(row exec.Row) (expr.Value, error) {
		if col >= len(row) || row[col] == nil {
			return expr.BoolValue(true), nil
		}
		return expr.BoolValue(true), checkEntityTarget(row[col], allowPath)
	})
}

// checkEntityTarget returns nil when v may be the target of a write — null (a
// no-op), a node or a relationship, and a path when allowPath — and an
// InvalidArgumentType error otherwise (TCK Delete5 [9] for a non-node DELETE
// target; rmp #3214, #3216).
func checkEntityTarget(v expr.Value, allowPath bool) error {
	if v == nil || expr.IsNull(v) {
		return nil
	}
	switch v.(type) {
	case expr.NodeValue, expr.RelationshipValue:
		return nil
	case expr.PathValue:
		if allowPath {
			return nil
		}
	}
	if allowPath {
		return &expr.EvalError{Msg: fmt.Sprintf(
			"InvalidArgumentType: DELETE requires a Node, Relationship or Path, got %s", v.Kind())}
	}
	return &expr.EvalError{Msg: fmt.Sprintf(
		"InvalidArgumentType: SET and REMOVE require a Node or Relationship, got %s", v.Kind())}
}

// checkedDeleteTarget wraps a DELETE / DETACH DELETE target evaluator so a
// value that is not null, a node, a relationship or a path raises
// InvalidArgumentType instead of reaching the operator, which read an integer
// as a NodeID (rmp #3216). The evaluator materialises a bound node as a
// NodeValue, so an IntegerValue here is a scalar the query computed.
func checkedDeleteTarget(eval func(exec.Row) (expr.Value, error)) func(exec.Row) (expr.Value, error) {
	return func(row exec.Row) (expr.Value, error) {
		v, err := eval(row)
		if err != nil {
			return nil, err
		}
		if cerr := checkEntityTarget(v, true); cerr != nil {
			return nil, cerr
		}
		return v, nil
	}
}

// createPathChainSteps returns the steps of a named path whose pattern was
// created by the CREATE directly beneath it, read from the chain's variables in
// document order: each step runs from the preceding node's column, through the
// relationship's column, to the next node's column. ok is false when p does not
// sit directly on a CREATE operator or when any chain variable has no column,
// so the caller falls back to the Expand-triplet mapping.
func createPathChainSteps(p *ir.NamedPath, schema map[string]int) (steps []pathChainStep, ok bool) {
	switch p.Child.(type) {
	case *ir.CreateRelationship, *ir.CreateNode:
	default:
		return nil, false
	}
	if len(p.Chain) == 0 || !p.Chain[0].IsLeading {
		return nil, false
	}
	prev, found := schema[p.Chain[0].NodeVar]
	if !found {
		return nil, false
	}
	steps = make([]pathChainStep, 0, len(p.Chain)-1)
	for _, el := range p.Chain[1:] {
		edgeCol, okRel := schema[el.RelVar]
		dstCol, okDst := schema[el.NodeVar]
		if el.RelVar == "" || el.NodeVar == "" || !okRel || !okDst {
			return nil, false
		}
		step := pathChainStep{srcCol: prev, edgeCol: edgeCol, dstCol: dstCol}
		if len(el.RelTypes) > 0 {
			step.edgeType = el.RelTypes[0]
		}
		steps = append(steps, step)
		prev = dstCol
	}
	return steps, true
}

// parallelScanProjectBuildCount counts how many times the planner has emitted
// the morsel-parallel fused scan→filter→project in place of the serial pipeline
// (#1682). It is a diagnostic seam that asserts the structural trigger actually
// fired (or, under a guard, did not). Process-global and monotonic; readers
// snapshot it before/after a query.
//
// The counter itself lives in internal/planseam so that the measurement
// harnesses under bench/ — which cannot reach an unexported identifier here, and
// for which exporting one would enlarge the module's public API — can read the
// SAME counter the in-package differential tests read. This name is retained as
// the in-package handle on it.
var parallelScanProjectBuildCount = &planseam.ParallelScanProjectBuilds

// tryBuildParallelScanProject returns a [exec.ParallelScanProject] and true when
// child is the single shape a morsel-parallel fused scan can serve while staying
// result-multiset-identical to the serial AllNodesScan → Filter → Projection
// pipeline (#1682): a scalar-only Projection over an optional Selection over a
// bare AllNodesScan, on the live LPG walker, above the parallel-scan threshold.
//
// The recognised shape is:
//
//   - child is an [*ir.Projection] whose every item is scalar — no aggregate,
//     EXISTS/COUNT subquery, pattern predicate, or comprehension (those escape or
//     reshape rows and are routed to the serial path);
//   - the projection's child is a bare [*ir.AllNodesScan], optionally wrapped in
//     a single [*ir.Selection] (the WHERE filter) — nothing else (no Expand,
//     Unwind, Apply, EagerAggregation, Sort, Top, Limit, label/index/range scan)
//     may sit between the projection and the scan;
//   - the parallel scan is enabled and the live node count exceeds the threshold
//     (delegated to [useParallelScan]).
//
// When it fires it populates schema exactly as the serial build would (by running
// the serial subtree build once on the calling goroutine to validate the shape
// and fill the schema), then returns a ParallelScanProject whose factory rebuilds
// that same subtree per worker over a per-worker walker and a per-worker buildOpts
// copy. Every declined shape leaves schema in whatever state the serial fallback
// will (re)populate, and returns (nil, false, nil). A genuine build error from the
// validating build is returned as (nil, false, err).
//
// structural shape match — one guard per rejected IR shape; no hidden branches
func tryBuildParallelScanProject(
	proj *ir.Projection,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	bopts *buildOpts,
) (exec.Operator, bool, error) {
	if bopts == nil || !bopts.parallelScanEnabled {
		return nil, false, nil
	}
	lw, ok := walker.(*lpgNodeWalker)
	if !ok || lw.morsel != nil {
		// Only the live full walker is eligible; a morsel walker means we are
		// already inside a per-worker rebuild and must never recurse.
		return nil, false, nil
	}

	// Shape: Projection(scalar) → [Selection] → AllNodesScan | NodeByLabelScan.
	if !projectionItemsAreScalar(proj.Items) {
		return nil, false, nil
	}
	var sel *ir.Selection // optional
	scanPlan := proj.Child
	if s, isSel := scanPlan.(*ir.Selection); isSel {
		sel = s
		scanPlan = s.Child
	}
	leafVar, leafLabel, isLeaf := parallelScanLeaf(scanPlan)
	if !isLeaf {
		return nil, false, nil
	}
	// An index access path pre-empts the parallel tier (rmp #3327). A hash, key-set
	// or range seek replaces the scan and is sublinear in the label population;
	// parallel execution only divides the cost of each scanned row by the worker
	// count. This is the yield the columnar recognisers tried before this one
	// already make (#2204). Without it, an equality on a unique or hash-indexed key
	// of a label above the threshold walked the whole label: MEASURED on Portal
	// BASE Q001 (`MATCH (c:Contract {contractId: $id}) RETURN …`, one row out of
	// 250 516 contracts) 16.9 ms and 144 ms of CPU, against 42 µs and 43 µs for the
	// NodeByIndexSeek plan (docs/benchmarks/portalbase-results.md § 5 P2).
	//
	// It is asked after the allocation-free threshold screens, so a graph too small
	// to parallelise never pays for it, and before the labelled arm materialises the
	// label bitmap, a clone that is pure waste when the seek fires. The probe hands
	// the seek it built to the Selection build of the same statement
	// ([seekProbeVerdict]), so the decline costs no second build; a verdict a
	// columnar recogniser already recorded for this Selection answers the question
	// without probing again. The intersection arm below never asks: it admits only
	// a bare label conjunction, which no index answers.
	seekPreempts := func() bool {
		return sel != nil && (bopts.seekPending(sel) ||
			indexSeekWouldFire(sel, walker, labelSrc, params, schema, idxMgr, bopts))
	}
	// Row source and threshold. A bare all-nodes scan walks the whole graph and is
	// gated on its live order; a labelled scan walks the label's bitmap and is gated
	// on that label's own cardinality (#2187), so a small label inside a large graph
	// stays serial.
	var srcWalker nodeWalkerIface = lw
	// Set-at-a-time multi-label conjunction (#2133) FIRST: when the optional
	// Selection is exactly the bare multi-label LabelPredicate the intersection
	// peephole recognises, and its exact gate admits, the row source becomes the
	// INTERSECTED bitmap and the Selection is dropped — the bitmap subsumes it.
	// Without this the parallel path would anchor on one label and re-check the rest
	// per row in every worker, i.e. parallelise the waste this sprint removes.
	intersected := false
	if leafLabel != "" {
		if iw, icard, iok := parallelIntersectionSource(sel, leafVar, labelSrc, bopts); iok {
			// The threshold is judged on the INTERSECTION's own cardinality: a
			// conjunction selecting a handful of rows out of two huge labels should
			// stay serial, exactly as a small label inside a large graph does (#2187).
			if !useParallelScanForRows(icard, bopts) {
				return nil, false, nil
			}
			srcWalker = iw
			sel = nil
			intersected = true
		}
	}
	if !intersected {
		// Row source and threshold. A bare all-nodes scan walks the whole graph and is
		// gated on its live order; a labelled scan walks the label's bitmap and is gated
		// on that label's own cardinality (#2187), so a small label inside a large graph
		// stays serial.
		if leafLabel != "" {
			// The min-cardinality re-anchor (#2077) decides the row source FIRST, when
			// it would fire (#2431).
			//
			// This is the argument [tryBuildColumnarFilterChain] already makes for
			// itself, applied to the operator sitting directly behind it: the re-anchor
			// replaces the scanned label with the smallest one in the conjunction, which
			// reduces the number of rows SCANNED, whereas parallel execution only
			// divides the cost of each scanned row by the worker count. A constant
			// factor must never pre-empt a cardinality reduction.
			//
			// Without this the yield in the columnar chain was INERT: it declines
			// exactly the `(n:A:B)` shapes the re-anchor exists for, and this
			// recogniser — tried immediately after it — then claimed every one of them
			// and anchored on Labels[0] anyway. MEASURED on 100 000 :Common of which
			// 1 000 are also :Rare, `MATCH (n:Common:Rare) RETURN n.k`: 4.611 ms here
			// against 0.186 ms for the serial re-anchored plan, and worse than the
			// 4.280 ms legacy full-:Common scan the re-anchor was written to replace.
			// The gate flipped at exactly |Common| > 50 000 with |Rare| held at 1 000,
			// which is what proved it was judging the FIRST label rather than the
			// anchor (rmp #2431).
			//
			// Adopting the anchor rather than merely declining keeps the shapes the
			// parallel scan legitimately wins: when the smallest label is itself above
			// the threshold this still parallelises, and over FEWER rows than before.
			// The Selection is retained — unlike the intersection branch above, whose
			// bitmap subsumes it — because the min-label walker guarantees only the
			// chosen label and the residual ones must still be re-checked per row.
			if bopts.minLabelScanEnabled && sel != nil {
				if _, chosen, _, wouldReanchor := pickMinLabel(sel, labelSrc); wouldReanchor {
					leafLabel = chosen
				}
			}
			// Screen on the CHEAP count before materialising anything.
			//
			// A gate must cost less than the decision it informs — the same rule
			// [exactIntersectionCardinality] states for the multi-label sibling, and
			// for the same measured reason. newLabelWalker below obtains the label's
			// bitmap, and obtaining it CLONES the label's live set; the threshold is a
			// strict card > parallelScanThreshold (50 000 by default), so every graph
			// smaller than that paid a full clone for an answer that was always "no"
			// and then discarded it. Measured on examples/35_mvcc_mixed_workload — 3000
			// nodes, so the gate can never admit — that clone was 47.9% of ALL
			// allocation in the process, against 50 MB for the serial scans it declined
			// to parallelise: the gate cost about 130x the work it was deciding about
			// (rmp #2380).
			//
			// The screen reads an UPPER BOUND on the label cardinality and allocates
			// nothing. A bound is all this decision needs: if the cardinality CANNOT
			// exceed the threshold then the parallel path is out, whatever the exact
			// count turns out to be.
			//
			// It used to demand an EXACT count, and that made it useless in exactly
			// the workload it was written for. The exact count is unavailable whenever
			// the label bitmap would need snapshot filtering — i.e. whenever any MVCC
			// history is live — so a single concurrent writer made the screen abstain
			// on every query and fall through to materialising the bitmap below, only
			// to decline on it anyway. Measured on examples/35_mvcc_mixed_workload with
			// the ingest interval as the only variable: with writes every 100 ms the
			// clone was 4.1 GB of the run; with writes effectively off, newLabelWalker
			// vanished from the heap profile entirely (rmp #2392).
			if lc, ok := labelSrc.(labelBounder); ok {
				if n, _ := lc.ResolveLabelCountBound(leafLabel); n >= 0 &&
					!useParallelScanForRows(uint64(n), bopts) {
					parallelScanCheapDeclineCount.Add(1)
					return nil, false, nil
				}
			}
			if seekPreempts() {
				return nil, false, nil
			}
			lblWalker, card, resolved := newLabelWalker(leafLabel, labelSrc)
			if !resolved {
				return nil, false, nil
			}
			// Re-checked on the materialised bitmap's own cardinality, which stays the
			// authoritative one: the screen above can abstain, and it samples suspect
			// nodes at a different instant, so it decides only the clear-cut "far below
			// the threshold" case. Both answers select an execution strategy, never a
			// result — the parallel and serial plans emit identical rows.
			if !useParallelScanForRows(card, bopts) {
				return nil, false, nil
			}
			srcWalker = lblWalker
		} else if !useParallelScan(walker, bopts) || seekPreempts() {
			return nil, false, nil
		}
	}

	// The SELECTION's predicate must pass the same scalar screen as the projection
	// items (rmp #2257). It is screened here, on the FINAL sel, rather than where
	// sel was bound: the intersection peephole above may have set it to nil, in
	// which case the bitmap subsumes it and no worker evaluates a predicate at all.
	//
	// Omitting this screen was a process-fatal defect, not a semantic nicety.
	// exprHasNonScalar rejects exactly the expression kinds that need the shared
	// SubqueryEvaluator and pattern evaluator — CountSubquery, ExistsSubquery,
	// PatternComprehension, ListComprehension, ReduceExpr — and forWorker copies
	// both of those BY POINTER. So a `WHERE COUNT { … }` reached N worker
	// goroutines through one evaluator whose own godoc declares it not safe for
	// concurrent use, and they raced on its memo maps. Measured on a default
	// engine over 60 000 nodes: 185 races under -race, and 5 of 5 production runs
	// (no race detector) died with `fatal error: concurrent map writes` or a nil
	// dereference. `concurrent map writes` is a runtime throw that recover cannot
	// catch, so the whole host process went down.
	//
	// Declining is the correct remedy rather than building per-worker evaluators:
	// the query stays correct and merely runs on the serial path, which is what it
	// did before the fused shape existed.
	if sel != nil && exprHasNonScalar(sel.PredicateExpr) {
		return nil, false, nil
	}

	// Per-worker subplan factory. Each call rebuilds the SAME subtree over a
	// per-worker walker restricted to the morsel and a per-worker buildOpts copy
	// whose lazily-written fields are zeroed (so two workers never race writing
	// bopts.nodeResolver et al). The morsel walker (morsel != nil) short-circuits
	// this recognizer, so the rebuild is always the SERIAL subtree — no recursion.
	// The build runs on the worker goroutine but writes only its own per-worker
	// schema map and per-worker buildOpts copy; all shared inputs (params, reg, the
	// read-only analysis/meta maps on bopts) are read-only after the
	// single-threaded probe below.
	g := lw.g
	captSel := sel
	scanVar := leafVar
	// The per-worker subtree scans its MORSEL, which for a labelled leaf already
	// contains only that label's members — so the sub-plan is an AllNodesScan over the
	// morsel in both cases, and re-checking the label per worker would be redundant
	// work over an already-filtered set (#2187).
	buildSubtreeOver := func(wWalker *lpgNodeWalker, sc map[string]int, bo *buildOpts) (exec.Operator, error) {
		var subChild ir.LogicalPlan = ir.NewAllNodesScan(scanVar)
		if captSel != nil {
			subChild = &ir.Selection{Predicate: captSel.Predicate, PredicateExpr: captSel.PredicateExpr, Child: subChild}
		}
		subProj := &ir.Projection{Items: proj.Items, Child: subChild}
		return buildOperator(subProj, wWalker, labelSrc, reg, params, sc, idxMgr, procReg, nil, bo)
	}

	// Validate-and-populate: build the serial subtree once on the calling
	// goroutine over an EMPTY morsel walker (zero rows, but schema is populated at
	// build time regardless of data). This fills the caller's schema with the
	// projection's output layout exactly as the serial path would, and surfaces any
	// genuine build error before workers launch. The probe is discarded (Closed);
	// the executed trees are built per-worker by the factory.
	probe, err := buildSubtreeOver(&lpgNodeWalker{g: g, morsel: []graph.NodeID{}}, schema, bopts.forWorker())
	if err != nil {
		return nil, false, err
	}
	_ = probe.Close()

	// One sub-plan per WORKER (rmp #2209): the factory builds the subtree over a
	// walker it keeps, and the returned morselSubplan re-points that walker at each
	// further morsel the worker drives, so the subtree is built once per worker
	// rather than once per morsel.
	factory := func(morsel []graph.NodeID) (exec.Operator, error) {
		wWalker := &lpgNodeWalker{g: g, morsel: morsel}
		op, err := buildSubtreeOver(wWalker, make(map[string]int), bopts.forWorker())
		if err != nil {
			return nil, err
		}
		return &morselSubplan{Operator: op, w: wWalker, oneRowPerNode: captSel == nil}, nil
	}

	parallelScanProjectBuildCount.Add(1)
	// Thread the engine's result-memory budget (and its own row-size estimate)
	// into the leaf so its workers stop accumulating once the fleet-wide total
	// exceeds the cap, bounding peak memory on the parallel path; the drain layer
	// then produces the canonical ErrResultRowsExceeded / ErrResultBytesExceeded
	// from the bounded prefix, exactly as on the serial path (#1830).
	src := withLeafColumns(withSerialPlan(srcWalker, proj, walker, labelSrc, reg, params, idxMgr, procReg, bopts), probe)
	op := exec.NewParallelScanProject(src, factory, 0, bopts.parallelGov).
		WithResultBudget(bopts.maxResultRows, bopts.maxResultBytes, func(r exec.Row) int64 { return estimateRowSize(r) })
	if bopts.streamed {
		// A streamed read must not hold its result whole: the workers hand rows
		// over through a bounded, in-order window of morsels (rmp #3228).
		op = op.WithStreamWindow()
	}
	// The leaf emits exactly the rows of the Selection it fuses: the Projection is
	// scalar-only and carries no DISTINCT, SKIP or LIMIT, so it maps rows one to one.
	// Claiming the leaf for that Selection — before the funnel claims it for the
	// Projection, which carries no estimate — is what lets EXPLAIN and PROFILE show
	// the planner's figure and lets PROFILE score its q-error, as the columnar chain
	// does for its ColumnarFilter (rmp #2788; rmp #3526, user decision D622). With no
	// Selection left (none written, or subsumed by the intersected bitmap) there is
	// no fused filter and the Projection's empty claim stands.
	if sel != nil {
		claimFused(bopts, sel, op, walker, params)
	}
	return op, true, nil
}

// projectionItemsAreScalar reports whether every projection item is a per-row
// scalar expression safe to evaluate inside a parallel worker and to materialise
// into an escaping result row (#1682). It rejects items that aggregate, dedup, or
// carry an evaluator that could retain the per-row evaluation context across the
// goroutine boundary: aggregates, EXISTS/COUNT subqueries, pattern predicates,
// and list/pattern comprehensions. A nil item AST (string-only legacy item)
// disqualifies the whole projection conservatively. Aggregates are already lifted
// to EagerAggregation IR by the translator, so a Projection directly over a scan
// cannot carry a top-level aggregate; the aggregate check is belt-and-braces.
func projectionItemsAreScalar(items []ir.ProjectionItem) bool {
	for i := range items {
		if items[i].Expr == nil {
			return false
		}
		if exprHasNonScalar(items[i].Expr) {
			return false
		}
	}
	return true
}

// exprHasNonScalar reports whether e contains any construct that disqualifies a
// projection item from the morsel-parallel fused scan: an aggregate function
// call, a non-deterministic / clock-dependent function
// ([ir.IsNonDeterministicCall]),
// an EXISTS/COUNT subquery, a pattern comprehension, a list comprehension, or a
// reduce (the latter two evaluate per element but are excluded conservatively so
// the fused set stays the simple per-row pure-scalar shapes signed off).
//
// A zero-argument call to a temporal constructor is the clock form (rejected); the
// argument-bearing form is pure (accepted), so the deny-set membership is gated on
// len(Args) == 0 for the temporal names while rand/randomUUID reject unconditionally.
func exprHasNonScalar(e ast.Expression) bool { // per-AST-node dispatch; no hidden branches
	switch n := e.(type) {
	case nil:
		return false
	case *ast.ExistsSubquery, *ast.CountSubquery, *ast.CollectSubquery, *ast.PatternComprehension,
		*ast.ListComprehension, *ast.ReduceExpr:
		return true
	case *ast.FunctionInvocation:
		if ir.IsAggregateFunc(n.Name) || n.CountStar {
			return true
		}
		if ir.IsNonDeterministicCall(n) {
			return true
		}
		for _, a := range n.Args {
			if exprHasNonScalar(a) {
				return true
			}
		}
	case *ast.BinaryOp:
		return exprHasNonScalar(n.Left) || exprHasNonScalar(n.Right)
	case *ast.UnaryOp:
		return exprHasNonScalar(n.Operand)
	case *ast.Property:
		return exprHasNonScalar(n.Receiver)
	case *ast.SubscriptExpr:
		return exprHasNonScalar(n.Expr) || exprHasNonScalar(n.Index)
	case *ast.SliceExpr:
		return exprHasNonScalar(n.Expr) || exprHasNonScalar(n.From) || exprHasNonScalar(n.To)
	case *ast.ListLiteral:
		for _, el := range n.Elements {
			if exprHasNonScalar(el) {
				return true
			}
		}
	case *ast.MapLiteral:
		for _, v := range n.Values {
			if exprHasNonScalar(v) {
				return true
			}
		}
	case *ast.CaseExpression:
		if exprHasNonScalar(n.Subject) || exprHasNonScalar(n.ElseExpr) {
			return true
		}
		for _, alt := range n.Alternatives {
			if exprHasNonScalar(alt.Condition) || exprHasNonScalar(alt.Consequent) {
				return true
			}
		}
	}
	return false
}

// forWorker returns a value copy of bopts that is fully independent of every
// other worker's copy for the morsel-parallel fused scan→filter→project subtree
// (#1682), so two workers building (and then running) their own copy of the
// subtree never race on a shared field or map. It resets two classes of field:
//
//   - LAZILY-WRITTEN-AT-EVAL fields. nodeResolver is assigned by lazyResolver on
//     first use WITHOUT synchronisation and is reachable from both the Filter
//     predicate and the Projection via expr.LazyNodeValue — the genuine eval-time
//     race on the node-only scan path. relResolver is its relationship twin
//     (assigned by lazyRelResolverFor, reachable via expr.LazyRelationshipValue)
//     and carries the identical hazard, so it is reset for the identical reason:
//     edgeVarMeta below is nil'd so a worker rebuilds its own, which means a
//     future widening of the fused shape to a relationship pattern would reach
//     lazyRelResolverFor on the worker goroutine.
//
//   - BUILD-WRITTEN maps. The per-worker subtree rebuild runs buildOperator /
//     buildIRProjection on the worker goroutine, and those WRITE bopts maps
//     (projAliasScalarCols, scalarCols, and the Expand/path meta maps). Resetting
//     them to nil makes each worker allocate and populate its OWN maps, so a
//     concurrent write from another worker cannot alias the same map. The reset is
//     sound for the fused shape because the subtree is self-contained: every map
//     entry the build needs is (re)written from the subtree's own IR, never read
//     from a pre-existing entry.
//
//   - SHARED INSTRUMENTATION. profiler is an *exec.Profiler, so a value copy hands
//     every worker the SAME instance and the worker build MUTATES it. Clearing it
//     is what makes exec.Profiler's documented "the parallel tier is measured as
//     one node" contract true rather than merely intended, and it costs the
//     rendered PROFILE nothing: a morsel-parallel leaf implements no
//     exec.PlanChildren, so exec.PlanTree stops at it and nothing built below it
//     was ever reachable from the output (rmp #2664).
//
// subEval and patEval are shared by the value copy — i.e. BY POINTER — and this
// is safe ONLY because the caller has screened them out of reach. Both are
// documented as not safe for concurrent use (cypher/subquery_eval.go,
// cypher/pattern_eval.go), and both memoise into plain maps at eval time, so two
// workers touching one instance is a `fatal error: concurrent map writes` — a
// runtime throw no recover can contain. The invariant that makes the sharing
// sound is that [tryBuildParallelScanProject] admits the fused shape only when
// NEITHER the projection items NOR the Selection predicate contains an
// expression that needs them (exprHasNonScalar on both). The Selection half of
// that screen was missing and the result was a process-fatal crash on a default
// engine (rmp #2257) — so if a future change widens what the fused shape accepts,
// this pointer sharing is the first thing that must be revisited.
//
// The remaining query-scope fields (queryCtx, params/reg captured by closures,
// maxCollectItems, the enablement flags) are genuinely read-only after the build.
func (b *buildOpts) forWorker() *buildOpts {
	cp := *b
	// A worker's rows are buffered before they are emitted, so a reused entity
	// cell would be overwritten under them (rmp #1825).
	cp.lazyRoot, cp.lazyEntities = nil, false
	// Lazily-written-at-eval fields.
	cp.nodeResolver = nil
	cp.relResolver = nil
	// Build-written maps: nil so each worker allocates its own (no shared-map race).
	cp.scalarCols = nil
	cp.projAliasScalarCols = nil
	cp.aggKeyScalarCols = nil
	cp.preprojectedCols = nil
	cp.edgeVarMeta = nil
	cp.pathVarMeta = nil
	cp.pathVarChain = nil
	cp.vleRelMeta = nil
	cp.expandTripletSeq = nil
	// Bind-plan log: a worker builds its subtree at execution time and must not
	// append to the shared log's backing array; it keeps a log of its own.
	cp.pendingBindPlans = nil
	// Bind-plan slab: a copied slice header would hand the worker the SAME unused
	// slots the parent build still carves from. A worker allocates its plans one
	// by one (rmp #3345).
	cp.bindPlanSlab, cp.bindPlanHint, cp.bindPlansMade = nil, 0, 0
	// SHARED INSTRUMENTATION. The profiler is a POINTER, so a value copy hands
	// every worker the same *exec.Profiler and each one mutates it while building
	// its sub-plan — the data race at cypher/exec/profile.go:93 (rmp #2664).
	// Clearing it is not merely the cheapest way to close that race, it is the
	// contract: a morsel-parallel leaf implements no PlanChildren, so exec.PlanTree
	// stops at it and NOTHING built below it is ever rendered. Instrumenting a
	// worker sub-plan therefore bought a wrapper allocation per morsel per operator
	// and two time.Now calls per row that no reader could ever see. The parallel
	// tier is measured as one node, which is what exec.Profiler documents.
	cp.profiler = nil
	// SHARED MAP, and the more dangerous of the two: a concurrent map write is a
	// runtime THROW, not a detector report. estimates is written by buildOperator on
	// whichever goroutine builds, and the per-morsel subtree is built on a worker, so
	// a shared copy would have N workers writing one map. Clearing it costs the
	// rendered plan nothing for the same reason clearing the profiler does — a
	// morsel-parallel leaf implements no exec.PlanChildren, so nothing built below it
	// is ever reachable from the output (rmp #2765).
	cp.estimates = nil
	// A probe-built seek belongs to the statement's own Selection build (rmp
	// #3096); a worker must neither adopt nor release it.
	cp.seekProbe = seekProbeVerdict{}
	return &cp
}

// forSubquery returns the buildOpts an EXISTS { … } / COUNT { … } inner plan must
// be built with (rmp #2507).
//
// # Why the inner plan needs one at all
//
// It used to be built with a nil bopts, and four things the inner predicate needs
// were therefore absent. Two were silent wrong answers and two were hard failures:
//
//   - edgeVarMeta was never populated, so an inner relationship variable stayed a
//     raw IntegerValue in the RowContext. `WHERE r.since = 2020` read a property
//     off an integer and yielded NULL, and `type(r)` failed outright with
//     "got Integer, want Relationship".
//   - subEval was nil, so a subquery NESTED inside a subquery had no evaluator.
//     EXISTS answered false and COUNT answered 0 rather than reporting anything.
//   - patEval was nil, so a pattern predicate in the inner WHERE failed the whole
//     query with "no PatternEvaluator wired".
//   - queryCtx was nil, so a nested drive would fall back to context.Background()
//     and outlive the cancellation of the query that started it.
//
// # Why the outer one cannot simply be passed through
//
// A subquery is a NEW SCOPE with its OWN row layout: its seed Row holds the
// correlation variables, and the inner build assigns columns from there. Every
// column-indexed field on this struct (edgeVarMeta, pathVarMeta, pathVarChain,
// vleRelMeta, expandTripletSeq, and the scalar-column sets) is keyed to the OUTER
// layout, so carrying it would have the inner RowContext reconstruct entities from
// the wrong slots. pendingPathPred is worse than useless: it is keyed by path
// variable NAME, so an inner shortestPath() binding a path variable the outer plan
// also named would consume the OUTER clause's pending predicate.
//
// # Why the adjacency cache IS carried
//
// csrPairCache — and, since rmp #2251, the relationship-type column stored inside
// it — was added to the allowlist by rmp #2646, and the reason it is safe is
// precisely the reason the fields below are not: IT IS NOT KEYED TO A SCOPE. Every
// field this function omits is keyed either to the OUTER ROW LAYOUT (a column
// index, or a path-variable name) or to *ir node pointers belonging to the OUTER
// plan, so carrying it would have the inner build read the wrong slot or gate on
// the wrong node. This one is keyed to [csrPairKey] — {epoch, startTS, versioned}
// — which describes GRAPH STATE. A scope has no bearing on it: the pair the inner
// Expand needs at a given epoch and start timestamp IS the pair the outer one
// needs. The type is documented safe for concurrent use, so sharing it across the
// boundary adds no new contract.
//
// It used to be TWO caches: the pair, and a separate per-relationship-type-set LRU
// holding the position-keyed filter map. rmp #2251 replaced that map with a
// type-set-independent column stored beside the pair, so there is one cache to
// carry where there were two, and one mutex on the per-outer-row path where there
// were two.
//
// What this fixes is a per-outer-row Θ(V+E) rebuild. [exec.Expand.Init] runs once
// per outer row under Apply and resolves its adjacency through the closure
// [expandAdjacencySource] returns, so with the field nil every outer row rebuilt
// the forward CSR, its reverse transpose, and the whole per-slot type resolution.
// MEASURED on a fixture with out-degree pinned at 1:
// `MATCH (a:P) RETURN a.sid, COUNT { MATCH (a)-[:R]->(:P) }` performed exactly one
// pair build and one filter build PER ROW — 250 of each at n=250, 500 at n=500 —
// which fitted a complexity exponent of 1.924 against the 1.0 every sibling shape
// fits. TestSubqueryAdjacencyRebuild_ScalesWithGraph is the structural gate.
//
// Three properties survive the change, and none of them rests on the caches being
// absent:
//
//   - FRESHNESS (#2317) is unaffected because resolution still happens at
//     EXECUTION time — this changes what the closure finds in the cache, never
//     when the closure runs — and because the cache key IS the freshness token: a
//     write bumps [lpg.Graph.TopoGeneration], the epoch component changes, and the
//     pair and its position-keyed type column miss and rebuild TOGETHER, which is
//     what keeps #2293 sound.
//   - A WRITE TRANSACTION still shares nothing (#2446). Both entry points refuse
//     independently of this allowlist: [csrPairCachedAt] and
//     [csrPairAndColumnCachedFor] each test [viewCarriesOwnWrites] before
//     consulting the cache. A statement that writes therefore keeps the per-row
//     rebuild, which is also why the freshness case above is protected by
//     EXCLUSION and not merely by the key.
//   - PLAN SHAPE is untouched. The field is read by no recogniser and no gate, and
//     every consumer of it runs after the plan exists: the adjacency closures
//     [expandAdjacencySource] and [intersectAdjacencySource] return.
//
// # What it carries, and what it deliberately does not
//
// Only the five scope-independent services above. Everything else is left at its
// zero value, which is exactly the state the inner build saw before this existed —
// so this fix cannot change the shape of any inner plan, only what its predicates
// can see. Four omissions are load-bearing rather than incidental:
//
//   - THE PARALLEL FIELDS (parallelGov, parallelScanEnabled,
//     parallelScanThreshold) stay zero, so no morsel-parallel leaf can be built
//     inside a subquery. That is a safety requirement, not a performance choice:
//     subEval and patEval are documented NOT safe for concurrent use, and this
//     child hands both to operators built beneath it. rmp #2257 is what a worker
//     goroutine reaching one of them costs — a process-fatal concurrent map write.
//   - THE PROFILER stays nil, so PROFILE output is unchanged by this fix.
//   - scalarUseMemo stays nil. It is a pointer into the SHARED plan-cache entry,
//     and the inner AST is re-derived per run, so memoising against it would grow
//     without bound across executions.
//   - THE PLAN-SHAPE GATES stay false. They key on *ir node pointers from the
//     outer plan (reorderSwap, seekHint, anchorSwap) or would substitute access
//     paths the inner plan has never been measured on.
//
// The allowlist is written out field by field on purpose. A copy-then-clear like
// [buildOpts.forWorker] fails OPEN — a future field that is row-indexed would leak
// into the inner scope silently — whereas an allowlist fails CLOSED: a future
// service field is merely absent, which is the behaviour this path already had.
func (b *buildOpts) forSubquery() *buildOpts {
	if b == nil {
		return &buildOpts{}
	}
	return &buildOpts{
		subEval:  b.subEval,
		patEval:  b.patEval,
		queryCtx: b.queryCtx,
		// The statement's memory account (rmp #3378). Scope-independent: an inner
		// scope's breakers retain memory of the same statement.
		memStmt: b.memStmt,
		// The labelled-count differential-test seam (rmp #2654). Carried because a
		// control arm that stops being a control inside a subquery is not a control:
		// the field's whole purpose is to hold for the WHOLE build, and it is
		// scope-independent in exactly the way this allowlist admits — it names an
		// optimisation, not a row, a pointer or a plan node.
		labelCountPushdownDisabled: b.labelCountPushdownDisabled,
		// The pinned-snapshot fact (rmp #2732). Scope-independent: a subquery of a
		// read-only statement at a pinned snapshot reads that same snapshot, and a
		// subquery of a writing statement inherits false.
		pinnedRead: b.pinnedRead,
		// The lazy node list differential-test seam (rmp #3339): it holds for the
		// whole statement, for the reason labelCountPushdownDisabled does.
		lazyNodeListsDisabled: b.lazyNodeListsDisabled,
		// The bound-expression differential-test seam (rmp #3348), carried for
		// the same reason.
		boundExprDisabled: b.boundExprDisabled,
	}
}

// tryBuildParallelCountScan returns a [exec.ParallelCountScan] and true when p
// is the single shape a parallel reduce can serve while staying bit-identical to
// the serial EagerAggregation pipeline (#1672), and false otherwise (the caller
// then builds the serial pipeline). The recognised shape is:
//
//   - no grouping keys (a global aggregate);
//   - exactly one aggregate, function count, non-DISTINCT, whose argument is
//     either empty (count(*)) or the bare variable bound by the child scan
//     (count(n)) — both equal the number of scanned nodes because a bare scan
//     binds a non-null node in every row;
//   - the child is a bare [ir.AllNodesScan] (no Selection/Expand/Filter and not a
//     NodeByLabelScan between the aggregate and the scan);
//   - the parallel scan is enabled and the live node count exceeds the threshold
//     (delegated to useParallelScan).
//
// When it fires, it mutates schema to the aggregation's single-column output
// layout and tags that column scalar in bopts — mirroring the post-aggregation
// schema that buildEagerAggregation installs — so the downstream projection
// reads the count identically. Every declined shape leaves schema untouched.
func tryBuildParallelCountScan(
	p *ir.EagerAggregation,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	bopts *buildOpts,
) (exec.Operator, bool) {
	if len(p.GroupBy) != 0 || len(p.Aggregates) != 1 {
		return nil, false
	}
	agg := p.Aggregates[0]
	if agg.Function != "count" || agg.Distinct {
		return nil, false
	}
	scan, ok := p.Child.(*ir.AllNodesScan)
	if !ok {
		return nil, false
	}
	// count(*) (empty argument) or count(<scan-var>): both equal the scanned-node
	// count. count(n.prop) / count(<other-var>) / count(expr) carry their own
	// null semantics and decline.
	if agg.Argument != "" && agg.Argument != scan.NodeVar {
		return nil, false
	}
	if !useParallelScan(walker, bopts) {
		return nil, false
	}

	installCountAggSchema(schema, agg.OutputName, bopts)
	var gov *exec.ParallelGovernor
	if bopts != nil {
		gov = bopts.parallelGov
	}
	parallelCountScanBuildCount.Add(1)
	src := withSerialPlan(walker, p, walker, labelSrc, reg, params, idxMgr, procReg, bopts)
	return exec.NewParallelCountScan(src, 0, gov), true
}

// tryBuildCountRows returns a [exec.CountRows] over child and true when p is a
// group-by-less, non-DISTINCT count(*) — the one shape whose aggregate argument
// is a constant, making the pre-projection pure overhead — and false otherwise
// (the caller then builds the serial pipeline).
//
// The recognised shape is deliberately narrow:
//
//   - no grouping keys (a global aggregate);
//   - exactly one aggregate, function count, non-DISTINCT;
//   - an EMPTY argument, i.e. count(*) and not count(v).
//
// count(v) is excluded on purpose: it counts non-null BINDINGS, so its argument
// must still be evaluated per row, whereas count(*) counts rows and cannot
// depend on what they contain. Unlike the leaf pushdowns this places no
// condition on the child, which is the point — it serves count(*) over an
// Expand, a Filter, a join, or anything else.
//
// Since #2657 a count(v) whose v is bound by a pattern that cannot yield a null
// binding arrives here ALREADY SPELLED count(*), rewritten by
// [rewriteCountVarToCountStar] before any recogniser runs. That is what put the
// Selection-child and Expand-child count(v) shapes on this operator; the condition
// here is unchanged, and a count(v) the rewrite refused still declines.
//
// When it fires it mutates schema to the aggregation's single-column output
// layout through [installAggOutputSchema] — the same installer the serial
// EagerAggregation build uses, carrying the alias-shadow guard that a child
// holding Selection closures requires. A declined shape leaves schema untouched.
func tryBuildCountRows(
	p *ir.EagerAggregation,
	child exec.Operator,
	schema map[string]int,
	bopts *buildOpts,
) (exec.Operator, bool) {
	if len(p.GroupBy) != 0 || len(p.Aggregates) != 1 {
		return nil, false
	}
	agg := p.Aggregates[0]
	if agg.Function != "count" || agg.Distinct || agg.Argument != "" {
		return nil, false
	}
	// Install the post-aggregation layout through the GUARDED installer, not
	// through installCountAggSchema. The leaf pushdowns can use the unguarded one
	// because nothing is built below them; CountRows sits over an ARBITRARY child,
	// whose Selection operators hold closures over bopts.scalarCols. Tagging the
	// output column scalar when its alias shadows a pre-aggregation variable — as
	// `count(*) AS n` does over a pattern that binds n — makes those Selections
	// read the bound node's column as a scalar and silently drop every row, which
	// is the alias-shadow failure installAggOutputSchema documents and guards.
	// MEASURED: `MATCH (n {name:'A'})-[:LIKES]->(m {name:'B'}) RETURN count(*) AS n`
	// returned 0 instead of 1 with the unguarded installer, while the same query
	// aliased AS c returned 1.
	installAggOutputSchema(p, copySchema(schema), schema, bopts)
	countRowsBuildCount.Add(1)
	return exec.NewCountRows(child), true
}

// countRowsBuildCount counts how many times the planner emitted [exec.CountRows]
// in place of the pre-projection + serial EagerAggregation pipeline (#2625). Like
// [parallelCountScanBuildCount] it is a process-global, monotonic diagnostic seam
// read only by the in-package tests to assert the path fired, or did not.
var countRowsBuildCount atomic.Uint64

// installCountAggSchema mutates schema to the single-column post-aggregation
// layout that buildEagerAggregation installs for a group-by-less count (#1672,
// #2004). outName is the aggregate's output column name. It clears the
// pre-aggregation bindings (the scan variable is consumed by the aggregate and is
// no longer in scope), registers outName at index 0, and tags that column scalar
// in bopts so buildIRProjection's Variable fast-path does not mis-upgrade the
// integer count into a NodeValue when it coincides with a real NodeID. It is
// shared by every count-pushdown builder so they install an identical downstream
// schema.
func installCountAggSchema(schema map[string]int, outName string, bopts *buildOpts) {
	for k := range schema {
		delete(schema, k)
	}
	schema[outName] = 0
	if bopts != nil {
		if bopts.scalarCols == nil {
			bopts.scalarCols = make(map[string]struct{})
		}
		bopts.scalarCols[outName] = struct{}{}
	}
}

// parallelAggregateScanBuildCount counts how many times the planner emitted the
// morsel-parallel aggregate scan (#2111) in place of the serial EagerAggregation
// pipeline. Like [parallelCountScanBuildCount] it is a process-global, monotonic
// diagnostic seam read only by the in-package/differential tests to assert the
// parallel aggregate path fired (or, under a guard, did not).
var parallelAggregateScanBuildCount atomic.Uint64

// allNodesCountScanBuildCount counts how many times the planner emitted the O(1)
// serial full-node count pushdown (#2113 / #2066) in place of a full scan. It is a
// process-global, monotonic diagnostic seam read only by the in-package tests.
var allNodesCountScanBuildCount atomic.Uint64

// allNodesCountParallelWalkCount counts how many times an [exec.AllNodesCountScan]
// whose counter declined built the [exec.ParallelCountScan] its fallback walk
// delegates to (rmp #3195). Like [allNodesCountScanBuildCount] it is a
// process-global, monotonic diagnostic seam read only by the in-package tests.
var allNodesCountParallelWalkCount atomic.Uint64

// tryBuildParallelAggregateScan returns a [exec.ParallelAggregateScan] and true
// when p is an aggregation whose every aggregate admits a deterministic,
// byte-identical-to-serial parallel combine — count(*), count(v), min, max — over a
// bare node scan, and false otherwise (the caller then builds the serial
// pipeline). It serves both the global (group-by-less) and GROUP BY forms; the
// pure single global count(*) / count(v) shape is served earlier by
// [tryBuildParallelCountScan], so this handles min/max, multi-aggregate, count over
// an arbitrary argument, and every grouped form. The recognised shape is:
//
//   - the parallel scan is enabled on the live whole-graph LPG walker;
//   - the child is a bare [ir.AllNodesScan] gated on the live node count
//     ([useParallelScan]), or a bare single-label [ir.NodeByLabelScan] gated on that
//     label's cardinality ([useParallelScanForRows], #2208) — no Selection/Expand
//     between the aggregate and the scan;
//   - at least one aggregate, and EVERY aggregate is a non-DISTINCT count / min /
//     max. A DISTINCT, a float sum/avg, an int sum, collect, percentile, or stdev
//     makes the whole aggregation decline — those have no byte-identical combine and
//     stay serial by construction.
//
// When it fires it builds the pre-projection items and the post-aggregation schema
// through the SAME shared helpers the serial [buildEagerAggregation] uses, so the
// per-node key/argument values and the downstream projection are byte-identical;
// the per-worker sub-plan factory builds the pre-projection — the unboxed columnar
// one wherever the serial path builds it (#2208) — once per worker over a
// per-worker walker and a per-worker buildOpts copy so two workers never race. At a
// governor budget of one worker the leaf runs the serial plan instead
// ([withSerialPlan]). Every declined shape leaves schema untouched and returns
// (nil, false, nil).
//
// Each per-worker pre-projection carries the same per-row byte ceiling both serial
// arms carry, applied PER WORKER and undivided, for a bound of
// W*(maxResultBytes + one column) in flight; see [applyWorkerAggRowBudget] (#2668).
//
// structural shape match — one guard per rejected IR shape
func tryBuildParallelAggregateScan(
	p *ir.EagerAggregation,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	bopts *buildOpts,
) (exec.Operator, bool, error) {
	if bopts == nil || !bopts.parallelScanEnabled {
		return nil, false, nil
	}
	lw, ok := walker.(*lpgNodeWalker)
	if !ok || lw.morsel != nil {
		return nil, false, nil
	}
	leafVar, leafLabel, isLeaf := parallelScanLeaf(p.Child)
	if !isLeaf {
		return nil, false, nil
	}
	if len(p.Aggregates) == 0 {
		return nil, false, nil
	}

	// Every aggregate must have an admitted, byte-identical parallel combine.
	reducers := make([]exec.AggReducerKind, len(p.Aggregates))
	for i, agg := range p.Aggregates {
		if agg.Distinct {
			return nil, false, nil
		}
		switch strings.ToLower(agg.Function) {
		case "count":
			if agg.Argument == "" {
				reducers[i] = exec.ReduceCountStar
			} else {
				reducers[i] = exec.ReduceCount
			}
		case "min":
			reducers[i] = exec.ReduceMin
		case "max":
			reducers[i] = exec.ReduceMax
		default:
			return nil, false, nil // sum/avg/collect/percentile/stdev stay serial
		}
	}

	// The row source, resolved only now that the aggregate shape is admitted: a
	// labelled leaf's bitmap is CLONED when it is obtained, so a shape that declines
	// on its aggregates must not pay for it (the gate-cost rule of rmp #2380).
	//
	// A LABELLED leaf walks that label's bitmap and is gated on the label's own
	// cardinality, exactly as in [tryBuildParallelScanProject] (#2187): a small label
	// inside a large graph stays serial. #2187 declined it here because the workers'
	// boxed row-at-a-time pre-projection made this path 1.6x SLOWER than the serial
	// columnar aggregate; #2208 gave the workers the same unboxed columnar
	// pre-projection and re-measured, and the labelled leaf now wins (see
	// docs/benchmarks/parallel-label-scan-2026-07-26.md §3).
	var srcWalker nodeWalkerIface = lw
	if leafLabel != "" {
		// Screen on the CHEAP upper bound before materialising the bitmap, for the
		// reason [tryBuildParallelScanProject] gives (rmp #2380, #2392).
		if lc, ok := labelSrc.(labelBounder); ok {
			if n, _ := lc.ResolveLabelCountBound(leafLabel); n >= 0 &&
				!useParallelScanForRows(uint64(n), bopts) {
				parallelScanCheapDeclineCount.Add(1)
				return nil, false, nil
			}
		}
		lblWalker, card, resolved := newLabelWalker(leafLabel, labelSrc)
		if !resolved || !useParallelScanForRows(card, bopts) {
			return nil, false, nil
		}
		srcWalker = lblWalker
	} else if !useParallelScan(walker, bopts) {
		return nil, false, nil
	}

	// The PRE-aggregation schema for a bare full-node scan: the child AllNodesScan
	// binds its NodeVar at column 0 (schema[NodeVar] = schemaWidth(∅) = 0). This
	// recognizer runs BEFORE the child is built, so the caller's schema is not yet
	// populated — reconstruct the snapshot the per-worker pre-projection evals need
	// to resolve the scan variable, exactly what the serial child build installs.
	schemaSnap := map[string]int{leafVar: 0}
	g := lw.g
	nKeys := len(p.GroupBy)

	// Per-worker sub-plan factory: AllNodesScan(morsel) → pre-projection, built once
	// per WORKER over a per-worker walker that the returned sub-plan re-points at
	// each further morsel (rmp #2209), with a per-worker buildOpts copy whose
	// lazily-written fields are zeroed, so no two workers race on
	// bopts.nodeResolver or a build-written map. The items come from the SAME
	// buildAggPreProjItems the serial path uses, so each worker's per-node
	// key/argument values are byte-identical to serial.
	//
	// The pre-projection is the SAME one the serial build chooses (rmp #2208): the
	// unboxed columnar [exec.ColumnarProject] from [tryBuildColumnarAggInput] when the
	// shape qualifies — the per-worker morsel scan is a NodeIDColumnProducer, the
	// precondition its unboxed property fillers need — and the boxed row-at-a-time
	// exec.Project otherwise. The operator consumes the columnar one column-major.
	// Either carries the SAME per-row byte ceiling the serial arm of the same kind
	// carries — see [applyWorkerAggRowBudget] for the per-worker-versus-shared
	// decision and the resulting numeric bound (rmp #2668).
	// Decided once, at build time: the carrier set is the build's (rmp #3326).
	carryKeys := bopts.carriesNodeIDs(p)
	// So is the set of collect() lists that carry ids (rmp #3335): the scan
	// variable is the only binding, a plain node.
	idArgs := collectIDArgs(p, schemaSnap, bopts, true)
	factory := func(ids []graph.NodeID) (exec.Operator, error) {
		wWalker := &lpgNodeWalker{g: g, morsel: ids}
		scan := exec.NewAllNodesScan(wWalker)
		wBopts := bopts.forWorker()
		wItems, _ := buildAggPreProjItems(p, schemaSnap, g, params, reg, wBopts, false, carryKeys, idArgs)
		cp, colOK, cerr := tryBuildColumnarAggInput(p, wItems, scan, schemaSnap, g, wBopts)
		if cerr != nil {
			return nil, cerr
		}
		if colOK {
			return &morselChunkSubplan{ColumnarProject: applyColumnarAggRowBudget(cp, wBopts), w: wWalker}, nil
		}
		wProj, perr := exec.NewProject(scan, wItems)
		if perr != nil {
			return nil, perr
		}
		return &morselSubplan{Operator: applyWorkerAggRowBudget(wProj, wBopts), w: wWalker}, nil
	}

	// Validate the pre-projection builds cleanly before launching workers (surfaces
	// a genuine build error on the caller's goroutine, mirroring
	// tryBuildParallelScanProject's probe).
	if _, perr := exec.NewProject(exec.NewAllNodesScan(&lpgNodeWalker{g: g, morsel: []graph.NodeID{}}),
		func() []exec.ProjectionItem {
			items, _ := buildAggPreProjItems(p, schemaSnap, g, params, reg, bopts.forWorker(), false, carryKeys, idArgs)
			return items
		}()); perr != nil {
		return nil, false, perr
	}

	installAggOutputSchema(p, schemaSnap, schema, bopts)

	var gov *exec.ParallelGovernor
	if bopts != nil {
		gov = bopts.parallelGov
	}
	aggMB, aggEst := resultByteBudget(bopts)
	src := withSerialPlan(srcWalker, p, walker, labelSrc, reg, params, idxMgr, procReg, bopts)
	op := exec.NewParallelAggregateScan(src, factory, nKeys, reducers, 0, gov).
		WithByteBudget(aggMB, aggEst)
	parallelAggregateScanBuildCount.Add(1)
	return op, true, nil
}

// serialPlanSource is a morsel-parallel leaf's node source together with the
// builder of the serial plan that leaf replaces. Its SerialPlan method satisfies
// exec's serialPlanner: at a governor budget of one worker the leaf runs that plan
// instead of its morsel machinery, so under saturation, or on a single core, it
// costs exactly what the serial pipeline costs (rmp #2209, #2125). Every
// nodeWalker method the leaves use is forwarded.
type serialPlanSource struct {
	nodeWalkerIface
	serial func() (exec.Operator, error)
	// probe is the leaf's validating sub-plan build when the leaf is a
	// ParallelScanProject, nil otherwise; see [withLeafColumns].
	probe exec.Operator
}

// LeafColumnsAre reports whether the leaf emits exactly cols, in order; see
// [withLeafColumns]. Without a probe it reports false.
func (s *serialPlanSource) LeafColumnsAre(cols []string) bool {
	return s.probe != nil && exec.EmitsExactly(s.probe, cols)
}

// SerialPlan builds the serial plan the leaf replaces.
func (s *serialPlanSource) SerialPlan() (exec.Operator, error) { return s.serial() }

// LiveOrderHint forwards the wrapped source's collection-size hint, 0 when it has
// none.
func (s *serialPlanSource) LiveOrderHint() int {
	if h, ok := s.nodeWalkerIface.(interface{ LiveOrderHint() int }); ok {
		return h.LiveOrderHint()
	}
	return 0
}

// withSerialPlan wraps src, the row source of a morsel-parallel leaf built for
// node, so the leaf can run node's serial plan at a budget of one worker. The
// serial plan is built on demand, at the leaf's Init, exactly as an engine with
// the parallel scan disabled would build node: same walker, same label source,
// same indexes, over a buildOpts copy that keeps no build-written state of the
// statement's and refuses every parallel leaf, so the build cannot recurse. It
// therefore emits node's rows in node's column layout, which is the leaf's.
//
// Under PROFILE the source is returned unwrapped: the parallel leaf is rendered
// as one node whose storage accesses it counts itself (rmp #2762), and a serial
// plan run inside it would read storage that figure does not count.
func withSerialPlan(
	src nodeWalkerIface,
	node ir.LogicalPlan,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	bopts *buildOpts,
) nodeWalkerIface {
	if bopts == nil || bopts.profiler != nil {
		return src
	}
	return &serialPlanSource{nodeWalkerIface: src, serial: func() (exec.Operator, error) {
		sb := bopts.forWorker()
		sb.parallelScanEnabled = false
		return buildOperator(node, walker, labelSrc, reg, params, make(map[string]int), idxMgr, procReg, nil, sb)
	}}
}

// leafColumnsSource is a ParallelScanProject's node source, under PROFILE, together
// with the leaf's validating sub-plan build; see [withLeafColumns].
type leafColumnsSource struct {
	nodeWalkerIface
	probe exec.Operator
}

// LeafColumnsAre reports whether the leaf emits exactly cols, in order.
func (s *leafColumnsSource) LeafColumnsAre(cols []string) bool {
	return exec.EmitsExactly(s.probe, cols)
}

// LiveOrderHint forwards the wrapped source's collection-size hint, 0 when it has
// none.
func (s *leafColumnsSource) LiveOrderHint() int {
	if h, ok := s.nodeWalkerIface.(interface{ LiveOrderHint() int }); ok {
		return h.LiveOrderHint()
	}
	return 0
}

// withLeafColumns lets a ParallelScanProject over src declare its output columns
// (rmp #3194). The leaf emits exactly the rows of the projection it replaces, in
// that projection's column layout, and probe is that projection built once at plan
// time; so the leaf emits cols exactly when probe does. Declaring them lets the
// final column passthrough over the leaf be elided as it is over the serial
// projection: without it a query whose RETURN is the leaf's own projection paid a
// second, identity Project per row — measured at about 4% more instructions than
// the serial pipeline at GOMAXPROCS=1.
//
// src is either the [serialPlanSource] that [withSerialPlan] returned, which
// takes the probe, or, under PROFILE, the bare walker, which is wrapped. Both
// declare the same columns, so EXPLAIN and PROFILE render the same plan.
func withLeafColumns(src nodeWalkerIface, probe exec.Operator) nodeWalkerIface {
	if s, ok := src.(*serialPlanSource); ok {
		s.probe = probe
		return s
	}
	return &leafColumnsSource{nodeWalkerIface: src, probe: probe}
}

// morselSubplan is a morsel-parallel worker's sub-plan together with the walker its
// scan leaf reads (rmp #2209). RebindMorsel re-points that walker, so the morsel
// leaves (ParallelScanProject, ParallelAggregateScan) build the sub-plan once per
// worker and only re-initialise it per morsel. The tree is owned by one worker
// goroutine; it is not safe for concurrent use.
//
// oneRowPerNode records that the tree is an unfiltered 1:1 projection of its scan,
// so it emits exactly one row per live morsel node; the parallel scan-project
// leaf's inline path reports a row-count hint only then, as the serial pipeline
// does.
type morselSubplan struct {
	exec.Operator
	w             *lpgNodeWalker
	oneRowPerNode bool
}

// EmitsOneRowPerNode reports whether the sub-plan emits exactly one row per live
// node of its morsel.
func (s *morselSubplan) EmitsOneRowPerNode() bool { return s.oneRowPerNode }

// RebindMorsel makes the sub-plan's next Init scan ids. ids is never nil — a nil
// morsel would mean "walk the whole graph" to lpgNodeWalker — because the morsel
// splitter emits only non-empty slices.
func (s *morselSubplan) RebindMorsel(ids []graph.NodeID) { s.w.morsel = ids }

// morselChunkSubplan is [morselSubplan] for a columnar pre-projection: embedding
// the *exec.ColumnarProject keeps it an exec.ChunkProducer, so the parallel
// aggregate scan consumes it column-major (rmp #2208).
type morselChunkSubplan struct {
	*exec.ColumnarProject
	w *lpgNodeWalker
}

// RebindMorsel makes the sub-plan's next Init scan ids; see
// [morselSubplan.RebindMorsel].
func (s *morselChunkSubplan) RebindMorsel(ids []graph.NodeID) { s.w.morsel = ids }

// tryBuildAllNodesCountScan returns a [exec.AllNodesCountScan] and true when p is a
// group-by-less count(*) / count(<scan-var>) over a bare full-node scan on the live
// whole-graph LPG walker, and false otherwise. It is the full-node-scan counterpart
// of [tryBuildLabelCountScan] (#2113 / #2066): it reads the maintained live-node
// count in O(1) instead of walking every node. Unlike [tryBuildParallelCountScan]
// it is NOT gated on the parallel threshold, and it is tried BEFORE that reduce
// (rmp #3192): it serves the bare shape at every graph size, and the reduce is
// reached only when this declines for the walker. It is bit-identical to the serial
// scan because WalkNodeIDs skips tombstones, so a bare AllNodesScan emits exactly
// LiveOrder() rows.
//
// Since rmp #2654 [tryBuildLabelCountScan] is un-gated for the same reason, so the
// two counterparts are symmetric again: neither constant-time pushdown consults a
// size or a parallelism gate, and the threshold lives only on
// [tryBuildParallelCountScan] and [tryBuildParallelAggregateScan], which build
// genuinely parallel operators.
//
// When the counter declines at run time — another transaction holds an
// uncommitted create or delete — the leaf walks every live node. Above the
// parallel threshold ([useParallelScan]) that walk is delegated to the same
// [exec.ParallelCountScan] [tryBuildParallelCountScan] builds — same governor,
// same serial-plan source — built lazily, only when the walk happens (rmp #3195).
//
// When it fires it installs the same single-column post-aggregation schema as
// [tryBuildParallelCountScan] via [installCountAggSchema]. Every declined shape
// leaves schema untouched.
func tryBuildAllNodesCountScan(
	p *ir.EagerAggregation,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	bopts *buildOpts,
) (exec.Operator, bool) {
	if len(p.GroupBy) != 0 || len(p.Aggregates) != 1 {
		return nil, false
	}
	agg := p.Aggregates[0]
	if agg.Function != "count" || agg.Distinct {
		return nil, false
	}
	scan, ok := p.Child.(*ir.AllNodesScan)
	if !ok {
		return nil, false
	}
	// count(*) (empty argument) or count(<scan-var>): both equal the live-node
	// count. count(n.prop) / count(<other-var>) / count(expr) carry their own null
	// semantics and cannot be read as LiveOrder(), so they decline.
	if agg.Argument != "" && agg.Argument != scan.NodeVar {
		return nil, false
	}
	// Only the live whole-graph walker exposes an exact O(1) live count; a morsel
	// walker or a foreign source declines to the serial scan.
	lw, ok := walker.(*lpgNodeWalker)
	if !ok || lw.morsel != nil {
		return nil, false
	}

	installCountAggSchema(schema, agg.OutputName, bopts)
	allNodesCountScanBuildCount.Add(1)
	// The paged engine (task 3451) answers from the durable count store when the
	// counter is exact for the snapshot (D24) and counts through a node-cursor
	// scan, or the same morsel-parallel walk, when it declines (rmp #2688).
	ps := pagedOf(lw.g)
	pop := exec.NewPagedAllNodesCount(ps)
	if useParallelScan(walker, bopts) {
		gov := bopts.parallelGov
		pop.SetParallelWalk(func() *exec.ParallelCountScan {
			allNodesCountParallelWalkCount.Add(1)
			src := withSerialPlan(walker, p, walker, labelSrc, reg, params, idxMgr, procReg, bopts)
			return exec.NewParallelCountScan(src, 0, gov)
		})
	}
	claimCountStoreLeaf(bopts, pop)
	return pop, true
}

// labelCountScanBuildCount counts how many times the planner has emitted the
// direct label-count scan in place of the serial EagerAggregation pipeline
// (#2004). Like [parallelCountScanBuildCount] it is a process-global, monotonic
// diagnostic seam read only by the in-package differential tests to assert the
// label-count fast path fired (or, under a guard, did not).
var labelCountScanBuildCount atomic.Uint64

// tryBuildLabelCountScan returns a [exec.LabelCountScan] and true when p is a
// group-by-less count over a BARE single-label node scan whose result is provably
// the label's live-node count, and false otherwise (the caller then builds the
// serial pipeline). It is the label-scan counterpart of [tryBuildParallelCountScan]
// (#2004). The recognised shape is:
//
//   - no grouping keys (a global aggregate) and exactly one aggregate;
//   - function count, non-DISTINCT, whose argument is either empty (count(*)) or
//     the bare variable bound by the child scan (count(p)) — both equal the number
//     of rows the label scan emits, because a bare label scan binds a non-null
//     node in every row;
//   - the child is a bare [ir.NodeByLabelScan]. The IR translator emits that node
//     only for a pure single-label pattern with no inline property filter and no
//     WHERE: extra labels, property maps, and WHERE each wrap the scan in a
//     Selection, so any of them makes the child a Selection (not a bare scan) and
//     this fast path declines. A Selection between the scan and the aggregate
//     would change which rows are counted, so excluding it is required for
//     correctness;
//   - the node source is the live whole-graph LPG walker. A morsel walker means
//     the build is a per-worker rebuild inside a morsel-parallel leaf, whose share
//     of the rows is NOT the label's count; a foreign walker — the write path's
//     mutator adapter, a test stub — is not known to describe the graph labelSrc
//     reads, and a write transaction's own uncommitted changes are not in the
//     committed label index at all. Both decline to the serial pipeline, which is
//     what they did before this recogniser existed.
//
// # No size gate, and no parallelism gate
//
// This recogniser applies NEITHER a cardinality threshold NOR the
// DisableParallelScan feature flag, and that is deliberate. It used to end with
// `!useParallelScan(walker, bopts)`, which gated a maintained, constant-time read
// behind a MORSEL-PARALLELISM threshold, so a bare `MATCH (n:L) RETURN count(n)`
// on 50 000 or fewer live nodes ran the full serial pipeline. Three separate
// things were wrong with that coupling (rmp #2654):
//
//  1. It contributed nothing to correctness. Exactness is enforced one layer down
//     and unconditionally. [lpgLabelResolver.ResolveLabelCount] delegates to
//     [lpg.Graph.LabelCountExact], which is exact-or-nothing: it declines the
//     moment any label or existence history is live. [exec.LabelCountScan] then
//     falls back to the cardinality of [lpgLabelResolver.ResolveLabelBitmap] —
//     LabelBitmapAsOf under this query's pinned snapshot, the SAME snapshot-aware
//     source [exec.NodeByLabelScan] reads. Neither answer depends on how many
//     nodes the graph holds or on whether morsel parallelism is enabled, so
//     neither could be made more correct by a gate on either.
//  2. There is nothing here to parallelise. [exec.LabelCountScan] spawns no
//     worker, opens no channel and reads no row, so a threshold asking "is there
//     enough work to divide between morsels?" answers a question this operator
//     does not pose. DisableParallelScan is documented as the escape hatch for the
//     morsel-parallel path; wiring it here made that flag silently turn a labelled
//     count from O(1) into O(n) — the same defect with a different trigger.
//  3. It read the wrong cardinality. [useParallelScan] thresholds the WHOLE
//     GRAPH's live order, not the label's count. MEASURED: 100 :Rare nodes in a
//     60 000-node graph got the constant-time read while 50 000 :Item nodes in a
//     50 000-node graph got the full scan — the 500x SMALLER count was the one
//     answered in O(1). This error class already has a name in this file:
//     [useParallelScanForRows] exists because gating a labelled scan on graph
//     order "would spawn workers for a ten-node label in a million-node graph"
//     (#2187).
//
// Dropping the gate is Θ(n) → Θ(1) in time, in bytes AND in allocations. Measured
// with bench/audit352/labelcount_gate_ab_test.go: the serial arm fits
// ns = 586.6 + 26.5631·n (R² = 0.999963) and allocs = n − 185.2 (R² = 1.000000),
// while the pushdown is flat at 1 420 ns / 2 168 B / 29 allocs across a 100x range
// in n. At n = 50 000 that is 929x the time, 220x the bytes and 1 718x the
// allocations.
//
// [tryBuildAllNodesCountScan], the unlabelled counterpart, is un-gated for the
// same reason and says so in its own godoc. The asymmetry between the two — an
// un-gated serial pushdown for the bare shape, a threshold-gated one for the
// labelled shape — WAS the defect. The threshold still belongs on
// [tryBuildParallelCountScan] and [tryBuildParallelAggregateScan], which build
// genuinely parallel operators.
//
// The only remaining way to decline by configuration is
// [buildOpts.labelCountPushdownDisabled], the differential test's control-arm
// seam.
//
// Because [exec.NodeByLabelScan] emits exactly one row per NodeID in the label
// bitmap with no liveness re-filter, and the count of those rows equals the
// bitmap's cardinality, the emitted count is bit-identical to the serial
// EagerAggregation result. When it fires it installs the same post-aggregation
// schema as [tryBuildParallelCountScan] via [installCountAggSchema]; every
// declined shape leaves schema untouched.
func tryBuildLabelCountScan(
	p *ir.EagerAggregation,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	schema map[string]int,
	bopts *buildOpts,
) (exec.Operator, bool) {
	if len(p.GroupBy) != 0 || len(p.Aggregates) != 1 {
		return nil, false
	}
	agg := p.Aggregates[0]
	if agg.Function != "count" || agg.Distinct {
		return nil, false
	}
	scan, ok := p.Child.(*ir.NodeByLabelScan)
	if !ok {
		return nil, false
	}
	// count(*) (empty argument) or count(<scan-var>): both equal the number of
	// rows the bare label scan emits. count(p.prop) counts non-null p.prop,
	// count(<other-var>) / count(expr) carry their own semantics; all decline.
	if agg.Argument != "" && agg.Argument != scan.NodeVar {
		return nil, false
	}
	// Only the live whole-graph walker may be answered from the label index. This
	// is the one half of the deleted useParallelScan call that was load-bearing,
	// and it is kept as an explicit guard rather than as a side effect of a
	// threshold — exactly as the unlabelled [tryBuildAllNodesCountScan] does.
	if lw, ok := walker.(*lpgNodeWalker); !ok || lw.morsel != nil {
		return nil, false
	}
	// The differential test's serial control arm; see
	// [buildOpts.labelCountPushdownDisabled].
	if bopts != nil && bopts.labelCountPushdownDisabled {
		return nil, false
	}

	installCountAggSchema(schema, agg.OutputName, bopts)
	labelCountScanBuildCount.Add(1)
	// The paged engine (task 3451): the durable counter when exact for the
	// snapshot (D24), a token-index scan when it declines (rmp #2688).
	ps := pagedOfLabelSrc(labelSrc)
	pop := exec.NewPagedLabelCount(ps, scan.Label)
	claimCountStoreLeaf(bopts, pop)
	return pop, true
}

// buildEagerAggregation builds the physical EagerAggregation operator from the
// IR node. It wraps the child in a pre-projection so that the exec operator
// sees rows in the expected layout: [groupByKeys..., aggArgs...].
//
// Each pre-projection slot resolves its source value with the following
// priority order:
//
//  1. Parsed AST expression (when carried by the IR via GroupByExprs /
//     AggregateExpr.ArgumentExpr) — evaluated through [expr.Eval] against a
//     loaded RowContext so property accesses (n.prop), function calls, and
//     parameter references resolve correctly.
//  2. Schema lookup keyed on the textual group-by variable name or aggregate
//     argument string — preserves the legacy fast path for bare-variable
//     groupings (e.g. WITH n, count(*)).
//  3. Constant NULL — last-resort fallback so the pipeline keeps emitting
//     rows for malformed but non-fatal inputs.
//
// The Null fallback is openCypher-safe: count(NULL) does not increment,
// sum/avg/min/max ignore NULL, and collect skips NULL.
func buildEagerAggregation(
	p *ir.EagerAggregation,
	child exec.Operator,
	schema map[string]int,
	g *lpg.ReadView[string, float64],
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
) (exec.Operator, error) {
	// Snapshot the inbound schema once: every pre-projection eval needs the
	// pre-aggregation column layout, not the post-aggregation one (which we
	// overwrite below).
	schemaSnap := copySchema(schema)
	capturedG := g
	capturedParams := params
	capturedReg := reg
	capturedBopts := bopts

	// Per-group element budget for buffering aggregators (collect / percentile).
	// The Engine threads its budget decision through bopts.maxCollectItems using
	// the same encoding as EngineOptions.MaxCollectItems:
	//
	//   0  → unset; apply the finite DefaultMaxCollectItems (also the value seen
	//        by the public BuildPlanWithMutator path, so collect is never
	//        unbounded there either)
	//   <0 → the explicit opt-out; pass 0 to the factory so the cap is disabled
	//   >0 → an active budget, used verbatim
	maxCollectItems := funcs.DefaultMaxCollectItems
	if bopts != nil {
		switch {
		case bopts.maxCollectItems < 0:
			maxCollectItems = 0 // funcs convention: 0 disables the cap
		case bopts.maxCollectItems > 0:
			maxCollectItems = bopts.maxCollectItems
		}
	}

	// Aggregate factories (one per aggregate expression, in the order of
	// p.Aggregates). The DISTINCT wrap and the percentile row-dependency check are
	// serial-path concerns and live here; the parallel aggregate scan (#2111)
	// admits neither, so it needs none of this — it reuses only the pre-projection
	// items below.
	aggFactories := make([]funcs.AggregatorFactory, 0, len(p.Aggregates))
	for _, aggExpr := range p.Aggregates {
		// Two-arg aggregates (percentileCont, percentileDisc) carry the
		// percentile parameter in SecondArgExpr. Evaluate it once at
		// build time so the factory bakes the value in. Single-arg
		// aggregates pass expr.Null which is ignored downstream. The
		// openCypher TCK (Aggregation6 [5]) treats a row-dependent
		// percentile (e.g. a bare Variable that resolves only at row
		// time) as ArgumentError: NumberOutOfRange — propagate that
		// distinction by leaving secondArg as Null when the
		// build-time eval cannot bind every leaf to a constant, then
		// rely on aggregateFactory's strict numeric check below to
		// surface the typed error.
		var secondArg = expr.Null
		var secondArgIsRowDependent bool
		if aggExpr.SecondArgExpr != nil {
			if exprContainsRowDependency(aggExpr.SecondArgExpr) {
				secondArgIsRowDependent = true
			} else {
				v, evErr := expr.Eval(aggExpr.SecondArgExpr, expr.RowContext{}, params, reg)
				if evErr == nil {
					secondArg = v
				}
			}
		}
		_ = secondArgIsRowDependent
		if secondArgIsRowDependent {
			return nil, fmt.Errorf("cypher: ArgumentError.NumberOutOfRange: percentile argument of %s must be a constant in [0.0, 1.0], got a row-dependent expression", aggExpr.Function)
		}
		factory, ferr := aggregateFactory(aggExpr.Function, aggExpr.Argument, secondArg, maxCollectItems)
		if ferr != nil {
			return nil, fmt.Errorf("cypher: %w", ferr)
		}
		// DISTINCT inside aggregation: wrap each per-group instance with a
		// "seen-values" set so repeated identical inputs are skipped.
		// Dedup uses equivalence semantics ([expr.EquivalentHash] +
		// [expr.Equivalent]) — NOT comparability — so NaN ≡ NaN and nulls
		// nested inside lists/maps dedup correctly, matching the standalone
		// DISTINCT operator (openCypher CIP2016-06-14 equivalence).
		if !aggExpr.Distinct && capturedBopts != nil && capturedBopts.memStmt != nil &&
			isBufferingAggregate(strings.ToLower(aggExpr.Function)) {
			// An accounted statement charges every value a buffering aggregator
			// retains (rmp #3378). A DISTINCT one is charged by the set below,
			// which retains the same values.
			buffering := factory
			factory = func() funcs.Aggregator { return &memAggregator{Aggregator: buffering()} }
		}
		if aggExpr.Distinct {
			inner := factory
			// Resolve the byte dimension once per aggregate (it does not vary
			// per group): reuses the same query-wide byte ceiling
			// (bopts.maxResultBytes) and per-value estimator every other
			// pipeline-breaker (Sort/Distinct/Eager/EagerAggregation/HashJoin)
			// already consumes, rather than introducing a dedicated knob.
			distinctMaxBytes, _ := resultByteBudget(capturedBopts)
			factory = func() funcs.Aggregator {
				return newDistinctAggregator(inner(), 0).WithByteBudget(distinctMaxBytes, func(v expr.Value) int64 { return estimateValueSize(v) })
			}
		}
		aggFactories = append(aggFactories, factory)
	}

	// Pre-projection items (group-by keys then aggregate arguments) and the
	// group-key column indices, laid out as:
	//   positions 0..len(GroupBy)-1  → group-by key columns
	//   positions len(GroupBy)..end  → aggregate argument columns
	// Built by the shared helper so the serial EagerAggregation and the parallel
	// aggregate scan (#2111) evaluate every key and argument through the SAME
	// closures, byte-identically.
	idArgs := collectIDArgs(p, schemaSnap, capturedBopts, true)
	items, keyCols := buildAggPreProjItems(p, schemaSnap, capturedG, capturedParams, capturedReg, capturedBopts, capturedBopts != nil && capturedBopts.pinnedRead, capturedBopts.carriesNodeIDs(p), idArgs)

	// Wrap child with the pre-projection. When the grouping keys and aggregate
	// arguments are scalar-property accesses on a bound node and the child emits raw
	// NodeID columns (a scan), build a columnar pre-projection so EagerAggregation can
	// hash the grouping keys UNBOXED — boxing a key only on new-group creation (#2049)
	// — and scatter-accumulate each argument column UNBOXED (#2185). Otherwise use the
	// row-at-a-time pre-projection with its per-row byte guard, byte-identically.
	var preProj exec.Operator
	columnarPre, colOK, colErr := tryBuildColumnarAggInput(p, items, child, schemaSnap, capturedG, capturedBopts)
	if colErr != nil {
		return nil, colErr
	}
	if colOK {
		preProj = applyColumnarAggRowBudget(columnarPre, bopts)
	} else {
		rowPre, err := exec.NewProject(child, items)
		if err != nil {
			return nil, fmt.Errorf("cypher: EagerAggregation pre-projection: %w", err)
		}
		preProj = applyProjectionRowBudget(rowPre, bopts)
	}
	// The pre-projection is an intermediate: EagerAggregation consumes it, so it
	// never reaches buildOperator's wrap point. Wrapped BEFORE the aggregation is
	// constructed, so WithChunkInput below asserts against the wrapper — which
	// preserves ChunkProducer, keeping the columnar path columnar.
	preProj = profileIntermediate(bopts, preProj)

	op, err := exec.NewEagerAggregation(preProj, keyCols, aggFactories, 0)
	if err != nil {
		return nil, fmt.Errorf("cypher: NewEagerAggregation: %w", err)
	}
	aggMB, aggEst := resultByteBudget(bopts)
	op = op.WithByteBudget(aggMB, aggEst)
	if colOK {
		// Consume the columnar pre-projection column-major. On the (unreachable)
		// error — ColumnarProject is always a ChunkProducer — the operator keeps
		// consuming it row-at-a-time via Next, which is byte-identical.
		_ = op.WithChunkInput()
	}

	// When there are no group-by keys, openCypher semantics require a single
	// output row even when the input is empty — e.g.
	//
	//	MATCH (n:NeverExists) RETURN count(*)   --> 0
	//
	// EagerAggregation as a multiset operator emits zero rows in that case, so
	// wrap it in an adapter that synthesises the "empty-input → one-row of
	// neutral results" row.
	var topOp exec.Operator = op
	if len(p.GroupBy) == 0 {
		// The adapter becomes the outermost operator, so the aggregation underneath
		// it is an intermediate and needs its own measurement — without this the
		// whole grouping cost was attributed to the adapter.
		topOp = exec.NewGlobalAggregateAdapter(profileIntermediate(bopts, op), aggFactories)
	}

	// Install the post-aggregation output schema and the downstream column tags,
	// shared with the parallel aggregate scan (#2111) so the projection reads the
	// grouping keys and aggregate outputs identically on both paths.
	installAggOutputSchema(p, schemaSnap, schema, bopts)

	return topOp, nil
}

// buildAggPreProjItems builds the EagerAggregation pre-projection items — the
// group-by key columns (positions 0..len(GroupBy)-1) followed by the aggregate
// argument columns (positions len(GroupBy)..end) — and the key column indices. It
// is the single source of the per-row key/argument evaluation, shared by the
// serial [buildEagerAggregation] and the parallel aggregate scan
// ([tryBuildParallelAggregateScan], #2111) so both evaluate every value through
// the SAME closures, byte-identically. The item Eval closures capture bopts, so a
// parallel caller MUST pass a per-worker buildOpts copy (via forWorker) to each
// rebuild.
func buildAggPreProjItems(
	p *ir.EagerAggregation,
	schemaSnap map[string]int,
	g *lpg.ReadView[string, float64],
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
	reuseNodeKeys, carryNodeKeys bool,
	idArgs []bool,
) ([]exec.ProjectionItem, []int) {
	items := make([]exec.ProjectionItem, 0, len(p.GroupBy)+len(p.Aggregates))

	// Group-by key projections.
	keyCols := make([]int, len(p.GroupBy))
	for i, varName := range p.GroupBy {
		keyCols[i] = i // after pre-projection, key i is at position i

		var astExpr ast.Expression
		if i < len(p.GroupByExprs) {
			astExpr = p.GroupByExprs[i]
		}
		var eval func(exec.Row) (expr.Value, error)
		if v, isVar := astExpr.(*ast.Variable); isVar && carryNodeKeys {
			// A carrier aggregation keys a plain node by its id (rmp #3326,
			// node_id_carry.go): the group holds the id, and the reader above
			// materialises the node for the groups it emits.
			eval, _ = newAggregationNodeRefEval(v, schemaSnap, g, params, reg, bopts)
		} else if isVar && reuseNodeKeys {
			eval = newAggregationNodeKeyEval(v, schemaSnap, g, params, reg, bopts)
		} else {
			eval = newAggregationEval(astExpr, varName, schemaSnap, g, params, reg, bopts)
		}
		items = append(items, exec.ProjectionItem{Alias: varName, Eval: eval})
	}

	// Aggregate argument projections.
	for i := range p.Aggregates {
		if i < len(idArgs) && idArgs[i] {
			// A collect() whose list carries node ids (rmp #3335,
			// collect_id_carry.go): a plain node argument is passed as its raw
			// cell; every other binding is built as [newAggregationEval] builds
			// it (see [newAggregationNodeRefEval]).
			v, _ := p.Aggregates[i].ArgumentExpr.(*ast.Variable)
			eval, _ := newAggregationNodeRefEval(v, schemaSnap, g, params, reg, bopts)
			items = append(items, exec.ProjectionItem{Alias: p.Aggregates[i].OutputName, Eval: eval})
			continue
		}
		if eval := newLazyCollectArgEval(&p.Aggregates[i], schemaSnap, g, params, reg, bopts); eval != nil {
			// A collect() of a plain node holds detached lazy nodes (rmp #3339,
			// lazy_node_list.go).
			items = append(items, exec.ProjectionItem{Alias: p.Aggregates[i].OutputName, Eval: eval})
			continue
		}
		items = append(items, aggArgItem(&p.Aggregates[i], schemaSnap, g, params, reg, bopts))
	}
	return items, keyCols
}

// aggArgItem builds the pre-projection item that supplies the per-row argument
// value for one aggregate. It is the single source of the aggregate-argument
// evaluation shared by the serial and parallel aggregation paths, preserving the
// two fast paths audited TCK-safe:
//
//   - count(*) (empty argument): a constant non-null sentinel so the counter
//     always ticks;
//   - count(<bare variable>), non-DISTINCT: the raw row cell straight through
//     (CountAgg only null-checks its input, so upgrading to a full NodeValue per
//     row is pure waste — audit M2 / #1654);
//   - every other argument: the full [newAggregationEval] path with its own null
//     semantics.
func aggArgItem(
	aggExpr *ir.AggregateExpr,
	schemaSnap map[string]int,
	g *lpg.ReadView[string, float64],
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
) exec.ProjectionItem {
	// count(*) — argument is irrelevant; emit a constant non-null sentinel so the
	// aggregator's Step always increments. exec.NewCountStarAgg treats any non-null
	// value as a tick.
	if aggExpr.Argument == "" {
		return exec.ProjectionItem{
			Alias: aggExpr.OutputName,
			Eval:  func(_ exec.Row) (expr.Value, error) { return expr.BoolValue(true), nil },
		}
	}

	// count(<bare variable>), non-DISTINCT: pass the raw row cell straight through.
	// Verified TCK-safe against Aggregation1/7/8 and Return6 (#1654).
	if aggExpr.Function == "count" && !aggExpr.Distinct {
		if v, isVar := aggExpr.ArgumentExpr.(*ast.Variable); isVar {
			if col, found := schemaSnap[v.Name]; found {
				return exec.ProjectionItem{
					Alias: aggExpr.OutputName,
					Eval: func(row exec.Row) (expr.Value, error) {
						if col < len(row) {
							return row[col], nil
						}
						return expr.Null, nil
					},
				}
			}
		}
	}

	// count(DISTINCT <bare variable>): the value is read only by the DISTINCT
	// wrapper, whose equivalence on a node is its id ([expr.Equivalent] treats a
	// NodeValue and an IntegerValue carrying the same id as one value), and by
	// CountAgg, which only null-checks it. A plain node binding is therefore
	// passed as its raw id instead of a whole materialised node (rmp #2732);
	// relationship, path and scalar bindings are built exactly as before.
	if aggExpr.Function == "count" && aggExpr.Distinct {
		if v, isVar := aggExpr.ArgumentExpr.(*ast.Variable); isVar {
			eval, _ := newAggregationNodeRefEval(v, schemaSnap, g, params, reg, bopts)
			return exec.ProjectionItem{Alias: aggExpr.OutputName, Eval: eval}
		}
	}

	// count([DISTINCT] CASE WHEN … THEN n END): the same reads as above — a null
	// check, and for DISTINCT an equivalence that compares a node by its id — of
	// a value that is either n or null. n is bound as its raw id when nothing
	// else in the expression reads it (rmp #3326); see [countCaseRefUse].
	if aggExpr.Function == "count" {
		if use := countCaseRefUseFor(bopts, aggExpr.ArgumentExpr); use != nil {
			arg := aggExpr.ArgumentExpr
			bp := newRowBindPlan(newRowSchema(schemaSnap), bopts, g, use)
			return exec.ProjectionItem{
				Alias: aggExpr.OutputName,
				Eval: func(row exec.Row) (expr.Value, error) {
					return evalRowPooledOwned(arg, row, bp, params, reg)
				},
			}
		}
	}

	return exec.ProjectionItem{
		Alias: aggExpr.OutputName,
		Eval:  newAggregationEval(aggExpr.ArgumentExpr, aggExpr.Argument, schemaSnap, g, params, reg, bopts),
	}
}

// newAggregationNodeRefEval returns an aggregation pre-projection evaluator for
// the bare variable v that binds a PLAIN node as its raw row cell (the node id)
// instead of a materialised [expr.NodeValue] (rmp #2732). Every other binding of
// v — relationship, variable-length relationship list, path, scalar column — is
// produced exactly as [newAggregationEval] produces it, because the use it plans
// with keeps needsWholeNode set and [populateRowCtx] honours nodeRefOnly only on
// the plain-node branch. The returned plan answers, after its first row, which
// of the two v resolved to; see [planBindsPlainNode].
//
// The evaluator recycles the binding slots exactly as the gated arm of
// [newAggregationEval] does: the plan is gated, the arena is nil, and the only
// value that escapes is the row cell itself.
func newAggregationNodeRefEval(
	v *ast.Variable,
	schemaSnap map[string]int,
	g *lpg.ReadView[string, float64],
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
) (func(exec.Row) (expr.Value, error), *rowBindPlan) {
	use := map[string]*nodeScalarUse{v.Name: {
		keys:           map[string]struct{}{},
		presenceKeys:   map[string]struct{}{},
		needsWholeNode: true,
		nodeRefOnly:    true,
	}}
	bp := newRowBindPlan(newRowSchema(schemaSnap), bopts, g, use)
	return func(row exec.Row) (expr.Value, error) {
		return evalRowPooledOwned(v, row, bp, params, reg)
	}, bp
}

// planBindsPlainNode reports whether the resolved plan binds name as a plain
// node: present in the row and carrying no entity or scalar pass-through kind.
// Only such a binding reaches the nodeRefOnly branch of [populateRowCtx].
func planBindsPlainNode(bp *rowBindPlan, name string) bool {
	for _, b := range bp.resolved() {
		if b.name == name {
			return b.kind&(bindEntityKinds|bindScalarPassThrough) == 0
		}
	}
	return false
}

// newAggregationNodeKeyEval returns the pre-projection evaluator for a grouping
// key that is the bare variable v, on a read-only statement at a pinned
// snapshot. It returns exactly what [newAggregationEval] returns — a plain node
// key is still a whole [expr.NodeValue], because the key value is emitted
// downstream and may be returned, so its labels and properties are required —
// but it materialises the node once per RUN of consecutive rows carrying the
// same id rather than once per row (rmp #2732).
//
// Why it is needed: an aggregation grouped by a node, `MATCH (u)-[:F]->() WITH
// u, count(*)`, sees one input row per relationship, and an expansion emits a
// node's relationships consecutively. Every row's key was materialised in full
// and all but the first of each group was discarded after hashing; on
// examples/26_social_scale_bench that was 7.2 GB of allocation per run.
//
// Why it is exact: the statement reads a pinned snapshot and writes nothing, so
// materialising an id a second time yields a value equal to the first in every
// field. The reused value is immutable once built, and the aggregation retains
// only the first key value of each group.
//
// Concurrency: the closure holds one-entry state and is NOT safe for concurrent
// use. It is built only on the serial aggregation path, whose pre-projection is
// driven by one goroutine; the parallel aggregate scan builds its own items per
// worker with reuseNodeKeys false.
func newAggregationNodeKeyEval(
	v *ast.Variable,
	schemaSnap map[string]int,
	g *lpg.ReadView[string, float64],
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
) func(exec.Row) (expr.Value, error) {
	eval, bp := newAggregationNodeRefEval(v, schemaSnap, g, params, reg, bopts)
	var (
		resolved, plain bool
		have            bool
		lastID          expr.IntegerValue
		lastVal         expr.Value
	)
	return func(row exec.Row) (expr.Value, error) {
		val, err := eval(row)
		if err != nil {
			return val, err
		}
		iv, isID := val.(expr.IntegerValue)
		if !isID {
			return val, nil
		}
		if !resolved {
			plain, resolved = planBindsPlainNode(bp, v.Name), true
		}
		if !plain {
			// A scalar column passes its integer through unchanged; an entity
			// binding has already been built by populateRowCtx.
			return val, nil
		}
		if have && iv == lastID {
			return lastVal, nil
		}
		out := upgradeNodeIDToValue(iv, g)
		have, lastID, lastVal = true, iv, out
		return out, nil
	}
}

// installAggOutputSchema replaces schema with the post-aggregation output layout
// (group-by variable names at positions 0..len(GroupBy)-1, then aggregate output
// names) and tags the downstream columns on bopts, exactly as the serial
// EagerAggregation build requires. It is shared by the serial path and the
// parallel aggregate scan (#2111) so the projection above either operator reads
// the same columns identically. schemaSnap is the PRE-aggregation snapshot (used
// for the alias-shadow guard).
func installAggOutputSchema(p *ir.EagerAggregation, schemaSnap, schema map[string]int, bopts *buildOpts) {
	for k := range schema {
		delete(schema, k)
	}
	for i, varName := range p.GroupBy {
		schema[varName] = i
	}
	for i, aggExpr := range p.Aggregates {
		schema[aggExpr.OutputName] = len(p.GroupBy) + i
	}

	// Mark every aggregate output column as scalar so that buildIRProjection's
	// Variable fast-path does not mis-upgrade an integer count/sum/avg result into
	// a NodeValue when the integer coincides with a real NodeID.
	// Mark every grouping-key column as preprojected so the colliding-alias
	// guard in buildIRProjection's schema-name fast path keeps the fast path
	// instead of routing through general eval (which would re-interpret the
	// variable as the original pre-aggregation value).
	if bopts != nil {
		if bopts.scalarCols == nil {
			bopts.scalarCols = make(map[string]struct{})
		}
		for _, aggExpr := range p.Aggregates {
			// Skip adding when OutputName shadows a variable that was in the
			// PRE-aggregation schema (e.g. `count(n) AS n` keeps OutputName
			// "n" but Selection operators below the aggregation still hold
			// a closure over bopts.scalarCols and would interpret the
			// existing pre-aggregation "n" column as scalar, breaking
			// property predicates like `{matched: true}` on the bound node.
			// The projection-fast-path that consults scalarCols for the
			// post-aggregation read is harmless to skip — without the tag
			// it falls through to upgradeNodeIDToValue, which only fires
			// when the integer actually resolves to a node; aggregate
			// integers that happen to coincide with a node id remain a
			// known sharp edge but are vanishingly rare compared with the
			// systematic alias-shadow breakage that the unguarded write
			// causes.
			if _, shadowsInput := schemaSnap[aggExpr.OutputName]; shadowsInput {
				continue
			}
			bopts.scalarCols[aggExpr.OutputName] = struct{}{}
		}
		if bopts.preprojectedCols == nil {
			bopts.preprojectedCols = make(map[string]struct{})
		}
		for _, varName := range p.GroupBy {
			bopts.preprojectedCols[varName] = struct{}{}
		}
		// Computed (non-Variable) grouping keys evaluate to a scalar at
		// the EagerAggregation's pre-projection — e.g. `WITH a.num2 % 3
		// AS mod` stores the integer mod value in the post-aggregation
		// row slot. Downstream Variable fast-path reads of `mod` must
		// NOT upgrade the integer to a NodeValue when it numerically
		// coincides with an interned NodeID (WithOrderBy4 [12] flake:
		// `RETURN mod, sum` surfaced `(node#2)` instead of `2`). Track
		// these in a dedicated set rather than projAliasScalarCols
		// because the latter is also read by buildRowCtx — which the
		// pre-projection closure invokes when evaluating the grouping
		// expression. Adding `mod` to projAliasScalarCols would suppress
		// the upgrade of `a` (the only variable in scope at the
		// pre-projection); we only want the suppression in the POST-
		// aggregation Variable read.
		if bopts.aggKeyScalarCols == nil {
			bopts.aggKeyScalarCols = make(map[string]struct{})
		}
		for i, varName := range p.GroupBy {
			if i >= len(p.GroupByExprs) {
				break
			}
			if _, isVar := p.GroupByExprs[i].(*ast.Variable); isVar {
				continue
			}
			bopts.aggKeyScalarCols[varName] = struct{}{}
		}
	}
}

// DefaultMaxAggregateDistinctValues is the default upper bound on the number
// of distinct values a [distinctAggregator] retains for one group before
// Step returns [ErrAggregateDistinctMemoryExceeded]. Matches the sibling
// pipeline-breaker caps' 10-million convention ([exec.DefaultMaxDistinct],
// [funcs.DefaultMaxCollectItems]) high enough that ordinary queries — and the
// entire openCypher TCK — never reach it, yet finite so an unbounded
// count/sum/avg/min/max(DISTINCT …) fails fast instead of growing its
// seen-values set without limit. Not independently configurable via
// [EngineOptions], exactly like [exec.DefaultMaxDistinct]/
// [exec.DefaultMaxGroups] — only the buffering aggregators family
// ([EngineOptions.MaxCollectItems]) exposes a dedicated knob.
const DefaultMaxAggregateDistinctValues = 10_000_000

// ErrAggregateDistinctMemoryExceeded is returned by [distinctAggregator.Step]
// once the number of distinct values seen for one group — or their estimated
// retained size — exceeds its configured bound. Matchable with [errors.Is].
var ErrAggregateDistinctMemoryExceeded = errors.New("cypher: aggregate DISTINCT memory cap exceeded")

// distinctAggregator wraps a [funcs.Aggregator] with a "seen-values" set
// so the inner Step receives only the first occurrence of each distinct
// value within the same group. Dedup uses openCypher EQUIVALENCE (not
// comparability): the hash bucket is keyed by [expr.EquivalentHash] and
// collisions are resolved with [expr.Equivalent], so NaN ≡ NaN and nulls
// nested inside lists/maps collapse to a single occurrence — identical to
// the standalone DISTINCT operator (cypher/exec/distinct.go). NULL is
// silently skipped per openCypher aggregation semantics.
//
// The seen-values set is bounded by a count cap (maxValues, default
// [DefaultMaxAggregateDistinctValues]) and, when estimateVal is non-nil, an
// estimated-byte budget — the same two-dimensional shape [exec.Distinct] and
// [exec.EagerAggregation] use, so a handful of large-valued distinct inputs
// cannot exceed memory before the count cap would fire. Before this cap
// every streaming aggregator (count/sum/avg/min/max) wrapped in DISTINCT held
// an entirely unbounded seen-values set, since those inner aggregators
// themselves hold O(1) state and never trip a budget of their own.
//
// distinctAggregator is NOT safe for concurrent use.
type distinctAggregator struct {
	inner       funcs.Aggregator
	seen        map[uint64][]expr.Value
	estimateVal func(expr.Value) int64
	// maxBytes/estimateVal mirror byteBudget's shape at the single-value
	// granularity distinctAggregator operates at (funcs.Aggregator.Step
	// receives one value, not a whole exec.Row). maxBytes<=0 or a nil
	// estimateVal disables the byte dimension, matching byteBudget's own
	// disabled-by-default convention.
	maxBytes  int64
	usedBytes int64
	count     int

	maxValues int

	// mem is the aggregation operator's statement memory account, bound by the
	// operator when the statement is accounted (rmp #3378, see stmt_memory.go);
	// nil otherwise. Every newly seen value is charged to it.
	mem *memtrack.Local
}

// newDistinctAggregator wraps inner with DISTINCT dedup bookkeeping.
// maxValues is the count-cap override; pass 0 to use
// [DefaultMaxAggregateDistinctValues] (mirrors [exec.NewDistinct]'s
// zero-means-default convention). The byte dimension is disabled until
// [distinctAggregator.WithByteBudget] is called.
func newDistinctAggregator(inner funcs.Aggregator, maxValues int) *distinctAggregator {
	if maxValues <= 0 {
		maxValues = DefaultMaxAggregateDistinctValues
	}
	return &distinctAggregator{
		inner:     inner,
		seen:      map[uint64][]expr.Value{},
		maxValues: maxValues,
	}
}

// WithByteBudget enables the optional byte dimension, mirroring
// [exec.Distinct.WithByteBudget]'s chained-after-construction shape. A
// non-positive maxBytes or a nil estimateVal leaves the byte dimension
// disabled (the zero-value default). Returns d for chaining.
func (d *distinctAggregator) WithByteBudget(maxBytes int64, estimateVal func(expr.Value) int64) *distinctAggregator {
	d.maxBytes = maxBytes
	d.estimateVal = estimateVal
	return d
}

func (d *distinctAggregator) Init() {
	d.inner.Init()
	d.seen = map[uint64][]expr.Value{}
	d.count = 0
	d.usedBytes = 0
}

func (d *distinctAggregator) Step(v expr.Value) error {
	if expr.IsNull(v) {
		// NULL is filtered by every standard aggregator's Step; preserve
		// that behaviour and skip the dedup bookkeeping too.
		return d.inner.Step(v)
	}
	h := expr.EquivalentHash(v)
	for _, prev := range d.seen[h] {
		if expr.Equivalent(prev, v) {
			return nil
		}
	}
	// New distinct value: check the resource bounds BEFORE doing any work,
	// so a value that would breach either cap never reaches the inner
	// aggregator and leaves no partial trace in the seen-values set.
	if d.count >= d.maxValues {
		return ErrAggregateDistinctMemoryExceeded
	}
	var sz int64
	if d.maxBytes > 0 && d.estimateVal != nil {
		sz = d.estimateVal(v)
		if d.usedBytes+sz > d.maxBytes {
			return ErrAggregateDistinctMemoryExceeded
		}
	}
	if d.mem != nil {
		if sz == 0 {
			sz = estimateValueSize(v)
		}
		if err := d.chargeDistinct(sz); err != nil {
			return err
		}
	}
	// Forward to the inner aggregator first; only record the value as "seen"
	// once it has been accepted. When the inner aggregator rejects the value
	// (e.g. its own per-group element budget is exceeded), the typed error
	// propagates and the dedup set is left unchanged.
	if err := d.inner.Step(v); err != nil {
		return err
	}
	d.seen[h] = append(d.seen[h], v)
	d.count++
	d.usedBytes += sz
	return nil
}

func (d *distinctAggregator) Result() expr.Value { return d.inner.Result() }

// newAggregationEval returns a row-evaluator function suitable for an
// EagerAggregation pre-projection slot. The evaluator's resolution order is:
//
//  1. When astExpr is non-nil, evaluate it via [expr.Eval] against a RowContext
//     built from schemaSnap (which always reflects the pre-aggregation column
//     layout).
//  2. Otherwise, attempt a direct schema lookup keyed on varName.
//  3. Otherwise return [expr.Null].
func newAggregationEval(
	astExpr ast.Expression,
	varName string,
	schemaSnap map[string]int,
	g *lpg.ReadView[string, float64],
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
) func(exec.Row) (expr.Value, error) {
	// Freeze the row layout ONCE, here at plan-build time (#2645). Both arms
	// below read it — the AST arm walks it per row, the legacy arm resolves
	// varName against the same snapshot — so the two can never end up consulting
	// different maps.
	rs := newRowSchema(schemaSnap)
	// AST path — always preferred when present.
	if astExpr != nil {
		// DEMAND-GATE THE ROW CONTEXT (#1630, extended here to the aggregation
		// pre-projection). Without it this closure built a FULL value for every
		// variable in the row, once per row — including, for an edge variable, its
		// type, its endpoints and its whole property map. A grouped aggregation over
		// a relationship pattern names no relationship at all:
		//
		//	MATCH (u:USER)-[:FRIEND]->(:USER) WITH u, count(*) AS deg
		//	MATCH (:USER)-[:LIKE]->(a:ARTICLE) RETURN a.id, count(*)
		//
		// so that materialisation was pure waste. A CPU profile of
		// examples/26_social_scale_bench attributed 17.16% of ALL samples to
		// buildRelationshipValueFromRow, reached only from populateRowCtx, of which
		// 46.8% was buildEdgeProps alone.
		//
		// analyseNodeScalarUse runs ONCE at build time and a bailout restores the
		// previous eager path exactly. The context is populated with a nil arena
		// (evalRowPooledOwned on a gated plan, buildRowCtxWithUse otherwise), so
		// every value handed to the expression is independently allocated and may
		// escape into the projected row — the property populateRowCtx documents
		// for that path. The gate
		// therefore only ever OMITS variables the expression never names, and a
		// variable it never names cannot appear in its result.
		//
		// Measured interleaved, 4 pairs, examples/26 at 60k users: top_articles
		// 2.983-3.004s -> 1.135-1.163s (-61.8%), friend_degree 4.227-4.249s ->
		// 1.695-1.709s (-59.9%), and the count_friend control flat at 1.77-1.83s ->
		// 1.75-1.78s, which is what rules out a machine-wide drift reading.
		// TCK 3897/3897 unchanged.
		scalarUse, bail := analyseNodeScalarUseFor(bopts, astExpr)
		if bail {
			// An expression the analysis cannot classify still loads only the
			// names it can read, each whole, on fresh slots (rmp #3326,
			// [nodeRefsUse]): a node carried as an id would otherwise be
			// materialised on every row whether the expression names it or not.
			bp := newRefsRowBindPlan(nil, rs, bopts, g, nodeRefsUseFor(bopts, astExpr))
			return func(row exec.Row) (expr.Value, error) {
				return evalRow(bopts, bp.boundExpr(astExpr), buildRowCtxWithUse(row, bp), params, reg)
			}
		}
		bp := newRowBindPlan(rs, bopts, g, scalarUse)
		if bp.gated {
			// RECYCLE THE BINDING CONTAINER (rmp #2890). A heap profile of
			// examples/26_social_scale_bench at 127c012b attributed 22.2 GiB (44.4%
			// of the run) to this closure, ~14 GiB of it the per-row RowContext map:
			// its make, and the group Go allocates on the first insert. The
			// container is positional slots since rmp #2876.
			//
			// evalRowPooledOwned draws the slots from rowCtxPool but passes a NIL lazy
			// arena to populateRowCtx, so every VALUE placed in the slots is allocated
			// exactly as before — independently owned. That split is what makes the
			// recycling sound on a path whose result flows into a group key or a
			// collect() buffer: what escapes is the evaluator's result, and the
			// result can be a value the slots hold (a pass-through column, a lazy
			// node) but never the slots themselves — expr.RowContext is not an
			// expr.Value. A gated plan exists only when analyseNodeScalarUse did
			// not bail, i.e. the expression has no comprehension, pattern, reduce
			// or map projection, the only kinds whose evaluator could keep a
			// reference to the RowContext past the call. A subquery does not bail
			// (rmp #3198): its evaluator copies the bindings it needs into a seed
			// row, as ids ([downgradeForRow]), and keeps no reference to the
			// RowContext or to any value in it.
			return func(row exec.Row) (expr.Value, error) {
				return evalRowPooledOwned(astExpr, row, bp, params, reg)
			}
		}
		return func(row exec.Row) (expr.Value, error) {
			rowCtx := buildRowCtxWithUse(row, bp)
			return evalRow(bopts, bp.boundExpr(astExpr), rowCtx, params, reg)
		}
	}
	// Legacy schema-lookup path.
	if col, ok := rs.cols[varName]; ok {
		capturedCol := col
		return func(row exec.Row) (expr.Value, error) {
			if capturedCol < len(row) {
				return row[capturedCol], nil
			}
			return expr.Null, nil
		}
	}
	return func(_ exec.Row) (expr.Value, error) { return expr.Null, nil }
}

// aggregateFactory maps an IR aggregate function name and argument to a
// [funcs.AggregatorFactory]. An empty argument string means count(*).
// secondArg is the evaluated percentile parameter for two-arg
// aggregates; pass NULL for single-arg aggregates.
//
// maxItems is the resolved per-group element budget for the buffering
// aggregators (collect, percentileCont, percentileDisc): a positive value is an
// active cap and zero disables it. The streaming aggregators ignore it.
func aggregateFactory(fn, argument string, secondArg expr.Value, maxItems int) (funcs.AggregatorFactory, error) {
	lower := strings.ToLower(fn)
	switch lower {
	case "count":
		if argument == "" {
			return funcs.NewCountStarAgg(), nil
		}
		return funcs.NewCountAgg(), nil
	case "sum":
		return funcs.NewSumAgg(), nil
	case "avg":
		return funcs.NewAvgAgg(), nil
	case "min":
		return funcs.NewMinAgg(), nil
	case "max":
		return funcs.NewMaxAgg(), nil
	case "collect":
		return funcs.NewCollectAggN(maxItems), nil
	case "stdev":
		return funcs.NewStdDevAgg(), nil
	case "stdevp":
		return funcs.NewStdDevPAgg(), nil
	case "percentilecont":
		p, err := validPercentileParam(secondArg)
		if err != nil {
			return nil, err
		}
		return funcs.NewPercentileContAggN(p, maxItems), nil
	case "percentiledisc":
		p, err := validPercentileParam(secondArg)
		if err != nil {
			return nil, err
		}
		return funcs.NewPercentileDiscAggN(p, maxItems), nil
	default:
		return nil, fmt.Errorf("unknown aggregate function %q", fn)
	}
}

// exprContainsRowDependency reports whether e references at least one
// row-dependent value — any *ast.Variable (which only binds at row
// time) or any non-parameter expression that walks down to one.
// Parameters and literals are NOT row-dependent. Used by the
// percentile-aggregate builder to reject row-varying percentile
// arguments at plan-build time (Aggregation6 [5]).
func exprContainsRowDependency(e ast.Expression) bool {
	if e == nil {
		return false
	}
	switch n := e.(type) {
	case *ast.Variable:
		return true
	case *ast.Property:
		return exprContainsRowDependency(n.Receiver)
	case *ast.BinaryOp:
		return exprContainsRowDependency(n.Left) || exprContainsRowDependency(n.Right)
	case *ast.UnaryOp:
		return exprContainsRowDependency(n.Operand)
	case *ast.FunctionInvocation:
		for _, arg := range n.Args {
			if exprContainsRowDependency(arg) {
				return true
			}
		}
		return false
	case *ast.SubscriptExpr:
		return exprContainsRowDependency(n.Expr) || exprContainsRowDependency(n.Index)
	case *ast.SliceExpr:
		return exprContainsRowDependency(n.Expr) || exprContainsRowDependency(n.From) || exprContainsRowDependency(n.To)
	case *ast.ListLiteral:
		for _, el := range n.Elements {
			if exprContainsRowDependency(el) {
				return true
			}
		}
		return false
	}
	return false
}

// validPercentileParam coerces and validates the second argument of a
// percentile aggregate. Per openCypher, the percentile must be a number
// in [0.0, 1.0] (inclusive); values outside this range raise an
// ArgumentError(NumberOutOfRange) at plan-build time so the engine can
// surface it as a runtime error to the caller.
func validPercentileParam(v expr.Value) (float64, error) {
	switch n := v.(type) {
	case expr.FloatValue:
		f := float64(n)
		// Reject non-finite percentiles first: NaN passes BOTH `f < 0.0` and
		// `f > 1.0` (every NaN comparison is false), so without this guard a NaN
		// percentile (reachable from O(1) query text via float div-by-zero, e.g.
		// percentileCont(x, 0.0/0.0)) slips through validation and later indexes
		// the aggregator's value slice with int(NaN) — implementation-dependent
		// per the Go spec (MinInt64 on amd64) → a slice-index panic. This mirrors
		// the fnToInteger guard (cypher/funcs/essentials.go) (#1493).
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, fmt.Errorf("ArgumentError.NumberOutOfRange: percentile must be in [0.0, 1.0], got %g", f)
		}
		if f < 0.0 || f > 1.0 {
			return 0, fmt.Errorf("ArgumentError.NumberOutOfRange: percentile must be in [0.0, 1.0], got %g", f)
		}
		return f, nil
	case expr.IntegerValue:
		// An IntegerValue can never be NaN or infinite, so only the range check
		// applies here (the non-finite guard is exclusive to the FloatValue case,
		// which is the path NaN actually reaches via float div-by-zero).
		f := float64(int64(n))
		if f < 0.0 || f > 1.0 {
			return 0, fmt.Errorf("ArgumentError.NumberOutOfRange: percentile must be in [0.0, 1.0], got %g", f)
		}
		return f, nil
	}
	// Unset or non-numeric: default to median (0.5) for the non-failing
	// happy paths.
	return 0.5, nil
}

// sortKeyEvalCount counts how many times a compiled ORDER BY key evaluator
// (the Case-2 closure in [irSortKeys]) has been invoked since process start.
// Like [labelCountScanBuildCount] it is a process-global, monotonic diagnostic
// seam read only by the in-package tests; callers snapshot it before and after a
// query rather than resetting it.
//
// It exists because the defect it guards is a COMPLEXITY defect, and no timing
// measurement can separate O(n) from O(n log n) at the sizes a unit test can
// afford. Before #2652 [exec.Sort] and [exec.Top] called this closure from
// inside their comparators, so the count grew as n log n; the
// decorate-sort-undecorate rewrite calls it exactly once per row per key, so the
// count grows as n. Doubling n twice must multiply the count by exactly 4, not
// by 4·(log n′/log n).
var sortKeyEvalCount atomic.Uint64

// irSortKeys converts a slice of ir.SortItem to exec.SortKey values.
//
// Resolution strategy (per item):
//  1. Direct schema lookup by expression string — covers the common case where
//     the sort key is a projected column (name or alias matches).
//  2. If (1) fails and the item carries an AST expression (si.Expr != nil),
//     compile an expression evaluator that derives the sort value from the row
//     context at runtime. This handles ORDER BY on expressions that are not
//     direct projection outputs (e.g. ORDER BY n.age after RETURN n).
//  3. If both fail, the item is skipped (callers treat empty result as
//     "no sort needed").
//
// The g, params, reg, and bopts arguments are used only when compiling an
// expression evaluator (case 2). Pass nil/zero values when the caller does
// not have access to them; in that case only direct schema lookups succeed.
func irSortKeys(
	items []ir.SortItem,
	schema map[string]int,
	g *lpg.ReadView[string, float64],
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
) []exec.SortKey {
	keys := make([]exec.SortKey, 0, len(items))
	for _, si := range items {
		// Case 1: direct lookup by expression string.
		if col, ok := schema[si.Expression]; ok {
			keys = append(keys, exec.SortKey{
				ColIdx:    col,
				Ascending: !si.Descending,
			})
			continue
		}

		// Case 2: compile an expression evaluator from the stored AST node.
		if si.Expr != nil {
			// Snapshot the schema and capture all dependencies so the closure
			// evaluates correctly against the row layout produced by the child.
			schemaCopy := copySchema(schema)
			// HOIST THE SCHEMA WALK (#2652, the sort-shape share of #2645). The
			// row layout is a pure function of the snapshotted schema, and the
			// schema is frozen for the whole execution, so deriving it here rather
			// than inside the closure removes one slice allocation AND one
			// slices.SortFunc per invocation. #2645 generalised the same hoist to
			// every remaining per-row site, so this closure now carries the shared
			// [rowSchema] and the two paths cannot drift.
			rs := newRowSchema(schemaCopy)
			capturedExpr := si.Expr
			capturedParams := params
			capturedReg := reg
			// Only the names the key reads, as it reads them — see the comment
			// on the Eval closure below (rmp #3326, [newOwnedExprPlan]).
			sortKeyPlan := newOwnedExprPlan(rs, bopts, g, capturedExpr)
			ascending := !si.Descending
			keys = append(keys, exec.SortKey{
				Ascending: ascending,
				Eval: func(row exec.Row) (expr.Value, error) {
					// The value this returns is RETAINED by [exec.Sort] /
					// [exec.Top] for the whole span of the sort
					// (decorate-sort-undecorate, #2652), so it must not borrow a
					// pooled lazy node, and a node it returns must be whole. The
					// owned evaluation guarantees both (rmp #3326): no lazy arena,
					// and a variable the key returns is loaded whole; a variable
					// it reads through n.k yields only a fresh scalar.
					sortKeyEvalCount.Add(1)
					return evalRowPooledOwned(capturedExpr, row, sortKeyPlan, capturedParams, capturedReg)
				},
			})
			continue
		}

		// Case 3: unresolvable — skip.
	}
	return keys
}

// buildProcedureCallOperator builds a ProcedureCallOp from an *ir.ProcedureCall node.
// When procReg is nil, it falls back to an empty registry which will return
// ErrProcNotFound at runtime.
func buildProcedureCallOperator(
	p *ir.ProcedureCall,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	argByTag map[uint32]*exec.Argument,
	bopts *buildOpts,
) (exec.Operator, error) {
	// Build child if present.
	var child exec.Operator
	if p.Child != nil {
		var err error
		child, err = buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
		if err != nil {
			return nil, err
		}
	}

	// Resolve effective registry (never nil at runtime to avoid nil deref).
	effectiveProcReg := procReg
	if effectiveProcReg == nil {
		effectiveProcReg = procs.NewRegistry()
	}

	// Look up the procedure signature to determine YIELD columns.
	entry, err := effectiveProcReg.Lookup(p.Namespace, p.Name)
	if err != nil {
		return nil, fmt.Errorf("cypher: ProcedureCall %q: %w", p.Name, err)
	}

	// Build argument evaluators. Each argument string is either a
	// variable reference resolved via the current schema, or a literal
	// (quoted string, integer, float, boolean, null) materialised once
	// at plan-build time. The latter is the common case for TCK
	// fixtures and any hand-written CALL with explicit constants.
	//
	// When the declared input kind is FLOAT and the evaluator yields an
	// IntegerValue, the value is widened to FloatValue at runtime so the
	// procedure receives the kind it expects (openCypher numeric widening
	// per the TCK Call3 scenarios).
	var argEvals []func(exec.Row) (expr.Value, error)
	if len(p.Arguments) == 0 && len(entry.Sig.Inputs) > 0 && len(entry.Sig.InputNames) == len(entry.Sig.Inputs) {
		// Implicit-argument form: bind each declared input from the
		// query parameter whose name matches the declared input name.
		// openCypher restricts implicit argument passing to STANDALONE
		// CALL — `CALL proc` with no argument list and no YIELD. An
		// in-query CALL (one that drives a downstream YIELD/RETURN, i.e.
		// has YieldVars populated by the translator) must pass arguments
		// explicitly. Surfaces SyntaxError(InvalidArgumentPassingMode)
		// per Call2 [4].
		if len(p.YieldVars) > 0 {
			return nil, fmt.Errorf(
				"cypher: SyntaxError.InvalidArgumentPassingMode: in-query CALL %q with YIELD must pass arguments explicitly",
				p.Name,
			)
		}
		argEvals = make([]func(exec.Row) (expr.Value, error), len(entry.Sig.Inputs))
		for i, paramName := range entry.Sig.InputNames {
			v, ok := params[paramName]
			if !ok {
				// openCypher: implicit-argument CALL must find every
				// declared input as a query parameter. A missing
				// parameter is ParameterMissing: MissingParameter at
				// compile time (Call1 [11]). We surface the error here
				// — the closest the engine has to a "compile time" gate
				// — so the result drainage propagates it before any
				// rows are emitted.
				return nil, fmt.Errorf(
					"cypher: ParameterMissing: MissingParameter: procedure %q implicit argument %q has no matching $%s parameter",
					p.Name, paramName, paramName,
				)
			}
			if entry.Sig.Inputs[i] == expr.KindFloat {
				if iv, isInt := v.(expr.IntegerValue); isInt {
					v = expr.FloatValue(float64(iv))
				}
			}
			captured := v
			argEvals[i] = func(_ exec.Row) (expr.Value, error) { return captured, nil }
		}
	} else {
		argEvals = make([]func(exec.Row) (expr.Value, error), len(p.Arguments))
		for i, argStr := range p.Arguments {
			baseEval := buildProcArgEvaluator(argStr, schema)
			if i < len(entry.Sig.Inputs) && entry.Sig.Inputs[i] == expr.KindFloat {
				inner := baseEval
				argEvals[i] = func(row exec.Row) (expr.Value, error) {
					v, err := inner(row)
					if err != nil {
						return v, err
					}
					if iv, ok := v.(expr.IntegerValue); ok {
						return expr.FloatValue(float64(iv)), nil
					}
					return v, nil
				}
			} else {
				argEvals[i] = baseEval
			}
		}
	}

	// Compile-time arity validation. The procedure declares N inputs;
	// the call must supply exactly N arguments OR zero (the "implicit"
	// form, where openCypher binds inputs from query parameters whose
	// names match the declared input names). Surfaces
	// SyntaxError(InvalidNumberOfArguments) per openCypher CALL
	// semantics for the partial / overflow cases.
	if len(p.Arguments) != 0 && len(p.Arguments) != len(entry.Sig.Inputs) {
		return nil, fmt.Errorf(
			"cypher: SyntaxError.InvalidNumberOfArguments: procedure %q expects %d argument(s), got %d",
			p.Name, len(entry.Sig.Inputs), len(p.Arguments),
		)
	}

	// Compile-time argument-type validation. For every positional
	// argument that is a known primitive literal (string, integer,
	// float, boolean, null), check it against the declared input kind
	// from entry.Sig.Inputs. Mismatches surface as a typed compile-time
	// error that the engine maps to SyntaxError(InvalidArgumentType).
	// expr.KindNull is treated as a wildcard (NUMBER / ANY / unknown
	// declared kinds map to KindNull in our TCK proc-decl parser). A
	// null literal arg is always accepted (procedures whose inputs are
	// declared nullable are the common case).
	for i, argStr := range p.Arguments {
		if i >= len(entry.Sig.Inputs) {
			break
		}
		want := entry.Sig.Inputs[i]
		if want == expr.KindNull {
			continue
		}
		lit, ok := parseProcArgLiteral(argStr)
		if !ok || lit == expr.Null {
			continue
		}
		got := lit.Kind()
		if got == want {
			continue
		}
		// Numeric widening: INTEGER is accepted wherever FLOAT is
		// declared. openCypher TCK Call3 specifies that an integer
		// literal value is coercible to FLOAT (the procedure receives
		// a FloatValue at runtime). We do NOT promote in the other
		// direction or across boolean/string/number boundaries.
		if got == expr.KindInteger && want == expr.KindFloat {
			continue
		}
		return nil, fmt.Errorf(
			"cypher: SyntaxError.InvalidArgumentType: procedure %q argument %d expects %s, got %s",
			p.Name, i, want, got,
		)
	}

	// Determine yield variables: explicit YIELD wins; otherwise emit all output columns.
	yieldVars := p.YieldVars
	sourceNames := p.YieldSourceNames
	if len(yieldVars) == 0 {
		yieldVars = make([]string, len(entry.Sig.Outputs))
		sourceNames = make([]string, len(entry.Sig.Outputs))
		for i, out := range entry.Sig.Outputs {
			yieldVars[i] = out.Name
			sourceNames[i] = out.Name
		}
	} else if len(sourceNames) == 0 {
		// IR built before YieldSourceNames was added falls back to assuming
		// yield variables match declared output names (no AS rename).
		sourceNames = yieldVars
	}

	// Register output columns in the schema. ProcedureCallOp emits every
	// row in the procedure's declared output order (entry.Sig.Outputs);
	// YIELD may reorder, subset, or rename those columns. Map each yield
	// variable to the declared output column with the matching SOURCE name
	// so a downstream RETURN/WITH that references `a` reads the procedure's
	// `a` column even when YIELD listed `b, a` (Call5 [3]) or `a AS x, b AS y`
	// (Call5 [4]).
	declaredIdx := make(map[string]int, len(entry.Sig.Outputs))
	for i, out := range entry.Sig.Outputs {
		declaredIdx[out.Name] = i
	}
	base := schemaWidth(schema)
	emitSlots := make([]int, 0, len(entry.Sig.Outputs))
	for i, v := range yieldVars {
		src := sourceNames[i]
		if di, ok := declaredIdx[src]; ok {
			schema[v] = base + di
			emitSlots = append(emitSlots, di)
		} else {
			// Fallback: source not declared. Allocate the next available
			// slot so the schema still has unique indices, even though the
			// procedure cannot supply a matching value.
			schema[v] = schemaWidth(schema)
		}
	}
	_ = emitSlots // reserved for future column subsetting; today ProcedureCallOp emits all declared columns

	if bopts != nil && bopts.pinnedRead {
		// A procedure observes its arguments whole (rmp #3339).
		resolveProcArgs(argEvals)
	}
	return exec.NewProcedureCallOp(p.Namespace, p.Name, argEvals, yieldVars, child, effectiveProcReg), nil
}

// buildProcArgEvaluator returns a row-evaluator for a single CALL
// argument string. Variable references that resolve in schema return
// row[idx]; primitive literals (quoted strings, integers, floats,
// booleans, null) are decoded once at plan-build time and the resulting
// [expr.Value] is captured by the closure. Unrecognised forms fall
// through to expr.Null so the procedure impl can still surface a
// typed-error message if the value is critical.
func buildProcArgEvaluator(argStr string, schema map[string]int) func(exec.Row) (expr.Value, error) {
	if colIdx, ok := schema[argStr]; ok {
		idx := colIdx
		return func(row exec.Row) (expr.Value, error) {
			if idx < len(row) {
				return row[idx], nil
			}
			return expr.Null, nil
		}
	}
	if lit, ok := parseProcArgLiteral(argStr); ok {
		return func(_ exec.Row) (expr.Value, error) { return lit, nil }
	}
	return func(_ exec.Row) (expr.Value, error) { return expr.Null, nil }
}

// parseProcArgLiteral recognises the primitive Cypher literal forms
// that may appear as a CALL argument: quoted single-/double-quoted
// strings, decimal integers, decimal floats, the boolean keywords and
// the null keyword. Returns (value, true) on recognition; (zero, false)
// when the string is not a primitive literal — the caller falls back
// to a variable lookup or a Null placeholder.
func parseProcArgLiteral(s string) (expr.Value, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false
	}
	switch s {
	case "null", "NULL":
		return expr.Null, true
	case "true", "TRUE":
		return expr.BoolValue(true), true
	case "false", "FALSE":
		return expr.BoolValue(false), true
	}
	if len(s) >= 2 && (s[0] == '\'' || s[0] == '"') && s[len(s)-1] == s[0] {
		return expr.StringValue(s[1 : len(s)-1]), true
	}
	if strings.ContainsAny(s, ".eE") {
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return expr.FloatValue(f), true
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return expr.IntegerValue(n), true
	}
	return nil, false
}

// buildIndexSeekOperator builds an exec.NodeByIndexSeek from an IR NodeByIndexSeek node.
// The Value field may be a parameter reference ($name) or a literal string/integer.
func buildIndexSeekOperator(
	p *ir.NodeByIndexSeek,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	labelSrc labelResolverIface,
) (exec.Operator, error) {
	seekVal, err := resolveSeekValue(p.Value, params)
	if err != nil {
		return nil, fmt.Errorf("cypher: NodeByIndexSeek %q: %w", p.NodeVar, err)
	}
	if idxMgr == nil {
		return nil, fmt.Errorf("cypher: NodeByIndexSeek requires an index manager")
	}
	// The plan node carries the label, and the index does not imply it; see
	// [tryBuildIndexSeekFromSelection] (rmp #2423). A resolver that cannot verify
	// membership is an error here rather than a decline, because this form has no
	// scan child to fall back to.
	admit, canVerify := labelAdmitFn(labelSrc, p.Label)
	if !canVerify {
		return nil, fmt.Errorf("cypher: NodeByIndexSeek on %q.%q cannot verify the label: "+
			"the label resolver supplies no per-node membership check", p.Label, p.Property)
	}
	// A resolver bound to a view carries the reader's snapshot, so this form
	// guards its lookup exactly as the Selection rewrite does (rmp #2937).
	guard := hashSeekGuard{admit: admit, label: p.Label, key: p.Property}
	if r, ok := labelSrc.(*lpgLabelResolver); ok {
		guard.snap = indexSeekSnapshotOf(r.g, false)
	}
	names := idxMgr.ListIndexes()
	for _, name := range names {
		sub, err := idxMgr.GetIndex(name)
		if err != nil || sub.Kind() != "hash" || !indexCoversNode(sub, p.Label, p.Property) {
			continue
		}
		if op, ok := tryNewHashSeekGuarded(sub, seekVal, &guard); ok {
			schema[p.NodeVar] = schemaWidth(schema)
			return op, nil
		}
	}
	return nil, fmt.Errorf("cypher: no hash index found for NodeByIndexSeek on %q.%q", p.Label, p.Property)
}

// tryBuildIndexSeekFromSelection inspects a Selection predicate for the pattern
// "n.prop = $name" or "$name = n.prop" over an AllNodesScan or NodeByLabelScan
// child, and when a hash index is available returns a NodeByIndexSeek operator.
// ok is false when the rewrite does not apply.
// THE LABEL IS NOT IMPLIED BY THE INDEX (rmp #2423). This rewrite replaces a
// LABELLED scan leaf, and the index covering (label, prop) over-reports: removing a
// label leaves the node's entries in that label's property indexes behind, so a seek
// with no residual check returned a node for (n:Person) whose labels(n) was empty.
// labelSrc supplies the per-candidate check; when it cannot, the rewrite DECLINES and
// the plan keeps the scan that filters correctly.
// bopts supplies the two rmp #2814 conditions — the DisableIndexSeek kill switch
// and the transaction's pending-index-delta — and may be nil, which declines the
// rewrite outright. That nil arm is not merely defensive: this rewrite's ONLY gate
// used to be `idxMgr != nil`, with no population floor, no cost model and no knob,
// and it is the one access path that both loses rows and fabricates them, so the
// absence of the state needed to judge it is a reason to decline rather than to
// proceed.
func tryBuildIndexSeekFromSelection(
	sel *ir.Selection,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	labelSrc labelResolverIface,
	bopts *buildOpts,
) (exec.Operator, bool, error) {
	if bopts == nil || !bopts.indexSeekEnabled {
		return nil, false, nil
	}
	// The leaf is a bare scan, or a multi-label conjunction over one (rmp #2207):
	// the seek then probes the first label that has a covering index and requires
	// every label of the conjunction of each posting.
	nodeVar, scanLabel, extra, ok := seekLeaf(sel.Child)
	if !ok {
		return nil, false, nil
	}
	seekVal, propKey, err := extractSeekFromSelection(sel, params, nodeVar)
	if err != nil || seekVal == nil {
		return nil, false, err
	}
	// Planner hints (rmp #2165): USING SCAN forbids the seek; USING INDEX admits
	// only its own label and property.
	hint, _ := bopts.hints.indexHint(nodeVar)
	if bopts.hints.forbidsIndex(nodeVar) || (hint != nil && hint.prop != propKey) {
		return nil, false, nil
	}
	// No registered index covers this Selection at the current catalog epoch: no
	// lookup below can succeed (rmp #3099).
	if bopts.selectionUncovered(sel, idxMgr) {
		return nil, false, nil
	}
	var leaf leafLabels
	if len(extra) > 0 {
		leaf = leafLabels{scan: scanLabel, extra: extra}
	}
	// The statement's sole seek leaf is judged against the earlier statements'
	// unflushed changes only; see [soleSeekLeaf] (rmp #3056).
	pending := bopts.pendingIdx.forSeekFrom(sel)
	for i := 0; i <= len(extra); i++ {
		label := scanLabel
		if i > 0 {
			label = extra[i-1]
		}
		if hint != nil && hint.label != label {
			continue
		}
		// The seek subsumes the Selection, so it has no residual value check: what it
		// returns must be its reader's snapshot, which the guard proves after every
		// lookup and falls back to when it cannot (rmp #2937). A guarded seek's label
		// check is the guard's; only an unguarded build allocates the closure.
		guard := hashSeekGuard{snap: bopts.idxSnap, label: label, key: propKey, leaf: leaf}
		if !guard.snapshotBound() {
			admit, canVerify := labelsAdmitFn(labelSrc, label, leaf)
			if !canVerify {
				return nil, false, nil
			}
			guard.admit = admit
		}
		// The transaction has already moved this coordinate in the graph without
		// the index being told, so the index's posting list is not this reader's
		// answer (rmp #2814). Declining hands the shape back to the scan+filter,
		// which reads the writer view and is right in both directions — the lost
		// row and the fabricated one. Checked before the catalog is consulted, so
		// a blocked coordinate costs no index lookup.
		if pending.blocksNodeIndex(label, propKey) {
			continue
		}
		// The covering hash indexes, in the order the seek tries them: the
		// auto-named one first, then every other in catalog order. Resolved once
		// per catalog epoch per cached plan (rmp #3329); see
		// [buildOpts.coveringHashIndexes].
		for _, sub := range bopts.coveringHashIndexes(idxMgr, label, propKey) {
			if op, ok := tryNewHashSeekGuarded(sub, seekVal, &guard); ok {
				schema[nodeVar] = schemaWidth(schema)
				bopts.hints.claimIndex(nodeVar, label, propKey)
				return op, true, nil
			}
		}
	}
	return nil, false, nil
}

// scanLeafNodeVar returns (nodeVar, label, true) when child is a
// bare scan leaf (AllNodesScan or NodeByLabelScan); (_, _, false)
// for any other operator type. Label is "" for the unlabelled
// AllNodesScan case.
func scanLeafNodeVar(child ir.LogicalPlan) (nodeVar, label string, ok bool) {
	switch c := child.(type) {
	case *ir.AllNodesScan:
		return c.NodeVar, "", true
	case *ir.NodeByLabelScan:
		return c.NodeVar, c.Label, true
	default:
		return "", "", false
	}
}

// extractSeekFromSelection walks the Selection's predicate in two
// passes — the parameterised n.prop = $param shorthand first, then
// a general AST-based extraction — and returns (seekVal, propKey,
// nil) on the first success. The seek value is nil when no
// suitable equality predicate is present; the caller treats that
// as "this Selection is not index-seekable" and falls back to the
// child scan.
func extractSeekFromSelection(
	sel *ir.Selection,
	params map[string]expr.Value,
	nodeVar string,
) (expr.Value, string, error) {
	if paramName, pk := extractEqParamFromPredicate(sel.Predicate, nodeVar); paramName != "" && pk != "" {
		return resolveSeekParam(paramName, params), pk, nil
	}
	if sel.PredicateExpr != nil {
		if pk, sv, ok := extractEqFromAST(sel.PredicateExpr, nodeVar, params); ok {
			return sv, pk, nil
		}
	}
	return nil, "", nil
}

// boundNodeIndex is satisfied by hash indexes created with [hash.NewBound],
// which carry the (label, property) pair they cover.
type boundNodeIndex interface {
	BoundNode() (label, property string, ok bool)
}

// indexCoversNode reports whether sub may serve an equality seek for the
// (label, propKey) predicate. Only a BOUND index qualifies, and it covers exactly
// its declared (label, property) pair — serving any other predicate would return
// the wrong rows, because the NodeByIndexSeek rewrite replaces the label scan and
// the filter entirely. Matching is case-sensitive: openCypher labels and property
// keys are case-sensitive even though the auto-generated index NAME is
// lowercased.
//
// An index without a binding — one registered through the Go API with
// [index.Manager.CreateIndex], whatever its name — is never covering (rmp #2938).
// The engine's commit-time maintenance delivers a change only to a subscriber
// whose [index.ChangeFilter] claims it, and an unbound hash or btree index claims
// none, so its contents describe no state of the graph. Measured before this
// rule: an empty unbound hash index registered under the auto-generated name, or
// under any other name, made `MATCH (n:L {s: 'f7'})` return 0 rows while the
// label scan returned 1.
func indexCoversNode(sub index.Subscriber, label, propKey string) bool {
	b, ok := sub.(boundNodeIndex)
	if !ok {
		return false
	}
	bl, bp, bound := b.BoundNode()
	return bound && bl == label && bp == propKey
}

// indexDeclaresNodeKey reports whether sub declares the key type of the
// (label, propKey) property for parameter type inference ([indexedPropKind]). It
// keeps the coverage rule [indexCoversNode] had before rmp #2938, under which an
// index with no binding is accepted: that change is confined to the access paths
// that read an index's contents, and type inference reads only its key type.
func indexDeclaresNodeKey(sub index.Subscriber, label, propKey string) bool {
	b, ok := sub.(boundNodeIndex)
	if !ok {
		return true
	}
	bl, bp, bound := b.BoundNode()
	if !bound {
		return true
	}
	return bl == label && bp == propKey
}

// extractEqFromAST extracts (propKey, seekVal, true) from a
// BinaryOp{=, Property{nodeVar, key}, literal/param} or its mirror form.
// params may be nil.
func extractEqFromAST(
	predExpr ast.Expression,
	nodeVar string,
	params map[string]expr.Value,
) (propKey string, seekVal expr.Value, ok bool) {
	binOp, ok2 := predExpr.(*ast.BinaryOp)
	if !ok2 || binOp.Operator != "=" {
		return "", nil, false
	}
	// Try left=Property, right=value.
	if prop, isP := binOp.Left.(*ast.Property); isP {
		if varNode, isV := prop.Receiver.(*ast.Variable); isV && varNode.Name == nodeVar {
			if v, err := astLiteralToValue(binOp.Right, params); err == nil {
				return prop.Key, v, true
			}
		}
	}
	// Try right=Property, left=value (mirror form).
	if prop, isP := binOp.Right.(*ast.Property); isP {
		if varNode, isV := prop.Receiver.(*ast.Variable); isV && varNode.Name == nodeVar {
			if v, err := astLiteralToValue(binOp.Left, params); err == nil {
				return prop.Key, v, true
			}
		}
	}
	return "", nil, false
}

// astLiteralToValue converts an AST leaf (string/int/float/bool literal or
// parameter reference) to an expr.Value. Returns a non-nil error for any other
// expression type.
func astLiteralToValue(e ast.Expression, params map[string]expr.Value) (expr.Value, error) {
	switch v := e.(type) {
	case *ast.StringLiteral:
		return expr.StringValue(v.Value), nil
	case *ast.IntLiteral:
		return expr.IntegerValue(v.Value), nil
	case *ast.FloatLiteral:
		return expr.FloatValue(v.Value), nil
	case *ast.BoolLiteral:
		return expr.BoolValue(v.Value), nil
	case *ast.Parameter:
		if params != nil {
			if pv, ok := params[v.Name]; ok {
				return pv, nil
			}
		}
		return expr.Null, nil
	}
	return nil, fmt.Errorf("not a literal: %T", e)
}

// extractEqParamFromPredicate parses the opaque predicate string to extract
// the parameter name and property key from an equality of form
// "(nodeVar.prop = $name)" or "($name = nodeVar.prop)".
// Returns ("", "") when the predicate does not match.
func extractEqParamFromPredicate(pred, nodeVar string) (paramName, propKey string) {
	pred = strings.TrimSpace(pred)
	if strings.HasPrefix(pred, "(") && strings.HasSuffix(pred, ")") {
		pred = pred[1 : len(pred)-1]
	}
	idx := strings.Index(pred, " = ")
	if idx < 0 {
		return "", ""
	}
	left := strings.TrimSpace(pred[:idx])
	right := strings.TrimSpace(pred[idx+3:])

	prefix := nodeVar + "."
	if strings.HasPrefix(left, prefix) && strings.HasPrefix(right, "$") {
		return right[1:], left[len(prefix):]
	}
	if strings.HasPrefix(right, prefix) && strings.HasPrefix(left, "$") {
		return left[1:], right[len(prefix):]
	}
	return "", ""
}

// resolveCountExpr evaluates a SKIP/LIMIT expression at physical-build
// time, applying the openCypher type-and-range rules:
//
//   - The evaluated value must be an integer; a float surfaces a
//     SyntaxError(InvalidArgumentType) typed error.
//   - The value must be non-negative; negative integers surface a
//     SyntaxError(NegativeIntegerArgument).
//
// kind is "SKIP" or "LIMIT" and is used in the error message. The
// returned int64 is safe to pass to exec.NewSkip / exec.NewLimit.
func resolveCountExpr(e ast.Expression, params map[string]expr.Value, reg expr.FunctionRegistry, kind string) (int64, error) {
	v, err := expr.Eval(e, expr.RowContext{}, params, reg)
	if err != nil {
		return 0, fmt.Errorf("cypher: %s evaluation: %w", kind, err)
	}
	switch n := v.(type) {
	case expr.IntegerValue:
		i := int64(n)
		if i < 0 {
			return 0, fmt.Errorf("cypher: SyntaxError.NegativeIntegerArgument: %s requires a non-negative integer, got %d", kind, i)
		}
		return i, nil
	case expr.FloatValue:
		return 0, fmt.Errorf("cypher: SyntaxError.InvalidArgumentType: %s requires an integer, got float", kind)
	}
	return 0, fmt.Errorf("cypher: SyntaxError.InvalidArgumentType: %s requires an integer, got %T", kind, v)
}

// topBoundRows is the number of rows [exec.Top] must retain to serve
// ORDER BY … SKIP offset LIMIT limit: offset+limit, SATURATED at math.MaxInt
// rather than wrapped, and never thrown on.
//
// Saturating is exact here, not merely safe. The sum only fails to fit when
// offset+limit exceeds math.MaxInt, while the row count the operator is ever
// allowed to buffer is bounded by [exec.DefaultMaxSortRows] (10 million) — nine
// orders of magnitude smaller. So whenever saturation happens the LIMIT cannot
// bind for any input the operator may hold, and a bound that never truncates
// returns exactly what the LIMIT would have returned.
//
// Neo4j spells this Math.addExact and throws on overflow. This engine must not:
// its pinned pagination contract says a SKIP past the end of the input returns
// zero rows rather than erroring (internal/sim/surface_order.go). The planner
// separately refuses to fuse when BOTH bounds are literals and their sum
// overflows (ir.fusibleTopBound), which is the case it can decide before the
// parameters are known.
func topBoundRows(offset, limit int64) int {
	if offset > math.MaxInt64-limit {
		return math.MaxInt
	}
	sum := offset + limit
	if sum > math.MaxInt {
		return math.MaxInt
	}
	return int(sum)
}

// resolveSeekValue resolves p.Value to an expr.Value. If value starts with "$",
// it is a parameter reference looked up in params. Otherwise it is parsed as a
// literal (string in single or double quotes, boolean, integer).
func resolveSeekValue(value string, params map[string]expr.Value) (expr.Value, error) {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "$") {
		name := value[1:]
		if params != nil {
			if v, ok := params[name]; ok {
				return v, nil
			}
		}
		return expr.Null, nil // unbound parameter resolves to NULL
	}
	// Parse literal: delegate to exec's existing literal parser via a minimal
	// inline implementation (string, bool, integer).
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') {
		return expr.StringValue(value[1 : len(value)-1]), nil
	}
	if value == "true" {
		return expr.BoolValue(true), nil
	}
	if value == "false" {
		return expr.BoolValue(false), nil
	}
	// Try integer.
	var n int64
	if _, err := fmt.Sscan(value, &n); err == nil {
		return expr.IntegerValue(n), nil
	}
	return nil, fmt.Errorf("unsupported seek value %q", value)
}

// resolveSeekParam is [resolveSeekValue] of "$"+name without building that
// string, which cost an allocation per execution of every parameterised seek
// (rmp #3338): the parameter bound to name with its trailing white space
// trimmed — exactly what TrimSpace leaves after the "$" — or NULL when unbound.
func resolveSeekParam(name string, params map[string]expr.Value) expr.Value {
	if v, ok := params[strings.TrimRightFunc(name, unicode.IsSpace)]; ok {
		return v
	}
	return expr.Null
}

// hashStringLookup is satisfied by hash.Index[string].
type hashStringLookup interface {
	LookupAppend(value string, dst []uint64) []uint64
}

// hashStringCardinality is satisfied by hash.Index[string] and exposes the EXACT
// posting count for one key without materialising its ids.
//
// It is separate from [hashStringLookup] so a key-set seek can be cost-gated
// before any posting list is built: the counts of distinct keys on ONE property
// are disjoint — a property holds a single value, so a node matches at most one
// key — which makes their sum the exact cardinality of the merged result. See
// seek_set_plan.go.
type hashStringCardinality interface {
	Cardinality(value string) uint64
}

// hashInt64Lookup is satisfied by hash.Index[int64].
type hashInt64Lookup interface {
	LookupAppend(value int64, dst []uint64) []uint64
}

// hashSeekGuard is what an equality seek over a labelled scan owes its reader:
// the label check (rmp #2423) and, on a snapshot-bound build, the proof that the
// index described the reader's snapshot (rmp #2937). It is passed by value so a
// seek that is declined allocates nothing for it.
type hashSeekGuard struct {
	// admit is the label check of an unguarded build; a snapshot-bound build
	// checks the label through its residual instead.
	admit      func(uint64) bool
	snap       seekSnapshot
	label, key string
	// leaf names every label of a multi-label seek leaf (rmp #2207); the zero
	// value means the leaf required label alone.
	leaf leafLabels
}

// snapshotBound reports whether the seek is built for a reader at a snapshot and
// can fall back to that snapshot's label scan.
func (g *hashSeekGuard) snapshotBound() bool {
	return g.snap.guarded() && g.label != "" && g.key != ""
}

// newHashSeekOp builds the seek operator with or without a residual predicate, so
// the forms are chosen in ONE place and a future seek site cannot silently pick an
// unguarded one (rmp #2423, rmp #2937).
func newHashSeekOp(idx exec.HashLookup, seekVal expr.Value, guard *hashSeekGuard) *exec.NodeByIndexSeek {
	if guard.snapshotBound() {
		return exec.NewNodeByIndexSeekAtSnapshot(idx, seekVal,
			guard.snap.residualFor(guard.label, guard.key, guard.leaf), guard.snap.proof, guard.snap.startTS)
	}
	if guard.admit == nil {
		return exec.NewNodeByIndexSeek(idx, seekVal)
	}
	return exec.NewNodeByIndexSeekAdmitting(idx, seekVal, guard.admit)
}

// tryNewHashSeekGuarded attempts to build a NodeByIndexSeek operator using sub as the
// hash index, guarded by guard. It returns (nil, false) when sub is not a supported hash type, or
// when seekVal's kind is incompatible with the index key type.
//
// The kind gate keeps the index a transparent optimisation: a string parameter
// compared against an int64-keyed property is a type-incompatible equality that
// openCypher evaluates to false. Declining the seek here lets the planner fall
// back to the scan+filter, which yields the same zero-row result a non-indexed
// graph would — rather than building a seek that fails at Init with
// [exec.ErrIndexTypeMismatch].
func tryNewHashSeekGuarded(sub index.Subscriber, seekVal expr.Value, guard *hashSeekGuard) (*exec.NodeByIndexSeek, bool) {
	if guard.snap.paged != nil && guard.label != "" && guard.key != "" {
		return newPagedHashSeek(sub, seekVal, guard)
	}
	if sl, ok := sub.(hashStringLookup); ok {
		if seekVal.Kind() != expr.KindString {
			return nil, false
		}
		return newHashSeekOp(exec.NewStringHashIndex(sl), seekVal, guard), true
	}
	if il, ok := sub.(hashInt64Lookup); ok {
		if seekVal.Kind() != expr.KindInteger {
			return nil, false
		}
		// CONTRACT (#F-CY2): an int64 hash index is a Go-API-only building block —
		// a Cypher CREATE INDEX never builds one (hash indexes are string-keyed;
		// see newBoundNodeHashIndex / projectStringPropValue). Its equality seek is
		// NOT a cross-type numeric superset: openCypher numeric equality is
		// cross-type (5.0 = 5 is true), but this seek returns only nodes whose
		// property is the INTEGER value, and the hash path carries no residual
		// filter. Do NOT wire an int64 hash index for Cypher numeric equality: key
		// it on float64 and keep a residual filter (as the range companion does),
		// or gate this branch to decline cross-type — otherwise a float-valued node
		// equal to an integer seek would be silently dropped.
		return newHashSeekOp(exec.NewInt64HashIndex(il), seekVal, guard), true
	}
	return nil, false
}

// indexedPropKind returns the declared key kind of the hash index that backs
// (label, property), suitable for a [sema.PropTypeResolver]. It tries the
// auto-named "<label>_<property>_hash" index first, then falls back to any
// registered hash index that covers the (label, property) predicate (the same
// coverage gate used by tryAnyHashSeek). ok is false when label is empty — a
// label-less scan has no basis to pick the relevant index — or when no
// covering hash index is found. Only hash indexes carry a Go-typed key the
// engine can map to an expr.Kind; label and btree indexes return (0, false).
func indexedPropKind(idxMgr *index.Manager, label, property string) (expr.Kind, bool) {
	if idxMgr == nil || label == "" || property == "" {
		return 0, false
	}
	wantName := strings.ToLower(label) + "_" + strings.ToLower(property) + "_hash"
	if sub, err := idxMgr.GetIndex(wantName); err == nil && sub.Kind() == "hash" &&
		indexDeclaresNodeKey(sub, label, property) {
		if k, ok := hashIndexKind(sub); ok {
			return k, true
		}
	}
	// Fallback: scan all registered indexes with the same coverage gate used by
	// tryAnyHashSeek. Only runs when label is known, so we cannot pick the wrong
	// index for an unrelated label.
	for _, name := range idxMgr.ListIndexes() {
		sub, err := idxMgr.GetIndex(name)
		if err != nil || sub.Kind() != "hash" || !indexDeclaresNodeKey(sub, label, property) {
			continue
		}
		if k, ok := hashIndexKind(sub); ok {
			return k, true
		}
	}
	return 0, false
}

// distinctValueCounter is satisfied by hash.Index[V]; DistinctValues() reports
// how many distinct keys the index currently holds. Used by [hashIndexKind] to
// defer a string index's key-type determination until it actually holds data.
type distinctValueCounter interface {
	DistinctValues() uint64
}

// hashIndexKind maps a hash index Subscriber to the expr.Kind of its key, by
// the same type assertions tryNewHashSeek uses to bind the seek operator.
//
// A Cypher CREATE INDEX always builds a STRING-keyed hash index regardless of
// the indexed property's actual value type (hash indexes are string-keyed; see
// newBoundNodeHashIndex / projectStringPropValue). So an EMPTY string hash
// index is not an authoritative "this property is String" type signal: it may
// have been created over an empty graph, or over a property that only ever
// holds non-string (e.g. integer) values, which projectStringPropValue never
// indexes. Reporting KindString for such an index wrongly pins a parameter
// compared against that property to String — e.g. an integer property seeded
// after CREATE INDEX on an empty graph then rejects an integer parameter with a
// spurious ParamTypeError (rmp #1983).
//
// The key type is therefore deferred to the first value indexed: a string hash
// index is an authoritative String signal only once it holds at least one
// entry (DistinctValues() > 0), which proves the property actually stores
// string data. An empty string index yields no signal (0, false), so the
// parameter is accepted and the query falls back to scan+filter, returning the
// spec-faithful rows. A populated string index still proves String, so the
// deliberate type-mismatch rejection (TestRun_ParamTypeMismatch_Error) holds.
//
// An int64 hash index is a Go-API-only construct whose key type the caller
// declared explicitly by parameterising hash.Index[int64]; that declaration is
// authoritative independent of the index's current population, so it is not
// gated on emptiness.
func hashIndexKind(sub index.Subscriber) (expr.Kind, bool) {
	if _, ok := sub.(hashStringLookup); ok {
		if dc, ok := sub.(distinctValueCounter); ok && dc.DistinctValues() == 0 {
			return 0, false
		}
		return expr.KindString, true
	}
	if _, ok := sub.(hashInt64Lookup); ok {
		return expr.KindInteger, true
	}
	return 0, false
}

func lpgPropToExpr(pv lpg.PropertyValue) expr.Value {
	switch pv.Kind() {
	case lpg.PropString:
		// A string is a string, whatever its first byte: since rmp #3186 a
		// temporal is a PropTemporal, never a tagged string.
		if s, ok := pv.String(); ok {
			return expr.StringValue(s)
		}
	case lpg.PropTemporal:
		if t, ok := pv.Temporal(); ok {
			return temporalprop.ToExpr(t)
		}
	case lpg.PropPoint:
		if p, ok := pv.Point(); ok {
			return expr.PointValue{SRID: p.SRID, X: p.X, Y: p.Y, Z: p.Z}
		}
	case lpg.PropInt64:
		if i, ok := pv.Int64(); ok {
			return expr.IntegerValue(i)
		}
	case lpg.PropFloat64:
		if f, ok := pv.Float64(); ok {
			return expr.FloatValue(f)
		}
	case lpg.PropBool:
		if b, ok := pv.Bool(); ok {
			return expr.BoolValue(b)
		}
	case lpg.PropList:
		if elems, ok := pv.List(); ok {
			lv := make(expr.ListValue, len(elems))
			for i, elem := range elems {
				lv[i] = lpgPropToExpr(elem)
			}
			return lv
		}
	}
	return expr.Null
}

// buildUnwindOperator builds the physical Unwind operator from the IR node.
//
// When the IR carries a parsed AST expression (p.ListExpr != nil), it is
// evaluated via [expr.Eval] against a row context derived from the current
// schema snapshot. When the evaluated value is a [expr.ListValue] the
// elements are expanded; when it is NULL or any non-list type no rows are
// emitted (openCypher semantics). When p.ListExpr is nil (expression could not
// be parsed), the operator always emits an empty expansion.
func buildUnwindOperator(
	p *ir.Unwind,
	child exec.Operator,
	schema map[string]int,
	walker nodeWalkerIface,
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
) (exec.Operator, error) {
	if p.ListExpr == nil {
		// No AST available — emit nothing for every input row.
		return exec.NewUnwind(child, func(_ exec.Row) (expr.ListValue, error) {
			return nil, nil
		})
	}

	var g *lpg.ReadView[string, float64]
	if lw, ok := walker.(*lpgNodeWalker); ok {
		g = lw.g
	}

	schemaSnap := newRowSchema(copySchema(schema))
	listExpr := p.ListExpr
	capturedParams := params
	capturedReg := reg
	capturedG := g
	capturedBopts := bopts

	// Only the names the list expression reads, as it reads them; its elements
	// escape into the rows, so the evaluation is owned (rmp #3326,
	// [newOwnedExprPlan]).
	unwindPlan := newOwnedExprPlan(schemaSnap, capturedBopts, capturedG, listExpr)

	return exec.NewUnwind(child, func(row exec.Row) (expr.ListValue, error) {
		v, err := evalRowPooledOwned(listExpr, row, unwindPlan, capturedParams, capturedReg)
		if err != nil {
			return nil, err
		}
		if v == expr.Null || v == nil {
			return nil, nil
		}
		lv, ok := v.(expr.ListValue)
		if !ok {
			// Per openCypher: UNWIND on a non-list scalar wraps it in a single-element list.
			return expr.ListValue{v}, nil
		}
		// Each element becomes a row cell, which holds a whole node (rmp #3339).
		return resolveLazyElements(lv), nil
	})
}

// upgradeNodeIDToValue upgrades a row cell from expr.IntegerValue(NodeID) to a
// full expr.NodeValue carrying labels and properties. The upgrade fires only
// when v is an expr.IntegerValue, g is non-nil, and the mapper resolves the
// integer to a known natural key — i.e. only when the row cell genuinely
// references a graph node. In every other case (nil graph, non-IntegerValue,
// IntegerValue that is not a NodeID such as a literal-integer projection or a
// relationship edge ID) the value is returned unchanged so callers can rely on
// "value-passthrough unless we can prove it's a node".
//
// What forces the WHOLE node (rmp #2732). Every caller reaching this function
// holds a value that can escape into a result row or a retained structure —
// a bare `RETURN n`, collect(n) off a pinned read (on one, its list holds lazy
// nodes, which call this when observed: lazy_node_list.go), a grouping key
// `WITH n, count(*)` that is emitted downstream, properties(n) — or comes from
// a closure that analysed no expression. A reader that needs only some of the
// node never arrives here: scalar reads (n.k, n:L) take the lazy
// [upgradeNodeIDToValuePartial] path, field extractors (id/labels/keys) take
// [buildPartialNodeValueForFn], and an identity-only consumer
// (count(DISTINCT n)) binds the raw id through nodeScalarUse.nodeRefOnly.
// Because the value is self-describing and carries no reference to the read
// view, it must be complete when built. A row cell never defers it; only an
// element of a collect() list on a pinned read does, as a detached lazy node
// that every whole-node consumer resolves through this function (rmp #3339,
// lazy_node_list.go). The one remaining
// avoidable cost — re-materialising a grouping key once per input row — is
// bounded to once per run of equal ids by [newAggregationNodeKeyEval]. On a
// pinned read, a WITH item or a grouping key whose rows another projection reads
// does not reach here at all: it carries the node as its id (rmp #3326,
// node_id_carry.go), and the reader that needs the whole node calls this.
//
// Relationships are not upgraded here. The engine emits a relationship as three
// separate IntegerValue columns (srcID, edgeID, dstID) and the schema carries
// no per-column kind information, so RelationshipValue construction needs
// schema-level type metadata that this helper deliberately does not touch.
func upgradeNodeIDToValue(v expr.Value, g *lpg.ReadView[string, float64]) expr.Value {
	if g == nil {
		return v
	}
	ps := pagedOf(g)
	// Paged engine (task 3452): existence at the snapshot gates identity.
	return pagedUpgradeNodeID(ps, v)
}

// nodeScalarUse records, for a single bound node variable, the minimal set of
// node state a read-only expression actually dereferences. It drives the lazy /
// partial node-materialisation fast path in [buildRowCtx]: instead of eagerly
// copying every property and label of the node into a row value, only the
// statically-named scalar pieces are loaded.
//
// keys holds the literal property keys read via `n.key` or `n["key"]`.
// needsLabels is set when a label predicate `n:Label` or a label-reading
// construct touches the node. needsWholeNode is the fail-safe escape hatch: it
// is set for ANY use of the variable that is not a provably-scalar access (a
// bare reference, a dynamic subscript `n[$k]`, passing `n` to a function such
// as properties()/keys()/labels(), node identity equality, etc.). When
// needsWholeNode is true the variable falls back to full eager materialisation,
// so correctness is never traded for the allocation win.
type nodeScalarUse struct {
	keys map[string]struct{}
	// presenceKeys holds property keys read ONLY as the direct operand of an
	// `IS NULL` / `IS NOT NULL` predicate and nowhere else in the expression.
	// Such a key needs only a presence answer, not the value, so the
	// relationship materialisation path (#1638) resolves it via
	// lpg.Graph.EdgeHasProperty (a kind-gated storage presence check) and places
	// a non-null placeholder under the key INSTEAD of fetching the value. A key
	// that ALSO appears as a value use (comparison, function arg, arithmetic,
	// bare `v.k`, …) is value-needed and is dropped from presenceKeys after the
	// walk (the C1 invariant in [analyseNodeScalarUse]), so the two sets are
	// always disjoint. presenceKeys is consulted only for relationship variables
	// today; for node variables it is harmless (the node path ignores it).
	presenceKeys map[string]struct{}
	// presenceKeyOrder and presenceMaps intern the presence path's answer (rmp
	// #2386). The map that path returns holds one constant placeholder per
	// PRESENT key, so for a fixed key set there are only 2^N distinct answers —
	// yet the row path allocated a fresh map for each row to express one of them.
	// Measured on examples/26 at 20k users: 2.00 GB over 6 511 214 calls, about
	// 330 B allocated to deliver a boolean, 6.1% of that run's total allocation.
	//
	// Both are built ONCE, at the end of [analyseNodeScalarUse], and are read-only
	// afterwards, which is what makes them safe to hand to concurrent row workers
	// without synchronisation. presenceKeyOrder fixes the bit position of each key
	// (map iteration order is random and could not index a table); presenceMaps is
	// indexed by the resulting present-set mask, and presenceMaps[0] is nil — the
	// same absent-map the per-row build returned when no key was present.
	//
	// Both are nil when the key set is empty or larger than
	// [presenceInternMaxKeys], in which case the per-row build is used unchanged.
	// The bound is what keeps the table from growing exponentially on a
	// pathological predicate.
	presenceKeyOrder []string
	presenceMaps     []expr.MapValue
	// needsLabels is set by a label predicate `n:Label` or other label-MEMBERSHIP
	// reader. It is satisfied by the lazy on-demand path (a [expr.LazyNodeValue]
	// answers HasLabel without enumerating the full label set), so it does NOT by
	// itself force a concrete node value.
	needsLabels bool
	// The five flags below classify a bound variable used ONLY as the bare
	// argument of a field-extractor function (#1659). Each names the single piece
	// of entity state that function reads, so the materialisation path can build a
	// minimal entity value (skipping the property map, and every unrelated bound
	// variable in scope) while the function still extracts the same scalar/list it
	// always did. They are the projection-safe analogue of needsWholeNode: the
	// function returns a fresh scalar/list/NodeValue-by-id, so the partial entity
	// value itself never escapes into a result row (see [analyseNodeScalarUse] and
	// [buildPartialNodeValueForFn]).
	//
	// needsIDOnly  — id(x)/elementId(x): reads only x.ID. The id already sits in
	//                the row as an IntegerValue, but fnID/fnElementId type-switch on
	//                a Node/Relationship value, so a minimal entity (ID only, no
	//                labels, no properties) must be boxed. A bare variable that is
	//                an operand of `=` / `<>` sets it too (rmp #3319): node,
	//                relationship and path equality compare IDs only, so the boxed
	//                minimal entity answers exactly as the complete one, while a
	//                raw id would not (IntegerValue equals a FloatValue of the
	//                same magnitude; a NodeValue does not).
	// needsType    — type(r): reads only r.Type (already built cheaply by
	//                [buildRelationshipValueFromRow]); the property map is skipped.
	// needsEndpoint— startNode(r)/endNode(r): reads only r.StartID / r.EndID; the
	//                property map is skipped.
	// needsLabelList— labels(n): reads the full node label LIST (not a membership
	//                test), so unlike needsLabels it forces a concrete NodeValue
	//                carrying Labels; the property map is skipped.
	// needsKeyNames— keys(x): reads only the property KEY set, never the values, so
	//                the key-only placeholder map is built and value boxing skipped.
	needsIDOnly bool
	// identityCmp and idExtract record which use set needsIDOnly: a bare
	// operand of `=` / `<>` (identityCmp) or the argument of id() /
	// elementId() (idExtract), which type-switch on a concrete entity. A node
	// read only through identityCmp is bound, on the pooled predicate path, to
	// a lazy node from the row arena instead of a boxed minimal NodeValue
	// ([nodeScalarUse.identityOnly]).
	identityCmp    bool
	idExtract      bool
	needsType      bool
	needsEndpoint  bool
	needsLabelList bool
	needsKeyNames  bool
	needsWholeNode bool
	// pathLengthOnly is set, together with needsWholeNode, on a variable whose
	// ONLY use is as the bare argument of length() (rmp #3335). The two path
	// reconstructions of [populateRowCtx] then bind a path that carries only its
	// number of relationships ([pathLengthOnlyValue]); every other binding of the
	// name — a node, a relationship, a list — keeps needsWholeNode and is built as
	// before.
	pathLengthOnly bool
	// keyReads counts the property reads of the variable the expression spells
	// (n.k, n["k"], n.k IS NULL), and prefetchKeys — set by
	// [nodeScalarUse.finishPrefetch] when there are at least two — is the sorted
	// set of keys they read (rmp #3336). A lazy node drawn from a pooled arena
	// then reads all of them in one snapshot call ([nodePropPrefetch]). Read-only
	// once the analysis returns.
	keyReads     int
	prefetchKeys []string
	// nodeRefOnly is set by [analyseNodeScalarUse] for a variable read only for
	// its identity by a subquery body (rmp #3198), whose seed row carries the id,
	// or as a node element of a pattern predicate (rmp #3319), which reads only
	// the node's id ([nodeIDFromValue]).
	// The aggregation builder also sets it, together with needsWholeNode, on a
	// use it constructs for a bare
	// variable whose consumer needs a plain node binding only as a REFERENCE —
	// the argument of count(DISTINCT x), which reads identity alone, and a
	// grouping key that [newAggregationNodeKeyEval] materialises itself (rmp
	// #2732). [populateRowCtx] then binds a plain node variable to its raw row
	// cell instead of calling [upgradeNodeIDToValue]. needsWholeNode stays set so
	// every other consumer of the use — the relationship and path reconstructions
	// above the node branch — keeps building the whole entity exactly as before.
	nodeRefOnly bool
}

// hasScalarFnNeed reports whether the variable is touched by at least one
// field-extractor function (#1659). When true (and needsWholeNode is false) the
// node materialisation path builds a concrete partial [expr.NodeValue] carrying
// only the requested fields instead of a lazy value, because the extractor
// functions (fnLabels/fnKeys/fnID) type-switch on a concrete Node/Relationship.
func (u *nodeScalarUse) hasScalarFnNeed() bool {
	return u.needsIDOnly || u.needsType || u.needsEndpoint || u.needsLabelList || u.needsKeyNames
}

// identityOnly reports whether the expression reads the variable only as a bare
// operand of `=` / `<>` (rmp #3319). Such an operand is read only through
// Equal, and [expr.LazyNodeValue.Equal] answers exactly as [expr.NodeValue.Equal]
// for every operand kind (node, lazy node, integer id, anything else, null), so
// a lazy node drawn from the pooled row arena replaces the boxed minimal
// NodeValue, whose interface conversion allocated once per operand per row
// (sprint 382 task 3484, FINDING 5411: two allocations per row of the
// triangle query's closing-node filter).
func (u *nodeScalarUse) identityOnly() bool {
	return u.identityCmp && !u.idExtract && !u.needsWholeNode && !u.needsLabels &&
		!u.needsType && !u.needsEndpoint && !u.needsLabelList && !u.needsKeyNames &&
		len(u.keys) == 0 && len(u.presenceKeys) == 0
}

// analyseNodeScalarUse walks a read-only expression and classifies how each
// variable it references is used, returning a per-variable map. The analysis is
// deliberately conservative: it whitelists the small set of provably-scalar
// access shapes and marks every other use as needsWholeNode. A nil expression
// yields an empty map. The result is consumed by [buildRowCtx] to decide, per
// node-bound column, whether a partial node value suffices.
//
// Robustness is the priority over coverage: the walk recurses only through an
// explicit allowlist of composite expression kinds. Any kind outside that set
// — comprehensions, pattern expressions, reduce, map projection — sets a
// bailout flag, which forces the caller to fall back to full eager
// materialisation for every variable. This guarantees the analysis can never
// silently miss a non-scalar use of a node variable (which would be a
// correctness bug); a new AST node type added later defaults to the safe path.
//
// An EXISTS / COUNT / COLLECT subquery is on the allowlist since rmp #3198; its
// body is classified by [analyseSubqueryBodyUse], which still bails on the body
// shapes that can name an outer variable without spelling it.
//
// A pattern predicate (`WHERE (a)-[:K]->(b)`) and a node/relationship identity
// comparison (`a = b`, the Selection every expand-into hop carries) are on it
// since rmp #3319; see [analysePatternPredicateUse] and the `=` / `<>` case
// below. Before, the first bailed and the second marked both operands
// needsWholeNode, so either one materialised every property of the row's nodes.
//
// The analysis must only be applied to a single read-only expression evaluated
// inside the query's pinned visibility barrier (the WHERE predicate and the
// SET/DELETE value/target evaluators). It must never gate the materialisation
// of a value that escapes into a result row, because a partially-filled node
// value would serialise a truncated property map to the caller.
//
// Presence-only keys (#1638): a property read ONLY as the direct operand of an
// `IS NULL` / `IS NOT NULL` predicate is recorded in presenceKeys rather than
// keys, so the relationship path can answer it from a storage presence check
// without materialising the value. The C1 invariant — a key that is also a
// value use must be value-needed — is enforced after the walk by subtracting
// keys from presenceKeys per variable, guaranteeing the two sets are disjoint.
// This is safe in BOTH the predicate and the scalar-projection caller: the only
// reader of the placeholder collapses it to IsNull(placeholder)==false, so only
// the derived boolean ever escapes into a row, never the placeholder itself.
func analyseNodeScalarUse(e ast.Expression) (uses map[string]*nodeScalarUse, bailout bool) {
	uses = map[string]*nodeScalarUse{}
	// subqIdentity collects the names a subquery body (rmp #3198) or a pattern
	// predicate (rmp #3319) reads only for their identity, true for a name a
	// subquery body EXPRESSION reads (a property receiver); nil until the walk
	// meets a subquery or a pattern.
	var subqIdentity map[string]bool
	// lengthUse collects the names read as the bare argument of length() (rmp
	// #3335); nil until the walk meets one.
	var lengthUse map[string]struct{}
	get := func(name string) *nodeScalarUse {
		u, ok := uses[name]
		if !ok {
			u = &nodeScalarUse{keys: map[string]struct{}{}, presenceKeys: map[string]struct{}{}}
			uses[name] = u
		}
		return u
	}

	var walk func(x ast.Expression)
	walk = func(x ast.Expression) {
		if bailout {
			return
		}
		switch v := x.(type) {
		case nil:
			return
		case *ast.Variable:
			// A bare variable reference that was not consumed by a scalar
			// accessor above forces full materialisation.
			get(v.Name).needsWholeNode = true
		case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral,
			*ast.BoolLiteral, *ast.NullLiteral, *ast.OverflowIntLit,
			*ast.StarLiteral, *ast.Parameter:
			// Scalar leaves: never reference a bound node.
			return
		case *ast.Property:
			if rv, ok := v.Receiver.(*ast.Variable); ok {
				u := get(rv.Name)
				u.keys[v.Key] = struct{}{}
				u.keyReads++
				return
			}
			walk(v.Receiver)
		case *ast.LabelPredicate:
			if rv, ok := v.Receiver.(*ast.Variable); ok {
				get(rv.Name).needsLabels = true
				return
			}
			walk(v.Receiver)
		case *ast.SubscriptExpr:
			// n["literal"] is a scalar property access; any other index
			// (dynamic key, parameter, computed expression) cannot be
			// statically resolved, so the whole node is required.
			if rv, ok := v.Expr.(*ast.Variable); ok {
				if sl, ok := v.Index.(*ast.StringLiteral); ok {
					u := get(rv.Name)
					u.keys[sl.Value] = struct{}{}
					u.keyReads++
					return
				}
			}
			walk(v.Expr)
			walk(v.Index)
		case *ast.SliceExpr:
			walk(v.Expr)
			walk(v.From)
			walk(v.To)
		case *ast.BinaryOp:
			if v.Operator == "=" || v.Operator == "<>" {
				// Identity comparison (rmp #3319): a bare operand is read only
				// through Equal, which compares entities by ID. needsIDOnly binds
				// it as a minimal boxed entity, never as a raw id: see the field.
				for _, op := range [2]ast.Expression{v.Left, v.Right} {
					if rv, ok := op.(*ast.Variable); ok {
						u := get(rv.Name)
						u.needsIDOnly, u.identityCmp = true, true
						continue
					}
					walk(op)
				}
				return
			}
			walk(v.Left)
			walk(v.Right)
		case *ast.UnaryOp:
			// Presence-only fast path (#1638): `v.k IS NULL` / `v.k IS NOT NULL`
			// with a DIRECT property operand on a bound variable needs only a
			// presence answer, not the value. Record it in presenceKeys and do
			// NOT descend into the operand (which would record keys[k] as a value
			// use). Any other operator, or any operand shape other than a direct
			// v.k (a subscript v["k"], a nested expression, etc.), falls through
			// to the ordinary value walk. The C1 reconciliation after the walk
			// drops k from presenceKeys if it also appears as a value use, so a
			// later `v.k > x` elsewhere in the predicate still forces the value.
			if v.Operator == "IS NULL" || v.Operator == "IS NOT NULL" {
				if p, ok := v.Operand.(*ast.Property); ok {
					if rv, ok := p.Receiver.(*ast.Variable); ok {
						u := get(rv.Name)
						u.presenceKeys[p.Key] = struct{}{}
						u.keyReads++
						return
					}
				}
				// A bare variable tested for null (rmp #3335; `WHERE d IS NOT
				// NULL` over a CASE result carried as an id) reads no state of
				// the entity: a plain node's raw cell is null exactly when the
				// materialised node is. Recorded like a pattern predicate's
				// identity read, so it binds the raw cell when nothing else in
				// the expression needs the node.
				if rv, ok := v.Operand.(*ast.Variable); ok {
					get(rv.Name)
					if subqIdentity == nil {
						subqIdentity = map[string]bool{}
					}
					if _, seen := subqIdentity[rv.Name]; !seen {
						subqIdentity[rv.Name] = false
					}
					return
				}
			}
			walk(v.Operand)
		case *ast.FunctionInvocation:
			// Field-extractor fast path (#1659): a function whose sole argument is
			// a bare bound variable and which reads only one piece of entity state
			// (id/type/labels/keys/startNode/endNode) records that specific need
			// instead of letting the bare *ast.Variable below mark the whole entity
			// as needsWholeNode. properties() is deliberately NOT in this set — it
			// returns the entity's full property map, which must be materialised in
			// full, so it falls through to the bare-variable needsWholeNode path.
			if classifyFieldExtractor(v, get) {
				return
			}
			// length(<bare variable>) (rmp #3335): recorded, and resolved after
			// the walk — see lengthUse below.
			if name, ok := lengthArgVariable(v); ok {
				get(name)
				if lengthUse == nil {
					lengthUse = map[string]struct{}{}
				}
				lengthUse[name] = struct{}{}
				return
			}
			for _, a := range v.Args {
				walk(a)
			}
		case *ast.ListLiteral:
			for _, el := range v.Elements {
				walk(el)
			}
		case *ast.MapLiteral:
			for _, val := range v.Values {
				walk(val)
			}
		case *ast.CaseExpression:
			walk(v.Subject)
			for _, alt := range v.Alternatives {
				walk(alt.Condition)
				walk(alt.Consequent)
			}
			walk(v.ElseExpr)
		case *ast.ExistsSubquery, *ast.CountSubquery, *ast.CollectSubquery:
			// rmp #3198: a subquery body is analysed rather than bailed on. See
			// [analyseSubqueryBodyUse] for the classification.
			if subqIdentity == nil {
				subqIdentity = map[string]bool{}
			}
			if !analyseSubqueryBodyUse(v, subqIdentity, get) {
				bailout = true
			}
		case *ast.PathPattern, *ast.PatternComprehension:
			// rmp #3319: a pattern predicate is analysed rather than bailed on;
			// rmp #3326: so is a pattern comprehension. See
			// [analysePatternPredicateUse] and [analysePatternComprehensionUse].
			if subqIdentity == nil {
				subqIdentity = map[string]bool{}
			}
			if !analysePatternUse(v, subqIdentity, get, walk) {
				bailout = true
			}
		default:
			// Unknown / complex kind (list comprehension, reduce, map
			// projection, or a future node type): bail to the safe eager path
			// rather than risk missing a non-scalar use. The eager path loads
			// only the names the expression can read ([nodeRefsUse], rmp #3326).
			bailout = true
		}
	}
	walk(e)
	resolveDeferredUses(get, lengthUse, subqIdentity)
	// C1 reconciliation (#1638): a key recorded BOTH as a value use (keys) and a
	// presence use (presenceKeys) is value-needed — e.g. `r.k IS NOT NULL AND
	// r.k > x` reads k as both. Drop every such key from presenceKeys so the two
	// sets are disjoint and the relationship path never substitutes a placeholder
	// for a key whose actual value the expression also dereferences.
	for _, u := range uses {
		u.finishPrefetch()
		if len(u.presenceKeys) == 0 {
			continue
		}
		for k := range u.presenceKeys {
			if _, alsoValue := u.keys[k]; alsoValue {
				delete(u.presenceKeys, k)
			}
		}
		u.internPresenceMaps()
	}
	return uses, bailout
}

// resolveDeferredUses settles, after [analyseNodeScalarUse]'s walk, the uses the
// walk only recorded: the arguments of length() (rmp #3335) and the identity
// reads of subquery bodies, pattern predicates and null tests (rmp #3198,
// #3319, #3335). Split out of the walk to keep its complexity in bounds.
func resolveDeferredUses(get func(string) *nodeScalarUse, lengthUse map[string]struct{}, subqIdentity map[string]bool) {
	// rmp #3335: a variable read only as the argument of length() is bound as a
	// length-only path when it is a path ([pathLengthOnlyValue]); every other
	// binding of it, and a variable with any other use, is loaded whole, as a
	// bare reference always was. Resolved BEFORE the identity reads below, so a
	// variable that is both measured and null-tested is never bound as a raw id.
	for name := range lengthUse {
		u := get(name)
		if u.otherwiseUnused() {
			if _, identity := subqIdentity[name]; !identity {
				u.pathLengthOnly = true
			}
		}
		u.needsWholeNode = true
	}
	// rmp #3198: a variable a subquery body reads only for its identity, and that
	// nothing else in the expression needs, binds its raw node id. The seed of the
	// subquery's inner pipeline is the id ([downgradeForRow]), and a pattern
	// predicate reads a bound node through [nodeIDFromValue] alone (rmp #3319), so
	// materialising the node would be pure waste. needsWholeNode stays set alongside nodeRefOnly, as
	// the aggregation builder sets it (rmp #2732): every non-plain-node binding of
	// the name — a relationship, a path — is still built in full, and only the
	// plain-node branch of [populateRowCtx] honours nodeRefOnly.
	//
	// A name a body expression reads (`r.w`) that the outer expression ALSO
	// needs is loaded in full rather than lazily (rmp #3202): the seed keeps a
	// relationship such a body reads as its value, and a lazy relationship may
	// be drawn from a pooled arena that is recycled after the row.
	for name, inExpr := range subqIdentity {
		u := get(name)
		switch {
		case u.otherwiseUnused():
			u.needsWholeNode = true
			u.nodeRefOnly = true
		case inExpr:
			u.needsWholeNode = true
		}
	}
}

// otherwiseUnused reports whether the walk recorded no read of the variable at
// all: no whole-node use, no property, presence, label or field-extractor read.
func (u *nodeScalarUse) otherwiseUnused() bool {
	return !u.needsWholeNode && len(u.keys) == 0 && len(u.presenceKeys) == 0 &&
		!u.needsLabels && !u.hasScalarFnNeed()
}

// finishPrefetch sets prefetchKeys from keyReads and the key sets: the sorted
// union of keys and presenceKeys when the expression reads the variable's
// properties at all, nil otherwise (rmp #3336). Two or more reads are served by
// one batch read. A single read is served by a batch of one key, read on first
// use through the slot's position memo (rmp #3346): the shared resolver would
// resolve the key's interned id and binary-search a wide bag on every row.
func (u *nodeScalarUse) finishPrefetch() {
	u.prefetchKeys = nil
	if u.keyReads < 1 || len(u.keys)+len(u.presenceKeys) == 0 {
		return
	}
	ks := make([]string, 0, len(u.keys)+len(u.presenceKeys))
	for k := range u.keys {
		ks = append(ks, k)
	}
	for k := range u.presenceKeys {
		if _, dup := u.keys[k]; !dup {
			ks = append(ks, k)
		}
	}
	slices.Sort(ks)
	u.prefetchKeys = ks
}

// presenceInternMaxKeys bounds the interned presence table at 2^4 = 16 maps per
// variable. One presence key is the shape that occurs in practice (`WHERE
// r.k IS NOT NULL`); the bound exists so a predicate naming many presence-only
// keys falls back to the per-row build instead of materialising an exponential
// table.
const presenceInternMaxKeys = 4

// internPresenceMaps precomputes every answer the presence path can return for
// this variable, so the row path can select one instead of allocating one.
//
// It must run AFTER the C1 reconciliation above has removed the keys that are
// also value uses, because the table is indexed by the final key set. It is the
// only writer of presenceKeyOrder/presenceMaps; every later reader is read-only,
// which is what makes the shared maps safe under the concurrent row workers a
// parallel scan creates.
func (u *nodeScalarUse) internPresenceMaps() {
	n := len(u.presenceKeys)
	if n == 0 || n > presenceInternMaxKeys {
		return
	}
	u.presenceKeyOrder = make([]string, 0, n)
	for k := range u.presenceKeys {
		u.presenceKeyOrder = append(u.presenceKeyOrder, k)
	}
	// Sorted so the bit positions are stable for a given key set rather than
	// dependent on map iteration order.
	slices.Sort(u.presenceKeyOrder)

	u.presenceMaps = make([]expr.MapValue, 1<<n)
	for mask := 1; mask < 1<<n; mask++ {
		m := make(expr.MapValue, n)
		for i, k := range u.presenceKeyOrder {
			if mask&(1<<i) != 0 {
				m[k] = relPresencePlaceholder
			}
		}
		u.presenceMaps[mask] = m
	}
	// presenceMaps[0] stays nil: the per-row build returned an absent map when no
	// key was present, and box-at-sink must keep seeing exactly that.
}

// lengthArgVariable reports the variable of a call length(<bare variable>): a
// single-argument, non-DISTINCT, non-namespaced call of length.
func lengthArgVariable(v *ast.FunctionInvocation) (string, bool) {
	if len(v.Namespace) != 0 || v.Distinct || v.CountStar || len(v.Args) != 1 || !strings.EqualFold(v.Name, "length") {
		return "", false
	}
	rv, ok := v.Args[0].(*ast.Variable)
	if !ok {
		return "", false
	}
	return rv.Name, true
}

// classifyFieldExtractor recognises a call of the form f(<bare variable>) where
// f reads exactly one piece of entity state, and records that specific minimal
// need on the variable's [nodeScalarUse] via get. It returns true when it has
// fully accounted for the call (so the caller must NOT also recurse into the
// argument, which would re-classify the bare variable as needsWholeNode).
//
// The recognised functions, the openCypher-verified field each reads, and the
// flag set (see the field comments on [nodeScalarUse]):
//
//	id, elementId      → x.ID            → needsIDOnly
//	type               → r.Type          → needsType
//	startNode, endNode → r.StartID/EndID → needsEndpoint
//	labels             → n.Labels (list) → needsLabelList
//	keys               → property keys   → needsKeyNames
//
// properties() is intentionally absent: it returns the whole property map and so
// must keep full materialisation (needsWholeNode), which the caller's fallback
// recursion supplies. The call is recognised ONLY for arity 1 with a bare
// *ast.Variable operand; any other shape (a computed argument, extra arguments,
// a nested accessor) returns false and falls through to the conservative walk.
//
// Soundness for the escaping projection path: every listed function returns a
// fresh scalar, list, or NodeValue-built-from-an-id — never the argument entity
// itself — so the minimal partial entity placed in the RowContext is read by the
// function and discarded; only the extracted value escapes into a result row.
func classifyFieldExtractor(v *ast.FunctionInvocation, get func(string) *nodeScalarUse) bool {
	// Only a bare, single-argument, non-DISTINCT, non-namespaced call matches:
	// a namespaced call (apoc.id, …) is a different function, and DISTINCT /
	// COUNT(*) are not field extractors.
	if len(v.Namespace) != 0 || v.Distinct || v.CountStar || len(v.Args) != 1 {
		return false
	}
	rv, ok := v.Args[0].(*ast.Variable)
	if !ok {
		return false
	}
	switch strings.ToLower(v.Name) {
	case "id", "elementid":
		u := get(rv.Name)
		u.needsIDOnly, u.idExtract = true, true
	case "type":
		get(rv.Name).needsType = true
	case "startnode", "endnode":
		get(rv.Name).needsEndpoint = true
	case "labels":
		get(rv.Name).needsLabelList = true
	case "keys":
		get(rv.Name).needsKeyNames = true
	default:
		return false
	}
	return true
}

// analysePatternPredicateUse records, for [analyseNodeScalarUse], how the pattern
// predicate pp (`WHERE (a)-[:K]->(b)`) uses each name it mentions (rmp #3319). It
// returns false for a shape it does not classify, and the caller then bails to the
// eager path.
//
// The classification follows what [patternEvaluator.EvalPattern] reads from the
// row:
//
//   - IDENTITY — a node element's variable. The evaluator reads a bound node only
//     through [nodeIDFromValue], which accepts the raw id, the lazy node and the
//     complete node alike, so the name goes into identity and the caller binds
//     its raw id when nothing else in the expression needs the node.
//   - ENTITY — a relationship element's variable and a path variable. The
//     evaluator reads a bound relationship as a value ([relIdentity] and the
//     bound list of a variable-length hop), so it sets needsWholeNode and is
//     loaded in full, as before.
//   - The property maps of the elements are expressions evaluated against the
//     row ([patternEvaluator.resolveNodeProps], [patternEvaluator.resolveStep]),
//     so they are walked like any other operand.
//
// A shortestPath / allShortestPaths wrapper is not a predicate shape and bails.
func analysePatternPredicateUse(pp *ast.PathPattern, identity map[string]bool, get func(string) *nodeScalarUse, walk func(ast.Expression)) bool {
	if pp.Shortest != ast.ShortestNone {
		return false
	}
	if pp.Variable != nil {
		get(*pp.Variable).needsWholeNode = true
	}
	for el := pp.Head; el != nil; el = el.Next {
		if r := el.Relationship; r != nil {
			if r.Variable != nil {
				get(*r.Variable).needsWholeNode = true
			}
			walk(r.Properties)
		}
		if n := el.Node; n != nil {
			if n.Variable != nil {
				get(*n.Variable)
				if _, seen := identity[*n.Variable]; !seen {
					identity[*n.Variable] = false
				}
			}
			walk(n.Properties)
		}
	}
	return true
}

// analysePatternUse dispatches a pattern predicate or a pattern comprehension
// to its classifier; it returns false for any other expression.
func analysePatternUse(x ast.Expression, identity map[string]bool, get func(string) *nodeScalarUse, walk func(ast.Expression)) bool {
	switch v := x.(type) {
	case *ast.PathPattern:
		return analysePatternPredicateUse(v, identity, get, walk)
	case *ast.PatternComprehension:
		return analysePatternComprehensionUse(v, identity, get, walk)
	}
	return false
}

// analysePatternComprehensionUse records, for [analyseNodeScalarUse], how the
// pattern comprehension pc uses each name it mentions (rmp #3326): its pattern as
// [analysePatternPredicateUse] classifies a pattern predicate, its path variable
// as a whole use, and its WHERE and projection through walk. It returns false
// for a shape it does not classify.
//
// A comprehension is enumerated by the same matcher as a pattern predicate
// ([patternEvaluator.EvalPatternComp], and [patternEvaluator.CountPatternComp]
// for a degree), which reads a bound node of the pattern only through
// [nodeIDFromValue]. Its WHERE and projection are evaluated against the row
// extended with the pattern's new variables, so an outer variable they name is
// loaded as they read it, and a pattern variable they name is marked whole —
// which loads it only if the row binds it.
func analysePatternComprehensionUse(pc *ast.PatternComprehension, identity map[string]bool, get func(string) *nodeScalarUse, walk func(ast.Expression)) bool {
	if pc.Pattern == nil || !analysePatternPredicateUse(pc.Pattern, identity, get, walk) {
		return false
	}
	if pc.Variable != nil {
		get(*pc.Variable).needsWholeNode = true
	}
	walk(pc.Predicate)
	walk(pc.Projection)
	return true
}

// lazyNodeResolver adapts an *lpg.Graph to [expr.NodeResolver], translating the
// storage-layer property value to the runtime expr form on demand. One instance
// is created per query build (see [buildOpts.nodeResolver]) and shared across
// every row and every lazily-materialised node column, so the lazy fast path
// pays no per-row resolver allocation.
//
// Each lookup acquires the relevant property / label shard read lock for the
// duration of that single attribute fetch, observing the same consistent
// snapshot the eager materialiser would; the returned value aliases no
// graph-internal mutable state.
type lazyNodeResolver struct {
	g *lpg.ReadView[string, float64]
}

// NodeProperty implements [expr.NodeResolver]. A missing key returns (nil,
// false); the caller maps that to Null.
func (r lazyNodeResolver) NodeProperty(id uint64, key string) (expr.Value, bool) {
	pv, ok := r.g.NodePropertyByID(graph.NodeID(id), key)
	if !ok {
		return nil, false
	}
	return lpgPropToExpr(pv), true
}

// NodeDateProperty implements the evaluator's unboxed Date read (rmp #3330; see
// expr's nodeDateReader): the day count of a Date stored under key, read through
// [lpg.ReadView.NodePropertyScalarByID] at the same instant and with the same
// visibility as [lazyNodeResolver.NodeProperty], without boxing it.
func (r lazyNodeResolver) NodeDateProperty(id uint64, key string) (days int64, isDate, present bool) {
	sv, ok := r.g.NodePropertyScalarByID(graph.NodeID(id), key)
	if !ok {
		return 0, false, false
	}
	days, isDate = scalarseam.DateDays(sv)
	return days, isDate, true
}

// HasNodeLabel implements [expr.NodeResolver] with an allocation-free,
// NodeID-keyed membership test.
func (r lazyNodeResolver) HasNodeLabel(id uint64, label string) bool {
	return r.g.HasNodeLabelByID(graph.NodeID(id), label)
}

// lazyResolver returns the per-build [expr.NodeResolver] for g, creating and
// caching it on bopts on first use. When bopts is nil (call sites that build a
// RowContext without a buildOpts) a fresh per-call resolver is returned; this
// is the cold path and never the per-row hot path, which always carries bopts.
func lazyResolver(bopts *buildOpts, g *lpg.ReadView[string, float64]) expr.NodeResolver {
	if bopts == nil {
		return newLazyNodeResolver(g)
	}
	if bopts.nodeResolver == nil {
		bopts.nodeResolver = newLazyNodeResolver(g)
	}
	return bopts.nodeResolver
}

// newLazyNodeResolver returns the node resolver of g: the paged resolver on the
// paged engine (task 3452), the view's otherwise.
func newLazyNodeResolver(g *lpg.ReadView[string, float64]) expr.NodeResolver {
	ps := pagedOf(g)
	return pagedNodeResolver{ps: ps}
}

// upgradeNodeIDToValuePartial is the lazy counterpart of [upgradeNodeIDToValue].
// Instead of eagerly copying the node's touched properties into a fresh
// [expr.MapValue] and boxing a full [expr.NodeValue] per row, it produces an
// [expr.LazyNodeValue] that carries only the node ID plus a shared
// [expr.NodeResolver] and reads each touched scalar (n.key, n["key"], n:Label)
// directly from storage when the evaluator dereferences it. This removes the
// per-row property-map allocation and shrinks the boxed value to a single small
// struct.
//
// It is only sound for a value that does not escape the query's pinned
// visibility barrier — see [analyseNodeScalarUse]. When use.needsWholeNode is
// set the call degrades to the full eager upgrade so constructs such as
// properties(n)/keys(n)/labels(n) and node identity always observe the complete
// node. v is returned unchanged when it is not a resolved NodeID, matching the
// value-passthrough contract of [upgradeNodeIDToValue].
//
// A node deleted earlier in the same statement is never a bare NodeID in a row
// (the DELETE operator stamps it as a Deleted [expr.NodeValue] carrying a frozen
// property snapshot), so it never reaches the IntegerValue branch here and the
// DeletedEntityAccess contract is preserved by construction.
// When arena is non-nil it is the pooled-RowContext lifecycle (the non-escaping
// path), and the lazy node is drawn from its reusable struct arena instead of a
// fresh per-row allocation (#1697); the borrowed node is valid only until the
// arena is released and must not escape the row. arena is nil on every escaping
// / eager caller, which allocates a fresh struct exactly as before.
func upgradeNodeIDToValuePartial(v expr.Value, g *lpg.ReadView[string, float64], use *nodeScalarUse, bopts *buildOpts, arena *pooledRowCtx) expr.Value {
	if g == nil || use == nil || use.needsWholeNode {
		return upgradeNodeIDToValue(v, g)
	}
	iv, ok := v.(expr.IntegerValue)
	if !ok {
		return v
	}
	id := graph.NodeID(iv)
	ps := pagedOf(g)
	// Paged engine (task 3452): a lazy node over the paged resolver; the
	// batch prefetch reads the old engine's property stream and is not used.
	if iv < 0 || !pagedNodeExists(ps, id) {
		return v
	}
	if arena != nil {
		return arena.borrowLazy(uint64(id), lazyResolver(bopts, g))
	}
	return expr.NewLazyNodeValue(uint64(id), lazyResolver(bopts, g))
}

// nodeKeyNamesPlaceholder is the non-null sentinel stamped under each property
// key of a node materialised solely to answer keys(n) (#1659). fnKeys reads only
// the map's KEY set, never a value, so the placeholder is never observed as a
// value and never escapes into a result row. Mirrors [relPresencePlaceholder].
var nodeKeyNamesPlaceholder = expr.BoolValue(true)

// buildPartialNodeValueForFn builds a CONCRETE [expr.NodeValue] carrying only the
// node state a field-extractor function over a bound node variable reads (#1659):
// labels(n) needs Labels, keys(n) needs the property key set, id(n) needs only the
// ID. Unlike [upgradeNodeIDToValuePartial] it never returns an [expr.LazyNodeValue],
// because fnLabels/fnKeys/fnID type-switch on a concrete Node and a lazy value
// cannot enumerate labels or keys.
//
// Field population, given use (the caller has already checked
// use.hasScalarFnNeed() && !use.needsWholeNode):
//
//   - Labels: loaded iff use needs them (needsLabelList from labels(n), or
//     needsLabels from a co-occurring n:Label predicate); otherwise nil.
//   - Properties:
//   - keys(n) AND a real value read (n.k) co-occur — full real map (keys(n)
//     sees every key, n.k reads its true value);
//   - keys(n) only — a KEY-NAMES placeholder map (no value boxing);
//   - only value reads (n.k) — just those touched keys with real values;
//   - neither — nil.
//
// Returns (zero, false) when v is not a resolved NodeID (a plain integer, a
// Deleted NodeValue stamped by DELETE, etc.), so the caller falls back to the
// ordinary path and the DeletedEntityAccess / value-passthrough contracts hold.
//
// Soundness: the partial NodeValue is read by the extractor function and then
// discarded with the (possibly pooled) RowContext; the function returns a fresh
// list / integer / NodeValue-by-id, so the partial node itself never escapes.
func buildPartialNodeValueForFn(v expr.Value, g *lpg.ReadView[string, float64], use *nodeScalarUse) (expr.NodeValue, bool) {
	if g == nil {
		return expr.NodeValue{}, false
	}
	ps := pagedOf(g)
	return pagedPartialNode(ps, v, use) // task 3452
}

// buildNodeValueFromID constructs an expr.NodeValue for a known graph NodeID,
// loading labels and properties from g. If the ID is not found in the mapper,
// an empty NodeValue with only the ID set is returned.
func buildNodeValueFromID(id graph.NodeID, g *lpg.ReadView[string, float64]) expr.NodeValue {
	if g == nil {
		return expr.NodeValue{ID: uint64(id)}
	}
	ps := pagedOf(g)
	return pagedNodeValue(ps, id) // node and property cursors (task 3452)
}

// buildPathValueFromChainInfo reconstructs an [expr.PathValue] from the
// flat alternating column layout described by cinfo. It mirrors the logic
// inside the named-path fast path in buildIRProjection and is factored out
// so that buildRowCtx can produce a correct PathValue for WHERE-clause
// predicates (e.g. `WHERE length(p) = 1`) that reference a named path
// bound in the preceding MATCH pattern. Returns (zero, false) when the row
// does not contain the expected columns or when the leading column does
// not carry a recognisable node value.
func buildPathValueFromChainInfo(row exec.Row, cinfo pathChainInfo, g *lpg.ReadView[string, float64], bopts *buildOpts) (expr.PathValue, bool) {
	if cinfo.leadingCol >= len(row) {
		return expr.PathValue{}, false
	}
	leadVal := row[cinfo.leadingCol]
	if leadVal == nil || expr.IsNull(leadVal) {
		return expr.PathValue{}, false
	}
	var leadNode expr.NodeValue
	switch lv := leadVal.(type) {
	case expr.NodeValue:
		leadNode = lv
	case expr.IntegerValue:
		leadNode = buildNodeValueFromID(graph.NodeID(lv), g)
	default:
		return expr.PathValue{}, false
	}
	nodes := make([]expr.NodeValue, 0, len(cinfo.steps)+1)
	rels := make([]expr.RelationshipValue, 0, len(cinfo.steps))
	nodes = append(nodes, leadNode)
	for _, step := range cinfo.steps {
		if step.edgeCol >= len(row) || step.dstCol >= len(row) {
			return expr.PathValue{}, false
		}
		// The edge column holds a raw edge id from an Expand, or a
		// RelationshipValue from a write operator (MergePattern,
		// MergeRelationship, CreateRelationship), whose ID is the handle; the
		// node column holds a NodeID or a NodeValue. The projection fast path
		// already accepts both shapes; this general-evaluation path accepted
		// only the raw ids, so `MERGE p = (a)-[:R]->(b) RETURN length(p)`
		// evaluated p to its leading node (rmp #3217).
		var edgeIDVal expr.IntegerValue
		switch ev := row[step.edgeCol].(type) {
		case expr.IntegerValue:
			edgeIDVal = ev
		case expr.RelationshipValue:
			edgeIDVal = expr.IntegerValue(ev.ID) // the handle, as the bit pattern the Expand path carries
		default:
			return expr.PathValue{}, false
		}
		var dstID graph.NodeID
		switch dv := row[step.dstCol].(type) {
		case expr.IntegerValue:
			dstID = graph.NodeID(dv)
		case expr.NodeValue:
			dstID = graph.NodeID(dv.ID)
		default:
			return expr.PathValue{}, false
		}
		dstNode := buildNodeValueFromID(dstID, g)
		pathStart := nodes[len(nodes)-1].ID
		pathEnd := dstNode.ID
		reversed := pathHopStoredInverted(g, pathStart, pathEnd, uint64(edgeIDVal))
		rels = append(rels, resolveHopRel(bopts, g, pathStart, pathEnd, uint64(edgeIDVal), reversed, step.edgeType, nil))
		nodes = append(nodes, dstNode)
	}
	return expr.PathValue{Nodes: nodes, Relationships: rels}, true
}

// chainHopNullPadded reports whether row carries a raw leading node for
// the fixed-length named path cinfo but a null relationship or destination
// column in at least one step: the shape [exec.OptionalApply] emits when the
// OPTIONAL MATCH binding the path matched nothing for a bound anchor.
func chainHopNullPadded(row exec.Row, cinfo pathChainInfo) bool {
	if cinfo.leadingCol >= len(row) {
		return false
	}
	// Only the raw anchor shapes qualify: after a projection the column holds
	// the projected PathValue and the step columns belong to other variables.
	switch row[cinfo.leadingCol].(type) {
	case expr.NodeValue, expr.IntegerValue:
	default:
		return false
	}
	for _, step := range cinfo.steps {
		if step.edgeCol >= len(row) || step.dstCol >= len(row) {
			return false
		}
		if e := row[step.edgeCol]; e == nil || expr.IsNull(e) {
			return true
		}
		if d := row[step.dstCol]; d == nil || expr.IsNull(d) {
			return true
		}
	}
	return false
}

// buildPathValueFromVLEMeta reconstructs an [expr.PathValue] from the flat
// alternating ListValue [srcID, fwdPos0, dst0, dir0, fwdPos1, dst1, dir1, …]
// (stride [exec.VLEHopStride]) that the
// VarLengthExpand operator deposits into the named-path column described by
// pmeta. It mirrors the named-path-VLE fast path in buildIRProjection and is
// factored out so that buildRowCtx can produce a real PathValue for
// expression evaluation (e.g. `relationships(p)`, `nodes(p)`,
// `length(p)` over var-length paths). Returns (zero, false) when the
// column is missing, not a ListValue, empty, or carries non-integer entries.
func buildPathValueFromVLEMeta(row exec.Row, pmeta pathVarInfo, g *lpg.ReadView[string, float64], bopts *buildOpts) (expr.PathValue, bool) {
	segments := pmeta.segments
	if len(segments) == 0 {
		segments = []pathVarSegment{{listCol: pmeta.listCol, edgeType: pmeta.edgeType}}
	}
	var nodes []expr.NodeValue
	var rels []expr.RelationshipValue
	// Prepend any leading fixed-length Expand hops captured during
	// plan build. Each leading step contributes a (rel, dst) pair;
	// the first step also seeds the path's lead node from its srcCol
	// (Match6 [14] `(:Start)<-[:CONNECTED_TO]-()-[...VLE...]-` puts
	// :Start at position 0 of the path before the VLE list takes over).
	for i, step := range pmeta.leadingSteps {
		if step.edgeCol >= len(row) || step.dstCol >= len(row) || step.srcCol >= len(row) {
			break
		}
		edgeIDVal, eOK := row[step.edgeCol].(expr.IntegerValue)
		dstIDVal, dOK := row[step.dstCol].(expr.IntegerValue)
		srcIDVal, sOK := row[step.srcCol].(expr.IntegerValue)
		if !eOK || !dOK || !sOK {
			break
		}
		if i == 0 {
			nodes = append(nodes, buildNodeValueFromID(graph.NodeID(srcIDVal), g))
		}
		dstNode := buildNodeValueFromID(graph.NodeID(dstIDVal), g)
		prevID := nodes[len(nodes)-1].ID
		reversed := pathHopStoredInverted(g, prevID, dstNode.ID, uint64(edgeIDVal))
		rels = append(rels, resolveHopRel(bopts, g, prevID, dstNode.ID, uint64(edgeIDVal), reversed, step.edgeType, nil))
		nodes = append(nodes, dstNode)
	}
	leadingNodeCount := len(nodes)
	for segIdx, seg := range segments {
		if seg.listCol >= len(row) {
			return expr.PathValue{}, false
		}
		lv, ok := row[seg.listCol].(expr.ListValue)
		if !ok {
			return expr.PathValue{}, false
		}
		if len(lv) == 0 {
			continue
		}
		nHops := (len(lv) - 1) / exec.VLEHopStride
		if segIdx == 0 && leadingNodeCount == 0 {
			leadID, ok2 := lv[0].(expr.IntegerValue)
			if !ok2 {
				return expr.PathValue{}, false
			}
			nodes = append(nodes, buildNodeValueFromID(graph.NodeID(leadID), g))
		}
		for h := 0; h < nHops; h++ {
			fwdPos, ok1 := lv[1+exec.VLEHopStride*h].(expr.IntegerValue)
			dstIDVal, ok2 := lv[2+exec.VLEHopStride*h].(expr.IntegerValue)
			dirVal, ok3 := lv[3+exec.VLEHopStride*h].(expr.IntegerValue)
			if !ok1 || !ok2 || !ok3 {
				return expr.PathValue{}, false
			}
			dstNode := buildNodeValueFromID(graph.NodeID(dstIDVal), g)
			if len(nodes) == 0 {
				if iv, ok4 := lv[0].(expr.IntegerValue); ok4 {
					nodes = append(nodes, buildNodeValueFromID(graph.NodeID(iv), g))
				}
			}
			prev := nodes[len(nodes)-1]
			nodes = append(nodes, dstNode)
			reversed := int(dirVal) == exec.VLEDirReverse
			rels = append(rels, resolveHopRel(bopts, g, prev.ID, dstNode.ID, uint64(fwdPos), reversed, seg.edgeType, seg.acceptedTypes))
		}
	}
	if len(nodes) == 0 {
		return expr.PathValue{}, false
	}
	return expr.PathValue{Nodes: nodes, Relationships: rels}, true
}

// buildRowCtx converts a row plus a schema snapshot into an expr.RowContext,
// upgrading IntegerValue(nodeID) entries to NodeValue with properties loaded
// from the graph. g may be nil when no graph is available (upgrade is
// skipped). When bopts carries edgeVarMeta entries (T937) the relationship
// variables they describe are reconstructed as full RelationshipValues with
// their typed properties loaded from the graph, so property-access
// expressions such as `r.since` resolve through the bound relationship.
// When bopts carries pathVarChain entries the named path variables are
// reconstructed as PathValues so that WHERE-clause predicates such as
// `length(p) = 1` operate on the documented Path kind rather than on the
// leading node value. When bopts carries vleRelMeta entries the
// variable-length relationship variables are reconstructed as a
// List<RelationshipValue> so expressions such as `last(r)`, `size(r)` and
// `r[0].type` operate on the documented openCypher list-of-relationships
// shape rather than on the raw alternating path encoding emitted by
// VarLengthExpand.
//
// bp is the caller's [rowBindPlan], built once beside the closure that calls
// this; it carries the row schema, the graph view and the buildOpts this
// signature used to take one by one, with every name-keyed question about them
// already answered (see cypher/rowbind.go). An UNGATED plan — one built with a
// nil scalarUse — is what makes this the eager form.
func buildRowCtx(row exec.Row, bp *rowBindPlan) expr.RowContext {
	return buildRowCtxWithUse(row, bp)
}

// buildRowCtxWithUse is the lazy-aware core of [buildRowCtx]. When scalarUse is
// nil it is byte-for-byte equivalent to the historical buildRowCtx: every
// node-bound column is eagerly upgraded to a full [expr.NodeValue]. When
// scalarUse is non-nil (the WHERE-predicate and SET/DELETE evaluator callers)
// it applies two optimisations that are only sound for a RowContext consumed
// and discarded inside the query's pinned visibility barrier:
//
//   - columns whose variable the expression never references are skipped
//     entirely (no upgrade), and
//   - a referenced node accessed only through scalar shapes (n.key, n["key"],
//     n:Label) is materialised partially via [upgradeNodeIDToValuePartial],
//     loading only the touched properties / labels.
//
// A variable flagged needsWholeNode (or any variable when the analysis bailed)
// falls back to the full eager upgrade, so semantics are preserved exactly.
//
// The invariant is PER VARIABLE, not per caller. An earlier form of this comment
// said scalarUse "MUST NOT be supplied by any caller whose RowContext value can
// flow into a result row", which is coarser than what the code relies on and is
// already contradicted by newAggregationEval: it supplies a use on a path whose
// value DOES flow into the projected row. What actually has to hold is that a
// variable whose value can flow WHOLE into a result row is not gated — and that
// is exactly what needsWholeNode records. Omitting a variable, and gating one
// used only through scalar shapes, are sound on any caller.
//
// Enforcement lives at two points, and both must keep the needsWholeNode term:
// [upgradeNodeIDToValuePartial] for nodes, and [relLazyRoute] for relationships,
// whose needsWholeNode check is the ONLY thing standing between collect(r) and a
// partially-materialised relationship in a result row. Such a value would not
// merely serialise a truncated property map: it also carries a reference to the
// pinned ReadView past the query's visibility barrier.
func buildRowCtxWithUse(row exec.Row, bp *rowBindPlan) expr.RowContext {
	slots := make([]expr.Value, bp.rs.width)
	// arena nil: this path allocates fresh slots (escaping/eager callers) and so
	// must allocate fresh lazy nodes too — no reuse, no pooled lifecycle.
	populateRowCtx(slots, row, bp, nil)
	return expr.NewRowContext(bp.rowLayout(), slots)
}

// pooledRowCtx bundles recyclable per-row RowContext slots with a co-located
// arena of reusable [expr.LazyNodeValue] structs (#1697). Both are recycled
// together as one unit so the lazy structs share the slots' single-goroutine
// ownership: each pooledRowCtx is held by exactly one goroutine for the span of
// one row's evaluation, so a struct handed out of its arena is never read or
// written by a second goroutine. Tying the arena to the map (rather than a
// separate package-level pool) is what makes the struct reuse race-free — a
// global arena would let two concurrent query goroutines clobber each other's
// node ids. See [acquireRowCtx]/[releaseRowCtx] and the soundness invariant on
// [populateRowCtx].
//
// The struct is kept at exactly one 64-byte cache line (pinned by
// TestPooledRowCtxFitsOneCacheLine): the two cursors are int32 so the
// relationship arena (rmp #3104) fits beside the node arena without growing the
// unit. An earlier relationship-arena variant with int cursors grew the unit past
// one line and cost a reproducible ~1.7% on an aggregation that binds no
// relationship at all (#2388 measurement record). The slots are held behind a
// pointer to a fixed array for the same reason: a slice header would add 16
// bytes and push the unit past the line.
type pooledRowCtx struct {
	// buf backs the row's slots for a schema of up to rowCtxPoolMaxSchema
	// variables. It is nil on a unit made for a wider schema, which is never
	// pooled and whose slots [pooledRowCtx.slotsFor] allocates instead.
	buf  *[rowCtxPoolMaxSchema]expr.Value
	lazy []lazyNodeSlot // arena of reusable lazy node structs (and their batches, rmp #3336)
	used int32          // cursor into lazy; reset to 0 on each acquire
}

// rowCtxPool recycles per-row [pooledRowCtx] units for the non-escaping
// evaluation sites (the WHERE-predicate and scalar-projection closures), where
// the slots are filled, passed to one [evalRow], and discarded. The aggregation
// pre-projection recycles the slots alone, without the arena
// ([evalRowPooledOwned], rmp #2890), because its result may escape. Reusing the
// slots removes the per-row binding allocation that a heap profile of
// `RETURN count(r)` flagged as a top allocator when the bindings were a map
// (#1575); reusing the co-located lazy-node arena removes the per-row
// [expr.LazyNodeValue] allocation that a later profile flagged as ~50% of the
// filter path's objects (#1697). Only the slots and the arena structs are
// recycled — the scalar Values the evaluator returns are independently owned (a
// scalar projection returns a fresh property value, not the slots nor a lazy
// node), so clearing and returning the unit cannot recycle a value that escaped
// into a result row.
//
// Safety rests on the same gate that drives partial materialisation: a pooled
// unit is used ONLY when scalarUse != nil, which [analyseNodeScalarUse] sets
// only for expressions with no comprehension / pattern (it bails to nil
// otherwise). Those bailed-out kinds are exactly the ones whose evaluator could
// retain the RowContext (or a lazy node) beyond the call, so the gate guarantees
// no evaluator keeps a reference to anything we are about to recycle. A subquery
// is admitted (rmp #3198) because its evaluator retains neither: it copies each
// binding into its seed row as an id ([downgradeForRow]).
//
// The bindings were a map until rmp #2876; they are now positional slots named
// by the plan's [expr.RowLayout], so filling a row stores by index and clearing
// it zeroes exactly the row's width. The history of the map's sizing is in
// docs/benchmarks/rowctx-pool-2026-07-26.md and task #2188.
//
// It emits no utilisation counter: get/put counters cost +10.4 % on
// BenchmarkRowCtxPool_Width4 (43.8 → 48.4 ns/op), a per-row cycle (rmp #3183,
// docs/benchmarks/sync-pool-counters-2026-12-02-3183).
var rowCtxPool = sync.Pool{New: func() any { return &pooledRowCtx{buf: new([rowCtxPoolMaxSchema]expr.Value)} }}

// rowCtxPoolMaxSchema bounds which schemas use the pool: a very wide row would
// retain an oversized slot array in the pool forever. Schemas wider than this
// allocate fresh slots (the common case is 1–8 variables).
const rowCtxPoolMaxSchema = 16

// acquireRowCtx returns a [pooledRowCtx] for a schema of schemaLen variables,
// drawn from rowCtxPool for small schemas and freshly allocated for wide ones.
// Its lazy arena cursors are reset, so the first [pooledRowCtx.borrowLazy] call
// reuses the arena's first slot. The companion [releaseRowCtx] returns it to the
// pool. The slots come from [pooledRowCtx.slotsFor].
func acquireRowCtx(schemaLen int) *pooledRowCtx {
	if schemaLen > rowCtxPoolMaxSchema {
		return &pooledRowCtx{}
	}
	p, _ := rowCtxPool.Get().(*pooledRowCtx)
	if p == nil {
		// Unreachable while rowCtxPool.New is set — sync.Pool.Get never returns nil
		// then — but kept so the function stays correct if New is ever removed.
		p = &pooledRowCtx{buf: new([rowCtxPoolMaxSchema]expr.Value)}
	}
	p.used = 0
	return p
}

// slotsFor returns width cleared slots owned by the unit: a prefix of its pooled
// array, or a fresh slice on a unit made for a wider schema.
func (p *pooledRowCtx) slotsFor(width int) []expr.Value {
	if p.buf == nil {
		return make([]expr.Value, width)
	}
	s := p.buf[:width]
	clear(s)
	return s
}

// borrowLazy returns a reusable [*expr.LazyNodeValue] from the unit's arena,
// rebound to (id, res). The pointer is owned by this pooledRowCtx and is valid
// only until the unit is released; it must never escape the row it is read in
// (guaranteed by the scalarUse gate). Each distinct node variable in a row draws
// a distinct arena slot (the cursor advances per call within one populateRowCtx
// pass), so two variables in the same row never alias one struct.
func (p *pooledRowCtx) borrowLazy(id uint64, res expr.NodeResolver) *expr.LazyNodeValue {
	s := p.nextLazySlot()
	s.node.Reset(id, res)
	return &s.node
}

// nextLazySlot returns the next slot of the unit's lazy-node arena, growing it
// when every slot is in use by the row. Each call within one populateRowCtx pass
// returns a distinct slot.
func (p *pooledRowCtx) nextLazySlot() *lazyNodeSlot {
	if int(p.used) >= len(p.lazy) {
		realloc := len(p.lazy) == cap(p.lazy)
		p.lazy = append(p.lazy, lazyNodeSlot{})
		if realloc {
			// The growth copied every earlier slot by value, while the row
			// still holds the old ones: a copy would share its batch buffers
			// and position memo with a slot whose node may yet be read, and a
			// read on the old slot would rewrite the copy's memo (rmp #3346).
			// The copies start empty instead; they are refilled before use.
			for i := range p.lazy[:len(p.lazy)-1] {
				p.lazy[i].pre = nodePropPrefetch{}
			}
		}
	}
	s := &p.lazy[p.used]
	p.used++
	return s
}

// releaseRowCtx returns a [pooledRowCtx] acquired from [acquireRowCtx] to the
// pool. The caller must not retain the unit, its slots, or any lazy node
// borrowed from it after this call. Units made for a wide schema bypassed the
// pool on acquire and are simply dropped.
func releaseRowCtx(p *pooledRowCtx) {
	if p == nil || p.buf == nil {
		return
	}
	rowCtxPool.Put(p)
}

// evalRowPooled builds a RowContext for row and evaluates e against it. For the
// non-escaping case (scalarUse != nil — set only for ctx-safe expressions; see
// [rowCtxPool]) it draws the unit from the pool and returns it afterwards; only
// the evaluation result escapes, never the map nor a borrowed lazy node. When
// scalarUse is nil, or the plan is a fresh [newRefsRowBindPlan] (rmp #3326), it
// falls back to a freshly allocated RowContext (the historical behaviour),
// preserving exact semantics. It is the shared body of
// the non-escaping Filter-predicate and scalar-projection evaluation closures.
// e is evaluated in its form bound to the plan's slots ([rowBindPlan.boundExpr],
// rmp #3348), which reads each variable without a per-row name lookup.
func evalRowPooled(e ast.Expression, row exec.Row, bp *rowBindPlan, params map[string]expr.Value, reg expr.FunctionRegistry) (expr.Value, error) {
	e = bp.boundExpr(e)
	if !bp.gated || bp.fresh {
		return evalRow(bp.bopts, e, buildRowCtxWithUse(row, bp), params, reg)
	}
	p := acquireRowCtx(bp.rs.width)
	defer releaseRowCtx(p)
	slots := p.slotsFor(bp.rs.width)
	populateRowCtx(slots, row, bp, p)
	return evalRow(bp.bopts, e, expr.NewRowContext(bp.rowLayout(), slots), params, reg)
}

// evalRowPooledOwned is [evalRowPooled] for a GATED plan whose result may
// escape into a result row — the aggregation pre-projection (rmp #2890). It
// recycles only the slots: populateRowCtx receives a nil arena, so no lazy node
// is borrowed and every value the slots hold is independently allocated,
// exactly as [buildRowCtxWithUse] allocates it. The slots themselves never
// escape (see [newAggregationEval] for the argument), so returning them to the
// pool after the evaluation cannot recycle anything the result references.
//
// bp must be gated; an ungated plan has no non-escape guarantee for the map. A
// fresh plan ([newRefsRowBindPlan]) is evaluated on fresh slots instead.
func evalRowPooledOwned(e ast.Expression, row exec.Row, bp *rowBindPlan, params map[string]expr.Value, reg expr.FunctionRegistry) (expr.Value, error) {
	e = bp.boundExpr(e)
	if bp.fresh {
		return evalRow(bp.bopts, e, buildRowCtxWithUse(row, bp), params, reg)
	}
	p := acquireRowCtx(bp.rs.width)
	slots := p.slotsFor(bp.rs.width)
	populateRowCtx(slots, row, bp, nil)
	v, err := evalRow(bp.bopts, e, expr.NewRowContext(bp.rowLayout(), slots), params, reg)
	releaseRowCtx(p)
	return v, err
}

// populateRowCtx fills slots (which the caller sized to bp.rs.width and cleared)
// with the row's variable bindings: slots[i] receives the value of the walk's
// i-th variable, the slot [rowBindPlan.layout] names after it, and stays nil when
// the variable is unbound. It is the shared core of [buildRowCtxWithUse] and the
// pooled non-escaping evaluation sites.
//
// bp is the caller's resolved binding ladder. It carries the walk, the graph
// view, the buildOpts and the scalar-use analysis this function used to take as
// four separate parameters, and it answers per VARIABLE what those four were
// asked per NAME per ROW — see cypher/rowbind.go for the resolution, why it is
// deferred to the first row, and why that is sound. The loop below performs no
// string-keyed operation at all: every `b.kind` test is a bit test on a value
// the plan resolved, and every write is a store by slot index (rmp #2876).
//
// arena, when non-nil, supplies reusable [expr.LazyNodeValue] structs from a
// pooled-RowContext lifecycle so a node referenced only through scalar reads
// does not allocate a fresh lazy node per row (#1697). It is non-nil ONLY on the
// pooled non-escaping path (evalRowPooled on a gated plan); every other
// caller passes nil and gets a freshly allocated lazy node per row, preserving
// the exact prior behaviour and escape safety. A borrowed lazy node is valid
// only until the arena's pooledRowCtx is released and must never escape the row.
func populateRowCtx(slots []expr.Value, row exec.Row, bp *rowBindPlan, arena *pooledRowCtx) {
	vars := bp.resolved()
	bopts, g, gated := bp.bopts, bp.g, bp.gated
	for i := range vars {
		b := &vars[i]
		colIdx := b.col
		if colIdx >= len(row) || row[colIdx] == nil {
			continue
		}
		if k := b.kind; k&bindEntityKinds != 0 {
			// Demand gate (rmp #3335): on a gated plan a variable the expression
			// never names needs no value at all, whatever its kind. Every branch
			// below — and the node branch they fall through to — would leave it
			// absent anyway, after building it: a path or a variable-length
			// relationship list read every node and relationship of the hop
			// list first (Q087's `WHERE x <> b` built the shortest path of
			// every row). The edge branch skipped already (#1630).
			if gated && k&bindScalarUsed == 0 {
				continue
			}
			// length(p) as the path's only use (rmp #3335): the hop count is
			// all the expression reads, so no node or relationship is loaded.
			// The builders' success and failure conditions are kept exactly.
			if gated && k&(bindPathChain|bindPathVLE) != 0 && b.use != nil && b.use.pathLengthOnly {
				if v, ok := pathLengthOnlyValue(row, b); ok {
					slots[i] = v
					continue
				}
			}
			// The four entity reconstructions, in the order the name-keyed
			// ladder ran them. Each may FAIL — a column that is absent, of the
			// wrong kind, or a path with no nodes — and a failure falls through
			// to the kinds below exactly as it did before, which is why these
			// are a mask and not a single kind.
			if k&bindPathChain != 0 {
				if pv, ok := buildPathValueFromChainInfo(row, b.meta.chain, g, bopts); ok {
					slots[i] = pv
					continue
				}
				// An OPTIONAL MATCH that bound no row null-pads the hop
				// columns but keeps the anchor in leadingCol, the column the
				// kinds below read: falling through would bind the path to
				// its anchor node. The path is null, as the projection fast
				// path already answers (rmp #3324).
				if chainHopNullPadded(row, b.meta.chain) {
					slots[i] = expr.Null
					continue
				}
			}
			if k&bindPathVLE != 0 {
				if pv, ok := buildPathValueFromVLEMeta(row, b.meta.path, g, bopts); ok {
					slots[i] = pv
					continue
				}
			}
			if k&bindVLERel != 0 {
				if rl, ok := buildVLERelListFromRow(row, b.meta.vleRel, g, bopts); ok {
					slots[i] = rl
					continue
				}
			}
			if k&bindEdge != 0 {
				// Demand-gate (#1630): in the non-escaping scalarUse path an
				// edge variable the expression never names needs no value at
				// all — building one (and the EdgeProperties/EdgeLabels reads it
				// entails) is pure waste. Leave it absent; evalExpr only reads
				// variables the expression mentions. Mirrors the node skip below
				// and is safe for exactly the same reason: a gated plan is built
				// only for ctx-safe (non-escaping) expressions, never for a value
				// that escapes into a result row.
				if gated && k&bindScalarUsed == 0 {
					continue
				}
				// Post-projection forward: if the schema slot for this variable
				// already carries a RelationshipValue (an upstream projection
				// emitted it into the column), use that directly. The
				// edgeVarMeta triplet coordinates only apply to the original
				// Expand-emitted shape; after a WITH the column holds a
				// self-describing RelationshipValue, and the triplet slots now
				// belong to other variables (Comparison1 [5] regression: after
				// `WITH a` followed by a plain Apply, edgeVarMeta[a]'s triplet
				// positions point at the Apply-side inner columns).
				if rv, isRel := row[colIdx].(expr.RelationshipValue); isRel {
					slots[i] = rv
					continue
				}
				// Presence-only relationship keys (#1638): when the analysis
				// marks this edge variable's property reads as presence-only
				// (r.k IS [NOT] NULL and no value use), b.use lets the value
				// fetch be replaced by a kind-gated EdgeHasProperty presence
				// check. It is nil on every ungated plan, which keeps that build
				// byte-identical (C5).
				if rv, ok := buildRelationshipValueFromRow(row, &b.meta.edge, g, bopts, b.use, arena); ok {
					slots[i] = rv
					continue
				}
			}
		}
		// Scalar columns (UNWIND element variables, aggregate outputs,
		// computed projection aliases) pass through unchanged: their
		// integer values are not node ids and must not be upgraded.
		// Without this guard a CREATE/UNWIND that reads an integer
		// through a row variable would silently elevate the integer
		// to a NodeValue when it happened to numerically equal an
		// existing internal node id — breaking downstream property
		// writes, range() arguments, list indexing, and more (Match4
		// [4] / Aggregation6 [5] setup queries / WithSkipLimit3 [3]).
		if b.kind&bindScalarPassThrough != 0 {
			slots[i] = row[colIdx]
			continue
		}
		if gated {
			if b.kind&bindScalarUsed == 0 {
				// The expression never names this variable: building a node
				// value for it is pure waste. Leave it absent from the ctx —
				// evalExpr only ever reads variables the expression mentions.
				continue
			}
			use := b.use
			// Node reference (rmp #2732): the consumer reads only the node's
			// identity, or materialises the node itself. Restricted to a plain
			// node binding — no entity kind, whose failed reconstruction falls
			// through to here — so the raw cell differs from the eager upgrade
			// only by the property and label copy the consumer does not want.
			if use.nodeRefOnly && b.kind&bindEntityKinds == 0 {
				slots[i] = row[colIdx]
				continue
			}
			// Node field-extractor (#1659: labels(n)/keys(n)/id(n)): the lazy
			// value answers only on-demand scalar accesses (n.k, n:Label) and
			// cannot enumerate labels or keys, and fnLabels/fnKeys/fnID
			// type-switch on a concrete Node anyway. Build a concrete partial
			// NodeValue carrying exactly the requested fields instead.
			if arena != nil && use.identityOnly() && b.kind&bindEntityKinds == 0 {
				slots[i] = upgradeNodeIDToValuePartial(row[colIdx], g, use, bopts, arena)
				continue
			}
			if !use.needsWholeNode && use.hasScalarFnNeed() {
				if pv, ok := buildPartialNodeValueForFn(row[colIdx], g, use); ok {
					slots[i] = pv
					continue
				}
			}
			slots[i] = upgradeNodeIDToValuePartial(row[colIdx], g, use, bopts, arena)
			continue
		}
		slots[i] = upgradeNodeIDToValue(row[colIdx], g)
	}
}

// buildVLERelListFromRow reconstructs a List<RelationshipValue> from the
// flat alternating [src, fwdPos0, dst0, dir0, fwdPos1, dst1, dir1, ...]
// ListValue (stride [exec.VLEHopStride]) emitted
// by VarLengthExpand into the rel-variable column. Returns an empty list
// for a zero-hop result (the variable evaluates to []) and (nil, false)
// when the column is absent or not a ListValue.
func buildVLERelListFromRow(row exec.Row, rmeta vleRelInfo, g *lpg.ReadView[string, float64], bopts *buildOpts) (expr.ListValue, bool) {
	if rmeta.listCol >= len(row) {
		return nil, false
	}
	lv, ok := row[rmeta.listCol].(expr.ListValue)
	if !ok {
		return nil, false
	}
	if len(lv) == 0 {
		return expr.ListValue{}, true
	}
	rels := decodeVLEHops(lv, g, bopts, rmeta.edgeType, rmeta.acceptedTypes)
	return rels, true
}

// decodeVLEHops walks the flat alternating VLE path list lv (stride
// [exec.VLEHopStride], leading source node then one
// (forward edge position, dst, direction) triple per hop) and reconstructs one
// [expr.RelationshipValue] per hop, each carrying its OWN per-instance type and
// properties via [resolveHopRel] (rmp #1685). It is the shared decode used by
// both the `RETURN r` list form ([buildVLERelListFromRow]) and the inline
// projection rel-list fast path, so the two stay congruent. declaredType /
// accepted are the segment's relationship-type fallback and accepted-type
// filter. A hop whose triple is not all integers is skipped, matching the prior
// per-pair behaviour. On the paged engine (sprint 382 task 3452) the hop's edge
// cell is a relationship-record id, which [resolveHopRel] decodes from the
// record; no slot position is read.
func decodeVLEHops(lv expr.ListValue, g *lpg.ReadView[string, float64], bopts *buildOpts, declaredType string, accepted []string) expr.ListValue {
	nHops := (len(lv) - 1) / exec.VLEHopStride
	rels := make(expr.ListValue, 0, nHops)
	prevID := uint64(0)
	if iv, ok := lv[0].(expr.IntegerValue); ok {
		prevID = uint64(iv)
	}
	for h := 0; h < nHops; h++ {
		fwdPos, ok1 := lv[1+exec.VLEHopStride*h].(expr.IntegerValue)
		dstIDVal, ok2 := lv[2+exec.VLEHopStride*h].(expr.IntegerValue)
		dirVal, ok3 := lv[3+exec.VLEHopStride*h].(expr.IntegerValue)
		if !ok1 || !ok2 || !ok3 {
			continue
		}
		dstID := uint64(dstIDVal)
		reversed := int(dirVal) == exec.VLEDirReverse
		rels = append(rels, resolveHopRel(bopts, g, prevID, dstID, uint64(fwdPos), reversed, declaredType, accepted))
		prevID = dstID
	}
	return rels
}

// buildRelationshipValueFromRow reconstructs a [expr.RelationshipValue] from
// the (srcCol, edgeCol, dstCol) triplet emitted by the [exec.Expand]
// operator. The edge type and Properties are looked up on the live graph
// when both endpoints resolve. Returns (zero, false) when the row does not
// contain the expected columns or when the column types are not
// IntegerValue.
//
// relUse is the per-variable [nodeScalarUse] for this relationship variable in
// the gated (non-escaping) scalarUse path, or nil for every other caller. When
// relUse marks the edge's property reads as PRESENCE-ONLY (#1638) — at least one
// presenceKey and NO value key — the full EdgeProperties materialisation is
// skipped: each presence key is resolved by a kind-gated
// [lpg.Graph.EdgeHasProperty] check and, when present, stamped into the property
// map with a non-null PLACEHOLDER value. The placeholder only ever feeds an
// IS NULL / IS NOT NULL evaluation (the sole reader, by the presence-eligibility
// invariant), which collapses it to a boolean, so it never escapes into a result
// row. With relUse nil — or carrying any value key — the property map is built
// in full from EdgeProperties exactly as before, so non-gated callers are
// byte-identical (C5).
//
// LAZY RETURN (rmp #2388). When relUse marks the edge's reads as VALUE-KEY-ONLY
// scalar accesses — and only then, and only on a storage route [relLazyRoute]
// can decide without materialising the by-handle map — the return is an
// [*expr.LazyRelationshipValue] instead: the identity fields the eager build
// already computed (id, storage endpoints, type), plus a resolver that reads
// each touched property from the SAME store on demand. That removes the per-row
// property map entirely. The gate is [relLazyRoute]'s, which is the scalarUse
// gate: a lazy value is admissible only where a partially materialised value is,
// so it can never reach a result row. Every other shape returns the eager
// [expr.RelationshipValue] exactly as before, which is why the return type is
// expr.Value rather than expr.RelationshipValue.
//
// ARENA (rmp #3104). When arena is non-nil — the pooled non-escaping path
// ([evalRowPooled] on a gated plan), and only there — the lazy value is drawn
// from the pooled RowContext's relationship arena ([pooledRowCtx.borrowLazyRel])
// instead of being allocated per row, the way the lazy NODE value is (#1697). It
// carries the same ownership contract as a borrowed lazy node: valid only until
// the unit is released, never escaping the row. Every other caller (the
// aggregation pre-projection, the eager builders, tests) passes nil and gets a
// freshly allocated value exactly as before. The #2388 arena variant was
// rejected because it grew [pooledRowCtx] past one cache line; this one keeps the
// unit at 64 bytes by narrowing the cursors to int32.
func buildRelationshipValueFromRow(row exec.Row, meta *edgeVarInfo, g *lpg.ReadView[string, float64], bopts *buildOpts, relUse *nodeScalarUse, arena *pooledRowCtx) (expr.Value, bool) {
	// The oracle for "the relationship is resolved once per row" (#2658): one count
	// per mapper-resolution + [relStoredInverted] + by-handle-routing pass. Gated,
	// so it costs a predicted branch when off — see [projFusionCountersOn].
	countRelRowBind()
	if meta.edgeCol >= len(row) {
		return nil, false
	}
	edgeIDVal, ok := row[meta.edgeCol].(expr.IntegerValue)
	if !ok {
		return nil, false
	}
	var srcID, dstID uint64
	if meta.srcCol < len(row) {
		if iv, ok2 := row[meta.srcCol].(expr.IntegerValue); ok2 {
			srcID = uint64(iv)
		}
	}
	if meta.dstCol < len(row) {
		if iv, ok2 := row[meta.dstCol].(expr.IntegerValue); ok2 {
			dstID = uint64(iv)
		}
	}
	edgeType := meta.edgeType
	// Paged engine (task 3452): the edge cell is the relationship-record id
	// (D6b); endpoints, type and properties come from the record, so no stored
	// orientation has to be recovered and no slot or handle is read.
	ps := pagedOf(g)
	if edgeIDVal < 0 {
		return nil, false
	}
	return pagedRelValue(ps, uint64(edgeIDVal), srcID, dstID, edgeType, relUse), true
}

// resolveHopRel hydrates one variable-length / path hop into a
// [expr.RelationshipValue] carrying that hop's OWN per-instance relationship
// type and properties, disambiguating multigraph parallel edges by their stable
// per-edge handle (rmp #1685). It is the multi-hop analogue of
// [buildRelationshipValueFromRow] and the single resolver every VLE / chained
// path materialiser routes through, so the per-instance granularity stays
// identical across the `RETURN r` list form, the `MATCH p=…` named-path form,
// and both inline projection fast paths.
//
// The hop is described in TRAVERSAL terms: prevID is the preceding node, dstID
// the hop's destination, fwdPos the FORWARD-CSR position of the physical edge
// (handle-disambiguated by the operator), and reversed marks whether the hop
// was taken against storage direction. From these:
//
//   - Storage endpoints. A forward hop stores the edge as prevID -> dstID, so
//     the storage pair is (prevKey, dstKey) and the value is emitted with
//     StartID=prevID / EndID=dstID. A reversed hop stores it as dstID -> prevID,
//     so the storage pair is SWAPPED to (dstKey, prevKey) and the value is
//     emitted with StartID=dstID / EndID=prevID. fwdPos always indexes the FIRST
//     storage endpoint's forward adjacency (the operator's revToFwd resolved the
//     reverse slot to exactly that forward position), so it pairs with the
//     swapped storage order on a reversed hop.
//
//   - Direction rendering. Emitting the STORAGE StartID/EndID (not the traversal
//     order) lets [expr.PathValue.String] infer the arrow: it compares the rel's
//     StartID against the preceding path node, so a reversed hop (StartID=dstID,
//     which differs from the preceding node prevID) renders `<-[…]-` with zero
//     value-type change. The same physical edge traversed both ways therefore
//     also compares EQUAL by relationship identity, because the ID below is the
//     forward position in both directions.
//
//   - Type and properties. fwdPos IS the edge's stable handle since rmp #2317,
//     so no position is translated; when the by-handle MEMBERSHIP signal holds
//     (a non-empty by-handle label set — Cypher CREATE/MERGE always records the
//     mandatory type by-handle, so this also covers a zero-property parallel
//     edge) resolve the type from [lpg.Graph.EdgeLabelsByHandle] and the
//     properties from that ONE edge's by-handle store via [buildEdgeProps]. This
//     is the same membership predicate and the same fallback ladder the
//     single-hop path uses: a legacy / 0-handle edge, and a
//     Go-API edge that stamped a handle but wrote only the per-pair store, both
//     fall back to the coalesced per-pair surfaces, byte-identical to the
//     pre-#1685 build.
//
// declaredType is the pattern's relationship-type fallback (the segment's
// edgeType) used only when the live graph resolves no label; accepted is the
// pattern's accepted-type filter passed to [pickEdgeType]. g must be non-nil and
// both endpoints must resolve through the mapper, else the hop is returned with
// the declared type and no properties (the same degenerate behaviour the prior
// per-pair materialisers had when resolution failed).
// bopts is unused since rmp #2317: the hop's identity IS the handle, so nothing
// here consults the per-query forward-CSR snapshot bopts carried for the retired
// position→handle resolution. It is kept in the signature because every hop
// materialiser shares it.
func resolveHopRel(_ *buildOpts, g *lpg.ReadView[string, float64], prevID, dstID, fwdPos uint64, reversed bool, declaredType string, accepted []string) expr.RelationshipValue {
	rel := expr.RelationshipValue{
		ID:      fwdPos,
		StartID: prevID,
		EndID:   dstID,
		Type:    declaredType,
	}
	if g == nil {
		return rel
	}
	ps := pagedOf(g)
	// Paged engine (task 3452): the hop carries the relationship-record id
	// (D6b); its record gives the stored endpoints, type and properties, so
	// reversed and the by-handle probes are not needed. A relationship absent
	// at the snapshot keeps the traversal-order value above.
	r := pagedReader(ps)
	pv, ok, err := r.rel(fwdPos, propsAll, nil)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		return rel
	}
	if !ok {
		return rel
	}
	if pv.Type == "" {
		pv.Type = declaredType
	}
	return pv
}

// pathHopStoredInverted reports whether the edge a named-path hop bound, identified
// by its handle, is stored as dstID -> prevID rather than in the hop's path order
// prevID -> dstID. It feeds the reversed flag of [resolveHopRel] on the three
// named-path routes: [buildPathValueFromChainInfo], the leading fixed-length hops of
// [buildPathValueFromVLEMeta], and the projection's fixed-length chain fast path.
//
// It is an adapter, not a recovery mechanism of its own: the question is exactly
// the one [relStoredInverted] answers for a bound relationship variable, and it is
// answered by the same ladder (by-handle type record, then topology, then the
// adjacency's handle column), so a named path and a relationship variable over the
// same edge cannot render different endpoints.
//
// It replaces two weaker mechanisms (rmp #2874, #2875). The first asked the
// topology alone, which cannot tell the two edges of a RECIPROCAL pair apart and
// answered "stored forward" for both — the defect rmp #2504 fixed for relationship
// variables. The second read the handle as a forward-CSR position, which it
// stopped being in rmp #2317, and derived the orientation from whichever edge
// occupied that position. With a handle of 0 the ladder reduces to the topology
// answer the first mechanism gave.
//
// Returns false when g is nil or an endpoint does not resolve, the value
// [resolveHopRel] needs to keep its own degenerate behaviour for that case.
func pathHopStoredInverted(g *lpg.ReadView[string, float64], prevID, dstID, handle uint64) bool {
	if g == nil {
		return false
	}
	ps := pagedOf(g)
	return pagedRelInverted(ps, graph.NodeID(prevID), graph.NodeID(dstID), handle) // task 3452
}

// relPresencePlaceholder is the non-null sentinel stamped under a presence-only
// relationship property key (#1638). Its only requirement is that
// [expr.IsNull] reports false for it and that it is a value lpgPropToExpr could
// never produce as null, so an IS NULL / IS NOT NULL predicate over the key
// yields the same boolean the real value would. It is never read as a value (the
// presence-eligibility invariant guarantees the only reader is the IS NULL /
// IS NOT NULL operator) and never escapes into a result row.
var relPresencePlaceholder = expr.BoolValue(true)

// pickEdgeType chooses the rel-type label to surface for a stored edge.
// LPG merges parallel edges between the same endpoint pair into one entry
// with a label set, so g.EdgeLabels can return more than one label in
// non-deterministic order. When the pattern carries a type filter
// (`r:KNOWS|HATES`), accepted lists the allowed types and pickEdgeType
// returns the first stored label that is also in accepted (deterministic:
// scans stored labels in their EdgeLabels-returned order but prefers any
// accepted match). When accepted is nil or empty, returns the
// alphabetically smallest stored label so the surfaced type is at least
// deterministic across runs. Closes Match2 [6] flake.
func pickEdgeType(stored, accepted []string) string {
	if len(stored) == 0 {
		return ""
	}
	// The accepted list comes from the pattern text (`[r:A|B]`), so it is a
	// handful of names: a nested scan answers it with no per-row allocation,
	// where a set built here cost one map per materialised relationship (rmp
	// #3106). The scan order — stored labels outermost — is the selection rule
	// itself: the FIRST stored label that is accepted wins.
	if len(accepted) > 0 {
		for _, s := range stored {
			for _, a := range accepted {
				if s == a {
					return s
				}
			}
		}
	}
	best := stored[0]
	for _, s := range stored[1:] {
		if s < best {
			best = s
		}
	}
	return best
}

// buildIRProjection converts IR ProjectionItems to a physical Project operator.
// When an item carries a parsed AST expression (item.Expr != nil), the
// executor evaluates it via expr.Eval against a full RowContext — enabling
// property access (n.prop), function calls, and other non-trivial expressions.
// For simple variable references and string-only items the fast schema-lookup
// path is used. The variable fast-path handles plain nodes, relationship
// variables (RelationshipValue reconstruction from edge metadata), and named
// path variables (PathValue reconstruction from flat alternating encoding).
//
// exprContainsAggregate reports whether e or any of its sub-expressions
// invokes one of the openCypher aggregation functions (count/sum/avg/min/
// max/collect/stdev/stdevp/percentileCont/percentileDisc). Used by the
// projection builder to keep the schema-name fast path active for aggregate
// columns even when the projection alias collides with an input variable —
// EagerAggregation upstream has already evaluated the aggregate and stored
// it under the alias name in the schema, so the fast path returns the
// correct value while general eval would re-call the function as a scalar.
func exprContainsAggregate(e ast.Expression) bool {
	if e == nil {
		return false
	}
	switch n := e.(type) {
	case *ast.FunctionInvocation:
		if len(n.Namespace) == 0 {
			switch strings.ToLower(n.Name) {
			case "count", "sum", "avg", "min", "max", "collect",
				"stdev", "stdevp", "percentilecont", "percentiledisc":
				return true
			}
		}
		for _, a := range n.Args {
			if exprContainsAggregate(a) {
				return true
			}
		}
	case *ast.BinaryOp:
		return exprContainsAggregate(n.Left) || exprContainsAggregate(n.Right)
	case *ast.UnaryOp:
		return exprContainsAggregate(n.Operand)
	case *ast.Property:
		return exprContainsAggregate(n.Receiver)
	case *ast.SubscriptExpr:
		return exprContainsAggregate(n.Expr) || exprContainsAggregate(n.Index)
	case *ast.SliceExpr:
		return exprContainsAggregate(n.Expr) || exprContainsAggregate(n.From) || exprContainsAggregate(n.To)
	case *ast.ListLiteral:
		for _, el := range n.Elements {
			if exprContainsAggregate(el) {
				return true
			}
		}
	case *ast.MapLiteral:
		for _, val := range n.Values {
			if exprContainsAggregate(val) {
				return true
			}
		}
	case *ast.CaseExpression:
		if exprContainsAggregate(n.Subject) || exprContainsAggregate(n.ElseExpr) {
			return true
		}
		for _, alt := range n.Alternatives {
			if exprContainsAggregate(alt.Condition) || exprContainsAggregate(alt.Consequent) {
				return true
			}
		}
	}
	return false
}

// exprHasVarMissingFromSchema reports whether e references at least one
// *ast.Variable whose name is NOT present in schema. The projection builder
// uses it to detect a post-aggregation grouping-key expression whose source
// variable was dropped by the aggregation (e.g. `n.a + 1` after grouping by it):
// re-evaluating the AST would resolve the missing variable to null, so the
// precomputed grouping column should be read instead (#1803). Returning false
// is always safe (the builder falls back to normal evaluation), so an
// unrecognised node type simply yields no fast-path rather than a wrong result.
func exprHasVarMissingFromSchema(e ast.Expression, schema map[string]int) bool {
	missing := false
	var walk func(ast.Expression)
	walk = func(x ast.Expression) {
		if x == nil || missing {
			return
		}
		switch n := x.(type) {
		case *ast.Variable:
			if _, ok := schema[n.Name]; !ok {
				missing = true
			}
		case *ast.Property:
			walk(n.Receiver)
		case *ast.LabelPredicate:
			walk(n.Receiver)
		case *ast.BinaryOp:
			walk(n.Left)
			walk(n.Right)
		case *ast.UnaryOp:
			walk(n.Operand)
		case *ast.FunctionInvocation:
			for _, a := range n.Args {
				walk(a)
			}
		case *ast.SubscriptExpr:
			walk(n.Expr)
			walk(n.Index)
		case *ast.SliceExpr:
			walk(n.Expr)
			walk(n.From)
			walk(n.To)
		case *ast.CaseExpression:
			walk(n.Subject)
			for _, alt := range n.Alternatives {
				walk(alt.Condition)
				walk(alt.Consequent)
			}
			walk(n.ElseExpr)
		case *ast.ListLiteral:
			for _, el := range n.Elements {
				walk(el)
			}
		}
	}
	walk(e)
	return missing
}

// exprReferencesVarName reports whether e directly or transitively references
// a *ast.Variable whose Name equals target. Used by the projection builder to
// detect colliding-alias situations where a projection expression references
// the very alias it produces (`RETURN a.id IS NOT NULL AS a`) and the schema
// slot for that alias still holds the upstream variable's value rather than
// the freshly evaluated projection.
func exprReferencesVarName(e ast.Expression, target string) bool {
	if e == nil || target == "" {
		return false
	}
	switch n := e.(type) {
	case *ast.Variable:
		return n.Name == target
	case *ast.Property:
		return exprReferencesVarName(n.Receiver, target)
	case *ast.LabelPredicate:
		return exprReferencesVarName(n.Receiver, target)
	case *ast.BinaryOp:
		return exprReferencesVarName(n.Left, target) || exprReferencesVarName(n.Right, target)
	case *ast.UnaryOp:
		return exprReferencesVarName(n.Operand, target)
	case *ast.FunctionInvocation:
		for _, a := range n.Args {
			if exprReferencesVarName(a, target) {
				return true
			}
		}
	case *ast.SubscriptExpr:
		return exprReferencesVarName(n.Expr, target) || exprReferencesVarName(n.Index, target)
	case *ast.SliceExpr:
		return exprReferencesVarName(n.Expr, target) ||
			exprReferencesVarName(n.From, target) ||
			exprReferencesVarName(n.To, target)
	case *ast.CaseExpression:
		if exprReferencesVarName(n.Subject, target) {
			return true
		}
		for _, alt := range n.Alternatives {
			if exprReferencesVarName(alt.Condition, target) || exprReferencesVarName(alt.Consequent, target) {
				return true
			}
		}
		return exprReferencesVarName(n.ElseExpr, target)
	case *ast.ListLiteral:
		for _, el := range n.Elements {
			if exprReferencesVarName(el, target) {
				return true
			}
		}
	case *ast.MapLiteral:
		for _, val := range n.Values {
			if exprReferencesVarName(val, target) {
				return true
			}
		}
	case *ast.ReduceExpr:
		return exprReferencesVarName(n.Init, target) ||
			exprReferencesVarName(n.Source, target) ||
			exprReferencesVarName(n.Projection, target)
	case *ast.ListComprehension:
		return exprReferencesVarName(n.Source, target) ||
			exprReferencesVarName(n.Predicate, target) ||
			exprReferencesVarName(n.Projection, target)
	case *ast.PatternComprehension:
		return exprReferencesVarName(n.Predicate, target) ||
			exprReferencesVarName(n.Projection, target)
	}
	return false
}

//nolint:gocyclo // dispatches over every projection kind and variable type; splitting would obscure the data-flow
func buildIRProjection(
	items []ir.ProjectionItem,
	child exec.Operator,
	schema map[string]int,
	g *lpg.ReadView[string, float64],
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
	lifted map[ast.Expression]int,
) (exec.Operator, error) {
	projItems := make([]exec.ProjectionItem, len(items))
	// Snapshot the INPUT schema before the loop mutates it. Each projection
	// item's evalFn runs against the INPUT row from the child operator, so
	// fast-path lookups must consult the input schema rather than the
	// progressively-updated live schema. Without this snapshot, an item N
	// taking the fast path on `schema[exprStr]` would resolve to a column
	// index that a PRIOR item set as its OUTPUT position; that index does
	// not address the same value in the INPUT row, so `RETURN a.id AS a,
	// a.id` returned the bound node for the second column instead of the
	// integer property (Return4 [3]).
	//
	// Both snapshots of this function come from the plan-cache entry's layout
	// memo when the build carries one (rmp #3097, [layoutMemo]), keyed on the
	// projection's first item.
	var layoutKey any
	if len(items) > 0 {
		layoutKey = &items[0]
	}
	inputSchema := bopts.projInputSchema(layoutKey, schema)
	_ = inputSchema // referenced below in fast-path branches
	// generalSnap is ONE schema snapshot shared by every general-path item in this
	// body, built on the first item that needs it. Every such item resolves against
	// the SAME input layout — the loop below does not touch the schema map, its
	// per-item update being deferred to the post-projection reset — so the per-item
	// copies this replaces were N copies of one map. Lazy, so a projection made
	// entirely of fast-path items still snapshots nothing.
	var generalSnap rowSchema
	var generalSnapReady bool
	// fusable collects the general-path items — the only ones that build a row
	// context — so the fusion decision can be taken after the pass, when every
	// item's materialisation analysis is known. See projection_fusion.go (#2658).
	// Its backing array is sized for the common body, so collecting allocates
	// nothing up to [projFusableInline] items (rmp #3338).
	var fusableBuf [projFusableInline]fusableProjItem
	fusable := fusableBuf[:0]
	for i, item := range items {
		name := item.Name
		exprStr := item.Expression

		var evalFn func(exec.Row) (expr.Value, error)
		if back, isLifted := lifted[item.Expr]; isLifted {
			// A COUNT { } / EXISTS { } item lifted into a [subqueryApply] below
			// this projection (rmp #3197): its value is already in the input row,
			// back columns from the end — see [liftProjectionSubqueries].
			evalFn = liftedSubqueryRead(back)
		} else if item.Expr != nil {
			if v, ok := item.Expr.(*ast.Variable); ok {
				// VLE relationship-list fast path: reconstruct a list of
				// RelationshipValues from the flat alternating ListValue
				// emitted by VarLengthExpand into the rel-variable column.
				// Shares [decodeVLEHops] with [buildVLERelListFromRow] so the
				// projection and WHERE-clause forms report identical
				// per-instance type/properties on multigraph parallel edges
				// (rmp #1685).
				if bopts != nil {
					if rmeta, isVLERel := bopts.vleRelMeta[v.Name]; isVLERel {
						capturedMeta := rmeta
						capturedG := g
						capturedBopts := bopts
						evalFn = func(row exec.Row) (expr.Value, error) {
							if capturedMeta.listCol >= len(row) {
								return expr.Null, nil
							}
							lv, ok := row[capturedMeta.listCol].(expr.ListValue)
							if !ok {
								return expr.Null, nil
							}
							if len(lv) == 0 {
								// Empty path (0 hops, possible with *0..0 patterns).
								return expr.ListValue{}, nil
							}
							return decodeVLEHops(lv, capturedG, capturedBopts, capturedMeta.edgeType, capturedMeta.acceptedTypes), nil
						}
					}
				}
				// Path variable fast path: reconstruct PathValue from the flat
				// alternating ListValue(s) emitted by the VarLengthExpand
				// operator(s) — one segment per VLE for a chained pattern
				// (`MATCH p = (a)-[*]->(b)-[*]->(c)`). Delegates to the shared
				// [buildPathValueFromVLEMeta] so the projection and the
				// WHERE-clause / RowContext form report identical per-instance
				// relationship type and properties on multigraph parallel edges
				// (rmp #1685). The two special cases this fast path adds over
				// the shared builder are the PathValue-forwarding shortcuts
				// (post-aggregation and post-projection), handled inline before
				// and after delegation.
				if bopts != nil && evalFn == nil {
					if pmeta, isPMeta := bopts.pathVarMeta[v.Name]; isPMeta {
						capturedMeta := pmeta
						capturedG := g
						capturedName := v.Name
						capturedSchema := inputSchema
						capturedBopts := bopts
						evalFn = func(row exec.Row) (expr.Value, error) {
							if capturedMeta.listCol >= len(row) {
								return expr.Null, nil
							}
							// Post-aggregation projection: an EagerAggregation
							// that grouped by `p` stored the PathValue directly
							// into the new key column, dropping the flat-list
							// representation pathVarMeta was built against. If
							// the input schema slot for `p` holds a PathValue,
							// forward it unchanged (With6 [4]).
							if capturedSchema != nil {
								if col, ok := capturedSchema[capturedName]; ok && col < len(row) {
									if pv, isPath := row[col].(expr.PathValue); isPath {
										return pv, nil
									}
								}
							}
							if pv, ok := buildPathValueFromVLEMeta(row, capturedMeta, capturedG, capturedBopts); ok {
								return pv, nil
							}
							// buildPathValueFromVLEMeta returns false when a
							// segment column does not carry a ListValue. The one
							// benign case is a single-segment path whose column
							// already holds a forwarded PathValue (an earlier
							// projection emitted it); forward it. Otherwise null.
							segCount := len(capturedMeta.segments)
							if segCount == 0 {
								segCount = 1
							}
							if segCount == 1 {
								if pv, isPath := row[capturedMeta.listCol].(expr.PathValue); isPath {
									return pv, nil
								}
							}
							return expr.Null, nil
						}
					}
				}
				// Named-path (chain) fast path: reconstruct PathValue from the
				// alternating (srcID, edgeID, dstID) triplets emitted by the
				// fixed-length Expand chain. This covers zero-length
				// (p = (a)), fixed-length (p = (a)-[r]->(b)) and chained
				// (p = (a)-[r1]->(b)-[r2]->(c)) named paths.
				//
				// The fast path is only valid for the FIRST projection above
				// the NamedPath wrapper, while the input row still carries
				// the chain's source columns. Once that projection emits a
				// real PathValue into a new schema slot the entry is removed
				// from pathVarChain so subsequent projections (e.g. RETURN
				// after a WITH) fall through to the regular schema-lookup
				// path.
				if bopts != nil && evalFn == nil {
					if cinfo, isChain := bopts.pathVarChain[v.Name]; isChain {
						capturedInfo := cinfo
						capturedG := g
						capturedName := v.Name
						capturedSchema := inputSchema
						capturedBopts := bopts
						evalFn = func(row exec.Row) (expr.Value, error) {
							// Post-projection forward: if the schema slot for
							// this path variable already carries a PathValue
							// (an earlier projection emitted it into the
							// column), forward it directly. The
							// pathVarChain coordinates only apply to the
							// original chain row layout; after a WITH the
							// column may hold a self-describing PathValue
							// and the chain slots belong to other variables.
							// Without this `WITH … AS p RETURN p` after an
							// aggregating WITH that emitted a ListValue at
							// the p slot would surface NULL (List12 [5]).
							if capturedSchema != nil {
								if col, ok := capturedSchema[capturedName]; ok && col < len(row) {
									switch v := row[col].(type) {
									case expr.PathValue:
										return v, nil
									case expr.ListValue:
										return v, nil
									}
								}
							}
							if capturedInfo.leadingCol >= len(row) {
								return expr.Null, nil
							}
							leadVal := row[capturedInfo.leadingCol]
							if leadVal == nil || expr.IsNull(leadVal) {
								return expr.Null, nil
							}
							// The leading slot may already carry an upgraded
							// NodeValue (when an earlier projection ran) or a
							// raw IntegerValue (from a scan). Both shapes are
							// accepted.
							var leadNode expr.NodeValue
							switch lv := leadVal.(type) {
							case expr.NodeValue:
								leadNode = lv
							case expr.IntegerValue:
								leadNode = buildNodeValueFromID(graph.NodeID(lv), capturedG)
							default:
								return expr.Null, nil
							}
							nodes := make([]expr.NodeValue, 0, len(capturedInfo.steps)+1)
							rels := make([]expr.RelationshipValue, 0, len(capturedInfo.steps))
							nodes = append(nodes, leadNode)
							for _, step := range capturedInfo.steps {
								if step.edgeCol >= len(row) || step.dstCol >= len(row) {
									return expr.Null, nil
								}
								// Accept both IntegerValue (Expand emits raw edge
								// ids) and RelationshipValue (MergeRelationship
								// emits a fully-populated rel into the column).
								var edgeIDVal expr.IntegerValue
								var ok1 bool
								switch ev := row[step.edgeCol].(type) {
								case expr.IntegerValue:
									edgeIDVal, ok1 = ev, true
								case expr.RelationshipValue:
									edgeIDVal, ok1 = expr.IntegerValue(ev.ID), true
								}
								dstIDVal, ok2 := row[step.dstCol].(expr.IntegerValue)
								if !ok1 || !ok2 {
									// OPTIONAL hops or otherwise-missing
									// columns collapse the path to NULL,
									// matching openCypher semantics.
									return expr.Null, nil
								}
								dstNode := buildNodeValueFromID(graph.NodeID(dstIDVal), capturedG)
								// pathStart/pathEnd track the path's traversal
								// order (preceding node → current dst). The
								// edge's storage direction may run either way;
								// when the graph carries edges in BOTH
								// directions between the endpoint pair (Match6
								// [12]'s `a:A -[:T1]-> b:B` + `b:B -[:T2]->
								// a:A`), the pair alone cannot say which of the
								// two the row bound. The row's edge id is the
								// bound edge's HANDLE (rmp #2317), and
								// pathHopStoredInverted resolves the stored
								// orientation from it (rmp #2874, #2875); the
								// hop's per-instance type/properties are then
								// hydrated through the shared resolver (rmp
								// #1685).
								pathStart := nodes[len(nodes)-1].ID
								pathEnd := dstNode.ID
								reversed := pathHopStoredInverted(capturedG, pathStart, pathEnd, uint64(edgeIDVal))
								rels = append(rels, resolveHopRel(capturedBopts, capturedG, pathStart, pathEnd, uint64(edgeIDVal), reversed, step.edgeType, nil))
								nodes = append(nodes, dstNode)
							}
							return expr.PathValue{Nodes: nodes, Relationships: rels}, nil
						}
						// Subsequent projections over the same name read the
						// freshly-projected PathValue column directly via the
						// schema-slot fast-path (round-59 forward) when the
						// row[col] is already a PathValue. The pathVarChain
						// entry is left in place so any pre-projection that
						// runs at runtime BEFORE this projection emits its
						// row (e.g. an aggregation's pre-projection
						// evaluating collect(p) when this RETURN was built
						// in plan-build order) can still reconstruct the
						// PathValue from the chain's original column
						// positions. Deleting at plan-build time was an
						// optimisation that broke nested-aggregate-in-list
						// comprehension cases (List12 [5]).
					}
				}
				// Edge variable fast path: reconstruct RelationshipValue from
				// the three-column triplet (srcID, edgeID, dstID) emitted by
				// the Expand operator.
				if bopts != nil && evalFn == nil {
					if meta, isMeta := bopts.edgeVarMeta[v.Name]; isMeta {
						capturedMeta := meta
						capturedG := g
						capturedName := v.Name
						capturedAlias := name
						capturedSchema := inputSchema
						var capturedCell *entityCell
						if bopts.lazyEntities {
							capturedCell = &entityCell{g: g}
						}
						evalFn = func(row exec.Row) (expr.Value, error) {
							// Post-projection forward: if the input schema
							// slot for this rel variable already carries a
							// RelationshipValue (an earlier projection
							// emitted it into the column), use that
							// directly. The edgeVarMeta srcCol/edgeCol/
							// dstCol coordinates only apply to the Expand-
							// emitted triplet shape; after a WITH the
							// column holds a self-describing
							// RelationshipValue and the triplet slots
							// belong to other variables. Without this
							// short-circuit `MATCH ()-[r]->() WITH r AS
							// r2 MATCH ()-[r2]->() RETURN r2` and the
							// `MATCH … WITH a, r, b … RETURN r` shape
							// surface the wrong edge.
							if capturedSchema != nil {
								if col, ok := capturedSchema[capturedName]; ok && col < len(row) {
									if rv, isRel := row[col].(expr.RelationshipValue); isRel {
										return rv, nil
									}
								}
								// Alias-rename forward: when the projection
								// renames the rel variable (`r1 AS r2`),
								// the input schema carries the renamed
								// column under the ALIAS name. An upstream
								// EagerAggregation that emitted the rel
								// at its grouping-key column also stores
								// the renamed value under the alias. Probe
								// that slot before the triplet
								// reconstruction (whose coordinates are
								// pre-rename and would address other
								// columns in the post-aggregation row).
								if capturedAlias != "" && capturedAlias != capturedName {
									if col, ok := capturedSchema[capturedAlias]; ok && col < len(row) {
										if rv, isRel := row[col].(expr.RelationshipValue); isRel {
											return rv, nil
										}
									}
								}
							}
							if capturedMeta.edgeCol >= len(row) {
								return expr.Null, nil
							}
							edgeIDVal, ok := row[capturedMeta.edgeCol].(expr.IntegerValue)
							if !ok {
								return expr.Null, nil
							}
							edgeID := uint64(edgeIDVal)
							var srcID, dstID uint64
							if capturedMeta.srcCol < len(row) {
								if iv, ok2 := row[capturedMeta.srcCol].(expr.IntegerValue); ok2 {
									srcID = uint64(iv)
								}
							}
							if capturedMeta.dstCol < len(row) {
								if iv, ok2 := row[capturedMeta.dstCol].(expr.IntegerValue); ok2 {
									dstID = uint64(iv)
								}
							}
							// Resolve edge type from the graph if not statically known.
							// For the reverse-edge pass of an undirected expansion
							// the row carries srcID=patternEndpoint and
							// dstID=patternSource; storage holds the edge in the
							// opposite direction. Probe both directions so the
							// reverse pass still carries the relationship's Type
							// and Properties.
							edgeType := capturedMeta.edgeType
							// Paged engine (rmp #3483): the edge cell is the
							// relationship-record id (D6b); its endpoints, type and
							// properties come from the record. The old engine's
							// mapper below resolves nothing there, which left a
							// bare `RETURN r` without its type and properties, and
							// a multi-type pattern with the declared first type.
							ps := pagedOf(capturedG)
							if edgeIDVal < 0 {
								return expr.Null, nil
							}
							if capturedCell != nil {
								return capturedCell.setRel(edgeID, srcID, dstID, edgeType, "", "", true), nil
							}
							return pagedRelValue(ps, edgeID, srcID, dstID, edgeType, nil), nil
						}
					}
				}
				if evalFn == nil {
					// Node variable fast path: direct column lookup, with an in-line
					// IntegerValue(NodeID) → NodeValue upgrade so bare `RETURN u` for
					// a bound node produces the documented shape. Non-node
					// IntegerValues (literals, edge IDs) pass through unchanged.
					//
					// Exception: scalar columns (aggregate outputs such as count(*),
					// sum, avg) must NOT be upgraded — an integer count that
					// numerically equals a real NodeID would be mis-elevated into a
					// full graph node. bopts.scalarCols tracks which variable names
					// were produced by EagerAggregation and must pass through as-is.
					if colIdx, ok2 := schema[v.Name]; ok2 {
						idx := colIdx
						capturedG := g
						varIsScalar := bopts != nil && bopts.scalarCols != nil
						if varIsScalar {
							_, varIsScalar = bopts.scalarCols[v.Name]
						}
						if !varIsScalar && bopts != nil && bopts.projAliasScalarCols != nil {
							if _, ok3 := bopts.projAliasScalarCols[v.Name]; ok3 {
								varIsScalar = true
							}
						}
						// aggKeyScalarCols: a non-Variable EagerAggregation
						// grouping key (e.g. `WITH a.num2 % 3 AS mod`) stores
						// the computed integer at the post-aggregation `mod`
						// column. Reading `mod` via the Variable fast path
						// must NOT upgrade that integer to a NodeValue when
						// it numerically coincides with an interned NodeID.
						// Only the post-aggregation Variable read consults
						// this set; the pre-projection's buildRowCtxFromMutator
						// does not, so the grouping expression itself can
						// still see `a` as a NodeValue (closes WithOrderBy4
						// [12] without regressing Return6 [1]).
						if !varIsScalar && bopts != nil && bopts.aggKeyScalarCols != nil {
							if _, ok3 := bopts.aggKeyScalarCols[v.Name]; ok3 {
								varIsScalar = true
							}
						}
						if varIsScalar {
							// Scalar aggregate output: return the raw value without
							// upgrade. Integer counts/sums can numerically coincide with
							// a real NodeID and must not be elevated to NodeValue.
							evalFn = func(row exec.Row) (expr.Value, error) {
								if idx < len(row) {
									return row[idx], nil
								}
								return expr.Null, nil
							}
						} else if bopts != nil && bopts.lazyEntities && capturedG != nil {
							// A lazy node cell (rmp #1825): the identity now, the
							// labels and properties when the row is read.
							cell := &entityCell{g: capturedG}
							evalFn = func(row exec.Row) (expr.Value, error) {
								if idx < len(row) {
									return cell.setNode(row[idx]), nil
								}
								return expr.Null, nil
							}
						} else if bopts != nil && bopts.carryNodeIDProj && !bopts.aliasHasScalarFact(name) {
							// A carrier projection (rmp #3326, node_id_carry.go):
							// the cell passes through as it is — a node id stays
							// an id, read whole only by the reader that needs it.
							// Every other cell is returned unchanged by the
							// upgrade below too, so only the copy is skipped.
							evalFn = func(row exec.Row) (expr.Value, error) {
								if idx < len(row) {
									return row[idx], nil
								}
								return expr.Null, nil
							}
						} else {
							evalFn = func(row exec.Row) (expr.Value, error) {
								if idx < len(row) {
									return upgradeNodeIDToValue(row[idx], capturedG), nil
								}
								return expr.Null, nil
							}
						}
					}
				}
			}
			if evalFn == nil {
				// Schema-name fast path: when an upstream operator (e.g.
				// EagerAggregation) has pre-computed and named the output
				// column, prefer a direct index lookup over expression
				// re-evaluation. This avoids calling aggregate functions as
				// scalar functions. The IntegerValue(NodeID) → NodeValue
				// upgrade is deliberately NOT applied here: aggregate
				// results (count(*), sum(...), etc.) are scalar integers
				// that can numerically collide with a real NodeID and would
				// be mis-upgraded into a node row.
				//
				// Soundness guard: the fast path is only safe when the
				// schema slot already carries the projection's output
				// value. That holds in three cases:
				//   (a) name is registered as a scalar aggregate output
				//       column (bopts.scalarCols) — EagerAggregation
				//       pre-computed the column under this name.
				//   (b) the expression string equals the alias text —
				//       no transformation is required.
				//   (c) exprStr is empty — no AST expression was
				//       carried, so direct lookup is the only option.
				// When none of those hold the alias may be shadowing a
				// pre-projection variable whose slot still holds the
				// source value (e.g. RETURN n.name AS n, where schema[n]
				// is the bound node); the fast path would return that
				// stale value instead of the projected one, so the
				// general eval path runs instead.
				//
				// Edge-variable carve-out: when the alias name maps to a
				// bound relationship variable (i.e. the schema slot carries
				// an Expand-emitted edge id rather than the projection's
				// evaluated value), the fast path is unsound. Without this
				// carve-out, `RETURN type(r) AS r` would bypass evaluation
				// of `type(r)` and return the raw IntegerValue edge id
				// instead of the relationship type label.
				aliasIsBoundRel := false
				if bopts != nil && bopts.edgeVarMeta != nil {
					_, aliasIsBoundRel = bopts.edgeVarMeta[name]
				}
				// Colliding-alias guard: an item `<expr> AS name` whose
				// name is already bound in the INPUT schema must read the
				// slot only when that slot already holds THIS item's value.
				// That is the case when an earlier projection projected the
				// same item — it registered the expression string as a
				// secondary key on the alias's column, so both keys name one
				// column — or when the slot is precomputed for it: a grouping
				// key of an EagerAggregation (preprojectedCols) or an
				// aggregate output (the expression contains an aggregate,
				// which general eval would re-run as a scalar function).
				// Otherwise the slot holds the value of a DIFFERENT variable
				// of that name, and reading it returned that variable: `RETURN
				// a.id AS a` returned the node, and `MATCH (x) RETURN 1 AS x`
				// returned x instead of 1 (rmp #2914) — the literal and
				// parameter shapes were once exempted here on the claim that
				// their value matches the slot, which holds only for the
				// re-projection of the same item.
				skipForCollidingAlias := false
				isPreprojSlot := false
				if bopts != nil && bopts.preprojectedCols != nil {
					_, isPreprojSlot = bopts.preprojectedCols[name]
				}
				if exprStr != name && !isPreprojSlot && !exprContainsAggregate(item.Expr) {
					if col, exists := schema[name]; exists {
						if exprCol, same := schema[exprStr]; !same || exprCol != col {
							skipForCollidingAlias = true
						}
					}
				}
				if !aliasIsBoundRel && !skipForCollidingAlias {
					if colIdx, ok2 := schema[name]; ok2 {
						idx := colIdx
						evalFn = func(row exec.Row) (expr.Value, error) {
							if idx < len(row) {
								return row[idx], nil
							}
							return expr.Null, nil
						}
					}
				}
			}
			if evalFn == nil {
				// Post-aggregation grouping-key fast path (#1803): when the item's
				// expression names an existing input-schema column (the grouping
				// column EagerAggregation emitted under the expression's string
				// form) AND the expression references a variable the aggregation
				// dropped, read that precomputed column instead of re-evaluating
				// the AST — which would resolve the missing variable to null
				// (e.g. `RETURN n.a + 1, count(*)`). Aliased keys are untouched:
				// their column is named by the alias, not by exprStr.
				if colIdx, ok := schema[exprStr]; ok && exprHasVarMissingFromSchema(item.Expr, schema) {
					idx := colIdx
					evalFn = func(row exec.Row) (expr.Value, error) {
						if idx < len(row) {
							return row[idx], nil
						}
						return expr.Null, nil
					}
				}
			}
			if evalFn == nil {
				// General path: evaluate full AST expression with loaded RowContext.
				if !generalSnapReady {
					generalSnap = bopts.projGeneralRowSchema(layoutKey, schema)
					generalSnapReady = true
				}
				schemaSnap := generalSnap
				capturedExpr := item.Expr
				capturedG := g
				capturedParams := params
				capturedReg := reg
				capturedBopts := bopts
				// Lazy / partial node materialisation (#1500, #1659) for
				// scalar-only projections such as `RETURN n.name` or
				// `RETURN id(r)`: the projected value is a scalar / list / fresh
				// NodeValue-by-id, so partially loading the bound entity it reads
				// from is sound ONLY when the projection expression dereferences
				// every entity it touches through scalar accesses or a
				// field-extractor function (id/type/labels/keys/startNode/endNode)
				// — i.e. the analysis did not bail AND no variable needs the whole
				// node. A bare-variable projection (`RETURN n`), properties(n), or
				// any other whole-node use returns the node itself into the row, so
				// it must keep full eager materialisation; the gate below disables
				// the partial path for those cases by nulling scalarUse.
				//
				// Since rmp #3326 the gate is kept PER VARIABLE when some
				// variable needs the whole node: that variable is still loaded
				// whole, but the others the item reads through scalar shapes
				// stay partial and the variables it never names are not loaded
				// at all. Nulling the analysis, as before, loaded every node of
				// the row whole — on `WITH s, CASE WHEN l:D THEN l END AS d`
				// the unnamed Contract node of every row. Such an item's value
				// can escape, so its context takes no lazy arena (owned, as the
				// aggregation pre-projection does, rmp #2890). An expression
				// the analysis cannot classify loads only the names it can read
				// ([nodeRefsUse]), each whole, on fresh slots.
				if caseItemCarriesID(bopts != nil && bopts.carryNodeIDProj, capturedExpr, name, bopts) {
					// A CASE item of a carrier projection whose results are plain
					// nodes emits the chosen node as its id (rmp #3335,
					// [caseCarryUses]). Its value can escape, so its context
					// takes no lazy arena; it is not fused.
					uses, _ := caseCarryUses(capturedExpr, bopts)
					casePlan := newRowBindPlan(schemaSnap, capturedBopts, capturedG, uses)
					evalFn = func(row exec.Row) (expr.Value, error) {
						countProjRowCtxBuild()
						v, err := evalRowPooledOwned(capturedExpr, row, casePlan, capturedParams, capturedReg)
						return carryCaseResult(v), err
					}
					projItems[i] = exec.ProjectionItem{Alias: name, Eval: evalFn}
					continue
				}
				scalarUse, bail := analyseNodeScalarUseFor(bopts, capturedExpr)
				projectsWholeNode := false
				for _, u := range scalarUse {
					// A nodeRefOnly use is a subquery's correlation read (rmp
					// #3198): the subquery returns its own value, never the outer
					// binding, so the raw id it binds cannot escape into the row.
					if u.needsWholeNode && !u.nodeRefOnly {
						projectsWholeNode = true
						break
					}
				}
				var itemPlan *rowBindPlan
				if bail {
					scalarUse = nodeRefsUseFor(bopts, capturedExpr)
					// Keyed on the item, so an execution of a cached plan reuses
					// the binding program an earlier one resolved (rmp #3098).
					itemPlan = newRefsRowBindPlan(&items[i], schemaSnap, capturedBopts, capturedG, scalarUse)
				} else {
					itemPlan = newKeyedRowBindPlan(&items[i], schemaSnap, capturedBopts, capturedG, scalarUse)
				}
				owned := projectsWholeNode && !bail
				// scalarUse is now the GATED analysis — exactly what this item's
				// closure hands populateRowCtx — which is what the fusion union
				// must be built from (#2658).
				fusable = append(fusable, fusableProjItem{idx: i, expr: capturedExpr, use: scalarUse, owned: owned, fresh: itemPlan.fresh, plan: itemPlan})
				// The item's own closure is made after the fusion decision, and
				// only when the body does not fuse ([unfusedProjEval]): a fused
				// body replaces it, so making it here cost one allocation per item
				// per execution that nothing called (rmp #3338). Nothing between
				// here and the decision reads this item's Eval.
				projItems[i] = exec.ProjectionItem{Alias: name}
				continue
			}
		} else if colIdx, ok := schema[exprStr]; ok {
			// String-only projection (no AST expression). Aggregate aliases
			// and pre-aggregated columns land here, so we cannot safely
			// upgrade IntegerValue → NodeValue (a scalar count that numerically
			// matches a NodeID would be mis-upgraded).
			idx := colIdx
			evalFn = func(row exec.Row) (expr.Value, error) {
				if idx < len(row) {
					return row[idx], nil
				}
				return expr.Null, nil
			}
		} else if colIdx, ok := schema[name]; ok {
			// Alias fallback. Same caveat as above — no kind information, no
			// upgrade.
			idx := colIdx
			evalFn = func(row exec.Row) (expr.Value, error) {
				if idx < len(row) {
					return row[idx], nil
				}
				return expr.Null, nil
			}
		} else {
			evalFn = func(_ exec.Row) (expr.Value, error) { return expr.Null, nil }
		}

		// The per-item schema update is deferred to the post-projection
		// reset below. Updating schema in-place during the loop would leak
		// item i's OUTPUT column index into item i+1's fast-path lookups,
		// which run against the INPUT row (e.g. `RETURN a.id AS a, a.id`:
		// item 0 sets schema[a.id]=0 as a secondary key for ORDER BY, then
		// item 1 falls through to schema[a.id]=0 and returns INPUT row[0] =
		// bound NodeValue instead of evaluating a.id against it). The
		// inputSchema snapshot taken before the loop still informs the
		// fast-path branches that need to see the input layout.
		projItems[i] = exec.ProjectionItem{Alias: name, Eval: evalFn}
	}
	// Tag every computed (non-Variable) projection alias in scalarCols so
	// downstream operators (Sort, Limit, RETURN) reading the column do not
	// re-upgrade its integer value to a NodeValue when it numerically
	// coincides with an existing node id (WithSkipLimit3 [3]: `WITH
	// a.count AS count` with count=14 was surfacing as `({count: 14})`
	// instead of the integer 14).
	//
	// Skip aliases that shadow an input-schema variable that is NOT
	// already tagged scalar — the upstream still treats that name as a
	// bound entity, and a Selection / pre-projection that reads it via
	// buildRowCtx would otherwise see scalarCols[name] and incorrectly
	// skip the entity upgrade. Closes the round-52 / round-56 collision
	// pattern (TestMerge_OnMatchSet's `count(n) AS n` would have flipped
	// Selection on `n` to a no-upgrade path).
	if bopts != nil {
		for _, item := range items {
			if item.Expr == nil {
				continue
			}
			if _, isVar := item.Expr.(*ast.Variable); isVar {
				continue
			}
			// A CASE item that carries a node as its id is a node column (rmp
			// #3335, [caseCarryUses]).
			if caseItemCarriesID(bopts.carryNodeIDProj, item.Expr, item.Name, bopts) {
				continue
			}
			// Skip when the alias name was already in the INPUT schema as
			// a bound entity (where a Selection below this projection
			// might still need to upgrade the variable to a NodeValue /
			// RelationshipValue). Adding such an alias to
			// projAliasScalarCols would taint pre-projection closures
			// that captured bopts and read it at runtime.
			if _, shadowsInput := inputSchema[item.Name]; shadowsInput {
				continue
			}
			if bopts.projAliasScalarCols == nil {
				bopts.projAliasScalarCols = make(map[string]struct{})
			}
			bopts.projAliasScalarCols[item.Name] = struct{}{}
		}
	}
	// Post-projection schema reset: the live row has exactly one column per
	// projection item at indices 0..len(items)-1. Stale entries from the
	// upstream pipeline (e.g. an UNWIND element variable that the projection
	// dropped) MUST be removed from the shared schema map; otherwise
	// schemaWidth(schema) returns a wider value than the actual row, and
	// downstream operators that allocate fresh columns via that helper
	// (Apply, Expand, AllNodesScan, …) mis-offset their bindings.
	//
	// The reset preserves only the alias→index mapping and the secondary
	// expression-string keys registered above; everything else is dropped.
	// Two passes so alias keys are not overwritten by another item's
	// secondary expression key when their names collide. For example
	// `WITH a AS b, b AS tmp` would otherwise let item 1's expression
	// key `b` overwrite item 0's alias key `b` and put the post-
	// projection slot for `b` at item 1's index — which then surfaces
	// item 1's value (`b`'s pre-projection value) instead of item 0's
	// (`a`'s pre-projection value). Closes With7 [1]'s rename-swap
	// chain.
	//
	// The RETURN projection under the result root writes its aliases only: the
	// final column passthrough is the one reader of the schema after it, and it
	// looks up aliases (rmp #3355, [buildOpts.rootProjItems]).
	atRoot := bopts != nil && len(items) > 0 && bopts.rootProjItems == &items[0]
	resetProjectionSchema(schema, items, atRoot)
	// Projection fusion (rmp #2658): give every general-path item ONE shared
	// per-row [expr.RowContext] instead of one each, so a body that reads two
	// properties off the same bound entity resolves that entity once per ROW rather
	// than once per COLUMN. The replacement closures are installed BEFORE the
	// columnar builders below, because those capture [exec.ProjectionItem.Eval] by
	// value as their per-row fallback and would otherwise capture the unfused one.
	// Declines — leaving the body exactly as the loop built it — below two
	// general-path items, and whenever the shared materialisation level would
	// demote any single item; see projection_fusion.go.
	var projBinder exec.RowBinder
	if binder, fns := newProjRowBinder(layoutKey, fusable, generalSnap, g, params, reg, bopts); binder != nil {
		for k := range fusable {
			projItems[fusable[k].idx].Eval = fns[k]
		}
		projBinder = binder
	} else {
		for k := range fusable {
			projItems[fusable[k].idx].Eval = unfusedProjEval(&fusable[k], params, reg)
		}
	}
	// ERROR-TO-NULL FOR HIDDEN ITEMS (rmp #2662). A Hidden item exists only so a
	// downstream Sort can read an ORDER BY key it does not output (#1805), and
	// since #2662 it may carry the KEY EXPRESSION rather than the entity. Reading
	// the key through a projection column instead of through the sort operator
	// must not change what a failing key does: [exec.sortKeyValue] maps an
	// evaluator error to NULL, so `UNWIND ['a'] AS s RETURN 1 AS x ORDER BY s.foo`
	// orders on NULL and returns its rows. A projection error, by contrast, fails
	// the query. Give the hidden column sortKeyValue's contract so the two are the
	// same program.
	//
	// It is installed AFTER the fusion above (which replaces Eval) and BEFORE the
	// columnar builders below (which capture Eval by value as their per-row
	// fallback), so every route to the value carries it. It cannot affect a
	// VISIBLE column: only Hidden items are wrapped, and a Hidden item never
	// reaches a result set.
	for i, item := range items {
		if !item.Hidden || projItems[i].Eval == nil {
			continue
		}
		inner := projItems[i].Eval
		projItems[i].Eval = func(row exec.Row) (expr.Value, error) {
			v, err := inner(row)
			if err != nil {
				//nolint:nilerr // deliberate: this IS the error-to-NULL contract of
				// exec.sortKeyValue (cypher/exec/sort.go), reproduced here so that
				// reading an ORDER BY key through a hidden projection column is the
				// same program as reading it through the sort operator. Propagating
				// the error would fail queries that #1805 requires to return rows
				// ordered on NULL.
				return expr.Null, nil
			}
			return v, nil
		}
	}
	// Late-materialisation columnar projection (#1704 P2, #1823): when EVERY item
	// is a plain scalar-property access on a bound node, build a [exec.ColumnarProject]
	// that fills a typed Chunk and boxes only at the sink. Each filler carries the
	// item's own general-eval closure ([exec.ProjectionItem.Eval]) as a
	// byte-identical fallback for any row whose cell is not a resolvable bare
	// NodeID. Otherwise fall back to the row-at-a-time [exec.Project].
	//
	// The columnar drain ([Result.materializeColumnar]) enforces the per-result
	// byte budget itself, so — unlike the general Project's per-row guard
	// ([applyProjectionRowBudget], #1852, which only guards the range()-style
	// multi-column function-call blow-up that this property-access-only path never
	// takes) — a configured budget does not disable this path.
	if columnarProj, ok, cErr := tryBuildColumnarProjection(items, projItems, child, inputSchema, g, bopts); cErr != nil {
		return nil, cErr
	} else if ok {
		return attachProjRowBinder(columnarProj, projBinder), nil
	}
	// Late-materialisation columnar SCALAR-COLUMN passthrough (#2045): when EVERY
	// item is a plain variable naming a scalar column the columnar child already
	// materialised (a WITH-projection over a columnar chain, e.g.
	// `... WITH n.v AS v RETURN v`), build a [exec.ColumnarProject] whose chunk
	// fillers COPY those materialised cells from the child's chunk unboxed instead
	// of pulling the child row-at-a-time and re-boxing every cell at the operator
	// boundary. This consumes only already-materialised values — no sink-time graph
	// read — so it does not touch the box-at-sink isolation contract. Otherwise fall
	// back to the row-at-a-time [exec.Project].
	if passthrough, ok, pErr := tryBuildColumnarScalarPassthrough(items, projItems, child, inputSchema, bopts); pErr != nil {
		return nil, pErr
	} else if ok {
		return attachProjRowBinder(passthrough, projBinder), nil
	}
	p, err := exec.NewProject(child, projItems)
	if err != nil {
		return nil, err
	}
	return attachProjRowBinder(applyProjectionRowBudget(p, bopts), projBinder), nil
}

// attachProjRowBinder installs b on the projection operator op, so op brackets
// every per-row item loop it drives with one shared binding context (#2658).
//
// It type-switches rather than taking a concrete type because buildIRProjection
// returns three shapes — a plain [exec.Project], a [exec.ColumnarProject], and a
// columnar scalar passthrough (also a ColumnarProject) — and all three drive the
// same [exec.ProjectionItem] closures row-at-a-time. A nil b is the "not fused"
// case and leaves op untouched. Anything else is returned unchanged: the profiler
// wrapper is applied later, by buildOperator's single wrap point, so no wrapped
// operator reaches this function.
func attachProjRowBinder(op exec.Operator, b exec.RowBinder) exec.Operator {
	if b == nil {
		return op
	}
	switch p := op.(type) {
	case *exec.ColumnarProject:
		p.WithRowBinder(b)
	case *exec.Project:
		p.WithRowBinder(b)
	}
	return op
}

// unfusedProjEval is the eval closure of a general-path projection item whose
// body does not fuse: the item binds its own row context through its own plan.
func unfusedProjEval(it *fusableProjItem, params map[string]expr.Value, reg expr.FunctionRegistry) func(exec.Row) (expr.Value, error) {
	capturedExpr, itemPlan := it.expr, it.plan
	if it.owned {
		return func(row exec.Row) (expr.Value, error) {
			countProjRowCtxBuild()
			return evalRowPooledOwned(capturedExpr, row, itemPlan, params, reg)
		}
	}
	return func(row exec.Row) (expr.Value, error) {
		countProjRowCtxBuild()
		return evalRowPooled(capturedExpr, row, itemPlan, params, reg)
	}
}

// projResetLinearMax is the largest projection whose post-projection schema
// reset decides alias collisions by a linear scan of the items rather than a map.
const projResetLinearMax = 16

// resetProjectionSchema rewrites schema to the layout a projection of items
// emits: each item's alias at its own column, plus each item's expression string
// as a secondary key on that column, unless the expression is empty, equals the
// alias, or names another item's alias. Every other entry is dropped.
//
// A later item wins a duplicated key, and an expression key never overwrites an
// alias key (they are disjoint by the rule above), so writing the aliases in item
// order and then the expression keys in item order yields exactly the layout the
// previous two-map construction produced — without building either map: the
// reset cost three allocations and two map walks per projection per execution
// (rmp #3338). Over [projResetLinearMax] items the alias test uses a set.
//
// aliasesOnly drops the expression keys: the layout then holds each alias at its
// column and nothing else. It is for the projection whose output only the final
// column passthrough reads (rmp #3355): once aliases and expression keys together
// pass eight, the expression keys grow the map from its small form to a table on
// every execution, for keys no reader looks up.
func resetProjectionSchema(schema map[string]int, items []ir.ProjectionItem, aliasesOnly bool) {
	if aliasesOnly {
		clear(schema)
		for i := range items {
			schema[items[i].Name] = i
		}
		return
	}
	var aliases map[string]struct{}
	if len(items) > projResetLinearMax {
		aliases = make(map[string]struct{}, len(items))
		for i := range items {
			aliases[items[i].Name] = struct{}{}
		}
	}
	isAlias := func(name string) bool {
		if aliases != nil {
			_, ok := aliases[name]
			return ok
		}
		for i := range items {
			if items[i].Name == name {
				return true
			}
		}
		return false
	}
	clear(schema)
	for i := range items {
		schema[items[i].Name] = i
	}
	for i := range items {
		x := items[i].Expression
		if x == "" || x == items[i].Name || isAlias(x) {
			continue
		}
		schema[x] = i
	}
}

// tryBuildColumnarProjection builds a [exec.ColumnarProject] for a projection all
// of whose items are plain scalar-property accesses on a bound node (#1704 P2).
// It returns (op, true, nil) when the shape qualifies, (nil, false, nil) to fall
// back to the row-at-a-time [exec.Project], or (nil, false, err) on a build error.
//
// columnarScanVar returns the bound node variable of a single-node scan IR node
// (AllNodesScan or NodeByLabelScan) — the leaf the columnar filter chain unboxes —
// and whether plan is such a scan.
func columnarScanVar(plan ir.LogicalPlan) (string, bool) {
	switch s := plan.(type) {
	case *ir.AllNodesScan:
		return s.NodeVar, true
	case *ir.NodeByLabelScan:
		return s.NodeVar, true
	}
	return "", false
}

// tryBuildColumnarFilterChain recognises `Projection(scalar props) → Selection →
// single-node scan` — the shape the whole columnar read chain unboxes (#1704 P3) —
// and, when it matches with the scan at the base of the schema and a columnar-
// evaluable predicate, builds scan → [exec.ColumnarFilter] → chunk-input
// [exec.ColumnarProject] so BOTH the per-row scan NodeID box and the per-row filter
// property box vanish. It returns (op, true, nil) on a match, (nil, false, nil) to
// fall through to the normal serial build (which yields the byte-identical boxed
// Filter + row/columnar projection), or (nil, false, err) on a build error.
//
// It is built at the Projection level, NOT the Selection level, so a
// [exec.ColumnarFilter] (and its predicate closure) is materialised ONLY when a
// columnar projection will actually consume it column-major — a filter feeding an
// aggregation or any non-columnar parent keeps the plain [exec.Filter] with no
// added allocation. All checks run against a hypothetical single-column schema
// BEFORE any operator is built, so a non-match never half-mutates the real schema;
// once committed, the scan and projection are built through the SAME buildOperator /
// buildIRProjection the serial path uses, so the schema layout every operator above
// sees is identical.
// indexSeekWouldFire reports whether buildOperator would replace sel's scan with an
// index access path — a hash seek on an equality, a key-set seek on a disjunction of
// equalities, or a range seek — had the columnar recognisers not claimed the shape first
// (#2204).
//
// It is READ-ONLY with respect to the caller's state: every underlying rewrite mutates
// the schema map it is given, so this probes against a COPY, exactly as the columnar
// recognisers probe their own shape against a hypothetical schema. The operators the
// probe builds are discarded; that costs one throwaway build per query BUILD, never per
// row, which is the same order as the recogniser's own pre-check.
//
// Being defined in terms of the real rewrites, rather than re-deriving their conditions,
// is deliberate: a probe that guessed would drift from what buildOperator actually does,
// and the failure mode of drift here is silently losing an index again.
//
// When schema is empty — the only case either caller reaches — the operator the
// probe built is not discarded: it is handed to the Selection build of the same
// statement through bopts, so the seek is built once per execution (rmp #3096,
// see [seekProbeVerdict]). labelSrc is the statement's resolver, the one that
// build passes, so the handed-off operator is the one it would have built.
func indexSeekWouldFire(
	sel *ir.Selection,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	bopts *buildOpts,
) bool {
	// Cheapest possible gate first: with no index registered no seek can fire, so a
	// workload that defines none never pays for the probe at all. This matters because
	// the probe below builds throwaway operators — about seven allocations per query
	// BUILD — and an unindexed workload would otherwise carry that cost for an answer
	// that is always "no". Manager.Count is one RLock over a map length.
	if idxMgr == nil || sel == nil || idxMgr.Count() == 0 {
		return false
	}
	var g *lpg.ReadView[string, float64]
	if lw, ok := walker.(*lpgNodeWalker); ok {
		g = lw.g
	}

	if labelSrc == nil {
		labelSrc = labelSrcFromView(g)
	}
	// The verdict is handed on only for an empty schema; see [seekProbeVerdict].
	handOff := len(schema) == 0

	// Each builder writes the schema only on success, so with an empty schema one
	// map serves all three; it is replaced should a declining builder ever write.
	var work map[string]int
	probeSchema := func() map[string]int {
		if !handOff || work == nil || len(work) != 0 {
			work = copySchema(schema)
		}
		return work
	}

	// Hash seek on `n.prop = <const>`.
	op, ok, hashErr := tryBuildIndexSeekFromSelection(sel, params, probeSchema(), idxMgr, labelSrc, bopts)
	if hashErr == nil && ok {
		settleProbe(handOff, bopts, sel, seekProbeHash, op, work, false)
		return true
	}
	// Key-set seek: a disjunction of equalities on one property (#2183).
	if op, ok := tryBuildIndexSeekSetFromSelection(sel, params, probeSchema(), idxMgr, g, bopts); ok {
		settleProbe(handOff, bopts, sel, seekProbeSet, op, work, hashErr != nil)
		return true
	}
	// Range seek on a bound btree (#1505), including the numeric companion #2169 opens.
	if op, ok := buildRangeSeekIfEnabled(bopts, sel, probeSchema(), idxMgr, g, params); ok {
		settleProbe(handOff, bopts, sel, seekProbeRange, op, work, hashErr != nil)
		return true
	}
	return false
}

// settleProbe hands a probe-built operator to the Selection build when handOff
// holds, and releases it otherwise.
func settleProbe(handOff bool, bopts *buildOpts, sel *ir.Selection, kind seekProbeKind, op exec.Operator, after map[string]int, hashErr bool) {
	if !handOff {
		closeProbe(op)
		return
	}
	bopts.recordSeekProbe(sel, kind, op, after, hashErr)
}

// closeProbe releases an operator built only to answer a planning question.
func closeProbe(op exec.Operator) {
	if op != nil {
		_ = op.Close()
	}
}

func tryBuildColumnarFilterChain(
	proj *ir.Projection,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	bopts *buildOpts,
) (exec.Operator, bool, error) {
	if bopts == nil || len(schema) != 0 {
		// A non-empty schema means the scan would not bind at column 0, breaking the
		// chunk-column ⇔ row-column alignment the chain relies on; fall back.
		return nil, false, nil
	}
	lw, ok := walker.(*lpgNodeWalker)
	if !ok || lw.g == nil || lw.morsel != nil {
		return nil, false, nil
	}
	g := lw.g
	sel, isSel := proj.Child.(*ir.Selection)
	if !isSel || sel.PredicateExpr == nil {
		return nil, false, nil
	}
	scanVar, isScan := columnarScanVar(sel.Child)
	if !isScan {
		return nil, false, nil
	}
	// An INDEX ACCESS PATH outranks columnar execution, and by a different order of
	// magnitude: a seek is sublinear in the label population where the columnar chain is
	// linear in it. The round-3 audit measured the consequence of getting this wrong —
	// `MATCH (p:Person {age: v}) RETURN p.age` on an indexed property took 553 us at
	// N=4000 and 9.67 ms at N=64000, IDENTICAL to the same query with the seek disabled,
	// because this recogniser claimed the shape at the Projection level before
	// buildOperator could reach the Selection-level seek rewrites. The entity-projecting
	// form of the SAME predicate was flat at ~4.2 us. So an index made the query slower
	// than not having one, purely as a function of the RETURN shape (#2204).
	//
	// Decline when a covering seek would fire. The probe is read-only — see
	// [indexSeekWouldFire] — and the declined query then takes the row-mode seek path,
	// which is flat in the label population. Composing the two (seek to narrow the
	// stream, columnar to avoid boxing what survives) is the better end state and is
	// tracked separately; yielding is the part that is unconditionally correct.
	if indexSeekWouldFire(sel, walker, labelSrc, params, schema, idxMgr, bopts) {
		return nil, false, nil
	}
	// The min-cardinality label re-anchor (#2077) replaces the scanned label with the
	// smallest one in the conjunction, which reduces the number of rows SCANNED.
	// Columnar execution only removes a constant factor from each scanned row, so it
	// must never pre-empt the re-anchor — and since #2186 taught
	// [buildColumnarPredicate] to accept a LabelPredicate, this recogniser would
	// otherwise claim exactly the `(n:A:B)` shape the re-anchor exists for.
	// [buildMinLabelScanIfEnabled] is what buildOperator would reach; these are its
	// preconditions, evaluated read-only.
	if bopts.minLabelScanEnabled {
		if _, _, _, wouldReanchor := pickMinLabel(sel, labelSrc); wouldReanchor {
			return nil, false, nil
		}
	}
	// The set-at-a-time multi-label conjunction (#2133) is the same argument taken
	// one step further: it reduces the rows scanned to the exact answer, so it must
	// not be pre-empted either. It is checked SEPARATELY from the re-anchor above
	// because the two fire on different conditions — when the smallest label is
	// written first the re-anchor has nothing to do, yet the intersection may still
	// remove rows, and without this guard that reduction was measurably lost to the
	// columnar chain.
	//
	// The reverse case needs no guard here: the intersection's own gate fires only
	// on a STRICT row reduction, so when it would remove no rows it declines and
	// leaves this recogniser the shape — which is why this yield cannot cost the
	// caller column-major execution for nothing.
	if bopts.bitmapIntersectEnabled {
		if counter, canCount := labelSrc.(labelCardinalitySource); canCount {
			if _, _, wouldIntersect := pickLabelIntersection(sel, labelSrc, counter); wouldIntersect {
				return nil, false, nil
			}
		}
	}
	// Pre-check against a hypothetical schema (scanVar at column 0) so a non-match
	// never mutates the real schema. The predicate must be columnar-evaluable and
	// every projection item a scalar property on the scanned node at column 0.
	tmpSchema := map[string]int{scanVar: 0}
	if _, matched := buildColumnarPredicate(sel.PredicateExpr, tmpSchema, g, params, reg, bopts); !matched {
		return nil, false, nil
	}
	for i := range proj.Items {
		nodeCol, _, itemOK := columnarPropertyItem(proj.Items[i], tmpSchema, bopts)
		if !itemOK || nodeCol != 0 {
			return nil, false, nil
		}
	}
	// Committed: build the chain. buildOperator sets schema[scanVar]=0; the filter
	// preserves the schema; buildIRProjection installs the projection output layout
	// and — seeing a NodeIDColumnProducer child — selects the chunk-input path.
	undo := snapshotBuildState(schema, bopts)
	scanOp, err := buildOperator(sel.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, nil, bopts)
	if err != nil {
		return nil, false, err
	}
	// A CAPABILITY assertion, so it survives the PROFILE wrapper by construction
	// ([exec.Profiler.Wrap] re-implements NodeIDColumnProducer). It still has to put
	// the builder state back on the way out: buildOperatorRec re-builds this same
	// subtree, and a build stacked on the columns this one recorded returns zero rows
	// without an error — see [buildStateSnapshot].
	scanCP, isCP := scanOp.(exec.NodeIDColumnProducer)
	if !isCP || bopts.forceColumnarChainDecline {
		undo.restore(schema, bopts)
		closeProbe(scanOp)
		return nil, false, nil
	}
	predFn := newRowPredicate(sel.PredicateExpr, schema, g, params, reg, bopts)
	cpred, _ := buildColumnarPredicate(sel.PredicateExpr, schema, g, params, reg, bopts)
	filter := exec.NewColumnarFilter(scanCP, predFn, cpred)
	claimFused(bopts, sel, filter, walker, params)
	projOp, err := buildIRProjection(proj.Items, profileIntermediate(bopts, filter), schema, g, params, reg, bopts, nil)
	if err != nil {
		return nil, false, err
	}
	return projOp, true, nil
}

// tryBuildColumnarExpandFilterChain recognises `Projection(scalar node props) →
// Selection(node.prop CMP const) → Expand → single-node scan` — a single-hop
// traversal with a post-traversal WHERE on a bound node — and builds the fully
// columnar chain scan → columnar [exec.Expand] → [exec.ColumnarFilter] →
// chunk-input [exec.ColumnarProject] (rmp #2106). The Expand ChunkProducer keeps the
// chunk chain unbroken across the traversal, so the filter reads the far node's raw
// NodeID from the Expand output's dstID column and evaluates the predicate WITHOUT
// boxing, and the projection reads its scalar properties column-major.
//
// It returns (op, true, nil) on a match, (nil, false, nil) to fall through to the
// byte-identical serial build, or (nil, false, err) on a build error. Like
// [tryBuildColumnarFilterChain] it pre-checks against a hypothetical schema BEFORE
// building, so a non-match never half-mutates the real schema; once committed, the
// chain is built through the SAME buildOperator/buildIRProjection the serial path
// uses, and the ColumnarFilter's predicate (and the projection's fillers) fall back
// to their boxed row forms for any cell the unboxed fast path cannot decide, so the
// result is byte-identical to the row path either way.
func tryBuildColumnarExpandFilterChain(
	proj *ir.Projection,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	bopts *buildOpts,
) (exec.Operator, bool, error) {
	if bopts == nil || len(schema) != 0 {
		// A non-empty schema means the scan would not bind at column 0, breaking the
		// chunk-column ⇔ row-column alignment the chain relies on; fall back.
		return nil, false, nil
	}
	lw, ok := walker.(*lpgNodeWalker)
	if !ok || lw.g == nil || lw.morsel != nil {
		return nil, false, nil
	}
	g := lw.g
	sel, isSel := proj.Child.(*ir.Selection)
	if !isSel || sel.PredicateExpr == nil {
		return nil, false, nil
	}
	// Peel any STACKED Selections between this one and the Expand, and treat them as
	// one fused conjunction (#2186). The IR translator emits a separate Selection per
	// pattern predicate, so `MATCH (a:P)-[:K]->(m:P) WHERE m.v > 10` arrives as
	// Projection → Selection(m.v>10) → Selection(m:P) → Expand → scan. Matching only
	// a single Selection made the far-endpoint label — a label every node already
	// carried — collapse the whole chunk chain to row mode, measured at 4.4x the time
	// and 1640x the allocations of the identical unlabelled query.
	//
	// Fusing is exactly equivalent here because, once the relationship index
	// access path (rmp #2166) is ruled out below, a Selection whose child is an
	// *ir.Expand has no rewrite available to it: every other Selection-level
	// rewrite in buildOperator (hash join, hash/range/key-set index seek,
	// min-label re-anchor) requires the child to be a scan or an *ir.Apply, so the
	// build would produce nothing but exec.NewFilter over the Expand — which is
	// precisely what the fused ColumnarFilter replaces. predsInner holds the peeled predicates in the order
	// the stacked Filters would evaluate them: innermost first.
	var predsInner []ast.Expression
	var base ir.LogicalPlan = sel
	for {
		cur, isSelection := base.(*ir.Selection)
		if !isSelection {
			break
		}
		// A predicate-less Selection is a pass-through the chain cannot represent, and
		// a seek-hinted one is meant to be DROPPED by buildOperator rather than
		// evaluated (#2183); decline both rather than change what they mean.
		if cur.PredicateExpr == nil || bopts.seekHint[cur] {
			return nil, false, nil
		}
		// The anchor swap re-roots the traversal on the cheaper endpoint, which reduces
		// CARDINALITY. Columnar execution only removes a constant factor, so it must
		// never pre-empt the swap (see [tryBuildAnchorSwap], which buildOperator would
		// reach first were this recogniser not sitting above it).
		if len(bopts.anchorSwap) > 0 {
			if site, isSite := matchAnchorSite(cur); isSite && bopts.anchorSwap[site.exp] != "" {
				return nil, false, nil
			}
		}
		predsInner = append(predsInner, cur.PredicateExpr)
		base = cur.Child
	}
	// Reverse into evaluation order (innermost Selection runs first).
	for i, j := 0, len(predsInner)-1; i < j; i, j = i+1, j-1 {
		predsInner[i], predsInner[j] = predsInner[j], predsInner[i]
	}
	exp, isExp := base.(*ir.Expand)
	if !isExp {
		return nil, false, nil
	}
	scanVar, isScan := columnarScanVar(exp.Child)
	if !isScan {
		return nil, false, nil
	}
	// A planner hint on the relationship or the leaf (rmp #2165) names an access
	// path only the Selection build serves (the relationship index paths, the
	// leaf's seeks); the columnar chain would bypass it.
	for _, v := range [...]string{exp.RelVar, exp.FromVar} {
		if h, _ := bopts.hints.leafHint(v); h != nil {
			return nil, false, nil
		}
	}
	// A relationship index access path (rmp #2166) outranks the chain, as an
	// index seek outranks the columnar node chain: it cuts cardinality where the
	// chain removes a constant factor. The Selection build serves it (rmp #3227).
	if relIndexPathApplies(sel, idxMgr, params, bopts) {
		return nil, false, nil
	}
	// Pre-check against a hypothetical post-Expand schema that binds ONLY the two
	// NODE variables — the scan source at column 0 and the far endpoint at column 3
	// (Expand emits scanVar || __dup || rel || to). Omitting the relationship
	// variable makes the pre-check reject a relationship-property predicate/projection
	// naturally (its receiver is absent from the map), so we only commit when every
	// referenced receiver is a bound node. The __dup/rel slots (1 and 2) are never
	// referenced by a node-scalar predicate or projection.
	tmpSchema := map[string]int{scanVar: 0}
	if exp.ToVar != "" {
		tmpSchema[exp.ToVar] = 3
	}
	for _, pe := range predsInner {
		if _, matched := buildColumnarExpandPredicate(pe, tmpSchema, g, params, reg, bopts); !matched {
			return nil, false, nil
		}
	}
	for i := range proj.Items {
		_, _, itemOK := columnarPropertyItem(proj.Items[i], tmpSchema, bopts)
		if !itemOK {
			return nil, false, nil
		}
	}
	// Committed: build scan → Expand through the normal builder (populating schema,
	// edgeVarMeta, path metadata identically to the serial path), then present the
	// Expand column-major. The Expand build over a single-node scan always yields a
	// *exec.Expand whose child is the scan (a NodeIDColumnProducer), so
	// NewColumnarExpand succeeds; a defensive fall-through keeps correctness if either
	// invariant does not hold — and it RESTORES the builder state the build already
	// mutated, because the caller re-builds this same subtree from scratch (see
	// [buildStateSnapshot]).
	undo := snapshotBuildState(schema, bopts)
	expandOp, err := buildOperator(base, walker, labelSrc, reg, params, schema, idxMgr, procReg, nil, bopts)
	if err != nil {
		return nil, false, err
	}
	// UNWRAP before the concrete-type assertion. Under PROFILE buildOperator returns
	// the Expand behind a profiling wrapper, and no wrapper is an *exec.Expand: the
	// assertion failed, this recogniser declined, and PROFILE rendered a row-mode
	// plan — a DIFFERENT plan from the one EXPLAIN shows and the one Run executes
	// (rmp #2665). [exec.Profiler.Wrap] preserves every interface an operator
	// exposes but cannot preserve its concrete type, so a recogniser that needs the
	// type asks for the operator itself and re-instruments what it substitutes.
	setDstAdmit, colExp, wrapped := columnarExpandOf(expandOp)
	if !wrapped || bopts.forceColumnarChainDecline {
		undo.restore(schema, bopts)
		closeProbe(expandOp)
		return nil, false, nil
	}
	rowPreds := make([]func(exec.Row) (expr.Value, error), len(predsInner))
	cpreds := make([]exec.ChunkPredicate, len(predsInner))
	for i, pe := range predsInner {
		rowPreds[i] = newRowPredicate(pe, schema, g, params, reg, bopts)
		cpreds[i], _ = buildColumnarExpandPredicate(pe, schema, g, params, reg, bopts)
	}
	// Re-instrument the columnar presentation. The wrapper [exec.UnwrapProfiled]
	// discarded above was measuring the row-mode Expand this chain does not run, so
	// without this the traversal node would render "(not measured)" under PROFILE.
	// profileIntermediateChunk hands back a ChunkProducer, so the substitution needs
	// no type assertion and grows no branch that cannot be exercised.
	claimFused(bopts, exp, colExp, walker, params)
	// Far-endpoint label push (rmp #3333): a lone bare label predicate on the
	// hop's own destination becomes the traversal's gate and no filter is built,
	// exactly as [tryBuildColumnarAggSource] does for a count (#2629).
	if bopts.expandLabelPushEnabled && len(predsInner) == 1 {
		if labels, pushable := expandDstLabels(predsInner[0], exp); pushable {
			if admit := makeExpandDstLabelAdmit(labels, g, labelSrc); admit != nil {
				setDstAdmit(admit)
				expandDstLabelPushCount.Add(1)
				projOp, perr := buildIRProjection(proj.Items, profileIntermediate(bopts, colExp), schema, g, params, reg, bopts, nil)
				if perr != nil {
					return nil, false, perr
				}
				return projOp, true, nil
			}
		}
	}
	filter := exec.NewColumnarFilter(profileIntermediateChunk(bopts, colExp),
		chainRowPredicates(rowPreds), makeColumnarConjunctionPredicate(cpreds))
	claimFused(bopts, sel, filter, walker, params)
	projOp, err := buildIRProjection(proj.Items, profileIntermediate(bopts, filter), schema, g, params, reg, bopts, nil)
	if err != nil {
		return nil, false, err
	}
	return projOp, true, nil
}

// tryBuildColumnarAggSource builds the columnar READ SOURCE for an
// [ir.EagerAggregation] whose child subtree is `Selection+ → single-node scan` or
// `Selection+ → Expand → single-node scan`, returning an [exec.ColumnarFilter] — a
// [exec.NodeIDColumnProducer] — in place of the row [exec.Filter] the ordinary
// [buildOperator] would build (#2655 F1). It returns (op, true, nil) on a match,
// (nil, false, nil) to fall through to the ordinary child build, or (nil, false, err)
// on a build error.
//
// WHY IT HAS TO EXIST AT ALL. [tryBuildColumnarAggInput] requires the aggregation's
// child to be a [exec.ChunkProducer]. The two recognisers that DO build an
// [exec.ColumnarFilter] — [tryBuildColumnarFilterChain] and
// [tryBuildColumnarExpandFilterChain] — dispatch only from `case *ir.Projection` and
// additionally require every projection item to be a scalar node property, which an
// AGGREGATING projection never is. So under an aggregate the child was always the row
// [exec.Filter], the columnar pre-projection always declined, and the whole aggregate
// fell back to the fully boxed row pipeline: the columnar chain was structurally
// unreachable from under an aggregate.
//
// MEASURED, 50 000 :Person, GOMAXPROCS=1, interleaved A/B of two binaries built from
// the same tree, medians of three rounds, against a 2.3% noise floor:
// `MATCH (n:Person) WHERE n.age > x RETURN count(n)` went 199.04 -> 74.16 ns/node
// (-62.7%). The same scan+filter SHIPPING 24 999 rows costs 110.20, so the
// aggregating form is now CHEAPER than the shipping form (0.67x) where before it was
// 1.83x DEARER — which is the ordering the shapes should have had all along. A
// four-arm decomposition on the same run shows the two halves are jointly necessary
// and separately worthless: this recogniser alone, with the pre-projection still
// consuming its child row-at-a-time, measured 193.79 ns/node — inside the noise of
// HEAD — because a ColumnarFilter pulled through Next IS the row Filter. The win
// arrives only once [tryBuildColumnarAggInput] also takes its chunk input.
//
// EVERY DECLINE OF THE TWO WORKING RECOGNISERS IS CARRIED OVER, because each of them
// yields to a plan that removes ROWS where columnar execution removes only a CONSTANT
// FACTOR from each row, and a cardinality reduction outranks a constant factor
// unconditionally: the index-seek probe (#2204), the min-cardinality label re-anchor
// (#2077), the set-at-a-time label intersection (#2133), the unclaimed seek hint
// (#2183) and the single-edge anchor swap (#2090). The seek-hint and anchor-swap
// declines are applied on BOTH arms here, where [tryBuildColumnarFilterChain] applies
// them on neither; declining more can only cost this path a shape, never a result.
//
// Like both of them it pre-checks against a hypothetical schema BEFORE building, so a
// non-match never half-mutates the real schema, and it restores the builder state on
// every post-build fall-through ([snapshotBuildState]). Once committed, the leaf is
// built through the SAME [buildOperator] the serial path uses and the filter's boxed
// row predicate is the SAME [newRowPredicate] closure the [exec.Filter] would have
// carried, so a row the unboxed fast path cannot decide is decided byte-identically.
//
// It is safe to fire even when [tryBuildColumnarAggInput] later declines the chunk
// pre-projection: [exec.ColumnarFilter] embeds its [exec.Filter] BY VALUE, so driven
// row-at-a-time it IS that Filter, at the same one allocation.
//
// # It may return NO filter at all (rmp #2629)
//
// When the only predicate is a bare label test on the expansion's own destination
// variable, the test is pushed into the traversal ([exec.Expand.WithDstAdmit]) and
// the source returned is the columnar expansion itself. A slot whose destination
// lacks the label then never becomes a row, and the rows that do survive are never
// compacted out of the expansion's chunk into a filter's chunk for a count that
// reads no column. See expand_dst_label_plan.go for the equivalence argument and
// for why the push is confined to a single predicate.
func tryBuildColumnarAggSource(
	plan ir.LogicalPlan,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	bopts *buildOpts,
) (exec.Operator, bool, error) {
	if bopts == nil || len(schema) != 0 {
		// A non-empty schema means the scan would not bind at column 0, breaking the
		// chunk-column ⇔ row-column alignment the chain relies on; fall back.
		return nil, false, nil
	}
	lw, ok := walker.(*lpgNodeWalker)
	if !ok || lw.g == nil || lw.morsel != nil {
		return nil, false, nil
	}
	g := lw.g
	if _, isSel := plan.(*ir.Selection); !isSel {
		return nil, false, nil
	}
	// Peel the Selection stack and treat it as one fused conjunction, exactly as
	// [tryBuildColumnarExpandFilterChain] does: the IR translator emits a separate
	// Selection per pattern predicate. innermost is the one whose child is the leaf —
	// the ONLY one buildOperator's Selection-level rewrites can fire on, since every
	// one of them requires the child to be a scan or an *ir.Apply — so it is the one
	// the access-path declines below are evaluated against.
	var predsInner []ast.Expression
	var innermost *ir.Selection
	base := plan
	for {
		cur, isSelection := base.(*ir.Selection)
		if !isSelection {
			break
		}
		// A predicate-less Selection is a pass-through the chain cannot represent, and
		// a seek-hinted one is meant to be DROPPED by buildOperator rather than
		// evaluated (#2183); decline both rather than change what they mean.
		if cur.PredicateExpr == nil || bopts.seekHint[cur] {
			return nil, false, nil
		}
		// The anchor swap re-roots the traversal on the cheaper endpoint, which reduces
		// CARDINALITY (#2090). Columnar execution only removes a constant factor, so it
		// must never pre-empt the swap.
		if len(bopts.anchorSwap) > 0 {
			if site, isSite := matchAnchorSite(cur); isSite && bopts.anchorSwap[site.exp] != "" {
				return nil, false, nil
			}
		}
		predsInner = append(predsInner, cur.PredicateExpr)
		innermost = cur
		base = cur.Child
	}
	// Reverse into evaluation order (innermost Selection runs first).
	for i, j := 0, len(predsInner)-1; i < j; i, j = i+1, j-1 {
		predsInner[i], predsInner[j] = predsInner[j], predsInner[i]
	}

	// Arm selection: the leaf is either the scan itself or an Expand over one.
	var expandArm *ir.Expand
	scanVar, isScan := columnarScanVar(base)
	if !isScan {
		exp, isExp := base.(*ir.Expand)
		if !isExp {
			return nil, false, nil
		}
		if scanVar, isScan = columnarScanVar(exp.Child); !isScan {
			return nil, false, nil
		}
		expandArm = exp
		// The relationship index access path (rmp #2166) outranks the columnar
		// arm; the Selection build serves it (rmp #3227).
		if top, ok := plan.(*ir.Selection); ok && relIndexPathApplies(top, idxMgr, params, bopts) {
			return nil, false, nil
		}
	}

	// Pre-check against a hypothetical schema so a non-match never mutates the real
	// one. The scan binds at column 0; the Expand additionally emits its far endpoint
	// at column 3 (scanVar || __dup, rel, to), and omitting the relationship slot makes
	// a relationship-property predicate reject naturally.
	tmpSchema := map[string]int{scanVar: 0}
	matchPred := buildColumnarPredicate
	if expandArm != nil {
		if expandArm.ToVar != "" {
			tmpSchema[expandArm.ToVar] = 3
		}
		matchPred = buildColumnarExpandPredicate
	} else {
		// SCAN ARM ONLY — the access-path declines. An index seek is sublinear in the
		// label population where the columnar chain is linear in it (#2204); the
		// min-label re-anchor (#2077) and the label intersection (#2133) each reduce the
		// rows SCANNED. All three are evaluated read-only against the innermost
		// Selection, the one buildOperator would rewrite.
		if indexSeekWouldFire(innermost, walker, labelSrc, params, schema, idxMgr, bopts) {
			return nil, false, nil
		}
		if bopts.minLabelScanEnabled {
			if _, _, _, wouldReanchor := pickMinLabel(innermost, labelSrc); wouldReanchor {
				return nil, false, nil
			}
		}
		if bopts.bitmapIntersectEnabled {
			if counter, canCount := labelSrc.(labelCardinalitySource); canCount {
				if _, _, wouldIntersect := pickLabelIntersection(innermost, labelSrc, counter); wouldIntersect {
					return nil, false, nil
				}
			}
		}
	}
	for _, pe := range predsInner {
		if _, matched := matchPred(pe, tmpSchema, g, params, reg, bopts); !matched {
			return nil, false, nil
		}
	}

	// Committed: build the leaf through the normal builder, populating schema and the
	// edge/path metadata identically to the serial path.
	undo := snapshotBuildState(schema, bopts)
	leafOp, err := buildOperator(base, walker, labelSrc, reg, params, schema, idxMgr, procReg, nil, bopts)
	if err != nil {
		return nil, false, err
	}
	var source exec.ChunkProducer
	if expandArm != nil {
		// UNWRAP before the concrete-type assertion: under PROFILE buildOperator returns
		// the Expand behind a wrapper, and no wrapper is an *exec.Expand (rmp #2665).
		setDstAdmit, colExp, wrapped := columnarExpandOf(leafOp)
		if !wrapped || bopts.forceColumnarChainDecline {
			undo.restore(schema, bopts)
			closeProbe(leafOp)
			return nil, false, nil
		}
		// Far-endpoint label push (#2629): a LONE bare label predicate on this hop's
		// own destination variable is enforced INSIDE the traversal instead of by a
		// filter above it, so a slot whose destination lacks the label never becomes
		// a row and the surviving rows are never compacted from one chunk into
		// another for a count that reads no column. Answer-identical by construction
		// — the gate calls the same [lpg.ReadView.HasNodeLabelByID] both forms of
		// this predicate resolve to — and confined to a single predicate so that
		// applying it earlier cannot change which predicates a row reaches. See
		// expand_dst_label_plan.go.
		if bopts.expandLabelPushEnabled && len(predsInner) == 1 {
			if labels, pushable := expandDstLabels(predsInner[0], expandArm); pushable {
				if admit := makeExpandDstLabelAdmit(labels, g, labelSrc); admit != nil {
					setDstAdmit(admit)
					expandDstLabelPushCount.Add(1)
					// The expansion now applies the Selection's whole predicate, so it
					// emits that Selection's rows and is claimed by it (rmp #2774).
					claimFused(bopts, plan, colExp, walker, params)
					// Nothing is left to filter: the expansion IS the source. It is
					// returned as the subtree's operator (a [exec.ChunkOperator]), so
					// the aggregate above still drains it column-major.
					return profileIntermediate(bopts, colExp), true, nil
				}
			}
		}
		claimFused(bopts, expandArm, colExp, walker, params)
		// Re-instrument the columnar presentation: the wrapper discarded above was
		// measuring the row-mode Expand this chain does not run.
		source = profileIntermediateChunk(bopts, colExp)
	} else {
		// A CAPABILITY assertion, so it survives the PROFILE wrapper by construction
		// ([exec.Profiler.Wrap] re-implements NodeIDColumnProducer).
		scanCP, isCP := leafOp.(exec.NodeIDColumnProducer)
		if !isCP || bopts.forceColumnarChainDecline {
			undo.restore(schema, bopts)
			closeProbe(leafOp)
			return nil, false, nil
		}
		source = scanCP
	}

	rowPreds := make([]func(exec.Row) (expr.Value, error), len(predsInner))
	cpreds := make([]exec.ChunkPredicate, len(predsInner))
	for i, pe := range predsInner {
		rowPreds[i] = newRowPredicate(pe, schema, g, params, reg, bopts)
		cpreds[i], _ = matchPred(pe, schema, g, params, reg, bopts)
	}
	var cpred exec.ChunkPredicate
	if len(cpreds) == 1 {
		cpred = cpreds[0]
	} else {
		cpred = makeColumnarConjunctionPredicate(cpreds)
	}
	filter := exec.NewColumnarFilter(source, chainRowPredicates(rowPreds), cpred)
	// The OUTERMOST fused Selection's output is this filter's output (rmp #2788).
	claimFused(bopts, plan, filter, walker, params)
	// The filter is an INTERMEDIATE: buildOperator's single wrap point returns the
	// aggregation above it, never this, so it instruments itself or renders as
	// "(not measured)" under PROFILE. Wrap preserves NodeIDColumnProducer, which
	// [tryBuildColumnarAggInput] asserts against.
	return profileIntermediate(bopts, filter), true, nil
}

// projItems are the already-built row-at-a-time items; each item's Eval is reused
// as the columnar filler's byte-identical fallback. inputSchema is the pre-loop
// input-column layout the fillers resolve receiver variables against.
func tryBuildColumnarProjection(
	items []ir.ProjectionItem,
	projItems []exec.ProjectionItem,
	child exec.Operator,
	inputSchema map[string]int,
	g *lpg.ReadView[string, float64],
	bopts *buildOpts,
) (exec.Operator, bool, error) {
	if g == nil || bopts == nil || len(items) == 0 {
		return nil, false, nil
	}
	set := make(scalarPropFills, len(items))
	for i := range items {
		nodeCol, propName, ok := columnarPropertyItem(items[i], inputSchema, bopts)
		if !ok {
			return nil, false, nil
		}
		set[i] = scalarPropFillItem{g: g, fallback: projItems[i].Eval, propName: propName, nodeCol: nodeCol}
	}
	cp, err := exec.NewColumnarProject(child, projItems, set.rowFillers())
	if err != nil {
		return nil, false, err
	}
	// Chunk-input fast path (#1704 P3, generalised to arbitrary receiver columns for
	// #2106): when the child produces its output column-major with node variables as
	// raw int64 NodeID columns (a scan, a [exec.ColumnarFilter] passthrough, or a
	// columnar [exec.Expand]), consume it column-major. Each receiver's CHUNK column
	// equals its ROW-SCHEMA column, because every [exec.NodeIDColumnProducer]'s chunk
	// layout mirrors the schema — a single-node scan binds one node at column 0; a
	// columnar Expand emits (passthrough || srcID, edgeID, dstID), the same layout the
	// row schema records — so a receiver at schema column c is at chunk column c. This
	// unboxes the upstream NodeID the row-input path (P2) would re-box when it pulls
	// the child row-at-a-time. Any non-[exec.NodeIDColumnProducer] child keeps the
	// row-input path — byte-identical. See [exec.ColumnarProject].
	if _, isChunk := child.(exec.NodeIDColumnProducer); isChunk {
		if werr := cp.WithChunkInput(set.chunkFillers()); werr != nil {
			// Preconditions are already checked above; on the (unreachable) error
			// keep the byte-identical row-input path rather than failing the query.
			//nolint:nilerr // WithChunkInput validates both preconditions (exec/columnar_project.go:170,173) before it mutates anything (exec/columnar_project.go:175-176), so on error cp is still the unmodified row-input operator and the query result is byte-identical
			return cp, true, nil
		}
	}
	return cp, true, nil
}

// tryBuildColumnarScalarPassthrough builds a [exec.ColumnarProject] for a
// projection all of whose items are a plain variable naming an already-materialised
// SCALAR column of a columnar child (#2045). It returns (op, true, nil) when the
// shape qualifies, (nil, false, nil) to fall back to the row-at-a-time
// [exec.Project], or (nil, false, err) on a build error.
//
// The child MUST be a [exec.ChunkProducer] (so its columns can be read
// column-major) and EVERY item MUST be a bare [ast.Variable] naming a scalar
// column — one tracked in bopts as an aggregate output, a computed projection
// alias, or a computed grouping key (see [isScalarColumn]). That membership is the
// soundness gate: it guarantees the child's chunk cell is a value materialised at
// query time, never a bare node/relationship id whose late resolution would need a
// sink-time graph read (the rmp #1704 P4/P5 isolation blocker). Each chunk filler
// copies the source cell unboxed via [exec.Chunk.CopyCellTo]; the row-at-a-time
// fallback reuses the item's own eval, so the two paths are byte-identical.
func tryBuildColumnarScalarPassthrough(
	items []ir.ProjectionItem,
	projItems []exec.ProjectionItem,
	child exec.Operator,
	inputSchema map[string]int,
	bopts *buildOpts,
) (exec.Operator, bool, error) {
	if bopts == nil || len(items) == 0 {
		return nil, false, nil
	}
	if _, isChunk := child.(exec.ChunkProducer); !isChunk {
		return nil, false, nil
	}
	srcCols := make([]int, len(items))
	fillers := make([]exec.ColumnFiller, len(items))
	for i := range items {
		srcCol, ok := scalarPassthroughItem(items[i], inputSchema, bopts)
		if !ok {
			return nil, false, nil
		}
		srcCols[i] = srcCol
		fillers[i] = evalPutColumnFiller(projItems[i].Eval)
	}
	cp, err := exec.NewColumnarProject(child, projItems, fillers)
	if err != nil {
		return nil, false, err
	}
	chunkFillers := make([]exec.ChunkColumnFiller, len(items))
	for i := range items {
		chunkFillers[i] = buildScalarPassthroughChunkFiller(srcCols[i])
	}
	if werr := cp.WithScalarChunkInput(chunkFillers); werr != nil {
		// Preconditions are already checked above; on the (unreachable) error keep
		// the byte-identical row-input path rather than failing the query.
		//nolint:nilerr // WithChunkInput validates both preconditions (exec/columnar_project.go:170,173) before it mutates anything (exec/columnar_project.go:175-176), so on error cp is still the unmodified row-input operator and the query result is byte-identical
		return cp, true, nil
	}
	return cp, true, nil
}

// tryBuildColumnarAggInput builds a [exec.ColumnarProject] pre-projection for an
// [ir.EagerAggregation] so its grouping keys can be hashed UNBOXED (#2049) and its
// scalar-property arguments accumulated UNBOXED (#2104 / #2185). It returns
// (op, true, nil) when the aggregation shape qualifies, (nil, false, nil) to keep the
// row-at-a-time pre-projection, or (nil, false, err) on a build error.
//
// It qualifies only when:
//   - there is at least one pre-projection item — a grouping key or an aggregate
//     argument. A group-key-free (global) aggregate qualifies on its arguments alone:
//     it forms exactly one group, which [exec.EagerAggregation.WithChunkInput] handles
//     because a zero-column key hashes to the same constant and compares equal for
//     every row, and whose empty-input neutral row the chunk consume synthesises
//     itself (#2185);
//   - the child is a [exec.ChunkProducer] so [exec.EagerAggregation] can consume the
//     pre-projection column-major (its unboxed key hash #2049 and unboxed argument
//     accumulation #2104). A [exec.NodeIDColumnProducer] child (a scan / columnar
//     filter) additionally lets a scalar-PROPERTY grouping key OR aggregate argument
//     read the property UNBOXED by NodeID; any other scalar-column ChunkProducer child
//     (e.g. a [exec.ColumnarProject]) supports only bare-variable keys/args naming an
//     already-materialised scalar column (the #1704 P4/P5 isolation contract forbids
//     a deferred by-id graph read at the sink);
//   - every grouping key is eligible for the child kind (see [aggNodePropertyItem]/
//     [aggKeyBareVar] for a NodeID child, [aggKeyScalarBareVar] otherwise); and
//   - every aggregate argument is budget-safe — count(*), a bare variable, or a
//     property access — so no pre-projection item can construct a large value
//     (range()/comprehension), which is what lets this path skip the row-at-a-time
//     per-row byte guard exactly as [tryBuildColumnarProjection] does for the
//     property-access-only RETURN projection; over a non-NodeID child the argument
//     must additionally be a scalar-column passthrough or count(*) ([aggArgScalarSafe]).
//
// The fillers reuse each item's own row-at-a-time [exec.ProjectionItem.Eval] as a
// byte-identical fallback, so the columnar and row pre-projections produce identical
// values; [exec.EagerAggregation] then groups and accumulates them identically (its
// unboxed key hash/equivalence delegate to the same [expr.EquivalentHash]/
// [expr.Equivalent] the boxed path uses, and each aggregate kernel mirrors its
// [funcs.Aggregator]). The group-key byte budget (#1841) and maxGroups cap are
// enforced unchanged inside [exec.EagerAggregation].
func tryBuildColumnarAggInput(
	p *ir.EagerAggregation,
	items []exec.ProjectionItem,
	child exec.Operator,
	schemaSnap map[string]int,
	g *lpg.ReadView[string, float64],
	bopts *buildOpts,
) (*exec.ColumnarProject, bool, error) {
	if g == nil || bopts == nil {
		return nil, false, nil
	}
	if len(items) == 0 || len(items) != len(p.GroupBy)+len(p.Aggregates) {
		return nil, false, nil
	}
	// The child must be a ChunkProducer so the pre-projection can be consumed
	// column-major; a NodeIDColumnProducer additionally unlocks unboxed property keys.
	if _, isChunk := child.(exec.ChunkProducer); !isChunk {
		return nil, false, nil
	}
	_, isNodeIDProducer := child.(exec.NodeIDColumnProducer)

	fillers := make([]exec.ColumnFiller, len(items))
	// chunkFillers is the parallel CHUNK-INPUT extractor set (#2655 F2): with one for
	// EVERY item the pre-projection pulls its child column-major and never boxes the
	// child's row at all, exactly as the shipping projection has done since #1704 P3.
	// chunkOK goes false the moment one item has no unboxed extractor, and the whole
	// pre-projection then keeps the byte-identical row-input path — an all-or-nothing
	// gate, because [exec.ColumnarProject.WithChunkInput] takes one filler per item.
	chunkFillers := make([]exec.ChunkColumnFiller, len(items))
	chunkOK := isNodeIDProducer

	// Grouping-key items occupy positions 0..len(GroupBy)-1.
	for i := range p.GroupBy {
		var keyExpr ast.Expression
		if i < len(p.GroupByExprs) {
			keyExpr = p.GroupByExprs[i]
		}
		if isNodeIDProducer {
			if nodeCol, propName, ok := aggNodePropertyItem(keyExpr, schemaSnap, bopts); ok {
				fillers[i] = buildScalarPropertyFiller(nodeCol, propName, g, items[i].Eval)
				chunkFillers[i] = buildScalarPropertyChunkFiller(nodeCol, propName, g, items[i].Eval)
				continue
			}
			if aggKeyBareVar(keyExpr, schemaSnap) {
				fillers[i] = evalPutColumnFiller(items[i].Eval)
				// A bare variable grouping key BOXES: the key value is retained and
				// emitted as an output column, so it must be exactly what the row eval
				// produces (a NodeValue for a node variable), never the raw id. There is
				// no unboxed extractor for that, so the whole pre-projection stays on the
				// row-input path.
				chunkOK = false
				continue
			}
			return nil, false, nil // non-eligible grouping-key shape → row path
		}
		// Non-NodeID scalar-column ChunkProducer: only a bare variable naming a known
		// scalar column qualifies (no property read available without a NodeID).
		if aggKeyScalarBareVar(keyExpr, schemaSnap, bopts) {
			fillers[i] = evalPutColumnFiller(items[i].Eval)
			continue
		}
		return nil, false, nil
	}

	// Aggregate-argument items occupy positions len(GroupBy)..end.
	for j := range p.Aggregates {
		if !aggArgBudgetSafe(&p.Aggregates[j]) {
			return nil, false, nil
		}
		if !isNodeIDProducer && !aggArgScalarSafe(&p.Aggregates[j], schemaSnap, bopts) {
			return nil, false, nil // property arg needs a NodeID child → row path
		}
		pos := len(p.GroupBy) + j
		if p.Aggregates[j].Argument == "" {
			// count(*): the row eval is the constant non-null sentinel
			// expr.BoolValue(true) (see aggArgItem), which [exec.Chunk.PutValue] routes
			// to PutBool. The chunk filler writes that same bool directly, reading
			// nothing at all — and countStarKernel ignores the column's VALUES
			// entirely, consulting only the row count.
			fillers[pos] = evalPutColumnFiller(items[pos].Eval)
			chunkFillers[pos] = constTrueChunkFiller()
			continue
		}
		// A `node.prop` argument over a NodeID-emitting child reads the property
		// straight off the raw NodeID and lands it UNBOXED in the chunk's typed
		// column — the same filler, and the same byte-identical row-eval fallback,
		// the grouping key above already uses (#2185). Every other admitted argument
		// shape (count(*)'s sentinel, a bare variable) keeps the boxed row evaluator.
		if isNodeIDProducer {
			if nodeCol, propName, ok := aggNodePropertyItem(p.Aggregates[j].ArgumentExpr, schemaSnap, bopts); ok {
				fillers[pos] = buildScalarPropertyFiller(nodeCol, propName, g, items[pos].Eval)
				chunkFillers[pos] = buildScalarPropertyChunkFiller(nodeCol, propName, g, items[pos].Eval)
				continue
			}
			if nodeCol, ok := aggCountBareNodeVar(&p.Aggregates[j], schemaSnap, bopts); ok {
				fillers[pos] = evalPutColumnFiller(items[pos].Eval)
				chunkFillers[pos] = buildNodeIDPresenceChunkFiller(nodeCol, items[pos].Eval)
				continue
			}
		}
		fillers[pos] = evalPutColumnFiller(items[pos].Eval)
		chunkOK = false
	}

	cp, err := exec.NewColumnarProject(child, items, fillers)
	if err != nil {
		return nil, false, err
	}
	// Chunk-input fast path (#2655 F2). Every receiver's CHUNK column equals its
	// ROW-SCHEMA column, because an [exec.NodeIDColumnProducer]'s chunk layout mirrors
	// the schema — the same identity [tryBuildColumnarProjection] relies on for the
	// shipping path — so a receiver at schema column c is read at chunk column c.
	//
	// MEASURED in isolation on the shape that already reached here before #2655 — a
	// BARE scan, `MATCH (n:Person) RETURN count(n.age)`, 50 000 nodes, GOMAXPROCS=1:
	// 77.63 ns/node at HEAD, 80.44 with the pre-projection's new byte guard and this
	// path disabled, 77.68 with both. So on that shape this buys 3.5%, which is what
	// the guard costs, and the net is nil. Its value is the OTHER shape: under
	// [tryBuildColumnarAggSource] the same wiring is what turns a 199 ns/node
	// aggregate into a 74 ns/node one, because there the child it consumes is a
	// ColumnarFilter whose row-at-a-time path is the boxed Filter.
	if chunkOK {
		if werr := cp.WithChunkInput(chunkFillers); werr != nil {
			// Preconditions are already checked above; on the (unreachable) error keep
			// the byte-identical row-input path rather than failing the query.
			//nolint:nilerr // WithScalarChunkInput validates both preconditions (exec/columnar_project.go:196,199) before it mutates anything (exec/columnar_project.go:201-202), so on error cp is still the unmodified row-input operator and the query result is byte-identical
			return cp, true, nil
		}
	}
	return cp, true, nil
}

// aggCountBareNodeVar reports whether an aggregate is `count(<bare node variable>)`,
// non-DISTINCT, over a child that emits that variable as a raw NodeID column,
// returning the variable's column.
//
// The gate on Function == "count" && !Distinct is a CORRECTNESS gate, not a
// selectivity one. [countKernel] consults only the validity bitmap, so a raw NodeID
// column answers count exactly. Every other kernel reads the VALUES: a raw NodeID
// column reaching [minMaxKernel] would order NODE IDS and return the wrong node, and
// reaching [sumKernel] would add them up. DISTINCT is excluded for the same reason
// the row path excludes it in [aggArgItem] — it dedups on the argument's VALUE.
func aggCountBareNodeVar(aggExpr *ir.AggregateExpr, schemaSnap map[string]int, bopts *buildOpts) (int, bool) {
	if aggExpr.Function != "count" || aggExpr.Distinct {
		return 0, false
	}
	v, isVar := aggExpr.ArgumentExpr.(*ast.Variable)
	if !isVar {
		return 0, false
	}
	col, inSchema := schemaSnap[v.Name]
	if !inSchema || isNonNodeVar(v.Name, bopts) {
		return 0, false
	}
	return col, true
}

// constTrueChunkFiller returns the columnar-input [exec.ChunkColumnFiller] for the
// count(*) sentinel column: it appends the constant expr.BoolValue(true) that
// [aggArgItem]'s row eval produces, without reading the source row at all.
func constTrueChunkFiller() exec.ChunkColumnFiller {
	return func(_ *exec.Chunk, _ int, dst *exec.Chunk, dstCol int) error {
		dst.PutBool(dstCol, true)
		return nil
	}
}

// buildNodeIDPresenceChunkFiller returns the columnar-input [exec.ChunkColumnFiller]
// for a `count(<bare node variable>)` argument whose receiver occupies CHUNK column
// nodeChunkCol: it copies the raw int64 NodeID across, preserving the source cell's
// NULL-ness, which is the only property [countKernel] reads. Its caller MUST have
// established the count gate — see [aggCountBareNodeVar].
//
// For a source cell that is not an int64 column it boxes the source row and defers to
// the item's row-at-a-time eval, matching [buildScalarPropertyChunkFiller]'s fallback.
func buildNodeIDPresenceChunkFiller(nodeChunkCol int, fallback func(exec.Row) (expr.Value, error)) exec.ChunkColumnFiller {
	var boxScratch exec.Row // reused across calls for the rare fallback path
	return func(src *exec.Chunk, srcRow int, dst *exec.Chunk, dstCol int) error {
		if src.IsInt64Column(nodeChunkCol) {
			if id64, valid := src.Int64(nodeChunkCol, srcRow); valid {
				dst.PutInt64(dstCol, id64)
			} else {
				dst.PutNull(dstCol)
			}
			return nil
		}
		boxScratch = src.BoxRow(srcRow, boxScratch)
		v, err := fallback(boxScratch)
		if err != nil {
			return err
		}
		dst.PutValue(dstCol, v)
		return nil
	}
}

// aggKeyScalarBareVar reports whether a grouping-key expression is a bare variable
// naming a known SCALAR column (an aggregate output, a computed projection alias, or a
// computed grouping key — see [isScalarColumn]). It is the non-NodeID counterpart of
// [aggKeyBareVar]: over a scalar-column [exec.ChunkProducer] child (e.g. a
// [exec.ColumnarProject]) the key must be an already-materialised scalar, never a bare
// node/relationship id whose resolution would need a sink-time graph read (the
// #1704 P4/P5 isolation contract).
func aggKeyScalarBareVar(keyExpr ast.Expression, schemaSnap map[string]int, bopts *buildOpts) bool {
	v, isVar := keyExpr.(*ast.Variable)
	if !isVar {
		return false
	}
	if _, inSchema := schemaSnap[v.Name]; !inSchema {
		return false
	}
	return isScalarColumn(v.Name, bopts)
}

// aggArgScalarSafe reports whether an aggregate argument is safe to pre-project over a
// non-NodeID scalar-column [exec.ChunkProducer] child: count(*) (no argument) or a bare
// variable naming a known scalar column. A property-access argument declines because
// reading the property needs a NodeID the child does not emit.
func aggArgScalarSafe(aggExpr *ir.AggregateExpr, schemaSnap map[string]int, bopts *buildOpts) bool {
	if aggExpr.Argument == "" { // count(*)
		return true
	}
	v, isVar := aggExpr.ArgumentExpr.(*ast.Variable)
	if !isVar {
		return false
	}
	if _, inSchema := schemaSnap[v.Name]; !inSchema {
		return false
	}
	return isScalarColumn(v.Name, bopts)
}

// aggNodePropertyItem reports whether an aggregation pre-projection expression — a
// grouping key or an aggregate argument — is a scalar-property access `var.key` on a
// bound NODE variable present in schemaSnap, returning the receiver's column and the
// property key. It mirrors [columnarPropertyItem]'s node guard so the property filler
// only fires for a genuine node whose property can be read directly by NodeID.
func aggNodePropertyItem(keyExpr ast.Expression, schemaSnap map[string]int, bopts *buildOpts) (nodeCol int, propName string, ok bool) {
	prop, isProp := keyExpr.(*ast.Property)
	if !isProp || prop.Key == "" {
		return 0, "", false
	}
	recv, isVar := prop.Receiver.(*ast.Variable)
	if !isVar {
		return 0, "", false
	}
	col, inSchema := schemaSnap[recv.Name]
	if !inSchema || isNonNodeVar(recv.Name, bopts) {
		return 0, "", false
	}
	return col, prop.Key, true
}

// aggKeyBareVar reports whether a grouping-key expression is a bare variable naming a
// column present in schemaSnap. Its filler reuses the item's row eval (byte-identical);
// [exec.EagerAggregation] reads the resulting column unboxed when it is a scalar
// backing and via box-at-sink otherwise.
func aggKeyBareVar(keyExpr ast.Expression, schemaSnap map[string]int) bool {
	v, isVar := keyExpr.(*ast.Variable)
	if !isVar {
		return false
	}
	_, inSchema := schemaSnap[v.Name]
	return inSchema
}

// aggArgBudgetSafe reports whether an aggregate's argument cannot construct a large
// value in the pre-projection — count(*) (no argument), a bare variable, or a
// property access. This is the gate that lets the columnar aggregation pre-projection
// skip the row-at-a-time per-row byte guard, exactly as the property-access-only
// columnar RETURN projection does (#1852 guards range()/comprehension blow-up, which
// none of these shapes take). A more complex argument keeps the row pre-projection.
func aggArgBudgetSafe(aggExpr *ir.AggregateExpr) bool {
	if aggExpr.Argument == "" { // count(*)
		return true
	}
	switch arg := aggExpr.ArgumentExpr.(type) {
	case *ast.Variable:
		return true
	case *ast.Property:
		_, recvIsVar := arg.Receiver.(*ast.Variable)
		return recvIsVar && arg.Key != ""
	default:
		return false
	}
}

// scalarPassthroughItem reports whether item is a bare variable naming a scalar
// column present in inputSchema, returning that column's index. It is the gate for
// the columnar scalar-column passthrough (#2045): the variable must be a KNOWN
// scalar column ([isScalarColumn]) so the child chunk cell is guaranteed to be an
// already-materialised value, and neither the alias nor the expression string may
// shadow a different input column (mirroring [columnarPropertyItem]'s guards).
func scalarPassthroughItem(item ir.ProjectionItem, inputSchema map[string]int, bopts *buildOpts) (srcCol int, ok bool) {
	v, isVar := item.Expr.(*ast.Variable)
	if !isVar {
		return 0, false
	}
	col, inSchema := inputSchema[v.Name]
	if !inSchema {
		return 0, false
	}
	if !isScalarColumn(v.Name, bopts) {
		return 0, false
	}
	// The alias may name the same variable (an identity `RETURN v`), but must not
	// shadow a DIFFERENT input column — that would be a colliding-alias fast path
	// the row build resolves differently.
	if idx, aliasShadows := inputSchema[item.Name]; aliasShadows && idx != col {
		return 0, false
	}
	if idx, exprShadows := inputSchema[item.Expression]; exprShadows && item.Expression != "" && idx != col {
		return 0, false
	}
	return col, true
}

// isScalarColumn reports whether the variable named name is a known SCALAR column
// — an aggregate output, a computed projection alias, or a computed grouping key.
// Membership guarantees the value carried in that column was materialised at query
// time (never a bare node/relationship id), which is what makes copying it from a
// columnar child's chunk sound (#2045).
func isScalarColumn(name string, bopts *buildOpts) bool {
	if bopts == nil {
		return false
	}
	if _, ok := bopts.scalarCols[name]; ok {
		return true
	}
	if _, ok := bopts.projAliasScalarCols[name]; ok {
		return true
	}
	if _, ok := bopts.aggKeyScalarCols[name]; ok {
		return true
	}
	return false
}

// evalPutColumnFiller adapts a row-at-a-time projection eval into the row-input
// [exec.ColumnFiller] fallback for the scalar-column passthrough (#2045): it
// evaluates the item against the boxed input row and appends the result via
// [exec.Chunk.PutValue], so a ColumnarProject driven through Next (a non-columnar
// parent) stays byte-identical to the row-at-a-time path.
func evalPutColumnFiller(eval func(exec.Row) (expr.Value, error)) exec.ColumnFiller {
	return func(row exec.Row, dst *exec.Chunk, col int) error {
		v, err := eval(row)
		if err != nil {
			return err
		}
		dst.PutValue(col, v)
		return nil
	}
}

// buildScalarPassthroughChunkFiller returns the columnar-input
// [exec.ChunkColumnFiller] for a scalar-column passthrough: it copies the source
// batch's cell at column srcCol UNBOXED into the output column via
// [exec.Chunk.CopyCellTo], performing no graph access (#2045). The value copied was
// materialised at query time by the columnar child, so the sink value is
// byte-identical to what the row-at-a-time path would carry.
func buildScalarPassthroughChunkFiller(srcCol int) exec.ChunkColumnFiller {
	return func(src *exec.Chunk, srcRow int, dst *exec.Chunk, dstCol int) error {
		src.CopyCellTo(srcCol, srcRow, dst, dstCol)
		return nil
	}
}

// buildScalarPropertyChunkFiller returns the columnar-input [exec.ChunkColumnFiller]
// for a scalar-property projection `var.propName` whose receiver node occupies
// CHUNK column nodeChunkCol of the source batch (#1704 P3). For a row whose source
// cell is a resolvable int64 NodeID it reads the raw property and routes it exactly
// as [fillScalarProperty] does — plain scalar unboxed, everything else through the
// canonical converter — so the sink value is byte-identical to the row path. For a
// source cell that is not a resolvable int64 NodeID (a non-int64 column, an
// out-of-graph id) it boxes the whole source row and defers to the item's
// row-at-a-time eval, matching [buildScalarPropertyFiller]'s fallback exactly.
func buildScalarPropertyChunkFiller(nodeChunkCol int, propName string, g *lpg.ReadView[string, float64], fallback func(exec.Row) (expr.Value, error)) exec.ChunkColumnFiller {
	var boxScratch exec.Row // reused across calls for the rare fallback path
	ps := pagedOf(g)
	return func(src *exec.Chunk, srcRow int, dst *exec.Chunk, dstCol int) error {
		if src.IsInt64Column(nodeChunkCol) {
			if id64, valid := src.Int64(nodeChunkCol, srcRow); valid {
				id := graph.NodeID(id64)
				// One property-cursor read (task 3452).
				if handled, err := pagedFillScalarProperty(ps, dst, dstCol, id, propName); err != nil || handled {
					return err
				}
			}
		}
		// Not a resolvable bare NodeID: box the source row and use the row-at-a-time
		// eval (byte-identical to the row-input path's fallback).
		boxScratch = src.BoxRow(srcRow, boxScratch)
		v, err := fallback(boxScratch)
		if err != nil {
			return err
		}
		dst.PutValue(dstCol, v)
		return nil
	}
}

// scalarPropFillItem is one item of a [scalarPropFills]: the inputs one
// [buildScalarPropertyFiller] closure used to capture.
type scalarPropFillItem struct {
	g        *lpg.ReadView[string, float64]
	fallback func(exec.Row) (expr.Value, error)
	propName string
	nodeCol  int
}

// scalarPropFills is the columnar fillers of one [tryBuildColumnarProjection] as
// ONE slice of item inputs served by one bound method (rmp #3345).
//
// It used to be one closure per item for the row input, one more (each with its
// own boxing scratch) per item for the chunk input, and three side slices —
// eight allocations per execution of a five-column point lookup on the row
// input, now three (the items, the filler slice and the bound method), and never
// more bytes. A filler answers exactly as [buildScalarPropertyFiller] and
// [buildScalarPropertyChunkFiller] answer for its item: the bodies are the same
// and select the item by the column the operator passes.
//
// # Why the column selects the item
//
// [exec.ColumnarProject] calls filler i — row or chunk — with column i, on both
// of its paths, and len(fillers) equals len(items); so items[col] is the item
// whose filler the operator meant to call.
//
// # Concurrency
//
// Read-only once built; the chunk path's boxing scratch lives in the
// [scalarPropChunkFills] its operator owns, which one goroutine drives.
type scalarPropFills []scalarPropFillItem

// rowFillers returns the row-input fillers, one per item, all the same bound
// method.
func (s scalarPropFills) rowFillers() []exec.ColumnFiller {
	out := make([]exec.ColumnFiller, len(s))
	fill := exec.ColumnFiller(s.fillRow)
	for i := range out {
		out[i] = fill
	}
	return out
}

// chunkFillers returns the chunk-input fillers, one per item, all the same bound
// method of one [scalarPropChunkFills].
func (s scalarPropFills) chunkFillers() []exec.ChunkColumnFiller {
	c := &scalarPropChunkFills{items: s}
	out := make([]exec.ChunkColumnFiller, len(s))
	fill := exec.ChunkColumnFiller(c.fillChunk)
	for i := range out {
		out[i] = fill
	}
	return out
}

// fillRow is [buildScalarPropertyFiller]'s filler for item col.
func (s scalarPropFills) fillRow(row exec.Row, dst *exec.Chunk, col int) error {
	it := &s[col]
	if it.nodeCol < len(row) {
		if iv, isInt := row[it.nodeCol].(expr.IntegerValue); isInt {
			id := graph.NodeID(iv)
			// One property-cursor read (task 3452).
			if handled, err := pagedFillScalarProperty(pagedOf(it.g), dst, col, id, it.propName); err != nil || handled {
				return err
			}
		}
	}
	// Not a resolvable bare NodeID: use the row-at-a-time eval (byte-identical).
	v, err := it.fallback(row)
	if err != nil {
		return err
	}
	dst.PutValue(col, v)
	return nil
}

// scalarPropChunkFills is the chunk-input side of a [scalarPropFills]: the items
// and the boxing scratch every item's fallback reuses, as each chunk filler
// reused its own. Owned by its operator, which one goroutine drives; not safe
// for concurrent use.
type scalarPropChunkFills struct {
	items      scalarPropFills
	boxScratch exec.Row
}

// fillChunk is [buildScalarPropertyChunkFiller]'s filler for item dstCol.
func (c *scalarPropChunkFills) fillChunk(src *exec.Chunk, srcRow int, dst *exec.Chunk, dstCol int) error {
	it := &c.items[dstCol]
	if src.IsInt64Column(it.nodeCol) {
		if id64, valid := src.Int64(it.nodeCol, srcRow); valid {
			id := graph.NodeID(id64)
			// One property-cursor read (task 3452).
			if handled, err := pagedFillScalarProperty(pagedOf(it.g), dst, dstCol, id, it.propName); err != nil || handled {
				return err
			}
		}
	}
	// Not a resolvable bare NodeID: box the source row and use the row-at-a-time
	// eval (byte-identical to the row-input path's fallback).
	c.boxScratch = src.BoxRow(srcRow, c.boxScratch)
	v, err := it.fallback(c.boxScratch)
	if err != nil {
		return err
	}
	dst.PutValue(dstCol, v)
	return nil
}

// newRowPredicate builds the row-at-a-time WHERE predicate closure shared by the
// [exec.Filter] Selection build and the columnar-filter chain's boxed fallback, so
// both evaluate the predicate identically. schema is snapshotted so the closure
// reads a stable column layout.
//
// Lazy node materialisation (#1500): the predicate is a single read-only expression
// whose RowContext is evaluated and discarded inside the query's pinned visibility
// barrier and never escapes into a result row, so a node referenced only through
// scalar accesses (n.key, n["key"], n:Label) is materialised partially.
// analyseNodeScalarUse runs once at build time; a bailout (complex expression kind)
// disables the lazy path and restores full eager materialisation.
func newRowPredicate(predExpr ast.Expression, schema map[string]int, g *lpg.ReadView[string, float64], params map[string]expr.Value, reg expr.FunctionRegistry, bopts *buildOpts) exec.FilterFn {
	// Derived ONCE per execution: the predicate closure runs per row, and the
	// row layout is a pure function of the schema.
	// From the plan-cache entry's layout memo when the build carries one (rmp
	// #3097, [layoutMemo]).
	rs := bopts.filterRowSchema(predExpr, schema)
	scalarUse, bail := analyseNodeScalarUseFor(bopts, predExpr)
	// Keyed on the predicate, like the layout above, so an execution of a cached
	// plan reuses the binding program an earlier one resolved (rmp #3098). A
	// predicate the analysis cannot classify loads only the names it can read,
	// each whole, on fresh slots (rmp #3326, [nodeRefsUse]).
	var bp *rowBindPlan
	if bail {
		bp = newRefsRowBindPlan(predExpr, rs, bopts, g, nodeRefsUseFor(bopts, predExpr))
	} else {
		bp = newKeyedRowBindPlan(predExpr, rs, bopts, g, scalarUse)
	}
	// Typed fast path (rmp #2892): a predicate in the typed row grammar — a
	// node property compared with a constant, a row-bound Date or another node
	// property, a label test, an IN over constants, or a conjunction or
	// disjunction of those (rmp #3343, #3352) — is decided per row without a
	// RowContext, a lazy node or a boxed operand; an undecided row falls back to
	// the boxed path below. See [rowTypedPredicate] for why the two are result-identical.
	if rp, ok := newRowTypedPredicate(predExpr, bp, params, reg); ok {
		return func(row exec.Row) (expr.Value, error) {
			if v, decided := rp.eval(row); decided {
				return v, nil
			}
			return evalRowPooled(predExpr, row, bp, params, reg)
		}
	}
	return func(row exec.Row) (expr.Value, error) {
		return evalRowPooled(predExpr, row, bp, params, reg)
	}
}

// buildColumnarPredicate recognises the WHERE-predicate shapes the columnar filter
// can evaluate WITHOUT boxing (#1704 P3) and returns the matching
// [exec.ChunkPredicate], or (nil, false) to keep the boxed row predicate. It
// matches a single comparison `node.prop CMP const` (or `const CMP node.prop`,
// operator flipped) where:
//
//   - CMP is one of <, <=, >, >=, =, <>;
//   - node is a bound NODE variable at chunk column 0 (a single-node scan row
//     shape — the only shape the [exec.ColumnarFilter] passes through unboxed);
//   - const is a plain scalar literal (Int/Float/String/Bool) or a parameter that
//     evaluates to one — NOT null, NOT an out-of-range integer, NOT a temporal or
//     list constant.
//
// The predicate fast-paths ONLY when the stored property and the constant share the
// same primitive kind, reproducing the openCypher comparison with Go's native
// operators (which match evalOrdering's NaN→false and Value.Equal's NaN semantics
// exactly, and byte-lexicographic string order). Everything else — a missing
// property (→ NULL → drop), a kind mismatch (incl. cross-type numeric, which the
// boxed path resolves with lossy promotion), a temporal stored as a tagged string
// — is reported undecided so the [exec.ColumnarFilter] falls back to the boxed
// predicate, which is byte-identical by construction. The certification of these
// rules is recorded on task #1824 (cypher-expert-consultant, grounded in
// CIP2016-06-14 and the openCypher TCK).
// Beyond the bare comparison it also accepts a CONJUNCTION of accepted shapes, a
// LABEL test and an IN over a scalar literal list — see
// [parseTypedConjunction] and [typedPred.evalChunk] (#2186). Every conjunct is
// parsed by [parseTypedPredicate] (via the col0 resolver), so the accepted-shape
// set stays a single definition.
func buildColumnarPredicate(predExpr ast.Expression, schema map[string]int, g *lpg.ReadView[string, float64], params map[string]expr.Value, reg expr.FunctionRegistry, bopts *buildOpts) (exec.ChunkPredicate, bool) {
	return buildColumnarPredicateAt(predExpr, schema, g, params, reg, bopts, false)
}

// buildColumnarPredicateAt is the shared implementation of [buildColumnarPredicate]
// (anyCol=false: the receiver must be the bound node at chunk column 0, the
// single-node scan row shape) and [buildColumnarExpandPredicate] (anyCol=true: the
// receiver may be a bound node at ANY chunk column, the row shape a traversal
// produces). Keeping one implementation is what guarantees the two entry points
// accept exactly the same predicate grammar — the round-3 audit found them drifting.
//
// The grammar itself is [parseTypedPredicate]; this function only turns the parsed
// tree into its chunk evaluator. The row-at-a-time evaluator of rmp #2892
// ([newRowTypedPredicate]) is built from the SAME parse, so the two cannot drift
// either.
func buildColumnarPredicateAt(
	predExpr ast.Expression,
	schema map[string]int,
	g *lpg.ReadView[string, float64],
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
	anyCol bool,
) (exec.ChunkPredicate, bool) {
	// On the paged engine the chunk evaluator reads through the paged seam, not
	// the old engine's empty stores (rmp #3483, D575): see [typedPred.chunkPredicate].
	tp, ok := parseTypedPredicate(predExpr, schema, params, reg, bopts, anyCol, false)
	if !ok {
		return nil, false
	}
	return tp.chunkPredicate(g), true
}

// typedPredKind is the node kind of a [typedPred].
type typedPredKind uint8

const (
	// typedPredCompare is `node.prop op const`, op one of <, <=, >, >=, =, <>, or
	// `node.prop STARTS WITH 'const'` (rmp #2246).
	typedPredCompare typedPredKind = iota
	// typedPredLabel is the conjunctive label test `node:A:B`.
	typedPredLabel
	// typedPredIn is `node.prop IN [const, …]`.
	typedPredIn
	// typedPredAnd is an n-way conjunction of the other kinds, never of itself.
	typedPredAnd
	// typedPredRowDate is `node.prop op operand`, op one of <, <=, >, >=, =, <>,
	// where operand is a row-bound Date ([parseRowDateOperand]; rmp #3343,
	// #3352). Only the row evaluator parses it: the chunk evaluator has no row
	// to read the operand from.
	typedPredRowDate
	// typedPredOr is an n-way disjunction of the other kinds, never of itself
	// (rmp #3352). Row evaluator only.
	typedPredOr
	// typedPredPropCmp is `node.prop op other.prop`, op one of <, <=, >, >=, =,
	// <>, both sides properties of bound node variables (rmp #3352). Row
	// evaluator only.
	typedPredPropCmp
)

// typedPred is a WHERE predicate parsed into the typed grammar the unboxed
// evaluators decide: a comparison of a node property with a scalar constant, a
// label test, an IN over scalar constants, or a flattened conjunction of those;
// the row evaluator also decides a comparison with a row-bound Date or with
// another node property, and a flattened disjunction (rmp #3343, #3352).
// It is built once per plan and read-only afterwards, so the evaluators built from
// it are safe for concurrent use.
type typedPred struct {
	kind typedPredKind
	// varName and col are the receiver node variable and its row-schema column —
	// under the columnar chain's alignment also its chunk column. Leaf kinds only.
	varName string
	col     int
	// walkIdx is the receiver's index in the row walk; set by
	// [typedPred.bindWalk] for the row evaluator only.
	walkIdx int
	op      string       // typedPredCompare, typedPredRowDate
	prop    string       // typedPredCompare, typedPredIn, typedPredRowDate
	cv      expr.Value   // typedPredCompare: the pre-evaluated constant
	vals    []expr.Value // typedPredIn: the pre-evaluated constants
	labels  []string     // typedPredLabel: a private copy of the AST's labels
	kids    []typedPred  // typedPredAnd, typedPredOr
	// The operand of typedPredRowDate and typedPredPropCmp: its variable, the
	// property it reads of that node variable (empty for a scalar-column
	// operand; rmp #3352), the variable's column and row-walk index, and the
	// shifted expression (nil for the bare operand) with the one-slot layout it
	// is evaluated under.
	opVar     string
	opProp    string
	opCol     int
	opWalkIdx int
	shift     ast.Expression
	opLayout  *expr.RowLayout
	// leaf is the leaf's entry in its row evaluator's [typedScratch]; set by
	// [typedPred.bindWalk] for the leaves that read a property.
	leaf int
	// rgrp and rkey are the leaf's receiver group and key within it in its
	// evaluator's [propRowReads]; set by [typedPred.bindReads] for the leaves
	// that read a property (rmp #3351).
	rgrp, rkey int
	// opgrp and opkey are the same for a node-property operand (rmp #3352).
	opgrp, opkey int
}

// parseTypedPredicate parses predExpr into the typed grammar described on
// [buildColumnarPredicate], or reports false. anyCol selects the receiver rule of
// [buildColumnarPredicateAt]. rowBound admits the [typedPredRowDate] leaf, whose
// operand only the row evaluator can read; the chunk evaluator passes false.
func parseTypedPredicate(
	predExpr ast.Expression,
	schema map[string]int,
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
	anyCol bool,
	rowBound bool,
) (typedPred, bool) {
	// resolve reports whether e is `node.prop` on an eligible bound NODE variable and
	// returns the property key, the variable and its column.
	resolve := func(e ast.Expression) (propName, varName string, nodeCol int, ok bool) {
		var p string
		var col int
		if anyCol {
			p, col, ok = nodePropAtAnyCol(e, schema, bopts)
		} else {
			p, ok = nodePropAtCol0(e, schema, bopts)
		}
		if !ok {
			return "", "", 0, false
		}
		// Both helpers accept only an *ast.Property over an *ast.Variable.
		prop, isProp := e.(*ast.Property)
		if !isProp {
			return "", "", 0, false
		}
		recv, isVar := prop.Receiver.(*ast.Variable)
		if !isVar {
			return "", "", 0, false
		}
		return p, recv.Name, col, true
	}
	// resolveNodeCol reports whether e is a bare bound NODE variable and returns it
	// and its column — the receiver shape a label test needs.
	resolveNodeCol := func(e ast.Expression) (varName string, nodeCol int, ok bool) {
		v, isVar := e.(*ast.Variable)
		if !isVar {
			return "", 0, false
		}
		col, inSchema := schema[v.Name]
		if !inSchema || isNonNodeVar(v.Name, bopts) {
			return "", 0, false
		}
		if !anyCol && col != 0 {
			return "", 0, false
		}
		return v.Name, col, true
	}

	switch e := predExpr.(type) {
	case *ast.LabelPredicate:
		// `n:A:B` — a conjunctive label test, decided by a per-label roaring-bitmap
		// membership check on the raw NodeID. Cheaper unboxed than boxed, and it is
		// what an added pattern label becomes once the stacked Selections are fused.
		varName, nodeCol, ok := resolveNodeCol(e.Receiver)
		if !ok || len(e.Labels) == 0 {
			return typedPred{}, false
		}
		// Copy so a later mutation of the AST slice cannot change the built predicate.
		labels := make([]string, len(e.Labels))
		copy(labels, e.Labels)
		return typedPred{kind: typedPredLabel, varName: varName, col: nodeCol, labels: labels}, true

	case *ast.BinaryOp:
		switch e.Operator {
		case "AND":
			return parseTypedConjunction(e, schema, params, reg, bopts, anyCol, rowBound)
		case "OR":
			if !rowBound {
				return typedPred{}, false
			}
			return parseTypedDisjunction(e, schema, params, reg, bopts, anyCol)
		case "IN":
			propName, varName, nodeCol, isProp := resolve(e.Left)
			if !isProp {
				return typedPred{}, false
			}
			vals, isConstList := columnarConstList(e.Right, params, reg)
			if !isConstList {
				return typedPred{}, false
			}
			return typedPred{kind: typedPredIn, varName: varName, col: nodeCol, prop: propName, vals: vals}, true
		case "<", "<=", ">", ">=", "=", "<>":
			if propName, varName, nodeCol, isProp := resolve(e.Left); isProp {
				if cv, isConst := columnarConstValue(e.Right, params, reg); isConst {
					return typedPred{kind: typedPredCompare, varName: varName, col: nodeCol, op: e.Operator, prop: propName, cv: cv}, true
				}
			}
			if propName, varName, nodeCol, isProp := resolve(e.Right); isProp {
				if cv, isConst := columnarConstValue(e.Left, params, reg); isConst {
					return typedPred{kind: typedPredCompare, varName: varName, col: nodeCol, op: flipComparisonOp(e.Operator), prop: propName, cv: cv}, true
				}
			}
			if rowBound {
				// `node.prop op <row-bound Date>` (rmp #3343) and `node.prop op
				// other.prop` (rmp #3352), either way round.
				if propName, varName, nodeCol, isProp := resolve(e.Left); isProp {
					if od, isOp := parseRowDateOperand(e.Right, schema, bopts, reg); isOp {
						return newRowDatePred(varName, nodeCol, e.Operator, propName, od), true
					}
				}
				if propName, varName, nodeCol, isProp := resolve(e.Right); isProp {
					if od, isOp := parseRowDateOperand(e.Left, schema, bopts, reg); isOp {
						return newRowDatePred(varName, nodeCol, flipComparisonOp(e.Operator), propName, od), true
					}
				}
			}
			return typedPred{}, false
		case startsWithOp:
			// `node.prop STARTS WITH 'p'` (rmp #2246): only the property on the left,
			// because the operator is not symmetric, and only a string constant, the
			// one kind for which the boxed evalStringOp can return TRUE. The leaf
			// decides only a stored string ([compareStoredScalar]); any other stored
			// kind is undecided and the boxed predicate answers it (NULL).
			propName, varName, nodeCol, isProp := resolve(e.Left)
			if !isProp {
				return typedPred{}, false
			}
			cv, isConst := columnarConstValue(e.Right, params, reg)
			if !isConst {
				return typedPred{}, false
			}
			if _, isStr := cv.(expr.StringValue); !isStr {
				return typedPred{}, false
			}
			return typedPred{kind: typedPredCompare, varName: varName, col: nodeCol, op: startsWithOp, prop: propName, cv: cv}, true
		default:
			return typedPred{}, false
		}
	}
	return typedPred{}, false
}

// parseTypedConjunction parses the two operands of an `AND` into one flattened
// conjunction (#2186).
//
// The combination rule follows directly from openCypher three-valued logic under a
// WHERE: a row survives iff the conjunction evaluates to TRUE, which requires EVERY
// conjunct to be TRUE. A child's (keep=false, decided=true) therefore means "this
// conjunct is not TRUE" — FALSE or NULL, it does not matter which — and the whole
// conjunction is decided FALSE-or-NULL, so the row is decidedly dropped. Only when
// no child decides a drop AND some child cannot decide at all is the conjunction
// undecided, and the [exec.ColumnarFilter] falls back to the boxed row predicate for
// that row, which is byte-identical by construction.
//
// EVERY conjunct must be a shape this parser recognises; one it does not decays the
// whole conjunction to (zero, false), keeping the plain boxed predicate. That
// restriction is what makes the identity argument complete rather than merely
// plausible. Every recognised leaf is error-free by construction — a property read
// plus a same-kind scalar comparison, a roaring-bitmap label membership test, or a
// membership test over scalar constants; none of them can raise — so returning a
// decided drop from one leaf while a SIBLING is undecided cannot skip an error the
// boxed path would have raised. Admitting an arbitrary unrecognised conjunct as an
// always-undecided leaf would forfeit that: the sibling's decided drop could
// short-circuit past a conjunct whose boxed evaluation raises.
func parseTypedConjunction(
	bo *ast.BinaryOp,
	schema map[string]int,
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
	anyCol bool,
	rowBound bool,
) (typedPred, bool) {
	kids, ok := parseTypedJunction(bo, schema, params, reg, bopts, anyCol, rowBound)
	if !ok {
		return typedPred{}, false
	}
	return typedPred{kind: typedPredAnd, kids: kids}, true
}

// parseTypedDisjunction parses the two operands of an `OR` into one flattened
// disjunction (rmp #3352). Only the row evaluator parses it: its verdict needs
// the three truth values, which the chunk evaluator does not carry.
//
// The combination rule is openCypher's Kleene OR (TCK Boolean2 [1]–[2],
// Boolean5): TRUE when any operand is TRUE, otherwise NULL when any operand is
// NULL, otherwise FALSE. As for a conjunction, EVERY disjunct must parse and,
// per row, every disjunct must be decided: an undecided disjunct defers the
// whole predicate to the boxed path, so a decided TRUE never stands in for a
// disjunct whose boxed evaluation could raise.
func parseTypedDisjunction(
	bo *ast.BinaryOp,
	schema map[string]int,
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
	anyCol bool,
) (typedPred, bool) {
	kids, ok := parseTypedJunction(bo, schema, params, reg, bopts, anyCol, true)
	if !ok {
		return typedPred{}, false
	}
	return typedPred{kind: typedPredOr, kids: kids}, true
}

// parseTypedJunction parses every operand of the chain of bo.Operator (AND or
// OR) rooted at bo, flattened so an n-way chain costs one predicate slice, not
// a tree of closures, or reports false when an operand is outside the grammar.
func parseTypedJunction(
	bo *ast.BinaryOp,
	schema map[string]int,
	params map[string]expr.Value,
	reg expr.FunctionRegistry,
	bopts *buildOpts,
	anyCol bool,
	rowBound bool,
) ([]typedPred, bool) {
	var kids []typedPred
	var flatten func(e ast.Expression) bool
	flatten = func(e ast.Expression) bool {
		if inner, isBO := e.(*ast.BinaryOp); isBO && inner.Operator == bo.Operator {
			return flatten(inner.Left) && flatten(inner.Right)
		}
		kid, ok := parseTypedPredicate(e, schema, params, reg, bopts, anyCol, rowBound)
		if !ok {
			return false
		}
		kids = append(kids, kid)
		return true
	}
	if !flatten(bo.Left) || !flatten(bo.Right) {
		return nil, false
	}
	return kids, true
}

// chunkPredicate builds tp's [exec.ChunkPredicate] over g. Its property reads
// resolve each receiver node's bag once per row ([propRowReads], rmp #3351);
// the state is lent to one caller at a time, and a concurrent caller reads each
// leaf directly.
func (tp *typedPred) chunkPredicate(g *lpg.ReadView[string, float64]) exec.ChunkPredicate {
	ps := pagedOf(g)
	// Paged engine (D575): every property and label is read through the
	// paged seam at the statement's snapshot. The old engine's stores are
	// empty there, and the view's backend routing is lossy (a storage
	// failure reads as absent, which this evaluator would decide as a
	// drop); the seam records a read failure on the view instead, which
	// fails the statement.
	return func(src *exec.Chunk, row int) (keep, decided bool) {
		return tp.evalChunk(src, row, g, ps, nil)
	}
}

// bindReads numbers every property-reading leaf of tp into the group of its
// receiver column, appending a group per new column and a key per new key of a
// group to specs, and sets the leaf's rgrp and rkey (rmp #3351). Two leaves
// reading the same key of the same receiver share one entry.
//
// A node-property operand ([typedPredRowDate], [typedPredPropCmp]) is numbered
// the same way into the group of its own column (rmp #3352), so the operand
// node's keys are read with the rest of that node's keys, once per row.
func (tp *typedPred) bindReads(specs *[]readGroupSpec) {
	switch tp.kind {
	case typedPredAnd, typedPredOr:
		for i := range tp.kids {
			tp.kids[i].bindReads(specs)
		}
		return
	case typedPredLabel:
		return
	}
	tp.rgrp, tp.rkey = readSlot(specs, tp.col, tp.prop)
	if tp.opProp != "" {
		tp.opgrp, tp.opkey = readSlot(specs, tp.opCol, tp.opProp)
	}
}

// readSlot returns the group of column col in specs and the index of key in
// it, appending either when it is new.
func readSlot(specs *[]readGroupSpec, col int, key string) (gi, ki int) {
	gi = slices.IndexFunc(*specs, func(s readGroupSpec) bool { return s.col == col })
	if gi < 0 {
		gi = len(*specs)
		*specs = append(*specs, readGroupSpec{col: col})
	}
	s := &(*specs)[gi]
	ki = slices.Index(s.keys, key)
	if ki < 0 {
		ki = len(s.keys)
		s.keys = append(s.keys, key)
	}
	return gi, ki
}

// readChunkScalar returns what [lpg.ReadView.NodePropertyScalarByID] returns
// for the leaf's key of node id: through the evaluator's per-row reads when r
// is held, directly otherwise.
func (tp *typedPred) readChunkScalar(g *lpg.ReadView[string, float64], ps exec.PagedSource, id graph.NodeID, r *propRowReads) (lpg.PropertyScalar, bool) {
	if ps != nil {
		rd := pagedReader(ps)
		pv, found, _, err := rd.nodeProperty(uint64(id), tp.prop)
		if err != nil {
			_ = rd.fail(err) // recorded on the view, which fails the statement
			return lpg.PropertyScalar{}, false
		}
		if !found {
			return lpg.PropertyScalar{}, false
		}
		return lpg.ScalarOf(pv), true
	}
	if r == nil {
		return g.NodePropertyScalarByID(id, tp.prop)
	}
	return r.read(g, tp.rgrp, tp.rkey, id)
}

// evalChunk decides tp for row of src: keep and decided as an
// [exec.ChunkPredicate] returns them. r is the evaluator's per-row read state,
// or nil when another goroutine holds it.
//
// A conjunction is folded as [makeColumnarConjunctionPredicate] folds its
// leaves: a decided drop from any leaf decides it FALSE-or-NULL; all leaves
// decided TRUE decide it TRUE; anything else is undecided.
//
// Every leaf reads the raw NodeID from chunk column tp.col (0 for a single-node
// scan; the dstID/srcID column for a traversal, #2106) and reports a cell that
// is not a valid int64 NodeID undecided, so the boxed path — where the receiver
// may be a non-node value that openCypher maps to NULL — decides it
// byte-identically.
//
//   - A label test `node:A:B` (#2186) is a roaring-bitmap membership test per
//     label on the raw NodeID ([lpg.Graph.HasNodeLabelByID]), which allocates
//     nothing and never materialises the node's label slice. It is decided for
//     every valid NodeID: a node either carries every named label or it does
//     not, and a label never interned is a definite absent.
//   - A comparison `node.prop op const` reads the stored property unboxed (rmp
//     #3149: a boxed PropertyValue heap-allocates every int64/float64 decoded
//     from the node's property stream) and compares it to the pre-evaluated
//     constant only when both share the same primitive kind
//     ([compareStoredScalar]); otherwise it is undecided and the filter falls
//     back to the boxed predicate. An absent property is a NULL comparison: a
//     decided drop, for every operator. See [buildColumnarPredicate].
//   - `node.prop IN [..]` over scalar constants (#2186) is decided exactly as a
//     chain of `=` comparisons: TRUE if any element compares equal; otherwise
//     NULL if any element comparison is NULL; otherwise FALSE. Under a WHERE,
//     NULL and FALSE both drop the row, so "no element decided equal, and every
//     element comparison decided" is a decided drop, and an undecided element
//     comparison (a kind mismatch the unboxed path will not resolve) leaves the
//     whole test undecided. The property is read once for all the elements.
func (tp *typedPred) evalChunk(src *exec.Chunk, row int, g *lpg.ReadView[string, float64], ps exec.PagedSource, r *propRowReads) (keep, decided bool) {
	if tp.kind == typedPredAnd {
		allDecided := true
		for i := range tp.kids {
			k, d := tp.kids[i].evalChunk(src, row, g, ps, r)
			if !d {
				allDecided = false
				continue
			}
			if !k {
				return false, true // this conjunct is not TRUE → the AND is not TRUE
			}
		}
		if !allDecided {
			return false, false // no decided drop, but not every conjunct is known
		}
		return true, true // every conjunct decided TRUE
	}
	nodeCol := tp.col
	if nodeCol < 0 || nodeCol >= src.NumCols() || !src.IsInt64Column(nodeCol) {
		return false, false
	}
	id64, valid := src.Int64(nodeCol, row)
	if !valid {
		return false, false
	}
	id := graph.NodeID(id64)
	switch tp.kind {
	case typedPredLabel:
		for _, name := range tp.labels {
			if ps != nil {
				rd := pagedReader(ps)
				has, err := rd.nodeHasLabel(uint64(id), name)
				if err != nil {
					_ = rd.fail(err) // recorded on the view, which fails the statement
					return false, true
				}
				if !has {
					return false, true
				}
				continue
			}
			if !g.HasNodeLabelByID(id, name) {
				return false, true
			}
		}
		return true, true
	case typedPredIn:
		pv, present := tp.readChunkScalar(g, ps, id, r)
		if !present {
			return false, true // NULL IN [non-empty list] is NULL → drop
		}
		allDecided := true
		for _, c := range tp.vals {
			k, d := compareStoredScalar("=", pv, c)
			if !d {
				allDecided = false
				continue
			}
			if k {
				return true, true // some element compares equal → IN is TRUE
			}
		}
		if !allDecided {
			return false, false
		}
		return false, true // every element decided not-equal → FALSE or NULL → drop
	default: // typedPredCompare
		pv, present := tp.readChunkScalar(g, ps, id, r)
		if !present {
			// Absent property → NULL comparison → row dropped (three-valued logic),
			// for every comparison operator.
			return false, true
		}
		return compareStoredScalar(tp.op, pv, tp.cv)
	}
}

// triState is a typed-predicate verdict for one row: undecided, or one of the
// three openCypher truth values.
type triState uint8

const (
	// triUndecided defers the row to the boxed predicate.
	triUndecided triState = iota
	triFalse
	triTrue
	triNull
)

// rowTypedPredicate is the row-at-a-time evaluator of a [typedPred] (rmp #2892):
// it decides a Filter predicate over the boxed row WITHOUT building a
// RowContext, a lazy node or a boxed operand, and defers every row it cannot
// decide to the boxed predicate.
//
// # Why it is result-identical
//
// It reads the same inputs, through the same calls, as the boxed path it
// short-cuts. The boxed path binds a node variable by [populateRowCtx] — the
// cell must be an [expr.IntegerValue] that [lpg.ReadView]'s mapper resolves,
// and the variable must be bound as a plain node, which [rowBindPlan] records —
// and then reads the property through [lpg.ReadView.NodePropertyByID] or tests
// the label through [lpg.ReadView.HasNodeLabelByID] on the same view. The row
// evaluator applies the same binding test to the same resolved plan and calls
// the same two reads; any row where the test fails is undecided. The
// comparison is [compareStoredScalar], the certified core of the columnar
// filter (#1824), which decides only same-kind scalar pairs.
//
// The verdict is the exact openCypher value, not merely its truthiness: an
// absent property is NULL, a conjunction is Kleene AND, a disjunction Kleene
// OR (rmp #3352), and IN is TRUE on an
// equal element, otherwise FALSE (a present property against non-null
// constants never yields NULL). A conjunction is decided only when EVERY
// conjunct is: an undecided conjunct defers the whole predicate, so a decided
// FALSE can never short-circuit past a conjunct whose boxed evaluation would
// raise (a cell holding a deleted-entity value, for instance). A disjunction
// follows the same rule, so a decided TRUE never stands in for a disjunct the
// boxed path would raise on.
type rowTypedPredicate struct {
	tp     typedPred
	bp     *rowBindPlan
	params map[string]expr.Value
	reg    expr.FunctionRegistry
	// idle holds the per-row state ([typedScratch]) while no call holds it; it
	// is nil when the predicate has no leaf that reads a property. own backs it.
	idle atomic.Pointer[typedScratch]
	own  typedScratch
	// boundEvals counts the evaluations of a shifted row-bound operand
	// ([typedPred.rowDateOperandDays]): one per distinct operand cell while one
	// goroutine evaluates the predicate (rmp #3343).
	boundEvals atomic.Int64
}

// newRowTypedPredicate parses predExpr into the typed grammar against bp's frozen
// schema and binds every receiver to its row-walk entry, or reports false.
func newRowTypedPredicate(predExpr ast.Expression, bp *rowBindPlan, params map[string]expr.Value, reg expr.FunctionRegistry) (*rowTypedPredicate, bool) {
	// A paged view declines for the reason [buildColumnarPredicateAt] does: the
	// typed leaves read the old engine's stores, empty on the paged engine.
	if bp.g == nil || pagedOf(bp.g) != nil {
		return nil, false
	}
	tp, ok := parseTypedPredicate(predExpr, bp.rs.cols, params, reg, bp.bopts, true, true)
	if !ok {
		return nil, false
	}
	var keys []string
	if !tp.bindWalk(bp.rs.walk, &keys) {
		return nil, false
	}
	rp := &rowTypedPredicate{tp: tp, bp: bp, params: params, reg: reg}
	if len(keys) != 0 {
		var specs []readGroupSpec
		rp.tp.bindReads(&specs)
		rp.own.reads = newPropRowReads(specs)
		rp.own.leaves = make([]typedLeafScratch, len(keys))
		rp.idle.Store(&rp.own)
	}
	return rp, true
}

// bindWalk sets every leaf's walkIdx (and an operand leaf's opWalkIdx) to its
// variable's entry in walk, reporting false when a variable has no entry at the
// column the parse resolved. Each leaf that reads a property is numbered in
// leaf and its key appended to keys, so the evaluator can size its scratch.
func (tp *typedPred) bindWalk(walk schemaWalk, keys *[]string) bool {
	if tp.kind == typedPredAnd || tp.kind == typedPredOr {
		for i := range tp.kids {
			if !tp.kids[i].bindWalk(walk, keys) {
				return false
			}
		}
		return true
	}
	idx, ok := walkIndex(walk, tp.varName, tp.col)
	if !ok {
		return false
	}
	tp.walkIdx = idx
	if tp.kind == typedPredRowDate || tp.kind == typedPredPropCmp {
		if tp.opWalkIdx, ok = walkIndex(walk, tp.opVar, tp.opCol); !ok {
			return false
		}
	}
	if tp.kind != typedPredLabel {
		tp.leaf = len(*keys)
		*keys = append(*keys, tp.prop)
	}
	return true
}

// walkIndex returns the index of the walk entry for name at col.
func walkIndex(walk schemaWalk, name string, col int) (int, bool) {
	for i, w := range walk {
		if w.name == name && w.col == col {
			return i, true
		}
	}
	return 0, false
}

// eval decides the predicate for row. decided is false when the boxed predicate
// must evaluate the row.
func (rp *rowTypedPredicate) eval(row exec.Row) (v expr.Value, decided bool) {
	// The per-row state goes to one caller at a time; a concurrent caller
	// evaluates without it, which yields the same verdict.
	sc := rp.idle.Swap(nil)
	if sc != nil {
		sc.reads.nextRow()
	}
	verdict := rp.tp.evalRow(row, rp.bp.resolved(), rp, sc)
	if sc != nil {
		rp.idle.Store(sc)
	}
	switch verdict {
	case triTrue:
		return expr.BoolValue(true), true
	case triFalse:
		return expr.BoolValue(false), true
	case triNull:
		return expr.Null, true
	}
	return nil, false
}

// readScalar returns what [lpg.ReadView.NodePropertyScalarByID] returns for the
// leaf's key of node id: through the evaluator's per-row reads when the scratch
// is held (rmp #3346, #3351), directly otherwise.
func (tp *typedPred) readScalar(g *lpg.ReadView[string, float64], id graph.NodeID, sc *typedScratch) (lpg.PropertyScalar, bool) {
	if sc == nil {
		return g.NodePropertyScalarByID(id, tp.prop)
	}
	return sc.reads.read(g, tp.rgrp, tp.rkey, id)
}

// readOperand is [typedPred.readScalar] for the leaf's node-property operand
// (rmp #3352): the operand node's keys are read in its group's one call per row.
func (tp *typedPred) readOperand(g *lpg.ReadView[string, float64], id graph.NodeID, sc *typedScratch) (lpg.PropertyScalar, bool) {
	if sc == nil {
		return g.NodePropertyScalarByID(id, tp.opProp)
	}
	return sc.reads.read(g, tp.opgrp, tp.opkey, id)
}

// evalRow is the per-node evaluation behind [rowTypedPredicate.eval]. sc is the
// evaluator's scratch, or nil when another goroutine holds it.
func (tp *typedPred) evalRow(row exec.Row, vars []boundVar, rp *rowTypedPredicate, sc *typedScratch) triState {
	switch tp.kind {
	case typedPredAnd:
		// Kleene AND: FALSE if any kid is FALSE, else NULL if any is NULL.
		verdict := triTrue
		for i := range tp.kids {
			switch tp.kids[i].evalRow(row, vars, rp, sc) {
			case triUndecided:
				return triUndecided
			case triFalse:
				verdict = triFalse
			case triNull:
				if verdict == triTrue {
					verdict = triNull
				}
			}
		}
		return verdict
	case typedPredOr:
		// Kleene OR (rmp #3352): TRUE if any kid is TRUE, else NULL if any is
		// NULL. Every kid is evaluated: one undecided kid defers the row.
		verdict := triFalse
		for i := range tp.kids {
			switch tp.kids[i].evalRow(row, vars, rp, sc) {
			case triUndecided:
				return triUndecided
			case triTrue:
				verdict = triTrue
			case triNull:
				if verdict == triFalse {
					verdict = triNull
				}
			}
		}
		return verdict
	}
	bp := rp.bp
	id, ok := rowNodeID(row, &vars[tp.walkIdx], bp)
	if !ok {
		return triUndecided
	}
	g := bp.g
	switch tp.kind {
	case typedPredLabel:
		for _, name := range tp.labels {
			if !g.HasNodeLabelByID(id, name) {
				return triFalse
			}
		}
		return triTrue
	case typedPredIn:
		pv, present := tp.readScalar(g, id, sc)
		if !present {
			return triNull // NULL IN [non-empty list] is NULL
		}
		verdict := triFalse
		for _, c := range tp.vals {
			keep, decided := compareStoredScalar("=", pv, c)
			if !decided {
				verdict = triUndecided
				continue
			}
			if keep {
				return triTrue
			}
		}
		return verdict
	case typedPredRowDate:
		// The operand first, as the boxed path evaluates it before it reads the
		// property: an operand it cannot decide leaves the row to the boxed
		// path, which raises whatever the operand raises.
		bound, ok := tp.rowDateOperandDays(row, vars, rp, sc)
		if !ok {
			return triUndecided
		}
		pv, present := tp.readScalar(g, id, sc)
		if !present {
			return triNull // NULL compared with a Date is NULL
		}
		days, isDate := scalarseam.DateDays(pv)
		if !isDate {
			return triUndecided
		}
		if cmpKeepOrdered(tp.op, days, bound) {
			return triTrue
		}
		return triFalse
	case typedPredPropCmp:
		// Both nodes must be bound as the boxed path binds them before either
		// side's value can stand for the boxed one.
		opID, ok := rowNodeID(row, &vars[tp.opWalkIdx], bp)
		if !ok {
			return triUndecided
		}
		pv, present := tp.readScalar(g, id, sc)
		ov, opPresent := tp.readOperand(g, opID, sc)
		if !present || !opPresent {
			return triNull // a comparison with NULL is NULL, for every operator
		}
		keep, decided := compareStoredScalars(tp.op, pv, ov)
		if !decided {
			return triUndecided
		}
		if keep {
			return triTrue
		}
		return triFalse
	default: // typedPredCompare
		pv, present := tp.readScalar(g, id, sc)
		if !present {
			return triNull
		}
		keep, decided := compareStoredScalar(tp.op, pv, tp.cv)
		if !decided {
			return triUndecided
		}
		if keep {
			return triTrue
		}
		return triFalse
	}
}

// rowNodeID returns the NodeID bound to b in row when [populateRowCtx] would bind
// b as a plain node read through bp.g — the precondition of every typed row leaf —
// and reports false otherwise.
func rowNodeID(row exec.Row, b *boundVar, bp *rowBindPlan) (graph.NodeID, bool) {
	// An entity kind (relationship, path, VLE list) or a scalar pass-through
	// column is not bound as a node; a gated plan leaves a variable its
	// expression never names out of the context altogether.
	if b.kind&(bindEntityKinds|bindScalarPassThrough) != 0 {
		return 0, false
	}
	if bp.gated && b.kind&bindScalarUsed == 0 {
		return 0, false
	}
	if b.col >= len(row) {
		return 0, false
	}
	iv, ok := row[b.col].(expr.IntegerValue)
	if !ok {
		return 0, false
	}
	id := graph.NodeID(iv)
	// The identity gate both node upgrades apply: an unresolved integer stays an
	// integer in the boxed path, which the typed leaves do not model. On the
	// paged engine (task 3452) identity is existence at the snapshot.
	ps := pagedOf(bp.g)
	if iv < 0 || !pagedNodeExists(ps, id) {
		return 0, false
	}
	return id, true
}

// makeColumnarConjunctionPredicate folds leaves into the single [exec.ChunkPredicate]
// described on [parseTypedConjunction]: a decided drop from any leaf decides the
// conjunction FALSE-or-NULL; all leaves decided TRUE decides it TRUE; anything else
// is undecided and defers to the boxed predicate.
func makeColumnarConjunctionPredicate(leaves []exec.ChunkPredicate) exec.ChunkPredicate {
	return func(src *exec.Chunk, row int) (keep, decided bool) {
		allDecided := true
		for _, leaf := range leaves {
			k, d := leaf(src, row)
			if !d {
				allDecided = false
				continue
			}
			if !k {
				return false, true // this conjunct is not TRUE → the AND is not TRUE
			}
		}
		if !allDecided {
			return false, false // no decided drop, but not every conjunct is known
		}
		return true, true // every conjunct decided TRUE
	}
}

// buildColumnarExpandPredicate is the #2106 generalisation of
// [buildColumnarPredicate] for the post-traversal filter over an [exec.Expand]
// ChunkProducer: it matches `node.prop CMP const` where node is a bound NODE
// variable at ANY schema column (not only column 0), typically the far endpoint of
// the traversal whose raw NodeID sits in the Expand output's dstID column. It
// returns the matching [exec.ChunkPredicate] (reading the node's raw NodeID from
// that chunk column) or (nil, false) to keep the boxed row predicate. The accepted
// predicate grammar, the unboxed fast-path rules and the undecided-fallback rules are
// exactly those of [buildColumnarPredicate] — both delegate to the same
// [buildColumnarPredicateAt], which is what keeps them from drifting apart.
func buildColumnarExpandPredicate(predExpr ast.Expression, schema map[string]int, g *lpg.ReadView[string, float64], params map[string]expr.Value, reg expr.FunctionRegistry, bopts *buildOpts) (exec.ChunkPredicate, bool) {
	return buildColumnarPredicateAt(predExpr, schema, g, params, reg, bopts, true)
}

// chainRowPredicates returns the BOXED row predicate for a fused stack of
// Selections (#2186). preds must be in the order the stacked [exec.Filter]s would
// evaluate them — innermost first — and the returned predicate reproduces that chain
// exactly: it evaluates each in turn and returns the first value that is not truthy,
// so evaluation order, short-circuiting and the returned value are identical to the
// operator chain it replaces.
//
// Returning the first non-truthy value rather than a synthesised FALSE is what makes
// it byte-identical: [exec.Filter] keeps a row iff [expr.IsTruthy] holds, so FALSE
// and NULL both drop it, and a downstream reader of the value sees what the original
// chain produced.
//
// The order and the short-circuit are defence in depth rather than an observable
// requirement today: the caller only fuses predicates every one of which
// [buildColumnarPredicateAt] recognised, and every recognised shape is a property read
// plus a same-kind scalar comparison, a label membership test, or a membership test
// over scalar constants — none of which can error or has a side effect, so no ordering
// is distinguishable. Preserving the order anyway means the property survives if the
// recognised set ever widens to a shape that can error.
func chainRowPredicates(preds []func(exec.Row) (expr.Value, error)) func(exec.Row) (expr.Value, error) {
	if len(preds) == 1 {
		return preds[0]
	}
	return func(row exec.Row) (expr.Value, error) {
		var last expr.Value = expr.BoolValue(true)
		for _, p := range preds {
			v, err := p(row)
			if err != nil {
				return nil, err
			}
			if !expr.IsTruthy(v) {
				return v, nil // this Filter would have dropped the row here
			}
			last = v
		}
		return last, nil
	}
}

// columnarConstList reports whether e is a list literal every element of which is a
// plain scalar constant [columnarConstValue] accepts, returning those values. An
// empty list is rejected: `x IN []` is always FALSE and is not worth a predicate.
func columnarConstList(e ast.Expression, params map[string]expr.Value, reg expr.FunctionRegistry) ([]expr.Value, bool) {
	lit, isList := e.(*ast.ListLiteral)
	if !isList || len(lit.Elements) == 0 {
		return nil, false
	}
	vals := make([]expr.Value, len(lit.Elements))
	for i, el := range lit.Elements {
		cv, isConst := columnarConstValue(el, params, reg)
		if !isConst {
			return nil, false
		}
		vals[i] = cv
	}
	return vals, true
}

// nodePropAtAnyCol reports whether e is `node.prop` on a bound NODE variable and,
// when so, returns the property key and the variable's row-schema column — which,
// under the columnar chain's chunk-column⇔row-column alignment, is also its chunk
// column. Unlike [nodePropAtCol0] it accepts any column, for the multi-column row
// shape a traversal produces.
func nodePropAtAnyCol(e ast.Expression, schema map[string]int, bopts *buildOpts) (propName string, nodeCol int, ok bool) {
	prop, isProp := e.(*ast.Property)
	if !isProp || prop.Key == "" {
		return "", 0, false
	}
	recv, isVar := prop.Receiver.(*ast.Variable)
	if !isVar {
		return "", 0, false
	}
	col, inSchema := schema[recv.Name]
	if !inSchema {
		return "", 0, false
	}
	if isNonNodeVar(recv.Name, bopts) {
		return "", 0, false
	}
	return prop.Key, col, true
}

// nodePropAtCol0 reports whether e is `node.prop` on a bound NODE variable whose
// row-schema column is 0 — the receiver shape the columnar filter unboxes — and,
// when so, returns the property key. Requiring column 0 keeps the chunk column
// (the scan's single NodeID column, always index 0) aligned with the row-schema
// column, so both the unboxed read and the boxed fallback address the same node.
func nodePropAtCol0(e ast.Expression, schema map[string]int, bopts *buildOpts) (propName string, ok bool) {
	prop, isProp := e.(*ast.Property)
	if !isProp || prop.Key == "" {
		return "", false
	}
	recv, isVar := prop.Receiver.(*ast.Variable)
	if !isVar {
		return "", false
	}
	if col, inSchema := schema[recv.Name]; !inSchema || col != 0 {
		return "", false
	}
	if isNonNodeVar(recv.Name, bopts) {
		return "", false
	}
	return prop.Key, true
}

// columnarConstValue evaluates e to a plain scalar constant [expr.Value] for the
// columnar comparison's right-hand side, or reports false. It accepts only a
// scalar literal AST node or a parameter, and only when the value is a non-null
// Integer/Float/String/Bool — a null, out-of-range integer, temporal, or list
// constant is rejected so the filter falls back to the boxed predicate for it.
func columnarConstValue(e ast.Expression, params map[string]expr.Value, reg expr.FunctionRegistry) (expr.Value, bool) {
	switch e.(type) {
	case *ast.IntLiteral, *ast.FloatLiteral, *ast.StringLiteral, *ast.BoolLiteral, *ast.Parameter:
	default:
		return nil, false
	}
	v, err := expr.Eval(e, expr.RowContext{}, params, reg)
	if err != nil || v == nil || expr.IsNull(v) {
		return nil, false
	}
	switch v.(type) {
	case expr.IntegerValue, expr.FloatValue, expr.StringValue, expr.BoolValue:
		return v, true
	}
	return nil, false
}

// compareStoredScalar decides `stored op cv` for a PRESENT stored property pv and
// a constant cv that [columnarConstValue] accepted. It decides only when both
// share the same primitive kind, reproducing the openCypher comparison with Go's
// native operators; every other pairing — cross-type numeric included, which the
// boxed path resolves with lossy promotion, and a temporal stored as a SOH-tagged
// string — is reported undecided. It is the single comparison core of the chunk
// ([typedPred.evalChunk]) and row ([typedPred.evalRow]) evaluators; it
// is generic so the chunk evaluator can pass the unboxed [lpg.PropertyScalar]
// and the row evaluator its boxed [lpg.PropertyValue] through one body.
func compareStoredScalar[P storedScalar](op string, pv P, cv expr.Value) (keep, decided bool) {
	switch c := cv.(type) {
	case expr.IntegerValue:
		if pv.Kind() != lpg.PropInt64 {
			return false, false
		}
		a, aok := pv.Int64()
		if !aok {
			return false, false
		}
		return cmpKeepOrdered(op, a, int64(c)), true
	case expr.FloatValue:
		if pv.Kind() != lpg.PropFloat64 {
			return false, false
		}
		a, aok := pv.Float64()
		if !aok {
			return false, false
		}
		return cmpKeepOrdered(op, a, float64(c)), true
	case expr.StringValue:
		if pv.Kind() != lpg.PropString {
			return false, false
		}
		s, sok := pv.String()
		if !sok {
			return false, false
		}
		if op == startsWithOp {
			// openCypher STARTS WITH over two strings is strings.HasPrefix, the
			// byte test evalStringOp applies (rmp #2246).
			return strings.HasPrefix(s, string(c)), true
		}
		return cmpKeepOrdered(op, s, string(c)), true
	case expr.BoolValue:
		if pv.Kind() != lpg.PropBool {
			return false, false
		}
		b, bok := pv.Bool()
		if !bok {
			return false, false
		}
		return cmpKeepOrdered(op, boolToInt64(b), boolToInt64(bool(c))), true
	}
	return false, false
}

// compareStoredScalars decides `a op b` for two PRESENT stored properties (rmp
// #3352): two Dates by their day counts, and two values of the same scalar kind
// — Int64, Float64, String or Bool — exactly as [compareStoredScalar] compares
// that kind with a constant. Every other pairing is undecided: cross-kind
// numerics, which the boxed path promotes; values of different kinds, which
// `=` makes FALSE and an ordering NULL (TCK Comparison1 [9], Comparison2 [3]);
// and temporals other than Date.
func compareStoredScalars(op string, a, b lpg.PropertyScalar) (keep, decided bool) {
	if ad, aDate := scalarseam.DateDays(a); aDate {
		bd, bDate := scalarseam.DateDays(b)
		if !bDate {
			return false, false
		}
		return cmpKeepOrdered(op, ad, bd), true
	}
	if a.Kind() != b.Kind() {
		return false, false
	}
	switch a.Kind() {
	case lpg.PropInt64:
		x, _ := a.Int64()
		y, _ := b.Int64()
		return cmpKeepOrdered(op, x, y), true
	case lpg.PropFloat64:
		x, _ := a.Float64()
		y, _ := b.Float64()
		return cmpKeepOrdered(op, x, y), true
	case lpg.PropString:
		x, _ := a.String()
		y, _ := b.String()
		return cmpKeepOrdered(op, x, y), true
	case lpg.PropBool:
		x, _ := a.Bool()
		y, _ := b.Bool()
		return cmpKeepOrdered(op, boolToInt64(x), boolToInt64(y)), true
	}
	return false, false
}

// storedScalar is the read surface [compareStoredScalar] needs, satisfied by
// both [lpg.PropertyValue] and [lpg.PropertyScalar].
type storedScalar interface {
	lpg.PropertyValue | lpg.PropertyScalar
	Kind() lpg.PropertyKind
	Int64() (int64, bool)
	Float64() (float64, bool)
	String() (string, bool)
	Bool() (val, ok bool)
}

// cmpKeepOrdered returns whether `a op b` holds for the openCypher comparison op,
// using Go's native ordering operators. For float64 this reproduces openCypher's
// NaN rules exactly: every ordering operator and `=` yield false with a NaN
// operand, and `<>` yields true (Go's IEEE-754 operators do the same). For int64
// and string it is the natural signed-integer / byte-lexicographic order that
// evalOrdering and Value.Equal use. Bool is compared by mapping false<true to
// 0<1 via [boolToInt64].
func cmpKeepOrdered[T int64 | float64 | string](op string, a, b T) bool {
	switch op {
	case "<":
		return a < b
	case "<=":
		return a <= b
	case ">":
		return a > b
	case ">=":
		return a >= b
	case "=":
		return a == b
	case "<>":
		return a != b
	}
	return false
}

// boolToInt64 maps false to 0 and true to 1 so booleans order false<true, the
// openCypher ordering that compareBool implements.
func boolToInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// flipComparisonOp returns the operator equivalent to op with its operands
// swapped, so `const op node.prop` can be evaluated as `node.prop flip(op) const`.
// Equality operators are symmetric. The flip is byte-safe for NaN (all ordering
// ops yield false either way) and NULL (yields NULL either way).
func flipComparisonOp(op string) string {
	switch op {
	case "<":
		return ">"
	case "<=":
		return ">="
	case ">":
		return "<"
	case ">=":
		return "<="
	default: // "=", "<>" are symmetric
		return op
	}
}

// columnarPropertyItem reports whether item is a plain scalar-property access
// `var.key` on a bound NODE variable — the shape the columnar projection path
// unboxes (#1704 P2) — and, when so, returns the input-schema column of the
// receiver and the property key.
//
// The gate is deliberately conservative so the item's built evalFn is guaranteed
// to be the general property-eval path (whose value the columnar fast path
// reproduces byte-for-byte):
//
//   - Expr is an *ast.Property with a non-empty static Key and an *ast.Variable
//     receiver.
//   - The receiver is a NODE: present in the input schema and NOT tracked as a
//     relationship (edgeVarMeta/vleRelMeta), a path (pathVarMeta/pathVarChain),
//     or a non-node scalar (scalarCols/projAliasScalarCols/aggKeyScalarCols).
//   - Neither the alias (item.Name) nor the expression string (item.Expression)
//     names an existing input-schema column, so no colliding-alias or
//     precomputed-column fast path shadows the property evaluation.
func columnarPropertyItem(item ir.ProjectionItem, inputSchema map[string]int, bopts *buildOpts) (nodeCol int, propName string, ok bool) {
	prop, isProp := item.Expr.(*ast.Property)
	if !isProp || prop.Key == "" {
		return 0, "", false
	}
	recv, isVar := prop.Receiver.(*ast.Variable)
	if !isVar {
		return 0, "", false
	}
	col, inSchema := inputSchema[recv.Name]
	if !inSchema || isNonNodeVar(recv.Name, bopts) {
		return 0, "", false
	}
	if _, aliasShadows := inputSchema[item.Name]; aliasShadows {
		return 0, "", false
	}
	if _, exprShadows := inputSchema[item.Expression]; exprShadows && item.Expression != "" {
		return 0, "", false
	}
	return col, prop.Key, true
}

// isNonNodeVar reports whether the variable named name is known NOT to hold a
// bare node reference — a bound relationship, a VLE/path variable, or a scalar/
// aggregate column. The columnar projection reads node properties directly by
// NodeID, so it must only fire for genuine node variables.
func isNonNodeVar(name string, bopts *buildOpts) bool {
	if bopts == nil {
		return false
	}
	if _, ok := bopts.edgeVarMeta[name]; ok {
		return true
	}
	if _, ok := bopts.vleRelMeta[name]; ok {
		return true
	}
	if _, ok := bopts.pathVarMeta[name]; ok {
		return true
	}
	if _, ok := bopts.pathVarChain[name]; ok {
		return true
	}
	if _, ok := bopts.scalarCols[name]; ok {
		return true
	}
	if _, ok := bopts.projAliasScalarCols[name]; ok {
		return true
	}
	if _, ok := bopts.aggKeyScalarCols[name]; ok {
		return true
	}
	return false
}

// buildScalarPropertyFiller returns the columnar [exec.ColumnFiller] for a
// scalar-property projection `var.propName` whose receiver occupies input-row
// column nodeCol (#1704 P2). For a row whose cell is a resolvable bare NodeID it
// reads the raw property and routes it: a plain int64/float64/bool/string goes
// into the Chunk's typed column UNBOXED; everything else (temporals, lists,
// PropTime/PropBytes, an absent property) is classified by the SAME converter
// the row path uses so the boxed result is byte-identical.
//
// The classification mirrors [lpgPropToExpr] exactly: a PropTemporal is boxed to
// its native temporal value, a string stays a String, and any value
// [lpgPropToExpr] would map to [expr.Null] (an absent property, PropTime,
// PropBytes, a failed typed read) maps to NULL. Any row whose
// cell is not a resolvable bare NodeID (a LazyNodeValue, an eager/deleted
// NodeValue, a non-node integer, a NULL) falls back to the item's row-at-a-time
// eval, which is byte-identical to the pre-change path.
func buildScalarPropertyFiller(nodeCol int, propName string, g *lpg.ReadView[string, float64], fallback func(exec.Row) (expr.Value, error)) exec.ColumnFiller {
	ps := pagedOf(g)
	return func(row exec.Row, dst *exec.Chunk, col int) error {
		if nodeCol < len(row) {
			if iv, isInt := row[nodeCol].(expr.IntegerValue); isInt {
				id := graph.NodeID(iv)
				// One property-cursor read (task 3452).
				if handled, err := pagedFillScalarProperty(ps, dst, col, id, propName); err != nil || handled {
					return err
				}
			}
		}
		// Not a resolvable bare NodeID: use the row-at-a-time eval (byte-identical).
		v, err := fallback(row)
		if err != nil {
			return err
		}
		dst.PutValue(col, v)
		return nil
	}
}

// execLabelAdapter bridges labelResolverIface to the exec.labelResolver
// interface (which uses *roaring64.Bitmap). Both have identical method
// signatures; this thin wrapper avoids an import cycle.
type execLabelAdapter struct {
	labelSrc labelResolverIface
}

// ResolveLabelBitmap implements exec.labelResolver.
func (a *execLabelAdapter) ResolveLabelBitmap(name string) *roaring64.Bitmap {
	return a.labelSrc.ResolveLabelBitmap(name)
}

// ResolveLabelBitmapContext forwards the cancellable resolution (rmp #3010) when
// the underlying resolver offers it, and otherwise resolves without cancellation
// exactly as [execLabelAdapter.ResolveLabelBitmap] does.
func (a *execLabelAdapter) ResolveLabelBitmapContext(ctx context.Context, name string) (*roaring64.Bitmap, error) {
	if cr, ok := a.labelSrc.(labelBitmapContextResolver); ok {
		return cr.ResolveLabelBitmapContext(ctx, name)
	}
	return a.labelSrc.ResolveLabelBitmap(name), nil
}

// ResolveLabelsBitmapContext forwards the cancellable conjunction (rmp #3010),
// falling back as [execLabelAdapter.ResolveLabelsBitmap] does.
func (a *execLabelAdapter) ResolveLabelsBitmapContext(ctx context.Context, names []string) (*roaring64.Bitmap, error) {
	if cr, ok := a.labelSrc.(interface {
		ResolveLabelsBitmapContext(context.Context, []string) (*roaring64.Bitmap, error)
	}); ok {
		return cr.ResolveLabelsBitmapContext(ctx, names)
	}
	return a.ResolveLabelsBitmap(names), nil
}

// ResolveLabelCountAsOfContext forwards the cancellable snapshot count (rmp
// #3010), falling back as [execLabelAdapter.ResolveLabelCountAsOf] does.
func (a *execLabelAdapter) ResolveLabelCountAsOfContext(ctx context.Context, name string) (int64, bool, error) {
	if lc, ok := a.labelSrc.(interface {
		ResolveLabelCountAsOfContext(context.Context, string) (int64, bool, error)
	}); ok {
		return lc.ResolveLabelCountAsOfContext(ctx, name)
	}
	n, ok := a.ResolveLabelCountAsOf(name)
	return n, ok, nil
}

// HasLabelByID forwards the per-node label check an index-driven rewrite needs
// (rmp #2423) when the underlying resolver supports one. A resolver that does not
// reports false for the SUPPORTED flag, and the rewrite then declines rather than
// emitting candidates it cannot qualify.
func (a *execLabelAdapter) HasLabelByID(id uint64, name string) bool {
	if h, ok := a.labelSrc.(labelMembership); ok {
		return h.HasLabelByID(id, name)
	}
	return false
}

// ResolveLabelsCardinality forwards the allocation-free intersection count to the
// underlying resolver when it supports one (#2133). A resolver that does not
// reports ok == false, and the planner then declines rather than guessing.
func (a *execLabelAdapter) ResolveLabelsCardinality(names []string) (uint64, bool) {
	if lc, ok := a.labelSrc.(interface {
		ResolveLabelsCardinality([]string) (uint64, bool)
	}); ok {
		return lc.ResolveLabelsCardinality(names)
	}
	return 0, false
}

// ResolveLabelsBitmap satisfies [exec.LabelIntersectResolver] by delegating the
// k-way label AND to the underlying resolver when it supports one (#2133). A
// resolver that does not — a stub in a unit test — yields an empty bitmap, and
// the planner never selects the intersection path for it because
// [labelIntersectResolverFor] declines first.
func (a *execLabelAdapter) ResolveLabelsBitmap(names []string) *roaring64.Bitmap {
	if isect, ok := a.labelSrc.(exec.LabelIntersectResolver); ok {
		return isect.ResolveLabelsBitmap(names)
	}
	return roaring64.New()
}

// ResolveLabelCount satisfies exec's optional labelCounter fast path, delegating
// the zero-alloc label-count read to the underlying resolver when it supports
// one; otherwise it reports (0, false) so [exec.LabelCountScan] falls back to the
// bitmap-cardinality path (#2004).
func (a *execLabelAdapter) ResolveLabelCount(name string) (int64, bool) {
	if lc, ok := a.labelSrc.(interface {
		ResolveLabelCount(string) (int64, bool)
	}); ok {
		return lc.ResolveLabelCount(name)
	}
	return 0, false
}

// ResolveLabelCountAsOf forwards the always-exact snapshot count to the underlying
// resolver when it supports one (rmp #2773). A resolver that does not reports
// ok == false, and [exec.LabelCountScan] then falls back to the bitmap
// cardinality exactly as it did before.
func (a *execLabelAdapter) ResolveLabelCountAsOf(name string) (int64, bool) {
	if lc, ok := a.labelSrc.(interface {
		ResolveLabelCountAsOf(string) (int64, bool)
	}); ok {
		return lc.ResolveLabelCountAsOf(name)
	}
	return 0, false
}

// ─────────────────────────────────────────────────────────────────────────────
// RunInTx — write-aware query execution
// ─────────────────────────────────────────────────────────────────────────────

// RunInTx executes a write query against the engine's graph and returns a
// streaming [Result]. Unlike [Run], RunInTx inspects the IR plan for write
// operators; when any write operator is present it builds a mutator adapter so
// that write operators can modify the graph.
//
// RunInTx is atomic: mutations apply eagerly to the live graph as the pipeline
// runs, with the inverse of each recorded into an in-memory undo log (see
// exectx.go's "Atomicity and the undo log" section for the shared mechanism).
// If the pipeline drain returns an error, a commit-time NOT NULL constraint is
// violated, the WAL fsync fails, or the pipeline panics, the whole statement
// rolls back: the undo log replays in reverse inside the write visibility
// barrier, restoring the graph to its pre-statement state, before the barrier
// is ever released — so a concurrent snapshot reader can never
// observe a partially-applied write. Only once every check passes does the
// WAL fsync (durability before visibility), after which the undo log is
// discarded.
//
// RunInTx is safe for concurrent use (each call creates an independent
// operator tree), subject to the per-operator-tree single-goroutine constraint on write queries.
//
// # Cross-statement visibility: no read-your-own-writes (rmp #2626)
//
// RunInTx gives each statement snapshot isolation and promises nothing ACROSS
// statements; in particular it does NOT give read-your-own-writes. A statement's
// snapshot is taken at the contiguous commit frontier ([mvcc.Clock.ReadTS]),
// which cannot pass an older commit that is still in flight. A caller that
// commits through RunInTx and then reads, through [Engine.Run] or a later
// RunInTx, can therefore miss its own acknowledged commit while an earlier,
// unrelated commit is still in flight — measured at 1 to 4 of every 4,000 reads under 16
// concurrent writers (docs/mvcc-frontier-visibility.md). This DIVERGES from the
// default of PostgreSQL and InnoDB, whose snapshot carries the set of in-flight
// transactions, and of Memgraph, which reads its start timestamp under the
// engine lock: all three show a connection its own commits. A caller that must
// observe its own writes runs its statements through a [Session]
// ([Engine.NewSession]), which waits for the frontier to reach its latest commit
// before taking the next snapshot.
//
// If ctx is already cancelled or its deadline has elapsed when RunInTx is
// called, it returns promptly — before any parse, plan, or [txn.Store.Begin]
// work — with an error wrapping the context error (matchable via [errors.Is]
// against [context.Canceled] / [context.DeadlineExceeded]).
func (e *Engine) RunInTx(ctx context.Context, query string, params map[string]expr.Value) (res *Result, err error) {
	return e.runInTxSession(ctx, nil, query, params)
}

// runInTxSession is [Engine.RunInTx] optionally bound to a caller SESSION.
//
// A nil session is the engine's own sessionless contract: snapshot isolation, with
// no promise that a later call observes this commit. A non-nil session publishes the
// commit's instant onto it, which is what makes the caller's NEXT operation wait for
// the frontier to reach it (rmp #2329). See [Session].
func (e *Engine) runInTxSession(ctx context.Context, sess *lpg.Session[string, float64], query string, params map[string]expr.Value) (res *Result, err error) {
	q := beginQuery(queryAPIRunInTx)
	defer func() { q.end(res, err) }()
	return e.runInTxSessionProfiled(ctx, sess, query, params, false)
}

// runInTxSessionProfiled is [Engine.runInTxSession] with an explicit request to
// profile the statement. profile is true only for [Engine.Profile] /
// [Engine.ProfileTable] of a writing statement; a statement written with the
// PROFILE prefix is profiled whatever profile says. A profiled WRITING statement
// executes exactly as the same statement does unprofiled — one transaction, one
// commit, the same writes and counters — with the measuring wrapper installed by
// the write builder (rmp #2790).
//
// It is also where an autocommit MERGE that lost a UNIQUE creation race is re-run
// on a snapshot that sees the winner (rmp #2987); see [Engine.runInTxMergeRaceRetry].
func (e *Engine) runInTxSessionProfiled(ctx context.Context, sess *lpg.Session[string, float64], query string, params map[string]expr.Value, profile bool) (res *Result, err error) {
	defer cmetrics.Time("cypher.RunInTx").Stop()
	defer func() {
		if err != nil {
			cmetrics.IncCounter("cypher.RunInTx.errors", 1)
		}
	}()
	return e.runInTxMergeRaceRetry(ctx, sess, query, params, profile)
}

// runInTxAttempt is ONE execution of an autocommit statement as its own
// transaction: parse, plan, open, run, and commit or roll back. Everything it
// applies is either committed or rolled back before it returns, which is what
// lets [Engine.runInTxMergeRaceRetry] run it again.
func (e *Engine) runInTxAttempt(ctx context.Context, sess *lpg.Session[string, float64], query string, params map[string]expr.Value, profile bool) (res *Result, err error) {
	// A recovered panic sets err before this attempt returns, so the
	// cypher.RunInTx.errors counter in [Engine.runInTxSessionProfiled] observes
	// it. RunInTxAny delegates here, so it is covered transitively.
	defer recoverQueryPanic(&err, "cypher.RunInTx", "cypher.RunInTx.panics")
	// Honour an already-cancelled/expired context before any synchronous parse,
	// plan, or Begin work. Placed after the metrics/recover defers so a
	// cancellation is still timed and counted (cypher.RunInTx.errors)
	// consistently, but before parseAndAnalyse (and before any txn.Store.Begin)
	// so a caller that has already given up never pays for the parse and never
	// opens a write transaction. O(1) and allocation-free on the happy path.
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	if err := e.failStopped(); err != nil {
		return nil, err
	}
	// DDL queries don't require a write transaction.
	if ir.IsDDL(query) {
		return e.runDDL(ctx, query, params)
	}

	// Freeze a per-query "now" so all temporal constructors (date(), time(),
	// localtime(), datetime(), localdatetime()) observe the same instant within
	// this statement — openCypher requirement (closes Temporal10 [12] flake
	// `RETURN duration.inSeconds(localtime(), localtime())` whose two
	// localtime() calls otherwise advance by one tick).
	//
	// The registry wrapper captures the frozen time per-query and overrides
	// only the zero-argument forms of those five functions, so concurrent
	// Engine.RunInTx calls never race on the process-global statementNow
	// in funcs. (statementNow is still used by the TCK runner and standalone
	// unit tests via funcs.SetStatementNow; see cypher/funcs/now.go.)
	//
	// The instant is read HERE, at the top of the statement, and unchanged from
	// what it always was; only the wrapper that carries it is built later, once
	// the mutator adapter exists to hold it inline (rmp #2339). Nothing between
	// this point and there consults the registry.
	stmtNow := time.Now()

	entry, autoParams, err := e.parseAndAnalyseContext(ctx, query)
	params = mergeAutoParams(params, autoParams)
	if err != nil {
		return nil, err
	}
	// Sema fast-path: short-circuit scope violations before opening a tx.
	if entry.semaErr != nil {
		return nil, entry.semaErr
	}
	if entry.hintErr != nil {
		return nil, entry.hintErr
	}
	// CALL { … } IN TRANSACTIONS (rmp #3201) has its own driver, and neither
	// EXPLAIN nor PROFILE of it is supported: its plan is built in three parts at
	// three instants (see [Engine.runInTransactions]).
	if entry.inTx != nil && (profile || entry.planMode != parser.PlanModeNone) {
		return nil, errInTxPlanPrefix
	}

	// EXPLAIN / PROFILE prefix (rmp #2721). Diverted here — before the schema
	// hold, before txn.Store.Begin, and before any mutator exists — because an
	// EXPLAIN must not open a write transaction, let alone apply one. This is the
	// path RunAny takes for a prefixed WRITING statement, since its textual
	// writing-clause classifier sees the CREATE/DELETE that follows the prefix.
	//
	// A PROFILE of a WRITING statement is the exception (rmp #2790): it is NOT
	// diverted, because PROFILE executes the statement and a write executes only
	// inside a transaction. It takes the ordinary write path below with a profiler
	// installed in the write builder, so its writes apply exactly once, under the
	// same transaction, commit and Atomicity machinery as the unprefixed statement.
	if entry.planMode == parser.PlanModeProfile && entry.containsWrite {
		profile = true
	} else if entry.planMode != parser.PlanModeNone {
		return e.runPlanPrefixed(ctx, entry, params, nil)
	}
	var prof *exec.Profiler
	if profile {
		prof = exec.NewProfiler()
	}

	if err := checkParamPresence(entry.paramRefs, params); err != nil {
		return nil, err
	}
	if err := checkParamTypesCached(entry, params); err != nil {
		return nil, err
	}
	// Memory admission (rmp #3378), before the schema gate and the write
	// transaction's Begin: a statement waiting for the pool holds neither. The
	// account is returned when this call returns; a statement refused during
	// execution fails through the drain error, which rolls the write back.
	ctx, memSt, err := e.beginStmtMemory(ctx, entry)
	if err != nil {
		return nil, err
	}
	defer endStmtMemory(entry, memSt)
	if entry.inTx != nil {
		return e.runInTransactions(ctx, sess, entry, params, stmtNow)
	}

	// SHARED hold on the schema lock for the whole statement (rmp #2306). It does not
	// exclude another writer — that is the point — but it does exclude a DDL, whose
	// backfill scan and registration must not have a write land between them. See
	// [Engine.schemaMu] for the index-backfill race that measured.
	//
	// The wait is bounded by ctx (rmp #2984): a DDL holds the gate exclusively for
	// its whole backfill, and a write arriving behind it used to wait past its own
	// deadline. A refused acquisition returns here, before the store transaction is
	// opened and before any mutator exists, so it applies nothing and holds nothing.
	schemaTok, err := e.schemaGate.WeakLockCtxAuto(ctx)
	if err != nil {
		return nil, fmt.Errorf("cypher: acquire schema gate: %w", err)
	}
	defer e.schemaGate.WeakUnlock(schemaTok)

	// The paged engine runs the statement in its own storage transaction,
	// committed or rolled back as a whole, with no undo log (task 3450).
	pg := pagedGraphOf(e.g)
	if pg == nil {
		return nil, errNotPagedEngine
	}
	return e.runInTxPaged(ctx, pg, sess, entry, params, prof, stmtNow)
}

// setMutatorWriteTx hands a write adapter the transaction its statement is
// running as, so every read it makes resolves through that transaction rather
// than through the graph's ambient slot (rmp #2304).
//
// It is a type switch over the two write adapters for the same reason
// [mutatorCounters] is: those are the only mutators that carry a transaction at
// all, and a read-only mutator reaching here would have nothing to do with the
// handle. Silently ignoring anything else is therefore the correct behaviour and
// not a swallowed error.
// attachWriteProfile captures the measured plan of a PROFILED writing statement
// onto r (rmp #2790); with no profiler it does nothing.
//
// It runs immediately after r.materialize(), which has driven every operator to
// exhaustion, so the counters are final — and before the commit and any Close,
// so the capture cannot observe a torn-down tree. That is the same ordering the
// read path's [Engine.profileMaterialised] keeps.
func attachWriteProfile(r *Result, op exec.Operator, prof *exec.Profiler) {
	if prof == nil || r == nil {
		return
	}
	tree := exec.PlanTree(op)
	r.planNode = &tree
	r.planMode = parser.PlanModeProfile
}

// buildScratch is the plan-build state [Engine.execUnderBarrier] needs once per
// statement: the node walker and the label resolver the physical builder reads
// the graph through. Both are two-word values whose only per-statement content
// is the writer view, so allocating them fresh inside the bracket cost two
// mallocs per commit for nothing (rmp #2339). The write adapters carry one
// inline and hand it back through [mutatorBuildScratch].
type buildScratch struct {
	walker   lpgNodeWalker
	labelSrc lpgLabelResolver
}

// bind points the scratch at wv — this statement's writer view — and returns the
// two interfaces the builder takes. It is called once per statement, at the top
// of the bracket, before anything reads through either.
func (s *buildScratch) bind(wv *lpg.ReadView[string, float64]) (nodeWalkerIface, labelResolverIface) {
	s.walker.g = wv
	// eng stays nil: the count-estimate provider (#2083) is consulted only on
	// the read path, so the write-path resolver is deliberately lean. Assigned
	// explicitly because the scratch is REUSED across the statements of an
	// explicit transaction and must not inherit a previous statement's field.
	s.labelSrc.g, s.labelSrc.eng = wv, nil
	return &s.walker, &s.labelSrc
}

// ─────────────────────────────────────────────────────────────────────────────
// walMutatorAdapter — exec.GraphMutator backed by txn.Tx + *lpg.Graph
// ─────────────────────────────────────────────────────────────────────────────

// ─────────────────────────────────────────────────────────────────────────────
// CSR helpers for expand operators
// ─────────────────────────────────────────────────────────────────────────────

// nodeIDOrNodeValue extracts a NodeID from a row column. The slot may hold a
// raw IntegerValue (the in-pipeline encoding emitted by Expand) or a
// NodeValue (the canonical projected form), so both shapes are accepted.
// Returns (0, false) for null or any other value type.
func nodeIDOrNodeValue(v expr.Value) (uint64, bool) {
	switch x := v.(type) {
	case expr.IntegerValue:
		return uint64(int64(x)), true
	case expr.NodeValue:
		return x.ID, true
	}
	return 0, false
}

// buildShortestPath lowers an [ir.ShortestPath] to an [exec.ShortestPath] or
// [exec.AllShortestPaths] operator (rmp #1692). The operator emits ONE new
// column holding the flat alternating path list ([srcID, fwdPos0, dst0, dir0,
// …], stride [exec.VLEHopStride]); the path variable is registered in
// bopts.pathVarMeta (single segment, mirroring the VarLengthExpand case) so the
// shared [resolveHopRel] hydrator reconstructs a per-instance-typed PathValue,
// and — when the inner relationship is named — bopts.vleRelMeta so
// `relationships(p)` / `RETURN r` render a RelationshipValue per hop.
//
// When no graph is available the child is returned unchanged (the same
// degenerate fallback the VarLengthExpand case uses).
func buildShortestPath(
	p *ir.ShortestPath,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	argByTag map[uint32]*exec.Argument,
	bopts *buildOpts,
) (exec.Operator, error) {
	// Consume a whole-path predicate a WHERE Selection above this binding
	// registered for fusion (#1786). The closure is built inside
	// buildShortestPathWithPred AFTER the path column is registered in the local
	// schema, so the predicate's path-variable reference resolves to the correct
	// column; consume only when a graph is available (the operator can run the
	// exhaustive search) so the Selection knows whether its post-filter is
	// redundant.
	var predExpr ast.Expression
	if bopts != nil && p.PathVar != "" && bopts.pendingPathPred != nil {
		if pp, ok := bopts.pendingPathPred[p.PathVar]; ok {
			var g *lpg.ReadView[string, float64]
			if lw, lok := walker.(*lpgNodeWalker); lok {
				g = lw.g
			}
			if g != nil {
				predExpr = pp
				delete(bopts.pendingPathPred, p.PathVar)
				if bopts.consumedPathPred == nil {
					bopts.consumedPathPred = map[string]struct{}{}
				}
				bopts.consumedPathPred[p.PathVar] = struct{}{}
			}
		}
	}
	return buildShortestPathWithPred(p, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts, predExpr)
}

// tryBuildShortestPathWithPredicate detects a Selection whose child is a
// shortestPath()/allShortestPaths() binding and whose predicate references the
// bound path variable, and fuses the predicate INTO the operator as a whole-path
// predicate evaluated DURING the (exhaustive) search (#1786). It returns
// (op, true, nil) when the fusion applies, (nil, false, nil) when it does not
// (the caller then builds the ordinary post-filter Selection).
//
// The fusion is gated to the case the divergence describes: the predicate
// references the path variable, so the unconstrained shortest path could fail
// it while a longer satisfying path exists. A predicate that does NOT reference
// the path variable (only the endpoints, say) constrains nothing the operator
// can use, so it is left as an ordinary post-filter.
func tryBuildShortestPathWithPredicate(
	sel *ir.Selection,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	argByTag map[uint32]*exec.Argument,
	bopts *buildOpts,
) (exec.Operator, bool, error) {
	if sel.PredicateExpr == nil || bopts == nil {
		return nil, false, nil
	}
	// The path-binding operator may be the Selection's direct child OR nested in
	// the right arm of a CorrelatedApply/Apply (the common case, where an outer
	// MATCH binds the endpoints). Find the ShortestPath whose path variable the
	// predicate references.
	sp := findShortestPathForPathVar(sel.Child, sel.PredicateExpr)
	if sp == nil {
		return nil, false, nil
	}
	var g *lpg.ReadView[string, float64]
	if lw, lok := walker.(*lpgNodeWalker); lok {
		g = lw.g
	}
	if g == nil {
		return nil, false, nil
	}

	pathVar := sp.PathVar
	// Register the predicate EXPRESSION (not a closure) for fusion: the closure
	// must be built where the ShortestPath operator's own schema is in scope (the
	// inner arm of the surrounding CorrelatedApply), because that schema is where
	// the path column is registered — the outer Selection's schema indexes the
	// path variable differently. buildShortestPathWithPred builds the closure
	// against its local schema.
	if bopts.pendingPathPred == nil {
		bopts.pendingPathPred = map[string]ast.Expression{}
	}
	if bopts.consumedPathPred == nil {
		bopts.consumedPathPred = map[string]struct{}{}
	}
	bopts.pendingPathPred[pathVar] = sel.PredicateExpr

	child, err := buildOperator(sel.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
	if err != nil {
		return nil, false, err
	}
	if _, consumed := bopts.consumedPathPred[pathVar]; !consumed {
		// The ShortestPath builder did not consume the predicate (e.g. no graph
		// was available, so it returned the child unchanged). Leave the pending
		// entry cleared and fall back to the ordinary post-filter Selection.
		delete(bopts.pendingPathPred, pathVar)
		return nil, false, nil
	}
	// Predicate is now enforced inside the operator; the post-filter Selection is
	// redundant and is dropped.
	return child, true, nil
}

// findShortestPathForPathVar descends a plan looking for an [ir.ShortestPath]
// whose (non-empty) path variable is referenced by pred. It follows the
// right-arm-of-Apply chains that wrap a correlated shortestPath binding (the
// endpoints bound by an outer MATCH), as well as the direct-child case. It does
// NOT cross another Selection/Projection that could reshape the path variable.
func findShortestPathForPathVar(plan ir.LogicalPlan, pred ast.Expression) *ir.ShortestPath {
	switch n := plan.(type) {
	case *ir.ShortestPath:
		if n.PathVar != "" && exprReferencesVarName(pred, n.PathVar) {
			return n
		}
		return nil
	case *ir.Apply:
		return findShortestPathForPathVar(n.Inner, pred)
	case *ir.CorrelatedApply:
		return findShortestPathForPathVar(n.Inner, pred)
	case *ir.OptionalApply:
		return findShortestPathForPathVar(n.Inner, pred)
	}
	return nil
}

// buildShortestPathWithPred is [buildShortestPath] with an optional whole-path
// predicate expression (#1786). When predExpr is non-nil the operator runs an
// EXHAUSTIVE search returning the shortest path that SATISFIES the predicate
// (rather than the unconstrained shortest, post-filtered). The predicate closure
// is built HERE, after the path column is registered in this local schema, so
// the path-variable reference resolves to the correct column and hydrates via
// the pathVarMeta registered just below.
func buildShortestPathWithPred(
	p *ir.ShortestPath,
	walker nodeWalkerIface,
	labelSrc labelResolverIface,
	reg expr.FunctionRegistry,
	params map[string]expr.Value,
	schema map[string]int,
	idxMgr *index.Manager,
	procReg *procs.Registry,
	argByTag map[uint32]*exec.Argument,
	bopts *buildOpts,
	predExpr ast.Expression,
) (exec.Operator, error) {
	child, err := buildOperator(p.Child, walker, labelSrc, reg, params, schema, idxMgr, procReg, argByTag, bopts)
	if err != nil {
		return nil, err
	}

	srcCol := 0
	if col, ok := schema[p.FromVar]; ok {
		srcCol = col
	}
	dstCol := 0
	if col, ok := schema[p.ToVar]; ok {
		dstCol = col
	}

	// The operator appends one COLUMN: the flat alternating path list. Allocate
	// it and register the path variable's metadata against it.
	pathCol := schemaWidth(schema)
	pathKey := p.PathVar
	if pathKey == "" {
		pathKey = fmt.Sprintf("__anon_sp_%d", pathCol)
	}
	schema[pathKey] = pathCol

	if p.PathVar != "" && bopts != nil {
		if bopts.pathVarMeta == nil {
			bopts.pathVarMeta = make(map[string]pathVarInfo)
		}
		seg := pathVarSegment{listCol: pathCol}
		if len(p.RelTypes) > 0 {
			seg.edgeType = p.RelTypes[0]
			seg.acceptedTypes = append([]string(nil), p.RelTypes...)
		}
		info := pathVarInfo{listCol: seg.listCol, edgeType: seg.edgeType}
		info.segments = append(info.segments, seg)
		bopts.pathVarMeta[p.PathVar] = info
	}
	// When the inner relationship is named, render it as a list of
	// RelationshipValues over the same flat list.
	if p.RelVar != "" && bopts != nil {
		if bopts.vleRelMeta == nil {
			bopts.vleRelMeta = make(map[string]vleRelInfo)
		}
		info := vleRelInfo{listCol: pathCol}
		if len(p.RelTypes) > 0 {
			info.edgeType = p.RelTypes[0]
			info.acceptedTypes = append([]string(nil), p.RelTypes...)
		}
		bopts.vleRelMeta[p.RelVar] = info
		schema[p.RelVar] = pathCol
	}

	var g *lpg.ReadView[string, float64]
	if lw, ok := walker.(*lpgNodeWalker); ok {
		g = lw.g
	}
	if g == nil {
		return child, nil
	}

	// Build the fused whole-path predicate closure now that the path column and
	// its hydration metadata are registered in this local schema (#1786). The
	// closure snapshots the schema so a later mutation cannot shift the columns
	// it reads; it evaluates the predicate against a candidate's full output row,
	// where the path variable hydrates to a PathValue through pathVarMeta.
	//
	// The per-element conjuncts of the predicate (rmp #3315) are compiled against
	// the same schema: the node and relationship admission predicates are the
	// conjuncts themselves, evaluated on a one-element path in the path column,
	// so the operator can prune during the BFS; see
	// [splitShortestPathElemPredicates] and cypher/exec/shortest_path_elem.go.
	var (
		pathPred                    func(exec.Row) (bool, error)
		nodePred, relPred, restPred func(exec.Row) (bool, error)
	)
	if predExpr != nil {
		predSchema := newRowSchema(copySchema(schema))
		compile := func(e ast.Expression) func(exec.Row) (bool, error) {
			if e == nil {
				return nil
			}
			// Only the names e can read, each whole, on fresh slots (rmp #3326).
			plan := newRefsRowBindPlan(nil, predSchema, bopts, g, nodeRefsUseFor(bopts, e))
			return func(out exec.Row) (bool, error) {
				v, perr := evalRowPooled(e, out, plan, params, reg)
				if perr != nil {
					return false, perr
				}
				return v == expr.BoolValue(true), nil
			}
		}
		pathPred = compile(predExpr)
		split := splitShortestPathElemPredicates(predExpr, p.PathVar, p.RelVar)
		if split.node != nil || split.rel != nil {
			nodePred, relPred, restPred = compile(split.node), compile(split.rel), compile(split.rest)
		}
	}

	dir := irDirToExec(p.Direction)

	// Translate the IR's "unbounded" sentinel (math.MaxInt) to the operator's
	// no-upper-bound sentinel (0); a real maximum is passed verbatim.
	maxHops := p.MaxDepth
	if maxHops == math.MaxInt {
		maxHops = 0
	}

	// The paged engine (task 3454) searches through relationship-traversal
	// cursors, its predecessor and frontier state charged to the statement's
	// memory account.
	ps := pagedOf(g)
	if p.All {
		op := exec.NewPagedAllShortestPaths(child, ps, p.RelTypes, dir, srcCol, dstCol).
			WithHopBounds(p.MinDepth, maxHops).
			WithOptional(p.Optional)
		if pathPred != nil {
			op = op.WithPathPredicate(pathPred).WithElementPredicates(nodePred, relPred, restPred)
		}
		return op, nil
	}
	op := exec.NewPagedShortestPath(child, ps, p.RelTypes, dir, srcCol, dstCol).
		WithHopBounds(p.MinDepth, maxHops).
		WithOptional(p.Optional)
	if pathPred != nil {
		op = op.WithPathPredicate(pathPred).WithElementPredicates(nodePred, relPred, restPred)
	}
	return op, nil
}

// irDirToExec converts an IR Direction to the corresponding exec Direction.
func irDirToExec(d ir.Direction) exec.Direction {
	switch d {
	case ir.DirectionIncoming:
		return exec.DirIn
	case ir.DirectionBoth:
		return exec.DirBoth
	default:
		return exec.DirOut
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Compile-time assertions
// ─────────────────────────────────────────────────────────────────────────────

var _ nodeWalkerIface = (*lpgNodeWalker)(nil)
var _ labelResolverIface = (*lpgLabelResolver)(nil)

// tryFuseCyclicIntersect returns a fused [exec.ExpandIntersect] replacing the
// cycle-closing hop p together with the OPEN middle hop below it, or nil when the
// shape is not admitted (rmp #2157, docs/design-wcoj-cyclic-patterns.md).
//
// # Why it runs AFTER the child was built rather than intercepting the recursion
//
// The obvious implementation intercepts before recursing and builds the fused
// operator from the middle hop's own child. It was rejected: each *ir.Expand
// contributes THREE stable schema keys at schemaWidth(schema) — the source
// duplicate, the relationship and the destination — and downstream operators size
// their rows from schemaWidth. Skipping a node means replicating that bookkeeping,
// and the two hops' six keys must land in exactly the order and at exactly the
// indices the two separate passes would have produced or every downstream column
// index shifts.
//
// Letting both passes run and then discarding the middle Expand OPERATOR keeps the
// schema, the edge-variable metadata and the path-chain steps exactly as they are
// today, at the cost of one plan-time struct that is thrown away. The row layout
// then lines up by construction: the six columns
// [ExpandIntersect.buildRow] appends — mid-source, r2, c, c, r3, IntoVar — are the
// two triplets the discarded operators would have appended, in the same order.
//
// # Why the equality Selection above is left in place
//
// The translator puts an equality Selection above a cycle-closing hop, comparing
// the synthetic destination against IntoVar. The fused operator emits IntoVar
// itself in that column, so the predicate is trivially true. Leaving it is the same
// choice #2206 made for the bound-destination seek, and it keeps this change to
// operator substitution rather than plan-tree surgery.
//
// # What it declines, and why each veto is required
//
//   - The flag is off. Positive polarity: the operator is opt-in.
//   - Either hop carries a PathVar. Path reconstruction consumes the per-hop
//     (src, edge, dst) triplets, which a fused operator does not register.
//   - The child is not EXACTLY an *exec.Expand — a columnarExpand is not, and
//     declining there is what stops this recogniser from stealing shapes the
//     ChunkProducer chain would otherwise claim, a collision that has twice
//     regressed this project.
//   - Either direction is not OUT. An undirected neighbourhood is out ∪ in, which
//     is not one contiguous ordered run, so the intersection primitive does not
//     apply to it.
//   - The middle hop is itself a closing hop, or does not feed this one.
//
// # Why the child assertion unwraps first
//
// The *exec.Expand assertion runs through [exec.UnwrapProfiled], so a PROFILE build
// sees the same child an ordinary build sees. It used to run against the raw value,
// and buildOperator hands a PROFILE build's operators back behind a wrapper:
// installing a Profiler made this veto fire on EVERY shape, so PROFILE rendered
// three Expands where EXPLAIN rendered the ExpandIntersect that actually runs
// (rmp #2665). Unwrapping cannot widen what the recogniser claims — it sees through
// the profiling wrapper and nothing else, so a columnarExpand still declines. The
// discarded wrapper measured an operator this build then throws away, and the fused
// operator is instrumented by buildOperator's own wrap point on the way out, so the
// substituted node is still measured.
//
// RelCols is the MIDDLE hop's sibling set, not the closing hop's. The closing hop's
// set is the middle's plus the middle's own relationship, and that one pairing is
// enforced inside the operator as r3 != r2 — so passing the closing set would be
// redundant, and passing neither would lose the outer siblings.
func tryFuseCyclicIntersect(
	p *ir.Expand,
	child exec.Operator,
	g *lpg.ReadView[string, float64],
	schema map[string]int,
	bopts *buildOpts,
) exec.Operator {
	if bopts == nil || !bopts.cyclicIntersectEnabled {
		return nil
	}
	if p.IntoVar == "" || p.PathVar != "" || p.Direction != ir.DirectionOutgoing {
		return nil
	}
	mid, ok := p.Child.(*ir.Expand)
	if !ok {
		return nil
	}
	if mid.IntoVar != "" || mid.PathVar != "" || mid.Direction != ir.DirectionOutgoing {
		return nil
	}
	// The middle hop must be the one feeding this hop's source.
	if mid.ToVar == "" || mid.ToVar != p.FromVar {
		return nil
	}
	// The middle hop's input is the fused operator's input. On the paged engine
	// (D575) the middle hop is a plain outgoing [exec.PagedExpand].
	ps := pagedOf(g)
	if ps == nil {
		return nil
	}
	pmid, okMid := exec.UnwrapProfiled(child).(*exec.PagedExpand)
	if !okMid {
		return nil
	}
	input, ok := pmid.CyclicMidInput()
	if !ok || input == nil {
		return nil
	}
	endCol, ok := schema[p.IntoVar]
	if !ok {
		return nil
	}
	midCol, ok := schema[mid.FromVar]
	if !ok {
		return nil
	}
	// Both columns are read from the row the FUSED operator receives, which is the
	// MIDDLE hop's input row — not the row the two-Expand plan would have reached
	// this point with. The schema map, by contrast, has already been extended by
	// BOTH hops' three slots by the time this runs, so a lookup in it can hand back
	// a column that does not exist yet in the row this operator will actually read.
	//
	// The middle hop wrote its destination key at (its own base + 2), so its base —
	// which is exactly the width of the row it consumes, and therefore of the row
	// the fusion consumes — is that column minus two. mid.ToVar is guaranteed
	// non-empty by the feeds-this-hop check above, so the key is the variable's own
	// name and not a synthetic one.
	//
	// A column at or beyond that width is the #2267 defect and it is NOT a
	// theoretical one. It is reached by a cycle whose closing hop is a SELF-LOOP:
	//
	//	MATCH (a)-[r1:K]->(b)-[r2:K]->(b)
	//
	// Here IntoVar is `b`, which the middle hop itself binds — so the node the cycle
	// closes on is not in the input row at all, it is what the fused-away hop was
	// going to produce. schema[b] resolved to the middle hop's DESTINATION slot,
	// past the end of the input row; every row was then read as a malformed column
	// and skipped, and the query returned 0 rows where it must return 5.
	//
	// Declining is always safe and costs nothing but the two-Expand plan, so an
	// unresolvable shape is vetoed here rather than guessed at. This narrows what
	// the recogniser admits to shapes it can serve correctly; it widens nothing.
	midToCol, ok := schema[mid.ToVar]
	if !ok {
		return nil
	}
	inputWidth := midToCol - 2
	if midCol < 0 || midCol >= inputWidth || endCol < 0 || endCol >= inputWidth {
		return nil
	}
	var relCols []int
	for _, name := range mid.SiblingRelVars {
		if col, okCol := schema[name]; okCol {
			relCols = append(relCols, col)
		}
	}
	// Both legs' type names are resolved to tokens at Init, against the
	// statement's snapshot.
	return exec.NewPagedExpandIntersect(input, ps, &exec.PagedExpandIntersectConfig{
		MidTypes: mid.RelTypes,
		EndTypes: p.RelTypes,
		RelCols:  relCols,
		MidCol:   midCol,
		EndCol:   endCol,
	})
}
