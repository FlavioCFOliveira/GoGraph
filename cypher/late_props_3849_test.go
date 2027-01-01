package cypher_test

// late_props_3849_test.go — rmp #3849: a property map may read a variable that its
// pattern binds later. Writing the pattern in the other order gives the same answer.
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// weightedGraph has two nodes and one relationship each way, each with the k of its
// start as w.
const weightedGraph = "CREATE (a:A {k: 1})-[:R {w: 1}]->(b:B {k: 2}), (b)-[:S {w: 2}]->(a)"

// bothOrders gives want for a statement and for the one with the parts swapped.
func bothOrders(want, late, early string) []scopeCase {
	return []scopeCase{{query: late, want: want}, {query: early, want: want}}
}

func bothFail(err, late, early string) []scopeCase {
	return []scopeCase{{query: late, err: err}, {query: early, err: err}}
}

func TestMatchMapReadsLaterVariable_3849(t *testing.T) {
	testfw.Begin(t).Parallel()
	var cases []scopeCase
	add := func(c []scopeCase) { cases = append(cases, c...) }
	add(bothOrders("2", "MATCH (a {k: b.k}), (b) RETURN count(*)", "MATCH (b), (a {k: b.k}) RETURN count(*)"))
	add(bothOrders("1", "MATCH (a:A {k: b.k - 1, k: 1}), (b) RETURN count(*)", "MATCH (b), (a:A {k: b.k - 1, k: 1}) RETURN count(*)"))
	add(bothOrders("2", "MATCH ({k: b.k}), (b) RETURN count(*)", "MATCH (b), ({k: b.k}) RETURN count(*)"))
	add(bothOrders("2", "MATCH (a {k: b.k}), (b {k: a.k}) RETURN count(*)", "MATCH (b {k: a.k}), (a {k: b.k}) RETURN count(*)"))
	add(bothOrders("2", "MATCH (a {k: length(p) + 1}), p = ()-->() RETURN count(*)", "MATCH p = ()-->(), (a {k: length(p) + 1}) RETURN count(*)"))
	add(bothOrders("2", "MATCH (x:A) MATCH (a {k: b.k}), (b) RETURN count(*)", "MATCH (x:A) MATCH (b), (a {k: b.k}) RETURN count(*)"))
	add(bothOrders("1", "MATCH (x:A) MATCH (x {k: b.k}), (b) RETURN count(*)", "MATCH (x:A) MATCH (b), (x {k: b.k}) RETURN count(*)"))
	// Within one path.
	add(bothOrders("1", "MATCH (a {k: b.k - 1})-->(b) RETURN count(*)", "MATCH (b)<--(a {k: b.k - 1}) RETURN count(*)"))
	add(bothOrders("2", "MATCH (a {k: r.w})-[r]->() RETURN count(*)", "MATCH ()<-[r]-(a {k: r.w}) RETURN count(*)"))
	add(bothOrders("2", "MATCH ({k: r.w})-[r]->() RETURN count(*)", "MATCH ()<-[r]-({k: r.w}) RETURN count(*)"))
	add(bothOrders("2", "MATCH ()-[r {w: a.k}]->()-->(a) RETURN count(*)", "MATCH (a)<--()<-[r {w: a.k}]-() RETURN count(*)"))
	add(bothOrders("2", "MATCH ()-[{w: a.k}]->()-->(a) RETURN count(*)", "MATCH (a)<--()<-[{w: a.k}]-() RETURN count(*)"))
	add(bothOrders("2", "MATCH ()-[*1..1 {w: b.k}]->(), (b) RETURN count(*)", "MATCH (b), ()-[*1..1 {w: b.k}]->() RETURN count(*)"))
	add(bothOrders("1", "MATCH p = (a {k: length(p)})-->() RETURN count(*)", "MATCH p = ()<--(a {k: length(p)}) RETURN count(*)"))
	// The other places a pattern stands in.
	add(bothOrders("2", "OPTIONAL MATCH (a {k: b.k}), (b) RETURN count(a)", "OPTIONAL MATCH (b), (a {k: b.k}) RETURN count(a)"))
	add(bothOrders("2", "MATCH (x:A) OPTIONAL MATCH (a {k: b.k}), (b) RETURN count(a)", "MATCH (x:A) OPTIONAL MATCH (b), (a {k: b.k}) RETURN count(a)"))
	add(bothOrders("0", "MATCH (x:A) OPTIONAL MATCH (a {k: b.k + 5}), (b) RETURN count(b)", "MATCH (x:A) OPTIONAL MATCH (b), (a {k: b.k + 5}) RETURN count(b)"))
	add(bothOrders("1", "MATCH (x:A) OPTIONAL MATCH (x {k: b.k - 1})-->(b) RETURN count(b)", "MATCH (x:A) OPTIONAL MATCH (b)<--(x {k: b.k - 1}) RETURN count(b)"))
	add(bothOrders("2", "RETURN COUNT { MATCH (a {k: b.k}), (b) }", "RETURN COUNT { MATCH (b), (a {k: b.k}) }"))
	add(bothOrders("1", "RETURN COUNT { (a {k: b.k - 1})-->(b) }", "RETURN COUNT { (b)<--(a {k: b.k - 1}) }"))
	add(bothOrders("1", "RETURN COUNT { ({k: b.k - 1})-->(b) }", "RETURN COUNT { (b)<--({k: b.k - 1}) }"))
	add(bothOrders("1", "MATCH (x:A) WHERE EXISTS { (a {k: b.k - 1})-->(b) } RETURN count(*)", "MATCH (x:A) WHERE EXISTS { (b)<--(a {k: b.k - 1}) } RETURN count(*)"))
	add(bothOrders("1", "RETURN size([(a {k: b.k - 1})-->(b) | 1])", "RETURN size([(b)<--(a {k: b.k - 1}) | 1])"))
	add(bothOrders("1", "RETURN size([({k: b.k - 1})-->(b) WHERE b.k = 2 | 1])", "RETURN size([(b)<--({k: b.k - 1}) WHERE b.k = 2 | 1])"))
	add(bothOrders("1", "MATCH (x:A) WHERE size([(a {k: b.k - 1})-->(b) | 1]) = 1 RETURN count(*)", "MATCH (x:A) WHERE size([(b)<--(a {k: b.k - 1}) | 1]) = 1 RETURN count(*)"))
	add(bothOrders("1", "MATCH (x:A) WHERE size([({k: r.w})-[r]->() | 1]) = 2 RETURN count(*)", "MATCH (x:A) WHERE size([()<-[r]-({k: r.w}) | 1]) = 2 RETURN count(*)"))
	add(bothOrders("1", "MATCH (x:A) WHERE size([()-[*1..1 {w: c.k}]->()-->(c) | 1]) = 2 RETURN count(*)", "MATCH (x:A) WHERE size([(c)<--()<-[*1..1 {w: c.k}]-() | 1]) = 2 RETURN count(*)"))
	// Shortest paths, whose relationship map was not read at all.
	add(bothOrders("1", "MATCH p = shortestPath((a {k: b.k - 1})-[*]->(b)) RETURN count(p)", "MATCH p = shortestPath((b)<-[*]-(a {k: b.k - 1})) RETURN count(p)"))
	add(bothOrders("1", "MATCH p = shortestPath((a:A {k: c.k})-[*]->(b:B)), (c) RETURN count(p)", "MATCH (c), p = shortestPath((a:A {k: c.k})-[*]->(b:B)) RETURN count(p)"))
	add(bothOrders("1", "MATCH p = shortestPath((a:A)-[* {w: c.k}]->(b:B)), (c) RETURN count(p)", "MATCH (c), p = shortestPath((a:A)-[* {w: c.k}]->(b:B)) RETURN count(p)"))
	add(bothOrders("0", "MATCH p = shortestPath((a:A)-[* {w: 2}]->(b:B)) RETURN count(p)", "MATCH p = allShortestPaths((a:A)-[* {w: 2}]->(b:B)) RETURN count(p)"))
	add(bothOrders("1", "MATCH p = shortestPath((a:A)-[{w: 1}]->(b:B)) RETURN count(p)", "MATCH p = allShortestPaths((a:A)-[* {w: 1}]->(b:B)) RETURN count(p)"))
	checkCasesOn(t, weightedGraph, cases)
}

