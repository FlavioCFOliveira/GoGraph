package funcs

// temporal_fields.go — the component maps of the temporal functions.
//
// The rules are those of Neo4j 5, measured (rmp #3921): a component is an Integer in
// the range of its field, a smaller unit needs the larger one, and the components of
// two date forms do not mix. A base value (the "date", "time" or "datetime" selector)
// supplies what the map leaves out. Where the two differ, a null component keeps the
// meaning GoGraph gives it: a null date component makes the value null, and a null
// time component counts as left out.

import (
	"fmt"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/calendar"
)

// componentError is the ArgumentError that the temporal function fn raises for its
// argument.
func componentError(fn, format string, a ...any) error {
	return &expr.EvalError{Msg: "ArgumentError: InvalidArgumentValue: " + fn + "(): " + fmt.Sprintf(format, a...)}
}

// components reads the component map m of the temporal function fn.
type components struct {
	fn string
	m  expr.MapValue
}

// integer returns the value of the component key, and whether the map gives one that is
// not null.
func (c components) integer(key string) (v int64, given bool, err error) {
	raw, ok := c.m[key]
	if !ok || expr.IsNull(raw) {
		return 0, false, nil
	}
	n, ok := raw.(expr.IntegerValue)
	if !ok {
		return 0, false, componentError(c.fn, "%s must be an Integer, got %s", key, raw.Kind())
	}
	return int64(n), true, nil
}

// has reports whether the map holds one of keys, null included.
func (c components) has(keys ...string) bool {
	for _, k := range keys {
		if _, ok := c.m[k]; ok {
			return true
		}
	}
	return false
}

// dateKeys are the date components, by the form of the date they belong to.
var dateKeys = [...]struct{ form, key string }{
	{"calendar", "month"}, {"calendar", "day"},
	{"week", "week"}, {"week", "dayOfWeek"},
	{"ordinal", "ordinalDay"}, {"ordinal", "dayOfYear"},
	{"quarter", "quarter"}, {"quarter", "dayOfQuarter"},
}

// nullDate reports whether a date component of the map is null.
func (c components) nullDate() bool {
	if y, ok := c.m["year"]; ok && expr.IsNull(y) {
		return true
	}
	for _, k := range dateKeys {
		if v, ok := c.m[k.key]; ok && expr.IsNull(v) {
			return true
		}
	}
	return false
}

// selector returns the base value under key; ok is false when there is none.
func (c components) selector(key string) (v expr.Value, ok bool) {
	v, ok = c.m[key]
	return v, ok && !expr.IsNull(v)
}

// dateBase returns the date that the "date" or the "datetime" selector supplies.
func (c components) dateBase() (d expr.DateValue, ok bool, err error) {
	for _, key := range [...]string{"date", "datetime"} {
		v, given := c.selector(key)
		if !given {
			continue
		}
		switch t := v.(type) {
		case expr.DateValue:
			if key == "date" {
				return t, true, nil
			}
		case expr.LocalDateTimeValue:
			return expr.DateFromTime(t.T), true, nil
		case expr.DateTimeValue:
			return expr.DateFromTime(t.T), true, nil
		}
		return d, false, componentError(c.fn, "%s cannot be taken from a %s", key, v.Kind())
	}
	return d, false, nil
}

// date returns the date of the map:
//
//   - {year, month, day}: the month and the day default to 1;
//   - {year, week, dayOfWeek}: an ISO week date, the day defaults to 1, Monday;
//   - {year, ordinalDay}, also written dayOfYear: a day of the year;
//   - {year, quarter, dayOfQuarter}: a day of the quarter, 1 by default.
//
// With a base date, what the map leaves out comes from it: the week-year with "week",
// the day of the week with "week", the month within the quarter with "quarter", and the
// day of the month, which becomes the last day of a shorter month. Week 53 of a year of
// 52 weeks, and a day past the end of a quarter, are days of what follows, as in Neo4j.
//
// The caller has handled a null component ([components.nullDate]).
func (c components) date() (expr.DateValue, error) {
	base, hasBase, err := c.dateBase()
	if err != nil {
		return expr.DateValue{}, err
	}
	d, err := c.dateOn(base, hasBase)
	if err != nil {
		return expr.DateValue{}, err
	}
	return expr.DateValue(d), nil
}

