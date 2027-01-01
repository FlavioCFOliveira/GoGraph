package cypher

// fresh_entities_3878_test.go — a value that holds an entity holds the entity, not a
// copy of its properties (rmp #3878). The tests cross what holds it, how the statement
// changes it afterwards, and where the value is observed. The expected answers are
// those of Neo4j 5.26.

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// carrierEngine holds (:A {k: 1, u: 5})-[:T {w: 1, u: 5}]->(:B {k: 2}).
func carrierEngine(t *testing.T) *Engine {
	t.Helper()
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, `CREATE (:A {k: 1, u: 5})-[:T {w: 1, u: 5}]->(:B {k: 2})`)
	return e
}

// showValue renders v with the labels and the properties of the entities in it.
func showValue(v expr.Value) string {
	props := func(m expr.MapValue) string {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for i, k := range keys {
			keys[i] = k + ": " + showValue(m[k])
		}
		return "{" + strings.Join(keys, ", ") + "}"
	}
	switch x := v.(type) {
	case nil:
		return "nil"
	case expr.NodeValue:
		if x.Deleted {
			return "(deleted)"
		}
		labels := slices.Clone(x.Labels)
		slices.Sort(labels)
		return "(" + strings.Join(append([]string{""}, labels...), ":") + " " + props(x.Properties) + ")"
	case expr.RelationshipValue:
		if x.Deleted {
			return "[:" + x.Type + " deleted]"
		}
		return "[:" + x.Type + " " + props(x.Properties) + "]"
	case expr.PathValue:
		parts := make([]string, 0, 2*len(x.Nodes))
		for i := range x.Nodes {
			if i > 0 {
				parts = append(parts, showValue(x.Relationships[i-1]))
			}
			parts = append(parts, showValue(x.Nodes[i]))
		}
		return "<" + strings.Join(parts, "") + ">"
	case expr.ListValue:
		parts := make([]string, len(x))
		for i := range x {
			parts[i] = showValue(x[i])
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case expr.MapValue:
		return props(x)
	}
	return v.String()
}

// shownRows runs a writing statement and returns its rows, rendered by [showValue].
func shownRows(t *testing.T, e *Engine, query string) (string, error) {
	t.Helper()
	res, err := e.RunInTx(t.Context(), query, nil)
	if err != nil {
		return "", err
	}
	return showRows(res)
}

// undone is [shownRows] in a transaction that is rolled back: the graph of e is
// unchanged after it.
func undone(t *testing.T, e *Engine, query string) (rows string, err error) {
	t.Helper()
	tx, err := e.BeginTx(t.Context())
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, tx.Rollback()) }()
	res, err := tx.Exec(query, nil)
	if err != nil {
		return "", err
	}
	return showRows(res)
}

func showRows(res *Result) (string, error) {
	var rows []string
	for res.Next() {
		cells := make([]string, len(res.Columns()))
		for i := range cells {
			cells[i] = showValue(res.ValueAt(i))
		}
		rows = append(rows, strings.Join(cells, " | "))
	}
	return strings.Join(rows, "\n"), errors.Join(res.Err(), res.Close())
}

// carrier is a value v that holds an entity, and the expression that takes the entity
// out of it.
type carrier struct{ name, build, take string }

var nodeCarriers = []carrier{
	{"list", `[a]`, `v[0]`},
	{"map", `{m: a}`, `v.m`},
	{"nested", `[{m: [1, a]}]`, `v[0].m[1]`},
	{"collect", `collect(a)`, `head(v)`},
	{"collect of lists", `collect([a])`, `v[0][0]`},
	{"list comprehension", `[x IN [a, b] | x]`, `v[0]`},
	{"pattern comprehension", `[(x:A)-->(b) | x]`, `v[0]`},
	{"COLLECT", `COLLECT { MATCH (x:A) RETURN x }`, `v[0]`},
	{"path", `p`, `nodes(v)[0]`},
	{"list of paths", `[p]`, `nodes(v[0])[0]`},
	{"nodes of a path", `nodes(p)`, `v[0]`},
	{"alias", `head([a])`, `v`},
	{"startNode", `[startNode(r)]`, `v[0]`},
}

