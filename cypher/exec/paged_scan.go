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
//   - a conjunction of labels: a LabelScanCursor over the AND of the labels'
//     token-index bitsets ([kernel.LabelScanCursor.InitLabels]); only a node
//     whose bit is set for every label is rechecked, once, at the snapshot. Its
//     cost is the labels' token-index entries plus one record read per
//     surviving candidate (task 3531), where a driving scan with a per-candidate
//     test paid one record read per node of the driving label.
//
// Every form accepts an id range [from, to) (to = 0: unbounded), so disjoint
// ranges can be scanned by distinct cursors. [PagedNodeRanges] is that split
// for the morsel-parallel leaves: the id space below the kernel's node id
// high-water is cut into ranges of whole node pages, and each worker scans the
// ranges it takes with its own cursor, so no goroutine collects the scan's ids.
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
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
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
	// keep has the properties handed on with the rows ([KeepNodeProperties]), nil for none.
	keep *[]string
	// taker takes the version of each node of [PagedNodeScan.Next], which the scan has just
	// read, so that the expressions over the row need not read the node again; nil for none.
	taker nodeseam.Taker
	// test is the test that the scan makes for the filter above it, nil for none.
	test *scanTesting
	// version is that of the current node, for taker and for test. It comes from scanVersions with the first
	// row and goes back with the cursors.
	version *nodeseam.Version
	from    uint64
	to      uint64

	ctx  context.Context //nolint:containedctx // stored for the per-Next ctx check
	snap mvcc.Snapshot
	nc   *kernel.NodeCursor      // the all-nodes form
	lc   *kernel.LabelScanCursor // label and conjunction forms
	toks []uint32                // token scratch, reused across Inits
	kept *keptPlan               // of keep, those that exist as keys at this Init; nil: none
	buf  [1]expr.Value
	box  idBoxer
	rows int
	// done is set once the scan is exhausted, failed, or has nothing to emit.
	done bool
}

// scanVersions holds versions between scans: ephemeral memory without logical state.
var scanVersions = sync.Pool{New: func() any { return new(nodeseam.Version) }}

// scanTesting is a test and what the scan that makes it knows of it.
type scanTesting struct {
	// test decides on the version of each node of [PagedNodeScan.Next] before anything is done
	// for the node. toks are the tokens of its keys, resolved by Init, and state says
	// whether it decides on the rows of this initialisation ([PagedNodeScan.tests]).
	test  nodeseam.Test
	toks  []uint32
	state scanTestState
	// rejected counts the nodes that test has rejected over the life of the operator, as
	// [Filter] counts its rows, and rejectedBefore those of the earlier initialisations.
	rejected, rejectedBefore int64
}

// scanTestState is what a scan knows of its test for one initialisation.
type scanTestState uint8

const (
	testUnasked scanTestState = iota // no row was asked for yet
	testOn
	testOff
)

// NewPagedAllNodesScan returns a scan of every node visible at src's snapshot.
func NewPagedAllNodesScan(src PagedSource) *PagedNodeScan {
	return &PagedNodeScan{src: src}
}

// NewPagedLabelScan returns a scan of the nodes carrying every label of labels
// (one label: a label scan; more: a conjunction over the AND of the labels'
// token-index bitsets). labels must not be empty.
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
	if err := ctx.Err(); err != nil {
		return err
	}
	op.snap = op.src.PagedSnapshot()
	if err := op.planKept(); err != nil {
		op.done = true
		return err
	}
	if err := op.planTest(); err != nil {
		op.done = true
		return err
	}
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
	if len(toks) == 1 {
		op.lc.InitLabel(ctx, op.snap, toks[0], op.from, op.to)
	} else {
		op.lc.InitLabels(ctx, op.snap, toks, op.from, op.to)
	}
	return nil
}

