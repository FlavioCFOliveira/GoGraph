package cypher

import (
	"fmt"
	"testing"
)

// TestPlanCache_S3FIFO_OneShotKeysDoNotDisplaceReusedKeys pins the property the
// S3-FIFO policy was adopted for (rmp #3047), in one shard of capacity 10: a
// small queue of 1 entry, a main-queue target of 9 and a ghost of 9 hashes.
//
//  1. Insert k0..k9 (small queue, oldest k0); hit k0..k4 twice each.
//  2. Insert x: the eviction promotes k0..k4 to the main queue and drops k5,
//     the oldest key not reused, remembering its hash in the ghost.
//  3. Insert k5 again: it is found in the ghost and enters the main queue.
//  4. Insert 20 one-shot keys: each eviction takes the small queue's oldest
//     entry, so k0..k5 all survive. Under LRU, k5 — never hit since it was
//     re-inserted — would have been evicted within ten inserts.
func TestPlanCache_S3FIFO_OneShotKeysDoNotDisplaceReusedKeys(t *testing.T) {
	t.Parallel()
	c := newPlanCacheWithShards(10, 1)
	k := make([]string, 10)
	for i := range k {
		k[i] = fmt.Sprintf("k%d", i)
		c.loadOrStore(k[i], newTestEntry(k[i]))
	}
	for i := range 5 {
		for range 2 {
			if _, ok := c.get(k[i]); !ok {
				t.Fatalf("get(%s) missed before any eviction", k[i])
			}
		}
	}

	c.loadOrStore("x", newTestEntry("x"))
	if _, ok := c.get(k[5]); ok {
		t.Fatalf("%s survived; the oldest key not reused must be the victim", k[5])
	}
	for i := range 5 {
		if _, ok := c.get(k[i]); !ok {
			t.Fatalf("%s was evicted; a key hit twice must be promoted, not dropped", k[i])
		}
	}

	c.loadOrStore(k[5], newTestEntry(k[5]))
	for i := range 20 {
		key := fmt.Sprintf("once-%d", i)
		c.loadOrStore(key, newTestEntry(key))
	}
	for i := range 6 {
		if _, ok := c.get(k[i]); !ok {
			t.Errorf("%s was evicted by a stream of one-shot keys; main-queue entries must survive it", k[i])
		}
	}
	if got := c.Len(); got != 10 {
		t.Fatalf("Len = %d; want 10", got)
	}
}

// TestPlanCache_S3FIFO_MainQueueEvictionTerminates drives a one-entry shard,
// where the main-queue target and the ghost are both zero: promoting a key hit
// twice overfills the main queue at once, and its eviction must decrement the
// key's frequency to zero and drop it rather than cycle forever.
func TestPlanCache_S3FIFO_MainQueueEvictionTerminates(t *testing.T) {
	t.Parallel()
	c := newPlanCacheWithShards(1, 1)
	prev := "a"
	c.loadOrStore(prev, newTestEntry(prev))
	for i := range 5 {
		for range 3 {
			c.get(prev)
		}
		next := fmt.Sprintf("n%d", i)
		c.loadOrStore(next, newTestEntry(next))
		if _, ok := c.get(next); !ok {
			t.Fatalf("insert %d: the fresh key %q is not cached", i, next)
		}
		if _, ok := c.get(prev); ok {
			t.Fatalf("insert %d: %q survived in a one-entry cache", i, prev)
		}
		if got := c.Len(); got != 1 {
			t.Fatalf("insert %d: Len = %d; want 1", i, got)
		}
		prev = next
	}
}

// TestPlanCache_FreshInsert_IsNotEvicted verifies that a freshly inserted entry
// is never immediately evicted when the cache is at capacity — only a
// pre-existing entry is. It drives a single-shard cache so the Len assertion
// does not depend on which shard each key hashes to; the sharded form is
// TestPlanCache_FreshInsertSurvives_AnyShard.
func TestPlanCache_FreshInsert_IsNotEvicted(t *testing.T) {
	t.Parallel()
	c := newPlanCacheWithShards(2, 1)

	c.loadOrStore("x", newTestEntry("x"))
	c.loadOrStore("y", newTestEntry("y"))
	c.loadOrStore("z", newTestEntry("z"))

	if _, ok := c.get("z"); !ok {
		t.Error("freshly inserted entry z was evicted; expected it to survive")
	}
	if c.Len() != 2 {
		t.Fatalf("Len = %d; want 2", c.Len())
	}
}
