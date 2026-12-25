package cypher_test

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// rowsInTx4110 is [rows4100] in a write transaction.
func rowsInTx4110(t *testing.T, e *cypher.Engine, q string) (string, error) {
	t.Helper()
	rows, err := yieldRows(e.RunInTx(t.Context(), q, nil))
	return strings.Join(rows, "; "), err
}

// A property value is judged by what it is, not by how its text begins (rmp #4110).
func TestPropertyValueJudgedByValue_4110(t *testing.T) {
	testfw.Begin(t).Parallel()
	const nested, null = "a nested list or map is not a valid", "a list containing null is not a valid"
	// value is the expression, want what it is, or the refusal when bad.
	cases := []struct {
		value, want string
		bad         bool
	}{
		{"{b: 1}.b", "1", false},
		{"{b: 1}['b']", "1", false},
		{"[[1], [2]][0]", "[1]", false},
		{"[[1, 2], [3]][0][1]", "2", false},
		{"[null, 1][1]", "1", false},
		{"[{b: 1}][0].b", "1", false},
		{"[{b: 1}, 2][1..]", "[2]", false},
		{"[{b: 1}.b, [2][0]]", "[1, 2]", false},
		{"[[1], 2][1..] + [3]", "[2, 3]", false},
		{"{k: i}.k", "7", false},
		{"[i, {k: i}.k]", "[7, 7]", false},
		{"[1, 2]", "[1, 2]", false},
		{"[]", "[]", false},
		{"{b: 1}", nested, true},
		{"[[1]]", nested, true},
		{"[{b: 1}]", nested, true},
		{"[1, null]", null, true},
		{"{b: [[1]]}.b", nested, true},
		{"[[[1]], 2][0]", nested, true},
		{"[[1], 2] + [3]", nested, true},
		{"{b: [1, null]}.b", null, true},
		{"[1, {b: null}.b]", null, true},
	}
	for _, form := range []string{
		"WITH 7 AS i CREATE (n:N {a: $}) RETURN n.a",
		"WITH 7 AS i CREATE (:N)-[n:R {a: $}]->(:N) RETURN n.a",
		"WITH 7 AS i MERGE (n:N {a: $}) RETURN n.a",
		"WITH 7 AS i MERGE (:N {b: 1})-[n:R {a: $}]->(:N) RETURN n.a",
		"WITH 7 AS i CREATE (n:N) SET n.a = $ RETURN n.a",
		"WITH 7 AS i CREATE (n:N) SET n = {a: $} RETURN n.a",
		"WITH 7 AS i CREATE (n:N) SET n += {a: $} RETURN n.a",
		"WITH 7 AS i MERGE (n:N) ON CREATE SET n.a = $ RETURN n.a",
		"WITH 7 AS i MERGE (n:N) ON CREATE SET n += {a: $} RETURN n.a",
	} {
		e := cypher.NewEngine(lpgtest.StringFloat64(t))
		for _, c := range cases {
			q := strings.Replace(form, "$", c.value, 1)
			got, err := rowsInTx4110(t, e, q)
			if c.bad {
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Errorf("%s: got %s, %v, want an error with %q", q, got, err, c.want)
				}
				if n, err := rows4100(t, e, "MATCH (n) RETURN count(n)", nil); err != nil || n != "0" {
					t.Errorf("%s left %s nodes, %v", q, n, err)
				}
			} else if err != nil || got != c.want {
				t.Errorf("%s = %s, %v, want %s", q, got, err, c.want)
			}
			if err := runInTxPath4099(t, e, "MATCH (n) DETACH DELETE n"); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// A CALL that ends with the WHERE of its YIELD returns the rows it keeps, on every path.
func TestCallYieldWhereWithoutReturn_4110(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := yieldEngine(t)
	for _, c := range []struct{ query, columns, want string }{
		{"CALL t.three() YIELD a WHERE a = 'a2'", "a", "a2"},
		{"CALL t.three() YIELD c, a AS x WHERE x <> 'a2'", "c x", "1 a1"},
		{"CALL t.three() YIELD c WHERE c > 5", "c", ""},
		{"CALL t.three() YIELD c WHERE null", "c", ""},
		{"CALL t.three() YIELD c", "c", "1; 2"},
	} {
		for name, run := range map[string]func() (*cypher.Result, error){
			"Run":         func() (*cypher.Result, error) { return e.Run(t.Context(), c.query, nil) },
			"RunInTx":     func() (*cypher.Result, error) { return e.RunInTx(t.Context(), c.query, nil) },
			"RunStreamed": func() (*cypher.Result, error) { return e.RunStreamed(t.Context(), c.query, nil) },
		} {
			res, err := run()
			columns := ""
			if err == nil {
				columns = strings.Join(res.Columns(), " ")
			}
			rows, err := yieldRows(res, err)
			if got := strings.Join(rows, "; "); err != nil || got != c.want || columns != c.columns {
				t.Errorf("%s: %s = %q of %q, %v, want %q of %q", name, c.query, got, columns, err, c.want, c.columns)
			}
		}
		for _, p := range ignoredPaths4099 {
			if err := p.run(t, e, p.prefix+c.query); err != nil {
				t.Errorf("%s: %s: %v", p.name, c.query, err)
			}
		}
	}
}

// A predicate that is no Boolean is an error wherever a predicate stands, and one that is
// null keeps nothing.
func TestPredicateMustBeBoolean_4110(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	if err := runInTxPath4099(t, e, "CREATE (:P {name: 'x', i: 1, b: true, l: [1]})-[:R {name: 'x', b: true}]->(:Q {name: 'x', b: true})"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ query, column string }{
		{"MATCH (n:P) WHERE $ RETURN 1", "n"},
		{"MATCH (n:P) WHERE $ RETURN n.i", "n"},
		{"MATCH (n:P) WHERE n.i = 1 AND $ RETURN n.i", "n"},
		{"MATCH (n:P)-[r:R]->(m:Q) WHERE $ RETURN 1", "m"},
		{"MATCH (n:P)-[r:R]->(m:Q) WHERE $ RETURN 1", "r"},
		{"MATCH (n:P), (m:Q) WHERE n.name = m.name AND $ RETURN 1", "m"},
		{"MATCH (n:P) WITH n WHERE $ RETURN 1", "n"},
		{"MATCH (n:P) RETURN size([x IN [1] WHERE $])", "n"},
		{"MATCH (n:P) RETURN size([(n)-->(m) WHERE $ | 1])", "m"},
		{"MATCH (n:P) UNWIND [y IN [any(x IN [1] WHERE $)] WHERE y] AS z RETURN 1", "n"},
		{"MATCH (n:P) UNWIND CASE WHEN $ THEN [1] END AS z RETURN 1", "n"},
		{"MATCH (n:P) WHERE EXISTS { MATCH (m:Q) WHERE $ } RETURN 1", "m"},
		{"MATCH (n:P) WHERE COUNT { MATCH (m:Q) WHERE $ } = 1 RETURN 1", "m"},
	} {
		q := func(p string) string { return strings.Replace(c.query, "$", p, 1) }
		if got, err := rows4100(t, e, q(c.column+".b"), nil); err != nil || got != "1" {
			t.Errorf("%s = %q, %v, want one row", q(c.column+".b"), got, err)
		}
		for _, p := range []string{".missing", ".name = null"} {
			if got, err := rows4100(t, e, q(c.column+p), nil); err != nil || got != "" && got != "0" {
				t.Errorf("%s = %q, %v, want no row", q(c.column+p), got, err)
			}
		}
		if got, err := rows4100(t, e, q(c.column+".name"), nil); err == nil || !strings.Contains(err.Error(), "InvalidArgumentType") {
			t.Errorf("%s = %q, %v, want InvalidArgumentType", q(c.column+".name"), got, err)
		}
	}
}

func TestSoundExpressions_4110(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	for _, tc := range []struct{ query, want string }{
		{"RETURN any(x IN ['a'] WHERE x + 'b' = 'ab'), all(x IN [true] WHERE 'b' + x = 'btrue'), none(x IN ['a'] WHERE x + 1 = 'a1'), [x IN [true] WHERE ('b' + x) IS NULL | x]", "true true false []"},
		{"RETURN toString(1e20), toString(1e21), toString(-1e22), '' + 1e21, toString(1.5e21)", `"100000000000000000000.0" "1000000000000000000000.0" "-10000000000000000000000.0" "1000000000000000000000.0" "1500000000000000000000.0"`},
		{"RETURN toFloat(toString(1.7976931348623157e308)) = 1.7976931348623157e308, toString(1e-7), toString(1.0/0.0)", `true "0.0000001" "+Inf"`},
		{"RETURN nodes(null), relationships(null)", "null null"},
	} {
		if got, err := rows4100(t, e, tc.query, nil); err != nil || got != tc.want {
			t.Errorf("%s = %s, %v, want %s", tc.query, got, err, tc.want)
		}
	}
	for q, message := range map[string]string{
		"RETURN any(x IN [true] WHERE x + 1 = 2)":    "InvalidArgumentType",
		"RETURN any(x IN ['a'] WHERE x - 1 = 2)":     "SyntaxError.InvalidArgumentType",
		"RETURN 'a' + {b: 1}":                        "InvalidArgumentType",
		"RETURN nodes([1])":                          "nodes() argument 0: got List, want Path",
		"RETURN relationships([1])":                  "relationships() argument 0: got List, want Path",
		"CREATE p = (n)-[:R]->(m) RETURN nodes([n])": "nodes() argument 0: got List, want Path",
	} {
		if _, err := rowsInTx4110(t, e, q); err == nil || !strings.Contains(err.Error(), message) {
			t.Errorf("%s: got %v, want %q", q, err, message)
		}
	}
}
