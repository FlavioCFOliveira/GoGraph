package cypher

// build_linear_3828_test.go — the physical build is linear in the number of
// clauses (rmp #3828, #3839): it neither copies nor measures the whole column map at each
// node. The cost is read as allocated bytes, never as time, and the answers of
// statements with more columns than the build keeps whole are checked, because that
// is where the build takes the new paths.

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// chainOf returns the statement of n clauses, each made by clause from its number,
// followed by tail.
func chainOf(n int, tail string, clause func(i int) string) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(clause(i))
		b.WriteByte(' ')
	}
	return b.String() + tail
}

// buildBytes returns the bytes one physical build of q allocates: the least of
// five, so that a goroutine of the engine that allocates meanwhile does not count.
func buildBytes(t *testing.T, e *Engine, q string) uint64 {
	t.Helper()
	ctx := t.Context()
	entry, hoisted, err := e.parseAndAnalyse(q)
	if err != nil {
		t.Fatalf("parseAndAnalyse: %v", err)
	}
	if entry.semaErr != nil {
		t.Fatalf("semantic analysis: %v", entry.semaErr)
	}
	params := mergeAutoParams(nil, hoisted)
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	build := func() error {
		if !ir.ContainsWrite(entry.plan) {
			_, _, err := e.buildReadPhysical(ctx, entry, entry.plan, params, e.reg, nil, snap, nil)
			return err
		}
		rv := e.g.ReadAt(snap)
		_, _, err := buildPlanWithMutatorFull(entry.plan, &lpgNodeWalker{g: rv}, &lpgLabelResolver{g: rv},
			e.reg, params, nullMutator{}, nil, nil, 0, nil, planGates{}, nil, nil)
		return err
	}
	least := ^uint64(0)
	for range 5 {
		var before, after runtime.MemStats
		// The second collection empties the pools: what a build finds in them varies.
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&before)
		err := build()
		runtime.ReadMemStats(&after)
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	return least
}

// nullMutator is a mutator no test calls: a build only stores it.
type nullMutator struct{ exec.GraphMutator }