// planKept resolves the properties to keep. A name that is no property key yet is left out: its
// readers ask the store, which knows no node that holds it.
func (op *PagedNodeScan) planKept() error {
	op.kept = nil
	if op.keep == nil {
		return nil
	}
	keep := *op.keep
	p := &keptPlan{keys: make([]string, 0, len(keep)), toks: make([]uint32, 0, len(keep)), snap: op.snap}
	for _, key := range keep {
		tok, ok, err := pagedToken(op.ctx, op.src.PagedTokens(), record.TokenPropKey, key)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		at, _ := slices.BinarySearch(p.toks, tok)
		p.toks, p.keys = slices.Insert(p.toks, at, tok), slices.Insert(p.keys, at, key)
	}
	if len(p.toks) > 0 {
		op.kept = p
	}
	return nil
}

// planTest resolves the keys of the test.
func (op *PagedNodeScan) planTest() error {
	t := op.test
	if t == nil {
		return nil
	}
	t.rejectedBefore, t.state, t.toks = t.rejected, testUnasked, t.toks[:0]
	for _, key := range t.test.Keys() {
		tok, ok, err := pagedToken(op.ctx, op.src.PagedTokens(), record.TokenPropKey, key)
		if err != nil {
			return err
		}
		if !ok {
			tok = 0 // no key has the token 0 (record.FirstTokenID)
		}
		t.toks = append(t.toks, tok)
	}
	return nil
}

// tests reports whether the test decides on the rows of this initialisation. The filter above
// the scan reads at the snapshot of the statement now, which a statement that writes moves on.
// What it wrote between Init and the first row, in another arm of the plan, the filter sees and
// the scan does not, so the scan then leaves every node to the filter. What it writes from then
// on comes from the rows above this scan, and the plan has an Eager between the two wherever
// such a write can change what the filter reads of a node still to come (cypher/ir,
// eagerness.go). So one look at the first row is enough.
func (op *PagedNodeScan) tests() bool {
	t := op.test
	if t == nil {
		return false
	}
	if t.state == testUnasked {
		t.state = testOff
		if op.src.PagedSnapshot() == op.snap {
			t.state = testOn
		}
	}
	return t.state == testOn
}

// propBlock returns the property block of the current node, or false when it is not at hand.
func (op *PagedNodeScan) propBlock() ([]byte, bool) {
	if op.labels == nil {
		return op.nc.PropBlock()
	}
	return op.lc.PropBlock()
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
		err := op.nc.Err()
		op.release()
		if err != nil {
			return 0, false, fmt.Errorf("exec: paged node scan: %w", err)
		}
		return 0, false, nil
	}
	if op.lc.Next() {
		return op.lc.ID(), true, nil
	}
	err := op.lc.Err()
	op.release()
	if err != nil {
		return 0, false, fmt.Errorf("exec: paged label scan: %w", err)
	}
	return 0, false, nil
}

// Next emits the next node id. It returns (false, nil) at end-of-stream.
func (op *PagedNodeScan) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	t := op.test
	if op.taker == nil && (t == nil || t.state == testOff) {
		id, ok, err := op.advance()
		return op.emit(out, id, ok, err)
	}
	if op.lc != nil {
		op.lc.ReadWhole()
	}
	for {
		id, ok, err := op.advance()
		if !ok || err != nil {
			return false, err
		}
		ok = op.readVersion()
		if ok && op.tests() && t.test.Rejects(op.version, t.toks) {
			t.rejected++
			if t.rejected%pagedScanCheckEvery == 0 {
				if err := op.ctx.Err(); err != nil {
					return false, err
				}
			}
			continue
		}
		if ok && op.taker != nil {
			op.taker.TakeScanned(id, op.snap, op.version)
		}
		return op.emit(out, id, true, nil)
	}
}

// emit gives the row of node id, or ends the scan when ok is false or err is set.
func (op *PagedNodeScan) emit(out *Row, id uint64, ok bool, err error) (bool, error) {
	if !ok || err != nil {
		return false, err
	}
	op.buf[0] = op.box.box(int64(id))
	*out = op.buf[:]
	op.rows++
	return true, nil
}

// readVersion sets version to that of the current node, or returns false when it is not whole at
// hand.
func (op *PagedNodeScan) readVersion() bool {
	if op.version == nil {
		op.version, _ = scanVersions.Get().(*nodeseam.Version)
	}
	if op.labels == nil {
		return nodeseam.NodeVersion(op.nc, op.version)
	}
	return nodeseam.ScanVersion(op.lc, op.version)
}

