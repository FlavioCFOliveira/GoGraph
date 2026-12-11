package exec

// memtrack_calibration_test.go — rmp #3378 S1: the statement memory tracker's
// heap-oriented estimates for the row-retaining breakers, measured against the
// runtime/metrics live heap at 10^5 rows, and the breakers' refusal path.
//
// Layer: short. Not parallel: each calibration forces GCs and reads the live
// heap, which concurrent tests would perturb.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"runtime/metrics"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// calibrationRows is the row count every calibration runs at (rmp #3378: 10^5).
const calibrationRows = 100_000

// genSource emits n rows of (integer, string), each value freshly allocated per
// row as a projection produces it, so whatever a breaker retains is live only
// because the breaker holds it.
type genSource struct {
	n, i int
}

func (g *genSource) Init(context.Context) error { g.i = 0; return nil }
func (g *genSource) Close() error               { return nil }
func (g *genSource) Next(out *Row) (bool, error) {
	if g.i >= g.n {
		return false, nil
	}
	i := g.i
	g.i++
	*out = Row{expr.IntegerValue(int64(i) + 1_000_000), expr.StringValue(fmt.Sprintf("entity-name-%08d", i))}
	return true, nil
}

// calibrationEstimate is package cypher's estimateRowSize for the value kinds
// genSource emits: 16 bytes per value plus a string's bytes.
func calibrationEstimate(r Row) int64 {
	var n int64
	for _, v := range r {
		n += 16
		if s, ok := v.(expr.StringValue); ok {
			n += int64(len(s))
		}
	}
	return n
}

// liveHeap returns the live heap after two full collections.
func liveHeap() int64 {
	runtime.GC()
	runtime.GC()
	s := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(s)
	return int64(s[0].Value.Uint64())
}

// trackedContext opens an accounted statement on a tracking-only pool.
func trackedContext(t *testing.T) (context.Context, *memtrack.Stmt) {
	t.Helper()
	ctx, st, err := memtrack.NewPool(0).Begin(context.Background(), 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return ctx, st
}

// TestMemtrackCalibration measures tracked/live for Sort, HashJoin, Eager and
// Distinct holding 10^5 rows. The target band is [0.5, 1.5] (DECISION 3942).
func TestMemtrackCalibration(t *testing.T) {
	keyCol := func(r Row) (expr.Value, error) { return r[0], nil }
	for _, tc := range []struct {
		name string
		// run builds the breaker, drives it until it retains every row, and
		// returns its byte budget and the operator to keep alive.
		run func(ctx context.Context) (*byteBudget, Operator)
	}{
		{"Sort", func(ctx context.Context) (*byteBudget, Operator) {
			op, err := NewSort(&genSource{n: calibrationRows}, []SortKey{{ColIdx: 1, Ascending: true}}, 0)
			if err != nil {
				t.Fatal(err)
			}
			op.WithByteBudget(0, calibrationEstimate)
			mustInit(ctx, t, op)
			var row Row
			if ok, err := op.Next(&row); !ok || err != nil {
				t.Fatalf("Sort.Next = %v, %v", ok, err)
			}
			return &op.budget, op
		}},
		{"HashJoin", func(ctx context.Context) (*byteBudget, Operator) {
			op := NewHashJoin(&genSource{n: calibrationRows}, &sliceSource{}, keyCol, keyCol, true)
			op.WithByteBudget(0, calibrationEstimate)
			mustInit(ctx, t, op)
			var row Row
			if ok, err := op.Next(&row); ok || err != nil {
				t.Fatalf("HashJoin.Next = %v, %v", ok, err)
			}
			return &op.budget, op
		}},
		{"Eager", func(ctx context.Context) (*byteBudget, Operator) {
			op := NewEager(&genSource{n: calibrationRows}, 0)
			op.WithByteBudget(0, calibrationEstimate)
			mustInit(ctx, t, op) // Eager drains its child in Init
			return &op.budget, op
		}},
		{"Distinct", func(ctx context.Context) (*byteBudget, Operator) {
			op := NewDistinct(&genSource{n: calibrationRows}, 0)
			op.WithByteBudget(0, calibrationEstimate)
			mustInit(ctx, t, op)
			var row Row
			for {
				ok, err := op.Next(&row)
				if err != nil {
					t.Fatal(err)
				}
				if !ok {
					break
				}
			}
			return &op.budget, op
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := trackedContext(t)
			base := liveHeap()
			budget, op := tc.run(ctx)
			live := liveHeap() - base
			tracked := budget.mem.Used()
			runtime.KeepAlive(op)
			ratio := float64(tracked) / float64(live)
			t.Logf("%s at %d rows: tracked %d B, live %d B, ratio %.3f", tc.name, calibrationRows, tracked, live, ratio)
			if ratio < 0.5 || ratio > 1.5 {
				t.Errorf("%s tracked/live = %.3f, outside [0.5, 1.5]", tc.name, ratio)
			}
			if err := op.Close(); err != nil {
				t.Fatal(err)
			}
			if got := budget.mem.Used(); got != 0 {
				t.Errorf("%s account after Close = %d, want 0", tc.name, got)
			}
		})
	}
}

func mustInit(ctx context.Context, t *testing.T, op Operator) {
	t.Helper()
	if err := op.Init(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestMemtrackBreakerRefusal: a breaker whose statement exceeds its limit fails
// with the tracker's refusal rather than its own cap sentinel, a breaker of an
// unaccounted statement is unaffected, and the refused statement's pool bytes
// all come back.
func TestMemtrackBreakerRefusal(t *testing.T) {
	pool := memtrack.NewPool(0)
	ctx, st, err := pool.Begin(context.Background(), 0, 0, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	op, err := NewSort(&genSource{n: calibrationRows}, []SortKey{{ColIdx: 1, Ascending: true}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	op.WithByteBudget(1<<40, calibrationEstimate)
	if _, err := Drain(ctx, op); !errors.Is(err, memtrack.ErrStatementExceeded) || errors.Is(err, ErrSortMemoryExceeded) {
		t.Fatalf("accounted Sort over its statement limit = %v, want only ErrStatementExceeded", err)
	}
	st.Close()
	if got := pool.Used(); got != 0 {
		t.Fatalf("pool used after the refused statement closed = %d, want 0", got)
	}

	op, err = NewSort(&genSource{n: calibrationRows}, []SortKey{{ColIdx: 1, Ascending: true}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	op.WithByteBudget(1<<40, calibrationEstimate)
	rows, err := Drain(context.Background(), op)
	if err != nil || len(rows) != calibrationRows {
		t.Fatalf("unaccounted Sort = %d rows, %v; want %d rows", len(rows), err, calibrationRows)
	}
}
