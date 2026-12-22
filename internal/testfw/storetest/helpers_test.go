package storetest_test

// Shared helpers of the storetest tests: a recording testing.TB that runs an
// inner test body and its cleanups (the store's epilogue) without failing the
// outer test, child-process runs of TestInner, and randgen workloads.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// recTB is a testing.TB that records failures, skips and cleanups instead of
// acting on the real test, so a test can assert that an inner body — a store
// left open, a lying fsync — makes the store's epilogue fail. Methods it does
// not override (Name, TempDir, Context, Setenv) reach the real test.
type recTB struct {
	testing.TB
	mu       sync.Mutex
	failed   bool
	skipped  bool
	msgs     []string
	cleanups []func()
}

func (r *recTB) Helper() {}

func (r *recTB) record(msg string, fail bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, msg)
	r.failed = r.failed || fail
}

func (r *recTB) Fail()                             { r.record("Fail", true) }
func (r *recTB) FailNow()                          { r.record("FailNow", true); runtime.Goexit() }
func (r *recTB) Error(args ...any)                 { r.record(fmt.Sprint(args...), true) }
func (r *recTB) Errorf(format string, args ...any) { r.record(fmt.Sprintf(format, args...), true) }
func (r *recTB) Fatal(args ...any)                 { r.record(fmt.Sprint(args...), true); runtime.Goexit() }
func (r *recTB) Fatalf(format string, args ...any) {
	r.record(fmt.Sprintf(format, args...), true)
	runtime.Goexit()
}
func (r *recTB) Log(args ...any)                 { r.record(fmt.Sprint(args...), false) }
func (r *recTB) Logf(format string, args ...any) { r.record(fmt.Sprintf(format, args...), false) }
func (r *recTB) Skip(args ...any)                { r.skip(fmt.Sprint(args...)) }
func (r *recTB) Skipf(format string, args ...any) {
	r.skip(fmt.Sprintf(format, args...))
}
func (r *recTB) SkipNow() { r.skip("SkipNow") }

func (r *recTB) skip(msg string) {
	r.mu.Lock()
	r.msgs = append(r.msgs, msg)
	r.skipped = true
	r.mu.Unlock()
	runtime.Goexit()
}

func (r *recTB) Failed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failed
}

func (r *recTB) Skipped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.skipped
}

func (r *recTB) Cleanup(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanups = append(r.cleanups, f)
}

// output returns every recorded message, one per line.
func (r *recTB) output() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.msgs, "\n")
}

// runInner runs body with a recording TB on its own goroutine (so a Fatal
// ends only the body), then its cleanups in reverse order, each on its own
// goroutine, and returns the recorder.
func runInner(t *testing.T, body func(tb testing.TB)) *recTB {
	t.Helper()
	r := &recTB{TB: t}
	runGoexit(func() { body(r) })
	for {
		r.mu.Lock()
		n := len(r.cleanups)
		if n == 0 {
			r.mu.Unlock()
			return r
		}
		f := r.cleanups[n-1]
		r.cleanups = r.cleanups[:n-1]
		r.mu.Unlock()
		runGoexit(f)
	}
}

// runGoexit runs f on a new goroutine and waits for it, whether it returns or
// calls runtime.Goexit.
func runGoexit(f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	<-done
}

// ─── child processes ─────────────────────────────────────────────────────────

const (
	// innerEnv selects the mode of TestInner; it runs only in a child process
	// started by a parent test of this package.
	innerEnv = "GOGRAPH_STORETEST_INNER"
	// childTimeout bounds every child process.
	childTimeout = 2 * time.Minute
)

// runChild runs TestInner of this test binary in mode with the extra
// environment entries (GOGRAPH_TEST_* of the parent are dropped) and returns
// its combined output and exit status.
func runChild(t *testing.T, env *testfw.Env, mode string, extra ...string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), childTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInner$", "-test.count=1", "-test.v") //nolint:gosec // G204: re-executes this test binary with fixed arguments
	// atexit_sleep_ms=0 removes the race runtime's one-second exit sleep from
	// every passing child; the parent's other GORACE options are kept.
	goRace := "atexit_sleep_ms=0"
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if k == "GORACE" {
			if v = strings.TrimSpace(v); v != "" {
				goRace = v + " " + goRace
			}
			continue
		}
		if strings.HasPrefix(k, "GOGRAPH_TEST_") || k == innerEnv || k == "TMPDIR" {
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	cmd.Env = append(cmd.Env, innerEnv+"="+mode, "TMPDIR="+env.TempDir(), "GORACE="+goRace)
	cmd.Env = append(cmd.Env, extra...)
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return buf.String(), 0
	case errors.As(err, &exitErr):
		return buf.String(), exitErr.ExitCode()
	}
	t.Fatalf("run child: %v\n%s", err, buf.String())
	return "", 0
}

// line returns the first line of out that starts with prefix, without the
// prefix, and whether there is one.
func line(out, prefix string) (string, bool) {
	for l := range strings.Lines(out) {
		if rest, ok := strings.CutPrefix(strings.TrimRight(l, "\n"), prefix); ok {
			return rest, true
		}
	}
	return "", false
}

// ─── workloads ───────────────────────────────────────────────────────────────

// workload returns a random workload of at least ops operations with deletes,
// label changes, rollbacks and schema changes (randgen.Workload).
func workload(r *rand.Rand, ops int) []randgen.Tx {
	spec := randgen.WorkloadSpec{Txs: max(ops/2, 1), RollbackProb: 0.1, DDLProb: 0.05, MaxValueBytes: 2000}
	for {
		w := randgen.Workload(r, spec)
		n := 0
		for i := range w {
			n += len(w[i].Ops)
			if n >= ops {
				return w[:i+1]
			}
		}
		spec.Txs *= 2
	}
}
