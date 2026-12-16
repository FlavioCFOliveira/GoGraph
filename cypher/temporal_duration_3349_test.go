package cypher_test

// temporal_duration_3349_test.go — regression tests for rmp #3349: duration()
// ignored non-numeric map components, dropped the `quarters` component, and
// overflowed silently in construction and in temporal ± duration arithmetic.

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
)

// TestDurationNonNumericComponent_3349: a non-numeric, non-null map component
// raises the same TypeError as a non-map, non-string argument (duration(true)),
// whether the duration is returned or added to a temporal value.
func TestDurationNonNumericComponent_3349(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	_, _, ref := run3040(t, eng, "RETURN duration(true) AS v")
	var refTE *funcs.TypeError
	if !errors.As(ref, &refTE) {
		t.Fatalf("duration(true): error %v (%T), want *funcs.TypeError", ref, ref)
	}
	for _, q := range []string{
		"RETURN duration({months: 'x'}) AS v",
		"RETURN duration({days: true}) AS v",
		"RETURN duration({seconds: [1]}) AS v",
		"RETURN duration({quarters: {a: 1}}) AS v",
		"RETURN date('2012-02-01') + duration({months: 'x'}) AS v",
		"WITH {hours: 'x'} AS m RETURN duration(m) AS v",
	} {
		_, _, err := run3040(t, eng, q)
		var te *funcs.TypeError
		if !errors.As(err, &te) {
			t.Errorf("%s: error %v (%T), want *funcs.TypeError", q, err, err)
		}
	}
}

// TestDurationQuarters_3349: `quarters` is a month-group component worth three
// months (CIP2015-08-06 § Constructing Duration values).
func TestDurationQuarters_3349(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	for _, tc := range []struct{ q, want string }{
		{"RETURN duration({quarters: 1}) AS v", "P3M"},
		{"RETURN duration({years: 1, quarters: 2, months: 1}) AS v", "P1Y7M"},
		{"RETURN duration({quarters: -3}) AS v", "P-9M"},
		{"RETURN date('2012-02-01') + duration({quarters: 1}) AS v", "2012-05-01"},
	} {
		if got := singleValue3040(t, eng, tc.q, "v"); got.String() != tc.want {
			t.Errorf("%s = %v, want %s", tc.q, got, tc.want)
		}
	}
}

// TestDurationUnparsableStringIsNull_3349 pins the retained behaviour: an
// unparsable duration string yields NULL, not an error.
func TestDurationUnparsableStringIsNull_3349(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	if got := singleValue3040(t, eng, "RETURN duration('not a duration') AS v", "v"); !expr.IsNull(got) {
		t.Errorf("duration('not a duration') = %v, want null", got)
	}
}

// isArithmeticOverflow reports whether err is the evaluator's overflow error,
// the one integer arithmetic raises (`9223372036854775807 + 1`).
func isArithmeticOverflow(err error) bool {
	var ee *expr.EvalError
	return errors.As(err, &ee) && strings.HasPrefix(ee.Msg, "ArithmeticOverflow:")
}

// TestDurationConstructionOverflow_3349: a component total outside Int64 is an
// ArithmeticOverflow error, not a wrapped value.
func TestDurationConstructionOverflow_3349(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	if _, _, ref := run3040(t, eng, "RETURN 9223372036854775807 + 1 AS v"); !isArithmeticOverflow(ref) {
		t.Fatalf("integer overflow reference: error %v, want ArithmeticOverflow", ref)
	}
	for _, q := range []string{
		"RETURN duration({months: 9223372036854775807}) AS v",
		"RETURN duration({years: 1000000000000000000}) AS v",
		"RETURN duration({quarters: 4000000000000000000}) AS v",
		"RETURN duration({days: 1.0e19}) AS v",
		"RETURN duration({weeks: -2000000000000000000}) AS v",
		"RETURN duration({hours: 10000000000000000}) AS v",
		"RETURN duration({seconds: 1.0e300}) AS v",
		"RETURN date('2012-02-01') + duration({months: 9223372036854775807}) AS v",
	} {
		if _, _, err := run3040(t, eng, q); !isArithmeticOverflow(err) {
			t.Errorf("%s: error %v, want ArithmeticOverflow", q, err)
		}
	}
}

