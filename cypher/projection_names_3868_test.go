package cypher_test

// projection_names_3868_test.go — an expression reads the variable it was written over,
// whatever the names of the columns around it (rmp #3868, #3869, #3870, #3871, #3876).
//
// The tables cross the form of an item, the clause that projects it and the name its
// alias reuses, so that a name is once the item's own variable, once a neighbour's, once
// a pattern variable of a neighbour, and once new.
//
// Layer: short.

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// namesSetup is a graph whose ids, 1 and 2, are also the values of its properties: an
// id returned for an entity, or a node returned for a number, shows.
const namesSetup = "CREATE (a:A {k: 1})-[:R {w: 1}]->(b:B {k: 2}), (b)-[:S {w: 2}]->(a)"

const (
	namesA = "(A{k=Integer 1})"
	namesB = "(B{k=Integer 2})"
	namesR = "[R{w=Integer 1}]"
)

// namedRows runs stmt and returns its rows in order, the cells of a row as [hostShape]
// writes them.
func namedRows(eng *cypher.Engine, stmt string, write bool) (string, error) {
	run := eng.Run
	if write {
		run = eng.RunInTx
	}
	res, err := run(context.Background(), stmt, nil)
	if err != nil {
		return "", err
	}
	var rows []string
	for res.Next() {
		cells := make([]string, len(res.Columns()))
		for i := range cells {
			cells[i] = hostShape(res.ValueAt(i))
		}
		rows = append(rows, strings.Join(cells, "|"))
	}
	err = res.Err()
	if cerr := res.Close(); err == nil {
		err = cerr
	}
	return strings.Join(rows, " ; "), err
}

// checkShapes runs each statement as a read and in a write transaction and compares its
// ordered rows.
func checkShapes(t *testing.T, eng *cypher.Engine, stmt, want string) {
	t.Helper()
	for _, write := range []bool{false, true} {
		if got, err := namedRows(eng, stmt, write); err != nil || got != want {
			t.Errorf("%s (write transaction: %t)\n got %s, error %v\nwant %s", stmt, write, got, err, want)
		}
	}
}

func TestProjectionNames_3868(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, namesSetup)
	// Every source gives one row with the variables a, b, r, n and p.
	const source = "MATCH p = (a:A)-[r:R]->(b:B) WITH a, b, r, p, 2 AS n "
	const path = "path " + namesA + namesR + namesB
	forms := []struct{ expr, want string }{
		{"a", namesA},
		{"r", namesR},
		{"p", path},
		{"n", "Integer 2"},
		{"a.k", "Integer 1"},
		{"n + 1", "Integer 3"},
		{"[a, n]", "list " + namesA + ",Integer 2"},
		{"{m: r}", "{m=" + namesR + "}"},
		{"CASE WHEN n = 2 THEN b END", namesB},
		{"[(a)-->(m) | m]", "list " + namesB},
		{"[m IN [n] | m + a.k]", "list Integer 3"},
		{"COUNT { MATCH (m) }", "Integer 2"},
		{"COUNT { (a)-->(m) }", "Integer 1"},
		{"1", "Integer 1"},
	}
	const one = "Integer 1"
	clauses := []struct {
		stmt string // #E is the item, #X its alias
		want string // #E is its value
	}{
		{"RETURN #E AS #X", "#E"},
		{"RETURN DISTINCT #E AS #X", "#E"},
		{"WITH #E AS #X RETURN #X", "#E"},
		{"WITH DISTINCT #E AS #X RETURN #X", "#E"},
		{"RETURN #E AS #X, count(*) AS c", "#E|" + one},
		{"RETURN count(*) AS c, #E AS #X", one + "|#E"},
		{"WITH #E AS #X, count(*) AS c RETURN #X, c", "#E|" + one},
		{"WITH #E AS #X, count(*) AS c RETURN c AS #X, #X AS c", one + "|#E"},
		{"WITH #E AS #X, count(*) AS c WITH #X, count(*) AS d RETURN #X, d", "#E|" + one},
		{"WITH #E AS #X, count(*) AS c RETURN 5 AS #X", "Integer 5"},
		{"RETURN count(#E) AS #X", one},
		{"RETURN collect(#E) AS #X", "list #E"},
		{"RETURN [count(*), collect(#E)] AS #X", "list " + one + ",list #E"},
		{"RETURN b AS z, count(#E) AS #X", namesB + "|" + one},
		{"RETURN #E AS z, count(*) AS #X", "#E|" + one},
		{"RETURN #E AS z, [7] AS #X, count(*) AS c", "#E|list Integer 7|" + one},
		{"RETURN #E AS z, [(b)-->(o) | 7] AS #X", "#E|list Integer 7"},
		{"RETURN #E AS z, [(b)-->(o) | 7] AS #X, count(*) AS c", "#E|list Integer 7|" + one},
		{"RETURN [(b)-->(o) | 7] AS #X, #E AS z", "list Integer 7|#E"},
		{"RETURN COUNT { MATCH (m) } AS z, count(*) AS #X, #E AS y", "Integer 2|" + one + "|#E"},
		{"RETURN #E AS z, 7 AS #X ORDER BY #X + 1", "#E|Integer 7"},
		{"RETURN #E AS #X UNION RETURN 9 AS #X", "#E ; Integer 9"},
	}
	for _, c := range clauses {
		t.Run(c.stmt, func(t *testing.T) {
			t.Parallel()
			for _, f := range forms {
				for _, alias := range []string{"a", "b", "r", "n", "p", "m", "x"} {
					stmt := source + strings.NewReplacer("#E", f.expr, "#X", alias).Replace(c.stmt)
					checkShapes(t, eng, stmt, strings.ReplaceAll(c.want, "#E", f.want))
				}
			}
		})
	}
}

