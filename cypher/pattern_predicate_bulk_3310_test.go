package cypher_test

// pattern_predicate_bulk_3310_test.go — rmp #3310: a typed pattern predicate
// in WHERE answers from each relationship's own type, so a graph built by
// store/bulkimport (whose relationships are typed by handle only, with an
// empty label column) agrees with MATCH, EXISTS { } and a Cypher-built graph.
// Before the fix the pattern evaluator gated every hop on the pair's
// column-derived type union, so `WHERE (d)-[:P]->()` was false for every bulk
// relationship and `NOT (d)-[:P]->()` true.
//
// Layer: short.

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/legacystore"
	"github.com/FlavioCFOliveira/GoGraph/store/bulkimport"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// bulkEngine3310 bulk-imports nodes and edges and returns an engine over the
// built graph, in memory or, with published set, over the store the builder
// publishes and legacystore.Open reopens.
func bulkEngine3310(t *testing.T, nodes []bulkimport.Node, edges []bulkimport.Edge[float64], published bool) *cypher.Engine {
	t.Helper()
	b := bulkimport.New[float64](bulkimport.Options{})
	if err := b.AddNodes(nodes); err != nil {
		t.Fatalf("AddNodes: %v", err)
	}
	if err := b.AddEdges(edges); err != nil {
		t.Fatalf("AddEdges: %v", err)
	}
	if _, err := b.Finish(); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if !published {
		return cypher.NewEngine(b.Graph())
	}
	dir := filepath.Join(t.TempDir(), "store")
	if _, err := bulkimport.Publish(context.Background(), dir, b); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	o, err := legacystore.Open(dir, legacyOptions())
	if err != nil {
		t.Fatalf("legacystore.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := o.Close(); err != nil && !errors.Is(err, wal.ErrWriterClosed) {
			t.Errorf("store.Close: %v", err)
		}
	})
	return legacyEngine(o)
}

// keyed3310 is a bulk node keyed and labelled as given, carrying its key as k.
func keyed3310(key string, labels ...string) bulkimport.Node {
	return bulkimport.Node{Key: key, Labels: labels, Properties: map[string]lpg.PropertyValue{"k": lpg.StringValue(key)}}
}

// column3310 runs q and returns its column r, sorted.
func column3310(t *testing.T, eng *cypher.Engine, q string) []string {
	t.Helper()
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	rows := collectProc(t, res)
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row["r"])
	}
	slices.Sort(out)
	return out
}

// TestPatternPredicate_BulkTyped_3310 is the reported repro: on the bulk graph
// child -[:P]-> root, the typed predicate with an unlabelled end node holds for
// child only, its negation for root only, and the incoming form for root only.
// Before the fix: [], [child root] and [] (verified against the unfixed code).
func TestPatternPredicate_BulkTyped_3310(t *testing.T) {
	t.Parallel()
	nodes := []bulkimport.Node{keyed3310("child", "C"), keyed3310("root", "C")}
	edges := []bulkimport.Edge[float64]{{Src: "child", Dst: "root", Type: "P"}}
	for _, published := range []bool{false, true} {
		name := "memory"
		if published {
			name = "published"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eng := bulkEngine3310(t, nodes, edges, published)
			for _, c := range []struct{ q, want string }{
				{`MATCH (d:C) WHERE (d)-[:P]->() RETURN d.k AS r`, "child"},
				{`MATCH (d:C) WHERE NOT (d)-[:P]->() RETURN d.k AS r`, "root"},
				{`MATCH (d:C) WHERE (d)<-[:P]-() RETURN d.k AS r`, "root"},
				{`MATCH (d:C), (e:C) WHERE (d)-[:P]->(e) RETURN d.k + '>' + e.k AS r`, "child>root"},
			} {
				if got := strings.Join(column3310(t, eng, c.q), ","); got != c.want {
					t.Errorf("%s = [%s], want [%s]", c.q, got, c.want)
				}
			}
		})
	}
}

