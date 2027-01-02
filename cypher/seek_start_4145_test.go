package cypher

// seek_start_4145_test.go — a single hop starts at the end that an index seek finds (rmp #4145).
//
// Layer: short.

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// run4145 runs q in a transaction of its own that is rolled back, and returns what it answered and the
// graph it left: the rows in any order, the counters or the error, and, when q writes, every node and relationship.
func run4145(t *testing.T, e *Engine, q string, params map[string]any, writes bool) (rows int, answer string) {
	t.Helper()
	tx, err := e.BeginTx(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}()
	read := func(q string, params map[string]any) (out []string, c *exec.QueryCounters, err error) {
		res, err := tx.ExecAny(q, params)
		if err != nil {
			return nil, nil, err
		}
		cols := res.Columns()
		for res.Next() {
			rec, cells := res.Record(), make([]string, len(cols))
			for i, c := range cols {
				cells[i] = fmt.Sprint(rec[c])
			}
			out = append(out, strings.Join(cells, "|"))
		}
		slices.Sort(out)
		err = res.Err()
		c = res.Counters()
		if cerr := res.Close(); err == nil {
			err = cerr
		}
		return out, c, err
	}
	got, counters, err := read(q, params)
	if err != nil {
		return 0, "error " + err.Error()
	}
	var b strings.Builder
	fmt.Fprintln(&b, got)
	if counters != nil {
		fmt.Fprintf(&b, "%+v\n", *counters)
	}
	if !writes {
		return len(got), b.String()
	}
	for _, all := range []string{
		`MATCH (n) RETURN CASE WHEN n:N THEN 'new' ELSE id(n) END AS id, labels(n), n.i, n.k, n.v, n.s, n.z`, // a rollback does not give ids back
		`MATCH (a)-[r]->(b) RETURN CASE WHEN a:N THEN 'new' ELSE id(a) END AS a, CASE WHEN a:N THEN a.i ELSE id(r) END AS r, type(r), r.w, r.z, id(b)`,
	} {
		state, _, err := read(all, nil)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&b, strings.Join(state, "\n"))
	}
	return len(got), b.String()
}

// mostRows returns the largest number of rows that an operator of p gave.
func mostRows(p *exec.PlanNode) int64 {
	if p == nil {
		return -1
	}
	n := p.Rows
	for i := range p.Children {
		n = max(n, mostRows(&p.Children[i]))
	}
	return n
}

