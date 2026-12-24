package paged

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
)

// TestAbsentRelationshipLookups looks up a relationship id that does not exist
// through the callers that once read the cursor although it had no position
// (rmp #3764). A default build answers 0 for such a read, so only the
// gograph_invariants build, where it panics, tells the two apart.
func TestAbsentRelationshipLookups(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g, err := OpenInMemory(ctx, Config[int, float64]{Codec: codec.Int(), Weightless: true}, &Options{PageCacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tx.Rollback(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("Rollback: %v", err)
		}
	}()
	const absent = 12345
	if err := tx.DeleteRel(ctx, absent); !errors.Is(err, ErrRelNotFound) {
		t.Errorf("DeleteRel = %v, want ErrRelNotFound", err)
	}
	con := &index.Constraint{Entity: index.EntityRel, Kind: index.ConstraintUnique}
	if _, has, err := newLPGTx(tx).constrainedValue(ctx, tx.Snapshot(), con, absent); has || err != nil {
		t.Errorf("constrainedValue = %t, %v; want false, nil", has, err)
	}
}
