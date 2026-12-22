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
// three scalars without NaN (homogeneous nine times in ten).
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
		switch r.IntN(10) {
		case 0, 1:
			return value.Int64Value(randgen.Int64(r, -(1 << 40), 1<<40))
		case 2, 3, 4:
			return value.Int64Value(randgen.Int64(r, -1000, 1000))
		}
		return value.Int64Value(randgen.Int64(r, -5, 5))
	case 2:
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

func isNaNValue(v value.PropertyValue) bool {
	f, ok := v.Float64()
	return ok && math.IsNaN(f)
}
