package cypher

// typed_row_filter_4193_test.go — a filter that runs row by row decides with the typed
// comparison, and as the interpreted form would (rmp #4193).
//
// Layer: short.

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// rowFilters counts the evaluations of the row filters of one store, and can change them.
type rowFilters struct {
	typed, boxed atomic.Int64
	// interpret refuses every typed decision; failAt is the evaluation whose store fails.
	interpret atomic.Bool
	failAt    atomic.Int64
}

func (c *rowFilters) reset() { c.typed.Store(0); c.boxed.Store(0) }

var (
	rowFiltersOf sync.Map // *kernel.Kernel -> *rowFilters
	errTorn4193  = errors.New("torn page of the test")
)

func watchRowFilters(t *testing.T, e *Engine) *rowFilters {
	t.Helper()
	hook := func(ps exec.PagedSource, boxed boxedRowFilter, typed typedRowFilter) (boxedRowFilter, typedRowFilter, bool) {
		if ps == nil {
			return boxed, typed, false
		}
		v, ok := rowFiltersOf.Load(ps.PagedKernel())
		if !ok {
			return boxed, typed, false
		}
		c, _ := v.(*rowFilters)
		return func(row exec.Row) (expr.Value, error) {
				c.boxed.Add(1)
				return boxed(row)
			}, func(row exec.Row) (expr.Value, bool, error) {
				if c.interpret.Load() {
					return nil, false, nil
				}
				if at := c.failAt.Load(); at > 0 && c.typed.Load()+1 == at {
					ps.PagedReadFailed(errTorn4193)
				}
				v, decided, err := typed(row)
				if decided {
					c.typed.Add(1)
				}
				return v, decided, err
			}, true
	}
	rowFilterHook.CompareAndSwap(nil, &hook)
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	k := pagedOf(e.g.ReadAt(snap)).PagedKernel()
	c := new(rowFilters)
	rowFiltersOf.Store(k, c)
	t.Cleanup(func() { rowFiltersOf.Delete(k) })
	return c
}

const people4193 = 40

