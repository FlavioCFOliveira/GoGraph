package lpgrestore

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// withRegistration runs f with restore set to fn and puts the previous value
// back afterwards. This package does not import graph/lpg, so nothing else is
// registered in its test binary.
func withRegistration(t *testing.T, fn any, f func()) {
	t.Helper()
	prev := restore
	restore = fn
	defer func() { restore = prev }()
	f()
}

func mustPanic(t *testing.T, name string, f func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("%s: no panic", name)
		}
	}()
	f()
}

// TestRestoreEdgeProperties_Routes pins that the call reaches the registered
// function with its arguments and returns its error unchanged.
func TestRestoreEdgeProperties_Routes(t *testing.T) {
	want := errors.New("refused")
	var gotSrc graph.NodeID
	var gotLen int
	fn := func(g any, src graph.NodeID, props []EdgeProperty[int]) error {
		gotSrc, gotLen = src, len(props)
		return want
	}
	withRegistration(t, fn, func() {
		err := RestoreEdgeProperties[int](struct{}{}, 7, []EdgeProperty[int]{{Value: 1}, {Value: 2}})
		if !errors.Is(err, want) || gotSrc != 7 || gotLen != 2 {
			t.Fatalf("err=%v src=%d len=%d", err, gotSrc, gotLen)
		}
	})
}

// TestRestoreEdgeProperties_ProgrammingErrorsPanic pins the fail-stop cases: no
// registration, a registration for another value type, and a second Register.
func TestRestoreEdgeProperties_ProgrammingErrorsPanic(t *testing.T) {
	withRegistration(t, nil, func() {
		mustPanic(t, "unregistered", func() { _ = RestoreEdgeProperties[int](nil, 0, nil) })
	})
	fn := func(any, graph.NodeID, []EdgeProperty[string]) error { return nil }
	withRegistration(t, fn, func() {
		mustPanic(t, "value type mismatch", func() { _ = RestoreEdgeProperties[int](nil, 0, nil) })
		mustPanic(t, "second Register", func() { Register(fn) })
	})
}
