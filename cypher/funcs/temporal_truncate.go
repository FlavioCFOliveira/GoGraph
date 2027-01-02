package funcs

// temporal_truncate.go — date/datetime/localdatetime/time/localtime.truncate.
//
// Each truncate function accepts:
//
//	X.truncate(unit, source [, fields])
//
// where `unit` is a string naming the truncation boundary ("year", "month",
// …), `source` is a temporal value, and `fields` is an optional MapValue
// of openCypher temporal component overrides applied after truncation
// (e.g. `{day: 2}` to set the day-of-month to 2). The return kind matches
// the function called: date.truncate → DateValue, datetime.truncate →
// DateTimeValue, etc.
//
// Coverage:
//   - Units: millennium, century, decade, year, weekYear, quarter, month,
//     week, day, hour, minute, second, millisecond, microsecond, nanosecond.
//   - Source kinds: DateValue, LocalDateTimeValue, DateTimeValue, TimeValue,
//     LocalTimeValue.
//   - Fields overrides: every numeric/string component the constructor maps
//     accept, in the range they accept; any other key is an error.

import (
	"strings"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/calendar"
)

// truncateUnits are the units of truncation. A unit of the date needs a source with a
// date, and one below the day a source with a time of day; a day needs either.
var truncateUnits = map[string]struct{ ofDate, ofTime bool }{
	"millennium": {ofDate: true}, "century": {ofDate: true}, "decade": {ofDate: true},
	"year": {ofDate: true}, "weekyear": {ofDate: true}, "quarter": {ofDate: true},
	"month": {ofDate: true}, "week": {ofDate: true},
	"day":  {ofDate: true, ofTime: true},
	"hour": {ofTime: true}, "minute": {ofTime: true}, "second": {ofTime: true},
	"millisecond": {ofTime: true}, "microsecond": {ofTime: true}, "nanosecond": {ofTime: true},
}

// truncateWall truncates t, a date and time without zone held in UTC, to the start of
// the unit, a key of [truncateUnits].
func truncateWall(t time.Time, unit string) time.Time {
	y, m, d := t.Date()
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	switch unit {
	case "millennium":
		return day(y/1000*1000, 1, 1)
	case "century":
		return day(y/100*100, 1, 1)
	case "decade":
		return day(y/10*10, 1, 1)
	case "year":
		return day(y, 1, 1)
	case "weekyear": // Monday of week 1, which holds 4 January
		isoYear, _ := t.ISOWeek()
		return day(isoYear, 1, 5-calendar.ISOWeekday(day(isoYear, 1, 4)))
	case "quarter":
		return day(y, (m-1)/3*3+1, 1)
	case "month":
		return day(y, m, 1)
	case "week":
		return day(y, m, d+1-calendar.ISOWeekday(t))
	case "day":
		return day(y, m, d)
	case "hour":
		return t.Add(-time.Duration(t.Minute())*time.Minute - time.Duration(t.Second())*time.Second - time.Duration(t.Nanosecond()))
	case "minute":
		return t.Add(-time.Duration(t.Second())*time.Second - time.Duration(t.Nanosecond()))
	case "second":
		return t.Add(-time.Duration(t.Nanosecond()))
	case "millisecond":
		return t.Add(-time.Duration(t.Nanosecond() % 1_000_000))
	case "microsecond":
		return t.Add(-time.Duration(t.Nanosecond() % 1_000))
	}
	return t // nanosecond
}

// truncateSource splits a temporal value into the date and time that it shows, held in
// UTC, and its zone, UTC for a value without one. A value without a date is on
// 1970-01-01, and one without a time is at midnight.
func truncateSource(v expr.Value) (wall time.Time, loc *time.Location, hasDate, hasTime, ok bool) {
	switch s := v.(type) {
	case expr.DateValue:
		return s.ToTime(), time.UTC, true, false, true
	case expr.LocalDateTimeValue:
		return s.T, time.UTC, true, true, true
	case expr.DateTimeValue:
		h, mn, sec := s.T.Clock()
		wall = time.Date(s.T.Year(), s.T.Month(), s.T.Day(), h, mn, sec, s.T.Nanosecond(), time.UTC)
		return wall, s.T.Location(), true, true, true
	case expr.LocalTimeValue:
		return time.Unix(0, s.Nanos).UTC(), time.UTC, false, true, true
	case expr.TimeValue:
		return time.Unix(0, s.Nanos).UTC(), time.FixedZone("offset", int(s.OffsetSec)), false, true, true
	}
	return time.Time{}, nil, false, false, false
}

