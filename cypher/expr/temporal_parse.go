package expr

// temporal_parse.go — the parsers of the ISO 8601 strings that the temporal
// functions accept.
//
// The forms are those of Neo4j 5, measured (rmp #3921), with two additions: an
// offset may carry seconds, which toString() writes for historical zones, and
// localtime() accepts a lower-case leading t, as time() does. A string of any
// other form, or with a field that no calendar or clock has, is an error: a parser
// never moves a value to the next month, day or hour. Package internal/calendar
// holds the range of each field.

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/calendar"
)

// errTemporalForm reports that s is written in no form of the type kind.
func errTemporalForm(kind, s string) error {
	return fmt.Errorf("text cannot be parsed to a %s: %.64q", kind, s)
}

// textCursor reads a string from left to right.
type textCursor struct {
	s string
	i int
}

// done reports whether the whole string is read.
func (c *textCursor) done() bool { return c.i == len(c.s) }

// eat reads the byte b if it is next.
func (c *textCursor) eat(b byte) bool {
	if c.i < len(c.s) && c.s[c.i] == b {
		c.i++
		return true
	}
	return false
}

// eatLetter reads the upper-case letter b, in either case, if it is next.
func (c *textCursor) eatLetter(b byte) bool { return c.eat(b) || c.eat(b|0x20) }

// digits reads the run of digits that is next.
func (c *textCursor) digits() string {
	from := c.i
	for c.i < len(c.s) && isDigit(c.s[c.i]) {
		c.i++
	}
	return c.s[from:c.i]
}

// number reads the next digits if the whole run has from lo to hi of them; hi is
// at most 18.
func (c *textCursor) number(lo, hi int) (n int64, ok bool) {
	d := c.digits()
	return atoi(d), len(d) >= lo && len(d) <= hi
}

// fraction reads an optional decimal fraction of one to nine digits, in billionths.
// ok is false when a separator is followed by none, or by more.
func (c *textCursor) fraction() (billionths int64, given, ok bool) {
	if !c.eat('.') && !c.eat(',') {
		return 0, false, true
	}
	d := c.digits()
	if d == "" || len(d) > 9 {
		return 0, true, false
	}
	n := atoi(d)
	for i := len(d); i < 9; i++ {
		n *= 10
	}
	return n, true, true
}

// isDigit reports whether b is an ASCII digit.
func isDigit(b byte) bool { return b >= '0' && b <= '9' }

// atoi returns the value of the ASCII digits d, which fit in an int64 when the
// caller keeps them; a longer run gives a meaningless number and no panic.
func atoi(d string) int64 {
	var n int64
	for i := 0; i < len(d); i++ {
		n = n*10 + int64(d[i]-'0')
	}
	return n
}

// ParseDate parses an ISO 8601 date: a calendar, week, quarter or ordinal date.
//
//	YYYY-MM-DD  YYYYMMDD  YYYY-MM  YYYYMM  YYYY
//	YYYY-Www-D  YYYYWwwD  YYYY-Www  YYYYWww
//	YYYY-Qq-DD  YYYYQqDD  YYYY-Qq  YYYYQq
//	YYYY-DDD    YYYYDDD
//
// The forms with dashes accept one digit for the month (when a day follows), the
// day and the week. A year with a sign has one to nine digits, and what follows it
// is written with dashes. A month and a day left out are 1. It returns an error for
// another form and for a date that does not exist.
func ParseDate(s string) (DateValue, error) {
	d, form, err := parseDate(s)
	if err != nil {
		return DateValue{}, fmt.Errorf("invalid date %.64q: %w", s, err)
	}
	if !form {
		return DateValue{}, errTemporalForm("Date", s)
	}
	return DateValue(d), nil
}

