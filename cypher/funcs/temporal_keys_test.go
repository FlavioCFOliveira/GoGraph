package funcs

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// TestTemporalConstructors_MapKeys pins the component-map keys accepted by
// date(), localtime(), time(), localdatetime() and datetime() (openCypher
// CIP2015-08-06-date-time, "Available components per instant type"; Neo4j
// temporal builder for the rejection). Regression for rmp #3288, where
// epoch, unknown and cross-group keys were silently ignored.
func TestTemporalConstructors_MapKeys(t *testing.T) {
	t.Parallel()
	i := func(n int64) expr.Value { return expr.IntegerValue(n) }
	d := expr.NewDate(1984, 11, 11)
	lt := expr.NewLocalTime(12, 31, 14, 0)
	ldt := expr.NewLocalDateTime(1984, 11, 11, 12, 31, 14, 0)
	cases := []struct {
		name    string
		fnName  string
		fn      func([]expr.Value) (expr.Value, error)
		m       expr.MapValue
		want    string // rendered result; empty when an error is expected
		errPart string // substring of the ArgumentError message
	}{
		// Date constructor.
		{"date calendar", "date", fnDate, expr.MapValue{"year": i(1984), "month": i(10), "day": i(11)}, "1984-10-11", ""},
		{"date quarter", "date", fnDate, expr.MapValue{"year": i(1984), "quarter": i(3), "dayOfQuarter": i(45)}, "1984-08-14", ""},
		{"date week", "date", fnDate, expr.MapValue{"year": i(1984), "week": i(10), "dayOfWeek": i(3)}, "1984-03-07", ""},
		{"date ordinalDay", "date", fnDate, expr.MapValue{"year": i(1984), "ordinalDay": i(202)}, "1984-07-20", ""},
		{"date dayOfYear alias", "date", fnDate, expr.MapValue{"year": i(1984), "dayOfYear": i(202)}, "1984-07-20", ""},
		{"date selector", "date", fnDate, expr.MapValue{"date": d, "day": i(28)}, "1984-11-28", ""},
		{"date timezone only", "date", fnDate, expr.MapValue{"timezone": expr.StringValue("+01:00")}, "1970-01-01", ""},
		{"date epochSeconds", "date", fnDate, expr.MapValue{"epochSeconds": i(0)}, "", "epochSeconds is not supported for Date"},
		{"date epochMillis", "date", fnDate, expr.MapValue{"epochMillis": i(1265000000000)}, "", "epochMillis is not supported for Date"},
		{"date unknown", "date", fnDate, expr.MapValue{"year": i(2020), "foo": i(1)}, "", "no such temporal component: foo"},
		{"date case variant", "date", fnDate, expr.MapValue{"YEAR": i(2020)}, "", "no such temporal component: YEAR"},
		{"date weekday alias", "date", fnDate, expr.MapValue{"year": i(2020), "week": i(2), "weekday": i(3)}, "", "no such temporal component: weekday"},
		{"date quarterday alias", "date", fnDate, expr.MapValue{"year": i(2020), "quarter": i(2), "quarterday": i(3)}, "", "no such temporal component: quarterday"},
		{"date hour", "date", fnDate, expr.MapValue{"year": i(2020), "hour": i(12)}, "", "hour is not supported for Date"},
		{"date time selector", "date", fnDate, expr.MapValue{"time": lt}, "", "time is not supported for Date"},
		{"date datetime selector", "date", fnDate, expr.MapValue{"datetime": ldt}, "", "datetime is not supported for Date"},
		{"date timezone with year", "date", fnDate, expr.MapValue{"year": i(2020), "timezone": expr.StringValue("+01:00")}, "", "timezone is not supported for Date"},
		{"date smallest bad key reported", "date", fnDate, expr.MapValue{"zz": i(1), "hour": i(1), "aa": i(1)}, "", "no such temporal component: aa"},

		// LocalTime constructor.
		{"localtime fields", "localtime", fnLocalTime, expr.MapValue{"hour": i(12), "minute": i(31), "second": i(14), "millisecond": i(645)}, "12:31:14.645", ""},
		{"localtime selector", "localtime", fnLocalTime, expr.MapValue{"time": lt, "second": i(42)}, "12:31:42", ""},
		{"localtime selector from localdatetime", "localtime", fnLocalTime, expr.MapValue{"time": ldt}, "12:31:14", ""},
		{"localtime timezone only", "localtime", fnLocalTime, expr.MapValue{"timezone": expr.StringValue("+01:00")}, "00:00", ""},
		{"localtime epochSeconds", "localtime", fnLocalTime, expr.MapValue{"epochSeconds": i(1265000000)}, "", "epochSeconds is not supported for LocalTime"},
		{"localtime epochMillis", "localtime", fnLocalTime, expr.MapValue{"epochMillis": i(1)}, "", "epochMillis is not supported for LocalTime"},
		{"localtime unknown", "localtime", fnLocalTime, expr.MapValue{"hour": i(12), "foo": i(1)}, "", "no such temporal component: foo"},
		{"localtime case variant", "localtime", fnLocalTime, expr.MapValue{"Hour": i(12)}, "", "no such temporal component: Hour"},
		{"localtime year", "localtime", fnLocalTime, expr.MapValue{"hour": i(12), "year": i(2020)}, "", "year is not supported for LocalTime"},
		{"localtime date selector", "localtime", fnLocalTime, expr.MapValue{"date": d}, "", "date is not supported for LocalTime"},
		{"localtime datetime selector", "localtime", fnLocalTime, expr.MapValue{"datetime": ldt}, "", "datetime is not supported for LocalTime"},
		{"localtime timezone with hour", "localtime", fnLocalTime, expr.MapValue{"hour": i(12), "timezone": expr.StringValue("+01:00")}, "", "timezone is not supported for LocalTime"},

		// Time constructor.
		{"time fields", "time", fnTime, expr.MapValue{"hour": i(12), "minute": i(31), "timezone": expr.StringValue("+01:00")}, "12:31+01:00", ""},
		{"time selector timezone", "time", fnTime, expr.MapValue{"time": lt, "timezone": expr.StringValue("+05:00")}, "12:31:14+05:00", ""},
		{"time timezone only", "time", fnTime, expr.MapValue{"timezone": expr.StringValue("+01:00")}, "00:00+01:00", ""},
		{"time epochSeconds", "time", fnTime, expr.MapValue{"epochSeconds": i(1265000000)}, "", "epochSeconds is not supported for Time"},
		{"time epochMillis", "time", fnTime, expr.MapValue{"epochMillis": i(1), "timezone": expr.StringValue("Z")}, "", "epochMillis is not supported for Time"},
		{"time unknown", "time", fnTime, expr.MapValue{"hour": i(12), "foo": i(1)}, "", "no such temporal component: foo"},
		{"time case variant", "time", fnTime, expr.MapValue{"hour": i(12), "TimeZone": expr.StringValue("Z")}, "", "no such temporal component: TimeZone"},
		{"time day", "time", fnTime, expr.MapValue{"hour": i(12), "day": i(3)}, "", "day is not supported for Time"},
		{"time date selector", "time", fnTime, expr.MapValue{"date": d}, "", "date is not supported for Time"},
		{"time datetime selector", "time", fnTime, expr.MapValue{"datetime": ldt}, "", "datetime is not supported for Time"},

		// LocalDateTime constructor.
		{"localdatetime fields", "localdatetime", fnLocalDateTime, expr.MapValue{
			"year": i(1984), "week": i(10), "dayOfWeek": i(3), "hour": i(12), "minute": i(31), "second": i(14), "millisecond": i(645),
		}, "1984-03-07T12:31:14.645", ""},
		{"localdatetime date and time selectors", "localdatetime", fnLocalDateTime, expr.MapValue{"date": d, "time": lt}, "1984-11-11T12:31:14", ""},
		{"localdatetime datetime selector", "localdatetime", fnLocalDateTime, expr.MapValue{"datetime": ldt, "day": i(28), "second": i(42)}, "1984-11-28T12:31:42", ""},
		{"localdatetime dayOfYear alias", "localdatetime", fnLocalDateTime, expr.MapValue{"year": i(1984), "dayOfYear": i(202), "hour": i(12)}, "1984-07-20T12:00", ""},
		{"localdatetime timezone only", "localdatetime", fnLocalDateTime, expr.MapValue{"timezone": expr.StringValue("+01:00")}, "1970-01-01T00:00", ""},
		{"localdatetime epochSeconds", "localdatetime", fnLocalDateTime, expr.MapValue{"epochSeconds": i(1265000000)}, "", "epochSeconds is not supported for LocalDateTime"},
		{"localdatetime epochMillis", "localdatetime", fnLocalDateTime, expr.MapValue{"epochMillis": i(1265000000000)}, "", "epochMillis is not supported for LocalDateTime"},
		{"localdatetime unknown", "localdatetime", fnLocalDateTime, expr.MapValue{"year": i(2020), "foo": i(1)}, "", "no such temporal component: foo"},
		{"localdatetime case variant", "localdatetime", fnLocalDateTime, expr.MapValue{"Year": i(2020)}, "", "no such temporal component: Year"},
		{"localdatetime weekday alias", "localdatetime", fnLocalDateTime, expr.MapValue{"year": i(2020), "week": i(2), "weekday": i(3)}, "", "no such temporal component: weekday"},
		{"localdatetime timezone with year", "localdatetime", fnLocalDateTime, expr.MapValue{"year": i(2020), "timezone": expr.StringValue("+01:00")}, "", "timezone is not supported for LocalDateTime"},
		{"localdatetime null unknown key", "localdatetime", fnLocalDateTime, expr.MapValue{"year": i(2020), "foo": expr.Null}, "", "no such temporal component: foo"},

		// DateTime constructor.
		{"datetime fields", "datetime", fnDateTime, expr.MapValue{
			"year": i(1984), "month": i(10), "day": i(11), "hour": i(12), "minute": i(31), "timezone": expr.StringValue("+01:00"),
		}, "1984-10-11T12:31+01:00", ""},
		{"datetime dayOfYear alias", "datetime", fnDateTime, expr.MapValue{"year": i(1984), "dayOfYear": i(202), "hour": i(12)}, "1984-07-20T12:00Z", ""},
		{"datetime date and time selectors", "datetime", fnDateTime, expr.MapValue{"date": d, "time": lt}, "1984-11-11T12:31:14Z", ""},
		{"datetime datetime selector", "datetime", fnDateTime, expr.MapValue{"datetime": ldt, "day": i(28)}, "1984-11-28T12:31:14Z", ""},
		{"datetime epochSeconds", "datetime", fnDateTime, expr.MapValue{"epochSeconds": i(1265000000), "nanosecond": i(7)}, "2010-02-01T04:53:20.000000007Z", ""},
		{"datetime epochMillis timezone", "datetime", fnDateTime, expr.MapValue{"epochMillis": i(1265000000000), "timezone": expr.StringValue("+01:00")}, "2010-02-01T05:53:20+01:00", ""},
		{"datetime epoch combination still rejected", "datetime", fnDateTime, expr.MapValue{"epochSeconds": i(1), "epochMillis": i(1)}, "", "epochSeconds cannot be combined with epochMillis"},
		{"datetime unknown", "datetime", fnDateTime, expr.MapValue{"year": i(2020), "foo": i(1)}, "", "no such temporal component: foo"},
		{"datetime unknown with epoch", "datetime", fnDateTime, expr.MapValue{"epochSeconds": i(0), "foo": i(1)}, "", "no such temporal component: foo"},
		{"datetime case variant", "datetime", fnDateTime, expr.MapValue{"year": i(2020), "Month": i(2)}, "", "no such temporal component: Month"},
		{"datetime epoch case variant", "datetime", fnDateTime, expr.MapValue{"epochseconds": i(0)}, "", "no such temporal component: epochseconds"},
		{"datetime weekday alias", "datetime", fnDateTime, expr.MapValue{"year": i(2020), "week": i(2), "weekday": i(3)}, "", "no such temporal component: weekday"},
		{"datetime quarterday alias", "datetime", fnDateTime, expr.MapValue{"year": i(2020), "quarter": i(2), "quarterday": i(3)}, "", "no such temporal component: quarterday"},
		{"datetime null unknown key", "datetime", fnDateTime, expr.MapValue{"year": i(2020), "foo": expr.Null}, "", "no such temporal component: foo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := tc.fn([]expr.Value{tc.m})
			if tc.errPart == "" {
				if err != nil {
					t.Fatalf("%s(%v): unexpected error %v", tc.fnName, tc.m, err)
				}
				sv, ok := got.(fmt.Stringer)
				if !ok {
					t.Fatalf("%s(%v) = %v (%T), want %s", tc.fnName, tc.m, got, got, tc.want)
				}
				if s := sv.String(); s != tc.want {
					t.Errorf("%s(%v) = %s, want %s", tc.fnName, tc.m, s, tc.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("%s(%v) = %v, want ArgumentError containing %q", tc.fnName, tc.m, got, tc.errPart)
			}
			var ee *expr.EvalError
			prefix := "ArgumentError: InvalidArgumentValue: " + tc.fnName + "(): "
			if !errors.As(err, &ee) || !strings.HasPrefix(ee.Msg, prefix) || !strings.Contains(ee.Msg, tc.errPart) {
				t.Errorf("%s(%v) error = %v, want prefix %q containing %q", tc.fnName, tc.m, err, prefix, tc.errPart)
			}
		})
	}
}
