package cypher

// build_linear_3839_test.go — the answers of the plans whose build stopped copying the
// column map in rmp #3839: the bodies with bindings of their own, the joins, MERGE,
// DELETE, SET of a map and FOREACH. Every statement has more columns than the build
// keeps whole. The byte cost is in build_linear_3828_test.go.

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestBuildLinear_BodyRows checks the bodies: what they read of the outer row, what
// they shadow, and that the outer row is intact after them.
func TestBuildLinear_BodyRows(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := linearEngine(t)
	for _, c := range []struct{ name, query, want string }{
		{"exists reads two outer variables", wide + `MATCH (n:N) WHERE EXISTS { MATCH (n)-->(m) WHERE m.k = x4 } RETURN n.k, x0, x11`, `3|0|11|`},
		{"exists without an outer variable", wide + `MATCH (n:N {k: x2}) WHERE EXISTS { MATCH (m:N) WHERE m.k = 5 } RETURN n.k, x11`, `2|11|`},
		{"exists then columns", wide + `MATCH (n:N) WHERE EXISTS { MATCH (n)-[r]->(m) WHERE r.w = x3 } MATCH (n)-[s:T]->(o) RETURN n.k, s.w, o.k, x11`, `3|3|4|11|`},
		{"not exists", wide + `MATCH (n:N) WHERE NOT EXISTS { MATCH (n)-->(m) WHERE m.k <> x1 } MATCH (o:N {k: x5}) RETURN n.k, o.k, x10`, `0|5|10|`},
		{"exists with a returning body", wide + `MATCH (n:N) WHERE EXISTS { MATCH (n)-->(m) WITH m.k AS y1 WHERE y1 = 2 RETURN y1 } RETURN n.k, x0, x1`, `1|0|1|`},
		{"nested exists", wide + `MATCH (n:N) WHERE EXISTS { MATCH (n)-->(m) WHERE EXISTS { MATCH (m)-->(o) WHERE o.k = x7 - x2 } } RETURN n.k, x11`, `3|11|`},
		{"exists reads a relationship", wide + `MATCH (n:N)-[r:T]->(m) WHERE EXISTS { MATCH (o:N) WHERE o.k = r.w AND o.k = x2 } RETURN n.k, r.w, m.k`, `2|2|3|`},
		{"exists reads a path", wide + `MATCH p = (n:N {k: x1})-[:T*2..2]->(m) WHERE EXISTS { MATCH (o:N) WHERE o.k = length(p) } RETURN n.k, length(p), m.k`, `1|2|3|`},
		{"comprehension", wide + `MATCH (n:N {k: x3}) RETURN [(n)-[r:T]->(m) WHERE m.k > x1 | m.k + r.w + x10] AS l, n.k, x11`, `[17]|3|11|`},
		{"two comprehensions", wide + `MATCH (n:N {k: x3}) RETURN [(n)-->(m) | m.k] AS l, [(n)<--(o) | o.k + x2] AS x0, x11`, `[4]|[4]|11|`},
		{"comprehension with a subquery", wide + `MATCH (n:N {k: x3}) RETURN [(n)-->(m) WHERE COUNT { MATCH (o:N) WHERE o.k < x5 } = 5 | m.k] AS l, x9`, `[4]|9|`},
		{"call", wide + `CALL { WITH x3, x4 MATCH (n:N)-[r:T]->(m) WHERE n.k = x3 RETURN m.k + x4 AS s, r AS q } RETURN s, q.w, x11`, `8|3|11|`},
		{"call without an import", wide + `CALL { MATCH (n:N) RETURN max(n.k) AS s } MATCH (m:N {k: x2}) RETURN s, m.k, x11`, `5|2|11|`},
		{"call returns a node", wide + `CALL { WITH x3 MATCH (n:N {k: x3}) RETURN n } MATCH (n)-->(m) RETURN n.k, m.k, x11`, `3|4|11|`},
		{"call with a union", wide + `CALL { WITH x1 RETURN x1 AS s UNION WITH x6 RETURN x6 AS s } WITH s, x11 ORDER BY s RETURN collect(s), x11`, `[1, 6]|11|`},
		{"call then call", wide + `CALL { WITH x1 RETURN x1 + 1 AS s } CALL { WITH s, x9 RETURN s + x9 AS u } RETURN s, u, x11`, `2|11|11|`},
		{"call with an exists", wide + `CALL { WITH x4 MATCH (n:N) WHERE n.k = x4 AND EXISTS { MATCH (n)-->(m) WHERE m.k = x4 + 1 } RETURN n.k AS s } RETURN s, x0`, `4|0|`},
		{"grouped text", wide + `MATCH (n:N) WITH x1 + 1 AS s, x5, count(n) AS c ORDER BY x1 + 1 RETURN s, c, x5`, `2|6|5|`},
	} {
		t.Run(c.name, func(t *testing.T) { sameTwice(t, e, c.query, c.want) })
	}
}

