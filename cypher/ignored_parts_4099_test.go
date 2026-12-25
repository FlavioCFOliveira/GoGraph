package cypher_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// ignoredPaths4099 are the ways a statement is compiled. Each returns the refusal of
// the statement, or nil when it ran to its end.
var ignoredPaths4099 = []struct {
	name   string
	prefix string
	run    func(t *testing.T, e *cypher.Engine, query string) error
}{
	{"Run", "", runPath4099},
	{"RunInTx", "", runInTxPath4099},
	{"ExplicitTx", "", func(t *testing.T, e *cypher.Engine, query string) error {
		t.Helper()
		tx, err := e.BeginTx(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		return finishShape(tx.Exec(query, nil))
	}},
	{"EXPLAIN", "EXPLAIN ", runPath4099},
	{"PROFILE", "PROFILE ", runPath4099},
}

func runPath4099(t *testing.T, e *cypher.Engine, query string) error {
	t.Helper()
	return finishShape(e.Run(t.Context(), query, nil))
}

func runInTxPath4099(t *testing.T, e *cypher.Engine, query string) error {
	t.Helper()
	return finishShape(e.RunInTx(t.Context(), query, nil))
}

// DISTINCT in the call of a function that is not an aggregate, and a YIELD column the
// procedure does not declare, are refused when the statement is compiled (rmp #4099).
func TestIgnoredPartsRefused_4099(t *testing.T) {
	testfw.Begin(t).Parallel()
	const (
		distinct = "SyntaxError.InvalidAggregation"
		unknown  = "SyntaxError.UndefinedVariable"
	)
	size := "Invalid use of DISTINCT with function 'size'"
	column := func(c, p string) string { return "unknown output '" + c + "' of procedure '" + p + "'" }
	for _, c := range []struct{ query, code, message string }{
		{"RETURN size(DISTINCT [1, 1]) AS x", distinct, size},
		{"RETURN toUpper(DISTINCT 'a') AS x", distinct, "function 'toUpper'"},
		{"WITH 1 AS a WHERE size(DISTINCT [a]) = 1 RETURN a", distinct, size},
		{"RETURN count(size(DISTINCT [1])) AS x", distinct, size},
		{"MATCH (n {k: abs(DISTINCT 1)}) RETURN n", distinct, "function 'abs'"},
		{"RETURN 1 AS x ORDER BY size(DISTINCT [x])", distinct, size},
		{"RETURN 1 AS x LIMIT size(DISTINCT [1])", distinct, size},
		{"RETURN EXISTS { MATCH (n) WHERE size(DISTINCT [n.k]) = 1 RETURN n } AS x", distinct, size},
		{"CALL { RETURN size(DISTINCT [1]) AS x } RETURN x", distinct, size},
		{"CALL db.labels() YIELD nolabel RETURN 1 AS x", unknown, column("nolabel", "db.labels")},
		{"CALL db.labels() YIELD nolabel", unknown, column("nolabel", "db.labels")},
		{"CALL db.labels() YIELD label AS l, nothere RETURN l", unknown, column("nothere", "db.labels")},
		{"CALL db.labels() YIELD Label RETURN 1 AS x", unknown, column("Label", "db.labels")},
		{"CALL t.none() YIELD a RETURN 1 AS x", unknown, column("a", "t.none")},
		{"CALL { CALL t.three() YIELD nothere RETURN 1 AS x } RETURN x", unknown, column("nothere", "t.three")},
		{"RETURN COUNT { CALL t.three() YIELD nothere RETURN 1 AS x } AS c", unknown, column("nothere", "t.three")},
	} {
		for _, p := range ignoredPaths4099 {
			t.Run(p.name+"/"+c.query, func(t *testing.T) {
				err := p.run(t, yieldEngine(t), p.prefix+c.query)
				var se *sema.SemanticError
				if !errors.As(err, &se) || !strings.Contains(err.Error(), c.code+":") || !strings.Contains(err.Error(), c.message) {
					t.Fatalf("got %v, want %s with %q", err, c.code, c.message)
				}
			})
		}
	}
}

// A writing statement, and one that commits in batches, are refused too and write
// nothing.
func TestIgnoredPartsRefusedInWrites_4099(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, query := range []string{
		"CREATE (:B {k: size(DISTINCT [1])})",
		"CALL db.labels() YIELD nolabel CREATE (:B)",
		"UNWIND [1] AS i CALL { WITH i CREATE (:B {k: abs(DISTINCT i)}) } IN TRANSACTIONS",
	} {
		t.Run(query, func(t *testing.T) {
			e := yieldEngine(t)
			var se *sema.SemanticError
			if err := runInTxPath4099(t, e, query); !errors.As(err, &se) {
				t.Fatalf("got %v, want a SemanticError", err)
			}
			rows, err := yieldRows(e.Run(t.Context(), "MATCH (b:B) RETURN count(b) AS c", nil))
			if err != nil || len(rows) != 1 || rows[0] != "0" {
				t.Fatalf("B nodes: %v, %v; want 0", rows, err)
			}
		})
	}
}

// A function of the host is no aggregate, whatever its name.
func TestDistinctOnHostFunctionRefused_4099(t *testing.T) {
	testfw.Begin(t).Parallel()
	var calls int64
	e := cypher.NewEngineWithRegistry(lpgtest.StringFloat64(t), counterRegistry{&calls})
	for query, name := range map[string]string{
		"RETURN my.next(DISTINCT 1) AS x": "my.next",
		"RETURN next(DISTINCT 1) AS x":    "next",
	} {
		t.Run(query, func(t *testing.T) {
			err := runPath4099(t, e, query)
			want := "Invalid use of DISTINCT with function '" + name + "'"
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("got %v, want %q", err, want)
			}
		})
	}
}

// The aggregates keep DISTINCT, the other uses of the word stay, and the columns a
// procedure declares are accepted. An unknown procedure keeps its own refusal.
func TestIgnoredPartsAccepted_4099(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, query := range []string{
		"UNWIND [1, 1] AS i RETURN count(DISTINCT i) AS a, sum(DISTINCT i) AS b, avg(DISTINCT i) AS c",
		"UNWIND [1, 1] AS i RETURN min(DISTINCT i) AS a, MAX(DISTINCT i) AS b, Collect(DISTINCT i) AS c",
		"UNWIND [1, 1] AS i RETURN percentileCont(DISTINCT i, 0.5) AS a, percentileDisc(DISTINCT i, 0.5) AS b",
		"UNWIND [1, 1] AS i RETURN stDev(DISTINCT i) AS a, stDevP(DISTINCT i) AS b",
		"UNWIND [1, 1] AS i WITH DISTINCT i RETURN DISTINCT i",
		"RETURN COUNT { MATCH (n) RETURN DISTINCT n.k } AS c",
		"CALL db.labels() YIELD label RETURN label",
		"CALL db.labels() YIELD label AS l RETURN l",
		"CALL db.labels() YIELD *",
		"CALL db.labels()",
		"CALL t.three() YIELD c, a RETURN a",
		"CALL { CALL t.three() YIELD a RETURN a } RETURN a",
	} {
		for _, p := range ignoredPaths4099 {
			t.Run(p.name+"/"+query, func(t *testing.T) {
				if err := p.run(t, yieldEngine(t), p.prefix+query); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
	err := runPath4099(t, yieldEngine(t), "CALL t.missing() YIELD nothere RETURN 1 AS x")
	if err == nil || !strings.Contains(err.Error(), "procedure not found: t.missing") {
		t.Fatalf("unknown procedure: got %v", err)
	}
}
