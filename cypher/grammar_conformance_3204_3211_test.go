package cypher_test

// grammar_conformance_3204_3211_test.go — regression tests for the lexer and
// grammar defects of the #3040 differential run:
//
//   - rmp #3204: a float literal with a zero-led fraction or exponent
//     (`1.0e-3`) failed to parse. openCypher 677cbafa grammar/openCypher.bnf,
//     <unsigned numeric literal>.
//   - rmp #3206: `a-c` lexed as `a` and the negative hex digit `-c`.
//     <unsigned hexadecimal integer> requires the `0x` prefix.
//   - rmp #3210: openCypher keywords are non-reserved words, legal as names
//     (<identifier> admits <non-reserved word>).
//   - rmp #3211: a WITH after a CALL { … } subquery failed to parse.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

func TestNumericLiterals_3204(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	cases := []struct {
		lit  string
		want expr.Value
	}{
		{"1.0e-3", expr.FloatValue(0.001)},
		{"1.05e2", expr.FloatValue(105)},
		{"0.0e0", expr.FloatValue(0)},
		{"1.0E+3", expr.FloatValue(1000)},
		{"1.0", expr.FloatValue(1)},
		{"0.5", expr.FloatValue(0.5)},
		{".5e1", expr.FloatValue(5)},
		{"1e3", expr.FloatValue(1000)},
		{"1E-3", expr.FloatValue(0.001)},
		{"2e05", expr.FloatValue(200000)},
		{"-1.0e-3", expr.FloatValue(-0.001)},
		{"-0.0", expr.FloatValue(0)},
		{"2.5f", expr.FloatValue(2.5)},
		{"2.5D", expr.FloatValue(2.5)},
		{"1e3d", expr.FloatValue(1000)},
		{"1_000", expr.IntegerValue(1000)},
		{"1_0.0_1", expr.FloatValue(10.01)},
		{"0x1_F", expr.IntegerValue(31)},
		{"0o1_7", expr.IntegerValue(15)},
		{"42", expr.IntegerValue(42)},
	}
	for _, tc := range cases {
		q := "RETURN " + tc.lit + " AS v"
		got := singleValue3040(t, eng, q, "v")
		if got.Kind() != tc.want.Kind() || !expr.IsTruthy(got.Equal(tc.want)) {
			t.Errorf("%s = %v (%s), want %v (%s)", q, got, got.Kind(), tc.want, tc.want.Kind())
		}
	}
	// The reproduction of the report: a float literal flowing through WITH.
	if got := singleValue3040(t, eng, "WITH 1.0e-2 AS a WITH a RETURN a", "a"); !expr.IsTruthy(got.Equal(expr.FloatValue(0.01))) {
		t.Errorf("WITH 1.0e-2 AS a WITH a RETURN a = %v, want 0.01", got)
	}
}

func TestSubtractionIsNotNegativeHex_3206(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	cases := []struct {
		q    string
		want int64
	}{
		{"WITH 5 AS a, 2 AS c RETURN a-c AS v", 3},
		{"WITH 5 AS a, 2 AS f RETURN a-f AS v", 3},
		{"WITH 5 AS x, 7 AS abc RETURN x-abc AS v", -2},
		{"WITH 5 AS a, 2 AS c RETURN a - c AS v", 3},
		{"WITH 5 AS a, 2 AS e RETURN a-e AS v", 3},
		{"RETURN 0xFF AS v", 255},
		{"RETURN -0x1A AS v", -26},
		{"RETURN -0x8000000000000000 AS v", -9223372036854775808},
		{"RETURN -0 AS v", 0},
	}
	for _, tc := range cases {
		got := singleValue3040(t, eng, tc.q, "v")
		if !expr.IsTruthy(got.Equal(expr.IntegerValue(tc.want))) {
			t.Errorf("%s = %v, want %d", tc.q, got, tc.want)
		}
	}
	// A zero lower bound of a variable-length pattern is rewritten to `-0` by
	// the parser's normalizer and must stay one token.
	mustRun3040(t, eng, "MATCH (a)-[:T*0..]->(b) RETURN a")
}

// nonReservedWords3210 is every <non-reserved word> of openCypher 677cbafa
// (grammar/openCypher.bnf), in the order the grammar lists them.
var nonReservedWords3210 = []string{
	"ALLSHORTESTPATHS", "ALL", "AND", "ANY", "AS", "ASC", "ASCENDING", "BY",
	"CALL", "CASE", "CONTAINS", "COUNT", "CREATE", "DELETE", "DESC",
	"DESCENDING", "DETACH", "DISTINCT", "ELSE", "END", "ENDS", "EXISTS",
	"FALSE", "GROUP", "GROUPS", "IN", "INF", "INFINITY", "IS", "LIMIT",
	"MATCH", "MERGE", "NAN", "NONE", "NOT", "NULL", "OFFSET", "ON", "OPTIONAL",
	"OR", "ORDER", "PATH", "PATHS", "REDUCE", "REMOVE", "RETURN", "SET",
	"SHORTEST", "SHORTESTPATH", "SINGLE", "SKIP", "STARTS", "THEN", "TRIM",
	"TRUE", "UNION", "UNWIND", "WHEN", "WHERE", "WITH", "XOR", "YIELD",
}