// parseDate is [ParseDate]; form is false when s is written in no form of a date.
func parseDate(s string) (d calendar.Date, form bool, err error) {
	c := textCursor{s: s}
	neg := c.eat('-')
	signed := neg || c.eat('+')
	y, ok := int64(0), false
	if signed {
		y, ok = c.number(1, 9)
		if neg {
			y = -y
		}
	} else if len(s) >= 4 { // the digits that follow a year may touch it
		c = textCursor{s: s[:4]}
		y, ok = c.number(4, 4)
		c.s = s
	}
	if !ok {
		return calendar.Date{}, false, nil
	}
	if c.done() {
		d, err = calendar.FromMonth(y, 1, 1)
		return d, true, err
	}
	dash := c.eat('-')
	switch {
	case c.eat('W'):
		return parseWeek(&c, y, dash || signed)
	case c.eat('Q'):
		return parseQuarter(&c, y, dash || signed)
	case dash:
		return parseDashedDate(&c, y)
	case signed:
		return calendar.Date{}, false, nil
	}
	rest := c.digits()
	if !c.done() {
		return calendar.Date{}, false, nil
	}
	switch len(rest) {
	case 2:
		d, err = calendar.FromMonth(y, atoi(rest), 1)
	case 3:
		d, err = calendar.FromOrdinal(y, atoi(rest))
	case 4:
		d, err = calendar.FromMonth(y, atoi(rest[:2]), atoi(rest[2:]))
	default:
		return calendar.Date{}, false, nil
	}
	return d, true, err
}

// parseDashedDate parses what follows the year and a dash: MM, DDD or MM-DD.
func parseDashedDate(c *textCursor, y int64) (d calendar.Date, form bool, err error) {
	f := c.digits()
	if c.done() {
		switch len(f) {
		case 2:
			d, err = calendar.FromMonth(y, atoi(f), 1)
			return d, true, err
		case 3:
			d, err = calendar.FromOrdinal(y, atoi(f))
			return d, true, err
		}
		return calendar.Date{}, false, nil
	}
	if f == "" || len(f) > 2 || !c.eat('-') {
		return calendar.Date{}, false, nil
	}
	day, ok := c.number(1, 2)
	if !ok || !c.done() {
		return calendar.Date{}, false, nil
	}
	d, err = calendar.FromMonth(y, atoi(f), day)
	return d, true, err
}

// parseWeek parses what follows the W: ww, ww-D, or, unless
// dashed, wwD.
func parseWeek(c *textCursor, y int64, dashed bool) (d calendar.Date, form bool, err error) {
	f := c.digits()
	dow := int64(1)
	switch {
	case len(f) == 3 && !dashed && c.done():
		f, dow = f[:2], int64(f[2]-'0')
	case f == "" || len(f) > 2:
		return calendar.Date{}, false, nil
	case c.eat('-'):
		var ok bool
		if dow, ok = c.number(1, 1); !ok {
			return calendar.Date{}, false, nil
		}
	}
	if !c.done() {
		return calendar.Date{}, false, nil
	}
	w := atoi(f)
	if w == 53 && calendar.WeeksIn(y) < 53 {
		return calendar.Date{}, true, fmt.Errorf("year %d has 52 weeks", y)
	}
	d, err = calendar.FromWeek(y, w, dow)
	return d, true, err
}

// parseQuarter parses what follows the Q: q, q-DD, or, unless
// dashed, qDD.
func parseQuarter(c *textCursor, y int64, dashed bool) (d calendar.Date, form bool, err error) {
	f := c.digits()
	day := int64(1)
	switch {
	case len(f) == 3 && !dashed && c.done():
		f, day = f[:1], atoi(f[1:])
	case len(f) != 1:
		return calendar.Date{}, false, nil
	case c.eat('-'):
		var ok bool
		if day, ok = c.number(1, 2); !ok {
			return calendar.Date{}, false, nil
		}
	}
	if !c.done() {
		return calendar.Date{}, false, nil
	}
	q := atoi(f)
	if d, err = calendar.FromQuarter(y, q, day); err == nil && day > calendar.DaysInQuarter(y, q) {
		err = fmt.Errorf("quarter %d of year %d has %d days", q, y, calendar.DaysInQuarter(y, q))
	}
	return d, true, err
}

// clock is a time of day.
type clock struct{ h, m, s, ns int }

// parseClock reads a time of day from c, and leaves what follows it:
//
//	HH:MM:SS[.fraction]  HHMMSS[.fraction]  HH:MM  HHMM  HH
//
// The forms with colons accept one digit for each field.
func parseClock(c *textCursor) (t clock, form bool, err error) {
	var h, m, s, ns int64
	f := c.digits()
	ok, seconds := true, false
	switch len(f) {
	case 1, 2:
		h = atoi(f)
		if ok && c.eat(':') {
			m, ok = c.number(1, 2)
			if ok && c.eat(':') {
				s, ok = c.number(1, 2)
				seconds = true
			}
		}
	case 4:
		h, m = atoi(f[:2]), atoi(f[2:])
	case 6:
		h, m, s = atoi(f[:2]), atoi(f[2:4]), atoi(f[4:])
		seconds = true
	default:
		return clock{}, false, nil
	}
	if ok && seconds {
		ns, _, ok = c.fraction()
	}
	if !ok {
		return clock{}, false, nil
	}
	return clock{int(h), int(m), int(s), int(ns)}, true, calendar.CheckClock(h, m, s)
}

