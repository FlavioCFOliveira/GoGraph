package cypher

import (
	"fmt"
	"math"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestHotNodeProperty_ReadCostFromOldSnapshot reads a property of one node for
// every row of an old snapshot after many transactions changed that node (rmp
// #4003). The page accesses must grow with rows plus versions, not with their
// product, and the answer is the snapshot's.
func TestHotNodeProperty_ReadCostFromOldSnapshot(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	ctx := t.Context()
	o, err := store.OpenPagedCtx(ctx, filepath.Join(env.TempDir(), "db"),
		store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()},
		&paged.Options{NoSync: true, PageCacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := o.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	e := NewEngineWithOpened(o)
	const rows, versions = 200, 400
	runWrite(t, e, fmt.Sprintf("CREATE (c:Hot {seq: 7}) WITH c UNWIND range(1, %d) AS i CREATE (c)-[:OWNS]->(:Item {v: i})", rows))
	old, err := e.BeginReadTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Rollback() }) // a read transaction: nothing to undo
	for range versions {
		runWrite(t, e, "MATCH (c:Hot) SET c.seq = c.seq + 1")
	}
	pager := o.Paged().Components().Pager
	for _, q := range []string{
		"MATCH (c:Hot)-[:OWNS]->(i:Item) RETURN c.seq AS s, sum(i.v) AS n",
		"MATCH (i:Item)<-[:OWNS]-(c:Hot) WHERE c.seq = 7 AND i.v > 0 RETURN c.seq AS s, sum(i.v) AS n",
	} {
		// The pager counts the accesses of purge too, and a cursor that comes from
		// another P's pool walks once more: the cheapest of a few runs is the
		// query's own cost.
		least := uint64(math.MaxUint64)
		for range 4 {
			before := pager.Stats()
			got := txRowText(t, old, q)
			if want := fmt.Sprintf("7|%d|", rows*(rows+1)/2); got != want {
				t.Fatalf("%s: got %s, want %s", q, got, want)
			}
			after := pager.Stats()
			least = min(least, after.Hits+after.Faults-before.Hits-before.Faults)
		}
		t.Logf("%s: %d page accesses", q, least)
		// A cursor that no pool recycles has nothing to remember and walks again.
		if limit := uint64(50 * (rows + versions)); poolsRecycle && least > limit {
			t.Errorf("%s: %d page accesses for %d rows and %d newer versions, want at most %d", q, least, rows, versions, limit)
		}
	}
}

// txRowText runs the read q in tx and returns its rows, every cell ended by '|'.
func txRowText(t *testing.T, tx *ExplicitTx, q string) string {
	t.Helper()
	res, err := tx.Exec(q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	got := ""
	for res.Next() {
		for i := range res.Columns() {
			got += res.ValueAt(i).String() + "|"
		}
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("%s: Close: %v", q, err)
	}
	return got
}
