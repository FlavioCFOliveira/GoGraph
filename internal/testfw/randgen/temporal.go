package randgen

import (
	"math"
	"math/rand/v2"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// The domain bounds value.Temporal.Valid enforces (graph/lpg/value
// temporal.go): an offset within ±18:00, a sub-second nanosecond field below
// one second, a time-of-day nanosecond field below one day.
const (
	maxOffsetSeconds = 18 * 3600
	nanosPerSecond   = int64(time.Second)
	nanosPerDay      = int64(24 * time.Hour)
)

// The openCypher year range -999999999..+999999999 (java.time Year.MIN_VALUE
// and Year.MAX_VALUE; TCK expressions/temporal/Temporal10.feature) as epoch
// fields: the days of -999999999-01-01 and +999999999-12-31 and the seconds of
// the first and last instant of those days. The property-write boundary
// refuses a Date, LocalDateTime or DateTime (on its wall clock) outside it
// with value.ErrInvalidTemporal (rmp #3767), so every generated value lies
// inside. Derived from time.Date, independently of the value package.
var (
	minCypherDays = time.Date(-999_999_999, 1, 1, 0, 0, 0, 0, time.UTC).Unix() / 86400
	maxCypherDays = time.Date(999_999_999, 12, 31, 0, 0, 0, 0, time.UTC).Unix() / 86400
	minCypherSec  = minCypherDays * 86400
	maxCypherSec  = maxCypherDays*86400 + 86399
)

// realisticDays bounds the proleptic-Gregorian days of years 1 to 9999.
var (
	minRealisticDays = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC).Unix() / 86400
	maxRealisticDays = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC).Unix() / 86400
)

// dstTransition is one offset change of an IANA zone: at the UTC instant At
// the offset changes from Before to After (seconds east of UTC). Every entry
// is checked against cypher/tck/testdata/zoneinfo-slim.zip by the tests.
type dstTransition struct {
	Zone          string
	At            int64
	Before, After int32
}

// utc returns the Unix seconds of a UTC wall-clock instant.
func utc(y int, mo time.Month, d, h, mi int) int64 {
	return time.Date(y, mo, d, h, mi, 0, 0, time.UTC).Unix()
}

// dstTransitions are the 2026 transitions of zones with a one-hour,
// half-hour (Lord Howe) and quarter-hour-offset (Chatham) daylight saving
// time, in both hemispheres.
var dstTransitions = [...]dstTransition{
	{"Europe/Lisbon", utc(2026, time.March, 29, 1, 0), 0, 3600},
	{"Europe/Lisbon", utc(2026, time.October, 25, 1, 0), 3600, 0},
	{"America/New_York", utc(2026, time.March, 8, 7, 0), -18000, -14400},
	{"America/New_York", utc(2026, time.November, 1, 6, 0), -14400, -18000},
	{"Australia/Sydney", utc(2026, time.April, 4, 16, 0), 39600, 36000},
	{"Australia/Sydney", utc(2026, time.October, 3, 16, 0), 36000, 39600},
	{"Australia/Lord_Howe", utc(2026, time.April, 4, 15, 0), 39600, 37800},
	{"Australia/Lord_Howe", utc(2026, time.October, 3, 15, 30), 37800, 39600},
	{"Pacific/Chatham", utc(2026, time.April, 4, 14, 0), 49500, 45900},
	{"Pacific/Chatham", utc(2026, time.September, 26, 14, 0), 45900, 49500},
}

// fixedZone is an IANA zone whose offset never changes, so any instant is
// valid in it. Etc/GMT+12 is twelve hours WEST of UTC (POSIX sign).
type fixedZone struct {
	Zone   string
	Offset int32
}

// fixedZones are the fixed-offset zones, including the westernmost (-12:00)
// and easternmost (+14:00) offsets in use.
var fixedZones = [...]fixedZone{
	{"UTC", 0}, {"Etc/UTC", 0}, {"Etc/GMT+12", -43200}, {"Etc/GMT-14", 50400}, {"Etc/GMT-1", 3600},
}

// specialDays are calendar edges: the epoch and its neighbours, leap days and
// the days around a skipped (1900) and a kept (2000) century leap day.
var specialDays = [...]int64{
	0, -1, 1,
	utc(2000, time.February, 29, 0, 0) / 86400,
	utc(2024, time.February, 29, 0, 0) / 86400,
	utc(1900, time.February, 28, 0, 0) / 86400,
	utc(1900, time.March, 1, 0, 0) / 86400,
	utc(1999, time.December, 31, 0, 0) / 86400,
	utc(2038, time.January, 19, 0, 0) / 86400,
}

