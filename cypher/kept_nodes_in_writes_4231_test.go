package cypher

// kept_nodes_in_writes_4231_test.go — a statement that writes keeps the nodes it has read, and
// sees its own writes all the same (rmp #4231).
//
// Layer: short.

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/nodeseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestWriteReadsEachNodeOnce_4231 counts the node reads of a statement that writes. A node that
// the statement looks at after a write of its own is read again: the write may have changed it.
func TestWriteReadsEachNodeOnce_4231(t *testing.T) {
	testfw.Begin(t)
	const nodes = 50
	for _, tc := range []struct {
		q      string
		passes bool // each node, and all but the first come after a write
	}{
		{"MATCH (n:L) WHERE n.a = 1 AND n.b = 2 SET n.c = 3", false},           // one node passes
		{"MATCH (n:L) WHERE n.a + 0 = 1 AND n.b + 0 = 2 SET n.c = 3", false},   // the last one, not decided in the scan
		{"MATCH (n:L) WHERE n.a + n.b + n.i < 0 DETACH DELETE n", false},       // none
		{"MATCH (n:L) WHERE n.a + n.b + n.i < 0 CREATE (n)-[:R]->(:M)", false}, // none
		{"MATCH (n:L) WHERE n.a + n.b > 0 WITH count(*) AS c CREATE (:M {c: c})", false},
		{"MATCH (n:L) WHERE n.k = 'one' AND n.a + n.b > 0 SET n.c = 3", true},
	} {
		for _, explicit := range []bool{false, true} {
			e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
			q := fmt.Sprintf("UNWIND range(1, %[1]d) AS i CREATE (:L {i: i, a: CASE i WHEN %[1]d THEN 1 ELSE 0 END, b: 2, k: 'one'})", nodes)
			if _, err := rows4171(t.Context(), e, q); err != nil {
				t.Fatal(err)
			}
			c := countNodeReads(t, e)
			var err error
			if explicit {
				tx, berr := e.BeginTx(t.Context())
				if berr != nil {
					t.Fatal(berr)
				}
				_, err = drain4171(tx.Exec(tc.q, nil))
				err = errors.Join(err, tx.Commit())
			} else {
				_, err = rows4171(t.Context(), e, tc.q)
			}
			if err != nil {
				t.Fatalf("%s: %v", tc.q, err)
			}
			got := c.whole.Load()
			if tc.passes {
				if got < nodes || got > 2*nodes {
					t.Errorf("%s (explicit %v): %d node reads for %d nodes", tc.q, explicit, got, nodes)
				}
			} else if got != nodes || c.existence.Load() != 0 {
				t.Errorf("%s (explicit %v): %d node reads and %d questions, want %d and none", tc.q, explicit, got, c.existence.Load(), nodes)
			}
		}
	}
}

// TestWriteBetweenReads_4231: a write of each kind between two reads of a node in one statement,
// by the same variable and by another one, is seen by the second read.
func TestWriteBetweenReads_4231(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	if _, err := rows4171(t.Context(), e, "CREATE INDEX FOR (n:P) ON (n.k)"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ q, want string }{
		{"MATCH (n:P) WHERE n.a = 1 SET n.a = n.a + 1 SET n.a = n.a + 1 RETURN n.a AS x, n.b AS y", "3 2"},
		{"MATCH (n:P) WHERE n.a = 1 WITH n, n.a AS x SET n += {a: 7} RETURN x AS x, n.a AS y", "1 7"},
		{"MATCH (n:P) WHERE n.a = 1 SET n = {a: 5} RETURN n.a AS x, n.b AS y", "5 null"},
		{"MATCH (n:P) WHERE n.b = 2 REMOVE n.a RETURN n.a AS x, n.b AS y", "null 2"},
		{"MATCH (n:P), (m:P) WHERE n.a = 1 AND m.a = 1 SET m.a = 9 RETURN n.a AS x, m.a AS y", "9 9"},
		{"MATCH (n:P) WHERE n.a = 1 SET n:Q RETURN n:Q AS x, size(labels(n)) AS y", "true 2"},
		{"MATCH (n:P) WHERE n.a = 1 SET n:Q REMOVE n:P RETURN n:P AS x, labels(n)[0] AS y", `false "Q"`},
		{"MATCH (n:P {k: 'key'}) WHERE n.a = 1 SET n.a = 4 WITH n WHERE n.a = 4 RETURN n.a AS x, n.b AS y", "4 2"},
		{"MATCH (n:P) WHERE n.a = 1 FOREACH (i IN [1, 2, 3] | SET n.a = n.a * 2) RETURN n.a AS x, n.b AS y", "8 2"},
		{"MATCH (n:P) WHERE n.a = 1 MERGE (m:P {k: 'key'}) ON MATCH SET m.a = 6 RETURN n.a AS x, m.b AS y", "6 2"},
		{"MATCH (n:P) WHERE n.a = 1 MERGE (n)-[r:R]->(:M) ON CREATE SET n.a = 8 RETURN n.a AS x, n.b AS y", "8 2"},
		{"MATCH (n:P) WHERE n.a = 1 CALL { WITH n SET n.a = 11 RETURN 0 AS z } RETURN n.a AS x, n.b AS y", "11 2"},
	} {
		for _, q := range []string{"MATCH (n) DETACH DELETE n", "CREATE (:P {a: 1, b: 2, k: 'key'})"} {
			if _, err := rows4171(t.Context(), e, q); err != nil {
				t.Fatal(err)
			}
		}
		res, err := e.RunAny(t.Context(), tc.q, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		got := []string{}
		for res.Next() {
			got = append(got, res.Record()["x"].(expr.Value).String()+" "+res.Record()["y"].(expr.Value).String())
		}
		if err := errors.Join(res.Err(), res.Close()); err != nil || !slices.Equal(got, []string{tc.want}) {
			t.Errorf("%s:\n got  %v (%v)\n want %s", tc.q, got, err, tc.want)
		}
	}
	// A deleted node is not answered for from before.
	if _, err := rows4171(t.Context(), e, "MATCH (n:P) WHERE n.b = 2 DETACH DELETE n RETURN n.b AS x"); err == nil {
		t.Error("a property of a deleted node was read")
	}
}

// TestNothingKeptAtEveryOwnWrite_4231: a snapshot that sees every write of its transaction as it
// comes changes without changing its name, so no node is kept at it.
func TestNothingKeptAtEveryOwnWrite_4231(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	seed4171(t, e)
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	src := &movingSource{PagedSource: pagedOf(e.g.ReadAt(snap))}
	src.snap = src.PagedSource.PagedSnapshot()
	src.snap.CID = mvcc.AllOwnWrites
	c := countNodeReads(t, e)
	reads := newNodeReads(src, 1)
	defer reads.ReleaseReads()
	nc := src.PagedKernel().NodeCursor()
	defer nc.Close()
	nc.Scan(t.Context(), src.snap, 0, 0)
	if !nc.Next() {
		t.Fatal("no node")
	}
	var v nodeseam.Version
	if !nodeseam.NodeVersion(nc, &v) {
		t.Fatal("no version")
	}
	reads.TakeScanned(nc.ID(), src.snap, &v)
	reads.BeginSeek()
	reads.TakeSought(nc.ID(), src.snap, &v)
	c.reset()
	for i := range int64(3) {
		if _, ok := reads.NodeProperty(nc.ID(), "a"); !ok {
			t.Fatal("no property")
		}
		if got := c.whole.Load(); got != i+1 {
			t.Errorf("%d reads after %d properties: a node was kept", got, i+1)
		}
	}
}
