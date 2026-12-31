package exec

// paged_expand.go — single-hop expansion over the paged engine (sprint 382 task
// 3453, catalogue need N70).
//
// [PagedExpand] is the paged counterpart of [Expand] and [OptionalExpand]. It
// builds no CSR and reads no live-topology journal: for every input row it
// re-initialises one kernel.RelTraversalCursor on the row's source node, for
// the hop's direction and type set, and emits one row per relationship the
// cursor returns. The cursor merges the node's inline adjacency groups and its
// dense sub-tree (D12a) in one order — type, then OUT/LOOP/IN, then neighbour,
// then relationship id — and returns each self-loop once for an undirected hop,
// the multiplicities [Expand] emits. No TCK scenario depends on adjacency order
// (task 3389, FINDING 4256).
//
// # Expand-into
//
// When the destination is already bound ([PagedExpand.WithExpandInto]), the
// cursor is initialised with InitInto: one neighbour-range seek of an inline
// segment or of the dense tree per type (§12.10) instead of a walk of the whole
// adjacency. This also serves the closing hop of a cyclic pattern, which the old
// engine fused into [ExpandIntersect] over a CSR.
//
// # Statement stability (gap analysis §13.7)
//
// Init captures the reader's snapshot, with the transaction's current cid, from
// the [PagedSource]; every cursor of this Init reads at it. An own write is
// visible iff its cid is below the captured one, so a statement never observes
// relationships it creates after the traversal started (Halloween protection),
// and a relationship it deletes stays visible to the traversal until commit.
// This replaces the old engine's Init-time CSR freeze and journal.
//
// # Row layout
//
// input row || source id || relationship id || destination id [|| stored
// direction], exactly as [Expand]; the relationship column holds the
// relationship-record id (D6b), which every paged materialiser decodes. A row
// whose source cell is not a node is skipped, or, for an OPTIONAL expansion,
// NULL-extended.
//
// # Read-ahead
//
// The far nodes of a source are known before the operators above read them. Once the page cache
// is full, the operator hints their pages (paged_expand_ahead.go).

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/readahead"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// PagedExpandConfig configures [NewPagedExpand].
//
// A PagedExpandConfig is a plain value; the constructor copies it.
type PagedExpandConfig struct {
	// Types are the relationship type names the hop accepts; empty accepts every
	// type.
	Types []string
	// RelCols are the input-row columns holding relationships already bound by
	// sibling hops of the same pattern (cyphermorphism, openCypher 9 §3.2.2): an
	// emitted relationship must equal none of them. See [ExpandConfig.RelCols].
	RelCols []int
	// InputCol is the input-row column holding the source node.
	InputCol int
	// Direction is the hop's direction; zero means [DirOut].
	Direction Direction
	// EmitStoredDir appends the stored-orientation column; see
	// [ExpandConfig.EmitStoredDir].
	EmitStoredDir bool
	// EdgeIDUnread lets the operator emit NULL in the relationship column; see
	// [ExpandConfig.EdgeIDUnread].
	EdgeIDUnread bool
	// Optional selects OPTIONAL MATCH semantics: an input row with no admitted
	// relationship yields one row whose relationship, destination and stored
	// direction cells are NULL ([OptionalExpand]).
	Optional bool
}

