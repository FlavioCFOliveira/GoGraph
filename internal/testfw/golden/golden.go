package golden

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
)

// The schema and library versions every golden is written with.
const (
	SchemaVersion   = 1
	NetworkXVersion = "3.2.1"
	SciPyVersion    = "1.13.1"
	NumPyVersion    = "2.0.2"
)

// UndirectedFactor is GoGraph's betweenness on the symmetric projection divided
// by networkx's on the undirected graph: GoGraph sums over ordered pairs,
// networkx over unordered ones.
const UndirectedFactor = 2

//go:embed testdata
var files embed.FS

// Graph is the stored form of an input. Exactly one of three kinds of input is
// present: a graph (Arcs, Weights), a flow network (Arcs, Caps, Costs, Source,
// Target) or a cost matrix (Rows, Cols, Matrix). Floating-point numbers are
// hexadecimal strings, which lose nothing.
type Graph struct {
	Domain  string   `json:"domain,omitempty"`
	N       int      `json:"n"`
	Ghosts  []int    `json:"ghosts,omitempty"`
	Arcs    [][2]int `json:"arcs"`
	Weights []string `json:"weights,omitempty"`
	Caps    []int    `json:"caps,omitempty"`
	Costs   []int    `json:"costs,omitempty"`
	Source  int      `json:"source"`
	Target  int      `json:"target"`
	NLeft   int      `json:"nleft,omitempty"`
	Rows    int      `json:"rows,omitempty"`
	Cols    int      `json:"cols,omitempty"`
	Matrix  []string `json:"matrix,omitempty"`
}

// Values holds named JSON values: the parameters or the results of a golden. Its
// accessors fail the test when a value is missing or has another type.
type Values map[string]json.RawMessage

// File is one golden, or one corpus entry when Values is empty.
type File struct {
	Schema int    `json:"schema"`
	Family string `json:"family"`
	Name   string `json:"name"`
	// Seed is the hexadecimal seed the graph is generated from.
	Seed string `json:"seed"`
	// GeneratorSHA256 is the SHA-256 of the script that computed Values.
	GeneratorSHA256 string `json:"generator_sha256,omitempty"`
	NetworkX        string `json:"networkx,omitempty"`
	SciPy           string `json:"scipy,omitempty"`
	NumPy           string `json:"numpy,omitempty"`
	Input           Graph  `json:"graph"`
	Params          Values `json:"params"`
	Values          Values `json:"values"`
}

// families maps each family to the keys of its values.
//
// Distances are lists in which null means unreachable; classes are lists of id
// lists; a verdict is "ok" or "negcycle".
func families() map[string][]string {
	return map[string][]string{
		"bfs":                  {"dist", "dist_sym", "target_dist"},
		"sssp":                 {"dist", "target_dist"},
		"bellmanford":          {"verdict", "dist"},
		"apsp":                 {"verdict", "matrix"},
		"yen":                  {"costs"},
		"topo":                 {"is_dag"},
		"scc":                  {"components"},
		"wcc":                  {"components"},
		"closure":              {"descendants"},
		"bcc":                  {"blocks", "bridges", "articulation"},
		"euler":                {"directed_circuit", "directed_trail", "undirected_circuit", "undirected_trail"},
		"kcore":                {"coreness"},
		"triangles":            {"per_node", "total"},
		"diameter":             {"diameter"},
		"mst":                  {"total", "edges"},
		"matching":             {"size"},
		"assignment":           {"total"},
		"betweenness":          {"directed", "undirected"},
		"betweenness_weighted": {"directed", "undirected"},
		"closeness":            {"score"},
		"harmonic":             {"score"},
		"eigenvector":          {"score"},
		"katz":                 {"score"},
		"pagerank":             {"score"},
		"ppr":                  {"score"},
		"maxflow":              {"value"},
		"mincostflow":          {"value", "cost"},
		"mincut":               {"weight"},
		"modularity":           {"q", "louvain_q"},
	}
}

// Families returns the names of the golden families in ascending order.
func Families() []string {
	all := families()
	out := make([]string, 0, len(all))
	for f := range all {
		out = append(out, f)
	}
	slices.Sort(out)
	return out
}

// Keys returns the value keys every golden of family holds; nil for an unknown
// family.
func Keys(family string) []string { return families()[family] }

// Load returns the golden name of family.
func Load(family, name string) (*File, error) {
	return read(path.Join("testdata", family, name+".json"))
}

func read(name string) (*File, error) {
	b, err := files.ReadFile(name)
	if err != nil {
		return nil, fmt.Errorf("golden: %w", err)
	}
	var f File
	if err := decode(b, &f); err != nil {
		return nil, fmt.Errorf("golden: %s: %w", name, err)
	}
	return &f, nil
}

// decode parses JSON strictly: an unknown field is an error.
func decode(b []byte, into any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(into)
}

// Names returns the names of the goldens of family in ascending order.
func Names(family string) ([]string, error) {
	entries, err := fs.ReadDir(files, path.Join("testdata", family))
	if err != nil {
		return nil, fmt.Errorf("golden: family %s: %w", family, err)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, strings.TrimSuffix(e.Name(), ".json"))
	}
	return out, nil
}

