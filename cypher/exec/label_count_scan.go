package exec

// label_count_scan.go — LabelCountScan operator (#2004).
//
// LabelCountScan is a leaf operator specialised for the single shape a direct
// count read can serve while staying BIT-IDENTICAL to the serial
// NodeByLabelScan + EagerAggregation pipeline: a group-by-less count(*) /
// count(<scan-var>) over a bare single-label node scan. It emits exactly one row
// carrying the number of live nodes that carry the label, read straight from the
// label index in O(number-of-roaring-containers) — without materialising or
// iterating the per-node bitmap the serial scan walks.
//
// # Why the direct read equals the serial count
//
// The serial pipeline for `MATCH (p:Label) RETURN count(*)` is
// EagerAggregation(count) over [NodeByLabelScan]. NodeByLabelScan emits exactly
// one row per NodeID in ResolveLabelBitmap(Label), with NO liveness re-filter
// (deleted nodes are stripped from the label bitmap at delete time, so the
// bitmap holds only live nodes). Hence the serial scan produces exactly
// ResolveLabelBitmap(Label).GetCardinality() rows. count(*) counts rows;
// count(<scan-var>) counts non-null bindings, and every row of a bare label scan
// binds a non-null node — so both equal that same cardinality. LabelCountScan
// reads that cardinality directly, so its single output row is bit-identical to
// what the serial aggregation would compute.
//
// # Why this shape only
//
// The planner (tryBuildLabelCountScan) routes here only when the aggregate is a
// non-DISTINCT count with an empty argument (count(*)) or the bare scan variable
// (count(p)), there is no grouping key, and the child is a BARE
// [github.com/FlavioCFOliveira/GoGraph/cypher/ir.NodeByLabelScan] — which the IR
// translator emits only for a pure single-label pattern with no inline property
// filter and no WHERE (extra labels, property maps, and WHERE each wrap the scan
// in a Selection, so the child is then not a bare scan and the fast path
// declines). count(p.prop) counts non-null p.prop (a different result),
// count(DISTINCT p) changes the result, and any Selection between the scan and
// the aggregate changes which rows are counted; all of these decline to the
// serial path.
//
// # Bounded resources
//
// No goroutines, no channels, no per-node allocation. The count is read once in
// Init; Next emits a single row from a fixed backing buffer.
//
// # Db-hits
//
// Every Init makes ONE count read and is charged one db-hit for it, whichever of
// the three arms below answers — see [LabelCountScan.storageAccesses] (rmp #2789).
//
// # Concurrency contract
//
// LabelCountScan is NOT safe for concurrent use (the caller drives
// Init/Next/Close from a single goroutine). Init reads the label index, which is
// internally synchronised.
//
// It used to say that the read-path driver "holds the graph's visibility barrier
// across the whole query, so the count reflects a consistent snapshot". THAT HAS
// BEEN FALSE SINCE rmp #2344, which removed the barrier from reads entirely: a
// read now takes no barrier at all, and what makes the count consistent is the
// query's PINNED SNAPSHOT together with the resolver honouring it.
//
// The distinction is not academic. rmp #2688 was exactly a count that did NOT
// honour the snapshot — the in-memory engine's exact label count sampled its staleness gate
// before reading the cardinality and never re-checked, so a write landing across
// the two was reported as exact for a snapshot that predated it. A reader
// reasoning from the deleted sentence would have concluded this operator was
// safe by construction and looked elsewhere. Consistency here is a property the
// RESOLVER MUST UPHOLD, not one this operator inherits from a barrier.

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// labelCounter is an optional fast path a [labelResolver] may implement to
// report a label's live node count directly, without materialising a bitmap.
// The live LPG resolver implements it (backed by the label index's O(1)
// cardinality); resolvers that do not are handled by LabelCountScan's
// bitmap-cardinality fallback.
type labelCounter interface {
	// ResolveLabelCount returns the number of live nodes carrying name. ok is
	// false when the resolver cannot answer directly (the caller then falls back
	// to ResolveLabelBitmap). An unknown label yields (0, true).
	ResolveLabelCount(name string) (int64, bool)
}

// labelCounterAsOf is the second optional fast path a [labelResolver] may
// implement: the label's live node count AS OF the resolver's snapshot, always
// exactly and without materialising a bitmap.
//
// It is consulted only when [labelCounter] DECLINES, and it exists because that
// decline used to cost a whole bitmap clone (rmp #2773). The live LPG resolver's
// exact-or-nothing count gates on a GLOBAL "is any MVCC history live" flag, while
// the bitmap it fell back to gates on a PER-LABEL one — so in the state where
// history is live on some other label, the fallback cloned the bitmap and then
// returned it uncorrected, purely to read its cardinality. Measured on the
// read-path gate's fixture: 32 allocations against 20 for one cache-hit execution
// of `MATCH (n:N) RETURN count(n) AS c`, flat from 1 to 1000 live records.
//
// ok is false only for a resolver that cannot answer at all; the caller then
// falls back to ResolveLabelBitmap as before.
type labelCounterAsOf interface {
	ResolveLabelCountAsOf(name string) (int64, bool)
}

