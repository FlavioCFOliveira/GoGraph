package cypher

// node_prop_prefetch_test.go — a lazy node backed by a batch read answers every
// property and Date read exactly as the shared resolver does (rmp #3336).
//
// Layer: short.

import (
	"fmt"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// prefetchValue draws a stored value of every kind the batch handles directly
// (the scalars, a Date) or hands back to the shared resolver (a DateTime, a
// list, bytes).
func prefetchValue(rt *rapid.T, label string) lpg.PropertyValue {
	switch rapid.IntRange(0, 7).Draw(rt, label+"/kind") {
	case 0:
		return lpg.StringValue(rapid.StringN(0, 8, -1).Draw(rt, label+"/s"))
	case 1:
		return lpg.Int64Value(rapid.Int64().Draw(rt, label+"/i"))
	case 2:
		return lpg.Float64Value(rapid.Float64().Draw(rt, label+"/f"))
	case 3:
		return lpg.BoolValue(rapid.Bool().Draw(rt, label+"/b"))
	case 4:
		return lpg.DateValue(time.Unix(rapid.Int64Range(-1<<34, 1<<34).Draw(rt, label+"/d")*86400, 0).UTC())
	case 5:
		return lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalLocalDateTime, Seconds: rapid.Int64Range(0, 1<<32).Draw(rt, label+"/ldt")})
	case 6:
		return lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(3), lpg.StringValue("y")})
	default:
		return lpg.BytesValue([]byte{1, 2})
	}
}

// TestNodePropPrefetch_MatchesSharedResolver checks, for any node, any set of
// batched keys and any read — a batched key, twice; a key outside the batch;
// another node's id — that the batch answers NodeProperty and NodeDateProperty
// exactly as [lazyNodeResolver] does, at a snapshot that later writes do not
// reach.
func TestNodePropPrefetch_MatchesSharedResolver(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		g := lpg.New[string, float64](adjlist.Config{})
		defer func() { _ = g.Close() }()
		for _, n := range []string{"a", "b"} {
			if err := g.AddNode(n); err != nil {
				rt.Fatal(err)
			}
		}
		nKeys := rapid.IntRange(1, 14).Draw(rt, "nKeys")
		key := func(i int) string { return fmt.Sprintf("k%02d", i) }
		for i := range nKeys {
			for _, n := range []string{"a", "b"} {
				if rapid.Bool().Draw(rt, n+key(i)) {
					if err := g.SetNodeProperty(n, key(i), prefetchValue(rt, n+key(i))); err != nil {
						rt.Fatal(err)
					}
				}
			}
		}
		snap := g.BeginRead()
		defer g.EndRead(snap)
		if err := g.SetNodeProperty("a", key(0), lpg.StringValue("after the snapshot")); err != nil {
			rt.Fatal(err)
		}
		view := g.ReadAt(snap)
		aID, _ := g.AdjList().Mapper().Lookup("a")
		bID, _ := g.AdjList().Mapper().Lookup("b")
		all := make([]string, nKeys+1)
		for i := range nKeys {
			all[i] = key(i)
		}
		all[nKeys] = "never-set"
		batch := rapid.SliceOfNDistinct(rapid.SampledFrom(all), 1, len(all), func(s string) string { return s }).Draw(rt, "batch")
		var p nodePropPrefetch
		p.fill(view, uint64(aID), batch)
		shared := lazyNodeResolver{g: view}
		for _, id := range []uint64{uint64(aID), uint64(aID), uint64(bID)} {
			for _, k := range all {
				got, gotOK := p.NodeProperty(id, k)
				want, wantOK := shared.NodeProperty(id, k)
				if gotOK != wantOK || (wantOK && !expr.Equivalent(got, want)) || (wantOK && fmt.Sprintf("%T %v", got, got) != fmt.Sprintf("%T %v", want, want)) {
					rt.Fatalf("NodeProperty(%d, %q): batch (%v, %v), shared (%v, %v)", id, k, got, gotOK, want, wantOK)
				}
				gd, gIs, gp := p.NodeDateProperty(id, k)
				wd, wIs, wp := shared.NodeDateProperty(id, k)
				if gd != wd || gIs != wIs || gp != wp {
					rt.Fatalf("NodeDateProperty(%d, %q): batch (%d, %v, %v), shared (%d, %v, %v)", id, k, gd, gIs, gp, wd, wIs, wp)
				}
			}
		}
	})
}
