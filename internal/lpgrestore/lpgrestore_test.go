package lpgrestore

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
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
	var gotTarget SlotTarget
	fn := func(g any, src graph.NodeID, props []EdgeProperty[int], target SlotTarget) error {
		gotSrc, gotLen, gotTarget = src, len(props), target
		return want
	}
	withRegistration(t, fn, func() {
		target := SlotTarget{HandlelessOnly: true, MintedAbove: 9}
		err := RestoreEdgeProperties[int](struct{}{}, 7, []EdgeProperty[int]{{Value: 1}, {Value: 2}}, target)
		if !errors.Is(err, want) || gotSrc != 7 || gotLen != 2 || gotTarget != target {
			t.Fatalf("err=%v src=%d len=%d target=%+v", err, gotSrc, gotLen, gotTarget)
		}
	})
}

// TestRestoreEdgeProperties_ProgrammingErrorsPanic pins the fail-stop cases: no
// registration, a registration for another value type, and a second Register.
func TestRestoreEdgeProperties_ProgrammingErrorsPanic(t *testing.T) {
	withRegistration(t, nil, func() {
		mustPanic(t, "unregistered", func() { _ = RestoreEdgeProperties[int](nil, 0, nil, SlotTarget{}) })
	})
	fn := func(any, graph.NodeID, []EdgeProperty[string], SlotTarget) error { return nil }
	withRegistration(t, fn, func() {
		mustPanic(t, "value type mismatch", func() { _ = RestoreEdgeProperties[int](nil, 0, nil, SlotTarget{}) })
		mustPanic(t, "second Register", func() { Register(fn) })
	})
}

// TestRestoreEdgeRelTypeSlots_Routes pins that the call reaches the registered
// function with its arguments and returns its results unchanged, and that a
// missing or second registration panics.
func TestRestoreEdgeRelTypeSlots_Routes(t *testing.T) {
	prev := relTypeSlots
	defer func() { relTypeSlots = prev }()

	relTypeSlots = nil
	mustPanic(t, "unregistered", func() { _, _ = RestoreEdgeRelTypeSlots(nil, 0, nil) })

	want := errors.New("refused")
	var gotSrc graph.NodeID
	var gotLen int
	fn := func(g any, src graph.NodeID, recs []EdgeSlotRelType) (int, error) {
		gotSrc, gotLen = src, len(recs)
		return 3, want
	}
	RegisterRelTypeSlots(fn)
	missing, err := RestoreEdgeRelTypeSlots(struct{}{}, 9, []EdgeSlotRelType{{Name: "A"}, {Name: "B"}})
	if !errors.Is(err, want) || missing != 3 || gotSrc != 9 || gotLen != 2 {
		t.Fatalf("missing=%d err=%v src=%d len=%d", missing, err, gotSrc, gotLen)
	}
	mustPanic(t, "second RegisterRelTypeSlots", func() { RegisterRelTypeSlots(fn) })
}

// TestSetEdgeLabelSlotsIfFree_Routes pins the same for the label-slot write.
func TestSetEdgeLabelSlotsIfFree_Routes(t *testing.T) {
	prev := labelSlots
	defer func() { labelSlots = prev }()

	labelSlots = nil
	mustPanic(t, "unregistered", func() { _, _ = SetEdgeLabelSlotsIfFree(nil, 0, nil, mvcc.Tx{}) })

	want := errors.New("refused")
	var gotSrc graph.NodeID
	var gotLen int
	fn := func(adj any, src graph.NodeID, writes []LabelSlot, tx mvcc.Tx) (int, error) {
		gotSrc, gotLen = src, len(writes)
		return 1, want
	}
	RegisterLabelSlots(fn)
	n, err := SetEdgeLabelSlotsIfFree(struct{}{}, 4, []LabelSlot{{Idx: 0}}, mvcc.Tx{})
	if !errors.Is(err, want) || n != 1 || gotSrc != 4 || gotLen != 1 {
		t.Fatalf("n=%d err=%v src=%d len=%d", n, err, gotSrc, gotLen)
	}
	mustPanic(t, "second RegisterLabelSlots", func() { RegisterLabelSlots(fn) })
}