// seedPeople4193 makes people4193 nodes :Person, each with relationships :R to three others.
func seedPeople4193(t *testing.T, e *Engine) {
	t.Helper()
	for _, q := range []string{
		"CREATE INDEX FOR (n:Seek) ON (n.i)",
		fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:Person:Seek {i: i, name: 'n' + (i %% 10), age: (i * 7) %% 30})", people4193-1),
		fmt.Sprintf("MATCH (a:Seek) UNWIND [1, 5, 11] AS d MATCH (b:Seek {i: (a.i + d) %% %d}) CREATE (a)-[:R]->(b)", people4193),
	} {
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// TestRowFiltersAreTyped_4193 counts the evaluations. Without the typed form every row is
// interpreted.
func TestRowFiltersAreTyped_4193(t *testing.T) {
	testfw.Begin(t)
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	seedPeople4193(t, e)
	c := watchRowFilters(t, e)
	for q, atLeast := range map[string]int64{
		"MATCH (p:Person {name: 'n3'})-[:R]->(f) RETURN f.name AS v":                                  people4193,
		"MATCH (p:Person)-[:R]->(f:Person) WITH p, f WHERE p.age < f.age RETURN p.i AS a, f.i AS b":   3 * people4193,
		"MATCH (p:Person) WITH p ORDER BY p.i LIMIT 9 WHERE p.age IN [0, 7, 14] RETURN p.i AS v":      9,
		"MATCH (p:Person) WITH p, p.i + 0 AS k WHERE p.age < 9 OR p.name = 'n1' RETURN k, p.age AS v": people4193,
	} {
		c.reset()
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if typed, boxed := c.typed.Load(), c.boxed.Load(); typed < atLeast || boxed != 0 {
			t.Errorf("%s: %d typed evaluations and %d interpreted ones, want at least %d and none", q, typed, boxed, atLeast)
		}
	}
}

// TestTypedAgreesWithInterpreted_4193 compares the two forms over values of every kind: absent
// ones, NaN, numbers of both kinds, integers that no float holds, lists and dates; for nodes that
// an OPTIONAL MATCH did not find and for relationships; in a statement that only reads, which keeps
// its nodes, and after a change by the same statement.
func TestTypedAgreesWithInterpreted_4193(t *testing.T) {
	env := testfw.Begin(t)
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	c := watchRowFilters(t, e)
	values := []string{
		"null", "0", "1", "-3", "1.0", "0.5", "0.0 / 0.0", "1.0 / 0.0", "'a'", "'ab'", "''", "true", "false",
		"[1, 2]", "[]", "date('2024-02-29')", "date('2023-01-01')", "duration({days: 1})", "localdatetime('2024-02-29T00:00')",
		"9007199254740992", "9007199254740993", "9007199254740992.0", "-9007199254740993",
	}
	const nodes = 30
	r := env.Rand()
	for i := range nodes {
		q := fmt.Sprintf("CREATE (:V {i: %d, x: %s, y: %s})", i, values[r.IntN(len(values))], values[r.IntN(len(values))])
		if _, err := rows4171(t.Context(), e, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var links strings.Builder
	for i := range 3 * nodes {
		if i > 0 {
			links.WriteString(", ")
		}
		fmt.Fprintf(&links, "[%d, %d, %s]", r.IntN(nodes), r.IntN(nodes), values[r.IntN(14)])
	}
	if _, err := rows4171(t.Context(), e, "UNWIND ["+links.String()+"] AS l MATCH (a:V {i: l[0]}), (b:V {i: l[1]}) CREATE (a)-[:R {w: l[2]}]->(b)"); err != nil {
		t.Fatal(err)
	}
	filters := make([]string, 0, 26)
	for _, op := range []string{"=", "<>", "<", "<=", ">", ">="} {
		filters = append(filters, "p.x "+op+" f.y", "p.x "+op+" f.x", "f.y "+op+" "+values[1+r.IntN(12)])
	}
	filters = append(filters, "p.x IN [1, 'a', true]", "p.x < f.x AND f.y = 1", "p.x < f.x OR f.y = 1", "p.x STARTS WITH 'a'",
		"p:V AND p.x <> f.y", "f:Never OR p.x = f.x", "p.x = 9007199254740993", "f.y > 9007199254740992")
	withRel := append(slices.Clone(filters), "r.w = f.y", "p.x < r.w", "r.w = 1", "r.w IN [0, 'a']", "p.x = f.x OR r.w <> p.x")
	for head, filters := range map[string][]string{
		"MATCH (p:V)-[:R]->(f) WITH p, f ":                             filters,
		"MATCH (p:V)-[r:R]->(f) WITH p, r, f ":                         withRel,
		"MATCH (p:V) OPTIONAL MATCH (p)-[r:R]->(f) WITH p, r, f ":      withRel,
		"MATCH (p:V)-[:R]->(f) SET p.x = f.y WITH p, f ":               filters,
		"MATCH (p:V)-[r:R]->(f) WHERE f.i % 5 = 0 DELETE r WITH p, f ": filters,
	} {
		for _, f := range filters {
			q := head + "WHERE " + f + " RETURN p.i AS a, f.i AS b"
			// Each form runs in a transaction that is rolled back, over the same data.
			answer := func(interpret bool) ([]string, error) {
				c.interpret.Store(interpret)
				if !queryHasWritingClause(q) {
					return drain4171(e.Run(t.Context(), q, nil))
				}
				tx, err := e.BeginTx(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback() }()
				return drain4171(tx.Exec(q, nil))
			}
			typed, terr := answer(false)
			boxed, berr := answer(true)
			if (terr == nil) != (berr == nil) || !slices.Equal(typed, boxed) {
				t.Errorf("%s:\n typed       %v (%v)\n interpreted %v (%v)", q, typed, terr, boxed, berr)
			}
		}
	}
	if c.typed.Load() == 0 || c.boxed.Load() == 0 {
		t.Errorf("%d typed and %d interpreted evaluations: one form did not run", c.typed.Load(), c.boxed.Load())
	}
}

// TestTypedFilterReadFailure_4193: a read that fails in a typed filter fails the statement, and
// no row is dropped in silence.
func TestTypedFilterReadFailure_4193(t *testing.T) {
	testfw.Begin(t)
	e := NewEngineWithOptions(lpgtest.StringFloat64(t), EngineOptions{DisableParallelScan: true})
	seedPeople4193(t, e)
	c := watchRowFilters(t, e)
	const q = "MATCH (p:Person)-[:R]->(f) WITH p, f WHERE p.age < f.age RETURN p.i AS a, f.i AS b"
	for _, at := range []int64{1, 2, people4193, 3 * people4193} {
		c.reset()
		c.failAt.Store(at)
		rows, err := rows4171(t.Context(), e, q)
		if !errors.Is(err, errTorn4193) {
			t.Errorf("failure at evaluation %d: %d rows, error %v", at, len(rows), err)
		}
	}
	c.failAt.Store(0)
	if _, err := rows4171(t.Context(), e, q); err != nil {
		t.Errorf("after the failures: %v", err)
	}
}
