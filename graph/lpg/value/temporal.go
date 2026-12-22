package value

// temporal.go — the PropTemporal property kind (rmp #3186).
//
// Until rmp #3186 a Cypher temporal was stored as a PropString whose first byte
// tagged its kind (0x01 Date … 0x06 Duration) followed by its ISO-8601 text, and
// every reader decoded any string so tagged as a temporal. A user string that
// happened to start with one of those bytes therefore read back as a temporal:
// the encoding was ambiguous. PropTemporal gives the six temporal kinds their
// own property kind, so a PropString is always a string.
//
// Three things live here:
//
//   - [Temporal], the canonical value: fixed numeric fields, no text.
//   - Its binary encoding ([Temporal.AppendBinary], [Temporal.UnmarshalBinary]),
//     which every durable codec (WAL, snapshot) embeds as the value bytes.
//   - Its canonical text ([Temporal.String], [ParseTemporal]), byte-identical to
//     the openCypher rendering cypher/expr produces. It is the export format, and
//     it is how [UpgradeLegacyTagged] reads the tagged strings stores and exports
//     written before rmp #3186 hold.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// TemporalKind identifies which of the six openCypher temporal types a
// [Temporal] holds. The values equal the tag bytes of the pre-rmp-#3186 tagged
// string encoding, so [UpgradeLegacyTagged] maps a tag straight to a kind.
type TemporalKind uint8

// The temporal kinds. They are stable on disk: never reorder or reuse them.
const (
	TemporalDate          TemporalKind = 1
	TemporalLocalDateTime TemporalKind = 2
	TemporalDateTime      TemporalKind = 3
	TemporalLocalTime     TemporalKind = 4
	TemporalTime          TemporalKind = 5
	TemporalDuration      TemporalKind = 6
)

// Temporal is an openCypher temporal value in canonical numeric form. Which
// fields are meaningful depends on Kind:
//
//	Date           Days
//	LocalTime      Nanos (nanoseconds since midnight)
//	Time           Nanos (nanoseconds since midnight), Offset
//	LocalDateTime  Seconds (the wall clock as if it were UTC), Nanos (of the second)
//	DateTime       Seconds (the UTC instant), Nanos (of the second), Offset (at
//	               that instant), Zone (the IANA name, or "" for a fixed offset)
//	Duration       Months, Days, Seconds, Nanos (of the second, in [0, 1e9))
//
// Every other field is zero. A Temporal is a plain value: it is comparable with
// ==, and == is the equality the property layer uses (two values are equal when
// they are the same value in the same representation, exactly as the tagged
// strings they replace compared).
type Temporal struct {
	// Zone is the IANA zone name of a DateTime in a named zone.
	Zone string
	// Days is a Date's day count since 1970-01-01, or a Duration's days.
	Days int64
	// Seconds is a LocalDateTime's or DateTime's seconds since the Unix epoch,
	// or a Duration's seconds.
	Seconds int64
	// Months is a Duration's months.
	Months int64
	// Nanos is the nanosecond field; see the type documentation.
	Nanos int64
	// Offset is a Time's or DateTime's offset in seconds east of UTC.
	Offset int32
	// Kind is the temporal type.
	Kind TemporalKind
}

// TemporalValue builds a PropTemporal holding t. t should satisfy
// [Temporal.Valid]; the durable codecs refuse a value that does not.
func TemporalValue(t Temporal) PropertyValue { return PropertyValue{kind: PropTemporal, v: t} }

// Temporal returns the temporal value and true when v carries a PropTemporal.
func (p PropertyValue) Temporal() (Temporal, bool) {
	if p.kind != PropTemporal {
		return Temporal{}, false
	}
	t, _ := p.v.(Temporal)
	return t, true
}

const (
	nanosPerSecond = int64(time.Second)
	nanosPerDay    = int64(24 * time.Hour)
	// maxOffsetSeconds bounds a zone offset to ±18:00, the java.time.ZoneOffset
	// range openCypher adopts.
	maxOffsetSeconds = 18 * 3600
	// maxZoneLen bounds an encoded zone name; the longest IANA name is under 40.
	maxZoneLen = 255
)

// ErrInvalidTemporal reports a [Temporal] outside its kind's domain, or bytes
// that are not a valid encoding of one.
var ErrInvalidTemporal = errors.New("lpg: invalid temporal value")