// LoadFamily returns every golden of family in ascending order of name, failing
// t on an error or when there is none.
func LoadFamily(t testing.TB, family string) []*File {
	t.Helper()
	names, err := Names(family)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 {
		t.Fatalf("golden: family %s is empty", family)
	}
	out := make([]*File, 0, len(names))
	for _, n := range names {
		f, err := Load(family, n)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	return out
}

// ID returns "family/name", for subtest names and messages.
func (f *File) ID() string { return f.Family + "/" + f.Name }

// Graph returns the stored graph with weight type float64; every stored weight
// is a dyadic rational, so sums are exact. [oracle.Convert] gives other types.
func (f *File) Graph(t testing.TB) *oracle.Graph[float64] {
	t.Helper()
	in := &f.Input
	g := &oracle.Graph[float64]{
		N: in.N, Domain: oracle.Domain(in.Domain), NLeft: in.NLeft,
		Source: node(in.Source), Target: node(in.Target),
	}
	if len(in.Ghosts) > 0 {
		g.Ghost = make([]bool, in.N)
		for _, v := range in.Ghosts {
			g.Ghost[v] = true
		}
	}
	weights := floats(t, f.ID()+": weights", in.Weights)
	if len(weights) != len(in.Arcs) {
		t.Fatalf("golden %s: %d weights for %d arcs", f.ID(), len(weights), len(in.Arcs))
	}
	for i, a := range in.Arcs {
		g.Arcs = append(g.Arcs, oracle.Arc[float64]{From: node(a[0]), To: node(a[1]), W: weights[i]})
	}
	return g
}

// Network returns the stored flow network.
func (f *File) Network() *oracle.Network {
	in := &f.Input
	n := &oracle.Network{N: in.N, Src: in.Source, Sink: in.Target}
	for i, a := range in.Arcs {
		n.Edges = append(n.Edges, oracle.FlowEdge{From: a[0], To: a[1], Cap: in.Caps[i], Cost: in.Costs[i]})
	}
	return n
}

// CostMatrix returns the stored assignment problem.
func (f *File) CostMatrix(t testing.TB) *oracle.CostMatrix {
	t.Helper()
	return &oracle.CostMatrix{N: f.Input.Rows, M: f.Input.Cols, Cost: floats(t, f.ID()+": matrix", f.Input.Matrix)}
}

func node(i int) graph.NodeID {
	return graph.NodeID(i) //nolint:gosec // ids of a stored graph are never negative
}

func floats(t testing.TB, what string, in []string) []float64 {
	t.Helper()
	out := make([]float64, len(in))
	for i, s := range in {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			t.Fatalf("golden %s[%d]: %v", what, i, err)
		}
		out[i] = v
	}
	return out
}

// get decodes value key into dst.
func (v Values) get(t testing.TB, key string, dst any) {
	t.Helper()
	raw, ok := v[key]
	if !ok {
		t.Fatalf("golden: no value %q", key)
	}
	if err := decode(raw, dst); err != nil {
		t.Fatalf("golden: value %q: %v", key, err)
	}
}

// Float returns a floating-point value.
func (v Values) Float(t testing.TB, key string) float64 {
	t.Helper()
	var s string
	v.get(t, key, &s)
	return floats(t, key, []string{s})[0]
}

// Floats returns a vector of floating-point values.
func (v Values) Floats(t testing.TB, key string) []float64 {
	t.Helper()
	var s []string
	v.get(t, key, &s)
	return floats(t, key, s)
}

// Dists returns a distance vector: found[i] is false, and dist[i] 0, where the
// golden holds null.
func (v Values) Dists(t testing.TB, key string) (dist []float64, found []bool) {
	t.Helper()
	var s []*string
	v.get(t, key, &s)
	return dists(t, key, s)
}

func dists(t testing.TB, key string, s []*string) (dist []float64, found []bool) {
	t.Helper()
	dist, found = make([]float64, len(s)), make([]bool, len(s))
	for i, p := range s {
		if p != nil {
			dist[i], found[i] = floats(t, key, []string{*p})[0], true
		}
	}
	return dist, found
}

// DistMatrix returns a distance matrix, one [Values.Dists] row per source.
func (v Values) DistMatrix(t testing.TB, key string) (dist [][]float64, found [][]bool) {
	t.Helper()
	var rows [][]*string
	v.get(t, key, &rows)
	for _, r := range rows {
		d, f := dists(t, key, r)
		dist, found = append(dist, d), append(found, f)
	}
	return dist, found
}

// Hops returns a vector of hop distances, -1 where the golden holds null.
func (v Values) Hops(t testing.TB, key string) []int {
	t.Helper()
	var s []*int
	v.get(t, key, &s)
	out := make([]int, len(s))
	for i, p := range s {
		out[i] = -1
		if p != nil {
			out[i] = *p
		}
	}
	return out
}

// Int returns an integer value.
func (v Values) Int(t testing.TB, key string) int {
	t.Helper()
	var n int
	v.get(t, key, &n)
	return n
}

// Ints returns a vector of integers.
func (v Values) Ints(t testing.TB, key string) []int {
	t.Helper()
	var n []int
	v.get(t, key, &n)
	return n
}

// Bool returns a truth value.
func (v Values) Bool(t testing.TB, key string) bool {
	t.Helper()
	var b bool
	v.get(t, key, &b)
	return b
}

// String returns a text value.
func (v Values) String(t testing.TB, key string) string {
	t.Helper()
	var s string
	v.get(t, key, &s)
	return s
}

// Nodes returns a list of ids.
func (v Values) Nodes(t testing.TB, key string) []graph.NodeID {
	t.Helper()
	var n []graph.NodeID
	v.get(t, key, &n)
	return n
}

// Classes returns a list of id lists: components, blocks or per-id sets.
func (v Values) Classes(t testing.TB, key string) [][]graph.NodeID {
	t.Helper()
	var n [][]graph.NodeID
	v.get(t, key, &n)
	return n
}

// Pairs returns a list of undirected edges.
func (v Values) Pairs(t testing.TB, key string) [][2]graph.NodeID {
	t.Helper()
	var n [][2]graph.NodeID
	v.get(t, key, &n)
	return n
}
