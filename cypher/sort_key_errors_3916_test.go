package cypher_test

// sort_key_errors_3916_test.go — an ORDER BY key whose evaluation fails ends the statement
// with the error that the same expression gives in RETURN (rmp #3916).
//
// Layer: short.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

const sortErrorSetup = "CREATE (:P {k: 1, s: 'a'})-[:T]->(:P {k: 2, s: 'b'})-[:T]->(:P {k: 3, s: 'c'})"

// evalErrorOf runs stmt and returns the message of the evaluation error it ends with,
// without the operator that met it, or "" and the rows.
func evalErrorOf(t *testing.T, eng *cypher.Engine, stmt string) (msg string, rows []string) {
	t.Helper()
	res, err := eng.RunAny(context.Background(), stmt, nil)
	if err == nil {
		for res.Next() {
			rows = append(rows, res.ValueAt(0).String())
		}
		err = res.Err()
		if cerr := res.Close(); err == nil {
			err = cerr
		}
	}
	if err == nil {
		return "", rows
	}
	var ee *expr.EvalError
	if errors.As(err, &ee) {
		return ee.Msg, nil
	}
	return err.Error(), nil
}

// TestSortKeyErrors_3916 crosses keys that fail for one of the rows, or for all, with the
// clauses that sort.
func TestSortKeyErrors_3916(t *testing.T) {
	testfw.Begin(t).Parallel()
	keys := []struct{ source, key string }{ // the source gives rows of x
		{"UNWIND [2, 1, 3] AS x", "1 / (x - 1)"},
		{"UNWIND [1] AS x", "x % 0"},
		{"UNWIND [1, 9223372036854775807] AS x", "x + 1"},
		{"UNWIND [{foo: 1}, 'a'] AS x", "x.foo"},
		{"UNWIND [{foo: 1}, [1]] AS x", "x.foo.bar"},
		{"UNWIND [[1], 5] AS x", "x[0]"},
		{"UNWIND ['a', 'b'] AS x", "substring(x, -1)"},
		{"UNWIND [2, 1] AS x", "[y IN [1] | y / (x - 1)]"},
		{"UNWIND [2, 1] AS x", "CASE WHEN x = 1 THEN 1 / 0 ELSE 0 END"},
		{"UNWIND [2, 1] AS x", "COUNT { MATCH (m:P) WHERE m.k = 1 / (x - 1) }"},
		{"MATCH (x:P)", "1 / (x.k - 3)"},
		{"MATCH (x:P)", "x.s.foo"},
		{"MATCH (x:P)", "[(x)-[]->(m) | 1 / (m.k - 2)]"},
		{"MATCH (x:P) DETACH DELETE x", "x.k"},
		{"MATCH (x:P) DETACH DELETE x", "labels(x)"},
		{"MATCH ()-[x]->() DELETE x", "x.k"},
	}
	statements := []string{ // % is the source and $ the key
		"% RETURN 1 AS n ORDER BY $",
		"% RETURN 1 AS n ORDER BY $ DESC",
		"% RETURN 1 AS n ORDER BY n, $",
		"% RETURN 1 AS n ORDER BY $, n",
		"% RETURN x AS n ORDER BY $",
		"% RETURN x ORDER BY $",
		"% RETURN *, 1 AS n ORDER BY $",
		"% RETURN 1 AS n ORDER BY $ LIMIT 1",
		"% RETURN 1 AS n ORDER BY $ DESC LIMIT 1",
		"% RETURN 1 AS n ORDER BY n, $ LIMIT 1",
		"% RETURN 1 AS n ORDER BY $ LIMIT 0",
		"% RETURN 1 AS n ORDER BY $ SKIP 5",
		"% RETURN 1 AS n ORDER BY $ SKIP 1 LIMIT 1",
		"% RETURN DISTINCT x ORDER BY $",
		"% RETURN x, count(*) AS n ORDER BY $",
		"% WITH x ORDER BY $ RETURN 1 AS n",
		"% WITH x ORDER BY $ RETURN count(*) AS n",
		"% WITH x ORDER BY $ LIMIT 1 RETURN 1 AS n",
		"% WITH x ORDER BY $ LIMIT 0 RETURN count(*) AS n",
		"% WITH x ORDER BY $ WHERE false RETURN 1 AS n",
		"% WITH x, 1 AS n ORDER BY $ WHERE n = 2 RETURN n",
		"% WITH x, $ AS v ORDER BY v WHERE x IS NULL RETURN 1 AS n",
		"% WITH DISTINCT x ORDER BY $ WHERE false RETURN 1 AS n",
		"% WITH 1 AS n ORDER BY $ RETURN n",
		"% RETURN 1 AS n ORDER BY $ UNION ALL RETURN 2 AS n",
		"RETURN 2 AS n UNION % RETURN 1 AS n ORDER BY $",
		"CALL { % RETURN 1 AS n ORDER BY $ } RETURN n",
		"CALL { % WITH x ORDER BY $ LIMIT 1 RETURN 1 AS n } RETURN n",
	}
	bodies := []string{ // a body reads only
		"RETURN COUNT { % RETURN 1 AS n ORDER BY $ } AS n",
		"RETURN EXISTS { % RETURN 1 AS n ORDER BY $ } AS n",
		"RETURN COLLECT { % RETURN 1 AS n ORDER BY $ } AS n",
		"RETURN COLLECT { % WITH x ORDER BY $ LIMIT 0 RETURN 1 AS n } AS n",
	}
	for _, c := range keys {
		fill := strings.NewReplacer("%", c.source, "$", c.key)
		if strings.Contains(c.key, "%") {
			fill = strings.NewReplacer("% ", c.source+" ", "$", c.key)
		}
		// A statement that fails changes nothing, so one graph serves them all.
		eng := deletedRelEngine(t, sortErrorSetup)
		want, rows := evalErrorOf(t, eng, c.source+" RETURN "+c.key+" AS v")
		if want == "" {
			t.Fatalf("%s: %s is no error in RETURN: rows %v", c.source, c.key, rows)
		}
		all := statements
		if !strings.Contains(c.source, "DELETE") {
			all = append(all[:len(all):len(all)], bodies...)
		}
		for _, statement := range all {
			stmt := fill.Replace(statement)
			if got, rows := evalErrorOf(t, eng, stmt); got != want {
				t.Errorf("%s\n\tgot  error %q, rows %v\n\twant error %q", stmt, got, rows, want)
			}
		}
	}
	// Without a row nothing is evaluated, as in RETURN.
	eng := deletedRelEngine(t, sortErrorSetup)
	for _, stmt := range []string{
		"UNWIND [] AS x RETURN x ORDER BY 1 / 0",
		"UNWIND [] AS x RETURN x ORDER BY 1 / 0 LIMIT 0",
		"MATCH (x:None) RETURN x ORDER BY 1 / 0 LIMIT 1",
	} {
		if msg, rows := evalErrorOf(t, eng, stmt); msg != "" || len(rows) != 0 {
			t.Errorf("%s: error %q, rows %v, want none", stmt, msg, rows)
		}
	}
}

