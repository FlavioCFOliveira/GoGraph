package expr

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// FuzzParseTemporal checks that no string makes a temporal parser panic, and that the
// text of an accepted value parses to that value.
func FuzzParseTemporal(f *testing.F) {
	for _, s := range []string{
		"2020-02-29", "20200229", "2020-W53-5", "2020W535", "2020-Q1-91", "2020-366", "-0001-1-1", "+999999999-12-31",
		"12:30:15.123456789", "T123015,5", "1:2", "12:30+18:00", "123015-01:30:30", "2020-01-01T12:30[Europe/Stockholm]",
		"2020-11-01T01:30-05:00[America/New_York]", "1818-07-21T21:40+00:53:28[Europe/Stockholm]", "2020-01-01T12:30Z",
		"P1Y2M3W4DT5H6M7.5S", "-P-1.5D", "P2012-12-31T24:60:60,5", "PT14:37", "P9223372036854775807D", "PT-0.5S", "", "P", "[",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		roundTrip(t, s, ParseDate)
		roundTrip(t, s, ParseLocalTime)
		roundTrip(t, s, ParseTime)
		roundTrip(t, s, ParseLocalDateTime)
		roundTrip(t, s, ParseDateTime)
		roundTrip(t, s, ParseDuration)
	})
}

func roundTrip[V Value](t *testing.T, s string, parse func(string) (V, error)) {
	t.Helper()
	v, err := parse(s)
	if err != nil {
		return
	}
	text := any(v).(interface{ String() string }).String()
	back, err := parse(text)
	if err != nil {
		t.Fatalf("%q parses to %s, which does not parse: %v", s, text, err)
	}
	if eq := v.Equal(back); eq != BoolValue(true) {
		t.Fatalf("%q parses to %s, which parses to %v", s, text, back)
	}
}

// TestParseTemporalRandomStrings feeds the parsers strings of their own alphabet.
func TestParseTemporalRandomStrings(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const alphabet = "0123456789012345678901234567890123456789--::..,+TZWQPYMDHS[]"
	accepted := 0
	for range testfw.AtLeast(r, 20_000) {
		b := make([]byte, r.IntN(14))
		for i := range b {
			b[i] = alphabet[r.IntN(len(alphabet))]
		}
		s := string(b)
		if r.IntN(2) == 0 {
			s = "P" + s
		}
		roundTrip(t, s, ParseDate)
		roundTrip(t, s, ParseLocalTime)
		roundTrip(t, s, ParseTime)
		roundTrip(t, s, ParseLocalDateTime)
		roundTrip(t, s, ParseDateTime)
		roundTrip(t, s, ParseDuration)
		if _, err := ParseDuration(s); err == nil {
			accepted++
		}
	}
	if accepted == 0 {
		t.Error("no random string is a duration")
	}
}
