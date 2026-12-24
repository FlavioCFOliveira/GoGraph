package temporalprop

import (
	"math"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestDateExactOverInt64_3767: ToExpr of a Date is the calendar date its day
// count names for every int64 count — its Cypher text equals the stored
// value's canonical text, and FromExpr returns the count — and for day counts
// whose seconds fit an int64 it equals the time.Unix conversion it replaced.
func TestDateExactOverInt64_3767(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const secDays = math.MaxInt64 / 86400
	n := testfw.AtLeast(r, 2000)
	days := make([]int64, 0, 14+2*n)
	days = append(days, 0, -1, 146096, 146097, -146097, -719528, secDays, secDays+1, -secDays-1,
		11676842053506892, math.MaxInt64, math.MinInt64, -365243219162, 365241780471)
	for range n {
		days = append(days, int64(r.Uint64()), r.Int64N(2*secDays)-secDays)
	}
	for _, d := range days {
		tv := lpg.Temporal{Kind: lpg.TemporalDate, Days: d}
		v := ToExpr(tv)
		dv, ok := v.(expr.DateValue)
		if !ok {
			t.Fatalf("ToExpr(%+v) = %T", tv, v)
		}
		if got, want := dv.String(), tv.String(); got != want {
			t.Fatalf("ToExpr(%+v) renders %q; the stored value is %q", tv, got, want)
		}
		if back, ok := FromExpr(v); !ok || back != tv {
			t.Fatalf("FromExpr(ToExpr(%+v)) = %+v, %v", tv, back, ok)
		}
		if d >= -secDays && d <= secDays {
			u := time.Unix(d*86400, 0).UTC()
			if dv.Year != u.Year() || dv.Month != int(u.Month()) || dv.Day != u.Day() {
				t.Fatalf("ToExpr(%+v) = %+v; time.Unix gives %v", tv, dv, u)
			}
		}
	}
}
