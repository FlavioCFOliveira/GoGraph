package storeio_test

import (
	"bytes"
	"context"
	stdcsv "encoding/csv"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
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
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// format is one interchange format with a store reader: its export, its
// open-store import, its bulk build, and the canonical form a round trip
// must preserve.
type format struct {
	name   string
	export func(context.Context, io.Writer, *storeio.Graph) error
	imp    func(context.Context, io.Reader, *storeio.Graph) (int, error)
	build  func(context.Context, io.Reader, string) (int, error)
	// canon describes a store as the format sees it: CSV carries only the
	// edge list; GraphML and JSON Lines with properties carry everything.
	canon func(testing.TB, *storeio.Graph) []string
	// count is the import's documented return for an exported fixture.
	count func(l loaded, exported []byte) int
}

func csvRows(t testing.TB, g *storeio.Graph) []string {
	t.Helper()
	var b bytes.Buffer
	if _, err := csv.WriteStore(&b, g, csv.DefaultOptions()); err != nil {
		t.Fatalf("csv export: %v", err)
	}
	rows := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
	slices.Sort(rows)
	return rows
}

var formats = []format{
	{
		name: "csv",
		export: func(ctx context.Context, w io.Writer, g *storeio.Graph) error {
			_, err := csv.WriteStoreCtx(ctx, w, g, csv.DefaultOptions())
			return err
		},
		imp: func(ctx context.Context, r io.Reader, g *storeio.Graph) (int, error) {
			return csv.ImportStore(ctx, r, g, csv.DefaultOptions())
		},
		build: func(ctx context.Context, r io.Reader, dir string) (int, error) {
			return csv.BuildStore(ctx, r, dir, csv.DefaultOptions())
		},
		canon: csvRows,
		count: func(l loaded, _ []byte) int { return len(l.rels) },
	},
	{
		name:   "graphml",
		export: graphml.WriteStoreWithPropsCtx,
		imp: func(ctx context.Context, r io.Reader, g *storeio.Graph) (int, error) {
			return graphml.ImportStore(ctx, r, g, graphml.DefaultMaxBytes)
		},
		build: func(ctx context.Context, r io.Reader, dir string) (int, error) {
			return graphml.BuildStore(ctx, r, dir, graphml.DefaultMaxBytes)
		},
		canon: canonical,
		count: func(l loaded, _ []byte) int { return len(l.rels) },
	},
	{
		name: "jsonl",
		export: func(ctx context.Context, w io.Writer, g *storeio.Graph) error {
			_, err := jsonl.WriteStoreWithPropsCtx(ctx, w, g)
			return err
		},
		imp: func(ctx context.Context, r io.Reader, g *storeio.Graph) (int, error) {
			return jsonl.ImportStore(ctx, r, g, jsonl.DefaultMaxBytes)
		},
		build: func(ctx context.Context, r io.Reader, dir string) (int, error) {
			return jsonl.BuildStore(ctx, r, dir, jsonl.DefaultMaxBytes)
		},
		canon: canonical,
		count: func(_ loaded, exported []byte) int { return bytes.Count(exported, []byte("\n")) },
	},
}

// exportBytes exports g in format f.
func exportBytes(t testing.TB, f format, g *storeio.Graph) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := f.export(context.Background(), &b, g); err != nil {
		t.Fatalf("%s export: %v", f.name, err)
	}
	return b.Bytes()
}

