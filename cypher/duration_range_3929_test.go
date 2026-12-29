package cypher_test

// duration_range_3929_test.go — arithmetic of durations that has no valid result is an
// error, never another duration (rmp #3929).
//
// Layer: short.

import (
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestDurationRange_3929(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	eng := cypher.NewEngine(lpgtest.StringFloat64(t))
	value := func(x string) (string, error) {
		// Through a row and from a constant: both evaluators must agree.
		var out [2]string
		var errs [2]error
		for i, stmt := range []string{"RETURN toString(" + x + ") AS r", "UNWIND [1] AS one WITH one, " + x + " AS d RETURN toString(d) AS r"} {
			res, err := eng.RunAny(t.Context(), stmt, nil)
			if err == nil {
				for res.Next() {
					out[i] = strings.Trim(fmt.Sprint(res.Record()["r"]), `"`)
				}
				err = res.Err()
				_ = res.Close()
			}
			errs[i] = err
		}
		if out[0] != out[1] || (errs[0] == nil) != (errs[1] == nil) {
			t.Errorf("%s: %q (%v) as a constant, %q (%v) in a row", x, out[0], errs[0], out[1], errs[1])
		}
		return out[0], errs[0]
	}
	const day, long, seconds = "duration('P1D')", "duration({days: 100000000000000})", "duration({seconds: 9223372036854775807})"
	for _, tc := range []struct{ x, want string }{ // want is a value, or an error with a space
		{day + " / 0", "ArithmeticError: / by zero"},
		{day + " / 0.0", "ArithmeticError: / by zero"},
		{"duration('PT0S') / 0", "ArithmeticError: / by zero"},
		{day + " * (0.0 / 0.0)", "ArithmeticOverflow: duration"},
		{day + " / (0.0 / 0.0)", "ArithmeticOverflow: duration"},
		{day + " * (1.0 / 0.0)", "ArithmeticOverflow: duration"},
		{"(1.0 / 0.0) * " + day, "ArithmeticOverflow: duration"},
		{day + " / (1.0 / 0.0)", "PT0S"},
		{day + " * 9223372036854775807", "ArithmeticOverflow: duration"},
		{"duration('P2D') * 9223372036854775807", "ArithmeticOverflow: duration"},
		{"9223372036854775807 * duration('P2D')", "ArithmeticOverflow: duration"},
		{day + " * 1e300", "ArithmeticOverflow: duration"},
		{day + " / 1e-300", "ArithmeticOverflow: duration"},
		{long + " * 2", "ArithmeticOverflow: duration"},
		{long + " + " + long, "ArithmeticOverflow: duration"},
		{long + " - duration({days: -100000000000000})", "ArithmeticOverflow: duration"},
		{long + " + duration({seconds: 9000000000000000000})", "ArithmeticOverflow: duration"},
		{seconds + " + duration('PT1S')", "ArithmeticOverflow: duration"},
		{seconds + " + duration('PT0.6S') + duration('PT0.6S')", "ArithmeticOverflow: duration"},
		{long + " - " + long, "PT0S"},
		{long + " * -1", "P-100000000000000D"},
		{"duration({days: 50000000000000}) * 2", "P100000000000000D"},
		{"duration({nanoseconds: 9007199254740993}) * 9007199254740993 / 9007199254740993", "ArithmeticOverflow: duration"},
		{"duration({seconds: 9007199254740993}) / 9007199254740993", "PT1S"},
	} {
		got, err := value(tc.x)
		if strings.Contains(tc.want, " ") {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s = %q, error %v, want %q", tc.x, got, err, tc.want)
			}
		} else if err != nil || got != tc.want {
			t.Errorf("%s = %q, error %v, want %q", tc.x, got, err, tc.want)
		}
	}
	// Seconds times a whole number against math/big, on both sides of the limit.
	r := env.Rand()
	for range 200 {
		s, k := r.Int64()>>r.IntN(63), r.Int64()>>r.IntN(63)
		if r.IntN(2) == 0 {
			k = -k
		}
		want := new(big.Int).Mul(big.NewInt(s), big.NewInt(k))
		got, err := value(fmt.Sprintf("(duration({seconds: %d}) * %d).seconds", s, k))
		if want.IsInt64() != (err == nil) || err == nil && got != want.String() {
			t.Errorf("%d s * %d = %q, error %v, want %s", s, k, got, err, want)
		}
	}
}
