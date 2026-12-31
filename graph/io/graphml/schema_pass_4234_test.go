package graphml

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// The schema pass asks for each node whether it has a key, and reads no key and no weight
// (rmp #4234).
func TestSchemaPassReadsNoKeys_4234(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g, err := paged.OpenInMemory(ctx, paged.Config[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()}, &paged.Options{PageCacheBytes: 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	prop := []paged.Property{{Key: "p", Value: value.Int64Value(1)}}
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		var last uint64
		for _, key := range []string{"a", "b", "c", "d"} {
			id, _, err := tx.MergeNode(ctx, key)
			if err != nil {
				return err
			}
			if _, err := tx.AddLabel(ctx, id, "L"); err != nil {
				return err
			}
			if last != 0 {
				if _, err := tx.CreateRel(ctx, last, id, "T", 5, prop); err != nil {
					return err
				}
			}
			last = id
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	src, err := storeio.Open(ctx, g)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	sc, err := scanStoreSchema(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	if !sc.anyLabels || !sc.anyTypes || len(sc.rels.names) != 1 {
		t.Errorf("schema %+v lacks what the graph has", sc)
	}
	if l := src.Lookups(); l.Keys != 0 || l.Weights != 0 || l.KeyTests != 4 {
		t.Errorf("the schema pass made the look-ups %+v", l)
	}
}
