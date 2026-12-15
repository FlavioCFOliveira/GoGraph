package cypher

// index_backfill_snapshot_test.go — the shared fixture and row helpers of the
// rmp #2778 backfill-snapshot tests.
//
// The rmp #2778 tests themselves ran CREATE INDEX while an explicit transaction
// of the same graph held eager, uncommitted mutations, then rolled it back. On
// the paged engine a schema statement waits for the graph's open transactions
// (paged_ddl.go), so that interleaving cannot be built (measured: the tests
// hung past a ten-minute timeout), and the in-memory index content they read is
// a never-populated catalogue descriptor there. They were deleted with the
// in-memory engine (D642); the helpers below are shared with
// constraint_backfill_snapshot_test.go and undo_rollback_test.go.

import (
	"context"
	"fmt"
	"sort"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	indexhash "github.com/FlavioCFOliveira/GoGraph/graph/index/hash"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// backfillSnapshotSeedSize is large enough that the planner prefers an index for
// every arm below. It is not a race window: at fifty nodes a label scan really is
// cheaper than a range seek and the planner correctly says so, which would leave
// the btree and numeric-companion arms measuring nothing.
const backfillSnapshotSeedSize = 20_000

// backfillSnapshotSeed builds the graph every arm starts from: Person nodes
// carrying a distinct "name", a distinct EVEN "age", and a "tag" that is the
// node's own key.
//
// tag is what every probe RETURNs. It exists so a row has an identity
// independent of the predicate: returning n.name under a predicate on n.name
// would make the comparison partly tautological.
//
// age is even so that an ODD value inside the index's key range is guaranteed
// absent from the committed graph. The numeric arm needs a ghost value that is
// in range yet absent — see this file's header for why an out-of-range ghost
// cannot be used.
func backfillSnapshotSeed(tb testing.TB) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpgtest.StringFloat64(tb)
	for i := 0; i < backfillSnapshotSeedSize; i++ {
		key := fmt.Sprintf("k%d", i)
		if err := g.SetNodeLabel(key, "Person"); err != nil {
			tb.Fatalf("seed label %d: %v", i, err)
		}
		if err := g.SetNodeProperty(key, "name", lpg.StringValue(fmt.Sprintf("seed-%d", i))); err != nil {
			tb.Fatalf("seed name %d: %v", i, err)
		}
		if err := g.SetNodeProperty(key, "tag", lpg.StringValue(key)); err != nil {
			tb.Fatalf("seed tag %d: %v", i, err)
		}
		if err := g.SetNodeProperty(key, "age", lpg.Int64Value(int64(i*2))); err != nil {
			tb.Fatalf("seed age %d: %v", i, err)
		}
	}
	return g
}

// backfillSnapshotRows runs query and returns its single column, sorted, so two
// answers can be compared as sets.
func backfillSnapshotRows(tb testing.TB, e *Engine, query string) []string {
	tb.Helper()
	res, err := e.Run(context.Background(), query, nil)
	if err != nil {
		tb.Fatalf("Run %q: %v", query, err)
	}
	defer res.Close() // test teardown
	if cols := res.Columns(); len(cols) != 1 {
		tb.Fatalf("Run %q: got %d columns %v, want 1", query, len(cols), cols)
	}
	var out []string
	for res.Next() {
		v := res.ValueAt(0)
		sv, ok := v.(expr.StringValue)
		if !ok {
			tb.Fatalf("Run %q: n.tag is %v (%T), not a string — every node this test "+
				"creates carries one, so a non-string here means the row is not the row "+
				"it claims to be", query, v, v)
		}
		out = append(out, string(sv))
	}
	if err := res.Err(); err != nil {
		tb.Fatalf("drain %q: %v", query, err)
	}
	sort.Strings(out)
	return out
}

// hashIndexCardinality reports how many nodes the registered hash index holds
// under value.
func hashIndexCardinality(tb testing.TB, e *Engine, name, value string) uint64 {
	tb.Helper()
	sub, err := e.idxMgr.GetIndex(name)
	if err != nil {
		tb.Fatalf("GetIndex %q: %v", name, err)
	}
	idx, ok := sub.(*indexhash.Index[string])
	if !ok {
		tb.Fatalf("index %q is %T, want *hash.Index[string]", name, sub)
	}
	return idx.Cardinality(value)
}

// sameStringSet reports whether two sorted row columns are identical.
func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// summariseRows renders a row column for a failure message, bounded so a
// thousand-row arm does not bury the numbers that matter.
func summariseRows(rows []string) string {
	const maxShown = 8
	if len(rows) <= maxShown {
		return fmt.Sprint(rows)
	}
	return fmt.Sprintf("%v …(+%d more)", rows[:maxShown], len(rows)-maxShown)
}
