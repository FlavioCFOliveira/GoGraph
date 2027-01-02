package bulk_test

// Tests of the build's filesystem seam (sprint 384 task 3640): a build
// through BuildOptions.FS and BuildOptions.WALFS lives entirely on the
// simulated disk and opens there, durable across a host crash; a full disk
// surfaces as ENOSPC and leaves no store; an FS without pagefile.DirFS is
// refused before any operation reaches it.
//
// Layer: short.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// seamInput is a random build input and its counts.
type seamInput struct {
	nodes []bulk.Node
	rels  []bulk.Rel
}

// input returns a fresh stream over the input.
func (s *seamInput) input() *bulk.Input {
	return &bulk.Input{
		Nodes: func(yield func(*bulk.Node, error) bool) {
			for i := range s.nodes {
				if !yield(&s.nodes[i], nil) {
					return
				}
			}
		},
		Rels: func(yield func(*bulk.Rel, error) bool) {
			for i := range s.rels {
				if !yield(&s.rels[i], nil) {
					return
				}
			}
		},
	}
}

// randomSeamInput draws nodes with one or two labels, an integer property
// and sometimes a long string (an out-of-line value), and relationships
// between random endpoints, self-loops and parallel relationships included.
func randomSeamInput(env *testfw.Env) *seamInput {
	r := env.Rand()
	s := &seamInput{}
	n := testfw.IntBetween(r, 1, 400)
	for i := range n {
		node := bulk.Node{Labels: []string{"A"}, Props: []bulk.Property{{Key: "i", Value: lpg.Int64Value(int64(i))}}}
		if r.IntN(3) == 0 {
			node.Labels = append(node.Labels, "B")
		}
		if r.IntN(8) == 0 {
			node.Props = append(node.Props, bulk.Property{Key: "s", Value: lpg.StringValue(strings.Repeat("x", testfw.IntBetween(r, 100, 3000)))})
		}
		s.nodes = append(s.nodes, node)
	}
	for range testfw.IntBetween(r, 0, 2*n) {
		s.rels = append(s.rels, bulk.Rel{Type: "R", Src: 1 + r.Uint64N(uint64(n)), Dst: 1 + r.Uint64N(uint64(n))})
	}
	return s
}

// seamBuildOptions are the build options of the seam tests over fsys and
// walFS: no weights, the creation path's small budget.
func seamBuildOptions(fsys pagefile.FS, walFS paged.WALFS) bulk.BuildOptions {
	return bulk.BuildOptions{
		Codecs:         pagefile.CodecNames{Key: "gograph/string-u32"},
		Weight:         pagefile.WeightEncoding{Kind: pagefile.WeightNone},
		MemoryBytes:    2 * bulk.MinBuildPageCacheBytes,
		PageCacheBytes: bulk.MinBuildPageCacheBytes,
		FS:             fsys,
		WALFS:          walFS,
	}
}

// seamDisk returns a fresh simulated disk and a store directory on it whose
// parent exists, durably, and is absent from the operating system.
func seamDisk(t *testing.T, env *testfw.Env) (*simdisk.Disk, string) {
	t.Helper()
	d := simdisk.NewDisk(env.Rand().Uint64(), 0)
	root := filepath.Join(env.TempDir(), "sim")
	if err := d.MkdirAll(root, 0); err != nil {
		t.Fatalf("simdisk MkdirAll %s: %v", root, err)
	}
	for p := root; filepath.Dir(p) != p && filepath.Dir(p) != "/"; p = filepath.Dir(p) {
		if err := d.DirSync(filepath.Dir(p)); err != nil {
			t.Fatalf("simdisk DirSync %s: %v", filepath.Dir(p), err)
		}
	}
	return d, filepath.Join(root, "store")
}

// openSeam opens the store in dir through fsys and walFS.
func openSeam(ctx context.Context, dir string, fsys pagefile.FS, walFS paged.WALFS) (*store.Opened[string, float64], error) {
	popts := pagedTestOptions()
	popts.FS, popts.WALFS = fsys, walFS
	return store.OpenPagedCtx(ctx, dir, store.Options[string, float64]{Codec: txn.NewStringCodec()}, popts)
}

