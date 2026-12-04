package cypher

// drop_index_wal_failure_3225_test.go — rmp #3225: a DROP INDEX whose WAL commit
// fails must change nothing. Before the fix the index was dropped in memory
// first, so the engine ran without it while the durable log still held its
// CREATE, and a restart brought it back.

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfs"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// dropFailOpen opens dir's single-file WAL through a testfs file with faults,
// recovers the graph and returns a schema-aware engine over it.
func dropFailOpen(t *testing.T, dir string, faults testfs.Faults) (*Engine, *lpg.Graph[string, float64], *wal.Writer) {
	t.Helper()
	res, err := recovery.Open[string, float64](dir, recovery.Options[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
	})
	if err != nil {
		t.Fatalf("recovery.Open: %v", err)
	}
	ff, err := testfs.New(filepath.Join(dir, "wal"), faults)
	if err != nil {
		t.Fatal(err)
	}
	w, err := wal.OpenWith(ff)
	if err != nil {
		t.Fatal(err)
	}
	store := txn.NewStoreWithOptions[string, float64](res.Graph, w, txn.Options[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
	})
	return NewEngineWithStoreAndSchema(store, res.Constraints, res.Indexes), res.Graph, w
}

func TestDropIndexWALFailure3225(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, create, q, plan string }{
		{"node-hash", "CREATE INDEX ix FOR (n:N) ON (n.s)", "MATCH (n:N) WHERE n.s = 's3' RETURN id(n)", "NodeByIndexSeek"},
		{"node-btree", "CREATE INDEX ix FOR (n:N) ON (n.s) OPTIONS {indexType: 'btree'}", "MATCH (n:N) WHERE n.s >= 's3' AND n.s <= 's3' RETURN id(n)", "NodeByIndex"},
		{"relationship", "CREATE INDEX ix FOR ()-[r:T]-() ON (r.w)", "MATCH (a)-[r:T]->(b) WHERE r.w = 3 RETURN id(r)", "DirectedRelationshipIndexSeek"},
		{"lookup", "CREATE LOOKUP INDEX ix FOR ()-[r]-() ON EACH type(r)", "MATCH (a)-[r:T]->(b) WHERE b.s IS NULL RETURN id(r)", "DirectedRelationshipTypeScan"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			eng, _, w := dropFailOpen(t, dir, testfs.Faults{})
			riMust(t, eng, "UNWIND range(1, 300) AS i CREATE (:N {s: 's' + toString(i % 50)})-[:T {w: i % 7}]->(:M)")
			riMust(t, eng, c.create)
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}

			eng2, g2, w2 := dropFailOpen(t, dir, testfs.Faults{ReturnEIOOnSync: true})
			want := riRows(t, eng2, c.q)
			if plan, err := eng2.Explain(c.q, nil); err != nil || !strings.Contains(plan, c.plan) {
				t.Fatalf("premise: the index is not used before the DROP (%v):\n%s", err, plan)
			}
			if err := riRun(t, eng2, "DROP INDEX ix"); err == nil {
				t.Fatal("DROP INDEX succeeded although its WAL fsync failed")
			}
			if _, err := g2.IndexManager().GetIndex("ix"); err != nil {
				t.Fatalf("the index left the manager after the failed DROP: %v", err)
			}
			found := false
			for _, s := range eng2.IndexSpecsForSnapshot() {
				found = found || s.Name == "ix"
			}
			if !found {
				t.Fatal("the definition was forgotten after the failed DROP")
			}
			if plan, err := eng2.Explain(c.q, nil); err != nil || !strings.Contains(plan, c.plan) {
				t.Fatalf("the index is no longer used after the failed DROP (%v):\n%s", err, plan)
			}
			if got := riRows(t, eng2, c.q); !equalStrings(got, want) {
				t.Fatalf("reads changed after the failed DROP: %v, want %v", got, want)
			}
			if err := w2.Close(); err != nil && !errors.Is(err, testfs.ErrSyncFailed) {
				t.Logf("wal.Close on the poisoned writer: %v", err)
			}

			res, err := recovery.Open[string, float64](dir, recovery.Options[string, float64]{
				Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
			})
			if err != nil {
				t.Fatalf("recovery.Open: %v", err)
			}
			if len(res.Indexes) != 1 || res.Indexes[0].Name != "ix" {
				t.Fatalf("after reopen the index definitions are %+v, want ix", res.Indexes)
			}
		})
	}
}

func equalStrings(a, b []string) bool {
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
