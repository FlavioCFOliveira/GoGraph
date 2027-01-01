package exec

// paged_expand_chunk.go — the column-major presentation of [PagedExpand]
// (D575), the paged counterpart of the columnar [Expand] (expand.go,
// "Columnar (ChunkProducer) path").
//
// The traversal is the same one [PagedExpand.Next] runs — one kernel
// relationship-traversal cursor re-initialised per source node, read at the
// snapshot Init captured — so the relationships, their multiplicities and the
// statement-stability rule are identical in both modes. What changes is the
// plumbing: the source nodes are pulled column-major from a [ChunkProducer]
// child and the output rows are appended column-major, so a columnar filter or
// aggregation above keeps an unboxed chunk chain across the hop instead of
// boxing one [Row] per relationship.
//
// The output chunk is the child's columns (the passthrough) followed by three
// int64 columns — source id, relationship id, destination id — and the stored
// orientation when the hop emits it: the layout of [PagedExpand]'s rows and of
// the columnar [Expand]'s chunks. The relationship column always carries the
// id, as the columnar Expand's does; a hop whose id nothing reads costs one
// int64 store per row here, not a box.

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// columnarPagedExpand presents a [PagedExpand] as a [ChunkProducer] and a
// [NodeIDColumnProducer]. Only [NewColumnarPagedExpand] builds it, and only over
// a child that is itself a [ChunkProducer]; a plain PagedExpand never advertises
// the interface, for the reason [columnarExpand] gives.
//
// columnarPagedExpand is NOT safe for concurrent use.
type columnarPagedExpand struct {
	*PagedExpand
}

// expandAhead is what a hop over chunks keeps of the rows it pulls. A hop over rows has none.
type expandAhead struct {
	readAhead
	err error // that ended the last fill; it follows the rows before it
}

// NewColumnarPagedExpand presents exp as a [ChunkOperator] when exp's child is a
// [ChunkProducer] and exp is not an OPTIONAL expansion, whose NULL extension the
// columnar chains do not carry. It returns (nil, false) otherwise, and the caller
// keeps the row-mode exp.
func NewColumnarPagedExpand(exp *PagedExpand) (ChunkOperator, bool) {
	cp, ok := exp.input.(ChunkProducer)
	if !ok || exp.cfg.Optional {
		return nil, false
	}
	exp.chunkChild, exp.ahead = cp, new(expandAhead)
	return columnarPagedExpand{exp}, true
}

// NewOutputChunk implements [ChunkProducer]: the child's column kinds, then
// three int64 columns and, when emitted, the boolean stored orientation.
func (c columnarPagedExpand) NewOutputChunk(capacity int) *Chunk {
	// Capacity 1: only the template's schema is read (see
	// [Expand.columnarOutputChunk]).
	template := c.chunkChild.NewOutputChunk(1)
	p := template.NumCols()
	kinds := make([]expr.Kind, p+c.width())
	for j := 0; j < p; j++ {
		kinds[j] = template.ColKind(j)
	}
	kinds[p] = expr.KindInteger
	kinds[p+1] = expr.KindInteger
	kinds[p+2] = expr.KindInteger
	if c.cfg.EmitStoredDir {
		kinds[p+3] = expr.KindBool
	}
	return NewChunk(capacity, kinds...)
}

// FillChunk implements [ChunkProducer]: it appends up to maxRows rows into dst
// and returns how many (0 at end-of-stream). The per-source cursor persists
// across calls, so a source whose relationships do not fit is resumed by the
// next call; a short return means the child is exhausted, unless dst has the mark of
// [Chunk.TakePartial].
func (c columnarPagedExpand) FillChunk(dst *Chunk, maxRows int) (int, error) {
	return c.fillChunk(dst, maxRows)
}

// nodeIDColumnProducer marks the presentation as a [NodeIDColumnProducer]: the
// passthrough node columns and the source and destination columns carry raw
// node ids.
func (c columnarPagedExpand) nodeIDColumnProducer() {}

