package cypher

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// items4082Setup has one of each thing the statements below merge, and several of :Many and
// of the relationships :P.
var items4082Setup = []string{
	"CREATE INDEX FOR (n:L1) ON (n.k1)",
	"CREATE CONSTRAINT FOR (n:L2) REQUIRE n.k3 IS UNIQUE",
	"CREATE (a:A {k0: 1})-[:Q {k1: 5}]->(b:B {k1: 2}), (b)-[:P {k0: 1}]->(:Y {k0: 1}), (b)-[:P]->(:Y {k0: 2}), " +
		"(a)-[:P {k2: 2}]->(b), (a)-[:P {k2: 3}]->(b), (:Z {k0: 7}), (:Many {k0: 1}), (:Many {k0: 2}), (:Many), (:L2 {k3: 1})",
}

// run4082 returns the rows of q and its effects, or its error without the place in the text.
func run4082(t *testing.T, e *Engine, q string, params map[string]expr.Value) (rows, failure string, effects exec.QueryCounters) {
	t.Helper()
	res, err := e.RunInTx(t.Context(), q, params)
	if err != nil {
		return "", regexp.MustCompile(` at \d+:\d+`).ReplaceAllString(err.Error(), ""), effects
	}
	var s strings.Builder
	for res.Next() {
		rec := res.Record()
		for _, c := range res.Columns() {
			fmt.Fprint(&s, rec[c], " ")
		}
		s.WriteString("\n")
	}
	err = errors.Join(res.Err(), res.Close())
	if c := res.Counters(); c != nil {
		effects = *c
	}
	if err != nil {
		return "", err.Error(), effects
	}
	return s.String(), "", effects
}

// state4082 returns the graph, without the ids, which differ from store to store.
func state4082(t *testing.T, e *Engine) string {
	t.Helper()
	const node = "COLLECT { WITH %[1]s UNWIND labels(%[1]s) AS l RETURN l ORDER BY l }, properties(%[1]s)"
	var s strings.Builder
	for _, q := range []string{
		"MATCH (n) RETURN " + fmt.Sprintf(node, "n"),
		"MATCH (a)-[r]->(b) RETURN type(r), properties(r), " + fmt.Sprintf(node, "a") + ", " + fmt.Sprintf(node, "b"),
		"UNWIND range(0, 9) AS i MATCH (n:L1 {k1: i}) RETURN i, count(n)",
	} {
		rows, failure, _ := run4082(t, e, q, nil)
		if failure != "" {
			t.Fatalf("%s: %s", q, failure)
		}
		lines := strings.SplitAfter(rows, "\n")
		slices.Sort(lines)
		s.WriteString(strings.Join(lines, ""))
	}
	return s.String()
}

// item4082 returns a random item of SET. vars are the variables that hold an entity, of which
// those that may be a relationship take no label.
func item4082(r *rand.Rand, vars []string) string {
	one := func(of ...string) string { return of[r.IntN(len(of))] }
	name := one(vars...)
	key := func() string { return fmt.Sprintf("k%d", r.IntN(5)) }
	value := one("1", "'text'", "null", "$p", "v", "[v, 2]", name+"."+key(), "coalesce("+name+"."+key()+", 0) + 1",
		"size(keys("+name+"))", "m.a.k1", "l[1].k1", "alias.k0", "i",
		"w.k0", "w = a", "w = 1", "w IN l", "coalesce(w.k2, 9)", "id(w) = id(a)", "size([x IN l WHERE x = w])", "size(nodes(path))", "nodes(path)[0].k0", "CASE WHEN "+name+"."+key()+" IS NULL THEN 1 ELSE 2 END")
	if r.IntN(40) == 0 {
		value = one("{a: 1}", "[1, null]", name, "w", "[w]", "w + 1", "[["+name+".k0]]") // no property value
	}
	entity := one(name, name, name, "m.a", "m['q']", "l[0]", "l[-1]", "(CASE WHEN i = 1 THEN "+name+" ELSE a END)", "nil", "startNode(q)", "w", "w")
	switch r.IntN(20) {
	case 0, 1, 2:
		m := one("{k0: 1, k1: null}", "{}", "$map", "alias", "q", "properties(a)", "null", "{k2: "+name+"."+key()+"}", "m.a", "w", "{k1: w.k0}")
		return name + one(" = ", " += ") + m
	case 3, 4:
		if name != "r" && name != "s" && name != "q" {
			return name + one(":L0", ":L1", ":L2:L0")
		}
	case 5:
		return one(name+"[3]", name+"[null]", "v.k", "l.k", name+".k0.k1", "m.k") + " = " + value // no target
	case 6, 7, 8, 9, 10:
		return entity + "[" + one("'k1'", "$key", "'k' + '2'", "keys({k3: 1})[0]") + "] = " + value
	}
	return entity + "." + key() + " = " + value
}

