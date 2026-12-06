package sim

import (
	"context"
	"testing"
)

// TestSchemaMutation_MultiSeed runs a few extra seeds so the op mix is exercised
// across different interleavings of create/remove/set-label/set-map. The
// DefaultSeed is not among them: [TestSchemaMutation_DefaultSeed] runs it.
func TestSchemaMutation_MultiSeed(t *testing.T) {
	for _, seed := range []uint64{1, 2, 0xABCDEF} {
		report, err := runSchemaMutation(context.Background(), seed)
		if err != nil {
			t.Fatalf("runSchemaMutation(%#x): %v", seed, err)
		}
		if report != nil {
			t.Fatalf("runSchemaMutation(%#x) violation:\n%s", seed, report)
		}
	}
}

// TestSchemaMutation_CheckerCatchesDivergence is the meta-test: it proves
// CheckSchemaMutation CATCHES both a property and a label divergence, so a clean
// run is genuinely evidence the mutations round-tripped. It also exercises the
// oracle's applySchemaMutation modelling of each template.
func TestSchemaMutation_CheckerCatchesDivergence(t *testing.T) {
	eng := newTestEngine(t)
	a := NewEngineAdapter(eng)
	oracle := NewGraphOracle()
	ctx := context.Background()

	// Create a Person in both the engine and the oracle.
	if _, err := a.RunWrite(ctx, tmplCreatePerson, map[string]any{"name": "Ada", "age": int64(36)}); err != nil {
		t.Fatalf("seed Person: %v", err)
	}
	oracle.ApplyCreate(tmplCreatePerson, map[string]any{"name": "Ada", "age": int64(36)})

	if v := CheckSchemaMutation(0, oracle, a); len(v) > 0 {
		t.Fatalf("faithful model should be clean, got: %v", v)
	}

	// Property divergence: oracle claims a tag the engine never set.
	id := oracle.byName["Ada"]
	oracle.nodes[id].Properties["tag"] = "ghost"
	if v := CheckSchemaMutation(0, oracle, a); len(v) == 0 {
		t.Fatalf("checker missed a property divergence")
	}
	delete(oracle.nodes[id].Properties, "tag") // restore

	// Label divergence: oracle claims Vip but the engine node has no Vip label.
	oracle.addLabel(id, "Vip")
	if v := CheckSchemaMutation(0, oracle, a); len(v) == 0 {
		t.Fatalf("checker missed a label divergence")
	}
}

// TestSchemaMutation_OracleModelsMutations verifies the oracle's
// applySchemaMutation round-trips against the engine for each template on one
// node — the positive counterpart to the divergence meta-test.
func TestSchemaMutation_OracleModelsMutations(t *testing.T) {
	eng := newTestEngine(t)
	a := NewEngineAdapter(eng)
	oracle := NewGraphOracle()
	ctx := context.Background()

	name := "Grace"
	create := func(q string, p map[string]any, apply func()) {
		t.Helper()
		if _, err := a.RunWrite(ctx, q, p); err != nil {
			t.Fatalf("engine %q: %v", q, err)
		}
		apply()
		if v := CheckSchemaMutation(0, oracle, a); len(v) > 0 {
			t.Fatalf("after %q: engine and oracle diverged: %v", q, v)
		}
	}

	create(tmplCreatePerson, map[string]any{"name": name, "age": int64(50)},
		func() { oracle.ApplyCreate(tmplCreatePerson, map[string]any{"name": name, "age": int64(50)}) })
	create(tmplSetTag, map[string]any{"name": name, "tag": "t1"},
		func() { oracle.ApplyMatch(tmplSetTag, map[string]any{"name": name, "tag": "t1"}) })
	create(tmplAddVip, map[string]any{"name": name},
		func() { oracle.ApplyMatch(tmplAddVip, map[string]any{"name": name}) })
	create(tmplMergeProps, map[string]any{"name": name, "props": map[string]any{"score": int64(7)}},
		func() {
			oracle.ApplyMatch(tmplMergeProps, map[string]any{"name": name, "props": map[string]any{"score": int64(7)}})
		})
	create(tmplRemoveTag, map[string]any{"name": name},
		func() { oracle.ApplyMatch(tmplRemoveTag, map[string]any{"name": name}) })
	create(tmplRemoveVip, map[string]any{"name": name},
		func() { oracle.ApplyMatch(tmplRemoveVip, map[string]any{"name": name}) })
	// SET n = $props replaces the property set (drops score), keeps name+age.
	create(tmplReplaceProps, map[string]any{"name": name, "props": map[string]any{"name": name, "age": int64(51)}},
		func() {
			oracle.ApplyMatch(tmplReplaceProps, map[string]any{"name": name, "props": map[string]any{"name": name, "age": int64(51)}})
		})
}
