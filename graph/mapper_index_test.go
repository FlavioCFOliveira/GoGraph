package graph

// mapper_index_test.go — rmp #2404: the shard key index that replaced the
// forward map keeps every key resolvable through deletions, gives memory back,
// and handles intra indices beyond 32 bits.
//
// Layer: short.

import (
	"strconv"
	"testing"
)

// TestMapperKeyIndex_UnplaceKeepsProbeChains releases fifteen keys in sixteen,
// which forces backward-shift deletions inside occupied clusters, and checks every
// survivor still resolves to its id, every released key is gone, and the index
// shrank to a size bounded by the survivors rather than by the peak.
func TestMapperKeyIndex_UnplaceKeepsProbeChains(t *testing.T) {
	t.Parallel()
	m := NewMapper[string]()
	const n = 30000
	ids := make([]NodeID, n)
	for i := range ids {
		ids[i] = m.Intern("k" + strconv.Itoa(i))
	}
	for i, id := range ids {
		if i%16 != 0 && !m.Unplace("k"+strconv.Itoa(i), id) {
			t.Fatalf("Unplace(k%d) = false", i)
		}
	}
	for i, id := range ids {
		got, ok := m.Lookup("k" + strconv.Itoa(i))
		if want := i%16 == 0; ok != want || (ok && got != id) {
			t.Fatalf("Lookup(k%d) = (%d, %v), want (%d, %v)", i, got, ok, id, want)
		}
	}
	slots, keys := 0, 0
	for i := range m.shards {
		s := &m.shards[i]
		slots += len(s.index) * keyGroupSlots
		keys += int(s.indexed)
	}
	if want := (n + 15) / 16; keys != want {
		t.Fatalf("index holds %d keys, want %d", keys, want)
	}
	// Left at the size it grew to for n keys, each shard would keep 256 slots
	// for ~7 survivors; the shrink keeps at most 8 slots per key, plus one
	// minimum table per shard.
	if limit := 8*keys + keyGroupSlots*mapperShardCount; slots > limit {
		t.Fatalf("index keeps %d slots for %d keys, want at most %d: the shrink did not happen", slots, keys, limit)
	}
	if id := m.Intern("k1"); id == ids[1] {
		t.Fatalf("re-interned k1 reused its released id %d", id)
	}
}

// TestMapperKeyIndex_IntraIndexBeyond32Bits places a key at an intra index no
// 32-bit slot can hold and checks it resolves, is found by Intern, and is
// released by Unplace.
func TestMapperKeyIndex_IntraIndexBeyond32Bits(t *testing.T) {
	t.Parallel()
	m := NewMapper[string]()
	const k = "far"
	shard := m.shardFor(k)
	id := packNodeID(shard, 1<<32+5)
	if placed, err := m.PlaceUnborn(k, id); err != nil || !placed {
		t.Fatalf("PlaceUnborn = (%v, %v)", placed, err)
	}
	if got, ok := m.Lookup(k); !ok || got != id {
		t.Fatalf("Lookup = (%d, %v), want (%d, true)", got, ok, id)
	}
	if got, created := m.InternNew(k); created || got != id {
		t.Fatalf("InternNew = (%d, %v), want (%d, false)", got, created, id)
	}
	if !m.Unplace(k, id) {
		t.Fatal("Unplace = false")
	}
	if _, ok := m.Lookup(k); ok {
		t.Fatal("Lookup found the key after Unplace")
	}
	if s := &m.shards[shard]; s.overflow != nil {
		t.Fatal("overflow map kept after its last key was released")
	}
}
