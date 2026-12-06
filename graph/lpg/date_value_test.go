package lpg

import (
	"testing"
	"time"
)

// TestDateValue_FoldsIntoEpochDayColumn is the #1649 evidence that a Go-API
// DateValue is recognised by classify and folds into the compact int32
// epoch-day column (≈4 bytes/value) rather than the 16-byte-header string
// column — the storage win behind reclaiming ~30% of example 26's heap.
func TestDateValue_FoldsIntoEpochDayColumn(t *testing.T) {
	cases := []struct {
		y    int
		m    time.Month
		d    int
		days int32
	}{
		{1970, time.January, 1, 0},
		{2020, time.June, 15, int32(daysFromCivil(2020, 6, 15))},
		{1, time.January, 1, int32(daysFromCivil(1, 1, 1))},
		{2026, time.December, 31, int32(daysFromCivil(2026, 12, 31))},
	}
	for _, c := range cases {
		// A DateValue built from a timestamp WITH a time-of-day component must
		// ignore the clock and zone and fold on the calendar date alone.
		pv := DateValue(time.Date(c.y, c.m, c.d, 13, 45, 30, 0, time.UTC))
		if pv.Kind() != PropTemporal {
			t.Fatalf("%04d-%02d-%02d: DateValue kind = %v, want PropTemporal", c.y, c.m, c.d, pv.Kind())
		}
		kind, days, ok := classify(pv)
		if !ok || kind != dateKind {
			t.Fatalf("%04d-%02d-%02d: did not fold into the date column: kind=%d ok=%v", c.y, c.m, c.d, kind, ok)
		}
		if days != c.days {
			t.Errorf("%04d-%02d-%02d: epoch-day = %d, want %d", c.y, c.m, c.d, days, c.days)
		}
		// The folded epoch-day reconstitutes exactly the value stored.
		if got := dateVal(days); got != pv {
			t.Errorf("%04d-%02d-%02d: stored %v, column reconstructs %v", c.y, c.m, c.d, pv, got)
		}
	}
}

// TestDateValue_MatchesCypherDateEncoding asserts that a Go-API DateValue is the
// value the Cypher write path produces for the same date: a PropTemporal Date
// (rmp #3186), so it reads back as a native Cypher Date and shares the folded
// int32 column with Cypher-written dates.
func TestDateValue_MatchesCypherDateEncoding(t *testing.T) {
	got, ok := DateValue(time.Date(2026, time.June, 22, 0, 0, 0, 0, time.UTC)).Temporal()
	if !ok || got.Kind != TemporalDate || got.String() != "2026-06-22" {
		t.Fatalf("DateValue = %+v (ok=%v), want the Date 2026-06-22", got, ok)
	}
}