// sameTwice checks the rows of query, with the plan just made and with the cached one.
func sameTwice(t *testing.T, e *Engine, query, want string) {
	t.Helper()
	for run := range 2 {
		if got := reuseRows(t, e, query, nil); got != want {
			t.Errorf("execution %d of %s\n got %s\nwant %s", run+1, query, got, want)
		}
	}
}

// TestBuildLinear_HashJoinRows checks the hash join's two keys and its residual. The key
// of the inner arm is read on rows of that arm alone, the case in which it is a
// property of a relationship.
func TestBuildLinear_HashJoinRows(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, joinNodes)
	defer func() { // the same answers when an index serves the key of the inner arm
		runWrite(t, e, `CREATE INDEX FOR (n:J) ON (n.k)`)
		before := indexNestedLoopBuildCount.Load()
		sameTwice(t, e, `MATCH (a:J)-[r:T]->(c) WHERE a.v = 6 MATCH (b:J) WHERE b.k = r.w AND b.v + 1 = c.v RETURN r.w, b.v, c.v`, `6|6|7|`)
		sameTwice(t, e, `MATCH (a:J) WHERE a.v = 6 MATCH (b:J) WHERE b.k = a.k MATCH (c:K {k: 1}) MATCH (d:K {k: 2}) RETURN a.k, b.k, c.k, d.k`, `6|6|1|2|`)
		if indexNestedLoopBuildCount.Load() == before {
			t.Error("the build made no index nested-loop join")
		}
	}()
	for _, c := range []struct{ name, query, want string }{
		{"nodes", wide + `MATCH (a:J) WHERE a.k = x7 MATCH (b:K) WHERE b.k = a.k RETURN a.k, b.v, x11`, `7|8|11|`},
		{"inner relationship", wide + `MATCH (a:K) WHERE a.v = x9 MATCH (b:J)-[r:T]->(c) WHERE r.w = a.k RETURN a.k, b.k, r.w, c.v, x11`, `8|8|8|9|11|`},
		{"outer relationship", wide + `MATCH (a:J)-[r:T]->(c) WHERE a.k = x6 MATCH (b:K) WHERE b.k = r.w RETURN r.w, b.v, c.v`, `6|7|7|`},
		{"residual", wide + `MATCH (a:J)-[r:T]->(c) WHERE c.v < x4 MATCH (b:J)-[s:T]->(d) WHERE s.w = r.w AND d.v + x1 > c.v AND r.w = x2 RETURN r.w, s.w, startNode(s).k, x11`, `2|2|2|11|`},
		{"then two arms", `MATCH (a:J) WHERE a.v = 6 MATCH (b:K) WHERE b.k = a.k MATCH (c:K {k: 1}) MATCH (d:K {k: 2}) RETURN a.k, b.v, c.k, d.k`, `6|7|1|2|`},
		{"residual subquery", wide + `MATCH (a:J) WHERE a.k = x3 MATCH (b:K) WHERE b.k = a.k AND EXISTS { MATCH (a)-->(b) WHERE b.v = x4 } RETURN a.k, b.v`, `3|4|`},
		{"inner relationship, few columns", `MATCH (a:K {k: 8}) MATCH (b:J)-[r:T]->(c) WHERE r.w = a.k RETURN a.k, b.k, r.w, c.v`, `8|8|8|9|`},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := hashJoinBuildCount.Load()
			sameTwice(t, e, c.query, c.want)
			if hashJoinBuildCount.Load() == before {
				t.Error("the build made no hash join")
			}
		})
	}
}

