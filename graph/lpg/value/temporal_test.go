package value

import (
	"errors"
	"testing"
)

// temporalSamples covers every kind, zero and negative fields, both extremes of
// the nanosecond and offset ranges, a named zone, and years outside four digits.
func temporalSamples() []Temporal {
	return []Temporal{
		{Kind: TemporalDate, Days: 0},
		{Kind: TemporalDate, Days: -719528},  // 0000-01-01
		{Kind: TemporalDate, Days: 3786887},  // +12338-…
		{Kind: TemporalDate, Days: -4000000}, // a negative year
		{Kind: TemporalLocalTime, Nanos: 0},
		{Kind: TemporalLocalTime, Nanos: nanosPerDay - 1},
		{Kind: TemporalTime, Nanos: 45_296_000_000_001, Offset: 2 * 3600},
		{Kind: TemporalTime, Nanos: 1, Offset: -maxOffsetSeconds},
		{Kind: TemporalTime, Nanos: 0, Offset: 3600 + 28*60 + 7}, // sub-minute offset
		{Kind: TemporalLocalDateTime, Seconds: 1_709_214_330, Nanos: 123_456_789},
		{Kind: TemporalLocalDateTime, Seconds: 327_118_000_000, Nanos: 0}, // year 12336
		{Kind: TemporalLocalDateTime, Seconds: -62_293_000_000, Nanos: 1}, // a negative year
		{Kind: TemporalDateTime, Seconds: 1_709_214_330, Nanos: 5, Offset: 0},
		{Kind: TemporalDateTime, Seconds: 1_719_820_800, Nanos: 0, Offset: 3600, Zone: "Europe/Lisbon"},
		{Kind: TemporalDateTime, Seconds: 327_118_000_000, Nanos: 999_999_999, Offset: -5*3600 - 30*60},
		{Kind: TemporalDuration},
		{Kind: TemporalDuration, Months: 14, Days: -3, Seconds: 3725, Nanos: 500},
		{Kind: TemporalDuration, Months: -14, Days: 3, Seconds: -1, Nanos: 999_999_999},
		{Kind: TemporalDuration, Seconds: -3725},
	}
}

// TestTemporal_BinaryRoundTrip pins decode(encode(t)) == t for every kind, and
// that the encoding is exactly what UnmarshalBinary consumes.
func TestTemporal_BinaryRoundTrip(t *testing.T) {
	t.Parallel()
	for _, want := range temporalSamples() {
		b, err := want.AppendBinary([]byte{0xAA}) // a prefix proves it appends
		if err != nil {
			t.Fatalf("AppendBinary(%+v): %v", want, err)
		}
		if b[0] != 0xAA {
			t.Fatalf("AppendBinary overwrote the prefix")
		}
		var got Temporal
		if err := got.UnmarshalBinary(b[1:]); err != nil {
			t.Fatalf("UnmarshalBinary(%+v): %v", want, err)
		}
		if got != want {
			t.Fatalf("binary round trip: %+v -> %+v", want, got)
		}
	}
}