// Valid reports whether t is a well-formed value of its kind: a known kind,
// in-range nanosecond and offset fields, a zone only on a DateTime, and every
// field its kind does not use at zero.
func (t Temporal) Valid() bool {
	offsetOK := t.Offset >= -maxOffsetSeconds && t.Offset <= maxOffsetSeconds
	subSecond := t.Nanos >= 0 && t.Nanos < nanosPerSecond
	ofDay := t.Nanos >= 0 && t.Nanos < nanosPerDay
	switch t.Kind {
	case TemporalDate:
		return t == Temporal{Kind: t.Kind, Days: t.Days}
	case TemporalLocalTime:
		return ofDay && t == Temporal{Kind: t.Kind, Nanos: t.Nanos}
	case TemporalTime:
		return ofDay && offsetOK && t == Temporal{Kind: t.Kind, Nanos: t.Nanos, Offset: t.Offset}
	case TemporalLocalDateTime:
		return subSecond && t == Temporal{Kind: t.Kind, Seconds: t.Seconds, Nanos: t.Nanos}
	case TemporalDateTime:
		return subSecond && offsetOK && len(t.Zone) <= maxZoneLen &&
			t == Temporal{Kind: t.Kind, Seconds: t.Seconds, Nanos: t.Nanos, Offset: t.Offset, Zone: t.Zone}
	case TemporalDuration:
		return subSecond && t.Zone == "" && t.Offset == 0
	default:
		return false
	}
}

// The openCypher temporal year range, -999999999..+999999999 (java.time
// Year.MIN_VALUE and Year.MAX_VALUE; TCK expressions/temporal/Temporal10.feature
// uses both ends; cypher/expr minTemporalYear and maxTemporalYear), as epoch
// fields: the days since 1970-01-01 of -999999999-01-01 and +999999999-12-31,
// and the seconds of the first and last instant of those days.
const (
	minTemporalDay = -365243219162
	maxTemporalDay = 365241780471
	minTemporalSec = minTemporalDay * 86400
	maxTemporalSec = maxTemporalDay*86400 + 86399
)

// YearInRange reports whether t's year lies within the openCypher range
// -999999999..+999999999: the Date's day, the LocalDateTime's wall clock, the
// DateTime's wall clock at its offset (Seconds+Offset, compared without
// forming that sum). A Time, LocalTime or Duration carries no year and always
// reports true. The property-write boundary refuses a temporal outside the
// range with [ErrInvalidTemporal]; [Temporal.Valid] does not, so values stored
// before that boundary existed still decode.
func (t Temporal) YearInRange() bool {
	switch t.Kind {
	case TemporalDate:
		return t.Days >= minTemporalDay && t.Days <= maxTemporalDay
	case TemporalLocalDateTime:
		return t.Seconds >= minTemporalSec && t.Seconds <= maxTemporalSec
	case TemporalDateTime:
		off := int64(t.Offset)
		return t.Seconds >= minTemporalSec-off && t.Seconds <= maxTemporalSec-off
	}
	return true
}

// AppendBinary appends the binary encoding of t to b and implements
// [encoding.BinaryAppender]. The layout is a kind byte followed by the kind's
// fields, little-endian and fixed-width:
//
//	Date           int64 days
//	LocalTime      int64 nanos
//	Time           int64 nanos, int32 offset
//	LocalDateTime  int64 seconds, uint32 nanos
//	DateTime       int64 seconds, uint32 nanos, int32 offset, uint8 zone length, zone bytes
//	Duration       int64 months, int64 days, int64 seconds, uint32 nanos
//
// It returns [ErrInvalidTemporal] for a value that is not [Temporal.Valid].
func (t Temporal) AppendBinary(b []byte) ([]byte, error) {
	if !t.Valid() {
		return b, fmt.Errorf("%w: %+v", ErrInvalidTemporal, t)
	}
	b = append(b, byte(t.Kind))
	switch t.Kind {
	case TemporalDate:
		b = binary.LittleEndian.AppendUint64(b, uint64(t.Days))
	case TemporalLocalTime:
		b = binary.LittleEndian.AppendUint64(b, uint64(t.Nanos))
	case TemporalTime:
		b = binary.LittleEndian.AppendUint64(b, uint64(t.Nanos))
		b = binary.LittleEndian.AppendUint32(b, uint32(t.Offset))
	case TemporalLocalDateTime:
		b = binary.LittleEndian.AppendUint64(b, uint64(t.Seconds))
		b = binary.LittleEndian.AppendUint32(b, uint32(t.Nanos))
	case TemporalDateTime:
		b = binary.LittleEndian.AppendUint64(b, uint64(t.Seconds))
		b = binary.LittleEndian.AppendUint32(b, uint32(t.Nanos))
		b = binary.LittleEndian.AppendUint32(b, uint32(t.Offset))
		b = append(b, byte(len(t.Zone)))
		b = append(b, t.Zone...)
	case TemporalDuration:
		b = binary.LittleEndian.AppendUint64(b, uint64(t.Months))
		b = binary.LittleEndian.AppendUint64(b, uint64(t.Days))
		b = binary.LittleEndian.AppendUint64(b, uint64(t.Seconds))
		b = binary.LittleEndian.AppendUint32(b, uint32(t.Nanos))
	}
	return b, nil
}

