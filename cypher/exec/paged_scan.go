package exec

// paged_scan.go — node scans and node counts over the paged engine (sprint 382
// task 3451, catalogue need N68).
//
// [PagedNodeScan] is the paged counterpart of [AllNodesScan],
// [NodeByLabelScan] and the label-conjunction form of [NodeByLabelScan]. It
// reads no in-memory Mapper and no roaring bitmap:
//
//   - all nodes: a kernel.NodeCursor scan in ascending id (= page) order. The
//     kernel scan reads through its own pagecache BulkRead ring and hints the
//     sequential prefetcher, so a scan of a store larger than the cache does not
//     evict the working set (tasks 3403, 3404);
//   - one label: a kernel.LabelScanCursor over the token index. Token entries
//     are candidates; the cursor rechecks each against the version the reader's
//     snapshot sees (D9a);
//   - a conjunction of labels: the first label (the planner orders them by
//     ascending cardinality) drives a LabelScanCursor, and every candidate is
//     rechecked for the other labels on a NodeCursor positioned at the same
//     snapshot. The kernel exposes rechecked ids, not raw 64-node bitsets, so the
//     intersection is a driving scan plus a per-candidate label test; its cost is
//     O(|smallest label|) record reads, the cost of ANDing the bitsets and
//     rechecking every surviving candidate.
//
// Every form accepts an id range [from, to) (to = 0: unbounded), so disjoint
// ranges can be scanned by distinct cursors (morsels of node-page ranges).
//
// # Statement stability
//
// Init reads the snapshot (start timestamp, own transaction, current cid) from
// the [PagedSource] and the scan reads at it until the next Init; an own write
// made after Init is not visible (gap analysis §13.7).
//
// # Allocation
//
// Cursors come from the kernel's pools in the first Init and are kept across
// re-Inits; Next and FillChunk allocate nothing in the steady state except the
// batched id boxes of the row path ([idBoxer]).

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// pagedScanCheckEvery is the row cadence of the scans' context checks between
// the kernel's own per-page checks.
const pagedScanCheckEvery = 4096

// PagedNodeScan is a Volcano leaf operator that emits one row per node of the
// paged store visible at the reader's snapshot — every node, the nodes of one
// label, or the nodes carrying every label of a conjunction — in ascending id
// order. Each row has one column, the node id as an [expr.IntegerValue], the
// layout of [AllNodesScan] and [NodeByLabelScan].
//
// PagedNodeScan is NOT safe for concurrent use; it is driven by one goroutine.
type PagedNodeScan struct {
	src    PagedSource
	labels []string // nil: every node; one: a label scan; more: a conjunction
	from   uint64
	to     uint64

	ctx  context.Context //nolint:containedctx // stored for the per-Next ctx check
	snap mvcc.Snapshot
	nc   *kernel.NodeCursor      // the scan (all nodes) or the conjunction recheck
	lc   *kernel.LabelScanCursor // label and conjunction forms
	rest []uint32                // the conjunction's labels after the driving one
	toks []uint32                // token scratch, reused across Inits
	buf  [1]expr.Value
	box  idBoxer
	rows int
	// done is set once the scan is exhausted, failed, or has nothing to emit.
	done bool
}

// NewPagedAllNodesScan returns a scan of every node visible at src's snapshot.
func NewPagedAllNodesScan(src PagedSource) *PagedNodeScan {
	return &PagedNodeScan{src: src}
}

// NewPagedLabelScan returns a scan of the nodes carrying every label of labels
// (one label: a label scan; more: a conjunction driven by labels[0], which
// should be the label with the fewest nodes). labels must not be empty.
func NewPagedLabelScan(src PagedSource, labels []string) *PagedNodeScan {
	return &PagedNodeScan{src: src, labels: labels}
}

// WithIDRange restricts the scan to the node ids in [from, to); to = 0 means
// no upper bound. It returns op so a builder can chain it.
func (op *PagedNodeScan) WithIDRange(from, to uint64) *PagedNodeScan {
	op.from, op.to = from, to
	return op
}

// Init captures the reader's snapshot and positions the scan at its start.
func (op *PagedNodeScan) Init(ctx context.Context) error {
	op.ctx = ctx
	op.rows = 0
	op.done = false
	op.rest = op.rest[:0]
	if err := ctx.Err(); err != nil {
		return err
	}
	op.snap = op.src.PagedSnapshot()
	k := op.src.PagedKernel()
	if op.labels == nil {
		if op.nc == nil {
			op.nc = k.NodeCursor()
		}
		op.nc.Scan(ctx, op.snap, op.from, op.to)
		return nil
	}
	toks, all, err := pagedTokens(ctx, op.src.PagedTokens(), record.TokenLabel, op.labels, op.toks)
	op.toks = toks
	if err != nil {
		op.done = true
		return err
	}
	if !all || len(toks) == 0 {
		op.done = true // a label never created is carried by no node
		return nil
	}
	if op.lc == nil {
		op.lc = k.LabelScanCursor()
	}
	op.lc.InitLabel(ctx, op.snap, toks[0], op.from, op.to)
	if len(toks) > 1 {
		op.rest = append(op.rest, toks[1:]...)
		if op.nc == nil {
			op.nc = k.NodeCursor()
		}
	}
	return nil
}