// TestImportStore_RoundTrip proves export → ImportStore → export for every
// format with a store reader and every weight encoding of the target: the
// imported store describes the same graph (canonical form), the import
// returns its documented count, and — since the importer creates nodes in
// input order and GraphML and JSON Lines list every node before any edge —
// the re-export is byte-identical for those two formats. A second import of
// the same input merges nodes by key and adds the relationships again.
func TestImportStore_RoundTrip(t *testing.T) {
	t.Parallel()
	for _, f := range formats {
		for _, m := range weightModes[:4] {
			t.Run(f.name+"/"+m.name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				src := openMem(t, m, nil)
				l := load(t, src, m, standardFixture())
				out := exportBytes(t, f, src)

				dst := openMem(t, m, nil)
				n, err := f.imp(ctx, bytes.NewReader(out), dst)
				if err != nil {
					t.Fatalf("ImportStore: %v", err)
				}
				if want := f.count(l, out); n != want {
					t.Errorf("ImportStore returned %d, want %d", n, want)
				}
				if got, want := f.canon(t, dst), f.canon(t, src); !slices.Equal(got, want) {
					t.Fatalf("imported store differs:\n got %q\nwant %q", got, want)
				}
				if f.name != "csv" {
					if again := exportBytes(t, f, dst); !bytes.Equal(again, out) {
						t.Errorf("re-export differs from the export\n--- re-export ---\n%s\n--- export ---\n%s", again, out)
					}
				}

				nodes := order(t, dst)
				if _, err := f.imp(ctx, bytes.NewReader(out), dst); err != nil {
					t.Fatalf("second ImportStore: %v", err)
				}
				if got := order(t, dst); got != nodes {
					t.Errorf("second import changed the node count %d → %d; keys must merge", nodes, got)
				}
				if got, want := len(csvRows(t, dst)), 2*len(l.rels); got != want {
					t.Errorf("after two imports the store holds %d relationships, want %d", got, want)
				}
			})
		}
	}
}

