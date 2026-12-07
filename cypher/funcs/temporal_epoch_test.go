package funcs

import (
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// TestFnDateTime_EpochMap pins datetime({epochSeconds|epochMillis, …})
// (openCypher CIP2015-08-06-date-time, "Creating temporal instant values
// from timestamps"): the epoch is a UTC instant, rendered in the
// timezone key when given, and the other component keys override the
// resulting wall clock as for a {datetime: …} base (Neo4j DateTimeValue
// builder). Regression for rmp #3282, where the epoch keys were ignored
// and 1970-01-01T00:00Z was returned.
func TestFnDateTime_EpochMap(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		m    expr.MapValue
		want string
	}{
		{"epochMillis", expr.MapValue{"epochMillis": expr.IntegerValue(1265000000000)}, "2010-02-01T04:53:20Z"},
		{"epochMillis fraction", expr.MapValue{"epochMillis": expr.IntegerValue(1265000000123)}, "2010-02-01T04:53:20.123Z"},
		{"epochSeconds", expr.MapValue{"epochSeconds": expr.IntegerValue(1265000000)}, "2010-02-01T04:53:20Z"},
		{"epochSeconds nanosecond", expr.MapValue{
			"epochSeconds": expr.IntegerValue(1265000000), "nanosecond": expr.IntegerValue(123456789),
		}, "2010-02-01T04:53:20.123456789Z"},
		{"epochSeconds millisecond microsecond", expr.MapValue{
			"epochSeconds": expr.IntegerValue(1265000000), "millisecond": expr.IntegerValue(123),
			"microsecond": expr.IntegerValue(456),
		}, "2010-02-01T04:53:20.123456Z"},
		{"epochMillis nanosecond replaces fraction", expr.MapValue{
			"epochMillis": expr.IntegerValue(1265000000123), "nanosecond": expr.IntegerValue(5),
		}, "2010-02-01T04:53:20.000000005Z"},
		{"epoch zero", expr.MapValue{"epochSeconds": expr.IntegerValue(0)}, "1970-01-01T00:00Z"},
		{"negative epochSeconds", expr.MapValue{"epochSeconds": expr.IntegerValue(-1)}, "1969-12-31T23:59:59Z"},
		{"negative epochSeconds nanosecond", expr.MapValue{
			"epochSeconds": expr.IntegerValue(-1), "nanosecond": expr.IntegerValue(5),
		}, "1969-12-31T23:59:59.000000005Z"},
		{"negative epochMillis", expr.MapValue{"epochMillis": expr.IntegerValue(-1)}, "1969-12-31T23:59:59.999Z"},
		{"negative epochMillis far", expr.MapValue{"epochMillis": expr.IntegerValue(-237821673987)}, "1962-06-19T10:25:26.013Z"},
		{"timezone offset", expr.MapValue{
			"epochSeconds": expr.IntegerValue(1265000000), "timezone": expr.StringValue("+01:00"),
		}, "2010-02-01T05:53:20+01:00"},
		{"timezone named", expr.MapValue{
			"epochMillis": expr.IntegerValue(1265000000000), "timezone": expr.StringValue("Europe/Stockholm"),
		}, "2010-02-01T05:53:20+01:00[Europe/Stockholm]"},
		{"field override", expr.MapValue{
			"epochSeconds": expr.IntegerValue(1265000000), "year": expr.IntegerValue(2000), "hour": expr.IntegerValue(1),
		}, "2000-02-01T01:53:20Z"},
		{"field override in timezone", expr.MapValue{
			"epochSeconds": expr.IntegerValue(1265000000), "hour": expr.IntegerValue(1),
			"timezone": expr.StringValue("+01:00"),
		}, "2010-02-01T01:53:20+01:00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := fnDateTime([]expr.Value{tc.m})
			if err != nil {
				t.Fatalf("datetime(%v): %v", tc.m, err)
			}
			dt, ok := got.(expr.DateTimeValue)
			if !ok {
				t.Fatalf("datetime(%v) returned %T (%v)", tc.m, got, got)
			}
			if s := dt.String(); s != tc.want {
				t.Errorf("datetime(%v) = %s, want %s", tc.m, s, tc.want)
			}
		})
	}
}

// TestFnDateTime_EpochMapNull pins that a null epoch component yields
// NULL, as other null map components do.
func TestFnDateTime_EpochMapNull(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"epochSeconds", "epochMillis"} {
		got, err := fnDateTime([]expr.Value{expr.MapValue{key: expr.Null}})
		if err != nil {
			t.Fatalf("datetime({%s: null}): %v", key, err)
		}
		if got != expr.Null {
			t.Errorf("datetime({%s: null}) = %v, want NULL", key, got)
		}
	}
}

// TestFnDateTime_EpochMapErrors pins the selection conflicts and the
// non-Integer epoch rejection as ArgumentError (Neo4j
// TemporalValue.SelectDateTimeDTBuilder and DateTimeValue builder).
func TestFnDateTime_EpochMapErrors(t *testing.T) {
	t.Parallel()
	base := expr.NewDateTime(2010, 2, 1, 0, 0, 0, 0, nil)
	cases := []struct {
		name string
		m    expr.MapValue
	}{
		{"epochSeconds with epochMillis", expr.MapValue{
			"epochSeconds": expr.IntegerValue(1), "epochMillis": expr.IntegerValue(1),
		}},
		{"epochMillis with datetime", expr.MapValue{"epochMillis": expr.IntegerValue(1), "datetime": base}},
		{"epochSeconds with date", expr.MapValue{
			"epochSeconds": expr.IntegerValue(1), "date": expr.NewDate(2010, 2, 1),
		}},
		{"epochSeconds with time", expr.MapValue{"epochSeconds": expr.IntegerValue(1), "time": base}},
		{"epochMillis string", expr.MapValue{"epochMillis": expr.StringValue("1265000000000")}},
		{"epochSeconds float", expr.MapValue{"epochSeconds": expr.FloatValue(1.5)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := fnDateTime([]expr.Value{tc.m})
			if err == nil {
				t.Fatalf("datetime(%v) = %v, want ArgumentError", tc.m, got)
			}
			var ee *expr.EvalError
			if !errors.As(err, &ee) || !strings.HasPrefix(ee.Msg, "ArgumentError: InvalidArgumentValue: datetime(): ") {
				t.Errorf("datetime(%v) error = %v, want ArgumentError: InvalidArgumentValue", tc.m, err)
			}
		})
	}
}
