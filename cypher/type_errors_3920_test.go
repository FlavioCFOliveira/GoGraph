package cypher_test

// type_errors_3920_test.go — an expression over a value of the wrong kind is an error and
// not null (rmp #3920).
//
// Layer: short.

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

const typeErrorSetup = "CREATE (:P {k: 1})-[:T]->(:P {k: 2})"

// kindValues are one value of every kind, and kindRow binds them to the list ks: the
// analysis does not know the kind of ks[i].
var kindValues = [][2]string{
	{"int", "2"},
	{"float", "1.5"},
	{"str", "'a'"},
	{"bool", "true"},
	{"list", "[1]"},
	{"map", "{a: 1}"},
	{"date", "date('2020-01-02')"},
	{"datetime", "datetime('2020-01-02T03:04Z')"},
	{"localdatetime", "localdatetime('2020-01-02T03:04')"},
	{"time", "time('03:04Z')"},
	{"localtime", "localtime('03:04')"},
	{"duration", "duration('P1D')"},
	{"point", "point({x: 1, y: 2})"},
	{"node", "a"},
	{"rel", "e"},
	{"path", "p"},
	{"null", "null"},
}

func kindRow() string {
	values := make([]string, len(kindValues))
	for i, v := range kindValues {
		values[i] = v[1]
	}
	return "MATCH p = (a:P)-[e:T]->() WITH [" + strings.Join(values, ", ") + "] AS ks "
}

// kindOutcome is "null", "value" or the prefix of the message of the error of stmt.
func kindOutcome(msg string, rows []string) string {
	if msg != "" {
		kind, _, _ := strings.Cut(msg, ":")
		return kind
	}
	if len(rows) == 1 && rows[0] == "null" {
		return "null"
	}
	return "value"
}

// TestOperatorKinds_3920 evaluates every binary operator over every pair of kinds. The
// outcomes are those of Neo4j 5.26.35, but for two temporal values of one kind, whose
// difference is a duration here, and for a string plus a point, which has no string here.
func TestOperatorKinds_3920(t *testing.T) {
	testfw.Begin(t).Parallel()
	const (
		numbers   = "int float"
		temporal  = "date datetime localdatetime time localtime"
		printable = numbers + " str bool " + temporal + " duration"
		every     = printable + " list map point node rel path"
	)
	defined := map[string][][2]string{ // the pairs an operator has a value for
		"+": {{numbers, numbers}, {"str", printable}, {printable, "str"}, {"list", every}, {every, "list"},
			{temporal + " duration", "duration"}, {"duration", temporal}},
		"-": {{numbers, numbers}, {temporal + " duration", "duration"}, {"date", "date"}, {"datetime", "datetime"},
			{"localdatetime", "localdatetime"}, {"time", "time"}, {"localtime", "localtime"}},
		"*":  {{numbers, numbers}, {"duration", numbers}, {numbers, "duration"}},
		"/":  {{numbers, numbers}, {"duration", numbers}},
		"%":  {{numbers, numbers}},
		"^":  {{numbers, numbers}},
		"=~": {{"str", "str"}},
	}
	eng := deletedRelEngine(t, typeErrorSetup)
	in := func(kinds, kind string) bool { return slices.Contains(strings.Fields(kinds), kind) }
	for op, pairs := range defined {
		for i, l := range kindValues {
			for j, r := range kindValues {
				want := "InvalidArgumentType"
				switch {
				case l[0] == "null" || r[0] == "null":
					want = "null"
				case slices.ContainsFunc(pairs, func(p [2]string) bool { return in(p[0], l[0]) && in(p[1], r[0]) }):
					want = "value"
				case op == "=~" && l[0] != "str":
					want = "null"
				}
				msg, rows := evalErrorOf(t, eng, fmt.Sprintf("%sRETURN ks[%d] %s ks[%d] AS v", kindRow(), i, op, j))
				if got := kindOutcome(msg, rows); got != want {
					t.Errorf("%s %s %s: got %s (%s, %v), want %s", l[0], op, r[0], got, msg, rows, want)
				}
			}
		}
	}
	// These stay null over a value that is no string.
	for _, op := range []string{"CONTAINS", "STARTS WITH", "ENDS WITH"} {
		for i, l := range kindValues {
			want := "null"
			if l[0] == "str" {
				want = "value"
			}
			for _, expr := range []string{fmt.Sprintf("ks[%d] %s 'a'", i, op), fmt.Sprintf("'a' %s ks[%d]", op, i)} {
				msg, rows := evalErrorOf(t, eng, kindRow()+"RETURN "+expr+" AS v")
				if got := kindOutcome(msg, rows); got != want {
					t.Errorf("%s of %s: got %s (%s, %v), want %s", expr, l[0], got, msg, rows, want)
				}
			}
		}
	}
}

