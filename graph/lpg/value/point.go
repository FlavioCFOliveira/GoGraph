package value

// point.go — the PropPoint property kind (rmp #2048).
//
// A point is a location in one of four coordinate reference systems, each named
// by its SRID: Cartesian 2D (7203), Cartesian 3D (9157), WGS-84 2D (4326) and
// WGS-84 3D (4979), the set the Neo4j Cypher manual defines for its POINT type.
// The SRID fixes the dimension, so a 2D point carries Z = 0.
//
// Two encodings live here, mirroring [Temporal]:
//
//   - binary ([Point.AppendBinary], [Point.UnmarshalBinary]), which every durable
//     codec (WAL, snapshot) embeds as the value bytes;
//   - text ([Point.MarshalText], [Point.UnmarshalText]), the typed form the JSONL
//     and GraphML exports write.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// The supported coordinate reference systems, by SRID.
const (
	sridWGS84       = 4326
	sridWGS843D     = 4979
	sridCartesian   = 7203
	sridCartesian3D = 9157
)

// errInvalidPoint reports a point encoding that is malformed or names an
// unsupported SRID.
var errInvalidPoint = errors.New("lpg: invalid point")

// Point is a spatial point stored as a property value. SRID names its
// coordinate reference system: 7203 (Cartesian 2D), 9157 (Cartesian 3D), 4326
// (WGS-84 2D, X longitude and Y latitude in degrees) or 4979 (WGS-84 3D, Z height
// in metres). Z is meaningful only for the two 3D systems and is 0 otherwise.
//
// A Point is a plain value: it is comparable with ==, and == is the equality the
// property layer uses.
type Point struct {
	// SRID is the coordinate reference system's identifier.
	SRID int64
	// X is the x coordinate, or the longitude of a WGS-84 point.
	X float64
	// Y is the y coordinate, or the latitude of a WGS-84 point.
	Y float64
	// Z is the z coordinate, or the height of a WGS-84 3D point.
	Z float64
}

// PointValue builds a PropPoint holding p. p should name a supported SRID; the
// durable codecs refuse a point that does not.
func PointValue(p Point) PropertyValue { return PropertyValue{kind: PropPoint, v: p} }

// Point returns the point and true when v carries a PropPoint.
func (p PropertyValue) Point() (Point, bool) {
	if p.kind != PropPoint {
		return Point{}, false
	}
	pt, _ := p.v.(Point)
	return pt, true
}

// pointDims returns the dimension SRID fixes, or 0 for an unsupported SRID.
func pointDims(srid int64) int {
	switch srid {
	case sridCartesian, sridWGS84:
		return 2
	case sridCartesian3D, sridWGS843D:
		return 3
	default:
		return 0
	}
}

// valid reports whether p names a supported SRID and, when 2D, carries Z = 0.
func (p Point) valid() bool {
	switch pointDims(p.SRID) {
	case 2:
		return p.Z == 0
	case 3:
		return true
	default:
		return false
	}
}

// AppendBinary appends the binary encoding of p to b and implements
// [encoding.BinaryAppender]. The layout, little-endian, is the SRID as an int64
// followed by X and Y, and Z for a 3D SRID, each as IEEE-754 bits: 24 bytes for
// a 2D point, 32 for a 3D one. It returns an error for an unsupported SRID or a
// 2D point with a non-zero Z.
func (p Point) AppendBinary(b []byte) ([]byte, error) {
	if !p.valid() {
		return b, fmt.Errorf("%w: %+v", errInvalidPoint, p)
	}
	b = binary.LittleEndian.AppendUint64(b, uint64(p.SRID)) // same-width reinterpretation, reversed in UnmarshalBinary
	b = binary.LittleEndian.AppendUint64(b, math.Float64bits(p.X))
	b = binary.LittleEndian.AppendUint64(b, math.Float64bits(p.Y))
	if pointDims(p.SRID) == 3 {
		b = binary.LittleEndian.AppendUint64(b, math.Float64bits(p.Z))
	}
	return b, nil
}

// UnmarshalBinary decodes data, which must be exactly one encoding produced by
// [Point.AppendBinary], into p and implements [encoding.BinaryUnmarshaler]. It
// returns an error for a length that does not match the SRID's dimension or an
// unsupported SRID.
func (p *Point) UnmarshalBinary(data []byte) error {
	if len(data) < 8 {
		return fmt.Errorf("%w: %d bytes", errInvalidPoint, len(data))
	}
	srid := int64(binary.LittleEndian.Uint64(data)) // reverses AppendBinary's reinterpretation
	dims := pointDims(srid)
	if dims == 0 {
		return fmt.Errorf("%w: unsupported SRID %d", errInvalidPoint, srid)
	}
	if len(data) != 8+8*dims {
		return fmt.Errorf("%w: %d bytes, SRID %d needs %d", errInvalidPoint, len(data), srid, 8+8*dims)
	}
	f := func(off int) float64 { return math.Float64frombits(binary.LittleEndian.Uint64(data[off:])) }
	v := Point{SRID: srid, X: f(8), Y: f(16)}
	if dims == 3 {
		v.Z = f(24)
	}
	*p = v
	return nil
}

// MarshalText renders p as "<srid>;<x>;<y>" or "<srid>;<x>;<y>;<z>", each
// coordinate in Go's shortest round-tripping float form, and implements
// [encoding.TextMarshaler]. It returns an error for an invalid point.
func (p Point) MarshalText() ([]byte, error) {
	if !p.valid() {
		return nil, fmt.Errorf("%w: %+v", errInvalidPoint, p)
	}
	b := strconv.AppendInt(nil, p.SRID, 10)
	for _, c := range p.coords() {
		b = append(b, ';')
		b = strconv.AppendFloat(b, c, 'g', -1, 64)
	}
	return b, nil
}

// UnmarshalText parses the form [Point.MarshalText] writes into p and
// implements [encoding.TextUnmarshaler].
func (p *Point) UnmarshalText(text []byte) error {
	parts := strings.Split(string(text), ";")
	srid, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return fmt.Errorf("%w: %q: %w", errInvalidPoint, text, err)
	}
	dims := pointDims(srid)
	if dims == 0 || len(parts) != 1+dims {
		return fmt.Errorf("%w: %q", errInvalidPoint, text)
	}
	var c [3]float64
	for i := range dims {
		if c[i], err = strconv.ParseFloat(parts[1+i], 64); err != nil {
			return fmt.Errorf("%w: %q: %w", errInvalidPoint, text, err)
		}
	}
	*p = Point{SRID: srid, X: c[0], Y: c[1], Z: c[2]}
	return nil
}

// coords returns p's coordinates: X and Y, and Z for a 3D SRID.
func (p Point) coords() []float64 {
	if pointDims(p.SRID) == 3 {
		return []float64{p.X, p.Y, p.Z}
	}
	return []float64{p.X, p.Y}
}
