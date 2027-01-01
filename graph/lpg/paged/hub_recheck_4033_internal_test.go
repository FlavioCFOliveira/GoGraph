package paged

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// degreeHook4033 runs f between the dense entry of a relationship and the second look at the node.
type degreeHook4033 struct {
	record.DegreeDeltas
	f func()
}

func (h degreeHook4033) AddDegree(node uint64, t uint32, d record.Dir, n int64) {
	h.DegreeDeltas.AddDegree(node, t, d, n)
	h.f()
}

// TestHubCreatedAgainUnderAWrite_4033: a dense hub is deleted and created again under its key
// after a write has looked at it and before the write looks again. The delete does not see the
// new entry when it was not there yet, so the write must find that the hub is another node.
func TestHubCreatedAgainUnderAWrite_4033(t *testing.T) {
	ctx := t.Context()
	g, err := OpenInMemory[int, float64](ctx, Config[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()}, &Options{Streams: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	update := func(f func(tx *Tx[int, float64]) error) error { return g.Update(ctx, f) }
	node := func(tx *Tx[int, float64], key int) uint64 {
		id, _, err := tx.CreateKeyedNode(ctx, key, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	var hub, leaf uint64
	var typ uint32
	if err := update(func(tx *Tx[int, float64]) error {
		hub, leaf = node(tx, 1), node(tx, 2)
		for i := range 300 {
			if _, err := tx.CreateRel(ctx, hub, node(tx, 1000+i), "T", 1, nil); err != nil {
				return err
			}
		}
		typ, err = tx.token(ctx, record.TokenRelType, "T")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// stamp writes a delete stamp or a revival of the hub in a transaction of its own. A real
	// delete after the entry is refused for it; one that ran before the entry was written
	// leaves the same versions.
	stamp := func(op nodeOp) {
		if err := update(func(x *Tx[int, float64]) (err error) {
			defer x.endWrite(&err)
			if err := x.ensureWriter(ctx); err != nil {
				return err
			}
			_, err = x.writeNode(ctx, hub, mvcc.StoreNodeExistence, &nodeEdit{op: op})
			return err
		}); err != nil {
			t.Errorf("the other transaction: %v", err)
		}
	}
	for _, ops := range [][]nodeOp{{opDelete}, {opRevive}, {opDelete, opRevive}} { // each begins where the last one ended
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.ensureWriter(ctx); err != nil {
			t.Fatal(err)
		}
		if ops[0] == opRevive { // there is no hub to write to: only the versions are put back
			stamp(opRevive)
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			continue
		}
		weight, err := tx.encodeWeight(1)
		if err != nil {
			t.Fatal(err)
		}
		id, err := g.c.RelIDs.Allocate(ctx, tx.utx.Stream())
		if err != nil {
			t.Fatal(err)
		}
		rc, charged := tx.getRelChange()
		ran := false
		rc.Degrees = degreeHook4033{rc.Degrees, func() {
			if !ran {
				ran = true
				for _, op := range ops {
					stamp(op)
				}
			}
		}}
		err = g.c.RelWriter.Create(ctx, rc, id, &record.NewRel{Weight: weight, Src: hub, Dst: leaf, Type: typ})
		tx.putRelChange(rc, charged)
		if !ran {
			t.Fatal("the entry went into the record of the hub: the case is not tested")
		}
		if !errors.Is(err, mvcc.ErrSerializationConflict) {
			t.Errorf("operations %v under the write: error %v, want a serialization conflict", ops, err)
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Error(err)
		}
	}
}
