package ir

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestAnchorPaths checks the rewrite of [anchorPaths] with b and c bound: which paths
// are cut, where, and which keep the written order.
func TestAnchorPaths(t *testing.T) {
	testfw.Begin(t)
	bare := strings.NewReplacer("-[]-", "--")
	for _, c := range []struct{ name, match, want string }{
		{"last node", `(x)-[r:A]->(y)<-[:B]-(b)`, `(b)-[:B]->(y)<-[r:A]-(x)`},
		{"middle node", `(x)-[:A]->(b:L {k: 1})-[:B]->(y)`, `(b:L {k: 1})<-[:A]-(x), (b)-[:B]->(y)`},
		{"first of two bound nodes", `(x)-->(b)-->(c)`, `(b)<--(x), (b)-->(c)`},
		{"undirected", `(x)-[:A]-(b)`, `(b)-[:A]-(x)`},
		{"anonymous first node", `(:L)-[:A]->(b)`, `(b)<-[:A]-(m0:L)`},
		{"unnamed variable length", `(x)-[:A*1..3]->(b)`, `(b)<-[:A*1..3]-(x)`},
		{"bound by an earlier path", `(b)-->(x), (y)-->(x)`, `(b)-->(x), (x)<--(y)`},
		{"key that reads a variable", `(x {k: b.k})-->(b)`, `(b)<--(x {k: b.k})`},
		{"range predicate", `(x)-->(b) WHERE x.k > 1`, `(b)<--(x)`},
		{"key of another node", `(x)-->(b) WHERE b.k = 1`, `(b)<--(x)`},
		{"named path", `p = (x)-[r:A]->()<-[:B]-(b)`, `p = (b)-[:B]->()<-[r:A]-(x)`},
		{"named path of an anonymous node", `p = (:L)-->(b)`, `p = (b)<--(m0:L)`},
		{"first node twice", `(x)-->(b)-->(x)`, `(b)<--(x), (b)-->(x)`},

		{"first node bound", `(b)-->(x)-->(c)`, ""},
		{"no bound node", `(x)-->(y)`, ""},
		{"one node", `(x)`, ""},
		{"named path bound before its end", `p = (x)-->(b)-->(y)`, ""},
		{"named path of variable length", `p = (x)-[*1..2]->(b)`, ""},
		{"named path with a constant key", `p = (x {k: 1})-->(b)`, ""},
		{"named variable length", `(x)-[r*1..2]->(b)`, ""},
		{"shortest path", `p = shortestPath((x)-[*]->(b))`, ""},
		{"constant key in the map", `(x {k: 1})-->(b)`, ""},
		{"parameter key", `(x)-->(b) WHERE y.k > 1 AND x.k = $p`, ""},
		{"list of keys", `(x)-->(b) WHERE x.k IN [1, 2]`, ""},
		{"id", `(x)-->(b) WHERE 3 = id(x)`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			q, err := parser.Parse("MATCH " + c.match + " RETURN 1")
			if err != nil {
				t.Fatal(err)
			}
			m := q.(*ast.SingleQuery).ReadingClauses[0].(*ast.Match)
			written := m.Pattern.String()
			minted := 0
			got, reversed := anchorPaths(m.Pattern, wherePredicate(m.Where),
				func(v string) bool { return v == "b" || v == "c" },
				func() string { minted++; return "m" + strconv.Itoa(minted-1) })
			want := c.want
			if want == "" {
				want = written
			}
			if back := strings.HasPrefix(c.want, "p = "); back != slices.Equal(reversed, []string{"p"}) {
				t.Errorf("reversed paths %v", reversed)
			}
			// The empty brackets of a bare relationship are left out of the table.
			if text := bare.Replace(got.String()); text != bare.Replace(want) {
				t.Errorf("anchorPaths(%s) = %s, want %s", c.match, text, want)
			}
			if now := m.Pattern.String(); now != written {
				t.Errorf("the pattern was modified: %s, want %s", now, written)
			}
		})
	}
}

// TestAnchorPaths_PlansPerRow checks that no plan that runs once per row scans the
// nodes when the row binds one of its pattern, and that a MATCH of the statement keeps
// the written order, which a hash join serves.
func TestAnchorPaths_PlansPerRow(t *testing.T) {
	testfw.Begin(t)
	scans := func(p LogicalPlan) int { return strings.Count(Explain(p), "AllNodesScan") }
	for _, c := range []struct {
		name, query string
		want        int
	}{
		{"OPTIONAL MATCH", `MATCH (b:L) OPTIONAL MATCH (x)<-[:A]-(y)<-[:B]-(b) RETURN x`, 0},
		{"second path of an OPTIONAL MATCH", `MATCH (b:L) OPTIONAL MATCH (b)-->(y), (x)-->(y) RETURN x`, 0},
		{"EXISTS of a pattern", `MATCH (b:L) WHERE EXISTS { (x)-[:A]->(b) } RETURN b`, 0},
		{"EXISTS of a body", `MATCH (b:L) WHERE EXISTS { MATCH (b)-->(y) MATCH (x)-[:A]->(y) RETURN x } RETURN b`, 0},
		{"named path of an OPTIONAL MATCH", `MATCH (b:L) OPTIONAL MATCH p = (x)<-[:A]-(y)<-[:B]-(b) RETURN p`, 0},
		{"pattern comprehension", `MATCH (b:L) RETURN [(x)-[:A]->(b) | x.k] AS l`, 0},
		{"MATCH", `MATCH (b:L) MATCH (x)-[:A]->(b) RETURN x`, 1},
		{"MATCH after an EXISTS", `MATCH (b:L) WHERE EXISTS { (x)-[:A]->(b) } MATCH (x)-[:A]->(b) RETURN x`, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			q, err := parser.Parse(c.query)
			if err != nil {
				t.Fatal(err)
			}
			p, err := FromAST(q)
			if err != nil {
				t.Fatal(err)
			}
			if got := scans(p); got != c.want {
				t.Errorf("%d scans of all nodes, want %d:\n%s", got, c.want, Explain(p))
			}
		})
	}
	t.Run("body evaluated as an expression", func(t *testing.T) {
		q, err := parser.Parse(`MATCH (x)-[:A]->(b) RETURN x`)
		if err != nil {
			t.Fatal(err)
		}
		p, err := TranslateSubquery(q, []string{"b"}, 1)
		if err != nil {
			t.Fatal(err)
		}
		if scans(p) != 0 {
			t.Errorf("the body scans all nodes:\n%s", Explain(p))
		}
	})
}
