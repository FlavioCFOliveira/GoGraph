package exec_test

// parallel_scan_window_test.go — ParallelScanProject's streaming window
// (rmp #3228): serial order, a bounded number of morsels in flight under a
// consumer that stops pulling, and every worker stopped by Close, cancellation,
// an error or the result budget.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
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

// TestParallelScanWindow_StartsAgain_4136: an operator that runs its inner plan for each outer
// row starts the scan again without a Close, while the workers of the run before still wait for
// room in the window. Init ends them first, and their charge is given back.
func TestParallelScanWindow_StartsAgain_4136(t *testing.T) {
	testfw.Begin(t)
	defer goleak.VerifyNone(t)
	pool := memtrack.NewPool(0)
	open := func(ctx context.Context) (*memtrack.Stmt, func(), error) {
		_, st, err := pool.Begin(ctx, 0, 0, 0)
		return st, st.Close, err
	}
	walker := buildWalker(20_000)
	op := exec.NewParallelScanProject(walker, evenTimesTenFactory, 16, nil).WithStreamWindow().
		WithWindowMemory(func(exec.Row) int64 { return 100 << 10 }, 1<<20, open)
	for range 50 {
		if err := op.Init(context.Background()); err != nil {
			t.Fatal(err)
		}
		var row exec.Row
		for range 3 {
			if ok, err := op.Next(&row); !ok || err != nil {
				t.Fatal(ok, err)
			}
		}
	}
	got := drainInts(t, op) // which starts it once more, and closes it
	if want := serialEvenTimesTenOrdered(walker.ids); !equalInt64(got, want) {
		t.Fatalf("%d rows, not the serial sequence of %d", len(got), len(want))
	}
	if used := pool.Used(); used != 0 {
		t.Fatalf("%d bytes did not come back", used)
	}
}

// sharedOpener opens one account of limit bytes for all its users, as the engine does.
func sharedOpener(pool *memtrack.Pool, limit int64) exec.MemoryOpener {
	var mu sync.Mutex
	var st *memtrack.Stmt
	uses := 0
	return func(ctx context.Context) (*memtrack.Stmt, func(), error) {
		mu.Lock()
		defer mu.Unlock()
		if uses == 0 {
			var err error
			if _, st, err = pool.Begin(ctx, 0, 0, limit); err != nil {
				return nil, func() {}, err
			}
		}
		uses++
		return st, func() {
			mu.Lock()
			defer mu.Unlock()
			uses--
			if uses == 0 {
				st.Close()
			}
		}, nil
	}
}

// TestParallelScanWindow_MemoryLimit_4136: the workers wait for the consumer when the window
// holds its share, so a scan of many times the account passes with workers alone. Rows for which
// that does not suffice end the scan with the error of the limit, or make it go on without
// workers when it can.
func TestParallelScanWindow_MemoryLimit_4136(t *testing.T) {
	env := testfw.Begin(t)
	env.SetGOMAXPROCS(8)
	defer goleak.VerifyNone(t)
	const morsel, rowBytes = 16, 100 << 10 // 800 KiB for the 8 rows of a morsel
	walker := buildWalker(20_000)
	want := serialEvenTimesTenOrdered(walker.ids)
	for _, tc := range []struct {
		name         string
		share, limit int64
		fallback     bool
		refused      bool
	}{
		{"room for all", 100 << 20, 100 << 20, false, false},
		{"the workers wait", 2 << 20, 6 << 20, false, false},
		{"a morsel does not fit", 200 << 10, 400 << 10, false, true},
		{"a morsel does not fit, without workers", 200 << 10, 400 << 10, true, false},
	} {
		pool := memtrack.NewPool(0)
		op := exec.NewParallelScanProject(walker, evenTimesTenFactory, morsel, nil).WithStreamWindow().
			WithWindowMemory(func(exec.Row) int64 { return rowBytes }, tc.share, sharedOpener(pool, tc.limit))
		if tc.fallback {
			op = op.WithSerialFallback(evenTimesTenFactory)
		}
		rows, err := exec.Drain(context.Background(), op)
		got := make([]int64, len(rows))
		for i, r := range rows {
			got[i] = int64(r[0].(expr.IntegerValue))
		}
		if tc.refused != errors.Is(err, memtrack.ErrStatementExceeded) || !tc.refused && (err != nil || !equalInt64(got, want)) {
			t.Errorf("%s: %d rows, error %v", tc.name, len(rows), err)
		}
		if used := pool.Used(); used != 0 {
			t.Errorf("%s: %d bytes did not come back", tc.name, used)
		}
	}
}