var relCarriers = []carrier{
	{"list", `[r]`, `v[0]`},
	{"map", `{m: r}`, `v.m`},
	{"nested", `{m: [r]}`, `v.m[0]`},
	{"collect", `collect(r)`, `v[0]`},
	{"pattern comprehension", `[(:A)-[x]->(b) | x]`, `v[0]`},
	{"path", `p`, `relationships(v)[0]`},
	{"list of paths", `[p]`, `relationships(v[0])[0]`},
	{"variable-length list", `q`, `v[0]`},
	{"alias", `head([r])`, `v`},
}

// change is a write and the entity after it.
type change struct {
	name, write string
	k           string // the property k of a node, w of a relationship
	u           string
	labels      string
}

var nodeChanges = []change{
	{"SET of a property", `SET a.k = 9`, "9", "5", ":A"},
	{"SET through the value", `SET (TAKE).k = 9`, "9", "5", ":A"},
	{"SET twice", `SET a.k = 8 SET a.k = a.k + 1`, "9", "5", ":A"},
	{"SET of a map", `SET a = {k: 9}`, "9", "null", ":A"},
	{"SET adds a map", `SET a += {k: 9}`, "9", "5", ":A"},
	{"SET of a label", `SET a:L`, "1", "5", ":A:L"},
	{"REMOVE of a property", `REMOVE a.k`, "null", "5", ":A"},
	{"REMOVE of a label", `REMOVE a:A`, "1", "5", ""},
	{"MERGE that matches", `MERGE (z:A {u: 5}) ON MATCH SET z.k = 9`, "9", "5", ":A"},
	{"FOREACH", `FOREACH (i IN [9] | SET a.k = i)`, "9", "5", ":A"},
	{"CALL", `CALL { WITH a SET a.k = 9 }`, "9", "5", ":A"},
	{"SET through another match", `WITH a, b, v MATCH (z)-->(b) SET z.k = 9`, "9", "5", ":A"},
}

var relChanges = []change{
	{"SET of a property", `SET r.w = 9`, "9", "5", ""},
	{"SET through the value", `SET (TAKE).w = 9`, "9", "5", ""},
	{"SET of a map", `SET r = {w: 9}`, "9", "null", ""},
	{"SET adds a map", `SET r += {w: 9}`, "9", "5", ""},
	{"REMOVE of a property", `REMOVE r.w`, "null", "5", ""},
	{"MERGE that matches", `MERGE (a)-[z:T]->(b) ON MATCH SET z.w = 9`, "9", "5", ""},
	{"FOREACH", `FOREACH (i IN [9] | SET r.w = i)`, "9", "5", ""},
	{"CALL", `CALL { WITH r SET r.w = 9 }`, "9", "5", ""},
}

// found is the answer of a comprehension that looks the changed node up by its k and u.
func found(ch *change) string {
	if ch.k == "null" || ch.u == "null" { // a map with a null matches nothing
		return "[]"
	}
	return "[" + ch.k + "]"
}

// carriedStatement builds the value, changes the entity and observes. TAKE is the entity.
func carriedStatement(c carrier, write, observe string) string {
	match := `MATCH p = (a:A)-[r:T]->(b:B) `
	if c.build == "q" {
		match += `MATCH (a)-[q:T*1..1]->(b) `
	}
	return strings.ReplaceAll(match+`WITH a, r, b, `+c.build+` AS v `+write+` `+observe, "TAKE", c.take)
}

