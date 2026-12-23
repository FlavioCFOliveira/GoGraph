package cyphergen

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestScope_TextRoundTrip requires the text of a drawn statement to read back as
// the same statement: the parser and the writer agree on what was drawn.
func TestScope_TextRoundTrip(t *testing.T) {
	env := testfw.Begin(t)
	for range testfw.AtLeast(env.Rand(), 400) {
		q := GenScope(env.Rand(), 5)
		back, err := ParseScope(q.String())
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if back.String() != q.String() {
			t.Fatalf("%s\nreads back as\n%s", q, back)
		}
	}
}

// TestScope_Evaluator checks the evaluator against answers that openCypher fixes:
// its text or a TCK scenario.
func TestScope_Evaluator(t *testing.T) {
	testfw.Begin(t)
	n := func(label string) ScopeGraphNode { return ScopeGraphNode{Label: label} }
	graph := func(nodes []ScopeGraphNode, ends ...[2]int) *ScopeGraph {
		g := &ScopeGraph{Nodes: nodes}
		for i := range g.Nodes {
			g.Nodes[i].ID = uint64(i + 1)
			g.Nodes[i].Props = map[string]any{"i": int64(i)}
		}
		for i, e := range ends {
			g.Rels = append(g.Rels, ScopeGraphRel{ID: uint64(i + 1), Src: e[0], Dst: e[1], Type: "R", Props: map[string]any{"i": int64(i)}})
		}
		return g
	}
	chain := graph([]ScopeGraphNode{n("A"), n("A"), n("A"), n("A")}, [2]int{0, 1}, [2]int{1, 2}, [2]int{2, 3})
	three := graph([]ScopeGraphNode{n("A"), n("B"), n("C")}, [2]int{0, 1}, [2]int{1, 2})
	loop := graph([]ScopeGraphNode{n("A"), n("B")}, [2]int{0, 0}, [2]int{0, 1})
	for _, c := range []struct {
		source, query, want string
		g                   *ScopeGraph
	}{
		{"Match4 [7]", "MATCH ()-[r]-() MATCH p = (n)-[*0..1]-()-[r]-()-[*0..1]-(m) RETURN count(p) AS c", "{32}", chain},
		{"Match4 [8]", "MATCH ()-[r1]->()-[r2]->() WITH [r1, r2] AS rs MATCH (first)-[rs*]->(second) RETURN first.i AS f, second.i AS s", "{0 | 2}", three},
		{"Match9 [7]", "MATCH (a)-[r1]->()-[r2]->(b) WITH [r1, r2] AS rs, a AS second, b AS first MATCH (first)-[rs*]->(second) RETURN first.i AS f", "{}", three},
		{"Match7 [10]", "OPTIONAL MATCH (a:Z) WITH a OPTIONAL MATCH (a)-->(b) RETURN b", "{null}", three},
		{"Match7 [24]", "MATCH (a:B) OPTIONAL MATCH (a)-[r]-(a) RETURN r", "{null}", loop},
		{"Match2, a self-loop once", "MATCH (a)-[r]-(b) RETURN count(*) AS c", "{3}", loop},
		{"Uniqueness", "MATCH (a)-[r]-()-[s]-() RETURN count(*) AS c", "{2}", three},
		{"WithWhere7 [1]", "MATCH (a) WITH a.i AS x WHERE a.i = 1 RETURN x", "{1}", three},
		{"ORDER BY, scope", "MATCH (a) WITH a.i AS x ORDER BY a.i DESC LIMIT 1 RETURN x", "{2}", three},
		{"WITH, WHERE after LIMIT", "MATCH (a) WITH a.i AS x ORDER BY x LIMIT 1 WHERE x = 2 RETURN x", "{}", three},
		{"Return2 [14]", "MATCH ()-[r]->() DELETE r RETURN type(r) AS t", "{\"R\"; \"R\"}", three},
		{"rmp #3913, writes to a deleted node", "MATCH (a:B) DETACH DELETE a SET a.k = 9 SET a:A REMOVE a.k SET a = {k: 1} WITH 1 AS o MATCH (n) RETURN n.i AS i", "{0; 2}", three},
		{"docs/cypher.md, DELETE", "MATCH (a:B) DETACH DELETE a RETURN id(a) AS x", "{2}", three},
		{"Quantifier, null", "WITH [1, null] AS l RETURN any(x IN l WHERE x = 1) AS a, all(x IN l WHERE x = 1) AS b, none(x IN l WHERE x = 2) AS c, single(x IN l WHERE x = 1) AS d", "{true | null | null | null}", three},
	} {
		q, err := ParseScope(c.query)
		if err != nil {
			t.Errorf("%s: %v", c.source, err)
			continue
		}
		res, err := q.Eval(c.g)
		if err != nil {
			t.Errorf("%s: %s: %v", c.source, c.query, err)
			continue
		}
		if got := renderScopeRows(res.Rows.Data); got != c.want {
			t.Errorf("%s: %s = %s, want %s", c.source, c.query, got, c.want)
		}
	}
	// A deleted variable is still in scope.
	for _, text := range []string{
		"MATCH (b) DETACH DELETE b CREATE b = () RETURN 1 AS n",
		"MATCH (b) DETACH DELETE b MERGE b = (:B) RETURN 1 AS n",
		"MATCH (b) DETACH DELETE b CREATE (b) RETURN 1 AS n",
		"MATCH (b) DETACH DELETE b RETURN COUNT { MATCH b = () } AS n",
	} {
		q, err := ParseScope(text)
		if err == nil {
			_, err = q.Eval(three)
		}
		if err == nil {
			t.Errorf("%s: the evaluator lets a deleted variable be bound again", text)
		}
	}
	for _, text := range []string{
		"MATCH (a:B) DETACH DELETE a RETURN a.i AS x", // Return2 [15]
		"MATCH (a:B), (c:C) DETACH DELETE a SET c += a RETURN 1 AS n",
		"MATCH (a:B) DETACH DELETE a CREATE (a)-[:R]->() RETURN 1 AS n",
	} {
		q, err := ParseScope(text)
		if err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		if _, err := q.Eval(three); !errors.Is(err, errScopeFails) {
			t.Errorf("%s: %v, want %v", q, err, errScopeFails)
		}
	}

	open, err := ParseScope("MATCH (a:B) DETACH DELETE a WITH a WHERE a:A CREATE (a)-[:R]->() RETURN 1 AS n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := open.Eval(three); !errors.Is(err, ErrUnsupported) {
		t.Errorf("%s: %v, want %v", open, err, ErrUnsupported)
	}
	// The two relationships that the one row matches give the node different values.
	order, err := ParseScope("MATCH (a:B) MERGE ()-[r:R]->() ON MATCH SET a += r RETURN 1 AS n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := order.Eval(three); !errors.Is(err, ErrOrderDependent) {
		t.Errorf("%s: %v, want %v", order, err, ErrOrderDependent)
	}
	q, err := ParseScope("MATCH (a) WITH a.i AS x RETURN a.i AS y, x")
	if err != nil || !q.Undefined() {
		t.Errorf("a variable that WITH does not list is still visible: %v", err)
	}
}
