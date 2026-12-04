package exec_test

// parallel_scan_window_test.go — ParallelScanProject's streaming window
// (rmp #3228): serial order, a bounded number of morsels in flight under a
// consumer that stops pulling, and every worker stopped by Close, cancellation,
// an error or the result budget.

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// serialEvenTimesTenOrdered is the serial pipeline's output, in scan order.
func serialEvenTimesTenOrdered(ids []graph.NodeID) []int64 {
	var out []int64
	for _, id := range ids {
		if int64(id)%2 == 0 {
			out = append(out, int64(id)*10)
		}
	}
	return out
}

func drainInts(t *testing.T, op exec.Operator) []int64 {
	t.Helper()
	rows, err := exec.Drain(context.Background(), op)
	if err != nil {
		t.Fatalf("Drain: %v", err)
	}
	out := make([]int64, len(rows))
	for i, r := range rows {
		out[i] = int64(r[0].(expr.IntegerValue))
	}
	return out
}

func TestParallelScanWindow_SerialOrder(t *testing.T) {
	defer goleak.VerifyNone(t)
	for _, tc := range []struct{ n, morsel int }{{1, 4}, {500, 7}, {5000, 64}, {20_000, exec.DefaultMorselSize}} {
		walker := buildWalker(tc.n)
		op := exec.NewParallelScanProject(walker, evenTimesTenFactory, tc.morsel, nil).WithStreamWindow()
		got := drainInts(t, op)
		if want := serialEvenTimesTenOrdered(walker.ids); !equalInt64(got, want) {
			t.Fatalf("n=%d morsel=%d: %d rows, not the serial sequence of %d", tc.n, tc.morsel, len(got), len(want))
		}
	}
}

// TestParallelScanWindow_BackpressureBoundsMorselsInFlight: a consumer that
// pulls one row and stops lets at most the window's morsels start.
func TestParallelScanWindow_BackpressureBoundsMorselsInFlight(t *testing.T) {
	defer goleak.VerifyNone(t)
	var started atomic.Int64
	factory := func(m []graph.NodeID) (exec.Operator, error) {
		started.Add(1)
		return evenTimesTenFactory(m)
	}
	const morsels = 400
	walker := &windowCountingWalker{staticNodeWalker: buildWalker(morsels * 16)}
	op := exec.NewParallelScanProject(walker, factory, 16, nil).WithStreamWindow()
	if err := op.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	var row exec.Row
	if ok, err := op.Next(&row); !ok || err != nil {
		t.Fatalf("first row: %v %v", ok, err)
	}
	time.Sleep(50 * time.Millisecond) // let the workers run as far as the window allows
	// Two morsels per worker in the window, plus the one being emitted.
	limit := int64(2*runtime.GOMAXPROCS(0) + 1)
	if got := started.Load(); got > limit || got >= morsels {
		t.Fatalf("%d morsels started for a consumer that stopped after one row, want at most %d", got, limit)
	}
	// The walk is bounded too: the morsels taken, the feed's window of morsels
	// ahead of them, and the one being cut.
	if got, max := walker.visited.Load(), (limit+limit+1)*16; got > max {
		t.Fatalf("the walk visited %d ids for a consumer that stopped after one row, want at most %d", got, max)
	}
	if err := op.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestParallelScanWindow_StopsEveryWorker: Close mid-stream, a cancelled
// context, a sub-plan error and the result budget each end the stream and leave
// no worker running (goleak).
func TestParallelScanWindow_StopsEveryWorker(t *testing.T) {
	defer goleak.VerifyNone(t)

	op := exec.NewParallelScanProject(buildWalker(100_000), evenTimesTenFactory, 64, nil).WithStreamWindow()
	if err := op.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	var row exec.Row
	for range 100 {
		if ok, err := op.Next(&row); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	if err := op.Close(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	op = exec.NewParallelScanProject(buildWalker(100_000), evenTimesTenFactory, 64, nil).WithStreamWindow()
	if err := op.Init(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	var err error
	for ok := true; ok && err == nil; {
		ok, err = op.Next(&row)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("after cancellation: %v", err)
	}
	_ = op.Close()

	sentinel := errors.New("boom")
	failing := func(m []graph.NodeID) (exec.Operator, error) {
		if m[0] >= 640 {
			return nil, sentinel
		}
		return evenTimesTenFactory(m)
	}
	op = exec.NewParallelScanProject(buildWalker(5000), failing, 64, nil).WithStreamWindow()
	rows, err := exec.Drain(context.Background(), op)
	if !errors.Is(err, sentinel) {
		t.Fatalf("sub-plan error: %v", err)
	}
	if len(rows) != 320 {
		t.Fatalf("%d rows before the failing morsel, want the 320 of the 10 morsels before it", len(rows))
	}

	// The fleet-wide budget does not truncate a windowed stream: consumed in
	// order, a per-worker stop would end it short of the cap, silently. The
	// streamed Result enforces the caps itself.
	walker := buildWalker(10_000)
	op = exec.NewParallelScanProject(walker, evenTimesTenFactory, 64, nil).
		WithResultBudget(100, 0, nil).WithStreamWindow()
	if got := drainInts(t, op); !equalInt64(got, serialEvenTimesTenOrdered(walker.ids)) {
		t.Fatalf("budget: %d rows, want the whole serial sequence", len(got))
	}
}

// windowCountingWalker counts the ids its walk visits.
type windowCountingWalker struct {
	*staticNodeWalker
	visited atomic.Int64
}

func (w *windowCountingWalker) WalkNodeIDs(fn func(graph.NodeID) bool) {
	w.staticNodeWalker.WalkNodeIDs(func(id graph.NodeID) bool {
		w.visited.Add(1)
		return fn(id)
	})
}
