package cypher_test

// write_errors_3927_test.go — an error of a statement that writes ends it and rolls it
// back, whatever is above the write (rmp #3927).
//
// Layer: short.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// errCommitted reports that a transaction with a failed statement was committed.
var errCommitted = errors.New("the transaction was committed")

const failingWriteSetup = "CREATE (:P {k: 1})-[:T {k: 1}]->(:P {k: 2}), (:U {k: 1})"

// failingWrites are clauses that fail after they have written. updates says that the last
// clause updates, so that a statement may end there.
var failingWrites = []struct {
	stmt, err string
	updates   bool
}{
	{"UNWIND [1, 0] AS a CREATE (n:Zz {k: 1 / a})", "by zero", true},
	{"UNWIND [1, 0] AS a CREATE (n:Zz)-[r:R {k: 1 / a}]->(:Zz)", "by zero", true},
	{"UNWIND [1, 0] AS a MERGE (n:Zz {k: 1 / a})", "by zero", true},
	{"UNWIND [1, 0] AS a MERGE (n:Zz {j: a}) ON CREATE SET n.k = 1 / a", "by zero", true},
	{"UNWIND [1, 0] AS a MATCH (n:P {k: 1}) MERGE (n)-[r:R {k: 1 / a}]->(:Zz)", "by zero", true},
	{"UNWIND [1, 0] AS a MATCH (n:P {k: 1}) SET n.z = 1 / a", "by zero", true},
	{"UNWIND [1, 0] AS a MATCH (n:P {k: 1}) SET n += {z: 1 / a}", "by zero", true},
	{"UNWIND [1, 0] AS a MATCH (n:P) SET n:Zz SET n.z = 1 / a", "by zero", true},
	{"UNWIND [1, 0] AS a MATCH (n:P) REMOVE n.k SET n.z = 1 / a", "by zero", true},
	{"UNWIND [2, 1] AS a CREATE (n:U {k: a})", "UNIQUE", true},
	{"MATCH (n:P) CREATE (:Zz) DETACH DELETE CASE WHEN 1 / (n.k - 2) < 9 THEN n END", "by zero", true},
	{"UNWIND [1, 0] AS n FOREACH (x IN [n] | CREATE (:Zz {k: 1 / x}))", "by zero", true},
	{"UNWIND [1] AS n FOREACH (x IN [1, 0] | MERGE (:Zz {k: 1 / x}))", "by zero", true},
	{"UNWIND [1, 0] AS n CALL { WITH n CREATE (:Zz {k: 1 / n}) }", "by zero", true},
	{"UNWIND [1, 0] AS a CALL { WITH a CREATE (n:Zz {k: 1 / a}) RETURN n }", "by zero", false},
	{"UNWIND [1, 0] AS a CALL { WITH a CREATE (n:Zz {k: 1 / a}) RETURN n LIMIT 0 }", "by zero", false},
	{"UNWIND [0, 1] AS a CALL { WITH a CREATE (n:Zz {k: 1 / a}) RETURN n LIMIT 0 }", "by zero", false},
	{"UNWIND [1, 0] AS a CALL { WITH a CREATE (n:Zz {k: 1 / a}) WITH n LIMIT 0 RETURN count(n) AS n }", "by zero", false},
	{"UNWIND [1, 0] AS a CREATE (n:Zz {k: 1 / a}) WITH n LIMIT 0", "by zero", false},
}

