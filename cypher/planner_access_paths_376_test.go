package cypher

// planner_access_paths_376_test.go — regression tests for the access-path batch of
// sprint #376: the multi-label seek residual (rmp #2207), the stable min-label
// residual (rmp #2390) and the catalog-epoch access-path memo (rmp #3099).

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// TestMinLabelResidualIsStableAcrossExecutions is rmp #2390 AC 1: the min-label
// re-anchor of a multi-label pattern takes a bounded number of analyseNodeScalarUse
// memo misses, which does not grow with the execution count, because its residual
// predicate is one pointer per plan. It runs three times the memo's ceiling so an
// unstable predicate would show one miss per execution.
func TestMinLabelResidualIsStableAcrossExecutions(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	seed := NewEngine(g)
	runWrite(t, seed, `CREATE (:Person:Admin {name:'a', age: 30}), (:Person {name:'b', age: 31})`)

	e := NewEngine(g)
	e.countMemoHitsForTest = true // the memo hit and re-anchor counters are off in production (rmp #3363, #3370)
	const q = `MATCH (n:Person:Admin) WHERE n.age > 1 RETURN n.name AS name`
	// On the paged engine the label intersection (task 3531) serves this shape
	// ahead of the min-label re-anchor (its gate admits whenever the bound does
	// not exceed the smallest label), so the plan carries no residual label
	// filter; the memo bound below still holds for the plan's own Selection.
	const executions = 3 * scalarUseMemoMaxEntries
	for i := 0; i < executions; i++ {
		if rows := drainRows(t, e, q); len(rows) != 1 || rows[0] != `name="a"` {
			t.Fatalf("execution %d: rows %v, want [name=\"a\"]", i, rows)
		}
	}
	entry, ok := e.cache.get(planCacheKeyFor(q))
	if !ok {
		t.Fatal("query is not in the plan cache")
	}
	// The stable expressions of this plan are a handful; the bound is far below
	// one miss per execution.
	const maxMisses = 8
	if misses := entry.scalarUse.misses.Load(); misses > maxMisses {
		t.Fatalf("%d analyseNodeScalarUse misses over %d executions, want at most %d: the residual "+
			"predicate is still synthesised per execution", misses, executions, maxMisses)
	}
	if hits := entry.scalarUse.hits.Load(); hits < executions {
		t.Fatalf("%d memo hits over %d executions: the residual predicate is not memoised", hits, executions)
	}
}

// accessMemoVerdict returns the memoised verdict of the plan's Selection nearest
// the root, or nil.
func accessMemoVerdict(t *testing.T, e *Engine, q string) *uncoveredVerdict {
	t.Helper()
	entry, ok := e.cache.get(planCacheKeyFor(q))
	if !ok {
		t.Fatal("query is not in the plan cache")
	}
	var out *uncoveredVerdict
	entry.accessPaths.m.Range(func(k, v any) bool {
		if _, isSel := k.(*ir.Selection); isSel {
			out, _ = v.(*uncoveredVerdict)
		}
		return out == nil
	})
	return out
}

