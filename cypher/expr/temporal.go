// temporal.go — openCypher temporal value kinds.
//
// This file introduces six new [Value] kinds backed by Go time primitives:
//
//   - [DateValue]            calendar date (year/month/day), no time, no zone.
//   - [LocalDateTimeValue]   date + time, no zone.
//   - [DateTimeValue]        date + time + zone.
//   - [LocalTimeValue]       time-of-day, no zone.
//   - [TimeValue]            time-of-day + zone offset.
//   - [DurationValue]        ISO-8601 duration: (months, days, seconds, nanos).
//
// # Semantics
//
// The semantics follow openCypher 9 §3.4 (Temporal values). Comparison and
// equality use three-valued logic — values of mixed kinds compare to NULL,
// matching numeric comparisons across non-promotable types. Arithmetic is
// implemented in [evalArith] (eval.go) via the helpers exposed here.
//
// Duration carries four independent components (months, days, seconds, nanos)
// because months and days do not reduce to fixed seconds (calendar arithmetic
// must apply them step by step). Comparison between two durations is only
// defined for component-wise equality; ordering on Duration is undefined per
// openCypher and we model it via hash to keep [Compare] total.
//
// # Concurrency
//
// All temporal Value implementations are immutable after construction.

package expr

import (
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/calendar"
)

// ─────────────────────────────────────────────────────────────────────────────
// Kind extensions
// ─────────────────────────────────────────────────────────────────────────────

// Temporal kind tags. These are appended to the [Kind] enumeration after the
// existing graph kinds; ordering for [Compare] is documented in
// [kindOrder].
const (
	// KindDate identifies a calendar date (year/month/day).
	KindDate Kind = iota + 16
	// KindLocalDateTime identifies a naive date-time (no zone).
	KindLocalDateTime
	// KindDateTime identifies a zoned date-time.
	KindDateTime
	// KindLocalTime identifies a naive time-of-day.
	KindLocalTime
	// KindTime identifies a zoned time-of-day.
	KindTime
	// KindDuration identifies an ISO-8601 duration.
	KindDuration
)

