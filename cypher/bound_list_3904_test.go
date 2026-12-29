package cypher_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestBoundRelListIsWalked_3904 checks that a variable-length hop over a bound list of
// relationships reads the relationships of the list and no other: 64 of them are
// parallel, so the trails between their ends cannot be enumerated.
func TestBoundRelListIsWalked_3904(t *testing.T) {
	testfw.Begin(t)
	eng := deletedRelEngine(t, "CREATE (a:A), (b:B) WITH a, b UNWIND range(1, 64) AS i CREATE (a)-[:R {i: i}]->(b)")
	const two = "MATCH ()-[r1 {i: 1}]->()<-[r2 {i: 2}]-() WITH [r1, r2] AS rs "
	const all = "MATCH (:A)-[r]->() WITH r ORDER BY r.i WITH collect(r) AS rs "
	for _, c := range []struct {
		stmt, want string
		hits       int // relationships the walk reads, or -1 where it is not planned
	}{
		{two + "MATCH ()-[rs*]-() RETURN count(*) AS n", "Integer 2", 2},
		{two + "MATCH (:A)-[rs*]-() RETURN count(*) AS n", "Integer 1", 2},
		{two + "MATCH (a:A) MATCH (a)-[rs*]-(b) RETURN b:A AS n", "Bool true", 2},
		{two + "MATCH ()-[rs*]->() RETURN count(*) AS n", "Integer 0", 2},
		{two + "MATCH p = ()-[rs*]-() RETURN sum(length(p)) AS n", "Integer 4", 2},
		{two + "OPTIONAL MATCH (a)-[rs*]-() RETURN count(a) AS n", "Integer 2", 2},
		{two + "MATCH ()-[rs*]-()-[r {i: 3}]-() RETURN count(*) AS n", "Integer 2", 2},
		{two + "MATCH ({k: 1})-[rs*0..]-() RETURN count(*) AS n", "Integer 0", 0},
		{two + "RETURN size([()-[rs*]-(x) | x]) AS n", "Integer 2", -1},
		{two + "RETURN COUNT { MATCH ()-[rs*]-() } AS n", "Integer 2", -1},
		{two + "MATCH (a) WHERE (a)-[rs*]-() RETURN count(*) AS n", "Integer 2", -1},
		{two + "MATCH (a) WHERE EXISTS { MATCH (a)-[rs*]-() } RETURN count(*) AS n", "Integer 2", -1},
		{all + "MATCH ()-[rs*]-() RETURN count(*) AS n", "Integer 2", 64},
		{all + "MATCH ()-[rs*]->() RETURN count(*) AS n", "Integer 0", 2},
	} {
		if got, err := namedRows(eng, c.stmt, false); err != nil || got != c.want {
			t.Errorf("%s\n\tgot  %s, error %v\n\twant %s", c.stmt, got, err, c.want)
		}
		if c.hits < 0 {
			continue
		}
		plan, err := eng.Profile(context.Background(), c.stmt, nil)
		if err != nil {
			t.Errorf("%s\n\tprofile: %v", c.stmt, err)
			continue
		}
		_, walk, _ := strings.Cut(plan, "PagedRelListWalk")
		walk, _, _ = strings.Cut(walk, "\n")
		if !strings.Contains(walk+",", fmt.Sprintf("dbhits=%d,", c.hits)) {
			t.Errorf("%s\n\twant a PagedRelListWalk of %d reads in\n%s", c.stmt, c.hits, plan)
		}
	}
}

