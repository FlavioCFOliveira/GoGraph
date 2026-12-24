package paged_test

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// dropWhenSeen drops the definition called name as soon as it is committed, once the clock has
// moved by commits more.
func dropWhenSeen(t *testing.T, g *paged.Graph[int, int64], name string, commits uint64) error {
	ctx := t.Context()
	c := g.Components()
	for {
		for def, err := range c.Schema.All(ctx) {
			if err != nil {
				return err
			}
			if def.Name != name {
				continue
			}
			for at := c.Clock.ReadTS(); c.Clock.ReadTS() < at+commits; {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			for {
				err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error { return tx.DropSchema(ctx, def.ID) })
				if err == nil || !strings.Contains(err.Error(), "another transaction") {
					return err
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// TestDropDuringBulkPhase_4040: an index dropped while its build reads the store must not come into the
// registry after it: every later write of the property would fail.
func TestDropDuringBulkPhase_4040(t *testing.T) {
	ctx := t.Context()
	o := must3996(t, filepath.Join(t.TempDir(), "s"), nil)
	defer close3996(t, o)
	g := o.Paged()
	for range 10 {
		if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			for i := range 4000 {
				if _, err := tx.CreateNode(ctx, []string{"X"}, []paged.Property{{Key: "p", Value: value.Int64Value(int64(i))}}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	during := 0
	for i := range 12 {
		name := fmt.Sprint("ix", i)
		dropped := make(chan error, 1)
		go func() { dropped <- dropWhenSeen(t, g, name, 1) }()
		_, err := g.CreateIndex(ctx, paged.IndexSpec{Name: name, Token: "X", PropKey: "p", Entity: record.SchemaNodes, Kind: 2})
		derr := <-dropped
		g.Components().Purger.Drain(ctx)
		werr := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			_, err := tx.CreateNode(ctx, []string{"X"}, one4035())
			return err
		})
		if err == nil && derr == nil {
			continue // dropped after the build
		}
		if derr != nil {
			t.Fatalf("drop: %v (build: %v)", derr, err)
		}
		during++
		if werr != nil {
			t.Fatalf("round %d: a write after the drop: %v (build: %v)", i, werr, err)
		}
	}
	if during == 0 {
		t.Error("no index was dropped during its build: nothing was tested")
	}
}

// TestDropBeforeConstraintIsInForce_4040: another transaction drops a constraint after its CREATE
// is published and before it is in force. It must not come into force after the drop, without a
// definition: a UNIQUE one would refuse every write once its tree is gone.
func TestDropBeforeConstraintIsInForce_4040(t *testing.T) {
	for _, kind := range []index.ConstraintKind{index.ConstraintUnique, index.ConstraintNotNull, index.ConstraintPropertyType} {
		t.Run(kind.String(), func(t *testing.T) {
			ctx := t.Context()
			var g *paged.Graph[int, int64]
			var armed atomic.Bool
			hooks := &commithold.Hooks{AfterPublish: func(uint64, uint64) {
				if !armed.CompareAndSwap(true, false) {
					return
				}
				done := make(chan error, 1)
				go func() { done <- dropWhenSeen(t, g, "c", 0) }()
				if err := <-done; err != nil {
					t.Errorf("drop: %v", err)
				}
			}}
			o := must3996(t, filepath.Join(t.TempDir(), "s"), func(o *paged.Options) { o.CommitHooks = hooks })
			defer close3996(t, o)
			g = o.Paged()
			spec := paged.ConstraintSpec{Name: "c", Token: "X", PropKey: "p", Entity: record.SchemaNodes, Kind: kind}
			if kind == index.ConstraintPropertyType {
				spec.TypeText = "INTEGER"
			}
			armed.Store(true)
			id, err := g.CreateConstraint(ctx, spec)
			if armed.Load() {
				t.Fatal("the hook did not run: nothing was tested")
			}
			if err == nil {
				t.Errorf("CREATE of the dropped constraint succeeded with id %d", id)
			}
			g.Components().Purger.Drain(ctx)
			for id := range uint32(100) {
				if k, ok := g.Components().Constraints.ByID(id); ok {
					t.Errorf("constraint %q is in force without a definition", k.Name)
				}
			}
			for range 2 {
				if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
					_, err := tx.CreateNode(ctx, []string{"X"}, one4035())
					return err
				}); err != nil {
					t.Errorf("a write after the drop: %v", err)
				}
			}
		})
	}
}
