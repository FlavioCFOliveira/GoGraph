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
		{"rmp #3920, null and lists", "UNWIND [null, {foo: 7}] AS m RETURN m.foo - 2 AS a, m.foo + [1] AS b", "{null | null; 5 | [7, 1]}", three},
		{"rmp #3920, durations", "UNWIND [duration('P2D')] AS d RETURN d * 3 AS a, d / 2 AS b, d + d AS c", "{Duration:P6D | Duration:P1D | Duration:P4D}", three},
		{"rmp #3919", "UNWIND [duration('P1D'), null, duration('P3D')] AS d RETURN sum(d) AS a, avg(d) AS b", "{Duration:P4D | Duration:P2D}", three},
		{"rmp #3919, one value", "UNWIND [3] AS d RETURN stDev(d) AS a", "{f:0}", three},
		{"rmp #3921", "UNWIND ['2020-366'] AS d RETURN date(d) AS a", "{Date:2020-12-31}", three},
		{"rmp #3935, the list of collect()", "CALL { RETURN collect(1) AS x } WITH x AS a WHERE coalesce(x, 0) = a RETURN 1 AS n", "{1}", three},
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

	for _, l := range typedValues {
		if _, err := parseScopeExpr(l); err != nil {
			t.Errorf("%s: %v", l, err)
		}
	}
	for _, c := range []struct {
		text string
		want error
	}{
		{"UNWIND [1, 'a'] AS s RETURN 1 / s AS n", errScopeFails}, // rmp #3920
		{"UNWIND [1, {foo: 2}] AS s RETURN s.foo AS n", errScopeFails},
		{"UNWIND ['a', 'b'] AS s WITH s WHERE s =~ '(' RETURN 1 AS n", errScopeFails},
		{"UNWIND ['a', 1] AS s RETURN sum(s) AS n", errScopeFails},            // rmp #3919
		{"UNWIND ['99:99'] AS s RETURN localtime(s) AS n", errScopeFails},     // rmp #3921
		{"UNWIND [2, 0] AS s RETURN s ORDER BY 1 / s LIMIT 1", errScopeFails}, // rmp #3916
		{"UNWIND [2, 0] AS s RETURN s ORDER BY 1 / s LIMIT 0", errScopeFails}, // the key of every row is read
		{"UNWIND [2, 0] AS s WITH 1 / s AS y RETURN 1 AS n", ErrUnsupported},  // nothing uses y
		{"UNWIND [2, 0] AS s WITH 1 / s AS y WITH y AS z RETURN 1 AS n", ErrUnsupported},
		{"UNWIND [2, 0] AS s WITH 1 / s AS y RETURN count(y) AS n", errScopeFails},
		{"UNWIND [2, 0] AS s WITH s, 1 / s AS y WHERE s = 2 RETURN y", ErrUnsupported}, // the row may be dropped first
		{"UNWIND [2, 0] AS s RETURN coalesce(1, 1 / s) AS n", ErrUnsupported},
		{"UNWIND ['q'] AS s MERGE (a {w: 1}) WITH 1 AS x WHERE s =~ 1 AND id(a) = 1 RETURN 1 AS n", ErrUnsupported}, // false for the id an engine chose
		{"UNWIND ['q'] AS s MERGE (a {w: 1}) WITH 1 AS x WHERE id(a) = 1 OR s =~ 1 RETURN 1 AS n", ErrUnsupported},
		{"UNWIND ['q'] AS s MATCH (a:B) WITH 1 AS x WHERE s =~ 1 AND id(a) = 2 RETURN 1 AS n", errScopeFails}, // true: the other operand decides
		{"UNWIND ['a', 1] AS s RETURN s - 1 AS n ORDER BY 3 SKIP 1", ErrUnsupported},                          // the row that fails is dropped
		{"UNWIND ['a', 1] AS s RETURN s - 1 AS n ORDER BY n IS NULL SKIP 1", errScopeFails},
		{"MATCH (a:B)-[r]-(c) DELETE a DELETE r RETURN 1 AS n", ErrUnsupported}, // held until the next clause (rmp #3934)
		{"MATCH (a:B)-[r]-(c) FOREACH (s IN [1] | DELETE a DELETE r) RETURN 1 AS n", ErrUnsupported},
		{"MATCH (a:B) DELETE a RETURN 1 AS n", errScopeFails},
		{"UNWIND [1] AS s RETURN COUNT { MATCH (s) } AS n", errScopeFails},                                         // a number as a node
		{"UNWIND [1] AS s WITH COUNT { MATCH (s) } AS y WHERE EXISTS { MATCH ({i: 9}) } RETURN y", ErrUnsupported}, // the row may be dropped first
	} {
		q, err := ParseScope(c.text)
		if err != nil {
			t.Errorf("%s: %v", c.text, err)
			continue
		}
		if _, err := q.Eval(three); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", q, err, c.want)
		}
	}
	open, err := ParseScope("MATCH (a:B) DETACH DELETE a WITH a WHERE a:A CREATE (a)-[:R]->() RETURN 1 AS n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := open.Eval(three); !errors.Is(err, ErrUnsupported) {
		t.Errorf("%s: %v, want %v", open, err, ErrUnsupported)
	}
	for n := 1; n < 30; n++ {
		for order := range rowOrders + moreOrders {
			seen := map[int]bool{}
			for i := range n {
				seen[rowAt(i, n, order)] = true
			}
			if len(seen) != n {
				t.Fatalf("order %d visits %d of %d rows", order, len(seen), n)
			}
		}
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
