package query_test

import (
	"context"
	"fmt"
	"sort"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/query"
)

// buildSocialGraph returns a tiny labelled property graph: two :Person nodes
// (alice, bob) who both BOUGHT a :Product (widget), and the store engine over
// the paged engine behind it. The caller closes the graph.
func buildSocialGraph() (*lpg.Graph[string, int], *query.StoreEngine[string, int]) {
	g, err := lpg.New[string, int](lpg.Config{}, codec.String(), codec.IntWeight())
	if err != nil {
		panic(err) // an example has no testing.T; the in-memory engine failed to open
	}
	for _, p := range []string{"alice", "bob"} {
		_ = g.AddNode(p)
		_ = g.SetNodeLabel(p, "Person")
		_ = g.SetNodeProperty(p, "name", lpg.StringValue(p))
	}
	_ = g.AddNode("widget")
	_ = g.SetNodeLabel("widget", "Product")
	_ = g.AddEdge("alice", "widget", 0)
	_ = g.AddEdge("bob", "widget", 0)
	pg, _ := g.Backend().(*paged.Graph[string, int])
	return g, query.NewStore(pg)
}

// ExampleStoreEngine_Match expresses "MATCH (n:Person) RETURN n" with the
// fluent pattern API. The label predicate seeds the working set from the
// store's label index; Cardinality reports its size and Collect returns the
// matching user keys (node-id order, sorted here).
func ExampleStoreEngine_Match() {
	ctx := context.Background()
	g, eng := buildSocialGraph()
	defer g.Close()

	people, err := eng.Match(ctx)
	if err != nil {
		fmt.Println(err)
		return
	}
	defer people.Close()
	people.Vertex(ctx, query.WithLabel[string, int]("Person"))

	keys, _ := people.Collect(ctx)
	sort.Strings(keys)
	n, _ := people.Cardinality()
	fmt.Println("count:", n)
	fmt.Println("people:", keys)
	// Output:
	// count: 2
	// people: [alice bob]
}

// ExampleWithProperty filters a pattern by an exact property match —
// "MATCH (n) WHERE n.name = 'alice' RETURN n".
func ExampleWithProperty() {
	ctx := context.Background()
	g, eng := buildSocialGraph()
	defer g.Close()

	match, err := eng.Match(ctx)
	if err != nil {
		fmt.Println(err)
		return
	}
	defer match.Close()
	match.Vertex(ctx, query.WithProperty[string, int]("name", lpg.StringValue("alice")))

	n, _ := match.Cardinality()
	keys, _ := match.Collect(ctx)
	fmt.Println("count:", n)
	fmt.Println("keys:", keys)
	// Output:
	// count: 1
	// keys: [alice]
}

// ExampleStorePattern_Out follows out-edges one hop — "MATCH
// (:Person)-[]->(p) RETURN p" — collapsing both buyers onto the single
// product they bought.
func ExampleStorePattern_Out() {
	ctx := context.Background()
	g, eng := buildSocialGraph()
	defer g.Close()

	bought, err := eng.Match(ctx)
	if err != nil {
		fmt.Println(err)
		return
	}
	defer bought.Close()
	bought.Vertex(ctx, query.WithLabel[string, int]("Person")).Out(ctx)

	n, _ := bought.Cardinality()
	keys, _ := bought.Collect(ctx)
	fmt.Println("count:", n)
	fmt.Println("products:", keys)
	// Output:
	// count: 1
	// products: [widget]
}
