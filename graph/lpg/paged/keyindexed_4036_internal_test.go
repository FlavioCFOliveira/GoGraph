package paged

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestKeyIndexedWhileABuildRegisters_4036: from the start of a build on, a writer finds the index in
// the building set or in the registry, also when the build moves it from one to the other while
// the writer looks. A writer that misses it leaves an entry purge never removes.
func TestKeyIndexedWhileABuildRegisters_4036(t *testing.T) {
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
	if _, err := g.CreateIndex(ctx, IndexSpec{Name: "ix", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatal(err)
	}
	tok, _, err := g.c.Tokens.Lookup(ctx, record.TokenLabel, "L")
	if err != nil {
		t.Fatal(err)
	}
	pd := g.c.Indexes.Indexed(index.EntityNode, tok)[0].Def()

	// The labels after the indexed one keep the writer between its two looks for longer.
	tokens := make([]uint32, 512)
	for i := range tokens {
		tokens[i] = tok + uint32(i)
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	// phase is odd while the index is in the set, in the registry, or in both.
	var phase atomic.Uint64
	phase.Store(1)
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			phase.Add(1)
			g.c.Indexes.Unregister(pd.TreeID)
			if err := g.addBuilding(pd); err != nil {
				done <- err
				return
			}
			phase.Add(1)
			_, err := g.c.Indexes.RegisterPopulating(ctx, pd)
			g.removeBuilding(pd.TreeID)
			if err != nil {
				done <- err
				return
			}
		}
	}()
	looks, missed := 0, 0
	for i := 0; looks < 20000 && i < 5_000_000; i++ {
		before := phase.Load()
		found := tx.keyIndexed(index.EntityNode, tokens, pd.PropKey)
		if before%2 == 1 && phase.Load() == before {
			looks++
			if !found {
				missed++
			}
		}
	}
	close(stop)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if looks == 0 {
		t.Fatal("no look fell into one build: nothing was tested")
	}
	if missed > 0 {
		t.Errorf("%d of %d looks missed an index whose build had begun", missed, looks)
	}
}
