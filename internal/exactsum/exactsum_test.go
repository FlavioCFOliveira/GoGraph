package exactsum

import (
	"errors"
	"math"
	"math/big"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/calendar"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// drawInt draws small integers and integers at the ends of Int64, so that a running total
// crosses the limits both ways.
func drawInt(r *rand.Rand) int64 {
	d := int64(r.IntN(2000))
	switch r.IntN(4) {
	case 0:
		return math.MaxInt64 - d
	case 1:
		return math.MinInt64 + d
	case 2:
		return int64(r.Uint64())
	}
	return d - 1000
}

// TestSum_Integers compares the sum with math/big, in two orders: the exact total, or the
// overflow error exactly when the total does not fit an Int64; and the float nearest to the
// total once a float was seen (rmp #4166).
func TestSum_Integers(t *testing.T) {
	r := testfw.Begin(t).Rand()
	fits, over := 0, 0
	for range testfw.AtLeast(r, 2000) {
		vals := make([]int64, r.IntN(9))
		total := new(big.Int)
		for i := range vals {
			vals[i] = drawInt(r)
			total.Add(total, big.NewInt(vals[i]))
		}
		for range 2 {
			r.Shuffle(len(vals), func(i, j int) { vals[i], vals[j] = vals[j], vals[i] })
			var s Sum
			for _, v := range vals {
				s.AddInt(v)
			}
			got, err := s.Result()
			if total.IsInt64() {
				fits++
				if err != nil || got != expr.Value(expr.IntegerValue(total.Int64())) {
					t.Fatalf("sum of %v = %v, %v; want %v", vals, got, err, total)
				}
			} else {
				over++
				var ee *expr.EvalError
				if !errors.As(err, &ee) || !strings.HasPrefix(ee.Msg, "ArithmeticOverflow: ") {
					t.Fatalf("sum of %v = %v, error %v; want an ArithmeticOverflow", vals, got, err)
				}
			}
			s.SeeFloat()
			want, _ := new(big.Float).SetInt(total).Float64()
			if got, err := s.Result(); err != nil || got != expr.Value(expr.FloatValue(want)) {
				t.Fatalf("float of the sum of %v = %v, %v; want %v", vals, got, err, want)
			}
		}
	}
	if fits == 0 || over == 0 {
		t.Fatalf("%d sums fit and %d do not; want both", fits, over)
	}
}

// TestSum_FloatRounding checks the conversion where the bits that a shift drops decide the
// rounding: next to a tie, above 2^64.
func TestSum_FloatRounding(t *testing.T) {
	r := testfw.Begin(t).Rand()
	for range testfw.AtLeast(r, 5000) {
		n := new(big.Int).Lsh(big.NewInt(1<<53+int64(r.IntN(8))), uint(1+r.IntN(60)))
		half := new(big.Int).Rsh(new(big.Int).Lsh(big.NewInt(1), n.TrailingZeroBits()), 1)
		n.Add(n, half).Add(n, big.NewInt(int64(r.IntN(3)-1)))
		if r.IntN(2) == 0 {
			n.Neg(n)
		}
		hi := new(big.Int).Rsh(n, 64) // rounds towards minus infinity, as two's complement does
		lo := new(big.Int).Sub(n, new(big.Int).Lsh(hi, 64))
		s := int128{hi: hi.Int64(), lo: lo.Uint64()}
		want, _ := new(big.Float).SetInt(n).Float64()
		if got := s.float(); got != want {
			t.Fatalf("float of %v = %v, want %v", n, got, want)
		}
	}
}

// TestAgg_Durations compares the sum of random durations, in two orders, with math/big for
// each component and with funcs.SumAgg wherever that one returns a value.
func TestAgg_Durations(t *testing.T) {
	r := testfw.Begin(t).Rand()
	const giga = 1_000_000_000
	component := func() int64 {
		if r.IntN(2) == 0 {
			return int64(r.IntN(5) - 2)
		}
		return drawInt(r) / []int64{1, 86_400, 2_629_746}[r.IntN(3)]
	}
	fits, over, stepOnly := 0, 0, 0
	for range testfw.AtLeast(r, 5000) {
		vals := make([]expr.DurationValue, 1+r.IntN(5))
		var months, days, nanos big.Int
		for i := range vals {
			// Mostly one component is large; three of them together seldom fit.
			c := [3]int64{}
			for range 1 + r.IntN(2) {
				c[r.IntN(3)] = component()
			}
			vals[i] = expr.NewDuration(c[0], c[1], c[2]/2, int32(r.IntN(giga)))
			months.Add(&months, big.NewInt(vals[i].Months))
			days.Add(&days, big.NewInt(vals[i].Days))
			nanos.Add(&nanos, new(big.Int).Mul(big.NewInt(vals[i].Seconds), big.NewInt(giga)))
			nanos.Add(&nanos, big.NewInt(int64(vals[i].Nanos)))
		}
		seconds, rest := new(big.Int).DivMod(&nanos, big.NewInt(giga), new(big.Int))
		ok := months.IsInt64() && days.IsInt64() && seconds.IsInt64() &&
			calendar.DurationFits(months.Int64(), days.Int64(), seconds.Int64())
		for range 2 {
			r.Shuffle(len(vals), func(i, j int) { vals[i], vals[j] = vals[j], vals[i] })
			a, byStep := New(), funcs.NewSumAgg()()
			var stepErr error
			for _, v := range vals {
				if err := a.Step(v); err != nil {
					t.Fatal(err)
				}
				if stepErr == nil {
					stepErr = byStep.Step(v)
				}
			}
			if err := Err(a); (err == nil) != ok {
				t.Fatalf("sum of %v: error %v; the total fits: %v", vals, err, ok)
			}
			if !ok {
				over++
				if stepErr == nil {
					t.Fatalf("sum of %v: funcs.SumAgg returns %v, the total does not fit", vals, byStep.Result())
				}
				continue
			}
			fits++
			want := expr.DurationValue{Months: months.Int64(), Days: days.Int64(), Seconds: seconds.Int64(), Nanos: int32(rest.Int64())}
			if got := a.Result(); got != expr.Value(want) {
				t.Fatalf("sum of %v = %#v, want %#v", vals, got, want)
			}
			if stepErr != nil {
				stepOnly++
			} else if got := byStep.Result(); got != expr.Value(want) {
				t.Fatalf("sum of %v: funcs.SumAgg returns %#v, want %#v", vals, got, want)
			}
		}
	}
	if fits == 0 || over == 0 || stepOnly == 0 {
		t.Fatalf("%d sums fit, %d do not, %d fail only at a step; want all three", fits, over, stepOnly)
	}
}

// TestAgg checks what an aggregator adds to a sum: nulls, types and durations.
func TestAgg(t *testing.T) {
	testfw.Begin(t)
	day := expr.NewDuration(0, 1, 0, 0)
	for _, tc := range []struct {
		name string
		vals []expr.Value
		want string // the value, or the start of the error of a step
	}{
		{"nothing", nil, "0"},
		{"nulls", []expr.Value{expr.Null, expr.Null}, "0"},
		{"durations", []expr.Value{expr.Null, day, day}, "P2D"},
		{"a duration after a number", []expr.Value{expr.IntegerValue(1), day}, "InvalidArgumentType: sum() cannot mix"},
		{"a number after a duration", []expr.Value{day, expr.FloatValue(1)}, "InvalidArgumentType: sum() cannot mix"},
		{"a string", []expr.Value{expr.IntegerValue(1), expr.StringValue("a")}, "InvalidArgumentType: sum() accepts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			a := New()
			a.Init()
			got := ""
			for _, v := range tc.vals {
				if err := a.Step(v); err != nil {
					var ee *expr.EvalError
					if !errors.As(err, &ee) {
						t.Fatalf("error of type %T", err)
					}
					got = ee.Msg
					break
				}
			}
			if got == "" {
				if err := Err(a); err != nil {
					t.Fatal(err)
				}
				got = a.Result().String()
			}
			if !strings.HasPrefix(got, tc.want) {
				t.Fatalf("%s, want %s", got, tc.want)
			}
		})
	}
}