// TestUnaryKinds_3920 does the same for the expressions over one value.
func TestUnaryKinds_3920(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, typeErrorSetup)
	const noSuchComponent = "date datetime localdatetime time localtime duration point" // rmp #3931
	for _, c := range []struct{ expr, value, null string }{                             // the kinds with a value, and with a null
		{"-x", "int float", "null"},
		{"x.k", "node", "map rel null"},
		{"x.k IS NULL", "node map rel null", ""},
		{"x {.k}", "node rel map", "null"},
		{"x {.*}", "node rel map", "null"},
		{"x {k: 1}", "node rel map", "null"},
		{"x:P", "node rel", "null"},
	} {
		for i, v := range kindValues {
			want := "InvalidArgumentType"
			if slices.Contains(strings.Fields(c.value), v[0]) {
				want = "value"
			} else if slices.Contains(strings.Fields(c.null), v[0]) {
				want = "null"
			} else if strings.HasPrefix(c.expr, "x.k") && slices.Contains(strings.Fields(noSuchComponent), v[0]) {
				want = "ArgumentError"
			}
			msg, rows := evalErrorOf(t, eng, fmt.Sprintf("%sWITH ks[%d] AS x RETURN %s AS v", kindRow(), i, c.expr))
			if got := kindOutcome(msg, rows); got != want {
				t.Errorf("%s of %s: got %s (%s, %v), want %s", c.expr, v[0], got, msg, rows, want)
			}
		}
	}
}

// TestExpressionErrors_3920 pins the values around the errors: invalid patterns, floats,
// and the operands and elements that decide a result whatever another one gives.
func TestExpressionErrors_3920(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, typeErrorSetup)
	const typeError, patternError = "InvalidArgumentType", "ArgumentError"
	for _, c := range [][2]string{
		{"'a' =~ '('", patternError},
		{"'a' =~ '['", patternError},
		{"'a' =~ '*'", patternError},
		{"'a' =~ 'a)|(b'", patternError},
		{"s =~ $0", "true"},
		{"null =~ '('", "null"},
		{"i =~ '('", "null"},
		{"'a' =~ i", typeError},
		{"'a' =~ null", "null"},
		{"'ab' =~ 'a'", "false"},
		{"'b' =~ 'a|b'", "true"},
		{"1.0 / 0", "+Inf"},
		{"0.0 / 0.0", "NaN"},
		{"1 / null", "null"},
		{"s - null", "null"},
		{"1.5 + 0.25", "1.75"},
		{"m.k.foo", typeError},
		{"m.none.foo", "null"},

		// `i / s` is an error. An operand that decides hides it on either side.
		{"i / s > 1 OR true", "true"},
		{"true OR i / s > 1", "true"},
		{"i / s > 1 AND false", "false"},
		{"false AND i / s > 1", "false"},
		{"null AND i / s > 1 AND false", "false"},
		{"i / s > 1 OR false", typeError},
		{"false OR i / s > 1", typeError},
		{"i / s > 1 AND true", typeError},
		{"null AND i / s > 1", typeError},
		{"i / s > 1 OR null", typeError},
		{"i / s > 1 XOR true", typeError},
		{"NOT i / s > 1", typeError},
		{"i / s > 1 OR s / i > 1", typeError},
		{"1 / (i - i) > 1 OR true", "true"},
		{"coalesce(1, i / s)", "1"},
		{"coalesce(null, i, i / s)", "1"},
		{"coalesce(null, i / s)", typeError},
		{"coalesce(i / s, 1)", typeError},
		{"CASE WHEN true THEN 1 ELSE i / s END", "1"},
		{"any(x IN [i, s] WHERE 1 / x = 1)", "true"},
		{"any(x IN [s, i] WHERE 1 / x = 1)", typeError},
		{"all(x IN [2, s] WHERE 1 / x = 1)", "false"},
		{"all(x IN [i, s] WHERE 1 / x = 1)", typeError},
		{"none(x IN [i, s] WHERE 1 / x = 1)", "false"},
		{"none(x IN [2, s] WHERE 1 / x = 1)", typeError},
		{"single(x IN [i, i, s] WHERE 1 / x = 1)", "false"},
		{"single(x IN [i, s] WHERE 1 / x = 1)", typeError},
		{"any(x IN [null, i] WHERE x = 1)", "true"},
		{"single(x IN [null, i] WHERE x = 1)", "null"},

		// Everything else reads the value, and so the error.
		{"[1, i / s][0]", typeError},
		{"{a: 1, b: i / s}.a", typeError},
		{"size([i / s])", typeError},
		{"(i / s) IS NULL", typeError},
		{"(i / s) = null", typeError},
		{"null + (i / s)", typeError},
		{"reduce(t = 0, x IN [i, s] | t - x)", typeError},
		{"[x IN [i, s] | 1 / x]", typeError},
	} {
		expr := strings.ReplaceAll(c[0], "$0", "'(?i)A'")
		msg, rows := evalErrorOf(t, eng, "UNWIND [{i: 1, s: 'a'}] AS m WITH m, m.i AS i, m.s AS s, {k: 1} AS n WITH i, s, n AS m RETURN "+expr+" AS v")
		got := strings.Join(rows, " ")
		if msg != "" {
			got, _, _ = strings.Cut(msg, ":")
		}
		if got != c[1] {
			t.Errorf("%s: got %s (%s), want %s", expr, got, msg, c[1])
		}
	}
}

