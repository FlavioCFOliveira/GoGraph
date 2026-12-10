package reltypeseam

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// reltypeseam_test.go — the seam's programming-error contract. The happy path
// is exercised by the graph/lpg and cypher tests that evaluate typed pattern
// predicates. This test binary does not link graph/lpg, so the registration
// starts empty. The test mutates package state and is therefore not parallel.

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

func TestSlotCarriesType_Contract(t *testing.T) {
	saved := slotType
	slotType = nil
	t.Cleanup(func() { slotType = saved })

	mustPanic(t, "no per-slot type read registered", func() { SlotCarriesType(nil, 1, 2, 3, 4, 5) })
	mustPanic(t, "nil function", func() { Register(nil) })

	var got [5]uint64
	Register(func(_ any, src, dst graph.NodeID, handle uint64, cell, relType uint32) bool {
		got = [5]uint64{uint64(src), uint64(dst), handle, uint64(cell), uint64(relType)}
		return true
	})
	if !SlotCarriesType(nil, 1, 2, 3, 4, 5) {
		t.Fatal("SlotCarriesType = false, want the registered read's true")
	}
	if got != [5]uint64{1, 2, 3, 4, 5} {
		t.Fatalf("forwarded %v, want [1 2 3 4 5]", got)
	}
	mustPanic(t, "Register called twice", func() {
		Register(func(any, graph.NodeID, graph.NodeID, uint64, uint32, uint32) bool { return false })
	})
}

func TestSlotCellOfHandle_Contract(t *testing.T) {
	saved := slotCell
	slotCell = nil
	t.Cleanup(func() { slotCell = saved })

	mustPanic(t, "no per-handle cell read registered", func() { SlotCellOfHandle(nil, 1, 2, 3) })
	mustPanic(t, "nil function", func() { RegisterSlotCell(nil) })

	var got [3]uint64
	RegisterSlotCell(func(_ any, src, dst graph.NodeID, handle uint64) (uint32, bool) {
		got = [3]uint64{uint64(src), uint64(dst), handle}
		return 7, true
	})
	if cell, ok := SlotCellOfHandle(nil, 1, 2, 3); !ok || cell != 7 {
		t.Fatalf("SlotCellOfHandle = (%d, %v), want the registered read's (7, true)", cell, ok)
	}
	if got != [3]uint64{1, 2, 3} {
		t.Fatalf("forwarded %v, want [1 2 3]", got)
	}
	mustPanic(t, "RegisterSlotCell called twice", func() {
		RegisterSlotCell(func(any, graph.NodeID, graph.NodeID, uint64) (uint32, bool) { return 0, false })
	})
}
