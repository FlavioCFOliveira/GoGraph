package cypher_test

// literal_forms_3733_3735_test.go — three parse-level conformance defects found
// by the random Cypher generator (rmp #3668).
//
// Layer: short.
//
//   - #3733: `[v IN list]`, a list comprehension with neither WHERE nor a
//     projection, is the list (openCypher 9 ListComprehension; Neo4j
//     Cypher5Parser.g4 tries listComprehension before listLiteral).
//   - #3734: an escaped path variable binds a shortestPath (openCypher 9
//     Variable = SymbolicName, which admits EscapedSymbolicName).
//   - #3735: the literal `-0.0` is IEEE-754 negative zero (Neo4j
//     Cypher5LiteralInterpreterTest: parseExpression("-0.0") == -0.0d).

import (
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestBareListComprehension_3733(t *testing.T) {
	testfw.Begin(t).Parallel()
	ints := func(vs ...int64) expr.Value {
		l := make(expr.ListValue, len(vs))
		for i, v := range vs {
			l[i] = expr.IntegerValue(v)
		}
		return l
	}
	cases := []struct {
		q    string
		want expr.Value // nil means null
	}{
		{"RETURN [x IN [1, 2]] AS l", ints(1, 2)},
		// The comprehension's variable shadows a bound one.
		{"WITH 5 AS x RETURN [x IN [1, 2]] AS l", ints(1, 2)},
		// Everything after IN is the source, as Neo4j parses it.
		{"RETURN [x IN [1, 2] + [3]] AS l", ints(1, 2, 3)},
		{"RETURN [`a b` IN [4]] AS l", ints(4)},
		{"RETURN size([x IN range(1, 4)]) AS l", expr.IntegerValue(4)},
		{"RETURN [x IN null] AS l", nil},
		// A parenthesised first operand is a list literal of one boolean.
		{"WITH 1 AS x RETURN [(x IN [1, 2])] AS l", expr.ListValue{expr.BoolValue(true)}},
		// A two-element list stays a list literal.
		{"WITH 1 AS x RETURN [x IN [1], x] AS l", expr.ListValue{expr.BoolValue(true), expr.IntegerValue(1)}},
	}
	eng := newEngine3040(t)
	for _, tc := range cases {
		got := singleValue3040(t, eng, tc.q, "l")
		if tc.want == nil {
			if !expr.IsNull(got) {
				t.Errorf("%s = %v, want null", tc.q, got)
			}
			continue
		}
		if got.Kind() != tc.want.Kind() || !expr.IsTruthy(got.Equal(tc.want)) {
			t.Errorf("%s = %v, want %v", tc.q, got, tc.want)
		}
	}
}

func TestEscapedShortestPathVariable_3734(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := newEngine3040(t)
	mustRun3040(t, eng, "CREATE (:S {id: 1})-[:R]->(:S {id: 2})-[:R]->(:S {id: 3})")
	for _, q := range []string{
		"MATCH (a:S {id: 1}), (b:S {id: 3}) MATCH `p` = shortestPath((a)-[*..2]-(b)) RETURN length(`p`) AS l",
		"MATCH (a:S {id: 1}), (b:S {id: 3}) MATCH `p` = shortestPath((a)-[*..2]-(b)) RETURN length(p) AS l",
		"MATCH (a:S {id: 1}), (b:S {id: 3}) MATCH `a``p` = allShortestPaths((a)-[:R*]->(b)) RETURN length(`a``p`) AS l",
		"MATCH (a:S {id: 1}), (b:S {id: 3}) OPTIONAL MATCH `p q` = shortestPath((a)-[*..2]-(b)) RETURN length(`p q`) AS l",
	} {
		got := singleValue3040(t, eng, q, "l")
		if !expr.IsTruthy(got.Equal(expr.IntegerValue(2))) {
			t.Errorf("%s = %v, want 2", q, got)
		}
	}
}

func TestNegativeZeroLiteral_3735(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := newEngine3040(t)
	for _, lit := range []string{"-0.0", "-.0", "-0.000", "-0.0e00", "-0.0e0", "- 0.0"} {
		got := singleValue3040(t, eng, "RETURN "+lit+" AS z", "z")
		f, ok := got.(expr.FloatValue)
		if !ok || f != 0 || !math.Signbit(float64(f)) {
			t.Errorf("RETURN %s = %v (%T), want -0.0", lit, got, got)
		}
	}
	for _, tc := range []struct {
		q    string
		sign int
	}{
		{"RETURN 1.0 / -0.0 AS z", -1},
		{"RETURN 1.0 / 0.0 AS z", 1},
		{"RETURN -1.0 / -0.0 AS z", 1},
	} {
		got := singleValue3040(t, eng, tc.q, "z")
		if f, ok := got.(expr.FloatValue); !ok || !math.IsInf(float64(f), tc.sign) {
			t.Errorf("%s = %v, want %+d Infinity", tc.q, got, tc.sign)
		}
	}
	// Negative zero still equals zero.
	if got := singleValue3040(t, eng, "RETURN -0.0 = 0.0 AS z", "z"); !expr.IsTruthy(got) {
		t.Errorf("RETURN -0.0 = 0.0 = %v, want true", got)
	}
}
