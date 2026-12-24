package lifecycle_test

// A page that the store has written and that reads as zeros was lost (rmp #3996, storage
// format §1.8). It must never be taken for an empty one: the open or a query fails, or the
// store check names the page. It is never a wrong answer.

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

func openZero(ctx context.Context, dir string) (*store.Opened[string, float64], error) {
	return store.OpenPagedCtx(ctx, dir,
		store.Options[string, float64]{Codec: codec.String(), WeightCodec: codec.Float64Weight()},
		&paged.Options{PageCacheBytes: 4 << 20, Streams: 4, CheckpointInterval: 1 << 50, CheckpointWALBytes: 1 << 40})
}

// rowsOf runs text and returns its rows, sorted.
func rowsOf(ctx context.Context, e *cypher.Engine, text string) (rows []string, err error) {
	res, err := e.RunInTx(ctx, text, nil)
	if err != nil {
		return nil, err
	}
	for res.Next() {
		var c []string
		for i := range res.Columns() {
			c = append(c, res.ValueAt(i).String())
		}
		rows = append(rows, strings.Join(c, ","))
	}
	err = res.Err()
	if cerr := res.Close(); err == nil {
		err = cerr
	}
	slices.Sort(rows)
	return rows, err
}

// inUse3996 reports whether the space map in the file content b gives page p of file k to
// somebody. A free page may hold anything.
func inUse3996(k pagefile.FileKind, b []byte, p uint64) bool {
	if !k.HasSpaceMap() || pagefile.IsReservedPage(k, p) {
		return true
	}
	_, mp, i, _ := pagefile.SpaceMapLocate(k, p)
	w, shift, _ := pagefile.SpaceMapField(i)
	return pagefile.SpaceCodeAt(binary.LittleEndian.Uint64(b[mp*pagefile.PageSize+uint64(8*w):]), shift) != pagefile.SpaceFree
}

// rebuilt3996 reports whether page p of the file at path holds something again.
func rebuilt3996(t *testing.T, path string, p uint64) bool {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own store
	if err != nil {
		t.Fatal(err)
	}
	return !pagefile.IsZeroPage((*[pagefile.PageSize]byte)(b[p*pagefile.PageSize:]))
}

func TestLostPageIsNeverAnEmptyPage(t *testing.T) {
	env := testfw.Begin(t)
	r, ctx := env.Rand(), t.Context()
	dir := filepath.Join(env.TempDir(), "s")
	o, err := openZero(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	e := cypher.NewEngineWithOpened(o)
	for _, q := range []string{
		"CREATE INDEX pk FOR (n:P) ON (n.k)",
		"UNWIND range(0,799) AS i CREATE (:P {k: i, s: 'a value of some length, so that the bodies need pages: ' + toString(i)})",
		"UNWIND range(0,798) AS i MATCH (a:P {k:i}), (b:P {k:i+1}) CREATE (a)-[:R {w:i}]->(b)",
		"CREATE (:H)",
		"MATCH (h:H) MATCH (b:P) CREATE (h)-[:S]->(b)",
	} {
		if _, err := rowsOf(ctx, e, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	queries := []string{
		"MATCH (n) RETURN count(n)",
		"MATCH (n:P) RETURN n.k, n.s",
		"MATCH (n:P) WHERE n.k >= 0 RETURN n.k",
		"MATCH (a:P)-[r:R]->(b:P) RETURN a.k, r.w, b.k",
		"MATCH (h:H)-[r:S]->(b) RETURN count(b), sum(b.k)",
	}
	want := map[string][]string{}
	for _, q := range queries {
		if want[q], err = rowsOf(ctx, e, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
	refused, named := 0, 0
	for _, k := range pagefile.FileKinds() {
		rel := filepath.Join(pagefile.PagesDir, k.String())
		b, err := os.ReadFile(filepath.Join(dir, rel)) //nolint:gosec // G304: the test's own store
		if err != nil {
			t.Fatal(err)
		}
		var written []uint64
		for p := uint64(1); p < uint64(len(b))/pagefile.PageSize; p++ {
			if inUse3996(k, b, p) && !pagefile.IsZeroPage((*[pagefile.PageSize]byte)(b[p*pagefile.PageSize:])) {
				written = append(written, p)
			}
		}
		r.Shuffle(len(written), func(i, j int) { written[i], written[j] = written[j], written[i] })
		for _, p := range written[:min(len(written), 7)] {
			x := filepath.Join(env.TempDir(), fmt.Sprintf("%s-%d", k, p))
			if err := os.CopyFS(x, os.DirFS(dir)); err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(filepath.Join(x, rel), os.O_RDWR, 0) //nolint:gosec // G304: as above
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.WriteAt(make([]byte, pagefile.PageSize), int64(p)*pagefile.PageSize)
			if cerr := f.Close(); err != nil || cerr != nil {
				t.Fatal(err, cerr)
			}
			rep, err := storecheck.Check(ctx, osInput(x), storecheck.LevelStructure)
			if err != nil {
				t.Fatal(err)
			}
			what := fmt.Sprintf("%s page %d of type %d", k, p, b[p*pagefile.PageSize+12])
			verdict := ""
			o, err := openZero(ctx, x)
			if err != nil {
				verdict = "open"
			} else {
				e := cypher.NewEngineWithOpened(o)
				for _, q := range queries {
					got, err := rowsOf(ctx, e, q)
					if err != nil {
						verdict = "query"
						break
					}
					if !slices.Equal(got, want[q]) {
						t.Errorf("%s zeroed: %s gives %d rows without an error, want %d", what, q, len(got), len(want[q]))
						break
					}
				}
				_ = o.CloseCtx(ctx) // it may report the damage
			}
			switch {
			case verdict != "":
				refused++
			case rep.OK() && rebuilt3996(t, filepath.Join(x, rel), p):
				// The log after the last checkpoint held an image of it.
			case rep.OK():
				t.Errorf("%s zeroed: neither the store nor the check notices it", what)
			default:
				named++
			}
			if err := os.RemoveAll(x); err != nil {
				t.Fatal(err)
			}
		}
	}
	if refused == 0 || named == 0 {
		t.Errorf("%d refused by the store, %d named by the check only", refused, named)
	}
	t.Logf("%d refused by the store, %d named by the check only", refused, named)
}
