package storeio_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// The tests of rmp #4062: an import reads what the export of the same store wrote.

// readers4062 are the ways to read a format that carries properties, each returning the
// store it filled.
func readers4062(f format) map[string]func(t *testing.T, in []byte) *storeio.Graph {
	return map[string]func(t *testing.T, in []byte) *storeio.Graph{
		"ImportStore": func(t *testing.T, in []byte) *storeio.Graph {
			g := openMem(t, varintMode, nil)
			if _, err := f.imp(context.Background(), bytes.NewReader(in), g); err != nil {
				t.Fatalf("ImportStore: %v", err)
			}
			return g
		},
		"BuildStore": func(t *testing.T, in []byte) *storeio.Graph {
			dir := filepath.Join(t.TempDir(), "built")
			if _, err := f.build(context.Background(), bytes.NewReader(in), dir); err != nil {
				t.Fatalf("BuildStore: %v", err)
			}
			return openBuilt(t, dir)
		},
		"ReadWithProps": func(t *testing.T, in []byte) *storeio.Graph {
			var (
				g   *lpg.Graph[string, int64]
				err error
			)
			if f.name == "jsonl" {
				g, _, err = jsonl.ReadWithProps(bytes.NewReader(in), lpg.Config{PageCacheBytes: 4 << 20})
			} else {
				g, _, err = graphml.ReadWithProps(bytes.NewReader(in))
			}
			if err != nil {
				t.Fatalf("ReadWithProps: %v", err)
			}
			t.Cleanup(func() {
				if err := g.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			})
			return g.Backend().(*storeio.Graph)
		},
	}
}

