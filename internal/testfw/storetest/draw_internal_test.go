package storetest

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
)

// TestBackendDraw: over drawCount draws the operating-system backend is
// chosen about one time in osOdds (sprint 384 DECISION 733), never outside a
// band of more than four standard deviations, and every simdisk draw gets a
// disk while no operating-system draw does.
func TestBackendDraw(t *testing.T) {
	const drawCount = 200
	env := testfw.Begin(t)
	if _, pinned := engcfg.New(t, env).FS(); pinned {
		t.Skip("GOGRAPH_TEST_PIN pins the backend: the draw is not exercised")
	}
	os := 0
	for range drawCount {
		s := &Store[string, int64]{t: t, env: env, abandoned: map[string]int{}}
		s.draw()
		switch s.backend {
		case BackendOS:
			os++
			if s.disk != nil {
				t.Fatalf("an %s draw has a simulated disk", BackendOS)
			}
		case BackendSim:
			if s.disk == nil {
				t.Fatalf("a %s draw has no simulated disk", BackendSim)
			}
		default:
			t.Fatalf("drew backend %q", s.backend)
		}
	}
	if os < 25 || os > 80 {
		t.Fatalf("%d of %d draws chose %s, want about %d (1 in %d)", os, drawCount, BackendOS, drawCount/osOdds, osOdds)
	}
}
