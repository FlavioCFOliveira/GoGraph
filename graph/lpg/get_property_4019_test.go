//go:build !race

// Under -race a pool drops buffers at random.

package lpg_test

import (
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestKeyedReadsReuseTheirBuffer_4019: a read that names its nodes by key takes the 40 KB buffer of
// the key's version walk from a pool.
func TestKeyedReadsReuseTheirBuffer_4019(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	if err := g.AddEdge("a", "b", 1); err != nil {
		t.Fatal(err)
	}
	if err := g.SetNodeProperty("a", "p", lpg.Int64Value(7)); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		keys uint64
		read func() bool
	}{
		"GetNodeProperty": {1, func() bool { v, ok := g.GetNodeProperty("a", "p"); n, _ := v.Int64(); return ok && n == 7 }},
		"NodeProperties":  {1, func() bool { return len(g.NodeProperties("a")) == 1 }},
		"HasEdge":         {2, func() bool { ok, err := g.HasEdge(t.Context(), "a", "b"); return ok && err == nil }},
	} {
		const calls = 400
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range calls {
			if !c.read() {
				t.Fatalf("%s: wrong answer", name)
			}
		}
		runtime.ReadMemStats(&after)
		if per := (after.TotalAlloc - before.TotalAlloc) / calls; per > c.keys*20_000 {
			t.Errorf("%s allocates %d bytes a call", name, per)
		}
	}
}