// loadProps creates the nodes of f, each with one write of its properties.
func loadProps(t *testing.T, g *storeio.Graph, f fixture) {
	t.Helper()
	ctx := context.Background()
	err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		for _, n := range f.nodes {
			id, _, err := tx.MergeNode(ctx, n.key)
			if err != nil {
				return err
			}
			if _, err := tx.AddLabels(ctx, id, n.labels); err != nil {
				return err
			}
			props := make([]paged.Property, len(n.props))
			for i, p := range n.props {
				props[i] = paged.Property{Key: p.Key, Value: p.Value}
			}
			if err := tx.SetNodeProperties(ctx, id, props); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
}

func prop4062(key string, v lpg.PropertyValue) storeio.Prop {
	return storeio.Prop{Key: key, Value: v}
}

// manyProps returns n small integer properties.
func manyProps(n int) []storeio.Prop {
	ps := make([]storeio.Prop, n)
	for i := range ps {
		ps[i] = prop4062(fmt.Sprintf("k%d", i), lpg.Int64Value(int64(i)))
	}
	return ps
}

// TestImportReadsExport_4062 exports stores with what the readers refused and stores at
// the edge of what a name or a value may be, and requires every reader to give the same
// store. The strings hold characters that both formats escape.
func TestImportReadsExport_4062(t *testing.T) {
	testfw.Begin(t)
	words := make([]lpg.PropertyValue, 130)
	for i := range words {
		words[i] = lpg.StringValue(strings.Repeat("0123456<", 16<<10))
	}
	long := strings.Repeat("n", lpg.MaxTokenLen)
	at := time.Date(2020, 2, 29, 1, 2, 3, 4, time.UTC)
	cases := []struct {
		name  string
		short string // the combinations of the short layer: the others take minutes with -race
		f     fixture
	}{
		{"string above 16 MiB", "graphml/ImportStore jsonl/ImportStore", fixture{nodes: []node{{key: "a", props: []storeio.Prop{prop4062("v", lpg.StringValue(strings.Repeat("0123456<", 17<<17)))}}}}},
		{"bytes of 13 MiB", "", fixture{nodes: []node{{key: "a", props: []storeio.Prop{prop4062("v", lpg.BytesValue(bytes.Repeat([]byte{0, 255, 7}, 13<<20/3)))}}}}},
		{"list above 16 MiB", "", fixture{nodes: []node{{key: "a", props: []storeio.Prop{prop4062("v", lpg.ListValue(words))}}}}},
		{"key above 16 MiB", "", fixture{nodes: []node{{key: strings.Repeat("k", 17<<20), labels: []string{"L"}, props: manyProps(1)}}}},
		{"65,537 properties and a label", "graphml/ImportStore", fixture{nodes: []node{{key: "a", labels: []string{"L"}, props: manyProps(1<<16 + 1)}}}},
		{"names of 65,535 bytes", "all", fixture{nodes: []node{{key: "a", labels: []string{long, "M"}, props: []storeio.Prop{prop4062(long, lpg.Int64Value(1))}}}}},
		{"every kind, and empty values", "all", fixture{nodes: []node{{key: "", props: []storeio.Prop{
			prop4062("bool", lpg.BoolValue(false)),
			prop4062("bytes", lpg.BytesValue([]byte{0, 1})),
			prop4062("float", lpg.Float64Value(math.Inf(-1))),
			prop4062("int", lpg.Int64Value(math.MinInt64)),
			prop4062("list", lpg.ListValue([]lpg.PropertyValue{lpg.StringValue(""), lpg.BytesValue(nil), lpg.Float64Value(0.1)})),
			prop4062("no bytes", lpg.BytesValue(nil)),
			prop4062("no elements", lpg.ListValue(nil)),
			prop4062("no text", lpg.StringValue("")),
			prop4062("point", lpg.PointValue(lpg.Point{SRID: 7203, X: 1.5, Y: -2})),
			prop4062("space", lpg.StringValue(" \t\r\n ]]>&\"'")),
			prop4062("time", lpg.TimeValue(at)),
		}}}}},
	}
	for _, c := range cases {
		src := openMem(t, varintMode, nil)
		loadProps(t, src, c.f)
		want := digest(t, src)
		for _, f := range formats[1:] { // csv has no properties
			out := exportBytes(t, f, src)
			for name, read := range readers4062(f) {
				t.Run(c.name+"/"+f.name+"/"+name, func(t *testing.T) {
					if c.short != "all" && !slices.Contains(strings.Fields(c.short), f.name+"/"+name) {
						testlayers.RequireSoak(t)
					}
					if digest(t, read(t, out)) != want {
						t.Error("the imported store differs from the exported one")
					}
				})
			}
		}
	}
}

// digest returns the hash of the JSON Lines export of g, a store of one node, whose records
// have one order.
func digest(t *testing.T, g *storeio.Graph) [sha256.Size]byte {
	t.Helper()
	h := sha256.New()
	if _, err := jsonl.WriteStoreWithProps(h, g); err != nil {
		t.Fatalf("export: %v", err)
	}
	return [sha256.Size]byte(h.Sum(nil))
}

// TestImportWritesInProportion_4062: an import writes each node once for its properties,
// not once for each property. Before, the store of this test ended in its undo limit, and
// one with the default limit wrote several GB.
func TestImportWritesInProportion_4062(t *testing.T) {
	testfw.Begin(t)
	src := openMem(t, varintMode, nil)
	loadProps(t, src, fixture{nodes: []node{{key: "a", props: manyProps(10_000)}}})
	for _, f := range formats[1:] {
		out := exportBytes(t, f, src)
		dir := filepath.Join(t.TempDir(), "s")
		o, err := store.OpenPagedCtx(t.Context(), dir,
			store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()},
			&paged.Options{PageCacheBytes: 16 << 20, MaxTxUndoBytes: 64 << 20})
		if err != nil {
			t.Fatal(err)
		}
		before := treeBytes(t, dir)
		_, err = f.imp(t.Context(), bytes.NewReader(out), o.Paged())
		if errors.Is(err, undo.ErrTxUndoLimit) {
			t.Errorf("%s: an import of %d bytes needs more than 64 MiB of undo", f.name, len(out))
		} else if err != nil {
			t.Fatal(err)
		}
		// Some 20 MB, with the new names and what the files are extended by in advance.
		if wrote := treeBytes(t, dir) - before; wrote > 64<<20 {
			t.Errorf("%s: an import of %d bytes wrote %d", f.name, len(out), wrote)
		}
		if err := o.CloseCtx(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

// treeBytes returns the size of the files under dir.
func treeBytes(t *testing.T, dir string) (n int64) {
	t.Helper()
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err == nil {
			n += fi.Size()
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestImportMergesRepeats_4062: records of two nodes in turn, with labels and properties
// that repeat, give what a write of each would: every label once, the last value.
func TestImportMergesRepeats_4062(t *testing.T) {
	testfw.Begin(t)
	var in strings.Builder
	for i := range 300 {
		for _, id := range []string{"a", "b"} {
			fmt.Fprintf(&in, `{"type":"node","id":%q,"labels":["L%d","L"]}`+"\n", id, i%3)
			fmt.Fprintf(&in, `{"type":"property","id":%q,"key":"k%d","value":"%d","kind":"int64"}`+"\n", id, i%5, i)
		}
	}
	want := make([]string, 0, 12)
	for _, id := range []string{"a", "b"} {
		want = append(want, fmt.Sprintf(`{"type":"node","id":%q,"labels":["L","L0","L1","L2"]}`, id))
		for k := range 5 {
			want = append(want, fmt.Sprintf(`{"type":"property","id":%q,"key":"k%d","value":"%d","kind":"int64"}`, id, k, 295+k))
		}
	}
	slices.Sort(want)
	for name, read := range readers4062(formats[2]) {
		if got := canonical(t, read(t, []byte(in.String()))); !slices.Equal(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, want)
		}
	}
}

// TestExportRefusesWhatImportWould_4062: a value over the bound of its format stops the
// export with the error that the reader would give.
func TestExportRefusesWhatImportWould_4062(t *testing.T) {
	testfw.Begin(t)
	ctx := context.Background()
	g := openMem(t, varintMode, nil)
	// A quote takes 5 bytes in GraphML, U+0001 6 in JSON.
	loadProps(t, g, fixture{nodes: []node{{key: "a", props: []storeio.Prop{prop4062("v", lpg.StringValue(strings.Repeat(`"`, graphml.MaxElementBytes/5+1)))}}}})
	if err := graphml.WriteStoreWithProps(io.Discard, g); !errors.Is(err, graphml.ErrElementTooLarge) || !strings.Contains(err.Error(), `property "v" of node "a"`) {
		t.Errorf("graphml: %v, want ErrElementTooLarge with the names", err)
	}
	g = openMem(t, varintMode, nil)
	loadProps(t, g, fixture{nodes: []node{{key: "a", props: []storeio.Prop{prop4062("v", lpg.StringValue(strings.Repeat("\x01", jsonl.MaxLineBytes/6+1)))}}}})
	if _, err := jsonl.WriteStoreWithProps(io.Discard, g); !errors.Is(err, jsonl.ErrLineTooLong) || !strings.Contains(err.Error(), `property "v" on node "a"`) {
		t.Errorf("jsonl: %v, want ErrLineTooLong with the names", err)
	}

	// A CSV row holds two keys. The limit is an option of both sides.
	g = openMem(t, varintMode, nil)
	if err := g.AddEdge(strings.Repeat("k", 9<<20), strings.Repeat("q", 9<<20), 7); err != nil {
		t.Fatal(err)
	}
	opts := csv.DefaultOptions()
	if _, err := csv.WriteStoreCtx(ctx, io.Discard, g, opts); !errors.Is(err, csv.ErrRecordTooLarge) {
		t.Errorf("csv: %v, want ErrRecordTooLarge", err)
	}
	opts.MaxRecordBytes = 20 << 20
	var out bytes.Buffer
	if _, err := csv.WriteStoreCtx(ctx, &out, g, opts); err != nil {
		t.Fatal(err)
	}
	if rows, err := csv.ImportStore(ctx, &out, openMem(t, varintMode, nil), opts); err != nil || rows != 1 {
		t.Errorf("csv import with the limit of the export: %d rows, %v", rows, err)
	}
}

// padReader gives n bytes of comment lines, then tail.
type padReader struct {
	n    int64
	tail io.Reader
}

func (r *padReader) Read(p []byte) (int, error) {
	if r.n == 0 {
		return r.tail.Read(p)
	}
	n := int(min(int64(len(p)), r.n))
	for i := range n {
		p[i] = '#'
		if (r.n-int64(i))%64 == 1 {
			p[i] = '\n'
		}
	}
	r.n -= int64(n)
	return n, nil
}

// TestCSVImportOfALargeFile_4062: the default ceiling of the readers that hold the graph in
// memory does not bind an import into a store; another ceiling does.
func TestCSVImportOfALargeFile_4062(t *testing.T) {
	testfw.Begin(t)
	in := func() io.Reader {
		return &padReader{n: csv.DefaultMaxBytes / 64 * 64, tail: strings.NewReader("a,b,7\n")}
	}
	opts := csv.DefaultOptions()
	if rows, err := csv.ImportStore(t.Context(), in(), openMem(t, varintMode, nil), opts); err != nil || rows != 1 {
		t.Errorf("default options: %d rows, %v; want 1", rows, err)
	}
	opts.MaxBytes = 1 << 20
	if _, err := csv.ImportStore(t.Context(), in(), openMem(t, varintMode, nil), opts); !errors.Is(err, csv.ErrInputTooLarge) {
		t.Errorf("MaxBytes of 1 MiB: %v, want ErrInputTooLarge", err)
	}
}