// dateOn is [components.date] on a base date, when hasBase.
func (c components) dateOn(base expr.DateValue, hasBase bool) (calendar.Date, error) {
	year, hasYear, err := c.integer("year")
	if err != nil {
		return calendar.Date{}, err
	}
	if !hasYear {
		if !hasBase {
			return calendar.Date{}, componentError(c.fn, "year is required")
		}
		year = int64(base.Year)
	}
	var values [len(dateKeys)]int64
	var given [len(dateKeys)]bool
	first := -1
	for i, k := range dateKeys {
		if values[i], given[i], err = c.integer(k.key); err != nil {
			return calendar.Date{}, err
		}
		if !given[i] {
			continue
		}
		if first < 0 {
			first = i
		} else if dateKeys[first].form != k.form {
			return calendar.Date{}, componentError(c.fn, "%s cannot be combined with %s", dateKeys[first].key, k.key)
		}
	}
	const month, day, week, dayOfWeek, ordinalDay, dayOfYear, quarter, dayOfQuarter = 0, 1, 2, 3, 4, 5, 6, 7
	if !hasBase {
		for _, need := range [...][2]int{{day, month}, {dayOfWeek, week}, {dayOfQuarter, quarter}} {
			if given[need[0]] && !given[need[1]] {
				return calendar.Date{}, componentError(c.fn, "%s requires %s", dateKeys[need[0]].key, dateKeys[need[1]].key)
			}
		}
	}

	var d calendar.Date
	switch {
	case given[week]:
		dow := values[dayOfWeek]
		if !given[dayOfWeek] {
			dow = 1
			if hasBase {
				dow = int64(calendar.ISOWeekday(base.ToTime()))
			}
		}
		if hasBase && !hasYear { // the week-year, not the calendar year
			y, _ := base.ToTime().ISOWeek()
			year = int64(y)
		}
		d, err = calendar.FromWeek(year, values[week], dow)
	case given[dayOfWeek]: // of the week of the base
		if d, err = dayInMonth(year, int64(base.Month), int64(base.Day)); err == nil {
			y, w := expr.DateValue(d).ToTime().ISOWeek()
			d, err = calendar.FromWeek(int64(y), int64(w), values[dayOfWeek])
		}
	case given[ordinalDay]:
		d, err = calendar.FromOrdinal(year, values[ordinalDay])
	case given[dayOfYear]:
		d, err = calendar.FromOrdinal(year, values[dayOfYear])
	case given[dayOfQuarter]:
		if !given[quarter] {
			values[quarter] = int64(base.Month+2) / 3
		}
		d, err = calendar.FromQuarter(year, values[quarter], values[dayOfQuarter])
	case given[quarter]:
		if d, err = calendar.FromQuarter(year, values[quarter], 1); err == nil && hasBase {
			d, err = dayInMonth(year, int64(d.Month+(base.Month-1)%3), int64(base.Day))
		}
	default:
		if !given[month] {
			values[month] = 1
			if hasBase {
				values[month] = int64(base.Month)
			}
		}
		switch {
		case given[day]:
			d, err = calendar.FromMonth(year, values[month], values[day])
		case hasBase:
			d, err = dayInMonth(year, values[month], int64(base.Day))
		default:
			d, err = calendar.FromMonth(year, values[month], 1)
		}
	}
	if err != nil {
		return calendar.Date{}, componentError(c.fn, "%v", err)
	}
	return d, nil
}

// dayInMonth returns the day d of a month, or its last day when it is shorter.
func dayInMonth(y, m, d int64) (calendar.Date, error) {
	first, err := calendar.FromMonth(y, m, 1)
	if err != nil {
		return first, err
	}
	first.Day = min(int(d), calendar.DaysInMonth(first.Year, first.Month))
	return first, nil
}

