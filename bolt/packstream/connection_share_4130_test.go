package packstream

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestForConnection_4130: what a connection holds beyond its share leaves a part of the pool
// alone, in how many steps soever it is taken, and the share of each other one is found there.
func TestForConnection_4130(t *testing.T) {
	testfw.Begin(t)
	const limit = 32 * connectionShare
	b := NewInboundBudget(limit)
	take := func(c *InboundBudget, n int64) (held int64) {
		for c.TryReserve(n) {
			held += n
		}
		return held
	}
	greedy := b.ForConnection()
	if held := take(greedy, connectionShare/16); held != limit-limit/reservedFraction {
		t.Errorf("one connection holds %d of %d", held, limit)
	}
	others := make([]*InboundBudget, 0, limit/reservedFraction/connectionShare)
	for i := range limit / reservedFraction / connectionShare {
		c := b.ForConnection()
		if c.TryReserve(connectionShare + 1) {
			t.Errorf("connection %d took more than its share of what is kept", i)
		}
		if held := take(c, connectionShare/16); held != connectionShare {
			t.Errorf("connection %d holds %d, want its share of %d", i, held, connectionShare)
		}
		others = append(others, c)
	}
	if b.remaining.Load() != 0 {
		t.Errorf("%d bytes left", b.remaining.Load())
	}
	for _, c := range others {
		c.Release(connectionShare)
		if n := c.held.Load(); n != 0 {
			t.Errorf("%d bytes held after the release", n)
		}
	}
	greedy.Release(limit / 2)
	if !greedy.TryReserve(limit / 4) {
		t.Error("no room after a release")
	}
	for _, off := range []*InboundBudget{nil, NewInboundBudget(0)} {
		if c := off.ForConnection(); c.Enabled() || !c.TryReserve(1<<40) {
			t.Error("the view of a disabled budget has a limit")
		}
	}
}
