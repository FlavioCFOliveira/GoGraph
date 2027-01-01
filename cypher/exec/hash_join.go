package exec

// hash_join.go — HashJoin operator for disconnected equi-join patterns (#1506).
//
// HashJoin is the order-insensitive, asymptotically-cheaper replacement for a
// nested-loop Apply followed by an equi-join Filter. It targets the canonical
// lowering of a disconnected multi-pattern MATCH with an equality predicate
// across the two otherwise-independent pattern parts, e.g.
//
//	MATCH (a:A), (b:B) WHERE a.x = b.y RETURN a, b
//
// which the IR builds as Selection(a.x = b.y, Apply(scanA, scanB)). The nested
// loop is O(|A|·|B|); the hash join is O(|A|+|B|).
//
// # Algorithm
//
//  1. Build phase (once, on first Next): fully drain the BUILD plan. For each
//     build row, evaluate the build-side key expression. Rows whose key is NULL
//     or NaN are DISCARDED (they can never satisfy `a.x = b.y` under openCypher
//     three-valued logic — NULL/NaN equal nothing). Surviving rows are bucketed
//     by a canonical hash of their key (see canonicalKeyHash).
//  2. Probe phase: stream the PROBE plan. For each probe row, evaluate the
//     probe-side key; skip NULL/NaN keys; look up the bucket; for every build
//     row in the bucket whose key is `=`-equal to the probe key (verified with
//     the canonical openCypher comparator, not Go ==), emit the combined row.
//
// # Output schema
//
// The emitted row is probeRow || buildRow when buildOnLeft is false, and
// buildRow || probeRow when buildOnLeft is true. The planner picks which input
// is build vs probe but ALWAYS arranges the output column order to match the
// Apply it replaces (outer || inner), so downstream column indices are
// unchanged. See NewHashJoin.
//
// # Result identity vs nested loop
//
//   - NULL / missing-property keys match nothing: identical to the `=` filter
//     (openCypher 9 §3.2, three-valued logic).
//   - NaN keys match nothing: `NaN = NaN` is false (openCypher 9 §3.4); a NaN
//     key is excluded from the build table and never matches on probe.
//   - Cross-type numeric equality: integer 1 `=` float 1.0 is TRUE, so the key
//     is canonicalised (integral floats fold to the integer hash) AND every
//     bucket hit is re-verified with expr.Value.Equal, never Go ==.
//   - Row multiset is identical to the nested loop; only emission ORDER differs,
//     which openCypher leaves unspecified absent ORDER BY. The planner guards
//     against the order-observing cases (bare LIMIT/SKIP, collect, …) before
//     ever substituting this operator.
//
// # Concurrency
//
// HashJoin is NOT safe for concurrent use. Each pipeline segment owns its own
// operator tree.
//
// # Cancellation
//
// ctx.Err() is checked at the top of every Next call and every 4096 iterations
// of the build drain.

