package record_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestLongKeyLookupDuringRollback: a writer interns a long user key while the
// transaction that created the same key rolls back. The lookup has read the
// creator's KEY_BY_ID entry; the rollback removes the entry and frees the key's
// chain, another node takes the pages, and the lookup reads the chain. It must
// report the creator as a conflict, not the chain as corrupt (rmp #3947).
func TestLongKeyLookupDuringRollback(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g, err := paged.OpenInMemory(ctx, paged.Config[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: fixedFloat{}},
		&paged.Options{PageCacheBytes: 8 << 20})
	must3940(t, err)
	t.Cleanup(func() { must3940(t, g.Close(context.Background())) })
	c := g.Components()
	key := strings.Repeat("k", 40<<10) // held in a chain
	create := func() (*paged.Tx[string, float64], uint64) {
		tx, err := g.Begin(ctx)
		must3940(t, err)
		id, created, err := tx.CreateKeyedNode(ctx, key, nil, nil)
		if err != nil || !created {
			t.Fatalf("create: %t, %v", created, err)
		}
		return tx, id
	}
	// The rollback of one creation, undisturbed, tells its number of steps. Its
	// last step undoes the ID_BY_KEY entry and waits for the key's stripe, which
	// the lookup holds.
	tx, _ := create()
	base := c.Rollback.Stats().Steps
	must3940(t, tx.Rollback(ctx))
	steps := c.Rollback.Stats().Steps - base

	creator, id := create()
	ended := make(chan error, 1)
	var fired atomic.Bool // purge calls the seam too, from its own goroutine
	record.SetOnStep(c.Dyn, func(at record.Step, got uint64) {
		if at != record.StepChain || got&(1<<56-1) != id || got == id || !fired.CompareAndSwap(false, true) {
			return // not the chain of the creator's key
		}
		base := c.Rollback.Stats().Steps
		go func() { ended <- creator.Rollback(ctx) }()
		for end := time.Now().Add(20 * time.Second); c.Rollback.Stats().Steps < base+steps-1; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Errorf("the rollback stopped after %d of %d steps", c.Rollback.Stats().Steps-base, steps)
				return
			}
		}
		if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			for range 4 { // takes the freed pages
				other := []paged.Property{{Key: "o", Value: value.StringValue(strings.Repeat("o", 40<<10))}}
				if _, err := tx.CreateNode(ctx, nil, other); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Errorf("reuse: %v", err)
		}
	})
	tx, err = g.Begin(ctx)
	must3940(t, err)
	_, _, err = tx.CreateKeyedNode(ctx, key, nil, nil)
	record.SetOnStep(c.Dyn, nil)
	if !fired.Load() {
		t.Fatal("the lookup did not read the key's chain")
	}
	must3940(t, <-ended)
	if err != nil && !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Errorf("intern of a key whose creator rolls back: %v, want success or a conflict", err)
	}
	must3940(t, tx.Rollback(ctx))
	// The key is free afterwards.
	must3940(t, g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		_, _, err := tx.CreateKeyedNode(ctx, key, nil, nil)
		return err
	}))
}
