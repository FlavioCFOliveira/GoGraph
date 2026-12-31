package cypherdiff_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
)

// Workload of the scope duel: statements per layer, and joins over the wide graph.
const (
	scopeShort = 100
	scopeSoak  = 20000
	scopeJoins = 20
	// shapeMin statements are drawn for each shape, beside those above.
	shapeMin = 2
	// crossedShort is the sample of the crossed statements in the short layer.
	crossedShort = 150
	wideArms     = 80
	crossedMin   = 9000
	// shrinkLimit bounds the statements run to reduce one failure.
	shrinkLimit = 200
	// scopeLimit bounds a statement, whose answer the evaluator has found to be small;
	// shrinkTime bounds one that is tried while a failure is reduced.
	scopeLimit = 30 * time.Second
	shrinkTime = 2 * time.Second
	noAnswer   = "no answer in "
)

// scopeShapes are the shapes a run must draw, each in shapeMin statements
// (rmp #3856). "@subquery" marks a shape inside EXISTS, COUNT or CALL.
var scopeShapes = []string{
	"typed-op", "typed-property", "typed-aggregate", "temporal", "regex", "reads-deleted", "call-unit", "call-writes", "call-writes-reused-name", "foreach-create", "foreach-merge", "merge-on-map", "merge-node-copies-relationship", "merge-relationship-map-null", "foreach-merge-and-write",
	"create-paths", "merge-undirected", "remove-label", "set-add-map", "set-from-entity", "set-label", "set-map",
	"three-updates", "union-order-by",
	"create", "delete", "match-after-create", "match-after-delete", "match-after-merge", "match-after-remove",
	"match-after-set", "merge", "merge-on", "number-as-entity", "remove", "set", "union", "union-all",
	"with-in-subquery", "writes-onto-bound-node",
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
// reduced statement (package cyphergen, scope_family.go). Remove a line when its fix
// is merged: the duel then fails on the family again.
var scopeGates = map[string]string{}

// scopeTarget is an engine over one graph.
type scopeTarget struct {
	t     *testing.T
	eng   *cypher.Engine
	graph *cyphergen.ScopeGraph
	limit time.Duration
	// compared, skipped and failed count statements.
	compared, skipped, failed int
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
	if err := eng.RefreshStatistics(ctx); err != nil { // a walk from a bound node is chosen by them
		t.Fatal(err)
	}
	return &scopeTarget{t: t, eng: eng, graph: g, limit: scopeLimit}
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
func (s *scopeTarget) RunScope(q *cyphergen.ScopeQuery) (cols []string, rows [][]any, state *cyphergen.ScopeGraph, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), s.limit)
	defer cancel()
	defer func() {
		if ctx.Err() != nil {
			err = fmt.Errorf(noAnswer+"%s: %w", s.limit, errors.Join(err, ctx.Err()))
			// What the statement created and rolled back slows down every later scan.
			fresh := newScopeTarget(s.t, s.graph)
			fresh.limit, fresh.compared, fresh.skipped, fresh.failed = s.limit, s.compared, s.skipped, s.failed
			*s = *fresh
		}
	}()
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
	returned := map[any]string{} // the properties of each entity, as it was returned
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
	state, err = cyphergen.ReadScopeState("", func(text string) ([][]any, error) {
		_, found, err := drain(tx.ExecAny(text, nil))
		return found, err
	})
	if err != nil {
		return nil, nil, nil, err
	}
	stale := func(ref any, now map[string]any) error {
		if was, ok := returned[ref]; ok && was != cyphergen.Render(now) {
			return fmt.Errorf("an entity is returned with %s, and the graph holds %s", was, cyphergen.Render(now))
		}
		return nil
	}
	for _, n := range state.Nodes {
		err = errors.Join(err, stale(cyphergen.NodeRef{ID: n.ID}, n.Props))
	}
	for _, r := range state.Rels {
		err = errors.Join(err, stale(cyphergen.RelRef{ID: r.ID}, r.Props))
	}
	return cols, rows, state, err
}

