package expr

import (
	"math"
	"testing"
)

// TestPointValue_Basics pins rendering, equality, hashing and ordering of
// PointValue (rmp #2048).
func TestPointValue_Basics(t *testing.T) {
	t.Parallel()
	p2 := PointValue{SRID: sridWGS84, X: 56.7, Y: 12.78}
	p3 := PointValue{SRID: sridCartesian3D, X: 2.3, Y: 4.5, Z: 2}
	if got := p2.String(); got != "point({srid:4326, x:56.7, y:12.78})" {
		t.Errorf("String = %q", got)
	}
	if got := p3.String(); got != "point({srid:9157, x:2.3, y:4.5, z:2.0})" {
		t.Errorf("String = %q", got)
	}
	if p2.Kind() != KindPoint || KindPoint.String() != "Point" {
		t.Errorf("Kind = %v (%s)", p2.Kind(), KindPoint)
	}

	zero := PointValue{SRID: sridCartesian}
	negZero := PointValue{SRID: sridCartesian, X: math.Copysign(0, -1)}
	if !IsTruthy(zero.Equal(negZero)) || zero.Hash() != negZero.Hash() {
		t.Error("points equal under == must hash equally (-0.0 vs +0.0)")
	}
	if IsTruthy(zero.Equal(PointValue{SRID: sridWGS84})) {
		t.Error("points of different SRIDs compare equal")
	}
	if !IsNull(zero.Equal(Null)) {
		t.Error("point = null is not null")
	}

	// ORDER BY: SRID, then x, y, z; POINT after PATH and before temporals.
	ordered := []Value{
		PathValue{},
		PointValue{SRID: sridWGS84, X: 9},
		PointValue{SRID: sridCartesian, X: 1, Y: 2},
		PointValue{SRID: sridCartesian, X: 1, Y: 3},
		PointValue{SRID: sridCartesian3D, X: 0, Y: 0, Z: -1},
		PointValue{SRID: sridCartesian3D, X: 0, Y: 0, Z: 1},
		NewDate(2020, 1, 1),
	}
	for i := 1; i < len(ordered); i++ {
		if Compare(ordered[i-1], ordered[i]) >= 0 || Compare(ordered[i], ordered[i-1]) <= 0 {
			t.Errorf("Compare(%v, %v) does not order them ascending", ordered[i-1], ordered[i])
		}
	}
}