// openBuilt opens the store a BuildStore wrote, with the codecs its
// documentation names, closed with t.
func openBuilt(t testing.TB, dir string) *storeio.Graph {
	t.Helper()
	o, err := store.OpenPagedCtx(context.Background(), dir,
		store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()},
		&paged.Options{PageCacheBytes: 4 << 20})
	if err != nil {
		t.Fatalf("OpenPagedCtx(%s): %v", dir, err)
	}
	t.Cleanup(func() {
		if err := o.CloseCtx(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return o.Paged()
}

// TestBuildStore_RoundTrip proves export → BuildStore → open → export: the
// built store describes the same graph; its node ids start at
// pagefile.FirstID and follow the order keys first appear in the input
// (D550); every relationship carries paged.DefaultRelType, the type an
// AddEdge on the opened store uses (the assumption that bulk.Build takes
// the empty type name, 3459 PROGRESS 4914); and for GraphML and JSON Lines,
// whose nodes precede the edges, the re-export is byte-identical.
func TestBuildStore_RoundTrip(t *testing.T) {
	t.Parallel()
	for _, f := range formats {
		t.Run(f.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			src := openMem(t, varintMode, nil)
			l := load(t, src, varintMode, standardFixture())
			out := exportBytes(t, f, src)

			dir := filepath.Join(t.TempDir(), "built")
			n, err := f.build(ctx, bytes.NewReader(out), dir)
			if err != nil {
				t.Fatalf("BuildStore: %v", err)
			}
			if want := f.count(l, out); n != want {
				t.Errorf("BuildStore returned %d, want %d", n, want)
			}
			assertNoSpool(t, filepath.Dir(dir))
			g := openBuilt(t, dir)
			if got, want := f.canon(t, g), f.canon(t, src); !slices.Equal(got, want) {
				t.Fatalf("built store differs:\n got %q\nwant %q", got, want)
			}
			if f.name != "csv" {
				if again := exportBytes(t, f, g); !bytes.Equal(again, out) {
					t.Errorf("re-export differs from the export\n--- re-export ---\n%s\n--- export ---\n%s", again, out)
				}
			}
			assertFirstAppearanceIDs(t, g, firstAppearance(t, f, out))
			assertDefaultRelType(t, g)
		})
	}
}

// firstAppearance returns the node keys of an export in the order they
// first appear in it: CSV rows (source, then target), GraphML <node>
// elements, JSON Lines node records — both of which precede every edge.
func firstAppearance(t testing.TB, f format, out []byte) []string {
	t.Helper()
	var keys []string
	seen := map[string]bool{}
	add := func(k string) {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	switch f.name {
	case "csv":
		r := stdcsv.NewReader(bytes.NewReader(out))
		r.Comment = '#'
		rows, err := r.ReadAll()
		if err != nil {
			t.Fatalf("parse csv: %v", err)
		}
		for _, row := range rows {
			add(row[0])
			add(row[1])
		}
	case "jsonl":
		for _, line := range bytes.Split(bytes.TrimSuffix(out, []byte("\n")), []byte("\n")) {
			var rec jsonl.Record
			if err := json.Unmarshal(line, &rec); err != nil {
				t.Fatalf("parse jsonl: %v", err)
			}
			if rec.Type == "node" {
				add(*rec.ID)
			}
		}
	case "graphml":
		dec := xml.NewDecoder(bytes.NewReader(out))
		for {
			tok, err := dec.Token()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("parse graphml: %v", err)
			}
			if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "node" {
				for _, a := range se.Attr {
					if a.Name.Local == "id" {
						add(a.Value)
					}
				}
			}
		}
	}
	return keys
}

// assertFirstAppearanceIDs requires node ids FirstID, FirstID+1, … for keys,
// in order.
func assertFirstAppearanceIDs(t testing.TB, g *storeio.Graph, keys []string) {
	t.Helper()
	ctx := context.Background()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // read-only transaction
	for i, k := range keys {
		id, ok, err := tx.NodeID(ctx, k)
		if err != nil || !ok {
			t.Fatalf("NodeID(%q) = %v, %v", k, ok, err)
		}
		if want := pagefile.FirstID + uint64(i); id != want {
			t.Errorf("node %q has id %d, want %d (FirstID + first-appearance index %d)", k, id, want, i)
		}
	}
}

// assertDefaultRelType requires every relationship of g to carry the type
// token of paged.DefaultRelType, and an AddEdge on g to use the same token.
func assertDefaultRelType(t testing.TB, g *storeio.Graph) {
	t.Helper()
	ctx := context.Background()
	if err := g.AddEdge("added-src", "added-dst", 9); err != nil {
		t.Fatalf("AddEdge: %v", err)
	}
	want, ok, err := g.Tokens().Lookup(ctx, record.TokenRelType, paged.DefaultRelType)
	if err != nil || !ok {
		t.Fatalf("Lookup(rel type %q) = %v, %v", paged.DefaultRelType, ok, err)
	}
	v, err := g.View(ctx)
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	defer v.Close()
	snap := v.(*paged.ReadView[string, int64]).Snapshot()
	nc := g.Kernel().NodeCursor()
	defer nc.Close()
	trav := g.Kernel().RelTraversalCursor()
	defer trav.Close()
	nc.Scan(ctx, snap, 0, 0)
	rels := 0
	for nc.Next() {
		trav.Init(ctx, snap, nc.ID(), record.Outgoing, nil)
		for trav.Next() {
			rels++
			if trav.Type() != want {
				t.Errorf("relationship %d has type token %d, want %d (%q)", trav.RelID(), trav.Type(), want, paged.DefaultRelType)
			}
		}
		if err := trav.Err(); err != nil {
			t.Fatalf("traversal: %v", err)
		}
	}
	if err := nc.Err(); err != nil {
		t.Fatalf("node scan: %v", err)
	}
	if rels == 0 {
		t.Fatal("no relationship traversed")
	}
}

// assertNoSpool requires that no relationship spool is left in dir.
func assertNoSpool(t testing.TB, dir string) {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, ".gograph-import-spool-*"))
	if err != nil {
		t.Fatalf("Glob: %v", err)
	}
	if len(m) != 0 {
		t.Errorf("relationship spool left behind: %v", m)
	}
}

// failingInput is a valid prefix of many elements followed by an element
// the reader refuses, per format.
type failingInput struct {
	name  string
	f     format
	input string
	want  error // the error the import must wrap; nil: any error
}

