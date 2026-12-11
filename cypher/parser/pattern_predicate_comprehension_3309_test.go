package parser

// pattern_predicate_comprehension_3309_test.go — regression gate for rmp #3309.
//
// openCypher 9 (grammar 1.0.0-M23, basic-grammar.xml) makes PatternPredicate
// an Atom and gives ListComprehension, Quantifier and PatternComprehension a
// `Where` (WHERE Expression). A relationship pattern is therefore a legal
// predicate in those WHERE positions, also when the comprehension sits in a
// RETURN / WITH projection or a SET right-hand side. A pattern used as a
// value (TCK Pattern1 [22]-[24], List6 [6]) stays rejected, including inside
// a comprehension predicate.

import (
	"errors"
	"strings"
	"testing"
)

func TestPatternPredicateInComprehensionWhereAccepted_3309(t *testing.T) {
	t.Parallel()
	cases := []string{
		// The #3309 reproduction.
		`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A {k:'a'}) RETURN size([y IN cs WHERE (y)-[:R]->(a)]) AS n`,
		`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A) WITH [y IN cs WHERE (y)-[:R]->(a) | y.n] AS r RETURN r`,
		`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A) RETURN [y IN cs WHERE NOT (y)-[:R]->(a)] AS r`,
		`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A) RETURN [y IN cs WHERE (y)-[:R]->(a) AND y.n > 1] AS r`,
		`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A) RETURN [y IN cs WHERE (y)-[:R]->(a) OR (y)-[:R]->()] AS r`,
		`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A) RETURN [y IN cs WHERE (y)-[:R]->(a) XOR y.n = 2] AS r`,
		`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A) RETURN any(y IN cs WHERE (y)-[:R]->(a)) AS r`,
		`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A) RETURN all(y IN cs WHERE (y)-[:R]->(a)) AS r`,
		`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A) RETURN none(y IN cs WHERE (y)-[:R]->(a)) AS r`,
		`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A) WITH single(y IN cs WHERE (y)-[:R]->(a)) AS r RETURN r`,
		`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A) RETURN [z IN [y IN cs WHERE (y)-[:R]->(a)] WHERE NOT (z)-[:R]->(a)] AS r`,
		`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A) RETURN [y IN cs WHERE any(w IN [a] WHERE (y)-[:R]->(w))] AS r`,
		`MATCH (b:A) RETURN [(x:C)-[:R]->(:A) WHERE NOT (x)-[:R]->(b) | x.n] AS r`,
		`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A) SET a.cnt = size([y IN cs WHERE (y)-[:R]->(a)])`,
		`MATCH (x:C) WITH collect(x) AS cs MATCH (a:A) SET a += {cnt: size([y IN cs WHERE (y)-[:R]->(a)])}`,
		// Unchanged: a pattern comprehension's own pattern.
		`MATCH (n) RETURN [(n)-->(b) | b] AS r`,
	}
	for _, q := range cases {
		t.Run(q, func(t *testing.T) {
			t.Parallel()
			if _, err := Parse(q); err != nil {
				t.Fatalf("expected %q to parse, got: %v", q, err)
			}
		})
	}
}

func TestPatternValueInComprehensionStillRejected_3309(t *testing.T) {
	t.Parallel()
	cases := []struct{ q, rule string }{
		// TCK Pattern1 [22], [23], [24].
		{`MATCH (n) RETURN (n)-[]->()`, "projectionItem"},
		{`MATCH (n) WITH (n)-[]->() AS x RETURN x`, "projectionItem"},
		{`MATCH (n) SET n.prop = head(nodes(head((n)-[:REL]->()))).foo`, "setItem"},
		// A pattern used as a value inside a comprehension predicate.
		{`MATCH (n) WITH collect(n) AS cs RETURN [y IN cs WHERE size((y)-->()) > 0] AS r`, "projectionItem"},
		{`MATCH (n) WITH collect(n) AS cs RETURN any(y IN cs WHERE head((y)-->()) IS NULL) AS r`, "projectionItem"},
		{`MATCH (n) WITH collect(n) AS cs RETURN [y IN cs WHERE (y)-->() = true] AS r`, "projectionItem"},
		{`MATCH (n) WITH collect(n) AS cs RETURN [y IN cs WHERE NOT size((y)-->()) > 0 AND true] AS r`, "projectionItem"},
		// A pattern as the comprehension's projection or source.
		{`MATCH (n) WITH collect(n) AS cs RETURN [y IN cs WHERE (y)-->() | (y)-->()] AS r`, "projectionItem"},
		{`MATCH (n) RETURN [y IN (n)-->() WHERE true] AS r`, "projectionItem"},
		{`MATCH (n) RETURN [(n)-->(b) WHERE true | (b)-->()] AS r`, "projectionItem"},
		{`MATCH (n) WITH n, collect(n) AS cs SET n.p = [y IN cs WHERE size((y)-->()) > 0]`, "setItem"},
	}
	for _, c := range cases {
		t.Run(c.q, func(t *testing.T) {
			t.Parallel()
			_, err := Parse(c.q)
			var se *SemaError
			if !errors.As(err, &se) {
				t.Fatalf("expected *SemaError for %q, got %T: %v", c.q, err, err)
			}
			if se.Rule != c.rule || !strings.Contains(se.Message, "relationship-chain pattern is not allowed") {
				t.Fatalf("unexpected error for %q: rule=%q message=%q", c.q, se.Rule, se.Message)
			}
		})
	}
}