// writeConsumers are the ends of a statement, over the variable n.
var writeConsumers = []string{
	"",
	"RETURN 1 AS c",
	"RETURN n AS c LIMIT 0",
	"RETURN n AS c LIMIT $zero",
	"RETURN n AS c LIMIT 1",
	"RETURN n AS c SKIP 5",
	"RETURN n AS c SKIP 5 LIMIT 0",
	"RETURN DISTINCT n AS c LIMIT 0",
	"RETURN n AS c ORDER BY c LIMIT 0",
	"RETURN 1 AS c ORDER BY c LIMIT 0",
	"RETURN count(*) AS c",
	"RETURN count(n) AS c LIMIT 0",
	"RETURN collect(n) AS c SKIP 1 LIMIT 0",
	"RETURN EXISTS { MATCH (m:P) } AS c LIMIT 0",
	"RETURN COLLECT { MATCH (m:P) RETURN m.k } AS c LIMIT 0",
	"WITH n WHERE false RETURN 1 AS c LIMIT 0",
	"WITH n LIMIT 0 RETURN 1 AS c",
	"WITH n LIMIT 0 RETURN count(*) AS c",
	"WITH n LIMIT 0 MATCH (m) RETURN m AS c",
	"WITH n LIMIT 0 OPTIONAL MATCH (m:P) RETURN m AS c LIMIT 0",
	"WITH n LIMIT 0 CREATE (:After)",
	"WITH n LIMIT 0 CREATE (m:After) RETURN m AS c LIMIT 0",
	"WITH n LIMIT 0 FOREACH (x IN [1] | CREATE (:After))",
	"WITH n LIMIT 0 CALL { CREATE (:After) }",
	"WITH n LIMIT 0 CALL { CREATE (m:After) RETURN m LIMIT 0 } RETURN m AS c",
	"WITH n UNWIND [] AS x RETURN x AS c LIMIT 0",
	"RETURN 1 AS c LIMIT 0 UNION ALL RETURN 2 AS c",
	"RETURN 1 AS c LIMIT 0 UNION RETURN 2 AS c LIMIT 0",
}

// wholeGraph returns every node and relationship of eng, in order.
func wholeGraph(t *testing.T, eng *cypher.Engine) string {
	t.Helper()
	rows := projectionRows(t, eng, "MATCH (n) RETURN labels(n) AS l, properties(n) AS p")
	rows = append(rows, projectionRows(t, eng, "MATCH (a)-[r]->(b) RETURN type(r) AS t, properties(r) AS p, labels(a) AS a, labels(b) AS b")...)
	slices.Sort(rows)
	return strings.Join(rows, "\n")
}

// endOf returns the error of a statement: that of the call, or that of its result, which
// is read to its end and closed.
func endOf(res *cypher.Result, err error) error {
	if err != nil {
		return err
	}
	for res.Next() {
		_ = res.Record() // the rows of a failed statement
	}
	err = res.Err()
	if cerr := res.Close(); err == nil {
		err = cerr
	}
	return err
}

// writeRunners return the functions that run a statement in every kind of
// transaction and return its error.
func writeRunners(eng *cypher.Engine) map[string]func(stmt string) error {
	ctx := context.Background()
	params := map[string]any{"zero": int64(0)}
	inExplicit := func(stmt string, end func(tx *cypher.ExplicitTx) error) error {
		tx, err := eng.BeginTx(ctx)
		if err != nil {
			return err
		}
		if err := endOf(tx.ExecAny("CREATE (:Before)", nil)); err != nil {
			return errors.Join(errors.New("the statement before"), err, tx.Rollback())
		}
		err = endOf(tx.ExecAny(stmt, params))
		return errors.Join(err, end(tx))
	}
	return map[string]func(string) error{
		"RunInTxAny": func(stmt string) error {
			return endOf(eng.RunInTxAny(ctx, stmt, params))
		},
		"RunInTxAny, closed unread": func(stmt string) error {
			res, err := eng.RunInTxAny(ctx, stmt, params)
			if err != nil {
				return err
			}
			return errors.Join(res.Err(), res.Close())
		},
		"RunAny": func(stmt string) error {
			return endOf(eng.RunAny(ctx, stmt, params))
		},
		"explicit, rolled back": func(stmt string) error {
			return inExplicit(stmt, (*cypher.ExplicitTx).Rollback)
		},
		"explicit, commit refused": func(stmt string) error {
			return inExplicit(stmt, func(tx *cypher.ExplicitTx) error {
				if tx.Commit() == nil {
					return errCommitted
				}
				return nil
			})
		},
	}
}

