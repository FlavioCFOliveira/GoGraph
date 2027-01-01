package expr

import (
	"math"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestFormatDuration_Int64Extremes_3775: formatDuration renders the int64
// extremes of every component exactly. Before rmp #3775 it negated the
// seconds in int64, which leaves math.MinInt64 negative, and wrote the hour,
// minute and second parts as "--…". The expected texts are those of
// graph/lpg/value since rmp #3770.
func TestFormatDuration_Int64Extremes_3775(t *testing.T) {
	testfw.Begin(t)
	for _, c := range []struct {
		name string
		d    DurationValue
		want string
	}{
		{"min-seconds", DurationValue{Seconds: math.MinInt64}, "PT-2562047788015215H-30M-8S"},
		{"min-seconds-half", DurationValue{Seconds: math.MinInt64, Nanos: 500_000_000}, "PT-2562047788015215H-30M-7.5S"},
		{"max-seconds", DurationValue{Seconds: math.MaxInt64, Nanos: 999_999_999}, "PT2562047788015215H30M7.999999999S"},
		{"min-days", DurationValue{Days: math.MinInt64}, "P-9223372036854775808D"},
		{"max-days", DurationValue{Days: math.MaxInt64}, "P9223372036854775807D"},
		{"min-months", DurationValue{Months: math.MinInt64}, "P-768614336404564650Y-8M"},
		{"max-months", DurationValue{Months: math.MaxInt64}, "P768614336404564650Y7M"},
		{"all-min", DurationValue{Months: math.MinInt64, Days: math.MinInt64, Seconds: math.MinInt64},
			"P-768614336404564650Y-8M-9223372036854775808DT-2562047788015215H-30M-8S"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := formatDuration(c.d); got != c.want {
				t.Fatalf("formatDuration(months %d, days %d, seconds %d, nanos %d) = %q, want %q", c.d.Months, c.d.Days, c.d.Seconds, c.d.Nanos, got, c.want)
			}
		})
	}
}