// temporalFixedLen is the encoded length of each kind, the DateTime zone bytes
// excluded.
func temporalFixedLen(k TemporalKind) int {
	switch k {
	case TemporalDate, TemporalLocalTime:
		return 1 + 8
	case TemporalTime, TemporalLocalDateTime:
		return 1 + 8 + 4
	case TemporalDateTime:
		return 1 + 8 + 4 + 4 + 1
	case TemporalDuration:
		return 1 + 8 + 8 + 8 + 4
	default:
		return 0
	}
}

// UnmarshalBinary decodes data, which must be exactly one encoding produced by
// [Temporal.AppendBinary], into t and implements [encoding.BinaryUnmarshaler].
// It returns an error wrapping [ErrInvalidTemporal] for a truncated or
// over-long encoding, an unknown kind, or a decoded value that is not
// [Temporal.Valid].
func (t *Temporal) UnmarshalBinary(data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("%w: empty encoding", ErrInvalidTemporal)
	}
	k := TemporalKind(data[0])
	n := temporalFixedLen(k)
	if n == 0 {
		return fmt.Errorf("%w: unknown kind %d", ErrInvalidTemporal, data[0])
	}
	if len(data) < n {
		return fmt.Errorf("%w: %d bytes, kind %d needs %d", ErrInvalidTemporal, len(data), k, n)
	}
	u64 := func(off int) int64 { return int64(binary.LittleEndian.Uint64(data[off:])) }
	u32 := func(off int) uint32 { return binary.LittleEndian.Uint32(data[off:]) }
	v := Temporal{Kind: k}
	switch k {
	case TemporalDate:
		v.Days = u64(1)
	case TemporalLocalTime:
		v.Nanos = u64(1)
	case TemporalTime:
		v.Nanos, v.Offset = u64(1), int32(u32(9))
	case TemporalLocalDateTime:
		v.Seconds, v.Nanos = u64(1), int64(u32(9))
	case TemporalDateTime:
		v.Seconds, v.Nanos, v.Offset = u64(1), int64(u32(9)), int32(u32(13))
		zl := int(data[17])
		if len(data) != n+zl {
			return fmt.Errorf("%w: %d bytes, DateTime with a %d-byte zone needs %d", ErrInvalidTemporal, len(data), zl, n+zl)
		}
		v.Zone = string(data[n:])
	case TemporalDuration:
		v.Months, v.Days, v.Seconds, v.Nanos = u64(1), u64(9), u64(17), int64(u32(25))
	}
	if k != TemporalDateTime && len(data) != n {
		return fmt.Errorf("%w: %d bytes, kind %d needs %d", ErrInvalidTemporal, len(data), k, n)
	}
	if !v.Valid() {
		return fmt.Errorf("%w: decoded %+v", ErrInvalidTemporal, v)
	}
	*t = v
	return nil
}

