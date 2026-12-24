package exec

// paged_expand_intersect.go — the fused cyclic expand on the paged engine
// (D575), the paged counterpart of [ExpandIntersect].
//
// A cycle (a)-[r1]->(b)-[r2]->(c)-[r3]->(a) planned as two Expands walks every
// out-relationship b→c and, per c, seeks c's out-relationships for one landing
// on a. The fused operator computes the same rows from the two ends: for each
// input row it collects a's in-relationships of the closing types once — the
// candidate set N_in(a), keyed by neighbour — and then walks b's
// out-relationships of the middle types, emitting for each b→c every collected
// c→a. A candidate c that does not close the cycle costs one binary search
// instead of a cursor initialisation, and no row is built for it.
//
// # Equality with the two-Expand plan
//
// Both legs read kernel relationship-traversal cursors at the snapshot Init
// captures, as [PagedExpand] does, so they see the same relationships. The
// closing hop c→a of the two-Expand plan reads c's OUT and LOOP segments
// restricted to neighbour a; the fused operator reads a's LOOP and IN segments,
// whose entries are exactly those relationships (a relationship stored c→a is
// an IN entry of a with neighbour c; a self-loop of a is a LOOP entry of a with
// neighbour a, returned once per directed traversal). Cyphermorphism is the
// middle hop's sibling set for r2, and that set plus r2 for r3, which is the
// closing hop's set. The rows come in the same order: by r2, then by the type and
// the id of r3.
//
// # Row layout
//
// input row || b || r2 || c || c || r3 || a — the six cells the two fused
// Expands append, in their order, as [ExpandIntersect] emits them.

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// PagedExpandIntersectConfig configures [NewPagedExpandIntersect].
//
// A PagedExpandIntersectConfig is a plain value; the constructor copies it.
type PagedExpandIntersectConfig struct {
	// MidTypes and EndTypes are the relationship type names the middle (b→c)
	// and closing (c→a) hops accept; empty accepts every type.
	MidTypes []string
	EndTypes []string
	// RelCols are the input-row columns holding relationships bound by the
	// middle hop's sibling patterns; see [ExpandIntersectConfig.RelCols].
	RelCols []int
	// MidCol is the input-row column holding b; EndCol the one holding a.
	MidCol int
	EndCol int
}

// pagedEnd is one closing-leg candidate: a relationship c→a by its neighbour c.
type pagedEnd struct {
	nbr uint64
	rel uint64
}

// PagedExpandIntersect fuses a cycle's open middle hop and its closing hop over
// the paged engine.
//
// PagedExpandIntersect is NOT safe for concurrent use; it is driven by one
// goroutine.
type PagedExpandIntersect struct {
	input Operator
	src   PagedSource
	cfg   PagedExpandIntersectConfig

	ctx                context.Context //nolint:containedctx // stored for the per-Next ctx check, as PagedExpand does
	snap               mvcc.Snapshot
	out, in            *kernel.RelTraversalCursor
	midTypes, endTypes []uint32
	// noMatch is set when a leg names types none of which exists.
	noMatch bool

	ends     []pagedEnd // N_in(a) of the current row, sorted by nbr; see collectEnds
	inputRow Row
	pull     Row
	outBuf   []expr.Value
	box      idBoxer

	bID, aID      uint64
	haveInput     bool
	haveR2        bool
	cID, r2       uint64
	r3Pos, r3End  int
	done          bool
	slots, reject int64
}

// NewPagedExpandIntersect returns the fused cyclic expand of input's rows over
// src. cfg is copied; a nil cfg is the zero configuration.
func NewPagedExpandIntersect(input Operator, src PagedSource, cfg *PagedExpandIntersectConfig) *PagedExpandIntersect {
	op := &PagedExpandIntersect{input: input, src: src}
	if cfg != nil {
		op.cfg = *cfg
	}
	return op
}