// PagedExpand is a Volcano pipeline operator that expands each input row's
// source node by one hop through a kernel relationship-traversal cursor.
//
// PagedExpand is NOT safe for concurrent use; it is driven by one goroutine.
type PagedExpand struct {
	input Operator
	src   PagedSource
	cfg   PagedExpandConfig
	dir   record.Direction

	intoCol int
	// intoFilter selects the enumerate-and-filter form of expand-into: the
	// cursor walks the whole adjacency and keeps the relationships landing on
	// the bound node (EngineOptions.DisableExpandIntoSeek); intoDst is that node
	// for the current row, valid when intoOn is set.
	intoFilter bool
	intoOn     bool
	intoDst    uint64
	dstAdmit   DstAdmit
	// intoSeeks and intoSeeksRev count the bound-destination seeks of the
	// outgoing and incoming segments since the last Close, which adds them to
	// [ExpandIntoSeekCount] and [ExpandIntoSeekReverseCount], as [Expand]
	// does: one shared atomic write per operator, not per row.
	intoSeeks    uint64
	intoSeeksRev uint64

	ctx   context.Context //nolint:containedctx // stored for the per-Next ctx check
	snap  mvcc.Snapshot
	tc    *kernel.RelTraversalCursor
	types []uint32
	// noType is set when the hop names types and none of them exists: no
	// relationship can match.
	noType bool
	// cur is the relationship that step came to; aheadSrc is the read-ahead of the store, and
	// far the operator's own part of it, nil until the page cache is full.
	cur      hopRel
	aheadSrc *readahead.Source
	far      *expandFar

	inputRow Row
	pull     Row
	outBuf   []expr.Value
	srcVal   expr.Value
	srcID    uint64
	box      idBoxer
	active   bool // the cursor is positioned on the current input row's node
	emitted  bool // the current input row has produced a row

	slots    int64 // relationships read, for the db-hits cell
	rejected int64 // relationships read and discarded

	// Column-major state, used only when [NewColumnarPagedExpand] presented the
	// operator as a [ChunkProducer] (paged_expand_chunk.go). cRow is the current
	// row of the child batch cScratch, -1 from Init until the first batch.
	chunkChild  ChunkProducer
	cScratch    *Chunk
	cScratchLen int
	cRow        int
	cScanDone   bool
	ahead       *expandAhead // nil without a chunkChild
}

// NewPagedExpand returns the expansion of input's rows over src.
func NewPagedExpand(input Operator, src PagedSource, cfg PagedExpandConfig) *PagedExpand {
	if cfg.Direction == 0 {
		cfg.Direction = DirOut
	}
	return &PagedExpand{
		input:   input,
		src:     src,
		cfg:     cfg,
		dir:     pagedDirection(cfg.Direction),
		intoCol: -1,
	}
}

// WithExpandInto restricts the hop to relationships landing on the node bound
// in input column col (expand-into, #2206). A row whose cell there is not a
// node id expands to every neighbour, leaving the equality Selection above to
// decide, as [Expand.WithExpandInto] does.
func (op *PagedExpand) WithExpandInto(col int) *PagedExpand {
	op.intoCol = col
	return op
}

// WithExpandIntoSeek selects how an expand-into hop reaches the bound node: a
// neighbour-range seek (true, the default) or a walk of the whole adjacency
// filtered to it (false), as [Expand.WithExpandIntoSeek] does. Both emit the
// same rows.
func (op *PagedExpand) WithExpandIntoSeek(seek bool) *PagedExpand {
	op.intoFilter = !seek
	return op
}

// PlanDetail names the expand-into access path, as [Expand.PlanDetail] does: ""
// for an ordinary hop.
func (op *PagedExpand) PlanDetail() string {
	if op.intoCol < 0 {
		return ""
	}
	if op.intoFilter {
		return "ExpandInto filter"
	}
	return "ExpandInto seek"
}

// startCursor initialises the cursor on src, seeking dst or walking the whole
// adjacency to filter it when an expand-into node is bound (hasDst).
func (op *PagedExpand) startCursor(src, dst uint64, hasDst bool) {
	if op.tc == nil {
		op.tc = op.src.PagedKernel().RelTraversalCursor()
	}
	op.intoOn, op.intoDst = hasDst && op.intoFilter, dst
	if hasDst && !op.intoFilter {
		op.tc.InitInto(op.ctx, op.snap, src, op.dir, op.types, dst)
		if op.dir != record.Incoming {
			op.intoSeeks++
		}
		if op.dir != record.Outgoing {
			op.intoSeeksRev++
		}
		return
	}
	op.tc.Init(op.ctx, op.snap, src, op.dir, op.types)
	if op.far != nil {
		op.far.ended = false
	} else if op.intoCol < 0 && op.aheadSrc.Crowded() {
		op.far = newExpandFar(op.aheadSrc)
	}
}

