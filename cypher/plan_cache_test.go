package cypher

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// newTestEntry returns an entry with no plan; a test tells entries apart by
// identity.
func newTestEntry() *planCacheEntry { return &planCacheEntry{} }

// TestPlanCache_HitMissEviction pins the hit / miss / eviction contract of ONE
// shard.
//
// The cache is sharded (rmp #2852) and evicts by S3-FIFO per shard (rmp #3047),
// so an eviction order is only defined WITHIN a shard. The three-key eviction
// order this test asserts is therefore driven through an explicitly single-shard
// cache. The cross-shard invariants — an exact total bound, a clamped shard
// count, per-shard eviction order — are asserted in plan_cache_shard_test.go.
func TestPlanCache_HitMissEviction(t *testing.T) {
	t.Parallel()
	c := newPlanCacheWithShards(3, 1)

	// Miss → store → hit.
	if _, ok := c.get("a"); ok {
		t.Fatalf("get on empty cache returned hit")
	}
	got, existed := c.loadOrStore("a", newTestEntry())
	if existed {
		t.Fatalf("loadOrStore reported existing entry on first insert")
	}
	if got == nil {
		t.Fatal("loadOrStore returned nil entry")
	}
	if _, ok := c.get("a"); !ok {
		t.Fatalf("get after store missed")
	}

	// Fill to capacity.
	c.loadOrStore("b", newTestEntry())
	c.loadOrStore("c", newTestEntry())
	if c.Len() != 3 {
		t.Fatalf("Len = %d; want 3", c.Len())
	}

	// Insert one more — must evict one entry. "a" is hit a second time, so the
	// eviction promotes it to the main queue and the victim is "b", the oldest
	// key not reused.
	c.get("a")
	c.loadOrStore("d", newTestEntry())
	if c.Len() != 3 {
		t.Fatalf("Len after eviction = %d; want 3", c.Len())
	}
	if _, ok := c.get("b"); ok {
		t.Fatalf("eviction did not drop 'b'")
	}
	for _, k := range []string{"a", "c", "d"} {
		if _, ok := c.get(k); !ok {
			t.Fatalf("expected key %q to remain in cache", k)
		}
	}
}

func TestPlanCache_NonPositiveCapacity_UsesDefault(t *testing.T) {
	t.Parallel()
	for _, cap := range []int{0, -1, -1024} {
		c := newPlanCache(cap)
		if c.Capacity() != DefaultPlanCacheCapacity {
			t.Errorf("newPlanCache(%d).Capacity() = %d; want %d",
				cap, c.Capacity(), DefaultPlanCacheCapacity)
		}
	}
}

func TestPlanCache_LoadOrStore_IsIdempotent(t *testing.T) {
	t.Parallel()
	c := newPlanCache(4)
	first := newTestEntry()
	second := newTestEntry()

	got1, existed1 := c.loadOrStore("a", first)
	if existed1 || got1 != first {
		t.Fatalf("first store: existed=%v got==first? %v", existed1, got1 == first)
	}
	got2, existed2 := c.loadOrStore("a", second)
	if !existed2 {
		t.Fatalf("second store: existed=false; want true")
	}
	if got2 != first {
		t.Fatalf("second store overwrote first entry")
	}
}

func TestPlanCache_BoundedUnderChurn(t *testing.T) {
	t.Parallel()
	const (
		cap      = 32
		distinct = 10_000
	)
	c := newPlanCache(cap)
	for i := 0; i < distinct; i++ {
		c.loadOrStore(fmt.Sprintf("q-%d", i), newTestEntry())
		if got := c.Len(); got > cap {
			t.Fatalf("insert %d: Len = %d exceeds the declared total bound %d", i, got, cap)
		}
	}
	// distinct is three orders of magnitude above cap, so every shard has been
	// offered far more keys than its own bound and the cache is saturated.
	if c.Len() != cap {
		t.Fatalf("after %d distinct inserts Len = %d; want exactly %d",
			distinct, c.Len(), cap)
	}
}

func TestPlanCache_ConcurrentLoadOrStore(t *testing.T) {
	t.Parallel()
	const (
		cap         = 64
		goroutines  = 32
		insertsEach = 256
	)
	c := newPlanCache(cap)

	var hits, stores atomic.Int64
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(g int) {
			defer wg.Done()
			for i := 0; i < insertsEach; i++ {
				// Half the keys are shared across goroutines, half
				// are goroutine-private — exercises both hit and
				// store paths under contention.
				var key string
				if i%2 == 0 {
					key = fmt.Sprintf("shared-%d", i%(cap/2))
				} else {
					key = fmt.Sprintf("g%d-%d", g, i)
				}
				_, existed := c.loadOrStore(key, newTestEntry())
				if existed {
					hits.Add(1)
				} else {
					stores.Add(1)
				}
			}
		}(g)
	}
	wg.Wait()

	if hits.Load() == 0 {
		t.Fatal("expected at least some loadOrStore calls to hit; got zero")
	}
	if stores.Load() == 0 {
		t.Fatal("expected at least some loadOrStore calls to store; got zero")
	}
	if c.Len() > cap {
		t.Fatalf("Len = %d exceeds cap=%d under contention", c.Len(), cap)
	}
}

// TestEngineOptions_PlanCacheCapacity_Applied builds an Engine with each value of
// the option and reads the capacity from the engine's own cache.
func TestEngineOptions_PlanCacheCapacity_Applied(t *testing.T) {
	testfw.Begin(t).Parallel()
	g := lpgtest.StringFloat64(t)
	for _, tc := range []struct {
		name    string
		opt     int
		wantCap int
	}{
		{"zero falls back", 0, DefaultPlanCacheCapacity},
		{"negative falls back", -7, DefaultPlanCacheCapacity},
		{"positive applied", 128, 128},
		{"small applied", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewEngineWithOptions(g, EngineOptions{PlanCacheCapacity: tc.opt})
			if got := e.cache.Capacity(); got != tc.wantCap {
				t.Fatalf("the engine's plan cache holds %d entries; want %d", got, tc.wantCap)
			}
		})
	}
}