// NewOutputChunk returns a [Chunk] with one static integer column for the node
// ids. It implements [ChunkProducer].
func (op *PagedNodeScan) NewOutputChunk(capacity int) *Chunk {
	c := newNodeIDChunk(capacity)
	if op.keep != nil && c.kept == nil {
		c.kept = newKeptProps()
	}
	return c
}

// FillChunk appends up to maxRows more node ids, unboxed, into column 0 of dst
// and returns the number appended (0 at end-of-stream): the same ids in the
// same order as [PagedNodeScan.Next], with the properties to keep when dst takes them. It
// implements [ChunkProducer].
func (op *PagedNodeScan) FillChunk(dst *Chunk, maxRows int) (int, error) {
	if err := op.ctx.Err(); err != nil {
		return 0, err
	}
	keep := op.kept != nil && dst.kept != nil
	if keep && op.lc != nil {
		op.lc.ReadWhole()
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
		if keep {
			block, whole := op.propBlock()
			dst.kept.addBlock(dst.Len(), op.kept, block, whole)
		}
		dst.AppendInt64(0, int64(id))
		n++
	}
	op.rows += n
	return n, nil
}

// PlanName implements [PlanNamer]: the scan is named after the operator whose
// work it does, AllNodesScan or NodeByLabelScan, as Neo4j names it, so a plan
// reads the same whichever engine produced it.
func (op *PagedNodeScan) PlanName() string {
	if op.labels == nil {
		return "AllNodesScan"
	}
	return "NodeByLabelScan"
}

// PlanDetail reports the label a label scan iterates, or the labels of the
// conjunction form in the order they are ANDed, as [NodeByLabelScan.PlanDetail]
// does; an all-nodes scan has none.
func (op *PagedNodeScan) PlanDetail() string {
	return strings.Join(op.labels, "∩")
}

// nodeIDColumnProducer marks PagedNodeScan as a [NodeIDColumnProducer]: column
// 0 of its output chunk carries the raw node id of the scanned variable.
func (op *PagedNodeScan) nodeIDColumnProducer() {}

// storageAccesses reports the nodes the scan read: the rows it emitted and the nodes its test
// rejected (rmp #2761 db-hits).
func (op *PagedNodeScan) storageAccesses() int64 {
	n := int64(op.rows)
	if t := op.test; t != nil {
		n += t.rejected - t.rejectedBefore
	}
	return n
}

// rejectedByTest returns the nodes that the test of op rejected, when op is a scan that has one.
// The test is a part of the filter above the scan, so PROFILE counts these nodes as rows of the
// scan and as rows that the filter removed, as if the filter had seen them.
func rejectedByTest(op Operator) int64 {
	if scan, ok := UnwrapProfiled(op).(*PagedNodeScan); ok && scan.test != nil {
		return scan.test.rejected
	}
	return 0
}

// Close returns the cursors to the kernel's pools. The operator may be
// initialised again afterwards; it then takes fresh cursors.
func (op *PagedNodeScan) Close() error {
	op.release()
	if op.taker != nil {
		op.taker.ReleaseReads()
	}
	return nil
}

