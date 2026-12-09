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
