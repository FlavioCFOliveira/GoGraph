package paged

// Regression test of rmp #3745, carried to the synchronous drop of rmp #3752:
// over a fail-stopped store the drop of the unacknowledged POPULATING
// definitions fails with the store's fail-stop error and keeps them listed,
// so the open fails and the next open drops them. Before #3745 the resumer
// treated the fail-stop as an ordinary failure: it attempted a drop the
// stopped store refused, logged "it was dropped", and went on with every
// remaining definition.
//
// Layer: short.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestResumeStopsOnFailStop: two POPULATING property-index definitions are
// dropped after the page cache fail-stopped; the drop fails with the
// fail-stop error and both stay listed.
func TestResumeStopsOnFailStop(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g, err := OpenInMemory(ctx, Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}, &Options{PageCacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = g.Close(context.Background()) // the store fail-stopped: Close may report the cause
	})
	lbl, err := g.Tokens().Create(ctx, record.TokenLabel, "Res")
	if err != nil {
		t.Fatal(err)
	}
	key, err := g.Tokens().Create(ctx, record.TokenPropKey, "p")
	if err != nil {
		t.Fatal(err)
	}
	defs := make([]populatingDef, 0, 2)
	for _, name := range []string{"res1", "res2"} {
		var id uint32
		if err := g.Update(ctx, func(tx *Tx[int, int64]) error {
			var cerr error
			id, cerr = tx.CreateSchema(ctx, record.SchemaDef{
				Name: name, Kind: record.SchemaIndex, Entity: record.SchemaNodes, SubKind: 2,
				TokenID: lbl, PropKeyID: key, State: record.SchemaPopulating,
			})
			return cerr
		}); err != nil {
			t.Fatalf("create POPULATING %s: %v", name, err)
		}
		defs = append(defs, populatingDef{id: id})
	}

	_ = g.c.Pager.Fail(errors.New("injected page write-back failure")) // returns the Pager's fail-stop error, read below
	if err := g.c.Pager.Err(); err == nil {
		t.Fatal("Pager.Fail left the Pager healthy")
	}
	g.unacked = defs
	if err := g.DropUnacknowledgedSchema(ctx); !errors.Is(err, pagefile.ErrStoreUnavailable) {
		t.Fatalf("drop over a fail-stopped store: %v, want an error wrapping pagefile.ErrStoreUnavailable", err)
	}
	if len(g.unacked) != len(defs) {
		t.Fatalf("after the failed drop %d definitions stay listed, want %d", len(g.unacked), len(defs))
	}
}