// TestCarriedEntity_Observations is the table for nodes and relationships.
func TestCarriedEntity_Observations(t *testing.T) {
	testfw.Begin(t).Parallel()
	type observation struct{ name, text, want string }
	run := func(t *testing.T, carriers []carrier, changes []change, observations func(ch *change) []observation) {
		t.Helper()
		for _, c := range carriers {
			t.Run(c.name, func(t *testing.T) {
				e := carrierEngine(t)
				for i := range changes {
					ch := &changes[i]
					for _, o := range observations(ch) {
						q := carriedStatement(c, ch.write, o.text)
						got, err := undone(t, e, q)
						if err != nil || got != o.want {
							t.Errorf("%s, %s: %s\n got %s, %v\nwant %s", ch.name, o.name, q, got, err, o.want)
						}
					}
				}
			})
		}
	}
	entityProps := func(key string, ch *change) string {
		var parts []string
		if ch.k != "null" {
			parts = append(parts, key+": "+ch.k)
		}
		if ch.u != "null" {
			parts = append(parts, "u: "+ch.u)
		}
		slices.Sort(parts)
		return "{" + strings.Join(parts, ", ") + "}"
	}
	t.Run("node", func(t *testing.T) {
		run(t, nodeCarriers, nodeChanges, func(ch *change) []observation {
			props := entityProps("k", ch)
			node := "(" + ch.labels + " " + props + ")"
			var labels []string
			for l := range strings.SplitSeq(strings.TrimPrefix(ch.labels, ":"), ":") {
				if l != "" {
					labels = append(labels, `"`+l+`"`)
				}
			}
			return []observation{
				{"returned", `RETURN TAKE AS x`, node},
				{"property", `RETURN TAKE.k AS x, TAKE['k'] AS y`, ch.k + " | " + ch.k},
				{"functions", `RETURN properties(TAKE) AS x, size(keys(TAKE)) AS y`, props + " | " + fmt.Sprint(strings.Count(props, ":"))},
				{"labels", `RETURN COLLECT { UNWIND labels(TAKE) AS l RETURN l ORDER BY l } AS x, TAKE:A AS y`, "[" + strings.Join(labels, ", ") + "] | " + fmt.Sprint(strings.Contains(ch.labels, ":A"))},
				{"bound in a list", `RETURN [x IN [TAKE] | x.k][0] AS x, [x IN [TAKE] | x {.k}][0] AS y`, ch.k + " | {k: " + ch.k + "}"},
				{"carried on", `WITH v AS v, 1 AS one WITH [v] AS o RETURN [v IN o | TAKE.k] AS x, [v IN o | TAKE] AS y`, "[" + ch.k + "] | [" + node + "]"},
				{"collected and sorted", `WITH v ORDER BY TAKE.k WITH collect(v) AS o RETURN [v IN o | TAKE] AS y`, "[" + node + "]"},
				{"unwound", `WITH v UNWIND [TAKE] AS x RETURN x, x.k AS y`, node + " | " + ch.k},
				{"filtered", `WITH v WHERE coalesce(TAKE.k, 0) = coalesce(` + ch.k + `, 0) RETURN 1 AS x`, "1"},
				{"subquery", `RETURN COUNT { MATCH (m:B) WHERE coalesce(TAKE.k, 0) = coalesce(` + ch.k + `, 0) } AS x, COLLECT { RETURN TAKE.k } AS y`, "1 | [" + ch.k + "]"},
				{"pattern map", `RETURN [(x {k: coalesce(TAKE.k, 1), u: ` + ch.u + `})-->(m:B) | x.k] AS x, EXISTS { ({k: coalesce(TAKE.k, 0)})-->(:B) } AS y`, found(ch) + " | " + fmt.Sprint(ch.k != "null")},
				{"pattern", `RETURN [()-->(m:B) WHERE coalesce(TAKE.k, 0) = coalesce(` + ch.k + `, 0) | TAKE.k] AS x`, "[" + ch.k + "]"},
				{"pattern evaluated", `WITH v UNWIND [[()-->(m:B) WHERE coalesce(TAKE.k, 0) = coalesce(` + ch.k + `, 0) | TAKE.k]] AS x RETURN x`, "[" + ch.k + "]"},
				{"written", `CREATE (o:O {k: TAKE.k}) RETURN o.k AS x`, ch.k},
				{"copied", `CREATE (o:O) SET o = TAKE RETURN properties(o) AS x`, props},
				{"identity", `RETURN TAKE = a AS x, TAKE IN [a] AS y, size(collect(DISTINCT TAKE)) AS z`, "true | true | 1"},
			}
		})
	})
	t.Run("relationship", func(t *testing.T) {
		run(t, relCarriers, relChanges, func(ch *change) []observation {
			props := entityProps("w", ch)
			rel := "[:T " + props + "]"
			return []observation{
				{"returned", `RETURN TAKE AS x`, rel},
				{"property", `RETURN TAKE.w AS x, TAKE['w'] AS y`, ch.k + " | " + ch.k},
				{"functions", `RETURN properties(TAKE) AS x, size(keys(TAKE)) AS y, type(TAKE) AS z`, props + " | " + fmt.Sprint(strings.Count(props, ":")) + ` | "T"`},
				{"bound in a list", `RETURN [x IN [TAKE] | x.w][0] AS x, [x IN [TAKE] | x {.w}][0] AS y`, ch.k + " | {w: " + ch.k + "}"},
				{"carried on", `WITH v AS v, 1 AS one WITH [v] AS o RETURN [v IN o | TAKE.w] AS x, [v IN o | TAKE] AS y`, "[" + ch.k + "] | [" + rel + "]"},
				{"unwound", `WITH v UNWIND [TAKE] AS x RETURN x, x.w AS y`, rel + " | " + ch.k},
				{"subquery", `RETURN COLLECT { RETURN TAKE.w } AS y`, "[" + ch.k + "]"},
				{"written", `CREATE (o:O {k: TAKE.w}) RETURN o.k AS x`, ch.k},
				{"copied", `CREATE (o:O) SET o = TAKE RETURN properties(o) AS x`, props},
			}
		})
	})
}