// advance returns the next node id of the scan, or false at its end.
func (op *PagedNodeScan) advance() (uint64, bool, error) {
	if op.done {
		return 0, false, nil
	}
	if op.labels == nil {
		if op.nc.Next() {
			return op.nc.ID(), true, nil
		}
		op.done = true
		if err := op.nc.Err(); err != nil {
			return 0, false, fmt.Errorf("exec: paged node scan: %w", err)
		}
		return 0, false, nil
	}
	for op.lc.Next() {
		id := op.lc.ID()
		if len(op.rest) == 0 {
			return id, true, nil
		}
		keep, err := op.carriesRest(id)
		if err != nil {
			op.done = true
			return 0, false, err
		}
		if keep {
			return id, true, nil
		}
	}
	op.done = true
	if err := op.lc.Err(); err != nil {
		return 0, false, fmt.Errorf("exec: paged label scan: %w", err)
	}
	return 0, false, nil
}

// carriesRest reports whether node id carries every label of the conjunction
// after the driving one, at the scan's snapshot.
func (op *PagedNodeScan) carriesRest(id uint64) (bool, error) {
	ok, err := op.nc.Single(op.ctx, op.snap, id)
	if err != nil {
		return false, fmt.Errorf("exec: paged label conjunction: %w", err)
	}
	if !ok {
		return false, nil
	}
	for _, l := range op.rest {
		has, herr := op.nc.HasLabel(l)
		if herr != nil {
			return false, fmt.Errorf("exec: paged label conjunction: %w", herr)
		}
		if !has {
			return false, nil
		}
	}
	return true, nil
}

// Next emits the next node id. It returns (false, nil) at end-of-stream.
func (op *PagedNodeScan) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	id, ok, err := op.advance()
	if !ok || err != nil {
		return false, err
	}
	op.buf[0] = op.box.box(int64(id))
	*out = op.buf[:]
	op.rows++
	return true, nil
}

// NewOutputChunk returns a [Chunk] with one static integer column for the node
// ids. It implements [ChunkProducer].
func (op *PagedNodeScan) NewOutputChunk(capacity int) *Chunk {
	return newNodeIDChunk(capacity)
}

// FillChunk appends up to maxRows more node ids, unboxed, into column 0 of dst
// and returns the number appended (0 at end-of-stream): the same ids in the
// same order as [PagedNodeScan.Next]. It implements [ChunkProducer].
func (op *PagedNodeScan) FillChunk(dst *Chunk, maxRows int) (int, error) {
	if err := op.ctx.Err(); err != nil {
		return 0, err
	}
	n := 0
	for n < maxRows {
		if n > 0 && n%pagedScanCheckEvery == 0 {
			if err := op.ctx.Err(); err != nil {
				return n, err
			}
		}
		id, ok, err := op.advance()
		if err != nil {
			return n, err
		}
		if !ok {
			break
		}
		dst.AppendInt64(0, int64(id))
		n++
	}
	op.rows += n
	return n, nil
}

// nodeIDColumnProducer marks PagedNodeScan as a [NodeIDColumnProducer]: column
// 0 of its output chunk carries the raw node id of the scanned variable.
func (op *PagedNodeScan) nodeIDColumnProducer() {}

// storageAccesses reports the rows the scan emitted, the records it read for
// them (rmp #2761 db-hits).
func (op *PagedNodeScan) storageAccesses() int64 { return int64(op.rows) }

// Close returns the cursors to the kernel's pools. The operator may be
// initialised again afterwards; it then takes fresh cursors.
func (op *PagedNodeScan) Close() error {
	op.done = true
	if op.nc != nil {
		op.nc.Close()
		op.nc = nil
	}
	if op.lc != nil {
		op.lc.Close()
		op.lc = nil
	}
	return nil
}