// The map of a shortestPath() restricts the search: the path it finds is the shortest
// one whose relationships satisfy the map.
func TestShortestPathMapRestrictsSearch_3849(t *testing.T) {
	testfw.Begin(t).Parallel()
	const graph = "CREATE (a:A)-[:R {w: 1}]->(b:B), (a)-[:R {w: 2}]->(m)-[:R {w: 2}]->(b), (:C {k: 2})"
	checkCasesOn(t, graph, []scopeCase{
		{query: "MATCH p = shortestPath((:A)-[*]->(:B)) RETURN length(p)", want: "1"},
		{query: "MATCH p = shortestPath((:A)-[* {w: 2}]->(:B)) RETURN length(p)", want: "2"},
		{query: "MATCH (a:A), (b:B) MATCH p = shortestPath((a)-[* {w: 2}]->(b)) RETURN length(p)", want: "2"},
		{query: "MATCH (c:C), (a:A), (b:B) MATCH p = shortestPath((a)-[* {w: c.k}]->(b)) RETURN length(p)", want: "2"},
		{query: "MATCH (c:C) MATCH p = shortestPath((:A)-[* {w: c.k}]->(:B)) RETURN length(p)", want: "2"},
		{query: "MATCH p = shortestPath((:A)-[* {w: c.k}]->(:B)), (c:C) RETURN length(p)", want: "2"},
		// A predicate in the WHERE reads the same variables.
		{query: "MATCH (c:C) MATCH p = shortestPath((:A)-[*]->(:B)) WHERE all(r IN relationships(p) WHERE r.w = c.k) RETURN length(p)", want: "2"},
		{query: "MATCH p = shortestPath((:A)-[*]->(:B)), (c:C) WHERE all(r IN relationships(p) WHERE r.w = c.k) RETURN length(p)", want: "2"},
		{query: "MATCH (c:C) OPTIONAL MATCH p = shortestPath((:A)-[* {w: c.k}]->(:B)) RETURN length(p)", want: "2"},
		{query: "MATCH (c:C) OPTIONAL MATCH (m {k: 2}), p = shortestPath((:A)-[* {w: m.k}]->(:B)) RETURN length(p)", want: "2"},
		{query: "MATCH (c:C) OPTIONAL MATCH p = shortestPath((:B)-[*]->(:A)) RETURN length(p)", want: "null"},
		{query: "MATCH (c:C), (b:B) MATCH p = shortestPath((:A)-[* {w: c.k}]->(b)) RETURN length(p)", want: "2"},
		{query: "MATCH (c:C) RETURN COUNT { MATCH p = shortestPath((:A)-[* {w: c.k}]->(:B)) WHERE length(p) = 2 }", want: "1"},
		{query: "MATCH p = shortestPath((:A)-[r:R* {w: 2}]->(:B)) WHERE length(p) > 0 RETURN size(r)", want: "2"},
	})
}