// parseOffset parses an optional zone suffix, Z or an offset; "" is UTC.
func parseOffset(s string) (offsetSec int, err error) {
	switch s {
	case "", "Z", "z":
		return 0, nil
	}
	return calendar.Offset(s)
}

// ParseLocalTime parses an ISO 8601 time of day without zone:
//
//	HH:MM:SS[.fraction]  HHMMSS[.fraction]  HH:MM  HHMM  HH
//
// with an optional leading T. The hour goes from 0 to 23, the minute and the second
// from 0 to 59, and the fraction has one to nine digits. It returns an error for
// another form and for a time that no clock shows.
func ParseLocalTime(s string) (LocalTimeValue, error) {
	c := textCursor{s: s}
	c.eatLetter('T')
	t, form, err := parseClock(&c)
	if !form || !c.done() {
		return LocalTimeValue{}, errTemporalForm("LocalTime", s)
	}
	if err != nil {
		return LocalTimeValue{}, fmt.Errorf("invalid time %.64q: %w", s, err)
	}
	return NewLocalTime(t.h, t.m, t.s, t.ns), nil
}

// ParseTime parses a time of day as [ParseLocalTime] does, followed by an optional
// zone: Z, ±HH, ±HHMM, ±HH:MM or either of the last two with seconds, from -18:00 to
// +18:00. Without a zone the time is in UTC. A zone name in brackets is an error: its
// offset depends on the date.
func ParseTime(s string) (TimeValue, error) {
	c := textCursor{s: s}
	c.eatLetter('T')
	t, form, err := parseClock(&c)
	if !form {
		return TimeValue{}, errTemporalForm("Time", s)
	}
	if err == nil && strings.HasSuffix(s, "]") {
		err = errors.New("a time without a date has no named time zone")
	}
	off := 0
	if err == nil {
		off, err = parseOffset(c.s[c.i:])
	}
	if err != nil {
		return TimeValue{}, fmt.Errorf("invalid time %.64q: %w", s, err)
	}
	return NewTime(t.h, t.m, t.s, t.ns, off), nil
}

// parseDateClock parses a date, alone or followed by T, or t, and a time of day, and
// returns what is left of s. A date alone is midnight and must be the whole string.
func parseDateClock(s string) (d calendar.Date, t clock, rest string, form bool, err error) {
	at := strings.IndexAny(s, "Tt")
	if at < 0 {
		at = len(s)
	}
	d, form, err = parseDate(s[:at])
	if !form || err != nil || at == len(s) {
		return d, clock{}, "", form, err
	}
	c := textCursor{s: s, i: at + 1}
	t, form, err = parseClock(&c)
	return d, t, s[c.i:], form, err
}

// ParseLocalDateTime parses a date in a form of [ParseDate], alone or followed by T
// and a time of day in a form of [ParseLocalTime]. A date alone is midnight. It
// returns an error for another form and for a value that does not exist.
func ParseLocalDateTime(s string) (LocalDateTimeValue, error) {
	d, t, rest, form, err := parseDateClock(s)
	if !form || rest != "" {
		return LocalDateTimeValue{}, errTemporalForm("LocalDateTime", s)
	}
	if err != nil {
		return LocalDateTimeValue{}, fmt.Errorf("invalid local date-time %.64q: %w", s, err)
	}
	return NewLocalDateTime(d.Year, d.Month, d.Day, t.h, t.m, t.s, t.ns), nil
}