// TestBuildLinear_AllocatedBytes compares the bytes a build allocates for n and for
// 2n clauses. A linear build doubles them; the build that copied the column map per
// clause multiplied them by nearly four.
func TestBuildLinear_AllocatedBytes(t *testing.T) {
	testfw.Begin(t).Parallel()
	if !InOwnProcess(t) {
		return
	}
	for _, c := range []struct {
		name, tail string
		clause     func(i int) string
		// then makes a second chain of as many clauses, after the first.
		then func(i int) string
		// setup is run first; joins says that the build must make hash joins, which
		// needs an arm of at least hashJoinSizeFloor nodes.
		setup string
		joins bool
		// seeks says the same of index nested-loop joins.
		seeks bool
	}{
		{name: "UNWIND", tail: "RETURN x0", clause: func(i int) string {
			return fmt.Sprintf("UNWIND [%d] AS x%d", i%7, i)
		}},
		{name: "UNWIND of an earlier variable", tail: "RETURN x0", clause: func(i int) string {
			if i == 0 {
				return "UNWIND [1] AS x0"
			}
			return fmt.Sprintf("UNWIND [x%d] AS x%d", i-1, i)
		}},
		{name: "MATCH", tail: "RETURN a0", clause: func(i int) string { return fmt.Sprintf("MATCH (a%d)", i) }},
		{name: "MATCH with a filter on an earlier variable", tail: "RETURN a0", clause: func(i int) string {
			return everyFourth(i, fmt.Sprintf("MATCH (a%d)", i), fmt.Sprintf(" WHERE a%d.k > a%d.k", i, max(0, i-1)))
		}},
		{name: "MATCH with an equality of two arms", tail: "RETURN a0", clause: func(i int) string {
			return everyFourth(i, fmt.Sprintf("MATCH (a%d)", i), fmt.Sprintf(" WHERE a%d.k = a%d.k", i, max(0, i-1)))
		}},
		{name: "hash join of scans", tail: "RETURN a0", setup: joinNodes, joins: true, clause: func(i int) string {
			return everyFourth(i, fmt.Sprintf("MATCH (a%d:J)", i), fmt.Sprintf(" WHERE a%d.k = a%d.k", i, max(0, i-1)))
		}},
		{name: "hash join of hops with a residual", tail: "RETURN a0", setup: joinNodes, joins: true, clause: func(i int) string {
			hop := fmt.Sprintf("MATCH (a%d:J)-[r%d:T]->(b%d)", i, i, i)
			if i%8 != 0 { // three operators a filter
				return hop
			}
			return everyFourth(i, hop,
				fmt.Sprintf(" WHERE r%d.w = a%d.k AND a%d.v < b%d.v", i, max(0, i-1), i, max(0, i-1)))
		}},
		{name: "index nested-loop join", tail: "RETURN a0", setup: joinNodes + "; CREATE INDEX FOR (n:J) ON (n.k)", seeks: true, clause: func(i int) string {
			return everyFourth(i, fmt.Sprintf("MATCH (a%d:J)", i), fmt.Sprintf(" WHERE a%d.k = a%d.k", i, max(0, i-1)))
		}},
		{name: "MATCH with a relationship variable", tail: "RETURN r0", clause: func(i int) string {
			return fmt.Sprintf("MATCH ()-[r%d:T]->()", i)
		}},
		{name: "index seek", tail: "RETURN a0", setup: joinNodes + "; CREATE INDEX FOR (n:J) ON (n.k)", clause: func(i int) string {
			return fmt.Sprintf("MATCH (a%d:J {k: %d})", i, i%7)
		}},
		{name: "index seek after an optional match", tail: "RETURN a0", setup: joinNodes + "; CREATE INDEX FOR (n:J) ON (n.k)", clause: func(i int) string {
			return fmt.Sprintf("OPTIONAL MATCH (a%d:J {k: %d})", i, i%7)
		}},
		{name: "EXISTS filter", tail: "RETURN a0", clause: func(i int) string {
			return fmt.Sprintf("MATCH (a%d) WHERE EXISTS { MATCH (a%d)-->(b) }", i, i)
		}},
		{name: "NOT EXISTS filter", tail: "RETURN a0", clause: func(i int) string {
			return everyFourth(i, fmt.Sprintf("MATCH (a%d)", i), fmt.Sprintf(" WHERE NOT EXISTS { MATCH (a%d)-->(b) }", i))
		}},
		{name: "CALL", tail: "RETURN x0", clause: func(i int) string {
			if i == 0 {
				return "UNWIND [1] AS x0"
			}
			return fmt.Sprintf("CALL { WITH x%d UNWIND [x%d] AS y RETURN y AS x%d }", i-1, i-1, i)
		}},
		{name: "CALL that writes", tail: "RETURN x", clause: func(i int) string {
			if i == 0 {
				return "UNWIND [1] AS x UNWIND [2] AS x0"
			}
			return fmt.Sprintf("CALL { WITH x CREATE (c:C {k: x}) RETURN c AS x%d }", i)
		}},
		{name: "pattern comprehension", clause: func(i int) string {
			if i == 0 {
				return "MATCH (a) RETURN a"
			}
			return fmt.Sprintf(", [(a)-->(b) | b.k] AS c%d", i)
		}},
		{name: "CREATE", clause: func(i int) string { return fmt.Sprintf("CREATE (a%d {k: %d})", i, i%7) }},
		{name: "CREATE of a path", clause: func(i int) string {
			return fmt.Sprintf("CREATE (a%d)-[:T {k: a%d.k}]->(b%d)", i, max(0, i-1), i)
		}},
		{name: "CREATE from many scalars", clause: func(i int) string { return fmt.Sprintf("UNWIND [%d] AS x%d", i, i) },
			then: func(i int) string { return fmt.Sprintf("CREATE ({k: x%d})", i) }},
		{name: "MERGE of a node", clause: func(i int) string {
			return fmt.Sprintf("MERGE (a%d:C {k: %d}) ON CREATE SET a%d.v = a%d.k ON MATCH SET a%d.w = 1", i, i, i, max(0, i-1), i)
		}},
		{name: "MERGE of a relationship", clause: func(i int) string {
			if i < 2 {
				return fmt.Sprintf("CREATE (a%d)", i)
			}
			return fmt.Sprintf("MERGE (a0)-[r%d:T {k: %d}]->(a1) ON CREATE SET r%d.v = a0.k", i, i, i)
		}},
		{name: "MERGE of a path", clause: func(i int) string {
			if i == 0 {
				return "CREATE (a0)"
			}
			return fmt.Sprintf("MERGE (a%d)-[r%d:T {k: a%d.k}]->(a%d:C {k: %d}) ON CREATE SET a%d.v = a%d.k", i-1, i, i-1, i, i, i, i-1)
		}},
		{name: "DELETE", clause: func(i int) string { return fmt.Sprintf("CREATE (a%d) DELETE a%d", i, i) }},
		{name: "DETACH DELETE of an expression", clause: func(i int) string {
			return fmt.Sprintf("CREATE (a%d) DETACH DELETE [a%d][0]", i, i)
		}},
		{name: "SET of a map", clause: func(i int) string {
			return fmt.Sprintf("CREATE (a%d) SET a%d = {k: 1, v: a%d.k}", i, i, max(0, i-1))
		}},
		{name: "SET from an entity", clause: func(i int) string {
			return fmt.Sprintf("CREATE (a%d) SET a%d = a%d", i, i, max(0, i-1))
		}},
		{name: "SET from an expression", clause: func(i int) string {
			return fmt.Sprintf("CREATE (a%d) SET a%d = properties(a%d)", i, i, max(0, i-1))
		}},
		{name: "FOREACH", clause: func(i int) string {
			return everyFourth(i, fmt.Sprintf("CREATE (a%d)", i), fmt.Sprintf(" FOREACH (x IN [1] | CREATE (:C {k: a%d.k}))", i))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			const n = 600
			e := NewEngine(lpgtest.StringFloat64(t))
			for q := range strings.SplitSeq(c.setup, "; ") {
				if q != "" {
					runWrite(t, e, q)
				}
			}
			if !e.hashJoinEnabled {
				t.Fatal("the hash join is not enabled")
			}
			statement := func(n int) string {
				if c.then == nil {
					return chainOf(n, c.tail, c.clause)
				}
				return chainOf(n, chainOf(n, c.tail, c.then), c.clause)
			}
			joins, seeks := hashJoinBuildCount.Load(), indexNestedLoopBuildCount.Load()
			once := buildBytes(t, e, statement(n))
			if c.joins && hashJoinBuildCount.Load() == joins {
				t.Fatal("the build made no hash join")
			}
			if c.seeks && indexNestedLoopBuildCount.Load() == seeks {
				t.Fatal("the build made no index nested-loop join")
			}
			twice := buildBytes(t, e, statement(2*n))
			ratio := float64(twice) / float64(once)
			t.Logf("%d clauses: %d bytes, %d clauses: %d bytes, ratio %.2f", n, once, 2*n, twice, ratio)
			if ratio > 2.7 {
				t.Errorf("twice the clauses allocate %.2f times the bytes (%d, %d), want about 2", ratio, once, twice)
			}
		})
	}
}

