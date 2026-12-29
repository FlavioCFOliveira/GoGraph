package funcs

import (
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// civilDays returns the days from 1970-01-01 to a date of the proleptic Gregorian
// calendar, counted by whole eras of 400 years and not by package time.
func civilDays(year, month, day int64) int64 {
	if month <= 2 {
		year--
		month += 12
	}
	era := year / 400
	if year%400 < 0 {
		era--
	}
	y := year - era*400
	return era*146097 + y*365 + y/4 - y/100 + (153*(month-3)+2)/5 + day - 1 - 719468
}

// TestLongSpans_4114: the seconds between two instants are right however far apart they are,
// whatever their offsets. From 200 years on the offsets were not counted, and a year before
// -4800 lost a day.
func TestLongSpans_4114(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	type instant struct {
		t           time.Time
		secs, nanos int64
	}
	draw := func() instant {
		var limit int64 = 999999999
		switch r.IntN(3) {
		case 0:
			limit = 400
		case 1:
			limit = 12000
		}
		year, month, day := r.Int64N(2*limit+1)-limit, 1+r.Int64N(12), 1+r.Int64N(28)
		sec, nano, offset := r.Int64N(86400), r.Int64N(1e9), 60*(r.Int64N(2*18*60+1)-18*60)
		return instant{
			time.Date(int(year), time.Month(month), int(day), 0, 0, int(sec), int(nano), time.FixedZone("", int(offset))),
			civilDays(year, month, day)*86400 + sec - offset, nano,
		}
	}
	for range 20_000 {
		a, b := draw(), draw()
		secs, nanos := b.secs-a.secs, b.nanos-a.nanos
		if nanos < 0 {
			secs, nanos = secs-1, nanos+1e9
		}
		if s, n := subSecsAndNanos(a.t, b.t); s != secs || int64(n) != nanos {
			t.Fatalf("from %v to %v: %d s %d ns, want %d s %d ns", a.t, b.t, s, n, secs, nanos)
		}
	}
}