// WithDstAdmit installs the far-endpoint predicate; see [DstAdmit].
func (op *PagedExpand) WithDstAdmit(fn DstAdmit) *PagedExpand {
	op.dstAdmit = fn
	return op
}

// Init captures the reader's snapshot, resolves the hop's type names and
// initialises the input.
func (op *PagedExpand) Init(ctx context.Context) error {
	op.ctx = ctx
	op.active = false
	op.emitted = false
	op.inputRow = nil
	op.noType = false
	op.cRow, op.cScratchLen, op.cScanDone = -1, 0, false
	if op.ahead != nil {
		*op.ahead = expandAhead{}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	op.snap = op.src.PagedSnapshot()
	op.endFar() // the rows it holds are of the snapshot before
	op.aheadSrc = kernelAhead(op.src.PagedKernel())
	op.types = op.types[:0]
	if len(op.cfg.Types) > 0 {
		ts := op.src.PagedTokens()
		for _, name := range op.cfg.Types {
			id, ok, err := pagedToken(ctx, ts, record.TokenRelType, name)
			if err != nil {
				return err
			}
			if ok {
				op.types = append(op.types, id)
			}
		}
		op.noType = len(op.types) == 0
	}
	return op.input.Init(ctx)
}

// Next emits the next expanded row. It returns (false, nil) at end-of-stream.
func (op *PagedExpand) Next(out *Row) (bool, error) {
	for {
		if err := op.ctx.Err(); err != nil {
			return false, err
		}
		if op.active {
			emitted, err := op.nextRel(out)
			if err != nil || emitted {
				return emitted, err
			}
			op.active = false
			if op.cfg.Optional && !op.emitted {
				op.nullRow(out)
				return true, nil
			}
		}
		row, ok, err := nextRow(op.input, &op.pull)
		if err != nil {
			return false, err
		}
		if !ok {
			op.release()
			return false, nil
		}
		if op.begin(row) {
			continue
		}
		if op.cfg.Optional {
			// The source is not a node (a NULL binding): OPTIONAL MATCH keeps the
			// row, NULL-extended.
			op.inputRow = row
			op.nullRow(out)
			return true, nil
		}
	}
}

// release gives the cursor back, with its page buffers. The end of the input does it too,
// as [PagedNodeScan.release] says.
func (op *PagedExpand) release() {
	op.endFar()
	if op.tc != nil {
		op.tc.Close()
		op.tc = nil
	}
}

// begin positions the cursor on the source node of row and reports whether the
// row carries one.
func (op *PagedExpand) begin(row Row) bool {
	if op.cfg.InputCol >= len(row) {
		return false
	}
	switch v := row[op.cfg.InputCol].(type) {
	case expr.IntegerValue:
		op.srcID = uint64(v)
	case expr.NodeValue:
		op.srcID = v.ID
	default:
		return false
	}
	op.inputRow = row
	op.srcVal = nil
	op.emitted = false
	op.active = true
	if op.noType {
		return true // nextRel reports the source exhausted at once
	}
	dst, ok := op.boundInto()
	op.startCursor(op.srcID, dst, ok)
	return true
}

// boundInto returns the node bound in the expand-into column of the current
// input row.
func (op *PagedExpand) boundInto() (uint64, bool) {
	if op.intoCol < 0 || op.intoCol >= len(op.inputRow) {
		return 0, false
	}
	cell := op.inputRow[op.intoCol]
	if iv, ok := cell.(expr.IntegerValue); ok && iv >= 0 {
		return uint64(iv), true
	}
	return intoCellNodeID(cell)
}

// nextRel emits the next admitted relationship of the current source, or
// reports that the source is exhausted.
func (op *PagedExpand) nextRel(out *Row) (bool, error) {
	if op.noType {
		return false, nil
	}
	for op.step() {
		op.slots++
		rel, other := op.cur.rel, op.cur.other
		if op.intoOn && other != op.intoDst {
			op.rejected++
			continue
		}
		if !op.passesRelMorphism(rel) {
			op.rejected++
			continue
		}
		if op.dstAdmit != nil && !op.dstAdmit(graph.NodeID(other)) {
			op.rejected++
			continue
		}
		op.buildRow(out, rel, other, op.cur.in)
		op.emitted = true
		return true, nil
	}
	if err := op.tc.Err(); err != nil {
		return false, fmt.Errorf("exec: paged expand of node %d: %w", op.srcID, err)
	}
	return false, nil
}

// passesRelMorphism reports whether rel differs from every relationship the
// sibling hops of the pattern bound in this row.
func (op *PagedExpand) passesRelMorphism(rel uint64) bool {
	for _, c := range op.cfg.RelCols {
		if c < len(op.inputRow) && relColHolds(op.inputRow[c], int64(rel)) {
			return false
		}
	}
	return true
}

// width is the number of cells the operator appends to an input row.
func (op *PagedExpand) width() int {
	if op.cfg.EmitStoredDir {
		return 4
	}
	return 3
}

// outRow returns the reusable output buffer holding a copy of the input row and
// room for the appended cells.
func (op *PagedExpand) outRow() []expr.Value {
	need := len(op.inputRow) + op.width()
	if cap(op.outBuf) < need {
		op.outBuf = make([]expr.Value, need)
	}
	op.outBuf = op.outBuf[:need]
	copy(op.outBuf, op.inputRow)
	return op.outBuf
}

// buildRow writes input || src || rel || dst [|| inverted] into out.
func (op *PagedExpand) buildRow(out *Row, rel, dst uint64, inverted bool) {
	buf := op.outRow()
	base := len(op.inputRow)
	if op.srcVal == nil {
		op.srcVal = op.box.box(int64(op.srcID))
	}
	buf[base] = op.srcVal
	if op.cfg.EdgeIDUnread {
		buf[base+1] = expr.Null
	} else {
		buf[base+1] = op.box.box(int64(rel))
	}
	buf[base+2] = op.box.box(int64(dst))
	if op.cfg.EmitStoredDir {
		buf[base+3] = expr.BoolValue(inverted)
	}
	*out = buf
}

// nullRow writes the OPTIONAL MATCH NULL extension of the current input row.
// The source cell repeats the input's source cell, as [OptionalExpand] does.
func (op *PagedExpand) nullRow(out *Row) {
	buf := op.outRow()
	base := len(op.inputRow)
	srcCell := expr.Value(expr.Null)
	if op.cfg.InputCol >= 0 && op.cfg.InputCol < len(op.inputRow) {
		srcCell = op.inputRow[op.cfg.InputCol]
	}
	buf[base] = srcCell
	for i := base + 1; i < len(buf); i++ {
		buf[i] = expr.Null
	}
	*out = buf
}

// storageAccesses reports the relationships the operator read (rmp #2761).
func (op *PagedExpand) storageAccesses() int64 { return op.slots }

// rowsRemovedByFilter reports the relationships read and then discarded by the
// cyphermorphism or far-endpoint gates (rmp #2764).
func (op *PagedExpand) rowsRemovedByFilter() int64 { return op.rejected }

// Close closes the input and returns the cursor to the kernel's pool. The
// operator may be initialised again; it then takes a fresh cursor.
func (op *PagedExpand) Close() error {
	op.active = false
	op.inputRow = nil
	op.snap = mvcc.Snapshot{} // it refers to the state of the reader, which ends
	if op.intoSeeks != 0 {
		expandIntoSeekCount.Add(op.intoSeeks)
		op.intoSeeks = 0
	}
	if op.intoSeeksRev != 0 {
		expandIntoSeekRevCount.Add(op.intoSeeksRev)
		op.intoSeeksRev = 0
	}
	op.release()
	return op.input.Close()
}