// TestAggregateBesideKeys_3871 covers the items that hold an aggregate and something
// else: what is beside the aggregate is a projected key, a pattern or a subquery.
func TestAggregateBesideKeys_3871(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, namesSetup)
	for _, c := range [][2]string{
		{"UNWIND [1] AS a RETURN a AS y, [2] AS a, count(*) AS k", "Integer 1|list Integer 2|Integer 1"},
		{"UNWIND [5] AS a RETURN a AS y, a + count(*) AS k", "Integer 5|Integer 6"},
		{"UNWIND [5] AS a RETURN a AS y, [2] AS a, a + count(*) AS k", "Integer 5|list Integer 2|Integer 6"},
		{"UNWIND [5] AS a RETURN a AS y, 0 AS a, a + count(*) AS k ORDER BY a, y, k", "Integer 5|Integer 0|Integer 6"},
		{"UNWIND [5] AS a WITH a AS y, a * sum(a) AS a RETURN y, a", "Integer 5|Integer 25"},
		{"MATCH (n:A) RETURN n AS m, n.k + count(*) AS n", namesA + "|Integer 2"},
		{"MATCH (n:A) RETURN n.k AS n, n.k + count(*) AS k", "Integer 1|Integer 2"},
		{"MATCH (n:A) RETURN n AS m, COUNT { (n)-->() } + count(*) AS k", namesA + "|Integer 2"},
		{"MATCH (n:A) RETURN n AS m, size([(n)-->(m) | m]) + count(*) AS n", namesA + "|Integer 2"},
		{"MATCH (n:A) RETURN n, size([(n)-->(m) | m.k]) + count(*) AS k", namesA + "|Integer 2"},
		{"MATCH (n:A) RETURN size([(x:B)-->() | 1]) + count(*) AS k", "Integer 2"},
		{"MATCH (n:None) RETURN size([(x:B)-->() | 1]) + count(*) AS k", "Integer 1"},
		{"RETURN COUNT { MATCH (a) } AS k, count(*) AS a", "Integer 2|Integer 1"},
		{"RETURN COUNT { MATCH (a) } + count(*) AS a", "Integer 3"},
		{"MATCH (n) WITH n AS m, count(*) AS n WHERE n = 1 RETURN m.k, n ORDER BY m.k", "Integer 1|Integer 1 ; Integer 2|Integer 1"},
		{"UNWIND [true, false] AS a WITH NOT a AS a WHERE NOT a RETURN a", "Bool true"},
		{"UNWIND [true, false] AS a WITH DISTINCT NOT a AS a, a AS k WHERE NOT a RETURN a, k", "Bool true|Bool false"},
		{"UNWIND [true, false] AS a WITH NOT a AS a, a AS k, count(*) AS c WHERE NOT a RETURN a, k", "Bool true|Bool false"},
		{"UNWIND [true, false] AS a WITH NOT a AS a, a AS k, count(*) AS c WHERE a = false RETURN a, k", "Bool false|Bool true"},
		{"MATCH (n) WITH n.k AS n, count(*) AS c WHERE n = 2 RETURN n, c", "Integer 2|Integer 1"},
		{"WITH 1 AS `n.k`, {k: 2} AS n RETURN `n.k` AS a, n.k AS b, count(*) AS c ORDER BY n.k", "Integer 1|Integer 2|Integer 1"},
	} {
		t.Run(c[0], func(t *testing.T) {
			t.Parallel()
			checkShapes(t, eng, c[0], c[1])
		})
	}
}

