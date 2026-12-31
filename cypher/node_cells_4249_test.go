package cypher

// node_cells_4249_test.go — the properties of a node that was read are found with one pass over its
// block, and without a question for the snapshot or for a name (rmp #4249,
// docs/design-property-cells.md).
//
// Layer: short.

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestOnePassForEachRow_4249 counts what the expressions over a scan, a seek and an expansion do to
// find the properties of a row: one pass over the block of each node, no search, and no question
// for the snapshot but the one that goes with each read of the store and, where the operators are
// used again, one for the execution.
func TestOnePassForEachRow_4249(t *testing.T) {
	testfw.Begin(t)
	const n = 60
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	seed4218(t, e, n)
	c := countNodeReads(t, e)
	for _, tc := range []struct{ name, q, plan string }{
		{"scan, filter decided in the scan", "MATCH (n:S) WHERE n.a > 0 AND n.i > 0 AND n.t <> 'x' RETURN n.t + n.s AS v, n.i + n.a AS w", "NodeByLabelScan"},
		{"scan, boxed filter", "MATCH (n:S) WHERE n.a + n.i > 3 RETURN n.t + n.s AS v, n.i + n.a AS w", "NodeByLabelScan"},
		{"scan, one property twice", "MATCH (n:S) WHERE n.i > 0 AND n.i < 50 RETURN n.i + n.i AS v", "NodeByLabelScan"},
		{"scan, sort", "MATCH (n:S) WITH n ORDER BY n.s + n.t, n.i + 0 RETURN count(n) AS v", "Sort"},
		{"scan, aggregation", "MATCH (n:S) RETURN n.a + 0 AS g, sum(n.i + n.a) AS s, max(n.s + '') AS m", "Aggregat"},
		{"seek", "MATCH (n:S {k: 'same'}) RETURN n.a + n.i AS v, n.s + n.t AS w", "NodeByIndexSeek"},
		{"seek, filter", "MATCH (n:S {k: 'same'}) WITH n WHERE n.a > 1 AND n.t <> 'x' RETURN n.a + n.i AS v, n.s + n.t AS w", "NodeByIndexSeek"},
		{"expansion, filter", "MATCH (:Hub)-[:R]->(n) WHERE n.a > 1 AND n.i > 2 RETURN n.s + n.t AS v, n.a + n.i AS w", "Expand"},
		{"expansion, both ends", "MATCH (n:S)<-[:R]-(h) WHERE n.a + n.i > 3 RETURN n.s + n.t AS v, n.i AS w, id(h) AS h", "Expand"},
	} {
		if plan := explainOK(t, e, tc.q); !strings.Contains(plan, tc.plan) {
			t.Fatalf("%s: no %s in the plan:\n%s", tc.name, tc.plan, plan)
		}
		// Twice: the first execution finds the tokens of the names.
		for _, first := range []bool{true, false} {
			c.reset()
			if rows, err := rows4171(t.Context(), e, tc.q); err != nil || len(rows) == 0 {
				t.Fatalf("%s: %d rows (%v)", tc.name, len(rows), err)
			}
			whole, handed := c.whole.Load(), c.handed.Load()
			if whole < n || c.passes.Load() != whole || c.searches.Load() != 0 {
				t.Errorf("%s: %d nodes read, %d passes over a block, %d searches", tc.name, whole, c.passes.Load(), c.searches.Load())
			}
			// What a scan or a seek handed on costs no question. The question whether a node
			// exists, which id(h) asks of a node that nothing else reads, costs one.
			if got, reads := c.snapshots.Load(), whole-handed+c.existence.Load(); got < reads || got > reads+1 {
				t.Errorf("%s: %d questions for the snapshot, %d nodes read or looked for by an expression", tc.name, got, reads)
			}
			if got := c.names.Load(); !first && got != 0 || got > 8 {
				t.Errorf("%s: %d questions for a name (first execution: %v)", tc.name, got, first)
			}
		}
	}
}

