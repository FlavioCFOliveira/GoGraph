package paged_test

// Regression test of rmp #3752 F5 (storage audit): the open's drop of the
// unacknowledged POPULATING definitions waits for a recovery loser that owns
// the newest version of one of them. Recovery leaves the loser ABORTING and
// the rollback pool undoes it after Components.Start, newest record first, so
// a loser with many later writes still owns the definition when the drop
// runs. Before the fix the schema store refused the drop with a plain
// ErrSchemaConflict, which the write loop does not wait out, and every open
// failed ("record: schema definition written by another transaction"; 5 of 5
// opens in the audit). At HEAD the open left the definition listed.
//
// Layer: short.

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// loserWrites is the number of node inserts the loser makes after its
// schema write: its rollback undoes them before it reaches the schema entry.
const loserWrites = 200

// TestOpenDropsDefinitionOwnedByLoser: a committed POPULATING definition,
// then a transaction that rewrites it and inserts loserWrites nodes is
// interrupted by a fail-stop; the next store open succeeds on its first
// attempt, finds that loser, and returns with the definition dropped.
func TestOpenDropsDefinitionOwnedByLoser(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "store")
	opts := &paged.Options{NoSync: true}

	o, err := store.OpenPagedCtx(ctx, dir, intStoreOptions(), opts)
	if err != nil {
		t.Fatal(err)
	}
	g := o.Paged()
	lbl, err := g.Tokens().Create(ctx, record.TokenLabel, "Res")
	if err != nil {
		t.Fatal(err)
	}
	key, err := g.Tokens().Create(ctx, record.TokenPropKey, "p")
	if err != nil {
		t.Fatal(err)
	}
	var id uint32
	if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		var cerr error
		id, cerr = tx.CreateSchema(ctx, record.SchemaDef{
			Name: "fx", Kind: record.SchemaIndex, Entity: record.SchemaNodes, SubKind: 2,
			TokenID: lbl, PropKeyID: key, State: record.SchemaPopulating,
		})
		return cerr
	}); err != nil {
		t.Fatal(err)
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.SetSchemaState(ctx, id, record.SchemaPopulating); err != nil {
		t.Fatal(err)
	}
	for range loserWrites + testfw.IntBetween(env.Rand(), 0, 16) {
		if _, err := tx.CreateNode(ctx, []string{"L"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	_ = g.Components().Pager.Fail(errors.New("injected data-file write-back failure")) // the store stops with tx in flight: tx becomes a recovery loser
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	_ = o.CloseCtx(cctx) // fails: tx is still open and the final checkpoint of a stopped store cannot run
	cancel()

	octx, ocancel := context.WithTimeout(ctx, time.Minute)
	defer ocancel()
	o, err = store.OpenPagedCtx(octx, dir, intStoreOptions(), opts)
	if err != nil {
		t.Fatalf("the open after the fail-stop failed: %v", err)
	}
	if n := len(o.PagedRecovery().Losers); n != 1 {
		_ = o.Close() // the setup check failed; the result is reported below
		t.Fatalf("setup: recovery found %d losers, want 1 (the transaction holding the definition)", n)
	}
	if state, ok := schemaState(ctx, t, o.Paged().Components(), "fx"); ok {
		t.Errorf("the open returned with the definition owned by the loser listed (state %v); want it dropped", state)
	}
	if err := o.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}