// noteReturned records the properties of every entity that v holds. A RETURN
// follows every write of its statement, so it returns the entities as the graph
// holds them.
func noteReturned(out map[any]string, v expr.Value) {
	v = expr.ResolveLazyNodes(v)
	switch v := v.(type) {
	case expr.NodeValue:
		out[cyphergen.NodeRef{ID: v.ID}] = renderProps(v.Properties)
	case expr.RelationshipValue:
		out[cyphergen.RelRef{ID: v.ID}] = renderProps(v.Properties)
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

func renderProps(m expr.MapValue) string {
	out := map[string]any{}
	for k, v := range m {
		out[k] = cyphergen.FromEngine(v)
	}
	return cyphergen.Render(out)
}

// runScope compares n statements over every graph and reports each distinct
// reduced failure once, on the smallest graph that shows it. A failure of an open
// family is a skipped subtest that names its task; GOGRAPH_TEST_AWAITSFIX=1 makes
// it fail.
func runScope(t *testing.T, targets []*scopeTarget, n int, gen func() *cyphergen.ScopeQuery) (shapes map[string]int) {
	t.Helper()
	shapes = map[string]int{}
	reported := map[string]bool{}
	compared, skipped, drawnAll := 0, 0, 0
	for range n {
		q := gen()
		if q == nil { // the time is over
			break
		}
		drawnAll++
		drawn := false
		for _, s := range targets {
			fail, skip := cyphergen.CompareScope(q, s.graph, s)
			if skip {
				skipped++
				s.skipped++
				continue
			}
			compared++
			s.compared++
			if !drawn {
				drawn = true
				for _, shape := range q.Shapes() {
					shapes[shape]++
				}
			}
			if fail == nil {
				continue
			}
			s.failed++
			s.limit = shrinkTime
			tries := shrinkLimit
			if strings.HasPrefix(fail.Got, noAnswer) {
				tries = 0
				t.Logf("%s\n  graph     %s\n  STATEMENT %s", fail.Got, s.graph.CreateText(), q) // also when a gate holds its shape
			}
			small := q.Shrink(tries, func(c *cyphergen.ScopeQuery) bool {
				f, _ := cyphergen.CompareScope(c, s.graph, s)
				return f != nil && f.Kind == fail.Kind
			})
			s.limit = scopeLimit
			key, gate := small.Skeleton()+"/"+fail.Kind, ""
			for _, f := range small.Families() {
				if g, ok := scopeGates[f]; ok {
					key, gate = f, g
					break
				}
			}
			if !reported[key] {
				reported[key] = true
				f := fail
				if tries > 0 {
					f, _ = cyphergen.CompareScope(small, s.graph, s)
				}
				if f == nil { // it fails now and then: show what was drawn
					small, f = q, fail
				}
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
	if compared < drawnAll/4 { // about half of the pairs of writes depend on the order of the rows
		t.Errorf("%d comparisons for %d statements: the evaluator refuses too much", compared, drawnAll)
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
	if testfw.Layer() < testfw.Soak {
		targets = targets[:3] // the crossed writes run over the multigraph
	}
	i := 0
	steered := cyphergen.GenScopeShapes(r, targets[0].graph, 5, scopeShapes, shapeMin)
	shapes := runScope(t, targets, n+len(steered), func() *cyphergen.ScopeQuery {
		i++
		if i <= len(steered) {
			return steered[i-1]
		}
		return cyphergen.GenScope(r, 1+4*(i-len(steered))/(n+1)) // the smallest statements first
	})
	// The evaluator may refuse a statement drawn for a shape: draw others.
	for range 10 {
		missing := slices.DeleteFunc(slices.Clone(scopeShapes), func(s string) bool { return shapes[s] >= shapeMin })
		if len(missing) == 0 {
			break
		}
		more := cyphergen.GenScopeShapes(r, targets[0].graph, 5, missing, shapeMin)
		next := 0
		for s, n := range runScope(t, targets, len(more), func() *cyphergen.ScopeQuery { next++; return more[next-1] }) {
			shapes[s] += n
		}
	}
	for _, s := range scopeShapes {
		t.Logf("%6d %s", shapes[s], s)
		if shapes[s] < shapeMin {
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

// crossedWrites combines each way to bind entities, each write, each way to carry
// them past it and each read.
func crossedWrites() []string {
	binds := []string{
		"", "MATCH (v)", "MATCH (v)-[r]->(u)", "MATCH (u)-[r]-(v)", "UNWIND [1, 2, 1] AS x", "MATCH (v) WITH v",
		"MATCH (v) WITH v, [v] AS l", "MATCH p = (v)-[r]->(u) WITH p, v", "OPTIONAL MATCH (v:B)-[r]->(u:B)", "MATCH (v), (u)",
	}
	writes := []string{
		"SET v.k = 7", "SET r.k = 7", "SET v.k = null", "REMOVE v.k", "REMOVE r.k", "CREATE (v)-[z:R {k: 7}]->(y:B {k: 8})",
		"CREATE (y:B {k: x})", "CREATE (v)-[:S]->(u)", "MERGE (y:B {k: x})", "MERGE (y:A {k: 1}) ON MATCH SET y.w = 1",
		"MERGE (y:B {k: 9}) ON CREATE SET y.w = 2 ON MATCH SET y.w = 3", "MERGE (v)-[z:R]->(u)", "MERGE (v)-[z:S {k: 1}]->(y:B)",
		"MERGE (v)<-[z:R]-(y) ON MATCH SET v.w = 4", "DELETE r", "DETACH DELETE u", "DETACH DELETE v",
		"SET v.k = 7 SET u.k = 8", "CREATE (y:A) SET y.k = 5", "FOREACH (e IN [1, 2] | SET v.w = e)", "DELETE r SET v.w = 1",
		"SET v = {k: 7}", "SET v += {k: 7, j: null}", "SET v = {}", "SET r = {w: 1}", "SET r += {k: null}", "SET y = v", "SET v = r", "SET u += r",
		"SET v:B", "REMOVE v:A", "SET v:A", "CREATE (y:A {k: 5}), (y)-[z:R]->(v)", "CREATE (y:A), (:B {k: 6})", "CREATE (y)-[z:R]->(o:B), (v)-[:S]->(y)",
		"MERGE (v)-[z:R]-(u)", "MERGE (v)-[z:S {k: 1}]-(y:B)", "MERGE (y:A)-[z:S]-(:B)",
	}
	reads := []string{
		"RETURN count(*) AS c", "RETURN v.k AS c", "RETURN y.k AS c, y.w AS d", "RETURN v", "RETURN l, v", "RETURN p", "RETURN z, y",
		"WITH * MATCH (n) RETURN n.k AS c, count(*) AS d", "WITH 1 AS o MATCH (n)-[e]->(m) RETURN n, e.k AS c, m",
		"WITH v MATCH (v)-[e]-(m) RETURN v.k AS c, m.k AS d", "WITH v AS w WHERE w.k = 7 RETURN w.k AS c",
		"RETURN COUNT { MATCH (n {k: 7}) } AS c", "RETURN [(v)-->(m) | m.k] AS c", "WITH u MATCH (u) RETURN u",
		"RETURN DISTINCT v.k AS c", "WITH v, count(*) AS n RETURN v.k AS c, n",
	}
	out := make([]string, 0, len(binds)*len(writes)*len(reads))
	for _, b := range binds {
		for _, w := range writes {
			for _, r := range reads {
				out = append(out, strings.TrimSpace(b+" "+w+" "+r))
			}
		}
	}
	return out
}

// crossedPairsOfWrites runs one write after another, with and without a WITH between
// them, and a third in some.
func crossedPairsOfWrites() []string {
	writes := []string{
		"SET v.k = 7", "SET u = {k: 8}", "SET v += {j: 5}", "SET v:B", "REMOVE u:B", "REMOVE v.k", "CREATE (v)-[:R {k: 7}]->(:B)", "CREATE (:A {k: 7})",
		"MERGE (v)-[:S]-(u)", "MERGE (n1:B {k: 7}) ON CREATE SET n1.w = 1 ON MATCH SET n1.w = 2", "DELETE r", "SET r.k = 7", "SET u = v",
	}
	reads := []string{
		"RETURN v.k AS c, u.k AS d", "RETURN v, u", "MATCH (n) RETURN n, n.k AS c", "MATCH (v)-[e]-(m) RETURN e.k AS c, m.k AS d",
		"SET v.w = 3 WITH v, u MATCH (n:B) RETURN n.k AS c, n.w AS d", "RETURN COUNT { MATCH (n:B) } AS c",
	}
	out := make([]string, 0, 4*len(writes)*len(writes)*len(reads))
	for _, bind := range []string{"MATCH (v)-[r]->(u)", "MATCH (v), (u)"} {
		for _, a := range writes {
			for _, b := range writes {
				for _, r := range reads {
					carry := " WITH v, u, r "
					if !strings.Contains(bind, "[r]") {
						carry = " WITH v, u "
					}
					if strings.HasPrefix(a, "DELETE") {
						carry = " WITH v, u "
					}
					sep := " WITH v, u "
					if strings.HasPrefix(r, "RETURN") {
						sep = " "
					}
					out = append(out, bind+" "+a+carry+b+sep+r, bind+" "+a+" "+b+sep+r)
				}
			}
		}
	}
	return out
}

// deletedCase is a statement that reads an entity after a DELETE. by names what bound
// the entity, and read the form that reads it.
type deletedCase struct{ by, read, text string }

// crossedDeleted binds k with each kind of operator, deletes it on an earlier row or
// clause, under its own name or another, and reads or writes it in every form.
func crossedDeleted() []deletedCase {
	type bind struct{ by, text string }
	nodes := []bind{
		{"MATCH", "MATCH (z), (k:B)"},
		{"MATCH", "MATCH (z)-[]-(k)"},
		{"MATCH", "MATCH (z)-[*1..2]->(k)"},
		{"OPTIONAL MATCH", "MATCH (z) OPTIONAL MATCH (z)-[]->(k)"},
		{"OPTIONAL MATCH", "MATCH (z) OPTIONAL MATCH (k:B)"},
		{"MERGE", "MATCH (z) MERGE (k:B)"},
		{"MERGE", "MATCH (z) MERGE (k:B {k: 9})"},
		{"MERGE", "MATCH (z) MERGE (:A)-[:S]->(k)"},
		{"CREATE", "MATCH (z) CREATE (k:B {k: 9})"},
		{"CREATE", "MATCH (z) CREATE (z)-[:R]->(k)"},
		{"CALL", "MATCH (z) CALL { MATCH (k:B) RETURN k }"},
		{"CALL", "MATCH (z) CALL { MERGE (k:B) RETURN k } WITH z, k"},
		{"UNWIND", "MATCH (z), (y:B) UNWIND [y] AS k"},
		{"UNWIND", "MATCH q = (z)-[]->() UNWIND nodes(q) AS k"},
		{"comprehension", "MATCH (z), (y:B) UNWIND [x IN [y, z] | x] AS k"},
		{"comprehension", "MATCH (z) UNWIND [(z)-[]->(m) | m] AS k"},
		{"WITH alias", "MATCH (z), (y:B) WITH z, y AS k"},
		{"WITH alias", "MATCH (z) MERGE (y:B) WITH z, y AS k"},
	}
	rels := []bind{
		{"MATCH", "MATCH (z), ()-[k]->()"},
		{"MATCH", "MATCH (z)-[k]-()"},
		{"OPTIONAL MATCH", "MATCH (z) OPTIONAL MATCH (z)-[k]->()"},
		{"MERGE", "MATCH (z) MERGE (:A)-[k:S]->(:B)"},
		{"MERGE", "MATCH (z) MERGE (z)-[k:S]-(:B)"},
		{"CREATE", "MATCH (z) CREATE (z)-[k:R {k: 9}]->()"},
		{"CALL", "MATCH (z) CALL { MATCH ()-[k:R]->() RETURN k }"},
		{"UNWIND", "MATCH (z), ()-[y:R]->() UNWIND [y] AS k"},
		{"UNWIND", "MATCH q = (z)-[]->() UNWIND relationships(q) AS k"},
		{"comprehension", "MATCH (z), ()-[y:R]->() UNWIND [x IN [y] | x] AS k"},
		{"comprehension", "MATCH (z) UNWIND [(z)-[y]->() | y] AS k"},
		{"WITH alias", "MATCH (z), ()-[y:R]->() WITH z, y AS k"},
	}
	both := []string{
		"DETACH DELETE z", "WITH z, k MATCH (d) DETACH DELETE d", "WITH k, k AS d DELETED d", "FOREACH (a IN [k] | DELETED a)",
		"WITH k CALL { WITH k DELETED k }", "DELETED k", "WITH k CALL { MATCH (d) DETACH DELETE d }",
	}
	reads := []struct{ form, text string }{
		{"k", "RETURN k"},
		{"k", "RETURN DISTINCT k"},
		{"k", "RETURN *"},
		{"k", "RETURN k, count(*) AS n"},
		{"[k]", "RETURN [k] AS l"},
		{"[k]", "RETURN [x IN [k] | x] AS l"},
		{"id(k)", "RETURN id(k) AS n"},
		{"id(k)", "RETURN id(k) = id(k) AS n"},
		{"id(k)", "RETURN [x IN [k] | id(x)] AS l"},
		{"k = k", "RETURN k = k AS n"},
		{"IS NULL", "RETURN k IS NULL AS n"},
		{"count(k)", "RETURN count(k) AS n"},
		{"WITH", "WITH k AS m RETURN m"},
		{"WITH", "WITH k AS m, count(*) AS n RETURN m, n"},
		{"UNWIND", "WITH [k] AS l UNWIND l AS m RETURN m"},
		{"CALL", "WITH k CALL { WITH k RETURN id(k) AS n } RETURN n"},
		{"CALL", "WITH k CALL { WITH k RETURN k AS n } RETURN n"},
		{"FOREACH", "FOREACH (a IN [k] | DELETED a) RETURN 1 AS n"},
		{"DELETE", "DELETED k RETURN 1 AS n"},
		{"k.k", "RETURN k.k AS n"},
		{"type(k)", "RETURN type(k) AS n"},
		{"SET property", "SET k.w = 5 RETURN 1 AS n"},
		{"SET property", "SET k.w = 5 WITH 1 AS o MATCH (n) RETURN n, n.w AS w"},
		{"SET map", "SET k = {j: 1} RETURN 1 AS n"},
		{"SET map", "SET k += {j: 1} RETURN 1 AS n"},
		{"REMOVE property", "REMOVE k.k RETURN 1 AS n"},
		{"SET property in FOREACH", "FOREACH (a IN [k] | SET a.w = 5) RETURN 1 AS n"},
		{"label", "SET k:B RETURN 1 AS n"},
		{"label", "REMOVE k:B RETURN 1 AS n"},
		{"copy", "WITH k CREATE (m:A) SET m += k RETURN 1 AS n"},
		{"copy", "WITH k CREATE (m:A) SET m = k RETURN 1 AS n"},
		{"CREATE at", "CREATE (k)-[:R]->() RETURN 1 AS n"},
	}
	var out []deletedCase
	add := func(kind, del string, binds []bind) {
		for _, b := range binds {
			for _, d := range both {
				for _, r := range reads {
					if kind == "node" && r.form == "type(k)" || kind != "node" && (r.form == "label" || r.form == "CREATE at") {
						continue
					}
					out = append(out, deletedCase{kind + " by " + b.by, r.form, b.text + " " + strings.ReplaceAll(d+" "+r.text, "DELETED", del)})
				}
			}
		}
	}
	add("node", "DETACH DELETE", nodes)
	add("relationship", "DELETE", rels)
	return out
}

// TestScopeDuel_CrossedDeleted reads what an earlier row or clause has deleted
// (rmp #3914).
func TestScopeDuel_CrossedDeleted(t *testing.T) {
	env := testfw.Begin(t)
	cases := crossedDeleted()
	graphs := []*cyphergen.ScopeGraph{cyphergen.ScopeGraphs(env.Rand())[0], cyphergen.ScopeMultigraph()}
	soak := testfw.Layer() >= testfw.Soak
	if !soak {
		env.Rand().Shuffle(len(cases), func(i, j int) { cases[i], cases[j] = cases[j], cases[i] })
		cases = cases[:150]
	}
	for _, g := range graphs {
		target := newScopeTarget(t, g)
		judged := map[string]int{}
		queries := make([]*cyphergen.ScopeQuery, 0, len(cases))
		for _, c := range cases {
			q, err := cyphergen.ParseScope(c.text)
			if err != nil {
				judged[c.by] += 0
				continue
			}
			queries = append(queries, q)
			if q.Judged(target.graph) {
				judged[c.by]++
				judged["read "+c.read]++
			}
		}
		for _, k := range slices.Sorted(maps.Keys(judged)) {
			t.Logf("%6d %s", judged[k], k)
			if soak && judged[k] == 0 {
				t.Errorf("no statement is judged: %s", k)
			}
		}
		runCrossed(t, target, queries)
	}
}

// errorCase is a statement whose expression refuses one of the values it is given.
type errorCase struct{ form, at, text string }

// crossedErrors puts each expression that can fail in each place that evaluates it
// (rmp #3916, #3919, #3920, #3921). The value that fails comes first, last or among
// others, and some lists hold no such value.
func crossedErrors() []errorCase {
	forms := []struct{ form, x, lists string }{ // the lists are parted by ;
		{"mixed arithmetic", "a - 1", "[1, 'a'];['a', 1];[true, 2];[[1], 2];[{foo: 2}, 2];[duration('P1D')];[3, null]"},
		{"mixed arithmetic", "2 * a", "[1, 'a'];[true, 2];[{foo: 2}];[date('2020-02-29'), 1];[duration('P1D'), 3]"},
		{"mixed arithmetic", "a / 2", "[4, 'a'];[[1], 4];[duration('P2D'), 4];[{foo: 2}, 1.5]"},
		{"mixed arithmetic", "a % 2", "[4, 'a'];[duration('P2D'), 4];[true]"},
		{"mixed arithmetic", "a ^ 2", "[4, 'a'];[duration('P2D'), 4];[false, 1]"},
		{"mixed arithmetic", "a + 1", "[true, 1];[{foo: 2}, 1];[duration('P1D'), 1];['a', 1.5, [2], 3]"},
		{"string + value", "'a' + a", "[1, 1.5, 'b', null];[true];[{foo: 2}, 1];[duration('P1D'), date('2020-02-29')]"},
		{"division by zero", "6 / a", "[1, 0];[0, 1];[2, 3]"},
		{"division by zero", "6 % a", "[1, 0];[0];[4]"},
		{"unary minus", "-a", "[1, 'a'];[true, 1];[1.5, null];[[1]];[{foo: 2}, 3]"},
		{"property", "a.foo", "[{foo: 2}, 1];[1.5, {foo: 2}];[{foo: 2}, true];['a', {foo: 3}];[{foo: 2}, null, {foo: 4}];[[1], 2]"},
		{"pattern", "a =~ '('", "['a', 'b'];['q', null]"},
		{"pattern", "'a' =~ a", "['a', '('];[2, 'a'];['a.*', 'b'];[true];[null, 'a']"},
		{"pattern", "a =~ 'a.*'", "['a', 1];['ab', 'q', null];[true, 'a']"},
		{"date", "date(a)", "['2020-02-29', '2019-02-29'];['2020-13-01'];['q'];['2019-366', null];['2020-366', '2020-W53-1'];['2019-W53-1'];[1, '2020-02']"},
		{"localtime", "localtime(a)", "['12:30', '99:99'];['24:00'];['23:59:60'];['12:60', '1230'];['q'];['12:30:15.123', null]"},
		{"time", "time(a)", "['12:00Z', '25:00Z'];['12:00+19:00'];['12:00+01:60'];['q'];['12:00+01:00', '12:00+18:00']"},
		{"localdatetime", "localdatetime(a)", "['2020-02-29T10:00', '2019-02-29T10:00'];['2020-01-01T24:00'];['q'];['2020-366T10:00', null]"},
		{"datetime", "datetime(a)", "['2020-01-01T12:00Z', '2020-01-01T25:00Z'];['2020-01-01T12:00+19:00'];['q'];['2020-01-01T12:00+01:00']"},
		{"duration", "duration(a)", "['P1D', 'P'];['PT', 'P2D'];['P1DT'];['q'];['1D'];['P1W', null]"},
	}
	places := []struct{ at, text string }{ // $X is the expression, $I the same over x, $C a condition that reads it
		{"RETURN", "RETURN $X AS n"},
		{"RETURN", "RETURN DISTINCT $X AS n"},
		{"RETURN", "RETURN [$X] AS n"},
		{"RETURN", "RETURN $X AS n, a AS b"},
		{"RETURN", "RETURN $X AS n, count(*) AS c"},
		{"RETURN", "RETURN $C AS n"},
		{"WITH", "WITH $X AS y RETURN y"},
		{"WITH", "WITH $X AS y WITH y AS z RETURN z"},
		{"WITH", "WITH DISTINCT $X AS y RETURN 1 AS n"},
		{"WITH", "WITH $X AS y RETURN count(y) AS n"},
		{"WITH", "WITH $X AS y, count(*) AS c RETURN c"},
		{"WITH", "WITH $X AS y MATCH (n) RETURN y, n"},
		{"WHERE", "WITH a WHERE $C RETURN count(*) AS n"},
		{"WHERE", "WITH a WHERE NOT $C RETURN 1 AS n"},
		{"WHERE", "WITH a WHERE $C OR 1 = 2 RETURN 1 AS n"},
		{"WHERE", "MATCH (n) WHERE $C RETURN count(*) AS n"},
		{"WHERE", "OPTIONAL MATCH (n:A) WHERE $C RETURN count(n) AS c"},
		{"sort key", "RETURN 1 AS n ORDER BY $C"},
		{"sort key", "RETURN 1 AS n ORDER BY $C LIMIT 1"},
		{"sort key", "RETURN 1 AS n ORDER BY $C LIMIT 0"},
		{"sort key", "RETURN 1 AS n ORDER BY 1, $C DESC"},
		{"sort key", "RETURN 1 AS n ORDER BY $C SKIP 5"},
		{"sort key", "WITH a ORDER BY $C RETURN count(*) AS n"},
		{"sort key", "WITH a ORDER BY $C WHERE 1 = 1 RETURN count(*) AS n"},
		{"sort key", "WITH $X AS y RETURN 1 AS n ORDER BY y"},
		{"sort key", "RETURN count(*) AS n, $C AS c ORDER BY c"},
		{"aggregate", "RETURN count($X) AS n"},
		{"aggregate", "RETURN collect($X) AS n"},
		{"aggregate", "RETURN count(DISTINCT $X) AS n"},
		{"aggregate", "WITH 1 AS one, a RETURN one, count($X) AS n"},
		{"UNWIND", "UNWIND [$X] AS y RETURN y"},
		{"UNWIND", "UNWIND [$X, $X] AS y RETURN count(y) AS n"},
		{"list", "RETURN [x IN [a, a] | $I] AS n"},
		{"list", "RETURN [x IN [1] WHERE $C | x] AS n"},
		{"subquery", "RETURN COUNT { MATCH (n) WHERE $C } AS n"},
		{"subquery", "CALL { WITH a RETURN $X AS y } RETURN y"},
		{"subquery", "CALL { WITH a WITH $X AS y RETURN y AS z } RETURN z"},
		{"subquery", "CALL { WITH a MATCH (m) WHERE $C RETURN count(*) AS y } RETURN y"},
		{"subquery", "CALL { WITH a RETURN count($X) AS y } RETURN y"},
		{"subquery", "CALL { WITH a RETURN 1 AS y ORDER BY $C } RETURN y"},
		{"write", "FOREACH (e IN [$X] | CREATE (:B {k: 1})) RETURN 1 AS n"},
		{"write", "FOREACH (e IN [y IN [1] WHERE $C | y] | CREATE (:B {k: e})) RETURN 1 AS n"},
		{"write", "MATCH (n:B) SET n.w = size([$X]) RETURN 1 AS n"},
		{"write", "WITH a WHERE $C CREATE (:B {k: 9}) RETURN 1 AS n"},
		{"write", "CREATE (:B {k: 9}) RETURN $X AS n"},
	}
	var out []errorCase
	add := func(form, list, at, text string) {
		out = append(out, errorCase{form, at, "UNWIND " + list + " AS a " + text})
	}
	for _, f := range forms {
		cond := "(" + f.x + ") IS NULL"
		if f.form == "pattern" {
			cond = "(" + f.x + ")"
		}
		inner := regexp.MustCompile(`\ba\b`).ReplaceAllString(f.x, "x")
		inner = strings.ReplaceAll(strings.ReplaceAll(inner, "'x'", "'a'"), "'x.*'", "'a.*'")
		for _, list := range strings.Split(f.lists, ";") {
			for _, p := range places {
				text := strings.NewReplacer("$X", f.x, "$I", inner, "$C", cond).Replace(p.text)
				add(f.form, list, p.at, text)
			}
		}
	}
	lists := []string{
		"[1, 'a']", "['a']", "[true, 2]", "[[1], 2]", "[{foo: 2}, null]", "[date('2020-02-29'), 1]", "[duration('P1D'), 1]", "[1.5, duration('P1D')]",
		"[duration('P1D'), duration('P1D')]", "[duration('P1D'), null, duration('P3D')]", "[1, 2, 3]", "[1.5, 2, null]", "[4]", "[2, 2]", "[1, null]",
	}
	for _, agg := range []string{"sum(a)", "avg(a)", "sum(DISTINCT a)", "avg(DISTINCT a)", "stDev(a)", "stDevP(a)", "percentileCont(a, 0.5)", "percentileDisc(a, 0.5)"} {
		for _, list := range lists {
			for _, text := range []string{
				"RETURN F AS n", "RETURN F AS n, count(*) AS c", "WITH F AS s RETURN s", "WITH 1 AS g, a RETURN g, F AS n", "MATCH (n) RETURN F AS s", "MATCH (n:A) RETURN n, F AS s",
				"WITH F AS s WHERE s IS NOT NULL RETURN s", "RETURN F AS n ORDER BY 1 LIMIT 1", "RETURN count(*) AS c, F AS n ORDER BY c", "CALL { WITH a RETURN F AS s } RETURN s",
				"WITH a ORDER BY a IS NULL RETURN F AS n", "WITH a, count(*) AS c RETURN c, F AS n", "WITH F AS s MATCH (n) RETURN s, n",
			} {
				add(strings.SplitN(strings.SplitN(agg, "(", 2)[0], " ", 2)[0]+"()", list, "aggregate", strings.ReplaceAll(text, "F", agg))
			}
		}
	}
	return out
}

// TestScopeDuel_CrossedErrors gives expressions, sort keys and aggregates values that
// they refuse, in every place that evaluates them.
func TestScopeDuel_CrossedErrors(t *testing.T) {
	env := testfw.Begin(t)
	target := newScopeTarget(t, cyphergen.ScopeGraphs(env.Rand())[0])
	cases := crossedErrors()
	soak := testfw.Layer() >= testfw.Soak
	if !soak {
		env.Rand().Shuffle(len(cases), func(i, j int) { cases[i], cases[j] = cases[j], cases[i] })
		cases = cases[:200]
	}
	judged := map[string]int{}
	queries := make([]*cyphergen.ScopeQuery, 0, len(cases))
	for _, c := range cases {
		judged[c.form] += 0
		judged["in "+c.at] += 0
		q, err := cyphergen.ParseScope(c.text)
		if err != nil {
			continue
		}
		queries = append(queries, q)
		if q.Judged(target.graph) {
			judged[c.form]++
			judged["in "+c.at]++
		}
	}
	for _, k := range slices.Sorted(maps.Keys(judged)) {
		t.Logf("%6d %s", judged[k], k)
		if soak && judged[k] == 0 {
			t.Errorf("no statement is judged: %s", k)
		}
	}
	runCrossed(t, target, queries)
}

// campaignPart is the number of random statements that a worker gives to an engine.
const campaignPart = 4000

// campaignEnv holds the time that TestScopeDuel_Campaign runs for.
const campaignEnv = "GOGRAPH_SCOPE_CAMPAIGN"

// TestScopeDuel_Campaign runs the crossed statements, for half of the time in
// GOGRAPH_SCOPE_CAMPAIGN at most, and then random ones until it is over, on every core,
// and prints one line of counts.
// It needs the test binary alone: see scripts/testfw-scope-campaign.sh.
func TestScopeDuel_Campaign(t *testing.T) {
	text := os.Getenv(campaignEnv)
	if text == "" {
		t.Skipf("set %s to a time, such as 30m", campaignEnv)
	}
	limit, err := time.ParseDuration(text)
	if err != nil || limit <= 0 {
		t.Fatalf("%s=%q is not a time", campaignEnv, text)
	}
	env := testfw.Begin(t)
	began := time.Now()
	crossed := map[string][]string{"writes": crossedWrites(), "pairs": crossedPairsOfWrites(), "renames": crossedRenames(), "subqueries": crossedSubqueryWith(), "scopes": crossedStatements()}
	for _, c := range crossedDeleted() {
		crossed["deleted"] = append(crossed["deleted"], c.text)
	}
	for _, c := range crossedErrors() {
		crossed["errors"] = append(crossed["errors"], c.text)
	}
	kinds := slices.Sorted(maps.Keys(crossed))
	type tally struct{ compared, skipped, failed int }
	var mu sync.Mutex
	total := map[string]tally{}
	count := func(kind string, targets []*scopeTarget) {
		mu.Lock()
		defer mu.Unlock()
		sum := total[kind]
		for _, s := range targets {
			sum.compared, sum.skipped, sum.failed = sum.compared+s.compared, sum.skipped+s.skipped, sum.failed+s.failed
			s.compared, s.skipped, s.failed = 0, 0, 0
		}
		total[kind] = sum
	}
	workers := runtime.GOMAXPROCS(0)
	t.Run("workers", func(t *testing.T) {
		for w := range workers {
			r := rand.New(rand.NewPCG(env.Rand().Uint64(), env.Rand().Uint64())) //nolint:gosec // G404: a reproducible workload
			t.Run(strconv.Itoa(w), func(t *testing.T) {
				t.Parallel()
				for _, kind := range kinds {
					t.Run(kind, func(t *testing.T) {
						i := w - workers
						pair := []*scopeTarget{newScopeTarget(t, cyphergen.ScopeGraphs(r)[0]), newScopeTarget(t, cyphergen.ScopeMultigraph())}
						runScope(t, pair, len(crossed[kind]), func() *cyphergen.ScopeQuery {
							for i += workers; i < len(crossed[kind]) && time.Since(began) < limit/2; i += workers {
								if q, err := cyphergen.ParseScope(crossed[kind][i]); err == nil {
									return q
								}
							}
							return nil
						})
						count(kind, pair)
					})
				}
				for part := 0; time.Since(began) < limit; part++ {
					// New engines from time to time: a store keeps the space of what was
					// rolled back.
					t.Run(fmt.Sprintf("random%d", part), func(t *testing.T) {
						targets := append(newScopeTargets(t, r), newScopeTarget(t, cyphergen.ScopeMultigraph()))
						runScope(t, targets, campaignPart, func() *cyphergen.ScopeQuery {
							if time.Since(began) >= limit {
								return nil
							}
							return cyphergen.GenScope(r, 1+r.IntN(5))
						})
						count("random", targets)
					})
				}
			})
		}
	})
	var all tally
	line := ""
	for _, kind := range slices.Sorted(maps.Keys(total)) {
		n := total[kind]
		all.compared, all.skipped, all.failed = all.compared+n.compared, all.skipped+n.skipped, all.failed+n.failed
		line += fmt.Sprintf(" %s=%d", kind, n.compared)
	}
	fmt.Printf("SCOPE-CAMPAIGN compared=%d failed=%d skipped=%d%s workers=%d seconds=%d\n", all.compared, all.failed, all.skipped, line, workers, int(time.Since(began).Seconds()))
}

// crossedRenames gives entities the names that others had, of the same kind or not,
// and then writes and reads. $V and $U stand for the names of two nodes.
func crossedRenames() []string {
	carries := []struct{ text, v, u string }{
		{"MATCH ()-[s]-(), (b)-[]-(c) WITH b AS s, c", "s", "c"},
		{"MATCH ()-[r]->() MATCH (b)-[s]->(c) WITH c AS r, b", "r", "b"},
		{"MATCH p = ()-[]->(b) MATCH (c) WITH b AS p, c AS b", "p", "b"},
		{"MATCH (a)-[]->(b) WITH b AS a, a AS b", "a", "b"},
		{"UNWIND [1, 2] AS x MATCH (b)-[]-(c) WITH b AS x, c", "x", "c"},
		{"MATCH (a), (b) WITH a, b", "a", "b"},
		{"MATCH ()-[r]->(b) WITH b AS r, r AS b", "b", "r"},
	}
	writes := []string{
		"SET $V.k = 7 SET $U.k = 8", "SET $V = {k: 7}", "SET $U += {j: null}", "SET $V:B REMOVE $U:B", "CREATE ($V)-[:R]->()", "CREATE q = ()-[:R]->($U)",
		"MERGE ()-[:S]->($V)", "MERGE ($V)-[:S]-($U) ON CREATE SET $V.w = 1", "MERGE (n1:B {k: 9}) ON CREATE SET n1 += {w: 1} ON MATCH SET n1 = {k: 9, w: 2}",
		"MERGE ($V)-[e:T]->($U) ON CREATE SET e += {k: 1} ON MATCH SET e:X", "FOREACH (r IN [1, 2] | CREATE ($V)-[:R {k: r}]->())",
		"FOREACH (s IN [1, 1] | MERGE (:B {k: s}))", "FOREACH (n1 IN [$V, $U] | SET n1.w = 5)", "FOREACH (n1 IN [$V] | MERGE (n1)-[:S]->(:A) SET n1.k = 7)",
		"MERGE (n1:B {k: 9}) ON CREATE SET n1 += $V", "MERGE ($V)-[e:T]->($U) ON CREATE SET e = $U", "SET $V = $U", "FOREACH (n1 IN [1, 2] | MERGE (:B) CREATE (:B))", "FOREACH ($V IN [$V] | DETACH DELETE $V)", "MERGE ($V)-[e:R]-($U) ON MATCH SET e = {k: null} ON CREATE SET e += {j: null}", "FOREACH (n1 IN [$V] | SET n1 += $U)",
		"DETACH DELETE $U", "MERGE q = ()-[:S]->($V)",
	}
	calls := []string{
		"CALL { WITH $V SET $V.k = 7 }", "CALL { WITH $V CREATE ($V)-[:R]->() }", "CALL { WITH $V, $U MERGE ($V)-[:S]->($U) }", "CALL { CREATE (:B {k: 7}) }",
		"CALL { WITH $V CREATE ($U:B {k: 7}) RETURN 1 AS o1 }", "CALL { WITH $U MATCH ($U)-[]->($V) SET $V.w = 1 RETURN count(*) AS o1 }",
		"CALL { MERGE ($V:B {k: 9}) RETURN $V.k AS o1 }", "CALL { MATCH ($U) RETURN count(*) AS o1 }", "CALL { WITH $V DETACH DELETE $V }",
		"CALL { WITH $V MERGE (n1 {k: 3}) ON CREATE SET n1.w = 1 ON MATCH SET n1 += {w: 2} RETURN n1 }",
	}
	reads := []string{
		"RETURN count(*) AS c", "RETURN $V, $U", "RETURN $V.k AS c, $U.k AS d", "WITH $V, $U MATCH ($V)-[e]-(m) RETURN m, e", "WITH 1 AS o MATCH (n) RETURN n, n.k AS c",
		"RETURN COUNT { MATCH ($V)-[]-() } AS c", "WITH $U CALL { WITH $U MATCH ($V)-[]->($U) RETURN count(*) AS c } RETURN c", "RETURN size([()-[]->($V) | 1]) AS c",
	}
	out := make([]string, 0, len(carries)*(len(writes)+len(calls))*len(reads))
	for _, c := range carries {
		name := strings.NewReplacer("$V", c.v, "$U", c.u)
		for _, w := range slices.Concat(writes, calls) {
			for _, r := range reads {
				out = append(out, c.text+" "+name.Replace(w)+" "+name.Replace(r))
			}
		}
	}
	return out
}

// crossedSubqueryWith puts a WITH inside each kind of subquery, under each binding
// of the outer names.
func crossedSubqueryWith() []string {
	out := make([]string, 0, 270)
	for _, bind := range []string{"MATCH (a)", "MATCH (a)-[r]->(b)", "MATCH (a) WITH a AS b", "OPTIONAL MATCH (a:B)-[r:R]->()", "UNWIND [1, 2] AS a", "MATCH (a) UNWIND [a] AS b"} {
		for _, body := range []string{
			"MATCH (m) WITH m AS q MATCH (a)", "MATCH (m) WITH m MATCH (m)-->(a)", "MATCH (m) WITH m.i AS n MATCH (a {i: n})",
			"MATCH (a)-->(m) WITH m MATCH (m)-->(a)", "MATCH (m) WITH DISTINCT 1 AS o MATCH (m)", "MATCH (m) WITH * MATCH (b)-->(m)",
			"MATCH ()-[e]->() WITH e MATCH ()-[r]->(), ()-[e]->()", "MATCH (m) WITH m AS q WHERE q.k = 1 MATCH (a) WHERE a.i = q.i",
			"MATCH (m) WITH m.k AS k MATCH (n {k: k}) WHERE a IS NOT NULL",
		} {
			for _, use := range []string{
				"RETURN COUNT { %s } AS c", "WITH * WHERE EXISTS { %s } RETURN count(*) AS c", "RETURN COUNT { %s } AS c, count(*) AS n",
				"MATCH (t) WHERE EXISTS { %s } RETURN count(*) AS c", "RETURN 1 AS c ORDER BY COUNT { %s }",
			} {
				out = append(out, bind+" "+fmt.Sprintf(use, body+" RETURN 1 AS z0"))
			}
		}
	}
	return out
}

// crossedUnions joins reads of one column in every pair.
func crossedUnions() []*cyphergen.ScopeQuery {
	var parts []*cyphergen.ScopeQuery
	for _, text := range []string{
		"MATCH (a) RETURN a AS c", "MATCH (a) RETURN a.k AS c", "MATCH (a:B) RETURN a AS c", "MATCH (c)-->() RETURN c", "MATCH ()-[c]->() RETURN c",
		"RETURN 1 AS c", "RETURN null AS c", "MATCH (a) RETURN DISTINCT a.j AS c", "MATCH (a) RETURN count(*) AS c", "UNWIND [1, 1, 2] AS c RETURN c",
		"MATCH c = (a)-->() RETURN c", "MATCH (a) RETURN COUNT { MATCH (a)--() } AS c", "MATCH (a) WITH a AS c RETURN c",
	} {
		if q, err := cyphergen.ParseScope(text); err == nil {
			parts = append(parts, q)
		}
	}
	out := make([]*cyphergen.ScopeQuery, 0, 3*len(parts)*len(parts))
	for _, a := range parts {
		for _, b := range parts {
			out = append(out, a.Union(b, false), a.Union(b, true), a.Union(b, false).Union(a, false))
		}
	}
	return out
}

// readCrossed reads the statements of texts that the scope profile admits: a sample
// of short of them in the short layer, and all of them, at least least, in the soak
// layer.
func readCrossed(t *testing.T, env *testfw.Env, texts []string, short, least int) []*cyphergen.ScopeQuery {
	t.Helper()
	all := testfw.Layer() >= testfw.Soak
	if !all {
		env.Rand().Shuffle(len(texts), func(i, j int) { texts[i], texts[j] = texts[j], texts[i] })
		least = short
	}
	out := make([]*cyphergen.ScopeQuery, 0, least)
	for _, text := range texts {
		if q, err := cyphergen.ParseScope(text); err == nil && (all || len(out) < short) {
			out = append(out, q)
		}
		if !all && len(out) == short {
			break
		}
	}
	if len(out) < least {
		t.Errorf("%d combinations, want %d", len(out), least)
	}
	return out
}

func runCrossed(t *testing.T, target *scopeTarget, queries []*cyphergen.ScopeQuery) {
	t.Helper()
	next := 0
	runScope(t, []*scopeTarget{target}, len(queries), func() *cyphergen.ScopeQuery {
		next++
		return queries[next-1]
	})
}

// TestScopeDuel_CrossedWrites is TestScopeDuel_Crossed for the writes followed by
// reads, WITH in a subquery and UNION.
func TestScopeDuel_CrossedWrites(t *testing.T) {
	env := testfw.Begin(t)
	graphs := cyphergen.ScopeGraphs(env.Rand())
	target := newScopeTarget(t, graphs[0])
	many := newScopeTarget(t, cyphergen.ScopeMultigraph())
	runCrossed(t, target, readCrossed(t, env, crossedWrites(), 40, 1500))
	runCrossed(t, many, readCrossed(t, env, crossedWrites(), 40, 1500))
	runCrossed(t, many, readCrossed(t, env, crossedPairsOfWrites(), 60, 2000))
	runCrossed(t, target, readCrossed(t, env, crossedRenames(), 60, 700))
	runCrossed(t, many, readCrossed(t, env, crossedRenames(), 60, 700))
	runCrossed(t, target, readCrossed(t, env, crossedSubqueryWith(), 30, 150))
	unions := crossedUnions()
	if testfw.Layer() < testfw.Soak {
		env.Rand().Shuffle(len(unions), func(i, j int) { unions[i], unions[j] = unions[j], unions[i] })
		unions = unions[:30]
	}
	runCrossed(t, target, unions)
}

// TestScopeDuel_Crossed runs the combinations that openCypher admits, or refuses for
// a variable out of scope: a sample in the short layer, all of them in the soak
// layer.
func TestScopeDuel_Crossed(t *testing.T) {
	env := testfw.Begin(t)
	target := newScopeTarget(t, cyphergen.ScopeGraphs(env.Rand())[0])
	runCrossed(t, target, readCrossed(t, env, crossedStatements(), crossedShort, crossedMin))
}

// boundEndGraph has two nodes B, which few relationships reach, and twelve nodes A with
// many between them: a plan that walks from a bound B reads less than one that scans A, so
// the planner takes it (rmp #3897). Labels, ends and types of the rest are random.
func boundEndGraph(r *rand.Rand) *cyphergen.ScopeGraph {
	g := &cyphergen.ScopeGraph{}
	for i := range 14 {
		n := cyphergen.ScopeGraphNode{Label: "A", Props: map[string]any{"i": int64(i), "k": 1 + r.Int64N(2)}}
		if i < 2 {
			n.Label, n.Props["k"] = "B", int64(i+1)
		}
		g.Nodes = append(g.Nodes, n)
	}
	for i := range 40 {
		rel := cyphergen.ScopeGraphRel{Src: 2 + r.IntN(12), Dst: 2 + r.IntN(12), Type: "R", Props: map[string]any{"i": int64(i), "k": 1 + r.Int64N(2)}}
		switch i % 10 {
		case 0, 1:
			rel.Dst = i % 2 // into a B
		case 2, 3:
			rel.Src = i % 2 // out of a B
		case 4:
			rel.Type = "S"
			rel.Dst = r.IntN(2)
		case 5:
			rel.Src, rel.Dst = r.IntN(2), r.IntN(2) // between them, loops included
		}
		g.Rels = append(g.Rels, rel)
	}
	return g
}

// crossedBoundEnds ends a pattern at a node bound before it, in each kind of clause.
func crossedBoundEnds() []string {
	binds := []string{
		"MATCH (v:B {k: 1})", "MATCH (v:B {k: 2})", "MATCH (v:B)", "MATCH (v:B {k: 1}) WITH v", "MATCH (v:B {k: 1}) WITH v, 1 AS o", "MATCH (v:B) WHERE v.k = 1",
	}
	ends := []string{"(c:A)-[r:R]->(v)", "(c:A)<-[r:R]-(v)", "(c)-[r:R]->(v)", "(c)<-[r:R]-(v)", "(c:A)-[r:R]-(v)", "(c:A)-[r]->(v)", "(c:B)-[r:R]->(v)", "()-[]->(c)-[r:R]->(v)", "(c:A {k: 1})-[r:R]->(v)", "(c)-[r:S]->(v)"}
	clauses := []string{" MATCH %s", ", %s", " MATCH p = %s", " OPTIONAL MATCH %s", " OPTIONAL MATCH p = %s", " CALL { WITH v MATCH p = %s RETURN c, r, p }", " MATCH %s WHERE c.k = v.k"}
	reads := []string{" RETURN c, r", " RETURN r.i AS x, v.i AS y", " RETURN c.k AS k, count(*) AS n", " MATCH (c)-[s]->(w) RETURN s, w", " WITH c, r RETURN r, c.i AS x", " RETURN p", " RETURN length(p) AS n, p"}
	out := make([]string, 0, len(binds)*len(ends)*len(clauses)*len(reads))
	for _, b := range binds {
		for _, c := range clauses {
			for _, e := range ends {
				for _, r := range reads {
					if !strings.HasSuffix(r, "p") || strings.Contains(c, "p = ") {
						out = append(out, b+fmt.Sprintf(c, e)+r)
					}
				}
			}
		}
	}
	return out
}

// TestScopeDuel_BoundEnds judges patterns that end at a bound node over a graph in which
// walking from that node wins, which the four graphs of the other duels are too small for.
func TestScopeDuel_BoundEnds(t *testing.T) {
	env := testfw.Begin(t)
	runCrossed(t, newScopeTarget(t, boundEndGraph(env.Rand())), readCrossed(t, env, crossedBoundEnds(), 250, 1000))
}

// scopeExamples holds a statement of each family that is or was open. The engine
// must answer those without a gate; the others keep the gate that names them.
var scopeExamples = map[string]string{
	"bound-varlen":                             "MATCH (a {i: 0}) MATCH (b {i: 1}) MATCH ()-[r {i: 0}]->() CREATE (a)-[:S]->(b), (a)-[:S]->(b), (a)-[:S]->(b), (a)-[:S]->(b), (a)-[:S]->(b), (a)-[:S]->(b), (a)-[:S]->(b), (a)-[:S]->(b) WITH [r] AS rs MATCH ()-[rs*]-() RETURN count(*) AS n",
	"merge-unnamed-path-after-relationship":    "MATCH (a)-[]->() MERGE p = ()-[:S]->() RETURN p",
	"call-rebinds-after-write":                 "UNWIND [1, 2] AS x CREATE (c) WITH c CALL { MATCH (c) RETURN 1 AS y } RETURN count(*) AS n",
	"adjacent-updates-of-retyped-name":         "MATCH ()-[s]-(), (b)-[]-(c) WITH b AS s, c SET c.w = 1 SET s.w = 2 RETURN 1 AS n",
	"merge-path-of-unnamed":                    "MATCH (c {i: 0}) MERGE q = () RETURN q",
	"unnamed-merge-then-pattern":               "MERGE () RETURN size([()-[]-() | 1]) AS k",
	"number-as-entity":                         "RETURN count(*) AS k ORDER BY COUNT { MATCH (k) }",
	"adjacent-updates":                         "MATCH (v)-[]-(u) SET v.k = 7 SET u.k = 8 RETURN v.k AS c",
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
	"call-writes-reused-name":                  "MATCH (b) MATCH () CALL { CREATE (b) } RETURN count(*) AS n",
	"merge-node-copies-relationship":           "MATCH ()-[c {i: 2}]->() MERGE (b:B {k: 9}) ON CREATE SET b += c RETURN 1 AS n",
	"merge-relationship-map-null":              "MATCH (a)-[r {i: 0}]->(b) MERGE (a)-[s:R]->(b) ON MATCH SET s = {k: null} RETURN 1 AS n",
	"foreach-merge-and-write":                  "FOREACH (b IN [1, 2] | MERGE () CREATE ()) RETURN 1 AS n",
	"foreach-deletes-shadowed":                 "MATCH ()-[]-(r) FOREACH (r IN [r] | DETACH DELETE r) RETURN 1 AS n",
	"bound-varlen-after-row-read":              "MATCH ()-[p*1..2]-(a) MATCH ({k: a.k})-[]-()-[p*]-() RETURN count(*) AS n",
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
