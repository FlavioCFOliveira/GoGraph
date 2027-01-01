package faultfs_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

type storeGraph = paged.Graph[string, float64]

// createStore lays a committed, empty, unweighted paged store named name in
// the backend's directory and returns its path. The store is created by the
// production creation path (bulk.Build), which has no filesystem seam: on
// simdisk it is built on the OS and copied onto the disk, every byte synced
// and every name dir-synced, as creation leaves them (storage format §3.2).
func createStore(t *testing.T, env *testfw.Env, b backend, name string) string {
	t.Helper()
	in := &bulk.Input{Nodes: func(func(*bulk.Node, error) bool) {}}
	opts := bulk.BuildOptions{
		Codecs:         pagefile.CodecNames{Key: "gograph/string-u32"},
		Weight:         pagefile.WeightEncoding{Kind: pagefile.WeightNone},
		MemoryBytes:    2 * bulk.MinBuildPageCacheBytes,
		PageCacheBytes: bulk.MinBuildPageCacheBytes,
	}
	dst := b.path(name)
	src := dst
	if b.disk != nil {
		src = filepath.Join(env.TempDir(), name)
	}
	if _, err := bulk.Build(t.Context(), src, in, opts); err != nil {
		t.Fatalf("bulk.Build: %v", err)
	}
	if b.disk == nil {
		return dst
	}
	dirs := []string{b.dir}
	err := filepath.WalkDir(src, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := path.Join(dst, filepath.ToSlash(rel))
		if e.IsDir() {
			dirs = append(dirs, target)
			return b.disk.MkdirAll(target, 0)
		}
		data, err := os.ReadFile(p) //nolint:gosec // G304: the path comes from walking the test's own build directory
		if err != nil {
			return err
		}
		b.writeFile(t, target, data)
		return nil
	})
	if err != nil {
		t.Fatalf("copy the store onto simdisk: %v", err)
	}
	for _, d := range dirs {
		if err := b.disk.DirSync(d); err != nil {
			t.Fatalf("DirSync %s: %v", d, err)
		}
	}
	return dst
}

// openStore opens the paged store in dir through the production assembly over
// the two filesystems.
func openStore(ctx context.Context, dir string, p pagefile.FS, w faultfs.WALBackend) (*storeGraph, error) {
	c, err := paged.Assemble(ctx, dir, &paged.Options{
		FS:                 p,
		WALFS:              w,
		PageCacheBytes:     4 << 20,
		Streams:            4,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
		Label:              "faultfs",
	})
	if err != nil {
		return nil, err
	}
	if err := c.Start(ctx); err != nil {
		return nil, errors.Join(err, c.Close(ctx))
	}
	g, err := paged.New(c, paged.Config[string, float64]{Codec: txn.NewStringCodec(), Weightless: true})
	if err != nil {
		return nil, errors.Join(err, c.Close(ctx))
	}
	return g, nil
}

func closeStore(g *storeGraph) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return g.Close(ctx)
}

// load commits one transaction creating a node per key, with a pad-byte
// string property when pad > 0.
func load(ctx context.Context, g *storeGraph, keys []string, pad int) error {
	return g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		for i, k := range keys {
			props := []paged.Property{{Key: "v", Value: lpg.Int64Value(int64(i))}}
			if pad > 0 {
				props = append(props, paged.Property{Key: "pad", Value: lpg.StringValue(strings.Repeat("p", pad))})
			}
			if _, _, err := tx.CreateKeyedNode(ctx, k, []string{"L"}, props); err != nil {
				return err
			}
		}
		return nil
	})
}