// joinNodes creates eighty paths (:J {k: i, v: i})-[:T {w: i}]->(:K {k: i, v: i+1}).
const joinNodes = "UNWIND range(0, 79) AS i CREATE (:J {k: i, v: i})-[:T {w: i}]->(:K {k: i, v: i + 1})"

// everyFourth returns clause, with the filter when i is a multiple of four: a
// statement holds at most 512 binary operators.
func everyFourth(i int, clause, filter string) string {
	if i%4 != 0 {
		return clause
	}
	return clause + filter
}

// linearEngine returns an engine over the ring (:N {k: 0})-[:T {w: 0}]->(:N {k: 1})
// … of six nodes.
func linearEngine(t *testing.T) *Engine {
	t.Helper()
	e := NewEngine(lpgtest.StringFloat64(t))
	runWrite(t, e, `UNWIND range(0, 5) AS i CREATE (:N {k: i})`)
	runWrite(t, e, `MATCH (a:N), (b:N) WHERE b.k = (a.k + 1) % 6 CREATE (a)-[:T {w: a.k}]->(b)`)
	return e
}

// wide is a prefix that puts twelve columns, x0 = 0 to x11 = 11, in every row: more
// than the build keeps whole.
const wide = `UNWIND [0] AS x0 UNWIND [x0 + 1] AS x1 UNWIND [x1 + 1] AS x2 UNWIND [x2 + 1] AS x3 ` +
	`UNWIND [x3 + 1] AS x4 UNWIND [x4 + 1] AS x5 UNWIND [x5 + 1] AS x6 UNWIND [x6 + 1] AS x7 ` +
	`UNWIND [x7 + 1] AS x8 UNWIND [x8 + 1] AS x9 UNWIND [x9 + 1] AS x10 UNWIND [x10 + 1] AS x11 `