// graph3310 is the differential fixture, in its bulk form: a parallel pair of
// two types (a→b :T and :U), a typed self-loop, an incoming edge, a two-hop
// chain and an unlabelled node with no edge.
var (
	nodes3310 = []bulkimport.Node{
		keyed3310("a", "A"), keyed3310("b", "B"), keyed3310("c", "A"), keyed3310("d"),
	}
	edges3310 = []bulkimport.Edge[float64]{
		{Src: "a", Dst: "b", Type: "T"}, {Src: "a", Dst: "b", Type: "U"},
		{Src: "a", Dst: "c", Type: "U"}, {Src: "c", Dst: "c", Type: "T"},
		{Src: "b", Dst: "a", Type: "T"},
	}
	// create3310 builds the same graph with Cypher CREATE.
	create3310 = `CREATE (a:A {k:'a'}), (b:B {k:'b'}), (c:A {k:'c'}), ({k:'d'})
CREATE (a)-[:T]->(b), (a)-[:U]->(b), (a)-[:U]->(c), (c)-[:T]->(c), (b)-[:T]->(a)`
)

// patterns3310 are the predicates the differential test evaluates for every
// anchor x, and for every (x, y) pair when the pattern names y.
var patterns3310 = []string{
	`(x)-[:T]->()`,
	`(x)<-[:T]-()`,
	`(x)-[:T]-()`,
	`(x)-[:U]->()`,
	`(x)-->()`,
	`(x)<--()`,
	`(x)-[:T]->(:B)`,
	`(x)<-[:T]-(:A)`,
	`(x)-[:T|U]->()`,
	`(x)-[:V]->()`,
	`(x)-[:T*1..2]->()`,
	`(x)<-[:T*2..2]-()`,
	`(x)-[:U]->()-[:T]->()`,
	`(x)-[:T]->(y)`,
	`(x)<-[:U]-(y)`,
	`(x)-[:U]-(y)`,
}

// TestPatternPredicate_BulkDifferential_3310 compares, for every pattern of
// patterns3310, the bare pattern predicate and its negation with EXISTS { } on
// a bulk-built graph (in memory and published), and requires the bulk answers
// to equal the Cypher-built graph's. Before the fix every typed pattern
// disagreed with EXISTS { } on the bulk graph.
func TestPatternPredicate_BulkDifferential_3310(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	built := cypher.NewEngine(newProcTestGraph())
	res, err := built.RunInTx(ctx, create3310, nil)
	if err != nil {
		t.Fatalf("CREATE: %v", err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	engines := []struct {
		name string
		eng  *cypher.Engine
	}{
		{"cypher", built},
		{"bulk", bulkEngine3310(t, nodes3310, edges3310, false)},
		{"bulk-published", bulkEngine3310(t, nodes3310, edges3310, true)},
	}
	for _, p := range patterns3310 {
		match, ret := `MATCH (x)`, `x.k`
		if strings.Contains(p, "(y)") {
			match, ret = `MATCH (x), (y)`, `x.k + '>' + y.k`
		}
		var want [2][]string // [holds, does not hold] on the Cypher-built graph
		for i, e := range engines {
			holds := column3310(t, e.eng, match+` WHERE `+p+` RETURN `+ret+` AS r`)
			fails := column3310(t, e.eng, match+` WHERE NOT `+p+` RETURN `+ret+` AS r`)
			exists := column3310(t, e.eng, match+` WHERE EXISTS { MATCH `+p+` } RETURN `+ret+` AS r`)
			notExists := column3310(t, e.eng, match+` WHERE NOT EXISTS { MATCH `+p+` } RETURN `+ret+` AS r`)
			if !slices.Equal(holds, exists) {
				t.Errorf("%s: WHERE %s = %v, EXISTS = %v", e.name, p, holds, exists)
			}
			if !slices.Equal(fails, notExists) {
				t.Errorf("%s: WHERE NOT %s = %v, NOT EXISTS = %v", e.name, p, fails, notExists)
			}
			if i == 0 {
				want = [2][]string{holds, fails}
				continue
			}
			if !slices.Equal(holds, want[0]) || !slices.Equal(fails, want[1]) {
				t.Errorf("%s: WHERE %s = %v / NOT = %v, Cypher-built graph = %v / %v", e.name, p, holds, fails, want[0], want[1])
			}
		}
	}
}
