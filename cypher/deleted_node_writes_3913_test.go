package cypher_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// nodeWrites3913 are the forms of a property or label write to the node b.
var nodeWrites3913 = []string{
	"SET b.k = 5", "SET b.k = null", "SET b.new = null", "SET b['k'] = 5", "SET b['k'] = null", "SET b += {k: 5, k2: null}", "SET b = {k: 5}", "SET b = {}", "SET b = null",
	"SET b += $m", "SET b = $m", "SET (b).k = 5", "SET b.k = 5, b.j = 6",
	"SET b:Z", "SET b:B", "SET b:Y:Z", "REMOVE b.k", "REMOVE b.new", "REMOVE b['k']", "REMOVE b:B", "REMOVE b:Z",
	"FOREACH (x IN [b] | SET x.k = 5)", "FOREACH (x IN [b] | SET x += {k: 5} SET x:Z REMOVE x.k REMOVE x:B)", "FOREACH (x IN [1, 2] | SET b.k = x)",
	"WITH b SET b.k = 5", "WITH b AS c SET c:Z REMOVE c.k SET c += {k: 5}", "WITH b CALL { WITH b SET b.k = 5 }",
	"WITH collect(b) AS l FOREACH (x IN l | SET x.k = 5)", "WITH collect(b) AS l SET (l[0]).k = 5", "WITH {n: b} AS m SET (m.n).k = 5",
	"MERGE (m:M) ON CREATE SET b.k = 5, b.j = null, b:Z", "MERGE (m:M) ON CREATE SET b += {k: 5}", "MERGE (m:M) ON CREATE SET b = {k: 5}",
	"MERGE (m:A) ON MATCH SET b.k = 5, b.j = null, b:Z", "MERGE (m:A) ON MATCH SET b += {k: 5}", "MERGE (m:A) ON MATCH SET b = {k: 5}",
	"MERGE (m:M)-[:T]->(o:M) ON CREATE SET b.k = 5, b.j = null, b:Z", "MERGE (m:M)-[:T]->(o:M) ON CREATE SET b = {k: 5}",
}

const deletedNodeSetup = "CREATE (:A {i: 0, k: 1, j: 1})-[:R]->(:B {i: 1, k: 2, j: 2})"

// A write to a node that the statement deleted does nothing, as one to a deleted
// relationship (rmp #3907, #3913).
func TestWritesToDeletedNode_3913(t *testing.T) {
	testfw.Begin(t).Parallel()
	// state runs stmt and returns the nodes it leaves.
	state := func(t *testing.T, stmt string) string {
		t.Helper()
		eng := newEngine3040(t)
		mustRun3040(t, eng, deletedNodeSetup)
		if _, err := firstCells(eng, stmt, map[string]any{"m": map[string]any{"k": 5}}); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
		return strings.Join(projectionRows(t, eng, "MATCH (n) WITH n ORDER BY labels(n)[0], n.i RETURN [labels(n), n.i, n.k, n.j, n.new, n.k2] AS p"), " ")
	}
	for _, write := range nodeWrites3913 {
		t.Run(write, func(t *testing.T) {
			// A MERGE creates its own nodes in both statements.
			want := state(t, "MATCH (b:B) DETACH DELETE b")
			if strings.HasPrefix(write, "MERGE") {
				want = state(t, "MATCH (b:B) DETACH DELETE b "+strings.Split(write, " ON ")[0])
			}
			for _, prefix := range []string{
				"MATCH (b:B) DETACH DELETE b ",
				"MATCH (b:B) OPTIONAL MATCH ()-[r]-(b) DELETE r DELETE b ",
				"MATCH ()-[]-(b:B), () DETACH DELETE b ", // deleted on an earlier row too
				"MATCH p = (b:B) DETACH DELETE p ",
			} {
				if got := state(t, prefix+write); got != want {
					t.Errorf("%s%s: %s, want %s", prefix, write, got, want)
				}
			}
			if got, want := state(t, "CREATE (b:B) DELETE b "+write), state(t, "CREATE (b:B) DELETE b "+strings.Split(write+" ON ", " ON ")[0]); got != want {
				t.Errorf("created and deleted, %s: %s, want %s", write, got, want)
			}
		})
	}
}

