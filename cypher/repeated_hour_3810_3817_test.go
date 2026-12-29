package cypher_test

// repeated_hour_3810_3817_test.go — zone changes in temporal functions.
//
//   - rmp #3810: duration.inDays counts the days of the calendar, of which one lasts
//     23 or 25 hours where the zone changes its offset.
//   - rmp #3817: datetime() of an instant keeps the instant: 02:30 occurs twice on
//     28 October 2018 in Stockholm, at 1540686600 (+02:00) and an hour later (+01:00).
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestDurationInDaysOnTheCalendar_3810(t *testing.T) {
	testfw.Begin(t).Parallel()
	const z = "[Europe/Stockholm]"
	days := func(a, b string) string { return "duration.inDays(" + a + ", " + b + ")" }
	dt := func(s string) string { return "datetime('" + s + z + "')" }
	checkScalarStrings(t, [][2]string{
		// 25 March 2018 lasts 23 hours, 28 October 2018 lasts 25.
		{days(dt("2018-03-24T00:00"), dt("2018-03-26T00:00")), "P2D"},
		{days(dt("2018-03-26T00:00"), dt("2018-03-24T00:00")), "P-2D"},
		{days(dt("2018-03-25T00:00"), dt("2018-03-25T23:59")), "PT0S"},
		{days(dt("2018-10-28T00:00"), dt("2018-10-28T23:59")), "PT0S"},
		{days(dt("2018-10-27T12:00"), dt("2018-10-28T12:00")), "P1D"},
		{days(dt("2018-10-27T12:00"), dt("2018-10-28T11:59")), "PT0S"},
		// More than a month, whose length does not matter.
		{days(dt("2018-01-31T00:00"), dt("2018-04-30T00:00")), "P89D"},
		{days(dt("2017-03-01T00:00"), dt("2019-03-01T00:00")), "P730D"},
		// The calendar is that of the first value's zone.
		{days(dt("2018-03-24T00:00"), "datetime('2018-03-25T22:00Z')"), "P2D"},
		{days("datetime('2018-03-23T23:00Z')", dt("2018-03-26T00:00")), "P1D"},
		// A local value is read in the zone of the other.
		{days("date('2018-03-24')", dt("2018-03-26T00:00")), "P2D"},
		{days(dt("2018-03-24T00:00"), "localdatetime('2018-03-26T00:00')"), "P2D"},
		// No zone: days of 24 hours.
		{days("localdatetime('2018-03-24T01:00')", "localdatetime('2018-03-26T00:00')"), "P1D"},
	})
}

func TestDateTimeKeepsTheInstant_3817(t *testing.T) {
	testfw.Begin(t).Parallel()
	const (
		first   = "2018-10-28T02:30+02:00[Europe/Stockholm]"
		second  = "2018-10-28T02:30+01:00[Europe/Stockholm]"
		zone    = "timezone: 'Europe/Stockholm'"
		epoch1  = "datetime({epochSeconds: 1540686600, " + zone + "})"
		epoch2  = "datetime({epochSeconds: 1540690200, " + zone + "})"
		utc1    = "datetime('2018-10-28T00:30Z')"
		utc2    = "datetime('2018-10-28T01:30Z')"
		inTokyo = "timezone: 'Asia/Tokyo'"
	)
	checkScalarStrings(t, [][2]string{
		{epoch1, first},
		{epoch2, second},
		{"datetime({epochMillis: 1540686600000, " + zone + "})", first},
		{"datetime({epochMillis: 1540690200000, " + zone + "})", second},
		{"datetime({datetime: " + epoch1 + "})", first},
		{"datetime({datetime: " + epoch2 + "})", second},
		{"datetime({datetime: " + utc1 + ", " + zone + "})", first},
		{"datetime({datetime: " + utc2 + ", " + zone + "})", second},
		{"datetime({datetime: " + epoch1 + ", " + inTokyo + "})", "2018-10-28T09:30+09:00[Asia/Tokyo]"},
		{"datetime({datetime: " + epoch2 + ", " + inTokyo + "})", "2018-10-28T10:30+09:00[Asia/Tokyo]"},
		// The second and its fraction do not tell the two hours apart.
		{"datetime({epochSeconds: 1540686600, nanosecond: 5, " + zone + "})", "2018-10-28T02:30:00.000000005+02:00[Europe/Stockholm]"},
		{"datetime({epochSeconds: 1540690200, nanosecond: 5, " + zone + "})", "2018-10-28T02:30:00.000000005+01:00[Europe/Stockholm]"},
		{"datetime({datetime: " + epoch2 + ", second: 7})", "2018-10-28T02:30:07+01:00[Europe/Stockholm]"},
		// A key that sets the wall clock is read on it, as before.
		{"datetime({datetime: " + epoch1 + ", hour: 5})", "2018-10-28T05:30+01:00[Europe/Stockholm]"},
		{"datetime({datetime: " + epoch2 + ", day: 27})", "2018-10-27T02:30+02:00[Europe/Stockholm]"},
		// The keys are read in the zone of the base, before the conversion (rmp #3921).
		{"datetime({datetime: " + utc1 + ", minute: 10, timezone: '+02:00'})", "2018-10-28T02:10+02:00"},
	})
}
