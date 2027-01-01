package cypher

// Tests for the pooled-RowContext relationship arena (rmp #3104): the lazy
// relationship value the non-escaping evaluation path binds is drawn from a
// reusable per-unit arena instead of being allocated per row. Each test below
// guards one way an arena can go wrong — growing the pooled unit past one cache
// line, aliasing two bindings of one row, leaking a previous row's fields into a
// rebound slot, or answering differently from the eager materialiser.

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// TestPooledRowCtxFitsOneCacheLine pins the size constraint that made the #2388
// arena variant a loss: a pooledRowCtx past 64 bytes cost a reproducible ~1.7%
// on an aggregation binding no relationship. The relationship arena is admissible
// only while the unit stays at one cache line.
func TestPooledRowCtxFitsOneCacheLine(t *testing.T) {
	t.Parallel()
	if got := unsafe.Sizeof(pooledRowCtx{}); got > 64 {
		t.Fatalf("pooledRowCtx is %d bytes, want <= 64: the relationship arena must not grow the pooled unit past one cache line", got)
	}
}

// arenaEquivQueries pairs each pooled-path query (scalar-only relationship use:
// the WHERE predicate and the scalar projection both run through evalRowPooled)
// with an eager twin that reads the same values through properties(), which
// forces whole materialisation and never touches the arena. Two relationship
// variables in one row is the shape an aliasing arena would corrupt.
var arenaEquivQueries = [][2]string{
	{
		`MATCH (a)-[r1]->(b)-[r2]->(c) WHERE r1.w < r2.w RETURN id(r1) AS i, id(r2) AS j`,
		`MATCH (a)-[r1]->(b)-[r2]->(c) WHERE properties(r1).w < properties(r2).w RETURN id(r1) AS i, id(r2) AS j`,
	},
	{
		`MATCH (a)-[r1]->(b)-[r2]->(c) RETURN r1.w AS x, r2.w AS y, r1.w - r2.w AS d`,
		`MATCH (a)-[r1]->(b)-[r2]->(c) RETURN properties(r1).w AS x, properties(r2).w AS y, properties(r1).w - properties(r2).w AS d`,
	},
	{
		`MATCH (a)-[r:T1|T2]->(b) WHERE r.w >= 2 RETURN r.w AS w, r.q AS q`,
		`MATCH (a)-[r:T1|T2]->(b) WHERE properties(r).w >= 2 RETURN properties(r).w AS w, properties(r).q AS q`,
	},
	{
		`MATCH (a)-[r]-(b) WHERE r.w IS NOT NULL RETURN r.w AS w`,
		`MATCH (a)-[r]-(b) WHERE properties(r).w IS NOT NULL RETURN properties(r).w AS w`,
	},
}

// buildArenaEquivGraph seeds a two-hop graph through Cypher (by-handle route)
// with multi-type parallel pairs, a zero-property sibling, and a deleted edge;
// goAPI adds a Go-API (per-pair route) chain beside it.
func buildArenaEquivGraph(t *testing.T, goAPI bool) (*lpg.Graph[string, float64], *Engine) {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	e := NewEngine(g)
	runWrite(t, e, `CREATE (a:N {k:'a'}), (b:N {k:'b'}), (c:N {k:'c'}), (d:N {k:'d'})`)
	runWrite(t, e, `MATCH (a:N {k:'a'}), (b:N {k:'b'}) CREATE (a)-[:T1 {w:1, q:'x'}]->(b), (a)-[:T2 {w:5}]->(b), (a)-[:T1]->(b)`)
	runWrite(t, e, `MATCH (b:N {k:'b'}), (c:N {k:'c'}) CREATE (b)-[:T2 {w:3, q:'y'}]->(c), (b)-[:T1 {w:4}]->(c), (b)-[:T1 {w:9}]->(c)`)
	runWrite(t, e, `MATCH (c:N {k:'c'}), (d:N {k:'d'}) CREATE (c)-[:T1 {w:2}]->(d), (c)-[:T2 {w:0}]->(d)`)
	runWrite(t, e, `MATCH (:N {k:'b'})-[r:T1 {w:9}]->(:N {k:'c'}) DELETE r`)
	if goAPI {
		for _, k := range []string{"x", "y", "z"} {
			if err := g.AddNode(k); err != nil {
				t.Fatal(err)
			}
		}
		for _, ed := range []struct {
			s, d string
			w    int64
		}{{"x", "y", 6}, {"y", "z", 7}, {"z", "x", 1}} {
			if err := g.AddEdgeLabeled(ed.s, ed.d, 1, "T1"); err != nil {
				t.Fatal(err)
			}
			if err := g.SetEdgeProperty(ed.s, ed.d, "w", lpg.Int64Value(ed.w)); err != nil {
				t.Fatal(err)
			}
		}
	}
	return g, e
}

