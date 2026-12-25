package funcs_test

import (
	"math/big"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestDurationInDaysRoundsTowardsZero_4134 compares duration.inDays with exact arithmetic, for
// pairs in both directions whose difference lies near a whole number of days. With b before a and
// a fraction of a second missing to a whole day it gave one day too many.
func TestDurationInDaysRoundsTowardsZero_4134(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const day = int64(24 * time.Hour)
	// near returns a time of some days from another, give or take a little.
	near := func() int64 {
		little := []int64{0, 1, 500_000_000, 999_999_999, 1_000_000_000, 1_500_000_000, day / 2}[r.IntN(7)]
		return (r.Int64N(41)-20)*day + little*(r.Int64N(3)-1)
	}
	base := time.Date(2020, 1, 15, 0, 0, 0, 0, time.UTC)
	whole := func(nanos int64) int64 { // towards zero
		return new(big.Int).Quo(big.NewInt(nanos), big.NewInt(day)).Int64()
	}
	check := func(what string, want int64, args ...expr.Value) {
		t.Helper()
		d, ok := mustCall(t, "duration.indays", args...).(expr.DurationValue)
		if !ok || d != expr.NewDuration(0, want, 0, 0) {
			t.Errorf("%s: duration.inDays%v = %v, want %d days", what, args, d, want)
		}
	}
	zoned := func(t time.Time, r *rand.Rand) expr.Value {
		return expr.DateTimeValue{T: t.In(time.FixedZone("", r.IntN(24)*3600-12*3600))}
	}
	for range 3000 {
		from, span := r.Int64N(day), near()
		a, b := base.Add(time.Duration(from)), base.Add(time.Duration(from+span))
		check("local date-times", whole(span), expr.LocalDateTimeValue{T: a}, expr.LocalDateTimeValue{T: b})
		check("date-times", whole(span), zoned(a, r), zoned(b, r))
		midnight := expr.DateFromTime(a)
		check("a date and a local date-time", whole(from+span), midnight, expr.LocalDateTimeValue{T: b})
		check("a local date-time and a date", whole(-from-span), expr.LocalDateTimeValue{T: b}, midnight)
		at := r.Int64N(day)
		check("local times", 0, expr.LocalTimeValue{Nanos: from}, expr.LocalTimeValue{Nanos: at})
		secs, nanos := span/int64(time.Second), span%int64(time.Second)
		check("a duration", whole(span), expr.NewDuration(0, 0, secs, int32(nanos)))
	}
	at := func(s string) expr.Value {
		v, err := time.Parse("2006-01-02T15:04:05.999999999", s)
		if err != nil {
			t.Fatal(err)
		}
		return expr.LocalDateTimeValue{T: v}
	}
	check("the report", 0, at("2020-01-01T23:59:59.5"), at("2020-01-01T00:00:00"))
	check("the report", -9, at("2020-01-10T23:59:59.000000001"), at("2020-01-01T00:00:00"))
}
