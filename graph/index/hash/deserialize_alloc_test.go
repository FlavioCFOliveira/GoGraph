package hash

// deserialize_alloc_test.go — allocation gate of Index.Deserialize (rmp #2594).
//
// Layer: short.

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// TestDeserialize_AllocsPerEntry pins the per-entry allocation of hydrating an
// index from its snapshot payload. Deserialize allocated a key buffer, an id
// slice and binary.Read's transient byte buffer for every entry, on top of what
// the hydrated index keeps; it now reuses one buffer of each per call. The
// payload holds singleton and three-id entries (the small tier); the budget is
// per entry over the whole call. Measured on this fixture: 5.68 allocations
// per entry before, 3.68 after; the 4.5 budget separates them, and the
// hydrated contents are covered by the package's round-trip tests.
func TestDeserialize_AllocsPerEntry(t *testing.T) {
	const keys = 2000
	src := New[string]()
	for k := range keys {
		src.Insert(fmt.Sprintf("k%05d", k), graph.NodeID(k))
		if k%2 == 0 {
			src.Insert(fmt.Sprintf("k%05d", k), graph.NodeID(keys+k))
			src.Insert(fmt.Sprintf("k%05d", k), graph.NodeID(2*keys+k))
		}
	}
	var buf bytes.Buffer
	if err := src.Serialize(&buf); err != nil {
		t.Fatal(err)
	}
	payload := buf.Bytes()
	dst := New[string]()
	allocs := testing.AllocsPerRun(5, func() {
		if err := dst.Deserialize(bytes.NewReader(payload)); err != nil {
			t.Fatal(err)
		}
	})
	perEntry := allocs / keys
	t.Logf("Deserialize: %.0f allocs for %d entries (%.2f per entry)", allocs, keys, perEntry)
	if perEntry > 4.5 {
		t.Fatalf("Deserialize allocates %.2f objects per entry, want <= 4.5: the per-entry key, id or "+
			"read buffer is back", perEntry)
	}
}
