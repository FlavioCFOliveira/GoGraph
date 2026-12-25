package paged

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestSplicePropsEqualsSingleSplices applies random edits to random blocks, at once and one
// property at a time: the block and what is reported of it are the same.
func TestSplicePropsEqualsSingleSplices(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := context.Background()
	random := func(removals bool) []record.Prop {
		var ps []record.Prop
		for k := uint32(1); k < 12; k++ {
			switch r.IntN(4) {
			case 0:
				ps = append(ps, record.Prop{Key: k, Value: value.Int64Value(int64(r.IntN(3)))})
			case 1:
				if removals {
					ps = append(ps, record.Prop{Key: k})
				}
			}
		}
		return ps
	}
	for range testfw.AtLeast(r, 1000) {
		before := random(false)
		old, err := record.EncodeProps(ctx, nil, before, nil)
		if err != nil {
			t.Fatal(err)
		}
		e := &propsEdit{set: random(true), replace: r.IntN(3) == 0}
		single := append([]record.Prop(nil), e.set...)
		had, removed := 0, 0
		for _, p := range before {
			i := slices.IndexFunc(e.set, func(q record.Prop) bool { return q.Key == p.Key })
			switch {
			case i < 0 && e.replace:
				single = append(single, record.Prop{Key: p.Key})
				removed++
			case i >= 0 && e.set[i].Value.Kind() == 0:
				removed++
			case i >= 0:
				had++
			}
		}
		want := old
		for _, p := range single {
			var keep []byte
			want, _, _, _, err = spliceBlock(ctx, nil, want, p.Key, p.Value, p.Value.Kind() != 0, nil, &keep)
			if err != nil {
				t.Fatal(err)
			}
		}
		var keep []byte
		got, changed, replaced, dropped, err := spliceProps(ctx, nil, old, e, nil, &keep)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) || changed == bytes.Equal(old, want) || dropped ||
			replaced != (had+removed > 0) || e.had != had || e.removed != removed {
			t.Fatalf("%x with %+v: %x, changed %t, replaced %t, dropped %t; want %x, had %d, removed %d", old, e, got, changed, replaced, dropped, want, had, removed)
		}
	}
}
