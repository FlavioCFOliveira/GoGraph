package edgepropseam

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// edgepropseam_test.go — the seam's programming-error contract.
//
// The happy path is exercised by every graph/lpg and cypher test that streams a
// relationship's properties. What only this package can check is that misuse
// fails loudly: a second registration, or a read with no registration or with a
// mismatched value type, panics instead of silently reading nothing. This test
// binary does not link graph/lpg, so both registrations start empty. The tests
// mutate package state and are therefore not parallel.

// resetSeam clears both registrations for the test and restores them afterwards.
func resetSeam(t *testing.T) {
	t.Helper()
	savedByHandle, savedHandleless := byHandle, handleless
	byHandle, handleless = nil, nil
	t.Cleanup(func() { byHandle, handleless = savedByHandle, savedHandleless })
}

// mustPanic runs f and fails unless it panics with a message containing want.
func mustPanic(t *testing.T, want string, f func()) {
	t.Helper()
	defer func() {
		t.Helper()
		r := recover()
		if r == nil {
			t.Fatalf("no panic, want one containing %q", want)
		}
		if msg, _ := r.(string); !strings.Contains(msg, want) {
			t.Fatalf("panic %v, want one containing %q", r, want)
		}
	}()
	f()
}

func TestForEachEdgePropertyByHandle_Contract(t *testing.T) {
	resetSeam(t)
	visit := func(string, int) {}

	mustPanic(t, "no by-handle read registered", func() {
		ForEachEdgePropertyByHandle[int](nil, 1, 2, 3, visit)
	})

	var gotSrc, gotDst graph.NodeID
	var gotHandle uint64
	Register(func(_ any, src, dst graph.NodeID, handle uint64, visit func(string, int)) bool {
		gotSrc, gotDst, gotHandle = src, dst, handle
		visit("w", 7)
		return true
	})
	var visited []string
	if !ForEachEdgePropertyByHandle(nil, 1, 2, 3, func(name string, v int) {
		visited = append(visited, name)
		if v != 7 {
			t.Errorf("visit value = %d, want 7", v)
		}
	}) {
		t.Fatal("ForEachEdgePropertyByHandle = false, want the registered read's true")
	}
	if gotSrc != 1 || gotDst != 2 || gotHandle != 3 || len(visited) != 1 || visited[0] != "w" {
		t.Fatalf("forwarded (%d, %d, %d) visiting %v, want (1, 2, 3) visiting [w]", gotSrc, gotDst, gotHandle, visited)
	}

	mustPanic(t, "no by-handle read registered for value type string", func() {
		ForEachEdgePropertyByHandle[string](nil, 1, 2, 3, func(string, string) {})
	})
	mustPanic(t, "Register called twice", func() {
		Register(func(any, graph.NodeID, graph.NodeID, uint64, func(string, int)) bool { return false })
	})
}

func TestForEachHandlelessEdgeProperty_Contract(t *testing.T) {
	resetSeam(t)

	mustPanic(t, "no handle-less read registered", func() {
		ForEachHandlelessEdgeProperty[int](nil, 1, 2, nil, func(string, int) {})
	})

	var gotSrc, gotDst graph.NodeID
	var gotSnap any
	RegisterHandleless(func(_ any, src, dst graph.NodeID, snap any, visit func(string, int)) {
		gotSrc, gotDst, gotSnap = src, dst, snap
		visit("w", 7)
	})
	visits := 0
	ForEachHandlelessEdgeProperty(nil, 4, 5, "snap", func(name string, v int) {
		visits++
		if name != "w" || v != 7 {
			t.Errorf("visit(%q, %d), want (\"w\", 7)", name, v)
		}
	})
	if gotSrc != 4 || gotDst != 5 || gotSnap != "snap" || visits != 1 {
		t.Fatalf("forwarded (%d, %d, %v) with %d visits, want (4, 5, snap) with 1", gotSrc, gotDst, gotSnap, visits)
	}

	mustPanic(t, "no handle-less read registered for value type string", func() {
		ForEachHandlelessEdgeProperty[string](nil, 4, 5, nil, func(string, string) {})
	})
	mustPanic(t, "RegisterHandleless called twice", func() {
		RegisterHandleless(func(any, graph.NodeID, graph.NodeID, any, func(string, int)) {})
	})
}
