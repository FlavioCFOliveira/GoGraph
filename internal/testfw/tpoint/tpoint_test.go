//go:build gograph_testpoint

package tpoint_test

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/tpoint"
)

// TestInstall_Actions drives each action through direct Breakpoint calls.
// The subtests install the process-wide hook, so none is parallel.
func TestInstall_Actions(t *testing.T) {
	testfw.Begin(t)

	tests := []struct {
		name string
		run  func(t *testing.T, env *testfw.Env)
	}{
		{"Record keeps every hit in order", func(t *testing.T, env *testfw.Env) {
			rec := tpoint.Record()
			tpoint.Install(t, env, rec)
			want := []string{"test.a", "test.b", "test.a"}
			for _, n := range want {
				crashpoint.Breakpoint(n)
			}
			if got := rec.Names(); !slices.Equal(got, want) {
				t.Fatalf("Record = %q, want %q", got, want)
			}
		}},
		{"Last keeps the most recent hit", func(t *testing.T, env *testfw.Env) {
			last := tpoint.Last()
			tpoint.Install(t, env, last)
			if got := last.Name(); got != "" {
				t.Fatalf("Last before any hit = %q, want empty", got)
			}
			crashpoint.Breakpoint("test.a")
			crashpoint.Breakpoint("test.b")
			if got := last.Name(); got != "test.b" {
				t.Fatalf("Last = %q, want test.b", got)
			}
		}},
		{"FailAt fires on the n-th hit only", func(t *testing.T, env *testfw.Env) {
			fired := 0
			tpoint.Install(t, env, tpoint.FailAt("test.target", 3, func() { fired++ }))
			want := []int{0, 0, 1, 1, 1} // fired after each hit of test.target
			for i, w := range want {
				crashpoint.Breakpoint("test.other") // other names do not count
				crashpoint.Breakpoint("test.target")
				if fired != w {
					t.Fatalf("after hit %d FailAt had fired %d times, want %d", i+1, fired, w)
				}
			}
		}},
		{"actions run in the given order", func(t *testing.T, env *testfw.Env) {
			rec := tpoint.Record()
			var seenBefore []int
			tpoint.Install(t, env,
				tpoint.FailAt("test.order", 1, func() { seenBefore = append(seenBefore, len(rec.Names())) }),
				rec,
			)
			crashpoint.Breakpoint("test.order")
			if !slices.Equal(seenBefore, []int{0}) {
				t.Fatalf("FailAt saw %v recorded names, want [0]: Record ran before the earlier action", seenBefore)
			}
		}},
		{"Yield passes the hit on to later actions", func(t *testing.T, env *testfw.Env) {
			rec := tpoint.Record()
			tpoint.Install(t, env, tpoint.Yield(1), rec)
			crashpoint.Breakpoint("test.yield")
			if got := rec.Names(); !slices.Equal(got, []string{"test.yield"}) {
				t.Fatalf("Record after a yielding hit = %q", got)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			tc.run(t, env)
		})
	}
}

// TestInstall_Uninstalls asserts that the hook is gone at test end: a hit
// after the subtest reaches no action.
func TestInstall_Uninstalls(t *testing.T) {
	testfw.Begin(t)

	rec := tpoint.Record()
	t.Run("installed", func(t *testing.T) {
		env := testfw.Begin(t)
		tpoint.Install(t, env, rec)
		crashpoint.Breakpoint("test.inside")
	})
	crashpoint.Breakpoint("test.outside")
	if got := rec.Names(); !slices.Equal(got, []string{"test.inside"}) {
		t.Fatalf("Record = %q, want only the hit inside the subtest", got)
	}
	// A second Install after the first test ended must not panic.
	t.Run("reinstall", func(t *testing.T) {
		env := testfw.Begin(t)
		tpoint.Install(t, env, tpoint.Record())
	})
}

// TestBarrier_ReleasedAtTestEnd asserts that a barrier still held when its
// test ends is released by the test's cleanup, so the blocked goroutine
// finishes (the package-level leak check in testfw.Main would report it).
func TestBarrier_ReleasedAtTestEnd(t *testing.T) {
	testfw.Begin(t)

	done := make(chan struct{})
	t.Run("held", func(t *testing.T) {
		env := testfw.Begin(t)
		b := tpoint.Barrier("test.held")
		tpoint.Install(t, env, b)
		go func() {
			defer close(done)
			crashpoint.Breakpoint("test.held")
		}()
		select {
		case <-b.Reached():
		case <-done:
			t.Fatal("the goroutine passed test.held without reaching the barrier")
		}
		select {
		case <-done:
			t.Fatal("the goroutine passed the barrier before release")
		default:
		}
	})
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the goroutine is still held 10 s after its test ended: the cleanup did not release the barrier")
	}
}

// TestValidate rejects invalid action arguments.
func TestValidate(t *testing.T) {
	testfw.Begin(t)

	tests := []struct {
		name    string
		action  tpoint.Action
		wantErr bool
	}{
		{"Yield 0", tpoint.Yield(0), false},
		{"Yield 1", tpoint.Yield(1), false},
		{"Yield negative", tpoint.Yield(-0.1), true},
		{"Yield above 1", tpoint.Yield(1.1), true},
		{"Yield NaN", tpoint.Yield(math.NaN()), true},
		{"FailAt valid", tpoint.FailAt("p", 1, func() {}), false},
		{"FailAt empty name", tpoint.FailAt("", 1, func() {}), true},
		{"FailAt n=0", tpoint.FailAt("p", 0, func() {}), true},
		{"FailAt nil fn", tpoint.FailAt("p", 1, nil), true},
		{"Barrier valid", tpoint.Barrier("p"), false},
		{"Barrier empty name", tpoint.Barrier(""), true},
		{"Record", tpoint.Record(), false},
		{"Last", tpoint.Last(), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			if err := tpoint.Validate(tc.action); (err != nil) != tc.wantErr {
				t.Fatalf("Validate = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}

// TestYield_Decisions pins the yield probability edges and the
// reproducibility of the decision sequence for one seed.
func TestYield_Decisions(t *testing.T) {
	env := testfw.Begin(t)

	const draws = 256
	sequence := func(p float64, env *testfw.Env) []bool {
		decide := tpoint.BindYield(tpoint.Yield(p), env)
		out := make([]bool, draws)
		for i := range out {
			out[i] = decide()
		}
		return out
	}
	count := func(s []bool) int {
		n := 0
		for _, b := range s {
			if b {
				n++
			}
		}
		return n
	}
	if n := count(sequence(0, env)); n != 0 {
		t.Fatalf("Yield(0) yielded %d of %d times", n, draws)
	}
	if n := count(sequence(1, env)); n != draws {
		t.Fatalf("Yield(1) yielded %d of %d times", n, draws)
	}
	half := sequence(0.5, env)
	if n := count(half); n == 0 || n == draws {
		t.Fatalf("Yield(0.5) yielded %d of %d times: the decision ignores the generator", n, draws)
	}
	// Iterate derives each iteration's seed from this test's seed and the
	// iteration index only, so two Iterate runs replay the same seeds.
	var a, b []bool
	testfw.Iterate(t, func(t *testing.T, env *testfw.Env) { a = sequence(0.5, env) })
	testfw.Iterate(t, func(t *testing.T, env *testfw.Env) { b = sequence(0.5, env) })
	if !slices.Equal(a, b) {
		t.Fatal("Yield(0.5) produced different sequences from the same seed")
	}
}
