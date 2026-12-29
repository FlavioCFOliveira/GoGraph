package cypher

// f2_stmt_memory_pool_test.go — rmp #3532 FINDING 5788, decision D650: an
// engine over a store whose memory budget only tracks (MemoryBudgetBytes 0)
// owns a statement pool that honours EngineOptions.MemoryBudget and holds
// query memory only; an engine over a store with a finite budget draws from
// the store's shared pool. Before the fix every engine used the store's pool,
// so MemoryBudget bounded nothing and the pool reported the store's metadata
// as query memory.
//
// Layer: short.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

func TestF2StatementPoolFollowsTheStoreBudget(t *testing.T) {
	t.Parallel()
	const budget = 8 << 20
	cases := []struct {
		name         string
		storeBudget  int64 // lpg.Config.MemoryBudgetBytes
		memoryBudget int64 // EngineOptions.MemoryBudget
		wantShared   bool
		wantNil      bool
		wantLimit    int64
	}{
		{"tracking store, positive budget", 0, budget, false, false, budget},
		{"tracking store, zero budget tracks", 0, 0, false, false, 0},
		{"tracking store, negative budget disables", 0, -1, false, true, 0},
		{"finite store ignores the option", 192 << 20, budget, true, false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := lpgtest.New[string, float64](t, lpg.Config{MemoryBudgetBytes: c.storeBudget}, codec.String(), codec.Float64Weight())
			eng := NewEngineWithOptions(g, EngineOptions{MemoryBudget: c.memoryBudget})
			t.Cleanup(func() { _ = eng.Close() })
			shared := g.SharedMemoryBudget().Pool()
			switch {
			case c.wantNil:
				if eng.memPool != nil {
					t.Fatal("tracking is on; want it off")
				}
				return
			case c.wantShared:
				if eng.memPool != shared {
					t.Fatal("the engine does not draw from the store's finite budget")
				}
				return
			}
			if eng.memPool == nil || eng.memPool == shared {
				t.Fatalf("engine pool %p, store pool %p; want an engine-owned pool", eng.memPool, shared)
			}
			if l := eng.memPool.Limit(); l != c.wantLimit {
				t.Fatalf("pool limit %d, want %d", l, c.wantLimit)
			}
			if u := eng.memPool.Used(); u != 0 {
				t.Fatalf("a fresh engine's pool holds %d B (store metadata?), want 0", u)
			}
		})
	}

	// The bound is enforced: a statement waiting on a pool held at its limit
	// is refused with the typed error.
	g := lpgtest.StringFloat64(t)
	eng := NewEngineWithOptions(g, EngineOptions{MemoryBudget: budget, MemoryAdmissionWait: -1})
	t.Cleanup(func() { _ = eng.Close() })
	f2Write(t, eng, `UNWIND range(1, 2000) AS i CREATE (:F2M {s: 'v-' + toString(i)})`)
	const sortQ = `MATCH (n:F2M) RETURN n.s AS s ORDER BY s DESC`
	if rows := f2Exec(t, eng, sortQ, nil); len(rows) != 2000 { // learns the plan's peak
		t.Fatalf("sort returned %d rows, want 2000", len(rows))
	}
	_, hold, err := eng.memPool.Begin(context.Background(), budget, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	if _, err := eng.Run(context.Background(), sortQ, nil); !errors.Is(err, ErrMemoryPoolExhausted) {
		t.Fatalf("Run on a full pool = %v, want ErrMemoryPoolExhausted", err)
	}
}