// CompareTemporal orders two temporals of the same kind, returning -1, 0 or +1.
// ok is false when the kinds differ or the kind is Duration, which openCypher
// does not order. It returns 0 exactly when a == b, so a range [v, v] and an
// equality on v agree: Date by day; LocalTime by time of day; Time by instant,
// then offset; LocalDateTime by wall clock; DateTime by instant, then offset,
// then zone name.
func CompareTemporal(a, b Temporal) (c int, ok bool) {
	if a.Kind != b.Kind || a.Kind == TemporalDuration {
		return 0, false
	}
	switch a.Kind {
	case TemporalDate:
		return cmpInt64(a.Days, b.Days), true
	case TemporalLocalTime:
		return cmpInt64(a.Nanos, b.Nanos), true
	case TemporalTime:
		ia := a.Nanos - int64(a.Offset)*nanosPerSecond
		ib := b.Nanos - int64(b.Offset)*nanosPerSecond
		if c := cmpInt64(ia, ib); c != 0 {
			return c, true
		}
		return cmpInt64(int64(a.Offset), int64(b.Offset)), true
	case TemporalLocalDateTime, TemporalDateTime:
		if c := cmpInt64(a.Seconds, b.Seconds); c != 0 {
			return c, true
		}
		if c := cmpInt64(a.Nanos, b.Nanos); c != 0 {
			return c, true
		}
		if c := cmpInt64(int64(a.Offset), int64(b.Offset)); c != 0 {
			return c, true
		}
		return strings.Compare(a.Zone, b.Zone), true
	}
	return 0, false
}

func cmpInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// ── Canonical text ──────────────────────────────────────────────────────────

// String renders t in the canonical openCypher text cypher/expr produces for
// the same value: ISO-8601, the seconds field elided when seconds and
// nanoseconds are zero, the fraction trimmed of trailing zeros, a year above
// 9999 signed (+yyyyy), an offset as Z or ±HH:MM[:SS], a named zone in brackets,
// and a Duration as P[nY][nM][nD][T[nH][nM][n[.f]S]] (PT0S when zero).
//
// The text is exact for every [Temporal.Valid] value, including a year outside
// the openCypher range (rmp #3767): the calendar is computed from the epoch
// fields without overflow, never through time.Time, whose second counter
// wraps near the int64 ends. [ParseTemporal] reads every such text back.
func (t Temporal) String() string {
	switch t.Kind {
	case TemporalDate:
		y, m, d := civilFromDays(t.Days)
		switch {
		case y > 9999:
			return fmt.Sprintf("+%d-%02d-%02d", y, m, d)
		case y < 0:
			return fmt.Sprintf("-%04d-%02d-%02d", -y, m, d)
		}
		return fmt.Sprintf("%04d-%02d-%02d", y, m, d)
	case TemporalLocalTime:
		return formatTimeOfDay(t.Nanos)
	case TemporalTime:
		return formatTimeOfDay(t.Nanos) + formatOffset(int(t.Offset))
	case TemporalLocalDateTime:
		days, sod := splitEpochSeconds(t.Seconds)
		return formatDateTimeWall(days, sod, t.Nanos)
	case TemporalDateTime:
		// The wall clock at the offset, Seconds+Offset, formed on the day and
		// second-of-day split so that the sum cannot overflow.
		days, sod := splitEpochSeconds(t.Seconds)
		sod += int64(t.Offset)
		shift := floorDiv(sod, 86400)
		days, sod = days+shift, sod-shift*86400
		s := formatDateTimeWall(days, sod, t.Nanos) + formatOffset(int(t.Offset))
		if t.Zone != "" {
			s += "[" + t.Zone + "]"
		}
		return s
	case TemporalDuration:
		return formatTemporalDuration(t)
	}
	return ""
}

// formatDateTimeWall renders the wall clock days*86400+sod (sod in [0, 86400))
// with nanos of the second, the date part the way cypher/expr does: a year
// above 9999 signed, any other year as %04d (so a negative year renders as, for
// example, -005).
func formatDateTimeWall(days, sod, nanos int64) string {
	y, m, d := civilFromDays(days)
	h, mi, sec := int(sod/3600), int(sod%3600/60), int(sod%60)
	if y > 9999 {
		return fmt.Sprintf("+%d-%02d-%02dT", y, m, d) + formatHMS(h, mi, sec, int(nanos))
	}
	return fmt.Sprintf("%04d-%02d-%02dT", y, m, d) + formatHMS(h, mi, sec, int(nanos))
}