// overrideKeys maps the lower-case form of a component to its name: the fields of a
// truncation match in any case.
var overrideKeys = func() map[string]string {
	m := map[string]string{}
	for _, k := range [...]string{
		"year", "timezone", "hour", "minute", "second", "millisecond", "microsecond", "nanosecond",
	} {
		m[k] = k
	}
	for _, k := range dateKeys {
		m[strings.ToLower(k.key)] = k.key
	}
	return m
}()

// overrideMap returns fields with the names of its components, without the null ones.
// A null "timezone" stays, for [components.zone] to refuse.
func overrideMap(fields expr.MapValue) expr.MapValue {
	m := make(expr.MapValue, len(fields)+2)
	for k, v := range fields {
		if name, ok := overrideKeys[strings.ToLower(k)]; ok {
			k = name
		}
		if !expr.IsNull(v) || k == "timezone" {
			m[k] = v
		}
	}
	return m
}

// truncation is the outcome of a truncate function before it takes its type.
type truncation struct {
	date       expr.DateValue
	h, m, s, n int
	loc        *time.Location
}

// truncate implements X.truncate(unit, source [, fields]) for the function fn, whose
// result has a date, a time of day or both. ok is false for a null argument.
//
// The fields replace components of the truncated value with the rules of a component map
// on that value as a base. A part of a second keeps the larger parts that the unit keeps:
// {nanosecond: 2} after a truncation to the millisecond gives .645000002.
func truncate(fn, typ string, keys temporalKeyGroups, args []expr.Value) (out truncation, ok bool, err error) {
	unit, source, fields, ok, err := extractTruncateArgs(fn, args)
	if err != nil || !ok {
		return out, false, err
	}
	wall, loc, hasDate, hasTime, _ := truncateSource(source)
	u, known := truncateUnits[strings.ToLower(unit)]
	wantDate, wantTime := keys&keysDate != 0, keys&keysTime != 0
	switch {
	case !known:
		return out, false, componentError(fn, "no such unit: %.64q", unit)
	case !wantTime && !u.ofDate, !wantDate && !u.ofTime:
		return out, false, componentError(fn, "the unit %s is not supported for %s", unit, typ)
	case wantDate && !hasDate, (!wantDate || !u.ofDate) && !hasTime:
		return out, false, componentError(fn, "a %s cannot be truncated to the %s as a %s", source.Kind(), unit, typ)
	}
	wall = truncateWall(wall, strings.ToLower(unit))
	m := overrideMap(fields)
	delete(m, "date")
	delete(m, "time")
	if err := checkTemporalMapKeys(fn, typ, m, keys); err != nil {
		return out, false, err
	}
	c := components{fn, m}
	if l, given, err := c.zone(); err != nil {
		return out, false, err
	} else if given {
		loc = l
	}
	out.loc = loc
	if wantDate {
		if out.date, err = c.overrideDate(wall); err != nil {
			return out, false, err
		}
	}
	if wantTime {
		keepFraction(m, strings.ToLower(unit), wall.Nanosecond())
		m["time"] = expr.LocalTimeValue{Nanos: nanosOfDay(wall)}
		if out.h, out.m, out.s, out.n, err = c.clock(); err != nil {
			return out, false, err
		}
	}
	return out, true, nil
}

// overrideDate returns the date of wall with the components of the map.
func (c components) overrideDate(wall time.Time) (expr.DateValue, error) {
	d, err := c.dateOn(expr.DateFromTime(wall), true)
	return expr.DateValue(d), err
}

// keepFraction adds to m the part of the fraction ns that a truncation to unit keeps and
// that the parts of a second in m, all smaller, do not replace.
func keepFraction(m expr.MapValue, unit string, ns int) {
	c := components{m: m}
	switch {
	case !c.has("microsecond", "nanosecond") || c.has("millisecond"):
	case unit == "millisecond":
		m["millisecond"] = expr.IntegerValue(ns / 1_000_000)
	case (unit == "microsecond" || unit == "nanosecond") && !c.has("microsecond"):
		m["microsecond"] = expr.IntegerValue(ns / 1_000)
	}
}

