package storecheck

// The corruption fixture: one small store on the simulated disk holding
// every structure the corruption corpus edits — keyed nodes spread over
// several KEY_BY_ID leaves, a property index, a UNIQUE constraint, a dense
// node, out-of-line values, undo history, an inline and a chained statistics
// bundle — closed cleanly.

import (
	"fmt"
	"iter"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/stats"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Fixture sizes: enough keyed nodes for several KEY_BY_ID leaves, a hub
// above the dense threshold of 255 (§8.6).
const (
	fixtureKeyed = 900
	fixtureUniq  = 12
	fixtureHub   = 300
	fixtureBatch = 300
)

// fixture is the corruption fixture's store and the ids it created.
type fixture struct {
	b     *backend
	hub   uint64
	keyed []uint64
	uniq  []uint64
	short uint64 // the node whose key is as long as a derived one
}

// fixtureKey returns the user key of keyed node i: long enough that a few
// hundred fill a KEY_BY_ID leaf.
func fixtureKey(i int) string { return fmt.Sprintf("key-%05d-%s", i, strings.Repeat("x", 48)) }

// buildFixture builds the corruption fixture on b and closes it.
func buildFixture(t *testing.T, env *testfw.Env, b *backend) *fixture {
	t.Helper()
	ctx := t.Context()
	f := &fixture{b: b}
	o := openStore(t, env, f.b)
	g := o.Paged()
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "idx_a_i", Token: "A", PropKey: "i", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatalf("CreateIndex: %v", err)
	}
	if _, err := g.CreateConstraint(ctx, paged.ConstraintSpec{Name: "uq_u", Token: "U", PropKey: "u", Entity: record.SchemaNodes, Kind: index.ConstraintUnique}); err != nil {
		t.Fatalf("CreateConstraint: %v", err)
	}
	update := func(fn func(tx *paged.Tx[string, int64]) error) {
		t.Helper()
		if err := g.Update(ctx, fn); err != nil {
			t.Fatalf("update: %v", err)
		}
	}
	for lo := 0; lo < fixtureKeyed; lo += fixtureBatch {
		update(func(tx *paged.Tx[string, int64]) error {
			for i := lo; i < min(lo+fixtureBatch, fixtureKeyed); i++ {
				id, _, err := tx.CreateKeyedNode(ctx, fixtureKey(i), []string{"A"}, []paged.Property{{Key: "i", Value: value.Int64Value(int64(i))}})
				if err != nil {
					return err
				}
				f.keyed = append(f.keyed, id)
			}
			return nil
		})
	}
	update(func(tx *paged.Tx[string, int64]) error {
		for i := range fixtureUniq {
			id, err := tx.CreateNode(ctx, []string{"U"}, []paged.Property{{Key: "u", Value: value.Int64Value(int64(1000 + i))}})
			if err != nil {
				return err
			}
			f.uniq = append(f.uniq, id)
		}
		var err error
		if f.short, _, err = tx.CreateKeyedNode(ctx, strings.Repeat("s", synthkey.DerivedLen), nil, nil); err != nil {
			return err
		}
		hub, err := tx.CreateNode(ctx, []string{"H"}, nil)
		if err != nil {
			return err
		}
		f.hub = hub
		for i := range fixtureHub {
			if _, err := tx.CreateRel(ctx, hub, f.keyed[i], "R", int64(i), nil); err != nil {
				return err
			}
		}
		for i := range 100 {
			if _, err := tx.CreateRel(ctx, f.keyed[i], f.keyed[i+1], "S", 7, []paged.Property{{Key: "w", Value: value.Int64Value(int64(i))}}); err != nil {
				return err
			}
		}
		_, err = tx.CreateRel(ctx, f.keyed[5], f.keyed[5], "S", 1, nil) // a self-loop
		return err
	})
	// History: property rewrites, a label removal, an out-of-line value and
	// deletes leave versions in undo and candidates for purge. Purge stops first: the
	// close would let it finish (rmp #3998).
	g.Components().Purger.Close()
	update(func(tx *paged.Tx[string, int64]) error {
		for i := range 20 {
			if err := tx.SetNodeProperty(ctx, f.keyed[i], "i", value.Int64Value(int64(-i-1))); err != nil {
				return err
			}
		}
		if _, err := tx.RemoveLabel(ctx, f.keyed[40], "A"); err != nil {
			return err
		}
		if err := tx.SetNodeProperty(ctx, f.keyed[41], "big", value.StringValue(strings.Repeat("b", 3000))); err != nil {
			return err
		}
		return tx.SetNodeProperty(ctx, f.keyed[42], "huge", value.StringValue(strings.Repeat("h", 40000)))
	})
	if err := g.Components().Stats.Replace(ctx, fixtureBundles(t)); err != nil {
		t.Fatalf("stats Replace: %v", err)
	}
	// A checkpoint folds the count deltas after its redo position, so the
	// folded COUNTS pages live only in the WAL tail. The final checkpoint of
	// the close then flushes them to the data files, where the corpus edits
	// them.
	if err := g.Components().Checkpoint.RunOnce(ctx); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	closeStore(t, o)
	return f
}

// fixtureBundles returns an inline and a chained statistics bundle (§12.8).
func fixtureBundles(t *testing.T) iter.Seq2[record.StatsBundle, error] {
	t.Helper()
	bundle := func(n, size int) []byte {
		hll := stats.NewHLL()
		all := make([]stats.MCVEntry[lpg.PropertyValue], 0, n)
		for i := range n {
			h := uint64(i)*0x9E3779B97F4A7C15 + 1
			hll.Insert(h)
			all = append(all, stats.MCVEntry[lpg.PropertyValue]{Value: value.StringValue(fmt.Sprintf("%0*d", size, i)), Hash: h, Count: int64(100 - i)})
		}
		s := stats.NewStats(stats.Input[lpg.PropertyValue]{NDV: hll, MCV: stats.BuildTopK(all, n), Generation: 1, LabelCount: 1000, Buckets: 8})
		b, err := stats.AppendBundle(nil, s, statsConv{})
		if err != nil {
			t.Fatalf("AppendBundle: %v", err)
		}
		return b
	}
	small, large := bundle(3, 8), bundle(40, 200)
	return func(yield func(record.StatsBundle, error) bool) {
		if !yield(record.StatsBundle{Data: small, Label: 1, Prop: 1}, nil) {
			return
		}
		yield(record.StatsBundle{Data: large, Label: 1, Prop: 2}, nil)
	}
}