func formatHMS(h, m, s, nano int) string {
	if s == 0 && nano == 0 {
		return fmt.Sprintf("%02d:%02d", h, m)
	}
	return fmt.Sprintf("%02d:%02d:%02d%s", h, m, s, formatFrac(nano))
}

func formatTimeOfDay(ns int64) string {
	h := ns / int64(time.Hour)
	rem := ns % int64(time.Hour)
	m := rem / int64(time.Minute)
	rem %= int64(time.Minute)
	return formatHMS(int(h), int(m), int(rem/nanosPerSecond), int(rem%nanosPerSecond))
}

func formatFrac(nanos int) string {
	if nanos == 0 {
		return ""
	}
	return strings.TrimRight(fmt.Sprintf(".%09d", nanos), "0")
}

func formatOffset(secs int) string {
	if secs == 0 {
		return "Z"
	}
	sign := "+"
	if secs < 0 {
		sign, secs = "-", -secs
	}
	h, m, s := secs/3600, (secs%3600)/60, secs%60
	if s != 0 {
		return fmt.Sprintf("%s%02d:%02d:%02d", sign, h, m, s)
	}
	return fmt.Sprintf("%s%02d:%02d", sign, h, m)
}

func formatTemporalDuration(d Temporal) string {
	if d.Months == 0 && d.Days == 0 && d.Seconds == 0 && d.Nanos == 0 {
		return "PT0S"
	}
	var b strings.Builder
	b.WriteByte('P')
	if y, m := d.Months/12, d.Months%12; d.Months != 0 {
		if y != 0 {
			b.WriteString(strconv.FormatInt(y, 10) + "Y")
		}
		if m != 0 {
			b.WriteString(strconv.FormatInt(m, 10) + "M")
		}
	}
	if d.Days != 0 {
		b.WriteString(strconv.FormatInt(d.Days, 10) + "D")
	}
	if d.Seconds == 0 && d.Nanos == 0 {
		return b.String()
	}
	b.WriteByte('T')
	// The magnitude is unsigned: negating math.MinInt64 seconds in int64
	// overflows (rmp #3770), while its uint64 magnitude, 2^63, is exact.
	secs, nanos := uint64(d.Seconds), d.Nanos
	sign := ""
	if d.Seconds < 0 {
		sign, secs = "-", -secs
		if nanos > 0 {
			secs--
			nanos = nanosPerSecond - nanos
		}
	}
	hours := secs / 3600
	secs -= hours * 3600
	minutes := secs / 60
	secs -= minutes * 60
	if hours != 0 {
		b.WriteString(sign + strconv.FormatUint(hours, 10) + "H")
	}
	if minutes != 0 {
		b.WriteString(sign + strconv.FormatUint(minutes, 10) + "M")
	}
	if secs != 0 || nanos != 0 || (hours == 0 && minutes == 0) {
		b.WriteString(sign + strconv.FormatUint(secs, 10) + formatFrac(int(nanos)) + "S")
	}
	return b.String()
}

// ParseTemporal parses the canonical text of a temporal of kind k, as
// [Temporal.String] renders it. It also accepts the one non-canonical form
// stores written before rmp #3185 hold: a LocalDateTime or DateTime year above
// 9999 without its sign. It is deliberately strict — the inverse of one
// renderer, not a general ISO-8601 parser — and returns false for anything
// else, including a text whose value does not fit the epoch fields (a year
// beyond the int64 day or second count, a Duration component beyond int64),
// which it never wraps into another value.
func ParseTemporal(k TemporalKind, s string) (Temporal, bool) {
	switch k {
	case TemporalDate:
		y, m, d, ok := parseCanonicalDate(s)
		if !ok {
			return Temporal{}, false
		}
		days, ok := daysFromCivilChecked(y, m, d)
		if !ok {
			return Temporal{}, false
		}
		return Temporal{Kind: k, Days: days}, true
	case TemporalLocalTime:
		ns, ok := parseHMS(s)
		if !ok {
			return Temporal{}, false
		}
		return Temporal{Kind: k, Nanos: ns}, true
	case TemporalTime:
		i := strings.IndexAny(s, "Z+-")
		if i < 0 {
			return Temporal{}, false
		}
		ns, ok := parseHMS(s[:i])
		off, ok2 := parseOffset(s[i:])
		if !ok || !ok2 {
			return Temporal{}, false
		}
		return Temporal{Kind: k, Nanos: ns, Offset: off}, true
	case TemporalLocalDateTime:
		days, sod, ns, rest, ok := parseDateAndTime(s)
		if !ok || rest != "" {
			return Temporal{}, false
		}
		sec, ok := epochSeconds(days, sod)
		if !ok {
			return Temporal{}, false
		}
		return Temporal{Kind: k, Seconds: sec, Nanos: ns}, true
	case TemporalDateTime:
		return parseDateTime(s)
	case TemporalDuration:
		return parseDuration(s)
	}
	return Temporal{}, false
}

