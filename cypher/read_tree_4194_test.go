package cypher

// read_tree_4194_test.go — the operators of a cached read statement are built once and used
// again (rmp #4194, docs/design-plan-reuse.md section 9).
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"
	"weak"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/planseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

const people4194 = 200 // more than a numeric seek asks of its label

// seed4194 makes people with an index on a string and on a number, and two relationships from
// each. Every fifth one is no :Vip.
func seed4194(t testing.TB) *Engine {
	t.Helper()
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{})
	for _, q := range []string{
		"CREATE INDEX p_name FOR (p:Person) ON (p.name)",
		"CREATE INDEX p_id FOR (p:Person) ON (p.id)",
		fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:Person {id: i, name: 'n' + i, age: i %% 40, big: 'text ' + i})", people4194-1),
		"MATCH (p:Person) WHERE p.id % 5 <> 0 SET p:Vip",
		fmt.Sprintf("MATCH (a:Person) UNWIND [1, 2] AS d MATCH (b:Person {id: (a.id + d) %% %d}) CREATE (a)-[:KNOWS]->(b)", people4194),
	} {
		mustRun4194(t, e, q)
	}
	return e
}

func mustRun4194(t testing.TB, e *Engine, q string) {
	t.Helper()
	if _, err := rows4171(t.Context(), e, q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// shapes4194 are the statements that kept trees serve. Each takes $n, a name, and $i, a number
// that is not negative, or a part of them.
var shapes4194 = []string{
	"RETURN 1 AS x",
	"RETURN $i AS x, $n AS y",
	"MATCH (p:Person {name: $n}) RETURN p.age AS a",
	"MATCH (p:Person {name: $n}) RETURN p.age AS a, p.id AS i, p.missing AS m",
	"MATCH (p:Person {name: $n}) RETURN p",
	"MATCH (p:Person {id: $i}) RETURN p.name AS n",
	"MATCH (p:Person {id: $i}) RETURN p, p.age AS a",
	"MATCH (p:Person {name: $n})-[:KNOWS]->(f) RETURN f.name AS n",
	"MATCH (p:Person {id: $i})-[:KNOWS]->(f) RETURN p.name AS p, f.name AS n",
	"MATCH (p:Person {id: $i})-[r:KNOWS]->(f:Vip) RETURN f.name AS n, f",
	"MATCH (p:Person {id: $i})<-[:KNOWS]-(f:Person) RETURN f.id AS i",
	"MATCH (p:Person {id: $i})-[:KNOWS]-(f:Vip) RETURN f.id AS i",
	"MATCH (p:Person {name: $n})-[:KNOWS]->(f)-[:KNOWS]->(g:Vip) RETURN f.id AS f, g.id AS g",
	"MATCH (p:Person {id: $i})-[:KNOWS]->(f) WHERE f.age > $i RETURN f.age AS a",
	"MATCH (p:Person {id: $i})-[:KNOWS]->(f) WHERE f.age > $i OR f.name = $n RETURN f.name AS n",
	"MATCH (p:Person {id: $i})-[:KNOWS]->(f) WHERE p.age < f.age AND f:Vip RETURN f.name AS n",

	// rmp #4212: values that are computed.
	"RETURN 1 + 1 AS x",
	"RETURN size($n) + $i AS x, toUpper($n) AS y, [$i, $n, null] AS l, $i IN [1, 7, 14] AS e, $n STARTS WITH 'n1' AS s",
	"MATCH (p:Person {id: $i}) RETURN p.age + 1 AS a",
	"MATCH (p:Person {name: $n}) RETURN p.id AS i, p.name AS n, size(p.big) AS s",
	"MATCH (p:Person {id: $i})-[:KNOWS]->(f) RETURN coalesce(f.missing, $n + f.name) AS c, f.age * -$i AS a, NOT f.age > p.age OR f.missing IS NULL AS b",
	// Filters over a prefix and a list.
	"MATCH (p:Person {id: $i})-[:KNOWS]->(f) WHERE f.name STARTS WITH $n RETURN f.id AS i",
	"MATCH (p:Person {id: $i})-[:KNOWS]->(f) WHERE f.age IN [$i, 1, 2, 9, 16] OR f.name IN ['n8', $n] RETURN f.id AS i",
	// LIMIT and SKIP.
	"MATCH (p:Person {id: $i}) RETURN p.age AS a LIMIT 1",
	"MATCH (p:Person {id: $i})-[:KNOWS]-(f) RETURN f.name AS n, f LIMIT 2",
	"MATCH (p:Person {id: $i})-[:KNOWS]-(f) RETURN f.age + 1 AS a SKIP 1 LIMIT 2",
	"MATCH (p:Person {name: 'n3'})-[:KNOWS]-(x)-[:KNOWS]-(y)-[:KNOWS]-(f) RETURN f.name AS n, $n AS m SKIP $i LIMIT $i",
	// ORDER BY.
	"MATCH (p:Person {name: $n})-[:KNOWS]-(f) RETURN f.name AS n, f.age AS a ORDER BY n DESC",
	"MATCH (p:Person {id: $i})-[:KNOWS]-(f) RETURN f ORDER BY f.age % 3, size(f.name) + $i, f.name",
	"MATCH (p:Person {id: $i})-[:KNOWS]-(f) RETURN f.name AS n ORDER BY f.age DESC, n SKIP 1",
	"MATCH (p:Person {name: 'n5'})-[:KNOWS]-(x)-[:KNOWS]-(y)-[:KNOWS]-(f) RETURN f.name AS n, $n AS m ORDER BY f.age % 4, n SKIP 2 LIMIT $i",
	"MATCH (p:Person {name: 'n5'})-[:KNOWS]-(x)-[:KNOWS]-(y)-[:KNOWS]-(f) RETURN f.name AS n, $n AS m ORDER BY f.age LIMIT 3",
	"MATCH (p:Person {id: $i})-[:KNOWS]-(f) RETURN f.name AS n, $n AS m ORDER BY f.age, n",
	// Aggregates.
	"MATCH (p:Person {id: $i})-[:KNOWS]-(f) RETURN max($n) AS h, min(f.name) AS l",
	"MATCH (p:Person {id: $i})-[:KNOWS]-(f) RETURN f.age % 3 AS k, max($n) AS h ORDER BY k",
	"MATCH (p:Person {id: $i}) RETURN count(p) AS c",
	"MATCH (p:Person {id: $i})-[:KNOWS]-(f:Vip) RETURN count(*) AS c",
	"MATCH (p:Person {id: $i})-[:KNOWS]-(f) RETURN count(f) AS c, sum(f.age) AS s, avg(f.age) AS v, min(f.name) AS l, max(f.age + $i) AS h",
	"MATCH (p:Person {id: $i})-[:KNOWS]-(x)-[:KNOWS]-(f) RETURN f.age % 3 AS k, count(*) AS c, collect(f.name) AS l, count(DISTINCT f.name) AS d ORDER BY k",
	"MATCH (p:Person {name: $n})-[:KNOWS]-(x)-[:KNOWS]-(f) RETURN p.name AS p, collect(DISTINCT f.age) AS l, count(*) + $i AS c",
	"MATCH (p:Person {id: $i})-[:KNOWS]-(f) RETURN f.age AS a, count(*) AS c ORDER BY c DESC, a LIMIT 2",
	// UNWIND.
	"UNWIND [$i, $n, 1, null] AS x RETURN x",
	"MATCH (p:Person {id: $i}) UNWIND [p.name, p.age, $n] AS x RETURN x, p.id AS i",
	"MATCH (p:Person {name: $n}) UNWIND split(p.big, ' ') AS x RETURN x ORDER BY x",
	"MATCH (p:Person {name: $n})-[:KNOWS]-(f) UNWIND [f.age, $i] AS x RETURN count(x) AS c, max(x) AS m, f.id AS i LIMIT 3",
	// OPTIONAL MATCH.
	"MATCH (p:Person {id: $i}) OPTIONAL MATCH (p)-[:KNOWS]->(f:Vip) RETURN p.name AS p, f.name AS n, f",
	"MATCH (p:Person {id: $i})-[:KNOWS]->(f) OPTIONAL MATCH (f)-[:KNOWS]->(g) WHERE g.age > $i AND g:Vip RETURN f.id AS f, g.id AS g ORDER BY f, g",
	"MATCH (p:Person {id: $i}) OPTIONAL MATCH (p)-[:LIKES]->(f) RETURN p.name AS p, f.name AS f, count(*) + 1 AS c",
	"MATCH (p:Person {id: $i}) OPTIONAL MATCH (p)-[:KNOWS]->(f) RETURN p.name AS p, collect(f.name) AS l",
	"MATCH (p:Person {id: $i})-[:KNOWS]->(q) OPTIONAL MATCH (q)-[:KNOWS]->(f) OPTIONAL MATCH (f)-[:KNOWS]->(g:Vip) RETURN f.id AS f, g.name AS g LIMIT 3",
}

// notKept4194 are statements next to those, which must be built each time.
var notKept4194 = []string{
	"RETURN rand() AS x",
	"RETURN timestamp() AS x",
	"MATCH (p:Person {id: $i}) RETURN DISTINCT p.age AS a",
	"MATCH (p:Person {id: $i})-[r:KNOWS]->(f) RETURN r",
	"MATCH (p:Person {id: $i})-[:KNOWS*1..2]->(f) RETURN f.id AS i",
	"MATCH q = (p:Person {id: $i})-[:KNOWS]->(f) RETURN q",
	"MATCH (p:Person {id: $i}) WHERE EXISTS { (p)-[:KNOWS]->() } RETURN p.id AS i",
	"MATCH (p:Person) RETURN p.id AS i",
	"MATCH (p:Person {id: $i}) USING INDEX p:Person(id) RETURN p.age AS a",
	"MATCH (p:Person {id: $i}) RETURN p.age AS a UNION ALL MATCH (p:Person {name: $n}) RETURN p.age AS a",
	"RETURN date() AS x",
	"RETURN date($d) AS x",
	"RETURN 'a' =~ $n AS x",
	"RETURN CASE WHEN $i > 7 THEN 1 ELSE 2 END AS x",
	"RETURN [x IN [1, 2] WHERE x < $i | x] AS l",
	"MATCH (p:Person {id: $i})-[:KNOWS]->(f) RETURN f, count(*) AS c",
	"MATCH (p:Person {id: $i})-[:KNOWS]->(f) RETURN collect(f) AS l",
	"MATCH (p:Person {id: $i})-[:KNOWS]->(f) RETURN percentileCont(f.age, 0.5) AS m",
	"MATCH (p:Person {id: $i})-[r:KNOWS]->(f) RETURN r.since AS s",
	"MATCH (p:Person {id: $i})-[:KNOWS]->(f) WHERE NOT f.age = $i RETURN f.id AS i",
	"MATCH (p:Person {id: $i})-[:KNOWS]->(f) WHERE f.id IN $l RETURN f.id AS i",
	"MATCH (p:Person) WHERE p.id IN [$i, 1] RETURN p.id AS i",
	"MATCH (p:Person) WHERE p.id = $i AND p.age > 3 RETURN p.id AS i",
	"MATCH (p:Person {id: $i}) RETURN p.age AS a LIMIT 1 + 1",
	"MATCH (p:Person {id: $i}) WITH p.age AS a RETURN a",
	"MATCH (p:Person {id: $i}) RETURN [(p)-[:KNOWS]->(f) | f.name] AS l",
	"MATCH (p:Person {id: $i}) OPTIONAL MATCH (g:Person {id: 3}) RETURN g.name AS n",
}

func params4194(i int) map[string]expr.Value {
	return map[string]expr.Value{
		"i": expr.IntegerValue(i), "n": expr.StringValue(fmt.Sprintf("n%d", i)),
		"d": expr.StringValue("2020-01-02"), "l": expr.ListValue{expr.IntegerValue(i + 1)},
	}
}

// answer4194 returns the rows of res as text, or its error.
func answer4194(res *Result, err error) string {
	if err != nil {
		return err.Error()
	}
	rows := []string{}
	for res.Next() {
		row := make([]string, 0, len(res.Columns()))
		for c := range res.Columns() {
			row = append(row, fmt.Sprintf("%#v", res.ValueAt(c)))
		}
		rows = append(rows, strings.Join(row, " "))
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		return err.Error()
	}
	return strings.Join(rows, "\n")
}

// entry4194 returns the cache entry of q.
func entry4194(t testing.TB, e *Engine, q string) *planCacheEntry {
	t.Helper()
	entry, _, err := e.parseAndAnalyseContext(t.Context(), q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return entry
}

// idle4194 returns an idle tree of entry, or nil. It takes the tree out of its pool.
func idle4194(entry *planCacheEntry) *readTree {
	if entry.trees == nil {
		return nil
	}
	for m := range entry.trees.pools {
		for k := range entry.trees.pools[m] {
			if t, ok := entry.trees.pools[m][k].Get().(*readTree); ok {
				return t
			}
		}
	}
	return nil
}

// needKeptTrees skips a test that needs a statement to keep its operators. The invariant build wraps
// every operator to check its rows, and readTree.judge keeps no wrapped one: every statement is built.
func needKeptTrees(t *testing.T) {
	t.Helper()
	if invariantsOn {
		t.Skip("the invariant build keeps no operator tree")
	}
}

// TestTreesOfShapes_4194: a tree of each admitted statement is kept and used again, with the rows of
// a new build, and none of any other. The engine checks itself as well.
func TestTreesOfShapes_4194(t *testing.T) {
	testfw.Begin(t)
	needKeptTrees(t)
	e := seed4194(t)
	e.checkTrees = true
	for _, streamed := range []bool{false, true} {
		run := e.Run
		if streamed {
			run = e.RunStreamed
		}
		e.ClearPlanCache() // idle4194 would find the trees of the pass before, which this one cannot use
		for _, q := range slices.Concat(shapes4194, notKept4194) {
			admitted := slices.Contains(shapes4194, q)
			used := false
			for round := range 12 {
				i := round * 7 % people4194
				entry := entry4194(t, e, q)
				before := idle4194(entry)
				var bound time.Time
				if before != nil {
					bound = before.now.now
					before.home.Put(before)
				}
				checks := planseam.KeptTreeChecks.Load()
				got := answer4194(run(t.Context(), q, params4194(i)))
				if admitted && planseam.KeptTreeChecks.Load() == checks {
					t.Fatalf("%s: no kept tree served it", q)
				}
				e.disableTreesForTest = true
				want := answer4194(run(t.Context(), q, params4194(i)))
				e.disableTreesForTest = false
				if admitted && got != want {
					t.Fatalf("streamed %v, %s with %d:\n%s\na new build gives\n%s", streamed, q, i, got, want)
				}
				// The pool may lose a tree, above all under the race detector.
				used = used || before != nil && before.now.now != bound
			}
			if used != admitted {
				t.Errorf("streamed %v, %s: a tree was used twice: %v, want %v", streamed, q, used, admitted)
				t.Logf("the plan is admitted: %v", entry4194(t, e, q).trees != nil)
			}
		}
	}
}

// TestKindsOfTheSeek_4194: the kind of the value decides the leaf. A value that no index serves, null
// among them, is answered by a new build, and leaves the kept trees right.
func TestKindsOfTheSeek_4194(t *testing.T) {
	testfw.Begin(t)
	e := seed4194(t)
	e.checkTrees = true
	values := []expr.Value{
		expr.StringValue("n7"), expr.IntegerValue(7), expr.FloatValue(7), expr.FloatValue(7.5), expr.Null, expr.BoolValue(true),
		expr.IntegerValue(1 << 53), expr.StringValue(""), expr.IntegerValue(-1), expr.StringValue("n8"), expr.IntegerValue(8),
	}
	for _, q := range []string{
		"MATCH (p:Person {name: $v}) RETURN p.age AS a",
		"MATCH (p:Person {id: $v}) RETURN p.age AS a",
		"MATCH (p:Person {id: 7})-[:KNOWS]->(f) WHERE f.age > $v RETURN f.age AS a",
		"MATCH (p:Person {id: 7})-[:KNOWS]->(f) WHERE f.name = $v OR f.age = $v RETURN f.age AS a",
	} {
		for round := range 3 {
			for _, v := range values {
				if round == 1 && expr.IsNull(v) {
					e.ClearPlanCache() // the next tree is built for null, whose filter has no typed form
				}
				p := map[string]expr.Value{"v": v}
				got := answer4194(e.Run(t.Context(), q, p))
				e.disableTreesForTest = true
				want := answer4194(e.Run(t.Context(), q, p))
				e.disableTreesForTest = false
				if got != want {
					t.Fatalf("%s with %v: %q, want %q", q, v, got, want)
				}
			}
		}
	}
}

// TestTreeHistories_4194 runs random statements between writes, deletes, changes of labels and of
// indexes, now and at older snapshots, and compares them with new builds at the same snapshot.
func TestTreeHistories_4194(t *testing.T) {
	env := testfw.Begin(t)
	needKeptTrees(t)
	e := seed4194(t)
	rnd := env.Rand()
	var olds []*ExplicitTx
	defer func() {
		for _, tx := range olds {
			_ = tx.Rollback()
		}
	}()
	compared, kept := 0, 0
	compare := func(what string, run func(string, map[string]expr.Value) (*Result, error)) {
		t.Helper()
		q, p := shapes4194[rnd.IntN(len(shapes4194))], params4194(rnd.IntN(people4194+10))
		got := answer4194(run(q, p))
		e.disableTreesForTest = true
		want := answer4194(run(q, p))
		e.disableTreesForTest = false
		if got != want {
			t.Fatalf("%s: %s with %v:\n%s\na new build gives\n%s", what, q, p, got, want)
		}
		compared++
		if tree := idle4194(entry4194(t, e, q)); tree != nil {
			kept++
			tree.home.Put(tree)
		}
	}
	for step := range 600 {
		switch id := rnd.IntN(people4194); rnd.IntN(16) {
		case 0:
			mustRun4194(t, e, fmt.Sprintf("MATCH (p:Person {id: %d}) SET p.name = 'n%d', p.age = %d", id, rnd.IntN(people4194), rnd.IntN(40)))
		case 1:
			mustRun4194(t, e, fmt.Sprintf("MATCH (p:Person {id: %d}) REMOVE p:Vip", id))
		case 2:
			mustRun4194(t, e, fmt.Sprintf("MATCH (p:Person {id: %d}) SET p:Vip, p.id = %d", id, rnd.IntN(people4194)))
		case 3:
			mustRun4194(t, e, fmt.Sprintf("MATCH (p:Person {id: %d}) DETACH DELETE p", id))
			mustRun4194(t, e, fmt.Sprintf("MATCH (f:Person {id: %d}) CREATE (:Person:Vip {id: %d, name: 'n%d', age: 1})-[:KNOWS]->(f)", rnd.IntN(people4194), id, id))
		case 4:
			if len(olds) == 3 {
				if err := olds[0].Rollback(); err != nil {
					t.Fatal(err)
				}
				olds = olds[1:]
			}
			tx, err := e.BeginReadTx(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			olds = append(olds, tx)
		case 5:
			if step%5 != 0 || len(olds) != 0 { // a change of an index waits for the old snapshots
				break
			}
			name, key := "p_id", "id"
			if rnd.IntN(2) == 0 {
				name, key = "p_name", "name"
			}
			mustRun4194(t, e, "DROP INDEX "+name)
			compare("without the index", func(q string, p map[string]expr.Value) (*Result, error) { return e.Run(t.Context(), q, p) })
			mustRun4194(t, e, fmt.Sprintf("CREATE INDEX %s FOR (p:Person) ON (p.%s)", name, key))
		}
		compare("now", func(q string, p map[string]expr.Value) (*Result, error) { return e.Run(t.Context(), q, p) })
		compare("now, streamed", func(q string, p map[string]expr.Value) (*Result, error) { return e.RunStreamed(t.Context(), q, p) })
		for _, tx := range olds {
			compare("at an older snapshot", tx.Exec)
		}
	}
	if kept < compared/3 {
		t.Errorf("a tree was at hand after %d of %d statements: the comparison says little", kept, compared)
	}
}

// TestTreeOfAnOldCatalogue_4194: an execution may still hold the cache entry of before a change of the
// indexes. It must not use a tree of that entry.
func TestTreeOfAnOldCatalogue_4194(t *testing.T) {
	testfw.Begin(t)
	needKeptTrees(t)
	e := seed4194(t)
	const q = "MATCH (p:Person {name: $n}) RETURN p.age AS a"
	entry := entry4194(t, e, q)
	var old *readTree
	for range 50 { // the pool may lose one
		answer4194(e.Run(t.Context(), q, params4194(7)))
		if old = idle4194(entry); old != nil {
			break
		}
	}
	if old == nil {
		t.Fatal("no tree is kept")
	}
	mustRun4194(t, e, "DROP INDEX p_name")
	old.home.Put(old)
	life := stmtLife{g: e.g}
	life.own(e.g.BeginReadRevocable())
	defer life.release()
	tree, err := e.treeFor(t.Context(), entry, params4194(7), startOf(), false, &life, nil)
	if err != nil || tree != nil {
		t.Errorf("the entry without its index gives the tree %p (%v), want none", tree, err)
	}
}

// TestCountsOfATree_4212: a kept tree takes the counts of each execution, and a value that is no
// count is refused with the error of a new build. The next execution is right again.
func TestCountsOfATree_4212(t *testing.T) {
	testfw.Begin(t)
	needKeptTrees(t)
	e := seed4194(t)
	e.checkTrees = true
	const people = "MATCH (p:Person {name: 'n3'})-[:KNOWS]-(x)-[:KNOWS]-(y)-[:KNOWS]-(f) RETURN f.name AS n "
	counts := []expr.Value{
		expr.IntegerValue(2), expr.IntegerValue(0), expr.IntegerValue(5), expr.IntegerValue(-1), expr.FloatValue(1), expr.Null,
		expr.StringValue("1"), expr.IntegerValue(1), expr.IntegerValue(1 << 62), expr.IntegerValue(3),
	}
	for _, q := range []string{
		people + "LIMIT $k", people + "SKIP $k", people + "SKIP $j LIMIT $k", people + "ORDER BY n LIMIT $k", people + "ORDER BY n SKIP $k",
		people + "ORDER BY n SKIP $j LIMIT $k", people + "ORDER BY n SKIP $k LIMIT 2", people + "ORDER BY n SKIP 1 LIMIT $k",
	} {
		used := planseam.KeptTreeChecks.Load()
		for _, k := range counts {
			for _, j := range []expr.Value{expr.IntegerValue(1), expr.IntegerValue(4), expr.StringValue("x")} {
				p := map[string]expr.Value{"k": k, "j": j}
				got := answer4194(e.Run(t.Context(), q, p))
				e.disableTreesForTest = true
				want := answer4194(e.Run(t.Context(), q, p))
				e.disableTreesForTest = false
				if got != want {
					t.Fatalf("%s with %v:\n%s\na new build gives\n%s", q, p, got, want)
				}
			}
		}
		if planseam.KeptTreeChecks.Load() == used {
			t.Errorf("%s: no kept tree served it", q)
		}
	}
}

// TestLastRowBelowALimit_4212: the row that a caller holds after the end of a statement is that of
// the projection, which the LIMIT only hands on. The next use of the tree must not write into it.
func TestLastRowBelowALimit_4212(t *testing.T) {
	testfw.Begin(t)
	e := seed4194(t)
	for _, q := range []string{
		"MATCH (p:Person {name: $n}) RETURN p.age + 0 AS a, p.name AS n LIMIT 1",
		"MATCH (p:Person {name: $n}) RETURN p.age + 0 AS a, p.name AS n SKIP 0 LIMIT 5",
		"MATCH (p:Person {name: $n}) RETURN p.age + 0 AS a, p.name AS n ORDER BY a LIMIT 5",
	} {
		for i := 1; i < 20; i++ {
			res, err := e.RunStreamed(t.Context(), q, params4194(i))
			if err != nil || !res.Next() {
				t.Fatalf("%s: no row (%v)", q, err)
			}
			row := fmt.Sprintf("%#v %#v", res.ValueAt(0), res.ValueAt(1))
			if res.Next() || res.Err() != nil {
				t.Fatalf("%s: a second row, or %v", q, res.Err())
			}
			_ = answer4194(e.RunStreamed(t.Context(), q, params4194(i+20)))
			if got := fmt.Sprintf("%#v %#v", res.ValueAt(0), res.ValueAt(1)); got != row {
				t.Errorf("%s: the last row became %s after another statement, it was %s", q, got, row)
			}
			_ = res.Close()
		}
	}
}

// TestAccountedTreesApart_4212: a tree built for a statement without a memory account has operators
// that charge none, so a statement with one does not use it.
func TestAccountedTreesApart_4212(t *testing.T) {
	testfw.Begin(t)
	needKeptTrees(t)
	e := seed4194(t)
	pool := memtrack.NewPool(64 << 20)
	const q = "MATCH (p:Person {id: $i})-[:KNOWS]-(f) RETURN collect(f.big) AS l"
	entry := entry4194(t, e, q)
	run := func(accounted bool) *readTree {
		t.Helper()
		life := &stmtLife{g: e.g}
		life.own(e.g.BeginReadRevocable())
		defer life.release()
		ctx := t.Context()
		var mem *memtrack.Stmt
		if accounted {
			var err error
			if ctx, mem, err = pool.Begin(ctx, 0, 0, 0); err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = mem.Finish() }()
		}
		tree, err := e.treeFor(ctx, entry, params4194(7), startOf(), false, life, mem)
		if err != nil || tree == nil {
			t.Fatalf("no tree (%v)", err)
		}
		if tree.accounted != accounted {
			t.Fatalf("a tree of a statement with an account: %v, want %v", tree.accounted, accounted)
		}
		if _, err := treeRows(life.ctx, tree.op, tree.cols); err != nil {
			t.Fatal(err)
		}
		life.endTree(true)
		return tree
	}
	for _, accounted := range []bool{false, true, true, false, true} {
		run(accounted)
	}
}

// panicSource4194 is a view that breaks in the middle of a statement.
type panicSource4194 struct{ exec.PagedSource }

func (panicSource4194) PagedSnapshot() mvcc.Snapshot { panic("a read that panics") }

// TestOnlyACleanEndKeepsATree_4194 ends streamed statements in every way. A tree that is given back is
// empty; one that is not still holds its source.
func TestOnlyACleanEndKeepsATree_4194(t *testing.T) {
	testfw.Begin(t)
	needKeptTrees(t)
	e := seed4194(t)
	broken := errors.New("a read that fails")
	const q = "MATCH (p:Person {id: $i})-[:KNOWS]->(f) RETURN f.id AS i, f.name AS n"
	for _, tc := range []struct {
		name string
		kept bool
		end  func(res *Result, cancel context.CancelFunc)
	}{
		{"every row", true, func(res *Result, _ context.CancelFunc) {
			for res.Next() { // drains
			}
		}},
		{"close after a row", false, func(res *Result, _ context.CancelFunc) { _ = res.Close() }},
		{"cancelled", false, func(res *Result, cancel context.CancelFunc) {
			cancel()
			for res.Next() { // drains
			}
		}},
		{"a failed read", false, func(res *Result, _ context.CancelFunc) {
			res.life.pv.PagedReadFailed(broken)
			for res.Next() { // drains
			}
			if !errors.Is(res.Err(), broken) {
				t.Errorf("a failed read ends with %v", res.Err())
			}
		}},
		{"a panic", false, func(res *Result, _ context.CancelFunc) {
			res.life.tree.src.PagedSource = panicSource4194{res.life.tree.src.PagedSource}
			res.life.tree.src.uses.Add(1) // as another source counts: its snapshot is not known
			for res.Next() {              // drains
			}
			if res.Err() == nil {
				t.Error("a panic ends without an error")
			}
		}},
		{"too many rows", false, func(res *Result, _ context.CancelFunc) {
			res.maxRows, res.rowCount = 1, 1
			for res.Next() { // drains
			}
			if !errors.Is(res.Err(), ErrResultRowsExceeded) {
				t.Errorf("the limit ends with %v", res.Err())
			}
		}},
	} {
		for _, first := range []bool{true, false} { // a tree that was just built, and maybe a kept one
			ctx, cancel := context.WithCancel(t.Context())
			res, err := e.RunStreamed(ctx, q, params4194(7))
			if err != nil {
				t.Fatal(err)
			}
			tree := res.life.tree
			if tree == nil {
				t.Fatalf("%s: no tree serves the statement", tc.name)
			}
			if !res.Next() {
				t.Fatalf("%s: no row (%v)", tc.name, res.Err())
			}
			tc.end(res, cancel)
			_ = res.Close()
			cancel()
			if res.life.tree != nil || res.life.ctx != nil {
				t.Errorf("%s: the result still reaches the tree", tc.name)
			}
			if kept := tree.src.PagedSource == nil; kept != tc.kept {
				t.Errorf("%s (first %v): given back: %v, want %v", tc.name, first, kept, tc.kept)
			}
			if got, err := drain4171(e.RunStreamed(t.Context(), q, params4194(9))); err != nil || len(got) != 2 {
				t.Errorf("after %s: %d rows (%v), want 2", tc.name, len(got), err)
			}
		}
	}
}

// TestWhatLeavesATree_4194: the last row and the entity of a statement that ended stay what they are
// while the same tree serves another.
func TestWhatLeavesATree_4194(t *testing.T) {
	testfw.Begin(t)
	e := seed4194(t)
	const q = "MATCH (p:Person {name: $n}) RETURN p, p.age AS a"
	for i := 1; i < 20; i++ {
		res, err := e.RunStreamed(t.Context(), q, params4194(i))
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			res.ReadEntitiesDirectly()
		}
		if !res.Next() {
			t.Fatal(res.Err())
		}
		var held Entity
		var id uint64
		if i%2 == 0 {
			var ok bool
			if held, ok = res.EntityAt(0); !ok {
				t.Fatal("no entity")
			}
			id = held.ID()
		}
		row := fmt.Sprintf("%#v", res.ValueAt(1))
		if res.Next() || res.Err() != nil {
			t.Fatalf("a second row, or %v", res.Err())
		}
		_ = answer4194(e.RunStreamed(t.Context(), q, params4194(i+20)))
		if got := fmt.Sprintf("%#v", res.ValueAt(1)); got != row {
			t.Errorf("the last row became %s after another statement, it was %s", got, row)
		}
		// Without a kept tree (see needKeptTrees) the nodes are of this execution alone.
		if i%2 == 0 && !invariantsOn && held.c.reads != nil {
			t.Error("the entity still reads through the nodes that the tree keeps")
		}
		if i%2 == 0 && held.ID() != id {
			t.Errorf("the entity became %d, it was %d", held.ID(), id)
		}
		_ = res.Close()
	}
}

// TestIdleTreeHoldsNothing_4194: the collector takes what a caller gave to an execution whose tree is
// kept. Weak pointers see through closures.
func TestIdleTreeHoldsNothing_4194(t *testing.T) {
	testfw.Begin(t)
	needKeptTrees(t)
	e := seed4194(t)
	type key struct{}
	pool := memtrack.NewPool(64 << 20)
	for _, q := range shapes4194 {
		for _, streamed := range []bool{false, true} {
			entry, taken, err := e.parseAndAnalyseContext(t.Context(), q) // taken: the literals that left the text
			if err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			// use runs q with a context, a name and a cell of its own, and returns the idle tree.
			use := func() (tree *readTree, ctxs, texts weak.Pointer[[1 << 10]byte], cell weak.Pointer[entityCell]) {
				inCtx, text := new([1 << 10]byte), new([1 << 10]byte)
				copy(text[:], "n7")
				p := params4194(7)
				p["n"] = expr.StringValue(unsafe.String(&text[0], 2)) //nolint:gosec // G103: the string points into text, whose bytes do not change
				p["unread"] = p["n"]
				p = mergeAutoParams(p, taken)
				life := &stmtLife{g: e.g}
				life.own(e.g.BeginReadRevocable())
				defer life.release()
				if entry.trees == nil {
					t.Fatalf("%s: no tree of it is kept", q)
				}
				ctx, mem, err := pool.Begin(context.WithValue(t.Context(), key{}, inCtx), 0, 0, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _, _ = mem.Finish() }()
				tree, err = e.treeFor(ctx, entry, p, startOf(), streamed, life, mem)
				if err != nil || tree == nil {
					t.Fatalf("%s: tree %p (%v)", q, tree, err)
				}
				if _, err := treeRows(life.ctx, tree.op, tree.cols); err != nil {
					t.Fatal(err)
				}
				if len(tree.cells) != 0 {
					cell = weak.Make(tree.cells[0].cell)
				}
				if !tree.keep {
					t.Fatalf("%s: the tree is not kept", q)
				}
				for _, rp := range tree.preds {
					if !constants4194(&rp.tp) {
						t.Errorf("%s: a filter has lost its constant: each row is interpreted", q)
					}
					if n := map[string]expr.Value{"i": expr.Null, "n": expr.Null}; needsConstant4194(&rp.tp) && rp.tp.refresh(n, rp.reg) {
						t.Errorf("%s: a filter takes null for a constant", q)
					}
					if n := map[string]expr.Value{"n": expr.IntegerValue(7)}; rp.tp.op == startsWithOp && rp.tp.refresh(n, rp.reg) {
						t.Errorf("%s: a filter takes a number for a prefix", q)
					}
					_ = rp.tp.refresh(p, rp.reg)
				}
				if _, copied := tree.params["unread"]; copied {
					t.Errorf("%s: the tree takes a parameter that the plan does not read", q)
				}
				if tree.sc.bopts.memStmt != mem || tree.sc.view.Snapshot() != life.snap || tree.view.Snapshot() != life.snap {
					t.Errorf("%s: the tree charges another account or has another snapshot", q)
				}
				for m := tree.sc.bopts.labelMemos; m != nil; m = m.next {
					for id := range uint64(3 * labelMemoFew) { // more than it remembers without a chunk
						m.holds(id)
					}
					if m.more == nil || !m.more.mem.Active() {
						t.Errorf("%s: the label test made no chunk, or charges no account", q)
					}
				}
				life.endTree(true)
				if tree.now.nSites.Load() != 0 || tree.now.delegate != nil {
					t.Errorf("%s: the idle tree keeps the functions of the statement and their values", q)
				}
				if tree.src.PagedSource != nil || tree.sc.bopts.memStmt != nil || len(tree.params) != 0 ||
					tree.sc.view.Snapshot() != nil || tree.view.Snapshot() != nil {
					t.Errorf("%s: the idle tree is not empty", q)
				}
				for m := tree.sc.bopts.labelMemos; m != nil; m = m.next {
					if m.nFew != 0 || m.more != nil {
						t.Errorf("%s: the idle tree remembers labels", q)
					}
				}
				return tree, weak.Make(inCtx), weak.Make(text), cell
			}
			for range 2 { // after the build, and after a use of the tree
				tree, inCtx, text, cell := use()
				for range 20 {
					runtime.GC()
					if inCtx.Value() == nil && text.Value() == nil && cell.Value() == nil {
						break
					}
					time.Sleep(time.Millisecond)
				}
				if inCtx.Value() != nil || text.Value() != nil || cell.Value() != nil {
					t.Errorf("streamed %v, %s: the idle tree holds the context %v, a parameter %v, a cell %v",
						streamed, q, inCtx.Value() != nil, text.Value() != nil, cell.Value() != nil)
				}
				runtime.KeepAlive(tree)
			}
		}
	}
}

// needsConstant4194 reports whether tp compares with a constant, and constants4194 whether each of
// those comparisons has one.
func needsConstant4194(tp *typedPred) bool {
	return tp.kind == typedPredCompare || tp.kind == typedPredIn || slices.ContainsFunc(tp.kids, func(k typedPred) bool { return needsConstant4194(&k) })
}

func constants4194(tp *typedPred) bool {
	return (tp.kind != typedPredCompare || tp.cv != nil) &&
		(tp.kind != typedPredIn || len(tp.vals) != 0 && !slices.Contains(tp.vals, nil)) &&
		!slices.ContainsFunc(tp.kids, func(k typedPred) bool { return !constants4194(&k) })
}

// TestTreesUnderLoad_4194: many goroutines run the same statements, some of which stop early or are
// cancelled, while the plan cache is emptied and an index comes and goes. The data does not change, so
// each answer is known.
func TestTreesUnderLoad_4194(t *testing.T) {
	env := testfw.Begin(t)
	e := seed4194(t)
	want := map[string]string{}
	name := func(q string, i int) string { return fmt.Sprint(q, i) }
	e.disableTreesForTest = true
	for _, q := range shapes4194 {
		for i := range 8 {
			want[name(q, i)] = answer4194(e.Run(t.Context(), q, params4194(i)))
		}
	}
	e.disableTreesForTest = false
	const goroutines, rounds = 64, 40
	done := make(chan struct{})
	var load, side sync.WaitGroup
	side.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
			}
			e.ClearPlanCache()
			mustQuiet4194(t, e, "CREATE INDEX p_age FOR (p:Person) ON (p.age)")
			mustQuiet4194(t, e, "DROP INDEX p_age")
		}
	})
	for range goroutines {
		rnd := env.Fork()
		load.Go(func() { load4194(t, e, rnd, rounds, func(q string, i int) string { return want[name(q, i)] }) })
	}
	load.Wait()
	close(done)
	side.Wait()
}

