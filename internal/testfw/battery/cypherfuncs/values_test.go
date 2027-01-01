package cypherfuncs_test

import (
	"math"
	"math/rand/v2"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

// render returns the canonical text of an engine value (entities by
// identity, floats exactly, temporals and points by their String form).
func render(v expr.Value) string { return cyphergen.Render(cyphergen.FromEngine(v)) }

// sameValue reports whether got equals want exactly, or, with tol > 0, a
// float within tol relative (absolute below 1).
func sameValue(want, got expr.Value, tol float64) bool {
	if tol > 0 {
		w, wok := want.(expr.FloatValue)
		g, gok := got.(expr.FloatValue)
		if wok && gok {
			wf, gf := float64(w), float64(g)
			if math.IsNaN(wf) || math.IsInf(wf, 0) {
				return render(want) == render(got)
			}
			return math.Abs(wf-gf) <= tol*math.Max(1, math.Abs(wf))
		}
	}
	return render(want) == render(got)
}

func genInt(r *rand.Rand) int64 {
	switch r.IntN(10) {
	case 0:
		return randgen.Int64(r, math.MinInt64, math.MaxInt64)
	case 1:
		return []int64{0, 1, -1, math.MaxInt64, math.MinInt64}[r.IntN(5)]
	case 2, 3:
		return randgen.Int64(r, -1_000_000, 1_000_000)
	}
	return randgen.Int64(r, -100, 100)
}

func genFloat(r *rand.Rand) float64 {
	switch r.IntN(12) {
	case 0:
		return []float64{math.NaN(), math.Inf(1), math.Inf(-1), math.Copysign(0, -1), 0}[r.IntN(5)]
	case 1:
		return randgen.Float64(r, -1e300, 1e300)
	case 2:
		return float64(randgen.Int64(r, -100, 100)) + 0.25*float64(r.IntN(4))
	}
	return randgen.Float64(r, -1000, 1000)
}

// genString draws ASCII or UTF-8 text with occasional surrounding whitespace.
func genString(r *rand.Rand) string {
	sk := randgen.ASCII
	if r.IntN(3) == 0 {
		sk = randgen.UTF8
	}
	s := randgen.String(r, sk, 10)
	if r.IntN(4) == 0 {
		ws := []string{" ", "\t", "\n", "\r", "  "}
		s = ws[r.IntN(len(ws))] + s + ws[r.IntN(len(ws))]
	}
	return s
}

func genNumber(r *rand.Rand) expr.Value {
	if r.IntN(2) == 0 {
		return expr.IntegerValue(genInt(r))
	}
	return expr.FloatValue(genFloat(r))
}

// genScalar draws a value of one of the property scalar kinds, or null.
func genScalar(r *rand.Rand) expr.Value {
	switch r.IntN(5) {
	case 0:
		return expr.IntegerValue(genInt(r))
	case 1:
		return expr.FloatValue(genFloat(r))
	case 2:
		return expr.StringValue(genString(r))
	case 3:
		return expr.BoolValue(r.IntN(2) == 0)
	}
	return expr.Null
}

// genDate draws a date in years 1..9999.
func genDate(r *rand.Rand) expr.DateValue {
	t := time.Date(1+r.IntN(9999), time.Month(1+r.IntN(12)), 1+r.IntN(28), 0, 0, 0, 0, time.UTC)
	return expr.DateValue{Year: t.Year(), Month: int(t.Month()), Day: t.Day()}
}

func genDateTime(r *rand.Rand) expr.DateTimeValue {
	d := genDate(r)
	zone := time.FixedZone("", (r.IntN(37)-18)*1800)
	return expr.NewDateTime(d.Year, d.Month, d.Day, r.IntN(24), r.IntN(60), r.IntN(60), r.IntN(1_000_000_000), zone)
}

func genLocalDateTime(r *rand.Rand) expr.LocalDateTimeValue {
	d := genDate(r)
	return expr.NewLocalDateTime(d.Year, d.Month, d.Day, r.IntN(24), r.IntN(60), r.IntN(60), r.IntN(1_000_000_000))
}

func genLocalTime(r *rand.Rand) expr.LocalTimeValue {
	return expr.NewLocalTime(r.IntN(24), r.IntN(60), r.IntN(60), r.IntN(1_000_000_000))
}

func genTime(r *rand.Rand) expr.TimeValue {
	return expr.NewTime(r.IntN(24), r.IntN(60), r.IntN(60), r.IntN(1_000_000_000), (r.IntN(37)-18)*1800)
}

func genDuration(r *rand.Rand) expr.DurationValue {
	return expr.DurationValue{
		Months:  int64(r.IntN(41) - 20),
		Days:    int64(r.IntN(61) - 30),
		Seconds: int64(r.IntN(200_001) - 100_000),
		Nanos:   r.Int32N(1_000_000_000),
	}
}

func genPoint(r *rand.Rand) expr.PointValue {
	switch r.IntN(3) {
	case 0:
		return expr.PointValue{SRID: 7203, X: randgen.Float64(r, -1e6, 1e6), Y: randgen.Float64(r, -1e6, 1e6)}
	case 1:
		return expr.PointValue{SRID: 9157, X: randgen.Float64(r, -1e6, 1e6), Y: randgen.Float64(r, -1e6, 1e6), Z: randgen.Float64(r, -1e6, 1e6)}
	}
	return expr.PointValue{SRID: 4326, X: randgen.Float64(r, -180, 180), Y: randgen.Float64(r, -90, 90)}
}

// genValue draws a value of any kind, containers nested up to depth.
func genValue(r *rand.Rand, depth int) expr.Value {
	n := 13
	if depth <= 0 {
		n = 11
	}
	switch r.IntN(n) {
	case 0, 1:
		return genScalar(r)
	case 2:
		return expr.IntegerValue(genInt(r))
	case 3:
		return expr.FloatValue(genFloat(r))
	case 4:
		return genDate(r)
	case 5:
		return genDateTime(r)
	case 6:
		return genLocalTime(r)
	case 7:
		return genTime(r)
	case 8:
		if r.IntN(2) == 0 {
			return genLocalDateTime(r)
		}
		return genDuration(r)
	case 9:
		return genPoint(r)
	case 10:
		if r.IntN(2) == 0 {
			return expr.NodeValue{ID: uint64(r.IntN(8)), Labels: []string{"L"}, Properties: expr.MapValue{"k": expr.IntegerValue(r.IntN(3))}}
		}
		return expr.RelationshipValue{ID: uint64(r.IntN(8)), Type: "T", StartID: 1, EndID: 2}
	case 11:
		l := make(expr.ListValue, r.IntN(4))
		for i := range l {
			l[i] = genValue(r, depth-1)
		}
		return l
	}
	m := expr.MapValue{}
	for range r.IntN(3) {
		m[string(rune('a'+r.IntN(4)))] = genValue(r, depth-1)
	}
	return m
}
