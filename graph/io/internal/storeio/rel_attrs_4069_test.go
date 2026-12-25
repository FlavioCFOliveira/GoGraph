package storeio_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/dot"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/ioconf"
)

// The tests of rmp #4069: relationship types and properties. The random round trips are in
// the conformance suite (internal/testfw/conform/ioconf).

// build4069 returns a store that fn filled.
func build4069(t *testing.T, fn func(ctx context.Context, tx *paged.Tx[string, int64], node func(string) uint64) error) *storeio.Graph {
	t.Helper()
	g := openMem(t, varintMode, nil)
	err := g.Update(t.Context(), func(tx *paged.Tx[string, int64]) error {
		return fn(t.Context(), tx, func(key string) uint64 {
			id, _, err := tx.MergeNode(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			return id
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// TestExportRefusesLoss_4069: an export into a form that cannot carry a part of the graph
// writes nothing and names every such part, unless its caller allows the loss.
func TestExportRefusesLoss_4069(t *testing.T) {
	testfw.Begin(t)
	type tx = *paged.Tx[string, int64]
	one := []paged.Property{{Key: "p", Value: lpg.Int64Value(1)}}
	for _, c := range []struct {
		name  string
		fill  func(ctx context.Context, tx tx, node func(string) uint64) error
		lost  []string // by every one of the four
		alone bool     // lost by CSV too: a node without a relationship
	}{
		{name: "nothing", fill: func(ctx context.Context, tx tx, node func(string) uint64) error {
			_, err := tx.CreateRel(ctx, node("a"), node("b"), "", 7, nil)
			return err
		}},
		{name: "type", lost: []string{"relationship types"}, fill: func(ctx context.Context, tx tx, node func(string) uint64) error {
			_, err := tx.CreateRel(ctx, node("a"), node("b"), "KNOWS", 7, nil)
			return err
		}},
		{name: "relationship property", lost: []string{"relationship properties"}, fill: func(ctx context.Context, tx tx, node func(string) uint64) error {
			_, err := tx.CreateRel(ctx, node("a"), node("b"), "", 7, one)
			return err
		}},
		{name: "isolated node", alone: true, fill: func(ctx context.Context, tx tx, node func(string) uint64) error {
			node("c")
			_, err := tx.CreateRel(ctx, node("a"), node("b"), "", 7, nil)
			return err
		}},
		{name: "all", alone: true, lost: []string{"relationship types", "relationship properties", "node labels", "node properties"},
			fill: func(ctx context.Context, tx tx, node func(string) uint64) error {
				// Each kind on another element, the last ones at the end.
				a, b, c := node("a"), node("b"), node("c")
				_, err := tx.CreateRel(ctx, a, b, "", 7, one)
				_, err2 := tx.CreateRel(ctx, b, a, "KNOWS", 7, nil)
				_, err3 := tx.AddLabel(ctx, c, "L")
				return errors.Join(err, err2, err3, tx.SetNodeProperty(ctx, node("d"), "p", lpg.Int64Value(1)))
			}},
	} {
		g := build4069(t, c.fill)
		for _, w := range []struct {
			name  string
			want  error
			alone bool // it leaves nodes without a relationship out
			write func(io.Writer) error
			allow func(io.Writer) error // nil: another function carries all
		}{
			{"csv", csv.ErrLossy, true,
				func(w io.Writer) error { _, err := csv.WriteStore(w, g, csv.DefaultOptions()); return err },
				func(w io.Writer) error { _, err := csv.WriteStore(w, g, lossyCSV()); return err }},
			{"dot", dot.ErrLossy, false,
				func(w io.Writer) error { return dot.WriteStore(w, g, dot.Options{}) },
				func(w io.Writer) error { return dot.WriteStore(w, g, dot.Options{AllowLoss: true}) }},
			{"jsonl", jsonl.ErrLossy, false,
				func(w io.Writer) error { _, err := jsonl.WriteStore(w, g); return err }, nil},
			{"graphml", graphml.ErrLossy, false,
				func(w io.Writer) error { return graphml.WriteStore(w, g) }, nil},
		} {
			lost := slices.Clone(c.lost)
			if c.alone && w.alone {
				lost = append(lost, "nodes without a relationship")
			}
			var out bytes.Buffer
			err := w.write(&out)
			if len(lost) == 0 {
				if err != nil || out.Len() == 0 {
					t.Errorf("%s, %s: %d bytes, %v; nothing is lost", w.name, c.name, out.Len(), err)
				}
				continue
			}
			if !errors.Is(err, w.want) || !strings.Contains(err.Error(), ": "+strings.Join(lost, ", ")+" (") || out.Len() != 0 {
				t.Errorf("%s, %s: %d bytes written, %v; want none and an error that names %q", w.name, c.name, out.Len(), err, lost)
			}
			if w.allow == nil {
				continue
			}
			if err := w.allow(&out); err != nil || !strings.Contains(out.String(), "7") {
				t.Errorf("%s, %s, with AllowLoss: %q, %v", w.name, c.name, out.String(), err)
			}
		}
	}
}

// TestFormOfRelationships_4069 pins the bytes of both formats: parallel relationships, a
// loop, one without a type, and names that need an id of their own.
func TestFormOfRelationships_4069(t *testing.T) {
	testfw.Begin(t)
	g := build4069(t, func(ctx context.Context, tx *paged.Tx[string, int64], node func(string) uint64) error {
		a, b := node("a"), node("b")
		prop := func(k string, v lpg.PropertyValue) paged.Property { return paged.Property{Key: k, Value: v} }
		_, err := tx.CreateRel(ctx, a, b, "", 7, nil)
		_, err2 := tx.CreateRel(ctx, a, b, "KNOWS", 1, []paged.Property{prop("since", lpg.Int64Value(2020)), prop("weight", lpg.Float64Value(0.5))})
		_, err3 := tx.CreateRel(ctx, a, b, "KNOWS", 2, []paged.Property{prop("since", lpg.StringValue("ever"))})
		_, err4 := tx.CreateRel(ctx, b, b, "SELF", 0, nil)
		return errors.Join(err, err2, err3, err4)
	})
	want := map[string]string{
		"jsonl": `{"type":"node","id":"a"}
{"type":"node","id":"b"}
{"type":"edge","src":"a","dst":"b","weight":7}
{"type":"edge","src":"a","dst":"b","weight":1,"reltype":"KNOWS"}
{"type":"edgeproperty","key":"since","value":"2020","kind":"int64"}
{"type":"edgeproperty","key":"weight","value":"0.5","kind":"float64"}
{"type":"edge","src":"a","dst":"b","weight":2,"reltype":"KNOWS"}
{"type":"edgeproperty","key":"since","value":"ever","kind":"string"}
{"type":"edge","src":"b","dst":"b","reltype":"SELF"}
`,
		"graphml": `<?xml version="1.0" encoding="UTF-8"?>
<graphml xmlns="http://graphml.graphdrawing.org/xmlns">
  <key id="w" for="edge" attr.name="weight" attr.type="long"></key>
  <key id="reltype" for="edge" attr.name="reltype" attr.type="string"></key>
  <key id="e_since_long" for="edge" attr.name="since" attr.type="long"></key>
  <key id="e_since_string" for="edge" attr.name="since" attr.type="string"></key>
  <key id="e_weight" for="edge" attr.name="weight" attr.type="double"></key>
  <graph id="G" edgedefault="directed">
    <node id="a"></node>
    <node id="b"></node>
    <edge source="a" target="b">
      <data key="w">7</data>
    </edge>
    <edge source="a" target="b">
      <data key="w">1</data>
      <data key="reltype">KNOWS</data>
      <data key="e_since_long">2020</data>
      <data key="e_weight">0.5</data>
    </edge>
    <edge source="a" target="b">
      <data key="w">2</data>
      <data key="reltype">KNOWS</data>
      <data key="e_since_string">ever</data>
    </edge>
    <edge source="b" target="b">
      <data key="w">0</data>
      <data key="reltype">SELF</data>
    </edge>
  </graph>
</graphml>`,
	}
	for _, f := range formats[1:] {
		if got := string(exportBytes(t, f, g)); got != want[f.name] {
			t.Errorf("%s:\n%s\nwant:\n%s", f.name, got, want[f.name])
		}
	}
}

// TestReadFilesOfV0190_4069 reads what v0.19.0 wrote for a graph with parallel edges, a
// loop, a label and a property: the bytes are its output.
func TestReadFilesOfV0190_4069(t *testing.T) {
	testfw.Begin(t)
	files := map[string]string{
		"jsonl": `{"type":"node","id":"a","labels":["Person"]}
{"type":"node","id":"b"}
{"type":"edge","src":"a","dst":"b","weight":7}
{"type":"edge","src":"a","dst":"b"}
{"type":"edge","src":"b","dst":"b","weight":-1}
{"type":"property","id":"a","key":"age","value":"30","kind":"int64"}
`,
		"graphml": `<?xml version="1.0" encoding="UTF-8"?>
<graphml xmlns="http://graphml.graphdrawing.org/xmlns">
  <key id="w" for="edge" attr.name="weight" attr.type="long"></key>
  <key id="labels" for="node" attr.name="labels" attr.type="string"></key>
  <key id="p_age" for="node" attr.name="age" attr.type="long"></key>
  <graph id="G" edgedefault="directed">
    <node id="a">
      <data key="p_age">30</data>
      <data key="labels">[&#34;Person&#34;]</data>
    </node>
    <node id="b"></node>
    <edge source="a" target="b">
      <data key="w">7</data>
    </edge>
    <edge source="a" target="b">
      <data key="w">0</data>
    </edge>
    <edge source="b" target="b">
      <data key="w">-1</data>
    </edge>
  </graph>
</graphml>`,
	}
	want := []string{
		`edge "a" -> "b" type="" w=0`, `edge "a" -> "b" type="" w=7`, `edge "b" -> "b" type="" w=-1`,
		`node "a" labels="Person" "age"=i:30`, `node "b"`,
	}
	for _, f := range formats[1:] {
		for name, read := range readers4062(f) {
			g := read(t, []byte(files[f.name]))
			if got := ioconf.CanonStore(t, g); !slices.Equal(got, want) {
				t.Errorf("%s %s: %q, want %q", f.name, name, got, want)
			}
			if f.name == "jsonl" || name != "BuildStore" {
				if again := string(exportBytes(t, f, g)); again != files[f.name] {
					t.Errorf("%s %s: exported again it is\n%s", f.name, name, again)
				}
			}
		}
	}
}

// TestLargeRelationship_4069: a relationship with more properties than the import holds is
// one relationship all the same, among others that are written around it.
func TestLargeRelationship_4069(t *testing.T) {
	testfw.Begin(t)
	big := func(c string) paged.Property {
		return paged.Property{Key: "big" + c, Value: lpg.StringValue(strings.Repeat(c, 6<<20))}
	}
	g := build4069(t, func(ctx context.Context, tx *paged.Tx[string, int64], node func(string) uint64) error {
		_, err := tx.CreateRel(ctx, node("a"), node("b"), "A", 1, []paged.Property{{Key: "p", Value: lpg.Int64Value(1)}})
		_, err2 := tx.CreateRel(ctx, node("a"), node("b"), "B", 2, []paged.Property{big("x"), big("y"), big("z"), {Key: "zz", Value: lpg.Int64Value(2)}})
		_, err3 := tx.CreateRel(ctx, node("b"), node("a"), "C", 3, []paged.Property{{Key: "p", Value: lpg.Int64Value(3)}})
		return errors.Join(err, err2, err3)
	})
	want := ioconf.CanonStore(t, g)
	for _, f := range formats[1:] {
		out := exportBytes(t, f, g)
		for name, read := range readers4062(f) {
			if name == "ReadWithProps" {
				continue // the importer of ImportStore
			}
			if got := ioconf.CanonStore(t, read(t, out)); !slices.Equal(got, want) {
				t.Errorf("%s %s: the graph differs: %d elements, want %d", f.name, name, len(got), len(want))
			}
		}
	}
}

// refused4069 reads in with every reader of f and requires an error that matches want, and
// that nothing of the input is left.
func refused4069(t *testing.T, f format, what, in string, want error) {
	t.Helper()
	g := openMem(t, varintMode, nil)
	if _, err := f.imp(t.Context(), strings.NewReader(in), g); err == nil || want != nil && !errors.Is(err, want) {
		t.Errorf("%s, %s: ImportStore: %v, want %v", f.name, what, err, want)
	}
	if left := ioconf.CanonStore(t, g); len(left) != 0 {
		t.Errorf("%s, %s: the refused import left %q", f.name, what, left)
	}
	if _, err := f.build(t.Context(), strings.NewReader(in), filepath.Join(t.TempDir(), "s")); err == nil || want != nil && !errors.Is(err, want) {
		t.Errorf("%s, %s: BuildStore: %v, want %v", f.name, what, err, want)
	}
}

// TestStrayEdgeProperty_4069: a property record of a relationship is never given to a
// relationship that it does not follow.
func TestStrayEdgeProperty_4069(t *testing.T) {
	testfw.Begin(t)
	const (
		node = `{"type":"node","id":"a"}` + "\n"
		edge = `{"type":"edge","src":"a","dst":"b","reltype":"R"}` + "\n"
		prop = `{"type":"edgeproperty","key":"k","value":"1","kind":"int64"}` + "\n"
	)
	for name, in := range map[string]string{
		"first":                        prop,
		"after a node":                 edge + node + prop,
		"after a property of a node":   edge + `{"type":"property","id":"a","key":"k","value":"1","kind":"int64"}` + "\n" + prop,
		"with the key of a node":       edge + `{"type":"edgeproperty","id":"a","key":"k","value":"1","kind":"int64"}` + "\n",
		"with the ends of another one": edge + `{"type":"edgeproperty","src":"b","dst":"a","key":"k","value":"1","kind":"int64"}` + "\n",
	} {
		refused4069(t, formats[2], name, in, jsonl.ErrStrayEdgeProperty)
	}
	refused4069(t, formats[2], "without a key", edge+`{"type":"edgeproperty","value":"1","kind":"int64"}`+"\n", nil)

	// In its place, also after an empty line, it belongs to the edge; the last value stays.
	g := openMem(t, varintMode, nil)
	if _, err := jsonl.ImportStore(t.Context(), strings.NewReader(edge+prop+"\n"+strings.Replace(prop, `"1"`, `"2"`, 1)+edge), g, 0); err != nil {
		t.Fatal(err)
	}
	want := []string{`edge "a" -> "b" type="R" w=0`, `edge "a" -> "b" type="R" w=0 "k"=i:2`, `node "a"`, `node "b"`}
	if got := ioconf.CanonStore(t, g); !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	// An adjacency list has no place for it.
	if _, _, err := jsonl.ReadInto(strings.NewReader(edge+prop), adjlist.Config{}); !errors.Is(err, jsonl.ErrUnknownType) {
		t.Errorf("ReadInto: %v, want ErrUnknownType", err)
	}
}

// TestForeignEdgeData_4069: the declared data of an edge in a document of another tool are
// its properties, wherever the weight and the type stand.
func TestForeignEdgeData_4069(t *testing.T) {
	testfw.Begin(t)
	doc := func(keys, edge string) string {
		return `<graphml>` + keys + `<graph><edge source="a" target="b">` + edge + `</edge></graph></graphml>`
	}
	const weight = `<key id="d0" for="edge" attr.name="weight" attr.type="int"/>`
	for _, c := range []struct{ name, keys, edge, want string }{
		{"data before weight and type", weight + `<key id="d1" for="edge" attr.name="color" attr.type="string"/>`,
			`<data key="d1">red</data><data key="d9">?</data><data key="reltype">R</data><data key="d0">4</data>`,
			`edge "a" -> "b" type="R" w=4 "color"=s:"red"`},
		{"a reltype of its own", weight + `<key id="reltype" for="edge" attr.name="kind" attr.type="string"/>`,
			`<data key="reltype">x</data>`, `edge "a" -> "b" type="" w=0 "kind"=s:"x"`},
	} {
		for name, read := range readers4062(formats[1]) {
			if got := ioconf.CanonStore(t, read(t, []byte(doc(c.keys, c.edge)))); got[0] != c.want {
				t.Errorf("%s, %s: %q, want %q", c.name, name, got[0], c.want)
			}
		}
	}
	key := `<key id="d1" for="edge" attr.name="color" attr.type="string"/>`
	refused4069(t, formats[1], "a weight after 17 MiB", doc(weight+key, `<data key="d1">`+strings.Repeat("r", 17<<20)+`</data><data key="d0">4</data>`), graphml.ErrLateEdgeData)
}

// TestWeightIsNeverCut_4069: a weight that is no int64 stops every import.
func TestWeightIsNeverCut_4069(t *testing.T) {
	testfw.Begin(t)
	for _, w := range []string{"1.5", "1e3", "9223372036854775808"} {
		refused4069(t, formats[0], w, "a,b,"+w+"\n", nil)
		refused4069(t, formats[1], w, `<graphml><key id="w" for="edge" attr.name="weight" attr.type="double"/><graph><edge source="a" target="b"><data key="w">`+w+`</data></edge></graph></graphml>`, nil)
		refused4069(t, formats[2], w, `{"type":"edge","src":"a","dst":"b","weight":`+w+"}\n", nil)
	}
}
