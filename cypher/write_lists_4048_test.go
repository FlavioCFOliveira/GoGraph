package cypher

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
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

// writeItem returns a random clause that writes one item to the variable name, and whether
// ON MATCH SET can have it. The values of plain read only what every form of the test binds.
func writeItem(r *rand.Rand, name string, plain bool) (clause string, onMatch bool) {
	key := func() string { return fmt.Sprintf("k%d", r.IntN(5)) }
	labels := func() string {
		s := ""
		for range 1 + r.IntN(4) {
			s += fmt.Sprintf(":L%d", r.IntN(4))
		}
		return s
	}
	values := []string{
		fmt.Sprint(r.IntN(9)), "'text'", "null", "$p", name + "." + key(), name + "." + key() + " + 1",
		"coalesce(" + name + "." + key() + ", 7)", "size(keys(" + name + "))", "abs(-3)", "toUpper('a' + $s)",
		"CASE WHEN " + name + "." + key() + " IS NULL THEN 1 ELSE 2 END",
	}
	maps := []string{"{" + key() + ": 1, k7: 'x'}", "{" + key() + ": null, " + key() + "x: 2}", "{}", "$map", "{k0: " + name + "." + key() + ", k1: 3}"}
	if !plain {
		values = append(values, "v", "v + 1", "[v, 2]", "coalesce(m.a.k1, 1)", "alias."+key(), "m.a", "m.a.k1", "l[0].k2")
		maps = append(maps, "alias", "o", "r", "properties(alias)", "null")
	}
	switch n := r.IntN(12); {
	case n < 6:
		return "SET " + name + "." + key() + " = " + values[r.IntN(len(values))], true
	case n < 7:
		return "SET " + name + " += " + maps[r.IntN(len(maps))], true
	case n < 8:
		return "SET " + name + " = " + maps[r.IntN(len(maps))], true
	case n < 9 && !plain:
		return "REMOVE " + name + "." + key(), false
	case n < 10 && !plain && name != "r":
		return "REMOVE " + name + labels(), false
	case name != "r":
		return "SET " + name + labels(), true
	}
	return "SET " + name + ".k9 = 1", true
}

// joinClauses writes clauses of one item as clauses of several: those of one kind that
// follow one another are one list.
func joinClauses(items []string) string {
	var b strings.Builder
	last := ""
	for _, it := range items {
		kind, item, _ := strings.Cut(it, " ")
		if kind == last {
			b.WriteString(", " + item)
		} else {
			b.WriteString(" " + it)
		}
		last = kind
	}
	return b.String()
}

