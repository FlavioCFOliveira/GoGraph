package cypher_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// longEvaluations are statements whose time is in one evaluation, or in one comparison of
// a sort: all of them run for more than ten seconds, or for ever, without a deadline.
var longEvaluations = map[string]string{
	"in":                 "WITH range(1, 3000000) AS r RETURN size([x IN range(1, 4095) WHERE (x + 0.5) IN r]) AS x",
	"in of a parameter":  "RETURN size([x IN range(1, 4095) WHERE (x + 0.5) IN $big]) AS x",
	"nested loops":       "RETURN size([x IN range(1, 4000) WHERE any(y IN range(1, 4000) WHERE all(z IN range(1, 4000) WHERE z > 0) AND y < 0)]) AS x",
	"nested reduce":      "RETURN reduce(a = 0, x IN range(1, 4000) | reduce(b = a, y IN range(1, 4000) | reduce(c = b, z IN range(1, 4000) | c + 1))) AS x",
	"equal lists":        "WITH range(1, 1000000) AS r, range(1, 1000000) AS s RETURN size([x IN range(1, 4095) WHERE r <> s]) AS x",
	"compared lists":     "WITH range(1, 1000000) AS r, range(1, 1000000) AS s RETURN size([x IN range(1, 4095) WHERE r < s]) AS x",
	"in of lists":        "WITH range(1, 100000) AS r, [i IN range(1, 20) | range(1, 99999) + 0] AS ls RETURN size([x IN range(1, 4095) WHERE r IN ls]) AS x",
	"case of lists":      "WITH range(1, 1000000) AS r, range(1, 999999) + 0 AS s RETURN size([x IN range(1, 4095) WHERE CASE r WHEN s THEN true ELSE false END]) AS x",
	"string search":      bigString("a", 24) + "RETURN size([x IN range(1, 4095) WHERE s CONTAINS 'b']) AS x",
	"string functions":   bigString("a", 22) + "RETURN size([x IN range(1, 4095) WHERE size(s) = 0]) AS x",
	"compared strings":   bigString("a", 26) + "WITH s, s + 'x' AS t, s + 'y' AS u RETURN size([x IN range(1, 4095) WHERE t > u]) AS x",
	"sorted lists":       "WITH reverse(range(1, 4000000)) AS r RETURN size(sort(r)) AS x",
	"sort of lists":      "WITH range(1, 5000) AS r RETURN size(sort([x IN range(1, 100000) | r])) AS x",
	"doubled value":      "WITH [0] AS a " + strings.Repeat("WITH [a, a] AS a ", 60) + "RETURN a = a AS x",
	"doubled map":        "WITH [0] AS a " + strings.Repeat("WITH {k: a, l: a} AS a ", 60) + "RETURN a = a AS x",
	"doubled by adding":  "WITH [[0]] AS a " + strings.Repeat("WITH [a + a] AS a ", 60) + "RETURN a = a AS x",
	"doubled in returns": "WITH [0] AS a " + strings.Repeat("WITH [a, a] AS a ", 60) + "RETURN a AS x",
	"doubled and sorted": "WITH [0] AS a " + strings.Repeat("WITH [a, a] AS a ", 60) + "UNWIND [1, 2] AS i RETURN a AS x ORDER BY a",
	"collected lists":    "WITH range(1, 1000000) AS r UNWIND range(1, 100000) AS i WITH collect(r) AS c RETURN c = c AS x",
	"collected subquery": "WITH range(1, 1000000) AS r RETURN COLLECT { UNWIND range(1, 100000) AS i RETURN r } = [1] AS x",
	"maximum of nested":  "UNWIND [1, 2] AS i RETURN max(" + strings.Repeat("[", 60) + "1" + strings.Repeat("]", 60) + ") AS x",
	"minimum of nested":  "UNWIND [1, 2] AS i RETURN min(" + strings.Repeat("[", 60) + "1" + strings.Repeat("]", 60) + ") AS x",
	"rows by a list":     "WITH range(1, 1000000) AS r UNWIND range(1, 100000) AS i WITH r, i ORDER BY r, i RETURN count(*) AS x",
	"best rows by list":  "WITH range(1, 1000000) AS r UNWIND range(1, 100000) AS i WITH r, i ORDER BY r, i LIMIT 5 RETURN count(*) AS x",
	"groups by a list":   "WITH range(1, 1000000) AS r UNWIND range(1, 100000) AS i WITH r, count(i) AS n RETURN n AS x",
	"distinct lists":     "WITH range(1, 1000000) AS r UNWIND range(1, 100000) AS i WITH DISTINCT r RETURN 1 AS x",
	"limit":              "RETURN 1 AS x LIMIT reduce(n = 0, r IN [range(1, 3000000)] | size([x IN range(1, 4095) WHERE (x + 0.5) IN r]))",
	"show":               "SHOW INDEXES YIELD name WHERE reduce(n = 0, r IN [range(1, 3000000)] | size([x IN range(1, 4095) WHERE (x + 0.5) IN r])) = 0 RETURN name",
}

