package selftest_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// opTimeout bounds one inner run: a store lifecycle or a child process.
const opTimeout = 2 * time.Minute

// outcome is what an inner run ended with and everything it reported.
type outcome struct {
	failed bool
	out    string
}

// ─── recording testing.TB ────────────────────────────────────────────────────

// recorder is a testing.TB that records failures, skips and cleanups instead of
// acting on the row's test. Methods it does not override (Name, TempDir) reach
// the real test.
type recorder struct {
	testing.TB
	mu       sync.Mutex
	failed   bool
	skipped  bool
	msgs     []string
	cleanups []func()
}

func (r *recorder) record(msg string, failed, skipped bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, msg)
	r.failed = r.failed || failed
	r.skipped = r.skipped || skipped
}

func (r *recorder) Helper()                         {}
func (r *recorder) Log(args ...any)                 { r.record(fmt.Sprint(args...), false, false) }
func (r *recorder) Logf(format string, args ...any) { r.Log(fmt.Sprintf(format, args...)) }
func (r *recorder) Fail()                           { r.record("Fail", true, false) }
func (r *recorder) Error(args ...any)               { r.record(fmt.Sprint(args...), true, false) }
func (r *recorder) Errorf(format string, args ...any) {
	r.Error(fmt.Sprintf(format, args...))
}
func (r *recorder) FailNow()          { r.Fail(); runtime.Goexit() }
func (r *recorder) Fatal(args ...any) { r.Error(args...); runtime.Goexit() }
func (r *recorder) Fatalf(format string, args ...any) {
	r.Fatal(fmt.Sprintf(format, args...))
}
func (r *recorder) SkipNow()         { r.Skip("SkipNow") }
func (r *recorder) Skip(args ...any) { r.record(fmt.Sprint(args...), false, true); runtime.Goexit() }
func (r *recorder) Skipf(format string, args ...any) {
	r.Skip(fmt.Sprintf(format, args...))
}

func (r *recorder) Failed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failed
}

func (r *recorder) Skipped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.skipped
}

func (r *recorder) Cleanup(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanups = append(r.cleanups, f)
}

// popCleanup removes and returns the last cleanup, nil when none is left.
func (r *recorder) popCleanup() func() {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.cleanups)
	if n == 0 {
		return nil
	}
	f := r.cleanups[n-1]
	r.cleanups = r.cleanups[:n-1]
	return f
}

// recorded runs body with a recorder, then its cleanups in reverse order, each on
// a goroutine of its own so that a Fatal ends only that part.
func recorded(t *testing.T, body func(tb testing.TB)) outcome {
	t.Helper()
	r := &recorder{TB: t}
	run := func(f func()) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			f()
		}()
		<-done
	}
	run(func() { body(r) })
	for f := r.popCleanup(); f != nil; f = r.popCleanup() {
		run(f)
	}
	out := strings.Join(r.msgs, "\n")
	if r.skipped {
		t.Fatalf("the inner test skipped, so it proves nothing:\n%s", out)
	}
	return outcome{failed: r.failed, out: out}
}

// ctxFor returns a context bounded by opTimeout, cancelled when tb ends.
func ctxFor(tb testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	tb.Cleanup(cancel)
	return ctx
}

// ─── child processes ─────────────────────────────────────────────────────────

// innerEnv selects the inner test a child process runs.
const innerEnv = "GOGRAPH_SELFTEST_INNER"

// child runs this test binary on the test functions run selects, TestInner when
// empty, in the given mode. extra are environment entries, which override the
// defaults: a fixed seed and a fresh TMPDIR.
func child(t *testing.T, run, mode string, args []string, extra ...string) outcome {
	t.Helper()
	if run == "" {
		run = "^TestInner$"
	}
	argv := append([]string{"-test.run=" + run, "-test.count=1", "-test.v"}, args...)
	env := append([]string{innerEnv + "=" + mode, "GOGRAPH_TEST_SEED=ABC", "TMPDIR=" + t.TempDir()}, extra...)
	return command(t, "", env, os.Args[0], argv...)
}

// command runs a program in dir with the parent's environment, without the
// variables that steer the framework, plus env.
func command(t *testing.T, dir string, env []string, name string, args ...string) outcome {
	t.Helper()
	cmd := exec.CommandContext(ctxFor(t), name, args...) //nolint:gosec // G204: this test binary or the go command, with arguments this package builds
	cmd.Dir = dir
	// A passing -race child otherwise sleeps one second at exit.
	goRace := "GORACE=atexit_sleep_ms=0"
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		switch {
		case k == "GORACE":
			goRace = "GORACE=" + strings.TrimSpace(v) + " atexit_sleep_ms=0"
		case strings.HasPrefix(k, "GOGRAPH_TEST_"), k == innerEnv, k == "SOAK_FULL", k == "GOGRAPH_NIGHTLY":
		default:
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(append(cmd.Env, goRace), env...)
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("run %v: %v\n%s", cmd.Args, err, buf.String())
	}
	return outcome{failed: err != nil, out: buf.String()}
}

// lines returns the lines of out that start with prefix, without it.
func lines(out, prefix string) []string {
	var got []string
	for l := range strings.Lines(out) {
		if rest, ok := strings.CutPrefix(strings.TrimRight(l, "\n"), prefix); ok {
			got = append(got, rest)
		}
	}
	return got
}