// parseDateAndTime parses "<date>T<hh:mm[:ss[.f]]>" and returns the wall clock
// as its day since the epoch and second of that day, the nanoseconds and the
// text after the time. A year of five or more digits is accepted with or
// without its sign; a date whose day count does not fit an int64 is refused.
func parseDateAndTime(s string) (days, sod, ns int64, rest string, ok bool) {
	ti := strings.IndexByte(s, 'T')
	if ti < 0 {
		return 0, 0, 0, "", false
	}
	date := s[:ti]
	if date != "" && date[0] >= '0' && date[0] <= '9' {
		if n := strings.IndexByte(date, '-'); n >= 5 {
			date = "+" + date // pre-rmp-#3185 unsigned five-digit year
		}
	}
	y, m, d, ok := parseCanonicalDate(date)
	if !ok {
		return 0, 0, 0, "", false
	}
	days, ok = daysFromCivilChecked(y, m, d)
	if !ok {
		return 0, 0, 0, "", false
	}
	tail := s[ti+1:]
	end := strings.IndexAny(tail, "Z+-[")
	if end < 0 {
		end = len(tail)
	}
	tod, ok := parseHMS(tail[:end])
	if !ok {
		return 0, 0, 0, "", false
	}
	return days, tod / nanosPerSecond, tod % nanosPerSecond, tail[end:], true
}

// maxWallDays bounds the wall-clock day of a parsed DateTime before its offset
// is applied, so that the ±1-day shift cannot wrap; every day count whose
// seconds fit an int64 lies well inside it.
const maxWallDays = 1 << 62

func parseDateTime(s string) (Temporal, bool) {
	days, sod, ns, rest, ok := parseDateAndTime(s)
	if !ok || days > maxWallDays || days < -maxWallDays {
		return Temporal{}, false
	}
	zone := ""
	if i := strings.IndexByte(rest, '['); i >= 0 {
		if !strings.HasSuffix(rest, "]") || i+1 >= len(rest)-1 {
			return Temporal{}, false
		}
		zone = rest[i+1 : len(rest)-1]
		rest = rest[:i]
	}
	off, ok := parseOffset(rest)
	if !ok || len(zone) > maxZoneLen {
		return Temporal{}, false
	}
	// The instant is the wall clock minus the offset, formed on the day and
	// second-of-day split: the wall clock of a valid instant may itself lie
	// beyond int64 seconds.
	sod -= int64(off)
	shift := floorDiv(sod, 86400)
	sec, ok := epochSeconds(days+shift, sod-shift*86400)
	if !ok {
		return Temporal{}, false
	}
	return Temporal{Kind: TemporalDateTime, Seconds: sec, Nanos: ns, Offset: off, Zone: zone}, true
}

// parseHMS parses hh:mm, hh:mm:ss or hh:mm:ss.f{1,9} into nanoseconds since
// midnight.
func parseHMS(s string) (int64, bool) {
	if len(s) < 5 || s[2] != ':' {
		return 0, false
	}
	h, ok1 := atoiRange(s[0:2])
	m, ok2 := atoiRange(s[3:5])
	if !ok1 || !ok2 || h > 23 || m > 59 {
		return 0, false
	}
	ns := int64(h)*3600*nanosPerSecond + int64(m)*60*nanosPerSecond
	if len(s) == 5 {
		return ns, true
	}
	if len(s) < 8 || s[5] != ':' {
		return 0, false
	}
	sec, ok := atoiRange(s[6:8])
	if !ok || sec > 59 {
		return 0, false
	}
	ns += int64(sec) * nanosPerSecond
	if len(s) == 8 {
		return ns, true
	}
	frac := s[8:]
	if frac[0] != '.' || len(frac) < 2 || len(frac) > 10 {
		return 0, false
	}
	f, ok := atoiRange(frac[1:])
	if !ok {
		return 0, false
	}
	for i := len(frac) - 1; i < 9; i++ {
		f *= 10
	}
	return ns + int64(f), true
}

