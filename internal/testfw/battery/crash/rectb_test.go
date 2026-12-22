package crash_test

// A recording testing.TB that runs an inner test body and its cleanups (the
// store's epilogue) without failing the outer test, so a detector test can
// assert that a broken store makes the body fail. Copied from the storetest
// tests (internal/testfw/storetest/helpers_test.go), whose test helpers are
// not importable. runGated uses it to gate known product defects.
// This file is shared, byte for byte, with internal/testfw/battery/ioerr.

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// recTB records failures, skips and cleanups instead of acting on the real
// test. Methods it does not override (Name, TempDir, Context, Setenv) reach
// the real test.
type recTB struct {
	testing.TB
	mu       sync.Mutex
	failed   bool
	skipped  bool
	msgs     []string
	failMsgs []string
	cleanups []func()
}

func (r *recTB) Helper() {}

func (r *recTB) record(msg string, fail bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, msg)
	if fail {
		r.failed = true
		r.failMsgs = append(r.failMsgs, msg)
	}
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
func (r *recTB) Log(args ...any)                  { r.record(fmt.Sprint(args...), false) }
func (r *recTB) Logf(format string, args ...any)  { r.record(fmt.Sprintf(format, args...), false) }
func (r *recTB) Skip(args ...any)                 { r.skip(fmt.Sprint(args...)) }
func (r *recTB) Skipf(format string, args ...any) { r.skip(fmt.Sprintf(format, args...)) }
func (r *recTB) SkipNow()                         { r.skip("SkipNow") }

func (r *recTB) skip(msg string) {
	r.mu.Lock()
	r.msgs = append(r.msgs, msg)
	r.skipped = true
	r.mu.Unlock()
	runtime.Goexit()
}

func (r *recTB) Skipped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.skipped
}

func (r *recTB) Failed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failed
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

// Known product defects runGated gates, by storecheck signature.
const (
	findingPageLeak = "rmp #3744 (index.bin page leak after I/O errors)"
)

// knownDefect returns the defect that explains every failure in msgs: each
// failure is a storecheck report whose every finding carries the signature
// of one known defect. It returns "" when any failure or finding is not
// explained.
func knownDefect(msgs []string) string {
	refs := map[string]bool{}
	for _, m := range msgs {
		if !strings.Contains(m, "fails storecheck") {
			return ""
		}
		findings := 0
		for l := range strings.Lines(m) {
			l = strings.TrimSpace(l)
			if !strings.HasPrefix(l, "L1 ") && !strings.HasPrefix(l, "L2 ") && !strings.HasPrefix(l, "L3 ") {
				continue
			}
			switch {
			case strings.Contains(l, "page-leak pages/index.bin") && strings.Contains(l, "reachable from no structure"):
				refs[findingPageLeak] = true
			default:
				return ""
			}
			findings++
		}
		if findings == 0 {
			return ""
		}
	}
	var out []string
	for _, r := range []string{findingPageLeak} {
		if refs[r] {
			out = append(out, r)
		}
	}
	return strings.Join(out, "; ")
}

// runGated runs body, which may open storetest stores, with a recording TB
// and then its cleanups (the stores' epilogues). A failure that consists only
// of known-defect storecheck signatures skips t through testfw.AwaitsFix
// (with GOGRAPH_TEST_AWAITSFIX=1 it fails t); any other failure fails t with
// the recorded output; a body that skipped skips t.
func runGated(t *testing.T, body func(tb testing.TB)) {
	t.Helper()
	rec := runInner(t, body)
	out := rec.output()
	if !rec.Failed() {
		if rec.Skipped() { // a gate inside the body (testfw.AwaitsFix) or a pin conflict
			t.Skipf("%s", out)
		}
		return
	}
	if ref := knownDefect(rec.failMsgs); ref != "" {
		t.Logf("%s", out)
		testfw.AwaitsFix(t, ref)
	}
	t.Fatalf("%s", out)
}
