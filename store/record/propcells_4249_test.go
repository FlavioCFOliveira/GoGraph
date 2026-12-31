package record

// propcells_4249_test.go — the pass over a property block that goes on where it stopped finds what
// a search from the start finds (rmp #4249).
//
// Layer: short.

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestWalkPropsAgrees_4249 asks one pass for random keys in random order, over whole, cut and
// changed blocks, and compares each answer with [FindProp].
func TestWalkPropsAgrees_4249(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	values := []value.PropertyValue{
		value.Int64Value(1 << 40), value.Float64Value(2.5), value.BoolValue(true), value.StringValue(""),
		value.StringValue(strings.Repeat("x", 200)), value.ListValue([]value.PropertyValue{value.Int64Value(1), value.StringValue("a")}),
	}
	found, absent, damaged := 0, 0, 0
	for range testfw.AtLeast(r, 600) {
		var props []Prop
		for key := uint32(1); key < 200; key += uint32(1 + r.IntN(20)) {
			props = append(props, Prop{Key: key, Value: values[r.IntN(len(values))]})
		}
		block, err := EncodeProps(t.Context(), nil, props[:r.IntN(len(props)+1)], nil)
		if err != nil {
			t.Fatal(err)
		}
		switch damage := r.IntN(16); {
		case len(block) == 0:
		case damage < 4:
			block = block[:r.IntN(len(block))]
		case damage < 7:
			block[r.IntN(len(block))] ^= byte(1 + r.IntN(255))
		}
		keys := make([]uint32, 0, readseam.MaxPropCells)
		for range 1 + r.IntN(readseam.MaxPropCells) {
			keys = append(keys, uint32(1+r.IntN(220)))
		}
		slices.Sort(keys)
		keys = slices.Compact(keys)
		var c readseam.PropCells
		for i := range c.At {
			c.At[i] = 12345 // of another block
		}
		c.Begin(keys)
		for range 2 * len(keys) {
			rank := r.IntN(len(keys))
			want, wantOK, wantErr := FindProp(block, keys[rank])
			var got PropEntry
			gotOK := false
			var gotErr error
			if rank >= int(c.Done) {
				gotErr = walkProps(block, &c, rank)
			}
			if gotErr == nil && c.At[rank] != 0 {
				got, gotOK, gotErr = FindProp(block[c.At[rank]-1:], keys[rank])
			}
			if (gotErr != nil) != (wantErr != nil) || gotOK != wantOK || !reflect.DeepEqual(got, want) {
				t.Fatalf("key %d of %v in %x:\n got  %+v %v (%v)\n want %+v %v (%v)", keys[rank], keys, block, got, gotOK, gotErr, want, wantOK, wantErr)
			}
			switch {
			case wantErr != nil:
				damaged++
			case wantOK:
				found++
			default:
				absent++
			}
		}
	}
	if found == 0 || absent == 0 || damaged == 0 {
		t.Errorf("%d found, %d absent, %d damaged: the test shows little", found, absent, damaged)
	}
}

// TestWalkPropsReadsOnce_4249: the pass never goes back, and stops at the property asked for.
func TestWalkPropsReadsOnce_4249(t *testing.T) {
	testfw.Begin(t)
	var props []Prop
	var keys []uint32
	for key := uint32(1); key <= 10; key++ {
		props = append(props, Prop{Key: key, Value: value.StringValue("value")})
		keys = append(keys, key)
	}
	block, err := EncodeProps(t.Context(), nil, props, nil)
	if err != nil {
		t.Fatal(err)
	}
	entry := len(block) / len(props)
	var c readseam.PropCells
	c.Begin(keys)
	for i := range keys {
		if err := walkProps(block, &c, i); err != nil {
			t.Fatal(err)
		}
		if int(c.Off) != i*entry || int(c.At[i]) != i*entry+1 || int(c.Done) != i+1 {
			t.Errorf("key %d: at offset %d, cell %d, %d done", keys[i], c.Off, c.At[i], c.Done)
		}
	}
}
