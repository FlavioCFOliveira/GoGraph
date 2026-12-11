package sema_test

// list_source_type_3325_test.go — rmp #3325: the iteration source of a list
// comprehension, a quantifier (all/any/none/single) or reduce that is
// statically known not to be a List is a compile-time InvalidArgumentType, as
// a non-list right operand of IN is (TCK List5 [42]). Sources of unknown type
// (parameters, null, function results, WITH-forwarded variables) are left to
// the runtime TypeError.
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
)

func TestListSourceType3325(t *testing.T) {
	t.Parallel()

	rejected := []string{
		"RETURN [x IN 1 | x] AS v",
		"RETURN [x IN 1.5 | x] AS v",
		"RETURN [x IN 'abc' | x] AS v",
		"RETURN [x IN true WHERE x] AS v",
		"RETURN [x IN {a: 1} | x] AS v",
		"MATCH (n) RETURN [x IN n | x] AS v",
		"MATCH ()-[r]->() RETURN [x IN r | x] AS v",
		"MATCH p = ()-->() RETURN [x IN p | x] AS v",
		"WITH 1 AS s RETURN [x IN s | x] AS v",
		"WITH {a: 1} AS m RETURN [x IN m | x] AS v",
		"RETURN all(x IN 1 WHERE x > 0) AS v",
		"RETURN any(x IN 'abc' WHERE true) AS v",
		"RETURN none(x IN {a: 1} WHERE true) AS v",
		"MATCH (n) RETURN single(x IN n WHERE true) AS v",
		"RETURN reduce(s = 0, x IN 1 | s + x) AS v",
		"MATCH p = ()-->() RETURN reduce(s = 0, x IN p | s) AS v",
		"MATCH (n) WHERE any(x IN n WHERE true) RETURN n",
	}
	for _, q := range rejected {
		t.Run(q, func(t *testing.T) {
			parsed, err := parser.Parse(q)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			for _, e := range sema.Analyse(parsed) {
				if e.Kind == sema.KindInvalidArgumentType {
					return
				}
			}
			t.Fatalf("%s: no InvalidArgumentType error, got %v", q, sema.Analyse(parsed))
		})
	}

	accepted := []string{
		"RETURN [x IN [1, 2] | x] AS v",
		"RETURN [x IN [] | x] AS v",
		"RETURN [x IN null | x] AS v",
		"RETURN [x IN $p | x] AS v",
		"MATCH ()-[r*]->() RETURN [x IN r | x] AS v",
		"MATCH p = ()-->() RETURN [x IN nodes(p) | x] AS v",
		"WITH [1] AS l RETURN [x IN l | x] AS v",
		"UNWIND [[1]] AS l RETURN [x IN l | x] AS v",
		"MATCH (n) WITH n AS m RETURN [x IN keys(m) | x] AS v",
		"RETURN all(x IN [1] WHERE x > 0) AS v",
		"RETURN reduce(s = 0, x IN [1, 2] | s + x) AS v",
		"RETURN reduce(s = 0, x IN null | s + x) AS v",
	}
	for _, q := range accepted {
		t.Run(q, func(t *testing.T) {
			parsed, err := parser.Parse(q)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			for _, e := range sema.Analyse(parsed) {
				if e.Kind == sema.KindInvalidArgumentType {
					t.Fatalf("%s: unexpected InvalidArgumentType: %v", q, e)
				}
			}
		})
	}
}