// release ends the scan and gives its cursors, with their page buffers, back. The end of
// the rows does it too: a plan can hold thousands of scans, one for each pattern of the
// statement, of which one works at a time (rmp #4048).
func (op *PagedNodeScan) release() {
	op.done = true
	if op.version != nil {
		*op.version = nodeseam.Version{} // it aliases the cursors
		scanVersions.Put(op.version)
		op.version = nil
	}
	if op.nc != nil {
		op.nc.Close()
		op.nc = nil
	}
	if op.lc != nil {
		op.lc.Close()
		op.lc = nil
	}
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

// PagedNodeRanges is the range-partitioned form of a paged node scan — every
// node, or the nodes of one label — that the morsel-parallel leaves
// ([ParallelScanProject], [ParallelAggregateScan], [ParallelCountScan]) split
// into disjoint node-id ranges, so that no goroutine collects the scan's ids:
// each worker scans the ranges it takes with a cursor of its own (task 3451).
//
// It captures the reader's snapshot when it is made — the leaf's Init, which
// is the statement stability point (gap analysis §13.7) — and then the
// kernel's node id high-water ([kernel.Kernel.NodeIDHighWater]), which bounds
// every node id that snapshot can see. Every range scan reads at that one
// snapshot, so the union of the ranges is exactly the serial scan's ids.
//
// A PagedNodeRanges is immutable after construction and safe for concurrent
// use; each [PagedNodeRanges.AppendRange] call takes and returns its own
// pooled cursor.
type PagedNodeRanges struct {
	k       *kernel.Kernel
	snap    mvcc.Snapshot
	hw      uint64
	label   uint32
	byLabel bool
}

// NewPagedNodeRanges returns the ranges of a scan of every node visible at
// src's current snapshot.
func NewPagedNodeRanges(src PagedSource) *PagedNodeRanges {
	k := src.PagedKernel()
	r := &PagedNodeRanges{k: k, snap: src.PagedSnapshot()}
	r.hw = k.NodeIDHighWater() // read after the snapshot: an upper bound for it
	return r
}

// NewPagedLabelRanges returns the ranges of a scan of the nodes carrying label
// at src's current snapshot, read through the token index (candidates
// rechecked, D9a). A label never created yields no range. It fails only when
// the label cannot be resolved.
func NewPagedLabelRanges(ctx context.Context, src PagedSource, label string) (*PagedNodeRanges, error) {
	k := src.PagedKernel()
	r := &PagedNodeRanges{k: k, snap: src.PagedSnapshot()}
	tok, ok, err := pagedToken(ctx, src.PagedTokens(), record.TokenLabel, label)
	if err != nil {
		return nil, err
	}
	if !ok {
		return r, nil // high-water 0: a label never created is carried by no node
	}
	r.label, r.byLabel = tok, true
	r.hw = k.NodeIDHighWater()
	return r, nil
}

// HighWater returns the exclusive upper bound of the node ids the ranges
// cover: every id the snapshot can see is below it.
func (r *PagedNodeRanges) HighWater() uint64 { return r.hw }

// AppendRange appends to dst, in ascending order, the ids in [from, to) of the
// nodes the scan selects at the captured snapshot, and returns the extended
// slice. An empty range (from >= to) appends nothing. The scan reads through
// the kernel's BulkRead ring and checks ctx at every page; a cursor error is
// returned wrapped, with the ids appended before it.
func (r *PagedNodeRanges) AppendRange(ctx context.Context, from, to uint64, dst []graph.NodeID) ([]graph.NodeID, error) {
	if from >= to { // also keeps to > 0, which the kernel reads as no bound
		return dst, nil
	}
	if r.byLabel {
		lc := r.k.LabelScanCursor()
		defer lc.Close()
		lc.InitLabel(ctx, r.snap, r.label, from, to)
		for lc.Next() {
			dst = append(dst, graph.NodeID(lc.ID()))
		}
		if err := lc.Err(); err != nil {
			return dst, fmt.Errorf("exec: paged label range [%d, %d): %w", from, to, err)
		}
		return dst, nil
	}
	nc := r.k.NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, r.snap, from, to)
	for nc.Next() {
		dst = append(dst, graph.NodeID(nc.ID()))
	}
	if err := nc.Err(); err != nil {
		return dst, fmt.Errorf("exec: paged node range [%d, %d): %w", from, to, err)
	}
	return dst, nil
}

// countRange returns the number of nodes [PagedNodeRanges.AppendRange] would
// append for [from, to), without buffering their ids.
func (r *PagedNodeRanges) countRange(ctx context.Context, from, to uint64) (int64, error) {
	if from >= to {
		return 0, nil
	}
	var n int64
	if r.byLabel {
		lc := r.k.LabelScanCursor()
		defer lc.Close()
		lc.InitLabel(ctx, r.snap, r.label, from, to)
		for lc.Next() {
			n++
		}
		if err := lc.Err(); err != nil {
			return n, fmt.Errorf("exec: paged label range [%d, %d): %w", from, to, err)
		}
		return n, nil
	}
	nc := r.k.NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, r.snap, from, to)
	for nc.Next() {
		n++
	}
	if err := nc.Err(); err != nil {
		return n, fmt.Errorf("exec: paged node range [%d, %d): %w", from, to, err)
	}
	return n, nil
}

