package packstream

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestReserveStep_4115: a decode holds of the shared budget little more than it uses, and
// takes it in few steps. It took 1 MiB for a message of a few bytes, which refused those of
// other connections.
func TestReserveStep_4115(t *testing.T) {
	testfw.Begin(t)
	for _, c := range []struct {
		name            string
		cost, each      int64
		held, mostSteps int64
	}{
		{"a small message", 100, 10, 4 << 10, 1},
		{"a message of 100 KiB", 100 << 10, 50, 200 << 10, 6},
		{"a message of 10 MiB", 10 << 20, 100, 11 << 20, 20},
		{"one large collection", 10 << 20, 10 << 20, 10 << 20, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := NewInboundBudget(1 << 30)
			d := &Decoder{shared: b}
			var used, steps int64
			for used < c.cost {
				before := b.remaining.Load()
				if err := d.reserveShared(c.each); err != nil {
					t.Fatal(err)
				}
				used += c.each
				if b.remaining.Load() != before {
					steps++
				}
			}
			if held := b.limit - b.remaining.Load(); held < used || held > c.held || steps > c.mostSteps {
				t.Errorf("%d bytes used: %d held, want at most %d; %d steps, want at most %d", used, held, c.held, steps, c.mostSteps)
			}
			d.ReleaseInboundBudget()
			if b.remaining.Load() != b.limit {
				t.Errorf("%d bytes are not given back", b.limit-b.remaining.Load())
			}
		})
	}
}