// TestBoundRelListAnswers_3904 checks what a bound list matches: ends, bounds, types,
// maps, lists that are no path, and the clauses the pattern may stand in.
func TestBoundRelListAnswers_3904(t *testing.T) {
	testfw.Begin(t).Parallel()
	const setup = "CREATE (a:A {i: 0}), (b:B {i: 1}), (c:C {i: 2}), (a)-[:R {i: 1}]->(b), (a)-[:R {i: 2}]->(b)," +
		" (b)-[:S {i: 3}]->(c), (c)-[:S {i: 4}]->(a), (b)-[:S {i: 5}]->(b)"
	const (
		one  = "MATCH ()-[r {i: 1}]->() WITH [r] AS rs "
		loop = "MATCH ()-[r {i: 5}]->() WITH [r] AS rs "
		path = "MATCH ()-[r {i: 4}]->()-[s {i: 1}]->() WITH [r, s] AS rs "
		ends = " RETURN x.i AS x, y.i AS y"
	)
	cases := [][2]string{
		// Direction and order.
		{one + "MATCH (x)-[rs*]->(y)" + ends, "0|1"},
		{one + "MATCH (x)<-[rs*]-(y)" + ends, "1|0"},
		{one + "MATCH (x)-[rs*]-(y)" + ends, "0|1 ;1|0"},
		{loop + "MATCH (x)-[rs*]-(y)" + ends, "1|1"},
		{path + "MATCH (x)-[rs*]->(y)" + ends, "2|1"},
		{path + "MATCH (x)<-[rs*]-(y)" + ends, ""},
		{path + "MATCH (x)-[rs*]-(y)" + ends, "2|1"},
		{"MATCH ()-[r {i: 4}]->()-[s {i: 1}]->() WITH [s, r] AS rs MATCH (x)<-[rs*]-(y)" + ends, "1|2"},
		// Bounds, types and maps.
		{path + "MATCH (x)-[rs*2]-(y)" + ends, "2|1"},
		{path + "MATCH (x)-[rs*..1]-(y)" + ends, ""},
		{path + "MATCH (x)-[rs*3..]-(y)" + ends, ""},
		{path + "MATCH (x)-[rs*0..]-(y)" + ends, "2|1"},
		{path + "MATCH (x)-[rs:R|S*]-(y)" + ends, "2|1"},
		{path + "MATCH (x)-[rs:R*]-(y)" + ends, ""},
		{path + "MATCH (x)-[rs:NONE*]-(y)" + ends, ""},
		{one + "MATCH (x)-[rs* {i: 1}]->(y)" + ends, "0|1"},
		{path + "MATCH (x)-[rs* {i: 1}]->(y)" + ends, ""},
		// Ends.
		{one + "MATCH (x:A {i: 0})-[rs*]-(y:B)" + ends, "0|1"},
		{one + "MATCH (x:B)-[rs*]-(y {i: 0})" + ends, "1|0"},
		{one + "MATCH (x)-[rs*]-(y {i: x.i + 1})" + ends, "0|1"},
		{one + "MATCH (x {i: y.i - 1})-[rs*]-(y)" + ends, "0|1"},
		{one + "MATCH (x {i: rs[0].i})-[rs*]-(y)" + ends, "1|0"},
		{one + "MATCH (x)-[rs*]-(x) RETURN x.i AS x", ""},
		{loop + "MATCH (x)-[rs*]-(x) RETURN x.i AS x", "1"},
		{one + "MATCH (x:A) MATCH (x)-[rs*]-(y)" + ends, "0|1"},
		{one + "MATCH (y:A) MATCH (x)-[rs*]-(y)" + ends, "1|0"},
		{one + "MATCH (x:A), (y:B) MATCH (x)-[rs*]->(y)" + ends, "0|1"},
		{one + "MATCH (x:A), (y:B) MATCH (y)-[rs*]->(x)" + ends, ""},
		// Lists that are empty, null, no path, or not of relationships.
		{"WITH [] AS rs MATCH (x)-[rs*]->(y)" + ends, ""},
		{"WITH [] AS rs MATCH (x)-[rs*0..]->(y)" + ends, "0|0 ;1|1 ;2|2"},
		{"WITH [] AS rs MATCH (x:A) MATCH (x)-[rs*0..]->(y)" + ends, "0|0"},
		{"WITH null AS rs MATCH (x)-[rs*0..]->(y)" + ends, ""},
		{"MATCH ()-[r {i: 1}]->() WITH [r, null] AS rs MATCH (x)-[rs*]-(y)" + ends, ""},
		{"MATCH ()-[r {i: 1}]->() WITH [null, r] AS rs MATCH (x)-[rs*]-(y)" + ends, ""},
		{"MATCH ()-[r {i: 1}]->() WITH [r, r] AS rs MATCH (x)-[rs*]-(y)" + ends, ""},
		{"MATCH ()-[r {i: 1}]->(), ()-[s {i: 5}]->(), ()-[u {i: 4}]->() WITH [r, u, s] AS rs MATCH (x)-[rs*]-(y)" + ends, ""},
		{"WITH [1] AS rs MATCH (x)-[rs*]-(y)" + ends, wantType},
		{"MATCH (n:A) WITH [n] AS rs MATCH (x)-[rs*]-(y)" + ends, wantType},
		{"MATCH ()-[r {i: 1}]->() WITH r, [r] AS rs DELETE r WITH rs MATCH (x)-[rs*]-(y)" + ends, ""},
		// Where the list comes from.
		{"MATCH (:C)-[rs*2]->(:B) MATCH (x)-[rs*]->(y)" + ends, "2|1 ;2|1"},
		{"MATCH (:C)-[rs*2]->(:B) WITH rs MATCH (x)-[rs*]-(y)" + ends, "2|1 ;2|1"},
		{"MATCH p = (:C)-[]->()-[{i: 1}]->() WITH relationships(p) AS rs MATCH (x)-[rs*]->(y)" + ends, "2|1"},
		{"MATCH (:A)-[r]->() WITH collect(r) AS rs MATCH (x)-[rs*]-(y)" + ends, "0|0 ;1|1"},
		{"MATCH ()-[r]->() WITH [r] AS rs MATCH (x)-[rs*]->(y)" + ends, "0|1 ;0|1 ;1|1 ;1|2 ;2|0"},
		// Longer patterns, paths and relationship uniqueness.
		{one + "MATCH p = (x)-[rs*]-(y) RETURN [n IN nodes(p) | n.i] AS n, [e IN relationships(p) | e.i] AS r", "[0, 1]|[1] ;[1, 0]|[1]"},
		{one + "MATCH p = (x)-[rs*]-(y)-[]->(z) RETURN [n IN nodes(p) | n.i] AS n, [e IN relationships(p) | e.i] AS r",
			"[0, 1, 1]|[1, 5] ;[0, 1, 2]|[1, 3] ;[1, 0, 1]|[1, 2]"},
		{path + "MATCH p = (z)-[]->(x)-[rs*]->(y) RETURN [n IN nodes(p) | n.i] AS n", "[1, 2, 0, 1]"},
		{path + "MATCH (z)-[*1..2]->(x)-[rs*]->(y) RETURN z.i AS z, x.i AS x", "0|2 ;1|2 ;1|2"},
		{one + "MATCH ()-[s]->(), (x)-[rs*]->(y) RETURN s.i AS s", "2 ;3 ;4 ;5"},
		{one + "MATCH (x)-[rs*]->(y), ()-[s]->() RETURN s.i AS s", "2 ;3 ;4 ;5"},
		{one + "MATCH (x)-[rs*]->(y), (y)-[s]-() RETURN s.i AS s", "2 ;3 ;5"},
		{"MATCH ()-[r {i: 1}]->()-[s {i: 3}]->() WITH [r] AS rs, [s] AS ss MATCH (x)-[rs*]->()-[ss*]->(y)" + ends, "0|2"},
		{"MATCH ()-[r {i: 1}]->() WITH [r] AS rs, [r] AS ss MATCH (x)-[rs*]-()-[ss*]-(y)" + ends, ""},
		// Clauses.
		{one + "OPTIONAL MATCH (x)-[rs*]-(y)" + ends, "0|1 ;1|0"},
		{one + "OPTIONAL MATCH (x:C)-[rs*]-(y)" + ends, "null|null"},
		{one + "MATCH (x:C) OPTIONAL MATCH (x)<-[rs*]-(y)" + ends, "2|null"},
		{one + "MATCH (x:B) OPTIONAL MATCH (y)-[rs*]-(z)-[t]->(x) RETURN y.i AS y, t.i AS t", "0|5 ;1|2"},
		{one + "RETURN [(x)-[rs*]-(y) | x.i * 10 + y.i] AS l", "[1, 10]"},
		{one + "CALL { WITH rs MATCH (x)-[rs*]-(y) RETURN x, y }" + ends, "0|1 ;1|0"},
		{one + "RETURN COLLECT { MATCH (x)-[rs*]-() RETURN x.i AS x } AS l", "[0, 1]"},
		{one + "MATCH (x)-[rs*]-(y) CREATE (x)-[:N]->(y)" + ends, "0|1 ;1|0"},
		{one + "MATCH (x)-[rs*]-(y) SET x.i = x.i + 10" + ends, "10|11 ;11|10"},
		{one + "MATCH (x)-[rs*]-() RETURN DISTINCT x.i AS x", "0 ;1"},
		{one + "MATCH (x)-[rs*]-() RETURN count(x) AS n", "2"},
		{one + "MATCH (x)-[rs*]-(y) DETACH DELETE x RETURN count(*) AS n", "2"},
	}
	checkAnswers(t, setup, cases)
}