// TestSortKeyNames_3868 crosses what the projection calls the sorted variable, the form
// of the key, the clause and the tail. A name in a key is an alias first, and the
// variable below the projection when no alias has it.
func TestSortKeyNames_3868(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, "CREATE ({v: 3}), ({v: 1}), ({v: 2})")
	sources := []struct{ clause, variable string }{
		{"UNWIND [3, 1, 2] AS a", "a"},
		{"MATCH (n) WITH n.v AS a", "a"},
	}
	items := []struct {
		text string
		sign int // of the value a key reads as a
	}{
		{"a AS k", 1},
		{"a AS a, a AS k", 1},
		{"a AS b, a AS k", 1},
		{"0 - a AS a, a AS k", -1},
	}
	keys := []struct {
		text string
		of   func(a int) int
	}{
		{"a", func(a int) int { return a }},
		{"a + 1", func(a int) int { return a }},
		{"-a", func(a int) int { return -a }},
		{"[a]", func(a int) int { return a }},
		{"{m: a}.m", func(a int) int { return a }},
		{"abs(a - 2), a", func(a int) int { return max(a-2, 2-a)*10 + a }},
		{"CASE a WHEN 2 THEN 0 WHEN -2 THEN 0 ELSE 1 END, a", func(a int) int { return min(max(a-2, 2-a), max(a+2, -2-a), 1)*10 + a }},
		{"reduce(s = 0, k IN [a] | s + k + a)", func(a int) int { return a }},
		{"[k IN [1] | k + a]", func(a int) int { return a }},
	}
	for _, src := range sources {
		for _, clause := range []string{
			"RETURN ITEMS ORDER BY KEY TAIL",
			"RETURN DISTINCT ITEMS ORDER BY KEY TAIL",
			"RETURN ITEMS, count(*) AS c ORDER BY KEY TAIL",
			"WITH ITEMS ORDER BY KEY TAIL RETURN k",
			"WITH DISTINCT ITEMS ORDER BY KEY TAIL RETURN k",
			"WITH ITEMS, count(*) AS c ORDER BY KEY TAIL RETURN k",
		} {
			t.Run(src.clause+" "+clause, func(t *testing.T) {
				t.Parallel()
				for _, it := range items {
					for _, key := range keys {
						for _, tail := range []string{"", "DESC", "SKIP 1", "LIMIT 2", "SKIP 1 LIMIT 1"} {
							want := []int{3, 1, 2}
							slices.SortFunc(want, func(x, y int) int { return cmp.Compare(key.of(it.sign*x), key.of(it.sign*y)) })
							text := key.text
							switch tail {
							case "DESC":
								text = strings.ReplaceAll(text, ", a", " DESC, a")
								slices.Reverse(want)
							case "SKIP 1":
								want = want[1:]
							case "LIMIT 2":
								want = want[:2]
							case "SKIP 1 LIMIT 1":
								want = want[1:2]
							}
							stmt := src.clause + " " + strings.NewReplacer("ITEMS", it.text, "KEY", text, "TAIL", tail).Replace(clause)
							checkColumn(t, eng, stmt, "k", want)
						}
					}
				}
			})
		}
	}
}

