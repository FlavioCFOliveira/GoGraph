// Package temporalprop converts between the Cypher temporal values of
// cypher/expr and the [lpg.PropTemporal] property kind that stores them
// (rmp #3186). It is the single place the two representations meet, shared by
// the cypher engine and its executor.
//
// The functions are safe for concurrent use.
package temporalprop

import (
	"sync"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/calendar"
)

// FromExpr returns the stored form of v and true when v is one of the six
// temporal kinds, and false for any other value. It is false too for a value
// that a constructor of cypher/expr never builds and that the stored form could
// only change: a [expr.DateValue] that is no day of the calendar (month 13,
// February 30) and an [expr.LocalDateTimeValue] whose clock is not in UTC
// (rmp #4000).
func FromExpr(v expr.Value) (lpg.Temporal, bool) {
	switch x := v.(type) {
	case expr.DateValue:
		days, ok := daysOf(x)
		if !ok {
			return lpg.Temporal{}, false
		}
		return lpg.Temporal{Kind: lpg.TemporalDate, Days: days}, true
	case expr.LocalTimeValue:
		return lpg.Temporal{Kind: lpg.TemporalLocalTime, Nanos: x.Nanos}, true
	case expr.TimeValue:
		return lpg.Temporal{Kind: lpg.TemporalTime, Nanos: x.Nanos, Offset: x.OffsetSec}, true
	case expr.LocalDateTimeValue:
		if _, off := x.T.Zone(); off != 0 {
			return lpg.Temporal{}, false
		}
		return lpg.Temporal{Kind: lpg.TemporalLocalDateTime, Seconds: x.T.Unix(), Nanos: int64(x.T.Nanosecond())}, true
	case expr.DateTimeValue:
		_, off := x.T.Zone()
		return lpg.Temporal{
			Kind:    lpg.TemporalDateTime,
			Seconds: x.T.Unix(),
			Nanos:   int64(x.T.Nanosecond()),
			Offset:  int32(off),             //nolint:gosec // G115: a zone offset is within ±18h
			Zone:    calendar.ZoneName(x.T), // "" for a fixed offset, as expr renders it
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
		return dateOf(t.Days)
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

// Every 400 Gregorian years hold exactly daysPer400Years days, so a date's
// calendar repeats with that period; dateOf and daysOf reduce a day count or a
// year into the first cycle, where time.Time is exact, and add the whole
// cycles back. Neither forms Days*86400, which overflows int64 beyond about
// 2.9e11 years (rmp #3767): both are exact for every int64 day count.
const daysPer400Years = 146097

// dateOf returns the calendar date days after 1970-01-01.
func dateOf(days int64) expr.DateValue {
	cycles := days / daysPer400Years
	rem := days % daysPer400Years
	if rem < 0 {
		cycles, rem = cycles-1, rem+daysPer400Years
	}
	u := time.Unix(rem*86400, 0).UTC() // 1970-01-01 .. 2369-12-31
	// The fields are set directly: expr.NewDate normalises through time.Date,
	// which overflows for the years of the largest day counts.
	return expr.DateValue{Year: u.Year() + int(cycles)*400, Month: int(u.Month()), Day: u.Day()}
}

// daysOf returns the day count since 1970-01-01 of d, the inverse of dateOf; ok
// is false when d is no day of the calendar. Its arithmetic wraps, so it is
// exact whenever that count fits an int64, which holds for every date dateOf
// returns.
func daysOf(d expr.DateValue) (days int64, ok bool) {
	y := int64(d.Year)
	cycles := y / 400
	if y%400 < 0 {
		cycles--
	}
	first := time.Date(int(y-cycles*400), time.Month(d.Month), d.Day, 0, 0, 0, 0, time.UTC)
	ok = int(first.Month()) == d.Month && first.Day() == d.Day
	return first.Unix()/86400 + cycles*daysPer400Years, ok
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