// Init captures the reader's snapshot, resolves both legs' type names and
// initialises the input. It resets every cursor, so the operator may be
// re-executed (a correlated Apply initialises it once per outer row).
func (op *PagedExpandIntersect) Init(ctx context.Context) error {
	op.ctx = ctx
	op.done, op.haveInput, op.haveR2, op.noMatch = false, false, false, false
	op.inputRow = nil
	if err := ctx.Err(); err != nil {
		return err
	}
	op.snap = op.src.PagedSnapshot()
	k := op.src.PagedKernel()
	if op.out == nil {
		op.out = k.RelTraversalCursor()
	}
	if op.in == nil {
		op.in = k.RelTraversalCursor()
	}
	var err error
	if op.midTypes, err = op.resolveTypes(ctx, op.midTypes[:0], op.cfg.MidTypes); err != nil {
		return err
	}
	if op.endTypes, err = op.resolveTypes(ctx, op.endTypes[:0], op.cfg.EndTypes); err != nil {
		return err
	}
	if err := op.input.Init(ctx); err != nil {
		return err
	}
	cmetrics.IncCounter(MetricExpandIntersectEngaged, 1)
	return nil
}

// resolveTypes appends the tokens of names to dst. A leg that names types none
// of which exists sets noMatch: no relationship can match it.
func (op *PagedExpandIntersect) resolveTypes(ctx context.Context, dst []uint32, names []string) ([]uint32, error) {
	if len(names) == 0 {
		return dst, nil
	}
	ts := op.src.PagedTokens()
	for _, name := range names {
		id, ok, err := pagedToken(ctx, ts, record.TokenRelType, name)
		if err != nil {
			return dst, err
		}
		if ok {
			dst = append(dst, id)
		}
	}
	if len(dst) == 0 {
		op.noMatch = true
	}
	return dst, nil
}

// Next emits the next row. It returns (false, nil) at end-of-stream.
func (op *PagedExpandIntersect) Next(out *Row) (bool, error) {
	if op.done {
		return false, nil
	}
	for {
		if err := op.ctx.Err(); err != nil {
			return false, err
		}
		if !op.haveInput {
			ok, err := op.loadInput()
			if err != nil {
				return false, err
			}
			if !ok {
				op.done = true
				return false, nil
			}
		}
		if op.haveR2 {
			for op.r3Pos < op.r3End {
				e := op.ends[op.r3Pos]
				op.r3Pos++
				if e.rel == op.r2 || !op.passesRelMorphism(e.rel) {
					op.reject++
					continue
				}
				op.buildRow(out, e.rel)
				return true, nil
			}
			op.haveR2 = false
		}
		if !op.out.Next() {
			if err := op.out.Err(); err != nil {
				return false, fmt.Errorf("exec: paged cyclic expand of node %d: %w", op.bID, err)
			}
			op.haveInput = false
			continue
		}
		op.slots++
		c, r2 := op.out.Other(), op.out.RelID()
		if !op.passesRelMorphism(r2) {
			op.reject++
			continue
		}
		lo, _ := slices.BinarySearchFunc(op.ends, c, func(e pagedEnd, t uint64) int { return cmp.Compare(e.nbr, t) })
		hi := lo
		for hi < len(op.ends) && op.ends[hi].nbr == c {
			hi++
		}
		if lo == hi {
			op.reject++ // c does not close the cycle
			continue
		}
		op.cID, op.r2, op.r3Pos, op.r3End, op.haveR2 = c, r2, lo, hi, true
	}
}

// loadInput pulls input rows until one whose b and a are nodes and whose a has
// at least one closing-leg relationship, collects that set and starts b's
// middle-leg cursor. It returns false at end-of-stream.
func (op *PagedExpandIntersect) loadInput() (bool, error) {
	for {
		row, ok, err := nextRow(op.input, &op.pull)
		if err != nil || !ok {
			return false, err
		}
		if op.noMatch {
			continue
		}
		b, okB := cellNodeID(row, op.cfg.MidCol)
		a, okA := cellNodeID(row, op.cfg.EndCol)
		if !okB || !okA {
			continue
		}
		if err := op.collectEnds(a); err != nil {
			return false, err
		}
		if len(op.ends) == 0 {
			continue
		}
		op.inputRow, op.bID, op.aID = row, b, a
		op.out.Init(op.ctx, op.snap, b, record.Outgoing, op.midTypes)
		op.haveInput, op.haveR2 = true, false
		return true, nil
	}
}

