package cypher

// kept_rows_4143_test.go — the inner rows of a join are read once for each hub (rmp #4143).
//
// Layer: short; TestKeptRowsAgree_4143 draws more statements in the soak layer.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// hubs4143 gives e 12 suppliers (:S {i}), 4 hubs (:H {k, z}) and 240 contracts (:C {i, v, w}), each
// with BY to a hub and TO to a supplier, and a few relationships between the hubs, loops included.
// The hub with k = 3 has the contracts of a supplier of its own only.
func hubs4143(t *testing.T, e *Engine) {
	t.Helper()
	for _, q := range []string{
		"UNWIND range(0, 11) AS i CREATE (:S {i: i})",
		"UNWIND range(0, 3) AS k CREATE (:H {k: k, z: k % 2})",
		"UNWIND range(0, 239) AS i MATCH (s:S {i: i % 12}), (h:H {k: i % 3}) CREATE (:C {i: i, v: i % 7, w: toString(i % 5), b: i})-[:TO]->(s) WITH i, h MATCH (c:C {b: i}) CREATE (c)-[:BY {n: i % 4}]->(h)",
		"MATCH (h:H) MATCH (g:H) WHERE g.k <= h.k CREATE (h)-[:NEXT {n: g.k}]->(g)",
		"MATCH (c:C) WHERE c.i % 10 = 0 SET c:D REMOVE c.v",
	} {
		if err := write4143(t.Context(), e, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// write4143 runs a statement that writes.
func write4143(ctx context.Context, e *Engine, q string) error {
	_, err := ordered4143(e.RunAny(ctx, q, nil))
	return err
}

// rows4143 returns the rows of q in their order, those before an error included.
func rows4143(ctx context.Context, e *Engine, q string) ([]string, error) {
	res, err := e.RunStreamed(ctx, q, nil)
	return ordered4143(res, err)
}

func ordered4143(res *Result, err error) ([]string, error) {
	if err != nil {
		return nil, err
	}
	rows := []string{}
	for res.Next() {
		row := res.Record()
		cols := make([]string, 0, len(row))
		for _, c := range res.Columns() {
			cols = append(cols, fmt.Sprintf("%T:%v", row[c], row[c]))
		}
		rows = append(rows, strings.Join(cols, " | "))
	}
	return rows, errors.Join(res.Err(), res.Close())
}

// profile4143 runs q and returns the nodes of its plan with the given name, in the order of the plan.
func profile4143(t *testing.T, e *Engine, q, name string) []*exec.PlanNode {
	t.Helper()
	r, err := e.RunAny(t.Context(), "PROFILE "+q, nil)
	if err == nil {
		for r.Next() {
		}
		err = errors.Join(r.Err(), r.Close())
	}
	if err != nil {
		t.Fatalf("PROFILE %s: %v", q, err)
	}
	return named4143(r.Profile(), name)
}

func named4143(n *exec.PlanNode, name string) []*exec.PlanNode {
	var out []*exec.PlanNode
	if n.Name == name {
		out = append(out, n)
	}
	for i := range n.Children {
		out = append(out, named4143(&n.Children[i], name)...)
	}
	return out
}

func engine4143(t *testing.T) *Engine {
	t.Helper()
	return NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
}

const pairs4143 = "MATCH (s:S)<-[:TO]-(:C)-[:BY]->(h:H) WITH DISTINCT s, h, s.i AS x "

// TestKeptRowsRunOnce_4143: PROFILE shows that the kept part runs once for each hub and reads each
// inner row once, while its reader gets all of them, and that the nodes of these rows are read at
// most twice each.
func TestKeptRowsRunOnce_4143(t *testing.T) {
	testfw.Begin(t)
	e := engine4143(t)
	hubs4143(t, e)
	for _, tc := range []struct {
		name, q           string
		outer, rows, read int64 // outer rows of the join, rows given, rows that the part reads
	}{
		{"one hop", pairs4143 + "MATCH (h)<-[:BY]-(o:C) WHERE o.v > x RETURN count(o.w) AS n", 12, 12 * 80, 240},
		{"a filter of the pattern reads the outer row", pairs4143 + "MATCH (h)<-[:BY]-(o {v: x}) RETURN count(o.w) AS n", 12, 12 * 80, 240},
		{"two hops", pairs4143 + "MATCH (h)<-[:BY]-(o)-[:TO]->(p) WHERE o.v > x AND p.i <> x RETURN count(*) AS n", 12, 12 * 80, 240},
		{"both directions, a relationship", pairs4143 + "MATCH (h)-[r:NEXT]-(o) WHERE r.n < x RETURN count(r) AS n", 12, 4 * (4 + 4 + 4), 12},
		{"a hub without rows", pairs4143 + "MATCH (h)<-[:NONE]-(o) RETURN count(o) AS n", 12, 0, 0},
		{"an optional hub", "MATCH (s:S) OPTIONAL MATCH (s)<-[:TO]-(:C {v: 1})-[:BY]->(h:H) WITH s, h MATCH (h)<-[:BY]-(o) RETURN count(o) AS n", -1, -1, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kept := profile4143(t, e, tc.q, "KeptRows")
			if len(kept) != 1 {
				t.Fatalf("%d operators keep rows, want 1", len(kept))
			}
			leaves := named4143(kept[0], "Argument")
			hops := named4143(kept[0], "PagedExpand")
			if tc.rows >= 0 && (kept[0].Rows != tc.rows || hops[0].Rows != tc.read) {
				t.Errorf("%d rows given and %d read, want %d and %d", kept[0].Rows, hops[0].Rows, tc.rows, tc.read)
			}
			if n := leaves[0].Rows; n != 3 {
				t.Errorf("the part ran %d times for 3 hubs", n)
			}
		})
	}

	c := countNodeReads(t, e)
	c.reset()
	if _, err := rows4143(t.Context(), e, pairs4143+"MATCH (h)<-[:BY]-(o) WHERE o.v > x RETURN count(o.w) AS n"); err != nil {
		t.Fatal(err)
	}
	if got := c.whole.Load(); got > 2*240+2*16 {
		t.Errorf("%d nodes read, want each of the 240 at most twice", got)
	}
}

// volatile4143 has a function that the host did not declare pure.
type volatile4143 struct{ expr.FunctionRegistry }

func (r volatile4143) Resolve(name string) (expr.BuiltinFn, bool) {
	if name == "my.host" {
		return func([]expr.Value) (expr.Value, error) { return expr.IntegerValue(1), nil }, true
	}
	return r.FunctionRegistry.Resolve(name)
}

// TestKeptRowsWhere_4143: EXPLAIN shows where rows are kept, and PROFILE agrees.
func TestKeptRowsWhere_4143(t *testing.T) {
	testfw.Begin(t)
	e := NewEngineWithRegistry(lpgtest.StringFloat64(t), volatile4143{funcs.DefaultRegistry})
	hubs4143(t, e)
	for _, tc := range []struct {
		name, q string
		want    bool
	}{
		{"the hub repeats", pairs4143 + "MATCH (h)<-[:BY]-(o) RETURN count(*) AS n", true},
		{"a pure filter", pairs4143 + "MATCH (h)<-[:BY]-(o {v: abs(1)}) RETURN count(*) AS n", true},
		{"with LIMIT", pairs4143 + "MATCH (h)<-[:BY]-(o) RETURN o.i AS n LIMIT 3", true},

		{"one group for each hub", "MATCH (h:H)<-[:BY]-(c) WITH h, min(c.v) AS m MATCH (h)<-[:BY]-(o) WHERE o.v > m RETURN count(*) AS n", false},
		{"distinct hubs", "MATCH (h:H)<-[:BY]-(c) WITH DISTINCT h MATCH (h)<-[:BY]-(o) RETURN count(*) AS n", false},
		{"scanned hubs", "MATCH (h:H) WITH h ORDER BY h.k MATCH (h)<-[:BY]-(o) RETURN count(*) AS n", false},
		{"rand", pairs4143 + "MATCH (h)<-[:BY]-(o {v: toInteger(rand() * 7)}) RETURN count(*) AS n", true}, // the hop below the filter
		{"both ends bound", pairs4143 + "MATCH (h)<-[:BY]-(o)-[:TO]->(s) RETURN count(*) AS n", false},
		{"the lowest hop ends at a bound node", pairs4143 + "MATCH (h)-[:NEXT]->(h) RETURN count(*) AS n", true},
		{"a second pattern", "MATCH (s:S)<-[a:TO]-(c)-[b:BY]->(h), (h)<-[d:BY]-(o) RETURN count(*) AS n", false},
		{"writes", pairs4143 + "MATCH (h)<-[:BY]-(o) SET o.seen = x RETURN count(*) AS n", false},
		{"writes before", "MATCH (c:C {i: 1}) SET c.seen = 1 WITH c MATCH (s:S)<-[:TO]-(:C)-[:BY]->(h:H) WITH s, h MATCH (h)<-[:BY]-(o) RETURN count(*) AS n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(tc.name, "writes") {
				plan, err := e.Explain(tc.q, nil)
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Contains(plan, "KeptRows"); got != tc.want {
					t.Errorf("EXPLAIN: kept %v, want %v:\n%s", got, tc.want, plan)
				}
			}
			if got := len(profile4143(t, e, tc.q, "KeptRows")) > 0; got != tc.want {
				t.Errorf("PROFILE: kept %v, want %v", got, tc.want)
			}
		})
	}
	// What can answer differently the next time runs for every row: it is above the kept part.
	for call, inside := range map[string]bool{
		"toInteger(rand() * 7)": false, "my.host()": false, "datetime.realtime().year": false,
		"date().year": true, "datetime.transaction().year": true, "abs(-3)": true,
	} {
		q := pairs4143 + "MATCH (h)<-[:BY]-(o {v: " + call + "}) RETURN count(*) AS n"
		kept := profile4143(t, e, q, "KeptRows")
		if len(kept) != 1 || (len(named4143(kept[0], "Filter")) != 0) != inside {
			t.Errorf("%s: the filter is in the kept part: %v, want %v", call, !inside, inside)
		}
	}
}

