//go:build !race && !gograph_invariants

package lpg_test

// get_property_allocs_4238_test.go — a property read at a snapshot allocates its value at most (rmp
// #4238). The race build is left out, where a sync.Pool drops one of four objects, and that with
// invariants, which uses no cursor again.
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestPropertyAtSnapshotAllocates_4238(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	if err := g.SetNodeProperty("a", "p", lpg.BoolValue(true)); err != nil {
		t.Fatal(err)
	}
	s := g.BeginRead()
	defer g.EndRead(s)
	if err := g.SetNodeProperty("a", "p", lpg.BoolValue(false)); err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(200, func() {
		v, ok := g.GetNodePropertyAsOf("a", "p", s)
		if b, isBool := v.Bool(); !ok || !isBool || !b {
			t.Fatalf("p is %v (%v), want what it was at the snapshot", v, ok)
		}
	}); n > 1 {
		t.Errorf("%v objects for each read", n)
	}
	// Without a snapshot the newest state is read.
	if v, _ := g.GetNodeProperty("a", "p"); v != lpg.BoolValue(false) {
		t.Errorf("p is %v at the newest state", v)
	}
}