// TestOnePassInWrites_4249: a statement that writes asks for the snapshot after a write only, and a
// name that no node has is asked for once for each snapshot.
func TestOnePassInWrites_4249(t *testing.T) {
	testfw.Begin(t)
	counts := map[string][2]int64{}
	for i, n := range []int{50, 500} {
		e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
		seed4218(t, e, n)
		c := countNodeReads(t, e)
		for _, q := range []string{
			"MATCH (n:S) WHERE n.a + n.i < 0 SET n.b = 1",
			"MATCH (n:S) WHERE n.a = 1 AND n.i + n.a < 0 SET n.b = 1",
			"MATCH (n:S) WHERE n.a + n.i > 0 WITH sum(n.i + n.a) AS s CREATE (:Sum {s: s})",
			"MATCH (n:S) WHERE n.nobody IS NOT NULL OR n.a + n.i < 0 SET n.b = 1",
			"MATCH (n:S) WHERE n.nobody IS NOT NULL OR n.a + n.i < 0 RETURN n.nobody AS v",
		} {
			c.reset()
			if _, err := rows4171(t.Context(), e, q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			if whole := c.whole.Load(); whole != int64(n) || c.passes.Load() != whole || c.searches.Load() != 0 {
				t.Errorf("%d nodes, %s: %d read, %d passes, %d searches", n, q, whole, c.passes.Load(), c.searches.Load())
			}
			got := counts[q]
			got[i] = c.snapshots.Load() + c.names.Load()
			if counts[q] = got; i == 1 && got[0] != got[1] {
				t.Errorf("%s: %d questions for a snapshot or a name with 50 nodes, %d with 500", q, got[0], got[1])
			}
		}
	}
}

// TestCellsAgree_4249 compares the rows of random statements of an engine that keeps nodes, with
// their cells, with those of one that keeps none and searches each block: nodes with few and with
// many properties of every kind, deleted ones, chained rows, and writes between the reads.
func TestCellsAgree_4249(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	const props, nodes = 22, 40 // more names than a table holds
	values := []string{"0", "1", "2", "7", "1.5", "'a'", "'b'", "true", "[1, 2]", "date('2020-01-01')"}
	long := "'" + strings.Repeat("long ", 2000) + "'" // stored outside the node
	pick := func(from ...string) string { return from[r.IntN(len(from))] }
	prop := func() string { return fmt.Sprintf("p%d", r.IntN(props)) }
	var q strings.Builder
	q.WriteString("CREATE (:Other)")
	for i := range nodes {
		fmt.Fprintf(&q, ", (:V {i: %d, k: 'k%d'", i, i%4)
		dense := r.IntN(3) != 0
		for p := range props {
			if dense && r.IntN(4) != 0 || !dense && r.IntN(10) == 0 {
				v := pick(values...)
				if r.IntN(50) == 0 {
					v = long
				}
				fmt.Fprintf(&q, ", p%d: %s", p, v)
			}
		}
		q.WriteString("})")
	}
	for _, q := range []string{
		"CREATE INDEX FOR (n:V) ON (n.k)", q.String(),
		"MATCH (n:V), (m:V) WHERE m.i = (n.i * 3 + 1) % 40 OR m.i = (n.i * 7 + 2) % 40 CREATE (n)-[:R]->(m)",
	} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatal(err)
		}
	}
	leaf := func(v string) string {
		p := v + "." + prop()
		switch r.IntN(7) {
		case 0:
			return p + " IS NULL"
		case 1:
			return p + " IN [0, 1, 'a']"
		case 2:
			return p + " = " + v + "." + prop()
		case 3:
			return v + ".i > " + fmt.Sprint(r.IntN(nodes))
		case 4:
			return "coalesce(" + p + ", " + v + "." + prop() + ", 1) <> 'b'"
		}
		return p + " " + pick("=", "<>", "<", ">=") + " " + pick("0", "1", "'a'", "1.5")
	}
	where := func(v string) string {
		return leaf(v) + pick("", " AND "+leaf(v), " OR "+leaf(v), " AND "+leaf(v)+" AND "+leaf(v))
	}
	statement := func(write bool) string {
		var b strings.Builder
		b.WriteString(pick("MATCH (n:V)", "MATCH (n:V {k: 'k1'})", "MATCH (o:Other) MATCH (n:V)", "UNWIND ['k1', 'k2'] AS key MATCH (n:V {k: key})"))
		if r.IntN(4) != 0 {
			b.WriteString(" WHERE " + where("n"))
		}
		m := pick("n", "m")
		if m == "m" {
			b.WriteString(pick(" MATCH (n)-[:R]->(m)", " OPTIONAL MATCH (n)-[:R]->(m)", " OPTIONAL MATCH (n)<-[:R]-(m)") + " WHERE " + where("m"))
		}
		set := func(other string) {
			if write {
				b.WriteString(pick(" SET n."+prop()+" = coalesce(n.i, 0) + 1", " SET n."+prop()+" = n."+prop(), " REMOVE n."+prop(),
					" SET "+other+".p"+fmt.Sprint(r.IntN(props))+" = 'new'", " SET n.late"+fmt.Sprint(r.IntN(3))+" = n.i"))
			}
		}
		set(m)
		b.WriteString(" WITH n, " + m + " AS x, n." + prop() + " AS a")
		if r.IntN(2) == 0 {
			b.WriteString(" ORDER BY n.i, x.i, x." + prop())
		}
		if r.IntN(2) == 0 {
			b.WriteString(" WHERE " + where("x"))
		}
		set("x")
		if !write && r.IntN(3) == 0 {
			b.WriteString(" UNWIND [1, 2] AS u")
		}
		if r.IntN(4) == 0 {
			fmt.Fprintf(&b, " RETURN n.%s AS g, count(x.%s) AS c, min(x.i) AS s, n.k AS h", prop(), prop())
		} else {
			fmt.Fprintf(&b, " RETURN n.i AS i, x.i AS j, a, n.%s AS b, x.%s AS c, n.late1 AS d, x['%s'] AS f, n.%s = x.%s AS g", prop(), prop(), prop(), prop(), prop())
		}
		return b.String()
	}
	rows := 0
	for range testfw.AtLeast(r, 60) {
		qs := []string{statement(false), statement(true), statement(false), "MATCH (n:V) WHERE n.i % 5 = " + fmt.Sprint(r.IntN(5)) + " DETACH DELETE n", statement(false), statement(true)}
		var got [2][]string
		for arm := range got {
			e.disableKeptNodesForTest = arm == 1
			tx, err := e.BeginTx(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, q := range qs {
				read, err := drain4171(tx.Exec(q, nil))
				if err != nil {
					t.Fatalf("%s: %v", q, err)
				}
				got[arm] = append(append(got[arm], q), read...)
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			read, err := rows4171(t.Context(), e, qs[0]) // at the snapshot of a reader
			if err != nil {
				t.Fatalf("%s: %v", qs[0], err)
			}
			got[arm] = append(got[arm], read...)
		}
		if rows += len(got[0]); !slices.Equal(got[0], got[1]) {
			for i := range min(len(got[0]), len(got[1])) {
				if got[0][i] != got[1][i] {
					t.Fatalf("%s:\n row %d with cells %s\n without         %s", strings.Join(qs, "\n"), i, got[0][i], got[1][i])
				}
			}
			t.Fatalf("%s: %d rows with cells, %d without", strings.Join(qs, "\n"), len(got[0]), len(got[1]))
		}
	}
	e.disableKeptNodesForTest = false
	if rows < 1000 {
		t.Errorf("%d rows: the test shows little", rows)
	}
}

// TestCellsFollowNewKeys_4249: a name that was no property key when it was first read is one as soon
// as the statement, or another one before the next execution, has written it.
func TestCellsFollowNewKeys_4249(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	const read = "MATCH (n:P) RETURN n.b + 0 AS b, n.x2 AS x2, n.x3 AS x3"
	for _, tc := range []struct{ q, want string }{
		{"CREATE (:P {a: 1, b: 2})", "[]"},
		{read, "[[expr.IntegerValue:2 expr.nullValue:null expr.nullValue:null]]"},
		{"MATCH (n:P) WHERE n.x1 IS NULL SET n.x1 = 5 RETURN n.x1 AS x, n.a AS a", "[[expr.IntegerValue:5 expr.IntegerValue:1]]"},
		{"MATCH (n:P) WITH n, n.x2 AS old SET n.x2 = 6 WITH n, old WHERE n.x2 = 6 RETURN old AS o, n.x2 AS x, n.b AS b", "[[expr.nullValue:null expr.IntegerValue:6 expr.IntegerValue:2]]"},
		{read, "[[expr.IntegerValue:2 expr.IntegerValue:6 expr.nullValue:null]]"},
		{"MATCH (n:P) SET n.x3 = 7", "[]"},
		{read, "[[expr.IntegerValue:2 expr.IntegerValue:6 expr.IntegerValue:7]]"},
		{"MATCH (n:P) REMOVE n.x2, n.b", "[]"},
		{read, "[[expr.nullValue:null expr.nullValue:null expr.IntegerValue:7]]"},
	} {
		got, err := rows4171(t.Context(), e, tc.q)
		if err != nil || fmt.Sprint(got) != tc.want {
			t.Errorf("%s:\n got  %v (%v)\n want %s", tc.q, got, err, tc.want)
		}
	}
}

// TestCellsInKeptTrees_4249: an execution that uses the operators of the one before reads the node
// again, whatever was written between.
func TestCellsInKeptTrees_4249(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	for _, q := range []string{
		"CREATE INDEX FOR (n:K) ON (n.k)",
		"CREATE (:K {k: 'one', a: 1, b: 10}), (:K {k: 'two', a: 2, b: 20})",
	} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatal(err)
		}
	}
	const q = "MATCH (n:K {k: $k}) RETURN n.a + n.b AS v, n.late AS l"
	keys := func() int {
		entry, _, err := e.parseAndAnalyseContext(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		if entry.trees == nil {
			t.Fatal("no tree is kept for the statement")
		}
		return len(entry.scalarUse.nodeUses(entry.plan).keys)
	}
	if got := keys(); got < 3 {
		t.Errorf("the plan reads %d properties", got)
	}
	for i := range 12 {
		for _, k := range []string{"one", "two", "none"} {
			got, err := drain4171(e.RunAny(t.Context(), q, map[string]any{"k": k}))
			want := map[string]string{
				"one": fmt.Sprintf("[[expr.IntegerValue:%d %s]]", 11+i, map[bool]string{true: "expr.nullValue:null", false: fmt.Sprintf("expr.IntegerValue:%d", i)}[i < 6]),
				"two": "[[expr.IntegerValue:22 expr.nullValue:null]]", "none": "[]",
			}[k]
			if err != nil || fmt.Sprint(got) != want {
				t.Fatalf("round %d, %s: %v (%v), want %s", i, k, got, err, want)
			}
		}
		write := "MATCH (n:K {k: 'one'}) SET n.a = n.a + 1"
		if i >= 5 {
			write += fmt.Sprintf(", n.late = %d", i+1)
		}
		if _, err := rows4171(t.Context(), e, write); err != nil {
			t.Fatal(err)
		}
	}
}

