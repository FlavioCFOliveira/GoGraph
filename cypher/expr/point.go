package expr

// point.go — the POINT spatial value (rmp #2048).
//
// openCypher 9 does not define a spatial type. GoGraph follows the Neo4j Cypher 5
// manual ("Values and types → Spatial values", "Functions → Spatial functions",
// "Equality, ordering, and comparison of value types"), consulted as insight:
//
//   - four coordinate reference systems, named by SRID: cartesian (7203),
//     cartesian-3d (9157), wgs-84 (4326) and wgs-84-3d (4979);
//   - two points are equal when they have the same SRID and the same
//     coordinates; points of different SRIDs are never equal;
//   - < <= > >= on points return null (handled by [evalOrdering]: points are not
//     an ordering-comparable kind);
//   - ORDER BY places POINT after PATH and before the temporal types, orders
//     points of different SRIDs by SRID, and points of one SRID by x, then y,
//     then z ([kindOrder], [compareSameKind]).

import (
	"math"
	"strconv"
	"strings"
)

// KindPoint identifies a spatial point.
const KindPoint Kind = KindDuration + 1

// The supported coordinate reference systems, by SRID.
const (
	sridWGS84       = 4326
	sridWGS843D     = 4979
	sridCartesian   = 7203
	sridCartesian3D = 9157
)

// PointValue is a spatial point in one of four coordinate reference systems,
// named by SRID: 7203 (cartesian), 9157 (cartesian-3d), 4326 (wgs-84, X longitude
// and Y latitude in degrees) and 4979 (wgs-84-3d, Z height in metres). The SRID
// fixes the dimension; Z is 0 for a 2D point.
//
// A PointValue is immutable and safe for concurrent use.
type PointValue struct {
	// SRID is the coordinate reference system's identifier.
	SRID int64
	// X is the x coordinate, or the longitude of a WGS-84 point.
	X float64
	// Y is the y coordinate, or the latitude of a WGS-84 point.
	Y float64
	// Z is the z coordinate, or the height of a WGS-84 3D point.
	Z float64
}

// Kind implements [Value].
func (v PointValue) Kind() Kind { return KindPoint }

// is3D reports whether v's SRID is one of the two 3D systems.
func (v PointValue) is3D() bool { return v.SRID == sridCartesian3D || v.SRID == sridWGS843D }

// isGeographic reports whether v's SRID is one of the two WGS-84 systems.
func (v PointValue) isGeographic() bool { return v.SRID == sridWGS84 || v.SRID == sridWGS843D }

// CRS returns the name of v's coordinate reference system, as the Neo4j Cypher
// manual spells it: "cartesian", "cartesian-3d", "wgs-84" or "wgs-84-3d". An
// unsupported SRID yields "".
func (v PointValue) CRS() string {
	switch v.SRID {
	case sridCartesian:
		return "cartesian"
	case sridCartesian3D:
		return "cartesian-3d"
	case sridWGS84:
		return "wgs-84"
	case sridWGS843D:
		return "wgs-84-3d"
	default:
		return ""
	}
}

// Hash implements [Value]. Equal points hash equally: -0.0 and +0.0 coordinates,
// which compare equal, are hashed as +0.0.
func (v PointValue) Hash() uint64 {
	h := uint64(v.SRID) * 1_000_003 // hash mixing: wrap-around intended
	for _, c := range [3]float64{v.X, v.Y, v.Z} {
		h = h*31 + math.Float64bits(c+0) // c+0 folds -0.0 onto +0.0
	}
	return h ^ (h >> 32)
}

// String renders v as the Neo4j Cypher manual does, for example
// "point({srid:4326, x:56.7, y:12.78})" or "point({srid:9157, x:2.3, y:4.5, z:2.0})".
func (v PointValue) String() string {
	var b strings.Builder
	b.WriteString("point({srid:")
	b.WriteString(strconv.FormatInt(v.SRID, 10))
	b.WriteString(", x:")
	b.WriteString(pointCoordText(v.X))
	b.WriteString(", y:")
	b.WriteString(pointCoordText(v.Y))
	if v.is3D() {
		b.WriteString(", z:")
		b.WriteString(pointCoordText(v.Z))
	}
	b.WriteString("})")
	return b.String()
}

// pointCoordText renders a coordinate as a Cypher float literal: the shortest
// round-tripping form, with ".0" appended when that form is integral.
func pointCoordText(f float64) string {
	s := strconv.FormatFloat(f, 'g', -1, 64)
	if strings.ContainsAny(s, ".eEnN") { // a fraction, an exponent, NaN or Inf
		return s
	}
	return s + ".0"
}

// Equal implements [Value] with 3VL semantics: two points are equal when they
// have the same SRID and the same coordinates; a point never equals a value of
// another kind.
func (v PointValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	o, ok := other.(PointValue)
	return BoolValue(ok && v.SRID == o.SRID && v.X == o.X && v.Y == o.Y && v.Z == o.Z)
}

// comparePoint orders two points for ORDER BY: by SRID, then x, y and z, each
// coordinate under [cmpFloat64] (NaN last).
func comparePoint(a, b PointValue) int {
	if c := cmpInt64(a.SRID, b.SRID); c != 0 {
		return c
	}
	if c := cmpFloat64(a.X, b.X); c != 0 {
		return c
	}
	if c := cmpFloat64(a.Y, b.Y); c != 0 {
		return c
	}
	return cmpFloat64(a.Z, b.Z)
}

// pointAccessor returns the component of v that key names, as the Neo4j Cypher
// manual defines them: x, y, z, longitude, latitude, height, crs and srid.
// longitude/latitude are defined for WGS-84 points only, and z/height for 3D
// points only; an undefined component reports false.
func pointAccessor(v PointValue, key string) (Value, bool) {
	switch key {
	case "x":
		return FloatValue(v.X), true
	case "y":
		return FloatValue(v.Y), true
	case "z":
		if v.is3D() {
			return FloatValue(v.Z), true
		}
	case "longitude":
		if v.isGeographic() {
			return FloatValue(v.X), true
		}
	case "latitude":
		if v.isGeographic() {
			return FloatValue(v.Y), true
		}
	case "height":
		if v.isGeographic() && v.is3D() {
			return FloatValue(v.Z), true
		}
	case "crs":
		return StringValue(v.CRS()), true
	case "srid":
		return IntegerValue(v.SRID), true
	}
	return nil, false
}
