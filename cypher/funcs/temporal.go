// temporal.go — Cypher temporal constructor and accessor built-ins.
//
// This file registers the following functions on [DefaultRegistry]:
//
//	date(string|map|nothing)              → Date
//	localdatetime(string|map|nothing)     → LocalDateTime
//	datetime(string|map|nothing)          → DateTime
//	localtime(string|map|nothing)         → LocalTime
//	time(string|map|nothing)              → Time
//	duration(string|map)                  → Duration
//	duration.between(t1, t2)              → Duration
//	duration.inMonths|inDays|inSeconds(d) → Duration projection
//
// Constructors accept three argument forms per openCypher §3.4:
//
//   - Zero args: returns the current instant. We use StatementNow() for
//     determinism and document the deviation in godoc.
//   - One String arg: parsed via expr.Parse*.
//   - One Map arg: built from component keys (year, month, day, ...). A map
//     whose only key is "timezone" returns the current instant observed in
//     that zone ([CurrentInZone]).
//
// NULL inputs propagate to NULL.
//
// Accessor properties (e.g. d.year, t.hour) are handled directly by
// [expr.evalProperty] via the [temporalAccessor] helper exported through the
// expr package surface; the constructor functions stay in this file.

package funcs

import (
	"fmt"
	"math"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/calendar"
)

