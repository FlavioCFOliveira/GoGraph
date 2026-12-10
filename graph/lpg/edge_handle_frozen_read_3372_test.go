package lpg

import (
	"context"
	"strconv"
	"testing"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// TestEdgePropertyByHandle_FrozenDifferential pins the read by handle on a
// frozen block (rmp #3372), whose dense scalar columns are read in place by
// [Graph.EdgePropertyByHandleIDAsOf] rather than through [edgePropFrozen.get]:
// a hub of random degree gets, per key, values of one kind or of mixed kinds,
// on a random fraction of its edges (so the freeze emits sparse, dense with a
// validity bitmap and dense without one), is frozen, and every (handle, key)
// read must equal both the model and the frozen block's general read.
func TestEdgePropertyByHandle_FrozenDifferential(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		g := New[string, float64](adjlist.Config{})
		defer func() { _ = g.Close() }() // an in-memory graph; Close cannot fail here
		deg := rapid.IntRange(1, 2*handleIndexMinDegree+8).Draw(rt, "deg")
		const dsts, keys = 5, 4
		hs := make([]uint64, deg)
		for i := range deg {
			h, err := g.AddEdgeH("hub", "d"+strconv.Itoa(i%dsts), 1)
			if err != nil {
				rt.Fatal(err)
			}
			hs[i] = h
		}
		model := make([]map[string]PropertyValue, deg)
		for i := range model {
			model[i] = map[string]PropertyValue{}
		}
		for k := range keys {
			key := "k" + strconv.Itoa(k)
			kind := rapid.IntRange(0, 7).Draw(rt, "kind")
			mixed := rapid.IntRange(0, 4).Draw(rt, "mixed") == 0
			fill := []int{25, 90, 100}[rapid.IntRange(0, 2).Draw(rt, "fill")]
			for i := range deg {
				if rapid.IntRange(1, 100).Draw(rt, "p") > fill {
					continue
				}
				kd := kind
				if mixed {
					kd = rapid.IntRange(0, 7).Draw(rt, "kd")
				}
				v := genPropValue(rt, kd)
				if err := g.SetEdgePropertyByHandle("hub", "d"+strconv.Itoa(i%dsts), hs[i], key, v); err != nil {
					rt.Fatal(err)
				}
				model[i][key] = v
			}
		}
		g.AdjList().Compact(context.Background())
		hub := adjNodeID(g, "hub")
		v := propsOf(g.adj.LoadEntryAux(hub))
		if !v.none() && v.f == nil {
			rt.Fatalf("aux after Compact is %T, want *edgePropFrozen", g.adj.LoadEntryAux(hub))
		}
		for i, h := range hs {
			dst := adjNodeID(g, "d"+strconv.Itoa(i%dsts))
			for k := range keys + 1 { // the last key is never written
				key := "k" + strconv.Itoa(k)
				want, present := model[i][key]
				got, ok := g.EdgePropertyByHandleIDAsOf(hub, dst, h, key, nil)
				if ok != present || (ok && !eqPV(got, want)) {
					rt.Fatalf("slot %d key %s: by handle %v/%v, want %v/%v", i, key, got, ok, want, present)
				}
				if pid, known := g.pkeys.Lookup(key); known && v.f != nil {
					if ref, rok := v.f.get(pid, i); rok != ok || (ok && !eqPV(ref, got)) {
						rt.Fatalf("slot %d key %s: by handle %v/%v, frozen get %v/%v", i, key, got, ok, ref, rok)
					}
				}
			}
			// A handle read towards another neighbour finds nothing.
			if o := (i + 1) % dsts; o < deg {
				wrong := adjNodeID(g, "d"+strconv.Itoa(o))
				if _, ok := g.EdgePropertyByHandleIDAsOf(hub, wrong, h, "k0", nil); ok {
					rt.Fatalf("slot %d: a read towards another neighbour found a value", i)
				}
			}
		}
	})
}
