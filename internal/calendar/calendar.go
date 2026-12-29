// Package calendar checks the fields of dates, clock times and zones and
// converts the ISO 8601 date forms to a calendar date.
//
// It is the one place that states which field values exist, for the parsers of
// temporal strings (package cypher/expr) and for the component maps of the
// temporal functions (package cypher/funcs). It builds no Cypher value and
// knows no Cypher error.
//
// Every function is pure, except [Zone], [NamedZone] and [ZoneName], which read the time
// zone database, and is safe for concurrent use.
package calendar

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // every known zone loads on a host without a database
)

// Limits of the years, the range of the openCypher TCK and of Neo4j.
const (
	MinYear = -999_999_999
	MaxYear = 999_999_999
)

// maxOffset is the largest distance of a zone offset from UTC, in seconds.
const maxOffset = 18 * 3600

// Date is a day of the proleptic Gregorian calendar.
type Date struct{ Year, Month, Day int }

// Check returns an error naming the field when v is outside [lo, hi].
func Check(field string, v, lo, hi int64) error {
	if v < lo || v > hi {
		return fmt.Errorf("%s must be from %d to %d, got %d", field, lo, hi, v)
	}
	return nil
}

// CheckYear returns an error when no temporal value has the year y.
func CheckYear(y int64) error { return Check("year", y, MinYear, MaxYear) }

// CheckClock returns an error when a clock never shows h:m:s.
func CheckClock(h, m, s int64) error {
	if err := Check("hour", h, 0, 23); err != nil {
		return err
	}
	if err := Check("minute", m, 0, 59); err != nil {
		return err
	}
	return Check("second", s, 0, 59)
}

