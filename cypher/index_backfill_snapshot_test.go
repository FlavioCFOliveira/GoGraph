package cypher

// index_backfill_snapshot_test.go — the seeding and row helpers of the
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
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// backfillSeedBatchSize is the number of seed nodes backfillSeedBatched writes
// per storage transaction.
const backfillSeedBatchSize = 1000

// backfillSeedBatched calls fn for i in [0, n), backfillSeedBatchSize calls per
// storage transaction ([lpg.Graph.ApplyVersioned]). The committed graph is the
// one an implicit transaction per write would leave; one transaction per write
// made a 20 000-node seed cost minutes under -race (rmp #3562).
func backfillSeedBatched(tb testing.TB, g *lpg.Graph[string, float64], n int, fn func(w lpg.WriteView[string, float64], i int) error) {
	tb.Helper()
	for from := 0; from < n; from += backfillSeedBatchSize {
		to := min(from+backfillSeedBatchSize, n)
		if err := g.ApplyVersioned(func(tx lpg.WriteTx) error {
			w := g.Writer(tx)
			for i := from; i < to; i++ {
				if err := fn(w, i); err != nil {
					return fmt.Errorf("seed node %d: %w", i, err)
				}
			}
			return nil
		}); err != nil {
			tb.Fatalf("seed nodes [%d, %d): %v", from, to, err)
		}
	}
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