// labelCounterAsOfContext is the cancellable form of [labelCounterAsOf] (rmp
// #3010): the same count, or ctx's error when the statement is cancelled while
// the count's MVCC correction runs. On error the count is meaningless.
type labelCounterAsOfContext interface {
	ResolveLabelCountAsOfContext(ctx context.Context, name string) (int64, bool, error)
}

// LabelCountScan is a Volcano leaf operator that computes a group-by-less count
// over a bare single-label node scan by reading the label's live-node count
// directly. It emits exactly one row with a single [expr.IntegerValue] column
// carrying that count.
//
// LabelCountScan is NOT safe for concurrent use.
type LabelCountScan struct {
	src labelResolver
	ctx context.Context //nolint:containedctx // stored for the per-Next ctx check
	// buf is inline in the struct and is never re-allocated. It is not
	// allocation-free end to end: storing the count into it in Next is an
	// interface conversion, which boxes 8 bytes once per query for a count
	// >= 256 — see scan_label.go's "Per-row allocation" section for the same
	// mechanism paid per ROW there. Once per query is the point of this operator.
	buf   [1]expr.Value
	label string
	count int64
	// reads is the db-hits figure: the count reads Init has made over this
	// operator's whole lifetime, one per Init.
	reads   int64
	emitted bool
}

// NewLabelCountScan creates a LabelCountScan that counts the nodes carrying
// label via src.
func NewLabelCountScan(label string, src labelResolver) *LabelCountScan {
	return &LabelCountScan{label: label, src: src}
}

// Init reads the label's live-node count once, preferring in order: the
// zero-alloc exact-or-nothing direct count ([labelCounter]), the always-exact
// snapshot count ([labelCounterAsOf]), and finally the cardinality of the
// resolved bitmap. All three yield the same value; they differ only in what they
// allocate to produce it.
func (op *LabelCountScan) Init(ctx context.Context) error {
	op.ctx = ctx
	op.emitted = false
	if err := ctx.Err(); err != nil {
		return err
	}
	// One count read, whichever arm below answers it (rmp #2789).
	op.reads++
	if lc, ok := op.src.(labelCounter); ok {
		if n, ok := lc.ResolveLabelCount(op.label); ok {
			op.count = n
			return nil
		}
	}
	// The exact-or-nothing count declined. Before reaching for a bitmap, ask for
	// the snapshot-aware count, which answers the same number and allocates
	// nothing unless a correction is genuinely owed (rmp #2773).
	switch lc := op.src.(type) {
	case labelCounterAsOfContext:
		n, ok, err := lc.ResolveLabelCountAsOfContext(ctx, op.label)
		if err != nil {
			return err
		}
		if ok {
			op.count = n
			return nil
		}
	case labelCounterAsOf:
		if n, ok := lc.ResolveLabelCountAsOf(op.label); ok {
			op.count = n
			return nil
		}
	}
	// Fallback: materialise the bitmap and read its cardinality. Identical
	// result, one bitmap allocation instead of the zero-alloc direct count.
	op.count = int64(op.src.ResolveLabelBitmap(op.label).GetCardinality())
	return nil
}

// storageAccesses reports one db-hit per count read Init has made. It implements
// the storageAccessCounter marker in profile.go, so PROFILE renders a MEASURED
// figure here instead of the "?" this operator printed until rmp #2789.
//
// # The unit is the count READ, not the arm that answered it
//
// rmp #2777 left this cell "?" because the resolver reports only (count, ok): the
// operator cannot tell whether the maintained counter answered or the resolver
// resolved a filtered bitmap behind it. That matters only if the charge depends on
// the arm. It does not, by user decision D4, adopted once the incumbent's source
// confirmed the same unit: Neo4j 5.26.0 charges ONE db-hit per
// nodeCountByCountStore call
// (community/cypher/interpreted-runtime/…/interpreted/DelegatingQueryContext.scala:596
// wraps it in singleDbHit; …/interpreted/profiler/Profiler.scala:208-215 counts
// that once), whatever the kernel does to answer it under transaction state.
// NodeCountFromCountStorePipe.scala:50 makes one such call per label. This leaf
// counts one label, so it makes one read per Init.
//
// # Cost when PROFILE is off
//
// One integer add per Init, never per record.
//
// Init does NOT reset it, which is [storageAccessCounter]'s documented contract.
func (op *LabelCountScan) storageAccesses() int64 { return op.reads }

// Next emits the single count row on its first call and reports end-of-stream
// thereafter.
func (op *LabelCountScan) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	if op.emitted {
		return false, nil
	}
	op.emitted = true
	op.buf[0] = expr.IntegerValue(op.count)
	*out = op.buf[:]
	return true, nil
}

// Close releases resources held by the operator. LabelCountScan holds none, so
// Close is a no-op and is safe to call whether or not Next was ever called.
func (op *LabelCountScan) Close() error { return nil }
