package paged

// Regression test of rmp #3745 (the schema resumer over a fail-stopped
// store): a resumption step that fails because the store has fail-stopped
// leaves that definition and every later one POPULATING, logs nothing and
// attempts no drop. Before the fix the resumer treated the fail-stop as an
// ordinary failure: it attempted a drop the stopped store refused, logged
// "it was dropped", and went on with every remaining definition.
//
// Layer: short. Not parallel: it captures the default slog logger, which the
// resumer writes to.

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestResumeStopsOnFailStop: two POPULATING property-index definitions are
// resumed after the page cache fail-stopped; the resumer returns at the first
// failure without logging.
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

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	_ = g.c.Pager.Fail(errors.New("injected page write-back failure")) // returns the Pager's fail-stop error, read below
	if err := g.c.Pager.Err(); err == nil {
		t.Fatal("Pager.Fail left the Pager healthy")
	}
	g.resumeSchema(ctx, defs)
	if logs.Len() != 0 {
		t.Fatalf("the resumer went on over the fail-stopped store:\n%s", logs.String())
	}
}
