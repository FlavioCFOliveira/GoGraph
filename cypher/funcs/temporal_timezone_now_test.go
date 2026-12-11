package funcs

import (
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// timezoneNowInstant is the fixed statement clock of the timezone-only
// tests: 23:30 UTC, so a zone east of UTC observes the next calendar day.
var timezoneNowInstant = time.Date(2024, 7, 1, 23, 30, 15, 123456789, time.UTC)

// timezoneNowCases lists, per zone, the value each constructor must yield for
// {timezone: zone} at [timezoneNowInstant] (CIP2015-08-06-date-time,
// "Getting the current temporal instant value").
var timezoneNowCases = []struct {
	zone string
	want map[string]string // constructor name → rendered value
}{
	{"Europe/Lisbon", map[string]string{ // WEST, +01:00 in July
		"date":          "2024-07-02",
		"localtime":     "00:30:15.123456789",
		"time":          "00:30:15.123456789+01:00",
		"localdatetime": "2024-07-02T00:30:15.123456789",
		"datetime":      "2024-07-02T00:30:15.123456789+01:00[Europe/Lisbon]",
	}},
	{"-10:00", map[string]string{
		"date":          "2024-07-01",
		"localtime":     "13:30:15.123456789",
		"time":          "13:30:15.123456789-10:00",
		"localdatetime": "2024-07-01T13:30:15.123456789",
		"datetime":      "2024-07-01T13:30:15.123456789-10:00",
	}},
	{"Z", map[string]string{
		"date":          "2024-07-01",
		"localtime":     "23:30:15.123456789",
		"time":          "23:30:15.123456789Z",
		"localdatetime": "2024-07-01T23:30:15.123456789",
		"datetime":      "2024-07-01T23:30:15.123456789Z",
	}},
	// An unknown zone name resolves to UTC, as in every other component map.
	{"Not/AZone", map[string]string{
		"date":          "2024-07-01",
		"localtime":     "23:30:15.123456789",
		"time":          "23:30:15.123456789Z",
		"localdatetime": "2024-07-01T23:30:15.123456789",
		"datetime":      "2024-07-01T23:30:15.123456789Z",
	}},
}

// TestTemporalConstructors_TimezoneOnlyMap pins that a component map whose
// only key is "timezone" yields the current instant in that zone for date(),
// localtime(), time(), localdatetime() and datetime(), and for their
// .statement / .transaction / .realtime clock sub-functions. Regression for
// rmp #3290: the map was built from defaulted components (1970-01-01, 00:00).
//
// Not parallel: it pins the process-global statement clock.
func TestTemporalConstructors_TimezoneOnlyMap(t *testing.T) {
	SetStatementNow(timezoneNowInstant)
	t.Cleanup(ClearStatementNow)
	for _, tc := range timezoneNowCases {
		arg := []expr.Value{expr.MapValue{"timezone": expr.StringValue(tc.zone)}}
		for base, want := range tc.want {
			for _, name := range []string{base, base + ".statement", base + ".transaction", base + ".realtime"} {
				fn, ok := DefaultRegistry.Resolve(name)
				if !ok {
					t.Fatalf("%s not registered", name)
				}
				got, err := fn(arg)
				if err != nil {
					t.Fatalf("%s({timezone: %q}): %v", name, tc.zone, err)
				}
				if s := got.(interface{ String() string }).String(); s != want {
					t.Errorf("%s({timezone: %q}) = %s, want %s", name, tc.zone, s, want)
				}
			}
		}
	}
}

// TestCurrentInZone pins the helper the engine calls with its frozen
// statement instant: it answers only a timezone-only map for the five
// constructor names.
func TestCurrentInZone(t *testing.T) {
	t.Parallel()
	for _, tc := range timezoneNowCases {
		for fn, want := range tc.want {
			got, ok := CurrentInZone(fn, timezoneNowInstant, expr.MapValue{"timezone": expr.StringValue(tc.zone)})
			if !ok {
				t.Fatalf("CurrentInZone(%s, {timezone: %q}) reported false", fn, tc.zone)
			}
			if s := got.(interface{ String() string }).String(); s != want {
				t.Errorf("CurrentInZone(%s, {timezone: %q}) = %s, want %s", fn, tc.zone, s, want)
			}
		}
	}
	tz := expr.MapValue{"timezone": expr.StringValue("UTC")}
	for _, tc := range []struct {
		name string
		fn   string
		arg  expr.Value
	}{
		{"other key", "date", expr.MapValue{"timezone": expr.StringValue("UTC"), "year": expr.IntegerValue(2020)}},
		{"no timezone", "date", expr.MapValue{"year": expr.IntegerValue(2020)}},
		{"empty map", "date", expr.MapValue{}},
		{"string", "date", expr.StringValue("2020-01-01")},
		{"null", "date", expr.Null},
		{"other function", "duration", tz},
	} {
		if v, ok := CurrentInZone(tc.fn, timezoneNowInstant, tc.arg); ok {
			t.Errorf("%s: CurrentInZone(%s, %v) = %v, true; want false", tc.name, tc.fn, tc.arg, v)
		}
	}
}
