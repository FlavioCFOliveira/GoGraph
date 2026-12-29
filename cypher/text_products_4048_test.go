package cypher

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// listConstruct is a part of a statement that carries a list: before, the items with sep
// between them, after. In an item # is its number, and @ a letter that keeps the names of
// two constructs of one statement apart. A star construct writes out, for a `*`, columns
// the statement has made since the last one, so its size is a product: it is charged.
type listConstruct struct {
	before, item, sep, after string
	star                     bool
}

// listConstructs has an entry for every list of CypherParser.g4 that can be long.
var listConstructs = []listConstruct{
	{before: "WITH *, ", item: "1 AS @#", sep: ","},
	{item: "WITH *", sep: " "},
	{item: "WITH * LIMIT 1", sep: " "},
	{item: "WITH * WHERE z.k=1", sep: " "},
	{item: "WITH * ORDER BY z", sep: " "},
	{item: "WITH DISTINCT *", sep: " ", star: true},
	{item: "WITH *, 1 AS @#", sep: " ", star: true},
	{item: "WITH z, 1 AS @", sep: " "},
	{before: "WITH z, ", item: "count(z.k#) AS @#", sep: ","},
	{before: "WITH * ORDER BY ", item: "z.k#", sep: ","},
	{before: "WITH *, [", item: "#", sep: ",", after: "] AS @"},
	{before: "WITH *, {", item: "k#:1", sep: ",", after: "} AS @"},
	{before: "WITH *, CASE ", item: "WHEN z.k=# THEN 1", sep: " ", after: " END AS @"},
	{before: "WITH *, coalesce(", item: "z.k#", sep: ",", after: ") AS @"},
	{before: "WITH *, ", item: "[x IN [1]|x] AS @#", sep: ","},
	{before: "WITH *, ", item: "EXISTS{MATCH (q:X)} AS @#", sep: ","},
	{before: "WITH *, ", item: "COUNT{MATCH (z)-->(q) WHERE q.k=1} AS @#", sep: ","},
	{before: "WITH *, ", item: "[(z)-->(y)|1] AS @#", sep: ","},
	{item: "UNWIND [1] AS @#", sep: " "},
	{item: "MATCH (@#:X)", sep: " "},
	{item: "OPTIONAL MATCH (@#:X)", sep: " "},
	{before: "MATCH ", item: "(@#:X)", sep: ","},
	{before: "MATCH (@)", item: "-[:R]->(@#)"},
	{before: "MATCH (@:X {", item: "k#:1", sep: ",", after: "})"},
	{before: "MATCH (@", item: ":X#", after: ")"},
	{before: "MATCH (@:X)-[:", item: "R#", sep: "|", after: "]->()"},
	{before: "MATCH (@:X) WHERE ", item: "@.k#=1", sep: " AND "},
	{before: "MATCH (@:X) WHERE ", item: "@.k#=1", sep: " OR "},
	{before: "CREATE ", item: "(@#:X)", sep: ",", after: " WITH *"},
	{item: "CREATE (@#:X)", sep: " ", after: " WITH *"},
	{before: "CREATE (@", item: ":X#", after: ") WITH *"},
	{before: "CREATE (@ {", item: "k#:1", sep: ",", after: "}) WITH *"},
	{item: "MERGE (@#:X)", sep: " ", after: " WITH *"},
	{before: "SET ", item: "z.k# = 1", sep: ",", after: " WITH *"},
	{item: "SET z.k# = 1", sep: " ", after: " WITH *"},
	{before: "REMOVE ", item: "z.k#", sep: ",", after: " WITH *"},
	{before: "FOREACH (x IN [1] | ", item: "CREATE (:X)", sep: " ", after: ") WITH *"},
	{item: "FOREACH (x IN [1] | CREATE (:X))", sep: " ", after: " WITH *"},
	{item: "CALL { RETURN 1 AS @# }", sep: " "},
	{item: "CALL { WITH * RETURN 1 AS @# }", sep: " "},
}

func (c *listConstruct) name() string { return c.before + c.item + c.sep + c.after }