// DaysInMonth returns the length of the month m, in 1..12, of the year y.
func DaysInMonth(y, m int) int {
	return time.Date(y, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// FromMonth returns the day d of the month m of the year y.
func FromMonth(y, m, d int64) (Date, error) {
	if err := CheckYear(y); err != nil {
		return Date{}, err
	}
	if err := Check("month", m, 1, 12); err != nil {
		return Date{}, err
	}
	if n := DaysInMonth(int(y), int(m)); d < 1 || d > int64(n) {
		return Date{}, fmt.Errorf("day must be from 1 to %d in month %d of year %d, got %d", n, m, y, d)
	}
	return Date{int(y), int(m), int(d)}, nil
}

// FromOrdinal returns the day n of the year y.
func FromOrdinal(y, n int64) (Date, error) {
	if err := CheckYear(y); err != nil {
		return Date{}, err
	}
	days := int64(337 + DaysInMonth(int(y), 2))
	if n < 1 || n > days {
		return Date{}, fmt.Errorf("day of the year must be from 1 to %d in year %d, got %d", days, y, n)
	}
	return normalised(int(y), 1, int(n))
}

// FromWeek returns the day dow, 1 for Monday to 7 for Sunday, of the ISO week w
// of the week-year y. Week 53 of a year of 52 weeks is week 1 of the next year;
// [WeeksIn] tells the two kinds of year apart.
func FromWeek(y, w, dow int64) (Date, error) {
	if err := CheckYear(y); err != nil {
		return Date{}, err
	}
	if err := Check("week", w, 1, 53); err != nil {
		return Date{}, err
	}
	if err := Check("day of the week", dow, 1, 7); err != nil {
		return Date{}, err
	}
	jan4 := time.Date(int(y), 1, 4, 0, 0, 0, 0, time.UTC) // always in week 1
	return normalised(int(y), 1, 4-ISOWeekday(jan4)+7*int(w-1)+int(dow))
}

// WeeksIn returns the number of ISO weeks, 52 or 53, of the week-year y.
func WeeksIn(y int64) int64 {
	_, w := time.Date(int(y), 12, 28, 0, 0, 0, 0, time.UTC).ISOWeek() // always in the last week
	return int64(w)
}

// FromQuarter returns the day d of the quarter q of the year y. A d past the end
// of the quarter, up to 92, is a day of the next one; [DaysInQuarter] gives the end.
func FromQuarter(y, q, d int64) (Date, error) {
	if err := CheckYear(y); err != nil {
		return Date{}, err
	}
	if err := Check("quarter", q, 1, 4); err != nil {
		return Date{}, err
	}
	if err := Check("day of the quarter", d, 1, 92); err != nil {
		return Date{}, err
	}
	return normalised(int(y), int(q)*3-2, int(d))
}

// DaysInQuarter returns the length of the quarter q, in 1..4, of the year y.
func DaysInQuarter(y, q int64) int64 {
	m := int(q)*3 - 2
	return int64(DaysInMonth(int(y), m) + DaysInMonth(int(y), m+1) + DaysInMonth(int(y), m+2))
}

// ISOWeekday returns the day of the week of t, 1 for Monday to 7 for Sunday.
func ISOWeekday(t time.Time) int { return (int(t.Weekday())+6)%7 + 1 }

// normalised returns the date that is d days into the month m of the year y.
func normalised(y, m, d int) (Date, error) {
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	if err := CheckYear(int64(t.Year())); err != nil {
		return Date{}, err
	}
	return Date{t.Year(), int(t.Month()), t.Day()}, nil
}

// AddScaled returns a + n*scale, for a positive scale, and whether it fits in an int64.
func AddScaled(a, n, scale int64) (int64, bool) {
	p := n * scale
	if p/scale != n {
		return 0, false
	}
	sum := a + p
	return sum, (sum > a) == (p > 0)
}

// SecondsPerMonth is the length of the mean Gregorian month, 365.2425/12 days, by which
// openCypher counts the months of a duration in smaller units.
const SecondsPerMonth = 2_629_746

// DurationFits reports whether the length of a duration, with its months and days
// counted in seconds, fits in an int64: the limit that Neo4j sets.
func DurationFits(months, days, seconds int64) bool {
	total, ok := AddScaled(seconds, days, 86_400)
	if ok {
		_, ok = AddScaled(total, months, SecondsPerMonth)
	}
	return ok
}

// errOffsetForm reports a zone offset that is not written as one.
var errOffsetForm = errors.New("an offset is written ±HH, ±HHMM, ±HH:MM, ±HHMMSS or ±HH:MM:SS")

// Offset parses a zone offset and returns it in seconds east of UTC.
func Offset(s string) (int, error) {
	if s == "" || s[0] != '+' && s[0] != '-' {
		return 0, errOffsetForm
	}
	rest := s[1:]
	if strings.IndexByte(rest, ':') >= 0 { // ±HH:MM or ±HH:MM:SS
		if len(rest) != 5 && len(rest) != 8 || rest[2] != ':' || len(rest) == 8 && rest[5] != ':' {
			return 0, errOffsetForm
		}
		rest = strings.ReplaceAll(rest, ":", "")
	}
	var f [3]int64 // hour, minute, second
	if n := len(rest); n != 2 && n != 4 && n != 6 {
		return 0, errOffsetForm
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return 0, errOffsetForm
		}
		f[i/2] = f[i/2]*10 + int64(rest[i]-'0')
	}
	if err := Check("offset minute", f[1], 0, 59); err != nil {
		return 0, err
	}
	if err := Check("offset second", f[2], 0, 59); err != nil {
		return 0, err
	}
	total := int(f[0]*3600 + f[1]*60 + f[2])
	if total > maxOffset {
		return 0, errors.New("offset must be from -18:00 to +18:00")
	}
	if s[0] == '-' {
		total = -total
	}
	return total, nil
}

// zones holds each zone that was loaded, by its name in [zoneList], which bounds it. A
// zone takes some kilobytes, and every date-time holds its zone: a list of a million
// date-times in one zone would hold it a million times (rmp #4123).
var zones sync.Map // map[string]*time.Location

// NamedZone returns the time zone called name, in any case: Z, UTC, UT or a name of
// the time zone database, in which a space stands for an underscore. The data comes from
// the file that ZONEINFO names, from the system, or from the copy that the import of
// time/tzdata puts in the program, in this order.
func NamedZone(name string) (*time.Location, error) {
	lower := strings.ToLower(strings.ReplaceAll(name, " ", "_"))
	switch lower {
	case "z", "utc", "ut":
		return time.UTC, nil
	}
	known, ok := zoneNames()[lower]
	if !ok {
		return nil, fmt.Errorf("unknown time zone %.64q", name)
	}
	if loc, ok := zones.Load(known); ok {
		return loc.(*time.Location), nil //nolint:forcetypeassert // only *time.Location is stored
	}
	loc, err := time.LoadLocation(known)
	if err != nil {
		return nil, fmt.Errorf("time zone %q: %w", known, err)
	}
	shared, _ := zones.LoadOrStore(known, loc)
	return shared.(*time.Location), nil //nolint:forcetypeassert // only *time.Location is stored
}

// ZoneName returns the name of the zone of t in the time zone database, and "" when t is
// in UTC, in [time.Local] or at a fixed offset. It is the one rule by which a date-time
// has a named zone: its text, its stored form and its Bolt form all follow it, so none
// of them loses a zone that another keeps.
//
// A name with "/" is a zone, known to this program or not. A name without one (CET,
// Japan) is a zone when it is known and its offset changes over time; a [time.FixedZone]
// may carry any name, also one of a zone whose offset is another, and is then an offset.
// The names of UTC in the database (GMT, Zulu) are the exception, as such a location is
// that zone whoever made it. UTC itself is what a value without a zone has, and no name.
func ZoneName(t time.Time) string {
	name := t.Location().String()
	switch name {
	case "", "UTC", "Local":
		return ""
	}
	start, end := t.ZoneBounds()
	fixed := start.IsZero() && end.IsZero()
	if !strings.Contains(name, "/") {
		if fixed {
			switch name {
			case "GMT", "GMT0", "Greenwich", "UCT", "Universal", "Zulu":
				if _, offset := t.Zone(); offset == 0 {
					return name
				}
			}
			return ""
		}
		if zoneNames()[strings.ToLower(name)] != name {
			return ""
		}
		return name
	}
	if fixed && !strings.HasPrefix(name, "Etc/") {
		if loc, err := NamedZone(name); err == nil {
			_, have := t.Zone()
			if _, want := t.In(loc).Zone(); have != want {
				return ""
			}
		}
	}
	return name
}

// Zone returns the time zone that the "timezone" component s names: an offset ±HH:MM or
// ±HH:MM:SS, one of these after UTC, GMT or UT, or a name as in [NamedZone].
func Zone(s string) (*time.Location, error) {
	i := strings.IndexAny(s, "+-")
	if i < 0 {
		return NamedZone(s)
	}
	prefix, name := strings.ToUpper(s[:i]), s
	switch prefix {
	case "":
	case "UTC", "GMT", "UT":
		name = prefix + s[i:]
	default: // Etc/GMT+5, America/Port-au-Prince
		return NamedZone(s)
	}
	off, err := Offset(s[i:])
	if err == nil && !strings.Contains(s[i:], ":") {
		err = errors.New("the offset is written ±HH:MM or ±HH:MM:SS")
	}
	if err != nil {
		return nil, fmt.Errorf("time zone %.64q: %w", s, err)
	}
	if off == 0 {
		return time.UTC, nil
	}
	return time.FixedZone(name, off), nil
}
