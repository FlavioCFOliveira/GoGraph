package exec_test

// nested_deadline_3987_test.go — ORDER BY, DISTINCT and grouping by a list look at the
// context of the statement while they compare and hash (rmp #3987).
//
// The tests count work instead of time: an element of the lists counts how often it is
// read and ends the context at a chosen read, so what an operator still does afterwards
// is exact on any machine.
//
// Layer: short.

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// readCounter counts the reads of the values that share it, and calls end at read endAt.
type readCounter struct {
	end   context.CancelFunc
	endAt int64 // 0 is never
	reads atomic.Int64
}

func (c *readCounter) read() {
	if c.reads.Add(1) == c.endAt {
		c.end()
	}
}

// comparedValue is a null that counts the comparisons that read it: [expr.Compare] asks
// for the kind of both operands, and two nulls tie.
type comparedValue struct {
	expr.Value
	c *readCounter
}

func (v comparedValue) Kind() expr.Kind { v.c.read(); return expr.KindNull }

// hashedValue is a value that counts how often it is hashed. All of them are equal.
type hashedValue struct {
	expr.Value
	c *readCounter
}

func (v hashedValue) Hash() uint64                { v.c.read(); return 1 }
func (v hashedValue) Equal(expr.Value) expr.Value { return expr.BoolValue(true) }

// rowsOnly hides that its operator produces chunks. A [chunkRowSource] below it does not
// look at the context, so only the operator under test can.
type rowsOnly struct{ exec.Operator }

func rowSource(in []exec.Row) *chunkRowSource {
	cells := make([][]expr.Value, len(in))
	for i, r := range in {
		cells[i] = r
	}
	return &chunkRowSource{rows: cells, ncols: 1}
}

// TestSortOfListsEndsWithTheContext pins that ORDER BY over long lists, with and without
// LIMIT, ends soon after its context wherever in the sort that happens.
func TestSortOfListsEndsWithTheContext(t *testing.T) {
	env := testfw.Begin(t)
	const rows, length = 128, 2048
	order := env.Rand().Perm(rows)
	key := []exec.SortKey{{ColIdx: 0, Ascending: true}}
	sorted := func(child exec.Operator) (exec.Operator, error) { return exec.NewSort(child, key, 0) }
	top := func(n int) func(exec.Operator) (exec.Operator, error) {
		return func(child exec.Operator) (exec.Operator, error) { return exec.NewTop(child, key, n, 0) }
	}
	for _, tc := range []struct {
		name  string
		build func(exec.Operator) (exec.Operator, error)
		want  int // rows
	}{
		{"sort", sorted, rows},
		{"top, all rows", top(rows), rows},
		{"top, chosen once", top(rows / 2), rows / 2},
		{"top, with a heap", top(rows / 3), rows / 3},
		{"top of one", top(1), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			// run sorts lists that differ in their last element alone, and ends the
			// context at read endAt.
			run := func(endAt int64) (int64, []exec.Row, error) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				c := &readCounter{end: cancel, endAt: endAt}
				prefix := make(expr.ListValue, length)
				for i := range prefix {
					prefix[i] = comparedValue{expr.Null, c}
				}
				input := make([]exec.Row, rows)
				for i, n := range order {
					input[i] = exec.Row{append(slices.Clone(prefix), expr.IntegerValue(n))}
				}
				op, err := tc.build(newSliceOperator(input...))
				if err != nil {
					t.Fatal(err)
				}
				out, err := exec.Drain(ctx, op)
				return c.reads.Load(), out, err
			}
			total, out, err := run(0)
			if err != nil || len(out) != tc.want {
				t.Fatalf("%d rows, %v, want %d", len(out), err, tc.want)
			}
			for i, r := range out {
				l, ok := r[0].(expr.ListValue)
				if !ok || l[length] != expr.Value(expr.IntegerValue(i)) {
					t.Fatalf("row %d is out of order", i)
				}
			}
			// Two reads for each of the 16,384 elements between two looks, and those of
			// the comparison under way.
			const slack = 2 * (16384 + length)
			const parts = 6
			if tc.want > 1 && total/parts < slack {
				t.Fatalf("%d reads in all: too few to tell", total)
			}
			// Through the whole sort, and once near its end, which is the sort of the rows
			// a heap has kept.
			ends := make([]int64, 0, parts+1)
			ends = append(ends, max(1, total-2*slack))
			for i := range int64(parts) {
				ends = append(ends, 1+total*i/parts)
			}
			for _, endAt := range ends {
				reads, _, err := run(endAt)
				if total-endAt > slack && !errors.Is(err, context.Canceled) {
					t.Errorf("ended at read %d of %d: %v, want the error of the context", endAt, total, err)
				}
				if reads > endAt+slack {
					t.Errorf("ended at read %d of %d, stopped at read %d", endAt, total, reads)
				}
			}
		})
	}
}

// TestGroupingByAListEndsWithTheContext pins that DISTINCT and every form of grouping
// look at the context for each row whose key is a list.
func TestGroupingByAListEndsWithTheContext(t *testing.T) {
	testfw.Begin(t)
	const rows, endAt = 1000, 10
	count := []funcs.AggregatorFactory{funcs.NewCountStarAgg()}
	for name, build := range map[string]func([]exec.Row) (exec.Operator, error){
		"distinct": func(in []exec.Row) (exec.Operator, error) {
			return exec.NewDistinct(rowsOnly{rowSource(in)}, 0), nil
		},
		"rows": func(in []exec.Row) (exec.Operator, error) {
			return exec.NewEagerAggregation(rowsOnly{rowSource(in)}, []int{0}, count, 0)
		},
		"chunks": func(in []exec.Row) (exec.Operator, error) {
			op, err := exec.NewEagerAggregation(rowSource(in), []int{0}, count, 0)
			if err != nil {
				return nil, err
			}
			err = op.WithChunkInput()
			return op, err
		},
		"parallel": func(in []exec.Row) (exec.Operator, error) {
			// One morsel, so one worker holds every row.
			return exec.NewParallelAggregateScan(buildWalker(len(in)), func([]graph.NodeID) (exec.Operator, error) {
				return rowsOnly{rowSource(in)}, nil
			}, 1,
				[]exec.AggReducerKind{exec.ReduceCountStar}, len(in), nil), nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			run := func(endAt int64) (int64, []exec.Row, error) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				c := &readCounter{end: cancel, endAt: endAt}
				list := expr.ListValue{hashedValue{expr.IntegerValue(1), c}}
				in := make([]exec.Row, rows)
				for i := range in {
					in[i] = exec.Row{list}
				}
				op, err := build(in)
				if err != nil {
					t.Fatal(err)
				}
				out, err := exec.Drain(ctx, op)
				return c.reads.Load(), out, err
			}
			if reads, out, err := run(0); err != nil || len(out) != 1 || reads < rows {
				t.Fatalf("%d rows, %v, after %d hashes, want one row", len(out), err, reads)
			}
			reads, _, err := run(endAt)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%v, want the error of the context", err)
			}
			if reads > endAt+1 {
				t.Errorf("%d lists hashed, want the %d before the context ended", reads, endAt)
			}
		})
	}
}
