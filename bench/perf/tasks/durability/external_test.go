package durability

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// fakeLedger is an External that claims nodes and edges and checks one key.
type fakeLedger struct {
	nodes uint64
	edges uint64
	key   string
}

func (l fakeLedger) Nodes() uint64 { return l.nodes }

func (l fakeLedger) Edges() uint64 { return l.edges }

func (l fakeLedger) Verify(g *lpg.Graph[string, float64]) error {
	if !g.HasNodeLabel(l.key, "Ext") {
		return errors.New("external node " + l.key + " not recovered")
	}
	return nil
}

// openTestStoreDB opens a small store fixture as a StoreDB without a run
// context and commits one external node "x/0" and one weighted self-loop
// edge on it through Opened (the fixture's weight codec persists a non-zero
// weight).
func openTestStoreDB(t *testing.T) *StoreDB {
	t.Helper()
	ctx := context.Background()
	fx, err := fixture.Open(ctx, t.TempDir(), fixture.Spec{Generator: fixture.GenLDBC, Nodes: 20, Degree: 2, Seed: 3256, Target: fixture.Store}, fixture.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	n, err1 := fx.Graph().Order(ctx)
	e, err2 := fx.Graph().Size(ctx)
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	s := &StoreDB{fx: fx, base: n, baseE: e}
	s.cur.Store(&generation{opened: fx.Opened()})
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	if s.Opened() != fx.Opened() || s.Spec() != fx.Spec() {
		t.Fatal("Opened or Spec does not return the fixture's store")
	}
	tx, err := s.Opened().Store().BeginCtx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(tx.AddNode("x/0"), tx.SetNodeLabel("x/0", "Ext"), tx.AddEdge("x/0", "x/0", 2.5)); err != nil {
		t.Fatal(errors.Join(err, tx.Rollback()))
	}
	if err := tx.CommitCtx(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

// reopenVerify closes, reopens and verifies s.
func reopenVerify(t *testing.T, s *StoreDB) error {
	t.Helper()
	if err := s.prepareReopen(); err != nil {
		t.Fatal(err)
	}
	if err := s.reopen(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.Opened() == nil || s.Opened().Graph() != s.Graph() {
		t.Fatal("Opened does not follow the reopened generation")
	}
	return s.Verify(context.Background())
}

// TestExternalLedger: Verify accounts for nodes and edges committed through
// Opened by a registered External ledger, fails when the ledger's node or
// edge count or its own check disagrees with the reopened graph, and, without
// a ledger, still refuses nodes it cannot account for (unchanged behaviour).
func TestExternalLedger(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ext  []External
		ok   bool
	}{
		{"matching", []External{fakeLedger{nodes: 1, edges: 1, key: "x/0"}}, true},
		{"none", nil, false},
		{"overcounted", []External{fakeLedger{nodes: 2, edges: 1, key: "x/0"}}, false},
		{"edges undercounted", []External{fakeLedger{nodes: 1, key: "x/0"}}, false},
		{"edges overcounted", []External{fakeLedger{nodes: 1, edges: 2, key: "x/0"}}, false},
		{"lost", []External{fakeLedger{nodes: 1, edges: 1, key: "x/1"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := openTestStoreDB(t)
			for _, e := range tc.ext {
				s.AddExternal(e)
			}
			err := reopenVerify(t, s)
			if tc.ok != (err == nil) || (err != nil && !errors.Is(err, ErrDurability)) {
				t.Fatalf("Verify = %v, want ok %v (ErrDurability otherwise)", err, tc.ok)
			}
		})
	}
}
