package cypherdiff_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
)

// Workload of the scope duel: statements per layer, and joins over the wide graph.
const (
	scopeShort = 900
	scopeSoak  = 60000
	scopeJoins = 60
	// shapeMin statements are drawn for each shape, beside those above.
	shapeMin = 5
	// crossedShort is the sample of the crossed statements in the short layer.
	crossedShort = 400
	wideArms     = 80
	crossedMin   = 9000
	// shrinkLimit bounds the statements run to reduce one failure.
	shrinkLimit = 400
)

// scopeShapes are the shapes a run must draw, each in at least shapeMin statements
// (rmp #3856). "@subquery" marks a shape inside EXISTS, COUNT or CALL.
var scopeShapes = []string{
	"alias-shadows", "bound-node", "bound-node@subquery", "bound-rel", "bound-rel-between-unnamed-nodes",
	"bound-rel-undirected", "bound-rel@subquery", "bound-varlen", "call-reuses-name", "call-subquery",
	"comprehensions-share-name", "count-subquery", "exists-subquery", "foreach", "foreach-shadows",
	"list-comprehension-shadows", "mixed-path", "null-test-beside-identity", "nullable-node-named",
	"nullable-rel-named", "order-by-subquery-rebinds", "pattern-comprehension", "pattern-predicate",
	"props-read-later", "props-read-variable", "props-read-variable@subquery", "quantifier", "quantifier-shadows",
	"reads-after-write", "reads-carried-after-write", "rebind-dropped", "rebind-dropped-after-optional", "star",
	"subquery-in-order-by", "subquery-reads-dropped", "undefined-after-projection", "undefined-variable",
	"varlen-path", "where-after-limit",
}

// scopeGates are the families of defects that are open, by the shape of the
// reduced statement ([cyphergen.ScopeQuery.Family]). Remove a line when its fix
// is merged: the duel then fails on the family again.
var scopeGates = map[string]string{
	"entity-returned-in-container-after-write": "rmp #3878",
	// Found by this duel; the FINDING on rmp #3856 awaits tasks.
	"carried-entity-after-write": "rmp #3856, family 21",
	"undefined-in-foreach-list":  "rmp #3856, family 22",
	"optional-where-subquery":    "rmp #3856, family 19",
}

// scopeTarget is an engine over one graph.
type scopeTarget struct {
	eng   *cypher.Engine
	graph *cyphergen.ScopeGraph
}

func newScopeTarget(t *testing.T, g *cyphergen.ScopeGraph) *scopeTarget {
	t.Helper()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	ctx := context.Background()
	if _, _, err := drain(eng.RunInTxAny(ctx, g.CreateText(), nil)); err != nil {
		t.Fatalf("%s: %v", g.CreateText(), err)
	}
	for _, q := range []string{"MATCH (n) RETURN n.i, id(n)", "MATCH ()-[r]->() RETURN r.i, id(r)"} {
		_, rows, err := drain(eng.RunAny(ctx, q, nil))
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		for _, r := range rows {
			i, id := r[0].(int64), uint64(r[1].(int64))
			if strings.Contains(q, "-[r]-") {
				g.Rels[i].ID = id
			} else {
				g.Nodes[i].ID = id
			}
		}
	}
	return &scopeTarget{eng: eng, graph: g}
}

func newScopeTargets(t *testing.T, r *rand.Rand) []*scopeTarget {
	t.Helper()
	graphs := cyphergen.ScopeGraphs(r)
	targets := make([]*scopeTarget, len(graphs))
	for i, g := range graphs {
		targets[i] = newScopeTarget(t, g)
	}
	return targets
}

