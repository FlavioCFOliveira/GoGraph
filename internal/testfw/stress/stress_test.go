package stress_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// mutantEnv names the mutant a re-executed test binary runs in
// TestHelperMutant.
const mutantEnv = "GOGRAPH_STRESS_MUTANT"

// TestRunDistributesGoroutinesAndOps requires every level to start exactly
// Level goroutines with indices 0..Level-1, the operations divided as
// documented, the workers assigned round-robin, and a distinct generator per
// goroutine.
func TestRunDistributesGoroutinesAndOps(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		name    string
		workers int
		ops     int
		levels  []int
	}{
		{"one-worker-even", 1, 64, []int{1, 8}},
		{"three-workers-remainder", 3, 29, []int{1, 7, 8}},
		{"fewer-ops-than-goroutines", 2, 5, []int{8}},
		{"zero-ops", 1, 0, []int{4}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			for _, level := range tc.levels {
				ops := make([]int, level)
				kind := make([]int, level)
				first := make([]uint64, level)
				var calls atomic.Int64
				workers := make([]stress.Worker, tc.workers)
				for k := range workers {
					workers[k] = func(_ context.Context, g *stress.Goroutine) error {
						calls.Add(1)
						if g.Level != level {
							return errors.New("wrong Level")
						}
						ops[g.Index] = g.Ops
						kind[g.Index] = k
						first[g.Index] = g.Rand.Uint64()
						return nil
					}
				}
				res := stress.Run(t, env, stress.Config{Workers: workers, Ops: tc.ops, Levels: []int{level}})
				if got := calls.Load(); got != int64(level) {
					t.Fatalf("level %d: %d worker calls, want %d", level, got, level)
				}
				if len(res.Levels) != 1 || res.Levels[0].Goroutines != level || res.Levels[0].Ops != tc.ops {
					t.Fatalf("level %d: result %+v", level, res.Levels)
				}
				sum := 0
				for i, o := range ops {
					sum += o
					want := tc.ops / level
					if i < tc.ops%level {
						want++
					}
					if o != want {
						t.Fatalf("level %d: goroutine %d got %d ops, want %d", level, i, o, want)
					}
					if kind[i] != i%tc.workers {
						t.Fatalf("level %d: goroutine %d ran worker %d, want %d", level, i, kind[i], i%tc.workers)
					}
				}
				if sum != tc.ops {
					t.Fatalf("level %d: ops sum %d, want %d", level, sum, tc.ops)
				}
				if s := slices.Clone(first); len(slices.Compact(sortU64(s))) != level {
					t.Fatalf("level %d: goroutines share a generator: first draws %v", level, first)
				}
			}
		})
	}
}

func sortU64(s []uint64) []uint64 { slices.Sort(s); return s }

