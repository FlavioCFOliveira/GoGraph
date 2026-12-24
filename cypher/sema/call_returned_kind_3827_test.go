package sema_test

// call_returned_kind_3827_test.go — rmp #3827: a variable that crosses the border
// of a CALL subquery, either way, keeps its kind, as through a WITH (rmp #3801).
//
// Layer: short.

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestCallSubqueryKeepsKind_3827(t *testing.T) {
	testfw.Begin(t)
	const conflict, notList = sema.KindRedeclaration, sema.KindInvalidArgumentType
	rejected := []struct {
		query string
		kind  sema.ErrorKind
	}{
		{"CALL { MATCH (n:A) RETURN n } MATCH ()-[n]->() RETURN count(*)", conflict},
		{"CALL { MATCH (n:A) RETURN n AS m } MATCH ()-[m]->() RETURN count(*)", conflict},
		{"CALL { MATCH (n:A) RETURN * } MATCH ()-[n]->() RETURN count(*)", conflict},
		{"CALL { MATCH ()-[r]->() RETURN r } MATCH (r) RETURN count(*)", conflict},
		{"CALL { MATCH p = ()-->() RETURN p } MATCH (p) RETURN count(*)", conflict},
		{"CALL { MATCH ()-[r*]->() RETURN r } MATCH (r) RETURN count(*)", conflict},
		{"CALL { RETURN 1 AS x } MATCH (x) RETURN count(*)", conflict},
		{"CALL { MATCH (n) WITH n AS m RETURN m } MATCH ()-[m]->() RETURN count(*)", conflict},
		{"CALL { CALL { MATCH (n) RETURN n } RETURN n AS m } MATCH ()-[m]->() RETURN count(*)", conflict},
		{"CALL { MATCH (n) RETURN n UNION MATCH (n:A) RETURN n } MATCH ()-[n]->() RETURN count(*)", conflict},
		{"CALL { MATCH (n) RETURN n } WITH n AS m MATCH ()-[m]->() RETURN count(*)", conflict},
		{"CALL { MATCH (n) RETURN n } RETURN [x IN n | x] AS v", notList},
		// Into the subquery.
		{"MATCH (n) CALL { WITH n MATCH ()-[n]->() RETURN count(*) AS c } RETURN c", conflict},
		{"MATCH ()-[r]->() CALL { WITH r MATCH (r) RETURN count(*) AS c } RETURN c", conflict},
		{"MATCH (n) CALL { WITH n RETURN n AS m } MATCH ()-[m]->() RETURN count(*)", conflict},
		{"MATCH (n) CALL { RETURN 1 AS c UNION WITH n MATCH ()-[n]->() RETURN 2 AS c } RETURN c", conflict},
	}
	for _, c := range rejected {
		t.Run(c.query, func(t *testing.T) {
			errs := analyse3827(t, c.query)
			if !slices.ContainsFunc(errs, func(e sema.ScopeError) bool { return e.Kind == c.kind }) {
				t.Errorf("got %v, want kind %v", errs, c.kind)
			}
		})
	}
	for _, q := range []string{
		"CALL { MATCH (n:A) RETURN n } MATCH (n)-->(m) RETURN count(*)",
		"CALL { MATCH ()-[r]->() RETURN r } MATCH ()-[r]->() RETURN count(*)",
		"CALL { MATCH ()-[r*]->() RETURN r } MATCH ()-[r*]->() RETURN count(*)",
		"CALL { MATCH ()-[r]->() RETURN [r] AS rs } MATCH ()-[rs*]->() RETURN count(*)",
		"CALL { MATCH ()-[r*]->() RETURN r } RETURN [x IN r | x] AS v",
		"CALL { RETURN null AS n } MATCH (n) RETURN count(*)",
		"CALL { MATCH (n) RETURN head(collect(n)) AS n } MATCH (n) RETURN count(*)",
		// The branches disagree, so the kind is known only at run time.
		"CALL { MATCH (n) RETURN n UNION MATCH ()-[n]->() RETURN n } MATCH (n) RETURN count(*)",
		"CALL { MATCH (n) RETURN n UNION RETURN null AS n } MATCH (n) RETURN count(*)",
		"CALL { RETURN null AS n UNION MATCH (n) RETURN n } MATCH ()-[n]->() RETURN count(*)",
	} {
		t.Run(q, func(t *testing.T) {
			if errs := analyse3827(t, q); len(errs) != 0 {
				t.Errorf("got %v, want no error", errs)
			}
		})
	}
}

func analyse3827(t *testing.T, q string) []sema.ScopeError {
	t.Helper()
	tree, err := parser.Parse(q)
	if err != nil {
		t.Fatal(err)
	}
	return sema.Analyse(tree)
}
