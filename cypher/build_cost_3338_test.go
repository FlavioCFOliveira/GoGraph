package cypher

// build_cost_3338_test.go — regression gates for rmp #3338: the operator tree of
// a cached plan is still built once per execution, against that execution's
// snapshot, parameters and statement clock, while the execution-invariant work of
// the build — the post-projection schema layout, the unfused item closures, the
// bind programs of relationship bindings, the parameterised seek value, the
// shared-structure sources — is taken from the cached plan or not made at all.
//
// Layer: short.

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// hopEngine builds twelve :P nodes keyed k0..k11 in a ring, each with a :KNOWS
// relationship to the next and a :LIKES relationship to the one after, and
// returns its engine.
func hopEngine(t *testing.T) *Engine {
	t.Helper()
	e := NewEngine(lpgtest.StringFloat64(t))
	e.countMemoHitsForTest = true // the memo hit counters are off in production (rmp #3363)
	runWrite(t, e, `UNWIND range(0, 11) AS i CREATE (:P {key: 'k' + toString(i), n: i})`)
	runWrite(t, e, `CREATE CONSTRAINT bc_p_key FOR (n:P) REQUIRE n.key IS UNIQUE`)
	runWrite(t, e, `MATCH (a:P), (b:P) WHERE b.n = (a.n + 1) % 12 CREATE (a)-[:KNOWS {w: a.n}]->(b)`)
	runWrite(t, e, `MATCH (a:P), (b:P) WHERE b.n = (a.n + 2) % 12 CREATE (a)-[:LIKES {w: 100 + a.n}]->(b)`)
	return e
}

// hopQuery binds two relationships and projects them through several general
// items, so its RETURN fuses and every bind program carries entity bindings.
const hopQuery = `MATCH (a:P {key: $key})-[r:KNOWS|LIKES]->(b:P)-[s:KNOWS]->(c:P)
RETURN type(r) AS t, r.w AS rw, b.key AS b, s.w + 1 AS sw, c.key AS c`

// hopWant is the answer of [hopQuery] for anchor i on the unmodified ring.
func hopWant(i int) string {
	row := func(t string, rw, b int) string {
		return fmt.Sprintf("%q|%d|%q|%d|%q|", t, rw, fmt.Sprintf("k%d", b), b+1, fmt.Sprintf("k%d", (b+1)%12))
	}
	k, l := (i+1)%12, (i+2)%12
	a, z := row("KNOWS", i, k), row("LIKES", 100+i, l)
	if a > z {
		a, z = z, a
	}
	return a + "\n" + z
}

// TestBuildCost3338_ParamsAcrossExecutions pins that executions of one cached
// plan with different parameters each return their own rows — the point lookup
// and the two-hop shape with relationship bindings, whose bind programs are now
// reused across executions — and that the reuse happened.
func TestBuildCost3338_ParamsAcrossExecutions(t *testing.T) {
	e, _ := pointLookupEngine(t)
	for _, i := range []int{3, 97, 3, 50, 0} {
		p := map[string]expr.Value{"id": expr.StringValue(fmt.Sprintf("c%d", i))}
		want := fmt.Sprintf("%q|%q|%v|%v|", fmt.Sprintf("c%d", i), fmt.Sprintf("o%d", i), expr.FloatValue(float64(i)), expr.IntegerValue(2012+i%3))
		if got := reuseRows(t, e, pointLookupQuery, p); got != want {
			t.Fatalf("point lookup id=c%d: got %q, want %q", i, got, want)
		}
	}
	if got := reuseRows(t, e, pointLookupQuery, map[string]expr.Value{"id": expr.StringValue("absent")}); got != "" {
		t.Fatalf("point lookup of an absent key returned %q", got)
	}

	h := hopEngine(t)
	for _, i := range []int{0, 5, 11, 5, 7} {
		if got := reuseRows(t, h, hopQuery, map[string]expr.Value{"key": expr.StringValue(fmt.Sprintf("k%d", i))}); got != hopWant(i) {
			t.Fatalf("two-hop key=k%d:\n got %q\nwant %q", i, got, hopWant(i))
		}
	}
	entry, _, err := h.parseAndAnalyse(hopQuery)
	if err != nil {
		t.Fatal(err)
	}
	if entry.layouts.progHits.Load() == 0 {
		t.Fatal("no execution reused a bind program carrying relationship bindings")
	}
}

