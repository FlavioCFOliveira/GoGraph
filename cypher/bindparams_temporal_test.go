package cypher_test

// bindparams_temporal_test.go — rmp #2200 (time.Time, time.Duration, named
// scalars), rmp #3185 (date-times with a year above 9999 stored as properties)
// and rmp #3186 (a tagged string stays a string).

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

type (
	tLabel string
	tScore float32
	tFlag  bool
	tCount uint8
	tLevel int16
)

// bindOne binds v as parameter p and returns the bound value.
func bindOne(t *testing.T, v any) (expr.Value, error) {
	t.Helper()
	m, err := cypher.BindParams(map[string]any{"p": v})
	if err != nil {
		return nil, err
	}
	return m["p"], nil
}

// TestBindParams_TimeTypes pins the Go time mapping: time.Time is a DateTime
// keeping its instant and location, time.Duration a Duration — not the INTEGER
// of nanoseconds its underlying int64 would give.
func TestBindParams_TimeTypes(t *testing.T) {
	t.Parallel()
	lisbon, err := time.LoadLocation("Europe/Lisbon")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	inLisbon := time.Date(2024, 7, 1, 9, 30, 0, 5, lisbon)
	for _, tc := range []struct {
		name string
		in   any
		want expr.Value
	}{
		{"time.Time named zone", inLisbon, expr.DateTimeValue{T: inLisbon}},
		{"time.Time fixed zone", time.Date(2024, 1, 2, 3, 4, 5, 6, time.FixedZone("", 3600)),
			expr.DateTimeValue{T: time.Date(2024, 1, 2, 3, 4, 5, 6, time.FixedZone("", 3600))}},
		{"time.Duration", 90*time.Minute + 7*time.Nanosecond, expr.NewDuration(0, 0, 5400, 7)},
		{"negative time.Duration", -1500 * time.Millisecond, expr.NewDuration(0, 0, -1, -500_000_000)},
		{"*time.Duration", ptr(2 * time.Second), expr.NewDuration(0, 0, 2, 0)},
		{"[]time.Duration", []time.Duration{time.Second}, expr.ListValue{expr.NewDuration(0, 0, 1, 0)}},
	} {
		got, err := bindOne(t, tc.in)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got.Kind() != tc.want.Kind() || got.String() != tc.want.String() {
			t.Errorf("%s: bound %v (%T), want %v (%T)", tc.name, got, got, tc.want, tc.want)
		}
	}

	// The monotonic reading is dropped, so the bound value equals the instant.
	now := time.Now()
	got, err := bindOne(t, now)
	if err != nil {
		t.Fatalf("time.Now: %v", err)
	}
	if dt := got.(expr.DateTimeValue); dt.T != now.Round(0) {
		t.Errorf("time.Now bound to %#v, want %#v (no monotonic reading)", dt.T, now.Round(0))
	}
}

// TestBindParams_NamedScalars pins that a named scalar type binds as its
// underlying type, alone, in a slice, and as a map key type.
func TestBindParams_NamedScalars(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   any
		want expr.Value
	}{
		{"named string", tLabel("Person"), expr.StringValue("Person")},
		{"named float32", tScore(0.5), expr.FloatValue(0.5)},
		{"named bool", tFlag(true), expr.BoolValue(true)},
		{"named uint8", tCount(200), expr.IntegerValue(200)},
		{"named int16", tLevel(-7), expr.IntegerValue(-7)},
		{"slice of named", []tLabel{"a", "b"}, expr.ListValue{expr.StringValue("a"), expr.StringValue("b")}},
		{"map with named key", map[tLabel]tLevel{"k": 3}, expr.MapValue{"k": expr.IntegerValue(3)}},
		{"pointer to named", ptr(tLabel("x")), expr.StringValue("x")},
	} {
		got, err := bindOne(t, tc.in)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if eq, _ := got.Equal(tc.want).(expr.BoolValue); !eq || got.Kind() != tc.want.Kind() {
			t.Errorf("%s: bound %v (%T), want %v (%T)", tc.name, got, got, tc.want, tc.want)
		}
	}
}

// TestBindParams_StillUnsupported pins AC3: what has no Cypher value still wraps
// ErrUnsupportedParamType, named byte slices included.
func TestBindParams_StillUnsupported(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   any
	}{
		{"complex", complex(1, 2)},
		{"struct", struct{ A int }{1}},
		{"channel", make(chan int)},
		{"function", func() {}},
		{"uintptr", uintptr(1)},
		{"slice of named byte", []tCount{1, 2}},
		{"non-string key", map[int]string{1: "a"}},
	} {
		if _, err := bindOne(t, tc.in); !errors.Is(err, cypher.ErrUnsupportedParamType) {
			t.Errorf("%s: error %v, want ErrUnsupportedParamType", tc.name, err)
		}
	}
}

