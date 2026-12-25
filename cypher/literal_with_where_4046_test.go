package cypher

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// withWhereValues are what the literals are compared with: every kind of value, the two
// zeros, NaN and the infinities, and integers a float cannot hold.
var withWhereValues = []string{
	"1", "0", "-1", "42", "9007199254740993", "9223372036854775807", "1.0", "0.0", "-0.0", "1.5", "9007199254740992.0",
	"0.0/0.0", "1.0/0.0", "-1.0/0.0", "null", "true", "false", "'a'", "'1'", "''", "'Alice'", "[1]", "[1, null]", "['a']", "[]", "{a: 1}",
	"date('2020-01-02')", "duration('P1D')", "point({x: 1, y: 2})",
}

// withWhereTemplates put a literal, %[1]s, into the WHERE of a WITH, where it becomes a
// parameter. %[2]s is a comparison, %[3]s a list of values and %[4]s another literal.
var withWhereTemplates = []string{
	"UNWIND %[3]s AS v WITH v WHERE v %[2]s %[1]s RETURN v",
	"UNWIND %[3]s AS v WITH v WHERE %[1]s %[2]s v RETURN v",
	"UNWIND %[3]s AS v WITH v WHERE NOT (v %[2]s %[1]s) RETURN v",
	"UNWIND %[3]s AS v WITH v WHERE v %[2]s %[1]s OR v = %[4]s RETURN v, count(*) AS c",
	"UNWIND %[3]s AS v WITH v WHERE (v %[2]s %[1]s) IS NULL RETURN v",
	"UNWIND %[3]s AS v WITH v WHERE v IN [%[1]s, %[4]s] RETURN v",
	"UNWIND %[3]s AS v WITH v WHERE [v] = [%[1]s] RETURN v",
	"UNWIND %[3]s AS v WITH v WHERE v + %[1]s = %[4]s RETURN v",
	"UNWIND %[3]s AS v WITH DISTINCT v ORDER BY v SKIP 1 LIMIT 5 WHERE v %[2]s %[1]s RETURN v",
	"UNWIND %[3]s AS v WITH v, count(*) AS c WHERE c %[2]s %[1]s RETURN v, c",
	"UNWIND %[3]s AS v WITH *, v AS w WHERE w %[2]s %[1]s WITH w WHERE w %[2]s %[4]s RETURN w",
	"MATCH (n) WITH n WHERE n.num %[2]s %[1]s RETURN n.name, n.num",
	"MATCH (n:A) WITH n WHERE n.id %[2]s %[1]s MATCH (n)-->(m) WITH m WHERE m.name = %[4]s RETURN m.name",
	"MATCH (n) WITH n.num AS x WHERE x %[2]s %[1]s MATCH (m) WHERE m.id = x RETURN m.name, x",
	"MATCH (n) OPTIONAL MATCH (n)-[r]->(m) WITH n, m WHERE m.num %[2]s %[1]s RETURN n.name, m.name",
	"MATCH (n) WHERE EXISTS { MATCH (n)-->(m) WITH m WHERE m.num %[2]s %[1]s RETURN m } RETURN n.name",
	"MATCH (n) RETURN n.name AS name, COUNT { MATCH (n)-->(m) WITH m WHERE m.num %[2]s %[1]s RETURN m } AS c",
	"WITH 1 AS x WHERE x %[2]s %[1]s RETURN x",
	"WITH 'a' AS x WHERE x %[2]s %[1]s RETURN x AS y",
	"MATCH (n) WITH n WHERE CASE WHEN n.num %[2]s %[1]s THEN true ELSE n.name = %[4]s END RETURN n.name",
	"MATCH (n) WITH n WHERE any(v IN [n.num, n.name] WHERE v %[2]s %[1]s) RETURN n.name",
}

// TestLiteralsOfWithWhereChangeNoResult runs statements with a literal in the WHERE of a
// WITH on an engine that shares their plans and on one that compiles each text: the columns,
// the rows and the errors are the same. Such statements share a plan since a WITH is visited
// once; the refusal before came from its second visit.
func TestLiteralsOfWithWhereChangeNoResult(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	on, off := diffEngine(t, true), diffEngine(t, false)
	compare := []string{"=", "<>", "<", "<=", ">", ">=", "CONTAINS", "STARTS WITH", "ENDS WITH"}
	literal := func() string {
		if r.IntN(2) == 0 {
			return diffRandString(r)
		}
		return diffRandInt(r)
	}
	shared := map[string]bool{}
	rounds := testfw.AtLeast(r, 40)
	for range rounds {
		for _, tpl := range withWhereTemplates {
			values := make([]string, 1+r.IntN(8))
			for i := range values {
				values[i] = withWhereValues[r.IntN(len(withWhereValues))]
			}
			q := fmt.Sprintf(tpl+"%[5]s", literal(), compare[r.IntN(len(compare))], "["+strings.Join(values, ", ")+"]", literal(), "")
			got, okOn := diffObserve(on, q)
			want, okOff := diffObserve(off, q)
			if !okOn || !okOff {
				t.Fatalf("%s timed out", q)
			}
			if got != want {
				t.Errorf("%s\n  shared plan: %s\n  own plan:    %s", q, got, want)
			}
			if stripped, _, ok := parser.StripLiterals(q); ok {
				if v, hit := on.cache.lookup(stripped); hit && !v.literalSensitive {
					shared[tpl] = true
				}
			}
		}
	}
	if len(shared) < len(withWhereTemplates)*2/3 {
		t.Errorf("only %d of %d templates share a plan", len(shared), len(withWhereTemplates))
	}
}
