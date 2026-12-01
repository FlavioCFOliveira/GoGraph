package cypher

// with_where_pattern_alias_3189_test.go — rmp #3189: a WITH … WHERE whose
// pattern predicate reads a projection alias matched nothing, because the WHERE
// was pushed below the projection and the alias-substitution pass does not
// rewrite patterns, leaving the alias unbound there.
//
// Layer: short.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func TestWithWherePatternReadsAlias_3189(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	eng := NewEngine(g)
	mustRun(t, eng, `CREATE (h:H {k: 1})-[:R]->(:T {v: 10}), (h)-[:R]->(:T {v: 20}), (:H {k: 2})`)
	cases := []struct {
		name, q string
		params  map[string]expr.Value
	}{
		{"reproduction", `MATCH (h:H) WITH h, h.k AS k WHERE (h)-[:R]->(:T {v: 10 * k}) RETURN k AS out`, nil},
		{"parameter", `MATCH (h:H) WITH h, h.k * $m AS k WHERE (h)-[:R]->(:T {v: k}) RETURN k / $m AS out`,
			map[string]expr.Value{"m": expr.IntegerValue(10)}},
		{"outer-node-property", `MATCH (h:H) WITH h AS x WHERE (x)-[:R]->(:T {v: 10 * x.k}) RETURN x.k AS out`, nil},
		{"exists-subquery", `MATCH (h:H) WITH h, h.k AS k WHERE EXISTS { (h)-[:R]->(t:T) WHERE t.v = 10 * k } RETURN k AS out`, nil},
	}
	for _, c := range cases {
		r, err := eng.Run(context.Background(), c.q, c.params)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var got []expr.Value
		for r.Next() {
			got = append(got, r.ValueAt(0))
		}
		if err := r.Err(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		_ = r.Close()
		if len(got) != 1 || got[0] != expr.IntegerValue(1) {
			t.Errorf("%s: got %v, want exactly one row [1]", c.name, got)
		}
	}
}
