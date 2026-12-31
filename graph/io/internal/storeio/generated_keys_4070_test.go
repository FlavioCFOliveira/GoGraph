package storeio_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// The tests of rmp #4070: a node of a file is never merged with an unrelated one.

// TestIsGeneratedKey_4070 compares the form with the keys that Cypher really gives.
func TestIsGeneratedKey_4070(t *testing.T) {
	testfw.Begin(t)
	g, err := lpg.New[string, float64](lpg.Config{PageCacheBytes: 4 << 20}, codec.String(), codec.Float64Weight())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Close(); err != nil {
			t.Error(err)
		}
	}()
	eng := cypher.NewEngine(g)
	for _, q := range []string{
		"UNWIND range(1, 20) AS i CREATE (:A {i: i})",
		"UNWIND range(1, 20) AS i MERGE (:B {i: i})",
		"MERGE (:C {i: 1})-[:R]->(:D {i: 1})",
	} {
		r, err := eng.RunInTx(t.Context(), q, nil)
		if err != nil {
			t.Fatal(err)
		}
		for r.Next() {
		}
		if err := errors.Join(r.Err(), r.Close()); err != nil {
			t.Fatal(err)
		}
	}
	v, err := g.View(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	n := 0
	for _, key := range v.Nodes(t.Context()) {
		n++
		if !storeio.IsGeneratedKey(key) {
			t.Errorf("Cypher gave a node the key %q, which is not taken for a generated one", key)
		}
	}
	if err := v.Err(); err != nil || n != 42 {
		t.Errorf("%d nodes, %v; want 42", n, err)
	}
	for _, key := range []string{"", "a", "__cx_", "__cx_merge_", "__cx_g", "__cx_1 ", "x__cx_1", "__cx_merge_1x", "__cx_10000000000000000"} {
		if storeio.IsGeneratedKey(key) {
			t.Errorf("%q is taken for a generated key", key)
		}
	}
}

// graph4070 is the model of a graph: nodes by key, and relationships.
type graph4070 struct {
	labels map[string]map[string]bool
	props  map[string]map[string]int64
	edges  []edge
}

func newGraph4070() *graph4070 {
	return &graph4070{labels: map[string]map[string]bool{}, props: map[string]map[string]int64{}}
}

func (m *graph4070) node(key string) {
	if m.labels[key] == nil {
		m.labels[key], m.props[key] = map[string]bool{}, map[string]int64{}
	}
}

// random fills m with nodes of the given keys and relationships between them.
func (m *graph4070) random(r *rand.Rand, keys []string, tag string) {
	for _, k := range keys {
		m.node(k)
		m.labels[k][fmt.Sprintf("%s%d", tag, r.IntN(3))] = true
		m.props[k][fmt.Sprintf("p%d", r.IntN(3))] = r.Int64N(1000)
	}
	for range r.IntN(5) {
		m.edges = append(m.edges, edge{src: testfw.Pick(r, keys), dst: testfw.Pick(r, keys), w: r.Int64N(100)})
	}
}

// merge adds what an import of o adds. A CSV file has the ends and weights of
// relationships only.
func (m *graph4070) merge(o *graph4070, onlyEdges bool) {
	if !onlyEdges {
		for k := range o.labels {
			m.node(k)
			for l := range o.labels[k] {
				m.labels[k][l] = true
			}
			for p, v := range o.props[k] {
				m.props[k][p] = v
			}
		}
	}
	for _, e := range o.edges {
		m.node(e.src)
		m.node(e.dst)
	}
	m.edges = append(m.edges, o.edges...)
}

func (m *graph4070) clone() *graph4070 {
	c := newGraph4070()
	c.merge(m, false)
	return c
}

// keys returns the keys of the nodes that a file of m names.
func (m *graph4070) keys(onlyEdges bool) []string {
	c := newGraph4070()
	c.merge(m, onlyEdges)
	out := make([]string, 0, len(c.labels))
	for k := range c.labels {
		out = append(out, k)
	}
	return out
}

func (m *graph4070) fixture() fixture {
	f := fixture{edges: m.edges}
	for k := range m.labels {
		n := node{key: k}
		for l := range m.labels[k] {
			n.labels = append(n.labels, l)
		}
		for p, v := range m.props[k] {
			n.props = append(n.props, storeio.Prop{Key: p, Value: lpg.Int64Value(v)})
		}
		f.nodes = append(f.nodes, n)
	}
	return f
}

// store returns a store that holds m.
func (m *graph4070) store(t *testing.T) *storeio.Graph {
	t.Helper()
	g := openMem(t, varintMode, nil)
	load(t, g, varintMode, m.fixture())
	return g
}

// generatedKey4070 draws a key of the form that Cypher gives, out of a small number.
func generatedKey4070(r *rand.Rand) string {
	return fmt.Sprintf(testfw.Pick(r, []string{"__cx_%x", "__cx_merge_%x"}), 1+r.IntN(12))
}

