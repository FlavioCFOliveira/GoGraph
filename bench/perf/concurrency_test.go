package perf

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// concFixture extends the mock registry with the task types the concurrency
// tests need.
type concFixture struct {
	*fixture
	mu   sync.Mutex
	seen []Worker // Worker values observed by Seen
	meet sync.WaitGroup
}

func newConcFixture(t *testing.T) *concFixture {
	t.Helper()
	f := &concFixture{fixture: newFixture(t)}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	reg := func(name string, params []ParamSpec, mk func(Params) func(context.Context, *RunContext, Worker) (Result, error)) {
		must(f.reg.Register(&TaskType{Name: name, Unit: "op", Params: params, New: func(p Params) (Task, error) {
			return &funcTask{do: mk(p)}, nil
		}}))
	}
	reg("Seen", nil, func(Params) func(context.Context, *RunContext, Worker) (Result, error) {
		return func(_ context.Context, _ *RunContext, w Worker) (Result, error) {
			f.mu.Lock()
			f.seen = append(f.seen, w)
			f.mu.Unlock()
			return Result{Count: 1}, nil
		}
	})
	reg("Nap", []ParamSpec{{Name: "d", Kind: KindDuration, Default: "1ms"}}, func(p Params) func(context.Context, *RunContext, Worker) (Result, error) {
		d, _ := p.Duration("d")
		return func(context.Context, *RunContext, Worker) (Result, error) {
			time.Sleep(d)
			return Result{Count: 1}, nil
		}
	})
	reg("Hash", nil, func(Params) func(context.Context, *RunContext, Worker) (Result, error) {
		return func(_ context.Context, _ *RunContext, w Worker) (Result, error) {
			return Result{Count: 1, Digest: mix64(uint64(w.Index)<<32 | uint64(w.Iter))}, nil
		}
	})
	// FailAt fails on worker index and blocks every other worker until the
	// block is cancelled, proving the first error cancels and joins them.
	reg("FailAt", []ParamSpec{{Name: "index", Kind: KindInt, Required: true}}, func(p Params) func(context.Context, *RunContext, Worker) (Result, error) {
		at, _ := p.Int("index")
		return func(ctx context.Context, _ *RunContext, w Worker) (Result, error) {
			if int64(w.Index) == at {
				return Result{}, errBoom
			}
			<-ctx.Done()
			return Result{}, ctx.Err()
		}
	})
	// Spin runs until it is stopped and reports how often it looped.
	reg("Spin", nil, func(Params) func(context.Context, *RunContext, Worker) (Result, error) {
		return func(ctx context.Context, _ *RunContext, _ Worker) (Result, error) {
			var n int64
			tick := time.NewTicker(100 * time.Microsecond)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return Result{Count: n, Digest: uint64(n)}, ctx.Err()
				case <-tick.C:
					n++
				}
			}
		}
	})
	reg("BgFail", nil, func(Params) func(context.Context, *RunContext, Worker) (Result, error) {
		return func(context.Context, *RunContext, Worker) (Result, error) { return Result{}, errBoom }
	})
	// Meet returns only once n executions are inside Do together, so their
	// measured regions overlap by construction.
	reg("Meet", nil, func(Params) func(context.Context, *RunContext, Worker) (Result, error) {
		return func(context.Context, *RunContext, Worker) (Result, error) {
			f.meet.Done()
			f.meet.Wait()
			return Result{Count: 1}, nil
		}
	})
	return f
}

func recsNamed(recs []Record, task string) []Record {
	var out []Record
	for i := range recs {
		if recs[i].Task == task {
			out = append(out, recs[i])
		}
	}
	return out
}

func TestParallelStartsExactlyWidthWorkers(t *testing.T) {
	t.Parallel()
	f := newConcFixture(t)
	sink := f.mustRun(t, "{ \"B\" [ Seen ] : 1024 }\n")
	if len(f.seen) != 1024 {
		t.Fatalf("%d executions, want 1024", len(f.seen))
	}
	idx := make([]int, 0, 1024)
	for _, w := range f.seen {
		if w.Width != 1024 || w.Iter != 0 {
			t.Fatalf("worker %+v: want width 1024, iter 0", w)
		}
		idx = append(idx, w.Index)
	}
	slices.Sort(idx)
	for i, v := range idx {
		if v != i {
			t.Fatalf("worker indices are not 0..1023 exactly once (position %d holds %d)", i, v)
		}
	}
	par := one(t, recsNamed(sink.recs, "Par_1024"), "Par_1024")
	if par.Count != 1024 {
		t.Fatalf("block count %d, want 1024", par.Count)
	}
	for _, r := range recsNamed(sink.recs, "Seen") {
		if r.Parent != par.RunNum || r.Worker < 0 || r.Worker > 1023 {
			t.Fatalf("worker record %+v: want parent %d", r, par.RunNum)
		}
	}

	sink = newConcFixture(t).mustRun(t, "[ { Tick } : 3 ] : 8\n")
	if p := one(t, recsNamed(sink.recs, "Par_8"), "Par_8"); p.Count != 24 {
		t.Fatalf("[ { Tick } : 3 ] : 8 counted %d, want 24", p.Count)
	}
	if got := len(recsNamed(sink.recs, "Seq_3")); got != 8 {
		t.Fatalf("%d inner sequence records, want 8", got)
	}
}