// TestParallelScanWindow_MemoryDrawn_4123 draws scans that share an account too small for them:
// rows of any size, evaluations that a worker is refused, consumers that are slow, stop early,
// cancel, and start again. Every scan gives the rows of the serial plan in its order, or ends
// with the error of the context, and nothing is left behind.
func TestParallelScanWindow_MemoryDrawn_4123(t *testing.T) {
	env := testfw.Begin(t)
	defer goleak.VerifyNone(t)
	var alone, scansRun atomic.Int64
	for range 150 {
		rnd := env.Fork()
		env.SetGOMAXPROCS(1 + rnd.IntN(8))
		pool := memtrack.NewPool(int64(rnd.IntN(3)) << 20) // 0: no limit
		limit := int64(64<<10 + rnd.IntN(2<<20))
		opener := sharedOpener(pool, limit)
		scans := 1 + rnd.IntN(3)
		var wg sync.WaitGroup
		for range scans {
			walker := buildWalker(1 + rnd.IntN(6000))
			want := serialEvenTimesTenOrdered(walker.ids)
			seed, max := rnd.Uint64(), int64(1+rnd.IntN(40<<10))
			size := func(r exec.Row) int64 { // any, and the same in every run
				h := (uint64(r[0].(expr.IntegerValue)) + seed) * 0x9e3779b97f4a7c15
				return int64(h>>33) % max
			}
			refuse := uint64(1 + rnd.IntN(30))
			var starts atomic.Int64
			factory := func(m []graph.NodeID) (exec.Operator, error) {
				if refuse < 10 && (uint64(m[0])+seed)%(refuse*97) == 0 {
					return nil, fmt.Errorf("an evaluation: %w", memtrack.ErrStatementExceeded)
				}
				return evenTimesTenFactory(m)
			}
			op := exec.NewParallelScanProject(walker, factory, 1+rnd.IntN(64), nil).WithStreamWindow().
				WithWindowMemory(size, limit/2, opener).
				WithSerialFallback(func(m []graph.NodeID) (exec.Operator, error) {
					starts.Add(1)
					return evenTimesTenFactory(m)
				})
			runs, slow := 1+rnd.IntN(3), rnd.IntN(4) == 0
			stops := make([]int, runs)
			for i := range stops {
				stops[i] = rnd.IntN(len(want) + 1)
			}
			cancelAt := -1
			if rnd.IntN(4) == 0 {
				cancelAt = rnd.IntN(len(want) + 1)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				for run := range runs {
					if err := op.Init(ctx); err != nil {
						t.Error(err)
						break
					}
					last := run == runs-1
					n := 0
					for last || n < stops[run] {
						var row exec.Row
						ok, err := op.Next(&row)
						if err != nil {
							if ctx.Err() == nil || !errors.Is(err, context.Canceled) {
								t.Errorf("after %d rows: %v", n, err)
							}
							break
						}
						if !ok {
							if n != len(want) {
								t.Errorf("%d rows, want %d", n, len(want))
							}
							break
						}
						if n >= len(want) || int64(row[0].(expr.IntegerValue)) != want[n] {
							t.Errorf("row %d is %v", n, row[0])
							break
						}
						n++
						if last && n == cancelAt {
							cancel()
						}
						if slow && n%512 == 0 {
							time.Sleep(time.Millisecond)
						}
					}
				}
				if err := op.Close(); err != nil {
					t.Error(err)
				}
				scansRun.Add(1)
				if starts.Load() > 0 {
					alone.Add(1)
				}
			}()
		}
		wg.Wait()
		if used := pool.Used(); used != 0 {
			t.Fatalf("%d bytes did not come back", used)
		}
		if t.Failed() {
			return
		}
	}
	if n, all := alone.Load(), scansRun.Load(); n < 10 || n > all-10 {
		t.Errorf("%d of %d scans went on without workers: the drawing does not test both", n, all)
	}
}