// TestBoundRelListMatchesTheSearch_3904 compares the walk of a random list over a random
// multigraph with the search it replaces: the rows of `-[es*]-` whose es is the list.
func TestBoundRelListMatchesTheSearch_3904(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	rnd := env.Rand()
	matched := 0
	for range 6 {
		nodes, rels := 2+rnd.IntN(3), 1+rnd.IntN(6)
		var setup strings.Builder
		fmt.Fprintf(&setup, "CREATE (n0:N {i: 0})")
		for i := 1; i < nodes; i++ {
			fmt.Fprintf(&setup, ", (n%d:N {i: %d})", i, i)
		}
		for i := range rels {
			fmt.Fprintf(&setup, ", (n%d)-[:%s {i: %d}]->(n%d)", rnd.IntN(nodes), []string{"R", "S"}[rnd.IntN(2)], i, rnd.IntN(nodes))
		}
		eng := deletedRelEngine(t, setup.String())
		for range 25 {
			matched += compareWithSearch(t, eng, rnd, rels)
		}
	}
	if matched == 0 {
		t.Error("no random list matched, so nothing was compared")
	}
}

// compareWithSearch runs one random hop over a random list of the relationships 0 to
// rels-1 both ways, and returns 1 when it has rows.
func compareWithSearch(t *testing.T, eng *cypher.Engine, rnd *rand.Rand, rels int) int {
	t.Helper()
	pick := func(of ...string) string { return of[rnd.IntN(len(of))] }
	var list string
	if rnd.IntN(3) == 0 {
		// Any relationships, in any order.
		ids := make([]string, rnd.IntN(4))
		for i := range ids {
			ids[i] = fmt.Sprint(rnd.IntN(rels))
		}
		list = "UNWIND [1] AS u WITH [i IN [" + strings.Join(ids, ", ") + "] | head([()-[r]->() WHERE r.i = i | r])] AS rs "
	} else {
		// The relationships of a path.
		list = fmt.Sprintf("MATCH ()-[es*%d]-() WITH es AS rs ORDER BY [e IN es | e.i] SKIP %d LIMIT 2 ", 1+rnd.IntN(3), rnd.IntN(6))
	}
	left, right := pick("-", "<-", "-"), "-"
	if left == "-" {
		right = pick("-", "->")
	}
	hop := pick("", "", ":R", ":R|S") + "*" + pick("", "0..", "1..2", "2..", "2", "0..1") + pick("", "", " {i: 0}") + "]" + right
	from, to := pick("(x)", "(x)", "(x {i: 0})"), pick("(y)", "(y)", "(y {i: 1})", "(x)")
	bind := pick("", "", "MATCH (x:N) ", "MATCH (y:N) ")
	next := pick("", "", "-[t]->()", "<-[:R]-()")
	out := " RETURN x.i AS x, " + pick("size(rs)", "[e IN rs | e.i]") + " AS s"
	walk := list + bind + "MATCH " + from + left + "[rs" + hop + to + next + out
	search := list + bind + "MATCH " + from + left + "[es" + hop + to + next + " WHERE es = rs" + out
	got, err := namedRows(eng, walk, false)
	want, serr := namedRows(eng, search, false)
	if err != nil || serr != nil || orderedRows(got) != orderedRows(want) {
		t.Errorf("%s\n\tgot  %s, error %v\n\twant %s, error %v", walk, got, err, want, serr)
	}
	return min(len(want), 1)
}

// orderedRows returns the rows of [namedRows] in order.
func orderedRows(rows string) string {
	all := strings.Split(rows, " ; ")
	slices.Sort(all)
	return strings.Join(all, " ; ")
}
