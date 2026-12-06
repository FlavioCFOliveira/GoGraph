package cypher

// node_index_straddle_3226_test.go — rmp #3226: an explicit transaction that
// deletes or changes a node before a concurrent CREATE INDEX registers a node
// index, and commits after it, must leave the index equal to a scan. The
// mirror of the relationship case (audit F3 of rmp #2166).

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func TestNodeIndexStraddle3226(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, write, ddl string }{
		{"delete-hash", "MATCH (n:L {p: 'v'}) DETACH DELETE n", "CREATE INDEX lp FOR (n:L) ON (n.p)"},
		{"plain-delete-hash", "MATCH (n:L {p: 'v'}) DELETE n", "CREATE INDEX lp FOR (n:L) ON (n.p)"},
		{"plain-delete-btree", "MATCH (n:L {p: 'v'}) DELETE n", "CREATE INDEX lp FOR (n:L) ON (n.p) OPTIONS {indexType: 'btree'}"},
		{"delete-btree", "MATCH (n:L {p: 'v'}) DETACH DELETE n", "CREATE INDEX lp FOR (n:L) ON (n.p) OPTIONS {indexType: 'btree'}"},
		{"set-hash", "MATCH (n:L {p: 'v'}) SET n.p = 'w'", "CREATE INDEX lp FOR (n:L) ON (n.p)"},
		{"remove-label-btree", "MATCH (n:L {p: 'v'}) REMOVE n:L", "CREATE INDEX lp FOR (n:L) ON (n.p) OPTIONS {indexType: 'btree'}"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			g := lpg.New[string, float64](adjlist.Config{})
			eng := NewEngine(g)
			plain := NewEngineWithOptions(g, EngineOptions{DisableIndexSeek: true, DisableRangeIndexSeek: true})
			riMust(t, eng, "CREATE (:L {p: 'v'}) WITH 1 AS one UNWIND range(1, 300) AS i CREATE (:L {p: 'x' + toString(i)})")
			tx, err := eng.BeginTx(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			res, err := tx.ExecAny(c.write, nil)
			if err != nil {
				t.Fatal(err)
			}
			for res.Next() {
			}
			if err := res.Close(); err != nil {
				t.Fatal(err)
			}
			ddl := make(chan error, 1)
			go func() { ddl <- riRun(t, eng, c.ddl) }()
			select {
			case err := <-ddl:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				_ = tx.Rollback()
				t.Fatal("CREATE INDEX waited for the open explicit transaction; the straddle cannot occur")
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			// The index CONTENT must equal the graph: a seek's residual check can
			// hide a stale entry from a query, so the entries are read directly.
			if n := indexEntriesFor(t, g, "lp", "v"); n != scanCount(t, plain, "MATCH (n:L) WHERE n.p = 'v' RETURN id(n)") {
				t.Errorf("index holds %d entries for 'v', the graph %d", n, scanCount(t, plain, "MATCH (n:L) WHERE n.p = 'v' RETURN id(n)"))
			}
			for _, q := range []string{
				"MATCH (n:L) WHERE n.p = 'v' RETURN id(n)",
				"MATCH (n:L) WHERE n.p >= 'v' AND n.p <= 'w' RETURN id(n), n.p",
			} {
				if got, want := riRows(t, eng, q), riRows(t, plain, q); !slices.Equal(got, want) {
					t.Errorf("%s: index plan %v, scan %v", q, got, want)
				}
			}
		})
	}
}

func scanCount(t *testing.T, eng *Engine, q string) int { t.Helper(); return len(riRows(t, eng, q)) }

// indexEntriesFor counts the entries of the node index name under the string v.
func indexEntriesFor(t *testing.T, g *lpg.Graph[string, float64], name, v string) int {
	t.Helper()
	sub, err := g.IndexManager().GetIndex(name)
	if err != nil {
		t.Fatal(err)
	}
	switch x := sub.(type) {
	case interface{ Cardinality(string) uint64 }:
		return int(x.Cardinality(v))
	default:
		t.Fatalf("index %q is %T", name, sub)
	}
	return 0
}