// collectEnds reads a's in-relationships of the closing types into ends, sorted
// by neighbour and, for one neighbour, in the order the cursor returns them.
func (op *PagedExpandIntersect) collectEnds(a uint64) error {
	op.ends = op.ends[:0]
	op.in.Init(op.ctx, op.snap, a, record.Incoming, op.endTypes)
	for op.in.Next() {
		op.slots++
		op.ends = append(op.ends, pagedEnd{nbr: op.in.Other(), rel: op.in.RelID()})
	}
	if err := op.in.Err(); err != nil {
		return fmt.Errorf("exec: paged cyclic expand of node %d: %w", a, err)
	}
	// The cursor orders by type, then segment, then neighbour, then relationship
	// id: one type's IN run is sorted by neighbour, but LOOP entries and further
	// types interleave. The sort is stable because the relationships c→a, which
	// share a segment, must stay in the order of type and id: the closing hop the
	// operator replaces reads them from c in that order (rmp #3821).
	byNbr := func(x, y pagedEnd) int { return cmp.Compare(x.nbr, y.nbr) }
	if !slices.IsSortedFunc(op.ends, byNbr) {
		slices.SortStableFunc(op.ends, byNbr)
	}
	return nil
}

// cellNodeID reads a node id from row column col, accepting every node
// representation [nodeIDFromValue] accepts.
func cellNodeID(row Row, col int) (uint64, bool) {
	if col < 0 || col >= len(row) {
		return 0, false
	}
	id, ok := nodeIDFromValue(row[col])
	return uint64(id), ok
}

// passesRelMorphism reports whether rel differs from every sibling relationship
// of the current input row.
func (op *PagedExpandIntersect) passesRelMorphism(rel uint64) bool {
	for _, col := range op.cfg.RelCols {
		if col < len(op.inputRow) && relColHolds(op.inputRow[col], int64(rel)) {
			return false
		}
	}
	return true
}

// buildRow writes input || b || r2 || c || c || r3 || a into out.
func (op *PagedExpandIntersect) buildRow(out *Row, r3 uint64) {
	need := len(op.inputRow) + 6
	if cap(op.outBuf) < need {
		op.outBuf = make([]expr.Value, need)
	}
	buf := op.outBuf[:need]
	copy(buf, op.inputRow)
	base := len(op.inputRow)
	c := op.box.box(int64(op.cID))
	buf[base] = op.box.box(int64(op.bID))
	buf[base+1] = op.box.box(int64(op.r2))
	buf[base+2] = c
	buf[base+3] = c
	buf[base+4] = op.box.box(int64(r3))
	buf[base+5] = op.box.box(int64(op.aID))
	op.outBuf = buf
	*out = buf
}

// PlanChildren reports the input whose rows drive the intersection.
func (op *PagedExpandIntersect) PlanChildren() []Operator { return []Operator{op.input} }

// PlanDetail names the two legs' types, as [ExpandIntersect.PlanDetail] does.
func (op *PagedExpandIntersect) PlanDetail() string {
	leg := func(names []string) string {
		if len(names) == 0 {
			return "*"
		}
		s := names[0]
		for _, n := range names[1:] {
			s += "|" + n
		}
		return s
	}
	return "mid=" + leg(op.cfg.MidTypes) + " close=" + leg(op.cfg.EndTypes)
}

// storageAccesses reports the relationships the operator read (rmp #2761).
func (op *PagedExpandIntersect) storageAccesses() int64 { return op.slots }

// rowsRemovedByFilter reports the relationships read and then discarded
// (rmp #2764).
func (op *PagedExpandIntersect) rowsRemovedByFilter() int64 { return op.reject }

// Close closes the input and returns both cursors to the kernel's pool. The
// operator may be initialised again; it then takes fresh cursors.
func (op *PagedExpandIntersect) Close() error {
	op.inputRow, op.haveInput, op.haveR2 = nil, false, false
	if op.out != nil {
		op.out.Close()
		op.out = nil
	}
	if op.in != nil {
		op.in.Close()
		op.in = nil
	}
	return op.input.Close()
}

// CyclicMidInput returns the input of a plain outgoing hop — one with no
// expand-into binding, no far-endpoint predicate, no OPTIONAL extension and no
// stored-orientation column — and true; the fused cyclic expand may replace
// such a hop. Any other hop reports false.
func (op *PagedExpand) CyclicMidInput() (Operator, bool) {
	if op.cfg.Direction != DirOut || op.intoCol >= 0 || op.dstAdmit != nil ||
		op.cfg.Optional || op.cfg.EmitStoredDir {
		return nil, false
	}
	return op.input, true
}
