package cypher_test

// subquery_outer_names_3882_test.go — the variables of the outer query stay visible in
// every clause of an EXISTS, COUNT or COLLECT body (rmp #3882). The table crosses the
// subquery, the clause that drops the variables of the body, and the use after it.
//
// Layer: short.

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestSubqueryOuterNames_3882(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, "CREATE (a:A {k: 1, j: 7})-[:R]->(b:B {k: 2, j: 7}), (b)-[:S]->(a)")
	mids := []struct {
		text string
		rows [2]int // for the outer nodes with k = 1 and k = 2
	}{
		{"", [2]int{2, 2}},
		{"WITH m AS q", [2]int{2, 2}},
		{"WITH *", [2]int{2, 2}},
		{"WITH *, 1 AS q", [2]int{2, 2}},
		{"WITH a, m", [2]int{2, 2}},
		{"WITH a.k AS q", [2]int{2, 2}},
		{"WITH m AS q WHERE q.k = a.k", [2]int{1, 1}},
		{"WITH m.k AS q ORDER BY abs(q - a.k) LIMIT 1", [2]int{1, 1}},
		{"WITH m AS q WITH 1 AS r WITH r", [2]int{2, 2}},
		{"WITH m AS q UNWIND [1, 2] AS u WITH u", [2]int{4, 4}},
		{"WITH m AS q CALL { WITH a RETURN a.k AS i } WITH i", [2]int{2, 2}},
		{"WITH DISTINCT m.j AS q", [2]int{1, 1}},
		{"WITH DISTINCT m.k AS q WHERE q = a.k", [2]int{1, 1}},
		{"WITH DISTINCT m.k AS q ORDER BY abs(q - a.k) LIMIT 1", [2]int{1, 1}},
		{"WITH m.j AS q, count(*) AS c", [2]int{1, 1}},
		{"WITH a.k AS q, count(m) AS c WHERE c > a.k", [2]int{1, 0}},
		{"WITH count(m) AS q", [2]int{1, 1}},
		{"WITH count(m) AS q WHERE q > a.k", [2]int{1, 0}},
		{"WITH count(m) AS q WITH collect(q) AS l", [2]int{1, 1}},
		{"WITH count(m) AS q LIMIT 0", [2]int{0, 0}},
		{"WHERE m.k = 9 WITH count(m) AS q", [2]int{1, 1}},
		{"WHERE m.k = 9 WITH m AS q", [2]int{0, 0}},
	}
	uses := []struct {
		text string
		vals [2]int
	}{
		{"RETURN a.k AS y", [2]int{1, 2}},
		{"MATCH (a)-->(o) RETURN o.k AS y", [2]int{2, 1}},
		{"MATCH (o) WHERE (a)-->(o) RETURN o.k AS y", [2]int{2, 1}},
		{"MATCH (a) RETURN 5 AS y", [2]int{5, 5}},
		{"UNWIND [a.k] AS y RETURN y", [2]int{1, 2}},
		{"WITH 1 AS one MATCH (o {k: a.k}) WITH o.k * 10 AS z RETURN z + a.k AS y", [2]int{11, 22}},
		{"RETURN COUNT { WITH 1 AS one MATCH (a)-->() RETURN 1 AS w } + a.k AS y", [2]int{2, 3}},
	}
	for _, mid := range mids {
		t.Run(mid.text, func(t *testing.T) {
			t.Parallel()
			for _, use := range uses {
				body := "{ MATCH (m) " + mid.text + " " + use.text + " }"
				var lists, counts, exists, kept, lost []string
				for i, n := range mid.rows {
					k := fmt.Sprintf("Integer %d", i+1)
					vals := make([]string, n)
					for j := range vals {
						vals[j] = fmt.Sprintf("Integer %d", use.vals[i])
					}
					lists = append(lists, k+"|list "+strings.Join(vals, ","))
					counts = append(counts, fmt.Sprintf("%s|Integer %d", k, n))
					exists = append(exists, fmt.Sprintf("%s|Bool %t", k, n > 0))
					if n > 0 {
						kept = append(kept, k)
					} else {
						lost = append(lost, k)
					}
				}
				for _, c := range []struct {
					stmt string
					want []string
				}{
					{"MATCH (a) RETURN a.k AS k, COLLECT " + body + " AS v ORDER BY k", lists},
					{"MATCH (a) RETURN a.k AS k, COUNT " + body + " AS v ORDER BY k", counts},
					{"MATCH (a) RETURN a.k AS k, EXISTS " + body + " AS v ORDER BY k", exists},
					{"MATCH (a) RETURN a.k AS k, [x IN [1] | COUNT " + body + "][0] AS v ORDER BY k", counts},
					{"MATCH (a) WHERE EXISTS " + body + " RETURN a.k AS k ORDER BY k", kept},
					{"MATCH (a) WHERE NOT EXISTS " + body + " RETURN a.k AS k ORDER BY k", lost},
					{"MATCH (a) WITH a WHERE EXISTS " + body + " AND true RETURN a.k AS k ORDER BY k", kept},
				} {
					checkShapes(t, eng, c.stmt, strings.Join(c.want, " ; "))
				}
			}
		})
	}
}