func TestParallelChildrenAndIterations(t *testing.T) {
	t.Parallel()
	f := newConcFixture(t)
	sink := f.mustRun(t, "[ { Seen } : 3 Tick ] : 2\n")
	// Width 2×2: workers 0 and 2 run the inner sequence, 1 and 3 run Tick.
	if p := one(t, recsNamed(sink.recs, "Par_2"), "Par_2"); p.Count != 2*3+2 {
		t.Fatalf("count %d, want 8", p.Count)
	}
	iters := map[int][]int64{}
	for _, w := range f.seen {
		if w.Width != 4 || w.Index%2 != 0 {
			t.Fatalf("Seen ran on %+v, want even workers of width 4", w)
		}
		iters[w.Index] = append(iters[w.Index], w.Iter)
	}
	for _, i := range []int{0, 2} {
		if !slices.Equal(iters[i], []int64{0, 1, 2}) {
			t.Fatalf("worker %d iterations %v, want [0 1 2]", i, iters[i])
		}
	}
}

func TestParallelWorkerErrorNamesTheWorker(t *testing.T) {
	t.Parallel()
	_, err := newConcFixture(t).run(t, "[ FailAt(index: 5) ] : 16\n")
	var te *TaskError
	if !errors.As(err, &te) || !errors.Is(err, errBoom) {
		t.Fatalf("Run = %v, want a TaskError wrapping errBoom", err)
	}
	if te.Worker != 5 || te.Phase != "do" {
		t.Fatalf("TaskError %+v, want worker 5 in do", te)
	}
}

func TestTimedParallelBlockStartsNothingAfterItsDeadline(t *testing.T) {
	t.Parallel()
	const d = 200 * time.Millisecond
	sink := newConcFixture(t).mustRun(t, "[ Nap Nap Nap Nap ] : 200ms\n")
	block := one(t, recsNamed(sink.recs, "Par_200ms"), "Par_200ms")
	naps := recsNamed(sink.recs, "Nap")
	if len(naps) < 4 || block.Count != int64(len(naps)) {
		t.Fatalf("%d Nap records, block count %d", len(naps), block.Count)
	}
	deadline := block.StartNs + d.Nanoseconds()
	for _, r := range naps {
		if r.StartNs >= deadline {
			t.Fatalf("Nap on worker %d started %v after the block, at or past its 200ms deadline", r.Worker, time.Duration(r.StartNs-block.StartNs))
		}
	}
	if block.ElapsedNs < d.Nanoseconds() {
		t.Fatalf("block ran %v, want at least %v", time.Duration(block.ElapsedNs), d)
	}

	sink = newConcFixture(t).mustRun(t, "{ \"T\" Nap } : 50ms\n")
	seq := one(t, recsNamed(sink.recs, "T"), "T")
	for _, r := range recsNamed(sink.recs, "Nap") {
		if r.StartNs >= seq.StartNs+(50*time.Millisecond).Nanoseconds() {
			t.Fatalf("serial Nap started past the 50ms deadline")
		}
	}
}

func TestPacedSequenceHoldsItsRate(t *testing.T) {
	t.Parallel()
	sink := newConcFixture(t).mustRun(t, "{ \"P\" Tick } : 50 : 100/s\n")
	p := one(t, recsNamed(sink.recs, "P"), "P")
	if p.Count != 50 || p.ElapsedNs < (490*time.Millisecond).Nanoseconds() {
		t.Fatalf("P count %d in %v, want 50 in at least 490ms", p.Count, time.Duration(p.ElapsedNs))
	}

	// A paced parallel block paces operations, not goroutine starts: the k-th
	// operation to start starts no earlier than k steps after the block.
	sink = newConcFixture(t).mustRun(t, "[ Tick ] : 10 : 200/s\n")
	block := one(t, recsNamed(sink.recs, "Par_10"), "Par_10")
	starts := make([]int64, 0, 10)
	for _, r := range recsNamed(sink.recs, "Tick") {
		starts = append(starts, r.StartNs-block.StartNs)
	}
	slices.Sort(starts)
	for k, s := range starts {
		if s < int64(k)*(5*time.Millisecond).Nanoseconds() {
			t.Fatalf("operation %d started %v after the block, before its slot at %v", k, time.Duration(s), time.Duration(k)*5*time.Millisecond)
		}
	}
}

