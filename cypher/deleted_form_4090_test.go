package cypher

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// form4090 spells out what v holds, with every entity inside a list, a map or a path. Ids are left
// out, but an entity without one is told.
func form4090(v expr.Value) string {
	switch v := v.(type) {
	case expr.NodeValue:
		return fmt.Sprintf("node id:%v deleted:%v %q %v", v.ID != 0, v.Deleted, v.Labels, v.Properties)
	case expr.RelationshipValue:
		return fmt.Sprintf("rel id:%v ends:%v deleted:%v %q %v", v.ID != 0, v.StartID != 0 && v.EndID != 0, v.Deleted, v.Type, v.Properties)
	case expr.ListValue:
		var b strings.Builder
		for _, e := range v {
			b.WriteString("[" + form4090(e) + "]")
		}
		return b.String()
	case expr.MapValue:
		return "{" + form4090(v["k"]) + "}"
	case expr.PathValue:
		out := "path"
		for _, n := range v.Nodes {
			out += " (" + form4090(n) + ")"
		}
		for _, r := range v.Relationships {
			out += " [" + form4090(r) + "]"
		}
		return out
	}
	return fmt.Sprintf("%T %v", v, v)
}

// TestDeletedEntityHasOneForm_4090: a deleted entity that a statement returns has its identity, a
// relationship also its type and endpoints, and neither labels nor properties, however the row
// held it and in every row.
func TestDeletedEntityHasOneForm_4090(t *testing.T) {
	testfw.Begin(t)
	const (
		seed  = "CREATE (:U:V {i: 1, c: 2}), (:U:V {i: 2, c: 2}), (:A)-[:R {c: 7}]->(:B), (:A)-[:R {c: 7}]->(:B)"
		node  = `node id:true deleted:true [] {}`
		rel   = `rel id:true ends:true deleted:true "R" {}`
		nodes = "MATCH (x:U)"
		rels  = "MATCH (:A)-[x:R]->(:B)"
	)
	returns := map[string]string{"x": "%s", "[x]": "[%s]", "{k: x}": "{%s}"}
	e := NewEngine(lpgtest.StringFloat64(t))
	check := func(q, want string) {
		t.Helper()
		for _, q := range []string{"MATCH (n) DETACH DELETE n", seed} {
			rows4072(t, q)(e.RunInTx(t.Context(), q, nil))
		}
		r, err := e.RunInTx(t.Context(), q, nil)
		if err != nil {
			t.Errorf("%s: %v", q, err)
			return
		}
		defer func() { _ = r.Close() }()
		n := 0
		for ; r.Next(); n++ {
			if got := form4090(r.ValueAt(0)); got != want {
				t.Errorf("%s, row %d:\n%s, want\n%s", q, n, got, want)
			}
		}
		if n == 0 || r.Err() != nil {
			t.Errorf("%s: %d rows, %v", q, n, r.Err())
		}
	}
	for _, c := range []struct{ bind, del, form string }{
		{nodes, "DELETE x", node}, {nodes, "DETACH DELETE x", node}, {"CREATE (x:U:V {c: 3})", "DELETE x", node},
		{"MERGE (x:U:V {i: 1})", "DELETE x", node}, {rels, "DELETE x", rel}, {"MATCH (:B)<-[x]-()", "DELETE x", rel},
		{"MATCH (:A)-[x]-()", "DELETE x", rel},
	} {
		for _, hold := range holds4085 {
			for ret, form := range returns {
				check(strings.NewReplacer("@", c.bind, "#", c.del, "$", ret).Replace(hold), fmt.Sprintf(form, c.form))
			}
		}
	}
	const kept = `node id:true deleted:false ["A"] {}`
	for q, want := range map[string]string{
		"MATCH p = (x:U) DELETE x RETURN p":                                       "path (" + node + ")",
		"MATCH p = (x:U) DETACH DELETE x RETURN p":                                "path (" + node + ")",
		"MATCH p = (x:U) DELETE p RETURN p":                                       "path (" + node + ")",
		"MATCH p = (x:U) DELETE x RETURN nodes(p)[0]":                             node,
		"MATCH p = (:A)-[x:R]->() DELETE x RETURN relationships(p)[0]":            rel,
		"MATCH p = (:A)-[x:R]->() DELETE x RETURN nodes(p)[0]":                    kept,
		"MATCH (x:A)-[r]->(b) DELETE x, r RETURN x":                               node, // x is held by r until the clause ends
		"MATCH (x:A)-[r]->(b) DELETE x, r SET x.c = 5, x:Q RETURN x":              node,
		"MATCH (x:A)-[r]->(b) WITH x, r, [x] AS l DELETE x, r RETURN l[0]":        node,
		"MATCH (x:U) DELETE x SET x.c = 5 SET x += {d: 1} SET x:Q RETURN x":       node,
		"MATCH (x:U) WITH x, x AS y DELETE x SET y.c = 5 RETURN y":                node,
		"MATCH (:A)-[x]->() DELETE x SET x.c = 5 SET x += {d: 1} RETURN x":        rel,
		"MATCH (:A)-[x]->() WITH x, x AS y DELETE x SET y = {d: 1} RETURN y":      rel,
		"MATCH (x:U) DELETE x REMOVE x.c, x:U RETURN x":                           node,
		"MATCH (x:U) CALL { WITH x DETACH DELETE x } IN TRANSACTIONS RETURN x":    node,
		"MATCH (:A)-[x]->() CALL { WITH x DELETE x } IN TRANSACTIONS RETURN x":    rel,
		"MATCH (x:U) DELETE x RETURN x ORDER BY id(x) LIMIT 1":                    node,
		"MATCH (x:U) DELETE x RETURN x UNION MATCH (x:U {i: 7}) RETURN x":         node,
		"MATCH (x:A)-[*1]->() DETACH DELETE x RETURN x":                           node,
		"MATCH (x:U) DELETE x RETURN coalesce(null, x)":                           node,
		"MATCH (x:U) DELETE x RETURN max(x)":                                      node,
		"MATCH ()-[x:R]->() DELETE x RETURN head(collect(x))":                     rel,
		"MATCH (:A)-[xs:R*1]->() UNWIND xs AS x DELETE x RETURN x":                rel,
		"MATCH (:A)-[xs:R*1]->() UNWIND xs AS x DELETE x RETURN xs[0]":            rel,
		"MATCH (x:U) FOREACH (y IN [x] | DELETE y) WITH x RETURN x":               node,
		"MATCH (x:U) FOREACH (y IN [x] | DELETE y CREATE (:New {i: 9})) RETURN x": node,
	} {
		check(q, want)
	}
}
