package cypher_test

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

type (
	named4000Uint  uint
	named4000Large uint64
)

// TestBindParamsUnsigned_4000: an unsigned integer binds to the same number, or is
// refused with the parameter and the position named, whatever type carries it and
// wherever it stands. A uint64 above math.MaxInt64 was bound as a negative number.
func TestBindParamsUnsigned_4000(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	carriers := []struct {
		name  string
		where string // the position a refusal names
		wrap  func(u uint64) any
		get   func(v expr.Value) expr.Value
	}{
		{"uint64", "", func(u uint64) any { return u }, func(v expr.Value) expr.Value { return v }},
		{"uint", "", func(u uint64) any { return uint(u) }, func(v expr.Value) expr.Value { return v }},
		{"named uint", "", func(u uint64) any { return named4000Uint(u) }, func(v expr.Value) expr.Value { return v }},
		{"named uint64", "", func(u uint64) any { return named4000Large(u) }, func(v expr.Value) expr.Value { return v }},
		{"pointer", "", func(u uint64) any { return &u }, func(v expr.Value) expr.Value { return v }},
		{"[]any", "list[1]", func(u uint64) any { return []any{1, u} }, func(v expr.Value) expr.Value { return v.(expr.ListValue)[1] }},
		{"[]uint64", "list[1]", func(u uint64) any { return []uint64{1, u} }, func(v expr.Value) expr.Value { return v.(expr.ListValue)[1] }},
		{"map[string]any", `map["k"]`, func(u uint64) any { return map[string]any{"k": u} }, func(v expr.Value) expr.Value { return v.(expr.MapValue)["k"] }},
		{"map of slices", `map["k"]: list[0]`, func(u uint64) any { return map[string][]uint{"k": {uint(u)}} },
			func(v expr.Value) expr.Value { return v.(expr.MapValue)["k"].(expr.ListValue)[0] }},
	}
	n := testfw.AtLeast(r, 50)
	values := append(make([]uint64, 0, 5+n), 0, math.MaxInt64, math.MaxInt64+1, 1<<63+5, math.MaxUint64)
	for range n {
		values = append(values, r.Uint64())
	}
	for _, c := range carriers {
		for _, u := range values {
			got, err := cypher.BindParams(map[string]any{"rows": c.wrap(u)})
			if u > math.MaxInt64 {
				if !errors.Is(err, cypher.ErrUnsupportedParamType) {
					t.Fatalf("%s %d: bound to %v, error %v; want ErrUnsupportedParamType", c.name, u, got, err)
				}
				if msg := err.Error(); !strings.Contains(msg, `"rows"`) || !strings.Contains(msg, c.where) {
					t.Fatalf("%s %d: %q does not name the parameter and %q", c.name, u, msg, c.where)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s %d: %v", c.name, u, err)
			}
			if v := c.get(got["rows"]); v != expr.IntegerValue(int64(u)) {
				t.Fatalf("%s %d: bound to %v", c.name, u, v)
			}
		}
	}
}

// loadZone4000 returns the zone called name.
func loadZone4000(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

// goValue4000 draws one Go parameter and the Cypher value that is exactly it.
func goValue4000(r *rand.Rand, zones []*time.Location) (any, expr.Value) {
	switch r.IntN(8) {
	case 0:
		i := int64(r.Uint64())
		return i, expr.IntegerValue(i)
	case 1:
		u := r.Uint64() >> 1
		return u, expr.IntegerValue(int64(u))
	case 2:
		f := math.Float64frombits(r.Uint64())
		return f, expr.FloatValue(f)
	case 3:
		f := math.Float32frombits(r.Uint32())
		return f, expr.FloatValue(float64(f))
	case 4:
		b := make([]byte, r.IntN(12))
		for i := range b {
			b[i] = byte(r.Uint32())
		}
		return string(b), expr.StringValue(b)
	case 5:
		d := time.Duration(r.Uint64())
		s, n := int64(d/time.Second), int64(d%time.Second)
		if n < 0 {
			s, n = s-1, n+int64(time.Second)
		}
		return d, expr.DurationValue{Seconds: s, Nanos: int32(n)}
	case 6:
		f := testfw.Pick(r, []float64{math.NaN(), math.Inf(1), math.Inf(-1), math.Copysign(0, -1), math.SmallestNonzeroFloat64, math.MaxFloat64})
		return f, expr.FloatValue(f)
	}
	at := time.Unix(r.Int64N(1<<36)-1<<35, r.Int64N(1e9)).In(testfw.Pick(r, zones))
	return at, expr.DateTimeValue{T: at}
}

// same4000 reports whether a and b are one value: equal in every bit, and for a
// date-time in the instant, the offset and the rules of the zone.
func same4000(a, b expr.Value) bool {
	switch x := a.(type) {
	case expr.FloatValue:
		y, ok := b.(expr.FloatValue)
		return ok && math.Float64bits(float64(x)) == math.Float64bits(float64(y))
	case expr.DateTimeValue:
		y, ok := b.(expr.DateTimeValue)
		_, later := x.T.AddDate(0, 6, 0).Zone()
		_, got := y.T.AddDate(0, 6, 0).Zone()
		return ok && x.T.Equal(y.T) && x.String() == y.String() && got == later
	}
	return a == b
}

// TestParamRoundTrip_4000: a Go parameter comes back as the value it is, from RETURN,
// from a stored property and from a stored list.
func TestParamRoundTrip_4000(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	r := env.Rand()
	zones := []*time.Location{
		time.UTC, time.FixedZone("", 3600), time.FixedZone("odd", -(5*3600 + 30*60 + 15)),
		loadZone4000(t, "Europe/Lisbon"), loadZone4000(t, "CET"), loadZone4000(t, "Japan"),
		loadZone4000(t, "EST5EDT"), loadZone4000(t, "Etc/GMT+5"),
	}
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	for range testfw.AtLeast(r, 150) {
		in, want := goValue4000(r, zones)
		res, err := eng.RunInTxAny(t.Context(), "CREATE (n:V {v: $v, l: [$v]}) RETURN $v AS p", map[string]any{"v": in})
		if err != nil {
			t.Fatalf("%#v: %v", in, err)
		}
		got := oneRow4000(t, res)
		if !same4000(want, got["p"]) {
			t.Fatalf("RETURN of %#v gives %v, want %v", in, got["p"], want)
		}
		if res, err = eng.RunInTxAny(t.Context(), "MATCH (n:V) WITH n, n.v AS v, n.l AS l DELETE n RETURN v, l", nil); err != nil {
			t.Fatal(err)
		}
		got = oneRow4000(t, res)
		if l, ok := got["l"].(expr.ListValue); !ok || len(l) != 1 || !same4000(want, l[0]) || !same4000(want, got["v"]) {
			t.Fatalf("stored %#v reads back as %v and %v, want %v", in, got["v"], got["l"], want)
		}
	}
}

// oneRow4000 returns the only row of res and closes it.
func oneRow4000(t *testing.T, res *cypher.Result) map[string]expr.Value {
	t.Helper()
	if !res.Next() {
		t.Fatalf("no row: %v", res.Err())
	}
	row := map[string]expr.Value{}
	for i, col := range res.Columns() {
		row[col] = res.ValueAt(i)
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		t.Fatal(err)
	}
	return row
}

// TestStoredZoneWithoutSlash_4000: a date-time in a zone whose name has no slash keeps
// the zone when it is stored; it kept the offset only, so an addition over a clock
// change gave another instant.
func TestStoredZoneWithoutSlash_4000(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	at := time.Date(2024, 1, 15, 12, 0, 0, 0, loadZone4000(t, "CET"))
	res, err := eng.RunInTxAny(t.Context(), "CREATE (n:V {v: $v})", map[string]any{"v": at})
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Close()
	if res, err = eng.Run(t.Context(), "MATCH (n:V) RETURN n.v AS v, toString(n.v + duration('P6M')) AS later", nil); err != nil {
		t.Fatal(err)
	}
	row := oneRow4000(t, res)
	if got := row["v"].String(); got != "2024-01-15T12:00+01:00[CET]" {
		t.Errorf("stored date-time reads %s", got)
	}
	if got := row["later"]; got != expr.StringValue("2024-07-15T12:00+02:00[CET]") {
		t.Errorf("six months later is %v", got)
	}
}

// TestImpossibleTemporalRefused_4000: a date that the calendar does not have, and a
// local date-time whose clock is not in UTC, are refused by every write; the store kept
// another date and another time.
func TestImpossibleTemporalRefused_4000(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	ctx := context.Background()
	res, err := eng.RunInTx(ctx, "CREATE (:V)", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Close()
	for _, v := range []expr.Value{
		expr.DateValue{Year: 2024, Month: 2, Day: 30},
		expr.DateValue{Year: 2024, Month: 13, Day: 1},
		expr.LocalDateTimeValue{T: time.Date(2024, 1, 1, 0, 0, 0, 0, time.FixedZone("", 3600))},
	} {
		for _, stmt := range []string{
			"CREATE (n:W {v: $v}) RETURN n.v AS v", "MATCH (n:V) SET n.v = $v RETURN n.v AS v",
			"MATCH (n:V) SET n += {v: $v} RETURN n.v AS v", "MERGE (n:W {v: $v}) RETURN n.v AS v",
			"CREATE (n:W {v: [$v]}) RETURN n.v AS v",
		} {
			res, err := eng.RunInTx(ctx, stmt, map[string]expr.Value{"v": v})
			if err == nil {
				if res.Next() {
					t.Errorf("%s with %s stored %v", stmt, v, res.ValueAt(0))
				}
				err = errors.Join(res.Err(), res.Close())
			}
			if !errors.Is(err, exec.ErrUnsupportedPropertyValue) {
				t.Errorf("%s with %s: %v, want ErrUnsupportedPropertyValue", stmt, v, err)
			}
		}
	}
}