// statement4143 draws a statement whose joins may keep rows.
func statement4143(r *rand.Rand) string {
	pick := func(of ...string) string { return of[r.IntN(len(of))] }
	var q strings.Builder
	q.WriteString(pick(
		"MATCH (s:S)<-[:TO]-(c:C)-[:BY]->(h:H) WITH s.i AS x, h ",
		"MATCH (s:S)<-[:TO]-(c:C)-[:BY]->(h) WHERE c.i < 60 WITH c.v AS x, h ",
		"MATCH (h:H)<-[:BY]-(c:C) WHERE c.i < 40 WITH h, c.i % 5 AS x ",
		"UNWIND [2, null, 0, 2, 1] AS x MATCH (h:H) ",
		"UNWIND [1, 2] AS x OPTIONAL MATCH (:S {i: x})<-[:TO]-(:C {v: 1})-[:BY]->(h) WITH x, h ",
		"MATCH (h:H) WITH collect(h) + [null] + collect(h) AS l UNWIND l AS h WITH h, h.k AS x ",
		"MATCH p = (:H {k: 3})-[:NEXT*1..3]->(:H) WITH p LIMIT 12 UNWIND nodes(p) AS h WITH h, length(p) AS x ",
		"MATCH (h:H)-[:NEXT]->(g:H) WITH g AS h, h.k AS x ",
	))
	if r.IntN(3) == 0 {
		q.WriteString("WITH * ORDER BY x, h.k ")
	}
	q.WriteString("MATCH (h)")
	q.WriteString(pick("<-[y:BY]-", "<-[:BY]-", "<-[y]-", "-[y:NEXT]-", "-[y:NEXT]->", "-[y]-", "<-[:BY|NEXT]-"))
	named := strings.Contains(q.String()[strings.LastIndex(q.String(), "MATCH (h)"):], "[y")
	q.WriteString(pick("(o)", "(o:C)", "(o:D)", "(o {v: 3})", "(o {v: x})", "(o {v: 6 / (h.z + 1)})", "(o {v: 6 / h.z})", "(o {k: h.k})"))
	far := r.IntN(3) == 0
	if far {
		q.WriteString(pick("-[:TO]->(f)", "--(f)", "-[:BY]->(f:H)", "-[:TO]->(f:S)"))
	}
	conds := make([]string, 0, 2)
	for range r.IntN(3) {
		c := pick("o.v > x", "o.w = '3'", "o.i % 3 = x % 3", "o:D", "h.k < o.i", "o.v IS NULL", "o.b < 100 OR o.v = x", "1 / o.v > 0")
		if named && r.IntN(3) == 0 {
			c = pick("y.n > 1", "y.n = x")
		}
		if far && r.IntN(3) == 0 {
			c = pick("f.i <> x", "f.k >= h.k", "f.i < o.i")
		}
		conds = append(conds, "("+c+")")
	}
	if len(conds) > 0 {
		q.WriteString(" WHERE " + strings.Join(conds, " AND "))
	}
	what := []string{"h.k AS a, o.i AS b, x AS c", "o AS a, x AS b", "count(*) AS a, sum(o.v) AS b, collect(o.w) AS c", "x AS a, count(o.v) AS b", "labels(o) AS a, h AS b", "o.w + o.v AS a"}
	if named {
		what = append(what, "y AS a", "type(y) AS a, y.n AS b, startNode(y) AS c")
	}
	if far {
		what = append(what, "f AS a, o.v AS b", "h.k AS a, count(DISTINCT f) AS b")
	}
	switch r.IntN(8) {
	case 0:
		q.WriteString(" WITH h, o, x MATCH (o)-[:BY]->(g) WITH g, x, o MATCH (g)-[:NEXT]->(n) RETURN n.k AS a, o.i AS b, x AS c")
	case 1:
		q.WriteString(" SET o.seen = x, o.v = o.v + 0 RETURN o.i AS a, o.v AS b")
	case 2:
		q.WriteString(" WITH o, x LIMIT 7 CREATE (:New {v: o.v}) RETURN o.i AS a, x AS b")
	default:
		q.WriteString(" RETURN " + what[r.IntN(len(what))])
	}
	if r.IntN(4) == 0 {
		fmt.Fprintf(&q, " LIMIT %d", r.IntN(30))
	}
	if s := q.String(); r.IntN(4) == 0 && !strings.Contains(s, "SET ") && !strings.Contains(s, "CREATE ") {
		return "UNWIND [1, 2, 3] AS run CALL { WITH run " + s + " } RETURN *" // the joins start again, also after an early end
	}
	return q.String()
}

