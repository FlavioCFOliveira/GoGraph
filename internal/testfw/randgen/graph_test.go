package randgen

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// checkGraph fails t unless g satisfies the GraphData invariants for spec.
func checkGraph(t testing.TB, spec *GraphSpec, g *GraphData) {
	t.Helper()
	if len(g.Nodes) != spec.Nodes {
		t.Fatalf("%d nodes, spec %d", len(g.Nodes), spec.Nodes)
	}
	if spec.Nodes > 0 {
		if want := int(float64(spec.Nodes)*spec.AvgDegree + 0.5); len(g.Rels) != want {
			t.Fatalf("%d relationships, want %d", len(g.Rels), want)
		}
	}
	keys := map[string]bool{}
	for i, n := range g.Nodes {
		if keys[n.Key] {
			t.Fatalf("node %d: duplicate key %q", i, n.Key)
		}
		keys[n.Key] = true
		seen := map[string]bool{}
		for _, l := range n.Labels {
			if seen[l] {
				t.Fatalf("node %d: duplicate label %q", i, l)
			}
			seen[l] = true
		}
		checkPropKeys(t, fmt.Sprintf("node %d", i), propKeys(n.Props))
	}
	lo, hi := spec.MinWeight, spec.MaxWeight
	if lo == 0 && hi == 0 {
		hi = 1000
	}
	for i, rel := range g.Rels {
		if rel.Src < 0 || rel.Src >= spec.Nodes || rel.Dst < 0 || rel.Dst >= spec.Nodes {
			t.Fatalf("relationship %d: endpoints %d→%d outside %d nodes", i, rel.Src, rel.Dst, spec.Nodes)
		}
		if rel.Weight < lo || rel.Weight > hi || rel.Type == "" {
			t.Fatalf("relationship %d: weight %d outside [%d, %d] or empty type", i, rel.Weight, lo, hi)
		}
		checkPropKeys(t, fmt.Sprintf("relationship %d", i), propKeys(rel.Props))
	}
}

// checkPropKeys fails t when keys holds a duplicate.
func checkPropKeys(t testing.TB, what string, keys []string) {
	t.Helper()
	seen := map[string]bool{}
	for _, k := range keys {
		if seen[k] {
			t.Fatalf("%s: duplicate property key %q", what, k)
		}
		seen[k] = true
	}
}

// TestGraphShapes checks the invariants and the shape knobs of Graph.
func TestGraphShapes(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	cases := []struct {
		name  string
		spec  GraphSpec
		check func(t *testing.T, spec GraphSpec, g *GraphData)
	}{
		{"empty", GraphSpec{}, nil},
		{"no-rels", GraphSpec{Nodes: 10}, nil},
		{"defaults", GraphSpec{Nodes: 200, AvgDegree: 3}, nil},
		{"self-loops", GraphSpec{Nodes: 50, AvgDegree: 2, SelfLoopProb: 1}, func(t *testing.T, _ GraphSpec, g *GraphData) {
			for i, rel := range g.Rels {
				if rel.Src != rel.Dst {
					t.Fatalf("relationship %d is not a self-loop", i)
				}
			}
		}},
		{"parallel", GraphSpec{Nodes: 50, AvgDegree: 2, ParallelProb: 1}, func(t *testing.T, _ GraphSpec, g *GraphData) {
			for i := 1; i < len(g.Rels); i++ {
				if g.Rels[i].Src != g.Rels[0].Src || g.Rels[i].Dst != g.Rels[0].Dst {
					t.Fatalf("relationship %d does not repeat the first endpoints", i)
				}
			}
		}},
		{"hubs", GraphSpec{Nodes: 500, AvgDegree: 4, HubSkew: 1}, func(t *testing.T, spec GraphSpec, g *GraphData) {
			for i, rel := range g.Rels {
				if rel.Src >= spec.Nodes/100 || rel.Dst >= spec.Nodes/100 {
					t.Fatalf("relationship %d: %d→%d outside the hub set", i, rel.Src, rel.Dst)
				}
			}
		}},
		{"vocabularies", GraphSpec{Nodes: 300, AvgDegree: 1, Labels: 3, RelTypes: 2, PropKeys: 5, MaxLabels: 3}, func(t *testing.T, _ GraphSpec, g *GraphData) {
			labels, types := map[string]bool{}, map[string]bool{}
			for _, n := range g.Nodes {
				for _, l := range n.Labels {
					labels[l] = true
				}
			}
			for _, rel := range g.Rels {
				types[rel.Type] = true
			}
			if len(labels) != 3 || len(types) != 2 {
				t.Fatalf("%d labels, %d types; want 3 and 2", len(labels), len(types))
			}
		}},
		{"duplicates", GraphSpec{Nodes: 300, PropKeys: 1, MaxProps: 1, DuplicateValueProb: 0.9}, func(t *testing.T, _ GraphSpec, g *GraphData) {
			counts := map[string]int{}
			for _, n := range g.Nodes {
				for _, p := range n.Props {
					counts[fmt.Sprintf("%#v", p.Value)]++
				}
			}
			repeated := 0
			for _, c := range counts {
				if c > 1 {
					repeated += c
				}
			}
			if repeated == 0 {
				t.Fatal("no property value recurs")
			}
		}},
		{"weights", GraphSpec{Nodes: 40, AvgDegree: 5, MinWeight: -5, MaxWeight: -2}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := Graph(r, tc.spec)
			checkGraph(t, &tc.spec, g)
			if tc.check != nil {
				tc.check(t, tc.spec, g)
			}
		})
	}
}

// TestRecalledValuesDoNotAlias checks that a recalled duplicate value is a
// copy: poisoning the bytes of the returned value, a list element's included,
// leaves the remembered value intact.
func TestRecalledValuesDoNotAlias(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	orig := []value.PropertyValue{
		value.BytesValue([]byte{1, 2, 3}),
		value.ListValue([]value.PropertyValue{value.BytesValue([]byte{4, 5})}),
	}
	for _, v := range orig {
		remembered := firstBytes(v)
		pg := newPropGen([]string{"k"}, 1, 16)
		pg.seen["k"] = []value.PropertyValue{v}
		got := pg.value(r, "k")
		if !sameValue(got, v) {
			t.Fatal("recall did not return the remembered value")
		}
		poisonValue(got)
		if firstBytes(got)[0] != PoisonByte {
			t.Fatal("poisoning the recalled value changed nothing: test is vacuous")
		}
		if remembered[0] == PoisonByte {
			t.Fatal("the remembered value was poisoned through the recalled one: aliased")
		}
	}
}

// firstBytes returns the byte slice of v, or of its first list element.
func firstBytes(v value.PropertyValue) []byte {
	if l, ok := v.List(); ok {
		return firstBytes(l[0])
	}
	b, _ := v.Bytes()
	return b
}

// poisonValue poisons every byte slice of v, list elements included.
func poisonValue(v value.PropertyValue) {
	if b, ok := v.Bytes(); ok {
		Poison(b)
	}
	if l, ok := v.List(); ok {
		for _, e := range l {
			poisonValue(e)
		}
	}
}

// propKeys returns the keys of props.
func propKeys(props []paged.Property) []string {
	out := make([]string, 0, len(props))
	for _, p := range props {
		out = append(out, p.Key)
	}
	return out
}