// ParseDateTime parses what [ParseLocalDateTime] does and, after a time of day, an
// optional zone: an offset as in [ParseTime], a name of the time zone database in
// brackets, or both. Without a zone the value is in UTC.
//
// It returns an error for another form, for a value that does not exist, for an
// unknown zone name, and for an offset that the named zone does not have at that
// date and time. A time that a zone skips, given without an offset, moves forward by
// the length of the gap.
func ParseDateTime(s string) (DateTimeValue, error) {
	d, t, rest, form, err := parseDateClock(s)
	if !form {
		return DateTimeValue{}, errTemporalForm("DateTime", s)
	}
	loc := time.UTC
	if err == nil {
		offset, name, named := strings.Cut(rest, "[")
		var off int
		off, err = parseOffset(offset)
		switch {
		case err != nil:
		case named:
			name, form = strings.CutSuffix(name, "]")
			if !form || strings.HasPrefix(name, "+") || strings.HasPrefix(name, "-") {
				return DateTimeValue{}, errTemporalForm("DateTime", s)
			}
			if loc, err = calendar.NamedZone(name); err != nil || offset == "" {
				break
			}
			// The offset selects the instant, also in the hour that a zone repeats.
			at := NewDateTime(d.Year, d.Month, d.Day, t.h, t.m, t.s, t.ns, time.FixedZone("", off)).T.In(loc)
			if sameOffset(at, off) {
				return DateTimeValue{T: at}, nil
			}
			err = errors.New("the offset and the time zone do not match")
		default:
			loc = offsetLocation(off)
		}
	}
	if err != nil {
		return DateTimeValue{}, fmt.Errorf("invalid date-time %.96q: %w", s, err)
	}
	return NewDateTime(d.Year, d.Month, d.Day, t.h, t.m, t.s, t.ns, loc), nil
}

// offsetLocation returns a [time.Location] for the given UTC-offset seconds.
// UTC is returned for offset 0.
func offsetLocation(offsetSec int) *time.Location {
	if offsetSec == 0 {
		return time.UTC
	}
	return time.FixedZone(formatOffsetSec(offsetSec), offsetSec)
}

// Nanoseconds of the units through which the fraction of a duration component is carried.
// A month is the mean Gregorian month, 365.2425/12 days, as in openCypher.
const (
	nanosPerSecond  = int64(time.Second)
	secondsPerDay   = 86_400
	secondsPerMonth = calendar.SecondsPerMonth
)

// ParseDuration parses an ISO 8601 duration in either form:
//
//	units          P[nY][nM][nW][nD][T[nH][nM][nS]]
//	date and time  PYYYY-MM-DD[Thh:mm:ss[.fraction]]  PThh:mm:ss[.fraction]
//
// The letters may be lower case, and a sign may stand before the P and before each
// number. In the first form the units come in that order, each once, at least one, and
// at least one after a T; the last number may have a fraction of one to nine digits,
// after a point or a comma. The second form may leave out the separators, and the
// seconds or the minutes and seconds; its fields go up to month 12, day 31, hour 24,
// minute 60 and second 60. It returns an error for another form and for a duration
// whose length in seconds, a month counting as the mean Gregorian month, does not fit in
// an Int64.
func ParseDuration(s string) (DurationValue, error) {
	c := textCursor{s: s}
	neg := c.eat('-')
	if !neg {
		c.eat('+')
	}
	if !c.eatLetter('P') {
		return DurationValue{}, errTemporalForm("Duration", s)
	}
	d, form, err := parseDurationClock(c)
	if !form {
		d, form, err = parseDurationUnits(c, neg)
	} else if neg {
		d = NewDuration(-d.Months, -d.Days, -d.Seconds, -d.Nanos)
	}
	if !form {
		return DurationValue{}, errTemporalForm("Duration", s)
	}
	if err != nil {
		return DurationValue{}, fmt.Errorf("invalid duration %.64q: %w", s, err)
	}
	return d, nil
}

// parseDurationClock parses the date-and-time form of a duration after its P.
func parseDurationClock(c textCursor) (d DurationValue, form bool, err error) {
	var y, mo, day, h, m, s, ns int64
	if c.done() {
		return DurationValue{}, false, nil
	}
	ok := true
	if f := c.digits(); f != "" {
		y = atoi(f[:min(4, len(f))])
		switch {
		case len(f) == 8:
			mo, day = atoi(f[4:6]), atoi(f[6:])
		case len(f) == 4 && c.eat('-'):
			mo, ok = c.number(2, 2)
			if ok = ok && c.eat('-'); ok {
				day, ok = c.number(2, 2)
			}
		default:
			return DurationValue{}, false, nil
		}
	}
	switch {
	case !ok:
		return DurationValue{}, false, nil
	case c.done():
		return NewDuration(y*12+mo, day, 0, 0), true, checkDurationClock(mo, day, 0, 0, 0)
	case !c.eatLetter('T'):
		return DurationValue{}, false, nil
	}
	f := c.digits()
	switch len(f) {
	case 2:
		h = atoi(f)
		if c.eat(':') {
			m, ok = c.number(2, 2)
			if ok && c.eat(':') {
				if s, ok = c.number(2, 2); ok {
					ns, _, ok = c.fraction()
				}
			}
		}
	case 4:
		h, m = atoi(f[:2]), atoi(f[2:])
	case 6:
		h, m, s = atoi(f[:2]), atoi(f[2:4]), atoi(f[4:])
		ns, _, ok = c.fraction()
	default:
		ok = false
	}
	if !ok || !c.done() {
		return DurationValue{}, false, nil
	}
	return NewDuration(y*12+mo, day, h*3600+m*60+s, int32(ns)), true, checkDurationClock(mo, day, h, m, s)
}