func mustQuiet4194(t *testing.T, e *Engine, q string) {
	if _, err := rows4171(t.Context(), e, q); err != nil {
		t.Errorf("%s: %v", q, err)
	}
}

func load4194(t *testing.T, e *Engine, rnd *rand.Rand, rounds int, want func(string, int) string) {
	for range rounds {
		q, i := shapes4194[rnd.IntN(len(shapes4194))], rnd.IntN(8)
		switch rnd.IntN(5) {
		case 0, 1:
			if got := answer4194(e.Run(t.Context(), q, params4194(i))); got != want(q, i) {
				t.Errorf("%s with %d:\n%s\nwant\n%s", q, i, got, want(q, i))
			}
		case 2:
			if got := answer4194(e.RunStreamed(t.Context(), q, params4194(i))); got != want(q, i) {
				t.Errorf("streamed, %s with %d:\n%s\nwant\n%s", q, i, got, want(q, i))
			}
		case 3: // stops after a row
			res, err := e.RunStreamed(t.Context(), q, params4194(i))
			if err != nil {
				t.Errorf("%s: %v", q, err)
				continue
			}
			res.Next()
			if err := res.Close(); err != nil {
				t.Errorf("%s: %v", q, err)
			}
		case 4: // cancelled in the middle
			ctx, cancel := context.WithCancel(t.Context())
			if res, err := e.RunStreamed(ctx, q, params4194(i)); err == nil {
				res.Next()
				cancel()
				for res.Next() { // drains
				}
				_ = res.Close()
			}
			cancel()
		}
	}
}