func failingInputs() []failingInput {
	var csvRowsIn, jsonlIn, graphmlIn strings.Builder
	graphmlIn.WriteString(`<?xml version="1.0"?><graphml><key id="w" for="edge" attr.name="weight" attr.type="long"/><graph edgedefault="directed">`)
	for i := range 300 {
		fmt.Fprintf(&csvRowsIn, "new%d,a,%d\n", i, i)
		fmt.Fprintf(&jsonlIn, `{"type":"node","id":"new%d","labels":["Imported"]}`+"\n", i)
		fmt.Fprintf(&jsonlIn, `{"type":"edge","src":"new%d","dst":"a","weight":%d}`+"\n", i, i)
		fmt.Fprintf(&jsonlIn, `{"type":"property","id":"a","key":"name","value":"overwritten%d","kind":"string"}`+"\n", i)
		fmt.Fprintf(&graphmlIn, `<node id="new%d"/><edge source="new%d" target="a"><data key="w">%d</data></edge>`, i, i, i)
	}
	return []failingInput{
		{name: "csv-bad-weight", f: formats[0], input: csvRowsIn.String() + "x,y,notanumber\n"},
		{name: "csv-short-row", f: formats[0], input: csvRowsIn.String() + "lonely\n"},
		{name: "jsonl-unknown-type", f: formats[2], input: jsonlIn.String() + `{"type":"mystery"}` + "\n", want: jsonl.ErrUnknownType},
		{name: "jsonl-bad-json", f: formats[2], input: jsonlIn.String() + "{not json\n"},
		{name: "graphml-truncated", f: formats[1], input: graphmlIn.String() + `<edge source="a"`},
		{name: "graphml-bad-weight", f: formats[1], input: graphmlIn.String() + `<edge source="a" target="b"><data key="w">x</data></edge></graph></graphml>`},
	}
}

// TestImportStore_AtomicOnFailure proves the all-or-nothing contract: an
// import that fails after hundreds of valid elements — nodes, labels,
// properties overwriting an existing node's, relationships to an existing
// node — returns 0 and leaves the store exactly as it was, and the store
// then accepts a new import.
func TestImportStore_AtomicOnFailure(t *testing.T) {
	t.Parallel()
	for _, in := range failingInputs() {
		t.Run(in.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			g := openMem(t, varintMode, nil)
			load(t, g, varintMode, standardFixture())
			before := canonical(t, g)

			n, err := in.f.imp(ctx, strings.NewReader(in.input), g)
			if err == nil {
				t.Fatal("import of a failing input succeeded")
			}
			if in.want != nil && !errors.Is(err, in.want) {
				t.Errorf("err = %v, want %v", err, in.want)
			}
			if n != 0 {
				t.Errorf("failed import returned %d, want 0", n)
			}
			if got := canonical(t, g); !slices.Equal(got, before) {
				t.Fatalf("a failed import changed the store:\n got %q\nwant %q", got, before)
			}
			if _, err := csv.ImportStore(ctx, strings.NewReader("after,a,1\n"), g, csv.DefaultOptions()); err != nil {
				t.Fatalf("import after the rollback: %v", err)
			}
		})
	}
}

// cancelReader cancels its context once more than after bytes were read.
type cancelReader struct {
	r      io.Reader
	after  int
	read   int
	cancel context.CancelFunc
}

func (c *cancelReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += n
	if c.read > c.after {
		c.cancel()
	}
	return n, err
}

