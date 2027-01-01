package value

import (
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// edgeTemporals3767 returns Date, LocalDateTime and DateTime values at and
// near the int64 ends of their epoch fields, where the calendar arithmetic and
// time.Time overflow, plus random draws over the whole int64 range.
func edgeTemporals3767(r *rand.Rand) []Temporal {
	const secDays = math.MaxInt64 / 86400
	const timeTop = math.MaxInt64 - 62135596800 // time.Unix wraps above it
	n := testfw.AtLeast(r, 300)
	out := make([]Temporal, 0, 10+6*4+3*n)
	for _, d := range []int64{math.MaxInt64, math.MinInt64, math.MaxInt64 - 719468, math.MinInt64 + 146096,
		secDays, secDays + 1, -secDays - 1, 11676842053506892, maxTemporalDay + 1, minTemporalDay - 1} {
		out = append(out, Temporal{Kind: TemporalDate, Days: d})
	}
	for _, s := range []int64{math.MaxInt64, math.MinInt64, timeTop, timeTop + 1, math.MinInt64 + 30592, maxTemporalSec + 1} {
		ns := r.Int64N(nanosPerSecond)
		out = append(out,
			Temporal{Kind: TemporalLocalDateTime, Seconds: s, Nanos: ns},
			Temporal{Kind: TemporalDateTime, Seconds: s, Nanos: ns, Offset: maxOffsetSeconds},
			Temporal{Kind: TemporalDateTime, Seconds: s, Nanos: ns, Offset: -maxOffsetSeconds, Zone: "Etc/GMT+12"},
			Temporal{Kind: TemporalDateTime, Seconds: s, Offset: int32(r.IntN(2*maxOffsetSeconds+1) - maxOffsetSeconds)})
	}
	for range n {
		out = append(out,
			Temporal{Kind: TemporalDate, Days: int64(r.Uint64())},
			Temporal{Kind: TemporalLocalDateTime, Seconds: int64(r.Uint64()), Nanos: r.Int64N(nanosPerSecond)},
			Temporal{Kind: TemporalDateTime, Seconds: int64(r.Uint64()), Nanos: r.Int64N(nanosPerSecond),
				Offset: int32(r.IntN(2*maxOffsetSeconds+1) - maxOffsetSeconds)})
	}
	return out
}

// TestTemporalTextExactOverInt64_3767: every valid Date, LocalDateTime and
// DateTime, whatever its year, renders a text that ParseTemporal and
// UnmarshalText read back to the same value, so the text never names another
// date and MarshalText (the UNIQUE key of cypher/exec) is injective.
func TestTemporalTextExactOverInt64_3767(t *testing.T) {
	env := testfw.Begin(t)
	for _, tv := range edgeTemporals3767(env.Rand()) {
		if !tv.Valid() {
			t.Fatalf("%+v is not Valid", tv)
		}
		s := tv.String()
		if got, ok := ParseTemporal(tv.Kind, s); !ok || got != tv {
			t.Fatalf("ParseTemporal(%d, %q) = %+v, %v; want %+v", tv.Kind, s, got, ok, tv)
		}
		txt, err := tv.MarshalText()
		if err != nil {
			t.Fatalf("MarshalText(%+v): %v", tv, err)
		}
		var back Temporal
		if err := back.UnmarshalText(txt); err != nil || back != tv {
			t.Fatalf("UnmarshalText(%q) = %+v, %v; want %+v", txt, back, err, tv)
		}
	}
	// The calendar of the largest day count is computed, not wrapped: the day
	// after it and the day before the smallest cannot be represented.
	if y, m, d := civilFromDays(math.MaxInt64); y < 25_000_000_000_000_000 || m < 1 || d < 1 {
		t.Fatalf("civilFromDays(MaxInt64) = %d-%d-%d", y, m, d)
	}
}

// oldDateTimeText3767 is the time.Time rendering String used before rmp #3767,
// kept as the reference for the years time.Time represents exactly.
func oldDateTimeText3767(t Temporal) string {
	w := time.Unix(t.Seconds+int64(t.Offset), t.Nanos).UTC()
	hdr := fmt.Sprintf("%04d-%02d-%02d", w.Year(), int(w.Month()), w.Day())
	if w.Year() > 9999 {
		hdr = fmt.Sprintf("+%d-%02d-%02d", w.Year(), int(w.Month()), w.Day())
	}
	return hdr + "T" + formatHMS(w.Hour(), w.Minute(), w.Second(), w.Nanosecond())
}

// TestTemporalTextMatchesTimeRendering_3767: for wall clocks time.Time
// represents exactly (|seconds| < 2^60, about ±3.6e10 years, the openCypher
// range included), the overflow-free rendering is byte-identical to the
// time.Time one it replaced, so the canonical text of every in-range value is
// unchanged.
func TestTemporalTextMatchesTimeRendering_3767(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	n := testfw.AtLeast(r, 2000)
	secs := make([]int64, 0, 10+2*n)
	secs = append(secs, 0, -1, 86399, -86400, minTemporalSec, maxTemporalSec, -62135596800, -62167219200, 253402300799, 253402300800)
	for range n {
		secs = append(secs, r.Int64N(1<<61)-1<<60, r.Int64N(maxTemporalSec-minTemporalSec)+minTemporalSec)
	}
	for _, s := range secs {
		ns := r.Int64N(nanosPerSecond)
		if r.IntN(3) == 0 {
			ns = 0
		}
		ldt := Temporal{Kind: TemporalLocalDateTime, Seconds: s, Nanos: ns}
		if got, want := ldt.String(), oldDateTimeText3767(ldt); got != want {
			t.Fatalf("%+v renders %q; time.Time renders %q", ldt, got, want)
		}
		off := int32(r.IntN(2*maxOffsetSeconds+1) - maxOffsetSeconds)
		dt := Temporal{Kind: TemporalDateTime, Seconds: s, Nanos: ns, Offset: off}
		if got, want := dt.String(), oldDateTimeText3767(dt)+formatOffset(int(off)); got != want {
			t.Fatalf("%+v renders %q; time.Time renders %q", dt, got, want)
		}
	}
}

// TestParseTemporalRefusesOverflow_3767: a text whose value does not fit the
// epoch fields is refused, never wrapped into another value: a date beyond the
// int64 day count, a date-time beyond the int64 second count, a year beyond
// int64, and a Duration component or sum beyond int64.
func TestParseTemporalRefusesOverflow_3767(t *testing.T) {
	testfw.Begin(t)
	y1, _, _ := civilFromDays(math.MaxInt64)
	y2, _, _ := civilFromDays(math.MinInt64)
	yMax, yMin := int64(y1), int64(y2)
	ldtTop := Temporal{Kind: TemporalLocalDateTime, Seconds: math.MaxInt64}.String()
	for _, c := range []struct {
		k TemporalKind
		s string
	}{
		{TemporalDate, "+" + strconv.FormatInt(yMax+1, 10) + "-01-01"},
		{TemporalDate, strconv.FormatInt(yMin-1, 10) + "-12-31"},
		{TemporalDate, "+99999999999999999999-01-01"},
		{TemporalLocalDateTime, "+" + strconv.FormatInt(yMax, 10) + "-01-01T00:00"},
		{TemporalLocalDateTime, ldtTop[:len(ldtTop)-2] + "59"}, // 52 seconds past MaxInt64 seconds
		{TemporalDateTime, ldtTop + "-01:00"},
		{TemporalDuration, "PT2562047788015215H30M8S"}, // MaxInt64+1 seconds
		{TemporalDuration, "PT9223372036854775807H"},
		{TemporalDuration, "PT-2562047788015215H-30M-9S"},
		{TemporalDuration, "P768614336404564651Y"},
		{TemporalDuration, "P9223372036854775807M1M"},
	} {
		if got, ok := ParseTemporal(c.k, c.s); ok {
			t.Errorf("ParseTemporal(%d, %q) = %+v; want a refusal", c.k, c.s, got)
		}
	}
}

// TestDurationTextInt64Ends_3770: a Duration at the int64 ends of its
// components renders a text that reads back to the same value; MinInt64
// seconds, whose int64 negation overflows, renders its exact magnitude.
func TestDurationTextInt64Ends_3770(t *testing.T) {
	testfw.Begin(t)
	minSec := Temporal{Kind: TemporalDuration, Seconds: math.MinInt64}
	if got, want := minSec.String(), "PT-2562047788015215H-30M-8S"; got != want {
		t.Fatalf("String(%+v) = %q; want %q", minSec, got, want)
	}
	for _, s := range []int64{math.MinInt64, math.MinInt64 + 1, math.MaxInt64, -1} {
		for _, ns := range []int64{0, 1, 5, nanosPerSecond - 1} {
			for _, md := range []int64{0, math.MinInt64, math.MaxInt64} {
				tv := Temporal{Kind: TemporalDuration, Months: md, Days: -md, Seconds: s, Nanos: ns}
				txt, err := tv.MarshalText()
				if err != nil {
					t.Fatalf("MarshalText(%+v): %v", tv, err)
				}
				var back Temporal
				if err := back.UnmarshalText(txt); err != nil || back != tv {
					t.Fatalf("UnmarshalText(%q) = %+v, %v; want %+v", txt, back, err, tv)
				}
			}
		}
	}
}

// TestYearInRange_3767 pins the boundary of Temporal.YearInRange on each kind:
// the first and last day of the openCypher range pass and one step beyond
// fails; a DateTime is judged on its wall clock; the kinds without a year pass.
func TestYearInRange_3767(t *testing.T) {
	testfw.Begin(t)
	for _, c := range []struct {
		t    Temporal
		want bool
	}{
		{Temporal{Kind: TemporalDate, Days: minTemporalDay}, true},
		{Temporal{Kind: TemporalDate, Days: maxTemporalDay}, true},
		{Temporal{Kind: TemporalDate, Days: minTemporalDay - 1}, false},
		{Temporal{Kind: TemporalDate, Days: maxTemporalDay + 1}, false},
		{Temporal{Kind: TemporalLocalDateTime, Seconds: maxTemporalSec, Nanos: nanosPerSecond - 1}, true},
		{Temporal{Kind: TemporalLocalDateTime, Seconds: maxTemporalSec + 1}, false},
		{Temporal{Kind: TemporalLocalDateTime, Seconds: minTemporalSec - 1}, false},
		{Temporal{Kind: TemporalDateTime, Seconds: maxTemporalSec + 3600, Offset: -3600}, true},
		{Temporal{Kind: TemporalDateTime, Seconds: maxTemporalSec, Offset: 3600}, false},
		{Temporal{Kind: TemporalDateTime, Seconds: math.MinInt64, Offset: maxOffsetSeconds}, false},
		{Temporal{Kind: TemporalDateTime, Seconds: math.MaxInt64, Offset: -maxOffsetSeconds}, false},
		{Temporal{Kind: TemporalTime, Nanos: 1, Offset: 60}, true},
		{Temporal{Kind: TemporalLocalTime, Nanos: 1}, true},
		{Temporal{Kind: TemporalDuration, Seconds: math.MinInt64}, true},
	} {
		if got := c.t.YearInRange(); got != c.want {
			t.Errorf("YearInRange(%+v) = %v; want %v", c.t, got, c.want)
		}
		// The boundary text agrees with the epoch fields.
		if c.t.Kind == TemporalDate && c.want {
			if s := c.t.String(); s != "-999999999-01-01" && s != "+999999999-12-31" {
				t.Errorf("String(%+v) = %q", c.t, s)
			}
		}
	}
}

// TestUpgradeLegacyTaggedYearRange_3767: a legacy tagged temporal string whose
// year lies outside -999999999..+999999999 is not converted (it is returned
// unchanged, the refusal UpgradeLegacyTagged documents), also as a list
// element; both ends of the range are converted.
func TestUpgradeLegacyTaggedYearRange_3767(t *testing.T) {
	testfw.Begin(t)
	tag := func(k TemporalKind, s string) PropertyValue { return StringValue(string(rune(k)) + s) }
	for _, c := range []struct {
		v       PropertyValue
		convert bool
	}{
		{tag(TemporalDate, "+999999999-12-31"), true},
		{tag(TemporalDate, "-999999999-01-01"), true},
		{tag(TemporalDate, "+1000000000-01-01"), false},
		{tag(TemporalDate, "-1000000000-12-31"), false},
		{tag(TemporalLocalDateTime, "+999999999-12-31T23:59:59.999999999"), true},
		{tag(TemporalLocalDateTime, "+1000000000-01-01T00:00"), false},
		{tag(TemporalDateTime, "-999999999-01-01T00:00+18:00"), true},
		{tag(TemporalDateTime, "-1000000000-12-31T23:59Z"), false},
		{tag(TemporalDateTime, "+1000000000-01-01T00:00-01:00[Etc/GMT+1]"), false},
	} {
		got := UpgradeLegacyTagged(c.v)
		if converted := got.Kind() == PropTemporal; converted != c.convert {
			t.Errorf("UpgradeLegacyTagged(%v) kind %v; want converted=%v", c.v, got.Kind(), c.convert)
		}
		list := UpgradeLegacyTagged(ListValue([]PropertyValue{c.v}))
		elems, _ := list.List()
		if converted := len(elems) == 1 && elems[0].Kind() == PropTemporal; converted != c.convert {
			t.Errorf("UpgradeLegacyTagged([%v]) element kind %v; want converted=%v", c.v, elems[0].Kind(), c.convert)
		}
	}
}