func TestBackgroundItemIsStoppedJoinedAndCounted(t *testing.T) {
	t.Parallel()
	sink := newConcFixture(t).mustRun(t, "{ \"S\" Spin & { Nap(d: 5ms) } : 5 }\n")
	s := one(t, recsNamed(sink.recs, "S"), "S")
	spin := one(t, recsNamed(sink.recs, "Spin"), "Spin")
	if spin.Count < 1 || s.Count != 5+spin.Count {
		t.Fatalf("S count %d, Spin count %d: want S = 5 + Spin and Spin > 0", s.Count, spin.Count)
	}
	if spin.StartNs+spin.ElapsedNs > s.StartNs+s.ElapsedNs {
		t.Fatalf("Spin ended after its sequence: not joined")
	}

	// A background sequence stops gracefully and keeps its record.
	sink = newConcFixture(t).mustRun(t, "{ \"S\" { \"BG\" Nap } : * & { Nap } : 3 }\n")
	bg := one(t, recsNamed(sink.recs, "BG"), "BG")
	if s := one(t, recsNamed(sink.recs, "S"), "S"); s.Count != 3+bg.Count || bg.Count < 1 {
		t.Fatalf("S count %d, BG count %d", s.Count, bg.Count)
	}

	// A background error fails the run and cancels the foreground.
	start := time.Now()
	sink, err := newConcFixture(t).run(t, "{ \"S\" BgFail & { Nap(d: 10ms) } : 300 }\n")
	var te *TaskError
	if !errors.As(err, &te) || !errors.Is(err, errBoom) || te.Path != "S/BgFail" {
		t.Fatalf("Run = %v, want the background TaskError", err)
	}
	if n := len(recsNamed(sink.recs, "Nap")); n >= 300 || time.Since(start) > 2500*time.Millisecond {
		t.Fatalf("foreground ran %d of 300 Naps: not cancelled by the background error", n)
	}
}

func TestParallelDigestIsDeterministic(t *testing.T) {
	t.Parallel()
	src := "[ { Hash } : 4 ] : 8\n"
	a := one(t, recsNamed(newConcFixture(t).mustRun(t, src).recs, "Par_8"), "a")
	b := one(t, recsNamed(newConcFixture(t).mustRun(t, src).recs, "Par_8"), "b")
	if a.Digest == 0 || a.Digest != b.Digest || a.Count != 32 {
		t.Fatalf("digests %x and %x (count %d), want equal, non-zero, count 32", a.Digest, b.Digest, a.Count)
	}
	c := one(t, recsNamed(newConcFixture(t).mustRun(t, "[ { Hash } : 4 ] : 7\n").recs, "Par_7"), "c")
	if c.Digest == a.Digest {
		t.Fatal("a different width produced the same digest")
	}
}

func TestParallelOverlapAndLatencyAreReported(t *testing.T) {
	t.Parallel()
	f := newConcFixture(t)
	f.meet.Add(8)
	sink := f.mustRun(t, "[ Meet ] : 8\n")
	var overlap int64
	for _, r := range recsNamed(sink.recs, "Meet") {
		overlap += r.Overlap
	}
	if overlap == 0 {
		t.Fatal("8 executions inside Do together reported no overlap")
	}

	sink = newConcFixture(t).mustRun(t, "[ Tick > : 8\n")
	p := one(t, sink.recs, "all records")
	if p.Latency == nil || p.Latency.Count() != 8 || p.Count != 8 {
		t.Fatalf("'>' block: count %d latency %v, want 8 and 8 samples", p.Count, p.Latency)
	}
}

func TestParallelWidthFromSweep(t *testing.T) {
	t.Parallel()
	var runs atomic.Int64
	f := newConcFixture(t)
	sink := f.mustRun(t, "n = sweep(w: 1, 8, 64)\n---\n{ \"R\" [ Tick ] : ${n} NewRound } : 3\n")
	for i, want := range []int64{1, 8, 64} {
		p := recsNamed(sink.recs, "Par_n")[i]
		if p.Count != want || p.Round != i {
			t.Fatalf("round %d: width %d, want %d", i, p.Count, want)
		}
		runs.Add(1)
	}
	if runs.Load() != 3 {
		t.Fatal("not every round ran")
	}
}
