package cypher

// create_index_pair_barrier_test.go — engine-level gates for the registration
// of the CREATE INDEX (btree) index pair in the engine's catalogue (rmp #2703):
// the user btree and its internal numeric companion are both registered, and
// the plan cache is invalidated. The barrier test of the old engine's
// visibility gate was deleted with that engine (D645).

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// newPairBarrierEngine builds an engine over a small Person graph with a
// numeric property, so a btree CREATE INDEX has real data to backfill.
func newPairBarrierEngine(t *testing.T, nodes int) (*Engine, *lpg.Graph[string, float64]) {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	for i := range nodes {
		key := fmt.Sprintf("p%04d", i)
		if err := g.AddNode(key); err != nil {
			t.Fatalf("AddNode %s: %v", key, err)
		}
		if err := g.SetNodeLabel(key, "Person"); err != nil {
			t.Fatalf("SetNodeLabel %s: %v", key, err)
		}
		if err := g.SetNodeProperty(key, "age", lpg.Int64Value(int64(i))); err != nil {
			t.Fatalf("SetNodeProperty %s: %v", key, err)
		}
	}
	return NewEngine(g), g
}

// TestCreateIndexPair_BTreePathRegistersPairAndInvalidatesPlanCache pins the two
// engine-side effects the operator now owns on the BTREE path: the pair is
// registered, and onSchemaChange — which the engine wires to
// Engine.ClearPlanCache — really ran, so a plan built before the index cannot
// survive it.
//
// The existing plan_cache_ddl_invalidation_test.go covers CREATE INDEX without
// OPTIONS, which is the HASH path (Engine.runCreateHashIndex). The btree path
// is a different function and was not covered there.
func TestCreateIndexPair_BTreePathRegistersPairAndInvalidatesPlanCache(t *testing.T) {
	t.Parallel()

	eng, _ := newPairBarrierEngine(t, 16)

	// Populate the plan cache with a query planned before the index exists.
	res, err := eng.Run(context.Background(), "MATCH (n:Person) WHERE n.age > 4 RETURN n", nil)
	if err != nil {
		t.Fatal(err)
	}
	for res.Next() {
		_ = res.Record()
	}
	if cerr := res.Close(); cerr != nil {
		t.Fatal(cerr)
	}
	if got := eng.cache.Len(); got == 0 {
		t.Fatal("plan cache empty after a cacheable query: the invalidation assertion " +
			"below would be vacuous")
	}

	res, err = eng.Run(context.Background(),
		"CREATE INDEX idx_age FOR (n:Person) ON (n.age) OPTIONS {indexType:'btree'}", nil)
	if err != nil {
		t.Fatalf("CREATE INDEX: %v", err)
	}
	if cerr := res.Close(); cerr != nil {
		t.Fatal(cerr)
	}

	idxMgr := eng.idxMgr
	if _, gerr := idxMgr.GetIndex("idx_age"); gerr != nil {
		t.Errorf("user btree not registered: %v", gerr)
	}
	if _, gerr := idxMgr.GetIndex(numericBTreeName("Person", "age")); gerr != nil {
		t.Errorf("numeric companion not registered: %v", gerr)
	}
	if got := eng.cache.Len(); got != 0 {
		t.Errorf("plan cache holds %d entries after CREATE INDEX, want 0: onSchemaChange "+
			"did not invalidate plans built before the index existed", got)
	}
}

// TestCreateIndexPair_IfNotExistsAbsorbed_LeavesSchemaUntouched pins the
// engine-side no-op branch: a second CREATE INDEX IF NOT EXISTS on an existing
// name registers nothing new and does not invalidate the plan cache.
func TestCreateIndexPair_IfNotExistsAbsorbed_LeavesSchemaUntouched(t *testing.T) {
	t.Parallel()

	eng, _ := newPairBarrierEngine(t, 16)
	idxMgr := eng.idxMgr

	res, err := eng.Run(context.Background(),
		"CREATE INDEX idx_age FOR (n:Person) ON (n.age) OPTIONS {indexType:'btree'}", nil)
	if err != nil {
		t.Fatalf("first CREATE INDEX: %v", err)
	}
	_ = res.Close()
	before := idxMgr.Count()

	// Re-plan something so the cache is non-empty going into the absorbed DDL.
	res, err = eng.Run(context.Background(), "MATCH (n:Person) WHERE n.age > 4 RETURN n", nil)
	if err != nil {
		t.Fatal(err)
	}
	for res.Next() {
		_ = res.Record()
	}
	_ = res.Close()
	cachedBefore := eng.cache.Len()
	if cachedBefore == 0 {
		t.Fatal("plan cache empty: the no-invalidation assertion below would be vacuous")
	}

	res, err = eng.Run(context.Background(),
		"CREATE INDEX idx_age IF NOT EXISTS FOR (n:Person) ON (n.age) OPTIONS {indexType:'btree'}", nil)
	if err != nil {
		t.Fatalf("IF NOT EXISTS must not error: %v", err)
	}
	_ = res.Close()

	if got := idxMgr.Count(); got != before {
		t.Errorf("index count %d after an absorbed IF NOT EXISTS, want %d", got, before)
	}
	if got := eng.cache.Len(); got != cachedBefore {
		t.Errorf("plan cache went from %d to %d entries on an absorbed IF NOT EXISTS: "+
			"a no-op must not report a schema change", cachedBefore, got)
	}
}