// TestKeptRowsAgree_4143 compares drawn statements, in order, with the same engine that keeps no rows:
// statements that read and that write, the rows before an error, and under small limits of memory.
func TestKeptRowsAgree_4143(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	g := lpgtest.StringFloat64(t)
	loader := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true})
	hubs4143(t, loader)
	kept := []*Engine{loader, NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true, MaxStatementMemory: 200 << 10})}
	plain := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true})
	plain.disableKeptRowsForTest = true
	n := 80
	if testfw.Layer() >= testfw.Soak {
		n = 20_000
	}
	given, rows, failed, writes := 0, 0, 0, 0
	for i := range n {
		q := statement4143(r)
		if i == 0 { // the second run of the body reads more rows of the hub than the first, which ended early
			q = "UNWIND [1, 5, 2] AS run CALL { WITH run MATCH (s:S)<-[:TO]-(:C)-[:BY]->(h:H) WITH DISTINCT s, h, run MATCH (h)<-[:BY]-(o) WHERE o.i > run * 20 RETURN o.i AS i LIMIT 2 } RETURN *"
		}
		write := strings.Contains(q, "SET ") || strings.Contains(q, "CREATE ")
		// A statement that writes is undone.
		ask := func(e *Engine) ([]string, error) {
			if !write {
				return rows4143(t.Context(), e, q)
			}
			tx, err := e.BeginTx(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			rows, err := ordered4143(tx.Exec(q, nil))
			if err == nil {
				var state []string
				state, err = ordered4143(tx.Exec("MATCH (n) WITH labels(n) AS l, properties(n) AS p RETURN l, p ORDER BY l, p.i, p.k, p.v", nil))
				rows = append(rows, state...)
			}
			return rows, errors.Join(err, tx.Rollback())
		}
		want, werr := ask(plain)
		for i, e := range kept {
			got, err := ask(e)
			if i == 1 && errors.Is(err, ErrStatementMemoryExceeded) {
				continue // compared with the same limit in TestKeptRowsMemory_4143
			}
			if fmt.Sprint(err) != fmt.Sprint(werr) || !slices.Equal(got, want) {
				t.Fatalf("engine %d: %s:\n kept  %d rows %.2000v (%v)\n plain %d rows %.2000v (%v)", i, q, len(got), got, err, len(want), want, werr)
			}
		}
		if werr != nil {
			failed++
			continue
		}
		if write {
			writes++
			continue
		}
		rows += len(want)
		for _, k := range profile4143(t, loader, q, "KeptRows") {
			if hops := named4143(k, "PagedExpand"); k.Rows > hops[0].Rows {
				given++
			}
		}
	}
	env.Logf("%d statements: %d gave kept rows, %d rows, %d errors, %d writes", n, given, rows, failed, writes)
	if given < n/20 || rows == 0 || failed == 0 || writes == 0 {
		t.Errorf("%d gave kept rows, %d rows, %d errors, %d writes: the comparison proves nothing", given, rows, failed, writes)
	}
}