// TestKeptTreesAllocateLess_4194: a statement whose tree is kept allocates less than one that is
// built. A pool that is never used, or a build beside it, fails here.
func TestKeptTreesAllocateLess_4194(t *testing.T) {
	testfw.Begin(t)
	if raceOn {
		t.Skip("the race detector drops trees from the pool and allocates")
	}
	needKeptTrees(t)
	e := seed4194(t)
	for _, q := range []string{
		"RETURN 1 AS x",
		"MATCH (p:Person {name: $n}) RETURN p.age AS a",
		"MATCH (p:Person {id: $i}) RETURN p.age AS a",
		"MATCH (p:Person {name: $n})-[:KNOWS]->(f) RETURN f.name AS n",
		"RETURN size($n) + $i AS x",
		"MATCH (p:Person {id: $i}) RETURN p.age AS a LIMIT 1",
		"MATCH (p:Person {name: $n})-[:KNOWS]->(f) RETURN f.name AS n ORDER BY n",
		"MATCH (p:Person {name: $n})-[:KNOWS]->(f) RETURN f.name AS n ORDER BY n LIMIT 1",
		"MATCH (p:Person {id: $i})-[:KNOWS]->(f) RETURN count(*) AS c",
		"MATCH (p:Person {id: $i})-[:KNOWS]->(f) RETURN f.age AS a, count(*) AS c",
		"MATCH (p:Person {name: $n}) UNWIND [p.age, $i] AS x RETURN x",
		"MATCH (p:Person {id: $i}) OPTIONAL MATCH (p)-[:KNOWS]->(f) RETURN f.name AS n",
	} {
		p := params4194(7)
		allocs := func() float64 {
			run := func() {
				res, err := e.Run(t.Context(), q, p)
				if err != nil {
					t.Fatal(err)
				}
				for res.Next() { // drains
				}
				_ = res.Close()
			}
			run()
			return testing.AllocsPerRun(200, run)
		}
		kept := allocs()
		e.disableTreesForTest = true
		built := allocs()
		e.disableTreesForTest = false
		t.Logf("%s: %.0f allocations with a kept tree, %.0f with a build", q, kept, built)
		if kept > built-4 {
			t.Errorf("%s: %.0f allocations with a kept tree, %.0f with a build", q, kept, built)
		}
	}
}