// readBack returns the store's node count and which keys it holds.
func readBack(ctx context.Context, g *storeGraph, keys []string) (uint64, []bool, error) {
	order, err := g.Order(ctx)
	if err != nil {
		return 0, nil, err
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	found := make([]bool, len(keys))
	for i, k := range keys {
		if _, found[i], err = tx.NodeID(ctx, k); err != nil {
			return 0, nil, errors.Join(err, tx.Rollback(ctx))
		}
	}
	return order, found, tx.Rollback(ctx)
}

type storeRun struct {
	order    uint64
	found    []bool
	firstErr string
}

// cycle opens the store, loads keys, closes, reopens, reads back and closes.
func cycle(ctx context.Context, dir string, p pagefile.FS, w faultfs.WALBackend, keys []string) storeRun {
	fail := func(stage string, err error) storeRun { return storeRun{firstErr: stage + ": " + err.Error()} }
	g, err := openStore(ctx, dir, p, w)
	if err != nil {
		return fail("open", err)
	}
	if err := load(ctx, g, keys, 0); err != nil {
		return fail("load", errors.Join(err, closeStore(g)))
	}
	if err := closeStore(g); err != nil {
		return fail("close", err)
	}
	if g, err = openStore(ctx, dir, p, w); err != nil {
		return fail("reopen", err)
	}
	order, found, err := readBack(ctx, g, keys)
	if err != nil {
		return fail("read", errors.Join(err, closeStore(g)))
	}
	if err := closeStore(g); err != nil {
		return fail("final close", err)
	}
	return storeRun{order: order, found: found}
}

func randomKeys(env *testfw.Env) []string {
	keys := make([]string, testfw.IntBetween(env.Rand(), 5, 40))
	for i := range keys {
		keys[i] = fmt.Sprintf("k%d-%x", i, env.Rand().Uint32())
	}
	return keys
}

// TestStoreTransparent: a store opened through wrappers with no fault
// configured behaves as one opened directly — same results, same errors —
// while the wrappers saw its I/O, it leaves no handle open after Close, and
// it never rewrites a sealed page 0.
func TestStoreTransparent(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		ctx := t.Context()
		keys := randomKeys(env)
		direct := cycle(ctx, createStore(t, env, b, "direct"), b.page, b.wal, keys)
		conf := cfg(env)
		conf.CheckPageZero = true
		c := faultfs.NewController(conf)
		wrapped := cycle(ctx, createStore(t, env, b, "wrapped"), c.PageFS(b.page), c.WALFS(b.wal), keys)
		if direct.firstErr != "" || wrapped.firstErr != "" {
			t.Fatalf("errors differ or are unexpected: direct %q, wrapped %q", direct.firstErr, wrapped.firstErr)
		}
		if direct.order != wrapped.order || !slices.Equal(direct.found, wrapped.found) {
			t.Fatalf("direct store: order %d found %v; wrapped store: order %d found %v", direct.order, direct.found, wrapped.order, wrapped.found)
		}
		if direct.order != uint64(len(keys)) || slices.Contains(direct.found, false) {
			t.Fatalf("store holds %d nodes, found %v, want all %d keys", direct.order, direct.found, len(keys))
		}
		for _, k := range []faultfs.Kind{faultfs.KindOpen, faultfs.KindRead, faultfs.KindWrite, faultfs.KindSync, faultfs.KindClose} {
			if c.Count(k) == 0 {
				t.Fatalf("the wrappers saw no %s operation of the store", k)
			}
		}
		if inj := c.Injected(); len(inj) != 0 {
			t.Fatalf("a no-fault configuration injected %v", inj)
		}
		c.CheckClosed(t)
	})
}