// TestWriteListsEqualTheirItems applies random lists of items of SET and REMOVE, and of ON
// MATCH SET, in one statement, and one item for each statement to an equal graph: the
// nodes, the relationships, the indexes and the numbers of effects are the same, and so is
// whether a constraint refuses them. A list that fails leaves the graph as it was. The
// items write to several variables, two of which can hold one entity, and their values read
// what earlier items wrote, by its name, by an alias, and through a container.
func TestWriteListsEqualTheirItems(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	setup := []string{
		"CREATE INDEX FOR (n:L1) ON (n.k1)",
		"CREATE INDEX FOR (n:Z) ON (n.k2)",
		"CREATE INDEX FOR ()-[r:R]-() ON (r.k1)",
		"CREATE CONSTRAINT FOR (n:L2) REQUIRE n.k3 IS UNIQUE",
		"CREATE (:Z {k0: 1, k1: 2})-[:R {k1: 5, k3: 'x'}]->(:Other {k1: 2}), (:L2 {k3: 1}), (:L2 {k3: 3})",
	}
	reads := []string{
		// The order of labels() is that in which the labels were first used in the store.
		"MATCH (n) RETURN properties(n) AS p, id(n) AS i ORDER BY i",
		"MATCH (n) UNWIND labels(n) AS l RETURN id(n) AS i, l ORDER BY i, l",
		"MATCH ()-[r]->() RETURN properties(r) AS p",
		"MATCH (n:L0) RETURN count(n) AS c", "MATCH (n:L1) RETURN count(n) AS c", "MATCH (n:L2) RETURN count(n) AS c",
		"MATCH (n:L1)-[r]->(m) RETURN count(r) AS c",
		"UNWIND range(0, 9) AS i MATCH (n:L1 {k1: i}) RETURN i, count(n) AS c ORDER BY i",
		"UNWIND range(0, 9) AS i MATCH (n:L2 {k3: i}) RETURN i, count(n) AS c ORDER BY i",
		"UNWIND range(0, 9) AS i MATCH (n:Z {k2: i}) RETURN i, count(n) AS c ORDER BY i",
		"UNWIND range(0, 9) AS i MATCH ()-[r:R {k1: i}]->() RETURN i, count(r) AS c ORDER BY i",
	}
	params, err := BindParams(map[string]any{"p": int64(3), "s": "b", "map": map[string]any{"k1": int64(4), "k2": nil, "k3": "m"}})
	if err != nil {
		t.Fatal(err)
	}
	var effects exec.QueryCounters
	run := func(e *Engine, q string) (rows, failure string) {
		effects = exec.QueryCounters{}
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
		err = errors.Join(res.Err(), res.Close())
		if c := res.Counters(); c != nil {
			effects = *c
		}
		if err != nil {
			return "", err.Error()
		}
		return s.String(), ""
	}
	state := func(e *Engine) (s string) {
		for _, q := range reads {
			rows, failure := run(e, q)
			s += q + ": " + rows + failure + "\n"
		}
		return s
	}
	forms := []struct {
		begin, list string // list takes the items after ON MATCH SET; empty for clauses
		names       []string
		// replacesLess says that the form counts only the properties that go in `r = {…}`,
		// where SET counts those that get a new value too.
		replacesLess bool
	}{
		{begin: "MATCH (z:Z)-[r:R]->(o) WITH z, r, o, 4 AS v, z AS alias, {a: z} AS m, [z] AS l ", names: []string{"z"}},
		{begin: "MATCH (z:Z)-[r:R]->(o) WITH z, r, o, 4 AS v, r AS alias, {a: r} AS m, [r] AS l ", names: []string{"r"}},
		{begin: "MATCH (z:Z)-[r:R]->(o) WITH z, r, o, 4 AS v, z AS alias, {a: o} AS m, [r] AS l ", names: []string{"z", "r", "o", "alias"}},
		{begin: "MATCH (z:Z)-[r:R]->(o) ", list: "MERGE (z:Z)", names: []string{"z"}},
		{begin: "MATCH (z:Z)-[r:R]->(o) ", list: "MATCH (z:Z)-[:R]->(o) MERGE (z)-[r:R]->(o)", names: []string{"r"}, replacesLess: true},
		{begin: "MATCH (z:Z)-[r:R]->(o) ", list: "MERGE (z:Z)-[r:R]->(o:Other)", names: []string{"z", "r", "o"}},
	}
	failed, done := 0, 0
	for range testfw.AtLeast(r, 120) {
		one, each := mem3378Engine(t, &EngineOptions{}, setup...), mem3378Engine(t, &EngineOptions{}, setup...)
		form := forms[r.IntN(len(forms))]
		items := make([]string, 2+r.IntN(8))
		for i := range items {
			for ok := false; !ok; ok = ok || form.list == "" {
				items[i], ok = writeItem(r, form.names[r.IntN(len(form.names))], form.list != "")
			}
		}
		list := form.begin + strings.Join(items, " ")
		if form.list != "" {
			list = form.list + " ON MATCH SET " + strings.ReplaceAll(strings.Join(items, ", "), "SET ", "")
		} else if r.IntN(2) == 0 {
			list = form.begin + joinClauses(items)
		}
		before := state(one)
		wantErr := ""
		var want exec.QueryCounters
		for _, it := range items {
			if _, wantErr = run(each, form.begin+it); wantErr != "" {
				break
			}
			want.PropertiesSet += effects.PropertiesSet
			want.PropertiesRemoved += effects.PropertiesRemoved
			want.LabelsAdded += effects.LabelsAdded
			want.LabelsRemoved += effects.LabelsRemoved
		}
		_, gotErr := run(one, list)
		got := exec.QueryCounters{PropertiesSet: effects.PropertiesSet, PropertiesRemoved: effects.PropertiesRemoved, LabelsAdded: effects.LabelsAdded, LabelsRemoved: effects.LabelsRemoved}
		if strings.Contains(gotErr, "parse error") {
			t.Fatalf("%s: %s", list, gotErr)
		}
		if (gotErr == "") != (wantErr == "") {
			t.Fatalf("%s\nas a list: %q\nitem by item: %q", list, gotErr, wantErr)
		}
		if gotErr != "" {
			failed++
			if after := state(one); after != before {
				t.Fatalf("%s\nfails with %s and leaves\n%s\nof\n%s", list, gotErr, after, before)
			}
			continue
		}
		done++
		if form.replacesLess && strings.Contains(list, "r = ") {
			want.PropertiesRemoved = got.PropertiesRemoved
		}
		if got != want {
			t.Fatalf("%s\nhas the effects %+v, want %+v", list, got, want)
		}
		if g, w := state(one), state(each); g != w {
			t.Fatalf("%s\nleaves\n%s\nwant\n%s", list, g, w)
		}
	}
	t.Logf("%d lists done, %d failed", done, failed)
	if done < 20 {
		t.Errorf("only %d lists were done", done)
	}
}