// showingRegistry gives the names of its set, whatever the built-in functions of those
// names are, a function that shows its arguments with all they hold.
type showingRegistry map[string]bool

func (r showingRegistry) Resolve(name string) (expr.BuiltinFn, bool) {
	if !r[name] {
		return funcs.DefaultRegistry.Resolve(name)
	}
	return func(args []expr.Value) (expr.Value, error) {
		return expr.StringValue(showValue(expr.ListValue(args))), nil
	}, true
}

// TestCarriedEntity_HostFunctions passes the entity, and the value that holds it, to
// functions of the host: one of a new name, one in a namespace, and two that replace a
// built-in, which reads nothing of its argument (size) or does (labels).
func TestCarriedEntity_HostFunctions(t *testing.T) {
	testfw.Begin(t).Parallel()
	g := lpgtest.StringFloat64(t)
	runWrite(t, NewEngine(g), `CREATE (:A {k: 1, u: 5})-[:T {w: 1, u: 5}]->(:B {k: 2})`)
	names := []string{"show", "host.show", "size", "labels"}
	reg := showingRegistry{}
	for _, name := range names {
		reg[name] = true
	}
	e := NewEngineWithOptions(g, EngineOptions{Registry: reg})
	const node, rel = `(:A {k: 9, u: 5})`, `[:T {u: 5, w: 9}]`
	for _, c := range []struct {
		carriers    []carrier
		write, want string
	}{{nodeCarriers, `SET a.k = 9`, node}, {relCarriers, `SET r.w = 9`, rel}} {
		for _, held := range c.carriers {
			for _, name := range names {
				for _, observe := range []string{
					`RETURN ` + name + `(TAKE) AS x`,
					`RETURN [y IN [v] | ` + name + `(TAKE)][0] AS x`,
					`WITH v WHERE ` + name + `(TAKE) CONTAINS '9' RETURN ` + name + `(TAKE) AS x`,
				} {
					q := carriedStatement(held, c.write, observe)
					if got, err := undone(t, e, q); err != nil || got != `"[`+c.want+`]"` {
						t.Errorf("%s: %s\n got %s, %v\nwant [%s]", held.name, q, got, err, c.want)
					}
				}
				q := carriedStatement(held, c.write, `RETURN `+name+`(v, 1) AS x`)
				if got, err := undone(t, e, q); err != nil || !strings.Contains(got, c.want) {
					t.Errorf("%s: %s\n got %s, %v\nwant it to hold %s", held.name, q, got, err, c.want)
				}
			}
		}
	}
}

