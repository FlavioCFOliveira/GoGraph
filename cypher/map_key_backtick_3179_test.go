package cypher_test

// map_key_backtick_3179_test.go — rmp #3179, engine round trip.
//
// The write operators re-read their property maps from MapLiteral.String(), and
// each parse site stripped backticks from the already-decoded key with
// strings.Trim. A key whose name begins or ends with a backtick lost it. This
// test writes such keys through every write clause that reaches the three sites
// — CREATE and MERGE of nodes and relationships, SET = and SET += — with and
// without query parameters (WithParams takes the parameter-aware site), and
// reads the keys back.

import (
	"context"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func TestMapKeyBackticksSurviveWriteClauses(t *testing.T) {
	t.Parallel()
	// Decoded keys: `a, b`, c`d, `e`.
	const m = "{```a`: 1, `b```: 2, `c``d`: 3, ```e```: 4}"
	want := []string{"`a", "`e`", "b`", "c`d"} // sorted, as stringsOf returns

	cases := []struct{ name, setup, query string }{
		{"CREATE node", "", "CREATE (n:N " + m + ") RETURN keys(n)"},
		{"CREATE relationship", "", "CREATE ()-[r:R " + m + "]->() RETURN keys(r)"},
		{"MERGE node", "", "MERGE (n:N " + m + ") RETURN keys(n)"},
		{"MERGE relationship between bound nodes", "", "CREATE (a), (b) MERGE (a)-[r:R " + m + "]->(b) RETURN keys(r)"},
		{"MERGE pattern", "", "MERGE (:A)-[r:R " + m + "]->(:B) RETURN keys(r)"},
		{"SET =", "CREATE (:N {old: 1})", "MATCH (n:N) SET n = " + m + " RETURN keys(n)"},
		{"SET +=", "CREATE (:N)", "MATCH (n:N) SET n += " + m + " RETURN keys(n)"},
		{"CREATE with a non-literal value", "", "UNWIND [1] AS i CREATE (n:N {```a`: i, `b```: 2, `c``d`: 3, ```e```: 4}) RETURN keys(n)"},
	}
	for _, tc := range cases {
		for _, params := range []map[string]expr.Value{nil, {"unused": expr.IntegerValue(0)}} {
			name := tc.name
			if params != nil {
				name += "/with params"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
				if tc.setup != "" {
					runEscaped(t, eng, tc.setup)
				}
				rows := runWithParams3179(t, eng, tc.query, params)
				if len(rows) != 1 {
					t.Fatalf("rows = %d, want 1", len(rows))
				}
				if got := stringsOf(t, rows[0]); !slices.Equal(got, want) {
					t.Errorf("keys = %q, want %q", got, want)
				}
			})
		}
	}

	// A null under a backtick-edged key removes that key, not a trimmed one.
	t.Run("SET += null removes the exact key", func(t *testing.T) {
		t.Parallel()
		eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
		runEscaped(t, eng, "CREATE (:N {```a`: 1, a: 2})")
		rows := runWithParams3179(t, eng, "MATCH (n:N) SET n += {```a`: null} RETURN keys(n)", nil)
		if got := stringsOf(t, rows[0]); !slices.Equal(got, []string{"a"}) {
			t.Errorf("keys = %q, want [a]", got)
		}
	})
}

// runWithParams3179 runs q with params and returns the first column of each row.
func runWithParams3179(t *testing.T, eng *cypher.Engine, q string, params map[string]expr.Value) []expr.Value {
	t.Helper()
	res, err := eng.RunInTx(context.Background(), q, params)
	if err != nil {
		t.Fatalf("RunInTx(%q): %v", q, err)
	}
	defer func() {
		if err := res.Close(); err != nil {
			t.Fatalf("Close(%q): %v", q, err)
		}
	}()
	var rows []expr.Value
	for res.Next() {
		rows = append(rows, res.ValueAt(0))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("Err(%q): %v", q, err)
	}
	return rows
}
