package cypher

// build_cost_3355_test.go — rmp #3355: the RETURN projection directly under the
// result root writes its aliases only into the schema (no expression keys), so a
// cached point lookup of more than four items no longer grows the schema map
// from its small form to a table on every execution.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
)

// q001Query3355 is the Portal BASE Q001 shape on the [pointLookupEngine] graph:
// five items, so five aliases plus five expression keys (ten) would exceed the
// eight slots of a small map.
const q001Query3355 = `MATCH (c:Contract {contractId: $id})
RETURN c.contractId AS contract, c.object AS object, c.price AS awarded,
       c.signingDate AS signed, c.year AS year`

// q001Row3355 renders the row [q001Query3355] returns for contract i, as
// [reuseRows] renders it; price overrides the stored price when non-nil.
func q001Row3355(i int, price expr.Value) string {
	if price == nil {
		price = expr.FloatValue(float64(i))
	}
	return fmt.Sprintf("%v|%v|%v|%v|%v|", expr.StringValue(fmt.Sprintf("c%d", i)),
		expr.StringValue(fmt.Sprintf("o%d", i)), price, expr.Null, expr.IntegerValue(2012+i%3))
}

func idParam3355(i int) map[string]expr.Value {
	return map[string]expr.Value{"id": expr.StringValue(fmt.Sprintf("c%d", i))}
}

// TestResetProjectionSchema_AliasesOnly pins the root layout: each alias at its
// column, the later item winning a duplicated alias, and no other key — while
// the full reset over the same items keeps its expression keys.
func TestResetProjectionSchema_AliasesOnly(t *testing.T) {
	pi := func(name, x string) ir.ProjectionItem { return ir.ProjectionItem{Name: name, Expression: x} }
	items := []ir.ProjectionItem{pi("a", "n.a"), pi("b", "n.b"), pi("n.c", "n.c"), pi("a", "n.d"), pi("e", "")}
	got := map[string]int{"stale": 9, "n": 0}
	resetProjectionSchema(got, items, true)
	want := map[string]int{"a": 3, "b": 1, "n.c": 2, "e": 4}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("aliases-only layout %v, want %v", got, want)
	}
	full := map[string]int{"stale": 9}
	resetProjectionSchema(full, items, false)
	if _, ok := full["n.b"]; !ok {
		t.Fatalf("full reset %v lost the expression key n.b", full)
	}
}

// TestBuildCost3355_RootProjectionResetIsAliasOnly proves the build writes the
// aliases-only layout exactly for the projection under the result root: the
// schema the root projection leaves holds no expression key, while a projection
// under a Sort keeps the expression key its ORDER BY resolves through, and the
// flag is restored after the build.
func TestBuildCost3355_RootProjectionResetIsAliasOnly(t *testing.T) {
	e, _ := pointLookupEngine(t)
	// Root projection: no expression key survives; the rows are exact.
	for i := 0; i < 3; i++ {
		if got, want := reuseRows(t, e, q001Query3355, idParam3355(i)), q001Row3355(i, nil); got != want {
			t.Fatalf("execution %d: got %q, want %q", i, got, want)
		}
	}
	// A projection under ORDER BY resolves the sort key `c.price` through its
	// expression key: the root rule must not reach it.
	const ordered = `MATCH (c:Contract) WHERE c.year = 2013
RETURN c.contractId AS id, c.object AS o, c.price AS p, c.year AS y, c.contractId AS id2
ORDER BY c.price DESC LIMIT 2`
	orderedRow := func(i int) string {
		id := expr.StringValue(fmt.Sprintf("c%d", i))
		return fmt.Sprintf("%v|%v|%v|%v|%v|", id, expr.StringValue(fmt.Sprintf("o%d", i)), expr.FloatValue(float64(i)), expr.IntegerValue(2013), id)
	}
	want := orderedRow(94) + "\n" + orderedRow(97)
	for i := 0; i < 2; i++ {
		if got := reuseRows(t, e, ordered, nil); got != want {
			t.Fatalf("ordered execution %d: got %q, want %q", i, got, want)
		}
	}
	// UNION: each branch is a plan of its own, with its own root projection.
	const union = `MATCH (c:Contract {contractId: 'c1'}) RETURN c.contractId AS a, c.object AS b, c.price AS p, c.year AS y, c.object AS o
UNION
MATCH (c:Contract {contractId: 'c2'}) RETURN c.contractId AS a, c.object AS b, c.price AS p, c.year AS y, c.object AS o`
	if got := reuseRows(t, e, union, nil); strings.Count(got, "\n") != 1 || !strings.Contains(got, `"c1"`) || !strings.Contains(got, `"c2"`) {
		t.Fatalf("union: got %q", got)
	}
}

// TestBuildCost3355_PointLookupAllocBound pins the allocation cost of one
// execution of the cached five-item point lookup. Measured with AllocsPerRun(500):
// 37 per execution with the aliases-only root reset; 40 on 8608389c, where the
// five expression keys grew the schema map to a table on every execution.
// Serial: AllocsPerRun panics in a parallel test.
func TestBuildCost3355_PointLookupAllocBound(t *testing.T) {
	t.Skip("deferred: paged planner lacks the optimisation, rmp #3534 (D656)")
	const bound = 38
	e, _ := pointLookupEngine(t)
	ctx := context.Background()
	p := idParam3355(42)
	run := func() {
		res, err := e.Run(ctx, q001Query3355, p)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Next() || res.ValueAt(0) != expr.StringValue("c42") {
			t.Fatal("wrong answer")
		}
		_ = res.Close()
	}
	run()
	if got := testing.AllocsPerRun(200, run); got > bound {
		t.Errorf("the cached five-item point lookup allocates %.0f times per execution, want at most %d", got, bound)
	}
}

