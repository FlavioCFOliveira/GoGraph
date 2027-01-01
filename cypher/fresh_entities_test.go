package cypher

import (
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestWrittenEntities_Recorded checks who pays: a statement that only creates with
// CREATE records nothing, so its values are never compared. A read-only one has no reader at all.
func TestWrittenEntities_Recorded(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := carrierEngine(t)
	for _, c := range []struct {
		query string
		idle  bool
	}{
		{`CREATE (n:C {k: 1})-[r:T {w: 1}]->(m:C)`, true},
		{`MATCH (n:C {k: 1}) SET n.k = 2`, false},
		{`MATCH (n:C {k: 2}) REMOVE n:C`, false},
		{`MATCH (:A)-[r:T]->() SET r.w = 2`, false},
		{`MATCH (n:C) DETACH DELETE n`, false},
	} {
		entry, hoisted, err := e.parseAndAnalyse(c.query)
		if err != nil {
			t.Fatal(err)
		}
		var reader *freshReader
		at, err := e.runPagedAttempts(t.Context(), pagedGraphOf(e.g), nil, time.Now(), "test",
			func(a *pagedMutatorAdapter, reg expr.FunctionRegistry) (*Result, []Notification, error) {
				reader = newFreshReader(a)
				res, notes, err := e.execPagedStatement(t.Context(), a, entry.plan, reg, mergeAutoParams(nil, hoisted), nil, nil, nodeVarsOfDelete(entry.plan), entry.scalarUse.nodeUses(entry.plan), nil, entry, 0, 0)
				if err == nil {
					checkNotModified(t, reader)
				}
				return res, notes, err
			}, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.query, err)
		}
		if reader.idle() != c.idle {
			t.Errorf("%s: idle = %v, want %v", c.query, reader.idle(), c.idle)
		}
		at.discard()
	}
}

// checkNotModified reads again values that hold a changed node: other rows may share
// them, so each must be copied.
func checkNotModified(t *testing.T, f *freshReader) {
	t.Helper()
	if f.written.nodes.IsEmpty() {
		return
	}
	stale := expr.NodeValue{ID: f.written.nodes.Minimum(), Labels: []string{"Stale"}}
	for _, v := range []expr.Value{
		expr.ListValue{stale},
		expr.MapValue{"m": stale},
		expr.ListValue{expr.MapValue{"m": expr.ListValue{stale}}},
		expr.PathValue{Nodes: []expr.NodeValue{stale}},
	} {
		before := showValue(v)
		if after := showValue(f.value(v)); after == before {
			t.Errorf("%s was not read again", before)
		}
		if now := showValue(v); now != before {
			t.Errorf("the value %s was modified to %s", before, now)
		}
	}
}
