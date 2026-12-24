package paged

import (
	"bytes"
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestSplicePropsEqualsSingleSplices sets random lists of properties in random blocks, at
// once and one at a time: the block and what is reported of it are the same.
func TestSplicePropsEqualsSingleSplices(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := context.Background()
	random := func() []record.Prop {
		var ps []record.Prop
		for k := uint32(1); k < 12; k++ {
			if r.IntN(3) == 0 {
				ps = append(ps, record.Prop{Key: k, Value: value.Int64Value(int64(r.IntN(3)))})
			}
		}
		return ps
	}
	for range testfw.AtLeast(r, 500) {
		old, err := record.EncodeProps(ctx, nil, random(), nil)
		if err != nil {
			t.Fatal(err)
		}
		set := random()
		if len(set) == 0 {
			continue
		}
		want, wantReplaced := old, false
		for _, p := range set {
			var keep []byte
			nb, _, replaced, _, err := spliceBlock(ctx, nil, want, p.Key, p.Value, true, nil, &keep)
			if err != nil {
				t.Fatal(err)
			}
			want, wantReplaced = nb, wantReplaced || replaced
		}
		var keep []byte
		got, changed, replaced, dropped, err := spliceProps(ctx, nil, old, set, nil, &keep)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) || changed == bytes.Equal(old, want) || replaced != wantReplaced || dropped {
			t.Fatalf("%x with %v: %x, changed %t, replaced %t, dropped %t; want %x, replaced %t", old, set, got, changed, replaced, dropped, want, wantReplaced)
		}
	}
}
