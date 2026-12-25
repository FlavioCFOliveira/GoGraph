package cypher

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// memoCounterTotals returns every test-only memo counter of entry, by name.
func memoCounterTotals(entry *planCacheEntry) map[string]int64 {
	return map[string]int64{
		"layouts.hits":             entry.layouts.hits.Load(),
		"layouts.misses":           entry.layouts.misses.Load(),
		"layouts.progHits":         entry.layouts.progHits.Load(),
		"layouts.progMisses":       entry.layouts.progMisses.Load(),
		"layouts.fusionHits":       entry.layouts.fusionHits.Load(),
		"accessPaths.hits":         entry.accessPaths.hits.Load(),
		"accessPaths.hashSeekHits": entry.accessPaths.hashSeekHits.Load(),
		"accessPaths.hashSeekWalk": entry.accessPaths.hashSeekWalks.Load(),
		"scalarUse.hits":           entry.scalarUse.hits.Load(),
		"scalarUse.misses":         entry.scalarUse.misses.Load(),
		"countVarRewrite.hits":     entry.countVarRewrite.hits.Load(),
		"countVarRewrite.misses":   entry.countVarRewrite.misses.Load(),
	}
}

// TestMemoCounters_NotWrittenWithoutTestFlag pins rmp #3363: an engine that
// leaves countMemoHitsForTest false — every production engine — never writes the
// memo hit and miss counters, so executing a cached plan makes no shared atomic
// write for them. The control arm runs the same executions with the flag set and
// requires the hit counters to move, so the zero is not vacuous.
func TestMemoCounters_NotWrittenWithoutTestFlag(t *testing.T) {
	t.Parallel()
	const executions = 4
	run := func(t *testing.T, counting bool) (point, hop map[string]int64) {
		t.Helper()
		e, _ := pointLookupEngine(t)
		h := hopEngine(t)
		e.countMemoHitsForTest = counting
		h.countMemoHitsForTest = counting
		for i := 0; i < executions; i++ {
			reuseRows(t, e, pointLookupQuery, map[string]expr.Value{"id": expr.StringValue(fmt.Sprintf("c%d", i))})
			reuseRows(t, h, hopQuery, map[string]expr.Value{"key": expr.StringValue(fmt.Sprintf("k%d", i))})
		}
		pe, ok := e.cache.get(planCacheKeyFor(pointLookupQuery))
		if !ok {
			t.Fatal("the point lookup is not in the plan cache")
		}
		he, ok := h.cache.get(planCacheKeyFor(hopQuery))
		if !ok {
			t.Fatal("the two-hop query is not in the plan cache")
		}
		return memoCounterTotals(pe), memoCounterTotals(he)
	}

	point, hop := run(t, false)
	for name, n := range point {
		if n != 0 {
			t.Errorf("point lookup: %s = %d with counting off, want 0", name, n)
		}
	}
	for name, n := range hop {
		if n != 0 {
			t.Errorf("two-hop: %s = %d with counting off, want 0", name, n)
		}
	}

	point, hop = run(t, true)
	for _, name := range []string{"layouts.hits", "accessPaths.hashSeekHits", "scalarUse.hits"} {
		if point[name] == 0 {
			t.Errorf("point lookup: %s = 0 with counting on: the control does not exercise the memo", name)
		}
	}
	if hop["layouts.progHits"] == 0 {
		t.Error("two-hop: layouts.progHits = 0 with counting on: the control does not exercise the memo")
	}
}
