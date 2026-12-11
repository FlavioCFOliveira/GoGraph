package inedgeseam

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// inedgeseam_test.go — the seam's programming-error contract and forwarding.
// The walk itself is exercised by the graph/lpg and cypher tests that read
// through it. This test binary does not link graph/adjlist or graph/lpg, so the
// registrations start empty. The test mutates package state and is therefore
// not parallel.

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

type stopAll struct{}

func (stopAll) VisitInSource(graph.NodeID) bool { return true }

func TestRegistration_Contract(t *testing.T) {
	savedAdj, savedView := adjFn, viewFn
	adjFn, viewFn = nil, nil
	t.Cleanup(func() { adjFn, viewFn = savedAdj, savedView })

	mustPanic(t, "no adjacency walk registered", func() { AnyInSourceAdj(nil, 1, nil, &Scratch{}, stopAll{}) })
	mustPanic(t, "no view read registered", func() { AnyInSource(nil, 1, &Scratch{}, stopAll{}) })
	mustPanic(t, "nil function", func() { RegisterAdj(nil) })
	mustPanic(t, "nil function", func() { RegisterView(nil) })

	var gotDst graph.NodeID
	RegisterAdj(func(_ any, dst graph.NodeID, _ func(*mvcc.CommitInfo, uint64) bool, _ *Scratch, v Visitor) bool {
		gotDst = dst
		return v.VisitInSource(dst)
	})
	RegisterView(func(view any, dst graph.NodeID, sc *Scratch, v Visitor) bool {
		return AnyInSourceAdj(view, dst+1, nil, sc, v)
	})
	if !AnyInSource(nil, 41, &Scratch{}, stopAll{}) || gotDst != 42 {
		t.Fatalf("AnyInSource forwarded dst %d, want 42 and a stop", gotDst)
	}
	mustPanic(t, "RegisterAdj called twice", func() { RegisterAdj(adjFn) })
	mustPanic(t, "RegisterView called twice", func() { RegisterView(viewFn) })
}

type stopSlot struct{}

func (stopSlot) VisitSlot(uint64, uint32) bool { return true }

// TestSlotRegistration_Contract: the slot read's registrations panic on a
// missing, nil or second registration, and SlotsTo forwards through the view
// read to the adjacency read (rmp #3340).
func TestSlotRegistration_Contract(t *testing.T) {
	savedAdj, savedView := adjSlotsFn, viewSlotsFn
	adjSlotsFn, viewSlotsFn = nil, nil
	t.Cleanup(func() { adjSlotsFn, viewSlotsFn = savedAdj, savedView })

	mustPanic(t, "no adjacency slot read registered", func() { SlotsToAdj(nil, 1, 2, nil, stopSlot{}) })
	mustPanic(t, "no view slot read registered", func() { SlotsTo(nil, 1, 2, stopSlot{}) })
	mustPanic(t, "nil function", func() { RegisterAdjSlots(nil) })
	mustPanic(t, "nil function", func() { RegisterViewSlots(nil) })

	var gotSrc, gotDst graph.NodeID
	RegisterAdjSlots(func(_ any, src, dst graph.NodeID, _ func(*mvcc.CommitInfo, uint64) bool, v SlotVisitor) (bool, int) {
		gotSrc, gotDst = src, dst
		return v.VisitSlot(7, 9), 3
	})
	RegisterViewSlots(func(view any, src, dst graph.NodeID, v SlotVisitor) (bool, int) {
		return SlotsToAdj(view, src+1, dst+1, nil, v)
	})
	if stopped, reads := SlotsTo(nil, 40, 41, stopSlot{}); !stopped || reads != 3 || gotSrc != 41 || gotDst != 42 {
		t.Fatalf("SlotsTo forwarded (%d, %d), returned (%v, %d); want (41, 42), (true, 3)", gotSrc, gotDst, stopped, reads)
	}
	mustPanic(t, "RegisterAdjSlots called twice", func() { RegisterAdjSlots(adjSlotsFn) })
	mustPanic(t, "RegisterViewSlots called twice", func() { RegisterViewSlots(viewSlotsFn) })
}