// failingWriteEngine returns an engine with the graph the failing writes run on.
func failingWriteEngine(t *testing.T) *cypher.Engine {
	t.Helper()
	eng := deletedRelEngine(t, "CREATE CONSTRAINT u_k FOR (u:U) REQUIRE u.k IS UNIQUE")
	projectionRows(t, eng, failingWriteSetup)
	return eng
}

// checkFailedWrite runs stmt, which must fail with an error that holds want and leave the
// graph as it was.
func checkFailedWrite(t *testing.T, eng *cypher.Engine, stmt, want string, run func(string) error) {
	t.Helper()
	before := wholeGraph(t, eng)
	if err := run(stmt); err == nil {
		t.Errorf("%s: no error, want one with %q", stmt, want)
	} else if !strings.Contains(err.Error(), want) || errors.Is(err, errCommitted) {
		t.Errorf("%s: error %q, want one with %q", stmt, err, want)
	}
	if after := wholeGraph(t, eng); after != before {
		t.Fatalf("%s: the failed statement changed the graph\nbefore:\n%s\nafter:\n%s", stmt, before, after)
	}
}

// TestFailedWriteRollsBack_3927 crosses the failing writes with what can be above them, in
// every kind of transaction.
func TestFailedWriteRollsBack_3927(t *testing.T) {
	testfw.Begin(t).Parallel()
	for kind := range writeRunners(nil) {
		t.Run(kind, func(t *testing.T) {
			for _, w := range failingWrites {
				t.Run(w.stmt, func(t *testing.T) {
					eng := failingWriteEngine(t)
					run := writeRunners(eng)[kind]
					for _, c := range writeConsumers {
						if c != "" || w.updates {
							checkFailedWrite(t, eng, w.stmt+" "+c, w.err, run)
						}
					}
				})
			}
		})
	}
}

// TestFailedBatchRollsBack_3927: a batch of CALL { … } IN TRANSACTIONS that fails is rolled
// back and ends the statement; the batches before it stay.
func TestFailedBatchRollsBack_3927(t *testing.T) {
	testfw.Begin(t).Parallel()
	const outer = "UNWIND [1, 0, 1] AS a CALL { WITH a "
	for _, body := range []struct {
		stmt string
		unit bool
	}{
		{"CREATE (n:Zz {k: 1 / a})", true},
		{"CREATE (n:Zz {k: 1 / a}) RETURN n", false},
		{"CREATE (n:Zz {k: 1 / a}) RETURN n LIMIT 0", false},
		{"CREATE (n:Zz {k: 1 / a}) WITH n LIMIT 0 RETURN count(n) AS n", false},
		{"CREATE (n:Zz {k: 1 / a}) WITH n LIMIT 0 CREATE (:After)", true},
	} {
		for _, end := range []string{"", " RETURN 1 AS c", " RETURN 1 AS c LIMIT 0", " RETURN count(*) AS c LIMIT 0"} {
			if end == "" && !body.unit {
				continue
			}
			eng := failingWriteEngine(t)
			run := writeRunners(eng)["RunInTxAny"]
			checkFailedWrite(t, eng, outer+body.stmt+" } IN TRANSACTIONS OF 3 ROWS"+end, "by zero", run)

			stmt := outer + body.stmt + " } IN TRANSACTIONS OF 1 ROWS" + end
			var ite *cypher.InTransactionsError
			if err := run(stmt); !errors.As(err, &ite) || ite.Batch != 2 || ite.CommittedBatches != 1 {
				t.Errorf("%s: error %v, want one of batch 2 after 1 committed", stmt, err)
			}
			if got := projectionRows(t, eng, "MATCH (n:Zz) RETURN count(n)"); !slices.Equal(got, []string{"1"}) {
				t.Errorf("%s: %v nodes :Zz, want the 1 of the first batch", stmt, got)
			}
		}
	}
}
