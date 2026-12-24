package query

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/propeq"
)

// TestTemporalComparability_3186 pins how a PropTemporal takes part in WithRange
// and equality: ordered against the same temporal kind, unordered against a
// string (even the tagged string that stored the same temporal before
// rmp #3186) or another kind, and a range [v, v] agreeing with equality.
func TestTemporalComparability_3186(t *testing.T) {
	t.Parallel()
	d := func(days int64) lpg.PropertyValue {
		return lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalDate, Days: days})
	}
	if c, ok := compareValues(d(1), d(2)); !ok || c != -1 {
		t.Fatalf("date 1 vs 2 = %d, %v", c, ok)
	}
	if !valueInRange(d(5), d(1), d(9)) || valueInRange(d(10), d(1), d(9)) {
		t.Fatal("date range test wrong")
	}
	if !propeq.Equal(d(3), d(3)) || propeq.Equal(d(3), d(4)) {
		t.Fatal("date equality wrong")
	}
	if !valueInRange(d(3), d(3), d(3)) {
		t.Fatal("range [v, v] disagrees with equality")
	}
	tagged := lpg.StringValue("\x011970-01-04")
	if _, ok := compareValues(d(3), tagged); ok || propeq.Equal(d(3), tagged) {
		t.Fatal("a temporal compared with or equalled a string")
	}
	lt := lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalLocalTime, Nanos: 3})
	if _, ok := compareValues(d(3), lt); ok || propeq.Equal(d(3), lt) {
		t.Fatal("two temporal kinds compared")
	}
	dur := lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalDuration, Days: 1})
	if _, ok := compareValues(dur, dur); ok || !propeq.Equal(dur, dur) {
		t.Fatal("a Duration must be equal to itself and unordered")
	}
}
