package io_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/dot"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func pagedOf4000(t *testing.T, g *lpg.Graph[string, int64]) *paged.Graph[string, int64] {
	t.Helper()
	pg, ok := g.Backend().(*paged.Graph[string, int64])
	if !ok {
		t.Fatalf("backend %T", g.Backend())
	}
	return pg
}

// value4000 draws a property value of any kind that the property names below spell.
func value4000(r *rand.Rand) lpg.PropertyValue {
	scalar := func() lpg.PropertyValue {
		switch r.IntN(4) {
		case 0:
			return lpg.Int64Value(int64(r.Uint64()))
		case 1:
			return lpg.Float64Value(r.NormFloat64())
		case 2:
			return lpg.BoolValue(r.IntN(2) == 0)
		}
		return lpg.StringValue(testfw.Pick(r, []string{"", "a", `\ud800`, `\`, `"`, "\uFFFD", "\U0001F600"}))
	}
	if r.IntN(4) == 0 {
		return lpg.ListValue([]lpg.PropertyValue{scalar(), scalar()})
	}
	return scalar()
}

// TestPropertiesRoundTrip_4000: every node gets its own properties back, with names that
// spell the ids GraphML gives to other names. A property "a" of two kinds and a property
// "a_long" shared an id, and the import gave the values of one to the other.
func TestPropertiesRoundTrip_4000(t *testing.T) {
	r := testfw.Begin(t).Rand()
	names := []string{"a", "a_long", "a_string", "a_long_", "a_long_long", "a_boolean", "a_double", "a_list", "a_list_long", "p_a", ""}
	formats := map[string]struct {
		write func(io.Writer, *lpg.Graph[string, int64]) error
		read  func(io.Reader) (*lpg.Graph[string, int64], error)
	}{
		"graphml": {graphml.WriteWithProps, func(rd io.Reader) (*lpg.Graph[string, int64], error) {
			g, _, err := graphml.ReadWithProps(rd)
			return g, err
		}},
		"jsonl": {func(w io.Writer, g *lpg.Graph[string, int64]) error {
			_, err := jsonl.WriteWithProps(w, g)
			return err
		}, func(rd io.Reader) (*lpg.Graph[string, int64], error) {
			g, _, err := jsonl.ReadWithProps(rd, lpg.Config{})
			return g, err
		}},
	}
	for range testfw.AtLeast(r, 4) {
		g := lpgtest.StringInt64(t)
		for n := range 4 {
			for _, name := range names {
				if name == "" || r.IntN(3) == 0 {
					continue
				}
				if err := g.SetNodeProperty(fmt.Sprint("n", n), name, value4000(r)); err != nil {
					t.Fatal(err)
				}
			}
		}
		for format, f := range formats {
			var buf bytes.Buffer
			if err := f.write(&buf, g); err != nil {
				t.Fatalf("%s: write: %v", format, err)
			}
			back, err := f.read(&buf)
			if err != nil {
				t.Fatalf("%s: read: %v", format, err)
			}
			for n := range 4 {
				key := fmt.Sprint("n", n)
				if want, got := g.NodeProperties(key), back.NodeProperties(key); !reflect.DeepEqual(want, got) {
					t.Fatalf("%s: node %s has %v after the import, want %v", format, key, got, want)
				}
			}
			if err := back.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// TestLoneSurrogateRefused_4000: the escape of half a character is an error in keys,
// values, labels and lists; it was read as U+FFFD, one name for different keys. A pair
// is one character, and an escaped backslash starts no escape.
func TestLoneSurrogateRefused_4000(t *testing.T) {
	testfw.Begin(t)
	node := `{"type":"node","id":"%s"}`
	list := `{"type":"property","id":"n","key":"k","kind":"list","value":"[[\"string\",\"%s\"]]"}`
	label := `<graphml><graph><node id="n"><data key="labels">["%s"]</data></node></graph></graphml>`
	for _, c := range []struct {
		text string
		ok   bool
	}{
		{`\ud800`, false}, {`\uDFFF`, false}, {`x\ud800\n`, false}, {`\ud800\u0041`, false}, {`\udc00\ud800`, false},
		{`\\\ud801`, false}, {`\ud83d\ude00`, true}, {`\ud83d\ude00\ude00`, false}, {`\\ud800`, true}, {`\ufffd`, true},
	} {
		inList := strings.ReplaceAll(c.text, `\`, `\\`)
		for _, line := range []string{fmt.Sprintf(node, c.text), fmt.Sprintf(list, inList)} {
			g, _, err := jsonl.ReadWithProps(strings.NewReader(line), lpg.Config{})
			if (err == nil) != c.ok || (!c.ok && !errors.Is(err, jsonl.ErrInvalidUTF8)) {
				t.Errorf("%s: error %v, want one: %v", line, err, !c.ok)
			}
			if g != nil {
				_ = g.Close()
			}
		}
		g, _, err := graphml.ReadWithProps(strings.NewReader(fmt.Sprintf(label, c.text)))
		if (err == nil) != c.ok || (!c.ok && !errors.Is(err, graphml.ErrInvalidXMLChar)) {
			t.Errorf("GraphML label %s: error %v, want one: %v", c.text, err, !c.ok)
		}
		if g != nil {
			_ = g.Close()
		}
		target := lpgtest.StringInt64(t)
		if _, err := jsonl.ImportStore(t.Context(), strings.NewReader(fmt.Sprintf(node, c.text)), pagedOf4000(t, target), 0); (err == nil) != c.ok {
			t.Errorf("ImportStore of %s: %v", c.text, err)
		}
		if _, err := graphml.ImportStore(t.Context(), strings.NewReader(fmt.Sprintf(label, c.text)), pagedOf4000(t, target), 0); (err == nil) != c.ok {
			t.Errorf("GraphML ImportStore of %s: %v", c.text, err)
		}
	}
}

// TestListPairOfTwo_4000: a list element with one or three strings is an error. The
// third was dropped, and a missing value read as the empty string.
func TestListPairOfTwo_4000(t *testing.T) {
	testfw.Begin(t)
	for _, list := range []string{`[["string","a","b"]]`, `[["string"]]`, `[null]`} {
		line := fmt.Sprintf(`{"type":"property","id":"n","key":"k","kind":"list","value":%q}`, list)
		if g, _, err := jsonl.ReadWithProps(strings.NewReader(line), lpg.Config{}); err == nil {
			t.Errorf("JSON Lines read %s as %v", list, g.NodeProperties("n"))
			_ = g.Close()
		}
		doc := `<graphml><key id="k" for="node" attr.name="k" attr.type="list"/><graph><node id="n"><data key="k">` + list + `</data></node></graph></graphml>`
		if g, _, err := graphml.ReadWithProps(strings.NewReader(doc)); err == nil {
			t.Errorf("GraphML read %s as %v", list, g.NodeProperties("n"))
			_ = g.Close()
		}
	}
}

// TestGraphMLWeightForAll_4000: a "weight" key declared for every element weighs the
// edges and is a property of the nodes. The weights were read as 0, and with no "for",
// which means the same, the property of the nodes was dropped.
func TestGraphMLWeightForAll_4000(t *testing.T) {
	testfw.Begin(t)
	for _, decl := range []string{`for="all"`, ``} {
		doc := `<graphml><key id="d0" ` + decl + ` attr.name="weight" attr.type="long"/><graph>` +
			`<node id="a"><data key="d0">3</data></node><node id="b"/>` +
			`<edge source="a" target="b"><data key="d0">7</data></edge></graph></graphml>`
		a, _, err := graphml.ReadInto(strings.NewReader(doc))
		if err != nil {
			t.Fatal(err)
		}
		if w := weightOf4000(t, a); w != 7 {
			t.Errorf("%q: ReadInto gives the edge weight %d, want 7", decl, w)
		}
		read, _, err := graphml.ReadWithProps(strings.NewReader(doc))
		if err != nil {
			t.Fatal(err)
		}
		imported := lpgtest.StringInt64(t)
		if _, err := graphml.ImportStore(t.Context(), strings.NewReader(doc), pagedOf4000(t, imported), 0); err != nil {
			t.Fatal(err)
		}
		for name, g := range map[string]*lpg.Graph[string, int64]{"ReadWithProps": read, "ImportStore": imported} {
			if w, ok := g.NodeProperties("a")["weight"].Int64(); !ok || w != 3 {
				t.Errorf("%q: %s gives node a the properties %v", decl, name, g.NodeProperties("a"))
			}
			var out bytes.Buffer
			if _, err := csv.WriteStore(&out, pagedOf4000(t, g), csv.Options{AllowLoss: true}); err != nil || out.String() != "a,b,7\n" {
				t.Errorf("%q: %s gives the edges %q, %v", decl, name, out.String(), err)
			}
		}
		if err := read.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func weightOf4000(t *testing.T, a *adjlist.AdjList[string, int64]) int64 {
	t.Helper()
	var out bytes.Buffer
	if _, err := csv.Write(&out, a, csv.DefaultOptions()); err != nil {
		t.Fatal(err)
	}
	var w int64
	if _, err := fmt.Sscanf(out.String(), "a,b,%d\n", &w); err != nil {
		t.Fatalf("%q: %v", out.String(), err)
	}
	return w
}

// TestCSVFirstKeyWithByteOrderMark_4000: a first key that starts with a byte order mark
// is read back whole; the reader took the mark for the one of the file.
func TestCSVFirstKeyWithByteOrderMark_4000(t *testing.T) {
	testfw.Begin(t)
	const key = "\uFEFFa"
	opts := csv.DefaultOptions()
	mem := adjlist.New[string, int64](adjlist.Config{})
	g := lpgtest.StringInt64(t)
	if err := errors.Join(mem.AddEdge(key, key, 1), g.AddEdge(key, key, 1)); err != nil {
		t.Fatal(err)
	}
	var fromMem, fromStore bytes.Buffer
	if _, err := csv.Write(&fromMem, mem, opts); err != nil {
		t.Fatal(err)
	}
	if _, err := csv.WriteStore(&fromStore, pagedOf4000(t, g), opts); err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]*bytes.Buffer{"Write": &fromMem, "WriteStore": &fromStore} {
		back, _, err := csv.ReadInto(out, opts)
		if err != nil {
			t.Fatal(err)
		}
		if !back.HasEdge(key, key) {
			t.Errorf("%s: the edge from %q is lost", name, key)
		}
	}
}

// TestDOTRefusesInvalidUTF8_4000: a key that is not UTF-8 is an error; its bytes were
// written as U+FFFD, and two such keys became one node.
func TestDOTRefusesInvalidUTF8_4000(t *testing.T) {
	testfw.Begin(t)
	for _, edge := range [][2]string{{"a\xff", "b"}, {"b", "a\xfe"}, {"\xff", ""}} {
		mem := adjlist.New[string, int64](adjlist.Config{})
		g := lpgtest.StringInt64(t)
		add := func(n string) error { return errors.Join(mem.AddNode(n), g.AddNode(n)) }
		err := add(edge[0])
		if edge[1] != "" {
			err = errors.Join(err, mem.AddEdge(edge[0], edge[1], 1), g.AddEdge(edge[0], edge[1], 1))
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := dot.Write(io.Discard, mem); !errors.Is(err, dot.ErrInvalidUTF8) {
			t.Errorf("Write of %q: %v", edge, err)
		}
		if err := dot.WriteStoreCtx(context.Background(), io.Discard, pagedOf4000(t, g), dot.Options{}); !errors.Is(err, dot.ErrInvalidUTF8) {
			t.Errorf("WriteStoreCtx of %q: %v", edge, err)
		}
	}
}