// TestAccessPathMemo_IndexChangesBetweenCachedExecutions is rmp #3099's
// correctness criterion: an index created or dropped between executions of one
// cached plan never loses or adds a row. The DDL runs on a SECOND engine over the
// same graph, so the plan cache of the engine under test is not cleared and only
// the catalog epoch can invalidate its memo.
func TestAccessPathMemo_IndexChangesBetweenCachedExecutions(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	e := NewEngine(g)
	e.countMemoHitsForTest = true // the memo hit counters are off in production (rmp #3363)
	ddl := NewEngine(g)
	runWrite(t, e, `UNWIND range(1, 2000) AS i CREATE (:P {name: 'n-' + toString(i % 500)})`)
	// An unrelated index keeps the catalog non-empty throughout, so the build sees
	// an index manager and consults the memo.
	runWrite(t, ddl, `CREATE INDEX q_name FOR (n:Q) ON (n.name)`)

	const q = `MATCH (p:P) WHERE p.name = 'n-7' RETURN p.name AS name`
	const wantRows = 4
	check := func(stage string) {
		t.Helper()
		if rows := drainRows(t, e, q); len(rows) != wantRows {
			t.Fatalf("%s: %d rows, want %d", stage, len(rows), wantRows)
		}
	}

	check("no index")
	check("no index, cached")
	vd := accessMemoVerdict(t, e, q)
	if vd == nil || !vd.uncovered {
		t.Fatalf("no index: verdict %+v, want uncovered", vd)
	}
	entry, _ := e.cache.get(planCacheKeyFor(q))
	if entry.accessPaths.hits.Load() == 0 {
		t.Fatal("the memo was never consulted on the cached execution")
	}

	runWrite(t, ddl, `CREATE INDEX p_name FOR (n:P) ON (n.name)`)
	if _, stillCached := e.cache.get(planCacheKeyFor(q)); !stillCached {
		t.Fatal("fixture: DDL on another engine cleared this engine's plan cache; the test would be vacuous")
	}
	check("after CREATE INDEX")
	if vd := accessMemoVerdict(t, e, q); vd == nil || vd.uncovered {
		t.Fatalf("after CREATE INDEX: verdict %+v, want covered (the epoch did not invalidate it)", vd)
	}

	runWrite(t, ddl, `DROP INDEX p_name`)
	check("after DROP INDEX")
	check("after DROP INDEX, cached")
	if vd := accessMemoVerdict(t, e, q); vd == nil || !vd.uncovered {
		t.Fatalf("after DROP INDEX: verdict %+v, want uncovered", vd)
	}
}

// TestAccessPathMemo_ConcurrentCatalogChurn runs one cached plan from many
// goroutines while another engine creates and drops the covering index. Every
// execution must return the full answer; under -race it also proves the memo's
// concurrent reads and writes are safe.
func TestAccessPathMemo_ConcurrentCatalogChurn(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	e := NewEngine(g)
	ddl := NewEngine(g)
	runWrite(t, e, `UNWIND range(1, 1200) AS i CREATE (:P {name: 'n-' + toString(i % 300)})`)
	runWrite(t, ddl, `CREATE INDEX q_name FOR (n:Q) ON (n.name)`)
	const q = `MATCH (p:P) WHERE p.name = 'n-7' RETURN p.name AS name`
	const wantRows = 4

	const readers, iterations, churns = 8, 40, 10
	var wg sync.WaitGroup
	errs := make(chan error, readers)
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				res, err := e.Run(context.Background(), q, nil)
				if err != nil {
					errs <- err
					return
				}
				n := 0
				for res.Next() {
					n++
				}
				_ = res.Close()
				if n != wantRows {
					errs <- fmt.Errorf("iteration %d: %d rows, want %d", i, n, wantRows)
					return
				}
			}
		}()
	}
	for c := 0; c < churns; c++ {
		runWrite(t, ddl, `CREATE INDEX p_name FOR (n:P) ON (n.name)`)
		runWrite(t, ddl, `DROP INDEX p_name`)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// TestAccessPathMemo_StaysCoveredForIndexedSelection proves the memo leaves a
// covered Selection to its builders: the seek still fires and the answer is the
// scan's.
func TestAccessPathMemo_StaysCoveredForIndexedSelection(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	e := NewEngine(g)
	runWrite(t, e, `UNWIND range(1, 2000) AS i CREATE (:P {name: 'n-' + toString(i % 500), age: i})`)
	runWrite(t, e, `CREATE INDEX p_name FOR (n:P) ON (n.name)`)
	for _, q := range []string{
		`MATCH (p:P) WHERE p.name = 'n-7' RETURN p.name AS name`,
		`MATCH (p:P) WHERE p.age = 7 RETURN p.name AS name`,
	} {
		var first []string
		for i := 0; i < 3; i++ {
			rows := drainRows(t, e, q)
			sort.Strings(rows)
			if i == 0 {
				first = rows
				continue
			}
			if !slices.Equal(rows, first) {
				t.Fatalf("%s: execution %d returned %v, first %v", q, i, rows, first)
			}
		}
	}
	if vd := accessMemoVerdict(t, e, `MATCH (p:P) WHERE p.name = 'n-7' RETURN p.name AS name`); vd != nil && vd.uncovered {
		t.Fatal("an indexed Selection was memoised as uncovered")
	}
	if vd := accessMemoVerdict(t, e, `MATCH (p:P) WHERE p.age = 7 RETURN p.name AS name`); vd == nil || !vd.uncovered {
		t.Fatalf("an unindexed Selection was not memoised as uncovered: %+v", vd)
	}
}