// checkColumn runs stmt and compares the integers of column col, in order.
func checkColumn(t *testing.T, eng *cypher.Engine, stmt, col string, want []int) {
	t.Helper()
	var got []string
	res, err := eng.Run(context.Background(), stmt, nil)
	if err == nil {
		for res.Next() {
			got = append(got, fmt.Sprint(res.Record()[col]))
		}
		err = res.Err()
		if cerr := res.Close(); err == nil {
			err = cerr
		}
	}
	text := make([]string, len(want))
	for i, w := range want {
		text[i] = strconv.Itoa(w)
	}
	if err != nil || !slices.Equal(got, text) {
		t.Errorf("%s\n got %v, error %v\nwant %v", stmt, got, err, text)
	}
}

// TestSortKeyForms_3868 covers the keys that read an entity, a projected expression whose
// text or name appears elsewhere, and a subquery.
func TestSortKeyForms_3868(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := deletedRelEngine(t, "CREATE (a:N {k: 1, j: 3})-[:R]->(b:N {k: 2, j: 1}), (c:N {k: 3, j: 2})-[:R]->(a), (c)-[:R]->(b)")
	for _, c := range []struct {
		stmt string
		want []int
	}{
		{"MATCH (n:N) RETURN n AS m, n.k AS x ORDER BY n.j", []int{2, 3, 1}},
		{"MATCH (n:N) RETURN n AS m, n.k AS x ORDER BY n.j + 0 DESC", []int{1, 3, 2}},
		{"MATCH (n:N) RETURN n.k AS x ORDER BY n.j, n.j DESC", []int{2, 3, 1}},
		{"MATCH (n:N) RETURN n.k AS x, n.k AS n ORDER BY n.k DESC", []int{3, 2, 1}},
		{"MATCH (n:N) RETURN DISTINCT n.k AS x, n.k AS n ORDER BY n.k DESC", []int{3, 2, 1}},
		{"MATCH (n:N) RETURN n.k AS x, 1 AS `n.j` ORDER BY n.j", []int{2, 3, 1}},
		{"MATCH (n:N) RETURN n.k AS x, 1 AS `(n.j + 1)` ORDER BY n.j + 1", []int{2, 3, 1}},
		{"MATCH (n:N) RETURN n.k AS x, count(*) AS c, n AS m ORDER BY n.j", []int{2, 3, 1}},
		{"MATCH (n:N) RETURN n.k AS x, n AS m ORDER BY COUNT { (n)-->() } DESC", []int{3, 1, 2}},
		{"MATCH (n:N) WITH n AS m, n.k AS x ORDER BY size([(n)-->(q) | q]) RETURN x", []int{2, 1, 3}},
		{"UNWIND [[1, 3], [2, 2], [3, 1]] AS p WITH p[0] AS a, p[1] AS b RETURN a AS b, b AS a, a AS x ORDER BY a", []int{3, 2, 1}},
		{"UNWIND [[1, 3], [2, 2], [3, 1]] AS p WITH p[0] AS a, p[1] AS b RETURN DISTINCT a AS b, b AS a, a AS x ORDER BY a + 0", []int{3, 2, 1}},
		{"UNWIND [[1, 3], [2, 2], [3, 1]] AS p WITH p[0] AS a, p[1] AS b RETURN a + 0 AS x, b AS a, count(*) AS c ORDER BY a + 0", []int{1, 2, 3}},
		{"UNWIND [3, 1, 2] AS a RETURN -a AS a, a AS x ORDER BY -a", []int{3, 2, 1}},
		{"UNWIND [3, 1, 2] AS a RETURN -a AS a, a AS x ORDER BY -a + 0", []int{1, 2, 3}},
		{"UNWIND [3, 1, 2] AS a WITH -a AS a, a AS x, count(*) AS c ORDER BY abs(-a) RETURN x", []int{1, 2, 3}},
		{"UNWIND [3, 1, 2] AS a WITH DISTINCT 4 - a AS a, a AS x ORDER BY [4 - a] RETURN x", []int{1, 2, 3}},
		{"MATCH (n:N) CALL { WITH n RETURN n.k AS q ORDER BY n.k + 1 } RETURN q AS x ORDER BY q * -1", []int{3, 2, 1}},
	} {
		t.Run(c.stmt, func(t *testing.T) {
			t.Parallel()
			checkColumn(t, eng, c.stmt, "x", c.want)
		})
	}
}