// TestImportStore_CancelRollsBack proves that a context cancelled in the
// middle of an import — observed at the reader's periodic check — rolls the
// whole transaction back, although the rollback itself runs after ctx ended.
func TestImportStore_CancelRollsBack(t *testing.T) {
	t.Parallel()
	g := openMem(t, varintMode, nil)
	load(t, g, varintMode, standardFixture())
	before := canonical(t, g)
	var in strings.Builder
	for i := range 2 * 4096 {
		fmt.Fprintf(&in, "c%d,a,1\n", i)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &cancelReader{r: strings.NewReader(in.String()), after: 1024, cancel: cancel}
	n, err := csv.ImportStore(ctx, r, g, csv.DefaultOptions())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if n != 0 {
		t.Errorf("cancelled import returned %d, want 0", n)
	}
	if got := canonical(t, g); !slices.Equal(got, before) {
		t.Fatal("a cancelled import changed the store")
	}
}

// TestBuildStore_FailureLeavesNothing proves that a BuildStore whose input
// fails leaves no store and no spool, and that a non-empty target is refused
// without being touched.
func TestBuildStore_FailureLeavesNothing(t *testing.T) {
	t.Parallel()
	for _, in := range failingInputs() {
		t.Run(in.name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			dir := filepath.Join(parent, "built")
			if _, err := in.f.build(context.Background(), strings.NewReader(in.input), dir); err == nil {
				t.Fatal("build of a failing input succeeded")
			}
			ents, err := os.ReadDir(parent)
			if err != nil {
				t.Fatalf("ReadDir: %v", err)
			}
			for _, e := range ents {
				sub, _ := os.ReadDir(filepath.Join(parent, e.Name()))
				if e.Name() != "built" || len(sub) != 0 {
					t.Errorf("failed build left %q (%d entries) in the parent", e.Name(), len(sub))
				}
			}
		})
	}
	t.Run("non-empty-target", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		keep := filepath.Join(dir, "keep")
		if err := os.WriteFile(keep, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := csv.BuildStore(context.Background(), strings.NewReader("a,b,1\n"), dir, csv.DefaultOptions()); err == nil {
			t.Fatal("BuildStore into a non-empty directory succeeded")
		}
		b, err := os.ReadFile(keep) //nolint:gosec // G304: keep is a file this test created in its own t.TempDir.
		if err != nil || string(b) != "x" {
			t.Errorf("existing file changed: %q, %v", b, err)
		}
		assertNoSpool(t, filepath.Dir(dir))
	})
}