// requireCounts requires o to hold exactly the nodes and relationships of
// in, and closes it.
func requireCounts(t *testing.T, o *store.Opened[string, float64], in *seamInput) {
	t.Helper()
	pg := o.Paged()
	if n, err := pg.Order(t.Context()); err != nil || n != uint64(len(in.nodes)) {
		t.Fatalf("Order = %d (%v), want %d", n, err, len(in.nodes))
	}
	if n, err := pg.Size(t.Context()); err != nil || n != uint64(len(in.rels)) {
		t.Fatalf("Size = %d (%v), want %d", n, err, len(in.rels))
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

// TestBuildOnSimulatedDisk: a build through the seams leaves nothing on the
// operating system, and the store opens through the same seams with every
// node and relationship, before and after a host crash.
func TestBuildOnSimulatedDisk(t *testing.T) {
	env := testfw.Begin(t)
	d, dir := seamDisk(t, env)
	in := randomSeamInput(env)
	stats, err := bulk.Build(t.Context(), dir, in.input(), seamBuildOptions(d.PageFS(), d.WALFS()))
	if err != nil {
		t.Fatalf("Build on simdisk: %v", err)
	}
	if stats.Nodes != uint64(len(in.nodes)) || stats.Rels != uint64(len(in.rels)) {
		t.Fatalf("stats %+v, want %d nodes and %d relationships", stats, len(in.nodes), len(in.rels))
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("os.Stat(%s) = %v, want fs.ErrNotExist", dir, err)
	}
	if ok, err := pathOnDisk(d, filepath.Join(dir, bulk.StagingDirName)); err != nil || ok {
		t.Fatalf("staging directory on the disk after the build: %v (%v)", ok, err)
	}
	o, err := openSeam(t.Context(), dir, d.PageFS(), d.WALFS())
	if err != nil {
		t.Fatalf("store.OpenPagedCtx on simdisk: %v", err)
	}
	requireCounts(t, o, in)
	// Everything the build acknowledged is durable on the simulated disk.
	d.CrashHost()
	o, err = openSeam(t.Context(), dir, d.PageFS(), d.WALFS())
	if err != nil {
		t.Fatalf("store.OpenPagedCtx after a host crash: %v", err)
	}
	requireCounts(t, o, in)
}

// pathOnDisk reports whether path exists on d.
func pathOnDisk(d *simdisk.Disk, path string) (bool, error) {
	names, err := d.PageFS().ReadDir(filepath.Dir(path))
	if err != nil {
		return false, err
	}
	for _, n := range names {
		if n == filepath.Base(path) {
			return true, nil
		}
	}
	return false, nil
}

// TestBuildDiskFull: a quota the build exceeds fails it with ENOSPC (or
// store.ErrDiskFull); the target it created is removed, no committed store
// remains and no handle stays open.
func TestBuildDiskFull(t *testing.T) {
	env := testfw.Begin(t)
	d, dir := seamDisk(t, env)
	in := randomSeamInput(env)
	// A reference build of the same input measures the peak usage; the
	// quota falls anywhere below it, so the build fails at any of its steps.
	ref, refDir := seamDisk(t, env)
	c0 := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	if _, err := bulk.Build(t.Context(), refDir, in.input(), seamBuildOptions(c0.PageFS(ref.PageFS()), c0.WALFS(ref.WALFS()))); err != nil {
		t.Fatalf("reference Build: %v", err)
	}
	// The log writes up to 64 KiB of zeros ahead of its last frame and does without them on a full
	// disk (store/wal/fill.go), so a quota that only they exceed fails nothing.
	peak := c0.PeakBytes() - 64<<10
	quota := 1 + env.Rand().Int64N(peak-1)
	env.AddNote("quota=" + strconv.FormatInt(quota, 10) + "/" + strconv.FormatInt(peak, 10))
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork(), DiskQuota: quota})
	_, err := bulk.Build(t.Context(), dir, in.input(), seamBuildOptions(c.PageFS(d.PageFS()), c.WALFS(d.WALFS())))
	if !errors.Is(err, syscall.ENOSPC) && !errors.Is(err, store.ErrDiskFull) {
		t.Fatalf("Build under a %d-byte quota = %v, want ENOSPC or store.ErrDiskFull", quota, err)
	}
	if _, err := d.PageFS().ReadDir(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadDir of the target after the failed build = %v, want fs.ErrNotExist", err)
	}
	if _, ok, err := wal.ReadControlFS(d.LogFS(), filepath.Join(dir, "wal")); err != nil || ok {
		t.Fatalf("WAL control file after the failed build: present %v (%v)", ok, err)
	}
	c.CheckClosed(t)
}

// countingFS is a pagefile.FS without pagefile.DirFS that counts every call.
type countingFS struct {
	inner pagefile.FS
	calls *atomic.Int64
}

func (f countingFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	f.calls.Add(1)
	return f.inner.OpenFile(path, flag, mode)
}

func (f countingFS) Remove(path string) error { f.calls.Add(1); return f.inner.Remove(path) }

func (f countingFS) Rename(oldPath, newPath string) error {
	f.calls.Add(1)
	return f.inner.Rename(oldPath, newPath)
}

func (f countingFS) SyncDir(dir string) error { f.calls.Add(1); return f.inner.SyncDir(dir) }

func (f countingFS) MkdirAll(dir string) error { f.calls.Add(1); return f.inner.MkdirAll(dir) }

// TestBuildRefusesFSWithoutDirFS: an injected FS without pagefile.DirFS is
// refused with ErrInvalidInput naming the interface, before any operation
// reaches it or the WAL filesystem.
func TestBuildRefusesFSWithoutDirFS(t *testing.T) {
	env := testfw.Begin(t)
	d, dir := seamDisk(t, env)
	var calls atomic.Int64
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	in := randomSeamInput(env)
	_, err := bulk.Build(t.Context(), dir, in.input(), seamBuildOptions(countingFS{inner: d.PageFS(), calls: &calls}, c.WALFS(d.WALFS())))
	if !errors.Is(err, bulk.ErrInvalidInput) || !strings.Contains(err.Error(), "pagefile.DirFS") {
		t.Fatalf("Build = %v, want ErrInvalidInput naming pagefile.DirFS", err)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("%d operations reached the refused FS, want 0", n)
	}
	for k := faultfs.KindOpen; k <= faultfs.KindReadDir; k++ {
		if n := c.Count(k); n != 0 {
			t.Fatalf("%d %v operations reached the WAL filesystem, want 0", n, k)
		}
	}
}