// TestSortKeyErrorsOfManyRows_3916 places the failing row before and after the point where
// a bounded sort starts to drop rows.
func TestSortKeyErrorsOfManyRows_3916(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, "")
	for _, failing := range []string{"0", "7", "299"} {
		for _, tail := range []string{"", " LIMIT 0", " LIMIT 1", " LIMIT 3", " SKIP 2 LIMIT 3", " LIMIT 200", " LIMIT 1000"} {
			for _, key := range []string{"1 / (x - " + failing + ")", "x, 1 / (x - " + failing + ")", "-x, 1 / (x - " + failing + ")"} {
				stmt := "UNWIND range(0, 299) AS x RETURN x ORDER BY " + key + tail
				if msg, rows := evalErrorOf(t, eng, stmt); !strings.Contains(msg, "by zero") {
					t.Errorf("%s\n\tgot error %q, rows %v", stmt, msg, rows)
				}
			}
		}
	}
}

// TestSortKeysThatAreNull_3916 pins the keys that are null without an error: they sort
// last, and first in a descending order.
func TestSortKeysThatAreNull_3916(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, sortErrorSetup)
	for _, c := range [][2]string{
		{"UNWIND [{i: 1}, {i: 2, k: 1}] AS x RETURN x.i AS i ORDER BY x.k", "[2 1]"},
		{"UNWIND [{i: 1}, {i: 2, k: 1}] AS x RETURN x.i AS i ORDER BY x.k DESC", "[1 2]"},
		{"UNWIND [null, 1] AS x RETURN x ORDER BY x + 1", "[1 null]"},
		{"UNWIND [null, 1] AS x RETURN x ORDER BY 1 / x", "[1 null]"},
		{"UNWIND ['a', 1] AS x RETURN x ORDER BY x < 2", "[1 \"a\"]"},
		{"UNWIND [[], [1]] AS x RETURN x ORDER BY x[0]", "[[1] []]"},
		{"MATCH (n:P) OPTIONAL MATCH (n)-[]->(m) RETURN n.k AS k ORDER BY m.k DESC LIMIT 1", "[3]"},
		{"UNWIND [2, 'a', true, 1.5, [1]] AS x RETURN x ORDER BY x", "[[1] \"a\" true 1.5 2]"},
	} {
		msg, rows := evalErrorOf(t, eng, c[0])
		if got := "[" + strings.Join(rows, " ") + "]"; msg != "" || got != c[1] {
			t.Errorf("%s\n\tgot  %s, error %q\n\twant %s", c[0], got, msg, c[1])
		}
	}
}

// TestPercentileArgumentError_3916: the constant argument of a percentile fails as any
// expression, and a value that is no number is an error; each was taken for 0.5.
func TestPercentileArgumentError_3916(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, "")
	for _, fn := range []string{"percentileCont", "percentileDisc"} {
		for _, c := range [][2]string{
			{"(x, 1 / 0)", "by zero"},
			{"(x, null)", "InvalidArgumentType"},
			{"(x, 'a')", "InvalidArgumentType"},
			{"(x, true)", "InvalidArgumentType"},
			{"(x)", "InvalidNumberOfArguments"},
			{"(x, 2)", "NumberOutOfRange"},
		} {
			stmt := "UNWIND [1, 2] AS x RETURN " + fn + c[0] + " AS p"
			if msg, rows := evalErrorOf(t, eng, stmt); !strings.Contains(msg, c[1]) {
				t.Errorf("%s: error %q, rows %v, want %s", stmt, msg, rows, c[1])
			}
		}
	}
}