// TestTemporalDurationArithmeticOverflow_3349: every temporal ± duration pair
// whose result leaves the supported ±999,999,999-year range raises
// ArithmeticOverflow — through the months-to-years carry, the day shift, the
// second shift, and the negation of a subtracted duration.
func TestTemporalDurationArithmeticOverflow_3349(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	temporals := []string{
		"date('2012-02-01')",
		"localdatetime('2012-02-01T10:00')",
		"datetime('2012-02-01T10:00+01:00')",
	}
	durations := []struct{ name, plus, minus string }{
		{"months carry", "duration({months: 9000000000000000000})", "duration({months: 9000000000000000000})"},
		{"years range", "duration({years: 1000010000})", "duration({years: 1000010000})"},
		{"days", "duration({days: 1000000000000})", "duration({days: 1000000000000})"},
		{"seconds", "duration({seconds: 9000000000000000000})", "duration({seconds: 9000000000000000000})"},
		{"min negation", "duration({months: 9000000000000000000})", "duration({months: -9.223372036854775808e18})"},
	}
	for _, tv := range temporals {
		for _, d := range durations {
			for _, q := range []string{
				"RETURN " + tv + " + " + d.plus + " AS v",
				"RETURN " + d.plus + " + " + tv + " AS v",
				"RETURN " + tv + " - " + d.minus + " AS v",
			} {
				if d.name == "min negation" && !strings.Contains(q, " - ") {
					continue
				}
				if _, _, err := run3040(t, eng, q); !isArithmeticOverflow(err) {
					t.Errorf("%s: error %v, want ArithmeticOverflow", q, err)
				}
			}
		}
	}
	// The range edges: one step past either end overflows, the edge itself does not.
	if _, _, err := run3040(t, eng, "RETURN date('+999999999-12-31') + duration({days: 1}) AS v"); !isArithmeticOverflow(err) {
		t.Errorf("max date + P1D: error %v, want ArithmeticOverflow", err)
	}
	if _, _, err := run3040(t, eng, "RETURN date('-999999999-01-01') - duration({months: 1}) AS v"); !isArithmeticOverflow(err) {
		t.Errorf("min date - P1M: error %v, want ArithmeticOverflow", err)
	}
	if got := singleValue3040(t, eng, "RETURN date('+999999999-12-30') + duration({days: 1}) AS v", "v"); got.String() != "+999999999-12-31" {
		t.Errorf("date('+999999999-12-30') + P1D = %v, want +999999999-12-31", got)
	}
}

// TestTemporalDurationLargeSecondsExact_3349: a seconds component beyond the
// int64 nanosecond range (about 292 years) is applied exactly, not wrapped.
func TestTemporalDurationLargeSecondsExact_3349(t *testing.T) {
	t.Parallel()
	eng := newEngine3040(t)
	const secs = int64(100_000_000_000) // ~3169 years; secs*1e9 overflows int64
	base := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	wantInstant := time.Unix(base.Unix()+secs, 0).UTC()
	wantDate := base.AddDate(0, 0, int(secs/86_400))
	zone := time.FixedZone("", 3600)
	wantDT := time.Unix(time.Date(2000, 1, 1, 0, 0, 0, 0, zone).Unix()+secs, 0).In(zone)
	// 1e10 s ≡ 64000 s (17:46:40) modulo one day.
	for _, tc := range []struct{ q, want string }{
		{"RETURN date('2000-01-01') + duration({seconds: 100000000000}) AS v", expr.DateFromTime(wantDate).String()},
		{"RETURN date('2000-01-01') + duration({seconds: 100000000000, nanoseconds: 1}) AS v", expr.DateFromTime(wantDate).String()},
		{"RETURN localdatetime('2000-01-01T00:00') + duration({seconds: 100000000000}) AS v", expr.LocalDateTimeValue{T: wantInstant}.String()},
		{"RETURN datetime('2000-01-01T00:00+01:00') + duration({seconds: 100000000000}) AS v", expr.DateTimeValue{T: wantDT}.String()},
		{"RETURN localtime('00:00') + duration({seconds: 10000000000}) AS v", "17:46:40"},
		{"RETURN localtime('00:00') - duration({seconds: 10000000000}) AS v", "06:13:20"},
		{"RETURN time('00:00Z') + duration({seconds: 10000000000}) AS v", "17:46:40Z"},
		{"RETURN time('00:00Z') - duration({seconds: 10000000000}) AS v", "06:13:20Z"},
	} {
		if got := singleValue3040(t, eng, tc.q, "v"); got.String() != tc.want {
			t.Errorf("%s = %v, want %s", tc.q, got, tc.want)
		}
	}
}
