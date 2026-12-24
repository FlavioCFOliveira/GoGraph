package paged

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// countedBufs counts the loans of the pool it wraps.
type countedBufs struct {
	record.VisBuffers
	lent, returned int
}

func (c *countedBufs) Lend() (*record.VisBuffer, bool) { c.lent++; return c.VisBuffers.Lend() }

func (c *countedBufs) Return(b *record.VisBuffer, charged bool) {
	c.returned++
	c.VisBuffers.Return(b, charged)
}

// TestHubWalkUsesTheChargedPool_4037: a relationship of a dense hub under versions in flight walks
// them once, with a buffer of the pool the memory budget counts.
func TestHubWalkUsesTheChargedPool_4037(t *testing.T) {
	ctx := t.Context()
	g, err := OpenInMemory[int, float64](ctx, Config[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()}, &Options{Streams: 8, MemoryBudgetBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	if g.work.visBufs.acct == nil {
		t.Fatal("the pool has no account")
	}
	var hub, leaf uint64
	var typ uint32
	if err := g.Update(ctx, func(tx *Tx[int, float64]) error {
		var err error
		if hub, _, err = tx.CreateKeyedNode(ctx, 1, nil, nil); err != nil {
			return err
		}
		if leaf, _, err = tx.CreateKeyedNode(ctx, 2, nil, nil); err != nil {
			return err
		}
		for range 300 {
			if _, err := tx.CreateRel(ctx, hub, leaf, "T", 1, nil); err != nil {
				return err
			}
		}
		typ, err = tx.token(ctx, record.TokenRelType, "T")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	other, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback(context.Background()) }()
	for v := range int64(20) {
		other.NextStatement()
		if err := other.SetNodeProperty(ctx, hub, "x", value.Int64Value(v)); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := tx.ensureWriter(ctx); err != nil {
		t.Fatal(err)
	}
	weight, err := tx.encodeWeight(1)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		id, err := g.c.RelIDs.Allocate(ctx, tx.utx.Stream())
		if err != nil {
			t.Fatal(err)
		}
		rc, charged := tx.getRelChange()
		if pool, ok := rc.Bufs.(lentVisBufs); !ok || pool.p != g.work.visBufs {
			t.Fatalf("the buffers come from %T, not from the charged pool", rc.Bufs)
		}
		c := &countedBufs{VisBuffers: rc.Bufs}
		rc.Bufs = c
		err = g.c.RelWriter.Create(ctx, rc, id, &record.NewRel{Weight: weight, Src: hub, Dst: leaf, Type: typ})
		tx.putRelChange(rc, charged)
		if err != nil {
			t.Fatal(err)
		}
		if c.lent != 1 || c.returned != 1 {
			t.Errorf("relationship %d: %d buffers lent and %d returned, want one walk", i, c.lent, c.returned)
		}
	}
}
