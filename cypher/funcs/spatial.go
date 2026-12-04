package funcs

// spatial.go — point() and the spatial functions (rmp #2048).
//
// openCypher 9 defines no spatial type or function. The semantics follow the
// Neo4j Cypher 5 manual, "Functions → Spatial functions", consulted as insight:
//
//   - point(map) builds a 2D or 3D point from x/y[/z] or longitude/latitude
//     [/height], with an optional crs or srid; latitude/longitude default to
//     WGS-84, x/y to Cartesian; a null argument or coordinate yields null.
//   - point.distance(a, b) is Pythagoras for Cartesian points and, for WGS-84,
//     the haversine formula over a spherical Earth, in metres; WGS-84 3D adds the
//     height difference by Pythagoras after a haversine at the average height.
//     Points in different CRSs yield null.
//   - point.withinBBox(p, lowerLeft, upperRight) tests the inclusive box; for
//     WGS-84 a lowerLeft longitude east of the upperRight one is a box crossing
//     the 180th meridian, and a lowerLeft latitude north of the upperRight one is
//     an empty box. Points in different CRSs yield null.
//   - distance(a, b) is the pre-Cypher-5 name of point.distance, kept as an alias.
//
// The Earth radius is 6 378 140 m. The manual does not print it; it is the value
// that reproduces the manual's own examples: Example 9 (WGS-84 3D,
// 1269.9148706779097 m, reproduced bit-identically by the C library's sin/cos
// and to 1e-14 relative by Go's) and Example 10 (Copenhagen–Malmö, round() =
// 27842.0). 6 371 008.8 m (the IUGG mean radius) gives 1268.495… and 27811.