// pick4070 draws n distinct keys of either kind out of a small number, so that two draws
// often share some.
func pick4070(r *rand.Rand, n int, generated bool) []string {
	var out []string
	for len(out) < n {
		k := fmt.Sprintf("user%d", r.IntN(12))
		if generated && r.IntN(2) == 0 {
			k = generatedKey4070(r)
		}
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out
}

// TestImportNeverMixesNodes_4070 imports random files into random stores, both with nodes
// of a program and of Cypher: the result is the documented merge, or a refusal that leaves
// the store as it was when both have the same generated key. For each format, a quarter of
// the pairs is made to have such a key in common and another quarter is made to have none.
func TestImportNeverMixesNodes_4070(t *testing.T) {
	r := testfw.Begin(t).Rand()
	refused, merged := map[string]int{}, map[string]int{}
	for i := range 36 {
		f := formats[i%3]
		onlyEdges := f.name == "csv"
		have, file := newGraph4070(), newGraph4070()
		haveKeys := pick4070(r, 1+r.IntN(5), true)
		fileKeys := pick4070(r, 1+r.IntN(5), i%4 != 0)
		shared := "" // the generated key that both must have
		switch i / 3 % 4 {
		case 0:
			shared = generatedKey4070(r)
			if j := slices.IndexFunc(haveKeys, storeio.IsGeneratedKey); j >= 0 {
				shared = haveKeys[j]
			} else {
				haveKeys = append(haveKeys, shared)
			}
			if !slices.Contains(fileKeys, shared) {
				fileKeys = append(fileKeys, shared)
			}
		case 1:
			for slices.ContainsFunc(fileKeys, func(k string) bool {
				return storeio.IsGeneratedKey(k) && slices.Contains(haveKeys, k)
			}) {
				fileKeys = pick4070(r, len(fileKeys), true)
			}
		}
		have.random(r, haveKeys, "Have")
		file.random(r, fileKeys, "File")
		if shared != "" { // a CSV file names the ends of relationships only
			file.edges = append(file.edges, edge{src: shared, dst: testfw.Pick(r, fileKeys), w: r.Int64N(100)})
		}
		in := exportBytes(t, f, file.store(t))
		g := have.store(t)
		before := canonical(t, g)

		clash := false
		for _, k := range file.keys(onlyEdges) {
			clash = clash || strings.HasPrefix(k, "__cx_") && have.labels[k] != nil
		}
		_, err := f.imp(t.Context(), bytes.NewReader(in), g)
		got := canonical(t, g)
		if clash {
			refused[f.name]++
			if !errors.Is(err, storeio.ErrGeneratedKey) || !slices.Equal(got, before) {
				t.Errorf("%s: %v, the store changed: %t; want a refusal\nstore %q\nfile\n%s", f.name, err, !slices.Equal(got, before), before, in)
			}
			continue
		}
		merged[f.name]++
		want := have.clone()
		want.merge(file, onlyEdges)
		if w := canonical(t, want.store(t)); err != nil || !slices.Equal(got, w) {
			t.Errorf("%s: %v\ngot  %q\nwant %q", f.name, err, got, w)
		}
	}
	for _, f := range formats {
		if refused[f.name] == 0 || merged[f.name] == 0 {
			t.Errorf("%s: %d refused, %d merged: one of the two was not tested", f.name, refused[f.name], merged[f.name])
		}
	}
}

// TestRefusalComesLate_4070: the clash is the last record of a file that has changed much
// before it, more than the importer holds in memory. Nothing of it stays, and the file
// goes whole into an empty store.
func TestRefusalComesLate_4070(t *testing.T) {
	testfw.Begin(t)
	g := openMem(t, varintMode, nil)
	load(t, g, varintMode, fixture{nodes: []node{
		{key: "a", labels: []string{"Own"}, props: []storeio.Prop{{Key: "i", Value: lpg.Int64Value(-1)}}},
		{key: "__cx_7", labels: []string{"Own"}, props: []storeio.Prop{{Key: "i", Value: lpg.Int64Value(-7)}}},
	}})
	before := canonical(t, g)
	var in strings.Builder
	in.WriteString(`{"type":"node","id":"a","labels":["File"]}` + "\n")
	for i := range 3 {
		fmt.Fprintf(&in, `{"type":"property","id":"a","key":"big%d","value":"%s","kind":"string"}`+"\n", i, strings.Repeat("x", 6<<20))
	}
	for i := range 4200 { // more keys than the importer's cache holds
		fmt.Fprintf(&in, `{"type":"node","id":"__cx_%x"}`+"\n", 100+i)
	}
	for i := range 4200 {
		fmt.Fprintf(&in, `{"type":"edge","src":"__cx_%x","dst":"a"}`+"\n", 100+i)
	}
	whole := in.String()
	in.WriteString(`{"type":"edge","src":"a","dst":"__cx_7"}` + "\n")
	if _, err := jsonl.ImportStore(t.Context(), strings.NewReader(in.String()), g, 0); !errors.Is(err, jsonl.ErrGeneratedKey) || !strings.Contains(err.Error(), `"__cx_7"`) {
		t.Errorf("err = %v, want ErrGeneratedKey with the key", err)
	}
	if got := canonical(t, g); !slices.Equal(got, before) {
		t.Errorf("the refused import changed the store: %d records, %d before", len(got), len(before))
	}

	// An import that is cut leaves nothing, so the same file goes in afterwards.
	empty := openMem(t, varintMode, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cut := &cancelReader{r: strings.NewReader(whole), after: len(whole) / 2, cancel: cancel}
	if _, err := jsonl.ImportStore(ctx, cut, empty, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("the cut import: %v", err)
	}
	if n := order(t, empty); n != 0 {
		t.Errorf("the cut import left %d nodes", n)
	}
	if _, err := jsonl.ImportStore(t.Context(), strings.NewReader(whole), empty, 0); err != nil || order(t, empty) != 4201 {
		t.Errorf("begun again: %d nodes, %v; want 4201", order(t, empty), err)
	}
}

// TestJoinedExports_4070: a file made of two exports has the generated keys twice, and
// every reader refuses it. Keys of a program are merged.
func TestJoinedExports_4070(t *testing.T) {
	testfw.Begin(t)
	lines := func(key string) string {
		return `{"type":"node","id":"` + key + `","labels":["A"]}` + "\n" +
			`{"type":"node","id":"` + key + `","labels":["B"]}` + "\n"
	}
	doc := func(key string) string {
		return `<graphml><graph><node id="` + key + `"/><node id="` + key + `"/></graph></graphml>`
	}
	for _, key := range []string{"__cx_1", "__cx_merge_1f", synthkey.Derived{Store: 1, ID: 2, Epoch: 3}.String(), "user"} {
		var want error
		if key != "user" {
			want = storeio.ErrGeneratedKey
		}
		check := func(what string, err error) {
			t.Helper()
			if !errors.Is(err, want) {
				t.Errorf("%s of %q twice: %v, want %v", what, key, err, want)
			}
		}
		for f, in := range map[*format]string{&formats[1]: doc(key), &formats[2]: lines(key)} {
			_, err := f.imp(t.Context(), strings.NewReader(in), openMem(t, varintMode, nil))
			check(f.name+" ImportStore", err)
			_, err = f.build(t.Context(), strings.NewReader(in), filepath.Join(t.TempDir(), "s"))
			check(f.name+" BuildStore", err)
		}
		_, _, err := jsonl.ReadInto(strings.NewReader(lines(key)), adjlist.Config{})
		check("jsonl ReadInto", err)
		_, _, err = graphml.ReadInto(strings.NewReader(doc(key)))
		check("graphml ReadInto", err)
		g, _, err := jsonl.ReadWithProps(strings.NewReader(lines(key)), lpg.Config{})
		check("jsonl ReadWithProps", err)
		h, _, err := graphml.ReadWithProps(strings.NewReader(doc(key)))
		check("graphml ReadWithProps", err)
		for _, g := range []*lpg.Graph[string, int64]{g, h} {
			if g != nil {
				if err := g.Close(); err != nil {
					t.Error(err)
				}
			}
		}
	}
}

// TestTwoImportsAtOnce_4070: of imports that run at the same time and share a generated
// key, one at most is taken, and the store holds that file alone.
func TestTwoImportsAtOnce_4070(t *testing.T) {
	testfw.Begin(t)
	for round := range 8 {
		g := openMem(t, varintMode, nil)
		files := make([]string, 3)
		errs := make([]error, len(files))
		for i := range files {
			for k := 1; k <= 20; k++ {
				files[i] += fmt.Sprintf("__cx_%x,__cx_%x,%d\n", k, k+1, 100*i+k)
			}
		}
		var wg sync.WaitGroup
		for i := range files {
			wg.Go(func() {
				_, errs[i] = csv.ImportStore(context.Background(), strings.NewReader(files[i]), g, csv.DefaultOptions())
			})
		}
		wg.Wait()
		rows, taken := csvRows(t, g), 0
		for i, err := range errs {
			if err != nil {
				continue
			}
			taken++
			want := strings.Split(strings.TrimSuffix(files[i], "\n"), "\n")
			slices.Sort(want)
			if !slices.Equal(rows, want) {
				t.Errorf("round %d: import %d was taken, and the store holds %q", round, i, rows)
			}
		}
		if taken > 1 || taken == 0 && len(rows) != 1 { // an empty export is one empty row
			t.Errorf("round %d: %d imports taken, %d rows: %v", round, taken, len(rows), errs)
		}
	}
}