// TestSeekStart_ReadsTheRelationshipsOfThatEnd profiles the statement of the task, a read of the same pattern
// and other spellings of it: no operator gives more rows than the person has relationships.
func TestSeekStart_ReadsTheRelationshipsOfThatEnd(t *testing.T) {
	testfw.Begin(t)
	const people = 2_000
	g := buildAnchorGraph(t,
		`CREATE (:Hub {uid: -1})`,
		fmt.Sprintf(`UNWIND range(1, %d) AS i CREATE (:Person {uid: i, name: 'p' + toString(i)})`, people),
		`MATCH (h:Hub), (p:Person) CREATE (h)-[:KNOWS {w: p.uid}]->(p)`,
		`CREATE INDEX FOR (n:Person) ON (n.uid)`,
		`CREATE INDEX FOR (n:Person) ON (n.name)`,
		`CREATE INDEX FOR (n:Hub) ON (n.uid)`,
	)
	e := NewEngine(g)
	params := map[string]any{"i": int64(77), "name": "p77", "one": int64(1)}
	for _, q := range []string{
		`MATCH (h:Hub {uid: -1})-[r:KNOWS]->(p:Person {uid: $i}) DELETE r`,
		`MATCH (h:Hub {uid: -1})-[r:KNOWS]->(p:Person {uid: $i}) DELETE r RETURN count(*)`,
		`MATCH (h:Hub)-[r:KNOWS]->(p:Person) WHERE p.uid = $i AND h.uid = -1 DELETE r`,
		`MATCH (:Hub {uid: -1})-[r:KNOWS]->(:Person {name: $name}) DELETE r`,
		`MATCH (h)-[r:KNOWS]->(p:Person {uid: $i}) DELETE r`,
		`MATCH (h:Hub {uid: -1})-[r:KNOWS]->(p:Person {uid: $i}) SET r.w = $one`,
		`MATCH (h:Hub {uid: -1})-[r:KNOWS]->(p:Person {uid: $i}) RETURN r.w`,
		`MATCH (h:Hub {uid: -1})-[r:KNOWS]->(p:Person {uid: $i}) RETURN count(*)`,
		`MATCH (h:Hub)-[r:KNOWS {w: $i}]->(p:Person {name: $name}) RETURN p, h.uid`,
	} {
		tx, err := e.BeginTx(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		res, err := tx.ExecAny("PROFILE "+q, params)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		for res.Next() {
		}
		if err := res.Err(); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if n := mostRows(res.Profile()); n != 1 {
			t.Errorf("%s: an operator gives %d rows, want 1, the relationships of the person", q, n)
		}
		if c := res.Counters(); strings.Contains(q, "DELETE") && (c == nil || c.RelationshipsDeleted != 1) {
			t.Errorf("%s: counters %+v, want one relationship deleted", q, c)
		}
		if err := res.Close(); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}

// graph4145 draws a graph in which the far end of a hop is often the cheaper one: few :H with most of the
// relationships, and many :P. Some nodes have both labels, some conditions meet a null or a value of
// another type, and there are loops and parallel relationships. ends are the i of the nodes at the other end of the
// relationships of the first four nodes, which are :H.
func graph4145(t *testing.T, r *rand.Rand) (e *Engine, ends []int) {
	t.Helper()
	const nodes = 120 // 64 or more of each label that has an index
	const hops = 200
	byLabels := map[string][]any{} // the nodes to create with the same labels
	rs := map[string][]any{}       // the relationships of each type
	for i := range nodes {
		n := map[string]any{"i": int64(i), "k": int64(i % 90), "v": int64(r.IntN(3)), "s": fmt.Sprintf("s%d", i%80)}
		switch r.IntN(12) {
		case 0:
			n["k"] = float64(i % 90)
		case 1:
			n["k"] = nil
		case 2:
			n["v"] = "text"
		case 3:
			n["v"] = nil
		}
		ls := ":P"
		switch {
		case i < 2 || r.IntN(40) == 0:
			ls = ":H:P"
		case i < 4:
			ls = ":H"
		}
		if r.IntN(4) > 0 {
			ls += ":Q"
		}
		byLabels[ls] = append(byLabels[ls], n)
	}
	for i := range hops {
		a, b := r.IntN(4), r.IntN(nodes)
		if r.IntN(6) == 0 {
			a = r.IntN(nodes)
		} else {
			ends = append(ends, b)
		}
		if r.IntN(2) == 0 {
			a, b = b, a
		}
		if r.IntN(25) == 0 {
			b = a
		}
		for range 1 + r.IntN(2) {
			typ := "R"
			if i%9 == 0 {
				typ = "T"
			}
			rs[typ] = append(rs[typ], map[string]any{"a": int64(a), "b": int64(b), "w": int64(r.IntN(3))})
		}
	}
	e = NewEngine(buildAnchorGraph(t))
	run := func(q string, list []any) {
		t.Helper()
		res, err := e.RunInTxAny(context.Background(), q, map[string]any{"list": list})
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		for res.Next() {
		}
		if err := res.Err(); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if err := res.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for _, ls := range slices.Sorted(maps.Keys(byLabels)) {
		run(`UNWIND $list AS n CREATE (x`+ls+`) SET x = n`, byLabels[ls])
	}
	for _, typ := range slices.Sorted(maps.Keys(rs)) {
		run(`MATCH (x) WITH x ORDER BY x.i WITH collect(x) AS xs UNWIND $list AS r WITH xs[r.a] AS a, xs[r.b] AS b, r.w AS w CREATE (a)-[:`+typ+` {w: w}]->(b)`, rs[typ])
	}
	for _, q := range []string{
		`CREATE INDEX FOR (n:P) ON (n.k)`, `CREATE CONSTRAINT FOR (n:H) REQUIRE n.i IS UNIQUE`, `CREATE INDEX FOR (n:P) ON (n.s)`, `CREATE INDEX FOR (n:Q) ON (n.s)`, `CREATE INDEX FOR (n:H) ON (n.k)`,
	} {
		run(q, nil)
	}
	return e, ends
}

// TestSeekStart_Differential compares drawn reads and writes with the rule on and off: the rows, the
// counters, and the graph that a write leaves.
func TestSeekStart_Differential(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	reads := []string{
		`RETURN id(h), id(r), id(p), h.v, r.w, p.s`, `RETURN h, r, p`, `RETURN count(*)`, `RETURN DISTINCT h.v, p.v`, `RETURN p.v AS v, count(r), sum(r.w)`,
		`RETURN h.i, p.i, r.w ORDER BY h.i, r.w`, `WITH h, count(*) AS n MATCH (h)-[:T]->(x) RETURN h.i, n, x.i`, `MATCH (p)-[:R]->(x:Q) RETURN h.i, p.i, x.i`, `RETURN collect(p.i)`, `RETURN p.i LIMIT 2`,
	}
	writes := []string{
		`DELETE r`, `DELETE r RETURN count(*)`, `DETACH DELETE p`, `DETACH DELETE h, p`, `DELETE r, p`, `WITH r AS x DELETE x`,
		`SET r.w = 9`, `SET h.k = 777, r.z = 1`, `SET p.k = 777, r.z = 1`, `SET h.v = 5 REMOVE p.s`, `REMOVE h.k, r.w`, `SET p:Z`, `SET r.z = 3 REMOVE h:H`, `SET h:Z:Y, r.w = $a`, `REMOVE p:P SET r.z = 1 RETURN count(*)`,
		// Kept in the written order.
		`SET p.v = h.i`, `SET h.v = 1, p.v = 2`, `SET h:Z REMOVE p:Z`, `CREATE (:N {i: p.i})-[:R]->(h)`, `MERGE (x:N {i: p.v}) SET x.v = h.i`, `SET r.z = 1 DELETE p`, `SET r.z = 1 RETURN r.z, p.i`, `FOREACH (x IN [1, 2] | SET h.v = x + r.w)`,
	}
	wheres := []string{
		`h.v > 1`, `p.v <> 2`, `r.w <= h.v`, `h.v = p.v`, `p.v IS NULL OR p.v = 1`, `h.v IN [1, 2]`, `NOT h.v = 1`, `id(h) <> id(p)`, `p:Q`, `h:Q AND r.w = 1`, `h.s STARTS WITH 's1'`, `p.s = $s`, `h.k = 2`,
	}
	type count struct{ asked, turned, rows int }
	counts := map[string]*count{}
	rounds, each := 2, 60 // some 10 s with -race for the two
	if testfw.Layer() >= testfw.Soak {
		rounds, each = 12, 300
	}
	for range rounds {
		on, ends := graph4145(t, r)
		off := NewEngineWithOptions(on.g, EngineOptions{DisableAnchorSwap: true})
		for range each {
			kind, tail := "read", testfw.Pick(r, reads)
			if r.IntN(2) == 0 {
				kind, tail = "write", testfw.Pick(r, writes)
			}
			hop := testfw.Pick(r, []string{`-[r:R]->`, `<-[r:R]-`, `-[r:R]->`, `<-[r:R]-`, `-[r:T]->`, `<-[r:R {w: 1}]-`, `-[r:R]-`})
			far := testfw.Pick(r, []string{`(p:P {k: $a})`, `(p:P {s: $s})`, `(p:P:Q {s: $s})`, `(p:Q {v: 1, s: $s})`, `(p:P {k: $a, v: 2})`})
			q := `MATCH ` + testfw.Pick(r, []string{`(h:H)`, `(h:H)`, `(h)`, `(h:H {k: 1})`, `(h:H:Q)`, `(h {v: 1})`, `(h:H {v: 2, k: $b})`, `(h:H {i: $b})`}) + hop + far
			if r.IntN(2) == 0 {
				q += ` WHERE ` + testfw.Pick(r, wheres)
			}
			q += ` ` + tail
			i := r.IntN(120)
			if r.IntN(8) > 0 {
				i = testfw.Pick(r, ends) // so that most statements have rows
			}
			params := map[string]any{"a": int64(i % 90), "s": fmt.Sprintf("s%d", i%80), "b": int64(r.IntN(4))}
			before := seekStartBuildCount.Load()
			n, got := run4145(t, on, q, params, kind == "write")
			turned := seekStartBuildCount.Load() > before
			if _, want := run4145(t, off, q, params, kind == "write"); got != want {
				g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
				i := 0
				for i < min(len(g), len(w))-1 && g[i] == w[i] {
					i++
				}
				t.Fatalf("%s with %v, turned %v, differs at line %d\n got %s\nwant %s", q, params, turned, i, g[i], w[i])
			}
			c := counts[kind]
			if c == nil {
				c = &count{}
				counts[kind] = c
			}
			c.asked++
			if turned {
				c.turned++
				c.rows += n
			}
		}
	}
	for kind, c := range counts {
		if c.turned*10 < c.asked {
			t.Errorf("%s: %d of %d statements started at the far end, so the comparison proves little", kind, c.turned, c.asked)
		}
	}
	t.Logf("reads %+v, writes %+v", *counts["read"], *counts["write"])
	if counts["read"].rows == 0 {
		t.Error("no read that started at the far end gave a row")
	}
}

// TestSeekStart_WrittenOrderWhereItIsSeen names the clauses that see the order of the rows, and those that do not.
func TestSeekStart_WrittenOrderWhereItIsSeen(t *testing.T) {
	testfw.Begin(t)
	const hop = `MATCH (h:H {v: 1})-[r:R]->(p:P {k: $a}) `
	for _, tc := range []struct {
		q    string
		want int
	}{
		{hop + `RETURN r`, 1},
		{hop + `RETURN count(r)`, 1},
		{hop + `DELETE r`, 1},
		{hop + `DETACH DELETE h, p RETURN count(*)`, 1},
		{hop + `SET r.a = 1, h.b = $a REMOVE p.c, p:X`, 1},
		{`MATCH (h:H)-[r:R]->(p:P) WHERE p.k = 1 AND (h.v = 1 OR h.v IS NULL) DELETE r`, 1},
		{hop + `RETURN collect(r)`, 0},
		{hop + `RETURN r LIMIT 1`, 0},
		{hop + `RETURN r ORDER BY r.w`, 0},
		{hop + `DELETE r RETURN h`, 0},
		{hop + `DELETE r RETURN count(h)`, 0},
		{hop + `DELETE [r][0]`, 0},
		{hop + `WITH r LIMIT 1 DELETE r`, 0},
		{hop + `WITH collect(r) AS rs UNWIND rs AS r DELETE r`, 0},
		{hop + `SET r.a = h.v`, 0},
		{hop + `SET h.a = 1, p.a = 2`, 0},
		{hop + `SET h.a = 1 REMOVE p.a`, 0},
		{hop + `SET h:X REMOVE p:X`, 0},
		{hop + `SET r += {a: 1}`, 0},
		{hop + `SET r.a = 1 DELETE p`, 0},
		{hop + `SET r.a = 1 RETURN r.a`, 0},
		{hop + `CREATE (:N)`, 0},
		{hop + `DELETE r CREATE (:N)`, 0},
		{hop + `MERGE (:N {a: 1})`, 0},
		{hop + `FOREACH (x IN [1] | SET r.a = x)`, 0},
		// The vetoes of the anchor swap, and conditions that may fail.
		{`MATCH (h:H)-[r:R]-(p:P {k: 1}) RETURN r`, 0},
		{`MATCH (h:H)-[r:R|T]->(p:P {k: 1}) RETURN r`, 0},
		{`MATCH (h:H)-[r]->(p:P {k: 1}) RETURN r`, 0},
		{`MATCH x = (h:H)-[r:R]->(p:P {k: 1}) RETURN x`, 0},
		{`MATCH (h:H)-[r:R]->(p:P {k: 1}) USING SCAN h:H RETURN r`, 0},
		{`MATCH (h:H)-[r:R]->(p:P {k: 1}) WHERE 1 / h.v > 2 RETURN r`, 0},
		{`MATCH (h:H)-[r:R]->(p:P) WHERE p.k > 1 RETURN r`, 0},
		{`MATCH (h:H)-[r:R]->(p {k: 1}) RETURN r`, 0},
		{`MATCH (h:H)-[r:R]->(h {k: 1}) RETURN r`, 0},
	} {
		e := NewEngine(buildAnchorGraph(t))
		entry, err := e.buildPlanCacheEntry(tc.q)
		if err != nil {
			t.Fatalf("%s: %v", tc.q, err)
		}
		if got := len(entry.seekStarts); got != tc.want {
			t.Errorf("%s: %d patterns may start at the far end, want %d", tc.q, got, tc.want)
		}
	}
}

// TestSeekStart_ConditionsAreReadBeforeTheWrites has two relationships between one pair of nodes: what the
// first row writes to h must not hide the second row. The written plan needs no Eager for that, because it
// takes the label of h from the scan.
func TestSeekStart_ConditionsAreReadBeforeTheWrites(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(buildAnchorGraph(t,
		`CREATE (:H)`, `UNWIND range(1, 100) AS i CREATE (:P {k: i})`,
		`MATCH (h:H), (p:P) CREATE (h)-[:R]->(p), (h)-[:R]->(p)`, `CREATE INDEX FOR (n:P) ON (n.k)`))
	before := seekStartBuildCount.Load()
	runWrite(t, e, `MATCH (h:H)-[r:R]->(p:P {k: 7}) SET r.z = 1 REMOVE h:H`)
	if seekStartBuildCount.Load() == before {
		t.Fatal("the pattern kept its written start, so the test proves nothing")
	}
	if got := drainRows(t, e, `MATCH ()-[r:R {z: 1}]->() RETURN count(*) AS n`); !slices.Equal(got, []string{"n=2"}) {
		t.Errorf("relationships written: %v, want n=2", got)
	}
}

// TestSeekStart_ChoosesForEachExecution asks one cached statement with different values and after changes of the
// catalogue.
func TestSeekStart_ChoosesForEachExecution(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(buildAnchorGraph(t,
		`UNWIND range(1, 2) AS i CREATE (:H {k: i})`,
		`UNWIND range(1, 300) AS i CREATE (:P {k: CASE WHEN i <= 40 THEN 0 ELSE i END, s: 'x'})`,
		`MATCH (h:H), (p:P) CREATE (h)-[:R]->(p)`, `CREATE INDEX pk FOR (n:P) ON (n.k)`, `CREATE INDEX FOR (n:H) ON (n.k)`))
	const q = `MATCH (h:H {k: 1})-[r:R]->(p:P {k: $a}) RETURN p.k`
	ask := func(a any, want int, wantTurned bool) {
		t.Helper()
		before := seekStartBuildCount.Load()
		res, err := e.RunAny(context.Background(), q, map[string]any{"a": a})
		if err != nil {
			t.Fatal(err)
		}
		rows := 0
		for res.Next() {
			rows++
		}
		if err := res.Err(); err != nil {
			t.Fatal(err)
		}
		if err := res.Close(); err != nil {
			t.Fatal(err)
		}
		if turned := seekStartBuildCount.Load() > before; rows != want || turned != wantTurned {
			t.Errorf("a = %v: %d rows, from the far end %v; want %d and %v", a, rows, turned, want, wantTurned)
		}
	}
	for range 3 { // the later rounds find what the earlier ones kept
		ask(int64(200), 1, true)
		ask(int64(0), 40, false) // more than a tenth of the label: no seek
		ask(float64(200), 1, true)
		ask(int64(-5), 0, true)
		ask(nil, 0, false)
		ask("text", 0, true)
	}
	runWrite(t, e, `UNWIND range(1, 3000) AS i CREATE (:P {k: -i})`)
	ask(int64(0), 40, true)
	runWrite(t, e, `DROP INDEX pk`)
	ask(int64(200), 1, false)
	runWrite(t, e, `CREATE INDEX pk FOR (n:P) ON (n.k)`)
	ask(int64(200), 1, true)
}

// TestSeekStart_AnotherLabelIsTested has a far end with two labels of which only the second has an index.
func TestSeekStart_AnotherLabelIsTested(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(buildAnchorGraph(t,
		`CREATE (:H)`, `UNWIND range(1, 200) AS i CREATE (:Q {k: i / 2})`, `MATCH (q:Q) WHERE id(q) % 2 = 0 SET q:P`,
		`MATCH (h:H), (q:Q) CREATE (h)-[:R]->(q)`, `CREATE INDEX FOR (n:Q) ON (n.k)`))
	for _, q := range []string{
		`MATCH (h:H)-[r:R]->(p:P:Q {k: 30}) RETURN count(*) AS n`,
		`MATCH (h:H)-[r:R]->(p:P {k: 30}) WHERE p:Q RETURN count(*) AS n`,
		`MATCH (:H)-[:R]->(:Q:P {k: 30}) RETURN count(*) AS n`,
	} {
		before := seekStartBuildCount.Load()
		if got := drainRows(t, e, q); !slices.Equal(got, []string{"n=1"}) {
			t.Errorf("%s: %v, want n=1", q, got)
		}
		if seekStartBuildCount.Load() == before {
			t.Errorf("%s kept its written start", q)
		}
	}
}