// TestCarriedEntity_Deleted deletes the entity a value holds: the value holds a deleted
// entity, which can be returned and compared, and whose content is an error.
func TestCarriedEntity_Deleted(t *testing.T) {
	testfw.Begin(t).Parallel()
	const denied = "DeletedEntityAccess"
	e := carrierEngine(t)
	check := func(c carrier, write, observe, want string) {
		t.Helper()
		q := carriedStatement(c, write, observe)
		got, err := undone(t, e, q)
		if want == denied {
			if err == nil || !strings.Contains(err.Error(), denied) {
				t.Errorf("%s: %s: %s\n got %s, %v\nwant %s", c.name, write, q, got, err, want)
			}
			return
		}
		if err != nil || got != want {
			t.Errorf("%s: %s: %s\n got %s, %v\nwant %s", c.name, write, q, got, err, want)
		}
	}
	for _, c := range nodeCarriers {
		check(c, `DETACH DELETE a`, `RETURN TAKE AS x`, "(deleted)")
		check(c, `DETACH DELETE a`, `RETURN TAKE.k AS x`, denied)
		check(c, `DETACH DELETE a`, `RETURN TAKE['k'] AS x`, denied)
		check(c, `DETACH DELETE a`, `RETURN labels(TAKE) AS x`, denied)
		check(c, `DETACH DELETE a`, `RETURN properties(TAKE) AS x`, denied)
		check(c, `DETACH DELETE a`, `RETURN [x IN [TAKE] | x.k] AS x`, denied)
		check(c, `DETACH DELETE a`, `RETURN TAKE = TAKE AS x, size(collect(TAKE)) AS y`, "true | 1")
	}
	for _, c := range relCarriers {
		check(c, `DELETE r`, `RETURN TAKE AS x, type(TAKE) AS y`, `[:T deleted] | "T"`)
		check(c, `DELETE r`, `RETURN TAKE.w AS x`, denied)
		check(c, `DELETE r`, `RETURN properties(TAKE) AS x`, denied)
		check(c, `DETACH DELETE a`, `RETURN TAKE AS x`, `[:T deleted]`)
	}
	path := carrier{"path", `p`, `v`}
	check(path, `DELETE r`, `RETURN v, length(v) AS n`, `<(:A {k: 1, u: 5})[:T deleted](:B {k: 2})> | 1`)
	check(path, `DETACH DELETE a`, `RETURN v, length(v) AS n`, `<(deleted)[:T deleted](:B {k: 2})> | 1`)
	check(path, `SET a.k = 9, r.w = 8, b.k = 7`, `RETURN v`, `<(:A {k: 9, u: 5})[:T {u: 5, w: 8}](:B {k: 7})>`)
}

