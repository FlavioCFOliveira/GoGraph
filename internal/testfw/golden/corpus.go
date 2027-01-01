package golden

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"path"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
)

// Entry is one input of the corpus manifest. The input is a pure function of the
// entry.
type Entry struct {
	Family string `json:"family"`
	Name   string `json:"name"`
	// Seed is the hexadecimal seed of oracle.SeedRand.
	Seed string `json:"seed"`
	// Kind is "graph", "network" or "matrix".
	Kind string `json:"kind"`
	// N is oracle.Spec.N, the vertices of a network, or the rows of a matrix.
	N int `json:"n"`
	// M is the number of columns of a matrix.
	M int `json:"m,omitempty"`
	// Domain is the oracle domain of a graph.
	Domain oracle.Domain `json:"domain,omitempty"`
	// Weights is "nonneg" (default), "positive" or "unit".
	Weights string `json:"weights,omitempty"`
	// Integer draws integer weights.
	Integer bool `json:"integer,omitempty"`
	// Transform is applied to the drawn graph: "simple" removes self-loops
	// and parallel arcs, "simple-undirected" also reciprocal ones, "loopless"
	// only self-loops.
	Transform string `json:"transform,omitempty"`
	// Params are passed to the script and stored in the golden.
	Params Values `json:"params,omitempty"`
}

// Manifest is the list of corpus entries.
type Manifest struct {
	Schema  int     `json:"schema"`
	Entries []Entry `json:"entries"`
}

// Corpus is the content of one corpus file: the entries of a family without
// values.
type Corpus struct {
	Schema  int     `json:"schema"`
	Family  string  `json:"family"`
	Entries []*File `json:"entries"`
}

// ReadManifest returns the embedded manifest.
func ReadManifest() (*Manifest, error) {
	var m Manifest
	return &m, readInto("testdata/corpus/MANIFEST.json", &m)
}

// ReadCorpus returns the embedded corpus file of family.
func ReadCorpus(family string) (*Corpus, error) {
	var c Corpus
	return &c, readInto(path.Join("testdata", "corpus", family+".json"), &c)
}

func readInto(name string, into any) error {
	b, err := files.ReadFile(name)
	if err != nil {
		return fmt.Errorf("golden: %w", err)
	}
	if err := decode(b, into); err != nil {
		return fmt.Errorf("golden: %s: %w", name, err)
	}
	return nil
}

// GenerateFamily returns the corpus of family, generated from the manifest with
// the current generators.
func (m *Manifest) GenerateFamily(family string) (*Corpus, error) {
	c := &Corpus{Schema: SchemaVersion, Family: family}
	for i := range m.Entries {
		if m.Entries[i].Family != family {
			continue
		}
		f, err := m.Entries[i].Generate()
		if err != nil {
			return nil, err
		}
		c.Entries = append(c.Entries, f)
	}
	if len(c.Entries) == 0 {
		return nil, fmt.Errorf("golden: the manifest has no entry of family %q", family)
	}
	return c, nil
}

// Generate returns the entry's input and parameters. Two parameters are computed
// from the graph: "alpha" of family katz, the attenuation GoGraph selects
// (oracle.KatzAlpha), and "labels" of family modularity, a random partition of
// the live ids.
func (e *Entry) Generate() (*File, error) {
	seed, err := strconv.ParseUint(e.Seed, 16, 64)
	if err != nil {
		return nil, fmt.Errorf("golden: %s/%s: seed: %w", e.Family, e.Name, err)
	}
	r := oracle.SeedRand(seed)
	f := &File{Schema: SchemaVersion, Family: e.Family, Name: e.Name, Seed: e.Seed, Params: Values{}, Values: Values{}}
	for k, v := range e.Params {
		f.Params[k] = v
	}
	switch e.Kind {
	case "network":
		f.Input = storeNetwork(oracle.RandomNetwork(r, oracle.NetworkSpec{
			N: e.N, MaxCost: 20, NegativeCosts: r.IntN(2) == 0, Simple: e.Transform == "simple",
		}))
	case "matrix":
		c := oracle.RandomCosts(r, e.N, e.M)
		f.Input = Graph{Arcs: [][2]int{}, Rows: c.N, Cols: c.M, Matrix: hexes(c.Cost)}
	case "graph":
		g, err := e.graph(r)
		if err != nil {
			return nil, err
		}
		f.Input = storeGraph(g)
		switch e.Family {
		case "katz":
			f.Params["alpha"], err = json.Marshal(hexFloat(oracle.KatzAlpha(g)))
		case "modularity":
			f.Params["labels"], err = json.Marshal(randomLabels(r, g))
		}
		if err != nil {
			return nil, fmt.Errorf("golden: %s/%s: %w", e.Family, e.Name, err)
		}
	default:
		return nil, fmt.Errorf("golden: %s/%s: unknown kind %q", e.Family, e.Name, e.Kind)
	}
	return f, nil
}

