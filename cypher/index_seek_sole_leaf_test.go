package cypher

// Regression tests for rmp #3056: a statement that writes the property it seeks
// on keeps its equality seek when that seek is the plan's sole leaf
// ([soleSeekLeaf]), and declines it in every other shape rmp #2814 guards.

import (
	"context"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// soleLeafProfile returns the profiled plan of the write statement q.
func soleLeafProfile(t *testing.T, eng *Engine, q string, params map[string]expr.Value) string {
	t.Helper()
	s, err := eng.Profile(context.Background(), q, params)
	if err != nil {
		t.Fatalf("Profile %q: %v", q, err)
	}
	return s
}

// TestSoleSeekLeaf_WritingTheSeekPropertyKeepsTheSeek is the #3056 regression:
// before the fix the statement's own SET on (:L, s) turned the seek on (:L, s)
// into a label scan plus a filter. Both the parameter and the literal form are
// checked, and the write must still land.
func TestSoleSeekLeaf_WritingTheSeekPropertyKeepsTheSeek(t *testing.T) {
	t.Parallel()
	eng, _ := idxUncommittedEngine(t)
	cases := []struct {
		q      string
		params map[string]expr.Value
		newKey string
	}{
		{`MATCH (n:L {s: $old}) SET n.s = $new`,
			map[string]expr.Value{"old": expr.StringValue("v7"), "new": expr.StringValue("p7")}, "p7"},
		{`MATCH (n:L {s: 'v8'}) SET n.s = 'p8'`, nil, "p8"},
		{`MATCH (n:L {s: 'v9'}) REMOVE n.s`, nil, ""},
	}
	for _, tc := range cases {
		plan := soleLeafProfile(t, eng, tc.q, tc.params)
		if !strings.Contains(plan, "NodeByIndexSeek") || strings.Contains(plan, "NodeByLabelScan") {
			t.Errorf("%s: want the equality seek, got\n%s", tc.q, plan)
		}
		if !strings.Contains(plan, "rows=1") {
			t.Errorf("%s: the seek must emit the one matching node, got\n%s", tc.q, plan)
		}
		if tc.newKey != "" {
			if got := idxUncommittedAutocommit(t, eng,
				`MATCH (m:L) WHERE m.s + '' = '`+tc.newKey+`' RETURN count(m) AS c`); got != 1 {
				t.Errorf("%s: the write did not land: scan count of %q = %d, want 1", tc.q, tc.newKey, got)
			}
		}
	}
}

// TestSoleSeekLeaf_EarlierStatementStillBlocks pins the cross-statement half: a
// SET left unflushed by an earlier statement of the same transaction still
// blocks the sole leaf's seek. Through the stale index the second statement
// would find no node carrying 'zzz' and write nothing.
func TestSoleSeekLeaf_EarlierStatementStillBlocks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	eng, _ := idxUncommittedEngine(t)
	tx, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	idxUncommittedExec(t, tx, `MATCH (m:L) WHERE m.s + '' = 'v7' SET m.s = 'zzz'`)
	idxUncommittedExec(t, tx, `MATCH (n:L {s: 'zzz'}) SET n.s = 'yyy'`)

	if got := idxUncommittedTxCount(t, tx, `MATCH (m:L) WHERE m.s + '' = 'yyy' RETURN count(m) AS c`); got != 1 {
		t.Errorf("the second statement must find the node the first one moved: count of 'yyy' = %d, want 1", got)
	}
	if got := idxUncommittedTxCount(t, tx, `MATCH (m:L) WHERE m.s + '' = 'zzz' RETURN count(m) AS c`); got != 0 {
		t.Errorf("'zzz' must be gone: count = %d, want 0", got)
	}
}