// TestBuildLinear_MoreWideWrites is TestBuildLinear_WideWrites for MERGE, DELETE, SET of
// a map, FOREACH and a CALL that writes.
func TestBuildLinear_MoreWideWrites(t *testing.T) {
	testfw.Begin(t).Parallel()
	const c1 = `MATCH (c:C) RETURN c.k, c.v, c.w`
	const pairs = `MATCH (n:N) RETURN count(n), sum(n.k)`
	for _, c := range []struct{ name, write, read, want string }{
		{"merge creates", wide + `MERGE (c:C {k: x3}) ON CREATE SET c.v = c.k + x11, c.w = x1 ON MATCH SET c.v = -1`, c1, `3|14|1|`},
		{"merge matches", wide + `MATCH (n:N {k: x2}) MERGE (c:N {k: x3}) ON CREATE SET c.v = -1 ON MATCH SET c.v = c.k + x11, n.v = x4`, `MATCH (n:N) WHERE n.v IS NOT NULL RETURN n.k, n.v ORDER BY n.k`, "2|4|\n3|14|"},
		{"merge sets a map", wide + `MERGE (c:C {k: x3}) ON CREATE SET c += {v: x7, w: COUNT { MATCH (n:N) WHERE n.k < x5 }}`, c1, `3|7|5|`},
		{"merge sets a relationship bound before", wide + `MATCH (n:N {k: x1})-[r:T]->() MERGE (c:C {k: x3}) ON CREATE SET r.v = x9, c.v = r.w`, `MATCH ()-[r:T {v: 9}]->() MATCH (c:C) RETURN r.w, c.v`, `1|1|`},
		{"merge a relationship", wide + `MATCH (n:N {k: x1}), (m:N {k: x4}) MERGE (n)-[r:U {k: x5 + n.k}]->(m) ON CREATE SET r.v = m.k + x10`, `MATCH (n)-[r:U]->(m) RETURN n.k, r.k, r.v, m.k`, `1|6|14|4|`},
		{"merge a relationship, entity copy", wide + `MATCH (n:N {k: x1}), (m:N {k: x4}) MERGE (n)-[r:U]->(m) ON CREATE SET r = m`, `MATCH (n)-[r:U]->(m) RETURN n.k, r.k`, `1|4|`},
		{"merge matches a relationship", wide + `MATCH (n:N {k: x1}), (m:N {k: x2}) MERGE (n)-[r:T]->(m) ON MATCH SET r.v = r.w + x10`, `MATCH ()-[r:T {v: 11}]->() RETURN r.w`, `1|`},
		{"merge a path", wide + `MATCH (n:N {k: x1}) MERGE (n)-[r:U {k: x5}]->(c:C {k: x3 + n.k}) ON CREATE SET c.v = c.k + x11, c.w = r.k, n.v = x8`, `MATCH (n)-[r:U]->(c:C) RETURN n.v, r.k, c.k, c.v, c.w`, `8|5|4|15|5|`},
		{"merge a path with inner references", wide + `MERGE (a:C {k: x3})-[r:U {k: a.k}]->(b:D {k: a.k + x1})`, `MATCH (a:C)-[r:U]->(b:D) RETURN a.k, r.k, b.k`, `3|3|4|`},
		{"merge then read", wide + `MERGE (c:C {k: x3}) MERGE (c)-[r:U]->(d:D {k: x4}) WITH c, r, d, x11 CREATE (:E {k: c.k + d.k + x11})`, `MATCH (e:E) RETURN e.k`, `18|`},
		{"delete a relationship", wide + `MATCH (n:N {k: x1})-[r:T]->(m) DELETE r`, `MATCH ()-[r:T]->() RETURN count(r), sum(r.w)`, `5|14|`},
		{"delete a node", wide + `MATCH (n:N {k: x1})-[r:T]->(m), (o)-[s:T]->(n) DELETE r, s, n`, pairs, `5|14|`},
		{"delete a path", wide + `MATCH p = (n:N {k: x1})-[:T]->(m) DETACH DELETE p`, pairs, `4|12|`},
		{"detach delete an element", wide + `MATCH (n:N {k: x1}), (m:N {k: x2}) DETACH DELETE [n, m][x1]`, pairs, `5|13|`},
		{"detach delete a relationship", wide + `MATCH (n:N {k: x1})-[r:T]->(m) DETACH DELETE r`, `MATCH ()-[r:T]->() RETURN count(r), sum(r.w)`, `5|14|`},
		{"set a map", wide + `MATCH (n:N {k: x1}) SET n += {v: n.k + x10, w: x4}`, `MATCH (n:N {k: 1}) RETURN n.v, n.w`, `11|4|`},
		{"set a relationship map", wide + `MATCH (n:N {k: x1})-[r:T]->(m) SET r = {w: r.w, v: m.k + x10}`, `MATCH ()-[r:T {w: 1}]->() RETURN r.v`, `12|`},
		{"set from a node", wide + `MATCH (n:N {k: x1}), (m:N {k: x4}) SET n = m`, `MATCH (n:N {k: 4}) RETURN count(n)`, `2|`},
		{"set from a relationship", wide + `MATCH (n:N {k: x1})-[r:T]->(m) SET m += r`, `MATCH (n:N) WHERE n.w IS NOT NULL RETURN n.k, n.w`, `2|1|`},
		{"set from an expression", wide + `MATCH (n:N {k: x1}), (m:N {k: x4}) SET n = CASE WHEN x0 = 0 THEN properties(m) ELSE {} END`, `MATCH (n:N {k: 4}) RETURN count(n)`, `2|`},
		{"foreach", wide + `MATCH (n:N {k: x1}) FOREACH (y IN [x3, x4] | CREATE (n)-[:U {k: y}]->(c:C {k: y + n.k + x11})) CREATE (:E {k: x11})`, `MATCH (n)-[r:U]->(c:C) MATCH (e:E) RETURN n.k, r.k, c.k, e.k ORDER BY r.k`, "1|3|15|11|\n1|4|16|11|"},
		{"foreach shadows", wide + `FOREACH (x0 IN [x5] | CREATE (:C {k: x0})) CREATE (:E {k: x0})`, `MATCH (c:C) MATCH (e:E) RETURN c.k, e.k`, `5|0|`},
		{"call creates", wide + `CALL { WITH x3, x4 CREATE (c:C {k: x3 + x4}) RETURN c } SET c.v = x11`, `MATCH (c:C) RETURN c.k, c.v`, `7|11|`},
		{"call reads after it writes", wide + `CALL { WITH x3, x4 CREATE (c:C {k: x3}) WITH c, x4 CREATE (d:D {k: c.k + x4}) WITH d, c WHERE d.k = 7 SET c.v = d.k RETURN c AS q, d.k AS s } CREATE (:E {k: q.k + s + x11})`,
			`MATCH (c:C) MATCH (d:D) MATCH (e:E) RETURN c.v, d.k, e.k`, `7|7|21|`},
		{"nested calls that write", wide + `CALL { WITH x3 CALL { WITH x3 CREATE (c:C {k: x3}) RETURN c } SET c.v = x3 + 1 WITH c, x3 CREATE (:D {k: c.v + x3}) RETURN c.k AS s } CREATE (:E {k: s + x11})`,
			`MATCH (c:C) MATCH (d:D) MATCH (e:E) RETURN c.v, d.k, e.k`, `4|7|14|`},
		{"unit call merges", wide + `CALL { WITH x3, x4 MERGE (c:C {k: x3}) ON CREATE SET c.v = x4 } CREATE (:E {k: x11})`, `MATCH (c:C) MATCH (e:E) RETURN c.k, c.v, e.k`, `3|4|11|`},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := linearEngine(t)
			runWrite(t, e, c.write)
			if got := reuseRows(t, e, c.read, nil); got != c.want {
				t.Errorf("after %s\n got %s\nwant %s", c.write, got, c.want)
			}
		})
	}
}