// TestImportStore_UndoSpaceRollsBack proves that an import larger than the
// store's undo limits fails with the undo error and rolls back whole: the
// store is unchanged and accepts an import afterwards. Both limits are
// exercised: the per-transaction undo bound (undo.ErrTxUndoLimit), which a
// lone import reaches first under the default ratio, and the live undo
// space (undo.ErrUndoSpace).
//
// The live undo space is a soft limit: a transaction that begins on an idle
// stream has its first page uncounted (store/undo/space.go). A lone import
// whose bound equals the space limit therefore reaches its own bound first
// when it shares the fixture load's stream. The undo-space case keeps a
// second import open, holding about three undo pages on another stream, so
// live space reaches the limit while the big import is well below its bound.
func TestImportStore_UndoSpaceRollsBack(t *testing.T) {
	t.Parallel()
	const space = 4 * pagefile.PageSize
	cases := []struct {
		name string
		opts paged.Options
		hold int // rows an open concurrent import holds during the import
		want error
	}{
		{name: "tx-limit", opts: paged.Options{UndoSpaceLimit: space}, want: undo.ErrTxUndoLimit},
		{name: "undo-space", opts: paged.Options{UndoSpaceLimit: space, MaxTxUndoBytes: space}, hold: 150, want: undo.ErrUndoSpace},
	}
	var in strings.Builder
	for i := range 4000 {
		fmt.Fprintf(&in, "u%d,u%d,%d\n", i, i+1, i)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			opts := c.opts
			g := openMem(t, varintMode, &opts)
			load(t, g, varintMode, standardFixture())
			before := canonical(t, g)
			var holder *storeio.Importer
			if c.hold > 0 {
				var err error
				if holder, err = storeio.NewImporter(g); err != nil {
					t.Fatalf("NewImporter: %v", err)
				}
				for i := range c.hold {
					if err := holder.AddEdge(ctx, fmt.Sprintf("h%d", i), fmt.Sprintf("h%d", i+1), int64(i)); err != nil {
						t.Fatalf("holder row %d: %v", i, err)
					}
				}
			}
			n, err := csv.ImportStore(ctx, strings.NewReader(in.String()), g, csv.DefaultOptions())
			if holder != nil {
				if rerr := holder.Rollback(ctx); rerr != nil {
					t.Fatalf("holder Rollback: %v", rerr)
				}
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if n != 0 {
				t.Errorf("failed import returned %d, want 0", n)
			}
			if got := canonical(t, g); !slices.Equal(got, before) {
				t.Fatal("an import refused for undo space changed the store")
			}
			// The rolled-back transaction's undo is released: a small
			// import fits again (bounded wait for the rollback pool).
			deadline := time.Now().Add(10 * time.Second)
			for {
				_, err := csv.ImportStore(ctx, strings.NewReader("after,a,1\n"), g, csv.DefaultOptions())
				if err == nil {
					break
				}
				if !errors.Is(err, undo.ErrUndoSpace) || time.Now().After(deadline) {
					t.Fatalf("import after the rollback: %v", err)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// TestImportStore_ConflictFailsFast proves the documented conflict rule: an
// import that must write a node a concurrent explicit transaction holds is
// refused at once with *mvcc.Conflict (it does not wait), commits nothing,
// and succeeds when retried after the holder ends.
func TestImportStore_ConflictFailsFast(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := openMem(t, varintMode, nil)
	load(t, g, varintMode, standardFixture())
	before := canonical(t, g)

	holder, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	id, ok, err := holder.NodeID(ctx, "a")
	if err != nil || !ok {
		t.Fatalf("NodeID(a) = %v, %v", ok, err)
	}
	if err := holder.SetNodeProperty(ctx, id, "held", lpg.BoolValue(true)); err != nil {
		t.Fatalf("SetNodeProperty: %v", err)
	}

	input := "fresh1,fresh2,1\nfresh2,a,2\n"
	n, err := csv.ImportStore(ctx, strings.NewReader(input), g, csv.DefaultOptions())
	var conflict *mvcc.Conflict
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %v, want *mvcc.Conflict", err)
	}
	if n != 0 {
		t.Errorf("refused import returned %d, want 0", n)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if got := canonical(t, g); !slices.Equal(got, before) {
		t.Fatal("a refused import changed the store")
	}
	if n, err := csv.ImportStore(ctx, strings.NewReader(input), g, csv.DefaultOptions()); err != nil || n != 2 {
		t.Fatalf("retried import = %d, %v; want 2, nil", n, err)
	}
}

// TestImportStore_KeyCacheBound proves that the importer's bounded key cache
// (cleared at 4096 entries) never duplicates a node: more distinct keys than
// the bound, each joined to one hub that is looked up again after every
// clear, give exactly one node per key.
func TestImportStore_KeyCacheBound(t *testing.T) {
	t.Parallel()
	const keys = 4096 + 600
	var in strings.Builder
	for i := range keys {
		fmt.Fprintf(&in, "k%d,hub,%d\n", i, i)
	}
	fmt.Fprintf(&in, "k0,hub,0\n") // k0 left the cache long ago
	g := openMem(t, varintMode, nil)
	n, err := csv.ImportStore(context.Background(), strings.NewReader(in.String()), g, csv.DefaultOptions())
	if err != nil {
		t.Fatalf("ImportStore: %v", err)
	}
	if n != keys+1 {
		t.Errorf("ImportStore returned %d, want %d", n, keys+1)
	}
	if got := order(t, g); got != keys+1 {
		t.Errorf("store holds %d nodes, want %d (one per key plus the hub)", got, keys+1)
	}
}

// TestImportStore_NilGraph proves the nil-store guard of every importer.
func TestImportStore_NilGraph(t *testing.T) {
	t.Parallel()
	for _, f := range formats {
		if _, err := f.imp(context.Background(), strings.NewReader(""), nil); !errors.Is(err, storeio.ErrNilGraph) {
			t.Errorf("%s: err = %v, want ErrNilGraph", f.name, err)
		}
	}
}