// parseOffset parses Z, ±HH:MM or ±HH:MM:SS into seconds east of UTC.
func parseOffset(s string) (int32, bool) {
	if s == "Z" {
		return 0, true
	}
	if (len(s) != 6 && len(s) != 9) || (s[0] != '+' && s[0] != '-') || s[3] != ':' {
		return 0, false
	}
	h, ok1 := atoiRange(s[1:3])
	m, ok2 := atoiRange(s[4:6])
	sec := 0
	ok3 := true
	if len(s) == 9 {
		if s[6] != ':' {
			return 0, false
		}
		sec, ok3 = atoiRange(s[7:9])
	}
	if !ok1 || !ok2 || !ok3 || m > 59 || sec > 59 {
		return 0, false
	}
	off := h*3600 + m*60 + sec
	if off > maxOffsetSeconds || off == 0 {
		return 0, false // the canonical zero offset is Z
	}
	if s[0] == '-' {
		off = -off
	}
	return int32(off), true
}

// parseDuration parses the canonical P[nY][nM][nD][T[nH][nM][n[.f]S]] text.
func parseDuration(s string) (Temporal, bool) {
	if len(s) < 2 || s[0] != 'P' {
		return Temporal{}, false
	}
	d := Temporal{Kind: TemporalDuration}
	s = s[1:]
	inTime := false
	var secs, nanos int64
	seen := false
	for s != "" {
		if s[0] == 'T' {
			if inTime {
				return Temporal{}, false
			}
			inTime = true
			s = s[1:]
			continue
		}
		i := 0
		if i < len(s) && s[i] == '-' {
			i++
		}
		for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
			i++
		}
		if i == 0 || i >= len(s) {
			return Temporal{}, false
		}
		num, unit := s[:i], s[i]
		s = s[i+1:]
		seen = true
		if unit == 'S' && inTime {
			whole, frac, hasFrac := strings.Cut(num, ".")
			neg := strings.HasPrefix(whole, "-")
			w, err := strconv.ParseInt(whole, 10, 64)
			if err != nil || (hasFrac && (frac == "" || len(frac) > 9)) {
				return Temporal{}, false
			}
			var f int64
			if hasFrac {
				fv, ok := atoiRange(frac)
				if !ok {
					return Temporal{}, false
				}
				f = int64(fv)
				for j := len(frac); j < 9; j++ {
					f *= 10
				}
			}
			if neg {
				f = -f
			}
			var ok bool
			if secs, ok = addInt64(secs, w); !ok {
				return Temporal{}, false
			}
			nanos += f
			continue
		}
		n, err := strconv.ParseInt(num, 10, 64)
		if err != nil {
			return Temporal{}, false
		}
		ok := true
		switch {
		case !inTime && unit == 'Y':
			if n, ok = mulInt64(n, 12); ok {
				d.Months, ok = addInt64(d.Months, n)
			}
		case !inTime && unit == 'M':
			d.Months, ok = addInt64(d.Months, n)
		case !inTime && unit == 'D':
			d.Days = n
		case inTime && unit == 'H':
			if n, ok = mulInt64(n, 3600); ok {
				secs, ok = addInt64(secs, n)
			}
		case inTime && unit == 'M':
			if n, ok = mulInt64(n, 60); ok {
				secs, ok = addInt64(secs, n)
			}
		default:
			return Temporal{}, false
		}
		if !ok {
			return Temporal{}, false // a component beyond int64 never wraps
		}
	}
	if !seen {
		return Temporal{}, false
	}
	if nanos < 0 {
		nanos += nanosPerSecond
		var ok bool
		if secs, ok = addInt64(secs, -1); !ok {
			return Temporal{}, false
		}
	}
	d.Seconds, d.Nanos = secs, nanos
	return d, true
}

