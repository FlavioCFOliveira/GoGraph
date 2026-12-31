package cypher

// streamed_chunks.go — the rows of a streamed read from the batches of its plan (rmp #4195).
//
// A plan that ends in a columnar operator reads each node once when it fills a chunk, and more
// than once when it is asked for one row. [Engine.Run] fills chunks; a streamed Result does so
// too, and hands the rows out one by one. What a streamed Result promises for each row stays
// where it was, in [Result.Next]: the row limit, the byte limit and the proof that the snapshot
// is not revoked are looked at when the row goes out, not when it was read.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

const (
	// streamChunkMax is the largest number of rows read ahead. A chunk ends earlier when its
	// strings and boxed values take a megabyte ([exec.Chunk.TakePartial]).
	streamChunkMax = 1024
	// streamChunkFew is the capacity of the first chunk.
	streamChunkFew = 32
	// streamChunkBytes is the memory that the rows of a fill should not take more of, by the
	// size of the rows before: so much is free of charge ([listMemoryFree]).
	streamChunkBytes = listMemoryFree
)

// streamChunks hands out the rows of a chunk producer. The first fill asks for one row and
// each further one for twice as many, so the first row waits for no more than itself, and a
// consumer that stops has read about as many rows in vain as it took.
//
// To read ahead is optional, so it never fails a statement that could go on row by row: when
// the memory of the rows at hand is refused, they go out without a charge, as one row does, and
// every fill after them asks for one row.
//
// It belongs to one streamed Result, and closing the operator tree ends its use.
type streamChunks struct {
	cp    exec.ChunkProducer
	chunk *exec.Chunk
	row   []expr.Value // the current row
	next  int          // of chunk
	rows  int          // of chunk
	ask   int          // rows of the last fill
	most  int          // rows of the next fill at most
	alone bool         // memory was refused: one row for each fill from now on
	last  bool         // no row follows those of chunk
	err   error        // that ended the last fill; it follows the rows before it
	mem   listMemory   // of chunk
}

// newStreamChunks returns the chunks of the statement of life, or nil when its plan gives rows
// only.
//
// A plan that calls a procedure or a function of the host gives rows too: the host sees each
// call, and one for a row that nobody takes would be one too many.
func newStreamChunks(rs *exec.ResultSet, life *stmtLife, entry *planCacheEntry) *streamChunks {
	cp, ok := rs.ColumnarProducer()
	if !ok || len(rs.Columns()) == 0 || entry.callsHost() {
		return nil
	}
	return &streamChunks{cp: cp, most: streamChunkMax, mem: listMemory{ctx: life.ctx, open: life.open}}
}

// nextChunked is [exec.ResultSet.Next] over the chunks of r. An error is left in matErr.
func (r *Result) nextChunked() bool {
	s := r.life.chunks
	if r.life.released {
		return false
	}
	// The rows at hand were read before the context ended; they do not go out after it.
	if err := r.life.ctx.Err(); err != nil {
		r.matErr = err
		return false
	}
	if s.next == s.rows && !r.fillChunk() {
		return false
	}
	// Cell by cell: a fill that failed may have left a part of a row behind the others.
	s.row = s.row[:0]
	for col := range s.chunk.NumCols() {
		s.row = append(s.row, s.chunk.BoxCell(col, s.next))
	}
	s.next++
	return true
}

// fillChunk reads the next rows and reports whether there is one.
func (r *Result) fillChunk() bool {
	s := r.life.chunks
	if s.err != nil || s.last {
		r.matErr = s.err
		return false
	}
	s.ask = min(max(1, 2*s.ask), s.most)
	if s.alone {
		s.ask = 1
	}
	ask := s.ask
	if r.maxRows > 0 { // one row past the limit tells that there are more
		ask = int(min(int64(ask), max(1, r.maxRows+1-r.rowCount)))
	}
	switch {
	case s.chunk == nil:
		s.chunk = s.cp.NewOutputChunk(streamChunkFew)
	case ask > streamChunkFew && s.chunk.Cap() == streamChunkFew:
		s.chunk = s.cp.NewOutputChunk(streamChunkMax)
	default:
		s.chunk.Reset()
	}
	s.mem.reset()
	s.next = 0
	s.rows, s.err = s.cp.FillChunk(s.chunk, ask)
	s.last = !s.chunk.TakePartial() && s.rows < ask
	if s.err == nil && s.last {
		s.err = r.life.ctx.Err() // a failed read must not pass for the end of the rows
	}
	if s.rows == 0 {
		r.matErr = s.err
		return false
	}
	s.charge()
	return true
}

// charge counts the rows at hand for the statement, and sizes the next fill by them.
func (s *streamChunks) charge() {
	unboxed := memUnboxedCellBytes * int64(s.chunk.UnboxedColumns())
	held := int64(0)
	for i := range s.rows {
		held += s.chunk.RowByteEstimate(i, perValueOverhead, expr.HeapSize) - unboxed
	}
	// One row in hand counts for nothing, as in a plan that gives rows.
	if s.rows > 1 && !s.mem.tryGrow(held) {
		s.giveBack()
	}
	s.most = int(max(1, min(streamChunkMax, streamChunkBytes/max(1, held/int64(s.rows)))))
}

// giveBack gives back the memory of the rows at hand, which stay, and ends the reading ahead.
func (s *streamChunks) giveBack() {
	s.mem.reset()
	s.alone = true
}

// drop forgets the rows read ahead and gives their memory back. The current row stays.
func (s *streamChunks) drop() {
	s.mem.close()
	s.chunk, s.next, s.rows, s.last = nil, 0, 0, true
	s.cp, s.mem.ctx = nil, nil // of the operator tree, which another execution may use
}

// ahead returns the rows that r has read ahead, or nil for a Result that is materialised or
// whose plan gives rows.
func (r *Result) ahead() *streamChunks {
	if r.life == nil {
		return nil
	}
	return r.life.chunks
}

// curRow returns the current row of a Result that is not materialised. It is valid until the
// next Next.
func (r *Result) curRow() []expr.Value {
	if s := r.ahead(); s != nil {
		return s.row
	}
	return r.rs.Row()
}