// TestMergeItemsAreSetItems_4082 compares `MERGE … ON MATCH SET items` and `MERGE … ON CREATE
// SET items` with the same MERGE and a SET clause after it, on equal graphs: the rows, the
// errors, the effects and the graph are the same, whatever the targets, the values, the
// number of rows the MERGE finds, and the clause or the function that gives the node w. The
// items of the other branch do nothing. Items whose target was not `variable.key` were lost
// without an error, and a node from an UNWIND was read as its id (rmp #4086).
func TestMergeItemsAreSetItems_4082(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	params, err := BindParams(map[string]any{"p": int64(3), "key": "k4", "map": map[string]any{"k1": int64(4), "k2": nil}})
	if err != nil {
		t.Fatal(err)
	}
	const begin = "MATCH (a:A)-[q:Q]->(b:B) WITH a, q, b, a AS alias, {a: a, q: q} AS m, [a, b, q] AS l, null AS nil, 4 AS v, 1 AS i"
	// The first gives w as a pattern does. The others give the same node as a value.
	sources := []string{
		", a AS w ", " UNWIND [a] AS w ", " UNWIND l AS w WITH * LIMIT 1 ", ", head([a, 1]) AS w ", ", coalesce(a, 1) AS w ", ", [a, b][0] AS w ",
		", CASE WHEN true THEN a ELSE 1 END AS w ", " CALL { WITH a RETURN a AS w } ", " CALL { WITH l UNWIND l AS w RETURN w LIMIT 1 } ",
		", reduce(x = null, y IN [a] | y) AS w ",
	}
	forms := []struct {
		merge   string
		created bool
		vars    []string
	}{
		{"(z:Z)", false, []string{"z", "a", "q"}},
		{"(z:New {k0: v})", true, []string{"z", "a", "q"}},
		{"(z:Many)", false, []string{"z", "z", "a", "q"}},
		{"(a)-[r:Q]->(b)", false, []string{"r", "a", "q", "b"}},
		{"(a)-[r:New {k0: v}]->(b)", true, []string{"r", "a", "q", "b"}},
		{"(a)-[r:P]->(b)", false, []string{"r", "a", "b"}},
		{"(a)-[r:Q]->(o:B)", false, []string{"r", "a", "o", "b"}},
		{"(a)-[r:New]->(o:New {k0: v})", true, []string{"r", "a", "o", "b"}},
		{"(x:A)-[r:Q]->(o)-[s:P]->(y:Y)", false, []string{"r", "x", "o", "y", "s", "q"}},
		{"(x:New)-[r:New]->(a)<-[s:New]-(y:New)", true, []string{"r", "x", "y", "s", "a"}},
	}
	done, failed := 0, 0
	for range testfw.AtLeast(r, 40) {
		form := forms[r.IntN(len(forms))]
		items := make([]string, 1+r.IntN(5))
		for i := range items {
			items[i] = item4082(r, form.vars)
		}
		list := strings.Join(items, ", ")
		ret := " RETURN a, properties(q) AS pq, b, l, m.a.k1 AS k"
		for i, v := range form.vars {
			ret += fmt.Sprintf(", properties(%s) AS p%d", v, i)
		}
		on, other := "MATCH", "CREATE"
		if form.created {
			on, other = other, on
		}
		source := sources[0]
		if r.IntN(3) > 0 {
			source = sources[r.IntN(len(sources))]
		}
		merge := "MERGE path = " + form.merge
		asClause := begin + sources[0] + merge + " SET " + list
		asItems := merge + " ON " + on + " SET " + list
		if r.IntN(2) == 0 {
			asItems += " ON " + other + " SET " + form.vars[0] + ".never = 1, a['never'] = 1"
		}
		if r.IntN(6) == 0 {
			source = " FOREACH "
			asItems = begin + source + "(w IN [a] | " + asItems + ")"
		} else {
			asClause += ret
			asItems = begin + source + asItems + ret
		}

		one, two := mem3378Engine(t, &EngineOptions{}, items4082Setup...), mem3378Engine(t, &EngineOptions{}, items4082Setup...)
		got, gotErr, gotEffects := run4082(t, one, asItems, params)
		want, wantErr, wantEffects := run4082(t, two, asClause, params)
		if strings.Contains(wantErr, "parse error") {
			t.Fatalf("%s: %s", asClause, wantErr)
		}
		if source != sources[0] && gotErr != "" && wantErr != "" {
			gotErr = wantErr // what is known of a before the statement runs is not known of w
		}
		if got != want || gotErr != wantErr || gotEffects != wantEffects {
			t.Fatalf("%s\ngives %s%s %+v\nas a clause %s%s %+v", asItems, got, gotErr, gotEffects, want, wantErr, wantEffects)
		}
		if g, w := state4082(t, one), state4082(t, two); g != w {
			t.Fatalf("%s\nleaves\n%s\nas a clause\n%s", asItems, g, w)
		}
		if gotErr != "" {
			failed++
		} else {
			done++
		}
	}
	t.Logf("%d statements done, %d failed alike", done, failed)
	if done < 15 || failed == 0 {
		t.Errorf("%d statements were done and %d failed: too few", done, failed)
	}
}

