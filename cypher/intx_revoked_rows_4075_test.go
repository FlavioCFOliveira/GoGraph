package cypher

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// giveIDsAway4075 revokes the oldest snapshot of e's graph, from which node 2 and its relationships
// must be deleted already, and creates strangers until the ids of the node and of a relationship
// are used again.
func giveIDsAway4075(t *testing.T, e *Engine) {
	t.Helper()
	other := NewEngine(e.g)
	run := func(q string) { t.Helper(); rows4072(t, q)(other.RunInTx(context.Background(), q, nil)) }
	portCSetRetention(e.g, 1)
	for i := 0; portCRevoked(e.g) == 0; i++ {
		if i == 200_000 {
			t.Fatal("the snapshot is not revoked")
		}
		run("MATCH (n:N {i: 1}) SET n.c = coalesce(n.c, 0) + 1")
	}
	portCSetRetention(e.g, 0)
	const reused = "MATCH (n) WHERE id(n) = 3 MATCH (:Other)-[r:STRANGER]->() WHERE id(r) = 2 RETURN n:Other"
	for i := 0; answer4073(t, other, reused) != "true"; i++ {
		if i == 2_000 {
			t.Fatal("the ids are not used again")
		}
		run("CREATE (:Other {i: 999})-[:STRANGER {c: 999}]->(:Other {i: 999})")
	}
}

func deleteNode4075(t *testing.T, e *Engine) {
	t.Helper()
	const q = "MATCH (n:N {i: 2}) DETACH DELETE n"
	rows4072(t, q)(NewEngine(e.g).RunInTx(context.Background(), q, nil))
}

// strangers4075 reports changed or deleted strangers.
func strangers4075(t *testing.T, e *Engine, q string) {
	t.Helper()
	const touched = "MATCH (n) OPTIONAL MATCH (n)-[r]->() WITH n, r WHERE n.w = 1 OR r.w = 1 OR n:W RETURN count(*)"
	if got := answer4073(t, e, touched); got != "0" {
		t.Errorf("WRONG DATA WRITTEN: %s: %s strangers changed", q, got)
	}
	const pairs = "MATCH (n:Other) RETURN count(n) - 2 * COUNT { ()-[:STRANGER]->() }"
	if got := answer4073(t, e, pairs); got != "0" {
		t.Errorf("WRONG DATA DELETED: %s: %s", q, got)
	}
}

// TestRowsAfterRevocation_4075: once the snapshot of the first part of the statement is revoked,
// the id of a deleted entity can name a new one. The rows of the first part are then of no use:
// neither a batch nor the clauses after the call may read or write through them.
func TestRowsAfterRevocation_4075(t *testing.T) {
	testfw.Begin(t)
	const (
		node = "MATCH (x:N {i: 2})"
		rel  = "MATCH (:N {i: 3})-[x]->()"
		tail = " CALL { WITH x RETURN 1 AS one } IN TRANSACTIONS"
	)
	for _, c := range []struct {
		q     string
		opens bool // the revocation comes before the batch opens, not after it committed
	}{
		{node + tail + " RETURN x.i", false},
		{node + tail + " OF 1 ROWS RETURN x:Other", false},
		{node + " WITH collect(x) AS x" + tail + " RETURN x[0].i", false},
		{rel + tail + " RETURN type(x)", false},
		{"MATCH p = (:N {i: 3})-[]->() WITH p AS x" + tail + " RETURN x", false},
		{node + " CALL { WITH x SET x.w = 1 } IN TRANSACTIONS", true},
		{node + " CALL { WITH x DETACH DELETE x } IN TRANSACTIONS", true},
		{node + " WITH collect(x) AS xs CALL { WITH xs FOREACH (x IN xs | SET x.w = 1) } IN TRANSACTIONS", true},
		{node + " CALL { WITH x CREATE (x)-[:W]->(:W) } IN TRANSACTIONS", true},
		{rel + " CALL { WITH x SET x.w = 1 } IN TRANSACTIONS", true},
		{rel + " CALL { WITH x DELETE x } IN TRANSACTIONS", true},
		{node + " CALL { WITH x RETURN x.i AS i } IN TRANSACTIONS RETURN i", true},
	} {
		e := seed4073(t, t)
		revoke := func() {
			e.inTxBatchCommittedHookForTest, e.inTxBatchOpensHookForTest = nil, nil
			deleteNode4075(t, e)
			giveIDsAway4075(t, e)
		}
		if c.opens {
			e.inTxBatchOpensHookForTest = revoke
		} else {
			e.inTxBatchCommittedHookForTest = func(int64) { revoke() }
		}
		_, err := e.RunInTx(t.Context(), c.q, nil)
		if !errors.Is(err, mvcc.ErrSnapshotTooOld) {
			t.Errorf("%s: %v, want ErrSnapshotTooOld", c.q, err)
		}
		var batches *InTransactionsError
		if !errors.As(err, &batches) || batches.CommittedBatches != map[bool]int64{true: 0, false: 1}[c.opens] {
			t.Errorf("%s: %v does not tell the committed batches", c.q, err)
		}
		strangers4075(t, e, c.q)
	}
}

