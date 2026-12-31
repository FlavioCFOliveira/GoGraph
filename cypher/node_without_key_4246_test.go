package cypher_test

// node_without_key_4246_test.go — the nodes that Cypher creates have no stored key (rmp #4246,
// docs/design-derived-node-keys.md). Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
)

// paged4246 returns the paged graph behind g.
func paged4246(t *testing.T, g *lpg.Graph[string, float64]) *paged.Graph[string, float64] {
	t.Helper()
	pg, ok := g.Backend().(*paged.Graph[string, float64])
	if !ok {
		t.Fatalf("the backend is a %T", g.Backend())
	}
	return pg
}

// TestCypherStoresNoKeys_4246: CREATE, MERGE of a node and MERGE of a pattern write nothing to the trees of the
// keys. Each node has a key all the same, by which the lpg API reads and changes it.
func TestCypherStoresNoKeys_4246(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := lpgtest.StringFloat64(t)
	eng := cypher.NewEngine(g)
	const nodes = 1 + 3 + 1 + 2 + 2
	for _, q := range []string{
		`CREATE (:P) RETURN 1`,
		`UNWIND range(1, 3) AS i CREATE (:P {i: i}) RETURN i`,
		`MERGE (n:M {i: 1}) ON CREATE SET n.new = true RETURN id(n)`,
		`MERGE (a:X {i: 1})-[:R]->(b:Y {i: 2}) RETURN id(a)`,
		`CREATE (:P)-[:R]->(:P) RETURN 1`,
	} {
		mintInts(t, eng, q)
	}
	pg := paged4246(t, g)
	for _, id := range []uint32{btree.TreeIDByKey, btree.TreeKeyByID} {
		tree, err := pg.Components().Directory.Open(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		c := tree.Seek(ctx, nil, nil)
		if c.Next() || c.Err() != nil {
			t.Errorf("tree %d has the entry %x (%v), want none", id, c.Key(), c.Err())
		}
		c.Close()
	}

	v, err := pg.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	keys := map[string]bool{}
	for _, key := range v.Nodes(ctx) {
		if _, ok := synthkey.ParseDerived(key); !ok {
			t.Errorf("a node has the key %q, want a derived one", key)
		}
		keys[key] = true
	}
	if err := v.Err(); err != nil || len(keys) != nodes {
		t.Fatalf("%d keys (%v), want one for each of the %d nodes", len(keys), err, nodes)
	}
	for key := range keys {
		if err := g.SetNodeProperty(key, "seen", lpg.BoolValue(true)); err != nil {
			t.Fatal(err)
		}
	}
	if got := mintOne(t, eng, `MATCH (n) WHERE n.seen RETURN count(n)`); got != nodes {
		t.Errorf("%d nodes were changed by their key, want %d", got, nodes)
	}
	if got := mintOne(t, eng, `MATCH (n) RETURN count(n)`); got != nodes {
		t.Errorf("the graph has %d nodes, want %d", got, nodes)
	}
}
