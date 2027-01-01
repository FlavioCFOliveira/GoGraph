package index_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestPurgeHistoryBelongsToItsCatalogue: purge keeps which entries the newer versions of
// an entity hold (rmp #4018), for the indexes registered then. An index registered later
// has entries that such a history does not know; purge must read the versions again, or
// it removes the entry of a version that a snapshot sees.
func TestPurgeHistoryBelongsToItsCatalogue(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openGraph(t)
	c := g.Components()
	createIndex(ctx, t, g, "p", "L", "p", record.SchemaNodes, 2)
	_, w := createIndex(ctx, t, g, "w", "L", "w", record.SchemaNodes, 2)
	var id uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) (err error) {
		id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: iv(0)}, {Key: "w", Value: iv(0)}})
		return err
	})
	// write makes n versions; w alternates between 0 and 1.
	made := 0
	write := func(n int) {
		for range n {
			made++
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
				if err := tx.SetNodeProperty(ctx, id, "p", iv(int64(made))); err != nil {
					return err
				}
				return tx.SetNodeProperty(ctx, id, "w", iv(int64(made%2)))
			})
		}
	}
	first := view(ctx, t, g)
	write(20)
	ts := c.Clock.ReadTS()
	second := view(ctx, t, g)
	write(20)
	third := view(ctx, t, g) // sees w = 0
	write(1)
	c.Indexes.Unregister(w.Def().TreeID)
	first.Close()
	awaitPurged(t, g, ts) // purge walks the versions, up to the newest, without index w

	p, err := c.Indexes.Register(ctx, w.Def())
	if err != nil {
		t.Fatal(err)
	}
	ts = third.PagedSnapshot().StartTS
	second.Close()
	awaitPurged(t, g, ts)
	if got := mustSeek(ctx, t, p, iv(0), third.PagedSnapshot()); len(got) != 1 || got[0] != id {
		t.Errorf("the index finds %v for the value node %d has at an open snapshot", got, id)
	}
	third.Close()
}