func TestCreateMapReadsLaterVariable_3849(t *testing.T) {
	testfw.Begin(t).Parallel()
	const undefined = "UndefinedVariable"
	var cases []scopeCase
	add := func(c []scopeCase) { cases = append(cases, c...) }
	add(bothOrders("7", "CREATE (a:N {k: b.k}), (b:N {k: 7}) RETURN a.k", "CREATE (b:N {k: 7}), (a:N {k: b.k}) RETURN a.k"))
	add(bothOrders("7", "CREATE (a:N {k: b.k})-[:T]->(b:N {k: 7}) RETURN a.k", "CREATE (b:N {k: 7})<-[:T]-(a:N {k: b.k}) RETURN a.k"))
	add(bothOrders("7", "CREATE (:N)-[r:T {k: c.k}]->(), (c:N {k: 7}) RETURN r.k", "CREATE (c:N {k: 7}), (:N)-[r:T {k: c.k}]->() RETURN r.k"))
	add(bothOrders("7", "CREATE (a:N {k: r.k}), ()-[r:T {k: 7}]->() RETURN a.k", "CREATE ()-[r:T {k: 7}]->(), (a:N {k: r.k}) RETURN a.k"))
	add(bothOrders("1", "CREATE (a:N {k: length(p)}), p = ()-[:T]->() RETURN a.k", "CREATE p = ()-[:T]->(), (a:N {k: length(p)}) RETURN a.k"))
	add(bothOrders("9", "CREATE (a:N {k: b.k + 1}), (b:N {k: c.k + 1}), (c:N {k: 7}) RETURN a.k", "CREATE (c:N {k: 7}), (b:N {k: c.k + 1}), (a:N {k: b.k + 1}) RETURN a.k"))
	add(bothOrders("[7, 8]", "CREATE p = (a:N {k: b.k - 1})-[:T]->(b:N {k: 8}) RETURN [n IN nodes(p) | n.k]", "CREATE (b:N {k: 8}), p = (a:N {k: b.k - 1})-[:T]->(b) RETURN [n IN nodes(p) | n.k]"))
	add(bothFail(undefined, "CREATE (a:N {k: b.k, j: 1}), (b:N {k: a.j, j: 2}) RETURN a.k", "CREATE (b:N {k: a.j, j: 2}), (a:N {k: b.k, j: 1}) RETURN a.k"))
	add(bothFail(undefined, "CREATE (a:N {k: a.j, j: 7}) RETURN a.k", "CREATE (a:N {j: 7, k: a.j}) RETURN a.k"))
	add(bothFail(undefined, "CREATE (a:N {k: r.k})-[r:T {k: 7}]->() RETURN a.k", "CREATE ()<-[r:T {k: 7}]-(a:N {k: r.k}) RETURN a.k"))
	add(bothFail(undefined, "CREATE p = (a:N {k: length(p)})-[:T]->() RETURN a.k", "CREATE p = ()<-[:T]-(a:N {k: length(p)}) RETURN a.k"))
	cases = append(cases, scopeCase{query: "MATCH (a:A) CREATE (b:N {k: a.k})-[:T]->(a) RETURN b.k", want: "1"})

	add(bothOrders("7", "MERGE (a:N {k: b.k})-[:T]->(b:N {k: 7}) RETURN a.k", "MERGE (b:N {k: 7})<-[:T]-(a:N {k: b.k}) RETURN a.k"))
	add(bothOrders("1", "MERGE (a:A {k: b.k - 1})-[:R]->(b:B) RETURN a.k", "MERGE (b:B)<-[:R]-(a:A {k: b.k - 1}) RETURN a.k"))
	add(bothOrders("[7, 7]", "MERGE p = (a:N {k: b.k})-[:T]->(b:N {k: 7}) RETURN [n IN nodes(p) | n.k]", "MERGE p = (b:N {k: 7})<-[:T]-(a:N {k: b.k}) RETURN [n IN nodes(p) | n.k]"))
	add(bothOrders("9", "MERGE (a:N {k: b.k + 1})-[:T]->(b:N {k: c.k + 1})<-[:T]-(c:N {k: 7}) RETURN a.k", "MERGE (c:N {k: 7})-[:T]->(b:N {k: c.k + 1})<-[:T]-(a:N {k: b.k + 1}) RETURN a.k"))
	add(bothFail(undefined, "MERGE (a:N {k: r.k})-[r:T {k: 7}]->(:N) RETURN a.k", "MERGE (:N)<-[r:T {k: 7}]-(a:N {k: r.k}) RETURN a.k"))
	add(bothFail(undefined, "MERGE (a:N {k: a.j, j: 7}) RETURN a.k", "MERGE (a:N {j: 7, k: a.j}) RETURN a.k"))
	checkCasesOn(t, weightedGraph, cases)
}