// writtenBytes runs q and returns the bytes of undo and of log it wrote.
func writtenBytes(t *testing.T, e *Engine, q string, params map[string]expr.Value) (undo, log uint64) {
	t.Helper()
	c := pagedGraphOf(e.g).Components()
	undo, log = c.Undo.Stats().Bytes, c.WAL.Stats().Bytes
	if _, err := mem3378Drain(e.RunInTx(t.Context(), q, params)); err != nil {
		t.Fatalf("%.80s: %v", q, err)
	}
	return c.Undo.Stats().Bytes - undo, c.WAL.Stats().Bytes - log
}

// TestWritesGrowWithTheirData writes n and 2n properties, or labels, of one entity in every
// form: twice the data makes at most some twice the undo and twice the log.
func TestWritesGrowWithTheirData(t *testing.T) {
	testfw.Begin(t).Parallel()
	const some = 700
	text := func(n int, item, sep string) string { // item with # and ##, of n numbers
		s := make([]string, n)
		for i := range s {
			s[i] = strings.ReplaceAll(item, "#", fmt.Sprint(i))
		}
		return strings.Join(s, sep)
	}
	for _, c := range []struct {
		name  string
		setup func(n int) string
		q     func(n int) string
	}{
		{"SET n = $map", nil, func(int) string { return "MATCH (z:Z) SET z = $map" }},
		{"SET n = $map over other keys", func(n int) string { return "MATCH (z:Z) SET z += {" + text(n, "old#: #", ", ") + "}" }, func(int) string { return "MATCH (z:Z) SET z = $map" }},
		{"SET n += $map", nil, func(int) string { return "MATCH (z:Z) SET z += $map" }},
		{"SET n = {}", func(int) string { return "MATCH (z:Z) SET z += $map" }, func(int) string { return "MATCH (z:Z) SET z = {}" }},
		{"SET n = null values", func(int) string { return "MATCH (z:Z) SET z += $map" }, func(n int) string { return "MATCH (z:Z) SET z += {" + text(n, "k#: null", ", ") + "}" }},
		{"SET n = other node", func(int) string { return "CREATE (:Src $map)" }, func(int) string { return "MATCH (z:Z), (s:Src) SET z = s" }},
		{"SET n = properties()", func(int) string { return "CREATE (:Src $map)" }, func(int) string { return "MATCH (z:Z), (s:Src) SET z = properties(s)" }},
		{"SET r = $map", nil, func(int) string { return "MATCH ()-[r:R]->() SET r = $map" }},
		{"SET r = $map over it", func(int) string { return "MATCH ()-[r:R]->() SET r = $map" }, func(int) string { return "MATCH ()-[r:R]->() SET r = $map" }},
		{"SET r = other node", func(int) string { return "CREATE (:Src $map)" }, func(int) string { return "MATCH ()-[r:R]->(), (s:Src) SET r = s" }},
		{"REMOVE n.k", func(int) string { return "MATCH (z:Z) SET z += $map" }, func(n int) string { return "MATCH (z:Z) REMOVE " + text(n, "z.k#", ", ") }},
		{"REMOVE r.k", func(int) string { return "MATCH ()-[r:R]->() SET r += $map" }, func(n int) string { return "MATCH ()-[r:R]->() REMOVE " + text(n, "r.k#", ", ") }},
		{"SET n.k = null", func(int) string { return "MATCH (z:Z) SET z += $map" }, func(n int) string { return "MATCH (z:Z) SET " + text(n, "z.k# = null", ", ") }},
		{"SET n.k of two nodes in turns", nil, func(n int) string { return "MATCH (z:Z)-[r:R]->(o) SET " + text(n/2, "z.k# = 1, o.k# = r.x", ", ") }},
		{"SET properties and labels in turns", nil, func(n int) string { return "MATCH (z:Z) SET " + text(n/2, "z.k# = 1, z:L#", ", ") }},
		{"SET and REMOVE in turns", func(int) string { return "MATCH (z:Z) SET z += $map" }, func(n int) string { return "MATCH (z:Z) " + text(n/2, "SET z.n# = 1 REMOVE z.k#", " ") }},
		{"SET n += of one key", nil, func(n int) string { return "MATCH (z:Z) SET " + text(n/3, "z += {k#: 1}", ", ") }},
		{"PROFILE SET n.k", nil, func(n int) string { return "PROFILE MATCH (z:Z) SET " + text(n/2, "z.k# = 1, z:L#", ", ") }},
		{"SET n:A:B", nil, func(n int) string { return "MATCH (z:Z) SET z" + text(n, ":L#", "") }},
		{"REMOVE n:A:B", func(n int) string { return "MATCH (z:Z) SET z" + text(n, ":L#", "") }, func(n int) string { return "MATCH (z:Z) REMOVE z" + text(n, ":L#", "") }},
		{"ON CREATE SET items", nil, func(n int) string { return "MERGE (m:M) ON CREATE SET " + text(n, "m.k# = #", ", ") }},
		{"ON CREATE SET computed items", nil, func(n int) string { return "MERGE (m:M) ON CREATE SET " + text(n, "m.k# = abs(#)", ", ") }},
		{"ON MATCH SET items", nil, func(n int) string { return "MERGE (z:Z) ON MATCH SET " + text(n, "z.k# = #", ", ") }},
		{"ON MATCH SET n = $map", func(int) string { return "MATCH (z:Z) SET z = $map" }, func(int) string { return "MERGE (z:Z) ON MATCH SET z = $map" }},
		{"ON CREATE SET of a relationship", nil, func(n int) string {
			return "MATCH (z:Z) MERGE (z)-[q:Q]->(z) ON CREATE SET " + text(n, "q.k# = #", ", ")
		}},
		{"ON MATCH SET r = map", func(int) string { return "MATCH ()-[r:R]->() SET r = $map" }, func(n int) string {
			return "MATCH (z:Z)-[:R]->(o) MERGE (z)-[r:R]->(o) ON MATCH SET r = {" + text(n, "x#: 1", ", ") + "}"
		}},
		{"ON CREATE SET of a pattern", nil, func(n int) string {
			return "MERGE (a:P)-[q:Q]->(b:P2) ON CREATE SET " + text(n/3, "a.k# = 1, q.k# = 1, b.k# = 1", ", ")
		}},
		{"CREATE (n $map)", nil, func(int) string { return "CREATE (n $map)" }},
	} {
		var undo, log [2]uint64
		for i, n := range []int{some, 2 * some} {
			e := mem3378Engine(t, &EngineOptions{MemoryBudget: -1}, "CREATE (:Z {k0: 0})-[:R]->(:O)")
			data := make(map[string]any, n)
			for k := range n {
				data[fmt.Sprintf("k%d", k)] = int64(k)
			}
			params, err := BindParams(map[string]any{"map": data})
			if err != nil {
				t.Fatal(err)
			}
			if c.setup != nil {
				writtenBytes(t, e, c.setup(n), params)
			}
			undo[i], log[i] = writtenBytes(t, e, c.q(n), params)
		}
		t.Logf("%-36s undo %7d, %7d bytes; log %8d, %8d", c.name, undo[0], undo[1], log[0], log[1])
		// New pages are logged whole, and the names of new keys and labels too.
		if undo[1] > 3*undo[0]+1000 || log[1] > 3*log[0]+100_000 {
			t.Errorf("%s: %d bytes of undo and %d of log for %d items, %d and %d for twice as many", c.name, undo[0], log[0], some, undo[1], log[1])
		}
		if log[1] > 2_000_000 {
			t.Errorf("%s: %d bytes of log for %d items", c.name, log[1], 2*some)
		}
	}
}
