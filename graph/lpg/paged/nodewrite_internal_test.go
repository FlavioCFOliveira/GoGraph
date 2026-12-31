package paged

import (
	"context"
	"reflect"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func openNodeWrite(t *testing.T) *Graph[float64, float64] {
	t.Helper()
	g, err := OpenInMemory[float64, float64](t.Context(), Config[float64, float64]{Codec: bitsCodec{}, WeightCodec: codec.Float64Weight()}, &Options{Streams: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return g
}

// TestRelabelChangesOnlyTheCountersOfTheLabel: a label that a node gains or loses changes the counters
// that name it. Before, each relationship took back and added again those of every label.
func TestRelabelChangesOnlyTheCountersOfTheLabel(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openNodeWrite(t)
	var hub uint64
	if err := g.Update(ctx, func(tx *Tx[float64, float64]) (err error) {
		if hub, err = tx.CreateNode(ctx, []string{"A", "B"}, nil); err != nil {
			return err
		}
		n, err := tx.CreateNode(ctx, []string{"C"}, nil)
		if err != nil {
			return err
		}
		for _, r := range [][2]uint64{{hub, n}, {hub, n}, {n, hub}, {hub, hub}, {hub, hub}} {
			if _, err := tx.CreateRel(ctx, r[0], r[1], "R", 1, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// The node count of D. Then, for the type and for any type: D(D, out), D(D, in), T(D, C),
	// T(C, D), and of the loops T(D, D), T(D, A), T(A, D), T(D, B), T(B, D).
	const want = 1 + 2*9
	for _, gain := range []bool{true, false} {
		if err := g.Update(ctx, func(tx *Tx[float64, float64]) error {
			change := tx.AddLabel
			if !gain {
				change = tx.RemoveLabel
			}
			if ok, err := change(ctx, hub, "D"); err != nil || !ok {
				t.Fatal(ok, err)
			}
			// The entries of the deltas, those that sum to zero included.
			if n := reflect.ValueOf(tx.deltas).Elem().FieldByName("entries").Len(); n != want || tx.deltas.Len() != want {
				t.Errorf("gained %v: %d counters touched, %d changed, want %d of each", gain, n, tx.deltas.Len(), want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// bitsCodec writes the bits of a float64: 0.0 and -0.0 are equal keys in Go and two keys here.
type bitsCodec struct{}

func (bitsCodec) Encode(b []byte, v float64) ([]byte, error) {
	return codec.Float64Weight().Encode(b, v)
}
func (bitsCodec) Decode(b []byte) (float64, []byte, error) { return codec.Float64Weight().Decode(b) }

// TestKeyResolvedOnce: several calls in a row on one key look it up in the tree once.
func TestKeyResolvedOnce(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openNodeWrite(t)
	if err := g.Update(ctx, func(tx *Tx[float64, float64]) error {
		id, created, err := tx.MergeNode(ctx, 1)
		if err != nil || !created {
			t.Fatal(created, err)
		}
		// A lookup reads pages; the calls below read none.
		before := g.c.Pager.Stats()
		for range 1000 {
			got, created, err := tx.MergeNode(ctx, 1)
			if err != nil || created || got != id {
				t.Fatal(got, created, err)
			}
			got, ok, err := tx.NodeID(ctx, 1)
			if err != nil || !ok || got != id {
				t.Fatal(got, ok, err)
			}
		}
		after := g.c.Pager.Stats()
		if n := after.Hits - before.Hits; n > 1000 { // purge and the other workers read some
			t.Errorf("2,000 calls on the key resolved last read %d pages, want none", n)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestKeyCacheIsForgotten: the key resolved last is looked up again when its node may be another one
// or none.
func TestKeyCacheIsForgotten(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openNodeWrite(t)
	negZero := 0.0
	negZero = -negZero
	node := func(tx *Tx[float64, float64], key float64, wantNew bool) uint64 {
		t.Helper()
		id, created, err := tx.MergeNode(ctx, key)
		if err != nil || created != wantNew {
			t.Fatalf("key %v: created %v, %v, want %v", key, created, err, wantNew)
		}
		return id
	}
	absent := func(tx *Tx[float64, float64], key float64) {
		t.Helper()
		if id, ok, err := tx.NodeID(ctx, key); err != nil || ok {
			t.Fatalf("key %v names node %d, %v, want none", key, id, err)
		}
	}

	// Deleted and created again, and two keys in turns, one of them equal in Go to the other.
	if err := g.Update(ctx, func(tx *Tx[float64, float64]) error {
		a := node(tx, 0, true)
		if err := tx.SetNodeProperty(ctx, a, "p", value.Int64Value(1)); err != nil {
			return err
		}
		if err := tx.DeleteNode(ctx, a); err != nil {
			return err
		}
		absent(tx, 0)
		a = node(tx, 0, true)
		b := node(tx, negZero, true)
		if a == b {
			t.Error("two keys name one node")
		}
		for range 2 {
			if x, y := node(tx, 0, false), node(tx, negZero, false); x != a || y != b {
				t.Errorf("the keys name %d and %d, want %d and %d", x, y, a, b)
			}
		}
		if err := tx.DetachDeleteNode(ctx, b); err != nil {
			return err
		}
		absent(tx, negZero)
		if x := node(tx, 0, false); x != a {
			t.Errorf("the key names %d, want %d", x, a)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A snapshot that moves: another transaction deletes the node between two statements.
	if err := g.Update(ctx, func(tx *Tx[float64, float64]) error {
		id := node(tx, 0, false)
		if err := g.Update(ctx, func(o *Tx[float64, float64]) error { return o.DeleteNode(ctx, id) }); err != nil {
			return err
		}
		if moved, err := tx.AdvanceSnapshot(); err != nil || !moved {
			t.Fatal(moved, err)
		}
		absent(tx, 0)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A transaction that is rolled back leaves nothing to the next one, which has its memory.
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	node(tx, 5, true)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Update(ctx, func(tx *Tx[float64, float64]) error { absent(tx, 5); return nil }); err != nil {
		t.Fatal(err)
	}
}