// notKeptOperators4194 are the operators that no kept tree holds, by the reason. A new operator
// belongs here, unless its whole state ends with Close and Init and the table of
// TestReadTreeFields_4194 says of each field how.
var notKeptOperators4194 = map[string]string{
	"writes, or binds a transaction": `CreateConstraintOp CreateIndexOp CreateNode CreateRelationship
		DeleteNode DeleteRelationship DetachDelete DropConstraintOp DropIndexOp Foreach Merge MergeActions
		MergePattern MergeRelationship RemoveLabels RemoveProperty SetAllProperties SetLabels SetProperty WriteList`,
	"retains rows or groups": `Distinct Eager HashJoin ColumnarHashJoin
		RollUpApply Union NodeIndexAggregation keptRows`,
	"runs workers": "ParallelAggregateScan ParallelCountScan ParallelScanProject",
	"runs a plan for each row": `AntiSemiApply Apply CallSubquery CorrelatedApply IndexNestedLoopJoin
		SemiApply subqueryApply singleRow UnionAll`,
	"copies a value computed from the parameters": `NodeByIndexSeekSet ProcedureCallOp
		DirectedRelationshipIndexSeek DirectedRelationshipIndexSeekByRange DirectedRelationshipTypeScan`,
	"a scan or a search, whose build costs little beside it": `AllNodesCountScan AllNodesScan AllShortestPaths
		ColumnarFilter EntityCheck Expand ExpandIntersect LabelCountScan NodeByLabelScan OptionalExpand PagedAllShortestPaths
		PagedExpandIntersect PagedNodeCount PagedNodeScan PagedRelCount PagedRelListWalk PagedShortestPath
		PagedVarLengthExpand ShortestPath VarLengthExpand`,
	"measures, or holds rows of its own": "profiledOp StaticRows",
}