// An undirected MERGE creates its relationship from left to right, planned from
// either end.
func TestMergeKeepsDirection_3849(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := newEngine3040(t)
	mustRun3040(t, eng, "MERGE (a:N {k: b.k})-[:T]-(b:M {k: 7})")
	if got := singleValue3040(t, eng, "MATCH (:N)-[r:T]->(:M) RETURN count(r) AS c", "c"); got.String() != "1" {
		t.Errorf("%v relationships from the first node to the second, want 1", got)
	}
	mustRun3040(t, eng, "MERGE (a:N {k: b.k})-[:T]-(b:M {k: 7})")
	if got := singleValue3040(t, eng, "MATCH ()-[r:T]->() RETURN count(r) AS c", "c"); got.String() != "1" {
		t.Errorf("%v relationships after a second MERGE, want 1", got)
	}
}

// customRegistry resolves my.fn, and nothing else.
type customRegistry struct{}

func (customRegistry) Resolve(name string) (expr.BuiltinFn, bool) {
	return func(args []expr.Value) (expr.Value, error) { return expr.IntegerValue(7 + len(args)), nil }, name == "my.fn"
}

func TestCustomRegistryFunction_3850(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := cypher.NewEngineWithRegistry(lpgtest.StringFloat64(t), customRegistry{})
	for _, q := range []string{
		"RETURN my.fn() AS x", "RETURN My.Fn() AS x", "WITH 1 AS y WHERE my.fn(y) = 8 RETURN my.fn() AS x",
		"RETURN COLLECT { UNWIND [my.fn()] AS y RETURN y }[0] AS x",
	} {
		if got := singleValue3040(t, eng, q, "x"); got.String() != "7" {
			t.Errorf("%s = %v, want 7", q, got)
		}
	}
	for _, e := range []*cypher.Engine{eng, newEngine3040(t)} {
		if _, _, err := run3040(t, e, "RETURN my.other() AS x"); err == nil {
			t.Error("my.other() was accepted")
		}
	}
	if _, _, err := run3040(t, newEngine3040(t), "RETURN my.fn() AS x"); err == nil {
		t.Error("my.fn() was accepted by an engine without it")
	}
}

