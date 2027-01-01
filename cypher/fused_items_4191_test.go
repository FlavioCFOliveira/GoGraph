package cypher

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// fusedItemFuncs returns the items of b as functions of the row.
func fusedItemFuncs(b *projRowBinder) []func(exec.Row) (expr.Value, error) {
	if b == nil {
		return nil
	}
	fns := make([]func(exec.Row) (expr.Value, error), len(b.items))
	for i := range fns {
		fns[i] = func(row exec.Row) (expr.Value, error) { return b.evalAt(i, row) }
	}
	return fns
}

// fusedRows runs q in the given way and returns its rows in order.
func fusedRows(run func(context.Context, string, map[string]expr.Value) (*Result, error), q string, p map[string]expr.Value) (string, error) {
	res, err := run(context.Background(), q, p)
	if err != nil {
		return "", err
	}
	var rows []string
	for res.Next() {
		var b strings.Builder
		for i := range res.Columns() {
			fmt.Fprintf(&b, "%v|", res.ValueAt(i))
		}
		rows = append(rows, b.String())
	}
	slices.Sort(rows)
	return strings.Join(rows, "\n"), errors.Join(res.Err(), res.Close())
}

// TestFusedItems_Positions: each item of a projection gets its own value, whatever stands
// between the fused ones, for bodies smaller and larger than the binder holds, read row by row
// (streamed) and whole.
func TestFusedItems_Positions(t *testing.T) {
	r := testfw.Begin(t).Rand()
	e, _ := pointLookupEngine(t)
	items := []struct{ text, want string }{
		{"c.object", `"o7"`}, {"c.price", "7"}, {"c.year", "2013"}, {"c.contractId", `"c7"`}, {"c.none", "null"},
		{"c.year + 1", "2014"}, {"$n", "5"}, {"$n * 2", "10"}, {"two", "2"}, {"size(labels(c))", "1"},
	}
	for range 40 {
		plain := r.IntN(2) == 0 // properties of the node alone: the columnar projection
		n := 1 + r.IntN(10)
		var text, want strings.Builder
		for i := range n {
			it := items[r.IntN(len(items))]
			if plain {
				it = items[r.IntN(5)]
			}
			if i > 0 {
				text.WriteString(", ")
			}
			fmt.Fprintf(&text, "%s AS x%d", it.text, i)
			want.WriteString(it.want + "|")
		}
		q := "MATCH (c:Contract {contractId: $id}) WITH c, 2 AS two RETURN " + text.String()
		if plain {
			q = "MATCH (c:Contract {contractId: $id}) RETURN " + text.String()
		}
		p := map[string]expr.Value{"id": expr.StringValue("c7"), "n": expr.IntegerValue(5)}
		if !strings.Contains(q, "$n") {
			delete(p, "n")
		}
		for name, run := range map[string]func(context.Context, string, map[string]expr.Value) (*Result, error){"Run": e.Run, "RunStreamed": e.RunStreamed} {
			if got, err := fusedRows(run, q, p); err != nil || got != want.String() {
				t.Fatalf("%s: %s:\ngot  %s, %v\nwant %s", name, q, got, err, want.String())
			}
		}
	}
}

// TestFusedItems_ConcurrentExecutions: executions of one cached plan at the same time, each with
// its own parameter, answer for themselves, while writes move the snapshots and a second engine
// drops and creates the index under the plan.
func TestFusedItems_ConcurrentExecutions(t *testing.T) {
	testfw.Begin(t)
	e, ddl := pointLookupEngine(t)
	const q = `MATCH (c:Contract {contractId: $id}) RETURN c.contractId AS id, c.object AS o, c.year + $plus AS y, $plus AS a, c.price AS p`
	stop := make(chan struct{})
	var writers, readers sync.WaitGroup
	writers.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			// o and p change together: a row that mixes two snapshots shows it.
			_, err := fusedRows(e.RunInTx, `MATCH (c:Contract) WHERE c.year = 2012 SET c.object = 'v' + toString($v), c.price = $v`, map[string]expr.Value{"v": expr.IntegerValue(int64(1000 + i))})
			if err != nil && !errors.Is(err, mvcc.ErrSerializationConflict) {
				t.Error(err)
				return
			}
		}
	})
	writers.Go(func() {
		for _, text := range []string{`DROP INDEX pb_contract_id`, `CREATE INDEX pb_contract_id FOR (n:Contract) ON (n.contractId) OPTIONS {indexType: 'hash'}`, `DROP INDEX pb_contract_id`} {
			if _, err := fusedRows(ddl.RunInTx, text, nil); err != nil {
				t.Error(err)
			}
		}
	})
	for w := range 6 {
		readers.Go(func() {
			for i := range 40 {
				n := (w*17 + i) % 100
				run := e.Run
				if i%2 == 1 {
					run = e.RunStreamed
				}
				got, err := fusedRows(run, q, map[string]expr.Value{"id": expr.StringValue(fmt.Sprintf("c%d", n)), "plus": expr.IntegerValue(int64(w))})
				if err != nil {
					t.Error(err)
					return
				}
				head, tail := fmt.Sprintf(`"c%d"|`, n), fmt.Sprintf(`|%d|%d|`, 2012+n%3+w, w)
				o, p, ok := strings.Cut(strings.TrimPrefix(got, head), tail)
				if !strings.HasPrefix(got, head) || !ok {
					t.Errorf("worker %d: %q", w, got)
					return
				}
				if o, p = strings.Trim(o, `ov"`), strings.TrimSuffix(p, "|"); o != p {
					t.Errorf("worker %d: a row of two snapshots: %q", w, got)
					return
				}
			}
		})
	}
	readers.Wait()
	close(stop)
	writers.Wait()
}

// fusedLookupAllocs is the most that an execution of a cached lookup of five properties may
// allocate, the drain included. The build before rmp #4191 took 36: one closure for each item.
const fusedLookupAllocs = 33

// TestFusedItems_NoClosureForEach counts the allocations of a cached lookup. Not parallel:
// AllocsPerRun counts those of the whole process.
func TestFusedItems_NoClosureForEach(t *testing.T) {
	testfw.Begin(t)
	skipPooledAllocationGate(t)
	e, _ := pointLookupEngine(t)
	const q = `MATCH (c:Contract {contractId: $id}) RETURN c.contractId AS a, c.object AS b, c.price AS c, c.year AS d, c.none AS e`
	p := map[string]expr.Value{"id": expr.StringValue("c42")}
	run := func() {
		res, err := e.Run(context.Background(), q, p)
		if err != nil || !res.Next() || res.ValueAt(1) != expr.StringValue("o42") {
			t.Fatal("wrong answer", err)
		}
		_ = res.Close()
	}
	run()
	if got := testing.AllocsPerRun(200, run); got > fusedLookupAllocs {
		t.Errorf("a cached lookup of five properties allocates %.0f times, want at most %d", got, fusedLookupAllocs)
	}
}
