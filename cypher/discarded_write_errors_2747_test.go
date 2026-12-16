package cypher_test

// discarded_write_errors_2747_test.go — regression battery for rmp #2747.
//
// The old engine's walMutatorAdapter discarded the error of every buffered
// WAL mutation. TestRelationshipDurability_NoWeightCodec_2747 pins the ACID
// consequence on the paged engine: a relationship CREATE on a store without a
// weight codec is either refused or durable, never acknowledged and lost. The
// old engine's over-long-label test (uint16 WAL field cap, label-registry
// oracle) was deleted with that engine (rmp #3532); the token-length bound is
// pinned by token_limit_2956_test.go.
//
// The test carries a positive control, so it cannot pass on a harness that
// observes nothing.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// createRelQuery2747 is the one relationship-creating statement both arms of the
// durability test run, so the arms differ ONLY in the store's weight codec.
const createRelQuery2747 = `CREATE (a:Person {name: 'alice'})-[:KNOWS {since: 2020}]->(b:Person {name: 'bob'})`

// runToCompletion2747 runs a write statement and returns the first error it
// surfaces, whether from the call, the drain, or the commit on Close.
func runToCompletion2747(t *testing.T, eng *cypher.Engine, query string) error {
	t.Helper()
	res, err := eng.RunInTx(context.Background(), query, nil)
	if err != nil {
		return err
	}
	for res.Next() { // deliberate full drain
	}
	drainErr := res.Err()
	closeErr := res.Close()
	if drainErr != nil {
		return drainErr
	}
	return closeErr
}

// recoveredGraph2747 closes s and reopens it, returning the graph that
// survived. Recovery is the only witness that decides whether a commit was
// honest: it reads what is durable, not what the writer believes it wrote.
func recoveredGraph2747(t *testing.T, s *portIStore) *lpg.Graph[string, float64] {
	t.Helper()
	s.Reopen()
	return s.Graph()
}

// endpointKeys2747 returns the two internal node keys the CREATE interned, in
// creation order. The Cypher engine mints synthetic keys (__cx_N) for anonymous
// pattern nodes, so a test cannot name them literally; it must read them back
// from the mapper of the graph under inspection.
func endpointKeys2747(t *testing.T, g *lpg.Graph[string, float64]) []string {
	t.Helper()
	var keys []string
	portIWalk(t, g, func(_ graph.NodeID, key string) bool {
		keys = append(keys, key)
		return true
	})
	return keys
}

// anyEdgeBetween2747 reports whether ANY directed edge exists among the keys.
func anyEdgeBetween2747(t *testing.T, g *lpg.Graph[string, float64], keys []string) bool {
	t.Helper()
	for _, src := range keys {
		for _, dst := range keys {
			if src != dst && lpgtest.HasEdge(t, g, src, dst) {
				return true
			}
		}
	}
	return false
}

// TestRelationshipDurability_NoWeightCodec_2747 is the regression for the
// discarded ErrNoWeightCodec: a relationship CREATE on a store without a weight
// codec was acknowledged and lost (an ACID Durability breach).
//
// On the paged engine a store opened without a weight codec is a weightless
// store, which can hold relationships. The contract pinned is the ACID one: the
// CREATE is either refused, or every acknowledged relationship survives
// recovery — never acknowledged and lost.
//
// The weighted arm is the positive control. It proves the harness can observe a
// relationship surviving recovery at all, so the weightless arm's check is not
// vacuous.
func TestRelationshipDurability_NoWeightCodec_2747(t *testing.T) {
	t.Parallel()

	t.Run("control_weighted_store_relationship_survives", func(t *testing.T) {
		t.Parallel()
		st := portINewStore(t, store.Options[string, float64]{})
		g := st.Graph()

		if err := runToCompletion2747(t, st.eng, createRelQuery2747); err != nil {
			t.Fatalf("control: a store WITH a weight codec must accept the CREATE: %v", err)
		}
		keys := endpointKeys2747(t, g)
		if !anyEdgeBetween2747(t, g, keys) {
			t.Fatalf("control: the CREATE did not produce a relationship (keys %q)", keys)
		}

		rg := recoveredGraph2747(t, st)
		if got := len(endpointKeys2747(t, rg)); got != 2 {
			t.Fatalf("control: recovered %d nodes, want 2", got)
		}
		if !anyEdgeBetween2747(t, rg, endpointKeys2747(t, rg)) {
			t.Fatal("control: the relationship did NOT survive recovery, so this harness cannot witness one; " +
				"the weightless arm's check would be vacuous")
		}
	})

	t.Run("weightless_store_must_refuse_or_keep", func(t *testing.T) {
		t.Parallel()
		st := portINewStore(t, store.Options[string, float64]{Codec: txn.NewStringCodec()})

		runErr := runToCompletion2747(t, st.eng, createRelQuery2747)
		rg := recoveredGraph2747(t, st)
		keys := endpointKeys2747(t, rg)
		if runErr != nil {
			// Fail-stop, not fail-silent: having refused, the engine must not
			// have left anything durably recorded either.
			if len(keys) != 0 || anyEdgeBetween2747(t, rg, keys) {
				t.Fatalf("a refused CREATE (%v) left %d nodes in the recovered graph", runErr, len(keys))
			}
			return
		}
		if len(keys) != 2 || !anyEdgeBetween2747(t, rg, keys) {
			t.Fatalf("ACID Durability breach: the CREATE was ACKNOWLEDGED on a weightless store, and "+
				"recovery returned %d nodes with relationship=%v", len(keys), anyEdgeBetween2747(t, rg, keys))
		}
	})
}