func TestOrderBySubqueryBindsAnew_3851(t *testing.T) {
	testfw.Begin(t).Parallel()
	const undefined = "UndefinedVariable"
	checkScopeCases(t, []scopeCase{
		{query: "CALL { MATCH (a) RETURN DISTINCT a.k AS k ORDER BY COUNT { MATCH (a) }, k LIMIT 1 } RETURN k", want: "1"},
		{query: "CALL { MATCH (a) RETURN DISTINCT a.k AS k ORDER BY COUNT { MATCH (a) WHERE a.k <= k } DESC LIMIT 1 } RETURN k", want: "2"},
		{query: "CALL { MATCH (a) RETURN a.k AS k, count(*) AS n ORDER BY COUNT { MATCH (a) WHERE a.k <= k } DESC LIMIT 1 } RETURN k", want: "2"},
		{query: "MATCH (a) WITH DISTINCT a.k AS k ORDER BY COUNT { MATCH (a) WHERE a.k <= k } DESC RETURN collect(k)", want: "[2, 1]"},
		{query: "MATCH (a) WITH a.k AS k, count(*) AS n ORDER BY COUNT { MATCH (a) WHERE a.k <= k } DESC RETURN collect(k)", want: "[2, 1]"},
		{query: "MATCH ()-[a]->() WITH DISTINCT type(a) AS t ORDER BY COUNT { MATCH (a) }, t RETURN collect(t)", want: `["R", "S"]`},
		{query: "MATCH (a) WITH DISTINCT a ORDER BY size([(a)-[:R]->(b) | b]) DESC RETURN collect(a.k)", want: "[1, 2]"},
		{query: "MATCH (a) WITH DISTINCT a.k AS k ORDER BY size([(a)-->(b) WHERE b.k = k | b]), k DESC RETURN collect(k)", want: "[2, 1]"},
		// Not collapsed: the subquery reads the variable of the clause.
		{query: "MATCH (a) WITH a.k AS k ORDER BY COUNT { MATCH (a)-[:R]->() } DESC RETURN collect(k)", want: "[1, 2]"},
		{query: "MATCH (a) RETURN DISTINCT a.k AS k ORDER BY COUNT { MATCH (x) WHERE x.k = a.k }", err: undefined},
		{query: "MATCH (a) RETURN DISTINCT a.k AS k ORDER BY COUNT { MATCH (x) WHERE x.k = k }, a.j", err: undefined},
		{query: "MATCH (a) RETURN a.k AS k, count(*) AS n ORDER BY max(a.k) DESC", err: "InvalidAggregation"},
		{query: "MATCH (a) WITH a.k AS k, max(a.k) AS m ORDER BY max(a.k) DESC RETURN collect(k)", want: "[2, 1]"},
		{query: "MATCH (a) RETURN DISTINCT 1 AS k ORDER BY EXISTS { (k)-->() }", err: "VariableTypeConflict"},
	})
}

// The elements of a list literal have a type, so a value is refused as a graph element
// before the statement runs, as `WITH 1 AS a MATCH (a)` is.
func TestListLiteralElementType_3850(t *testing.T) {
	testfw.Begin(t).Parallel()
	const conflict = "VariableTypeConflict"
	checkScopeCases(t, []scopeCase{
		{query: "UNWIND [1] AS a MATCH (a) RETURN count(*)", err: conflict},
		{query: "UNWIND [1, 2.5, null] AS a MATCH (a) RETURN count(*)", err: conflict},
		{query: "UNWIND [1, 'a', {b: 1}, [2]] AS a MATCH ()-[a]->() RETURN count(*)", err: conflict},
		{query: "MATCH (n) UNWIND [n] AS r MATCH ()-[r]->() RETURN count(*)", err: conflict},
		{query: "MATCH (n) RETURN [x IN [1, 2] WHERE (x)-->() | x]", err: conflict},
		{query: "MATCH (n) RETURN reduce(s = 0, x IN [1] | s + size([(x)-->() | 1]))", err: conflict},
		{query: "MATCH (n) UNWIND [n, null] AS m MATCH (m)-[:R]->() RETURN count(*)", want: "1"},
		{query: "MATCH (n)-[r]->() UNWIND [n, r] AS x RETURN count(x)", want: "4"},
		{query: "UNWIND [null] AS a MATCH (a) RETURN count(*)", want: "0"},
		{query: "UNWIND [] AS a MATCH (a) RETURN count(*)", want: "0"},
		{query: "UNWIND [{k: 1}, {k: 2}] AS m MATCH (n {k: m.k}) RETURN count(n)", want: "2"},
		{query: "UNWIND [[1, 2], [3]] AS l UNWIND l AS x RETURN sum(x)", want: "6"},
		{query: "UNWIND [{k: 1}, 2] AS m RETURN count(m)", want: "2"},
	})
}
