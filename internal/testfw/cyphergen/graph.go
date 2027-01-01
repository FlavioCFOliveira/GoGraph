package cyphergen

import (
	"math"
	"math/rand/v2"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

// DomainGraph returns a random graph of at most maxNodes nodes for the
// differential batteries: randgen.Graph's structure (labels, relationship
// types and property keys from low-cardinality vocabularies, hubs,
// self-loops, parallel relationships, recurring values) with every property
// value drawn from the evaluator's domain: strings (ASCII or UTF-8, at most 8
// bytes), integers (biased to small magnitudes, never beyond 2^40, so no sum
// of a few thousand of them overflows), floats (integral ones that equal an
// integer, NaN and the infinities included), booleans, and lists of up to
// three scalars without NaN (homogeneous nine times in ten). One number in four
// is an [edgeInt] or an [edgeFloat], where the two kinds of number meet: an integer
// sum of those may overflow, which fails the statement in the evaluator and in the engine.
//
// Temporal, spatial, time and byte values are left out: the Fragment profile
// has no literal of those kinds and the evaluator does not implement their
// semantics; the plan duel (internal/testfw/battery/cyphereq) and the function
// battery cover them.
func DomainGraph(r *rand.Rand, maxNodes int) *randgen.GraphData {
	data := randgen.Graph(r, randgen.GraphSpec{
		Nodes:              r.IntN(maxNodes + 1),
		AvgDegree:          r.Float64() * 2,
		SelfLoopProb:       0.1,
		ParallelProb:       0.1,
		DuplicateValueProb: 0.3,
		MaxValueBytes:      8,
	})
	pool := map[string][]value.PropertyValue{}
	redraw := func(key string) value.PropertyValue {
		if old := pool[key]; len(old) > 0 && r.IntN(3) == 0 {
			return old[r.IntN(len(old))]
		}
		v := domainValue(r, true)
		pool[key] = append(pool[key], v)
		return v
	}
	for i := range data.Nodes {
		for j := range data.Nodes[i].Props {
			data.Nodes[i].Props[j].Value = redraw(data.Nodes[i].Props[j].Key)
		}
	}
	for i := range data.Rels {
		for j := range data.Rels[i].Props {
			data.Rels[i].Props[j].Value = redraw(data.Rels[i].Props[j].Key)
		}
	}
	return data
}

// domainValue draws one value of the evaluator's domain; a list only when
// list is set.
func domainValue(r *rand.Rand, list bool) value.PropertyValue {
	n := 4
	if list {
		n = 5
	}
	switch r.IntN(n) {
	case 0:
		sk := randgen.ASCII
		if r.IntN(3) == 0 {
			sk = randgen.UTF8
		}
		return value.StringValue(randgen.String(r, sk, 8))
	case 1:
		if r.IntN(edgeOneIn) == 0 {
			return value.Int64Value(edgeInt(r))
		}
		switch r.IntN(10) {
		case 0, 1:
			return value.Int64Value(randgen.Int64(r, -(1 << 40), 1<<40))
		case 2, 3, 4:
			return value.Int64Value(randgen.Int64(r, -1000, 1000))
		}
		return value.Int64Value(randgen.Int64(r, -5, 5))
	case 2:
		if r.IntN(edgeOneIn) == 0 {
			return value.Float64Value(edgeFloat(r))
		}
		switch r.IntN(20) {
		case 0:
			return value.Float64Value(math.NaN())
		case 1:
			return value.Float64Value(math.Inf(1 - 2*r.IntN(2)))
		case 2, 3:
			return value.Float64Value(float64(randgen.Int64(r, -5, 5)))
		}
		return value.Float64Value(math.Round(randgen.Float64(r, -1000, 1000)*1000) / 1000)
	case 3:
		return value.BoolValue(r.IntN(2) == 0)
	}
	elems := make([]value.PropertyValue, r.IntN(4))
	var first value.PropertyValue
	for i := range elems {
		e := domainValue(r, false)
		for isNaNValue(e) {
			e = domainValue(r, false)
		}
		if i == 0 {
			first = e
		} else if r.IntN(10) != 0 {
			for e.Kind() != first.Kind() || isNaNValue(e) {
				e = domainValue(r, false)
			}
		}
		elems[i] = e
	}
	return value.ListValue(elems)
}

// edgeOneIn is how often a number is one of the edges: once in so many.
const edgeOneIn = 4

// edgeInt returns an integer next to a power of two at which an INTEGER and a FLOAT
// stop being the same number: 2^53, from where not every integer has a float, 2^62,
// and 2^63, the end of the integers. The powers are few, so that two draws meet.
func edgeInt(r *rand.Rand) int64 {
	d := int64(r.IntN(5) - 2)
	switch r.IntN(6) {
	case 0:
		return -(1 << 53) + d
	case 1:
		return 1<<62 + d
	case 2:
		return math.MaxInt64 - int64(r.IntN(3))
	case 3:
		return math.MinInt64 + int64(r.IntN(3))
	}
	return 1<<53 + d
}

// edgeFloat returns a float next to the integers of [edgeInt], or -0.0.
func edgeFloat(r *rand.Rand) float64 {
	f := []float64{1 << 53, 1 << 53, -(1 << 53), 1 << 62, 1 << 63, -(1 << 63), math.Copysign(0, -1)}[r.IntN(7)]
	switch r.IntN(4) {
	case 0:
		return math.Nextafter(f, math.Inf(1))
	case 1:
		return math.Nextafter(f, math.Inf(-1))
	}
	return f
}

func isNaNValue(v value.PropertyValue) bool {
	f, ok := v.Float64()
	return ok && math.IsNaN(f)
}
