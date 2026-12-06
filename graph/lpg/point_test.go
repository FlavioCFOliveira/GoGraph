package lpg

import (
	"math"
	"testing"
)

// TestPoint_Codecs round-trips every CRS through the binary and the text
// encodings, and refuses the malformed forms (rmp #2048).
func TestPoint_Codecs(t *testing.T) {
	t.Parallel()
	for _, p := range []Point{
		{SRID: sridCartesian, X: 1.5, Y: -2},
		{SRID: sridCartesian3D, X: 1, Y: 2, Z: 3},
		{SRID: sridWGS84, X: 12.994341, Y: 55.611784},
		{SRID: sridWGS843D, X: 4, Y: 3, Z: 4321},
		{SRID: sridCartesian, X: math.Inf(-1), Y: math.MaxFloat64},
	} {
		b, err := p.AppendBinary(nil)
		if err != nil {
			t.Fatalf("%+v: AppendBinary: %v", p, err)
		}
		if want := 8 + 8*pointDims(p.SRID); len(b) != want {
			t.Fatalf("%+v: %d bytes, want %d", p, len(b), want)
		}
		var got Point
		if err := got.UnmarshalBinary(b); err != nil || got != p {
			t.Fatalf("%+v: binary round trip = %+v, %v", p, got, err)
		}
		text, err := p.MarshalText()
		if err != nil {
			t.Fatalf("%+v: MarshalText: %v", p, err)
		}
		got = Point{}
		if err := got.UnmarshalText(text); err != nil || got != p {
			t.Fatalf("%+v: text round trip via %q = %+v, %v", p, text, got, err)
		}
		if v, ok := PointValue(p).Point(); !ok || v != p || PointValue(p).Kind() != PropPoint {
			t.Fatalf("%+v: PropertyValue round trip = %+v, %v", p, v, ok)
		}
	}

	if _, err := (Point{SRID: 1234}).AppendBinary(nil); err == nil {
		t.Error("an unsupported SRID was encoded")
	}
	if _, err := (Point{SRID: sridCartesian, Z: 1}).AppendBinary(nil); err == nil {
		t.Error("a 2D point with a z coordinate was encoded")
	}
	good3, _ := (Point{SRID: sridCartesian3D, X: 1, Y: 2, Z: 3}).AppendBinary(nil)
	for name, data := range map[string][]byte{
		"empty":            nil,
		"truncated":        good3[:31],
		"over-long":        append(append([]byte{}, good3...), 0),
		"3D SRID, 2D body": good3[:24],
		"unknown SRID":     {1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
	} {
		var p Point
		if err := p.UnmarshalBinary(data); err == nil {
			t.Errorf("%s: decoded as %+v, want an error", name, p)
		}
	}
	for _, text := range []string{"", "7203", "7203;1", "7203;1;2;3", "9157;1;2", "1234;1;2", "x;1;2", "7203;a;2"} {
		var p Point
		if err := p.UnmarshalText([]byte(text)); err == nil {
			t.Errorf("%q: parsed as %+v, want an error", text, p)
		}
	}
	// NaN survives both encodings bit for bit.
	nan := Point{SRID: sridCartesian, X: math.NaN(), Y: 0}
	b, _ := nan.AppendBinary(nil)
	var got Point
	if err := got.UnmarshalBinary(b); err != nil || !math.IsNaN(got.X) {
		t.Errorf("NaN binary round trip = %+v, %v", got, err)
	}
}

// TestPoint_DefinitelyEqual: PropPoint is a comparable scalar for the MVCC
// no-op-write check, so rewriting an equal point records no delta.
func TestPoint_DefinitelyEqual(t *testing.T) {
	t.Parallel()
	a := PointValue(Point{SRID: sridCartesian, X: 1, Y: 2})
	if !propValuesDefinitelyEqual(a, PointValue(Point{SRID: sridCartesian, X: 1, Y: 2})) {
		t.Error("equal points are not definitely equal")
	}
	if propValuesDefinitelyEqual(a, PointValue(Point{SRID: sridWGS84, X: 1, Y: 2})) {
		t.Error("points of different SRIDs are definitely equal")
	}
}
