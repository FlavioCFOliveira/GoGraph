package graphml

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestPointPropertyCodec_2048 pins the GraphML form of a PropPoint: attr.type
// "point", value "<srid>;<x>;<y>[;<z>]", parsed back identical; a malformed value
// is an error, never a silent string.
func TestPointPropertyCodec_2048(t *testing.T) {
	t.Parallel()
	for _, want := range []lpg.Point{
		{SRID: 7203, X: 1.5, Y: -2},
		{SRID: 4979, X: 4, Y: 3, Z: 4321},
	} {
		v := lpg.PointValue(want)
		if typ := graphMLAttrType(v.Kind()); typ != "point" {
			t.Fatalf("attr.type = %q, want point", typ)
		}
		s, err := serialisePropertyValue(v)
		if err != nil {
			t.Fatalf("serialise %+v: %v", want, err)
		}
		back, err := deserialisePropertyValue("point", s)
		if err != nil {
			t.Fatalf("deserialise %q: %v", s, err)
		}
		if got, ok := back.Point(); !ok || got != want {
			t.Fatalf("round trip %q -> %+v, want %+v", s, got, want)
		}
	}
	if _, err := deserialisePropertyValue("point", "7203;1"); err == nil {
		t.Fatal("a malformed point was accepted")
	}
}