// write writes items first to last of c.
func (c *listConstruct) write(b *strings.Builder, letter string, first, last int) {
	name := strings.NewReplacer("@", letter)
	b.WriteString(name.Replace(c.before))
	for i := first; i < last; i++ {
		if i > first {
			b.WriteString(c.sep)
		}
		b.WriteString(strings.NewReplacer("@", letter, "#", strconv.Itoa(i)).Replace(c.item))
	}
	b.WriteString(name.Replace(c.after) + " ")
}

// listStatement returns the statement with n items of a and n of b, which may be nil: one
// list after the other, or item by item in turns.
func listStatement(a, b *listConstruct, n int, turns bool) string {
	var s strings.Builder
	s.WriteString("MATCH (z:NoSuch) ")
	switch {
	case b == nil:
		a.write(&s, "a", 0, n)
	case turns:
		for i := range n {
			a.write(&s, "a", i, i+1)
			b.write(&s, "b", i, i+1)
		}
	default:
		a.write(&s, "a", 0, n)
		b.write(&s, "b", 0, n)
	}
	s.WriteString("RETURN 1 AS done")
	return s.String()
}

// statementBytes runs q and returns the bytes that took, the least of three runs: the
// parser learns a shape on the first one.
func statementBytes(ctx context.Context, e *Engine, q string) (least uint64, err error) {
	for i := range 3 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err = mem3378Drain(e.RunInTx(ctx, q, nil))
		runtime.ReadMemStats(&after)
		if n := after.TotalAlloc - before.TotalAlloc; i == 0 || n < least {
			least = n
		}
	}
	return least, err
}

// checkListGrowth runs a and b with a text of about 6, 12 and 24 KB: a text twice as long
// takes at most three times the memory.
func checkListGrowth(t *testing.T, e *Engine, a, b *listConstruct, turns bool) {
	t.Helper()
	name := a.name()
	if b != nil {
		name = fmt.Sprintf("%q and %q, in turns %t", name, b.name(), turns)
	}
	per := (len(listStatement(a, b, 200, turns)) - len(listStatement(a, b, 100, turns))) / 100
	last := uint64(0)
	for _, text := range []int{6 << 10, 12 << 10, 24 << 10} {
		q := listStatement(a, b, text/per, turns)
		bytes, err := statementBytes(t.Context(), e, q)
		if last > 0 && errors.Is(err, ErrStatementTooComplex) {
			return // measured below the limits of the parser
		}
		if err != nil {
			t.Errorf("%s, %d bytes: %v\n%.300s", name, len(q), err, q)
			return
		}
		if last > 0 && bytes > 3*last {
			t.Errorf("%s: %d KB for a text of %d bytes, %d KB for half of it", name, bytes>>10, len(q), last>>10)
			return
		}
		last = bytes
	}
}

// writesStars reports whether the size of the statement of a and b is a product all the
// same: each `*` of one writes out the columns of the other.
func writesStars(a, b *listConstruct, turns bool) bool {
	if a.star || b.star {
		return true
	}
	star := func(c *listConstruct) bool { return strings.Contains(c.name(), "WITH *") }
	return turns && (star(a) || star(b)) || strings.HasPrefix(b.item, "WITH *")
}

// TestNoListMakesAProduct measures what a statement takes for every construct that carries
// a list, and for pairs of them, at one length and at twice of it.
func TestNoListMakesAProduct(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	if !InOwnProcess(t) { // it reads the allocations of the process
		return
	}
	r := env.Rand()
	e := mem3378Engine(t, &EngineOptions{MemoryBudget: -1, PlanCacheCapacity: 1})
	for i := range listConstructs {
		if c := &listConstructs[i]; !c.star {
			checkListGrowth(t, e, c, nil, false)
		}
	}
	pairs := testfw.AtLeast(r, 25)
	if testfw.Layer() != testfw.Short {
		pairs = 1000
	}
	for range pairs {
		a, b := &listConstructs[r.IntN(len(listConstructs))], &listConstructs[r.IntN(len(listConstructs))]
		turns := r.IntN(2) == 0
		if !writesStars(a, b, turns) {
			checkListGrowth(t, e, a, b, turns)
		}
	}
}