var keptOperators4194 = []string{
	"SingleRow", "NodeByIndexSeek", "NodeByIndexRangeScan", "PagedExpand", "Filter", "Project", "ColumnarProject",
	"Limit", "ColumnarLimit", "Skip", "Sort", "Top", "EagerAggregation", "GlobalAggregateAdapter", "CountRows", "Unwind",
	"OptionalApply", "Argument",
}

// TestOperatorsAreJudged_4194 reads the source: every type with an Init of an operator is in one of
// the two lists.
func TestOperatorsAreJudged_4194(t *testing.T) {
	testfw.Begin(t)
	judged := map[string]bool{}
	for _, n := range keptOperators4194 {
		judged[n] = true
	}
	for _, names := range notKeptOperators4194 {
		for _, n := range strings.Fields(names) {
			if judged[n] {
				t.Errorf("%s is listed twice", n)
			}
			judged[n] = true
		}
	}
	found := map[string]bool{}
	for _, dir := range []string{".", "exec"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no source in %s (%v)", dir, err)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Recv == nil || fn.Name.Name != "Init" || fn.Type.Results.NumFields() != 1 || fn.Type.Params.NumFields() != 1 {
					continue
				}
				recv := fn.Recv.List[0].Type
				if p, ok := recv.(*ast.StarExpr); ok {
					recv = p.X
				}
				if id, ok := recv.(*ast.Ident); ok {
					found[id.Name] = true
				}
			}
		}
	}
	for n := range found {
		if !judged[n] {
			t.Errorf("the operator %s is in no list: may a kept tree hold it?", n)
		}
	}
	for n := range judged {
		if !found[n] {
			t.Errorf("the operator %s is listed and does not exist", n)
		}
	}
}

