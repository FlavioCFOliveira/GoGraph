package paged_test

// lpg_constraints_test.go — coordinator follow-up to D565 (task 3434): the
// schema constraints of a paged store (UNIQUE, NOT NULL, PROPERTY TYPE) hold
// for *lpg.Graph writes routed to the store, whose NoteConstraintTouch is a
// no-op, and the explicit-transaction barrier helpers (LockBarrier,
// ApplyInsideLockedTx, AmbientWriteTx) refuse on a paged graph instead of
// running each write as its own storage transaction.

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestLPGWritesEnforcePagedConstraints: every violating write through the
// lpg surface — an implicit mutator and an atomic batch — is refused with the
// store's constraint error and leaves nothing; conforming writes commit.
func TestLPGWritesEnforcePagedConstraints(t *testing.T) {
	for _, e := range backedEngines() {
		t.Run(e.name, func(t *testing.T) {
			ctx := t.Context()
			g, pg := e.open(t)
			for _, spec := range []paged.ConstraintSpec{
				{Name: "uniq", Token: "Uniq", PropKey: "email", Entity: record.SchemaNodes, Kind: index.ConstraintUnique},
				{Name: "req", Token: "Req", PropKey: "name", Entity: record.SchemaNodes, Kind: index.ConstraintNotNull},
				{Name: "typed", Token: "Typed", PropKey: "age", Entity: record.SchemaNodes, Kind: index.ConstraintPropertyType, TypeText: "INTEGER"},
			} {
				if _, err := pg.CreateConstraint(ctx, spec); err != nil {
					t.Fatalf("CreateConstraint %s: %v", spec.Name, err)
				}
			}
			violation := func(what string, err error) {
				t.Helper()
				if !errors.Is(err, index.ErrConstraintViolation) {
					t.Errorf("%s = %v, want a constraint violation", what, err)
				}
			}
			mustNil := func(what string, err error) {
				t.Helper()
				if err != nil {
					t.Fatalf("%s: %v", what, err)
				}
			}

			// UNIQUE.
			for _, n := range []int{1, 2} {
				mustNil("AddNode", g.AddNode(n))
				mustNil("SetNodeLabel Uniq", g.SetNodeLabel(n, "Uniq"))
			}
			mustNil("first email", g.SetNodeProperty(1, "email", lpg.StringValue("a@x")))
			violation("duplicate email", g.SetNodeProperty(2, "email", lpg.StringValue("a@x")))

			// NOT NULL: the label without the property, and the removal of
			// the property, are refused; label and property in one atomic
			// batch commit.
			mustNil("AddNode 3", g.AddNode(3))
			violation("Req label without name", g.SetNodeLabel(3, "Req"))
			mustNil("AddNode 4", g.AddNode(4))
			mustNil("Req batch", g.ApplyAtomicallyTx(func(tx lpg.WriteTx) error {
				w := g.Writer(tx)
				if err := w.SetNodeProperty(4, "name", lpg.StringValue("n")); err != nil {
					return err
				}
				return w.SetNodeLabel(4, "Req")
			}))
			violation("remove Req name", g.DelNodeProperty(4, "name"))

			// PROPERTY TYPE.
			mustNil("AddNode 5", g.AddNode(5))
			mustNil("Typed label", g.SetNodeLabel(5, "Typed"))
			violation("Typed age as a string", g.SetNodeProperty(5, "age", lpg.StringValue("old")))
			mustNil("Typed age as an integer", g.SetNodeProperty(5, "age", lpg.Int64Value(7)))
			violation("Typed batch with a string age", g.ApplyAtomicallyTx(func(tx lpg.WriteTx) error {
				return g.Writer(tx).SetNodeProperty(5, "age", lpg.Float64Value(1.5))
			}))

			// The refused writes left nothing.
			prop := func(n int, key string) (lpg.PropertyValue, bool) {
				t.Helper()
				v, ok, err := g.NodePropertyCtx(ctx, n, key)
				if err != nil {
					t.Fatalf("NodePropertyCtx(%d, %q): %v", n, key, err)
				}
				return v, ok
			}
			if v, ok := prop(2, "email"); ok {
				t.Errorf("node 2 holds the refused email %v", v)
			}
			if labels, err := g.NodeLabelsCtx(ctx, 3); err != nil || len(labels) != 0 {
				t.Errorf("node 3 labels = %v, %v; want none (refused)", labels, err)
			}
			if v, ok := prop(4, "name"); !ok || v != lpg.StringValue("n") {
				t.Errorf("node 4 name after the refused removal = %v, %v", v, ok)
			}
			if v, ok := prop(5, "age"); !ok || v != lpg.Int64Value(7) {
				t.Errorf("node 5 age = %v, %v; want 7", v, ok)
			}
		})
	}
}

// TestLPGBarrierBracketUnsupportedOnPaged: the explicit-transaction barrier
// helpers refuse with ErrBackendUnsupported on a paged graph and write
// nothing.
func TestLPGBarrierBracketUnsupportedOnPaged(t *testing.T) {
	for _, e := range backedEngines() {
		t.Run(e.name, func(t *testing.T) {
			g, pg := e.open(t)
			if err := g.LockBarrierCtx(t.Context()); !errors.Is(err, lpg.ErrBackendUnsupported) {
				t.Errorf("LockBarrierCtx = %v, want ErrBackendUnsupported", err)
			}
			g.LockBarrier() // takes nothing; must not block or panic
			ran := false
			err := g.ApplyInsideLockedTx(func(tx lpg.WriteTx) error {
				ran = true
				return g.Writer(tx).AddNode(1)
			})
			if !errors.Is(err, lpg.ErrBackendUnsupported) || ran {
				t.Errorf("ApplyInsideLockedTx = %v (fn ran %v), want ErrBackendUnsupported without running fn", err, ran)
			}
			tx := g.AmbientWriteTx()
			if err := g.Writer(tx).AddNode(2); !errors.Is(err, lpg.ErrBackendUnsupported) {
				t.Errorf("write through AmbientWriteTx = %v, want ErrBackendUnsupported", err)
			}
			if err := tx.Err(); !errors.Is(err, lpg.ErrBackendUnsupported) {
				t.Errorf("AmbientWriteTx().Err() = %v, want ErrBackendUnsupported", err)
			}
			g.UnlockBarrier() // releases nothing
			p := probe(t, pg)
			for _, n := range []int{1, 2} {
				if _, ok := p.node(n); ok {
					t.Errorf("node %d exists after a refused bracket", n)
				}
			}
		})
	}
}