// TestBuildLinear_WideRows checks the answers of statements whose rows have more
// columns than the build keeps whole, for every node that takes its layout or its
// width from build_columns.go. An expression whose reads the build cannot list — a
// subquery, a pattern — must still see the whole row.
func TestBuildLinear_WideRows(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := linearEngine(t)
	for _, c := range []struct{ name, query, want string }{
		{"chain", wide + `RETURN x0, x5, x11`, `0|5|11|`},
		{"comprehension", wide + `UNWIND [y IN [x3, x7] WHERE y > x4 | y + x1] AS z RETURN z, x11`, `8|11|`},
		{"reduce", wide + `UNWIND [reduce(s = x2, y IN [x3, x4] | s + y)] AS z RETURN z`, `9|`},
		{"count subquery", wide + `UNWIND [COUNT { MATCH (n:N) WHERE n.k < x4 }] AS z RETURN z, x9`, `4|9|`},
		{"exists filter", wide + `MATCH (n:N) WHERE n.k = x5 AND EXISTS { MATCH (n)-->(m) WHERE m.k = x0 } RETURN n.k, x10`, `5|10|`},
		{"pattern filter", wide + `MATCH (n:N {k: x3}) MATCH (m:N) WHERE (n)-->(m) RETURN n.k, m.k, x11`, `3|4|11|`},
		{"filter on a scan", wide + `MATCH (n:N) WHERE n.k > x4 RETURN n.k, x11`, `5|11|`},
		{"shadowed after WITH", wide + `WITH x11 AS x0, x3 UNWIND [x0 + x3] AS x1 RETURN x0, x1, x3`, `11|14|3|`},
		{"hop", wide + `MATCH (n:N)-[r:T]->(m) WHERE r.w = x2 AND m.k > x1 RETURN n.k, r.w, m.k, x11`, `2|2|3|11|`},
		{"undirected hop", wide + `MATCH (n:N {k: x2})-[r:T]-(m) WHERE r.w = x1 RETURN m.k, startNode(r).k, x11`, `1|1|11|`},
		{"optional hop, found", wide + `MATCH (n:N {k: x1}) OPTIONAL MATCH (n)-[r:T]->(m) RETURN r.w, m.k, x11`, `1|2|11|`},
		{"optional hop, absent", wide + `MATCH (n:N {k: x1}) OPTIONAL MATCH (n)-[r:U]->(m) UNWIND [x11] AS z RETURN r, m, z`, `null|null|11|`},
		{"variable length", wide + `MATCH p = (n:N {k: x0})-[r:T*2..2]->(m) WHERE length(p) = x2 RETURN size(r), m.k, x11`, `2|2|11|`},
		{"arms with relationships", `MATCH ()-[r0:T {w: 0}]->() MATCH ()-[r1:T {w: 1}]->() MATCH (a)-[r2:T {w: 2}]->(b) MATCH ()-[r3:T {w: 3}]-() ` +
			`WITH r0, r1, r2, a, b, r3 LIMIT 1 RETURN r0.w, startNode(r1).k, r2.w, a.k, b.k, endNode(r3).k`, `0|1|2|2|3|4|`},
		{"arms with paths", `MATCH p = (:N {k: 0})-[:T]->() MATCH q = (:N {k: 2})-[:T*2..2]->() MATCH s = (:N {k: 4})-[:T]->() ` +
			`RETURN [n IN nodes(p) | n.k], [n IN nodes(q) | n.k], [n IN nodes(s) | n.k]`, `[0, 1]|[2, 3, 4]|[4, 5]|`},
		{"arms and a filter below", `MATCH (a:N)-[r:T]->() WHERE r.w = 1 MATCH (b:N)-[s:T]->() WHERE s.w = 4 MATCH (c:N) WHERE c.k = a.k + b.k RETURN r.w, s.w, c.k`, `1|4|5|`},
	} {
		t.Run(c.name, func(t *testing.T) {
			for run := range 2 { // the second execution reuses the cached plan
				if got := reuseRows(t, e, c.query, nil); got != c.want {
					t.Errorf("execution %d of %s\n got %s\nwant %s", run+1, c.query, got, c.want)
				}
			}
		})
	}
}