// addInt64 returns a+b and false when the sum overflows int64.
func addInt64(a, b int64) (int64, bool) {
	s := a + b
	return s, (b >= 0) == (s >= a)
}

// mulInt64 returns a*b for b > 0 and false when the product overflows int64.
func mulInt64(a, b int64) (int64, bool) {
	p := a * b
	return p, p/b == a
}

// UpgradeLegacyTagged converts a value written before rmp #3186 to its current
// form: a PropString whose first byte is a temporal tag (0x01..0x06) and whose
// remaining text parses as that kind's canonical text becomes the PropTemporal
// it encoded; a PropList has each element converted the same way. Any other
// value, a tagged string whose text does not parse, and a tagged string whose
// temporal lies outside the openCypher year range ([Temporal.YearInRange],
// which the property-write boundary refuses with [ErrInvalidTemporal]) are
// returned unchanged.
//
// It must be applied ONLY to data read from a source written before rmp #3186 —
// a WAL frame older than wal.CurrentVersion, a version-1 properties.bin, an
// edgehandles.bin older than its current version, a JSONL export string — where
// the tag was the temporal encoding. Data written since never carries a tagged
// temporal, so a tagged string in it is a string.
func UpgradeLegacyTagged(v PropertyValue) PropertyValue {
	switch v.kind {
	case PropString:
		s, _ := v.v.(string)
		if len(s) < 2 || s[0] < byte(TemporalDate) || s[0] > byte(TemporalDuration) {
			return v
		}
		if t, ok := ParseTemporal(TemporalKind(s[0]), s[1:]); ok && t.Valid() && t.YearInRange() {
			return TemporalValue(t)
		}
		return v
	case PropList:
		elems, _ := v.v.([]PropertyValue)
		var out []PropertyValue
		for i, e := range elems {
			u := UpgradeLegacyTagged(e)
			if u.kind != e.kind && out == nil {
				out = make([]PropertyValue, len(elems))
				copy(out, elems[:i])
			}
			if out != nil {
				out[i] = u
			}
		}
		if out == nil {
			return v
		}
		return ListValue(out)
	}
	return v
}

// temporalKindNames are the kind prefixes of [Temporal.MarshalText].
var temporalKindNames = [...]string{
	TemporalDate:          "date",
	TemporalLocalDateTime: "localdatetime",
	TemporalDateTime:      "datetime",
	TemporalLocalTime:     "localtime",
	TemporalTime:          "time",
	TemporalDuration:      "duration",
}

// MarshalText renders t as "<kind>:<canonical text>", for example
// "date:2024-02-29" or "datetime:2024-07-01T09:00+01:00[Europe/Lisbon]", and
// implements [encoding.TextMarshaler]. It is the typed form the JSONL and
// GraphML exports write. It returns [ErrInvalidTemporal] for a value that is
// not [Temporal.Valid].
func (t Temporal) MarshalText() ([]byte, error) {
	if !t.Valid() {
		return nil, fmt.Errorf("%w: %+v", ErrInvalidTemporal, t)
	}
	return []byte(temporalKindNames[t.Kind] + ":" + t.String()), nil
}

// UnmarshalText parses the form [Temporal.MarshalText] writes into t and
// implements [encoding.TextUnmarshaler].
func (t *Temporal) UnmarshalText(text []byte) error {
	name, body, ok := strings.Cut(string(text), ":")
	if !ok {
		return fmt.Errorf("%w: %q has no kind prefix", ErrInvalidTemporal, text)
	}
	for k, n := range temporalKindNames {
		if n == "" || n != name {
			continue
		}
		v, ok := ParseTemporal(TemporalKind(k), body)
		if !ok || !v.Valid() {
			return fmt.Errorf("%w: %q is not a canonical %s", ErrInvalidTemporal, body, name)
		}
		*t = v
		return nil
	}
	return fmt.Errorf("%w: unknown kind %q", ErrInvalidTemporal, name)
}

// IsLegacyTagged reports whether s starts with one of the bytes the
// pre-rmp-#3186 encoding used to tag a temporal (0x01..0x06). An export that
// must stay readable by the legacy rule writes such a string in a form that
// marks it literal.
func IsLegacyTagged(s string) bool {
	return s != "" && s[0] >= byte(TemporalDate) && s[0] <= byte(TemporalDuration)
}
