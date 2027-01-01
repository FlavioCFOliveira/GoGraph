package sema_test

// slice_types_4138_test.go — a slice whose operand is known to be no List, or a bound of which
// is known to be no Integer, is refused before the statement runs (rmp #4138).

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestSliceTypes4138(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, c := range []struct {
		query string
		errs  int
	}{
		{"RETURN 'abc'[0..1]", 1},
		{"RETURN 5[0..1]", 1},
		{"RETURN 1.5[..1]", 1},
		{"RETURN true[0..]", 1},
		{"RETURN {a: 1}[0..1]", 1},
		{"MATCH (n) RETURN n[0..1]", 1},
		{"MATCH ()-[r]->() RETURN r[0..1]", 1},
		{"MATCH p = ()-->() RETURN p[0..1]", 1},
		{"WITH 'abc' AS s RETURN s[0..1]", 1},
		{"WITH {a: 1} AS m RETURN m[0..1]", 1},
		{"RETURN [1, 2]['a'..2]", 1},
		{"RETURN [1, 2][0.5..2]", 1},
		{"RETURN [1, 2][0..true]", 1},
		{"RETURN [1, 2][[0]..]", 1},
		{"RETURN [1, 2][..{a: 1}]", 1},
		{"MATCH (n) RETURN [1, 2][n..]", 1},
		{"MATCH ()-[r*]->() RETURN [1, 2][..r]", 1},
		{"WITH [1] AS l RETURN l[l..]", 1},
		{"RETURN 'abc'['a'..'b']", 3},
		{"MATCH (n) WHERE n.v = 'abc'[0..1] RETURN n", 1},

		{"RETURN [1, 2][0..1]", 0},
		{"RETURN [1, 2][-2..]", 0},
		{"RETURN [1, 2][..]", 0},
		{"RETURN [1, 2][null..1]", 0},
		{"RETURN null[0..1]", 0},
		{"RETURN $l[$a..$b]", 0},
		{"MATCH (n) RETURN n.v[n.a..n.b]", 0},
		{"MATCH p = ()-[r*]->() RETURN r[0..1], nodes(p)[0..1]", 0},
		{"WITH 1 AS i, [1, 2] AS l, null AS z RETURN l[i..], z[i..], l[z..i]", 0},
		{"RETURN split('a b', ' ')[0..toInteger('1')]", 0},
	} {
		q, err := parser.Parse(c.query)
		if err != nil {
			t.Fatalf("%s: %v", c.query, err)
		}
		errs := sema.Analyse(q)
		if len(errs) != c.errs {
			t.Errorf("%s: %d errors %v, want %d", c.query, len(errs), errs, c.errs)
		}
		for _, e := range errs {
			if e.Kind != sema.KindInvalidArgumentType {
				t.Errorf("%s: %v, want the kind InvalidArgumentType", c.query, e)
			}
		}
	}
}
