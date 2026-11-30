// Package temporalprop converts between the Cypher temporal values of
// cypher/expr and the [lpg.PropTemporal] property kind that stores them
// (rmp #3186). It is the single place the two representations meet, shared by
// the cypher engine and its executor.
//
// The functions are safe for concurrent use.
package temporalprop

import (
	"strings"
	"sync"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// FromExpr returns the stored form of v and true when v is one of the six
// temporal kinds, and false for any other value.
func FromExpr(v expr.Value) (lpg.Temporal, bool) {
	switch x := v.(type) {
	case expr.DateValue:
		return lpg.Temporal{Kind: lpg.TemporalDate, Days: x.ToTime().Unix() / 86400}, true
	case expr.LocalTimeValue:
		return lpg.Temporal{Kind: lpg.TemporalLocalTime, Nanos: x.Nanos}, true
	case expr.TimeValue:
		return lpg.Temporal{Kind: lpg.TemporalTime, Nanos: x.Nanos, Offset: x.OffsetSec}, true
	case expr.LocalDateTimeValue:
		return lpg.Temporal{Kind: lpg.TemporalLocalDateTime, Seconds: x.T.Unix(), Nanos: int64(x.T.Nanosecond())}, true
	case expr.DateTimeValue:
		_, off := x.T.Zone()
		zone := x.T.Location().String()
		if !strings.Contains(zone, "/") {
			zone = "" // a fixed offset; only an IANA name is kept, as expr renders it
		}
		return lpg.Temporal{
			Kind:    lpg.TemporalDateTime,
			Seconds: x.T.Unix(),
			Nanos:   int64(x.T.Nanosecond()),
			Offset:  int32(off), //nolint:gosec // G115: a zone offset is within ±18h
			Zone:    zone,
		}, true
	case expr.DurationValue:
		return lpg.Temporal{Kind: lpg.TemporalDuration, Months: x.Months, Days: x.Days, Seconds: x.Seconds, Nanos: int64(x.Nanos)}, true
	}
	return lpg.Temporal{}, false
}

// Property returns v as a PropTemporal and true when v is a temporal.
func Property(v expr.Value) (lpg.PropertyValue, bool) {
	t, ok := FromExpr(v)
	if !ok {
		return lpg.PropertyValue{}, false
	}
	return lpg.TemporalValue(t), true
}

// ToExpr returns the Cypher value t stores. A DateTime in a named zone is
// placed in that zone when this build's time-zone database has it, and at its
// stored fixed offset otherwise; the instant is the same either way.
func ToExpr(t lpg.Temporal) expr.Value {
	switch t.Kind {
	case lpg.TemporalDate:
		u := time.Unix(t.Days*86400, 0).UTC()
		return expr.NewDate(u.Year(), int(u.Month()), u.Day())
	case lpg.TemporalLocalTime:
		return expr.LocalTimeValue{Nanos: t.Nanos}
	case lpg.TemporalTime:
		return expr.TimeValue{Nanos: t.Nanos, OffsetSec: t.Offset}
	case lpg.TemporalLocalDateTime:
		return expr.LocalDateTimeValue{T: time.Unix(t.Seconds, t.Nanos).UTC()}
	case lpg.TemporalDateTime:
		return expr.DateTimeValue{T: time.Unix(t.Seconds, t.Nanos).In(location(t.Zone, int(t.Offset)))}
	case lpg.TemporalDuration:
		return expr.DurationValue{Months: t.Months, Days: t.Days, Seconds: t.Seconds, Nanos: int32(t.Nanos)} //nolint:gosec // G115: Valid bounds it to [0, 1e9)
	}
	return expr.Null
}

// zones memoises time.LoadLocation by IANA name. time.LoadLocation reads the
// zone database on every call, and a stored DateTime is converted on every
// read. Only names that load are kept, so the map is bounded by the size of the
// zone database (a few hundred names) and holds immutable *time.Location values.
var zones sync.Map // map[string]*time.Location

func location(zone string, offset int) *time.Location {
	if zone != "" {
		if l, ok := zones.Load(zone); ok {
			return l.(*time.Location) //nolint:forcetypeassert // only *time.Location is stored
		}
		if l, err := time.LoadLocation(zone); err == nil {
			zones.Store(zone, l)
			return l
		}
		return time.FixedZone(zone, offset)
	}
	if offset == 0 {
		return time.UTC
	}
	return time.FixedZone("", offset)
}