// TestPredicateErrorsOnEveryPath_3920 puts predicates that fail for every node in the
// places a predicate is evaluated: a scan and an index, a filter above and below a hop or
// a projection, a subquery, a comprehension, beside a predicate an index serves.
func TestPredicateErrorsOnEveryPath_3920(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, "UNWIND range(1, 1500) AS i CREATE (:P {k: i, s: 'a', f: 1.5})-[:T]->(:Q {k: i, s: 'a', f: 1.5})")
	projectionRows(t, eng, "CREATE INDEX q1 FOR (n:Q) ON (n.k)")
	projectionRows(t, eng, "CREATE INDEX q2 FOR (n:Q) ON (n.s)")
	predicates := []string{
		"n.k / n.s > 1", "(n.k * n.s) IS NULL", "-n.s = 1", "n.k.foo = 1", "n.f.foo IS NULL", "n.s =~ '('", "n.s =~ n.k",
		"n.k = 1 / n.s", "n.k = 1 / 'a'", "n.k > 1 - 'a'", "n.k IN [1 % 'a']", "n.s STARTS WITH (1 ^ 'a')", "n.s = 'a' + {a: 1}", "n.k:P",
	}
	frames := []string{ // % is the label and $ the predicate
		"MATCH (n:%) WHERE $ RETURN count(*) AS c",
		"MATCH (n:%) WHERE $ RETURN count(n) AS c",
		"MATCH (n:%) WHERE $ RETURN n.k AS c",
		"MATCH (n:%) WHERE $ RETURN n AS c LIMIT 1",
		"MATCH (n:%) WHERE $ RETURN sum(n.k) AS c",
		"MATCH (n:%) WHERE $ RETURN n.s AS g, count(*) AS c",
		"MATCH (n:%) WHERE $ RETURN n.k AS c ORDER BY c LIMIT 1",
		"MATCH (n:%) WITH n WHERE $ RETURN count(*) AS c",
		"MATCH (n:%) WHERE n.k = 5 AND $ RETURN count(*) AS c",
		"MATCH (n:%) WHERE $ AND n.k > 1490 RETURN count(*) AS c",
		"MATCH (n:%) WHERE false OR $ RETURN count(*) AS c",
		"MATCH (n:%) WHERE NOT ($) RETURN count(*) AS c",
		"MATCH (n:%)-[:T]-(m) WHERE $ RETURN count(*) AS c",
		"MATCH (m)-[:T]-(n:%) WHERE $ RETURN m.k AS c",
		"MATCH (n:%) OPTIONAL MATCH (n)-[]-(m) WHERE $ RETURN count(m) AS c",
		"MATCH (x:P {k: 3}), (n:%) WHERE $ RETURN count(*) AS c",
		"MATCH (n:%) WHERE EXISTS { MATCH (n)-[]-(m) WHERE $ } RETURN count(*) AS c",
		"MATCH (n:%) RETURN sum(COUNT { MATCH (n)-[]-(m) WHERE $ }) AS c",
		"MATCH (n:%) RETURN count([(n)-[]-(m) WHERE $ | 1]) AS c",
		"MATCH (n:%) RETURN count(CASE WHEN $ THEN 1 END) AS c",
	}
	for _, predicate := range predicates {
		want, _ := evalErrorOf(t, eng, "MATCH (n:P {k: 1}) RETURN "+predicate+" AS v")
		if want == "" {
			t.Fatalf("%s is no error in RETURN", predicate)
		}
		for _, frame := range frames {
			for _, label := range []string{"P", "Q"} {
				stmt := strings.NewReplacer("%", label, "$", predicate).Replace(frame)
				if got, rows := evalErrorOf(t, eng, stmt); got != want {
					t.Errorf("%s\n\tgot  error %q, rows %v\n\twant error %q", stmt, got, rows[:min(len(rows), 3)], want)
				}
			}
		}
		// A predicate that no row reaches is not evaluated, and one beside it decides
		// on either side.
		for _, stmt := range []string{
			"MATCH (n:None) WHERE " + predicate + " RETURN n AS c",
			"MATCH (n:P) WHERE n.k = 5000 AND " + predicate + " RETURN n AS c",
			"MATCH (n:P) WHERE " + predicate + " AND n.k = 5000 RETURN n AS c",
			"MATCH (n:Q) WHERE n.k = 5000 AND " + predicate + " RETURN n AS c",
			"MATCH (n:Q) WHERE " + predicate + " AND n.k = 5000 RETURN n AS c",
			"MATCH (n:Q) WHERE " + predicate + " AND n.k > 5000 RETURN n AS c",
			"MATCH (n:Q) WHERE " + predicate + " AND n.k > 5000 AND " + predicate + " RETURN n AS c",
		} {
			if msg, rows := evalErrorOf(t, eng, stmt); msg != "" || len(rows) != 0 {
				t.Errorf("%s: error %q, rows %v, want none", stmt, msg, rows)
			}
		}
	}
}