// TestIdsReusedInsideBatch_4075: the node is deleted before the batch opens its snapshot, and its id
// is used again while the batch runs, after the check. The batch does not see the new owner.
func TestIdsReusedInsideBatch_4075(t *testing.T) {
	testfw.Begin(t)
	for _, c := range [][3]string{
		{"MATCH (x:N {i: 2})", "SET x.w = 1", ""},
		{"MATCH (x:N {i: 2})", "DETACH DELETE x", ""},
		{"MATCH (x:N {i: 2})", "CREATE (x)-[:W]->(:W)", gone4073},
		{"MATCH (x:N {i: 2})", "CREATE (:G {v: x:Other})", ""},
		{"MATCH (x:N {i: 2})", "CREATE (:G {v: x.i})", gone4073},
		{"MATCH (x:N {i: 2}) WITH collect(x) AS xs WITH xs[0] AS x", "SET x.w = 1", ""},
		{"MATCH (:N {i: 3})-[x]->()", "SET x.w = 1", ""},
		{"MATCH (:N {i: 3})-[x]->()", "DELETE x", ""},
	} {
		var e *Engine
		reg := funcs.NewRegistry()
		calls := 0
		reg.Register("test.reuse", func([]expr.Value) (expr.Value, error) {
			calls++
			giveIDsAway4075(t, e)
			return expr.IntegerValue(1), nil
		})
		e = NewEngineWithOptions(seed4073(t, t).g, EngineOptions{Registry: reg})
		e.inTxBatchOpensHookForTest = func() { deleteNode4075(t, e) }
		q := c[0] + " CALL { WITH x WITH x, test.reuse() AS k " + c[1] + " } IN TRANSACTIONS"
		_, err := e.RunInTx(t.Context(), q, nil)
		if calls != 1 {
			t.Fatalf("%s: %d calls, error %v", q, calls, err)
		}
		// What needs the first part to know the entity ends with the age of its snapshot.
		if err != nil && !errors.Is(err, mvcc.ErrSnapshotTooOld) && (c[2] == "" || !strings.Contains(err.Error(), "DeletedEntityAccess")) {
			t.Errorf("%s: %v", q, err)
		}
		strangers4075(t, e, q)
		if got := answer4073(t, e, "MATCH (g:G) WHERE g.v RETURN count(g)"); got != "0" {
			t.Errorf("WRONG DATA WRITTEN: %s: a label of the stranger", q)
		}
	}
}

// TestRowsOfBatchesAfterDeletion_4075: the clauses after the call name nodes that the batches created
// and another transaction deleted. The snapshot of the first part, older than those nodes, keeps their
// ids from new ones; once it is revoked, the statement ends.
func TestRowsOfBatchesAfterDeletion_4075(t *testing.T) {
	testfw.Begin(t)
	for _, first := range []string{"UNWIND [1, 2] AS u ", "MATCH (u:N) ", ""} {
		for _, revoked := range []bool{false, true} {
			e := seed4073(t, t)
			q := first + "CALL { CREATE (x:New {i: 5}) RETURN x } IN TRANSACTIONS RETURN x.i"
			e.inTxBatchCommittedHookForTest = func(int64) {
				e.inTxBatchCommittedHookForTest = nil
				other := NewEngine(e.g)
				run := func(q string) []string {
					t.Helper()
					return rows4072(t, q)(other.RunInTx(context.Background(), q, nil))
				}
				ids := run("MATCH (x:New) RETURN id(x)")
				run("MATCH (x:New) DELETE x")
				if revoked {
					portCSetRetention(e.g, 1)
					for i := 0; portCRevoked(e.g) == 0; i++ {
						if i == 200_000 {
							t.Fatal("the snapshot is not revoked")
						}
						run("MATCH (n:N {i: 1}) SET n.c = coalesce(n.c, 0) + 1")
					}
					portCSetRetention(e.g, 0)
				}
				used := false
				for i := 0; i < 2_000 && !used; i++ {
					if !revoked && i == 300 { // purge had its time: with a revocation a few rounds do
						break
					}
					for _, id := range run("CREATE (x:Other {i: 999}) RETURN id(x)") {
						used = used || slices.Contains(ids, id)
					}
				}
				if used != revoked {
					t.Errorf("%s: revoked %v, an id of the batch used again %v", q, revoked, used)
				}
			}
			got := answer4073(t, e, q)
			if want := gone4073; !revoked && got != want {
				t.Errorf("%s: %s, want %s", q, got, want)
			}
			if revoked && !strings.Contains(got, mvcc.ErrSnapshotTooOld.Error()) {
				t.Errorf("%s: %s, want %v", q, got, mvcc.ErrSnapshotTooOld)
			}
		}
	}
}
