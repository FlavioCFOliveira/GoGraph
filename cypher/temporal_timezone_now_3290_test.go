package cypher

// temporal_timezone_now_3290_test.go — regression gates for rmp #3290: a
// temporal constructor called with a map whose only key is "timezone" returns
// the current instant in that zone (CIP2015-08-06-date-time, "Getting the
// current temporal instant value"), read from the statement's frozen clock.

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestNowAwareRegistry_TimezoneOnlyMap pins that the per-statement registry
// answers {timezone: …} from its frozen instant, not from the wall clock.
func TestNowAwareRegistry_TimezoneOnlyMap(t *testing.T) {
	t.Parallel()
	now := time.Date(2024, 7, 1, 23, 30, 15, 123456789, time.UTC)
	reg := newNowAwareRegistry(funcs.DefaultRegistry, now)
	arg := []expr.Value{expr.MapValue{"timezone": expr.StringValue("Europe/Lisbon")}}
	for name, want := range map[string]string{
		"date":          "2024-07-02",
		"localtime":     "00:30:15.123456789",
		"time":          "00:30:15.123456789+01:00",
		"localdatetime": "2024-07-02T00:30:15.123456789",
		"datetime":      "2024-07-02T00:30:15.123456789+01:00[Europe/Lisbon]",
	} {
		fn, ok := reg.Resolve(name)
		if !ok {
			t.Fatalf("%s not resolved", name)
		}
		got, err := fn(arg)
		if err != nil {
			t.Fatalf("%s({timezone: 'Europe/Lisbon'}): %v", name, err)
		}
		if s := got.(interface{ String() string }).String(); s != want {
			t.Errorf("%s({timezone: 'Europe/Lisbon'}) = %s, want %s", name, s, want)
		}
	}
}

// TestEngineRun_TimezoneOnlyMapIsStatementNow runs the reproduction of
// rmp #3290 through Engine.Run: the timezone-only form observes the same
// instant as the zero-argument constructors of the same statement.
func TestEngineRun_TimezoneOnlyMapIsStatementNow(t *testing.T) {
	t.Parallel()
	eng := NewEngine(lpg.New[string, float64](adjlist.Config{}))
	const q = `RETURN localtime({timezone: 'UTC'}) = localtime() AS lt,
	time({timezone: 'UTC'}) = time() AS tm,
	date({timezone: 'UTC'}) = date() AS d,
	localdatetime({timezone: 'UTC'}) = localdatetime() AS ldt,
	datetime({timezone: 'Europe/Lisbon'}) = datetime() AS dt,
	datetime({timezone: 'Europe/Lisbon'}).timezone AS zone,
	localtime({timezone: 'Europe/Lisbon'}) = localtime(datetime({timezone: 'Europe/Lisbon'})) AS lisbon`
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Close() }()
	rows := 0
	for res.Next() {
		rows++
		rec := res.Record()
		for _, col := range []string{"lt", "tm", "d", "ldt", "dt", "lisbon"} {
			if v, _ := rec[col].(expr.Value); v != expr.BoolValue(true) {
				t.Errorf("%s = %v, want true", col, rec[col])
			}
		}
		if v, _ := rec["zone"].(expr.Value); v != expr.StringValue("Europe/Lisbon") {
			t.Errorf("zone = %v, want Europe/Lisbon", rec["zone"])
		}
	}
	if err := res.Err(); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("got %d rows, want 1", rows)
	}
}
