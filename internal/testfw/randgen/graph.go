package randgen

import (
	"math/rand/v2"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// GraphSpec parameterises [Graph]. The zero value of a field selects the
// default its documentation states.
type GraphSpec struct {
	// Nodes is the number of nodes; it must not be negative.
	Nodes int
	// AvgDegree is the mean number of relationships per node: the graph has
	// round(Nodes*AvgDegree) relationships (none when Nodes is 0). It must
	// not be negative.
	AvgDegree float64
	// Labels, RelTypes and PropKeys are the sizes of the label, relationship
	// type and property key vocabularies. 0 draws a low-cardinality size: 1 to
	// 4 three times in four, otherwise up to 64.
	Labels, RelTypes, PropKeys int
	// MaxLabels bounds the labels of one node (default 3); MaxProps bounds
	// the properties of one node or relationship (default 4).
	MaxLabels, MaxProps int
	// SelfLoopProb is the probability that a relationship is a self-loop.
	SelfLoopProb float64
	// ParallelProb is the probability that a relationship repeats the
	// endpoints of the previous one (a parallel relationship).
	ParallelProb float64
	// HubSkew is the probability that an endpoint is drawn from the hub set,
	// the first max(1, Nodes/100) nodes, rather than uniformly.
	HubSkew float64
	// DuplicateValueProb is the probability that a property takes a value
	// already given to the same key, so equal values recur across entities.
	DuplicateValueProb float64
	// MinWeight and MaxWeight bound relationship weights, drawn by [Int64];
	// both 0 selects [0, 1000]. MinWeight must not exceed MaxWeight.
	MinWeight, MaxWeight int64
	// MaxValueBytes bounds the string and byte-slice payload of one property
	// value (default 256).
	MaxValueBytes int
}

// GraphData is a generated labelled property graph: nodes with a unique key,
// labels and properties, and relationships between them. It is a plain value
// the caller owns.
type GraphData struct {
	Nodes []Node
	Rels  []Rel
}

// Node is one generated node. Key is unique within its graph; Labels hold no
// duplicate; Props hold no duplicate key.
type Node struct {
	Key    string
	Labels []string
	Props  []paged.Property
}

// Rel is one generated relationship from node index Src to node index Dst of
// its graph. Props hold no duplicate key.
type Rel struct {
	Src, Dst int
	Type     string
	Weight   int64
	Props    []paged.Property
}

// Graph returns a random labelled property graph shaped by spec. Labels,
// relationship types and property keys are drawn from vocabularies with a
// bias to their first entries (a Zipf-like low cardinality); endpoints follow
// spec's hub skew, self-loop and parallel-relationship probabilities. It
// panics on an invalid spec.
func Graph(r *rand.Rand, spec GraphSpec) *GraphData { //nolint:gocritic // hugeParam: by value as the task specifies; called once per graph, and the caller's spec stays unaliased
	if spec.Nodes < 0 || spec.AvgDegree < 0 || spec.Labels < 0 || spec.RelTypes < 0 || spec.PropKeys < 0 ||
		spec.MaxLabels < 0 || spec.MaxProps < 0 || spec.MaxValueBytes < 0 || spec.MinWeight > spec.MaxWeight {
		panic("randgen: invalid GraphSpec")
	}
	maxLabels := orDefault(spec.MaxLabels, 3)
	maxProps := orDefault(spec.MaxProps, 4)
	maxBytes := orDefault(spec.MaxValueBytes, 256)
	lo, hi := spec.MinWeight, spec.MaxWeight
	if lo == 0 && hi == 0 {
		hi = 1000
	}
	labels := vocabulary(r, "L", spec.Labels)
	types := vocabulary(r, "T", spec.RelTypes)
	pg := newPropGen(vocabulary(r, "p", spec.PropKeys), spec.DuplicateValueProb, maxBytes)

	g := &GraphData{Nodes: make([]Node, spec.Nodes)}
	for i := range g.Nodes {
		g.Nodes[i] = Node{
			Key:    "n" + strconv.Itoa(i),
			Labels: pickDistinct(r, labels, r.IntN(maxLabels+1)),
			Props:  pg.props(r, r.IntN(maxProps+1)),
		}
	}
	if spec.Nodes == 0 {
		return g
	}
	m := int(float64(spec.Nodes)*spec.AvgDegree + 0.5)
	g.Rels = make([]Rel, m)
	hubs := max(1, spec.Nodes/100)
	endpoint := func() int {
		if r.Float64() < spec.HubSkew {
			return r.IntN(hubs)
		}
		return r.IntN(spec.Nodes)
	}
	for i := range g.Rels {
		var src, dst int
		switch {
		case i > 0 && r.Float64() < spec.ParallelProb:
			src, dst = g.Rels[i-1].Src, g.Rels[i-1].Dst
		case r.Float64() < spec.SelfLoopProb:
			src = endpoint()
			dst = src
		default:
			src, dst = endpoint(), endpoint()
		}
		g.Rels[i] = Rel{
			Src: src, Dst: dst,
			Type:   zipf(r, types),
			Weight: Int64(r, lo, hi),
			Props:  pg.props(r, r.IntN(maxProps+1)),
		}
	}
	return g
}

// orDefault returns v, or def when v is 0.
func orDefault(v, def int) int {
	if v == 0 {
		return def
	}
	return v
}

// vocabulary returns n distinct token names (a low-cardinality size when n is
// 0): prefix and an index, a quarter of them with a UTF-8 suffix.
func vocabulary(r *rand.Rand, prefix string, n int) []string {
	if n == 0 {
		n = 1 + r.IntN(4)
		if r.IntN(4) == 0 {
			n = 1 + r.IntN(64)
		}
	}
	v := make([]string, n)
	for i := range v {
		v[i] = prefix + strconv.Itoa(i)
		if r.IntN(4) == 0 {
			v[i] += "_" + string(appendUTF8(nil, r, 1+r.IntN(12)))
		}
	}
	return v
}

// zipf returns an element of the non-empty v, the i-th with a probability
// falling with i: the index is the minimum of two uniform draws.
func zipf[T any](r *rand.Rand, v []T) T {
	return v[min(r.IntN(len(v)), r.IntN(len(v)))]
}

// pickDistinct returns up to n distinct elements of v, chosen with [zipf].
func pickDistinct(r *rand.Rand, v []string, n int) []string {
	n = min(n, len(v))
	out := make([]string, 0, n)
	for range 2 * n {
		if len(out) == n {
			break
		}
		s := zipf(r, v)
		if !containsString(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// containsString reports whether s holds x.
func containsString(s []string, x string) bool {
	for _, e := range s {
		if e == x {
			return true
		}
	}
	return false
}

// propGen draws property lists over a key vocabulary, recalling earlier
// values per key so that duplicates recur.
type propGen struct {
	keys     []string
	seen     map[string][]value.PropertyValue
	dupProb  float64
	maxBytes int
}

// maxRecall bounds the values remembered per key.
const maxRecall = 16

// newPropGen returns a propGen over keys.
func newPropGen(keys []string, dupProb float64, maxBytes int) *propGen {
	return &propGen{keys: keys, seen: make(map[string][]value.PropertyValue, len(keys)), dupProb: dupProb, maxBytes: maxBytes}
}

// props returns up to n properties with distinct keys.
func (p *propGen) props(r *rand.Rand, n int) []paged.Property {
	keys := pickDistinct(r, p.keys, n)
	if len(keys) == 0 {
		return nil
	}
	out := make([]paged.Property, len(keys))
	for i, k := range keys {
		out[i] = paged.Property{Key: k, Value: p.value(r, k)}
	}
	return out
}

// value returns a value for key k: an earlier value of k with probability
// dupProb, a fresh one otherwise.
func (p *propGen) value(r *rand.Rand, k string) value.PropertyValue {
	prev := p.seen[k]
	if len(prev) > 0 && r.Float64() < p.dupProb {
		return cloneValue(prev[r.IntN(len(prev))])
	}
	v := PropertyValue(r, nil, p.maxBytes)
	if len(prev) < maxRecall {
		p.seen[k] = append(prev, v)
	} else {
		prev[r.IntN(maxRecall)] = v
	}
	return v
}

// cloneValue returns v with its byte-slice and list payloads copied, so a
// recalled value does not alias the value it repeats.
func cloneValue(v value.PropertyValue) value.PropertyValue {
	if b, ok := v.Bytes(); ok {
		return value.BytesValue(append([]byte{}, b...))
	}
	if l, ok := v.List(); ok {
		c := make([]value.PropertyValue, len(l))
		for i, e := range l {
			c[i] = cloneValue(e)
		}
		return value.ListValue(c)
	}
	return v
}