// nodeRangeSource is implemented by a morsel leaf's node source when its ids
// can be scanned by disjoint id ranges ([PagedNodeRanges]). PagedNodeRanges
// returns nil (and no error) when the source cannot: an old-engine walker, or
// a morsel walker. Like [morselRebinder] the interface is unexported with an
// exported method, so the planner's source types can satisfy it. It is called
// once per leaf Init, on the goroutine that drives the leaf.
type nodeRangeSource interface {
	PagedNodeRanges(ctx context.Context) (*PagedNodeRanges, error)
}

// nodeRangeMorsels hands the ranges of a [PagedNodeRanges] to a leaf's
// workers. The id space [0, hw) is cut into consecutive ranges of span ids, a
// whole number of node pages (§5.3: id/NodeSlotsPerPage is the page), so two
// workers never scan the same page. Workers take ranges in ascending order
// through one atomic index: no lock, no channel, O(1) memory whatever hw is.
//
// A nodeRangeMorsels is safe for concurrent use by the leaf's workers.
type nodeRangeMorsels struct {
	r    *PagedNodeRanges
	span uint64
	n    uint64 // number of ranges
	next atomic.Uint64
}

// rangeMorselsOf returns the range morsels of g for a leaf of morselSize ids
// per morsel, or nil when g offers no ranges.
func rangeMorselsOf(ctx context.Context, g nodeWalker, morselSize int) (*nodeRangeMorsels, error) {
	src, ok := g.(nodeRangeSource)
	if !ok {
		return nil, nil
	}
	r, err := src.PagedNodeRanges(ctx)
	if err != nil || r == nil {
		return nil, err
	}
	size := uint64(max(morselSize, 1))
	span := (size + record.NodeSlotsPerPage - 1) / record.NodeSlotsPerPage * record.NodeSlotsPerPage
	return &nodeRangeMorsels{r: r, span: span, n: (r.hw + span - 1) / span}, nil
}

// count returns the number of ranges, for the worker budget.
func (m *nodeRangeMorsels) count() int {
	return int(min(m.n, math.MaxInt))
}

// bounds returns range i, [i·span, min((i+1)·span, hw)); i < m.n.
func (m *nodeRangeMorsels) bounds(i uint64) (from, to uint64) {
	from = i * m.span // < hw, so no overflow
	return from, min(from+m.span, m.r.hw)
}

// fill scans range i into dst[:0] and returns the ids.
func (m *nodeRangeMorsels) fill(ctx context.Context, i uint64, dst []graph.NodeID) ([]graph.NodeID, error) {
	from, to := m.bounds(i)
	return m.r.AppendRange(ctx, from, to, dst[:0])
}

// rangeFeed is one worker's view of a [nodeRangeMorsels]: its own id buffer
// (at most one range) and the next non-empty range it takes. It is owned by
// one worker goroutine.
type rangeFeed struct {
	m   *nodeRangeMorsels
	buf []graph.NodeID
}

// feed returns a worker's feed over m.
func (m *nodeRangeMorsels) feed() *rangeFeed {
	return &rangeFeed{m: m}
}

// nextMorsel takes the next range with at least one selected node, scans it
// into the feed's buffer and returns its ids and its first id (the morsel's
// scan base, see [ParallelAggregateScan]). ok is false once every range is
// taken. The ids are valid until the next call: a worker calls it only after
// its sub-plan has drained the previous morsel, and rebinds the sub-plan
// before the next Init.
func (f *rangeFeed) nextMorsel(ctx context.Context) (ids []graph.NodeID, base int64, ok bool, err error) {
	if f.buf == nil {
		f.buf = make([]graph.NodeID, 0, f.m.span)
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, false, err
		}
		i := f.m.next.Add(1) - 1
		if i >= f.m.n {
			return nil, 0, false, nil
		}
		f.buf, err = f.m.fill(ctx, i, f.buf)
		if err != nil {
			return nil, 0, false, err
		}
		if len(f.buf) > 0 {
			from, _ := f.m.bounds(i)
			return f.buf, int64(from), true, nil
		}
	}
}