// TestKeptRowsMemory_4143: the smallest limit of memory that is enough for a statement without kept rows
// is enough with them, because they are given up, and nothing stays charged.
func TestKeptRowsMemory_4143(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	e := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true})
	for _, q := range []string{
		"UNWIND range(0, 19) AS k CREATE (:H {k: k})",
		"MATCH (h:H) UNWIND range(1, 50) AS i CREATE (:C {i: h.k * 1000 + i, t: toString(i) + 'xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx'})-[:BY]->(h)",
	} {
		if err := write4143(t.Context(), e, q); err != nil {
			t.Fatal(err)
		}
	}
	// The groups still take memory when the hubs have taken theirs.
	const q = "UNWIND range(1, 4) AS x MATCH (h:H) MATCH (h)<-[:BY]-(o) WITH x, o.i AS i, o.t AS t, count(*) AS n RETURN count(i) AS i, sum(n) AS n"
	answer := func(limit int64, off bool) (string, error) {
		e := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true, MaxStatementMemory: limit})
		e.disableKeptRowsForTest = off
		rows, err := ordered4143(e.Run(t.Context(), q, nil))
		if used := e.memPool.Used(); used != 0 {
			t.Errorf("limit %d: %d bytes are still charged", limit, used)
		}
		return fmt.Sprint(rows), err
	}
	want, err := answer(0, true)
	if err != nil {
		t.Fatal(err)
	}
	// The smallest limit that is enough without kept rows, to 1 KiB.
	low, enough := int64(64<<10), int64(16<<20)
	for enough-low > 1<<10 {
		mid := (low + enough) / 2
		if _, err := answer(mid, true); err == nil {
			enough = mid
		} else if low = mid; !errors.Is(err, ErrStatementMemoryExceeded) {
			t.Fatal(err)
		}
	}
	seen := map[int64]bool{}
	for _, limit := range []int64{enough, enough + 8<<10, enough + 32<<10, enough + 64<<10, enough + 256<<10, 2 * enough, 0} {
		if got, err := answer(limit, false); err != nil || got != want {
			t.Errorf("limit %d: %s (%v), want %s as without kept rows", limit, got, err, want)
			continue
		}
		e := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true, MaxStatementMemory: limit})
		k := profile4143(t, e, q, "KeptRows")
		seen[named4143(k[0], "Argument")[0].Rows] = true
	}
	if !seen[20] || len(seen) < 2 {
		t.Errorf("the part ran for %v of 80 rows over the limits, want 20 for some and more where the rows were given up", seen)
	}
}

