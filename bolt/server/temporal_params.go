package server

// temporal_params.go — inbound temporal parameters (rmp #2200).
//
// The Bolt decoder hands a temporal parameter to the session as the PackStream
// Struct the driver sent. cypher.BindParams has no PackStream knowledge and
// refuses a Struct, so before this file a driver could READ every temporal type
// (exprValueToPackstream encodes them) but could not SEND one. decodeTemporalParams
// is the inverse of exprValueToPackstream / dateTimeToPackstream for the six
// temporal kinds: the same tags, the same field layouts, and both DateTime
// conventions (Bolt v5 UTC and v4.4 legacy), which are distinguishable by tag.
//
// A spatial Struct (Point2D tag X 0x58, Point3D tag Y 0x59) is converted to an
// expr.PointValue the same way (rmp #2048). A Struct of any other tag, or one
// whose fields are malformed, is LEFT AS IS: BindParams then refuses it with
// ErrUnsupportedParamType, which the session reports as
// Neo.ClientError.Statement.TypeError. No new failure path is introduced.

import (
	"math"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/calendar"
)

// PackStream Struct tags of the temporal types, as written by
// exprValueToPackstream and dateTimeToPackstream.
const (
	tagDate              = 0x44 // 'D' [epochDay]
	tagLocalTime         = 0x74 // 't' [nanosOfDay]
	tagTime              = 0x54 // 'T' [nanosOfDay, tzOffsetSec]
	tagLocalDateTime     = 0x64 // 'd' [epochSecond, nano]
	tagDateTimeUTC       = 0x49 // 'I' [utcEpochSec, nano, tzOffsetSec]       Bolt v5
	tagDateTimeZoneIDUTC = 0x69 // 'i' [utcEpochSec, nano, tzId]              Bolt v5
	tagDateTimeLegacy    = 0x46 // 'F' [localEpochSec, nano, tzOffsetSec]     Bolt v4.4
	tagDateTimeZoneIDLeg = 0x66 // 'f' [localEpochSec, nano, tzId]            Bolt v4.4
	tagDuration          = 0x45 // 'E' [months, days, seconds, nanos]
	tagPoint2D           = 0x58 // 'X' [srid, x, y]
	tagPoint3D           = 0x59 // 'Y' [srid, x, y, z]
)

// The SRIDs of the supported coordinate reference systems.
const (
	sridWGS84       = 4326
	sridWGS843D     = 4979
	sridCartesian   = 7203
	sridCartesian3D = 9157
)

// pointIs3D reports whether srid names a 3D coordinate reference system.
func pointIs3D(srid int64) bool { return srid == sridCartesian3D || srid == sridWGS843D }

// pointFromStruct converts a Point2D or Point3D Struct: an int64 SRID of a
// supported CRS whose dimension matches the tag, then float64 coordinates. It
// returns false for any other shape.
func pointFromStruct(s packstream.Struct) (expr.Value, bool) {
	f := s.Fields
	want := 3
	if s.Tag == tagPoint3D {
		want = 4
	}
	if len(f) != want {
		return nil, false
	}
	srid, ok := f[0].(int64)
	if !ok {
		return nil, false
	}
	switch srid {
	case sridCartesian, sridWGS84:
		if s.Tag != tagPoint2D {
			return nil, false
		}
	case sridCartesian3D, sridWGS843D:
		if s.Tag != tagPoint3D {
			return nil, false
		}
	default:
		return nil, false
	}
	var c [3]float64
	for i, v := range f[1:] {
		x, isFloat := v.(float64)
		if !isFloat {
			return nil, false
		}
		c[i] = x
	}
	return expr.PointValue{SRID: srid, X: c[0], Y: c[1], Z: c[2]}, true
}

const (
	nanosPerDay = int64(24 * time.Hour)
	// maxOffsetSec bounds a zone offset, as java.time.ZoneOffset does (±18:00).
	maxOffsetSec = 18 * 3600
	// maxTemporalParamDepth bounds the recursion. A parameter nested deeper is
	// refused by BindParams (ErrParamNestedTooDeep, limit 32) before any value is
	// used, so there is nothing to convert below it.
	maxTemporalParamDepth = 33
)

// decodeTemporalParams replaces, in place, every temporal Struct in params —
// at any depth inside lists and maps — with the matching expr temporal value.
//
// It mutates params and the lists and maps nested in it. That is safe because
// the map is the RUN message's freshly decoded parameter map, owned by this
// session's single message-loop goroutine and read only by BindParams. A map
// with no Struct is walked and left unchanged, with no allocation.
func decodeTemporalParams(params map[string]packstream.Value) {
	for k, v := range params {
		if nv, ok := decodeTemporalValue(v, 0); ok {
			params[k] = nv
		}
	}
}

// decodeTemporalValue returns the replacement for v and true when v is a
// temporal Struct. Lists and maps are rewritten in place and report false,
// because the container itself is not replaced.
func decodeTemporalValue(v packstream.Value, depth int) (packstream.Value, bool) {
	if depth > maxTemporalParamDepth {
		return nil, false
	}
	switch x := v.(type) {
	case packstream.Struct:
		return temporalFromStruct(x)
	case []packstream.Value:
		for i, e := range x {
			if nv, ok := decodeTemporalValue(e, depth+1); ok {
				x[i] = nv
			}
		}
	case map[string]packstream.Value:
		for k, e := range x {
			if nv, ok := decodeTemporalValue(e, depth+1); ok {
				x[k] = nv
			}
		}
	}
	return nil, false
}

