package temporalprop

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// randomTemporal draws one expr temporal through its public constructor, over
// years from -32768 to 32767 (so four-digit, five-digit and negative years all
// occur), every offset in quarter hours within ±18:00, and a named zone.
func randomTemporal(r *rand.Rand, lisbon *time.Location) expr.Value {
	year := r.IntN(65536) - 32768
	month, day := r.IntN(12)+1, r.IntN(28)+1
	h, mi, s, ns := r.IntN(24), r.IntN(60), r.IntN(60), r.IntN(1_000_000_000)
	if r.IntN(4) == 0 {
		s, ns = 0, 0 // the elided-seconds rendering
	}
	off := (r.IntN(145) - 72) * 15 * 60
	switch r.IntN(7) {
	case 0:
		return expr.NewDate(year, month, day)
	case 1:
		return expr.NewLocalTime(h, mi, s, ns)
	case 2:
		return expr.NewTime(h, mi, s, ns, off)
	case 3:
		return expr.NewLocalDateTime(year, month, day, h, mi, s, ns)
	case 4:
		loc := time.UTC
		if off != 0 {
			loc = time.FixedZone("", off)
		}
		return expr.NewDateTime(year, month, day, h, mi, s, ns, loc)
	case 5:
		return expr.NewDateTime(year, month, day, h, mi, s, ns, lisbon)
	default:
		return expr.NewDuration(r.Int64N(1<<40)-1<<39, r.Int64N(1<<30)-1<<29, r.Int64N(1<<50)-1<<49, int32(r.IntN(2_000_000_000)-1_000_000_000))
	}
}

// TestConversionAgreesWithExpr pins, over 20 000 random temporals of every kind,
// the three properties the storage of temporals rests on (rmp #3186):
//
//  1. ToExpr(FromExpr(v)) is v: same kind, equal, same rendering.
//  2. lpg.Temporal.String renders exactly what expr renders — which is also what
//     the tagged strings written before rmp #3186 carry after their tag.
//  3. lpg.ParseTemporal reads that rendering back to the same stored value, so
//     lpg.UpgradeLegacyTagged recovers every legacy tagged temporal exactly.
func TestConversionAgreesWithExpr(t *testing.T) {
	t.Parallel()
	lisbon, err := time.LoadLocation("Europe/Lisbon")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	r := rand.New(rand.NewPCG(3186, 2026)) //nolint:gosec // G404: a fixed seed makes the sample reproducible
	for i := 0; i < 20_000; i++ {
		v := randomTemporal(r, lisbon)
		st, ok := FromExpr(v)
		if !ok || !st.Valid() {
			t.Fatalf("FromExpr(%v %T) = %+v, %v (valid %v)", v, v, st, ok, st.Valid())
		}
		back := ToExpr(st)
		eq, _ := v.Equal(back).(expr.BoolValue)
		if back.Kind() != v.Kind() || !bool(eq) || back.String() != v.String() {
			t.Fatalf("ToExpr(FromExpr(%v)) = %v (%T)", v, back, back)
		}
		if st.String() != v.String() {
			t.Fatalf("lpg renders %q, expr renders %q (%+v)", st.String(), v.String(), st)
		}
		parsed, ok := lpg.ParseTemporal(st.Kind, v.String())
		if !ok || parsed != st {
			t.Fatalf("ParseTemporal(%d, %q) = %+v, %v; want %+v", st.Kind, v.String(), parsed, ok, st)
		}
		legacy := lpg.UpgradeLegacyTagged(lpg.StringValue(string(rune(st.Kind)) + v.String()))
		if lt, ok := legacy.Temporal(); !ok || lt != st {
			t.Fatalf("legacy tagged %q upgrades to %v, want %+v", v.String(), legacy, st)
		}
	}
}

// TestFromExprRejectsNonTemporals pins that only the six temporal kinds convert.
func TestFromExprRejectsNonTemporals(t *testing.T) {
	t.Parallel()
	for _, v := range []expr.Value{expr.StringValue("\x012020-01-01"), expr.IntegerValue(1), expr.Null, expr.ListValue{}} {
		if _, ok := FromExpr(v); ok {
			t.Errorf("FromExpr(%v) converted a non-temporal", v)
		}
		if _, ok := Property(v); ok {
			t.Errorf("Property(%v) converted a non-temporal", v)
		}
	}
}