// TestForeachNames_3876 covers a FOREACH whose loop variable has the name of a variable
// its list reads.
func TestForeachNames_3876(t *testing.T) {
	testfw.Begin(t).Parallel()
	const read = "MATCH (n) WITH n ORDER BY n.k WITH collect(n.x) AS nodes MATCH ()-[r]->() WITH nodes, r ORDER BY r.w RETURN nodes, collect(r.x) AS rels"
	rows := func(nodes, rels string) string { return fmt.Sprintf("list %s|list %s", nodes, rels) }
	const both = "Integer 5,Integer 5"
	for _, c := range [][2]string{
		{"MATCH (b) FOREACH (b IN [b] | SET b.x = 5)", rows(both, "")},
		{"MATCH (b) FOREACH (b IN [b, b] | SET b.x = 5)", rows(both, "")},
		{"MATCH (b:A) FOREACH (b IN [(b)-->(m) | m] | SET b.x = 5)", rows("Integer 5", "")},
		{"MATCH (b) WITH collect(b) AS b FOREACH (b IN b | SET b.x = 5)", rows(both, "")},
		{"MATCH (b) FOREACH (b IN [b.k] | CREATE (:N {k: 10 + b, x: b}))", rows("Integer 1,Integer 2", "")},
		{"MATCH ()-[r]->() FOREACH (r IN [r] | SET r.x = 5)", rows("", both)},
		{"MATCH ()-[r:R]->()-[q:S]->() FOREACH (r IN [q] | SET r.x = r.w)", rows("", "Integer 2")},
		{"MATCH (a)-[r:R]->() FOREACH (r IN [a] | SET r.x = 5)", rows("Integer 5", "")},
		{"MATCH (a)-[r:R]->() FOREACH (a IN [r] | SET a.x = 5)", rows("", "Integer 5")},
		{"MATCH (a)-[rs:R*1..1]->() FOREACH (rs IN rs | SET rs.x = 5)", rows("", "Integer 5")},
		{"MATCH p = (:A)-[:R]->() FOREACH (p IN nodes(p) | SET p.x = 5)", rows(both, "")},
		{"MATCH (b) FOREACH (b IN [[b]] | FOREACH (b IN b | SET b.x = 5))", rows(both, "")},
		{"MATCH (b) FOREACH (c IN [[b]] | FOREACH (b IN c | SET b.x = 5))", rows(both, "")},
		{"MATCH (b) FOREACH (b IN [b] | SET b.y = 1) SET b.x = b.y + 4", rows(both, "")},
		{"MATCH (b) FOREACH (b IN [b] | FOREACH (b IN [b.k] | CREATE (:N {k: 10 + b, x: b})) SET b.x = 5)", rows("Integer 5,Integer 5,Integer 1,Integer 2", "")},
	} {
		t.Run(c[0], func(t *testing.T) {
			t.Parallel()
			eng := deletedRelEngine(t, namesSetup)
			if _, err := namedRows(eng, c[0], true); err != nil {
				t.Fatal(err)
			}
			if got, err := namedRows(eng, read, false); err != nil || got != c[1] {
				t.Errorf("got %s, error %v, want %s", got, err, c[1])
			}
		})
	}
}
