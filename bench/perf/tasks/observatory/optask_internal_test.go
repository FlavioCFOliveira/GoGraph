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