// TestBuildLinear_WideWrites is TestBuildLinear_WideRows for the write operators.
func TestBuildLinear_WideWrites(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, c := range []struct{ name, write, read, want string }{
		{"create a node", wide + `CREATE (:C {v: x3 + x11, w: x0})`, `MATCH (c:C) RETURN c.v, c.w`, `14|0|`},
		{"create a path", wide + `MATCH (n:N {k: x2}) CREATE (n)-[:C {v: x7}]->(c:C {v: n.k + x9}) CREATE (c)-[:C {v: c.v}]->(n)`,
			`MATCH (n)-[r:C]->(c:C)-[s:C]->(n) RETURN n.k, r.v, c.v, s.v`, `2|7|11|11|`},
		{"set a property", wide + `MATCH (n:N {k: x1}) SET n.v = n.k + x10, n.w = x4`, `MATCH (n:N {k: 1}) RETURN n.v, n.w`, `11|4|`},
		{"set a relationship property", wide + `MATCH (n:N {k: x1})-[r:T]->(m) SET r.v = r.w + m.k + x10`, `MATCH ()-[r:T {w: 1}]->() RETURN r.v`, `13|`},
		{"set from a subquery", wide + `MATCH (n:N {k: x1}) SET n.v = COUNT { MATCH (m:N) WHERE m.k < x3 }`, `MATCH (n:N {k: 1}) RETURN n.v`, `3|`},
		{"labels and removals", wide + `MATCH (n:N {k: x5}) SET n:L SET n.v = x11 REMOVE n.k REMOVE n:N`, `MATCH (n:L) RETURN labels(n), n.v, n.k`, `["L"]|11|null|`},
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

// TestBuildLinear_ConcurrentExecutions executes one cached plan from several
// goroutines, each with a parameter of its own: each execution builds its own
// operators and column maps.
func TestBuildLinear_ConcurrentExecutions(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := linearEngine(t)
	const query = wide + `MATCH (n:N)-[r:T]->(m) WHERE n.k = $k AND r.w < x11 MATCH ()-[s:T]->() WHERE s.w = r.w UNWIND [s.w + x10] AS z RETURN n.k, m.k, z`
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				res, err := e.Run(context.Background(), query, map[string]expr.Value{"k": expr.IntegerValue(g)})
				if err != nil {
					t.Errorf("k=%d: %v", g, err)
					return
				}
				rows := 0
				for res.Next() {
					rows++
					got := fmt.Sprint(res.ValueAt(0), res.ValueAt(1), res.ValueAt(2))
					if want := fmt.Sprint(expr.IntegerValue(g), expr.IntegerValue((g+1)%6), expr.IntegerValue(g+10)); got != want {
						t.Errorf("k=%d: row %s, want %s", g, got, want)
					}
				}
				if err := res.Err(); err != nil || rows != 1 {
					t.Errorf("k=%d: %d rows, error %v; want one row", g, rows, err)
				}
				if err := res.Close(); err != nil {
					t.Errorf("k=%d: close: %v", g, err)
				}
			}
		}()
	}
	wg.Wait()
}