// TestMergeItemsRunRowByRow_4082 compares one statement that merges for several rows with one
// statement for each row: each row finds what the one before it wrote, its branch is the one
// for it, and its items do not see what a later row creates.
func TestMergeItemsRunRowByRow_4082(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	params, err := BindParams(map[string]any{"p": int64(3), "key": "k4", "map": map[string]any{"k1": int64(4)}})
	if err != nil {
		t.Fatal(err)
	}
	const head = " AS i MATCH (a:A)-[q:Q]->(b:B) WITH a, q, b, i, a AS alias, head([a]) AS w, {a: a, q: q} AS m, [a, b, q] AS l, null AS nil, 4 AS v "
	forms := []struct {
		merge string
		vars  []string
	}{
		{"(z:M {k0: i % 3})", []string{"z", "z", "a", "q"}},
		{"(a)-[r:M {k0: i % 3}]->(b)", []string{"r", "r", "a", "b"}},
		{"(a)-[r:M]->(o:M {k0: i % 3})", []string{"r", "o", "a"}},
	}
	created, matched := 0, 0
	for range testfw.AtLeast(r, 15) {
		form := forms[r.IntN(len(forms))]
		lists := [2]string{}
		for i := range lists {
			items := append(make([]string, 0, 6),
				form.vars[0]+".seen = COUNT { MATCH (n:M) }",
				form.vars[0]+"['n'] = coalesce("+form.vars[0]+".n, 0) + 1",
				fmt.Sprintf("l[0].branch%d = i", i),
			)
			for range r.IntN(3) {
				items = append(items, item4082(r, form.vars))
			}
			lists[i] = strings.Join(items, ", ")
		}
		merge := head + "MERGE path = " + form.merge + " ON CREATE SET " + lists[0] + " ON MATCH SET " + lists[1]
		rows := make([]string, 2+r.IntN(5))
		for i := range rows {
			rows[i] = fmt.Sprint(r.IntN(9))
		}

		one, each := mem3378Engine(t, &EngineOptions{}, items4082Setup...), mem3378Engine(t, &EngineOptions{}, items4082Setup...)
		before := state4082(t, one)
		_, gotErr, got := run4082(t, one, "UNWIND ["+strings.Join(rows, ", ")+"]"+merge, params)
		var want exec.QueryCounters
		wantErr := ""
		for _, i := range rows {
			_, failure, effects := run4082(t, each, "UNWIND ["+i+"]"+merge, params)
			if failure != "" {
				wantErr = failure
				break
			}
			want.PropertiesSet += effects.PropertiesSet
			want.PropertiesRemoved += effects.PropertiesRemoved
			want.LabelsAdded += effects.LabelsAdded
			want.NodesCreated += effects.NodesCreated
			want.RelationshipsCreated += effects.RelationshipsCreated
			if effects.NodesCreated+effects.RelationshipsCreated > 0 {
				created++
			} else {
				matched++
			}
		}
		if gotErr != wantErr {
			t.Fatalf("rows %v%s\nfails with %q, row by row with %q", rows, merge, gotErr, wantErr)
		}
		if gotErr != "" {
			if after := state4082(t, one); after != before {
				t.Fatalf("rows %v%s\nfails with %s and leaves\n%s\nof\n%s", rows, merge, gotErr, after, before)
			}
			continue
		}
		if g, w := state4082(t, one), state4082(t, each); g != w {
			t.Fatalf("rows %v%s\nleaves\n%s\nrow by row\n%s", rows, merge, g, w)
		}
		if got.PropertiesSet != want.PropertiesSet || got.PropertiesRemoved != want.PropertiesRemoved || got.LabelsAdded != want.LabelsAdded ||
			got.NodesCreated != want.NodesCreated || got.RelationshipsCreated != want.RelationshipsCreated {
			t.Fatalf("rows %v%s\nhas the effects %+v, row by row %+v", rows, merge, got, want)
		}
	}
	t.Logf("%d rows created, %d found", created, matched)
	if created < 10 || matched < 3 {
		t.Errorf("%d rows created and %d found: too few", created, matched)
	}
}

