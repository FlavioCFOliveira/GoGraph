package index_test

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestPurgeAfterTreeRelease is a regression test of rmp #3956. The commit of a
// DROP INDEX is published before the index leaves the registry, so purge may
// release the tree and then purge a transaction that wrote to the index while
// it is still registered. Purge took the missing tree for a failure and
// stopped until the store was opened again. The test releases the tree of a
// registered index and purges both kinds of records that lead to it.
func TestPurgeAfterTreeRelease(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rollback bool // the last write rolls back: purge re-checks its no-flip record
	}{
		{"entry of a replaced version", false},
		{"no-flip record of a rollback", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			g := openGraph(t)
			c := g.Components()
			_, p := createIndex(ctx, t, g, "ix", "L", "p", record.SchemaNodes, kindBTree)
			var id uint64
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
				var err error
				id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: iv(1)}})
				return err
			})
			hold := view(ctx, t, g) // purge waits below the next commit
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { return tx.SetNodeProperty(ctx, id, "p", iv(2)) })
			if tc.rollback {
				replaced := c.Clock.ReadTS()
				tx, err := g.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err := tx.SetNodeProperty(ctx, id, "p", iv(1)); err != nil { // entry 1 is still there
					t.Fatal(err)
				}
				hold.Close()
				awaitPurged(t, g, replaced)
				hold = view(ctx, t, g)
				if err := tx.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
			}
			releaseTree(ctx, t, g, p)
			hold.Close()
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
				_, err := tx.CreateNode(ctx, nil, nil)
				return err
			})
			ts := c.Clock.ReadTS()
			for end := time.Now().Add(20 * time.Second); c.Purger.PurgedThrough() < ts; time.Sleep(time.Millisecond) {
				if err := c.Purger.Err(); err != nil || time.Now().After(end) {
					t.Fatalf("purge stopped at %d, below %d: %v", c.Purger.PurgedThrough(), ts, err)
				}
				c.Purger.Notify()
			}
		})
	}
}

// releaseTree drops and releases the tree of p, which stays registered.
func releaseTree(ctx context.Context, t *testing.T, g *graphT, p *index.PropIndex) {
	t.Helper()
	dir := g.Components().Directory
	if err := dir.Drop(ctx, p.Def().TreeID); err != nil {
		t.Fatal(err)
	}
	if err := dir.Release(ctx, p.Def().TreeID); err != nil {
		t.Fatal(err)
	}
}