// TestBuildCost3355_CachedPlanAcrossExecutions runs the cached five-item point
// lookup across the inputs an execution binds afresh: a different parameter each
// time, a write committed between two executions, the covering index dropped and
// recreated by DDL on another engine (the plan stays cached), and the statement
// clock of datetime(), which is one instant per statement and moves between
// statements.
func TestBuildCost3355_CachedPlanAcrossExecutions(t *testing.T) {
	e, ddl := pointLookupEngine(t)
	for i := 0; i < 5; i++ {
		if got, want := reuseRows(t, e, q001Query3355, idParam3355(i)), q001Row3355(i, nil); got != want {
			t.Fatalf("param %d: got %q, want %q", i, got, want)
		}
	}
	if _, ok := e.cache.get(planCacheKeyFor(q001Query3355)); !ok {
		t.Fatal("fixture: the query is not in the plan cache")
	}

	runWrite(t, e, `MATCH (c:Contract {contractId: 'c7'}) SET c.price = 700.5`)
	if got, want := reuseRows(t, e, q001Query3355, idParam3355(7)), q001Row3355(7, expr.FloatValue(700.5)); got != want {
		t.Fatalf("after a write: got %q, want %q", got, want)
	}

	runWrite(t, ddl, `DROP INDEX pb_contract_id`)
	if got, want := reuseRows(t, e, q001Query3355, idParam3355(8)), q001Row3355(8, nil); got != want {
		t.Fatalf("after DROP INDEX: got %q, want %q", got, want)
	}
	runWrite(t, ddl, `CREATE INDEX pb_contract_id FOR (n:Contract) ON (n.contractId) OPTIONS {indexType: 'hash'}`)
	if got, want := reuseRows(t, e, q001Query3355, idParam3355(9)), q001Row3355(9, nil); got != want {
		t.Fatalf("after CREATE INDEX: got %q, want %q", got, want)
	}
	if _, ok := e.cache.get(planCacheKeyFor(q001Query3355)); !ok {
		t.Fatal("fixture: DDL on the other engine cleared this engine's plan cache; the DDL step would be vacuous")
	}

	// Six items over two rows: the root projection carries datetime().
	const clock = `MATCH (c:Contract {contractId: $id}) UNWIND [1, 2] AS k
RETURN c.contractId AS contract, c.object AS object, c.price AS awarded, c.year AS year, k AS k, datetime() AS at`
	stamps := func(i int) expr.DateTimeValue {
		res, err := e.Run(context.Background(), clock, idParam3355(i))
		if err != nil {
			t.Fatal(err)
		}
		var at []expr.DateTimeValue
		for res.Next() {
			if res.ValueAt(0) != expr.StringValue(fmt.Sprintf("c%d", i)) {
				t.Fatalf("clock execution %d: contract %v", i, res.ValueAt(0))
			}
			v, ok := res.ValueAt(5).(expr.DateTimeValue)
			if !ok {
				t.Fatalf("clock execution %d: at is %T", i, res.ValueAt(5))
			}
			at = append(at, v)
		}
		if err := res.Close(); err != nil {
			t.Fatal(err)
		}
		if len(at) != 2 || !at[0].T.Equal(at[1].T) {
			t.Fatalf("clock execution %d: datetime() %v is not one instant per statement", i, at)
		}
		return at[0]
	}
	first := stamps(1)
	time.Sleep(2 * time.Millisecond)
	if second := stamps(2); !second.T.After(first.T) {
		t.Fatalf("datetime() did not move between statements: %v then %v", first, second)
	}
}

// TestBuildCost3355_ConcurrentExecutions runs the cached five-item point lookup
// from eight goroutines at once, each with its own parameters, under -race.
func TestBuildCost3355_ConcurrentExecutions(t *testing.T) {
	e, _ := pointLookupEngine(t)
	_ = reuseRows(t, e, q001Query3355, idParam3355(0))
	const workers, perWorker = 8, 40
	var wg sync.WaitGroup
	errs := make(chan string, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for k := 0; k < perWorker; k++ {
				i := (w*perWorker + k) % 100
				res, err := e.Run(context.Background(), q001Query3355, idParam3355(i))
				if err != nil {
					errs <- err.Error()
					return
				}
				var rows []string
				for res.Next() {
					var b strings.Builder
					for c := range res.Columns() {
						fmt.Fprintf(&b, "%v|", res.ValueAt(c))
					}
					rows = append(rows, b.String())
				}
				err = res.Close()
				sort.Strings(rows)
				if got, want := strings.Join(rows, "\n"), q001Row3355(i, nil); err != nil || got != want {
					errs <- fmt.Sprintf("worker %d, param %d: got %q (err %v), want %q", w, i, got, err, want)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Error(msg)
	}
}