// TestTemporal_BinaryRefusals pins that every malformed encoding and every value
// outside its domain is refused with ErrInvalidTemporal.
func TestTemporal_BinaryRefusals(t *testing.T) {
	t.Parallel()
	for _, bad := range []Temporal{
		{},
		{Kind: 7},
		{Kind: TemporalDate, Nanos: 1},
		{Kind: TemporalLocalTime, Nanos: nanosPerDay},
		{Kind: TemporalLocalTime, Nanos: -1},
		{Kind: TemporalTime, Offset: maxOffsetSeconds + 1},
		{Kind: TemporalLocalDateTime, Nanos: nanosPerSecond},
		{Kind: TemporalLocalDateTime, Zone: "Europe/Lisbon"},
		{Kind: TemporalDuration, Nanos: -1},
	} {
		if _, err := bad.AppendBinary(nil); !errors.Is(err, ErrInvalidTemporal) {
			t.Errorf("AppendBinary(%+v) = %v, want ErrInvalidTemporal", bad, err)
		}
	}
	good, err := Temporal{Kind: TemporalDateTime, Seconds: 1, Offset: 60, Zone: "UTC"}.AppendBinary(nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{
		"empty":        nil,
		"unknown kind": {9, 0, 0, 0, 0, 0, 0, 0, 0},
		"truncated":    good[:len(good)-1],
		"overlong":     append(append([]byte(nil), good...), 0),
		"bad nanos":    {byte(TemporalLocalTime), 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x7f},
	} {
		var v Temporal
		if err := v.UnmarshalBinary(raw); !errors.Is(err, ErrInvalidTemporal) {
			t.Errorf("UnmarshalBinary(%s) = %v, want ErrInvalidTemporal", name, err)
		}
	}
}

// TestTemporal_TextRoundTrip pins ParseTemporal(String(t)) == t and the typed
// MarshalText form, for every sample.
func TestTemporal_TextRoundTrip(t *testing.T) {
	t.Parallel()
	for _, want := range temporalSamples() {
		got, ok := ParseTemporal(want.Kind, want.String())
		if !ok || got != want {
			t.Fatalf("ParseTemporal(%d, %q) = %+v, %v; want %+v", want.Kind, want.String(), got, ok, want)
		}
		text, err := want.MarshalText()
		if err != nil {
			t.Fatalf("MarshalText(%+v): %v", want, err)
		}
		var back Temporal
		if err := back.UnmarshalText(text); err != nil || back != want {
			t.Fatalf("UnmarshalText(%q) = %+v, %v; want %+v", text, back, err, want)
		}
	}
	for _, bad := range []string{"date", "date:", "week:2020-01-01", "date:2020-13-01", "time:12:00+19:00", "duration:P1Q"} {
		var v Temporal
		if err := v.UnmarshalText([]byte(bad)); !errors.Is(err, ErrInvalidTemporal) {
			t.Errorf("UnmarshalText(%q) = %v, want ErrInvalidTemporal", bad, err)
		}
	}
}

// TestUpgradeLegacyTagged pins the legacy reader: a tagged string whose text
// parses becomes the temporal, including the unsigned five-digit year stores
// written before rmp #3185 hold; an untagged or unparseable string, and every
// other kind, is returned unchanged; a list converts element by element.
func TestUpgradeLegacyTagged(t *testing.T) {
	t.Parallel()
	conv := map[string]Temporal{
		"\x012020-01-02":                            {Kind: TemporalDate, Days: 18263},
		"\x0212336-01-21T00:48":                     {Kind: TemporalLocalDateTime, Seconds: 327_118_000_000 - 327_118_000_000%86400 + 48*60},
		"\x02+12336-01-21T00:48":                    {Kind: TemporalLocalDateTime, Seconds: 327_118_000_000 - 327_118_000_000%86400 + 48*60},
		"\x032024-07-01T10:00+01:00[Europe/Lisbon]": {Kind: TemporalDateTime, Seconds: 1_719_824_400, Offset: 3600, Zone: "Europe/Lisbon"},
		"\x0400:00":                                 {Kind: TemporalLocalTime},
		"\x0512:00Z":                                {Kind: TemporalTime, Nanos: 12 * 3600 * nanosPerSecond},
		"\x06P1Y2M3DT4H5M6.7S":                      {Kind: TemporalDuration, Months: 14, Days: 3, Seconds: 4*3600 + 5*60 + 6, Nanos: 700_000_000},
	}
	for s, want := range conv {
		got, ok := UpgradeLegacyTagged(StringValue(s)).Temporal()
		if !ok {
			t.Errorf("UpgradeLegacyTagged(%q) did not convert", s)
			continue
		}
		if want.Kind == TemporalLocalDateTime {
			// The expected seconds above are approximate; check by rendering.
			if got.String() != "+12336-01-21T00:48" {
				t.Errorf("UpgradeLegacyTagged(%q) = %s", s, got)
			}
			continue
		}
		if got != want {
			t.Errorf("UpgradeLegacyTagged(%q) = %+v, want %+v", s, got, want)
		}
	}
	for _, v := range []PropertyValue{
		StringValue("plain"), StringValue(""), StringValue("\x01"), StringValue("\x01not-a-date"),
		StringValue("\x07P1D"), StringValue("\x022020-01-01"), Int64Value(1),
	} {
		if got := UpgradeLegacyTagged(v); got.Kind() != v.Kind() {
			t.Errorf("UpgradeLegacyTagged(%v) changed kind to %v", v, got.Kind())
		}
	}
	list := ListValue([]PropertyValue{Int64Value(1), StringValue("\x012020-01-02"), StringValue("\x01x")})
	got, _ := UpgradeLegacyTagged(list).List()
	if got[0].Kind() != PropInt64 || got[1].Kind() != PropTemporal || got[2].Kind() != PropString {
		t.Fatalf("list upgrade = %v", got)
	}
	if orig, _ := list.List(); orig[1].Kind() != PropString {
		t.Fatal("UpgradeLegacyTagged mutated its input list")
	}
}

// TestCompareTemporal pins the order: same kind only, Duration unordered, and 0
// exactly for equal values: a zoned one is its instant (rmp #4025).
func TestCompareTemporal(t *testing.T) {
	t.Parallel()
	d1, d2 := Temporal{Kind: TemporalDate, Days: 1}, Temporal{Kind: TemporalDate, Days: 2}
	if c, ok := CompareTemporal(d1, d2); !ok || c != -1 {
		t.Fatalf("date order = %d, %v", c, ok)
	}
	// 12:00+01:00 and 11:00Z are the same instant.
	a := Temporal{Kind: TemporalTime, Nanos: 12 * 3600 * nanosPerSecond, Offset: 3600}
	b := Temporal{Kind: TemporalTime, Nanos: 11 * 3600 * nanosPerSecond}
	if c, ok := CompareTemporal(a, b); !ok || c != 0 {
		t.Fatalf("one instant with two offsets compares %d, %v", c, ok)
	}
	b.Nanos++
	if c, ok := CompareTemporal(a, b); !ok || c != -1 {
		t.Fatalf("a time before another = %d, %v", c, ok)
	}
	if c, ok := CompareTemporal(a, a); !ok || c != 0 {
		t.Fatalf("a time against itself = %d, %v", c, ok)
	}
	if _, ok := CompareTemporal(d1, a); ok {
		t.Fatal("a Date and a Time compared as ordered")
	}
	dur := Temporal{Kind: TemporalDuration, Days: 1}
	if _, ok := CompareTemporal(dur, dur); ok {
		t.Fatal("durations compared as ordered")
	}
}