// starStatements are the statements whose `*` stand for a product of two lengths.
func starStatements(n int) map[string]string {
	wide := listStatement(&listConstructs[0], nil, n, false)
	wide = "WITH 1 AS z " + strings.TrimSuffix(strings.TrimPrefix(wide, "MATCH (z:NoSuch) "), "RETURN 1 AS done")
	in := func(item string) string {
		var s strings.Builder
		(&listConstruct{item: item, sep: " "}).write(&s, "b", 0, n)
		return s.String()
	}
	return map[string]string{
		"star":     wide + strings.Repeat("WITH * ", n) + "RETURN 1 AS x",
		"limit":    wide + strings.Repeat("WITH * LIMIT 1 ", n) + "RETURN 1 AS x",
		"distinct": wide + strings.Repeat("WITH DISTINCT * ", n) + "RETURN 1 AS x",
		"grow":     "WITH 1 AS z " + in("WITH *, 1 AS @#") + "RETURN 1 AS x",
		"create":   "MATCH (z:NoSuch) " + in("CREATE (@#:X) WITH * MATCH (c#:X)") + "RETURN 1 AS x",
		"patcomp":  strings.TrimSuffix(wide, " ") + " RETURN " + strings.TrimSuffix(in("[(x)-->(y)|1] AS @#,"), ", "),
		"call":     wide + in("CALL { WITH * RETURN 1 AS @# }") + "RETURN 1 AS x",
	}
}

// TestStarsAreCharged runs long statements of `*` with and without a budget: each ends
// with its row or the typed error, within its memory.
func TestStarsAreCharged(t *testing.T) {
	testfw.Begin(t).Parallel()
	if !InOwnProcess(t, ExactLiveHeap) {
		return
	}
	const budget, statement = 512 << 20, 96 << 20
	free := mem3378Engine(t, &EngineOptions{MemoryBudget: -1, PlanCacheCapacity: 1})
	bound := mem3378Engine(t, &EngineOptions{MemoryBudget: budget, MaxStatementMemory: statement, PlanCacheCapacity: 1})
	for _, n := range []int{100, 700, 2200} {
		for name, q := range starStatements(n) {
			for _, c := range []struct {
				e    *Engine
				most int64
			}{{free, 200 << 20}, {bound, statement + 64<<20}} {
				var err error
				live := liveHeapDuring(func() { _, err = mem3378Drain(c.e.RunInTx(t.Context(), q, nil)) })
				if err != nil && (n == 100 || !errors.Is(err, ErrStatementMemoryExceeded)) {
					t.Errorf("%s ×%d: %v", name, n, err)
				}
				if live > c.most {
					t.Fatalf("%s ×%d, %d bytes: %d MiB live, %v", name, n, len(q), live>>20, err)
				}
			}
			if used := bound.memPool.Used(); used != 0 {
				t.Fatalf("%s ×%d: %d bytes are still charged", name, n, used)
			}
		}
	}
}

// TestPlanCacheCountsWideShortTexts keeps many plans of short texts whose rows are wide:
// what they hold is counted, so the bound of the cache holds for them.
func TestPlanCacheCountsWideShortTexts(t *testing.T) {
	testfw.Begin(t)
	texts := make([]string, 0, 60)
	for i := range 20 {
		v := fmt.Sprintf("v%d", i)
		texts = append(
			texts,
			"WITH 1 AS "+v+strings.Repeat(" WITH DISTINCT *", 40)+" RETURN "+v,
			"WITH 1 AS "+v+func() string {
				var s strings.Builder
				(&listConstruct{item: "WITH *, 1 AS @#", sep: " "}).write(&s, "b", 0, 90)
				return " " + s.String()
			}()+"RETURN "+v,
			"WITH 1 AS "+v+func() string {
				var s strings.Builder
				(&listConstruct{before: ", ", item: "1 AS @#", sep: ","}).write(&s, "b", 0, 90)
				return s.String()
			}()+strings.Repeat("WITH DISTINCT * ", 40)+"RETURN "+v,
		)
	}
	for _, q := range texts {
		if len(q) > parseMemoryText {
			t.Fatalf("a text of %d bytes is not short", len(q))
		}
	}
	live := func() int64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	e := mem3378Engine(t, &EngineOptions{MemoryBudget: -1})
	for _, q := range slices.Concat(texts, texts) {
		if _, err := mem3378Drain(e.Run(t.Context(), q, nil)); err != nil {
			t.Fatal(err)
		}
	}
	counted, held := PlanCacheBytes(e), live()
	e.cache.clear()
	held -= live()
	t.Logf("%d plans hold %d KiB and are counted as %d KiB", len(texts), held>>10, counted>>10)
	if held > counted {
		t.Errorf("the cache holds %d bytes and counts %d", held, counted)
	}
	if counted > 8*held {
		t.Errorf("the cache counts %d bytes for %d", counted, held)
	}
}

