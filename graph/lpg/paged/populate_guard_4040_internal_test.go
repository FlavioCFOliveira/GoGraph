package paged

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestPopulateRefusesAForeignIndex_4040: a tree id is used again once its tree is released, so the index
// registered under the tree id of a definition can be another one. A build must not take it for its
// own: it would put the foreign index in use over a tree without its entries, and reads by its
// property would miss every row.
func TestPopulateRefusesAForeignIndex_4040(t *testing.T) {
	ctx := t.Context()
	g, err := OpenInMemory[int, float64](ctx, Config[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()}, &Options{Streams: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if err := g.Update(ctx, func(tx *Tx[int, float64]) error {
		_, err := tx.CreateNode(ctx, []string{"L"}, []Property{{Key: "p", Value: value.Int64Value(1)}, {Key: "q", Value: value.Int64Value(2)}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	token := func(k record.TokenKind, name string) uint32 {
		id, ok, err := g.c.Tokens.Lookup(ctx, k, name)
		if err != nil || !ok {
			t.Fatalf("token %q: %t, %v", name, ok, err)
		}
		return id
	}
	label, p, q := token(record.TokenLabel, "L"), token(record.TokenPropKey, "p"), token(record.TokenPropKey, "q")
	var id, tree uint32
	if err := g.Update(ctx, func(tx *Tx[int, float64]) (err error) {
		id, err = tx.CreateSchema(ctx, record.SchemaDef{Name: "on q", Kind: record.SchemaIndex, Entity: record.SchemaNodes, SubKind: 2, TokenID: label, PropKeyID: q, State: record.SchemaPopulating})
		if err != nil {
			return err
		}
		tree, _, err = tx.SchemaTree(ctx, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	foreign, err := g.c.Indexes.RegisterPopulating(ctx, index.PropDef{TreeID: tree, Token: label, PropKey: p, Entity: index.EntityNode})
	if err != nil {
		t.Fatal(err)
	}

	if err := g.PopulateIndex(ctx, id); !errors.Is(err, index.ErrInvalidConfig) {
		t.Errorf("PopulateIndex over the foreign index: error %v, want %v", err, index.ErrInvalidConfig)
	}
	if !foreign.Populating() {
		t.Error("the foreign index is in use")
	}
	def, ok, err := g.c.Schema.Committed(ctx, id)
	if err != nil || !ok || def.State != record.SchemaPopulating {
		t.Errorf("the definition is %+v (%t, %v), want it POPULATING", def, ok, err)
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []uint32{p, q} {
		if x, ok := g.c.Kernel.FindIndex(tx.Snapshot(), index.EntityNode, label, key); ok {
			t.Errorf("a reader finds an index on key %d: %+v", key, x.Def())
		}
	}

	if err := tx.Rollback(ctx); err != nil { // a build waits for older snapshots
		t.Fatal(err)
	}

	// Without the foreign index the build goes through.
	g.c.Indexes.Unregister(tree)
	if err := g.PopulateIndex(ctx, id); err != nil {
		t.Errorf("PopulateIndex: %v", err)
	}
}
