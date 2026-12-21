package concurrency

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// mix folds v into the running hash h (FNV-1a over the 8 bytes of v).
func mix(h, v uint64) uint64 {
	for range 8 {
		h ^= v & 0xff
		h *= 0x100000001b3
		v >>= 8
	}
	return h
}

// TestCSRReadersMatchSerial runs lock-free readers of one immutable CSR at
// every level (neighbour iteration, neighbour ranges, ids past the snapshot's
// range, and the lazily computed IsSymmetric) and requires each reader's
// result to equal its serial re-run.
func TestCSRReadersMatchSerial(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const nodes, edges = 500, 3000
	a := adjlist.New[int, float64](adjlist.Config{})
	for range edges {
		if err := a.AddEdge(r.IntN(nodes), r.IntN(nodes), float64(r.IntN(1000))/8); err != nil {
			t.Fatalf("AddEdge: %v", err)
		}
	}
	c := csr.BuildFromAdjList(a)
	limit := int(c.MaxNodeID()) + 8 // the last 8 ids are outside the snapshot
	ops := testfw.AtLeast(r, 2000)
	for _, level := range stress.Levels(env) {
		t.Run(fmt.Sprintf("level=%d", level), func(t *testing.T) {
			env := testfw.Begin(t)
			stress.SameAsSerial(t, env, level, func(r *rand.Rand, _ int) uint64 {
				h := uint64(0xcbf29ce484222325)
				for i := range ops {
					id := graph.NodeID(r.IntN(limit))
					for nb, w := range c.NeighboursByID(id) {
						h = mix(mix(h, uint64(nb)), math.Float64bits(w))
					}
					if rg, ok := c.NeighbourRange(id); ok {
						h = mix(h, uint64(rg.Len()))
					}
					if i%512 == 0 && c.IsSymmetric() {
						h = mix(h, 1)
					}
				}
				return h
			}, func(x, y uint64) bool { return x == y })
		})
	}
}