// TestMergeItems_4082 pins the statements of the report, and several rows with one entity.
func TestMergeItems_4082(t *testing.T) {
	testfw.Begin(t).Parallel()
	params, err := BindParams(map[string]any{"key": "k4"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ q, want string }{
		{"MERGE (m:M {k: 1}) ON CREATE SET m['z'] = 4 RETURN properties(m) AS p", "{k: 1, z: 4} \n"},
		{"MERGE (m:Z) ON MATCH SET m[$key] = 5 RETURN properties(m) AS p", "{k0: 7, k4: 5} \n"},
		{"MATCH (n:Z) WITH [n] AS l MERGE (m:M) ON CREATE SET l[0].q = 5 RETURN l[0].q AS p", "5 \n"},
		{"MATCH (n:Z) WITH {a: n} AS l MERGE (m:M) ON CREATE SET l.a.q = 5 RETURN l.a.q AS p", "5 \n"},
		{"MERGE (m:Z) ON MATCH SET m[3] = 6", ""},
		{"MERGE p = (m:M)-[:R]->(:X) ON CREATE SET m.n = length(p) RETURN properties(nodes(p)[0]) AS p", "{n: 1} \n"},
		{"MATCH (n:Z) UNWIND [n] AS w MERGE (m:Z) ON MATCH SET w.is1 = (w = id(w)), w.self = (w = n), w.any = coalesce(w.k0, 9) RETURN properties(w) AS p", "{any: 7, is1: false, k0: 7, self: true} \n"},
		{"MATCH (n:Z) UNWIND [n] AS w MERGE (m:Z) ON MATCH SET w.plus = w + 1", ""},
		{"MATCH (n:Z) FOREACH (w IN [n] | MERGE (m:C) ON CREATE SET w.f = w + 100)", ""},
		{"MATCH (n:Z) UNWIND [n] AS w MERGE (m:Z) ON MATCH SET w.b = w", ""},
		{"MATCH (n:Z) UNWIND [n] AS w SET w.b = w", ""},
		{"MATCH (n:Z) UNWIND [n] AS w SET w += {b: w}", ""},
		{"MATCH (n:Z) UNWIND [n] AS w CREATE (:X {b: w})", ""},
		{"MATCH (n:Z) UNWIND [n] AS w MERGE (:X {b: w})", ""},
		{"MERGE (:A)-[r:Q]->(b)-[:P]->(:Y) ON MATCH SET r.n = coalesce(r.n, 0) + 1, b.n = coalesce(b.n, 0) + 1 RETURN r.n AS r, b.n AS b", "2 2 \n2 2 \n"},
	} {
		e := mem3378Engine(t, &EngineOptions{}, items4082Setup...)
		rows, failure, _ := run4082(t, e, tc.q, params)
		if rows != tc.want || (failure != "") != (tc.want == "") {
			t.Errorf("%s\ngives %q %s, want %q", tc.q, rows, failure, tc.want)
		}
	}
}