// TestScopeEndReadsNamesOnce ends a scope of many facts at a projection of many names: a
// scan of the names for each fact took 30 s for a RETURN of 300,000 items.
func TestScopeEndReadsNamesOnce(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, n := range []int{0, 1, nameTestScan, nameTestScan + 1, 5000} {
		reads := 0
		has := nameTest(n, func(i int) string { reads++; return strconv.Itoa(i) })
		for i := range n + 5 {
			if got := has(strconv.Itoa(i)); got != (i < n) {
				t.Errorf("%d names: name %d is reported %t", n, i, got)
			}
		}
		if n > nameTestScan && reads != n {
			t.Errorf("%d names were read %d times", n, reads)
		}
	}
}

// TestStarOverProjection compares statements with `WITH *` over a projection, which is
// left out of the plan, and with several subquery items, which share one row, with the
// rows they have by the specification.
func TestStarOverProjection(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := mem3378Engine(t, &EngineOptions{}, "CREATE (:P {k:1})-[:R]->(:P {k:2})-[:R]->(:P {k:3}), (:P {k:4})")
	for _, c := range []struct{ q, want string }{
		{"WITH 2 AS b, 1 AS a WITH * WITH * RETURN *", "[[1 2]]"},
		{"UNWIND [3,1,2] AS a WITH a AS b WITH * ORDER BY b DESC SKIP 1 LIMIT 1 RETURN b", "[[2]]"},
		{"UNWIND [3,1,2] AS a WITH a AS b WITH * WHERE b > 1 WITH * ORDER BY b RETURN b", "[[2] [3]]"},
		{"UNWIND [1,1] AS a WITH a AS b WITH DISTINCT * RETURN b", "[[1]]"},
		{"UNWIND [1,2] AS a WITH a AS b ORDER BY -a WITH * RETURN *", "[[2] [1]]"},
		{"WITH 1 AS a WITH *, a + 1 AS b WITH * RETURN a, b", "[[1 2]]"},
		{"MATCH (n:P) WITH n, n.k AS k WITH * WITH * ORDER BY k RETURN n.k", "[[1] [2] [3] [4]]"},
		{"MATCH (n:P) WITH n AS m, 7 AS s WITH m, s, " +
			"COUNT { MATCH (m)-->(x) WHERE x.k > 0 } AS c, EXISTS { MATCH (m)<--(y) WHERE y.k + s > 0 } AS e, " +
			"COUNT { MATCH (z:P) WHERE z.k < m.k RETURN z } AS l, EXISTS { WITH * MATCH (q:P) WHERE q.k = s - 4 RETURN q } AS a, " +
			"m.k AS k RETURN k, s, c, e, l, a ORDER BY k",
			"[[1 7 1 false 0 true] [2 7 1 true 1 true] [3 7 0 true 2 true] [4 7 0 false 3 true]]"},
	} {
		res, err := e.Run(t.Context(), c.q, nil)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		rows := [][]string{}
		for res.Next() {
			var row []string
			rec := res.Record()
			for _, col := range res.Columns() {
				row = append(row, fmt.Sprint(rec[col]))
			}
			rows = append(rows, row)
		}
		if err := errors.Join(res.Err(), res.Close()); err != nil {
			t.Errorf("%s: %v", c.q, err)
		}
		if got := fmt.Sprint(rows); got != c.want {
			t.Errorf("%s: %s, want %s", c.q, got, c.want)
		}
	}
}
