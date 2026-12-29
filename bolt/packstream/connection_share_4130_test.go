package packstream

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestForConnection_4130: what a connection holds leaves the more alone the more it is, in how
// many steps soever it is taken. While as many connections as there can be take all they get,
// largest pieces first, a smaller piece finds room, and the share of each is there at the end.
func TestForConnection_4130(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const limit = 128 << 20 // what GOMEMLIMIT=1GiB gives
	const share = limit / 8 / 1024
	b := NewInboundBudget(limit)
	open := make([]*InboundBudget, 0, 1024)
	next := func() *InboundBudget {
		if len(open) == cap(open) {
			t.Fatal("more connections than there can be")
		}
		open = append(open, b.ForConnection(1024))
		return open[len(open)-1]
	}
	take := func(c *InboundBudget, piece, most int64) (held int64) {
		for held+piece <= most && c.TryReserve(piece) {
			held += piece
		}
		return held
	}

	// One connection alone, in random pieces: five eighths, less a piece.
	alone, held := next(), int64(0)
	for n := int64(1); alone.TryReserve(n); n = 1 + r.Int64N(1<<20) {
		held += n
	}
	if held > limit/8*5 || held < limit/8*5-1<<20 {
		t.Errorf("one connection holds %d of %d", held, limit)
	}
	alone.Release(held)

	// The audit: 40 want half of a message of 15 MB, and here they keep what they get. A batch of
	// 800 small maps still passes, and one text of 8 KiB beside 256 more that each hold 64 KiB
	// (comment 9524).
	batch := next()
	for range 40 {
		take(next(), 1<<20, 8<<20)
	}
	if got := take(batch, 64<<10, 896<<10); got != 896<<10 {
		t.Errorf("beside 40 large holders one connection gets %d bytes", got)
	}
	batch.Release(896 << 10)
	for range 256 {
		take(next(), 64<<10, 64<<10)
	}
	if got := take(batch, 4<<10, 48<<10); got != 48<<10 {
		t.Errorf("beside 256 holders of 64 KiB more one connection gets %d bytes", got)
	}
	batch.Release(48 << 10)

	// The worst: every further connection takes all it gets, in smaller and smaller pieces.
	for len(open) < cap(open)-1 {
		c := next()
		for piece := int64(1 << 20); piece > 0; piece /= 4 {
			take(c, piece, limit)
		}
		if n := c.held.Load(); n < share {
			t.Fatalf("connection %d holds %d, less than its share of %d", len(open), n, share)
		}
	}
	if got := take(batch, 1<<10, share); got != share {
		t.Errorf("the share of a connection that held nothing: %d bytes, want %d", got, share)
	}
	if got := take(next(), 1<<10, share); got != share {
		t.Errorf("the share of the last connection: %d bytes, want %d", got, share)
	}
	if n := b.remaining.Load(); n < 0 {
		t.Errorf("%d bytes remain", n)
	}
	for _, c := range open {
		c.Release(c.held.Load())
	}
	if n := b.remaining.Load(); n != limit {
		t.Errorf("%d of %d bytes free after the release", n, limit)
	}

	for _, off := range []*InboundBudget{nil, NewInboundBudget(0)} {
		if c := off.ForConnection(1); c.Enabled() || !c.TryReserve(1<<40) {
			t.Error("the view of a disabled budget has a limit")
		}
	}
}
