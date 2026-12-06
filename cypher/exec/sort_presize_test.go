package exec

// sort_presize_test.go — rmp #2733: Sort presizes its row buffer from the
// child's row-count hint, bounded by the operator's own caps.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// hintedSource is a sliceSource that reports an arbitrary row-count hint, so a
// test can hand Sort an estimate that is absurdly high or too low.
type hintedSource struct {
	sliceSource
	hint int
}

func (s *hintedSource) rowCountHint() (int, bool) { return s.hint, true }

// descendingRows returns n single-column rows holding n-1 … 0.
func descendingRows(n int) []Row {
	rows := make([]Row, n)
	for i := range rows {
		rows[i] = Row{expr.IntegerValue(int64(n - 1 - i))}
	}
	return rows
}

// TestSortPresize_AbsurdHintIsBoundedByByteBudget pins that the presize obeys
// the byte budget: a hint of 2^40 rows must still end in ErrSortMemoryExceeded,
// and the reserved spine must be what the budget can hold, not what the hint
// asks for. An unbounded presize either panics in makeslice or reserves the
// maxRows default (10 000 000 slots, 240 MB); both fail here.
func TestSortPresize_AbsurdHintIsBoundedByByteBudget(t *testing.T) {
	src := &hintedSource{sliceSource: sliceSource{rows: descendingRows(10)}, hint: 1 << 40}
	op, err := NewSort(src, []SortKey{{ColIdx: 0, Ascending: true}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	op.WithByteBudget(250, fixedEst(100)) // the 3rd row trips the budget
	// Driven by hand rather than through Drain, whose Close would drop the
	// buffer this test inspects.
	if err := op.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	var row Row
	if _, err := op.Next(&row); !errors.Is(err, ErrSortMemoryExceeded) {
		t.Fatalf("got %v, want ErrSortMemoryExceeded", err)
	}
	if c := cap(op.rows); c > 250/100+1 {
		t.Fatalf("presize reserved %d slots; the 250 B budget at 100 B/row holds at most 3", c)
	}
}

// TestSortPresize_LowHintStillReturnsEveryRowInOrder pins that a hint below the
// real row count only reserves too little: every row is still collected and
// emitted in order.
func TestSortPresize_LowHintStillReturnsEveryRowInOrder(t *testing.T) {
	const n = 50
	src := &hintedSource{sliceSource: sliceSource{rows: descendingRows(n)}, hint: 2}
	op, err := NewSort(src, []SortKey{{ColIdx: 0, Ascending: true}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Drain(context.Background(), op)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != n {
		t.Fatalf("got %d rows, want %d", len(got), n)
	}
	for i, r := range got {
		if r[0] != expr.IntegerValue(int64(i)) {
			t.Fatalf("row %d = %v, want %d", i, r[0], i)
		}
	}
}

// BenchmarkSortPresize sorts 120 000 single-column rows — the row count of the
// #2702 measurement — behind a child that reports an exact hint, a hint ten
// times too low, and a hint ten times too high, under the engine's default
// 1 GiB byte budget.
func BenchmarkSortPresize(b *testing.B) {
	const n = 120_000
	rows := descendingRows(n)
	for _, c := range []struct {
		name string
		hint int
	}{{"hint=exact", n}, {"hint=low", n / 10}, {"hint=high", n * 10}} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				src := &hintedSource{sliceSource: sliceSource{rows: rows}, hint: c.hint}
				op, err := NewSort(src, []SortKey{{ColIdx: 0, Ascending: true}}, 0)
				if err != nil {
					b.Fatal(err)
				}
				op.WithByteBudget(1<<30, fixedEst(16))
				got, err := Drain(context.Background(), op)
				if err != nil || len(got) != n {
					b.Fatalf("drained %d rows, err %v", len(got), err)
				}
			}
		})
	}
}
