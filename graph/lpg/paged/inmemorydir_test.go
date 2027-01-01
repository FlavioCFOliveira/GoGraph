package paged_test

// inmemorydir_test.go — OpenInMemoryDir (sprint 382, task 3532, sprint
// decision 669): a bulk-built store opened in the in-memory mode serves its
// content, and the graph owns the directory — Close deletes it, and so does
// every failed open.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// bulkIntStore builds at dir a store of n int-keyed nodes 0..n-1 and the
// edges i -> i+1 of weight i, with the encoding of codec.Int64Weight.
func bulkIntStore(t *testing.T, dir string, n int) {
	t.Helper()
	keys, wc := codec.Int(), codec.Int64Weight()
	weight, err := record.DetectWeightEncoding[int64](wc, record.WeightCopyDefault)
	if err != nil {
		t.Fatalf("DetectWeightEncoding: %v", err)
	}
	in := &bulk.Input{
		Nodes: func(yield func(*bulk.Node, error) bool) {
			for i := range n {
				k, err := keys.Encode(nil, i)
				if !yield(&bulk.Node{Key: k}, err) {
					return
				}
			}
		},
		Rels: func(yield func(*bulk.Rel, error) bool) {
			for i := range n - 1 {
				w, err := wc.Encode(nil, int64(i))
				if !yield(&bulk.Rel{Type: paged.DefaultRelType, Weight: w, Src: uint64(i) + 1, Dst: uint64(i) + 2}, err) {
					return
				}
			}
		},
	}
	if _, err := bulk.Build(context.Background(), dir, in, bulk.BuildOptions{
		Codecs: pagefile.CodecNames{Key: "gograph/varint", Weight: "gograph/varint"},
		Weight: weight, MemoryBytes: 2 * bulk.MinBuildPageCacheBytes, PageCacheBytes: bulk.MinBuildPageCacheBytes,
	}); err != nil {
		t.Fatalf("bulk.Build: %v", err)
	}
}

// assertGone fails t when path still exists.
func assertGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s still exists after the graph released it (Lstat: %v)", path, err)
	}
}

func TestOpenInMemoryDirServesAndDeletesAtClose(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "store")
	bulkIntStore(t, dir, 4)
	g, err := paged.OpenInMemoryDir(ctx, dir, intConfig(), &paged.Options{PageCacheBytes: paged.MinPageCacheBytes})
	if err != nil {
		t.Fatalf("OpenInMemoryDir: %v", err)
	}
	order, err := g.Order(ctx)
	if err != nil || order != 4 {
		t.Fatalf("Order = %d, %v; want 4", order, err)
	}
	size, err := g.Size(ctx)
	if err != nil || size != 3 {
		t.Fatalf("Size = %d, %v; want 3", size, err)
	}
	if ok, err := g.HasEdge(ctx, 2, 3); err != nil || !ok {
		t.Fatalf("HasEdge(2, 3) = %t, %v; want true", ok, err)
	}
	// The store is writable, like any in-memory graph.
	if err := g.AddEdge(3, 0, 9); err != nil {
		t.Fatalf("AddEdge: %v", err)
	}
	if err := g.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertGone(t, dir)
}

func TestOpenInMemoryDirDeletesOnFailedOpen(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
		opts  *paged.Options
	}{
		{
			name:  "NotAStore",
			setup: func(t *testing.T, dir string) { mkdir(t, dir) },
		},
		{
			name:  "InvalidOptions",
			setup: func(t *testing.T, dir string) { bulkIntStore(t, dir, 2) },
			opts:  &paged.Options{PageSize: 4096},
		},
		{
			name:  "WeightCopyRefused",
			setup: func(t *testing.T, dir string) { bulkIntStore(t, dir, 2) },
			opts:  &paged.Options{WeightCopy: record.WeightCopyOn},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "store")
			c.setup(t, dir)
			g, err := paged.OpenInMemoryDir(t.Context(), dir, intConfig(), c.opts)
			if err == nil {
				_ = g.Close(context.Background()) // best effort: the open must have failed
				t.Fatal("OpenInMemoryDir succeeded, want an error")
			}
			assertGone(t, dir)
		})
	}
}

func TestOpenInMemoryDirRefusesEmptyDir(t *testing.T) {
	if _, err := paged.OpenInMemoryDir(t.Context(), "", intConfig(), nil); !errors.Is(err, paged.ErrInvalidConfig) {
		t.Fatalf("OpenInMemoryDir(\"\") = %v, want ErrInvalidConfig", err)
	}
}

func mkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
}