// TestLongEvaluationsEndAtTheDeadline pins that a statement whose work is inside one
// expression ends with its context. A value that is built from itself, `WITH [a, a] AS
// a`, is refused instead when it is too large for any function to read.
func TestLongEvaluationsEndAtTheDeadline(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	const deadline = 300 * time.Millisecond
	// The limit is far above the deadline, because the machine may be busy, and far
	// below the time without a deadline.
	const limit = 5 * time.Second
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	if err := finishShape(e.RunInTx(t.Context(), "CREATE INDEX i FOR (n:A) ON (n.a)", nil)); err != nil {
		t.Fatal(err)
	}
	big := make([]any, 3_000_000)
	for i := range big {
		big[i] = i
	}
	params, err := cypher.BindParams(map[string]any{"big": big})
	if err != nil {
		t.Fatal(err)
	}
	for name, q := range longEvaluations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ends := strings.HasSuffix(name, "of nested") // these end by themselves
			deadline := deadline
			if ends {
				deadline = limit
			}
			ctx, cancel := context.WithTimeout(t.Context(), deadline)
			defer cancel()
			done := make(chan error, 1)
			start := time.Now()
			go func() { done <- finishShape(e.Run(ctx, q, params)) }()
			select {
			case err := <-done:
				env.Logf("%s: %v: %.80v", name, time.Since(start).Round(time.Millisecond), err)
				tooLarge := err != nil && (strings.Contains(err.Error(), "nested deeper") || strings.Contains(err.Error(), "budget exceeded") ||
					errors.Is(err, exec.ErrSortMemoryExceeded)) // a fast host fills the memory of the sort first
				if ends {
					if err != nil {
						t.Error(err)
					}
				} else if !errors.Is(err, context.DeadlineExceeded) && !tooLarge {
					t.Errorf("%v, want the error of the deadline", err)
				}
			case <-time.After(limit):
				t.Fatalf("the statement runs %v after a deadline of %v", limit, deadline)
			}
		})
	}
}

// TestAliasedValuesKeepTheirMeaning pins that the bound on the size of a value leaves
// ordinary shared values alone.
func TestAliasedValuesKeepTheirMeaning(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	for q, want := range map[string]string{
		"WITH [0] AS a " + strings.Repeat("WITH [a, a] AS a ", 10) + "RETURN toString(a = a) AS x":                                            "true",
		"WITH range(1, 100000) AS r RETURN toString(size([r, r, r] + [r])) AS x":                                                              "4",
		"WITH range(1, 1000) AS r UNWIND range(1, 1000) AS i WITH collect(r) AS c RETURN toString(size(c)) AS x":                              "1000",
		"RETURN toString(([1, [2, null]] = [1, [2, null]]) IS NULL) AS x":                                                                     "true",
		"RETURN toString([1, [2, null]] = [1, [3, null]]) AS x":                                                                               "false",
		"RETURN toString({a: [1], b: null} = {a: [2], b: null}) AS x":                                                                         "false",
		"RETURN toString([1, 2] < [1, 3]) + toString([[1], [2]] < [[1], [1]]) AS x":                                                           "truefalse",
		"RETURN toString([2] IN [[1], [2]]) + toString(([2] IN [[1], [null]]) IS NULL) + toString(2 IN [1, null] IS NULL) AS x":               "truetruetrue",
		"RETURN CASE [1, [2]] WHEN [1, [3]] THEN 'a' WHEN [1, [2]] THEN 'b' ELSE 'c' END AS x":                                                "b",
		"UNWIND [[1, 2.0], [1.0, 2]] AS l WITH max(l) AS m, min(l) AS n RETURN toString(m[0]) + ' ' + toString(n[0]) AS x":                    "1 1",
		"UNWIND [[3, 1], [1, 2], [1, 1]] AS l WITH l ORDER BY l DESC WITH collect(l) AS c RETURN toString(c = [[3, 1], [1, 2], [1, 1]]) AS x": "true",
		"UNWIND [[3, 1], [1, 2], [1, 1]] AS l WITH l ORDER BY l LIMIT 2 WITH collect(l) AS c RETURN toString(c = [[1, 1], [1, 2]]) AS x":      "true",
	} {
		res, err := e.Run(t.Context(), q, nil)
		if err != nil {
			t.Errorf("%.100s: %v", q, err)
			continue
		}
		got := ""
		for res.Next() {
			got, _ = res.Record()["x"].(string)
			if s, ok := res.Record()["x"].(interface{ String() string }); ok {
				got = strings.Trim(s.String(), `"'`)
			}
		}
		if err := errors.Join(res.Err(), res.Close()); err != nil || got != want {
			t.Errorf("%.100s = %q, %v, want %q", q, got, err, want)
		}
	}
}
