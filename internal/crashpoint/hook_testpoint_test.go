//go:build gograph_testpoint

package crashpoint_test

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// mustPanic runs fn and returns the panic value's message, failing the test
// when fn returns normally.
func mustPanic(t *testing.T, fn func()) (msg string) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("call did not panic")
		}
		s, ok := r.(string)
		if !ok {
			t.Fatalf("panic value %T(%v), want string", r, r)
		}
		msg = s
	}()
	fn()
	return ""
}

// TestSetHook_Testpoint pins the gograph_testpoint contract of task #3638.
// The subtests install the process-wide hook, so none of them is parallel.
func TestSetHook_Testpoint(t *testing.T) {
	testfw.Begin(t)

	tests := []struct {
		name string
		run  func(t *testing.T)
	}{
		{"hook receives every name in order", func(t *testing.T) {
			var got []string
			restore := crashpoint.SetHook(func(n string) { got = append(got, n) })
			defer restore()
			want := []string{"test.a", "test.b", "test.a"}
			for _, n := range want {
				crashpoint.Breakpoint(n)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("hook saw %q, want %q", got, want)
			}
		}},
		{"empty name is not delivered", func(t *testing.T) {
			calls := 0
			restore := crashpoint.SetHook(func(string) { calls++ })
			defer restore()
			crashpoint.Breakpoint("")
			if calls != 0 {
				t.Fatalf("hook called %d times for an empty name, want 0", calls)
			}
		}},
		{"restore uninstalls", func(t *testing.T) {
			calls := 0
			restore := crashpoint.SetHook(func(string) { calls++ })
			restore()
			crashpoint.Breakpoint("test.after-restore")
			if calls != 0 {
				t.Fatalf("hook called %d times after restore, want 0", calls)
			}
		}},
		{"second SetHook panics", func(t *testing.T) {
			restore := crashpoint.SetHook(func(string) {})
			defer restore()
			msg := mustPanic(t, func() { crashpoint.SetHook(func(string) {}) })
			if !strings.Contains(msg, "while a hook is installed") {
				t.Fatalf("panic %q does not name the installed hook", msg)
			}
		}},
		{"nil hook panics", func(t *testing.T) {
			msg := mustPanic(t, func() { crashpoint.SetHook(nil) })
			if !strings.Contains(msg, "nil hook") {
				t.Fatalf("panic %q does not name the nil hook", msg)
			}
		}},
		{"stale restore keeps a later hook", func(t *testing.T) {
			first := crashpoint.SetHook(func(string) {})
			first()
			calls := 0
			second := crashpoint.SetHook(func(string) { calls++ })
			defer second()
			first() // idempotent: must not uninstall the second hook
			crashpoint.Breakpoint("test.later")
			if calls != 1 {
				t.Fatalf("later hook called %d times, want 1", calls)
			}
		}},
		{"concurrent hits are all delivered", func(t *testing.T) {
			const goroutines, hits = 8, 200
			var n atomic.Int64
			restore := crashpoint.SetHook(func(string) { n.Add(1) })
			defer restore()
			var wg sync.WaitGroup
			for range goroutines {
				wg.Go(func() {
					for range hits {
						crashpoint.Breakpoint("test.concurrent")
					}
				})
			}
			wg.Wait()
			if got := n.Load(); got != goroutines*hits {
				t.Fatalf("hook saw %d hits, want %d", got, goroutines*hits)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}
