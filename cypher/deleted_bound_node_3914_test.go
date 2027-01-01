package cypher_test

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// A node that the statement deletes on an earlier row, or through another variable, stays
// a node in every form of read, whatever operator bound its variable k (rmp #3910, #3914).
func TestDeletedNodeStaysNode_3914(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	// The short layer takes a random third of the statements, in which every binder still meets
	// every delete and every read, and the soak layer all.
	every := 3
	if testfw.Layer() >= testfw.Soak {
		every = 1
	}
	shift := env.Rand().IntN(every)
	binders := []string{ // k is the node {i: 11}, on two rows or more
		"MATCH (z) MATCH (k {i: 11})",
		"MATCH (z) MATCH (k:B {i: 11})",
		"MATCH (z) MATCH (k:I {i: 11})", // by an index
		"MATCH (z) MATCH (k:I) WHERE k.i > 10",
		"MATCH (z) MATCH (:A)-[:R]->(k)",
		"MATCH (z) MATCH (:A)-[*1..1]->(k)",
		"MATCH (z) OPTIONAL MATCH (:A)-[:R]->(k)",
		"MATCH (z) MERGE (k:B {i: 11})",
		"MATCH (z) MERGE (:A {i: 10})-[:R]->(k:B {i: 11})",
		"MATCH (z), (a:A) MERGE (a)-[:R]->(k:B {i: 11})",
		"MATCH (z) MATCH (q:B {i: 11}) WITH z, q AS k",
		"MATCH (z) MERGE (q:B {i: 11}) WITH z, q AS k",
		"MATCH (z) MERGE (q:B {i: 11}) WITH z, q AS k, count(*) AS c",
		"MATCH (z) MERGE (q:B {i: 11}) WITH z, collect(q) AS l UNWIND l AS k",
		"MATCH (z) CALL { MERGE (k:B {i: 11}) RETURN k }",
		"MATCH (z) CALL { MATCH (q:B {i: 11}) RETURN q AS k UNION MATCH (q:B {i: 11}) RETURN q AS k }",
	}
	deletes := []string{
		"DETACH DELETE z",
		"DETACH DELETE k",
		"FOREACH (x IN [k] | DETACH DELETE x)",
		"FOREACH (k IN [k] | DETACH DELETE k)",
	}
	reads := []struct{ expr, want string }{ // want is the same on every row
		{"id(k) = id(k)", "true"},
		{"k = k", "true"},
		{"k IS NULL", "false"},
		{"id([k][0]) = id(k)", "true"},
		{"id({n: k}.n) = id(k)", "true"},
		{"id(coalesce(k, null)) = id(k)", "true"},
		{"id(CASE WHEN true THEN k END) = id(k)", "true"},
		{"toString(id(k)) = elementId(k)", "true"},
	}
	eng := newEngine3040(t)
	mustRun3040(t, eng, "CREATE INDEX FOR (n:I) ON (n.i)")
	reset := func() {
		t.Helper()
		mustRun3040(t, eng, "MATCH (n) DETACH DELETE n")
		mustRun3040(t, eng, "CREATE (:A {i: 10})-[:R]->(:B:I {i: 11})")
	}
	for i, bind := range binders {
		for j, del := range deletes {
			taken := func(k int) bool { return (i+j+k+shift)%every == 0 }
			for k, r := range reads {
				if !taken(k) {
					continue
				}
				reset()
				q := bind + " " + del + " RETURN " + r.expr + " AS y"
				_, rows, err := run3040(t, eng, q)
				if err != nil || len(rows) < 2 {
					t.Errorf("%s: %d rows, error %v", q, len(rows), err)
					continue
				}
				for _, row := range rows {
					if got := row["y"].String(); got != r.want {
						t.Errorf("%s: %s, want %s", q, got, r.want)
						break
					}
				}
			}
			// As it is, and through the clauses that carry it.
			for k, tail := range []string{"RETURN k AS y", "WITH k AS y RETURN y", "WITH DISTINCT k AS y RETURN y", "WITH collect(k) AS l UNWIND l AS y RETURN y"} {
				if !taken(k) {
					continue
				}
				reset()
				q := bind + " " + del + " " + tail
				_, rows, err := run3040(t, eng, q)
				if err != nil || len(rows) == 0 {
					t.Errorf("%s: %d rows, error %v", q, len(rows), err)
					continue
				}
				for _, row := range rows {
					if got := row["y"].Kind().String(); got != "Node" {
						t.Errorf("%s: %v of kind %s, want a Node", q, row["y"], got)
						break
					}
				}
			}
			// Its properties and labels are gone, which is an error and not null.
			for k, read := range []string{"k.i", "labels(k)", "properties(k)"} {
				if !taken(k) {
					continue
				}
				reset()
				q := bind + " " + del + " RETURN " + read + " AS y"
				if _, rows, err := run3040(t, eng, q); err == nil && del != "DETACH DELETE z" || err != nil && !strings.Contains(err.Error(), "DeletedEntityAccess") {
					t.Errorf("%s: rows %v, error %v; want DeletedEntityAccess", q, rows, err)
				}
			}
		}
	}
	checkScopeCases(t, []scopeCase{
		{query: "UNWIND [1, 2] AS q MERGE (k:B) FOREACH (a IN [k] | DETACH DELETE a) RETURN count(*)", want: "2"},
		// A number stays a number.
		{query: "MATCH (z) MERGE (k:B) DETACH DELETE z WITH 1 AS k RETURN collect(k)", want: "[1, 1]"},
		{query: "MATCH (z) MERGE (k:B) DETACH DELETE z WITH id(k) - id(k) + 77 AS k RETURN collect(k)", want: "[77, 77]"},
	})
}