// temporalFromStruct converts one temporal or spatial Struct. It returns false for a
// non-temporal tag and for any field that is missing, of the wrong type, or out
// of range.
func temporalFromStruct(s packstream.Struct) (expr.Value, bool) {
	f := s.Fields
	switch s.Tag {
	case tagPoint2D, tagPoint3D:
		return pointFromStruct(s)
	case tagDate:
		day, ok := int64Fields(f, 1)
		if !ok || !yearInRange(lpg.Temporal{Kind: lpg.TemporalDate, Days: day[0]}) {
			return nil, false
		}
		t := time.Unix(day[0]*86400, 0).UTC()
		return expr.NewDate(t.Year(), int(t.Month()), t.Day()), true
	case tagLocalTime:
		n, ok := int64Fields(f, 1)
		if !ok || n[0] < 0 || n[0] >= nanosPerDay {
			return nil, false
		}
		return expr.LocalTimeValue{Nanos: n[0]}, true
	case tagTime:
		n, ok := int64Fields(f, 2)
		if !ok || n[0] < 0 || n[0] >= nanosPerDay || n[1] < -maxOffsetSec || n[1] > maxOffsetSec {
			return nil, false
		}
		return expr.TimeValue{Nanos: n[0], OffsetSec: int32(n[1])}, true //nolint:gosec // G115: bounded to ±18h above
	case tagLocalDateTime:
		n, ok := int64Fields(f, 2)
		if !ok || !validNano(n[1]) || !yearInRange(lpg.Temporal{Kind: lpg.TemporalLocalDateTime, Seconds: n[0]}) {
			return nil, false
		}
		return expr.LocalDateTimeValue{T: time.Unix(n[0], n[1]).UTC()}, true
	case tagDateTimeUTC, tagDateTimeLegacy:
		n, ok := int64Fields(f, 3)
		if !ok || !validNano(n[1]) || n[2] < -maxOffsetSec || n[2] > maxOffsetSec {
			return nil, false
		}
		// The offset moves the clock by less than a day: a value this close to
		// the limits is judged again where it is stored.
		if !yearInRange(lpg.Temporal{Kind: lpg.TemporalLocalDateTime, Seconds: n[0]}) {
			return nil, false
		}
		utc := n[0]
		if s.Tag == tagDateTimeLegacy {
			// Legacy seconds are the wall clock expressed as if UTC.
			utc -= n[2]
		}
		return expr.DateTimeValue{T: time.Unix(utc, n[1]).In(offsetZone(int(n[2])))}, true
	case tagDateTimeZoneIDUTC, tagDateTimeZoneIDLeg:
		if len(f) != 3 {
			return nil, false
		}
		n, ok := int64Fields(f[:2], 2)
		zone, isStr := f[2].(string)
		if !ok || !isStr || zone == "" || !validNano(n[1]) ||
			!yearInRange(lpg.Temporal{Kind: lpg.TemporalLocalDateTime, Seconds: n[0]}) {
			return nil, false
		}
		loc, err := calendar.NamedZone(zone)
		if err != nil {
			return nil, false
		}
		if s.Tag == tagDateTimeZoneIDUTC {
			return expr.DateTimeValue{T: time.Unix(n[0], n[1]).In(loc)}, true
		}
		// Legacy: the seconds are the wall clock in loc, expressed as if UTC.
		w := time.Unix(n[0], n[1]).UTC()
		return expr.NewDateTime(w.Year(), int(w.Month()), w.Day(), w.Hour(), w.Minute(), w.Second(), w.Nanosecond(), loc), true
	case tagDuration:
		n, ok := int64Fields(f, 4)
		// NewDuration borrows a second for negative nanoseconds, which the
		// smallest int64 does not have.
		if !ok || n[3] <= -1_000_000_000 || n[3] >= 1_000_000_000 || (n[3] < 0 && n[2] == math.MinInt64) {
			return nil, false
		}
		return expr.NewDuration(n[0], n[1], n[2], int32(n[3])), true //nolint:gosec // G115: bounded to ±1e9 above
	default:
		return nil, false
	}
}

// int64Fields returns the n fields of f as int64s, or false when f does not hold
// exactly n int64 values.
func int64Fields(f []packstream.Value, n int) ([4]int64, bool) {
	var out [4]int64
	if len(f) != n {
		return out, false
	}
	for i, v := range f {
		x, ok := v.(int64)
		if !ok {
			return out, false
		}
		out[i] = x
	}
	return out, true
}

// yearInRange reports whether t lies in the years of the openCypher temporal types,
// -999,999,999 to 999,999,999. Farther out [time.Time] wraps, and the value would
// come back as another one.
func yearInRange(t lpg.Temporal) bool { return t.YearInRange() }

// validNano reports whether n is a nanosecond-of-second.
func validNano(n int64) bool { return n >= 0 && n < 1_000_000_000 }

// offsetZone returns the location for a fixed UTC offset; UTC for zero.
func offsetZone(offsetSec int) *time.Location {
	if offsetSec == 0 {
		return time.UTC
	}
	return time.FixedZone("", offsetSec)
}