// registerTemporal wires every temporal constructor and projection into r.
// It is invoked from [buildDefaultRegistry] so the functions become available
// without further wiring at call sites.
func registerTemporal(r *Registry) {
	r.Register("date", fnDate)
	r.Register("localdatetime", fnLocalDateTime)
	r.Register("datetime", fnDateTime)
	r.Register("localtime", fnLocalTime)
	r.Register("time", fnTime)
	r.Register("duration", fnDuration)
	r.Register("duration.between", fnDurationBetween)
	r.Register("duration.inmonths", fnDurationInMonths)
	r.Register("duration.indays", fnDurationInDays)
	r.Register("duration.inseconds", fnDurationInSeconds)
	// Truncation (T937/T941): each X.truncate(unit, source [, fields]) → X.
	r.Register("date.truncate", fnDateTruncate)
	r.Register("datetime.truncate", fnDateTimeTruncate)
	r.Register("localdatetime.truncate", fnLocalDateTimeTruncate)
	r.Register("time.truncate", fnTimeTruncate)
	r.Register("localtime.truncate", fnLocalTimeTruncate)
	// Epoch-based constructors (Temporal1 [11]).
	r.Register("datetime.fromepoch", fnDateTimeFromEpoch)
	r.Register("datetime.fromepochmillis", fnDateTimeFromEpochMillis)
	// Clock-source variants: per openCypher, .transaction / .statement /
	// .realtime all return the current instant; the distinction matters
	// in a clustered setting but not in our single-process engine. All
	// three aliases dispatch to the same 0-arg constructor which uses
	// StatementNow().
	for _, kind := range []struct {
		fn   func([]expr.Value) (expr.Value, error)
		base string
	}{
		{base: "date", fn: fnDate},
		{base: "localtime", fn: fnLocalTime},
		{base: "time", fn: fnTime},
		{base: "localdatetime", fn: fnLocalDateTime},
		{base: "datetime", fn: fnDateTime},
	} {
		fn := kind.fn
		for _, suffix := range []string{"transaction", "statement", "realtime"} {
			r.Register(kind.base+"."+suffix, fn)
		}
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// date()
// ─────────────────────────────────────────────────────────────────────────────

// fnDate constructs a [expr.DateValue] from a string, a component map, or
// the current date when called with no arguments.
func fnDate(args []expr.Value) (expr.Value, error) {
	switch len(args) {
	case 0:
		return expr.DateFromTime(StatementNow()), nil
	case 1:
		if expr.IsNull(args[0]) {
			return expr.Null, nil
		}
		switch v := args[0].(type) {
		case expr.StringValue:
			d, err := expr.ParseDate(string(v))
			if err != nil {
				return nil, componentError("date", "%v", err)
			}
			return d, nil
		case expr.MapValue:
			if len(v) == 1 && v["timezone"] != nil {
				return currentInZoneOf("date", v)
			}
			if err := checkTemporalMapKeys("date", "Date", v, keysDate); err != nil {
				return nil, err
			}
			return dateFromMap(v)
		case expr.DateValue:
			return v, nil
		case expr.LocalDateTimeValue:
			return expr.DateFromTime(v.T), nil
		case expr.DateTimeValue:
			return expr.DateFromTime(v.T), nil
		default:
			return nil, &TypeError{Function: "date", ArgIndex: 0, Got: args[0].Kind(), Want: "String or Map"}
		}
	}
	return nil, &ArityError{Function: "date", Got: len(args), Want: "0..1"}
}

// dateFromMap builds the DateValue of a component map ([components.date]), null when one
// of its date components is.
func dateFromMap(m expr.MapValue) (expr.Value, error) {
	c := components{"date", m}
	if c.nullDate() {
		return expr.Null, nil
	}
	d, err := c.date()
	if err != nil {
		return nil, err
	}
	return d, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// localdatetime() / datetime()
// ─────────────────────────────────────────────────────────────────────────────

func fnLocalDateTime(args []expr.Value) (expr.Value, error) {
	switch len(args) {
	case 0:
		return expr.LocalDateTimeValue{T: StatementNow()}, nil
	case 1:
		if expr.IsNull(args[0]) {
			return expr.Null, nil
		}
		switch v := args[0].(type) {
		case expr.StringValue:
			d, err := expr.ParseLocalDateTime(string(v))
			if err != nil {
				return nil, componentError("localdatetime", "%v", err)
			}
			return d, nil
		case expr.MapValue:
			if len(v) == 1 && v["timezone"] != nil {
				return currentInZoneOf("localdatetime", v)
			}
			if err := checkTemporalMapKeys("localdatetime", "LocalDateTime", v, keysDate|keysTime|keysDateTime); err != nil {
				return nil, err
			}
			return localDateTimeFromMap(v)
		case expr.LocalDateTimeValue:
			return v, nil
		case expr.DateTimeValue:
			// openCypher: localdatetime(datetime) strips the zone but
			// preserves the wall-clock components — converting v.T via
			// .UTC() shifts the wall clock by the source offset, which
			// is the opposite of "drop the timezone". Re-anchor the
			// wall-clock numbers to UTC instead so the resulting
			// LocalDateTime reads back as the original H:M:S.
			return expr.NewLocalDateTime(v.T.Year(), int(v.T.Month()), v.T.Day(),
				v.T.Hour(), v.T.Minute(), v.T.Second(), v.T.Nanosecond()), nil
		case expr.DateValue:
			return expr.NewLocalDateTime(v.Year, v.Month, v.Day, 0, 0, 0, 0), nil
		default:
			return nil, &TypeError{Function: "localdatetime", ArgIndex: 0, Got: args[0].Kind(), Want: "String or Map"}
		}
	}
	return nil, &ArityError{Function: "localdatetime", Got: len(args), Want: "0..1"}
}

func fnDateTime(args []expr.Value) (expr.Value, error) {
	switch len(args) {
	case 0:
		return expr.DateTimeValue{T: StatementNow()}, nil
	case 1:
		if expr.IsNull(args[0]) {
			return expr.Null, nil
		}
		switch v := args[0].(type) {
		case expr.StringValue:
			d, err := expr.ParseDateTime(string(v))
			if err != nil {
				return nil, componentError("datetime", "%v", err)
			}
			return d, nil
		case expr.MapValue:
			if len(v) == 1 && v["timezone"] != nil {
				return currentInZoneOf("datetime", v)
			}
			if err := checkTemporalMapKeys("datetime", "DateTime", v, keysDate|keysTime|keysDateTime|keysTimezone|keysEpoch); err != nil {
				return nil, err
			}
			return dateTimeFromMap(v)
		case expr.DateTimeValue:
			return v, nil
		case expr.LocalDateTimeValue:
			return expr.DateTimeValue(v), nil
		case expr.DateValue:
			return expr.NewDateTime(v.Year, v.Month, v.Day, 0, 0, 0, 0, time.UTC), nil
		default:
			return nil, &TypeError{Function: "datetime", ArgIndex: 0, Got: args[0].Kind(), Want: "String or Map"}
		}
	}
	return nil, &ArityError{Function: "datetime", Got: len(args), Want: "0..1"}
}

// fnDateTimeFromEpoch constructs a UTC DateTimeValue from a (seconds,
// nanos) pair of integer offsets relative to the Unix epoch. openCypher
// (Temporal1 [11]):
//
//	datetime.fromepoch(seconds :: INTEGER, nanoseconds :: INTEGER) :: DATETIME
//
// NULL on either argument propagates to NULL.
func fnDateTimeFromEpoch(args []expr.Value) (expr.Value, error) {
	if err := requireArity("datetime.fromepoch", args, 2); err != nil {
		return nil, err
	}
	if expr.IsNull(args[0]) || expr.IsNull(args[1]) {
		return expr.Null, nil
	}
	secs, ok := args[0].(expr.IntegerValue)
	if !ok {
		return nil, &TypeError{Function: "datetime.fromepoch", ArgIndex: 0, Got: args[0].Kind(), Want: "Integer"}
	}
	nanos, ok := args[1].(expr.IntegerValue)
	if !ok {
		return nil, &TypeError{Function: "datetime.fromepoch", ArgIndex: 1, Got: args[1].Kind(), Want: "Integer"}
	}
	if err := calendar.Check("nanoseconds", int64(nanos), 0, 999_999_999); err != nil {
		return nil, componentError("datetime.fromepoch", "%v", err)
	}
	return dateTimeOfEpoch("datetime.fromepoch", time.Unix(int64(secs), int64(nanos)))
}

// fnDateTimeFromEpochMillis constructs a UTC DateTimeValue from a
// millisecond offset relative to the Unix epoch. The whole-second part
// goes into time.Unix and the residual milliseconds carry into the
// nanosecond component (× 1,000,000).
func fnDateTimeFromEpochMillis(args []expr.Value) (expr.Value, error) {
	if err := requireArity("datetime.fromepochmillis", args, 1); err != nil {
		return nil, err
	}
	if expr.IsNull(args[0]) {
		return expr.Null, nil
	}
	ms, ok := args[0].(expr.IntegerValue)
	if !ok {
		return nil, &TypeError{Function: "datetime.fromepochmillis", ArgIndex: 0, Got: args[0].Kind(), Want: "Integer"}
	}
	return dateTimeOfEpoch("datetime.fromepochmillis", time.UnixMilli(int64(ms)))
}

// dateTimeOfEpoch returns t in UTC, or the error of fn when its year is out of range.
func dateTimeOfEpoch(fn string, t time.Time) (expr.Value, error) {
	t = t.UTC()
	if err := calendar.CheckYear(int64(t.Year())); err != nil {
		return nil, componentError(fn, "%v", err)
	}
	return expr.DateTimeValue{T: t}, nil
}

// localDateTimeFromMap builds the LocalDateTimeValue of a component map: its date
// ([components.date]) and its time of day ([components.clock]), midnight without one.
func localDateTimeFromMap(m expr.MapValue) (expr.Value, error) {
	c := components{"localdatetime", m}
	if err := c.checkDateTimeSelector(); err != nil {
		return nil, err
	}
	if c.nullDate() {
		return expr.Null, nil
	}
	d, err := c.date()
	if err != nil {
		return nil, err
	}
	h, mn, s, ns, err := c.clock()
	if err != nil {
		return nil, err
	}
	return expr.NewLocalDateTime(d.Year, d.Month, d.Day, h, mn, s, ns), nil
}

// checkDateTimeSelector refuses a "datetime" selector beside "date" or "time".
func (c components) checkDateTimeSelector() error {
	if c.has("datetime") && c.has("date", "time") {
		return componentError(c.fn, "datetime cannot be combined with date or time")
	}
	return nil
}

// dateTimeFromMap builds the DateTimeValue of a component map: a date and a time of day
// as in [localDateTimeFromMap], in the zone of the base time, or in UTC.
//
// A "timezone" component gives the zone of a time that has none. A time from a base with
// a zone is an instant, with the other components of the map applied in the zone of the
// base, and "timezone" converts it: the date and the clock change, the instant does not.
//
// A "datetime" base whose date, hour and minute no key overrides keeps its instant,
// which its wall clock does not tell in the hour a zone repeats
// ([dateTimeKeepingInstant]).
//
// A map carrying "epochSeconds" or "epochMillis" is built by
// [dateTimeFromEpochMap].
func dateTimeFromMap(m expr.MapValue) (expr.Value, error) {
	c := components{"datetime", m}
	if c.has("epochSeconds", "epochMillis") {
		return dateTimeFromEpochMap(m)
	}
	if err := c.checkDateTimeSelector(); err != nil {
		return nil, err
	}
	loc, convert, err := c.zone()
	if err != nil {
		return nil, err
	}
	if c.nullDate() {
		return expr.Null, nil
	}
	base := c.zoneBase()
	if base == nil {
		base, convert = time.UTC, false
		if loc != nil {
			base = loc
		}
	}
	h, mn, s, ns, err := c.clock()
	if err != nil {
		return nil, err
	}
	v, ok := c.dateTimeKeepingInstant(s, ns)
	if !ok {
		d, err := c.date()
		if err != nil {
			return nil, err
		}
		v = expr.NewDateTime(d.Year, d.Month, d.Day, h, mn, s, ns, base)
	}
	if convert {
		v.T = v.T.In(loc)
		if err := calendar.CheckYear(int64(v.T.Year())); err != nil {
			return nil, componentError("datetime", "%v", err)
		}
	}
	return v, nil
}

// dateTimeKeepingInstant returns the DateTime under "datetime" with the second s and the
// fraction ns, when the map takes the date, the hour and the minute from it. ok is false
// for any other map.
func (c components) dateTimeKeepingInstant(s, ns int) (v expr.DateTimeValue, ok bool) {
	base, ok := c.m["datetime"].(expr.DateTimeValue)
	if !ok {
		return expr.DateTimeValue{}, false
	}
	for k := range c.m {
		switch k {
		case "datetime", "timezone", "second", "millisecond", "microsecond", "nanosecond":
		default:
			return expr.DateTimeValue{}, false
		}
	}
	shift := time.Duration(s-base.T.Second())*time.Second + time.Duration(ns-base.T.Nanosecond())
	return expr.DateTimeValue{T: base.T.Add(shift)}, true
}

// dateTimeFromEpochMap builds a DateTimeValue from a component map that
// selects its instant with "epochSeconds" or "epochMillis", per the
// openCypher temporal CIP (CIP2015-08-06-date-time, "Creating temporal
// instant values from timestamps"): the epoch value is an Integer offset
// from 1970-01-01T00:00:00Z, and the result carries the "timezone" key's
// zone, or UTC when it is absent.
//
// The epoch key is a selector, as "datetime" is: the instant, rendered in
// the target zone, becomes the {datetime: …} base, so every other
// component key overrides the base's wall clock exactly as it does for a
// datetime base, and millisecond / microsecond / nanosecond replace the
// fraction of the second (so epochSeconds plus nanosecond is the epoch plus
// that many nanoseconds). This, the conflicts and the Integer requirement
// follow the Neo4j DateTimeValue builder, the CIP being silent on them.
//
// It returns ArgumentError when both epoch keys are present, when an epoch
// key is combined with "datetime", "date" or "time", or when the epoch value
// is neither an Integer nor null. A null epoch value yields NULL.
func dateTimeFromEpochMap(m expr.MapValue) (expr.Value, error) {
	secV, hasSec := m["epochSeconds"]
	msV, hasMs := m["epochMillis"]
	if hasSec && hasMs {
		return nil, epochArgError("epochSeconds cannot be combined with epochMillis")
	}
	key, v := "epochMillis", msV
	if hasSec {
		key, v = "epochSeconds", secV
	}
	for _, sel := range [...]string{"datetime", "date", "time"} {
		if _, ok := m[sel]; ok {
			return nil, epochArgError("%s cannot be combined with %s", key, sel)
		}
	}
	if expr.IsNull(v) {
		return expr.Null, nil
	}
	n, ok := v.(expr.IntegerValue)
	if !ok {
		return nil, epochArgError("%s must be an Integer, got %s", key, v.Kind())
	}
	var instant time.Time
	if hasSec {
		instant = time.Unix(int64(n), 0)
	} else {
		instant = time.UnixMilli(int64(n))
	}
	loc, given, err := components{"datetime", m}.zone()
	if err != nil {
		return nil, err
	}
	if !given {
		loc = time.UTC
	}
	instant = instant.In(loc)
	if err := calendar.CheckYear(int64(instant.Year())); err != nil {
		return nil, epochArgError("%v", err)
	}
	based := make(expr.MapValue, len(m))
	for k, cv := range m {
		switch k {
		case "epochSeconds", "epochMillis", "timezone":
			continue
		}
		based[k] = cv
	}
	based["datetime"] = expr.DateTimeValue{T: instant}
	return dateTimeFromMap(based)
}

// epochArgError is the ArgumentError datetime() raises for an invalid
// epoch component map.
func epochArgError(format string, a ...any) error {
	return componentError("datetime", format, a...)
}

// temporalKeyGroups is a set of component-map key groups a temporal
// constructor accepts; see [checkTemporalMapKeys].
type temporalKeyGroups uint8

const (
	// keysDate: the calendar keys (year, quarter, month, week, dayOfWeek,
	// ordinalDay, dayOfYear, dayOfQuarter, day) and the "date" selector.
	keysDate temporalKeyGroups = 1 << iota
	// keysTime: the time-of-day keys (hour, minute, second, millisecond,
	// microsecond, nanosecond) and the "time" selector.
	keysTime
	// keysDateTime: the "datetime" selector.
	keysDateTime
	// keysTimezone: the "timezone" key.
	keysTimezone
	// keysEpoch: the "epochSeconds" and "epochMillis" selectors.
	keysEpoch
)

// checkTemporalMapKeys rejects a component-map key that the constructor fn
// (building a value of type typ) does not support: a key outside every
// group, or a key from a group outside allowed. Keys are case-sensitive.
// The check covers key names only: datetime() validates how its epoch and
// selector keys combine in [dateTimeFromEpochMap].
//
// The groups follow the openCypher temporal CIP (CIP2015-08-06-date-time,
// "Available components per instant type") and the Neo4j temporal builder,
// which rejects unknown and unsupported fields (the TCK has no scenario for
// either). "dayOfYear" is a GoGraph alias of "ordinalDay".
//
// A map whose only key is "timezone" never reaches this check: every
// constructor answers it first with the current instant ([currentInZoneOf]).
//
// When several keys are invalid, the lexically smallest is reported, so the
// error does not depend on map iteration order.
func checkTemporalMapKeys(fn, typ string, m expr.MapValue, allowed temporalKeyGroups) error {
	bad, badKnown := "", false
	for k := range m {
		var g temporalKeyGroups
		switch k {
		case "year", "quarter", "month", "week", "dayOfWeek", "ordinalDay", "dayOfYear", "dayOfQuarter", "day", "date":
			g = keysDate
		case "hour", "minute", "second", "millisecond", "microsecond", "nanosecond", "time":
			g = keysTime
		case "datetime":
			g = keysDateTime
		case "timezone":
			g = keysTimezone
		case "epochSeconds", "epochMillis":
			g = keysEpoch
		}
		if g&allowed != 0 {
			continue
		}
		if bad == "" || k < bad {
			bad, badKnown = k, g != 0
		}
	}
	if bad == "" {
		return nil
	}
	msg := fmt.Sprintf("no such temporal component: %s", bad)
	if badKnown {
		msg = fmt.Sprintf("%s is not supported for %s", bad, typ)
	}
	return componentError(fn, "%s", msg)
}

// splitNanos converts an absolute nanosecond-of-day count into
// (hour, minute, second, nanosecond) components.
func splitNanos(n int64) (h, mn, s, ns int) {
	const (
		nsPerHour   = int64(time.Hour)
		nsPerMinute = int64(time.Minute)
		nsPerSecond = int64(time.Second)
	)
	h = int(n / nsPerHour)
	n %= nsPerHour
	mn = int(n / nsPerMinute)
	n %= nsPerMinute
	s = int(n / nsPerSecond)
	ns = int(n % nsPerSecond)
	return
}

// CurrentInZone reports whether arg is a component map whose only key is
// "timezone" and, when it is, returns the value the temporal constructor fn
// ("date", "localtime", "time", "localdatetime" or "datetime") yields for it:
// the instant now observed in that zone. It reports false for any other
// argument or constructor name.
//
// The openCypher temporal CIP (CIP2015-08-06-date-time, "Getting the current
// temporal instant value") defines this form for every instant type, zoned
// or not, and Neo4j implements it as now(clock.withZone(zone)). The zone
// resolves as in every other component map. CurrentInZone reports false for one that
// does not, and the constructor gives the error.
//
// The constructors registered on [DefaultRegistry] read now from
// [StatementNow]; the engine passes its frozen statement instant instead, so
// the form observes the same current time as the zero-argument constructors
// of the same statement.
//
// CurrentInZone is safe for concurrent use.
func CurrentInZone(fn string, now time.Time, arg expr.Value) (expr.Value, bool) {
	m, ok := arg.(expr.MapValue)
	if !ok {
		return nil, false
	}
	if len(m) != 1 {
		return nil, false
	}
	loc, given, err := components{fn, m}.zone()
	if err != nil || !given {
		return nil, false
	}
	switch fn {
	case "date", "localtime", "time", "localdatetime", "datetime":
		return currentIn(fn, now, loc), true
	}
	return nil, false
}

// currentInZoneOf returns the current instant for the constructor fn in the zone of m,
// whose only key is "timezone".
func currentInZoneOf(fn string, m expr.MapValue) (expr.Value, error) {
	loc, _, err := components{fn, m}.zone()
	if err != nil {
		return nil, err
	}
	return currentIn(fn, StatementNow(), loc), nil
}

// currentIn returns the value of the temporal constructor fn for the instant
// now observed in loc: the wall-clock date and time in loc for the local
// types, the wall-clock time with loc's offset at that instant for Time, and
// the instant carrying loc for DateTime. fn must be one of the five
// constructor names; any other name yields Date.
func currentIn(fn string, now time.Time, loc *time.Location) expr.Value {
	t := now.In(loc)
	switch fn {
	case "localtime":
		return expr.NewLocalTime(t.Hour(), t.Minute(), t.Second(), t.Nanosecond())
	case "time":
		_, off := t.Zone()
		return expr.NewTime(t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), off)
	case "localdatetime":
		return expr.NewLocalDateTime(t.Year(), int(t.Month()), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond())
	case "datetime":
		return expr.DateTimeValue{T: t}
	}
	return expr.DateFromTime(t)
}

// ─────────────────────────────────────────────────────────────────────────────
// localtime() / time()
// ─────────────────────────────────────────────────────────────────────────────

func fnLocalTime(args []expr.Value) (expr.Value, error) {
	switch len(args) {
	case 0:
		t := StatementNow()
		return expr.NewLocalTime(t.Hour(), t.Minute(), t.Second(), t.Nanosecond()), nil
	case 1:
		if expr.IsNull(args[0]) {
			return expr.Null, nil
		}
		switch v := args[0].(type) {
		case expr.StringValue:
			d, err := expr.ParseLocalTime(string(v))
			if err != nil {
				return nil, componentError("localtime", "%v", err)
			}
			return d, nil
		case expr.MapValue:
			if len(v) == 1 && v["timezone"] != nil {
				return currentInZoneOf("localtime", v)
			}
			if err := checkTemporalMapKeys("localtime", "LocalTime", v, keysTime); err != nil {
				return nil, err
			}
			return localTimeFromMap("localtime", v)
		case expr.LocalTimeValue:
			return v, nil
		case expr.TimeValue:
			return expr.LocalTimeValue{Nanos: v.Nanos}, nil
		case expr.LocalDateTimeValue:
			return expr.NewLocalTime(v.T.Hour(), v.T.Minute(), v.T.Second(), v.T.Nanosecond()), nil
		case expr.DateTimeValue:
			return expr.NewLocalTime(v.T.Hour(), v.T.Minute(), v.T.Second(), v.T.Nanosecond()), nil
		default:
			return nil, &TypeError{Function: "localtime", ArgIndex: 0, Got: args[0].Kind(), Want: "String or Map"}
		}
	}
	return nil, &ArityError{Function: "localtime", Got: len(args), Want: "0..1"}
}

// localTimeFromMap builds the LocalTimeValue of the component map of fn
// ([components.clock]), which needs an hour or a base time.
func localTimeFromMap(fn string, m expr.MapValue) (expr.Value, error) {
	c := components{fn, m}
	if _, ok := c.selector("time"); !ok && !c.has("hour") {
		return nil, componentError(fn, "hour or time is required")
	}
	h, mn, s, ns, err := c.clock()
	if err != nil {
		return nil, err
	}
	return expr.NewLocalTime(h, mn, s, ns), nil
}

// timeFromMap builds the TimeValue of a component map: a time of day as in
// [localTimeFromMap] at the offset of the base time, or in UTC. A "timezone" component
// gives the offset of a time that has none, and converts a base that has one, after the
// other components are applied. A named zone counts with its offset at the current
// instant, as in Neo4j: a time has no date to tell it.
func timeFromMap(m expr.MapValue) (expr.Value, error) {
	c := components{"time", m}
	loc, given, err := c.zone()
	if err != nil {
		return nil, err
	}
	v, err := localTimeFromMap("time", m)
	if err != nil {
		return nil, err
	}
	nanos, off := v.(expr.LocalTimeValue).Nanos, 0 //nolint:forcetypeassert // the only kind it returns
	base := c.zoneBase()
	if base != nil {
		off = baseTimeOffset(m["time"])
	}
	if given {
		_, newOff := StatementNow().In(loc).Zone()
		if base != nil {
			const day = 24 * int64(time.Hour)
			nanos = (nanos + int64(newOff-off)*int64(time.Second) + 2*day) % day
		}
		off = newOff
	}
	return expr.TimeValue{Nanos: nanos, OffsetSec: int32(off)}, nil
}

// baseTimeOffset returns the offset of a Time or a DateTime, in seconds east of UTC.
func baseTimeOffset(v expr.Value) int {
	switch t := v.(type) {
	case expr.TimeValue:
		return int(t.OffsetSec)
	case expr.DateTimeValue:
		_, off := t.T.Zone()
		return off
	}
	return 0
}

// Sequential type-switch over the documented arg shapes; each branch is one short conversion.
func fnTime(args []expr.Value) (expr.Value, error) {
	switch len(args) {
	case 0:
		t := StatementNow()
		return expr.NewTime(t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), 0), nil
	case 1:
		if expr.IsNull(args[0]) {
			return expr.Null, nil
		}
		switch v := args[0].(type) {
		case expr.StringValue:
			d, err := expr.ParseTime(string(v))
			if err != nil {
				return nil, componentError("time", "%v", err)
			}
			return d, nil
		case expr.MapValue:
			if len(v) == 1 && v["timezone"] != nil {
				return currentInZoneOf("time", v)
			}
			if err := checkTemporalMapKeys("time", "Time", v, keysTime|keysTimezone); err != nil {
				return nil, err
			}
			return timeFromMap(v)
		case expr.TimeValue:
			return v, nil
		case expr.LocalTimeValue:
			return expr.TimeValue{Nanos: v.Nanos, OffsetSec: 0}, nil
		case expr.DateTimeValue:
			_, off := v.T.Zone()
			return expr.NewTime(v.T.Hour(), v.T.Minute(), v.T.Second(), v.T.Nanosecond(), off), nil
		case expr.LocalDateTimeValue:
			return expr.NewTime(v.T.Hour(), v.T.Minute(), v.T.Second(), v.T.Nanosecond(), 0), nil
		default:
			return nil, &TypeError{Function: "time", ArgIndex: 0, Got: args[0].Kind(), Want: "String or Map"}
		}
	}
	return nil, &ArityError{Function: "time", Got: len(args), Want: "0..1"}
}

// ─────────────────────────────────────────────────────────────────────────────
// duration()
// ─────────────────────────────────────────────────────────────────────────────

func fnDuration(args []expr.Value) (expr.Value, error) {
	if err := requireArity("duration", args, 1); err != nil {
		return nil, err
	}
	if expr.IsNull(args[0]) {
		return expr.Null, nil
	}
	switch v := args[0].(type) {
	case expr.StringValue:
		d, err := expr.ParseDuration(string(v))
		if err != nil {
			return nil, componentError("duration", "%v", err)
		}
		return d, nil
	case expr.MapValue:
		return durationFromMap(v)
	case expr.DurationValue:
		return v, nil
	default:
		return nil, &TypeError{Function: "duration", ArgIndex: 0, Got: args[0].Kind(), Want: "String or Map"}
	}
}

// durationFromMap builds a DurationValue from a component map. Recognised
// keys:
//
//	years, quarters, months, weeks, days,
//	hours, minutes, seconds, milliseconds, microseconds, nanoseconds.
//
// Fractional values are supported; a NULL component counts as absent. A
// component of any other non-numeric kind is a [TypeError], and a months,
// days or seconds total outside the Int64 range, or a length in seconds
// outside it, is an ArithmeticOverflow error. A map without a component, or with a key that is none, is an ArgumentError.
func durationFromMap(m expr.MapValue) (expr.Value, error) {
	// Whole numbers add up exactly, and numbers with a fraction apart from them: a
	// float64 cannot hold the nanoseconds of a long duration.
	var months, days, seconds float64
	var whole [3]int64 // months, days, seconds
	var wholeNanos int64
	// The components in accumulation order, with the group each folds into
	// and its scale to that group's unit.
	units := [...]struct {
		key   string
		group int
		scale float64
	}{
		{"years", durationGroupMonths, 12},
		{"quarters", durationGroupMonths, 3},
		{"months", durationGroupMonths, 1},
		{"weeks", durationGroupDays, 7},
		{"days", durationGroupDays, 1},
		{"hours", durationGroupSeconds, 3600},
		{"minutes", durationGroupSeconds, 60},
		{"seconds", durationGroupSeconds, 1},
		{"milliseconds", durationGroupSeconds, 1e-3},
		{"microseconds", durationGroupSeconds, 1e-6},
		{"nanoseconds", durationGroupSeconds, 1e-9},
	}
	known := 0
	for _, c := range units {
		v, ok := m[c.key]
		if ok {
			known++
		}
		if !ok || expr.IsNull(v) {
			continue
		}
		var f float64
		switch x := v.(type) {
		case expr.IntegerValue:
			n, nanos, scale := int64(x), int64(0), int64(c.scale)
			if c.scale < 1 { // parts of a second
				perSecond := int64(math.Round(1 / c.scale))
				n, nanos, scale = n/perSecond, n%perSecond*(int64(time.Second)/perSecond), 1
			}
			var ok bool
			if whole[c.group], ok = calendar.AddScaled(whole[c.group], n, scale); !ok {
				return nil, errDurationOverflow([...]string{"months", "days", "seconds"}[c.group])
			}
			wholeNanos += nanos // three terms below one second each
			continue
		case expr.FloatValue:
			f = float64(x)
		default:
			return nil, &TypeError{Function: "duration", ArgIndex: 0, Got: v.Kind(), Want: "Integer or Float for component " + c.key}
		}
		switch c.group {
		case durationGroupMonths:
			months += f * c.scale
		case durationGroupDays:
			days += f * c.scale
		default:
			seconds += f * c.scale
		}
	}
	if known != len(m) {
		return nil, unknownDurationKey(m, func(k string) bool {
			for _, c := range units {
				if c.key == k {
					return true
				}
			}
			return false
		})
	}
	if known == 0 {
		return nil, componentError("duration", "at least one component is required")
	}
	// Fold months and days into canonical form.
	mInt, ok := durationFloatToInt64(months)
	if !ok {
		return nil, errDurationOverflow("months")
	}
	mFrac := months - float64(mInt)
	// Fractional months → days approximation. openCypher's reference
	// constant is the Gregorian average month — 365.2425 days / 12 =
	// 30.4368750 days = 2_629_746 seconds exactly. Using the Julian
	// 30.4375 instead introduces a 40-second drift on the smallest
	// fractional input (months: 0.75 → P22DT19H51M49.5S vs P22DT19H52M30S).
	days += mFrac * 30.436875
	dInt, ok := durationFloatToInt64(days)
	if !ok {
		return nil, errDurationOverflow("days")
	}
	dFrac := days - float64(dInt)
	// Fractional days → seconds.
	seconds += dFrac * 86400
	sInt, ok := durationFloatToInt64(seconds)
	if !ok {
		return nil, errDurationOverflow("seconds")
	}
	sFrac := seconds - float64(sInt)
	// math.Round defends against float64 precision drift — e.g.
	// nanoseconds:1 produces sFrac ≈ 1e-9 whose product with 1e9 is
	// 0.999999..., and a bare int32 cast would truncate the lone
	// nanosecond away.
	wholeNanos += int64(math.Round(sFrac * 1_000_000_000))
	if mInt, ok = calendar.AddScaled(whole[durationGroupMonths], mInt, 1); !ok {
		return nil, errDurationOverflow("months")
	}
	if dInt, ok = calendar.AddScaled(whole[durationGroupDays], dInt, 1); !ok {
		return nil, errDurationOverflow("days")
	}
	if sInt, ok = calendar.AddScaled(whole[durationGroupSeconds], sInt, 1); ok {
		sInt, ok = calendar.AddScaled(sInt, wholeNanos/int64(time.Second), 1)
	}
	if !ok {
		return nil, errDurationOverflow("seconds")
	}
	if !calendar.DurationFits(mInt, dInt, sInt) {
		return nil, errDurationOverflow("total")
	}
	return expr.NewDuration(mInt, dInt, sInt, int32(wholeNanos%int64(time.Second))), nil
}

// unknownDurationKey names the first key of m, in byte order, that known refuses.
func unknownDurationKey(m expr.MapValue, known func(string) bool) error {
	bad, found := "", false
	for k := range m {
		if !known(k) && (!found || k < bad) {
			bad, found = k, true
		}
	}
	return componentError("duration", "no such duration component: %s", bad)
}

// Component groups of a duration map: each group folds into one
// DurationValue field before normalisation.
const (
	durationGroupMonths = iota
	durationGroupDays
	durationGroupSeconds
)

// durationFloatToInt64 truncates f toward zero and reports false when the
// result is outside the Int64 range or f is NaN.
func durationFloatToInt64(f float64) (int64, bool) {
	const twoTo63 = 9223372036854775808.0
	if !(f >= -twoTo63 && f < twoTo63) {
		return 0, false
	}
	return int64(f), true
}

// errDurationOverflow returns the ArithmeticOverflow error for a duration
// component total outside the Int64 range.
func errDurationOverflow(component string) error {
	return &expr.EvalError{Msg: "ArithmeticOverflow: duration(): " + component + " value is out of Int64 range"}
}

// fnDurationBetween computes the duration from t1 to t2 for any two
// temporal values. Same-kind inputs delegate to the dedicated Sub*
// helpers; mixed-kind inputs are projected to a common representation
// per the openCypher rules:
//
//   - DateValue / LocalDateTimeValue / DateTimeValue (date-bearing) pairs
//     project both sides to LocalDateTime (midnight for bare dates;
//     zone-stripped for DateTime) and subtract via the wall clock.
//   - LocalTimeValue / TimeValue (time-only) pairs subtract on the
//     nanosecond axis; zone offsets are ignored, matching SubTimes.
//   - A time-only input paired with a date-bearing input subtracts the
//     time-of-day component; the date component is dropped.
//
// NULL on either side propagates to NULL; any other non-temporal argument is a
// [*TypeError].
func fnDurationBetween(args []expr.Value) (expr.Value, error) {
	if err := requireArity("duration.between", args, 2); err != nil {
		return nil, err
	}
	return durationBetween("duration.between", args)
}

// durationBetween is [fnDurationBetween] on two arguments, for the function fn.
func durationBetween(fn string, args []expr.Value) (expr.Value, error) {
	if expr.IsNull(args[0]) || expr.IsNull(args[1]) {
		return expr.Null, nil
	}
	if d, ok := durationBetweenSameKind(args[0], args[1]); ok {
		return d, nil
	}
	if d, ok := durationBetweenDateBearing(args[0], args[1]); ok {
		return d, nil
	}
	if d, ok := durationBetweenTimeOnly(args[0], args[1]); ok {
		return d, nil
	}
	return nil, nonTemporalError(fn, args)
}

// nonTemporalError reports the first of the two arguments of fn that is not a
// temporal instant. The caller has found that at least one is not.
func nonTemporalError(fn string, args []expr.Value) error {
	i := 0
	if _, ok := timeOfDayNanos(args[0], false); ok {
		i = 1
	}
	return &TypeError{Function: fn, ArgIndex: i, Got: args[i].Kind(), Want: "Date, Time, LocalTime, DateTime, or LocalDateTime"}
}

// durationBetweenSameKind handles the original same-kind cases: two
// dates, two local-date-times, two date-times, two local-times, two
// times. Returns ok=false when the two values differ in kind.
func durationBetweenSameKind(a, b expr.Value) (expr.Value, bool) {
	switch va := a.(type) {
	case expr.DateValue:
		if vb, ok := b.(expr.DateValue); ok {
			return expr.SubDates(vb, va), true
		}
	case expr.LocalDateTimeValue:
		if vb, ok := b.(expr.LocalDateTimeValue); ok {
			return expr.SubLocalDateTimes(vb, va), true
		}
	case expr.DateTimeValue:
		if vb, ok := b.(expr.DateTimeValue); ok {
			return expr.SubDateTimes(vb, va), true
		}
	case expr.LocalTimeValue:
		if vb, ok := b.(expr.LocalTimeValue); ok {
			return expr.SubLocalTimes(vb, va), true
		}
	case expr.TimeValue:
		if vb, ok := b.(expr.TimeValue); ok {
			return expr.SubTimes(vb, va), true
		}
	}
	return nil, false
}

// durationBetweenDateBearing handles mixed-kind pairs where both sides
// carry a date component (DateValue, LocalDateTimeValue,
// DateTimeValue). Each side is projected to LocalDateTimeValue (date
// at midnight, datetime stripped of its zone) and subtracted.
func durationBetweenDateBearing(a, b expr.Value) (expr.Value, bool) {
	la, oka := toLocalDateTime(a)
	if !oka {
		return nil, false
	}
	lb, okb := toLocalDateTime(b)
	if !okb {
		return nil, false
	}
	return expr.SubLocalDateTimes(lb, la), true
}

// durationBetweenTimeOnly handles pairs where AT LEAST ONE side is a
// time-only value (LocalTimeValue / TimeValue). Both sides are
// projected to a nanosecond-since-midnight count via timeOfDayNanos;
// the date component, when present, is dropped — duration.between with
// a time-only argument is defined on the time-of-day axis only.
//
// When BOTH sides carry a zone (TimeValue or DateTimeValue), the
// time-of-day axis is taken in UTC (the zone offsets are subtracted)
// so that the difference reflects the elapsed wall time across zones:
// duration.between(time('14:30'), time('16:30+0100')) is PT1H, not
// PT2H. When at least one side is local (LocalTimeValue,
// LocalDateTimeValue, DateValue), the time-of-day axis is taken in
// the wall-clock frame on both sides — the zoned side's offset is
// dropped — so the difference reflects the literal hands-of-the-clock
// gap (matching openCypher's mixed-kind semantics).
func durationBetweenTimeOnly(a, b expr.Value) (expr.Value, bool) {
	useUTC := isZoned(a) && isZoned(b)
	na, oka := timeOfDayNanos(a, useUTC)
	if !oka {
		return nil, false
	}
	nb, okb := timeOfDayNanos(b, useUTC)
	if !okb {
		return nil, false
	}
	diff := nb - na
	return expr.NewDuration(0, 0, diff/1_000_000_000, int32(diff%1_000_000_000)), true
}

// toLocalDateTime projects a date-bearing temporal value to
// LocalDateTimeValue. Bare DateValues become midnight on that date;
// DateTimeValue's zone is dropped (the difference of two date-times is
// independent of their zone offsets — both wall-clocks are observed in
// the same reference frame). Returns ok=false for time-only values.
func toLocalDateTime(v expr.Value) (expr.LocalDateTimeValue, bool) {
	switch vv := v.(type) {
	case expr.DateValue:
		return expr.LocalDateTimeValue{T: vv.ToTime()}, true
	case expr.LocalDateTimeValue:
		return vv, true
	case expr.DateTimeValue:
		// Strip the zone by re-anchoring the wall-clock components in
		// UTC without shifting. vv.T.UTC() would *convert* the instant,
		// changing the hour for any non-UTC zone (so the +01:00 reading
		// 21:40:32.142 becomes 20:40:32.142). The duration calculation
		// uses the local wall-clock, so we copy the calendar fields
		// verbatim.
		y, mo, d := vv.T.Date()
		h, mn, s := vv.T.Clock()
		return expr.LocalDateTimeValue{T: time.Date(y, mo, d, h, mn, s, vv.T.Nanosecond(), time.UTC)}, true
	}
	return expr.LocalDateTimeValue{}, false
}

// isZoned reports whether v carries an explicit zone offset. Only the
// zoned temporal kinds (TimeValue, DateTimeValue) return true; the
// local-only kinds (LocalTimeValue, LocalDateTimeValue, DateValue) and
// non-temporal values return false.
func isZoned(v expr.Value) bool {
	switch v.(type) {
	case expr.TimeValue, expr.DateTimeValue:
		return true
	}
	return false
}

// timeOfDayNanos returns the nanoseconds-since-midnight component of
// any temporal value, with a frame-of-reference toggle that selects
// between UTC and wall-clock projection for the zoned kinds.
//
// useUTC=false (wall-clock frame): the visible HH:MM:SS.ns components
// are returned verbatim. The zone offset on TimeValue / DateTimeValue
// is ignored. This is the correct frame when at least one side of a
// duration computation is zone-less, so the diff reflects the
// hands-of-the-clock gap.
//
// useUTC=true (UTC frame): TimeValue subtracts OffsetSec; DateTimeValue
// takes .T.UTC() before extraction. This is the correct frame when
// both sides carry a zone, so the diff reflects the elapsed wall time
// (duration.between(time('14:30'), time('16:30+0100')) → PT1H).
//
// DateValue is always 00:00 (no time component). LocalTimeValue
// and LocalDateTimeValue have no zone, so the toggle has no effect on
// them.
func timeOfDayNanos(v expr.Value, useUTC bool) (int64, bool) {
	const nsPerSec = int64(1_000_000_000)
	switch vv := v.(type) {
	case expr.DateValue:
		return 0, true
	case expr.LocalDateTimeValue:
		return nanosOfDay(vv.T), true
	case expr.DateTimeValue:
		if useUTC {
			return nanosOfDay(vv.T.UTC()), true
		}
		return nanosOfDay(vv.T), true
	case expr.LocalTimeValue:
		return vv.Nanos, true
	case expr.TimeValue:
		if useUTC {
			return vv.Nanos - int64(vv.OffsetSec)*nsPerSec, true
		}
		return vv.Nanos, true
	}
	return 0, false
}

// nanosOfDay extracts the time-of-day nanosecond count from a Go
// [time.Time] (hour, minute, second, nanosecond components only).
func nanosOfDay(t time.Time) int64 {
	return int64(t.Hour())*int64(time.Hour) +
		int64(t.Minute())*int64(time.Minute) +
		int64(t.Second())*int64(time.Second) +
		int64(t.Nanosecond())
}

// fnDurationInMonths supports two arities:
//
//	duration.inMonths(d)                — 1-arg: extract the months component
//	                                      of an existing Duration, dropping
//	                                      days/seconds/nanos.
//	duration.inMonths(t1, t2)           — 2-arg: compute the duration from
//	                                      t1 to t2 (as duration.between) and
//	                                      project it to months.
func fnDurationInMonths(args []expr.Value) (expr.Value, error) {
	switch len(args) {
	case 1:
		if expr.IsNull(args[0]) {
			return expr.Null, nil
		}
		d, ok := args[0].(expr.DurationValue)
		if !ok {
			return nil, &TypeError{Function: "duration.inMonths", ArgIndex: 0, Got: args[0].Kind(), Want: "Duration"}
		}
		return expr.NewDuration(d.Months, 0, 0, 0), nil
	case 2:
		between, err := durationBetween("duration.inMonths", args)
		if err != nil {
			return nil, err
		}
		if expr.IsNull(between) {
			return expr.Null, nil
		}
		d, _ := between.(expr.DurationValue)
		return expr.NewDuration(d.Months, 0, 0, 0), nil
	default:
		return nil, &ArityError{Function: "duration.inMonths", Got: len(args), Want: "1..2"}
	}
}

// fnDurationInDays supports two arities mirroring [fnDurationInMonths].
//
// The 2-arg form is NOT the residual-days of a calendar-decomposed
// duration.between — that would discard the months stride and silently
// undercount by orders of magnitude. Instead it projects the elapsed
// time from t1 to t2 to a pure days+seconds axis (zero months) and
// reports the whole-day component.
func fnDurationInDays(args []expr.Value) (expr.Value, error) {
	switch len(args) {
	case 1:
		if expr.IsNull(args[0]) {
			return expr.Null, nil
		}
		d, ok := args[0].(expr.DurationValue)
		if !ok {
			return nil, &TypeError{Function: "duration.inDays", ArgIndex: 0, Got: args[0].Kind(), Want: "Duration"}
		}
		totalDays := d.Days + (d.Seconds / 86400)
		return expr.NewDuration(0, totalDays, 0, 0), nil
	case 2:
		if expr.IsNull(args[0]) || expr.IsNull(args[1]) {
			return expr.Null, nil
		}
		if days, ok := zonedCalendarDays(args[0], args[1]); ok {
			return expr.NewDuration(0, days, 0, 0), nil
		}
		secs, _, ok := elapsedSecsAndNanos(args[0], args[1])
		if !ok {
			return nil, nonTemporalError("duration.inDays", args)
		}
		return expr.NewDuration(0, secs/86_400, 0, 0), nil
	default:
		return nil, &ArityError{Function: "duration.inDays", Got: len(args), Want: "1..2"}
	}
}

// zonedCalendarDays counts the whole days from a to b, two values with a date of
// which one at least is a DateTime, on the calendar of the first DateTime's zone: a
// day in which the zone changes its offset is one day, though it lasts 23 or 25
// hours. It is the date part of [expr.SubDateTimes], in days. ok is false for any
// other pair, whose days last 24 hours.
func zonedCalendarDays(a, b expr.Value) (days int64, ok bool) {
	if _, timeOnly := isTimeOnly(a); timeOnly {
		return 0, false
	}
	if _, timeOnly := isTimeOnly(b); timeOnly {
		return 0, false
	}
	from, to, ok := dstAwareInstants(a, b)
	if !ok {
		return 0, false
	}
	if _, zoned := a.(expr.DateTimeValue); !zoned {
		from = from.In(to.Location())
	}
	d := expr.SubDateTimes(expr.DateTimeValue{T: to}, expr.DateTimeValue{T: from})
	end := expr.AddDurationToDateTime(expr.DateTimeValue{T: from}, expr.NewDuration(d.Months, d.Days, 0, 0))
	return (expr.DateFromTime(end.T).ToTime().Unix() - expr.DateFromTime(from).ToTime().Unix()) / 86_400, true
}

// fnDurationInSeconds supports two arities mirroring [fnDurationInMonths].
//
// The 2-arg form projects the elapsed time from t1 to t2 to a pure
// seconds+nanos axis (zero months, zero days), so the day stride of
// duration.between is rolled up into the seconds count.
func fnDurationInSeconds(args []expr.Value) (expr.Value, error) {
	switch len(args) {
	case 1:
		if expr.IsNull(args[0]) {
			return expr.Null, nil
		}
		d, ok := args[0].(expr.DurationValue)
		if !ok {
			return nil, &TypeError{Function: "duration.inSeconds", ArgIndex: 0, Got: args[0].Kind(), Want: "Duration"}
		}
		totalSecs := d.Days*86400 + d.Seconds
		return expr.NewDuration(0, 0, totalSecs, d.Nanos), nil
	case 2:
		if expr.IsNull(args[0]) || expr.IsNull(args[1]) {
			return expr.Null, nil
		}
		secs, nanos, ok := elapsedSecsAndNanos(args[0], args[1])
		if !ok {
			return nil, nonTemporalError("duration.inSeconds", args)
		}
		return expr.NewDuration(0, 0, secs, nanos), nil
	default:
		return nil, &ArityError{Function: "duration.inSeconds", Got: len(args), Want: "1..2"}
	}
}

// elapsedNanosTimeOnly computes (b - a) in nanoseconds for pairs in
// which at least one side is a time-only kind (LocalTime / Time).
//
// DST-aware first: when one side is a zoned DateTime and the other a
// local time-only (LocalTime or Date), [dstAwareInstants] projects the
// local side into the DateTime's zone+date so the two operands can be
// subtracted as instants. This is what makes
// duration.inSeconds(localtime(0), datetime({…hour:4,timezone:'Europe/Stockholm'}))
// report PT5H on a DST-end day rather than PT4H.
//
// Otherwise the result is the time-of-day axis difference: UTC frame
// when both sides are zoned (so the offset matters), wall-clock frame
// when at least one side is local.
func elapsedNanosTimeOnly(a, b expr.Value) (int64, bool) {
	if ta, tb, ok := dstAwareInstants(a, b); ok {
		return tb.Sub(ta).Nanoseconds(), true
	}
	useUTC := isZoned(a) && isZoned(b)
	na, oka := timeOfDayNanos(a, useUTC)
	if !oka {
		return 0, false
	}
	nb, okb := timeOfDayNanos(b, useUTC)
	if !okb {
		return 0, false
	}
	return nb - na, true
}

// dstAwareInstants projects a pair of temporal values into the same
// reference frame (UTC instants in a shared *time.Location), so that
// time.Time.Sub returns the elapsed wall time even when the zoned side
// straddles a daylight-saving transition.
//
// The projection rules:
//
//   - DateTime + DateTime → both already instants; returned as-is.
//   - DateTime + local (LocalDateTime / LocalTime / Date) → the local
//     side is rebuilt with [time.Date] using the DateTime's
//     *time.Location, the local side's wall components, and (for
//     time-only locals) the DateTime's calendar date. The same applies
//     in the reverse direction.
//   - Anything else (both local, or one TimeValue which is zoned but
//     not date-bearing) → ok=false; the caller falls back to its own
//     wall-clock or UTC-time-of-day path.
//
// Using [time.Date] with the named *time.Location is what makes the
// projection DST-aware: Go's time package picks the correct offset for
// the chosen wall instant (or shifts forward through a spring-ahead
// gap), so the diff naturally absorbs the 23h/24h/25h day variants.
func dstAwareInstants(a, b expr.Value) (time.Time, time.Time, bool) {
	aDT, aIsDT := a.(expr.DateTimeValue)
	bDT, bIsDT := b.(expr.DateTimeValue)
	switch {
	case aIsDT && bIsDT:
		return aDT.T, bDT.T, true
	case aIsDT:
		t, ok := projectLocalIntoZone(b, aDT)
		if !ok {
			return time.Time{}, time.Time{}, false
		}
		return aDT.T, t, true
	case bIsDT:
		t, ok := projectLocalIntoZone(a, bDT)
		if !ok {
			return time.Time{}, time.Time{}, false
		}
		return t, bDT.T, true
	}
	return time.Time{}, time.Time{}, false
}

// projectLocalIntoZone takes a local temporal value (DateValue,
// LocalDateTimeValue or LocalTimeValue) and an anchor DateTimeValue,
// and returns a [time.Time] positioned in the anchor's *time.Location
// with the local value's wall-clock components. Time-only locals
// borrow the anchor's calendar date. Returns ok=false for non-local
// inputs (TimeValue is zoned and therefore not "local" in this sense).
func projectLocalIntoZone(local expr.Value, anchor expr.DateTimeValue) (time.Time, bool) {
	loc := anchor.T.Location()
	switch v := local.(type) {
	case expr.DateValue:
		return time.Date(v.Year, time.Month(v.Month), v.Day, 0, 0, 0, 0, loc), true
	case expr.LocalDateTimeValue:
		y, mo, d := v.T.Date()
		h, mn, s := v.T.Clock()
		return time.Date(y, mo, d, h, mn, s, v.T.Nanosecond(), loc), true
	case expr.LocalTimeValue:
		const (
			nsPerHour   = int64(time.Hour)
			nsPerMinute = int64(time.Minute)
			nsPerSecond = int64(time.Second)
		)
		ns := v.Nanos
		h := int(ns / nsPerHour)
		ns -= int64(h) * nsPerHour
		mn := int(ns / nsPerMinute)
		ns -= int64(mn) * nsPerMinute
		s := int(ns / nsPerSecond)
		ns -= int64(s) * nsPerSecond
		y, mo, d := anchor.T.Date()
		return time.Date(y, mo, d, h, mn, s, int(ns), loc), true
	}
	return time.Time{}, false
}

// elapsedSecsAndNanos returns (b - a) decomposed into (whole seconds,
// residual nanoseconds in [0, 1e9)). Designed to survive extreme date
// ranges (±999999999 years) where time.Time.Sub would saturate at
// time.Duration's int64-nanosecond cap (~292 years). Used by the
// 2-arg duration.inDays / duration.inSeconds projections, which need
// elapsed magnitudes that can exceed int64-nanos but still fit in
// int64-seconds (6.3e16 for the TCK's ±999999999-year span).
//
// Dispatch order: time-only paths via the nanos-of-day axis (small
// magnitudes, no overflow risk); DST-aware projection for zoned+local
// date-bearing pairs; both-local date-bearing via a time.Time.Sub fast
// path when the year delta is moderate, falling through to the
// Julian-Day-Number arithmetic in [subSecsAndNanos] for extreme spans.
func elapsedSecsAndNanos(a, b expr.Value) (int64, int32, bool) {
	if _, aTO := isTimeOnly(a); aTO {
		ns, ok := elapsedNanosTimeOnly(a, b)
		if !ok {
			return 0, 0, false
		}
		s, n := secsNanosFromNanos(ns)
		return s, n, true
	}
	if _, bTO := isTimeOnly(b); bTO {
		ns, ok := elapsedNanosTimeOnly(a, b)
		if !ok {
			return 0, 0, false
		}
		s, n := secsNanosFromNanos(ns)
		return s, n, true
	}
	if ta, tb, ok := dstAwareInstants(a, b); ok {
		s, n := subSecsAndNanos(ta, tb)
		return s, n, true
	}
	la, oka := toLocalDateTime(a)
	if !oka {
		return 0, 0, false
	}
	lb, okb := toLocalDateTime(b)
	if !okb {
		return 0, 0, false
	}
	s, n := subSecsAndNanos(la.T, lb.T)
	return s, n, true
}

// secsNanosFromNanos splits a signed nanosecond count into (whole
// seconds, residual nanoseconds in [0, 1e9)). Negative inputs are
// normalised so the residual stays in [0, 1e9) and the seconds
// component absorbs the borrow.
func secsNanosFromNanos(ns int64) (int64, int32) {
	const nsPerSec = int64(1_000_000_000)
	s := ns / nsPerSec
	n := ns % nsPerSec
	if n < 0 {
		n += nsPerSec
		s--
	}
	return s, int32(n)
}

// subSecsAndNanos computes (b - a) as (seconds, residual-nanos)
// without losing precision when the span exceeds time.Duration's
// ±292-year cap. For inputs within ±200 years of each other the
// time.Time.Sub fast path is used (saturation cannot occur there);
// for wider spans the day count is taken from the Julian Day Number
// formula on the calendar dates and the time-of-day diff is added
// separately.
func subSecsAndNanos(a, b time.Time) (int64, int32) {
	const nsPerSec = int64(1_000_000_000)
	if d := int64(b.Year()) - int64(a.Year()); d > -200 && d < 200 {
		ns := b.Sub(a).Nanoseconds()
		return secsNanosFromNanos(ns)
	}
	days := julianDayGregorian(b.Year(), int(b.Month()), b.Day()) -
		julianDayGregorian(a.Year(), int(a.Month()), a.Day())
	secs := days * 86_400
	todA := int64(a.Hour())*3600 + int64(a.Minute())*60 + int64(a.Second())
	todB := int64(b.Hour())*3600 + int64(b.Minute())*60 + int64(b.Second())
	secs += todB - todA
	nanos := int64(b.Nanosecond()) - int64(a.Nanosecond())
	if nanos < 0 {
		nanos += nsPerSec
		secs--
	}
	return secs, int32(nanos)
}

// julianDayGregorian returns the Julian Day Number for the given
// proleptic Gregorian date. Uses the Fliegel–Van Flandern formula
// with int64 arithmetic throughout so years on the order of ±10^9
// are representable without overflow (largest intermediate, 365*y, is
// ~3.65e11 — comfortably within int64).
//
// The formula assumes integer division truncates toward zero. The
// initial year shift (y = year + 4800 - a) keeps y comfortably
// positive for all astronomically-relevant inputs (a is 0 or 1, so y
// is at least year + 4799), but for the openCypher extreme of
// year=-999999999 the shifted y still lands at -999995200 — a
// negative value cleanly divisible by 4, 100 and 400, so truncation
// and flooring coincide. No additional bias is required.
func julianDayGregorian(year, month, day int) int64 {
	a := int64((14 - month) / 12)
	y := int64(year) + 4800 - a
	m := int64(month) + 12*a - 3
	return int64(day) + (153*m+2)/5 + 365*y + y/4 - y/100 + y/400 - 32045
}

// isTimeOnly reports whether v is a LocalTimeValue or TimeValue.
func isTimeOnly(v expr.Value) (expr.Value, bool) {
	switch v.(type) {
	case expr.LocalTimeValue, expr.TimeValue:
		return v, true
	}
	return nil, false
}

// ─────────────────────────────────────────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────────────────────────────────────────
