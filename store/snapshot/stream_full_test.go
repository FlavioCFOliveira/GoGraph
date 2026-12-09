package snapshot_test

// stream_full_test.go — rmp #3303.
//
// The one-shot present-time writer (every WriteSnapshotFull* entry point, and
// store/bulkimport's publish) serialises each component straight into its
// staging file instead of into an in-memory image. The on-disk format must not
// move by one byte, so each test here writes the same graph twice — once
// through the in-memory capture (CaptureGraph* + WriteCapture, the code the
// writer used before) and once through the streamed writer — and requires every
// file to be identical, the manifest's created_at excepted.
//
// Layer: short.

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/bulkimport"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// streamFixture is a bulk-built graph carrying every component the streamed
// writer emits: labels, nodes of 1 to 27 properties (so both the narrow and the
// wide property encodings, dates and lists), typed relationships with
// properties, and parallel typed pairs (edgehandles.bin). nodes is sized so
// every walk passes several cancellation polls.
func streamFixture(t *testing.T, nodes int) *lpg.Graph[string, float64] {
	t.Helper()
	b := bulkimport.New[float64](bulkimport.Options{})
	key := func(i int) string { return "k" + strconv.Itoa(i) }
	day := time.Date(2013, 5, 17, 0, 0, 0, 0, time.UTC)
	for i := range nodes {
		props := make(map[string]lpg.PropertyValue, 27)
		for p := range 1 + i%27 {
			name := "p" + strconv.Itoa(p)
			switch p % 4 {
			case 0:
				props[name] = lpg.Int64Value(int64(i * p))
			case 1:
				props[name] = lpg.StringValue("v-" + strconv.Itoa(i+p))
			case 2:
				props[name] = lpg.DateValue(day.AddDate(0, 0, i%400))
			default:
				props[name] = lpg.ListValue([]lpg.PropertyValue{lpg.StringValue("a"), lpg.Int64Value(int64(p))})
			}
		}
		if err := b.AddNode(bulkimport.Node{Key: key(i), Labels: []string{"L" + strconv.Itoa(i%3)}, Properties: props}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range nodes {
		e := bulkimport.Edge[float64]{
			Src: key(i), Dst: key((i*7 + 3) % nodes), Weight: float64(i), Type: "T" + strconv.Itoa(i%2),
			Properties: map[string]lpg.PropertyValue{"since": lpg.Int64Value(int64(i % 50)), "w": lpg.Float64Value(1.5)},
		}
		if err := b.AddEdge(e); err != nil {
			t.Fatal(err)
		}
		if i%5 == 0 {
			par := bulkimport.Edge[float64]{Src: key(i), Dst: key((i + 1) % nodes), Weight: 1, Type: "PAR"}
			if err := b.AddEdges([]bulkimport.Edge[float64]{par, par}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := b.Finish(); err != nil {
		t.Fatal(err)
	}
	return b.Graph()
}

// readTree returns every file under dir, keyed by its path relative to dir.
// manifest.json is replaced by its verified, decoded form with created_at
// zeroed.
func readTree(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // test temp dir
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if rel == "manifest.json" {
			// The manifest differs only by created_at and the integrity trailer
			// computed over it: verify the trailer, zero the timestamp, and
			// compare the decoded manifest. The byte length is not compared:
			// created_at is written in RFC 3339 with trailing zero digits of the
			// nanoseconds dropped, so its text varies in length by itself.
			m, err := snapshot.LoadManifest(bytes.NewReader(b))
			if err != nil {
				return err
			}
			if m.CreatedAt.IsZero() {
				t.Fatal("manifest.json carries no created_at")
			}
			m.CreatedAt = time.Time{}
			j, err := json.Marshal(m)
			if err != nil {
				return err
			}
			b = j
		}
		out[rel] = b
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// requireSameTree fails unless the two snapshot directories hold the same files
// with the same bytes, the manifest's created_at excepted.
func requireSameTree(t *testing.T, want, got string, wantFiles []string) {
	t.Helper()
	w, g := readTree(t, want), readTree(t, got)
	names := make([]string, 0, len(w))
	for n := range w {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, f := range wantFiles {
		if _, ok := w[f]; !ok {
			t.Fatalf("the reference snapshot lacks %s; the fixture does not exercise it (files %v)", f, names)
		}
	}
	if len(w) != len(g) {
		t.Fatalf("file sets differ: in-memory capture wrote %d files %v, streamed writer %d", len(w), names, len(g))
	}
	for n, wb := range w {
		gb, ok := g[n]
		if !ok {
			t.Fatalf("streamed writer did not write %s", n)
		}
		if !bytes.Equal(wb, gb) {
			if n == "manifest.json" {
				t.Fatalf("manifest.json differs:\n capture  %s\n streamed %s", wb, gb)
			}
			t.Fatalf("%s differs: in-memory capture %d bytes, streamed writer %d bytes", n, len(wb), len(gb))
		}
	}
}

// TestStreamedFull_ByteIdenticalToCapture pins the on-disk format of the
// streamed one-shot writer against the in-memory capture it replaced.
func TestStreamedFull_ByteIdenticalToCapture(t *testing.T) {
	t.Parallel()

	t.Run("bulk graph with every component", func(t *testing.T) {
		t.Parallel()
		g := streamFixture(t, 3000)
		c := csr.BuildFromAdjList(g.AdjList())
		root := t.TempDir()
		ref, got := filepath.Join(root, "ref"), filepath.Join(root, "got")
		wc := txn.NewFloat64WeightCodec()
		capt, err := snapshot.CaptureGraphWithWeightCodec[string, float64](g, c, nil, wc, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := snapshot.WriteCapture(ref, capt, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := snapshot.WriteSnapshotFullWithWeightCodecCtx[string, float64](context.Background(), got, c, g, wc); err != nil {
			t.Fatal(err)
		}
		requireSameTree(t, ref, got, []string{
			snapshot.CSRFile, snapshot.LabelsFile, snapshot.PropertiesFile,
			snapshot.MapperFile, snapshot.NodeIDsFile, snapshot.EdgeHandlesFile,
		})
	})

	t.Run("tombstones and a non-string key codec", func(t *testing.T) {
		t.Parallel()
		g := lpg.New[int64, int64](adjlist.Config{})
		for i := range int64(200) {
			if err := g.AddEdge(i, (i*3+1)%200, i); err != nil {
				t.Fatal(err)
			}
			if err := g.SetNodeProperty(i, "id", lpg.Int64Value(i)); err != nil {
				t.Fatal(err)
			}
			if err := g.SetNodeLabel(i, "N"); err != nil {
				t.Fatal(err)
			}
		}
		for i := int64(0); i < 200; i += 17 {
			if err := g.RemoveNode(i); err != nil {
				t.Fatal(err)
			}
		}
		c := csr.BuildFromAdjListLive(g.AdjList(), g.LiveNodeFilter())
		root := t.TempDir()
		ref, got := filepath.Join(root, "ref"), filepath.Join(root, "got")
		codec := txn.NewInt64Codec()
		capt, err := snapshot.CaptureGraph[int64, int64](g, c, codec, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := snapshot.WriteCapture(ref, capt, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := snapshot.WriteSnapshotFullWithMapperCodec[int64, int64](got, c, g, codec); err != nil {
			t.Fatal(err)
		}
		requireSameTree(t, ref, got, []string{snapshot.MapperFile, snapshot.NodeIDsFile, snapshot.TombstonesFile})
	})

	t.Run("empty registries", func(t *testing.T) {
		t.Parallel()
		g := lpg.New[string, int64](adjlist.Config{})
		if err := g.AddEdge("a", "b", 1); err != nil {
			t.Fatal(err)
		}
		c := csr.BuildFromAdjList(g.AdjList())
		root := t.TempDir()
		ref, got := filepath.Join(root, "ref"), filepath.Join(root, "got")
		capt, err := snapshot.CaptureGraph[string, int64](g, c, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := snapshot.WriteCapture(ref, capt, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := snapshot.WriteSnapshotFull[string, int64](got, c, g); err != nil {
			t.Fatal(err)
		}
		requireSameTree(t, ref, got, []string{snapshot.PropertiesFile, snapshot.LabelsFile})
	})

	// A filesystem whose files offer no positioned write takes the buffered
	// properties writer; its bytes must be the same.
	t.Run("backend without positioned writes", func(t *testing.T) {
		t.Parallel()
		g := streamFixture(t, 600)
		c := csr.BuildFromAdjList(g.AdjList())
		root := t.TempDir()
		ref, got := filepath.Join(root, "ref"), filepath.Join(root, "got")
		codec := txn.NewStringCodec()
		capt, err := snapshot.CaptureGraphWithWeightCodec[string, float64](g, c, codec, txn.NewFloat64WeightCodec(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := snapshot.WriteCapture(ref, capt, nil, nil); err != nil {
			t.Fatal(err)
		}
		// float64 weights have a fixed width, so the codec-less FS entry point
		// writes the same csr.bin.
		if err := snapshot.WriteSnapshotFullWithMapperCodecAndConstraintsFS[string, float64](plainFS{}, got, c, g, codec, nil); err != nil {
			t.Fatal(err)
		}
		requireSameTree(t, ref, got, []string{snapshot.PropertiesFile, snapshot.EdgeHandlesFile})
	})
}

// plainFS is the operating system behind a seam whose component files expose
// only [snapshot.File]: no WriteAt, Seek or Truncate.
type plainFS struct{}

// plainFile hides every method of *os.File but [snapshot.File]'s.
type plainFile struct{ snapshot.File }

func (plainFS) MkdirAll(dir string, perm fs.FileMode) error { return os.MkdirAll(dir, perm) }

func (plainFS) Create(path string) (snapshot.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // test temp dir
	if err != nil {
		return nil, err
	}
	return plainFile{f}, nil
}

func (plainFS) OpenComponent(path string) (snapshot.ReadFile, error) {
	return os.Open(path) //nolint:gosec // test temp dir
}

func (plainFS) Open(path string) (snapshot.ReadFile, error) {
	return os.Open(path) //nolint:gosec // test temp dir
}

func (plainFS) Rename(oldPath, newPath string) error  { return os.Rename(oldPath, newPath) }
func (plainFS) Remove(path string) error              { return os.Remove(path) }
func (plainFS) RemoveAll(path string) error           { return os.RemoveAll(path) }
func (plainFS) Stat(path string) (fs.FileInfo, error) { return os.Stat(path) }
func (plainFS) DirSync(string) error                  { return nil }
func (plainFS) ParentDirSync(string) error            { return nil }
