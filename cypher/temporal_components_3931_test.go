package cypher_test

// temporal_components_3931_test.go — a component that a value does not have (rmp #3931), or
// that does not fit in an Integer (rmp #3932), is an error.
//
// Layer: short.

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestTemporalComponents_3931(t *testing.T) {
	testfw.Begin(t).Parallel()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	const none, over = "ArgumentError: a ", "ArithmeticOverflow: component "
	for _, tc := range []struct{ x, want string }{
		{"date('2020-02-29').foo", none},
		{"date('2020-02-29').hour", none},
		{"localtime('10:00').year", none},
		{"localtime('10:00').timezone", none},
		{"time('10:00Z').day", none},
		{"localdatetime('2020-01-01T10:00').offset", none},
		{"datetime('2020-01-01T10:00Z').foo", none},
		{"duration('P1D').foo", none},
		{"duration('P1D').year", none},
		{"point({x: 1, y: 2}).foo", none},
		{"point({x: 1, y: 2}).z", none},
		{"point({x: 1, y: 2}).latitude", none},
		{"date('2020-02-29').foo IS NULL", none},
		{"{a: 1}.foo", "null"},
		{"date(null).foo", "null"},
		{"date('2020-02-29').year", "2020"},
		{"point({x: 1, y: 2, z: 3}).z", "3"},
		{"duration({seconds: 9000000000000000000}).milliseconds", over},
		{"duration({seconds: 9000000000000000000}).microseconds", over},
		{"duration({seconds: -9000000000000000000}).nanoseconds", over},
		{"datetime('+999999999-01-01T00:00Z').epochMillis", over},
		{"datetime('-999999999-01-01T00:00Z').epochMillis", over},
		{"duration({seconds: 9223372036, nanoseconds: 854775807}).nanoseconds", "9223372036854775807"},
		{"duration({seconds: 9223372036, nanoseconds: 854775808}).nanoseconds", over},
		{"duration({seconds: -9223372036, nanoseconds: -854775808}).nanoseconds", "-9223372036854775808"},
		{"duration({seconds: -9223372036, nanoseconds: -854775809}).nanoseconds", over},
		{"duration({seconds: -1, milliseconds: -500}).milliseconds", "-1500"},
		{"duration({seconds: -1, milliseconds: -1, microseconds: -500}).milliseconds", "-1002"},
		{"datetime('1969-12-31T23:59:58.5Z').epochMillis", "-1500"},
	} {
		for _, stmt := range []string{"RETURN " + tc.x + " AS r", "UNWIND [1] AS one WITH one, " + tc.x + " AS r RETURN r"} {
			got := ""
			res, err := eng.RunAny(t.Context(), stmt, nil)
			if err == nil {
				for res.Next() {
					got = strings.Replace(fmt.Sprint(res.Record()["r"]), "<nil>", "null", 1)
				}
				err = res.Err()
				_ = res.Close()
			}
			if tc.want == none || tc.want == over {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%s = %s, error %v, want %q", stmt, got, err, tc.want)
				}
			} else if err != nil || got != tc.want {
				t.Errorf("%s = %s, error %v, want %s", stmt, got, err, tc.want)
			}
		}
	}
}