// RunScope implements [cyphergen.ScopeRunner].
func (s *scopeTarget) RunScope(q *cyphergen.ScopeQuery) (cols []string, rows [][]any, written map[any]int64, err error) {
	ctx := context.Background()
	if !q.Writes() {
		cols, rows, err = drain(s.eng.RunAny(ctx, q.String(), nil))
		return cols, rows, nil, err
	}
	tx, err := s.eng.BeginTx(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() { err = errors.Join(err, tx.Rollback()) }()
	res, err := tx.ExecAny(q.String(), nil)
	if err != nil {
		return nil, nil, nil, err
	}
	returned := map[any]any{} // the property w of each entity, as it was returned
	cols = res.Columns()
	for res.Next() {
		r := make([]any, len(cols))
		for i := range cols {
			noteReturned(returned, res.ValueAt(i))
			r[i] = cyphergen.FromEngine(res.ValueAt(i))
		}
		rows = append(rows, r)
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		return nil, nil, nil, err
	}
	written = map[any]int64{}
	for _, read := range []string{"MATCH (n) WHERE n.w IS NOT NULL RETURN n, n.w", "MATCH ()-[r]->() WHERE r.w IS NOT NULL RETURN r, r.w"} {
		_, found, err := drain(tx.ExecAny(read, nil))
		if err != nil {
			return nil, nil, nil, err
		}
		for _, r := range found {
			written[r[0]], _ = r[1].(int64)
		}
	}
	for entity, w := range returned {
		var now any
		if v, ok := written[entity]; ok {
			now = v
		}
		if w != now {
			return nil, nil, nil, fmt.Errorf("%s is returned with w = %v, and the graph holds %v", cyphergen.Render(entity), w, now)
		}
	}
	return cols, rows, written, nil
}

// noteReturned records the property w of every entity that v holds. A RETURN
// follows every write of its statement, so it returns the entities as the graph
// holds them.
func noteReturned(out map[any]any, v expr.Value) {
	v = expr.ResolveLazyNodes(v)
	switch v := v.(type) {
	case expr.NodeValue:
		out[cyphergen.NodeRef{ID: v.ID}] = cyphergen.FromEngine(v.Properties["w"])
	case expr.RelationshipValue:
		out[cyphergen.RelRef{ID: v.ID}] = cyphergen.FromEngine(v.Properties["w"])
	case expr.ListValue:
		for _, e := range v {
			noteReturned(out, e)
		}
	case expr.PathValue:
		for _, n := range v.Nodes {
			noteReturned(out, n)
		}
		for _, r := range v.Relationships {
			noteReturned(out, r)
		}
	}
}

// runScope compares n statements over every graph and reports each distinct
// reduced failure once, on the smallest graph that shows it. A failure of an open
// family is a skipped subtest that names its task; GOGRAPH_TEST_AWAITSFIX=1 makes
// it fail.
func runScope(t *testing.T, targets []*scopeTarget, n int, gen func() *cyphergen.ScopeQuery) (shapes map[string]int) {
	t.Helper()
	shapes = map[string]int{}
	reported := map[string]bool{}
	compared, skipped := 0, 0
	for range n {
		q := gen()
		drawn := false
		for _, s := range targets {
			fail, skip := cyphergen.CompareScope(q, s.graph, s)
			if skip {
				skipped++
				continue
			}
			compared++
			if !drawn {
				drawn = true
				for _, shape := range q.Shapes() {
					shapes[shape]++
				}
			}
			if fail == nil {
				continue
			}
			small := q.Shrink(shrinkLimit, func(c *cyphergen.ScopeQuery) bool {
				f, _ := cyphergen.CompareScope(c, s.graph, s)
				return f != nil && f.Kind == fail.Kind
			})
			key, gate := small.Skeleton()+"/"+fail.Kind, ""
			for _, f := range small.Families() {
				if g, ok := scopeGates[f]; ok {
					key, gate = f, g
					break
				}
			}
			if !reported[key] {
				reported[key] = true
				f, _ := cyphergen.CompareScope(small, s.graph, s)
				t.Run(strings.ReplaceAll(key, " ", "_"), func(t *testing.T) {
					if gate != "" {
						testfw.AwaitsFix(t, gate)
					}
					t.Errorf("DEFECT %s\n  graph     %s\n  REPRODUCE %s\n  got       %s\n  expected  %s", key, s.graph.CreateText(), small, f.Got, f.Want)
				})
			}
			break
		}
	}
	t.Logf("%d comparisons, %d skipped, %d families of failures", compared, skipped, len(reported))
	if compared < n*9/10 {
		t.Errorf("%d comparisons for %d statements: the evaluator refuses too much", compared, n)
	}
	return shapes
}

// TestScopeDuel compares the engine with the reference evaluator on statements
// that bind, drop, shadow and reuse variables (rmp #3856).
func TestScopeDuel(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	n := scopeShort
	if testfw.Layer() >= testfw.Soak {
		n = scopeSoak
	}
	targets := newScopeTargets(t, r)
	i := 0
	steered := shapeMin * len(scopeShapes)
	shapes := runScope(t, targets, n+steered, func() *cyphergen.ScopeQuery {
		i++
		if i <= steered {
			return cyphergen.GenScopeWith(r, 3, scopeShapes[i%len(scopeShapes)])
		}
		return cyphergen.GenScope(r, 1+4*(i-steered)/(n+1)) // the smallest statements first
	})
	for _, s := range scopeShapes {
		t.Logf("%6d %s", shapes[s], s)
		if shapes[s] < shapeMin-1 { // the evaluator may refuse one
			t.Errorf("%d statements hold the shape %s, want %d", shapes[s], s, shapeMin)
		}
	}
}

// TestScopeDuel_Joins joins arms of 80 nodes on node and relationship properties.
func TestScopeDuel_Joins(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	target := newScopeTarget(t, cyphergen.ScopeJoinGraph(wideArms))
	runScope(t, []*scopeTarget{target}, scopeJoins, func() *cyphergen.ScopeQuery { return cyphergen.GenScopeJoin(r) })
}

// TestScopeDuel_Detects requires the duel to notice an engine that loses a row.
func TestScopeDuel_Detects(t *testing.T) {
	env := testfw.Begin(t)
	target := newScopeTarget(t, cyphergen.ScopeGraphs(env.Rand())[0])
	noticed := 0
	for range 50 {
		q := cyphergen.GenScope(env.Rand(), 1)
		want, err := q.Eval(target.graph)
		if err != nil || q.Writes() || q.Undefined() || len(want.Rows.Data) == 0 {
			continue
		}
		cols, rows, err := drain(target.eng.RunAny(context.Background(), q.String(), nil))
		if err != nil || len(rows) == 0 {
			continue
		}
		if want.Judge(cols, rows[1:], nil, nil) == nil {
			t.Errorf("%s: a missing row is not noticed", q)
		}
		noticed++
	}
	if noticed == 0 {
		t.Error("no statement returned a row")
	}
}

// crossedStatements combines each way to bind a node or a relationship v, each way
// to carry it past a clause, and each use of its name.
func crossedStatements() []string {
	type entity struct {
		binds []string
		uses  []string // patterns that name v
	}
	entities := []entity{
		{
			binds: []string{"MATCH (v)", "MATCH (v)-->(u)", "OPTIONAL MATCH (v:B)-[:R]->()"},
			uses:  []string{"(v)", "(v)-->()", "()-->(v)", "()--(v)", "(v)-[*0..1]->()", "({k: v.k})", "(z {k: v.k})", "(z)-->({k: v.k})"},
		},
		{
			binds: []string{"MATCH ()-[v]->()", "MATCH (u)-[v]-()", "OPTIONAL MATCH (:B)-[v:R]->()"},
			uses:  []string{"()-[v]->()", "()-[v]-()", "()<-[v]-()", "(z)-[v]-()", "()-[v]-()--()", "()-[{k: v.k}]->()", "()-[z {k: v.k}]-()"},
		},
	}
	carries := []string{
		"", "WITH v", "WITH v AS w", "WITH 1 AS w", "WITH v, count(*) AS n", "WITH v AS w, count(*) AS n", "WITH DISTINCT v",
		"WITH v AS w WITH w AS v", "WITH v AS w UNWIND [w] AS v", "WITH v ORDER BY v.i LIMIT 1", "WITH * WHERE v.k IS NOT NULL",
	}
	clauses := []string{
		"MATCH %s RETURN count(*) AS c", "OPTIONAL MATCH %s RETURN count(*) AS c", "MATCH %s RETURN v",
		"RETURN COUNT { MATCH %s } AS c", "WITH * WHERE EXISTS { MATCH %s } RETURN count(*) AS c",
		"RETURN size([%s | 1]) AS c", "UNWIND [%s | 1] AS y RETURN count(*) AS c",
		"RETURN COUNT { MATCH %s } AS c, count(*) AS n", "RETURN 1 AS c ORDER BY COUNT { MATCH %s }",
		"CALL { WITH v MATCH %s RETURN count(*) AS c } RETURN c", "CALL { MATCH %s RETURN count(*) AS c } RETURN c",
		"MATCH (t) OPTIONAL MATCH (t), (x) WHERE EXISTS { MATCH %s } RETURN count(x) AS c",
		"MATCH (t) OPTIONAL MATCH (t)-->(x) WHERE size([%s | 1]) > 1 RETURN count(x) AS c",
		"MATCH (t) WHERE COUNT { MATCH %s } > 1 RETURN count(*) AS c",
		"MATCH (t) RETURN size([(t)-->() WHERE EXISTS { MATCH %s } | 1]) AS c",
		"RETURN COUNT { MATCH (t) WHERE EXISTS { MATCH %s } } AS c",
		"CALL { WITH v MATCH (t) RETURN COUNT { MATCH %s } AS c } RETURN c",
		"UNWIND [1, 2] AS t WITH t, COUNT { MATCH %s } AS c RETURN t, c",
		"WITH *, COUNT { MATCH %s } AS c ORDER BY c LIMIT 1 WHERE c >= 1 RETURN c",
		"WITH *, size([%s | 1]) AS c RETURN c, count(*) AS n",
		"FOREACH (e IN [1] | SET v.w = e) WITH * MATCH %s RETURN count(v.w) AS c",
	}
	var out []string
	for _, e := range entities {
		for _, bind := range e.binds {
			for _, carry := range carries {
				for _, clause := range clauses {
					for _, use := range e.uses {
						out = append(out, strings.Join(strings.Fields(bind+" "+carry+" "+fmt.Sprintf(clause, use)), " "))
					}
				}
			}
		}
	}
	return out
}

// TestScopeDuel_Crossed runs the combinations that openCypher admits, or refuses for
// a variable out of scope: a sample in the short layer, all of them in the soak
// layer.
func TestScopeDuel_Crossed(t *testing.T) {
	env := testfw.Begin(t)
	target := newScopeTarget(t, cyphergen.ScopeGraphs(env.Rand())[0])
	var queries []*cyphergen.ScopeQuery
	for _, text := range crossedStatements() {
		if q, err := cyphergen.ParseScope(text); err == nil {
			queries = append(queries, q)
		}
	}
	if len(queries) < crossedMin {
		t.Errorf("%d combinations, want %d", len(queries), crossedMin)
	}
	if testfw.Layer() < testfw.Soak {
		env.Rand().Shuffle(len(queries), func(i, j int) { queries[i], queries[j] = queries[j], queries[i] })
		queries = queries[:crossedShort]
	}
	next := 0
	runScope(t, []*scopeTarget{target}, len(queries), func() *cyphergen.ScopeQuery {
		next++
		return queries[next-1]
	})
}

// scopeExamples holds a statement of each family that is or was open. The engine
// must answer those without a gate; the others keep the gate that names them.
var scopeExamples = map[string]string{
	"mixed-path":                               "MATCH p = ()-->()-[*1..1]->() RETURN length(p) AS n",
	"bound-rel-undirected":                     "MATCH ()-[r:R]->() MATCH ()-[r]-() RETURN count(*) AS n",
	"props-read-later":                         "MATCH (a {k: b.k}), (b) RETURN count(*) AS n",
	"order-by-binds":                           "MATCH (a) RETURN DISTINCT a.k AS k ORDER BY COUNT { MATCH (a) }",
	"order-by-renamed":                         "UNWIND [3, 1, 2] AS a RETURN a AS k ORDER BY a + 1",
	"renamed-node-grouping-key":                "MATCH (a) RETURN a AS x, count(*) AS y",
	"alias-replaces-grouping-key":              "UNWIND [2] AS k WITH k, count(*) AS x RETURN 1 AS k",
	"alias-named-in-sibling":                   "UNWIND [1] AS a RETURN a AS y, [2] AS a, count(*) AS k",
	"inner-binds-dropped":                      "MATCH p = () WITH p AS c RETURN COUNT { MATCH (p) } AS p",
	"bound-rel-in-subquery":                    "MATCH ()-[s]->() RETURN COUNT { MATCH ()-[s]->() } AS a",
	"unnamed-element-reads-variable":           "MATCH (b) MATCH ({k: b.k}) RETURN count(*) AS n",
	"comprehension-path":                       "UNWIND [p = ()-[]-() | length(p)] AS x RETURN x",
	"foreach-list-reads-shadowed":              "MATCH (b) FOREACH (b IN [b] | SET b.w = 5) RETURN 1 AS n",
	"optional-path-of-bound-node":              "MATCH (a) OPTIONAL MATCH (:Z), q = (a) RETURN length(q) AS n",
	"foreach-shadows-path-or-relationship":     "MATCH q = (b) FOREACH (q IN [2] | SET b.w = q) RETURN 1 AS n",
	"subquery-beside-aggregate":                "MATCH (a) RETURN COUNT { MATCH (a) } AS x, count(*) AS y",
	"grouping-key-shadows":                     "MATCH ()-[r]->() RETURN [()-[r]->() | 1] AS r, count(*) AS n",
	"alias-changes-type":                       "UNWIND [()-->() | 1] AS a MATCH (b) WITH b AS a, count(*) AS x RETURN max(a.k) AS y",
	"subquery-reads-unwound-entity":            "MATCH (c) UNWIND [c] AS a RETURN COUNT { MATCH (x) WHERE x = a } AS y",
	"comprehension-alias-reused":               "WITH size([()-->() | 1]) AS a RETURN size([()-->(:B) | 1]) AS a",
	"alias-replaces-unwound-entity":            "MATCH ()-[s]-(), ()<-[r]-() UNWIND [r] AS v RETURN s AS v",
	"comprehension-of-bound-rel":               "MATCH ()-[s]->() RETURN [()-[s]-() | 1] AS y",
	"optional-where-subquery":                  "MATCH (c), (v) OPTIONAL MATCH (v), (x) WHERE EXISTS { MATCH (:B)-->(c) } RETURN count(x) AS n",
	"comprehensions-share-name":                "MATCH (n:A {k: 1}) RETURN [(n)-->(m) | m.k] AS a, [(n)<--(m) | m.k] AS b",
	"undefined-in-foreach-list":                "MATCH (a) FOREACH (c IN [()-->() | c.k] | SET a.w = 5) RETURN 1 AS n",
	"entity-returned-in-container-after-write": "MATCH (a) WITH a, [a] AS l SET a.w = 9 RETURN l",
	"carried-entity-after-write":               "MATCH (a) WITH a FOREACH (x IN [2] | SET a.w = x) RETURN a.w AS y",
}

// TestScopeDuel_Gates requires the engine to answer the example of every family
// that has no gate, each gate to match its example, and logs the gates whose
// example the engine now answers.
func TestScopeDuel_Gates(t *testing.T) {
	env := testfw.Begin(t)
	targets := newScopeTargets(t, env.Rand())
	for family := range scopeGates {
		if scopeExamples[family] == "" {
			t.Errorf("the gate %s has no example", family)
		}
	}
	for _, family := range slices.Sorted(maps.Keys(scopeExamples)) {
		q, err := cyphergen.ParseScope(scopeExamples[family])
		if err != nil {
			t.Errorf("%s: %v", family, err)
			continue
		}
		gate, open := scopeGates[family]
		if got := q.Families(); open && !slices.Contains(got, family) {
			t.Errorf("%s has the families %q, want %q", q, got, family)
		}
		wrong := false
		for _, s := range targets {
			fail, skipped := cyphergen.CompareScope(q, s.graph, s)
			if skipped {
				t.Errorf("%s: the evaluator refuses it", q)
			}
			if fail != nil && !open {
				t.Errorf("%s: %s\n  got      %s\n  expected %s", family, q, fail.Got, fail.Want)
			}
			wrong = wrong || fail != nil
		}
		if open && !wrong {
			t.Logf("%s answers %s: remove its gate %s", family, q, gate)
		}
	}
}

// scopeStudy are statements of a study of the defects other engines had; ids are
// answered by the property i of the entity.
var scopeStudy = strings.Split(strings.TrimSpace(scopeStudyText), "\n")

const scopeStudyText = `
MATCH (a)-->(b) WITH a ORDER BY b.k MATCH (a)-->(b) RETURN id(a) AS x, id(b) AS y
MATCH (a) WITH a.k AS a MATCH (b {k: a}) RETURN a, id(b) AS y
MATCH (a)-[r]->(b) WITH a, count(r) AS r MATCH (a)-[s]->(b) WHERE s.w > r RETURN r, id(b) AS y
MATCH (n) WITH collect(n) AS ns UNWIND ns AS m RETURN id(m) AS x, m.k IS NULL AS y
MATCH p = (a)-[*1..2]->(b) WHERE any(x IN nodes(p) WHERE x.k IS NULL) RETURN length(p) AS x
MATCH (a) OPTIONAL MATCH (a)-->(b) WITH a, b.k IS NULL AS f RETURN f, count(*) AS y
MATCH p = (a)<-[*0..1]-(b)-[r]-(c)-[*1..2]->(d) RETURN [x IN relationships(p) | id(x)] AS x, id(r) AS y
MATCH p = (a)-[*0..0]-(b)-->(c) RETURN length(p) AS x, id(a) = id(b) AS y
MATCH (a) OPTIONAL MATCH p = (a)-->()-[*1..2]->(b) WITH a, p MATCH (a)-->(d) RETURN length(p) AS x, id(d) AS y
MATCH (a)-[r]->(a) MATCH (x)-[r]-(y) RETURN id(x) AS x, id(y) AS y
MATCH ()-[r]->() MATCH (x)-[r]-(y)-[*1..2]-(z) RETURN id(x) AS x, id(y) AS y, id(z) AS z
MATCH (a)-[r]->(b) WITH r, b AS a OPTIONAL MATCH (a)-[r]->(c) RETURN id(a) AS x, id(c) AS y
MATCH (a) WITH a ORDER BY id(a) SKIP 1 LIMIT 3 WHERE a.k IS NOT NULL RETURN id(a) AS x
MATCH (a) WITH DISTINCT a.k AS k ORDER BY k LIMIT 2 WHERE k > 1 MATCH (b {k: k}) RETURN k, id(b) AS y
MATCH (a)-->(b) WITH a, count(b) AS c ORDER BY c DESC, id(a) LIMIT 2 WHERE (a)<--() RETURN id(a) AS x, c
WITH [1, 2] AS xs, 3 AS x RETURN [x IN xs WHERE x > 1 | x] AS l, x
WITH [1, 2] AS x RETURN [x IN x | [x IN [x, x + 1] | x]] AS l, x
MATCH (a) RETURN [(a)-->(b) WHERE any(a IN [1] WHERE a = b.k) | b.k] AS l, a.k AS y
MATCH (a), (b {k: a.k})-[r {w: a.k}]->(c) RETURN id(a) AS x, id(r) AS y
MATCH (a) OPTIONAL MATCH (a)-[rs*1..2 {w: a.k}]->(b) RETURN id(a) AS x, size(rs) AS y
UNWIND [1, null, 1] AS v OPTIONAL MATCH (n {k: v}) RETURN v, id(n) AS y
MATCH ()-[r]->(), ()-[s]->() WHERE r.w = s.w RETURN id(r) AS x, id(s) AS y
MATCH ()-[r]->() MATCH ()-[s]->() WHERE r.w = s.w AND r.j = s.j RETURN id(r) AS x, id(s) AS y
MATCH (a) WITH id(a) AS a, a AS n RETURN a, n.k AS y
MATCH (a)-->(b) WITH a, count(*) AS b RETURN b, collect(b) AS y
UNWIND [0, 1] AS n OPTIONAL MATCH (m) WHERE id(m) = n WITH n AS m, m AS n RETURN m, n.k AS y
`

// TestScopeDuel_Study judges the statements of the study, over a graph whose
// relationship property w holds 1, 1.0, 2^53 and 2^53+1.
func TestScopeDuel_Study(t *testing.T) {
	testfw.Begin(t)
	target := newScopeTarget(t, cyphergen.ScopeStudyGraph())
	for _, text := range scopeStudy {
		t.Run(strings.ReplaceAll(text, " ", "_"), func(t *testing.T) {
			testfw.Begin(t)
			q, err := cyphergen.ParseScope(text)
			if err != nil {
				t.Fatal(err)
			}
			fail, skipped := cyphergen.CompareScope(q, target.graph, target)
			if skipped {
				t.Fatal("the evaluator refuses it")
			}
			if fail != nil {
				t.Errorf("%s\n  got      %s\n  expected %s", fail.Kind, fail.Got, fail.Want)
			}
		})
	}
}