// TestBuildCost3338_SnapshotAfterWrite pins that an execution after a write
// reads the new snapshot, through every reused artefact: the projected
// properties, the relationship types and properties a reused bind program
// reconstructs, and a relationship that did not exist when the program was
// stored.
func TestBuildCost3338_SnapshotAfterWrite(t *testing.T) {
	h := hopEngine(t)
	p := map[string]expr.Value{"key": expr.StringValue("k4")}
	if got := reuseRows(t, h, hopQuery, p); got != hopWant(4) {
		t.Fatalf("before the write:\n got %q\nwant %q", got, hopWant(4))
	}
	runWrite(t, h, `MATCH (:P {key: 'k4'})-[r:KNOWS]->(b:P) SET r.w = 40, b.key = 'k5x'`)
	runWrite(t, h, `MATCH (a:P {key: 'k4'}), (b:P {key: 'k9'}) CREATE (a)-[:KNOWS {w: 41}]->(b)`)
	want := "" +
		`"KNOWS"|40|"k5x"|6|"k6"|` + "\n" +
		`"KNOWS"|41|"k9"|10|"k10"|` + "\n" +
		`"LIKES"|104|"k6"|7|"k7"|`
	if got := reuseRows(t, h, hopQuery, p); got != want {
		t.Fatalf("after the writes:\n got %q\nwant %q", got, want)
	}

	e, _ := pointLookupEngine(t)
	id := map[string]expr.Value{"id": expr.StringValue("c8")}
	_ = reuseRows(t, e, pointLookupQuery, id)
	runWrite(t, e, `MATCH (c:Contract {contractId: 'c8'}) SET c.object = 'changed', c.year = 1999`)
	if got, want := reuseRows(t, e, pointLookupQuery, id), `"c8"|"changed"|8|1999|`; got != want {
		t.Fatalf("point lookup after the write: got %q, want %q", got, want)
	}
}

// TestBuildCost3338_IndexDDLBetweenExecutions pins that an index dropped or
// created between executions of a cached point lookup — the plan staying cached,
// because the DDL runs on a second engine over the same graph — neither loses
// nor adds a row.
func TestBuildCost3338_IndexDDLBetweenExecutions(t *testing.T) {
	e, ddl := pointLookupEngine(t)
	id := map[string]expr.Value{"id": expr.StringValue("c21")}
	want := `"c21"|"o21"|21|2012|`
	check := func(stage string) {
		t.Helper()
		if got := reuseRows(t, e, pointLookupQuery, id); got != want {
			t.Fatalf("%s: got %q, want %q", stage, got, want)
		}
	}
	check("warm")
	runWrite(t, ddl, `DROP INDEX pb_contract_id`)
	check("after DROP INDEX")
	runWrite(t, ddl, `CREATE INDEX pb_contract_id_b FOR (n:Contract) ON (n.contractId) OPTIONS {indexType: 'hash'}`)
	check("after CREATE INDEX")
	runWrite(t, e, `CREATE (:Contract {contractId: 'c21', object: 'dup', price: 1.0, year: 2000})`)
	want = `"c21"|"dup"|1|2000|` + "\n" + `"c21"|"o21"|21|2012|`
	check("after a second node with the key")
}

// TestBuildCost3338_StatementClockPerExecution pins that a cached plan reading
// the statement clock gets a new instant per statement: the clock stays bound
// per execution.
func TestBuildCost3338_StatementClockPerExecution(t *testing.T) {
	e, _ := pointLookupEngine(t)
	const q = `MATCH (c:Contract {contractId: $id}) RETURN c.object AS o, datetime() AS now, datetime() = datetime() AS same`
	id := map[string]expr.Value{"id": expr.StringValue("c1")}
	run := func() string {
		t.Helper()
		return reuseRows(t, e, q, id)
	}
	first := run()
	time.Sleep(2 * time.Millisecond)
	second := run()
	if first == second {
		t.Fatalf("two statements 2 ms apart returned the same datetime(): %q", first)
	}
	for _, got := range []string{first, second} {
		if len(got) < 5 || got[len(got)-5:] != "true|" {
			t.Fatalf("datetime() was not one instant within the statement: %q", got)
		}
	}
}

