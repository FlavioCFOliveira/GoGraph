package cypher_test

// quoted_leading_digit_3182_test.go — rmp #3182, engine round trip.
//
// A backtick-quoted name may start with a digit (openCypher 9, tag 1.0.0-M23,
// grammar/basic-grammar.xml lines 773-780, EscapedSymbolicName). The parser
// rejected such a name when it was referenced as a variable and when it was a
// map key. This test drives each such position through the engine and checks
// the value it yields.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func TestQuotedLeadingDigitNameEngine(t *testing.T) {
	t.Parallel()
	eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
	runEscaped(t, eng, "CREATE (`1a`:N {`1k`: 7})-[`1r`:R {`2k`: 8}]->(:M) RETURN `1a`, `1r`")
	runEscaped(t, eng, "MERGE (:P {`1k`: 1})")
	runEscaped(t, eng, "MATCH (n:N) SET n += {`3k`: 9}")

	for _, tc := range []struct {
		name, query string
		want        expr.Value
	}{
		{"node variable and map key", "MATCH (`1a`:N) RETURN `1a`.`1k`", expr.IntegerValue(7)},
		{"relationship variable and key", "MATCH ()-[`1r`:R]->() RETURN `1r`.`2k`", expr.IntegerValue(8)},
		{"pattern map key", "MATCH (n:N {`1k`: 7}) RETURN count(n)", expr.IntegerValue(1)},
		{"MERGE map key", "MATCH (p:P {`1k`: 1}) RETURN count(p)", expr.IntegerValue(1)},
		{"SET map key", "MATCH (n:N) RETURN n.`3k`", expr.IntegerValue(9)},
		{"map literal key", "RETURN {`1k`: 5}.`1k`", expr.IntegerValue(5)},
		{"UNWIND variable", "UNWIND [4] AS `1x` RETURN `1x`", expr.IntegerValue(4)},
		{"WITH alias", "WITH 3 AS `1x` RETURN `1x` + 1", expr.IntegerValue(4)},
		{"hex-shaped variable", "WITH 3 AS `0x1F` RETURN `0x1F`", expr.IntegerValue(3)},
		{"exponent-shaped variable", "WITH 3 AS `1e9` RETURN `1e9`", expr.IntegerValue(3)},
		{"list comprehension", "RETURN size([`1x` IN [1, 2] | `1x`])", expr.IntegerValue(2)},
		{"reduce", "RETURN reduce(`1a` = 0, `1x` IN [1, 2] | `1a` + `1x`)", expr.IntegerValue(3)},
		{"path variable", "MATCH `1p` = (:N)-[:R]->(:M) RETURN length(`1p`)", expr.IntegerValue(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, rows := runEscaped(t, eng, tc.query)
			if len(rows) != 1 || !expr.Equivalent(rows[0][0], tc.want) {
				t.Fatalf("%s = %v, want [[%v]]", tc.query, rows, tc.want)
			}
		})
	}

	t.Run("FOREACH variable", func(t *testing.T) {
		runEscaped(t, eng, "FOREACH (`1x` IN [1, 2] | CREATE (:F {k: `1x`}))")
		_, rows := runEscaped(t, eng, "MATCH (f:F) RETURN sum(f.k)")
		if !expr.Equivalent(rows[0][0], expr.IntegerValue(3)) {
			t.Fatalf("sum = %v, want 3", rows[0][0])
		}
	})
}
