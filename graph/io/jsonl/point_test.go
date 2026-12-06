package jsonl

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestJSONL_PointCodec pins the JSON Lines form of a PropPoint, alone and as a
// list element (rmp #2048): kind "point", value "<srid>;<x>;<y>[;<z>]".
func TestJSONL_PointCodec(t *testing.T) {
	t.Parallel()
	p := lpg.Point{SRID: 9157, X: 1, Y: 2, Z: 3.25}
	for _, v := range []lpg.PropertyValue{
		lpg.PointValue(p),
		lpg.ListValue([]lpg.PropertyValue{lpg.PointValue(p), lpg.PointValue(lpg.Point{SRID: 4326, X: 1, Y: 2})}),
	} {
		kind, value, err := encodePropertyValue(v)
		if err != nil {
			t.Fatalf("encode %v: %v", v, err)
		}
		back, err := decodePropertyValue(kind, value)
		if err != nil {
			t.Fatalf("decode %s %q: %v", kind, value, err)
		}
		if back.Kind() != v.Kind() {
			t.Fatalf("kind %v, want %v", back.Kind(), v.Kind())
		}
		if v.Kind() == lpg.PropPoint {
			if kind != "point" || value != "9157;1;2;3.25" {
				t.Fatalf("encoded as %s %q, want point \"9157;1;2;3.25\"", kind, value)
			}
			if got, _ := back.Point(); got != p {
				t.Fatalf("round trip = %+v, want %+v", got, p)
			}
		} else {
			elems, _ := back.List()
			if got, _ := elems[0].Point(); len(elems) != 2 || got != p {
				t.Fatalf("list round trip = %v", elems)
			}
		}
	}
	if _, err := decodePropertyValue("point", "1234;1;2"); err == nil {
		t.Fatal("a point with an unsupported SRID was accepted")
	}
}
