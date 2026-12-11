package observatory

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/contention"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
)

// TestOpTaskVerifiesDoOutput: Verify hands Check exactly the output Do
// produced, with Do's worker and iteration, returns Check's digest as the
// record digest, drops the output afterwards, and fails when Check fails.
func TestOpTaskVerifiesDoOutput(t *testing.T) {
	t.Parallel()
	want := contention.Out{Key: 7, Val: 11}
	var got contention.Out
	var gotWorker, gotIter int
	errBad := errors.New("bad output")
	fail := false
	f := &Fixture{name: "probe", fx: contention.Fixture{
		Op: func(_ context.Context, worker, iter int) (contention.Out, error) {
			return contention.Out{Key: uint64(worker), Val: uint64(iter)}, nil
		},
		Check: func(worker, iter int, out contention.Out) (uint64, error) {
			got, gotWorker, gotIter = out, worker, iter
			if fail {
				return 0, errBad
			}
			return 42, nil
		},
		Teardown: noTeardown,
	}}
	tk := &opTask{f: f}
	ctx := context.Background()
	w := perf.Worker{Index: 7, Width: 8, Iter: 11}
	res, err := tk.Do(ctx, nil, w)
	if err != nil || res.Count != 1 {
		t.Fatalf("Do = %+v, %v", res, err)
	}
	d, err := tk.Verify(ctx, nil, w, res)
	if err != nil || d != 42 {
		t.Fatalf("Verify = %d, %v; want 42", d, err)
	}
	if got != want || gotWorker != 7 || gotIter != 11 {
		t.Fatalf("Check saw %+v (worker %d, iter %d), want %+v (7, 11)", got, gotWorker, gotIter, want)
	}
	if tk.out != (contention.Out{}) {
		t.Fatalf("output kept after Verify: %+v", tk.out)
	}
	fail = true
	if _, err := tk.Do(ctx, nil, w); err != nil {
		t.Fatal(err)
	}
	if _, err := tk.Verify(ctx, nil, w, res); !errors.Is(err, errBad) {
		t.Fatalf("Verify error %v, want %v", err, errBad)
	}
}

// TestOpTaskPreparesBeforeDo (rmp #3285): the untimed prepare runs the
// workload's Prepare for exactly the worker and iteration of the following
// Do, Do itself never calls it, and a Prepare failure is returned.
func TestOpTaskPreparesBeforeDo(t *testing.T) {
	t.Parallel()
	type wi struct{ worker, iter int }
	var prepared []wi
	bound := wi{-1, -1}
	errPrep := errors.New("prepare failed")
	failPrep := false
	f := &Fixture{name: "probe", fx: contention.Fixture{
		Prepare: func(worker, iter int) error {
			prepared = append(prepared, wi{worker, iter})
			if failPrep {
				return errPrep
			}
			bound = wi{worker, iter}
			return nil
		},
		Op: func(_ context.Context, worker, iter int) (contention.Out, error) {
			if bound != (wi{worker, iter}) {
				return contention.Out{}, errors.New("operation not prepared")
			}
			return contention.Out{Key: uint64(worker), Val: uint64(iter)}, nil
		},
		Check:    func(int, int, contention.Out) (uint64, error) { return 1, nil },
		Teardown: noTeardown,
	}}
	tk := &opTask{f: f}
	ctx := context.Background()
	for i := range int64(3) {
		w := perf.Worker{Index: 2, Width: 4, Iter: i}
		if err := tk.prepare(w); err != nil {
			t.Fatal(err)
		}
		n := len(prepared)
		if _, err := tk.Do(ctx, nil, w); err != nil {
			t.Fatalf("Do after prepare: %v", err)
		}
		if len(prepared) != n {
			t.Fatal("Do called Prepare")
		}
	}
	if len(prepared) != 3 || prepared[2] != (wi{2, 2}) {
		t.Fatalf("prepared %v, want (2,0) (2,1) (2,2)", prepared)
	}
	if _, err := tk.Do(ctx, nil, perf.Worker{Index: 2, Width: 4, Iter: 3}); err == nil {
		t.Fatal("Do of an unprepared operation succeeded")
	}
	failPrep = true
	if err := tk.prepare(perf.Worker{Index: 1, Width: 4, Iter: 0}); !errors.Is(err, errPrep) {
		t.Fatalf("prepare = %v, want %v", err, errPrep)
	}
}

// TestFixtureCloseRunsFinalThenTeardown: Close reports a Final failure and
// still tears down, once.
func TestFixtureCloseRunsFinalThenTeardown(t *testing.T) {
	t.Parallel()
	errFinal := errors.New("end state")
	var order []string
	f := &Fixture{name: "probe", fx: contention.Fixture{
		Final:    func() error { order = append(order, "final"); return errFinal },
		Teardown: func() error { order = append(order, "teardown"); return nil },
	}}
	if err := f.Close(); !errors.Is(err, errFinal) {
		t.Fatalf("Close = %v, want %v", err, errFinal)
	}
	if err := f.Close(); !errors.Is(err, errFinal) {
		t.Fatalf("second Close = %v", err)
	}
	if len(order) != 2 || order[0] != "final" || order[1] != "teardown" {
		t.Fatalf("order %v, want [final teardown]", order)
	}
}
