package cypher

// subquery_rel_entity_test.go — regression gate for rmp #3202: a COUNT { },
// EXISTS { } or COLLECT { } body that reads an OUTER RELATIONSHIP as an entity
// (`type(r)`, `properties(r)`, `s = r`) failed with "type() ... got Integer", or
// answered as if the relationship were absent, because the subquery seed carried
// the relationship as its edge id.
//
// The oracle is the same question asked without a subquery: an OPTIONAL MATCH
// aggregated per outer relationship. Each spelling runs on both subquery paths —
// the projection Apply (the whole item) and the expression evaluator (a nested
// occurrence) — over randomised graphs.
//
// Layer: short. Engines and graphs are local, so the suite is goleak-clean.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// relEntityRows runs q and returns its rows rendered and sorted. A list value is
// rendered with its elements sorted, because COLLECT and collect() promise no
// element order.
func relEntityRows(t *testing.T, e *Engine, q string) []string {
	t.Helper()
	res, err := e.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("Run(%q): %v", q, err)
	}
	var out []string
	for res.Next() {
		cols := make([]string, len(res.Columns()))
		for i := range cols {
			v := res.ValueAt(i)
			if l, ok := v.(expr.ListValue); ok {
				el := make([]string, len(l))
				for j := range l {
					el[j] = l[j].String()
				}
				slices.Sort(el)
				cols[i] = "[" + strings.Join(el, ",") + "]"
				continue
			}
			if v != nil {
				cols[i] = v.String()
			}
		}
		out = append(out, strings.Join(cols, "|"))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("Err(%q): %v", q, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("Close(%q): %v", q, err)
	}
	slices.Sort(out)
	return out
}

func TestSubqueryRelationshipEntity_3202(t *testing.T) {
	t.Parallel()
	const outer = "MATCH (n)-[r]->(o) "
	for seed := range uint64(4) {
		e := randomSubqueryGraph(t, seed+101)
		for _, pred := range []struct{ name, where string }{
			{"type", "type(s) = type(r)"},
			{"properties", "properties(s) = properties(r)"},
			{"equality", "s = r"},
		} {
			body := "MATCH (x)-[s]->(m) WHERE " + pred.where
			ref := outer + "OPTIONAL MATCH (x)-[s]->(m) WHERE " + pred.where + " RETURN id(r) AS k, "
			for _, tc := range []struct {
				kind, lifted, nested, want string
			}{
				{"COUNT", "COUNT { " + body + " } AS c", "COUNT { " + body + " } + 0 AS c", ref + "count(s) AS c"},
				{"EXISTS", "EXISTS { " + body + " } AS c", "(EXISTS { " + body + " } OR false) AS c", ref + "count(s) > 0 AS c"},
				{"COLLECT", "COLLECT { " + body + " RETURN id(s) AS i } AS c", "COLLECT { " + body + " RETURN id(s) AS i } + [] AS c", ref + "collect(id(s)) AS c"},
			} {
				t.Run(fmt.Sprintf("seed%d/%s/%s", seed, pred.name, tc.kind), func(t *testing.T) {
					want := relEntityRows(t, e, tc.want)
					for _, q := range []string{
						outer + "RETURN id(r) AS k, " + tc.lifted,
						outer + "RETURN id(r) AS k, " + tc.nested,
					} {
						if got := relEntityRows(t, e, q); !slices.Equal(got, want) {
							t.Fatalf("%q\n got: %v\nwant: %v", q, got, want)
						}
					}
				})
			}
		}
	}
}
