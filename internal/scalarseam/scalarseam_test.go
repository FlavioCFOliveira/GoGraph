package scalarseam

import (
	"strings"
	"testing"
)

// scalarseam_test.go — the seam's programming-error contract. The happy path is
// exercised by the graph/lpg and cypher tests that read a Date unboxed. This test
// binary does not link graph/lpg, so the registration starts empty. The test
// mutates package state and is therefore not parallel.

type fakeScalar struct{ days int64 }

func mustPanic(t *testing.T, want string, f func()) {
	t.Helper()
	defer func() {
		t.Helper()
		msg, _ := recover().(string)
		if !strings.Contains(msg, want) {
			t.Fatalf("panic %q, want one containing %q", msg, want)
		}
	}()
	f()
}

func TestDateDays_Contract(t *testing.T) {
	saved := dateDays
	dateDays = nil
	t.Cleanup(func() { dateDays = saved })

	mustPanic(t, "no Date read registered", func() { DateDays(fakeScalar{}) })

	RegisterDateDays(func(s fakeScalar) (int64, bool) { return s.days, s.days != 0 })
	if d, ok := DateDays(fakeScalar{days: 15842}); !ok || d != 15842 {
		t.Fatalf("DateDays = %d, %v; want 15842, true", d, ok)
	}
	if _, ok := DateDays(fakeScalar{}); ok {
		t.Fatal("DateDays of a non-Date = true")
	}
	mustPanic(t, "no Date read registered", func() { DateDays(0) })
	mustPanic(t, "called twice", func() {
		RegisterDateDays(func(fakeScalar) (int64, bool) { return 0, false })
	})
}
