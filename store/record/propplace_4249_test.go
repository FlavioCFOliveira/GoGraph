package record

// propplace_4249_test.go — a search of a property block that goes on where the last one stopped finds
// what a search from the start finds (rmp #4249).
//
// Layer: short.

import (
	"reflect"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/readseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestFindPropFromPlace_4249 asks for random keys one after the other, in random order, over whole, cut and
// changed blocks, and compares each answer with [FindProp].
func TestFindPropFromPlace_4249(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	values := []value.PropertyValue{
		value.Int64Value(1 << 40), value.Float64Value(2.5), value.BoolValue(true), value.StringValue(""),
		value.StringValue(strings.Repeat("x", 200)), value.ListValue([]value.PropertyValue{value.Int64Value(1), value.StringValue("a")}),
	}
	const maxKeys = 16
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
		keys := make([]uint32, 0, maxKeys)
		for range 1 + r.IntN(maxKeys) {
			keys = append(keys, uint32(1+r.IntN(220)))
		}
		var at readseam.PropPlace
		got := PropEntry{Data: []byte("of another block"), Chain: ChainRef{Total: 1}, OutOfLine: true}
		for range 2 * len(keys) {
			key := keys[r.IntN(len(keys))]
			want, wantOK, wantErr := FindProp(block, key)
			gotOK, gotErr := findProp(block, &at, key, &got)
			if (gotErr != nil) != (wantErr != nil) || gotOK != wantOK || gotOK && !reflect.DeepEqual(got, want) {
				t.Fatalf("key %d of %v in %x:\n got  %+v %v (%v)\n want %+v %v (%v)", key, keys, block, got, gotOK, gotErr, want, wantOK, wantErr)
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

// TestFindPropGoesOn_4249: searches in the order of the keys never go back, and each one stops at the
// property asked for.
func TestFindPropGoesOn_4249(t *testing.T) {
	testfw.Begin(t)
	var props []Prop
	for key := uint32(1); key <= 10; key++ {
		props = append(props, Prop{Key: key, Value: value.StringValue("value")})
	}
	block, err := EncodeProps(t.Context(), nil, props, nil)
	if err != nil {
		t.Fatal(err)
	}
	entry := len(block) / len(props)
	var at readseam.PropPlace
	var e PropEntry
	for i := range props {
		// What lies before the place is not read again.
		if i > 0 {
			clear(block[:i*entry-entry])
		}
		if ok, err := findProp(block, &at, props[i].Key, &e); err != nil || !ok || e.Key != props[i].Key {
			t.Fatalf("key %d: %v (%v)", props[i].Key, ok, err)
		}
		if int(at.Off) != i*entry || at.Key != props[i].Key {
			t.Errorf("key %d: at offset %d, key %d", props[i].Key, at.Off, at.Key)
		}
	}
}