// TestBuildLinear_SeekRows checks each access path of a leaf below an OPTIONAL MATCH,
// where the leaf's column follows every column of the row, and what is built above it.
func TestBuildLinear_SeekRows(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, `UNWIND range(0, 999) AS i CREATE (a:S {k: i, s: 's' + toString(1000 + i), v: i % 500})-[:T {w: i}]->(:K {k: i}) FOREACH (x IN CASE WHEN i % 50 = 0 THEN [1] ELSE [] END | SET a:Few)`)
	for _, q := range []string{
		`CREATE INDEX FOR (n:S) ON (n.k)`, `CREATE INDEX FOR (n:S) ON (n.v)`, `CREATE INDEX FOR (n:S) ON (n.s)`,
		`CREATE INDEX s_ordered FOR (n:S) ON (n.s) OPTIONS {indexType: 'btree'}`,
	} {
		runWrite(t, e, q)
	}
	for _, c := range []struct{ name, leaf, operator, want string }{
		{"numeric range", `(a:S) WHERE a.k < 42`, "NodeByIndexRangeScan", `41|41|11|`},
		{"string range", `(a:S) WHERE a.s < 's1042'`, "NodeByIndexRangeScan", `41|41|11|`},
		{"prefix", `(a:S) WHERE a.s STARTS WITH 's104'`, "NodeByIndexRangeScan", `41|41|11|`},
		{"intersection", `(a:S) WHERE a.k < 50 AND a.v < 42`, "NodeByIndexRangeScan", `41|41|11|`},
		{"key set", `(a:S) WHERE a.s = 's1041' OR a.s = 'none'`, "NodeByIndexSeekSet", `41|41|11|`},
		{"equality", `(a:S {s: 's1041'})`, "NodeByIndexSeek", `41|41|11|`},
		{"labels", `(a:S:Few)`, "NodeByLabelScan", ``},
	} {
		t.Run(c.name, func(t *testing.T) {
			intersections, labels := indexIntersectBuildCount.Load(), labelIntersectBuildCount.Load()
			head, last := wide+`OPTIONAL MATCH `, `x11`
			if c.name == "intersection" { // an OPTIONAL MATCH splits the conjunction
				head, last = `MATCH `, `11`
			}
			k, want := "41", c.want
			if want == "" {
				k, want = "50", `50|50|11|`
			}
			sameTwice(t, e, head+c.leaf+` MATCH (a)-[r:T]->(b) WHERE b.k = `+k+` RETURN a.k, r.w, `+last, want)
			// The arms after the leaf start at the width it leaves.
			sameTwice(t, e, `MATCH `+c.leaf+` MATCH (b:K {k: `+k+`}) MATCH (d:K {k: 7}) WITH a, b, d WHERE a.k = b.k RETURN a.k, b.k, d.k`, k+`|`+k+`|7|`)
			if c.name == "intersection" && indexIntersectBuildCount.Load() == intersections ||
				c.name == "labels" && labelIntersectBuildCount.Load() == labels {
				t.Error("the build made no intersection")
			}
			// The leaf is eligible for the access path the case is named after.
			plan, err := e.ExplainLogical(`MATCH `+c.leaf+` RETURN a`, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(plan, c.operator) {
				t.Errorf("no %s in the plan:\n%s", c.operator, plan)
			}
		})
	}
}