func TestReadsOfDeletedNode_3913(t *testing.T) {
	t.Parallel()
	const deleted = "DeletedEntityAccess"
	for _, c := range []struct{ stmt, want, err string }{
		// A copy from a deleted node is an error, as a read of its properties is.
		{stmt: "MATCH (a:A), (b:B) DETACH DELETE b SET a = b", err: deleted},
		{stmt: "MATCH (a:A), (b:B) DETACH DELETE b SET a += b", err: deleted},
		{stmt: "MATCH (a:A), (b:B) DETACH DELETE b WITH a, b SET a = b", err: deleted},
		{stmt: "MATCH (a:A), (b:B) DETACH DELETE b SET a += properties(b)", err: deleted},
		{stmt: "MATCH (a:A), (b:B) DETACH DELETE b SET a.x = b.k", err: deleted},
		{stmt: "MATCH (a:A), (b:B) DETACH DELETE b FOREACH (x IN [b] | SET a = x)", err: deleted},
		{stmt: "MATCH (b:B) DETACH DELETE b MERGE (m:A) ON MATCH SET m += b", err: deleted},
		{stmt: "MATCH (b:B) DETACH DELETE b MERGE (m:M) ON CREATE SET m = b", err: deleted},
		{stmt: "MATCH (a:A), (b:B) DETACH DELETE b MERGE (a)-[t:T]->(a) ON CREATE SET t = b", err: deleted},
		// The write leaves the node deleted.
		{stmt: "MATCH (b:B) DETACH DELETE b SET b.k = 5 RETURN b.k", err: deleted},
		{stmt: "MATCH (b:B) DETACH DELETE b SET b:Z RETURN labels(b)", err: deleted},
		{stmt: "MATCH (b:B) DETACH DELETE b WITH b SET b += {k: 5} RETURN b.k", err: deleted},
		{stmt: "MATCH (b:B) DETACH DELETE b SET b.k = 5 RETURN count(*)", want: "1"},
		// A relationship needs its nodes.
		{stmt: "MATCH (b:B) DETACH DELETE b CREATE (b)-[:T]->(:Q)", err: "node not found"},
		{stmt: "MATCH (b:B) DETACH DELETE b MERGE (b)-[:T]->(:Q)", err: "node not found"},
		{stmt: "MATCH (a:A), (b:B) DETACH DELETE b MERGE (a)-[:T]->(b)", err: "node not found"},
		// A copy from a node without properties is not one from a deleted node.
		{stmt: "MATCH (a:A) CREATE (e:E) SET a = e RETURN size(keys(a))", want: "0"},
		{stmt: "MATCH (a:A), (b:B) SET a = b DETACH DELETE b RETURN a.k", want: "2"},
	} {
		t.Run(c.stmt, func(t *testing.T) {
			t.Parallel()
			eng := newEngine3040(t)
			mustRun3040(t, eng, deletedNodeSetup)
			got, err := firstCells(eng, c.stmt, nil)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Errorf("got %s, error %v; want %s", got, err, c.err)
				}
				return
			}
			if err != nil || got != c.want {
				t.Errorf("got %s, error %v; want %s", got, err, c.want)
			}
		})
	}
}

// A node that another transaction deleted is another case: the write is refused with a
// serialization conflict, whether that transaction has committed or not.
func TestWritesToNodeDeletedByPeer_3913(t *testing.T) {
	testfw.Begin(t)
	ctx := context.Background()
	for _, committed := range []bool{false, true} {
		for _, write := range []string{"SET b.k = 5", "SET b.k = null", "SET b += {k: 5}", "SET b = {k: 5}", "SET b = {}", "SET b:Z", "REMOVE b.k", "REMOVE b:B", "WITH b SET b.k = 5"} {
			eng := lostRmEngine(t, false, deletedNodeSetup)
			t1, t2 := beginTwo(t, ctx, eng)
			if err := execInTx(t1, "MATCH (b:B) DETACH DELETE b"); err != nil {
				t.Fatal(err)
			}
			if committed {
				if err := t1.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			err := execInTx(t2, "MATCH (b:B) "+write)
			if err == nil {
				err = t2.Commit()
			} else if rerr := t2.Rollback(); rerr != nil {
				t.Errorf("%s: rollback: %v", write, rerr)
			}
			if !errors.Is(err, mvcc.ErrSerializationConflict) {
				t.Errorf("%s, peer committed %v: %v, want a serialization conflict", write, committed, err)
			}
			if !committed {
				if err := t1.Rollback(); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}