func TestNonReservedKeywordsAsNames_3210(t *testing.T) {
	t.Parallel()
	if len(nonReservedWords3210) != 62 {
		t.Fatalf("the grammar lists 62 non-reserved words; the table has %d", len(nonReservedWords3210))
	}
	eng := newEngine3040(t)
	// Where a keyword reading and a name reading are both viable the keyword
	// wins, so a bare reference to a variable named NULL, TRUE or FALSE is the
	// literal; the declaration itself is still legal.
	literal := map[string]expr.Value{"NULL": expr.Null, "TRUE": expr.BoolValue(true), "FALSE": expr.BoolValue(false)}
	for _, kw := range nonReservedWords3210 {
		for _, spelt := range []string{kw, strings.ToLower(kw), kw[:1] + strings.ToLower(kw[1:])} {
			// As a variable.
			want, isLit := literal[kw]
			if !isLit {
				want = expr.IntegerValue(1)
			}
			q := "WITH 1 AS " + spelt + " RETURN " + spelt + " AS v"
			if got := singleValue3040(t, eng, q, "v"); !sameValue3040(got, want) {
				t.Errorf("%s = %v, want %v", q, got, want)
			}
			// As an alias: the column is named as written.
			q = "RETURN 2 AS " + spelt
			cols, _ := mustRun3040(t, eng, q)
			if !equalCols3040(cols, []string{spelt}) {
				t.Errorf("%s: columns %q, want [%q]", q, cols, spelt)
			}
			// As a property key and a map key.
			q = "WITH {" + spelt + ": 3} AS m RETURN m." + spelt + " AS v"
			if got := singleValue3040(t, eng, q, "v"); !sameValue3040(got, expr.IntegerValue(3)) {
				t.Errorf("%s = %v, want 3", q, got)
			}
		}
	}
	// The reproduction of the report.
	if got := singleValue3040(t, eng, "WITH 1 AS On RETURN On", "On"); !sameValue3040(got, expr.IntegerValue(1)) {
		t.Errorf("WITH 1 AS On RETURN On = %v, want 1", got)
	}
	// Keywords as names across clause boundaries, which the token scan of the
	// former hand-written MultiPartQ misread.
	for _, q := range []string{
		"WITH 1 AS with WITH with AS return RETURN return AS v",
		"WITH 1 AS match UNWIND [match] AS where WITH where AS v RETURN v",
	} {
		if got := singleValue3040(t, eng, q, "v"); !sameValue3040(got, expr.IntegerValue(1)) {
			t.Errorf("%s = %v, want 1", q, got)
		}
	}
}

func TestClausesAfterCallSubquery_3211(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	mustRun3040(t, eng, "CREATE (:N {v: 1})")
	cases := []struct {
		q    string
		want int64
	}{
		{"WITH 1 AS u CALL { RETURN 1 AS x } WITH * RETURN x AS v", 1},
		{"CALL { RETURN 1 AS x } WITH x RETURN x AS v", 1},
		{"CALL { RETURN 1 AS x } MATCH (n:N) RETURN n.v + x AS v", 2},
		{"CALL { RETURN 1 AS x } UNWIND [x, x] AS y RETURN sum(y) AS v", 2},
		{"CALL { RETURN 1 AS x } CALL { RETURN 2 AS y } RETURN x + y AS v", 3},
		{"CALL { RETURN 1 AS x } RETURN x AS v", 1},
		{"WITH 1 AS u CALL { RETURN 1 AS x } WITH u + x AS s WITH s RETURN s AS v", 2},
	}
	for _, tc := range cases {
		if got := singleValue3040(t, eng, tc.q, "v"); !sameValue3040(got, expr.IntegerValue(tc.want)) {
			t.Errorf("%s = %v, want %d", tc.q, got, tc.want)
		}
	}
}

// sameValue3040 reports whether got equals want, null included.
func sameValue3040(got, want expr.Value) bool {
	if expr.IsNull(want) {
		return expr.IsNull(got)
	}
	return got.Kind() == want.Kind() && expr.IsTruthy(got.Equal(want))
}

// TestEngineParseHonoursContext_3205: a statement whose context is already
// done is not parsed (rmp #3205, parser.ParseStatementContext), and the
// cancellation is not cached: the same text then runs under a live context.
func TestEngineParseHonoursContext_3205(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	const q = "UNWIND [1, 2, 3] AS x RETURN sum(x) AS v"
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if res, err := eng.Run(cancelled, q, nil); err == nil {
		_ = res.Close() // the assertion is on err
		t.Fatalf("Run with a cancelled context succeeded")
	} else if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run with a cancelled context: error %v, want context.Canceled", err)
	}
	expired, cancelExp := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExp()
	if res, err := eng.RunInTx(expired, q, nil); err == nil {
		_ = res.Close() // the assertion is on err
		t.Fatalf("RunInTx with an expired context succeeded")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunInTx with an expired context: error %v, want context.DeadlineExceeded", err)
	}
	if got := singleValue3040(t, eng, q, "v"); !sameValue3040(got, expr.IntegerValue(6)) {
		t.Errorf("%s after the cancelled runs = %v, want 6", q, got)
	}
}