// TestCarriedEntity_Rows changes an entity that several rows hold, and one after the
// value was read: a value that is not an entity keeps what was read.
func TestCarriedEntity_Rows(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, c := range []struct{ name, query, want string }{
		{"a scalar keeps its value", `MATCH (a:A) WITH a, a.k AS o, [a.k] AS s, [a] AS l SET a.k = 9 RETURN o, s, l[0].k AS n`, `1 | [1] | 9`},
		{"rows held back", `MATCH (a:A) UNWIND [1, 2] AS i WITH a, i, [a] AS l, head([a]) AS z SET a.k = i WITH l, z, i ORDER BY i RETURN i, l, z, z.k AS k`,
			"1 | [(:A {k: 2, u: 5})] | (:A {k: 2, u: 5}) | 2\n2 | [(:A {k: 2, u: 5})] | (:A {k: 2, u: 5}) | 2"},
		{"increments through a list", `MATCH (a:A) WITH a, [a, a] AS l FOREACH (x IN l | SET x.k = x.k + 1) RETURN l[1].k AS k, a.k AS n`, `3 | 3`},
		{"other entities are not touched", `MATCH (a:A), (b:B) WITH a, [a, b] AS l SET a.k = 9 RETURN l`, `[(:A {k: 9, u: 5}), (:B {k: 2})]`},
		{"created, held and changed", `CREATE (n:C {k: 1}) WITH n, [n] AS l SET n.k = 2, n:D RETURN l`, `[(:C:D {k: 2})]`},
		{"created, held and deleted", `CREATE (n:C {k: 1}) WITH n, [n] AS l DELETE n RETURN l`, `[(deleted)]`},
		{"between two writes", `MATCH (a:A) WITH a, [a] AS l SET a.k = 9 WITH a, l, l[0].k AS m SET a.k = 10 RETURN m, l[0].k AS n`, `9 | 10`},
		{"in a DELETE target", `MATCH (a:A)-[r]->() WITH [a] AS l, {r: r} AS m DELETE m.r SET (l[0]).k = 3 RETURN l, m`, `[(:A {k: 3, u: 5})] | {r: [:T deleted]}`},
		{"a union", `MATCH (a:A) WITH a, [a] AS l SET a.k = 9 RETURN l UNION ALL MATCH (a:A) WITH a, [a] AS l SET a.k = 8 RETURN l`, "[(:A {k: 9, u: 5})]\n[(:A {k: 8, u: 5})]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := shownRows(t, carrierEngine(t), c.query)
			if err != nil || got != c.want {
				t.Errorf("%s\n got %s, %v\nwant %s", c.query, got, err, c.want)
			}
		})
	}
}

// TestCarriedEntity_InTransactions holds an entity across the transactions of one
// statement.
func TestCarriedEntity_InTransactions(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, c := range []struct{ query, want string }{
		{`MATCH (a:A) WITH a, [a] AS l CALL { WITH a SET a.k = 9 } IN TRANSACTIONS RETURN l, l[0].k AS k`, `[(:A {k: 9, u: 5})] | 9`},
		{`MATCH (a:A) UNWIND [1, 2] AS i WITH a, i, [a] AS l CALL { WITH a, l, i WITH a, i, l[0].k AS s SET a.k = i + 1 RETURN s } IN TRANSACTIONS OF 1 ROW RETURN i, s, l[0].k AS k`,
			"1 | 1 | 3\n2 | 2 | 3"},
	} {
		if got, err := shownRows(t, carrierEngine(t), c.query); err != nil || got != c.want {
			t.Errorf("%s\n got %s, %v\nwant %s", c.query, got, err, c.want)
		}
	}
}

// TestCarriedEntity_ExplicitTransaction holds an entity in the second statement of an
// explicit transaction, after the first one changed it.
func TestCarriedEntity_ExplicitTransaction(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := carrierEngine(t)
	tx, err := e.BeginTx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, c := range []struct{ query, want string }{
		{`MATCH (a:A) SET a.k = 5 RETURN [a] AS l`, `[(:A {k: 5, u: 5})]`},
		{`MATCH (a:A) WITH a, [a] AS l SET a.k = 9 RETURN l`, `[(:A {k: 9, u: 5})]`},
		{`MATCH (a:A) RETURN [a] AS l`, `[(:A {k: 9, u: 5})]`},
	} {
		res, err := tx.Exec(c.query, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.query, err)
		}
		if !res.Next() {
			t.Fatalf("%s: no row: %v", c.query, res.Err())
		}
		if got := showValue(res.ValueAt(0)); got != c.want {
			t.Errorf("%s\n got %s\nwant %s", c.query, got, c.want)
		}
		if err := res.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