// TestSubqueryOuterKinds_3882 covers outer variables that hold no node, the branches of a
// UNION, nested bodies, the ORDER BY of a RETURN that collapses rows, and what stays as it
// was: a variable of the body that its WITH dropped, and the scope of a CALL.
func TestSubqueryOuterKinds_3882(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, namesSetup)
	for _, c := range [][2]string{
		{"MATCH (a:A) RETURN COUNT { MATCH (m) WITH m AS q MATCH (a) RETURN 1 AS z } AS k", "Integer 2"},
		{"MATCH ()-[r:R]->() RETURN COLLECT { MATCH (m) WITH count(m) AS q MATCH (o)-[r]->() RETURN o.k + r.w }", "list Integer 2"},
		{"MATCH p = (:A)-->() RETURN COLLECT { MATCH (m) WITH DISTINCT 1 AS q RETURN length(p) + q }", "list Integer 2"},
		{"MATCH p = (:A)-->() RETURN COLLECT { MATCH (m) WITH count(m) AS q RETURN p }", "list path " + namesA + namesR + namesB},
		{"UNWIND [2] AS x RETURN COLLECT { MATCH (m) WITH count(m) AS q RETURN x + q }", "list Integer 4"},
		{"UNWIND [2] AS x RETURN COLLECT { MATCH (m) WITH count(m) AS q WITH q RETURN x }", "list Integer 2"},
		{"WITH {k: 2} AS x RETURN COLLECT { MATCH (m) WITH m AS q WHERE q.k = x.k RETURN x }", "list {k=Integer 2}"},
		{"OPTIONAL MATCH (a:None) RETURN COLLECT { MATCH (m) WITH count(m) AS q RETURN a }", "list null"},
		{"MATCH (a:A), (b:B) RETURN COLLECT { WITH 1 AS q MATCH (a)-[r]->(b) RETURN type(r) }", "list String \"R\""},
		{"MATCH (a:A) RETURN COUNT { MATCH (m) WITH m AS q MATCH (a) RETURN 1 AS z UNION ALL WITH 1 AS o MATCH (a)-->() RETURN 1 AS z }", "Integer 3"},
		{"MATCH (a:A) RETURN COUNT { MATCH (m) WITH count(m) AS q RETURN a.k AS z UNION WITH 1 AS o MATCH (a)-->(m) RETURN m.k AS z }", "Integer 2"},
		{"MATCH (a:A) RETURN COLLECT { MATCH (m) WITH m WHERE EXISTS { WITH 1 AS o MATCH (a)-->(m) RETURN 1 AS i } RETURN m.k }", "list Integer 2"},
		{"MATCH (a:A) RETURN COLLECT { MATCH (m:B) WITH m.k AS q RETURN COUNT { MATCH (n) WITH n AS s MATCH (o) WHERE o.k = q AND a.k = 1 RETURN 1 AS i } }", "list Integer 2"},
		{"MATCH (a:B) RETURN COLLECT { MATCH (m) RETURN DISTINCT m.k AS q ORDER BY abs(q - a.k) LIMIT 1 }", "list Integer 2"},
		{"MATCH (a:B) RETURN COLLECT { MATCH (m) RETURN m.k ORDER BY abs(m.k - a.k) LIMIT 1 }", "list Integer 2"},
		{"MATCH (a:B) RETURN COLLECT { MATCH (m) RETURN max(m.k) ORDER BY a.k }", "list Integer 2"},
		{"MATCH (a:B) RETURN COLLECT { MATCH (m) WITH m.k AS q, count(*) AS c RETURN DISTINCT q ORDER BY abs(q - a.k), q LIMIT 1 }", "list Integer 2"},
		{"MATCH (a:A) RETURN COUNT { MATCH (a)-->(m) WITH 1 AS o MATCH (m) RETURN 1 AS i }", "Integer 2"},
		{"MATCH (a:A) RETURN COLLECT { MATCH (m) WITH a AS b, count(m) AS c RETURN b.k + a.k + c }", "list Integer 4"},
		{"MATCH (a:A) CALL { WITH a WITH a.k AS q MATCH (a) RETURN count(a) AS c } RETURN c", "Integer 2"},
		{"MATCH (a:A) RETURN COLLECT { MATCH (m) WITH m CALL { WITH a WITH a.k AS q MATCH (a) RETURN count(a) AS c } RETURN c }", "list Integer 2,Integer 2"},
	} {
		t.Run(c[0], func(t *testing.T) {
			t.Parallel()
			checkShapes(t, eng, c[0], c[1])
		})
	}
}