// TestSnapshotOfEachUse_4249: the snapshot that the kept nodes of a tree know is that of one use of
// the tree, also when nothing has released them since.
func TestSnapshotOfEachUse_4249(t *testing.T) {
	testfw.Begin(t)
	e := seed4194(t)
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	view := *e.g.ReadAt(snap)
	tree := &readTree{}
	tree.bind(t.Context(), e, &view, snap, nil, time.Now(), nil)
	n := newNodeReads(&tree.src, 1)
	n.reader(&tree.src).snapshot(true)
	if _, known := n.current(); !known {
		t.Error("the snapshot of this use is asked for again")
	}
	tree.bind(t.Context(), e, &view, snap, nil, time.Now(), nil)
	if s, known := n.current(); known {
		t.Errorf("the next use reads at the snapshot %+v of the one before", s)
	}
}

// TestCellTable_4249: the positions of the names of a plan stay, whatever is added, and a full table
// leaves a name to the search.
func TestCellTable_4249(t *testing.T) {
	testfw.Begin(t)
	e := NewEngine(lpgtest.StringFloat64(t))
	var set strings.Builder
	for i := range 20 {
		fmt.Fprintf(&set, ", p%d: %d", i, i)
	}
	if _, err := rows4171(t.Context(), e, "CREATE (:L {z: 0"+set.String()+"})"); err != nil {
		t.Fatal(err)
	}
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	ps := pagedOf(e.g.ReadAt(snap))
	var id uint64
	pagedWalkLabel(ps, "L", func(n graph.NodeID) bool { id = uint64(n); return false })
	uses := &nodeUses{keys: []string{"p3", "gone", "z"}}
	uses.cells.Store(unaskedCells(uses.keys))
	c := countNodeReads(t, e)
	for range 2 {
		reads := newNodeReads(ps, 1)
		reads.uses, reads.own.table = uses, uses.cells.Load()
		for round := range 2 {
			for i := range 20 {
				name := fmt.Sprintf("p%d", i)
				if v, ok := reads.NodeProperty(id, name); !ok || v != expr.Value(expr.IntegerValue(i)) {
					t.Fatalf("round %d: %s is %v", round, name, v)
				}
				if v, ok := reads.NodeProperty(id, "gone"); ok {
					t.Fatalf("a property that no node has is %v", v)
				}
			}
		}
		for i, name := range uses.keys {
			if at := reads.own.table.position(name, reads.bindCell(name)); at != i || int(reads.bindCell(name)) != i+1 {
				t.Errorf("%s is at %d, bound to %d, want %d", name, at, reads.bindCell(name), i)
			}
		}
		if got := len(reads.own.table.names); got != 16 {
			t.Errorf("%d names in a full table", got)
		}
		reads.ReleaseReads()
	}
	if c.whole.Load() != 2 || c.searches.Load() == 0 {
		t.Errorf("%d reads of one node by two builds, %d searches for the names without a place", c.whole.Load(), c.searches.Load())
	}
	if got := uses.cells.Load(); !slices.Equal(got.names[:3], uses.keys) || len(got.keys) != 15 {
		t.Errorf("the plan has the names %v and %d tokens", got.names, len(got.keys))
	}
	// A position of another table is not believed.
	if at := uses.cells.Load().position("z", 1); at != 2 {
		t.Errorf("z was found at %d", at)
	}
	if at := noCells.position("z", 1); at != -1 {
		t.Errorf("z was found at %d in the empty table", at)
	}
}