import (
	"fmt"
	"math"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// earthRadiusMetres is the spherical Earth radius of the WGS-84 distance; see
// the file comment for how it was established.
const earthRadiusMetres = 6378140.0

// The supported coordinate reference systems, by SRID.
const (
	sridWGS84       = 4326
	sridWGS843D     = 4979
	sridCartesian   = 7203
	sridCartesian3D = 9157
)

// registerSpatial wires point() and the spatial functions into r.
func registerSpatial(r *Registry) {
	r.Register("point", fnPoint)
	r.Register("point.distance", fnPointDistance)
	r.Register("point.withinbbox", fnPointWithinBBox)
	r.Register("distance", fnPointDistance)
}

// pointArgError is the ArgumentError point() raises for a malformed map.
func pointArgError(format string, a ...any) error {
	return &expr.EvalError{Msg: "ArgumentError: InvalidArgumentValue: point(): " + fmt.Sprintf(format, a...)}
}

// crsSRID maps a crs name, case-insensitively, to its SRID.
func crsSRID(name string) (int64, bool) {
	switch strings.ToLower(name) {
	case "cartesian":
		return sridCartesian, true
	case "cartesian-3d":
		return sridCartesian3D, true
	case "wgs-84", "wgs-84-2d":
		return sridWGS84, true
	case "wgs-84-3d":
		return sridWGS843D, true
	}
	return 0, false
}

// sridDims returns the dimension a supported SRID fixes, or 0.
func sridDims(srid int64) int {
	switch srid {
	case sridCartesian, sridWGS84:
		return 2
	case sridCartesian3D, sridWGS843D:
		return 3
	}
	return 0
}

// pointCoord reads the numeric coordinate stored under the first present key of
// keys. present is false when no key is present; isNull is true when the value
// is null.
func pointCoord(m expr.MapValue, keys ...string) (f float64, present, isNull bool, err error) {
	for _, k := range keys {
		v, ok := m[k]
		if !ok {
			continue
		}
		switch x := v.(type) {
		case expr.IntegerValue:
			return float64(x), true, false, nil
		case expr.FloatValue:
			return float64(x), true, false, nil
		}
		if expr.IsNull(v) {
			return 0, true, true, nil
		}
		return 0, true, false, pointArgError("coordinate %q must be a number, got %s", k, v.Kind())
	}
	return 0, false, false, nil
}

// fnPoint implements point(map).
func fnPoint(args []expr.Value) (expr.Value, error) {
	if err := requireArity("point", args, 1); err != nil {
		return nil, err
	}
	if expr.IsNull(args[0]) {
		return expr.Null, nil
	}
	m, ok := args[0].(expr.MapValue)
	if !ok {
		return nil, &TypeError{Function: "point", ArgIndex: 0, Got: args[0].Kind(), Want: "Map"}
	}
	_, hasLon := m["longitude"]
	_, hasLat := m["latitude"]
	geographic := hasLon || hasLat

	var c [3]float64
	var present [3]bool
	keys := [3][]string{{"x", "longitude"}, {"y", "latitude"}, {"z", "height"}}
	for i := range keys {
		f, p, isNull, err := pointCoord(m, keys[i]...)
		if err != nil {
			return nil, err
		}
		if isNull {
			return expr.Null, nil
		}
		c[i], present[i] = f, p
	}
	if !present[0] || !present[1] {
		return nil, pointArgError("a point needs x and y, or longitude and latitude")
	}
	dims := 2
	if present[2] {
		dims = 3
	}

	srid, err := pointSRID(m, geographic, dims)
	if err != nil || srid == 0 {
		return expr.Null, err
	}
	if sridDims(srid) != dims {
		return nil, pointArgError("SRID %d needs %d coordinates, got %d", srid, sridDims(srid), dims)
	}
	if geographic && srid != sridWGS84 && srid != sridWGS843D {
		return nil, pointArgError("longitude/latitude need a WGS-84 CRS, got SRID %d", srid)
	}
	return expr.PointValue{SRID: srid, X: c[0], Y: c[1], Z: c[2]}, nil
}

// pointSRID resolves the SRID of a point() map from its crs and srid keys, or
// from the coordinate keys when neither is given. It returns 0 and no error when
// crs or srid is null, which makes the whole point null.
func pointSRID(m expr.MapValue, geographic bool, dims int) (int64, error) {
	var srid int64
	if v, ok := m["crs"]; ok {
		if expr.IsNull(v) {
			return 0, nil
		}
		s, isStr := v.(expr.StringValue)
		if !isStr {
			return 0, pointArgError("crs must be a string, got %s", v.Kind())
		}
		id, known := crsSRID(string(s))
		if !known {
			return 0, pointArgError("unknown crs %q", string(s))
		}
		srid = id
	}
	if v, ok := m["srid"]; ok {
		if expr.IsNull(v) {
			return 0, nil
		}
		n, isInt := v.(expr.IntegerValue)
		if !isInt {
			return 0, pointArgError("srid must be an integer, got %s", v.Kind())
		}
		if sridDims(int64(n)) == 0 {
			return 0, pointArgError("unsupported srid %d", int64(n))
		}
		if srid != 0 && srid != int64(n) {
			return 0, pointArgError("crs and srid name different systems (%d and %d)", srid, int64(n))
		}
		srid = int64(n)
	}
	if srid != 0 {
		return srid, nil
	}
	switch {
	case geographic && dims == 3:
		return sridWGS843D, nil
	case geographic:
		return sridWGS84, nil
	case dims == 3:
		return sridCartesian3D, nil
	default:
		return sridCartesian, nil
	}
}

// pointArgs returns args as points, nil when any is null, or a TypeError.
func pointArgs(fn string, args []expr.Value) ([]expr.PointValue, error) {
	pts := make([]expr.PointValue, len(args))
	for i, a := range args {
		if expr.IsNull(a) {
			return nil, nil
		}
		p, ok := a.(expr.PointValue)
		if !ok {
			return nil, &TypeError{Function: fn, ArgIndex: i, Got: a.Kind(), Want: "Point"}
		}
		pts[i] = p
	}
	return pts, nil
}

// fnPointDistance implements point.distance(from, to) and its alias distance().
func fnPointDistance(args []expr.Value) (expr.Value, error) {
	if err := requireArity("point.distance", args, 2); err != nil {
		return nil, err
	}
	pts, err := pointArgs("point.distance", args)
	if err != nil || pts == nil {
		return expr.Null, err
	}
	a, b := pts[0], pts[1]
	if a.SRID != b.SRID {
		return expr.Null, nil
	}
	switch a.SRID {
	case sridWGS84:
		return expr.FloatValue(haversine(a, b, earthRadiusMetres)), nil
	case sridWGS843D:
		// Haversine at the average height, then the height difference by
		// Pythagoras (manual: "First, a haversine formula over a spherical Earth
		// is used, at the average height of the two points").
		d := haversine(a, b, earthRadiusMetres+(a.Z+b.Z)/2)
		return expr.FloatValue(math.Sqrt(d*d + (a.Z-b.Z)*(a.Z-b.Z))), nil
	default:
		dx, dy, dz := a.X-b.X, a.Y-b.Y, a.Z-b.Z
		return expr.FloatValue(math.Sqrt(dx*dx + dy*dy + dz*dz)), nil
	}
}

// haversine returns the great-circle distance between the WGS-84 points a and b
// (X longitude, Y latitude, in degrees) on a sphere of radius r.
func haversine(a, b expr.PointValue, r float64) float64 {
	lat1, lat2 := radians(a.Y), radians(b.Y)
	dLat := lat2 - lat1
	dLon := radians(b.X) - radians(a.X)
	sLat, sLon := math.Sin(dLat/2), math.Sin(dLon/2)
	h := sLat*sLat + math.Cos(lat1)*math.Cos(lat2)*(sLon*sLon)
	c := 2 * math.Atan2(math.Sqrt(h), math.Sqrt(1-h))
	return c * r
}

// degreesToRadians is π/180 as one constant, so a conversion is one rounding
// (deg × constant), as java.lang.Math.toRadians computes it; (deg × π) / 180
// rounds twice and drifts in the last bits.
const degreesToRadians = math.Pi / 180

func radians(deg float64) float64 { return deg * degreesToRadians }

// fnPointWithinBBox implements point.withinBBox(point, lowerLeft, upperRight).
func fnPointWithinBBox(args []expr.Value) (expr.Value, error) {
	if err := requireArity("point.withinBBox", args, 3); err != nil {
		return nil, err
	}
	pts, err := pointArgs("point.withinBBox", args)
	if err != nil || pts == nil {
		return expr.Null, err
	}
	p, ll, ur := pts[0], pts[1], pts[2]
	if p.SRID != ll.SRID || p.SRID != ur.SRID {
		return expr.Null, nil
	}
	inY := ll.Y <= p.Y && p.Y <= ur.Y
	var inX bool
	geographic := p.SRID == sridWGS84 || p.SRID == sridWGS843D
	if geographic && ll.X > ur.X {
		// The box crosses the 180th meridian.
		inX = p.X >= ll.X || p.X <= ur.X
	} else {
		inX = ll.X <= p.X && p.X <= ur.X
	}
	in := inX && inY
	if sridDims(p.SRID) == 3 {
		in = in && ll.Z <= p.Z && p.Z <= ur.Z
	}
	return expr.BoolValue(in), nil
}
