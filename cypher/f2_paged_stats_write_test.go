package cypher

// f2_paged_stats_write_test.go — rmp #3532 FINDING 5777: a node-property write
// through the paged write path bumps Δ, and a replaced or removed value also
// the delete counter, of every statistic tracking a (label, property) the
// written node carries, and of no other. Before the fix the paged path bumped
// nothing, so a statistic whose values were rewritten stayed fresh and PROFILE
// rendered its stale estimate.
//
// Layer: short.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// f2Stat returns the loaded statistic of (label, prop) on e.
func f2Stat(t *testing.T, e *Engine, label, prop string) *stats.Stats[expr.Value] {
	t.Helper()
	ts := pagedGraphOf(e.g).Tokens()
	ctx := context.Background()
	l, okL, errL := ts.Lookup(ctx, record.TokenLabel, label)
	p, okP, errP := ts.Lookup(ctx, record.TokenPropKey, prop)
	if errL != nil || errP != nil || !okL || !okP {
		t.Fatalf("tokens of (%s, %s): %v %v %v %v", label, prop, okL, errL, okP, errP)
	}
	c := e.statsCollector.Load()
	if c == nil {
		t.Fatal("no statistics loaded")
	}
	st, ok := c.Lookup(l, p)
	if !ok {
		t.Fatalf("no statistic for (%s, %s)", label, prop)
	}
	return st
}

func TestF2PagedPropertyWritesFeedStatisticsStaleness(t *testing.T) {
	t.Parallel()
	e := NewEngine(lpgtest.StringFloat64(t))
	t.Cleanup(func() { _ = e.Close() })
	f2Write(t, e, `UNWIND range(1, 40) AS i CREATE (:F2P {k: i, age: i})`)
	f2Write(t, e, `UNWIND range(41, 45) AS i CREATE (:F2P {k: i})`)
	f2Write(t, e, `UNWIND range(1, 10) AS i CREATE (:F2Q {k: 100 + i, age: i})`)
	if err := e.RefreshStatistics(context.Background()); err != nil {
		t.Fatalf("RefreshStatistics: %v", err)
	}
	p, q := f2Stat(t, e, "F2P", "age"), f2Stat(t, e, "F2Q", "age")

	type counts struct{ pDelta, pDel, qDelta, qDel int64 }
	cur := func() counts { return counts{p.Delta(), p.Deletes(), q.Delta(), q.Deletes()} }
	steps := []struct {
		name string
		q    string
		want counts // the change the statement makes
	}{
		{"SET replaces 5 values", `MATCH (n:F2P) WHERE n.k <= 5 SET n.age = n.age + 1000`, counts{5, 5, 0, 0}},
		{"SET adds 3 values", `MATCH (n:F2P) WHERE n.k > 42 SET n.age = 1`, counts{3, 0, 0, 0}},
		{"SET of an untracked property", `MATCH (n:F2P) SET n.other = 1`, counts{}},
		{"REMOVE of 4 present values", `MATCH (n:F2P) WHERE n.k > 10 AND n.k <= 14 REMOVE n.age`, counts{4, 4, 0, 0}},
		{"REMOVE of absent values", `MATCH (n:F2P) WHERE n.k > 10 AND n.k <= 14 REMOVE n.age`, counts{}},
		{"SET on the other label", `MATCH (n:F2Q) WHERE n.k <= 102 SET n.age = 0`, counts{0, 0, 2, 2}},
	}
	for _, s := range steps {
		before := cur()
		f2Write(t, e, s.q)
		after := cur()
		got := counts{after.pDelta - before.pDelta, after.pDel - before.pDel, after.qDelta - before.qDelta, after.qDel - before.qDel}
		if got != s.want {
			t.Errorf("%s: Δ/deletes change (F2P Δ, F2P del, F2Q Δ, F2Q del) = %+v, want %+v", s.name, got, s.want)
		}
	}
}