// TestKeptRowsEndEarly_4143: a reader that stops makes the part read no more than it does without
// kept rows, and a statement that is cancelled while rows are given from memory ends.
func TestKeptRowsEndEarly_4143(t *testing.T) {
	testfw.Begin(t)
	e := engine4143(t)
	hubs4143(t, e)
	for _, limit := range []int{0, 1, 79, 80, 81, 300} {
		q := fmt.Sprintf(pairs4143+"MATCH (h)<-[:BY]-(o) RETURN o.i AS i LIMIT %d", limit)
		read := func(off bool) int64 {
			e.disableKeptRowsForTest = off
			joins := profile4143(t, e, q, "CorrelatedApply")
			hops := named4143(&joins[0].Children[1], "PagedExpand")
			return hops[0].Rows
		}
		if kept, plain := read(false), read(true); kept > plain {
			t.Errorf("LIMIT %d: %d inner rows read, without kept rows %d", limit, kept, plain)
		}
	}
	e.disableKeptRowsForTest = false

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	res, err := e.RunStreamed(ctx, pairs4143+"MATCH (h)<-[:BY]-(o) RETURN o.i AS i", nil)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for res.Next() {
		n++
		if n == 900 { // of 960: the three hubs have been read, and rows come from memory
			cancel()
		}
	}
	if err := res.Err(); !errors.Is(err, context.Canceled) || n > 901 {
		t.Errorf("%d rows after the cancellation at 900, error %v", n, err)
	}
	if err := res.Close(); err != nil && !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
}

