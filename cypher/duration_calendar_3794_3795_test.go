package cypher_test

// duration_calendar_3794_3795_test.go — temporal arithmetic on the calendar.
//
//   - rmp #3794: adding months to a day the resulting month does not have gives
//     the last day of that month (CIP2015-08-06 date-time: "non-existing dates
//     are truncated to the nearest existing date").
//   - rmp #3795: duration.between of two DateTimes counts months and days on the
//     calendar of the first one's zone, and the rest as elapsed time (TCK
//     Temporal10 [1]).
//
// Every expected value is computed by hand on the calendar.
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// checkScalarStrings runs RETURN toString(e) for each case on one engine.
func checkScalarStrings(t *testing.T, cases [][2]string) {
	t.Helper()
	eng := deletedRelEngine(t, "")
	for _, c := range cases {
		got := projectionRows(t, eng, "RETURN toString("+c[0]+")")
		if len(got) != 1 || got[0] != `"`+c[1]+`"` {
			t.Errorf("%s = %v, want %q", c[0], got, c[1])
		}
	}
}

func TestMonthAdditionClamps_3794(t *testing.T) {
	testfw.Begin(t).Parallel()
	checkScalarStrings(t, [][2]string{
		// Date: into months of 28, 29, 30 and 31 days, both ways.
		{"date('2018-01-31') + duration('P1M')", "2018-02-28"},
		{"date('2020-01-31') + duration('P1M')", "2020-02-29"},
		{"date('2018-03-31') + duration('P1M')", "2018-04-30"},
		{"date('2018-05-31') + duration('P2M')", "2018-07-31"},
		{"date('2018-05-31') - duration('P1M')", "2018-04-30"},
		{"date('2018-03-30') - duration('P1M')", "2018-02-28"},
		{"date('2018-03-31') + duration('P-1M')", "2018-02-28"},
		{"date('2018-01-31') - duration('P2M')", "2017-11-30"},
		{"date('2020-02-29') + duration('P1Y')", "2021-02-28"},
		{"date('2020-02-29') + duration('P4Y')", "2024-02-29"},
		// The days are added to the clamped date.
		{"date('2018-01-31') + duration('P1M1D')", "2018-03-01"},
		// The CIP's own example: the additions are not associative.
		{"(date('2011-01-31') + duration('P1M')) + duration('P12M')", "2012-02-28"},
		{"date('2011-01-31') + (duration('P1M') + duration('P12M'))", "2012-02-29"},
		// The other two types keep their clock and zone.
		{"localdatetime('2018-01-31T10:30') + duration('P1M')", "2018-02-28T10:30"},
		{"localdatetime('2020-03-31T10:30') - duration('P1M')", "2020-02-29T10:30"},
		{"localdatetime('2018-08-31T23:30') + duration('P1MT1H')", "2018-10-01T00:30"},
		{"datetime('2018-01-31T00:30+05:00') + duration('P1M')", "2018-02-28T00:30+05:00"},
		{"datetime('2018-12-31T10:30Z') - duration('P1M')", "2018-11-30T10:30Z"},
		{"datetime('2018-01-31T10:30[Europe/Stockholm]') + duration('P3M')", "2018-04-30T10:30+02:00[Europe/Stockholm]"},
		// 02:30 occurs twice on 28 October 2018; without months or days the
		// first occurrence keeps its offset.
		{"datetime('2018-10-28T01:30[Europe/Stockholm]') + duration('PT1H') + duration('PT1H')", "2018-10-28T02:30+01:00[Europe/Stockholm]"},
		{"datetime('2018-10-28T01:30[Europe/Stockholm]') + duration('PT1H') + duration('PT0S')", "2018-10-28T02:30+02:00[Europe/Stockholm]"},
	})
}

func TestDurationBetweenLocalCalendar_3795(t *testing.T) {
	testfw.Begin(t).Parallel()
	checkScalarStrings(t, [][2]string{
		// Equal offsets: the UTC dates are 28 February and 31 March.
		{"duration.between(datetime('2018-03-01T00:30+05:00'), datetime('2018-04-01T00:30+05:00'))", "P1M"},
		{"duration.between(datetime('2018-04-01T00:30+05:00'), datetime('2018-03-01T00:30+05:00'))", "P-1M"},
		{"duration.inMonths(datetime('2018-03-01T00:30+05:00'), datetime('2018-04-01T00:30+05:00'))", "P1M"},
		// Different offsets: the second value moves to the zone of the first.
		{"duration.between(datetime('2018-03-01T00:30+05:00'), datetime('2018-03-31T19:30Z'))", "P1M"},
		{"duration.between(datetime('2018-03-31T19:30Z'), datetime('2018-03-01T00:30+05:00'))", "P-1M"},
		// A named zone across its daylight-saving changes (25 March and 28
		// October 2018): whole days are calendar days, the rest is elapsed time.
		{"duration.between(datetime('2018-03-01T12:00[Europe/Stockholm]'), datetime('2018-04-01T12:00[Europe/Stockholm]'))", "P1M"},
		{"duration.between(datetime('2018-03-24T12:00[Europe/Stockholm]'), datetime('2018-03-26T12:00[Europe/Stockholm]'))", "P2D"},
		{"duration.between(datetime('2018-10-29T12:00[Europe/Stockholm]'), datetime('2018-10-27T12:00[Europe/Stockholm]'))", "P-2D"},
		{"duration.between(datetime('2018-03-25T01:30[Europe/Stockholm]'), datetime('2018-03-25T03:30[Europe/Stockholm]'))", "PT1H"},
		{"duration.between(datetime('2018-10-27T23:00[Europe/Stockholm]'), datetime('2018-10-28T04:00[Europe/Stockholm]'))", "PT6H"},
	})
}