// TestRunAny_GoTimeRoundTrip pins AC2 through the embedded API: a time.Time and
// a time.Duration compare equal in Cypher to the values the engine builds, and
// survive a property write and read.
func TestRunAny_GoTimeRoundTrip(t *testing.T) {
	t.Parallel()
	eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
	ctx := context.Background()
	params := map[string]any{
		"t": time.Date(2024, 2, 29, 13, 45, 30, 0, time.FixedZone("", 2*3600)),
		"d": 90 * time.Minute,
	}
	res, err := eng.RunAny(ctx,
		"RETURN $t = datetime('2024-02-29T13:45:30+02:00') AS t, $d = duration('PT1H30M') AS d", params)
	if err != nil {
		t.Fatalf("RunAny: %v", err)
	}
	if !res.Next() || res.ValueAt(0) != expr.BoolValue(true) || res.ValueAt(1) != expr.BoolValue(true) {
		t.Fatalf("comparison row %v %v (err %v), want true true", res.ValueAt(0), res.ValueAt(1), res.Err())
	}
	_ = res.Close() // read-only

	res, err = eng.RunInTxAny(ctx, "CREATE (n:T {t: $t, d: $d}) RETURN n.t AS t, n.d AS d", params)
	if err != nil {
		t.Fatalf("CREATE: %v", err)
	}
	if !res.Next() {
		t.Fatalf("CREATE: no row (%v)", res.Err())
	}
	if got := res.ValueAt(0).String(); got != "2024-02-29T13:45:30+02:00" {
		t.Errorf("stored time.Time reads back as %q", got)
	}
	if got := res.ValueAt(1).String(); got != "PT1H30M" {
		t.Errorf("stored time.Duration reads back as %q", got)
	}
	_ = res.Close()
}

// TestProperty_DateTimeYearAbove9999 guards rmp #3185: a LocalDateTime or
// DateTime with a year above 9999 stored as a property read back as a tagged
// STRING, because the stored rendering lacked the ISO-8601 expanded-year sign
// the parser requires.
func TestProperty_DateTimeYearAbove9999(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		value, rendered string
		kind            expr.Kind
	}{
		{"localdatetime({year: 12336, month: 1, day: 21, hour: 0, minute: 48})", "+12336-01-21T00:48", expr.KindLocalDateTime},
		{"datetime({year: 12336, month: 1, day: 21, timezone: '+02:00'})", "+12336-01-21T00:00+02:00", expr.KindDateTime},
		{"datetime({year: 99999, month: 12, day: 31, hour: 23, timezone: 'Europe/Lisbon'})", "+99999-12-31T23:00Z[Europe/Lisbon]", expr.KindDateTime},
	} {
		eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
		res, err := eng.RunInTxAny(context.Background(), "CREATE (n:Y {v: "+tc.value+"}) RETURN n.v AS v", nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.value, err)
		}
		if !res.Next() {
			t.Fatalf("%s: no row (%v)", tc.value, res.Err())
		}
		got := res.ValueAt(0)
		_ = res.Close()
		if got.Kind() != tc.kind {
			t.Fatalf("%s reads back as %v (%T), want kind %v", tc.value, got, got, tc.kind)
		}
		if got.String() != tc.rendered {
			t.Errorf("%s reads back rendered %q, want %q", tc.value, got.String(), tc.rendered)
		}
	}
}

// TestProperty_TaggedStringStaysString guards rmp #3186: a string whose first
// byte was a temporal tag (0x01..0x06) — written through Cypher or straight into
// the property layer — reads back as that string, never as a temporal.
func TestProperty_TaggedStringStaysString(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, float64](adjlist.Config{})
	raw := map[string]string{
		"date": "\x012020-01-02",
		"ldt":  "\x0212336-01-21T00:48:48.808464432",
		"lt":   "\x0400:00",
	}
	for key, s := range raw {
		if err := g.AddNode(key); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
		if err := g.SetNodeProperty(key, "v", lpg.StringValue(s)); err != nil {
			t.Fatalf("SetNodeProperty: %v", err)
		}
	}
	eng := cypher.NewEngine(g)
	ctx := context.Background()
	res, err := eng.RunInTxAny(ctx, "CREATE (n:Cy {v: $s}) RETURN n.v AS v", map[string]any{"s": "\x0612:00"})
	if err != nil {
		t.Fatalf("CREATE: %v", err)
	}
	if !res.Next() || res.ValueAt(0) != expr.StringValue("\x0612:00") {
		t.Fatalf("Cypher-written tagged string reads back as %#v (err %v)", res.ValueAt(0), res.Err())
	}
	_ = res.Close()
	res, err = eng.RunAny(ctx, "MATCH (n) WHERE NOT n:Cy RETURN n.v AS v", nil)
	if err != nil {
		t.Fatalf("MATCH: %v", err)
	}
	defer func() { _ = res.Close() }() // read-only
	n := 0
	for res.Next() {
		n++
		if v := res.ValueAt(0); v.Kind() != expr.KindString {
			t.Errorf("a tagged string reads back as %v (%T), want a string", v, v)
		}
	}
	if n != len(raw) || res.Err() != nil {
		t.Fatalf("%d rows (err %v), want %d", n, res.Err(), len(raw))
	}
}

func ptr[T any](v T) *T { return &v }