// TestReadTreeFields_4194 holds, for every type of which a kept tree has a value, why each field may
// stay from one execution to the next. A new field fails the test until somebody has decided it.
func TestReadTreeFields_4194(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		of     any
		fields map[string]string
	}{
		{exec.SingleRow{}, map[string]string{"set by Init": "ctx done"}},
		{exec.NodeByIndexSeek{}, map[string]string{
			"made again by setLeaf": "idx seek admit residual snap key ctx buf box ids idbuf pos",
		}},
		{exec.NodeByIndexRangeScan{}, map[string]string{
			"made again by setLeaf": "idx labelBM snap ctx iter buf box extra lo hi",
		}},
		{exec.PagedPropIndex{}, map[string]string{
			"constant": "token prop extra entity", "of the tree": "src taker",
		}},
		{exec.Filter{}, map[string]string{
			"constant": "child", "of the tree": "predFn", "set by Init": "ctx", "read by PROFILE only, which keeps no tree": "removed",
		}},
		{exec.PagedExpand{}, map[string]string{
			"constant": "input cfg dir intoCol intoFilter chunkChild", "of the tree": "src dstAdmit",
			"set by Init":                   "ctx types noType inputRow active emitted cRow cScratchLen cScanDone ahead",
			"set for each source node":      "intoOn intoDst srcVal srcID",
			"given back by Close":           "tc snap intoSeeks intoSeeksRev",
			"dropped by Init and Close":     "far",
			"ids, written before a read":    "pull outBuf",
			"cells never written twice":     "box",
			"PROFILE only":                  "slots rejected",
			"nil, as no chunk is asked for": "cScratch",
		}},
		{exec.Project{}, map[string]string{
			"constant": "child estimateValue items maxRowBytes", "of the tree": "rowBinder itemEval reads",
			"set by Init": "ctx", "left to the reader by giveRow": "outBuf inputRow",
		}},
		{exec.ColumnarProject{}, map[string]string{
			"constant": "chunkChild Project estimateBoxedValue chunkMaxRowBytes chunkValueOverhead", "of the tree": "fillers chunkFillers",
			"set by Init": "scratchPos scratchLen scratchErr scratchLast engaged", "given back by Close": "scratch",
		}},
		{exec.Limit{}, map[string]string{"constant": "child", "set by Init": "ctx emitted", "set by setLeaf": "n"}},
		{exec.ColumnarLimit{}, map[string]string{"constant": "Limit chunkChild", "set by Init": "engaged"}},
		{exec.Skip{}, map[string]string{"constant": "child", "set by Init": "ctx skipped", "set by setLeaf": "n"}},
		{exec.Sort{}, map[string]string{
			"constant": "child maxRows keysOnArrival", "of the tree": "keys", "set by Init": "ctx emitIdx sorted",
			"dropped by Close": "rows keyBuf permBuf budget", "set before it is read": "arrivedBytes",
		}},
		{exec.Top{}, map[string]string{
			"constant": "child maxRows", "of the tree": "keys", "set by Init": "ctx emitIdx built", "set by setLeaf": "n",
			"dropped by Close": "rows kvBuf permBuf budget", "entries dropped by Close, the rest set by Init": "h", "a test reads it": "usedHeap",
		}},
		{exec.EagerAggregation{}, map[string]string{
			"constant": "child chunkChild keyCols aggFactories maxGroups", "set by Init": "ctx emitIdx built",
			"dropped by Close": "groups scratch chunkBuckets chunkKeyVals kernels keyBuf order budget",
		}},
		{exec.GlobalAggregateAdapter{}, map[string]string{
			"constant": "child aggFactories", "set by Init": "ctx gotRow exhausted emitted",
		}},
		{exec.CountRows{}, map[string]string{
			"constant": "child", "set by Init": "ctx count emitted counted", "a number, written before it is read": "buf",
		}},
		{exec.Unwind{}, map[string]string{
			"constant": "child elemFn", "of the tree": "listFn", "set by Init": "ctx listIdx closed", "dropped by Close": "curRow curList pull",
		}},
		{exec.OptionalApply{}, map[string]string{
			"constant": "outer inner arg paddedWidth", "set by Init": "ctx pendingInner emittedAny outerEOS", "dropped by Close": "outerRow outBuf pull",
		}},
		{exec.Argument{}, map[string]string{"set by Init": "ctx emitted", "dropped by Close": "outerRow"}},
		{readTree{}, map[string]string{
			"bound and emptied": "sc src now params view", "constant": "op cols index preds cells home epoch keep names accounted filters",
			"made again by setLeaf": "point span", "given their counts by setLeaf": "limit skip top",
		}},
		{readBuildScaffold{}, map[string]string{
			"bound and emptied": "view readCtx", "of the tree": "stmtReg walker labelSrc bopts reg params",
			"nil, or the tree is not kept": "evals",
		}},
		{lpgNodeWalker{}, map[string]string{"of the tree": "g", "constant": "morsel stream"}},
		{lpgLabelResolver{}, map[string]string{"of the tree": "g ctx", "constant": "eng"}},
		{nowAwareRegistry{}, map[string]string{
			"bound and emptied": "delegate foldsBuiltins sites nSites", "bound, two instants": "now tx",
		}},
		{rowBindPlan{}, map[string]string{
			"of the tree": "bopts g", "constant": "rs scalarUse key prog mu nextPending site gated fresh",
		}},
		{projRowBinder{}, map[string]string{
			"of the tree": "bp bopts params reg", "constant": "owned fresh items itemsBuf",
			"given back by ReleaseRow": "pooled ctx bound built",
		}},
		{scalarPropFillItem{}, map[string]string{"of the tree": "g reads", "constant": "eval fused propName nodeCol bound"}},
		{nodeReads{}, map[string]string{
			"of the tree": "ps", "constant": "scanned uses", "given back by ReleaseReads": "own",
		}},
		{rowTypedPredicate{}, map[string]string{
			"set by refresh, emptied by forget": "tp", "of the tree": "bp params reg ps reads", "constant": "expr",
			"begins again with each Init of the scan":                     "scan",
			"empty, or the token of a name, as no condition keeps a memo": "idle own", "a test reads it": "boundEvals",
		}},
		{typedPred{}, map[string]string{
			"set by refresh, emptied by forget": "cv vals set kids",
			"constant":                          "kind varName col walkIdx op prop key rel src labels opVar opProp opCol opWalkIdx opLayout",
			"refused by refresh":                "shift leaf",
		}},
		{nodeLabelMemo{}, map[string]string{
			"of the tree": "ps bopts next", "constant": "labels", "free between two tests": "busy",
			"emptied by restart and idle": "snap few nFew more",
		}},
		{nodeSlot{}, map[string]string{"new for each execution": "cell", "of the tree": "reads", "constant": "bound"}},
		{buildOpts{}, map[string]string{
			"bound and emptied": "memStmt",
			"of the tree":       "nodeResolver subEval patEval queryCtx labelMemos idxSnap tree",
			"options of the engine": `procReg parallelGov maxCollectItems parallelScanThreshold maxResultBytes hashJoinEnabled
				forceColumnarChainDecline indexNestedLoopEnabled rangeSeekEnabled bitmapIntersectEnabled prefixSeekEnabled
				minLabelScanEnabled countMinLabelScanForTest indexSeekEnabled relIndexSeekEnabled expandIntoSeekDisabled
				expandLabelPushEnabled cyclicIntersectEnabled parallelScanEnabled labelCountPushdownDisabled
				relTypeIndexDisabled lazyNodeListsDisabled keptNodesDisabled boundExprDisabled`,
			"facts and memos of the plan": `streamed lazyRoot lazyEntities comparesRows pinnedRead nodeIDCarriers carryNodeIDProj
				keepsRows scalarUseMemo countVarMemo layoutMemo accessMemo minLabelMemo unreadRelMemo unreadRelRoot idListMemo idListRoot
				idElementLists deleteNodeVars seekHint pruneVLE`,
			"read while building only": `writesOf writes built widthHanded planIndex width widthOf edgeVarMeta pathVarMeta
				pathVarChain vleRelMeta scalarCols pendingBindPlans flushing bindSheet bindPlanSlab bindPlanHint bindPlansMade
				seekProbe projAliasScalarCols aggKeyScalarCols expandTripletSeq relCols bsiAggSkip kept`,
			"nil in every admitted plan": `writeUses inTx profiler estimates relResolver writeFallback writeSchema writeDeferred fresh
				scanMem keptMem reorderSwap anchorSwap seekStart hints seekDeclined`,
		}},
	} {
		typ := reflect.TypeOf(tc.of)
		want := map[string]bool{}
		for why, names := range tc.fields {
			for _, n := range strings.Fields(names) {
				if want[n] {
					t.Errorf("%s.%s is listed twice (%s)", typ, n, why)
				}
				want[n] = true
			}
		}
		for i := range typ.NumField() {
			n := typ.Field(i).Name
			if !want[n] {
				t.Errorf("%s.%s is new: what does it hold when a kept tree is used again? (docs/design-plan-reuse.md)", typ, n)
			}
			delete(want, n)
		}
		for n := range want {
			t.Errorf("%s.%s is listed and does not exist", typ, n)
		}
	}
}