// PagedNodeCount is a Volcano leaf operator that emits one row holding the
// number of nodes visible at the reader's snapshot — every node, or the nodes
// of one label. The counterpart of [AllNodesCountScan] and [LabelCountScan].
//
// The answer comes from the durable count store when the counter is exact for
// the snapshot (kernel.CountCursor, D24); otherwise the counter declines and
// the operator counts through a scan at the same snapshot — the decline
// contract of rmp #2688. The scan is the parallel walk set by
// [PagedNodeCount.SetParallelWalk] when one is set (whole-graph counts only),
// and a serial cursor scan otherwise.
//
// PagedNodeCount is NOT safe for concurrent use.
type PagedNodeCount struct {
	src      PagedSource
	label    string
	hasLabel bool
	parallel func() *ParallelCountScan

	ctx     context.Context //nolint:containedctx // stored for the per-Next ctx check
	buf     [1]expr.Value
	count   int64
	hits    int64
	emitted bool
}

// NewPagedAllNodesCount returns the count of every node.
func NewPagedAllNodesCount(src PagedSource) *PagedNodeCount {
	return &PagedNodeCount{src: src}
}

// NewPagedLabelCount returns the count of the nodes carrying label.
func NewPagedLabelCount(src PagedSource, label string) *PagedNodeCount {
	return &PagedNodeCount{src: src, label: label, hasLabel: true}
}

// SetParallelWalk installs the morsel-parallel count a whole-graph count whose
// counter declined delegates to, keeping the parallel thresholds and goroutine
// bounds of [AllNodesCountScan]. It is ignored for a label count.
func (op *PagedNodeCount) SetParallelWalk(build func() *ParallelCountScan) {
	op.parallel = build
}

// Init computes the count.
func (op *PagedNodeCount) Init(ctx context.Context) error {
	op.ctx = ctx
	op.emitted = false
	if err := ctx.Err(); err != nil {
		return err
	}
	snap := op.src.PagedSnapshot()
	k := op.src.PagedKernel()
	label := count.AnyLabel
	if op.hasLabel {
		tok, ok, err := pagedToken(ctx, op.src.PagedTokens(), record.TokenLabel, op.label)
		if err != nil {
			return err
		}
		if !ok {
			op.count = 0 // a label never created is carried by no node
			return nil
		}
		label = tok
	}
	n, exact, err := k.Counts(snap, op.src.PagedCountDeltas()).Nodes(ctx, label)
	if err != nil {
		return fmt.Errorf("exec: paged node count: %w", err)
	}
	op.hits++
	if exact {
		op.count = n
		return nil
	}
	if !op.hasLabel && op.parallel != nil {
		return op.parallelWalk(ctx)
	}
	return op.scanCount(ctx, k, snap, label)
}

// scanCount counts the nodes of label (count.AnyLabel: every node) with one
// cursor scan at snap.
func (op *PagedNodeCount) scanCount(ctx context.Context, k *kernel.Kernel, snap mvcc.Snapshot, label uint32) error {
	var n int64
	if label == count.AnyLabel {
		nc := k.NodeCursor()
		defer nc.Close()
		nc.Scan(ctx, snap, 0, 0)
		for nc.Next() {
			n++
		}
		if err := nc.Err(); err != nil {
			return fmt.Errorf("exec: paged node count scan: %w", err)
		}
	} else {
		lc := k.LabelScanCursor()
		defer lc.Close()
		lc.InitLabel(ctx, snap, label, 0, 0)
		for lc.Next() {
			n++
		}
		if err := lc.Err(); err != nil {
			return fmt.Errorf("exec: paged label count scan: %w", err)
		}
	}
	op.hits += n
	op.count = n
	return nil
}

// parallelWalk counts through the installed morsel-parallel count scan.
func (op *PagedNodeCount) parallelWalk(ctx context.Context) error {
	par := op.parallel()
	var row Row
	err := par.Init(ctx)
	if err == nil {
		var ok bool
		ok, err = par.Next(&row)
		switch {
		case err != nil:
		case !ok || len(row) != 1:
			err = fmt.Errorf("exec: PagedNodeCount parallel walk emitted no count row")
		default:
			iv, isInt := row[0].(expr.IntegerValue)
			if !isInt {
				err = fmt.Errorf("exec: PagedNodeCount parallel walk emitted %T, want IntegerValue", row[0])
			} else {
				op.count = int64(iv)
			}
		}
	}
	cerr := par.Close()
	op.hits += par.storageAccesses()
	if cxErr := ctx.Err(); cxErr != nil {
		return cxErr
	}
	if err != nil {
		return err
	}
	return cerr
}

// storageAccesses reports one counter read, plus the nodes a declined count
// scanned.
func (op *PagedNodeCount) storageAccesses() int64 { return op.hits }

// Next emits the single count row, then end-of-stream.
func (op *PagedNodeCount) Next(out *Row) (bool, error) {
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

// Close releases nothing: Init holds no resource past its return.
func (op *PagedNodeCount) Close() error { return nil }