// TestSubqueryShadowing_3882 pins that no clause of a body binds an outer name again, and
// that what only looks like it is accepted.
func TestSubqueryShadowing_3882(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, namesSetup)
	for _, body := range []string{
		"MATCH (m) WITH m AS a RETURN 1 AS z",
		"WITH 1 AS a RETURN 1 AS z",
		"WITH *, 1 AS a RETURN 1 AS z",
		"MATCH (m) WITH count(m) AS a RETURN 1 AS z",
		"MATCH (m) WITH m AS q WITH q AS a RETURN 1 AS z",
		"UNWIND [1] AS a RETURN 1 AS z",
		"WITH 1 AS q UNWIND [1] AS a RETURN 1 AS z",
		"CALL db.labels() YIELD label AS a RETURN 1 AS z",
		"CALL { RETURN 1 AS a } RETURN 1 AS z",
		"MATCH p = (m) RETURN 1 AS z",
		"WITH 1 AS q MATCH p = (m) RETURN 1 AS z",
		"RETURN 1 AS z UNION MATCH (z) WITH 1 AS a RETURN 1 AS z",
		"RETURN COUNT { WITH 1 AS a RETURN a } AS z",
	} {
		for _, kind := range []string{"EXISTS", "COUNT", "COLLECT"} {
			stmt := "MATCH p = (a)-->() RETURN " + kind + " { " + body + " } AS v"
			if got, err := namedRows(eng, stmt, false); err == nil || !strings.Contains(err.Error(), "VariableAlreadyBound") && !strings.Contains(err.Error(), "ColumnNameConflict") {
				t.Errorf("%s\n got %s, error %v\nwant VariableAlreadyBound", stmt, got, err)
			}
		}
	}
	for _, c := range [][2]string{
		{"MATCH (a:A) RETURN COUNT { MATCH (m) WITH a AS a, m RETURN a } AS v", "Integer 2"},
		{"MATCH (a:A) RETURN COUNT { MATCH (m) RETURN [a IN [m.k] | a] AS z } AS v", "Integer 2"},
		{"MATCH (a:A) WITH a.k AS x RETURN COUNT { MATCH (m) RETURN m AS a } AS v", "Integer 2"},
		{"MATCH (a:A) RETURN COUNT { MATCH (m) RETURN m AS v } AS v", "Integer 2"},
		// The columns of the final RETURN bind nothing in the body.
		{"MATCH (a:A) RETURN COUNT { MATCH (m) RETURN m AS a } AS v", "Integer 2"},
		{"MATCH (a:A) RETURN COLLECT { MATCH (m) RETURN DISTINCT m.k * 3 AS a ORDER BY a DESC } AS v", "list Integer 6,Integer 3"},
		{"MATCH (a:B) RETURN COLLECT { MATCH (m) WITH m.k AS q RETURN q + a.k AS a ORDER BY a } AS v", "list Integer 3,Integer 4"},
	} {
		checkShapes(t, eng, c[0], c[1])
	}
}