// day draws a Date's day count: the openCypher year range (Int64 biases it to
// both end days), years 1–9999, or a calendar edge, each a third of the time.
func day(r *rand.Rand) int64 {
	switch r.IntN(3) {
	case 0:
		return Int64(r, minCypherDays, maxCypherDays)
	case 1:
		return Int64(r, minRealisticDays, maxRealisticDays)
	default:
		return specialDays[r.IntN(len(specialDays))]
	}
}

// seconds draws a LocalDateTime's epoch seconds or a DateTime's wall clock:
// the openCypher year range (Int64 biases it to both end instants) or years
// 1–9999, each half of the time.
func seconds(r *rand.Rand) int64 {
	if Bool(r) {
		return Int64(r, minCypherSec, maxCypherSec)
	}
	return Int64(r, minRealisticDays*86400, maxRealisticDays*86400+86399)
}

// offset draws a zone offset in [-18:00, +18:00].
func offset(r *rand.Rand) int32 {
	return int32(Int64(r, -maxOffsetSeconds, maxOffsetSeconds)) //nolint:gosec // G115: within ±64800
}

// Temporal returns a value.Temporal that satisfies value.Temporal.Valid, of a
// uniformly chosen kind and writable through the property-write boundary, with
// every field biased to the bounds that boundary accepts: Date days and
// LocalDateTime/DateTime wall clocks over the openCypher year range
// -999999999..+999999999, biased to both end years (and over years 1–9999 and
// calendar edges), month and duration fields over the whole int64 range,
// nanosecond fields at 0 and
// just below one second or one day, offsets at ±18:00. A DateTime carries a
// fixed offset, a fixed-offset IANA zone (UTC, Etc/GMT+12, Etc/GMT-14), or an
// IANA zone at one second before, at, or one second after a daylight saving
// transition, with the offset the zone has at that instant.
func Temporal(r *rand.Rand) value.Temporal {
	subSec := func() int64 { return Int64(r, 0, nanosPerSecond-1) }
	switch r.IntN(6) {
	case 0:
		return value.Temporal{Kind: value.TemporalDate, Days: day(r)}
	case 1:
		return value.Temporal{Kind: value.TemporalLocalTime, Nanos: Int64(r, 0, nanosPerDay-1)}
	case 2:
		return value.Temporal{Kind: value.TemporalTime, Nanos: Int64(r, 0, nanosPerDay-1), Offset: offset(r)}
	case 3:
		return value.Temporal{Kind: value.TemporalLocalDateTime, Seconds: seconds(r), Nanos: subSec()}
	case 4:
		t := value.Temporal{Kind: value.TemporalDateTime, Nanos: subSec()}
		switch r.IntN(3) {
		case 0:
			t.Offset = offset(r)
			t.Seconds = seconds(r) - int64(t.Offset) // the wall clock is in range
		case 1:
			z := fixedZones[r.IntN(len(fixedZones))]
			t.Seconds, t.Offset, t.Zone = seconds(r)-int64(z.Offset), z.Offset, z.Zone
		default:
			d := dstTransitions[r.IntN(len(dstTransitions))]
			t.Zone, t.Offset = d.Zone, d.After
			switch r.IntN(3) {
			case 0:
				t.Seconds, t.Offset = d.At-1, d.Before
			case 1:
				t.Seconds = d.At
			default:
				t.Seconds = d.At + 1
			}
		}
		return t
	default:
		full := func() int64 { return Int64(r, math.MinInt64, math.MaxInt64) }
		return value.Temporal{Kind: value.TemporalDuration, Months: full(), Days: full(), Seconds: full(), Nanos: subSec()}
	}
}

// The coordinate reference systems of value.Point, by SRID.
const (
	sridWGS84       = 4326
	sridWGS843D     = 4979
	sridCartesian   = 7203
	sridCartesian3D = 9157
)

// Point returns a value.Point in a uniformly chosen coordinate reference
// system: Cartesian 2D (7203) or 3D (9157) with coordinates over every float64
// (NaN and ±Inf included, as the value package accepts them), or WGS-84 2D
// (4326) or 3D (4979) with longitude in [-180, 180] and latitude in [-90, 90],
// biased to those bounds, and any height. A 2D point has Z = 0.
func Point(r *rand.Rand) value.Point {
	anyFloat := func() float64 { return Float64(r, math.Inf(-1), math.Inf(1)) }
	switch r.IntN(4) {
	case 0:
		return value.Point{SRID: sridCartesian, X: anyFloat(), Y: anyFloat()}
	case 1:
		return value.Point{SRID: sridCartesian3D, X: anyFloat(), Y: anyFloat(), Z: anyFloat()}
	case 2:
		return value.Point{SRID: sridWGS84, X: Float64(r, -180, 180), Y: Float64(r, -90, 90)}
	default:
		return value.Point{SRID: sridWGS843D, X: Float64(r, -180, 180), Y: Float64(r, -90, 90), Z: anyFloat()}
	}
}
