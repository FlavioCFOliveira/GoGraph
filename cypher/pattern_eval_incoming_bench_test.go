package cypher

// pattern_eval_incoming_bench_test.go — rmp #2901: the cost of an incoming
// pattern-predicate hop whose far end is UNBOUND. Until rmp #3316 that leg
// scanned every interned node for arcs into the bound one; it now reads the
// in-edge index, so a miss and a hit cost O(in-degree) whatever n is.
//
// The graph is a ring of n nodes, every node linked to the next by one :R arc,
// plus one node with no incoming arc at all. A MISS probes that node, so the scan
// visits every candidate and finds nothing; a HIT probes a ring node, whose one
// incoming arc the scan finds somewhere along the way. n = 513 is the small graph
// #2896 measured its +48..294% on (about two nodes per Mapper shard), n = 65537
// the large one (+25% on a miss).

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func incomingBenchGraph(b *testing.B, n int) *lpg.Graph[string, float64] {
	b.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	for i := range n {
		if err := g.AddNode(fmt.Sprintf("v%d", i)); err != nil {
			b.Fatal(err)
		}
	}
	for i := range n {
		if err := g.AddEdgeLabeled(fmt.Sprintf("v%d", i), fmt.Sprintf("v%d", (i+1)%n), 1, "R"); err != nil {
			b.Fatal(err)
		}
	}
	if err := g.AddNode("lonely"); err != nil {
		b.Fatal(err)
	}
	return g
}

// incomingBenchRow binds h to key's NodeID.
func incomingBenchRow(b *testing.B, g *lpg.Graph[string, float64], key string) expr.RowContext {
	b.Helper()
	id, ok := g.AdjList().Mapper().Lookup(key)
	if !ok {
		b.Fatalf("%s not interned", key)
	}
	row := expr.RowContext{}
	row.Set("h", expr.NodeValue{ID: uint64(id)})
	return row
}

// incomingBenchHop is (h)<-[:typ]-(x) with x unbound, or untyped for typ "".
func incomingBenchHop(typ string) *ast.PathPattern {
	h, x := "h", "x"
	rel := &ast.RelationshipPattern{Direction: ast.RelDirectionIncoming}
	if typ != "" {
		rel.Types = []string{typ}
	}
	return &ast.PathPattern{Head: &ast.PathElement{
		Node: &ast.NodePattern{Variable: &h},
		Next: &ast.PathElement{Relationship: rel, Node: &ast.NodePattern{Variable: &x}},
	}}
}

func BenchmarkPatternEvalIncomingUnbound(b *testing.B) {
	cases := []struct {
		name string
		n    int
		typ  string
		key  string
		want bool
	}{
		{"n=513/typed/miss", 513, "R", "lonely", false},
		{"n=513/typed/hit", 513, "R", "v0", true},
		{"n=513/untyped/miss", 513, "", "lonely", false},
		{"n=65537/typed/miss", 65537, "R", "lonely", false},
		{"n=65537/typed/hit", 65537, "R", "v0", true},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			g := incomingBenchGraph(b, c.n)
			pe := newPatternEvaluator(g.ReadAt(nil), 0)
			row := incomingBenchRow(b, g, c.key)
			pp := incomingBenchHop(c.typ)
			ctx := context.Background()
			b.ReportAllocs()
			for b.Loop() {
				v, err := pe.EvalPattern(ctx, pp, row, nil)
				if err != nil {
					b.Fatal(err)
				}
				if got, ok := v.(expr.BoolValue); !ok || bool(got) != c.want {
					b.Fatalf("EvalPattern = %v, want %v", v, c.want)
				}
			}
		})
	}
}