import (
	"context"
	"errors"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// ErrHashJoinMemoryExceeded is returned by the HashJoin build phase when the
// estimated retained size of the build table exceeds the configured byte budget
// (#1841). The build table is otherwise unbounded, so without a budget a large
// build side could exhaust memory before any drain-level guard fires.
var ErrHashJoinMemoryExceeded = errors.New("exec: hash join memory cap exceeded")

// KeyFn extracts the join-key value from a row. It returns the evaluated key
// (which may be expr.Null) or an error that halts the pipeline.
type KeyFn func(row Row) (expr.Value, error)

// BuildKeyFn is a [KeyFn] for the rows of the build side that needs no memory for an integer key: it returns
// that as i, with a nil v, and any other key as v.
type BuildKeyFn func(row Row) (i int64, v expr.Value, err error)

// HashJoin is a Volcano pipeline operator that performs an order-insensitive
// equi-join between two independent (uncorrelated) plans. It replaces a
// nested-loop Apply + equi-join Filter when the planner has proven the
// substitution is result-identical and order-safe.
//
// HashJoin is NOT safe for concurrent use.
type HashJoin struct {
	build   Operator
	probe   Operator
	ctx     context.Context //nolint:containedctx // stored for per-Next ctx check
	buildFn KeyFn
	probeFn KeyFn

	buildKey BuildKeyFn // nil: buildFn
	rows     int        // of the build side, as far as the planner knows; 0 when it does not

	// The build side: its rows, column by column, and their keys.
	table joinTable
	kept  *Chunk
	boxes idBoxer // of the integers of kept that are handed on

	budget byteBudget // estimated-byte cap on the build table (#1841)

	// probe-iteration state
	probeRow Row       // the current probe row, a copy in a buffer that is used again
	matches  joinProbe // the walk over the build rows for its key
	outBuf   []expr.Value

	// buildOnLeft controls the output column order. When true the output is
	// buildRow || probeRow; when false it is probeRow || buildRow. The planner
	// sets this so the output layout matches the Apply (outer || inner) being
	// replaced regardless of which side became the build side.
	buildOnLeft bool
	built       bool
	probing     bool // probeRow is set and its matches are not all emitted
	probeEOS    bool

	// pull receives every child Next call of this operator (see nextRow), so the
	// per-row pull does not heap-allocate its receiver.
	pull Row
}

// NewHashJoin creates a HashJoin.
//   - build is the plan whose rows are fully materialised into the hash table.
//   - probe is the plan streamed against the table.
//   - buildFn / probeFn extract the join key from a build / probe row.
//   - buildOnLeft selects the output column order (see HashJoin.buildOnLeft).
//
// HashJoin takes ownership of both plans; callers must not use them afterwards.
func NewHashJoin(build, probe Operator, buildFn, probeFn KeyFn, buildOnLeft bool) *HashJoin {
	return &HashJoin{
		build:       build,
		probe:       probe,
		buildFn:     buildFn,
		probeFn:     probeFn,
		buildOnLeft: buildOnLeft,
	}
}

// WithByteBudget bounds the estimated retained size of the build table by
// maxBytes, returning [ErrHashJoinMemoryExceeded] when exceeded. The build table
// has no count cap, so this is the operator's memory bound (#1841). A
// non-positive maxBytes or nil estimateRow leaves it unbounded (prior
// behaviour). Returns op for chaining and must be called before Init.
func (op *HashJoin) WithByteBudget(maxBytes int64, estimateRow func(Row) int64) *HashJoin {
	op.budget.set(maxBytes, estimateRow)
	return op
}

// WithBuildSide tells the join what the planner knows of its build side: that it has about rows rows, 0 when
// it does not know, for which the table gets its memory at once, and key, a form of the key function that makes no
// value for an integer, or nil. Returns op for chaining and must be called before Init.
func (op *HashJoin) WithBuildSide(rows int, key BuildKeyFn) *HashJoin {
	op.rows, op.buildKey = rows, key
	return op
}

// Init initialises both child plans and resets join state.
func (op *HashJoin) Init(ctx context.Context) error {
	op.ctx = ctx
	op.table.release()
	op.kept = nil
	op.built = false
	op.probing = false
	op.probeEOS = false
	op.outBuf = op.outBuf[:0]
	op.budget.begin(ctx, memHashEntry)
	if err := op.build.Init(ctx); err != nil {
		return err
	}
	return op.probe.Init(ctx)
}

// buildTable drains the build plan and constructs the hash table. NULL and NaN
// keys are discarded (they can never satisfy the equi-join).
func (op *HashJoin) buildTable() error {
	op.table.start(op.rows)
	var iter int
	for {
		iter++
		if iter%4096 == 0 {
			if err := op.ctx.Err(); err != nil {
				return err
			}
		}
		r, ok, err := nextRow(op.build, &op.pull)
		if err != nil {
			return err
		}
		if !ok {
			break
		}
		i, key, err := op.keyOf(r)
		if err != nil {
			return err
		}
		if key != nil && isUnjoinableKey(key) {
			continue
		}
		if op.table.len() == maxJoinRows {
			return ErrHashJoinMemoryExceeded
		}
		if op.budget.charge(r) {
			return op.budget.fail(ErrHashJoinMemoryExceeded)
		}
		if key == nil {
			op.table.addInt(i)
		} else {
			op.table.add(key)
		}
		// The values are kept for the whole probe phase, and [Row]'s contract lets the build child
		// use its slice again (rmp #2702). By columns, a node id takes eight bytes and no object.
		if op.kept == nil {
			op.kept = NewDynamicChunk(max(op.rows, dynamicCommitFloor), len(r))
		}
		for j, v := range r {
			op.kept.PutValue(j, v)
		}
	}
	op.table.link()
	op.built = true
	return nil
}

// keyOf returns the key of a build row as [BuildKeyFn] does.
func (op *HashJoin) keyOf(r Row) (i int64, key expr.Value, err error) {
	if op.buildKey != nil {
		return op.buildKey(r)
	}
	if key, err = op.buildFn(r); key == nil && err == nil {
		key = expr.Null
	}
	return 0, key, err
}

// Next advances the hash join.
func (op *HashJoin) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	if !op.built {
		if err := op.buildTable(); err != nil {
			return false, err
		}
	}

	for {
		if err := op.ctx.Err(); err != nil {
			return false, err
		}

		// Emit the matches of the current probe row.
		if op.probing {
			if row, ok := op.table.next(&op.matches); ok {
				op.emit(out, row)
				return true, nil
			}
			op.probing = false
		}

		if op.probeEOS {
			return false, nil
		}

		// Pull the next probe row.
		pr, ok, err := nextRow(op.probe, &op.pull)
		if err != nil {
			return false, err
		}
		if !ok {
			op.probeEOS = true
			return false, nil
		}
		key, err := op.probeFn(pr)
		if err != nil {
			return false, err
		}
		if isUnjoinableKey(key) {
			// NULL/NaN probe key matches nothing — skip without a table lookup.
			continue
		}
		// The row is read again for each of its matches, over many calls of Next, so it is copied,
		// into a buffer that serves every probe row (rmp #2702).
		op.probeRow = append(op.probeRow[:0], pr...)
		op.matches = op.table.probe(key)
		op.probing = true
	}
}