// TestStoreConsumers shows the store, as consumer, detecting each fault class
// injected through the wrappers.
func TestStoreConsumers(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		ctx := t.Context()
		t.Run("tracking", func(t *testing.T) {
			c := faultfs.NewController(cfg(env))
			g, err := openStore(ctx, createStore(t, env, b, "track"), c.PageFS(b.page), c.WALFS(b.wal))
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			// Six data files and at least the WAL segment.
			if got := len(c.OpenHandles()); got < 7 {
				_ = closeStore(g) // the count is the failure
				t.Fatalf("%d handles open while the store is open, want at least 7", got)
			}
			if err := closeStore(g); err != nil {
				t.Fatalf("close: %v", err)
			}
			c.CheckClosed(t)
		})
		t.Run("wal-sync-fault", func(t *testing.T) {
			c := faultfs.NewController(cfg(env))
			g, err := openStore(ctx, createStore(t, env, b, "syncfault"), c.PageFS(b.page), c.WALFS(b.wal))
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			c.AddRule(faultfs.Rule{Ops: faultfs.KindsOf(faultfs.KindSync), Err: syscall.EIO, Path: func(p string) bool { return strings.Contains(p, "wal.d") }})
			err = load(ctx, g, randomKeys(env), 0)
			cerr := closeStore(g)
			requireInjected(t, "commit over a failing WAL fsync", err, syscall.EIO)
			t.Logf("close after the failed commit: %v", cerr)
			c.CheckClosed(t)
		})
		t.Run("disk-full", func(t *testing.T) {
			c := faultfs.NewController(cfg(env))
			g, err := openStore(ctx, createStore(t, env, b, "full"), c.PageFS(b.page), c.WALFS(b.wal))
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			c.SetDiskQuota(c.UsedBytes() + 64<<10)
			err = load(ctx, g, randomKeys(env)[:5], 0)
			if err == nil {
				err = load(ctx, g, keysN("big", 200), 1000)
			}
			cerr := closeStore(g)
			requireInjected(t, "commit beyond the disk quota", err, syscall.ENOSPC)
			t.Logf("close on a full disk: %v", cerr)
			c.CheckClosed(t)
		})
		t.Run("handle-limit", func(t *testing.T) {
			conf := cfg(env)
			conf.HandleLimit = 3
			c := faultfs.NewController(conf)
			g, err := openStore(ctx, createStore(t, env, b, "limit"), c.PageFS(b.page), c.WALFS(b.wal))
			if err == nil {
				_ = closeStore(g) // the successful open is the failure
				t.Fatal("the store opened with 3 handles available")
			}
			requireInjected(t, "open under a handle limit of 3", err, syscall.EMFILE)
			c.CheckClosed(t)
		})
		t.Run("flip-on-read", func(t *testing.T) {
			c := faultfs.NewController(cfg(env))
			dir := createStore(t, env, b, "flip")
			c.FlipOnRead(filepath.Join(dir, pagefile.PagesDir, "nodes.bin"))
			g, err := openStore(ctx, dir, c.PageFS(b.page), c.WALFS(b.wal))
			if len(c.Flips()) != 1 {
				t.Fatalf("%d flips, want 1", len(c.Flips()))
			}
			if err == nil {
				_ = closeStore(g) // the successful open is the failure
				t.Fatalf("the store opened although a read of nodes.bin was flipped at %+v", c.Flips()[0])
			}
			t.Logf("open refused the flipped read %+v: %v", c.Flips()[0], err)
			c.CheckClosed(t)
		})
	})
}

func keysN(prefix string, n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprint(prefix, i)
	}
	return keys
}

// TestStoreExtrasTolerance determines whether the store tolerates an unknown
// entry (Lucene ExtrasFS extra0) in its root, in pages/ and in the WAL
// segment directory wal.d/: the store opens, commits, closes, reopens with
// every key, and leaves the entry in place.
func TestStoreExtrasTolerance(t *testing.T) {
	testfw.Begin(t)
	eachBackend(t, func(t *testing.T, env *testfw.Env, b backend) {
		ctx := t.Context()
		for _, sub := range []string{"", pagefile.PagesDir, "wal.d"} {
			name := "extras-" + strings.ReplaceAll(sub, ".", "")
			dir := createStore(t, env, b, name)
			target := dir
			if sub != "" {
				target = filepath.Join(dir, sub)
			}
			conf := cfg(env)
			conf.Extras = func(d string) bool { return d == target }
			c := faultfs.NewController(conf)
			p, w := c.PageFS(b.page), c.WALFS(b.wal)
			if err := p.MkdirAll(target); err != nil {
				t.Fatalf("MkdirAll %s: %v", target, err)
			}
			if !slices.Contains(b.names(t, target), "extra0") {
				t.Fatalf("%s has no extra0", target)
			}
			keys := randomKeys(env)
			run := cycle(ctx, dir, p, w, keys)
			if run.firstErr != "" || run.order != uint64(len(keys)) || slices.Contains(run.found, false) {
				t.Fatalf("store with extra0 in %q/: %+v, want all %d keys", sub, run, len(keys))
			}
			if !slices.Contains(b.names(t, target), "extra0") {
				t.Fatalf("the store removed extra0 from %q/", sub)
			}
			t.Logf("store tolerates extra0 in %q/", sub)
			c.CheckClosed(t)
		}
	})
}