func arenaSorted(rows []string) []string {
	out := append([]string(nil), rows...)
	sort.Strings(out)
	return out
}

// TestLazyRelationshipArenaMatchesEagerEndToEnd runs each pooled-path query and
// its eager twin over Cypher-created and Go-API edges and asserts identical bags
// of rows. A non-empty answer is required, so the comparison is never vacuous.
func TestLazyRelationshipArenaMatchesEagerEndToEnd(t *testing.T) {
	t.Parallel()
	for _, goAPI := range []bool{false, true} {
		t.Run(fmt.Sprintf("goAPI=%v", goAPI), func(t *testing.T) {
			_, e := buildArenaEquivGraph(t, goAPI)
			for _, qp := range arenaEquivQueries {
				lazy := arenaSorted(drainRows(t, e, qp[0]))
				eager := arenaSorted(drainRows(t, e, qp[1]))
				if len(lazy) == 0 {
					t.Fatalf("%s returned no rows, so nothing was compared", qp[0])
				}
				if !reflect.DeepEqual(lazy, eager) {
					t.Fatalf("pooled path %q\n  got  %v\n  eager %v", qp[0], lazy, eager)
				}
			}
		})
	}
}

// TestLazyRelationshipArenaAtPinnedSnapshot pins the arena under a read
// transaction's pinned snapshot: writes committed after BEGIN (a property
// change, a new edge, a delete) must be invisible to both the pooled path and
// its eager twin, and the two must agree with the answer taken before the
// writes.
func TestLazyRelationshipArenaAtPinnedSnapshot(t *testing.T) {
	t.Parallel()
	_, e := buildArenaEquivGraph(t, false)
	before := make([][]string, len(arenaEquivQueries))
	for i, qp := range arenaEquivQueries {
		before[i] = arenaSorted(drainRows(t, e, qp[1]))
	}
	tx, err := e.BeginReadTx(context.Background())
	if err != nil {
		t.Fatalf("BeginReadTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	runWrite(t, e, `MATCH ()-[r:T2 {w:3}]->() SET r.w = 100`)
	runWrite(t, e, `MATCH (a:N {k:'a'}), (d:N {k:'d'}) CREATE (d)-[:T1 {w:8}]->(a)`)
	runWrite(t, e, `MATCH ()-[r:T1 {w:4}]->() DELETE r`)
	for i, qp := range arenaEquivQueries {
		for _, q := range qp {
			res, err := tx.Exec(q, nil)
			if err != nil {
				t.Fatalf("Exec(%q): %v", q, err)
			}
			cols := res.Columns()
			var rows []string
			for res.Next() {
				rec := res.Record()
				var sb []byte
				for j, c := range cols {
					if j > 0 {
						sb = append(sb, '|')
					}
					sb = append(sb, fmt.Sprintf("%s=%v", c, rec[c])...)
				}
				rows = append(rows, string(sb))
			}
			if err := res.Err(); err != nil {
				t.Fatalf("Err(%q): %v", q, err)
			}
			_ = res.Close()
			if got := arenaSorted(rows); !reflect.DeepEqual(got, before[i]) {
				t.Fatalf("at the pinned snapshot %q\n  got  %v\n  want %v", q, got, before[i])
			}
		}
	}
	// Non-vacuity: the writes were visible to a fresh statement.
	after := arenaSorted(drainRows(t, e, arenaEquivQueries[2][1]))
	if reflect.DeepEqual(after, before[2]) {
		t.Fatal("the post-BEGIN writes changed nothing, so the snapshot assertion is vacuous")
	}
}