// graph draws the entry's graph.
func (e *Entry) graph(r *rand.Rand) (*oracle.Graph[float64], error) {
	kinds := map[string]oracle.WeightKind{
		"": oracle.WeightNonNeg, "nonneg": oracle.WeightNonNeg,
		"positive": oracle.WeightPositive, "unit": oracle.WeightUnit,
	}
	kind, ok := kinds[e.Weights]
	if !ok {
		return nil, fmt.Errorf("golden: %s/%s: unknown weights %q", e.Family, e.Name, e.Weights)
	}
	spec := oracle.Spec{N: e.N, Weights: kind}
	var g *oracle.Graph[float64]
	if e.Integer {
		g = oracle.Convert[float64](oracle.Generate[int64](r, e.Domain, spec))
	} else {
		g = oracle.Generate[float64](r, e.Domain, spec)
	}
	switch e.Transform {
	case "":
	case "simple":
		g = g.Simple(false)
	case "simple-undirected":
		g = g.Simple(true)
	case "loopless":
		for i := len(g.Arcs) - 1; i >= 0; i-- {
			if g.Arcs[i].From == g.Arcs[i].To {
				g = g.WithoutArc(i)
			}
		}
	default:
		return nil, fmt.Errorf("golden: %s/%s: unknown transform %q", e.Family, e.Name, e.Transform)
	}
	return g, nil
}

// randomLabels returns a random partition of the live ids into at most four
// classes, -1 elsewhere.
func randomLabels(r *rand.Rand, g *oracle.Graph[float64]) []int {
	labels := make([]int, g.N)
	k := 1 + r.IntN(4)
	for v, live := range g.Live() {
		labels[v] = oracle.GhostLabel
		if live {
			labels[v] = r.IntN(k)
		}
	}
	return labels
}

func storeGraph(g *oracle.Graph[float64]) Graph {
	s := Graph{
		Domain: string(g.Domain), N: g.N, Arcs: make([][2]int, 0, len(g.Arcs)),
		Source: int(g.Source), Target: int(g.Target), NLeft: g.NLeft, //nolint:gosec // ids below N
	}
	for v, ghost := range g.Ghost {
		if ghost {
			s.Ghosts = append(s.Ghosts, v)
		}
	}
	for _, a := range g.Arcs {
		s.Arcs = append(s.Arcs, [2]int{int(a.From), int(a.To)}) //nolint:gosec // ids below N
		s.Weights = append(s.Weights, hexFloat(a.W))
	}
	return s
}

func storeNetwork(n *oracle.Network) Graph {
	s := Graph{N: n.N, Arcs: make([][2]int, 0, len(n.Edges)), Source: n.Src, Target: n.Sink}
	for _, e := range n.Edges {
		s.Arcs = append(s.Arcs, [2]int{e.From, e.To})
		s.Caps = append(s.Caps, e.Cap)
		s.Costs = append(s.Costs, e.Cost)
	}
	return s
}

// hexFloat renders x as a hexadecimal float, exactly.
func hexFloat(x float64) string { return strconv.FormatFloat(x, 'x', -1, 64) }

func hexes(x []float64) []string {
	out := make([]string, len(x))
	for i, v := range x {
		out[i] = hexFloat(v)
	}
	return out
}