// checkDurationClock checks the fields of the date-and-time form of a duration.
func checkDurationClock(mo, d, h, m, s int64) error {
	for _, f := range [...]struct {
		name  string
		v, hi int64
	}{{"month", mo, 12}, {"day", d, 31}, {"hour", h, 24}, {"minute", m, 60}, {"second", s, 60}} {
		if err := calendar.Check(f.name, f.v, 0, f.hi); err != nil {
			return err
		}
	}
	return nil
}

// durationUnits are the units of a duration in the order of ISO 8601. A whole
// number counts scale months, days or seconds; its fraction counts seconds of the
// unit, except that the fraction of a year counts months first.
var durationUnits = [...]struct {
	letter  byte
	inTime  bool
	field   int // of months, days, seconds
	scale   int64
	seconds int64
}{
	{'Y', false, 0, 12, 0},
	{'M', false, 0, 1, secondsPerMonth},
	{'W', false, 1, 7, 7 * secondsPerDay},
	{'D', false, 1, 1, secondsPerDay},
	{'H', true, 2, 3600, 3600},
	{'M', true, 2, 60, 60},
	{'S', true, 2, 1, 1},
}

// parseDurationUnits parses the form of a duration with units after its P; neg
// negates every number.
func parseDurationUnits(c textCursor, neg bool) (d DurationValue, form bool, err error) {
	var total [3]int64 // months, days, seconds
	var nanos int64
	inTime, last, next := false, false, 0
	for !c.done() || next == 0 {
		if !inTime && c.eatLetter('T') {
			inTime = true
		}
		negative := neg
		if c.eat('-') {
			negative = !neg
		} else {
			c.eat('+')
		}
		digits := c.digits()
		frac, fractional, ok := c.fraction()
		if last || digits == "" || !ok {
			return DurationValue{}, false, nil // a fraction ends the duration
		}
		for next < len(durationUnits) && (durationUnits[next].inTime != inTime || !c.eatLetter(durationUnits[next].letter)) {
			next++
		}
		if next == len(durationUnits) {
			return DurationValue{}, false, nil
		}
		u := &durationUnits[next]
		next++
		last = fractional
		if negative {
			digits, frac = "-"+digits, -frac
		}
		n, perr := strconv.ParseInt(digits, 10, 64)
		sum, fits := calendar.AddScaled(total[u.field], n, u.scale)
		if perr != nil || !fits {
			err = errors.New("its length in seconds does not fit in an Int64") // the form is still checked
			continue
		}
		total[u.field] = sum
		seconds := u.seconds
		if u.letter == 'Y' && fractional {
			total[0] += frac * 12 / nanosPerSecond // fits: a multiple of 12 plus less than 12
			frac, seconds = frac*12%nanosPerSecond, secondsPerMonth
		}
		nanos = frac * seconds // below 1e9 * 2,629,746
	}
	if inTime && !durationUnits[next-1].inTime {
		return DurationValue{}, false, nil // nothing follows the T
	}
	if last && next <= 4 { // the fraction of a date unit counts whole days
		perDay := secondsPerDay * nanosPerSecond
		sum, fits := calendar.AddScaled(total[1], nanos/perDay, 1)
		if !fits {
			return DurationValue{}, true, errors.New("its length in seconds does not fit in an Int64")
		}
		total[1], nanos = sum, nanos%perDay
	}
	sum, fits := calendar.AddScaled(total[2], nanos/nanosPerSecond, 1)
	if err == nil && (!fits || !calendar.DurationFits(total[0], total[1], sum)) {
		err = errors.New("its length in seconds does not fit in an Int64")
	}
	return NewDuration(total[0], total[1], sum, int32(nanos%nanosPerSecond)), true, err
}