// extractTruncateArgs checks the arguments (unit, source [, fields]) of fn; ok is false
// when the unit or the source is null.
func extractTruncateArgs(fn string, args []expr.Value) (unit string, source expr.Value, fields expr.MapValue, ok bool, err error) {
	if len(args) < 2 || len(args) > 3 {
		return "", nil, nil, false, &ArityError{Function: fn, Got: len(args), Want: "2..3"}
	}
	if expr.IsNull(args[0]) || expr.IsNull(args[1]) {
		return "", nil, nil, false, nil
	}
	unitV, ok := args[0].(expr.StringValue)
	if !ok {
		return "", nil, nil, false, &TypeError{Function: fn, ArgIndex: 0, Got: args[0].Kind(), Want: "String"}
	}
	if _, _, _, _, ok := truncateSource(args[1]); !ok {
		return "", nil, nil, false, &TypeError{Function: fn, ArgIndex: 1, Got: args[1].Kind(), Want: "Date/DateTime/LocalDateTime/Time/LocalTime"}
	}
	if len(args) == 3 && !expr.IsNull(args[2]) {
		if fields, ok = args[2].(expr.MapValue); !ok {
			return "", nil, nil, false, &TypeError{Function: fn, ArgIndex: 2, Got: args[2].Kind(), Want: "Map"}
		}
	}
	return string(unitV), args[1], fields, true, nil
}

// fnDateTruncate implements date.truncate(unit, source [, fields]).
func fnDateTruncate(args []expr.Value) (expr.Value, error) {
	t, ok, err := truncate("date.truncate", "Date", keysDate, args)
	if err != nil || !ok {
		return nullOnNil(err)
	}
	return t.date, nil
}

// fnDateTimeTruncate implements datetime.truncate(unit, source [, fields]).
func fnDateTimeTruncate(args []expr.Value) (expr.Value, error) {
	t, ok, err := truncate("datetime.truncate", "DateTime", keysDate|keysTime|keysTimezone, args)
	if err != nil || !ok {
		return nullOnNil(err)
	}
	return expr.NewDateTime(t.date.Year, t.date.Month, t.date.Day, t.h, t.m, t.s, t.n, t.loc), nil
}

// fnLocalDateTimeTruncate implements localdatetime.truncate(unit, source [, fields]).
func fnLocalDateTimeTruncate(args []expr.Value) (expr.Value, error) {
	t, ok, err := truncate("localdatetime.truncate", "LocalDateTime", keysDate|keysTime, args)
	if err != nil || !ok {
		return nullOnNil(err)
	}
	return expr.NewLocalDateTime(t.date.Year, t.date.Month, t.date.Day, t.h, t.m, t.s, t.n), nil
}

// fnTimeTruncate implements time.truncate(unit, source [, fields]). A named zone counts
// with its offset at the instant of the source or, given in the fields, at the current one.
func fnTimeTruncate(args []expr.Value) (expr.Value, error) { return timeTruncateAt(StatementNow, args) }

// timeTruncateAt is [fnTimeTruncate] with the current instant from now.
func timeTruncateAt(now clock, args []expr.Value) (expr.Value, error) {
	t, ok, err := truncate("time.truncate", "Time", keysTime|keysTimezone, args)
	if err != nil || !ok {
		return nullOnNil(err)
	}
	at := now()
	if source, ok := args[1].(expr.DateTimeValue); ok && t.loc == source.T.Location() {
		at = source.T
	}
	_, off := at.In(t.loc).Zone()
	return expr.NewTime(t.h, t.m, t.s, t.n, off), nil
}

// fnLocalTimeTruncate implements localtime.truncate(unit, source [, fields]).
func fnLocalTimeTruncate(args []expr.Value) (expr.Value, error) {
	t, ok, err := truncate("localtime.truncate", "LocalTime", keysTime, args)
	if err != nil || !ok {
		return nullOnNil(err)
	}
	return expr.NewLocalTime(t.h, t.m, t.s, t.n), nil
}

// nullOnNil returns err, or null when it is nil.
func nullOnNil(err error) (expr.Value, error) {
	if err != nil {
		return nil, err
	}
	return expr.Null, nil
}