// clockBase returns the time of day, in nanoseconds, that the "time" or the "datetime"
// selector supplies.
func (c components) clockBase() (nanos int64, ok bool, err error) {
	for _, key := range [...]string{"time", "datetime"} {
		v, given := c.selector(key)
		if !given {
			continue
		}
		switch t := v.(type) {
		case expr.LocalTimeValue:
			if key == "time" {
				return t.Nanos, true, nil
			}
		case expr.TimeValue:
			if key == "time" {
				return t.Nanos, true, nil
			}
		case expr.LocalDateTimeValue:
			return nanosOfDay(t.T), true, nil
		case expr.DateTimeValue:
			return nanosOfDay(t.T), true, nil
		}
		return 0, false, componentError(c.fn, "%s cannot be taken from a %s", key, v.Kind())
	}
	return 0, false, nil
}

// clock returns the time of day of the map: {hour, minute, second} and the parts of the
// second. With a base time, what the map leaves out comes from it, and any part of a
// second replaces its whole fraction. Without one, a unit needs the larger one.
func (c components) clock() (h, mn, s, ns int, err error) {
	baseNanos, hasBase, err := c.clockBase()
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if !hasBase {
		for _, need := range [...]struct {
			key    string
			larger string
		}{
			{"minute", "hour"}, {"second", "minute"},
			{"millisecond", "second"}, {"microsecond", "second"}, {"nanosecond", "second"},
		} {
			if c.has(need.key) && !c.has(need.larger) {
				return 0, 0, 0, 0, componentError(c.fn, "%s requires %s", need.key, need.larger)
			}
		}
	}
	bh, bm, bs, bns := splitNanos(baseNanos)
	v := [3]int64{int64(bh), int64(bm), int64(bs)}
	for i, key := range [...]string{"hour", "minute", "second"} {
		n, given, err := c.integer(key)
		if err != nil {
			return 0, 0, 0, 0, err
		}
		if given {
			v[i] = n
		}
	}
	if err := calendar.CheckClock(v[0], v[1], v[2]); err != nil {
		return 0, 0, 0, 0, componentError(c.fn, "%v", err)
	}
	ns, given, err := c.secondFraction()
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if !given {
		ns = bns
	}
	return int(v[0]), int(v[1]), int(v[2]), ns, nil
}

// secondFraction returns the sum of the parts of a second, in nanoseconds. A part counts
// up to the next larger one that the map gives: a nanosecond goes up to 999,999,999
// alone, to 999,999 beside a millisecond and to 999 beside a microsecond.
func (c components) secondFraction() (ns int, given bool, err error) {
	limit := int64(time.Second) // of what is left of the second
	var total int64
	for _, part := range [...]struct {
		key   string
		nanos int64
	}{{"millisecond", 1_000_000}, {"microsecond", 1_000}, {"nanosecond", 1}} {
		n, ok, err := c.integer(part.key)
		if err != nil {
			return 0, false, err
		}
		if !ok {
			continue
		}
		if err := calendar.Check(part.key, n, 0, limit/part.nanos-1); err != nil {
			return 0, false, componentError(c.fn, "%v", err)
		}
		total += n * part.nanos
		limit, given = part.nanos, true
	}
	return int(total), given, nil
}

// zone returns the time zone of the "timezone" component; given is false without one.
func (c components) zone() (loc *time.Location, given bool, err error) {
	v, ok := c.m["timezone"]
	if !ok {
		return nil, false, nil
	}
	s, ok := v.(expr.StringValue)
	if !ok {
		return nil, false, componentError(c.fn, "timezone must be a String, got %s", v.Kind())
	}
	loc, err = calendar.Zone(string(s))
	if err != nil {
		return nil, false, componentError(c.fn, "%v", err)
	}
	return loc, true, nil
}

// zoneBase returns the zone of the base value that supplies the time of day, or nil.
func (c components) zoneBase() *time.Location {
	v, ok := c.selector("time")
	if !ok {
		v, _ = c.selector("datetime")
	}
	switch t := v.(type) {
	case expr.TimeValue:
		return time.FixedZone("offset", int(t.OffsetSec))
	case expr.DateTimeValue:
		return t.T.Location()
	}
	return nil
}
