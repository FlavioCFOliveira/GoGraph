package cypher_test

// column_name_source_text_3213_test.go — rmp #3213: an unaliased projection is
// named by its source text as written, letter case, spacing and quoting
// included. openCypher TCK Return4 [4]–[6] (`cOuNt( * )`,
// `coUnt( dIstInct p )`), Return6 [6] (`{foo: a.name='Andres', …}`) and Graph5
// [5] (`m:TYPE`). The engine used to re-render the expression, which the
// exact-header TCK runner exposed.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

func TestUnaliasedColumnIsSourceText_3213(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	mustRun3040(t, eng, "CREATE (a:P {name: 'Andres', v: 2})<-[:FATHER]-(:P {name: 'Kid', v: 1})")
	cases := []struct {
		q    string
		cols []string
	}{
		{"MATCH (n:P) RETURN cOuNt( * )", []string{"cOuNt( * )"}},
		{"MATCH (n:P) RETURN coUnt( dIstInct n )", []string{"coUnt( dIstInct n )"}},
		{"MATCH (a {name: 'Andres'})<-[:FATHER]-(child) RETURN a.name, {foo: a.name='Andres', kids: collect(child.name)}",
			[]string{"a.name", "{foo: a.name='Andres', kids: collect(child.name)}"}},
		{"MATCH (m:P {name: 'Kid'}) RETURN m:P", []string{"m:P"}},
		// Text the parser's normalisers rewrite is still named as written.
		{"RETURN 'x'", []string{"'x'"}},
		{"WITH 2 AS a RETURN a-1", []string{"a-1"}},
		{"WITH 2 AS a RETURN a  -  1", []string{"a  -  1"}},
		{"RETURN -0x1A", []string{"-0x1A"}},
		{"RETURN 1.0e-3, 0.5", []string{"1.0e-3", "0.5"}},
		{"RETURN NOT NOT true", []string{"NOT NOT true"}},
		// A variable is named by the variable, an alias by the alias.
		{"MATCH (n:P) RETURN n, n.v AS v", []string{"n", "v"}},
	}
	for _, tc := range cases {
		cols, _ := mustRun3040(t, eng, tc.q)
		if !equalCols3040(cols, tc.cols) {
			t.Errorf("%s: columns %q, want %q", tc.q, cols, tc.cols)
		}
	}
	// The values still reach their source-named columns, aggregates included.
	if got := singleValue3040(t, eng, "MATCH (n:P) RETURN cOuNt( * )", "cOuNt( * )"); !sameValue3040(got, expr.IntegerValue(2)) {
		t.Errorf("cOuNt( * ) = %v, want 2", got)
	}
	if got := singleValue3040(t, eng, "WITH 2 AS a RETURN a-1", "a-1"); !sameValue3040(got, expr.IntegerValue(1)) {
		t.Errorf("a-1 = %v, want 1", got)
	}
	// ORDER BY may name the projected aggregate in another spelling.
	_, rows := mustRun3040(t, eng, "MATCH (n:P) RETURN n.v, COUNT(*) ORDER BY count(*) DESC, n.v")
	if len(rows) != 2 || !sameValue3040(rows[0]["n.v"], expr.IntegerValue(1)) {
		t.Errorf("ORDER BY over a source-named aggregate: %v", rows)
	}
}
