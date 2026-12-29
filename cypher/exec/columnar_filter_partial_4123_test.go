package exec

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// partialSource gives the integers from 0 up to n in batches of at most size rows, each marked
// as short for its size and not for the end of the rows.
type partialSource struct{ next, n, size int }

func (s *partialSource) Init(context.Context) error { s.next = 0; return nil }
func (s *partialSource) Next(*Row) (bool, error)    { return false, nil }
func (s *partialSource) Close() error               { return nil }
func (s *partialSource) NewOutputChunk(capacity int) *Chunk {
	return NewChunk(capacity, expr.KindInteger)
}
func (s *partialSource) FillChunk(dst *Chunk, maxRows int) (int, error) {
	k := 0
	for ; k < min(maxRows, s.size) && s.next < s.n; k++ {
		dst.AppendInt64(0, int64(s.next))
		s.next++
	}
	dst.partial = s.next < s.n
	return k, nil
}

// TestColumnarFilterReadsPastPartialBatches_4123: a batch that its child ended early for the size
// of its rows is not the end of the rows.
func TestColumnarFilterReadsPastPartialBatches_4123(t *testing.T) {
	const rows = 100
	even := func(row Row) (expr.Value, error) { return expr.BoolValue(row[0].(expr.IntegerValue)%2 == 0), nil }
	op := NewColumnarFilter(&partialSource{n: rows, size: 7}, even, nil)
	if err := op.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = op.Close() }()
	got := 0
	for {
		dst := op.NewOutputChunk(16)
		n, err := op.FillChunk(dst, 16)
		if err != nil {
			t.Fatal(err)
		}
		got += n
		if n < 16 {
			break
		}
	}
	if got != rows/2 {
		t.Fatalf("%d rows pass the filter, want %d", got, rows/2)
	}
}