// fillChunk is the column-major counterpart of [PagedExpand.Next].
func (op *PagedExpand) fillChunk(dst *Chunk, maxRows int) (int, error) {
	// cRow is -1 exactly from Init until the first child batch is pulled: one
	// engagement per execution, under the columnar Expand's series.
	if op.cRow == -1 && !op.cScanDone {
		metrics.IncCounter(metricColumnarExpandEngage, 1)
	}
	op.ahead.want = maxRows
	if op.far != nil {
		op.far.nodes.Given()
	}
	n := 0
	for n < maxRows {
		if n&4095 == 0 {
			if err := op.ctx.Err(); err != nil {
				return n, err
			}
		}
		if op.active {
			for n < maxRows {
				rel, other, in, ok := op.step()
				if !ok {
					break
				}
				op.slots++
				if (op.intoOn && other != op.intoDst) ||
					!op.passesRelMorphismChunk(int64(rel)) ||
					(op.dstAdmit != nil && !op.dstAdmit(graph.NodeID(other))) {
					op.rejected++
					continue
				}
				op.appendChunkRow(dst, rel, other, in)
				n++
				if op.far != nil && op.far.cut(n) {
					dst.partial = true
					return n, nil
				}
			}
			if n == maxRows {
				return n, nil
			}
			if err := op.tc.Err(); err != nil {
				return n, fmt.Errorf("exec: paged expand of node %d: %w", op.srcID, err)
			}
			op.active = false
		}
		eos, err := op.advanceInputChunk()
		if err != nil {
			return n, err
		}
		if eos {
			return n, nil
		}
	}
	return n, nil
}

// advanceInputChunk positions the cursor on the next child row that carries a
// source node, pulling a fresh child batch when the current one is drained. It
// returns eos at end-of-stream. Rows whose source cell is not a node are
// skipped, as [PagedExpand.Next] skips them.
func (op *PagedExpand) advanceInputChunk() (eos bool, err error) {
	for {
		op.cRow++
		if op.cRow >= op.cScratchLen {
			if op.ahead.err != nil {
				return false, op.ahead.err
			}
			if op.cScanDone {
				return true, nil
			}
			if op.cScratch == nil {
				op.cScratch = op.chunkChild.NewOutputChunk(scratchCapacity(op.ahead.want))
			} else {
				op.cScratch.Reset()
			}
			nrows, ferr := op.chunkChild.FillChunk(op.cScratch, op.ahead.next(DefaultChunkCapacity))
			if ferr != nil {
				op.cScratch.truncate(nrows)
			}
			op.cScratchLen, op.cRow, op.ahead.err = nrows, 0, ferr
			if nrows == 0 {
				if ferr != nil {
					return false, ferr
				}
				op.cScanDone = true
				return true, nil
			}
		}
		src, ok := op.chunkNodeID(op.cfg.InputCol, op.cRow)
		if !ok || op.noType {
			// Not a node, or the hop names only types that do not exist: the
			// row emits nothing.
			continue
		}
		op.srcID = src
		op.active = true
		dst, ok := op.chunkNodeID(op.intoCol, op.cRow)
		op.startCursor(src, dst, ok)
		return false, nil
	}
}

// chunkNodeID reads a node id from column col of child-batch row r, accepting
// what [PagedExpand.begin] and [PagedExpand.boundInto] accept: a raw id or a
// node value. A negative column, a narrow batch or any other cell reports false.
func (op *PagedExpand) chunkNodeID(col, r int) (uint64, bool) {
	if col < 0 || col >= op.cScratch.NumCols() {
		return 0, false
	}
	if op.cScratch.IsInt64Column(col) {
		v, valid := op.cScratch.Int64(col, r)
		if !valid || v < 0 {
			return 0, false
		}
		return uint64(v), true
	}
	switch v := op.cScratch.BoxCell(col, r).(type) {
	case expr.IntegerValue:
		if v < 0 {
			return 0, false
		}
		return uint64(v), true
	case expr.NodeValue:
		return v.ID, true
	default:
		return 0, false
	}
}

// passesRelMorphismChunk is [PagedExpand.passesRelMorphism] over the current
// child-batch row.
func (op *PagedExpand) passesRelMorphismChunk(rel int64) bool {
	for _, col := range op.cfg.RelCols {
		if col < 0 || col >= op.cScratch.NumCols() {
			continue
		}
		if op.cScratch.IsInt64Column(col) {
			if v, valid := op.cScratch.Int64(col, op.cRow); valid && v == rel {
				return false
			}
			continue
		}
		if relColHolds(op.cScratch.BoxCell(col, op.cRow), rel) {
			return false
		}
	}
	return true
}

// appendChunkRow appends the current child-batch row's passthrough cells and
// (source, rel, dst [, inverted]) to dst, keeping every column the same length.
func (op *PagedExpand) appendChunkRow(dst *Chunk, rel, other uint64, inverted bool) {
	p := op.cScratch.NumCols()
	for j := 0; j < p; j++ {
		op.cScratch.CopyCellTo(j, op.cRow, dst, j)
	}
	dst.AppendInt64(p, int64(op.srcID))
	dst.AppendInt64(p+1, int64(rel))
	dst.AppendInt64(p+2, int64(other))
	if op.cfg.EmitStoredDir {
		dst.AppendBool(p+3, inverted)
	}
}