// emit writes the combined output row honouring buildOnLeft so the column order
// matches the Apply being replaced.
func (op *HashJoin) emit(out *Row, row int) {
	width := op.kept.NumCols()
	need := len(op.probeRow) + width
	if cap(op.outBuf) < need {
		op.outBuf = make([]expr.Value, need)
	}
	op.outBuf = op.outBuf[:need]
	build, probe := op.outBuf[len(op.probeRow):], op.outBuf
	if op.buildOnLeft {
		build, probe = op.outBuf[:width], op.outBuf[width:]
	}
	copy(probe, op.probeRow)
	for j := range width {
		build[j] = op.kept.boxCell(j, row, &op.boxes)
	}
	*out = op.outBuf
}

// Close releases the hash table and closes both child plans.
func (op *HashJoin) Close() error {
	buildErr := op.build.Close()
	probeErr := op.probe.Close()
	op.table.release()
	op.kept = nil
	op.boxes = idBoxer{}
	op.matches = joinProbe{}
	op.probeRow = nil
	op.outBuf = nil
	op.budget.end()
	if buildErr != nil {
		return buildErr
	}
	return probeErr
}

// isUnjoinableKey reports whether a join key can never satisfy `a.x = b.y` and
// must therefore be excluded from the hash table / produce no probe match.
// This is exactly the set of values for which `key = anything` is never TRUE:
//   - NULL (and missing properties, which evaluate to NULL),
//   - NaN (scalar float NaN; NaN = NaN is false per openCypher 9 §3.4).
//
// Mixed-type non-numeric values are NOT excluded here: they simply land in their
// own buckets and fail the per-bucket Equal check against a different type, so
// they never over-match (string "1" never equals integer 1).
func isUnjoinableKey(v expr.Value) bool {
	if expr.IsNull(v) {
		return true
	}
	if f, ok := v.(expr.FloatValue); ok && math.IsNaN(float64(f)) {
		return true
	}
	return false
}

// canonicalKeyHash returns a hash that is identical for any two values that
// openCypher `=` treats as equal. The decisive case is cross-type numeric
// equality: integer 1 and float 1.0 are equal, but their default Value.Hash()
// implementations diverge (the integer folds its int bits, the float folds
// its IEEE-754 bits).
//
// Delegates to [expr.EquivalentHash] rather than reimplementing the
// cross-type fold independently: an earlier, independent version of this
// function converted an integral float to an int64 and hashed THAT (folding
// int64 bits), the opposite direction from EquivalentHash, which routes an
// integer through the float64 domain — so the two hash domains disagreed for
// an EQUAL cross-type pair whose Value.Hash implementations diverge, e.g.
// integer 1 and float 1.0. That mismatch silently dropped a matching row from
// the join output — a bucket miss is indistinguishable from "no match" to a
// caller, so the failure was never an error, just a wrong (too-small) result
// (rmp #1865). Note that expr.Value.Equal's cross-type numeric comparison is
// EXACT: values ≥ 2^53 that share a float64 image but are unequal (e.g. int
// 2^53+1 vs float 2^53.0) simply share a bucket here and are correctly
// separated by the per-bucket Equal check (line ~224), never over-matched.
//
// EquivalentHash's contract — Equivalent(a,b) ⟹ same hash — is safe to reuse
// here even though HashJoin's own equality semantics are Equal (`=`), not
// Equivalent: EquivalentHash's Equivalent-specific behaviour (NaN≡NaN,
// null≡null) only differs from Equal for a NaN or null operand, and both are
// unconditionally excluded from the build table before canonicalKeyHash is
// ever called (see the package doc's Algorithm section) — so within
// canonicalKeyHash's actual input domain, Equivalent(a,b) and
// IsTruthy(a.Equal(b)) coincide for every type, making EquivalentHash a
// correct (and now single-source-of-truth) hash for HashJoin's bucketing too.
//
// Callers MUST still verify a bucket hit with expr.Value.Equal — the hash only
// guarantees equal values collide, never that colliding values are equal.
func canonicalKeyHash(v expr.Value) uint64 {
	return expr.EquivalentHash(v)
}
