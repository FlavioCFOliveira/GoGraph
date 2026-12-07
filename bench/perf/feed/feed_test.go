package feed

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// sampleFS is the SampleFS layout: 14 query files, a 40-statement corpus and
// three line files.
func sampleFS() fstest.MapFS {
	fsys := fstest.MapFS{}
	for i := range 14 {
		fsys[fmt.Sprintf("queries/ic%d.cypher", i+1)] = &fstest.MapFile{Data: fmt.Appendf(nil, "MATCH (n:Person) WHERE n.id = %d RETURN n\n", i)}
	}
	var corpus strings.Builder
	corpus.WriteString(`{"schema": 1, "statements": [`)
	for i := range 40 {
		if i > 0 {
			corpus.WriteString(",")
		}
		fmt.Fprintf(&corpus, `{"id": "ex/%02d", "text": "RETURN %d"}`, i, i)
	}
	corpus.WriteString("]}")
	fsys["corpus.json"] = &fstest.MapFile{Data: []byte(corpus.String())}
	for _, f := range []string{"c", "a", "b"} {
		var b strings.Builder
		for i := range 300 {
			fmt.Fprintf(&b, "%s-%d\n", f, i)
		}
		fsys["lines/"+f+".txt"] = &fstest.MapFile{Data: []byte(b.String())}
	}
	return fsys
}

// firstItems reads up to n items for worker, stopping at exhaustion, and
// returns their encodings joined, exhaustion included.
func firstItems(t *testing.T, s Sample, worker, n int) []byte {
	t.Helper()
	var out []byte
	for range n {
		var err error
		before := len(out)
		out, err = s.AppendNext(out, worker)
		if errors.Is(err, perf.ErrExhausted) {
			return append(out, "<exhausted>"...)
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(out) == before {
			t.Fatal("an item encoded to nothing")
		}
		out = append(out, '\n')
	}
	return out
}

// TestRewindReplaysEveryFeed: after consuming and Reset, the first 150 items
// of every worker are byte-identical to a fresh feed's (study §10.4).
func TestRewindReplaysEveryFeed(t *testing.T) {
	t.Parallel()
	fsys := sampleFS()
	for _, e := range Catalogue() {
		for _, width := range []int{1, 8, 64} {
			t.Run(fmt.Sprintf("%s/width=%d", e.Name, width), func(t *testing.T) {
				t.Parallel()
				fresh, err := e.Sample(fsys)
				if err != nil {
					t.Fatal(err)
				}
				used, err := e.Sample(fsys)
				if err != nil {
					t.Fatal(err)
				}
				if err := fresh.Bind(width); err != nil {
					t.Fatal(err)
				}
				if err := used.Bind(width); err != nil {
					t.Fatal(err)
				}
				for w := range width {
					firstItems(t, used, w, 37+w%5)
				}
				used.Reset()
				for w := range width {
					want := firstItems(t, fresh, w, 150)
					if got := firstItems(t, used, w, 150); !bytes.Equal(got, want) {
						t.Fatalf("worker %d: items after Reset differ from a fresh feed's", w)
					}
				}
			})
		}
	}
}

// TestPartitionIgnoresSchedulingOrder: per-worker items are identical whether
// workers are driven in index order or interleaved in a shuffled order, and
// are the stride w, w+W, … of the width-1 stream.
func TestPartitionIgnoresSchedulingOrder(t *testing.T) {
	t.Parallel()
	fsys := sampleFS()
	const width, per = 8, 40
	for _, e := range Catalogue() {
		t.Run(e.Name, func(t *testing.T) {
			t.Parallel()
			ordered, _ := e.Sample(fsys)
			shuffled, _ := e.Sample(fsys)
			single, err := e.Sample(fsys)
			if err != nil {
				t.Fatal(err)
			}
			_ = ordered.Bind(width)
			_ = shuffled.Bind(width)
			want := make([][]byte, width)
			for w := range width {
				want[w] = firstItems(t, ordered, w, per)
			}
			got := make([][]byte, width)
			r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: a fixed shuffle order, not a secret
			plan := make([]int, 0, width*per)
			for w := range width {
				for range per {
					plan = append(plan, w)
				}
			}
			r.Shuffle(len(plan), func(i, j int) { plan[i], plan[j] = plan[j], plan[i] })
			for _, w := range plan {
				got[w] = append(got[w], firstItems(t, shuffled, w, 1)...)
			}
			for w := range width {
				g := string(got[w])
				if i := strings.Index(g, "<exhausted>"); i >= 0 {
					g = g[:i+len("<exhausted>")]
				}
				if g != string(want[w]) {
					t.Fatalf("worker %d: shuffled order changed its items", w)
				}
			}
			// The stride of the single stream.
			all := strings.Split(string(firstItems(t, single, 0, width*per)), "\n")
			for w := range width {
				items := strings.Split(string(want[w]), "\n")
				for k, it := range items {
					if it == "" || it == "<exhausted>" || w+k*width >= len(all) {
						break
					}
					if all[w+k*width] != it {
						t.Fatalf("worker %d item %d is not stream item %d", w, k, w+k*width)
					}
				}
			}
		})
	}
}

// missingFromCatalogue returns the exported New* constructors of the package
// sources in dir that the catalogue does not list.
func missingFromCatalogue(t *testing.T, dir string, listed []string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	var missing []string
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil || !fd.Name.IsExported() || !strings.HasPrefix(fd.Name.Name, "New") {
				continue
			}
			if !slices.Contains(listed, fd.Name.Name) {
				missing = append(missing, fd.Name.Name)
			}
		}
	}
	return missing
}

func TestCatalogueListsEveryConstructor(t *testing.T) {
	t.Parallel()
	cat := Catalogue()
	listed := make([]string, 0, len(cat))
	for _, e := range cat {
		listed = append(listed, e.Name)
	}
	if m := missingFromCatalogue(t, ".", listed); len(m) > 0 {
		t.Fatalf("exported constructors missing from Catalogue(): %v", m)
	}
	// The scanner itself catches an omission.
	if m := missingFromCatalogue(t, ".", listed[1:]); !slices.Equal(m, listed[:1]) {
		t.Fatalf("scanner reported %v for a catalogue without %s", m, listed[0])
	}
}

func TestLinesReadFilesInSortedOrder(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{
		"d/z.txt": {Data: []byte("z1\nz2\n")},
		"d/a.txt": {Data: []byte("a1\n")},
		"d/m.txt": {Data: []byte("m1\nm2")},
	}
	l, err := NewLines(fsys, "d/z.txt", "d/m.txt", "d/*.txt", "d/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for {
		s, err := l.Next(0)
		if errors.Is(err, perf.ErrExhausted) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, s)
	}
	if want := []string{"a1", "m1", "m2", "z1", "z2"}; !slices.Equal(got, want) {
		t.Fatalf("lines %v, want %v", got, want)
	}
}

func TestBindRejectsBadWidthAndWorker(t *testing.T) {
	t.Parallel()
	g, err := NewParams(1, []int64{5}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Bind(0); !errors.Is(err, ErrWidth) {
		t.Fatalf("Bind(0) = %v", err)
	}
	_ = g.Bind(2)
	if _, err := g.Next(2); !errors.Is(err, ErrWidth) {
		t.Fatalf("Next(2) at width 2 = %v", err)
	}
	var in perf.Input = g // a feed rewinds through ResetInputs
	if err := in.Rewind(); err != nil {
		t.Fatal(err)
	}
}
