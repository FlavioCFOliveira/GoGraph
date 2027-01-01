package index_test

import (
	"context"
	"errors"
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

// TestCountOfOneValue_4215: one bound given as both ends counts the values equal to it, those of
// a kind without an order too, and refuses the values that no seek finds.
func TestCountOfOneValue_4215(t *testing.T) {
	testfw.Begin(t)
	ctx := context.Background()
	g := openGraph(t)
	_, p := createIndex(ctx, t, g, "co", "B", "p", record.SchemaNodes, kindBTree)
	text := func(s ...string) value.PropertyValue {
		elems := make([]value.PropertyValue, len(s))
		for i := range s {
			elems[i] = value.StringValue(s[i])
		}
		return value.ListValue(elems)
	}
	day := value.TemporalValue(value.Temporal{Kind: value.TemporalDuration, Days: 1})
	at := func(offset int32) value.PropertyValue { // one instant in the zone of offset
		return value.TemporalValue(value.Temporal{Kind: value.TemporalDateTime, Seconds: 1_600_000_000, Offset: offset})
	}
	long := strings.Repeat("k", 5000)
	stored := []value.PropertyValue{
		iv(5), value.Float64Value(5), iv(6), value.Float64Value(math.NaN()), value.StringValue("5"), value.BoolValue(true),
		text("a"), text("a"), text("a", "b"), day, at(0), at(3600), value.StringValue(long), value.StringValue(long + "x"),
	}
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		for _, v := range stored {
			if _, err := tx.CreateNode(ctx, []string{"B"}, []paged.Property{{Key: "p", Value: v}}); err != nil {
				return err
			}
		}
		return nil
	})
	s, done := newestSnapshot(ctx, t, g)
	defer done()
	for _, tc := range []struct {
		v    value.PropertyValue
		want uint64
	}{
		{iv(5), 2}, {value.Float64Value(5), 2}, {iv(7), 0}, {value.Float64Value(math.NaN()), 0}, {value.StringValue("5"), 1},
		{value.BoolValue(true), 1}, {text("a"), 2}, {text("a", "b"), 1}, {text(), 0}, {day, 1}, {at(7200), 2},
		{value.StringValue(long), 1},
	} {
		b := &index.Bound{Value: tc.v}
		if n, whole, err := p.CountRangeBound(ctx, b, b, s, math.MaxUint64); err != nil || !whole || n != tc.want {
			t.Errorf("%v: %d, %v (%v), want %d", tc.v, n, whole, err, tc.want)
		}
	}
	b := &index.Bound{Value: value.ListValue([]value.PropertyValue{iv(1)})}
	if _, _, err := p.CountRangeBound(ctx, b, b, s, math.MaxUint64); !errors.Is(err, index.ErrUnsupportedSeek) {
		t.Errorf("a list with a number: %v, want ErrUnsupportedSeek", err)
	}
}
