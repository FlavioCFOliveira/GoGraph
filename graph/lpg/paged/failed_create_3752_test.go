package paged_test

// Regression test of rmp #3752: a CREATE INDEX whose error reached the caller
// leaves no definition that a later open lists or rebuilds. The store
// fail-stops right after the definition's POPULATING commit, so CreateIndex
// fails and its drop is refused; the next store open drops the definition
// before it returns. Before the fix the open returned with the definition
// listed POPULATING and its schema resumer rebuilt it to ONLINE in the
// background; in the ioerr soak every retry left one more definition rebuilt
// at every reopen (121 ids, rmp #3745).
//
// Layer: short.

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestFailedCreateIndexDroppedAtOpen: CreateIndex fails on a store that
// fail-stops after the definition commits; the definition is durable
// POPULATING (checked through an assembly that stops short of the store
// open's drop), and store.OpenPagedCtx returns with no definition of that
// name in any state.
func TestFailedCreateIndexDroppedAtOpen(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "store")

	var (
		armed atomic.Bool
		live  atomic.Pointer[paged.Graph[int, int64]]
	)
	hooks := &commithold.Hooks{AfterDurable: func(uint64, uint64) {
		if g := live.Load(); g != nil && armed.CompareAndSwap(true, false) {
			_ = g.Components().Pager.Fail(errors.New("injected data-file write-back failure")) // the fail-stop error is what CreateIndex must return
		}
	}}
	o, err := store.OpenPagedCtx(ctx, dir, intStoreOptions(), &paged.Options{NoSync: true, CommitHooks: hooks})
	if err != nil {
		t.Fatal(err)
	}
	g := o.Paged()
	live.Store(g)
	for range testfw.IntBetween(env.Rand(), 1, 16) {
		if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			_, err := tx.CreateNode(ctx, []string{"R"}, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.Tokens().Create(ctx, record.TokenPropKey, "p"); err != nil { // no token write inside CreateIndex
		t.Fatal(err)
	}
	armed.Store(true) // the next durable commit is the definition's POPULATING commit
	_, err = g.CreateIndex(ctx, paged.IndexSpec{Name: "fx", Token: "R", PropKey: "p", Entity: record.SchemaNodes, Kind: 2})
	if !errors.Is(err, pagefile.ErrStoreUnavailable) {
		t.Fatalf("CreateIndex on a store that fail-stopped during it: %v, want an error wrapping pagefile.ErrStoreUnavailable", err)
	}
	if armed.Load() {
		t.Fatal("setup: the fail-stop hook never fired")
	}
	_ = o.Close() // fails: the final checkpoint of a stopped store cannot run

	// The failed CREATE left its definition durable: an assembly that stops
	// before the open's drop lists it POPULATING.
	c, err := paged.Assemble(ctx, dir, &paged.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(errors.Join(err, c.Close(context.Background())))
	}
	if state, ok := schemaState(ctx, t, c, "fx"); !ok || state != record.SchemaPopulating {
		t.Fatalf("setup: after the failed CREATE the definition is present=%t state=%v, want POPULATING", ok, state)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatal(err)
	}

	o, err = store.OpenPagedCtx(ctx, dir, intStoreOptions(), &paged.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	if state, ok := schemaState(ctx, t, o.Paged().Components(), "fx"); ok {
		t.Errorf("the store open returned with the failed CREATE's definition listed (state %v); want no definition", state)
	}
	if err := o.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// schemaState returns the state of the committed definition name, and
// whether one exists.
func schemaState(ctx context.Context, t *testing.T, c *paged.Components, name string) (record.SchemaState, bool) {
	t.Helper()
	for def, err := range c.Schema.All(ctx) {
		if err != nil {
			t.Fatalf("read schema: %v", err)
		}
		if def.Name == name {
			return def.State, true
		}
	}
	return 0, false
}
