package packstream

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestMaxHeld_4152: a connection can hold exactly MaxHeld bytes of a pool nobody else uses.
func TestMaxHeld_4152(t *testing.T) {
	r := testfw.Begin(t).Rand()
	limits := []int64{1, 2, 63, 64, 65, 1 << 10, 32 << 20, 1 << 30}
	for i := range 1000 {
		limit := 1 + r.Int64N(1<<r.IntN(40))
		if i < len(limits) {
			limit = limits[i]
		}
		b := NewInboundBudget(limit)
		n := 1 + r.IntN(2000)
		most := b.MaxHeld()
		if !b.ForConnection(n).TryReserve(most) {
			t.Fatalf("limit %d, %d connections: %d bytes are refused", limit, n, most)
		}
		b = NewInboundBudget(limit)
		if b.ForConnection(n).TryReserve(most + 1) {
			t.Fatalf("limit %d, %d connections: %d bytes are taken", limit, n, most+1)
		}
	}
}
