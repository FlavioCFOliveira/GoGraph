package cypher

import (
	"context"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

const gone4073 = "deleted" // the read raises EntityNotFound: DeletedEntityAccess

// answer4073 runs q and returns its first value, gone4073, another error, or "no row".
func answer4073(t *testing.T, e *Engine, q string) string {
	t.Helper()
	r, err := e.RunInTx(t.Context(), q, nil)
	got := "no row"
	if err == nil {
		defer func() { _ = r.Close() }()
		if r.Next() {
			got = r.ValueAt(0).String()
		}
		err = r.Err()
	}
	switch {
	case err == nil:
		return got
	case strings.Contains(err.Error(), "EntityNotFound: DeletedEntityAccess"):
		return gone4073
	}
	return "error: " + err.Error()
}

// ways4073 are the ways to read x after it was deleted: in the same statement, in the clauses
// after a batch that deleted it, and in a later batch, there as itself and out of a list. @ is
// the pattern that binds x, $ the read.
var ways4073 = map[string]string{
	"same statement": "@ DETACH DELETE x RETURN $",
	"after batches":  "@ CALL { WITH x DETACH DELETE x } IN TRANSACTIONS RETURN $",
	"renamed":        "@ CALL { WITH x DETACH DELETE x } IN TRANSACTIONS WITH x AS y WITH y AS x RETURN $",
	"later batch": "@ UNWIND [1, 2] AS i CALL { WITH x, i WITH i, x, CASE i WHEN 2 THEN $ END AS v " +
		"FOREACH (z IN CASE i WHEN 1 THEN [x] ELSE [] END | DETACH DELETE z) RETURN v } IN TRANSACTIONS OF 1 ROWS WITH i, v WHERE i = 2 RETURN v",
	"list in later batch": "@ WITH collect(x) AS xs UNWIND [1, 2] AS i CALL { WITH xs, i WITH i, xs[0] AS x WITH i, x, CASE i WHEN 2 THEN $ END AS v " +
		"FOREACH (z IN CASE i WHEN 1 THEN [x] ELSE [] END | DETACH DELETE z) RETURN v } IN TRANSACTIONS OF 1 ROWS WITH i, v WHERE i = 2 RETURN v",
}

func seed4073(t *testing.T, of testing.TB) *Engine {
	t.Helper()
	e := NewEngine(lpgtest.StringFloat64(of))
	for _, q := range []string{
		"CREATE (:N:N2 {i: 0}), (:N:N2 {i: 1}), (:N:N2 {i: 2, c: 2}), (:N {i: 3})",
		"MATCH (a:N {i: 2}), (b:N {i: 3}) CREATE (a)-[:R {c: 7}]->(b), (b)-[:S {c: 8}]->(a)",
	} {
		rows4072(t, q)(e.RunInTx(t.Context(), q, nil))
	}
	return e
}

// answerOnce4073 is [answer4073] on a graph of its own, which is closed before it returns.
func answerOnce4073(t *testing.T, q string) string {
	t.Helper()
	part := NewScope(t)
	defer part.End()
	return answer4073(t, seed4073(t, part), q)
}

// TestReadsOfDeletedNode_4073: identity and label tests of a deleted node answer, a label test
// with false as in Neo4j; its labels and properties are an error (TCK Return2 [15], [16]); a
// pattern finds it nowhere. The answer does not depend on when or how it was deleted.
func TestReadsOfDeletedNode_4073(t *testing.T) {
	testfw.Begin(t).Parallel()
	for read, want := range map[string]string{
		"x:N":                                    "false",
		"NOT x:N":                                "true",
		"x:N:N2":                                 "false",
		"CASE WHEN x:N THEN 1 ELSE 2 END":        "2",
		"size([y IN [x] WHERE y:N])":             "0",
		"any(y IN [x] WHERE y:N)":                "false",
		"id(x)":                                  "3",
		"x = x":                                  "true",
		"x IS NULL":                              "false",
		"labels(x)":                              gone4073,
		"x.c":                                    gone4073,
		"x.missing":                              gone4073,
		"x['c']":                                 gone4073,
		"x {.c}":                                 gone4073,
		"x {.*}":                                 gone4073,
		"properties(x)":                          gone4073,
		"keys(x)":                                gone4073,
		"x.c IS NULL":                            gone4073,
		"x.c IS NOT NULL":                        gone4073,
		"exists(x.c)":                            gone4073,
		"EXISTS { (x)--() }":                     "false",
		"EXISTS { MATCH (x:N) }":                 "false",
		"COUNT { MATCH (x:N) }":                  "0",
		"size(COLLECT { MATCH (x:N) RETURN 1 })": "0",
		"EXISTS { MATCH (x:N)-->() }":            "false",
		"COUNT { MATCH (y:N) WHERE x:N }":        "0",
		"EXISTS { MATCH (y:N) WHERE x.c = 2 }":   gone4073,
		"size([(x)--(y) | y])":                   "0",
		// Under a name that only the expression knows.
		"[y IN [x] | EXISTS { MATCH (y:N) }][0]":               "false",
		"[y IN [x] | COUNT { MATCH (y:N)-->() }][0]":           "0",
		"[y IN [x] | COUNT { (y)--() }][0]":                    "0",
		"[y IN [x] | EXISTS { MATCH (z:N) WHERE y.c = 2 }][0]": gone4073,
	} {
		for way, form := range ways4073 {
			q := strings.NewReplacer("@", "MATCH (x:N {i: 2})", "$", read).Replace(form)
			if got := answerOnce4073(t, q); got != want {
				t.Errorf("%s, %s: %s, want %s\n%s", read, way, got, want, q)
			}
		}
	}
}

// TestReadsOfDeletedRelationship_4074: type and identity of a deleted relationship answer (TCK
// Return2 [14]) whatever the pattern says of its type; its properties are an error ([17]).
func TestReadsOfDeletedRelationship_4074(t *testing.T) {
	testfw.Begin(t).Parallel()
	const from = "MATCH (:N {i: 3})-"
	reads := map[string]string{
		"type(x)": `"S"`, "x:S": "true", "x:R": "false", "NOT x:S": "false", "x = x": "true", "x IS NULL": "false",
		"id(startNode(x))": "4", "id(endNode(x))": "3",
		"x.c": gone4073, "x['c']": gone4073, "x {.c}": gone4073, "properties(x)": gone4073, "keys(x)": gone4073,
		"x.c IS NULL": gone4073, "x.c IS NOT NULL": gone4073,
		"EXISTS { MATCH ()-[x]->() }": "false", "COUNT { ()-[x]-() }": "0",
	}
	for _, bind := range []string{
		from + "[x]->()", from + "[x:S]->()", from + "[x:R|S]->()", "MATCH (:N {i: 2})<-[x]-()", "MATCH (a:N {i: 3})-[x]-(b) WHERE type(x) = 'S'",
		from + "[xs*1]->() WITH xs[0] AS x", "MATCH p = (:N {i: 3})-[]->() WITH relationships(p)[0] AS x",
	} {
		for read, want := range reads {
			for way, form := range ways4073 {
				form = strings.ReplaceAll(form, "DETACH DELETE", "DELETE")
				q := strings.NewReplacer("@", bind, "$", read).Replace(form)
				if got := answerOnce4073(t, q); got != want {
					t.Errorf("%s, %s: %s, want %s\n%s", read, way, got, want, q)
				}
			}
		}
	}
	// Held by the row as a path or a list of ids until after the deletion.
	for q, want := range map[string]string{
		"MATCH p = (:N {i: 3})-[]->() CALL { WITH p FOREACH (z IN relationships(p) | DELETE z) } IN TRANSACTIONS RETURN type(relationships(p)[0])":           `"S"`,
		"MATCH p = (:N {i: 3})-[]->() CALL { WITH p FOREACH (z IN relationships(p) | DELETE z) } IN TRANSACTIONS RETURN relationships(p)[0].c":               gone4073,
		"MATCH p = (:N {i: 3})-[*2]->() CALL { WITH p FOREACH (z IN relationships(p) | DELETE z) } IN TRANSACTIONS RETURN [x IN relationships(p) | type(x)]": `["S", "R"]`,
		"MATCH (:N {i: 3})-[xs*2]->() CALL { WITH xs FOREACH (z IN xs | DELETE z) } IN TRANSACTIONS RETURN [x IN xs | type(x)]":                              `["S", "R"]`,
		"MATCH (:N {i: 3})-[xs:R|S*2]->() CALL { WITH xs FOREACH (z IN xs | DELETE z) } IN TRANSACTIONS RETURN [x IN xs | x.c]":                              gone4073,
		"MATCH p = (n:N {i: 3})-[]->() CALL { WITH n DETACH DELETE n } IN TRANSACTIONS RETURN nodes(p)[0].c":                                                 gone4073,
		"MATCH p = (n:N {i: 3})-[]->() CALL { WITH n DETACH DELETE n } IN TRANSACTIONS RETURN [x IN nodes(p) | id(x)]":                                       "[4, 3]",
		"MATCH (:N {i: 3})-[x]->() CALL { WITH x DELETE x } IN TRANSACTIONS RETURN {a: [x]}.a[0].c":                                                          gone4073,
		"MATCH (:N {i: 3})-[x]->() CALL { WITH x DELETE x } IN TRANSACTIONS RETURN type({a: [x]}.a[0])":                                                      `"S"`,
	} {
		if got := answerOnce4073(t, q); got != want {
			t.Errorf("%s: %s, want %s", q, got, want)
		}
	}
}

// TestDeletedByAnotherTransaction_4074: a node or a relationship of the rows that another
// transaction deletes between two batches reads as one that the statement deleted.
func TestDeletedByAnotherTransaction_4074(t *testing.T) {
	testfw.Begin(t)
	node := map[string]string{"id(x)": "3", "x:N": "false", "x.c": gone4073, "labels(x)": gone4073, "x IS NULL": "false"}
	rel := map[string]string{"type(x)": `"S"`, "x:S": "true", "x.c": gone4073, "x IS NULL": "false"}
	for _, c := range []struct {
		bind  string
		reads map[string]string
	}{
		{"MATCH (x:N {i: 2})", node}, {"MATCH (x:N {i: 2}) WITH collect(x) AS xs WITH xs[0] AS x", node},
		{"MATCH (:N {i: 3})-[x]->()", rel}, {"MATCH (:N {i: 3})-[x:R|S]->()", rel}, {"MATCH (:N {i: 3})-[xs*1]->() WITH xs[0] AS x", rel},
	} {
		for read, want := range c.reads {
			for where, form := range map[string]string{
				"later batch":   "@ UNWIND [1, 2] AS i CALL { WITH x, i RETURN CASE i WHEN 2 THEN $ END AS v } IN TRANSACTIONS OF 1 ROWS WITH i, v WHERE i = 2 RETURN v",
				"after batches": "@ CALL { WITH x RETURN 1 AS one } IN TRANSACTIONS RETURN $",
			} {
				part := NewScope(t)
				e := seed4073(t, part)
				e.inTxBatchCommittedHookForTest = func(k int64) {
					if k == 1 {
						e2 := NewEngine(e.g)
						const del = "MATCH (n:N {i: 2}) DETACH DELETE n"
						rows4072(t, del)(e2.RunInTx(context.Background(), del, nil))
					}
				}
				q := strings.NewReplacer("@", c.bind, "$", read).Replace(form)
				if got := answer4073(t, e, q); got != want {
					t.Errorf("%s, %s: %s, want %s\n%s", read, where, got, want, q)
				}
				part.End()
			}
		}
	}
}

// TestWritesToGoneEntity_4074: a write to an entity of the rows that an earlier batch or another
// transaction deleted does what a write to one the same batch deleted does.
func TestWritesToGoneEntity_4074(t *testing.T) {
	testfw.Begin(t)
	const node, rel = "MATCH (x:N {i: 2})", "MATCH (:N {i: 3})-[x]->()"
	for _, c := range [][3]string{
		{node, "SET x.c = i", "done"}, {node, "SET x:Q", "done"}, {node, "REMOVE x.c", "done"}, {node, "SET x += {c: i}", "done"},
		{node, "DETACH DELETE x", "done"}, {node, "CREATE (x)-[:Q]->(x)", gone4073}, {node, "MERGE (x)-[:Q]->(x)", gone4073},
		{node, "CREATE (:C {of: x.c})", gone4073},
		{rel, "SET x.c = i", "done"}, {rel, "SET x = {k: 1}", "done"}, {rel, "DELETE x", "done"}, {rel, "CREATE (:C {of: x.c})", gone4073},
	} {
		for _, own := range []bool{false, true} {
			part := NewScope(t)
			e := seed4073(t, part)
			const other = "MATCH (n:N {i: 2}) DETACH DELETE n"
			before := ""
			if own {
				before = " FOREACH (z IN CASE i WHEN 1 THEN [x] ELSE [] END | DETACH DELETE z)"
			} else {
				e.inTxBatchCommittedHookForTest = func(k int64) {
					if k == 1 {
						rows4072(t, other)(NewEngine(e.g).RunInTx(context.Background(), other, nil))
					}
				}
			}
			q := c[0] + " UNWIND [1, 2] AS i CALL { WITH x, i FOREACH (k IN CASE i WHEN 2 THEN [1] ELSE [] END | " + c[1] + ")" + before + " } IN TRANSACTIONS OF 1 ROWS RETURN 'done'"
			if got := strings.Trim(answer4073(t, e, q), `"`); got != c[2] {
				t.Errorf("%s, deleted by the statement %v: %s, want %s", c[1], own, got, c[2])
			}
			const left = "MATCH (n) WHERE n:Q OR n:C OR EXISTS { (n)-[:Q]-() } RETURN count(n)"
			if got := answer4073(t, e, left); got != "0" {
				t.Errorf("%s, deleted by the statement %v: %s nodes written", c[1], own, got)
			}
			part.End()
		}
	}
}

// TestNumberIsNoDeletedNode_4073: a number stays a number under a name, or beside an id, that
// belongs to a deleted node.
func TestNumberIsNoDeletedNode_4073(t *testing.T) {
	testfw.Begin(t)
	const del = "MATCH (x:N {i: 2}) DETACH DELETE x "
	for q, want := range map[string]string{
		del + "WITH 3 AS x RETURN EXISTS { MATCH (y:N) WHERE y.i = x }":                                                 "true",
		del + "WITH id(x) + 70 AS x RETURN COLLECT { UNWIND [1] AS k RETURN x + k }":                                    "[74]",
		del + "WITH id(x) + 70 AS z RETURN [x IN [z] | COLLECT { UNWIND [1] AS k RETURN x }]":                           "[[73]]",
		"MATCH (x:N {i: 2}) CALL { WITH x RETURN 1 AS o } IN TRANSACTIONS WITH id(x) + 70 AS x RETURN x":                "73",
		"MATCH (x:N {i: 2}) WITH id(x) + 70 AS x CALL { WITH x RETURN x AS k } IN TRANSACTIONS RETURN k + x":            "146",
		"UNWIND [70] AS x CALL { WITH x WITH x AS y MATCH (x:N) RETURN y, count(x) AS c } IN TRANSACTIONS RETURN x + y": "140",
	} {
		if got := answerOnce4073(t, q); got != want {
			t.Errorf("%s: %s, want %s", q, got, want)
		}
	}
}
