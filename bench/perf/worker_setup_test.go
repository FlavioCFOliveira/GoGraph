package perf

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
)

// workerSetupTask records the Worker each SetupWorker and Do received, and
// fails Do when it did not receive what SetupWorker prepared.
type workerSetupTask struct {
	mu       *sync.Mutex
	log      *[][2]Worker
	prepared Worker
	ready    bool
	setups   *int // plain Setup calls: must stay 0
}

func (t *workerSetupTask) Setup(context.Context, *RunContext) error {
	*t.setups++
	return nil
}

func (t *workerSetupTask) SetupWorker(_ context.Context, _ *RunContext, w Worker) error {
	t.prepared, t.ready = w, true
	return nil
}

func (t *workerSetupTask) Do(_ context.Context, _ *RunContext, w Worker) (Result, error) {
	if !t.ready {
		return Result{}, errors.New("Do without SetupWorker")
	}
	t.ready = false
	t.mu.Lock()
	*t.log = append(*t.log, [2]Worker{t.prepared, w})
	t.mu.Unlock()
	return Result{Count: 1, Digest: uint64(w.Index)<<32 | uint64(w.Iter)}, nil
}

func (*workerSetupTask) Teardown(context.Context, *RunContext, Result) error { return nil }

// TestWorkerSetupReceivesTheExecutionsWorker (#3277 F5): a task implementing
// WorkerSetup is prepared with exactly the Worker its following Do receives
// (Index, Width and Iter), serially and in a parallel block, and its plain
// Setup is never called. A Fixture task's records carry Record.Fixture;
// other records do not.
func TestWorkerSetupReceivesTheExecutionsWorker(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	var (
		mu     sync.Mutex
		log    [][2]Worker
		setups int
	)
	if err := f.reg.Register(&TaskType{Name: "Prep", Unit: "op", Fixture: true, New: func(Params) (Task, error) {
		return &workerSetupTask{mu: &mu, log: &log, setups: &setups}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	sink := f.mustRun(t, "seed = 1\n---\n{ Prep } : 3\n[ { Prep } : 2 ] : 4\nTick\n")
	if setups != 0 {
		t.Fatalf("plain Setup called %d times; SetupWorker replaces it", setups)
	}
	if len(log) != 3+4*2 {
		t.Fatalf("%d executions, want 11", len(log))
	}
	iters := make([][2]int, 0, len(log))
	for _, e := range log {
		if e[0] != e[1] {
			t.Errorf("SetupWorker received %+v, Do received %+v", e[0], e[1])
		}
		iters = append(iters, [2]int{e[1].Index, int(e[1].Iter)})
	}
	slices.SortFunc(iters, func(a, b [2]int) int {
		if a[0] != b[0] {
			return a[0] - b[0]
		}
		return a[1] - b[1]
	})
	want := [][2]int{{0, 0}, {0, 0}, {0, 1}, {0, 1}, {0, 2}, {1, 0}, {1, 1}, {2, 0}, {2, 1}, {3, 0}, {3, 1}}
	if !slices.Equal(iters, want) {
		t.Errorf("(index, iter) of the executions %v, want %v", iters, want)
	}
	for _, r := range sink.recs {
		if r.Fixture != (r.Task == "Prep") {
			t.Errorf("record %s: Fixture = %v", r.Path, r.Fixture)
		}
	}
	if len(sink.byTask("Prep")) == 0 {
		t.Fatal("no Prep record")
	}
}

// TestWorkerSetupExhaustionEndsTheLoop: ErrExhausted from SetupWorker ends
// the nearest ": *" sequence, as from Do.
func TestWorkerSetupExhaustionEndsTheLoop(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if err := f.reg.Register(&TaskType{Name: "Drain", Unit: "op", New: func(Params) (Task, error) {
		return &drainTask{left: 3}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	sink := f.mustRun(t, "seed = 1\n---\n{ \"D\" Drain } : *\n")
	var d []Record
	for _, r := range sink.recs {
		if r.Task == "D" {
			d = append(d, r)
		}
	}
	if got := one(t, d, "D").Count; got != 3 || len(sink.byTask("Drain")) != 3 {
		t.Fatalf("D count %d, %d Drain records; want 3 and 3", got, len(sink.byTask("Drain")))
	}
}

type drainTask struct{ left int }

func (*drainTask) Setup(context.Context, *RunContext) error { return errors.New("Setup called") }

func (d *drainTask) SetupWorker(context.Context, *RunContext, Worker) error {
	if d.left == 0 {
		return ErrExhausted
	}
	d.left--
	return nil
}

func (*drainTask) Do(context.Context, *RunContext, Worker) (Result, error) {
	return Result{Count: 1}, nil
}

func (*drainTask) Teardown(context.Context, *RunContext, Result) error { return nil }