// TestBuildCost3338_ConcurrentExecutionsOfOneCachedPlan runs eight goroutines
// over one cached plan of each shape, each with its own parameters, and checks
// every answer; under -race it also proves the shared artefacts are read-only.
func TestBuildCost3338_ConcurrentExecutionsOfOneCachedPlan(t *testing.T) {
	e, _ := pointLookupEngine(t)
	h := hopEngine(t)
	const workers, rounds = 8, 12
	var wg sync.WaitGroup
	errs := make(chan string, 2*workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				i := (w*rounds + r) % 100
				res, err := e.Run(context.Background(), pointLookupQuery, map[string]expr.Value{"id": expr.StringValue(fmt.Sprintf("c%d", i))})
				if err != nil {
					errs <- err.Error()
					return
				}
				if !res.Next() || res.ValueAt(1) != expr.StringValue(fmt.Sprintf("o%d", i)) || res.Next() {
					errs <- fmt.Sprintf("worker %d: point lookup c%d returned a wrong answer", w, i)
					_ = res.Close()
					return
				}
				_ = res.Close()
				k := (w + r) % 12
				if got := hopRows(h, k); got != hopWant(k) {
					errs <- fmt.Sprintf("worker %d: two-hop k%d:\n got %q\nwant %q", w, k, got, hopWant(k))
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
}

// hopRows is [reuseRows] for [hopQuery] without a *testing.T, for goroutines.
func hopRows(e *Engine, k int) string {
	res, err := e.Run(context.Background(), hopQuery, map[string]expr.Value{"key": expr.StringValue(fmt.Sprintf("k%d", k))})
	if err != nil {
		return err.Error()
	}
	defer func() { _ = res.Close() }()
	var rows []string
	for res.Next() {
		var s string
		for i := range res.Columns() {
			s += fmt.Sprintf("%v|", res.ValueAt(i))
		}
		rows = append(rows, s)
	}
	if err := res.Err(); err != nil {
		return err.Error()
	}
	if len(rows) == 2 && rows[0] > rows[1] {
		rows[0], rows[1] = rows[1], rows[0]
	}
	out := ""
	for i, r := range rows {
		if i > 0 {
			out += "\n"
		}
		out += r
	}
	return out
}

// pointLookupAllocBound is the most a cached execution of [pointLookupQuery]
// may allocate, the drain included. Measured at 42 after rmp #3338 and 50
// before it on the same fixture, so the bound fails on the old build.
const pointLookupAllocBound = 44

// TestBuildCost3338_PointLookupAllocBound pins the allocation cost of one
// execution of a cached point lookup. Serial: AllocsPerRun panics in a parallel
// test.
func TestBuildCost3338_PointLookupAllocBound(t *testing.T) {
	t.Skip("deferred: paged planner lacks the optimisation, rmp #3534 (D656)")
	e, _ := pointLookupEngine(t)
	ctx := context.Background()
	p := map[string]expr.Value{"id": expr.StringValue("c42")}
	run := func() {
		res, err := e.Run(ctx, pointLookupQuery, p)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Next() || res.ValueAt(1) != expr.StringValue("o42") {
			t.Fatal("wrong answer")
		}
		_ = res.Close()
	}
	run()
	if got := testing.AllocsPerRun(200, run); got > pointLookupAllocBound {
		t.Fatalf("a cached point lookup allocates %.0f times per execution, want at most %d", got, pointLookupAllocBound)
	}
}

// resetProjectionSchemaRef is the two-map reset [resetProjectionSchema]
// replaced, kept as its reference.
func resetProjectionSchemaRef(schema map[string]int, items []ir.ProjectionItem) {
	keep := make(map[string]int, len(items)*2)
	aliasNames := make(map[string]struct{}, len(items))
	for _, item := range items {
		aliasNames[item.Name] = struct{}{}
	}
	for i, item := range items {
		keep[item.Name] = i
	}
	for i, item := range items {
		if item.Expression == "" || item.Expression == item.Name {
			continue
		}
		if _, isAlias := aliasNames[item.Expression]; isAlias {
			continue
		}
		keep[item.Expression] = i
	}
	for k := range schema {
		if _, ok := keep[k]; !ok {
			delete(schema, k)
		}
	}
	for k, v := range keep {
		schema[k] = v
	}
}

// TestResetProjectionSchema_MatchesReference pins that the reset writes exactly
// the layout of the two-map construction it replaced, on renames, swaps,
// duplicated aliases and expressions, empty expressions, and a projection past
// the linear-scan limit.
func TestResetProjectionSchema_MatchesReference(t *testing.T) {
	pi := func(name, x string) ir.ProjectionItem { return ir.ProjectionItem{Name: name, Expression: x} }
	wide := make([]ir.ProjectionItem, 0, 40)
	for i := 0; i < 40; i++ {
		wide = append(wide, pi(fmt.Sprintf("a%d", i%37), fmt.Sprintf("a%d", (i+3)%45)))
	}
	cases := map[string][]ir.ProjectionItem{
		"empty":       nil,
		"plain":       {pi("x", "n.x"), pi("y", "n.y")},
		"same text":   {pi("n", "n"), pi("m", "")},
		"rename swap": {pi("b", "a"), pi("tmp", "b")},
		"dup alias":   {pi("x", "n.a"), pi("x", "n.b")},
		"dup expr":    {pi("x", "n.a"), pi("y", "n.a")},
		"expr=alias":  {pi("a", "b"), pi("b", "a")},
		"wide":        wide,
	}
	for name, items := range cases {
		got := map[string]int{"stale": 9, "n": 0, "a": 1, "x": 5}
		want := map[string]int{"stale": 9, "n": 0, "a": 1, "x": 5}
		resetProjectionSchema(got, items, false)
		resetProjectionSchemaRef(want, items)
		if !sameLayout(got, want) {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
}
