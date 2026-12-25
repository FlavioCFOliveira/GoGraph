package cypher

import (
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// writeConstructs are the lists of writes, run on a node z and a relationship r that exist.
var writeConstructs = []listConstruct{
	{before: "SET ", item: "z.k# = 1", sep: ","},
	{item: "SET z.k# = 1", sep: " "},
	{before: "SET ", item: "z.k# = v", sep: ","},
	{before: "SET ", item: "r.k# = 1", sep: ","},
	{before: "SET ", item: "z.k# = abs(1)", sep: ","},
	{before: "SET z", item: ":X#"},
	{before: "SET z += {", item: "k#:1", sep: ",", after: "}"},
	{before: "SET r += {", item: "k#:1", sep: ",", after: "}"},
	{before: "MERGE (@:Y {", item: "k#:1", sep: ",", after: "})"},
	{before: "MERGE (@", item: ":X#", after: ")"},
	{before: "MERGE (z)-[:S {", item: "k#:1", sep: ",", after: "}]->(z)"},
	{before: "MERGE (@:Y)-[:S]->(@b", item: ":X#", after: ")"},
	{before: "MERGE (@:Y) ON CREATE SET @", item: ":X#"},
	{before: "MERGE (@:Y) ON CREATE SET @ += {", item: "k#:1", sep: ",", after: "}"},
	{before: "CREATE (@ {", item: "k#:1", sep: ",", after: "})"},
	{before: "CREATE (@", item: ":X#", after: ")"},
}

// TestNoWriteListMakesAProduct is [TestNoListMakesAProduct] for the writes: a list of n
// items writes the labels and the properties of an entity once, not n times.
func TestNoWriteListMakesAProduct(t *testing.T) {
	testfw.Begin(t)
	for i := range writeConstructs {
		c := &writeConstructs[i]
		text := func(n int) string {
			var s strings.Builder
			s.WriteString("CREATE (z:Z)-[r:R]->() WITH z, r, 1 AS v ")
			c.write(&s, "a", 0, n)
			return s.String()
		}
		per := (len(text(200)) - len(text(100))) / 100
		last := uint64(0)
		for _, size := range []int{7 << 10, 14 << 10} {
			// A graph for each run: MERGE would find what the one before created. The
			// parser learns the shape on the first.
			bytes, err := uint64(0), error(nil)
			for i := range 3 {
				e := mem3378Engine(t, &EngineOptions{MemoryBudget: -1, PlanCacheCapacity: 1})
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				_, err = mem3378Drain(e.RunInTx(t.Context(), text(size/per), nil))
				runtime.ReadMemStats(&after)
				if n := after.TotalAlloc - before.TotalAlloc; i == 0 || n < bytes {
					bytes = n
				}
			}
			if err != nil {
				t.Errorf("%s: %v", c.name(), err)
				break
			}
			if last > 0 && bytes > 3*last {
				t.Errorf("%s: %d KB for a text of %d bytes, %d KB for half of it", c.name(), bytes>>10, size, last>>10)
			}
			last = bytes
		}
	}
}

// writeItem returns a random item of SET on the variable name.
func writeItem(r *rand.Rand, name string) string {
	key := func() string { return fmt.Sprintf("k%d", r.IntN(5)) }
	if name == "z" && r.IntN(5) == 0 {
		s := "z"
		for range 1 + r.IntN(4) {
			s += fmt.Sprintf(":L%d", r.IntN(4))
		}
		return s
	}
	values := []string{
		fmt.Sprint(r.IntN(9)), "'text'", "null", "v", "v + 1", "[v, 2]", "$p",
		name + "." + key(), name + "." + key() + " + 1", "coalesce(" + name + "." + key() + ", 7)",
		"size(keys(" + name + "))", "abs(-3)", "toUpper('a' + $s)", "coalesce(m.a.k1, 1)", "alias." + key(), "m.a", "m.a.k1", "l[0].k2",
		"CASE WHEN " + name + "." + key() + " IS NULL THEN 1 ELSE 2 END",
	}
	return name + "." + key() + " = " + values[r.IntN(len(values))]
}

// TestWriteListsEqualTheirItems applies random lists of SET items as one clause, and one
// item at a time, to two equal graphs: the nodes, the relationships, the indexes and the
// numbers of effects are the same. It covers a value that reads what an earlier item
// wrote, by its name, by an alias, and through a container.
func TestWriteListsEqualTheirItems(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	setup := []string{
		"CREATE INDEX FOR (n:L1) ON (n.k1)",
		"CREATE INDEX FOR (n:Z) ON (n.k2)",
		"CREATE INDEX FOR ()-[r:R]-() ON (r.k1)",
		"CREATE (:Z {k0: 1, k1: 2})-[:R {k1: 5, k3: 'x'}]->(:Other {k1: 2})",
	}
	reads := []string{
		"MATCH (n) RETURN labels(n) AS l, properties(n) AS p, id(n) AS i ORDER BY i",
		"MATCH ()-[r]->() RETURN properties(r) AS p",
		"MATCH (n:L0) RETURN count(n) AS c", "MATCH (n:L1) RETURN count(n) AS c", "MATCH (n:L2) RETURN count(n) AS c",
		"MATCH (n:L1)-[r]->(m) RETURN count(r) AS c",
		"UNWIND range(0, 9) AS i MATCH (n:L1 {k1: i}) RETURN i, count(n) AS c ORDER BY i",
		"UNWIND range(0, 9) AS i MATCH (n:Z {k2: i}) RETURN i, count(n) AS c ORDER BY i",
		"UNWIND range(0, 9) AS i MATCH ()-[r:R {k1: i}]->() RETURN i, count(r) AS c ORDER BY i",
	}
	params, err := BindParams(map[string]any{"p": int64(3), "s": "b"})
	if err != nil {
		t.Fatal(err)
	}
	head := "MATCH (z:Z)-[r:R]->() WITH z, r, 4 AS v, %s AS alias, {a: %s} AS m, [%s] AS l "
	run := func(e *Engine, q string) (string, string) {
		res, err := e.RunInTx(t.Context(), q, params)
		if err != nil {
			return "", err.Error()
		}
		var s strings.Builder
		for res.Next() {
			rec := res.Record()
			for _, c := range res.Columns() {
				fmt.Fprint(&s, rec[c], " ")
			}
			s.WriteString("| ")
		}
		if err := res.Err(); err != nil {
			_ = res.Close()
			return "", err.Error()
		}
		if err := res.Close(); err != nil {
			return "", err.Error()
		}
		return s.String(), ""
	}
	failed := 0
	for range testfw.AtLeast(r, 60) {
		one, each := mem3378Engine(t, &EngineOptions{}, setup...), mem3378Engine(t, &EngineOptions{}, setup...)
		name := []string{"z", "r"}[r.IntN(2)]
		begin := fmt.Sprintf(head, name, name, name)
		items := make([]string, 2+r.IntN(7))
		for i := range items {
			items[i] = writeItem(r, name)
		}
		list := begin + "SET " + strings.Join(items, ", ") + " RETURN properties(z) AS p, labels(z) AS l, properties(r) AS q, properties(alias) AS a"
		_, wantErr := "", ""
		for _, it := range items {
			if _, wantErr = run(each, begin+"SET "+it); wantErr != "" {
				break
			}
		}
		got, gotErr := run(one, list)
		if (gotErr == "") != (wantErr == "") {
			t.Fatalf("%s\nas a list: %q\nitem by item: %q", list, gotErr, wantErr)
		}
		if gotErr != "" {
			failed++
			continue // the list is undone, the items before the error are not
		}
		if want, _ := run(each, begin+"RETURN properties(z) AS p, labels(z) AS l, properties(r) AS q, properties(alias) AS a"); got != want {
			t.Fatalf("%s\nreturns %s\nwant %s", list, got, want)
		}
		for _, q := range reads {
			g, _ := run(one, q)
			if w, _ := run(each, q); g != w {
				t.Fatalf("%s\nthen %s: %s\nwant %s", list, q, g, w)
			}
		}
	}
	t.Logf("%d lists failed", failed)
}
