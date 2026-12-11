package lpg

// property_scalars_3336_test.go — the batch read of several properties of one
// node answers each key exactly as the single-key read does (rmp #3336).
//
// Layer: short.

import (
	"fmt"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// genPropertyValue draws a value of every kind a bag stores: the four scalars,
// a Date (compact record), a DateTime (general temporal record), a list, and
// bytes, which promote the bag to the map tier.
func genPropertyValue(rt *rapid.T, label string) PropertyValue {
	switch rapid.IntRange(0, 7).Draw(rt, label+"/kind") {
	case 0:
		return StringValue(rapid.StringN(0, 12, -1).Draw(rt, label+"/s"))
	case 1:
		return Int64Value(rapid.Int64().Draw(rt, label+"/i"))
	case 2:
		return Float64Value(rapid.Float64().Draw(rt, label+"/f"))
	case 3:
		return BoolValue(rapid.Bool().Draw(rt, label+"/b"))
	case 4:
		return DateValue(time.Unix(rapid.Int64Range(-1<<36, 1<<36).Draw(rt, label+"/d")*86400, 0).UTC())
	case 5:
		return TemporalValue(Temporal{Kind: TemporalLocalDateTime, Seconds: rapid.Int64Range(0, 1<<32).Draw(rt, label+"/ldt")})
	case 6:
		return ListValue([]PropertyValue{Int64Value(1), StringValue("x")})
	default:
		return BytesValue([]byte{byte(rapid.IntRange(0, 255).Draw(rt, label+"/by"))})
	}
}

// TestNodePropertyScalarsByIDAsOf_MatchesSingleReads is the property-based
// acceptance test of rmp #3336: for any bag — narrow, wide, map tier — any later
// writes, and any list of keys (repeated, absent, never interned), the batch read
// returns, for every key, what [Graph.NodePropertyScalarByIDAsOf] returns, both
// through a snapshot taken before the writes and at the current version.
func TestNodePropertyScalarsByIDAsOf_MatchesSingleReads(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		g := New[string, float64](adjlist.Config{})
		defer func() { _ = g.Close() }()
		if err := g.AddNode("n"); err != nil {
			rt.Fatal(err)
		}
		nKeys := rapid.IntRange(0, 30).Draw(rt, "nKeys")
		key := func(i int) string { return fmt.Sprintf("k%02d", i) }
		for i := range nKeys {
			if rapid.Bool().Draw(rt, fmt.Sprintf("set%d", i)) {
				if err := g.SetNodeProperty("n", key(i), genPropertyValue(rt, key(i))); err != nil {
					rt.Fatal(err)
				}
			}
		}
		id, _ := g.adj.Mapper().Lookup("n")
		snap := g.BeginRead()
		defer g.EndRead(snap)
		for w := range rapid.IntRange(0, 6).Draw(rt, "writes") {
			k := key(rapid.IntRange(0, nKeys+1).Draw(rt, fmt.Sprintf("w%d", w)))
			var err error
			if rapid.Bool().Draw(rt, fmt.Sprintf("del%d", w)) {
				err = g.DelNodeProperty("n", k)
			} else {
				err = g.SetNodeProperty("n", k, genPropertyValue(rt, fmt.Sprintf("w%d", w)))
			}
			if err != nil {
				rt.Fatal(err)
			}
		}
		keys := rapid.SliceOfN(rapid.SampledFrom(append([]string{"never-interned"}, func() []string {
			ks := make([]string, nKeys+2)
			for i := range ks {
				ks[i] = key(i)
			}
			return ks
		}()...)), 0, 12).Draw(rt, "keys")
		out := make([]PropertyScalar, len(keys))
		present := make([]bool, len(keys))
		for _, s := range []*Snapshot{snap, nil} {
			g.NodePropertyScalarsByIDAsOf(id, keys, s, out, present)
			for i, k := range keys {
				want, wantOK := g.NodePropertyScalarByIDAsOf(id, k, s)
				if present[i] != wantOK || out[i] != want {
					rt.Fatalf("snapshot %v, key %q: batch (%+v, %v), single (%+v, %v)", s != nil, k, out[i], present[i], want, wantOK)
				}
			}
		}
	})
}

// TestNodePropertyScalarsByIDAsOf_ZeroAlloc pins that a batch of up to eight
// keys allocates nothing on the current version of a wide bag.
func TestNodePropertyScalarsByIDAsOf_ZeroAlloc(t *testing.T) {
	g := New[string, float64](adjlist.Config{})
	defer func() { _ = g.Close() }()
	if err := g.AddNode("n"); err != nil {
		t.Fatal(err)
	}
	for j := range 20 {
		if err := g.SetNodeProperty("n", fmt.Sprintf("p%02d", j), Int64Value(int64(j))); err != nil {
			t.Fatal(err)
		}
	}
	id, _ := g.adj.Mapper().Lookup("n")
	keys := []string{"p01", "p07", "p13", "p19", "absent"}
	out := make([]PropertyScalar, len(keys))
	present := make([]bool, len(keys))
	if n := testing.AllocsPerRun(50, func() { g.NodePropertyScalarsByIDAsOf(id, keys, nil, out, present) }); n != 0 {
		t.Fatalf("NodePropertyScalarsByIDAsOf allocates %v per call", n)
	}
	if v, _ := out[1].Int64(); !present[1] || v != 7 || present[4] {
		t.Fatalf("out = %+v, present = %v", out, present)
	}
}