// temporalKindLabel returns a human-readable label for temporal kinds. It is
// invoked by [Kind.String] for tags >= [KindDate].
func temporalKindLabel(k Kind) string {
	switch k {
	case KindDate:
		return "Date"
	case KindLocalDateTime:
		return "LocalDateTime"
	case KindDateTime:
		return "DateTime"
	case KindLocalTime:
		return "LocalTime"
	case KindTime:
		return "Time"
	case KindDuration:
		return "Duration"
	default:
		return fmt.Sprintf("Kind(%d)", uint8(k))
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// DateValue
// ─────────────────────────────────────────────────────────────────────────────

// DateValue is a calendar date (year/month/day) with no time-of-day and no
// time zone. The zero value (0001-01-01) is the proleptic Gregorian epoch
// matching Go's [time.Time] zero.
type DateValue struct {
	// Year is the Gregorian year.
	Year int
	// Month is 1–12.
	Month int
	// Day is 1–31, bounded by the days in Month.
	Day int
}

// NewDate constructs a [DateValue] from y/m/d, normalising overflow via
// [time.Date] semantics (e.g. month 13 wraps to next year). It is used
// internally by date arithmetic, where normalisation is intended; [ParseDate]
// rejects out-of-range components instead of wrapping them.
func NewDate(y, m, d int) DateValue {
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	return DateValue{Year: t.Year(), Month: int(t.Month()), Day: t.Day()}
}

// DateFromTime builds a DateValue from the calendar date of t (in t's own
// location).
func DateFromTime(t time.Time) DateValue {
	return DateValue{Year: t.Year(), Month: int(t.Month()), Day: t.Day()}
}

// ToTime returns the DateValue as a [time.Time] anchored at 00:00:00 UTC.
func (v DateValue) ToTime() time.Time {
	return time.Date(v.Year, time.Month(v.Month), v.Day, 0, 0, 0, 0, time.UTC)
}

// Kind implements [Value].
func (v DateValue) Kind() Kind { return KindDate }

// Hash implements [Value].
func (v DateValue) Hash() uint64 {
	h := uint64(v.Year)*131_071 + uint64(v.Month)*257 + uint64(v.Day)
	return h ^ (h >> 32)
}

// String renders the date in ISO-8601 form. Four-digit years use the
// plain calendar form YYYY-MM-DD; years outside that range use the
// ISO-8601 expanded form with an explicit sign — +YYYYY for years beyond
// 9999 and -YYYY for negative years. The sign matters: a five-digit year
// emitted without the leading '+' (e.g. "10000-01-01") matches none of
// [ParseDate]'s forms and would round-trip as a plain string rather than
// a Date, so String stays the exact inverse of ParseDate across the
// whole year domain (rmp #1658).
func (v DateValue) String() string {
	switch {
	case v.Year > 9999:
		return fmt.Sprintf("+%d-%02d-%02d", v.Year, v.Month, v.Day)
	case v.Year < 0:
		return fmt.Sprintf("-%04d-%02d-%02d", -v.Year, v.Month, v.Day)
	default:
		return fmt.Sprintf("%04d-%02d-%02d", v.Year, v.Month, v.Day)
	}
}

// Equal implements [Value] with 3VL semantics.
func (v DateValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	o, ok := other.(DateValue)
	return BoolValue(ok && v == o)
}

// ─────────────────────────────────────────────────────────────────────────────
// LocalDateTimeValue
// ─────────────────────────────────────────────────────────────────────────────

// LocalDateTimeValue is a date + time with no zone. Internally stored as
// [time.Time] in UTC; the UTC interpretation is a sentinel, not a real zone.
type LocalDateTimeValue struct {
	// T carries date and time components. The location is always set to UTC
	// for canonical storage; callers must not interpret it as a real offset.
	T time.Time
}

// NewLocalDateTime constructs a LocalDateTimeValue from components.
func NewLocalDateTime(y, mo, d, h, mi, s, ns int) LocalDateTimeValue {
	return LocalDateTimeValue{T: time.Date(y, time.Month(mo), d, h, mi, s, ns, time.UTC)}
}

// Kind implements [Value].
func (v LocalDateTimeValue) Kind() Kind { return KindLocalDateTime }

// Hash implements [Value].
func (v LocalDateTimeValue) Hash() uint64 {
	n := v.T.UnixNano()
	return uint64(n) ^ (uint64(n) >> 32)
}

// String renders ISO-8601 yyyy-mm-ddThh:mm:ss[.frac] with no zone suffix.
func (v LocalDateTimeValue) String() string { return formatLocalDateTime(v.T) }

// Equal implements [Value] with 3VL semantics. Two LocalDateTimeValues are
// equal iff their components are identical to the nanosecond.
func (v LocalDateTimeValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	o, ok := other.(LocalDateTimeValue)
	return BoolValue(ok && v.T.Equal(o.T))
}

// ─────────────────────────────────────────────────────────────────────────────
// DateTimeValue
// ─────────────────────────────────────────────────────────────────────────────

// DateTimeValue is a date + time + zone.
type DateTimeValue struct {
	// T carries date, time, and offset.
	T time.Time
}

// NewDateTime constructs a DateTimeValue from components and a [time.Location]. A time
// that a clock change of loc skips moves forward by the length of the gap, and one that
// it repeats is the first of the two.
func NewDateTime(y, mo, d, h, mi, s, ns int, loc *time.Location) DateTimeValue {
	if loc == nil {
		loc = time.UTC
	}
	return DateTimeValue{T: wallTime(time.Date(y, time.Month(mo), d, h, mi, s, ns, time.UTC), loc)}
}

// wallTime returns the instant at which a clock in loc shows what wall, in UTC, does,
// with the rules of [NewDateTime] for the times that loc skips or repeats. time.Date
// leaves both cases open.
func wallTime(wall time.Time, loc *time.Location) time.Time {
	if loc == time.UTC {
		return wall
	}
	h, mi, s := wall.Clock()
	t := time.Date(wall.Year(), wall.Month(), wall.Day(), h, mi, s, wall.Nanosecond(), loc)
	_, off := t.Zone()
	if skipped := t.Unix() + int64(off) - wall.Unix(); skipped != 0 {
		if skipped < 0 { // before the gap: off is still the offset before it
			t = t.Add(time.Duration(-skipped) * time.Second)
		}
		return t
	}
	if start, _ := t.ZoneBounds(); !start.IsZero() {
		_, before := start.Add(-time.Second).Zone()
		if first := t.Add(time.Duration(off-before) * time.Second); first.Before(start) {
			return first
		}
	}
	return t
}

// Kind implements [Value].
func (v DateTimeValue) Kind() Kind { return KindDateTime }

// Hash implements [Value].
func (v DateTimeValue) Hash() uint64 {
	n := v.T.UnixNano()
	return uint64(n) ^ (uint64(n) >> 32)
}

// String renders ISO-8601 yyyy-mm-ddThh:mm:ss[.frac] followed by the zone
// offset (Z for UTC, +HH:MM otherwise).
func (v DateTimeValue) String() string { return formatDateTime(v.T) }

// Equal implements [Value] with 3VL semantics. Two DateTimeValues are equal
// iff they refer to the same instant; the textual zone is not considered.
func (v DateTimeValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	o, ok := other.(DateTimeValue)
	return BoolValue(ok && v.T.Equal(o.T))
}

// ─────────────────────────────────────────────────────────────────────────────
// LocalTimeValue
// ─────────────────────────────────────────────────────────────────────────────

// LocalTimeValue is a time-of-day with nanosecond precision and no zone.
type LocalTimeValue struct {
	// Nanos is the number of nanoseconds since midnight, in [0, 86_400_000_000_000).
	Nanos int64
}

// NewLocalTime constructs a LocalTimeValue from clock components.
func NewLocalTime(h, m, s, ns int) LocalTimeValue {
	total := int64(h)*int64(time.Hour) + int64(m)*int64(time.Minute) +
		int64(s)*int64(time.Second) + int64(ns)
	return LocalTimeValue{Nanos: total}
}

// Kind implements [Value].
func (v LocalTimeValue) Kind() Kind { return KindLocalTime }

// Hash implements [Value].
func (v LocalTimeValue) Hash() uint64 { return uint64(v.Nanos) ^ (uint64(v.Nanos) >> 32) }

// String renders ISO-8601 hh:mm:ss[.frac].
func (v LocalTimeValue) String() string { return formatNanosToTime(v.Nanos) }

// Equal implements [Value] with 3VL semantics.
func (v LocalTimeValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	o, ok := other.(LocalTimeValue)
	return BoolValue(ok && v.Nanos == o.Nanos)
}

// ─────────────────────────────────────────────────────────────────────────────
// TimeValue
// ─────────────────────────────────────────────────────────────────────────────

// TimeValue is a time-of-day with zone offset (seconds east of UTC).
type TimeValue struct {
	// Nanos is the number of nanoseconds since midnight, in [0, 86_400_000_000_000).
	Nanos int64
	// OffsetSec is the zone offset in seconds east of UTC. UTC is 0.
	OffsetSec int32
}

// NewTime constructs a TimeValue from clock components and a zone offset in
// seconds east of UTC.
func NewTime(h, m, s, ns, offsetSec int) TimeValue {
	total := int64(h)*int64(time.Hour) + int64(m)*int64(time.Minute) +
		int64(s)*int64(time.Second) + int64(ns)
	return TimeValue{Nanos: total, OffsetSec: int32(offsetSec)}
}

// Kind implements [Value].
func (v TimeValue) Kind() Kind { return KindTime }

// Hash implements [Value].
func (v TimeValue) Hash() uint64 {
	h := uint64(v.Nanos)*257 + uint64(int64(v.OffsetSec))
	return h ^ (h >> 32)
}

// String renders ISO-8601 hh:mm:ss[.frac] + zone offset.
func (v TimeValue) String() string {
	return formatNanosToTime(v.Nanos) + formatOffsetSec(int(v.OffsetSec))
}

// Equal implements [Value] with 3VL semantics. Two TimeValues are equal iff
// both Nanos and OffsetSec are identical (note: 12:00+00 ≠ 13:00+01:00 even
// though they refer to the same instant; this matches openCypher).
func (v TimeValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	o, ok := other.(TimeValue)
	return BoolValue(ok && v.Nanos == o.Nanos && v.OffsetSec == o.OffsetSec)
}

// ─────────────────────────────────────────────────────────────────────────────
// DurationValue
// ─────────────────────────────────────────────────────────────────────────────

// DurationValue is an ISO-8601 duration with four independent components.
// Months and days do not reduce to seconds; the executor applies them
// calendar-aware when added to a temporal value.
type DurationValue struct {
	// Months is the number of whole months (may be negative).
	Months int64
	// Days is the number of whole days (may be negative).
	Days int64
	// Seconds is the number of whole seconds (may be negative).
	Seconds int64
	// Nanos is the sub-second component in [0, 999_999_999]; the sign is
	// carried entirely by Seconds for canonical form.
	Nanos int32
}

// NewDuration normalises the components to canonical form (Nanos in
// [0, 999_999_999], sign carried by Seconds).
func NewDuration(months, days, seconds int64, nanos int32) DurationValue {
	const nanoPerSec = int32(1_000_000_000)
	// Normalise Nanos to [0, 1e9). The carry can be positive or negative.
	if nanos <= -nanoPerSec || nanos >= nanoPerSec {
		seconds += int64(nanos / nanoPerSec)
		nanos %= nanoPerSec
	}
	// Borrow when nanos is negative so Nanos lands in [0, 1e9).
	if nanos < 0 {
		nanos += nanoPerSec
		seconds--
	}
	return DurationValue{Months: months, Days: days, Seconds: seconds, Nanos: nanos}
}

// Kind implements [Value].
func (v DurationValue) Kind() Kind { return KindDuration }

// Hash implements [Value].
func (v DurationValue) Hash() uint64 {
	h := uint64(v.Months)*1_000_003 +
		uint64(v.Days)*131_071 +
		uint64(v.Seconds)*257 +
		uint64(v.Nanos)
	return h ^ (h >> 32)
}

// String renders ISO-8601 duration: P[nM][nD]T[nS]. Always emits the leading
// "P" and the "T" separator. Zero components are omitted; the all-zero
// duration renders as "PT0S".
func (v DurationValue) String() string { return formatDuration(v) }

// Equal implements [Value] with 3VL semantics. Component-wise equality.
func (v DurationValue) Equal(other Value) Value {
	if IsNull(other) {
		return Null
	}
	o, ok := other.(DurationValue)
	return BoolValue(ok && v == o)
}

// ─────────────────────────────────────────────────────────────────────────────
// Formatting helpers
// ─────────────────────────────────────────────────────────────────────────────

// formatDateHeader renders the yyyy-mm-dd part of a date-time. A year above 9999
// carries the ISO-8601 expanded-year sign (+yyyyy), exactly as [DateValue.String]
// renders it, because [ParseDate] reads more than four year digits only after a
// sign: without it a stored date-time with such a year did not parse back and
// read as a string (rmp #3185). Other years keep the four-digit rendering.
func formatDateHeader(t time.Time) string {
	if t.Year() > 9999 {
		return fmt.Sprintf("+%d-%02d-%02d", t.Year(), int(t.Month()), t.Day())
	}
	return fmt.Sprintf("%04d-%02d-%02d", t.Year(), int(t.Month()), t.Day())
}

// formatLocalDateTime renders t as ISO-8601 yyyy-mm-ddThh:mm[:ss[.frac]]
// with no zone suffix. The seconds field is elided when seconds and
// nanoseconds are both zero, matching the openCypher TCK canonical
// shortest form.
func formatLocalDateTime(t time.Time) string {
	dateHeader := formatDateHeader(t)
	timeTail := formatHMSNanos(t.Hour(), t.Minute(), t.Second(), t.Nanosecond())
	return dateHeader + "T" + timeTail
}

// formatDateTime renders t as ISO-8601 yyyy-mm-ddThh:mm[:ss[.frac]]±HH:MM
// (or "Z" for UTC). Like formatLocalDateTime, the seconds field is
// elided when seconds and nanoseconds are both zero.
func formatDateTime(t time.Time) string {
	zoneName, offset := t.Zone()
	zone := formatOffsetSec(offset)
	dateHeader := formatDateHeader(t)
	timeTail := formatHMSNanos(t.Hour(), t.Minute(), t.Second(), t.Nanosecond())
	// Append the IANA timezone name in square brackets when the location is a
	// named timezone (not a raw UTC-offset zone). Named timezones can be
	// identified by the presence of "/" in the name (IANA format) or by the
	// location name not matching the offset abbreviation pattern (e.g.
	// "UTC+1", "UTC", "GMT"). The openCypher TCK uses the format
	// "yyyy-mm-ddThh:mm:ss+hh:mm[TZ/Name]" for named-timezone datetimes.
	loc := t.Location()
	locName := loc.String()
	if locName != "UTC" && locName != "Local" && locName != "" &&
		locName != zoneName && strings.Contains(locName, "/") {
		zone = zone + "[" + locName + "]"
	}
	return dateHeader + "T" + timeTail + zone
}

// formatHMSNanos returns hh:mm or hh:mm:ss[.frac] depending on whether
// the seconds/nanoseconds components are observably non-zero. Shared
// between formatLocalDateTime, formatDateTime and (indirectly via the
// LocalTimeValue / TimeValue String methods) formatNanosToTime.
func formatHMSNanos(h, m, s, nano int) string {
	if s == 0 && nano == 0 {
		return fmt.Sprintf("%02d:%02d", h, m)
	}
	return fmt.Sprintf("%02d:%02d:%02d%s", h, m, s, formatFraction(nano))
}

// formatNanosToTime renders ns (since midnight) in the openCypher
// canonical textual form:
//
//	hh:mm                              when seconds and nanoseconds are zero
//	hh:mm:ss                           when only nanoseconds are zero
//	hh:mm:ss.frac                      otherwise (trailing zeros trimmed)
//
// The TCK uses the shortest representation that round-trips, so a
// time at the top of the hour or minute should not surface an
// explicit ":00" trailer.
func formatNanosToTime(ns int64) string {
	if ns < 0 {
		ns = 0
	}
	h := ns / int64(time.Hour)
	rem := ns % int64(time.Hour)
	m := rem / int64(time.Minute)
	rem %= int64(time.Minute)
	s := rem / int64(time.Second)
	nano := int(rem % int64(time.Second))
	if s == 0 && nano == 0 {
		return fmt.Sprintf("%02d:%02d", h, m)
	}
	frac := formatFraction(nano)
	return fmt.Sprintf("%02d:%02d:%02d%s", h, m, s, frac)
}

// formatFraction returns ".nnnnnnnnn" with trailing zeros trimmed, or "" when
// nanos is zero.
func formatFraction(nanos int) string {
	if nanos == 0 {
		return ""
	}
	s := fmt.Sprintf(".%09d", nanos)
	return strings.TrimRight(s, "0")
}

// formatOffsetSec renders an offset in seconds as "Z" (when zero) or "±HH:MM".
func formatOffsetSec(secs int) string {
	if secs == 0 {
		return "Z"
	}
	sign := "+"
	if secs < 0 {
		sign = "-"
		secs = -secs
	}
	// Some IANA zones carry historical sub-minute offsets (e.g.
	// Europe/Stockholm before 1900 used +00:53:28). Append the seconds
	// component only when it is non-zero so the common minute-aligned
	// form `+HH:MM` is preserved for modern data.
	h := secs / 3600
	m := (secs % 3600) / 60
	s := secs % 60
	if s != 0 {
		return fmt.Sprintf("%s%02d:%02d:%02d", sign, h, m, s)
	}
	return fmt.Sprintf("%s%02d:%02d", sign, h, m)
}

// formatDuration renders a [DurationValue] in canonical ISO-8601 form.
//
// The textual form follows openCypher §3.4.4: years and months are emitted as
// distinct components, days separately, and the time portion as H/M/S
// sub-components. Zero components are omitted; the all-zero duration renders
// as "PT0S". Sub-second precision (Nanos) is folded into the seconds
// component as a decimal fraction.
//
// Sequential ISO-8601 component emission; the branches are flat and uniform — splitting hides the layout.
func formatDuration(d DurationValue) string {
	if d.Months == 0 && d.Days == 0 && d.Seconds == 0 && d.Nanos == 0 {
		return "PT0S"
	}
	var b strings.Builder
	b.WriteByte('P')
	if d.Months != 0 {
		years := d.Months / 12
		months := d.Months % 12
		if years != 0 {
			b.WriteString(strconv.FormatInt(years, 10))
			b.WriteByte('Y')
		}
		if months != 0 {
			b.WriteString(strconv.FormatInt(months, 10))
			b.WriteByte('M')
		}
	}
	if d.Days != 0 {
		b.WriteString(strconv.FormatInt(d.Days, 10))
		b.WriteByte('D')
	}
	if d.Seconds != 0 || d.Nanos != 0 {
		b.WriteByte('T')
		// Decompose (Seconds, Nanos) into H/M/S/nanos without forming an
		// intermediate total-nanoseconds value: that would overflow int64
		// for spans larger than ±292 years (durations beyond ~9.2e18 ns),
		// even though the canonical (Seconds, Nanos) representation can
		// hold the full ±10^9-year range exercised by openCypher's
		// extreme-duration scenarios.
		//
		// The magnitude is unsigned: negating math.MinInt64 seconds in int64
		// overflows (rmp #3775, as rmp #3770 in graph/lpg/value), while its
		// uint64 magnitude, 2^63, is exact.
		secs := uint64(d.Seconds)
		nanos := int64(d.Nanos)
		negative := d.Seconds < 0 || (d.Seconds == 0 && nanos < 0)
		if negative {
			// Form the magnitude on the seconds axis and re-borrow nanos
			// so the residual nanos stays in [0, 1e9). Canonical input
			// already has nanos in [0, 1e9) for non-negative values; for
			// negative seconds we mirror that constraint on the magnitude.
			secs = -secs
			if nanos > 0 {
				secs--
				nanos = 1_000_000_000 - nanos
			} else {
				nanos = -nanos
			}
		}
		hours := secs / 3600
		secs -= hours * 3600
		minutes := secs / 60
		secs -= minutes * 60
		sWhole := secs
		sFrac := nanos
		sign := ""
		if negative {
			sign = "-"
		}
		if hours != 0 {
			b.WriteString(sign)
			b.WriteString(strconv.FormatUint(hours, 10))
			b.WriteByte('H')
		}
		if minutes != 0 {
			b.WriteString(sign)
			b.WriteString(strconv.FormatUint(minutes, 10))
			b.WriteByte('M')
		}
		if sWhole != 0 || sFrac != 0 || (hours == 0 && minutes == 0) {
			b.WriteString(sign)
			b.WriteString(strconv.FormatUint(sWhole, 10))
			if sFrac != 0 {
				fracStr := fmt.Sprintf(".%09d", sFrac)
				fracStr = strings.TrimRight(fracStr, "0")
				b.WriteString(fracStr)
			}
			b.WriteByte('S')
		}
	}
	return b.String()
}

// ─────────────────────────────────────────────────────────────────────────────
// Arithmetic primitives (used by evalArith)
// ─────────────────────────────────────────────────────────────────────────────

// Supported calendar-year range of a temporal arithmetic result: the
// ±999,999,999-year span the openCypher TCK exercises.
const (
	minTemporalYear = -999_999_999
	maxTemporalYear = 999_999_999
)

// maxTemporalDayShift bounds a day shift before it reaches [time.Time]: the
// whole supported year range spans fewer days (about 7.3e11), so a larger
// shift from an in-range instant always leaves the range, and a bounded one
// never overflows time.Time's internal seconds counter.
const maxTemporalDayShift = int64(1_000_000_000_000)

// maxTemporalSecondShift is [maxTemporalDayShift] expressed in seconds.
const maxTemporalSecondShift = maxTemporalDayShift * 86_400

// errTemporalOverflow returns the ArithmeticOverflow error raised when
// temporal ± duration arithmetic leaves the supported range.
func errTemporalOverflow(kind string) error {
	return &EvalError{Msg: "ArithmeticOverflow: " + kind + " and duration arithmetic result is out of range"}
}

// temporalYearInRange reports whether y is a supported calendar year.
func temporalYearInRange(y int64) bool {
	return y >= minTemporalYear && y <= maxTemporalYear
}

// negateDurationChecked returns -d and false when a component of d is
// math.MinInt64, whose negation is not representable.
func negateDurationChecked(d DurationValue) (DurationValue, bool) {
	if d.Months == math.MinInt64 || d.Days == math.MinInt64 || d.Seconds == math.MinInt64 {
		return DurationValue{}, false
	}
	return NewDuration(-d.Months, -d.Days, -d.Seconds, -d.Nanos), true
}

// addMonthsDaysChecked applies the month and day components of a duration to
// t on its wall clock, in that order. A day the resulting month does not have
// becomes the last day of that month before the days are added (CIP2015-08-06
// date-time: "non-existing dates are truncated to the nearest existing date").
// Each step must land in the supported year range: the months-to-years carry is
// computed in checked integer arithmetic before t is touched, and the day
// shift is bounded so that time.Time cannot wrap. With both components zero t is
// returned as it is, so an ambiguous wall clock keeps its offset.
func addMonthsDaysChecked(t time.Time, months, days int64) (time.Time, bool) {
	if months == 0 && days == 0 {
		return t, true
	}
	year, month, day := t.Date()
	if months != 0 {
		base := int64(year)*12 + int64(month) - 1
		if months > 0 && base > math.MaxInt64-months || months < 0 && base < math.MinInt64-months {
			return t, false
		}
		y, m := (base+months)/12, (base+months)%12
		if m < 0 {
			y, m = y-1, m+12
		}
		if !temporalYearInRange(y) {
			return t, false
		}
		year, month = int(y), time.Month(m+1)
		// Day 0 of the following month is the last day of this one.
		day = min(day, time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day())
	}
	if days < -maxTemporalDayShift || days > maxTemporalDayShift {
		return t, false
	}
	h, mn, s := t.Clock()
	wall := time.Date(year, month, day+int(days), h, mn, s, t.Nanosecond(), time.UTC)
	_, off := t.Zone()
	if same := wall.Add(-time.Duration(off) * time.Second).In(t.Location()); sameOffset(same, off) {
		t = same // also in the hour that the zone repeats
	} else {
		t = wallTime(wall, t.Location())
	}
	return t, temporalYearInRange(int64(t.Year()))
}

// sameOffset reports whether t is off seconds east of UTC.
func sameOffset(t time.Time, off int) bool {
	_, o := t.Zone()
	return o == off
}

// addSecondsChecked adds seconds and nanos to t as an absolute shift, the
// result [time.Time.Add] gives, without the int64-nanosecond accumulation of
// a time.Duration. The result keeps t's location and must land in the
// supported year range.
func addSecondsChecked(t time.Time, seconds int64, nanos int32) (time.Time, bool) {
	if seconds == 0 && nanos == 0 {
		return t, true
	}
	if seconds < -maxTemporalSecondShift || seconds > maxTemporalSecondShift {
		return t, false
	}
	t = time.Unix(t.Unix()+seconds, int64(t.Nanosecond())+int64(nanos)).In(t.Location())
	return t, temporalYearInRange(int64(t.Year()))
}

// truncatedDayShift returns the whole days in seconds+nanos/1e9, truncated
// toward zero, without forming the nanosecond total (which overflows int64
// beyond about 292 years). nanos is in [0, 1e9), so a negative total with a
// non-zero nanos part is one second short of seconds in magnitude.
func truncatedDayShift(seconds int64, nanos int32) int64 {
	if seconds >= 0 {
		return seconds / 86_400
	}
	if nanos > 0 {
		return -((-(seconds + 1)) / 86_400)
	}
	if seconds == math.MinInt64 {
		return seconds / 86_400
	}
	return -((-seconds) / 86_400)
}

// timeOfDayShift returns the nanosecond shift d applies to a time of day,
// reduced modulo 24 hours: months and days are ignored, and the seconds are
// reduced before scaling so the shift never overflows.
func timeOfDayShift(d DurationValue) int64 {
	return (d.Seconds%86_400)*1_000_000_000 + int64(d.Nanos)
}

// wrapTimeOfDay returns (nanos + shift) modulo 24 hours, in [0, 24h).
func wrapTimeOfDay(nanos, shift int64) int64 {
	const dayNs = int64(86_400) * 1_000_000_000
	total := (nanos + shift) % dayNs
	if total < 0 {
		total += dayNs
	}
	return total
}

// addDurationToDateChecked adds d to dv with calendar-aware rules: months are
// applied first (clamping to month-end), then days, then the sub-day
// components as whole days truncated toward zero (Date has no sub-day
// component). It reports false when a step leaves the supported range.
func addDurationToDateChecked(dv DateValue, d DurationValue) (DateValue, bool) {
	t, ok := addMonthsDaysChecked(time.Date(dv.Year, time.Month(dv.Month), dv.Day, 0, 0, 0, 0, time.UTC), d.Months, d.Days)
	if !ok {
		return DateValue{}, false
	}
	if d.Seconds != 0 || d.Nanos != 0 {
		// In UTC a whole-day shift equals AddDate on the day component.
		if t, ok = addMonthsDaysChecked(t, 0, truncatedDayShift(d.Seconds, d.Nanos)); !ok {
			return DateValue{}, false
		}
	}
	return DateFromTime(t), true
}

// addDurationToInstantChecked adds d to t: months → days on the wall clock,
// then seconds → nanos as an absolute shift. It reports false when a step
// leaves the supported range.
func addDurationToInstantChecked(t time.Time, d DurationValue) (time.Time, bool) {
	t, ok := addMonthsDaysChecked(t, d.Months, d.Days)
	if !ok {
		return t, false
	}
	return addSecondsChecked(t, d.Seconds, d.Nanos)
}

// AddDurationToDate adds d to dv with calendar-aware rules: months are applied
// first (clamping to month-end), then days, then sub-day components are
// truncated to whole days (Date has no sub-day component). When a step leaves
// the supported year range (±999,999,999) it returns the zero DateValue; the
// Cypher evaluator reports that case as an ArithmeticOverflow error.
func AddDurationToDate(dv DateValue, d DurationValue) DateValue {
	r, _ := addDurationToDateChecked(dv, d) // overflow yields the documented zero value
	return r
}

// SubDurationFromDate is the inverse of [AddDurationToDate], with the same
// overflow contract.
func SubDurationFromDate(dv DateValue, d DurationValue) DateValue {
	n, ok := negateDurationChecked(d)
	if !ok {
		return DateValue{}
	}
	return AddDurationToDate(dv, n)
}

// AddDurationToLocalDateTime adds d to v: months → days → seconds → nanos.
// When a step leaves the supported year range (±999,999,999) it returns the
// zero LocalDateTimeValue; the Cypher evaluator reports that case as an
// ArithmeticOverflow error.
func AddDurationToLocalDateTime(v LocalDateTimeValue, d DurationValue) LocalDateTimeValue {
	t, ok := addDurationToInstantChecked(v.T, d)
	if !ok {
		return LocalDateTimeValue{}
	}
	return LocalDateTimeValue{T: t}
}

// SubDurationFromLocalDateTime is the inverse of [AddDurationToLocalDateTime],
// with the same overflow contract.
func SubDurationFromLocalDateTime(v LocalDateTimeValue, d DurationValue) LocalDateTimeValue {
	n, ok := negateDurationChecked(d)
	if !ok {
		return LocalDateTimeValue{}
	}
	return AddDurationToLocalDateTime(v, n)
}

// AddDurationToDateTime adds d to v, preserving v's zone. When a step leaves
// the supported year range (±999,999,999) it returns the zero DateTimeValue;
// the Cypher evaluator reports that case as an ArithmeticOverflow error.
func AddDurationToDateTime(v DateTimeValue, d DurationValue) DateTimeValue {
	t, ok := addDurationToInstantChecked(v.T, d)
	if !ok {
		return DateTimeValue{}
	}
	return DateTimeValue{T: t}
}

// SubDurationFromDateTime is the inverse of [AddDurationToDateTime], with the
// same overflow contract.
func SubDurationFromDateTime(v DateTimeValue, d DurationValue) DateTimeValue {
	n, ok := negateDurationChecked(d)
	if !ok {
		return DateTimeValue{}
	}
	return AddDurationToDateTime(v, n)
}

// AddDurationToLocalTime wraps modulo 24h. It never overflows: months and
// days are ignored and the seconds are reduced modulo 24h first.
func AddDurationToLocalTime(v LocalTimeValue, d DurationValue) LocalTimeValue {
	return LocalTimeValue{Nanos: wrapTimeOfDay(v.Nanos, timeOfDayShift(d))}
}

// SubDurationFromLocalTime is the inverse of [AddDurationToLocalTime].
func SubDurationFromLocalTime(v LocalTimeValue, d DurationValue) LocalTimeValue {
	return LocalTimeValue{Nanos: wrapTimeOfDay(v.Nanos, -timeOfDayShift(d))}
}

// AddDurationToTime wraps modulo 24h, preserving zone offset.
func AddDurationToTime(v TimeValue, d DurationValue) TimeValue {
	return TimeValue{Nanos: wrapTimeOfDay(v.Nanos, timeOfDayShift(d)), OffsetSec: v.OffsetSec}
}

// SubDurationFromTime is the inverse of [AddDurationToTime].
func SubDurationFromTime(v TimeValue, d DurationValue) TimeValue {
	return TimeValue{Nanos: wrapTimeOfDay(v.Nanos, -timeOfDayShift(d)), OffsetSec: v.OffsetSec}
}

// temporalPlusDuration returns t + d (or t - d when sub is set) for the
// temporal kinds that accept a duration, reporting an ArithmeticOverflow
// error when the result leaves the supported range. ok is false when t is
// not such a kind.
func temporalPlusDuration(t Value, d DurationValue, sub bool) (v Value, ok bool, err error) {
	if sub {
		switch t.(type) {
		case DateValue, LocalDateTimeValue, DateTimeValue:
			n, nok := negateDurationChecked(d)
			if !nok {
				return Null, true, errTemporalOverflow(t.Kind().String())
			}
			d = n
		}
	}
	switch tv := t.(type) {
	case DateValue:
		r, rok := addDurationToDateChecked(tv, d)
		if !rok {
			return Null, true, errTemporalOverflow(t.Kind().String())
		}
		return r, true, nil
	case LocalDateTimeValue:
		r, rok := addDurationToInstantChecked(tv.T, d)
		if !rok {
			return Null, true, errTemporalOverflow(t.Kind().String())
		}
		return LocalDateTimeValue{T: r}, true, nil
	case DateTimeValue:
		r, rok := addDurationToInstantChecked(tv.T, d)
		if !rok {
			return Null, true, errTemporalOverflow(t.Kind().String())
		}
		return DateTimeValue{T: r}, true, nil
	case LocalTimeValue:
		if sub {
			return SubDurationFromLocalTime(tv, d), true, nil
		}
		return AddDurationToLocalTime(tv, d), true, nil
	case TimeValue:
		if sub {
			return SubDurationFromTime(tv, d), true, nil
		}
		return AddDurationToTime(tv, d), true, nil
	}
	return Null, false, nil
}

// Errors of the arithmetic of durations (rmp #3929).
var (
	errDurationOverflow = &EvalError{Msg: "ArithmeticOverflow: duration arithmetic result is out of range"}
	errDurationByZero   = &EvalError{Msg: "ArithmeticError: / by zero"}
)

// checkedDuration returns the result of an operation of [evalTemporalArith]: d, or an
// overflow when the operation did not fit or d is longer than duration() accepts.
func checkedDuration(d DurationValue, ok bool) (Value, bool, error) {
	if !ok || !calendar.DurationFits(d.Months, d.Days, d.Seconds) {
		return Null, true, errDurationOverflow
	}
	return d, true, nil
}

// addDurationsChecked returns a + b, or a - b with sub, and whether every component fits.
func addDurationsChecked(a, b DurationValue, sub bool) (DurationValue, bool) {
	if sub {
		n, ok := negateDurationChecked(b)
		if !ok {
			return DurationValue{}, false
		}
		b = n
	}
	nanos := int64(a.Nanos) + int64(b.Nanos)
	months, ok1 := calendar.AddScaled(a.Months, b.Months, 1)
	days, ok2 := calendar.AddScaled(a.Days, b.Days, 1)
	seconds, ok3 := calendar.AddScaled(a.Seconds, b.Seconds, 1)
	seconds, ok4 := calendar.AddScaled(seconds, nanos/nanosPerSecond, 1)
	return NewDuration(months, days, seconds, int32(nanos%nanosPerSecond)), ok1 && ok2 && ok3 && ok4
}

// mulDurationChecked returns d times k and whether every component fits.
func mulDurationChecked(d DurationValue, k int64) (DurationValue, bool) {
	small := func(v int64) bool { return v == int64(int32(v)) }
	if small(d.Months) && small(d.Days) && small(d.Seconds) && small(k) {
		return MulDuration(d, k), true // no product reaches 1<<62
	}
	return scaleDuration(d, new(big.Rat).SetInt64(k))
}

// mulDurationFloatChecked returns d times k and whether that is a duration: it is none
// when k is infinite or NaN.
func mulDurationFloatChecked(d DurationValue, k float64) (DurationValue, bool) {
	r, ok := decimalFactor(k)
	if !ok || math.IsInf(k, 0) {
		return DurationValue{}, false
	}
	return scaleDuration(d, r)
}

// AddDurations returns a new Duration that is the sum of a and b.
func AddDurations(a, b DurationValue) DurationValue {
	return NewDuration(a.Months+b.Months, a.Days+b.Days, a.Seconds+b.Seconds, a.Nanos+b.Nanos)
}

// SubDurations returns a-b.
func SubDurations(a, b DurationValue) DurationValue {
	return AddDurations(a, NegateDuration(b))
}

// NegateDuration returns -d.
func NegateDuration(d DurationValue) DurationValue {
	return NewDuration(-d.Months, -d.Days, -d.Seconds, -d.Nanos)
}

// MulDuration scales d by an integer factor. The product is exact when its months,
// days and seconds fit in an int64.
func MulDuration(d DurationValue, k int64) DurationValue {
	// nanos * k can exceed an int64: split k, so that both products stay small.
	const giga = int64(time.Second)
	high, low := k/giga, k%giga
	sub := int64(d.Nanos) * low // below 1e18
	return NewDuration(d.Months*k, d.Days*k, d.Seconds*k+int64(d.Nanos)*high+sub/giga, int32(sub%giga))
}

// MulDurationFloat scales d by a floating-point factor. The fraction of a month
// becomes days, and that of a day seconds, a month being the mean Gregorian month of
// [ParseDuration]. The fraction of a nanosecond is dropped, as the openCypher TCK
// expects: duration({nanoseconds: 1}) * 0.5 is zero.
//
// The factor counts as the decimal number that it prints as, and the result is exact
// for it. It is the zero duration for NaN, and a component that does not fit in an
// int64 becomes the nearest one that does.
func MulDurationFloat(d DurationValue, k float64) DurationValue {
	r, ok := decimalFactor(k)
	if !ok {
		return DurationValue{}
	}
	p, _ := scaleDuration(d, r)
	return p
}

// DivDurationFloat divides d by k, with the fractions carried and the number read as
// [MulDurationFloat] does, so [MulDuration] by a whole k and then a division by k gives
// d. It returns the zero duration when k is zero.
func DivDurationFloat(d DurationValue, k float64) DurationValue {
	r, ok := decimalFactor(k)
	if !ok || r.Sign() == 0 {
		return DurationValue{}
	}
	q, _ := scaleDuration(d, r.Inv(r))
	return q
}

// decimalFactor returns the shortest decimal number that reads as k, exactly. An
// infinite k counts as the largest finite one; ok is false for NaN.
func decimalFactor(k float64) (r *big.Rat, ok bool) {
	if math.IsNaN(k) {
		return nil, false
	}
	k = max(-math.MaxFloat64, min(math.MaxFloat64, k))
	return new(big.Rat).SetString(strconv.FormatFloat(k, 'g', -1, 64))
}

// scaleDuration returns d times r in whole numbers, truncated to the nanosecond. ok is
// false when a component does not fit in an int64; it is then the nearest that does.
func scaleDuration(d DurationValue, r *big.Rat) (p DurationValue, ok bool) {
	const nanosPerDay, nanosPerMonth = secondsPerDay * nanosPerSecond, secondsPerMonth * nanosPerSecond
	num, den := r.Num(), r.Denom()
	// split divides v by den*per and returns the quotient and the rest.
	split := func(v *big.Int, per int64) (q, rest *big.Int) {
		return new(big.Int).QuoRem(v, new(big.Int).Mul(den, big.NewInt(per)), new(big.Int))
	}
	scaled := func(v, per int64) *big.Int {
		n := big.NewInt(v)
		return n.Mul(n, big.NewInt(per)).Mul(n, num)
	}
	// Each value is in units of 1/den nanoseconds.
	months, rest := split(scaled(d.Months, nanosPerMonth), nanosPerMonth)
	days, rest := split(rest.Add(rest, scaled(d.Days, nanosPerDay)), nanosPerDay)
	rest.Add(rest, scaled(d.Seconds, nanosPerSecond))
	nanos, _ := split(rest.Add(rest, scaled(int64(d.Nanos), 1)), 1)
	seconds, sub := new(big.Int).QuoRem(nanos, big.NewInt(nanosPerSecond), new(big.Int))
	return NewDuration(nearestInt64(months), nearestInt64(days), nearestInt64(seconds), int32(sub.Int64())),
		months.IsInt64() && days.IsInt64() && seconds.IsInt64() &&
			(seconds.Int64() != math.MinInt64 || sub.Sign() >= 0) // NewDuration borrows a second
}

// nearestInt64 returns v, or the int64 nearest to it.
func nearestInt64(v *big.Int) int64 {
	switch {
	case v.IsInt64():
		return v.Int64()
	case v.Sign() < 0:
		return math.MinInt64
	}
	return math.MaxInt64
}

// SubDates returns the duration from b to a (a - b) using calendar-based
// decomposition into (months, days). Per openCypher,
// duration.between(date('1984-10-11'), date('2015-06-24')) yields
// P30Y8M13D — a calendar-anchored count of whole months between the
// boundaries, with the leftover days projected onto the closing month.
//
// b plus the result is a, also when b is the later date.
func SubDates(a, b DateValue) DurationValue {
	months, days := calendarDateDiff(b, a)
	return NewDuration(months, days, 0, 0)
}

// calendarDateDiff splits the interval from one date to another into whole
// months and days, both zero or of the interval's sign: the months are the most
// that can be added to from without passing to, and the days run from that
// shifted date to to. So from + months + days = to, in both directions, with the
// month addition clamping to the last day of the month as [AddDurationToDate]
// does.
func calendarDateDiff(from, to DateValue) (months, days int64) {
	months = int64(to.Year-from.Year)*12 + int64(to.Month-from.Month)
	switch {
	case months > 0 && to.Day < from.Day:
		months--
	case months < 0 && to.Day > from.Day:
		months++
	}
	// Both dates are in the supported year range and shifted lies between them.
	shifted, _ := addMonthsDaysChecked(from.ToTime(), months, 0)
	return months, (to.ToTime().Unix() - shifted.Unix()) / 86_400
}

// SubLocalDateTimes returns a-b as a duration with calendar-based
// (months, days) plus the wall-clock (hours, minutes, seconds, nanos)
// remainder. Per openCypher, duration.between of two date-bearing
// temporals decomposes into the canonical PnYnMnDTnHnMnS form.
func SubLocalDateTimes(a, b LocalDateTimeValue) DurationValue {
	return calendarDateTimeDiff(a.T, b.T)
}

// SubDateTimes returns a-b as a duration with the same decomposition as
// SubLocalDateTimes, on the calendar of b's zone: a is first moved to that zone,
// so the months and days are the ones a reader of b counts, whatever the zone
// offsets. The time part is elapsed time, so it includes a change of offset
// between the two instants (TCK Temporal10 [1]: PT6H from 23:00+02:00 to
// 04:00+01:00 the next morning).
//
// b plus the result is a ([AddDurationToDateTime]).
func SubDateTimes(a, b DateTimeValue) DurationValue {
	return calendarDateTimeDiff(a.T.In(b.T.Location()), b.T)
}

// calendarDateTimeDiff computes a-b as (months, days, seconds, nanos), a and b in
// one location: the date part of [calendarDateDiff], once a time of day that runs
// against the interval has given up a day, then the time elapsed from b shifted by
// that date part to a.
func calendarDateTimeDiff(a, b time.Time) DurationValue {
	from, to := DateFromTime(b), DateFromTime(a)
	tod := wallNanosOfDay(a) - wallNanosOfDay(b)
	switch day := to.ToTime().Compare(from.ToTime()); {
	case day > 0 && tod < 0:
		to = DateFromTime(to.ToTime().AddDate(0, 0, -1))
	case day < 0 && tod > 0:
		to = DateFromTime(to.ToTime().AddDate(0, 0, 1))
	}
	months, days := calendarDateDiff(from, to)
	// The shifted date lies between two dates of the supported range.
	shifted, _ := addMonthsDaysChecked(b, months, days)
	return NewDuration(months, days, a.Unix()-shifted.Unix(), int32(a.Nanosecond()-shifted.Nanosecond()))
}

// wallNanosOfDay returns the nanoseconds since midnight on t's wall clock.
func wallNanosOfDay(t time.Time) int64 {
	return int64(t.Hour())*int64(time.Hour) + int64(t.Minute())*int64(time.Minute) +
		int64(t.Second())*int64(time.Second) + int64(t.Nanosecond())
}

// SubLocalTimes returns a-b as a duration in (Seconds, Nanos).
func SubLocalTimes(a, b LocalTimeValue) DurationValue {
	diffNs := a.Nanos - b.Nanos
	return NewDuration(0, 0, diffNs/1_000_000_000, int32(diffNs%1_000_000_000))
}

// SubTimes returns a-b as a duration in (Seconds, Nanos), normalising both
// sides to UTC before subtracting. Per openCypher,
// duration.between(time('14:30'), time('16:30+0100')) yields PT1H — the
// +01:00 zone shifts the second value's UTC equivalent to 15:30, so the
// difference is one hour, not two.
func SubTimes(a, b TimeValue) DurationValue {
	const nsPerSec = int64(1_000_000_000)
	aUTC := a.Nanos - int64(a.OffsetSec)*nsPerSec
	bUTC := b.Nanos - int64(b.OffsetSec)*nsPerSec
	diffNs := aUTC - bUTC
	return NewDuration(0, 0, diffNs/nsPerSec, int32(diffNs%nsPerSec))
}

// temporalAccessor implements the openCypher component accessors (.year,
// .month, .hour, etc.) on temporal values. It returns (value, true) when key
// is recognised for the receiver's kind, or (nil, false) otherwise.
//
// Implemented keys per openCypher 9 §3.4:
//
//	Date/LocalDateTime/DateTime:
//	  year, month, day, week, weekYear, dayOfWeek, dayOfQuarter, quarter,
//	  ordinalDay
//	LocalDateTime/DateTime/LocalTime/Time:
//	  hour, minute, second, millisecond, microsecond, nanosecond
//	DateTime/Time:
//	  offset, offsetSeconds, offsetMinutes, timezone
//	Duration:
//	  years, months, days, hours, minutes, seconds, milliseconds, microseconds,
//	  nanoseconds, monthsOfYear, ...
//
// ok is false when the kind of v has no such component; the component is nil when it does
// not fit in an int64.
//
// Sequential field dispatch over six temporal kinds; splitting hides the mapping.
func temporalAccessor(v Value, key string) (Value, bool) {
	switch t := v.(type) {
	case DateValue:
		return dateAccessor(t, key)
	case LocalDateTimeValue:
		return localDateTimeAccessor(t, key)
	case DateTimeValue:
		return dateTimeAccessor(t, key)
	case LocalTimeValue:
		return localTimeAccessor(t, key)
	case TimeValue:
		return timeAccessor(t, key)
	case DurationValue:
		return durationAccessor(t, key)
	}
	return nil, false
}

// dateAccessor returns components of a Date value.
//
// Direct accessor table; splitting would hide the field mapping.
func dateAccessor(d DateValue, key string) (Value, bool) {
	t := d.ToTime()
	switch key {
	case "year":
		return IntegerValue(int64(d.Year)), true
	case "month":
		return IntegerValue(int64(d.Month)), true
	case "day":
		return IntegerValue(int64(d.Day)), true
	case "week":
		_, w := t.ISOWeek()
		return IntegerValue(int64(w)), true
	case "weekYear":
		y, _ := t.ISOWeek()
		return IntegerValue(int64(y)), true
	case "dayOfWeek", "weekDay":
		dow := int(t.Weekday())
		if dow == 0 {
			dow = 7
		}
		return IntegerValue(int64(dow)), true
	case "ordinalDay":
		return IntegerValue(int64(t.YearDay())), true
	case "quarter":
		return IntegerValue(int64((d.Month-1)/3 + 1)), true
	case "dayOfQuarter":
		quarterStart := time.Date(d.Year, time.Month((d.Month-1)/3*3+1), 1, 0, 0, 0, 0, time.UTC)
		days := int(t.Sub(quarterStart).Hours() / 24)
		return IntegerValue(int64(days + 1)), true
	}
	return nil, false
}

// localDateTimeAccessor returns components of a LocalDateTime.
//
// Direct accessor table; splitting would hide the field mapping.
func localDateTimeAccessor(v LocalDateTimeValue, key string) (Value, bool) {
	if dv, ok := dateAccessor(DateFromTime(v.T), key); ok {
		return dv, true
	}
	t := v.T
	switch key {
	case "hour":
		return IntegerValue(int64(t.Hour())), true
	case "minute":
		return IntegerValue(int64(t.Minute())), true
	case "second":
		return IntegerValue(int64(t.Second())), true
	case "millisecond":
		return IntegerValue(int64(t.Nanosecond() / 1_000_000)), true
	case "microsecond":
		return IntegerValue(int64(t.Nanosecond() / 1_000)), true
	case "nanosecond":
		return IntegerValue(int64(t.Nanosecond())), true
	case "epochSeconds":
		return IntegerValue(t.Unix()), true
	case "epochMillis":
		return unitsOf(t.Unix(), int64(t.Nanosecond()/1_000_000), 1_000), true
	}
	return nil, false
}

// dateTimeAccessor returns components of a DateTime.
//
// Direct accessor table; splitting would hide the field mapping.
func dateTimeAccessor(v DateTimeValue, key string) (Value, bool) {
	if dv, ok := localDateTimeAccessor(LocalDateTimeValue(v), key); ok {
		return dv, true
	}
	_, off := v.T.Zone()
	switch key {
	case "offset":
		return StringValue(formatOffsetSec(off)), true
	case "offsetSeconds":
		return IntegerValue(int64(off)), true
	case "offsetMinutes":
		return IntegerValue(int64(off / 60)), true
	case "timezone":
		// openCypher's `.timezone` accessor returns the IANA location name
		// (`Europe/Stockholm`) rather than the abbreviation produced by
		// Go's time.Time.Zone() (`CET`). Use Location().String() so the
		// zone identity round-trips through the type system; named zones
		// keep their location identifier, fixed-offset zones render the
		// numeric offset their Location was constructed from.
		return StringValue(v.T.Location().String()), true
	}
	return nil, false
}

// localTimeAccessor returns components of a LocalTime.
func localTimeAccessor(v LocalTimeValue, key string) (Value, bool) {
	h := v.Nanos / int64(time.Hour)
	rem := v.Nanos % int64(time.Hour)
	m := rem / int64(time.Minute)
	rem %= int64(time.Minute)
	s := rem / int64(time.Second)
	ns := rem % int64(time.Second)
	switch key {
	case "hour":
		return IntegerValue(h), true
	case "minute":
		return IntegerValue(m), true
	case "second":
		return IntegerValue(s), true
	case "millisecond":
		return IntegerValue(ns / 1_000_000), true
	case "microsecond":
		return IntegerValue(ns / 1_000), true
	case "nanosecond":
		return IntegerValue(ns), true
	}
	return nil, false
}

// timeAccessor returns components of a Time (zoned).
func timeAccessor(v TimeValue, key string) (Value, bool) {
	if lv, ok := localTimeAccessor(LocalTimeValue{Nanos: v.Nanos}, key); ok {
		return lv, true
	}
	switch key {
	case "offset", "timezone":
		return StringValue(formatOffsetSec(int(v.OffsetSec))), true
	case "offsetSeconds":
		return IntegerValue(int64(v.OffsetSec)), true
	case "offsetMinutes":
		return IntegerValue(int64(v.OffsetSec / 60)), true
	}
	return nil, false
}

// unitsOf returns seconds and part, a part of a second in units of 1/perSecond, in that
// unit, or nil when the number does not fit in an int64.
func unitsOf(seconds, part, perSecond int64) Value {
	if seconds < 0 { // the lowest value that fits has a second below the range
		seconds++
		part -= perSecond
	}
	n, ok := calendar.AddScaled(part, seconds, perSecond)
	if !ok {
		return nil
	}
	return IntegerValue(n)
}

// durationAccessor returns components of a Duration.
//
// Direct accessor table; splitting would hide the field mapping.
func durationAccessor(d DurationValue, key string) (Value, bool) {
	switch key {
	case "years":
		return IntegerValue(d.Months / 12), true
	case "months":
		return IntegerValue(d.Months), true
	case "weeks":
		return IntegerValue(d.Days / 7), true
	case "days":
		return IntegerValue(d.Days), true
	case "hours":
		return IntegerValue(d.Seconds / 3600), true
	case "minutes":
		return IntegerValue(d.Seconds / 60), true
	case "seconds":
		return IntegerValue(d.Seconds), true
	case "milliseconds":
		return unitsOf(d.Seconds, int64(d.Nanos)/1_000_000, 1_000), true
	case "microseconds":
		return unitsOf(d.Seconds, int64(d.Nanos)/1_000, 1_000_000), true
	case "nanoseconds":
		return unitsOf(d.Seconds, int64(d.Nanos), 1_000_000_000), true
	case "monthsOfYear":
		return IntegerValue(d.Months % 12), true
	case "monthsOfQuarter":
		return IntegerValue(d.Months % 3), true
	case "quartersOfYear":
		return IntegerValue((d.Months / 3) % 4), true
	case "quarters":
		return IntegerValue(d.Months / 3), true
	case "daysOfWeek":
		return IntegerValue(d.Days % 7), true
	case "minutesOfHour":
		return IntegerValue((d.Seconds / 60) % 60), true
	case "secondsOfMinute":
		return IntegerValue(d.Seconds % 60), true
	case "millisecondsOfSecond":
		return IntegerValue(int64(d.Nanos) / 1_000_000), true
	case "microsecondsOfSecond":
		return IntegerValue(int64(d.Nanos) / 1_000), true
	case "nanosecondsOfSecond":
		return IntegerValue(int64(d.Nanos)), true
	}
	return nil, false
}

// durationFromGoDuration converts a Go [time.Duration] to a [DurationValue]
// with (Seconds, Nanos) components and no months/days carry. The day component
// is left at zero because converting elapsed nanoseconds to whole days would
// lose precision on DST or leap-second boundaries.
func durationFromGoDuration(d time.Duration) DurationValue {
	ns := int64(d)
	return NewDuration(0, 0, ns/1_000_000_000, int32(ns%1_000_000_000))
}