// TestKeptRowsOneSnapshot_4143: in one reading transaction the answers with and without kept rows are
// equal while a writer moves contracts between the hubs and changes them.
func TestKeptRowsOneSnapshot_4143(t *testing.T) {
	env := testfw.Begin(t)
	e := engine4143(t)
	hubs4143(t, e)
	writer := NewEngineWithOptions(e.g, EngineOptions{})
	r := env.Rand()
	draws := make([][2]int, 100)
	for i := range draws {
		draws[i] = [2]int{r.IntN(240), r.IntN(3)}
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		var err error
		for i := 0; ctx.Err() == nil && err == nil; i++ {
			d := draws[i%len(draws)]
			err = write4143(ctx, writer, fmt.Sprintf("MATCH (c:C {i: %d})-[r:BY]->(), (h:H {k: %d}) DELETE r CREATE (c)-[:BY]->(h) SET c.v = %d", d[0], d[1], d[1]))
		}
		if ctx.Err() != nil {
			err = nil
		}
		done <- err
	}()
	const q = pairs4143 + "MATCH (h)<-[:BY]-(o:C) WHERE o.v <= x RETURN x AS x, h.k AS k, count(*) AS n, sum(o.v) AS v"
	for range testfw.AtLeast(r, 20) {
		tx, err := e.BeginReadTx(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var answers [2]string
		for i := range answers {
			e.disableKeptRowsForTest = i == 1
			rows, err := ordered4143(tx.Exec(q, nil))
			if err != nil {
				t.Fatal(err)
			}
			answers[i] = strings.Join(rows, "\n")
		}
		if answers[0] != answers[1] {
			t.Errorf("with kept rows\n%s\nwithout\n%s", answers[0], answers[1])
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	stop()
	if err := <-done; err != nil {
		t.Errorf("writer: %v", err)
	}
}

// TestKeptRowsEarlyEndsTakeNoMemory_4143: what was collected of a run that ended early is dropped, so a
// body that starts again and again keeps its memory.
func TestKeptRowsEarlyEndsTakeNoMemory_4143(t *testing.T) {
	testfw.Begin(t)
	e := engine4143(t)
	hubs4143(t, e)
	var kept *keptRows
	var find func(exec.Operator)
	find = func(op exec.Operator) {
		if k, ok := op.(*keptRows); ok {
			kept = k
		}
		if p, ok := op.(exec.PlanChildren); ok {
			for _, c := range p.PlanChildren() {
				find(c)
			}
		}
	}
	e.treeForTest = func(op exec.Operator) exec.Operator { find(op); return op }
	const runs = 1000
	res, err := e.RunStreamed(t.Context(), fmt.Sprintf("UNWIND range(1, %d) AS run CALL { WITH run MATCH (s:S)<-[:TO]-(:C)-[:BY]->(h:H) WITH DISTINCT s, h MATCH (h)<-[:BY]-(o) RETURN o.i AS i LIMIT 9 } RETURN i", runs), nil)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for n < 9*runs && res.Next() {
		n++
	}
	if kept == nil || n != 9*runs {
		t.Fatalf("%d rows, kept rows %v", n, kept != nil)
	}
	if len(kept.nums) > 2*240 {
		t.Errorf("%d numbers are kept after %d runs that ended early, want those of the last", len(kept.nums), runs)
	}
	if err := res.Close(); err != nil {
		t.Error(err)
	}
	if kept.held != 0 || kept.mem.Used() != 0 || kept.nums != nil || kept.slots != nil || kept.chunks != nil || kept.again != nil {
		t.Error("the operator still holds rows after the statement")
	}
}

// TestKeptRowsCostOthersNothing_4143: a statement that needs the memory of the pool that the kept rows of
// another hold gets it, when it grows and when it is admitted, and the other returns the same rows.
func TestKeptRowsCostOthersNothing_4143(t *testing.T) {
	testfw.Begin(t)
	g := lpgtest.StringFloat64(t)
	loader := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true})
	for _, q := range []string{
		"UNWIND range(0, 19) AS k CREATE (:H {k: k})",
		"MATCH (h:H) UNWIND range(1, 300) AS i CREATE (:C {i: h.k * 1000 + i})-[:BY]->(h)",
	} {
		if err := write4143(t.Context(), loader, q); err != nil {
			t.Fatal(err)
		}
	}
	const keeps = "UNWIND range(1, 4) AS x MATCH (h:H) MATCH (h)<-[:BY]-(o) WHERE o.i > x RETURN x AS x, o.i AS i"
	const needs = "MATCH (c:C) WITH c.i AS i, count(*) AS n RETURN count(i) AS i, sum(n) AS n"
	want, err := rows4143(t.Context(), loader, keeps)
	if err != nil {
		t.Fatal(err)
	}
	engine := func(budget int64, off bool) *Engine {
		e := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true, MemoryBudget: budget, MemoryAdmissionWait: -1})
		e.disableKeptRowsForTest = off
		return e
	}
	// The smallest pool that is enough for the second statement alone, and what the first holds of
	// the pool without kept rows.
	low, enough := int64(32<<10), int64(64<<20)
	for enough-low > 1<<10 {
		mid := (low + enough) / 2
		if _, err := ordered4143(engine(mid, true).Run(t.Context(), needs, nil)); err == nil {
			enough = mid
		} else if low = mid; !errors.Is(err, ErrMemoryPoolExhausted) {
			t.Fatal(err)
		}
	}
	open := func(e *Engine) (*Result, []string) {
		res, err := e.RunStreamed(t.Context(), keeps, nil)
		if err != nil {
			t.Fatal(err)
		}
		var rows []string
		for len(rows) < len(want)/2 && res.Next() {
			rows = append(rows, fmt.Sprintf("%T:%v | %T:%v", res.Record()["x"], res.Record()["x"], res.Record()["i"], res.Record()["i"]))
		}
		return res, rows
	}
	e := engine(1<<30, true)
	res, _ := open(e)
	base := e.memPool.Used()
	if err := res.Close(); err != nil {
		t.Fatal(err)
	}
	const margin = 8 << 10
	for _, admitted := range []bool{false, true} {
		e := engine(enough+base+margin, false)
		if admitted { // the first run tells the admission of the next what it needs
			if _, err := ordered4143(e.Run(t.Context(), needs, nil)); err != nil {
				t.Fatal(err)
			}
		}
		res, rows := open(e)
		if kept := e.memPool.Used() - base; kept <= margin {
			t.Fatalf("the first statement keeps %d bytes: the pool is not short", kept)
		}
		got, err := ordered4143(e.Run(t.Context(), needs, nil))
		if err != nil || len(got) != 1 {
			t.Errorf("admitted by its peak %v: %v (%v)", admitted, got, err)
		}
		for res.Next() {
			rows = append(rows, fmt.Sprintf("%T:%v | %T:%v", res.Record()["x"], res.Record()["x"], res.Record()["i"], res.Record()["i"]))
		}
		if err := errors.Join(res.Err(), res.Close()); err != nil || !slices.Equal(rows, want) {
			t.Errorf("the statement whose rows were given up: %d rows, want %d (%v)", len(rows), len(want), err)
		}
		if used := e.memPool.Used(); used != 0 {
			t.Errorf("%d bytes are still charged", used)
		}
	}
}
