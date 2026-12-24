package storecheck_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestPendingRecheckIsNoDefect closes a store before purge reached a rolled-back
// transaction whose no-flip records order it to check index entries again. The
// entries are stale, but purge still knows them: the check reports nothing. Once the
// next open has purged the transaction, the entries are gone (rmp #3972).
func TestPendingRecheckIsNoDefect(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "db")
	open := func() *store.Opened[string, int64] {
		t.Helper()
		o, err := store.OpenPagedCtx(ctx, dir, store.Options[string, int64]{Codec: codec.String(), WeightCodec: codec.Int64Weight()},
			&paged.Options{PageCacheBytes: 4 << 20, NoSync: true, CheckpointInterval: 1000 * time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	check := func() {
		t.Helper()
		rep, err := storecheck.Check(ctx, storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}, storecheck.LevelCrossRef)
		if err != nil || !rep.OK() {
			t.Fatalf("%v, %v", rep, err)
		}
	}
	purged := func(g *paged.Graph[string, int64], what string, done func() bool) {
		t.Helper()
		p := g.Components().Purger
		for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(time.Millisecond) {
			p.Notify()
			if time.Now().After(deadline) {
				t.Fatalf("%s: %+v", what, p.Stats())
			}
		}
	}
	o := open()
	g := o.Paged()
	ix, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "p", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: 2})
	if err != nil {
		t.Fatal(err)
	}
	var id uint64
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(g.Update(ctx, func(tx *paged.Tx[string, int64]) (err error) {
		id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: value.Int64Value(1)}})
		return err
	}))
	hold := g.BeginRead()
	must(g.Update(ctx, func(tx *paged.Tx[string, int64]) error { _, err := tx.RemoveLabel(ctx, id, "L"); return err }))
	removed := g.Components().Clock.ReadTS()
	tx, err := g.Begin(ctx)
	must(err)
	_, err = tx.AddLabel(ctx, id, "L")
	must(err)
	g.EndRead(hold)
	purged(g, "purge of the removal", func() bool { return g.Components().Purger.PurgedThrough() >= removed })
	g.Components().Purger.Close()
	must(tx.Rollback(ctx))
	must(o.CloseCtx(ctx))
	check()

	o = open()
	g = o.Paged()
	purged(g, "purge after the open", func() bool { s := g.Components().Purger.Stats(); return s.History == 0 && s.Passes > 2 })
	def, ok, err := g.Components().Schema.Committed(ctx, ix)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	tree, err := g.Components().Directory.Open(ctx, def.TreeID)
	must(err)
	c := tree.Seek(ctx, nil, nil)
	if c.Next() {
		t.Errorf("the index still holds the entry %x", c.Key())
	}
	must(c.Err())
	c.Close()
	must(o.CloseCtx(ctx))
	check()
}
