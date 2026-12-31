package exec

import (
	"errors"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestReadAhead_4195: a consumer that takes a few rows has few read for it, and one that takes
// full batches gets them from the start.
//
// Layer: short.
func TestReadAhead_4195(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		wants []int
		asks  []int
	}{
		{[]int{1, 2, 4, 8}, []int{1, 2, 4, 8}},
		{[]int{1, 1, 1, 1}, []int{1, 2, 4, 8}}, // a filter that lets few rows through
		{[]int{10, 100, 100}, []int{10, 100, 200}},
		{[]int{DefaultChunkCapacity, 1}, []int{DefaultChunkCapacity, DefaultChunkCapacity}},
		{[]int{0, 0}, []int{DefaultChunkCapacity, DefaultChunkCapacity}},
	} {
		var r readAhead
		var got []int
		for _, w := range tc.wants {
			r.want = w
			got = append(got, r.next(DefaultChunkCapacity))
		}
		if !slices.Equal(got, tc.asks) {
			t.Errorf("%v: batches of %v, want %v", tc.wants, got, tc.asks)
		}
	}
	if c := scratchCapacity(DefaultChunkCapacity); c != DefaultChunkCapacity {
		t.Errorf("a full batch gets a buffer of %d", c)
	}
	if c := scratchCapacity(1); c >= DefaultChunkCapacity/4 {
		t.Errorf("one row gets a buffer of %d", c)
	}
}

// tornSource fails after its rows, in the middle of a row, as a projection does whose second
// column cannot be computed.
type tornSource struct {
	dualSource
	err error
}

// NewOutputChunk returns the columns of a scan or an expansion, whose kinds are fixed: a filter
// is built above nothing else.
func (s *tornSource) NewOutputChunk(capacity int) *Chunk {
	return NewChunk(capacity, expr.KindInteger, expr.KindInteger)
}

func (s *tornSource) FillChunk(dst *Chunk, maxRows int) (int, error) {
	for n := range maxRows {
		if s.idx == len(s.rows) {
			dst.AppendInt64(0, -1)
			return n, s.err
		}
		for col, v := range s.rows[s.idx] {
			i, _ := v.(expr.IntegerValue)
			dst.AppendInt64(col, int64(i))
		}
		s.idx++
	}
	return maxRows, nil
}

// TestRowsBeforeAnError_4195: a row read ahead that fails does not take the rows before it with
// it: they go out, and the error follows.
func TestRowsBeforeAnError_4195(t *testing.T) {
	testfw.Begin(t)
	errTorn := errors.New("the row cannot be computed")
	source := func() *tornSource {
		s := &tornSource{err: errTorn}
		s.ncols = 2
		for i := range 5 {
			s.rows = append(s.rows, Row{expr.IntegerValue(int64(i)), expr.IntegerValue(int64(10 * i))})
		}
		return s
	}
	every := func(Row) (expr.Value, error) { return expr.BoolValue(true), nil }
	for _, batch := range []int{1, 3, DefaultChunkCapacity} {
		op := NewColumnarFilter(source(), every, nil)
		if err := op.Init(t.Context()); err != nil {
			t.Fatal(err)
		}
		dst := op.NewOutputChunk(8)
		rows := 0
		var err error
		for err == nil && rows < 100 {
			var n int
			n, err = op.FillChunk(dst, batch)
			rows += n
		}
		if rows != 5 || !errors.Is(err, errTorn) {
			t.Errorf("batches of %d: %d rows and %v, want 5 and the error", batch, rows, err)
		}
		for i := range rows {
			if got := dst.BoxCell(1, i); got != expr.IntegerValue(int64(10*i)) {
				t.Errorf("batches of %d: row %d holds %v", batch, i, got)
			}
		}
		if err := op.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
