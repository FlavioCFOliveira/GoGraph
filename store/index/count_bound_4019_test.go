package index_test

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestCountRangeBound_4019: the count of the planner is never below the exact count, is equal
// to it once no old version is left, and reads pages of the index only, a few for each leaf.
func TestCountRangeBound_4019(t *testing.T) {
	env := testfw.Begin(t)
	ctx := context.Background()
	g := openGraph(t)
	_, p := createIndex(ctx, t, g, "cb", "B", "p", record.SchemaNodes, kindBTree)
	const nodes, span = 3000, 1000
	r := env.Rand()
	draw := func() value.PropertyValue {
		n := int64(r.IntN(span))
		switch r.IntN(4) {
		case 0:
			return value.Float64Value(float64(n) + 0.5)
		case 1:
			return value.StringValue(strings.Repeat("k", int(n/100))) // many equal ones
		}
		return iv(n)
	}
	ids := make([]uint64, nodes)
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) (err error) {
		for i := range ids {
			if ids[i], err = tx.CreateNode(ctx, []string{"B"}, []paged.Property{{Key: "p", Value: draw()}}); err != nil {
				return err
			}
		}
		return nil
	})
	old, closeOld := newestSnapshot(ctx, t, g) // keeps every old version
	for range 3 {
		update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
			for range nodes / 4 {
				if err := tx.SetNodeProperty(ctx, ids[r.IntN(nodes)], "p", draw()); err != nil {
					return err
				}
			}
			return nil
		})
	}
	bound := func() *index.Bound {
		if r.IntN(4) == 0 {
			return nil
		}
		return &index.Bound{Value: draw(), Exclusive: r.IntN(2) == 0}
	}
	more := 0
	check := func(purged bool) {
		now, closeNow := newestSnapshot(ctx, t, g)
		defer closeNow()
		for range 200 {
			lo, hi := bound(), bound()
			n, _, err := p.CountRange(ctx, lo, hi, now, math.MaxUint64)
			if err != nil {
				t.Fatal(err)
			}
			got, whole, err := p.CountRangeBound(ctx, lo, hi, now, math.MaxUint64)
			if err != nil || !whole || got < n || purged && got != n {
				t.Fatalf("range %v to %v: bound %d, %v, %v; exact %d, purged %v", lo, hi, got, whole, err, n, purged)
			}
			if got > n {
				more++
			}
		}
	}
	check(false)
	if n, _, err := p.CountRange(ctx, nil, nil, old, math.MaxUint64); err != nil || n != nodes {
		t.Fatalf("the old snapshot counts %d, %v", n, err)
	}
	closeOld()
	if more == 0 {
		t.Fatal("no old version was counted: the test shows nothing")
	}
	s, done := newestSnapshot(ctx, t, g)
	last := s.StartTS
	done()
	awaitPurged(t, g, last)
	check(true)

	// The entries of the index fill some 20 leaves; an exact count reads 3,000 nodes.
	s, done = newestSnapshot(ctx, t, g)
	defer done()
	hits := func() uint64 { st := g.Components().Pager.Stats(); return st.Hits + st.Faults }
	before := hits()
	if n, _, err := p.CountRangeBound(ctx, nil, nil, s, math.MaxUint64); err != nil || n != nodes {
		t.Fatalf("bound %d, %v", n, err)
	}
	if reads := hits() - before; reads > 100 {
		t.Errorf("the count of %d entries read %d pages", nodes, reads)
	}
}