// TestRunOverlapsGoroutines requires every goroutine of a level to be running
// at the same time: each waits until all have arrived, which completes only
// when the harness started them concurrently.
func TestRunOverlapsGoroutines(t *testing.T) {
	env := testfw.Begin(t)
	const level = stress.MaxShortLevel
	var wg sync.WaitGroup
	wg.Add(level)
	stress.Run(t, env, stress.Config{
		Workers: []stress.Worker{func(ctx context.Context, _ *stress.Goroutine) error {
			wg.Done()
			arrived := make(chan struct{})
			go func() { wg.Wait(); close(arrived) }()
			select {
			case <-arrived:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}},
		Ops:    level,
		Levels: []int{level},
		Stall:  30 * time.Second,
	})
}

// TestLevels requires the published levels of the active layer.
func TestLevels(t *testing.T) {
	env := testfw.Begin(t)
	want := map[testfw.LayerKind][]int{
		testfw.Short:   {1, 8},
		testfw.Soak:    {1, 8, 64},
		testfw.Nightly: {1, 8, 64, 256, 1024},
	}[testfw.Layer()]
	if got := stress.Levels(env); !slices.Equal(got, want) {
		t.Fatalf("Levels = %v in layer %v, want %v", got, testfw.Layer(), want)
	}
}

// TestSameAsSerialAcceptsDeterministicWork requires SameAsSerial to pass work
// that depends only on its generator and part, at every short level.
func TestSameAsSerialAcceptsDeterministicWork(t *testing.T) {
	env := testfw.Begin(t)
	for _, parts := range []int{1, 2, stress.MaxShortLevel} {
		var calls atomic.Int64
		stress.SameAsSerial(t, env, parts, func(r *rand.Rand, part int) []uint64 {
			calls.Add(1)
			out := make([]uint64, 16)
			for i := range out {
				out[i] = r.Uint64() ^ uint64(part)
			}
			return out
		}, slices.Equal[[]uint64])
		if got := calls.Load(); got != int64(2*parts) {
			t.Fatalf("parts %d: work ran %d times, want %d (serial + concurrent)", parts, got, 2*parts)
		}
	}
}

// mutants are the deliberately broken workloads TestHelperMutant runs in a
// child process; each must make the child fail with the listed output.
var mutants = map[string]func(t *testing.T, env *testfw.Env){
	// One worker fails at once; the others loop until stopped, so a broken
	// stop flag would turn this into a stall.
	"error-stop": func(t *testing.T, env *testfw.Env) {
		stress.Run(t, env, stress.Config{
			Workers: []stress.Worker{
				func(_ context.Context, g *stress.Goroutine) error {
					if g.Index == 0 {
						return errors.New("injected failure")
					}
					for !g.Stopped() {
						time.Sleep(time.Millisecond)
					}
					return nil
				},
			},
			Ops:    8,
			Levels: []int{8},
			Stall:  20 * time.Second,
		})
	},
	"panic": func(t *testing.T, env *testfw.Env) {
		stress.Run(t, env, stress.Config{
			Workers: []stress.Worker{func(context.Context, *stress.Goroutine) error { panic("injected panic") }},
			Ops:     2, Levels: []int{2},
		})
	},
	"goexit": func(t *testing.T, env *testfw.Env) {
		stress.Run(t, env, stress.Config{
			Workers: []stress.Worker{func(context.Context, *stress.Goroutine) error {
				// t.FailNow in a worker ends the goroutine this way; the
				// harness must report it, not count it as success.
				runtime.Goexit()
				return nil
			}},
			Ops: 1, Levels: []int{1},
		})
	},
	// AB/BA lock order with a handshake: a guaranteed deadlock.
	"deadlock": func(t *testing.T, env *testfw.Env) {
		var a, b sync.Mutex
		ready := [2]chan struct{}{make(chan struct{}), make(chan struct{})}
		stress.Run(t, env, stress.Config{
			Workers: []stress.Worker{func(_ context.Context, g *stress.Goroutine) error {
				first, second := &a, &b
				if g.Index == 1 {
					first, second = &b, &a
				}
				first.Lock()
				close(ready[g.Index])
				<-ready[1-g.Index]
				second.Lock()
				return nil
			}},
			Ops: 2, Levels: []int{2}, Stall: 500 * time.Millisecond,
		})
	},
	// A worker that hangs but honours cancellation: a stall, not a deadlock.
	"stall": func(t *testing.T, env *testfw.Env) {
		stress.Run(t, env, stress.Config{
			Workers: []stress.Worker{func(ctx context.Context, _ *stress.Goroutine) error {
				<-ctx.Done()
				return nil
			}},
			Ops: 1, Levels: []int{1}, Stall: 300 * time.Millisecond,
		})
	},
	// A worker that leaves a goroutine behind: the testfw leak check fires.
	"leak": func(t *testing.T, env *testfw.Env) {
		never := make(chan struct{})
		stress.Run(t, env, stress.Config{
			Workers: []stress.Worker{func(context.Context, *stress.Goroutine) error {
				go func() { <-never }()
				return nil
			}},
			Ops: 1, Levels: []int{1},
		})
	},
	// Unsynchronised map writes from every worker: the race detector fires.
	"race": func(t *testing.T, env *testfw.Env) {
		m := map[int]int{}
		stress.Run(t, env, stress.Config{
			Workers: []stress.Worker{func(_ context.Context, g *stress.Goroutine) error {
				for i := range 1000 {
					m[i%16] = g.Index
				}
				return nil
			}},
			Ops: 4, Levels: []int{4},
		})
	},
	// A shared counter read as the result: the result depends on scheduling.
	"same-as-serial": func(t *testing.T, env *testfw.Env) {
		var shared atomic.Int64
		stress.SameAsSerial(t, env, 4, func(_ *rand.Rand, _ int) int64 {
			return shared.Add(1)
		}, func(a, b int64) bool { return a == b })
	},
	// A level above the cap in the short layer.
	"short-level-cap": func(t *testing.T, env *testfw.Env) {
		stress.Run(t, env, stress.Config{
			Workers: []stress.Worker{func(context.Context, *stress.Goroutine) error { return nil }},
			Ops:     64, Levels: []int{64},
		})
	},
}

// TestHelperMutant is not a test: it runs the mutant named by
// GOGRAPH_STRESS_MUTANT when TestDetectorsFire re-executes the test binary.
func TestHelperMutant(t *testing.T) {
	name := os.Getenv(mutantEnv)
	if name == "" {
		t.Skip("helper process for TestDetectorsFire; runs only in a child process")
	}
	env := testfw.Begin(t)
	m, ok := mutants[name]
	if !ok {
		t.Fatalf("unknown mutant %q", name)
	}
	m(t, env)
}

// TestDetectorsFire runs each mutant in a child process and requires the
// child to fail with the detector's report and the reproduce line.
func TestDetectorsFire(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		mutant string
		want   []string
		reject []string
		skip   string
	}{
		{mutant: "error-stop", want: []string{"level 8, goroutine 0: injected failure", "REPRODUCE:"}, reject: []string{"stall", "deadlock"}},
		{mutant: "panic", want: []string{"worker panic: injected panic", "stress_test.go", "REPRODUCE:"}},
		{mutant: "goexit", want: []string{"worker called runtime.Goexit"}},
		{mutant: "deadlock", want: []string{"deadlock: level 2", "2 of 2 workers still running", "sync.(*Mutex).Lock", "REPRODUCE:"}},
		{mutant: "stall", want: []string{"stall: level 1 did not complete within 300ms", "REPRODUCE:"}, reject: []string{"deadlock"}},
		{mutant: "leak", want: []string{"found unexpected goroutines", "REPRODUCE:"}},
		{mutant: "race", want: []string{"WARNING: DATA RACE"}, skip: raceSkip()},
		{mutant: "same-as-serial", want: []string{"SameAsSerial: part", "differs from the serial result", "REPRODUCE:"}},
		{mutant: "short-level-cap", want: []string{"level 64 exceeds 8"}, skip: shortSkip()},
	}
	for _, tc := range cases {
		t.Run(tc.mutant, func(t *testing.T) {
			if tc.skip != "" {
				t.Skip(tc.skip)
			}
			out, err := runChild(t, tc.mutant)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() == 0 {
				t.Fatalf("child for mutant %q did not fail (err %v):\n%s", tc.mutant, err, out)
			}
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Errorf("child output lacks %q:\n%s", w, out)
				}
			}
			for _, r := range tc.reject {
				if strings.Contains(out, r) {
					t.Errorf("child output contains %q:\n%s", r, out)
				}
			}
		})
	}
}

// runChild re-executes the test binary on TestHelperMutant with the mutant
// selected, and returns its combined output and exit error.
func runChild(t *testing.T, mutant string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHelperMutant$", "-test.count=1", "-test.v") //nolint:gosec // G204: re-executes this test binary with fixed arguments
	cmd.Env = childEnv(mutantEnv + "=" + mutant)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// childEnv is the parent's environment plus extra, with
// atexit_sleep_ms=0 appended to GORACE: a passing -race child otherwise
// sleeps one second at exit (TSAN's default), while race reports still fail
// it.
func childEnv(extra ...string) []string {
	goRace := "atexit_sleep_ms=0"
	var env []string
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if k == "GORACE" {
			if v = strings.TrimSpace(v); v != "" {
				goRace = v + " " + goRace
			}
			continue
		}
		if k == mutantEnv {
			continue
		}
		env = append(env, kv)
	}
	return append(append(env, "GORACE="+goRace), extra...)
}

func raceSkip() string {
	if raceEnabled {
		return ""
	}
	return "environment precondition: the race-detector row needs a -race build"
}

func shortSkip() string {
	if testfw.Layer() == testfw.Short {
		return ""
	}
	return "environment precondition: the short-layer cap applies only in the short layer"
}
