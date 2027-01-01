package paged_test

// Tests of the index build's spill through the store's data filesystem
// (sprint 384 task 3641): on a store living on the simulated disk (created
// through the bulk builder's seam, task 3640) an index build whose sort
// spills creates nothing on the operating system, surfaces a full disk under
// its run files as an ENOSPC error leaving the store usable and the index
// absent, and a crash during the sort leaves no half-built index and no
// lasting run directory.
//
// Layer: short.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// spillNodes is the node count of the spill tests' store.
const spillNodes = 5000

// spillMarker is the path fragment of every run directory and run file.
var spillMarker = string(filepath.Separator) + ".index-build-"

// spillStoreOptions are the store options of the spill tests: integer keys,
// no weights.
func spillStoreOptions() store.Options[int, float64] {
	return store.Options[int, float64]{Codec: codec.Int()}
}

// Shared-budget headroom of the spill tests, above the page cache and the WAL
// buffer: spillExtra leaves the index build about 5 MiB of sort memory;
// spillTightExtra about 0.7 MiB, less than the 4.0625 MiB merge reservation
// the sort made before task 3727 whatever its run count.
const (
	spillExtra      = 5 << 20
	spillTightExtra = 1 << 20
)

// spillOptions are the engine options of the spill tests: the smallest page
// cache and WAL buffer, a shared budget extra bytes above them, and no
// background checkpoint.
func spillOptions(fsys pagefile.FS, walFS paged.WALFS, extra int64) *paged.Options {
	return &paged.Options{
		FS: fsys, WALFS: walFS,
		PageCacheBytes:     paged.MinPageCacheBytes,
		WALBufferBytes:     wal.MinBufferBytes,
		MemoryBudgetBytes:  paged.MinPageCacheBytes + wal.MinBufferBytes + extra,
		Streams:            4,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
	}
}

// openSpill opens the store in dir through fsys and walFS with the
// spillExtra budget; a cleanup closes it if the test has not (the close is
// idempotent).
func openSpill(t *testing.T, dir string, fsys pagefile.FS, walFS paged.WALFS) *store.Opened[int, float64] {
	t.Helper()
	return openSpillBudget(t, dir, fsys, walFS, spillExtra)
}

// openSpillBudget is openSpill with a shared budget extra bytes above the
// page cache and the WAL buffer.
func openSpillBudget(t *testing.T, dir string, fsys pagefile.FS, walFS paged.WALFS, extra int64) *store.Opened[int, float64] {
	t.Helper()
	o, err := store.OpenPagedCtx(t.Context(), dir, spillStoreOptions(), spillOptions(fsys, walFS, extra))
	if err != nil {
		t.Fatalf("store.OpenPagedCtx(%s): %v", dir, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = o.CloseCtx(ctx) // idempotent; a test that closes earlier reports its error
	})
	return o
}

// closeSpill closes o and fails t on error.
func closeSpill(t *testing.T, o *store.Opened[int, float64]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

// simRoot creates root on d with every ancestor's entry durable, so that a
// host crash keeps it.
func simRoot(t *testing.T, d *simdisk.Disk, root string) {
	t.Helper()
	if err := d.MkdirAll(root, 0); err != nil {
		t.Fatalf("simdisk MkdirAll %s: %v", root, err)
	}
	for p := root; filepath.Dir(p) != p && filepath.Dir(p) != "/"; p = filepath.Dir(p) {
		if err := d.DirSync(filepath.Dir(p)); err != nil {
			t.Fatalf("simdisk DirSync %s: %v", filepath.Dir(p), err)
		}
	}
}

// spillStore builds, through the bulk builder's filesystem seam, a store of
// spillNodes nodes labelled P with two string properties k and q on a fresh
// simulated disk, and returns the disk and the store directory. The strings
// are long enough that each property's index entries exceed 1.5 times the
// sort memory the spill options leave free, so every index build spills at
// least two runs (indexsort.go: the chunk is the free shared memory, at least
// sortMinChunkBytes = 64 KiB; the free memory of the populated store is at
// most the empty probe store's). The store directory's parent is a path
// absent from the operating system.
func spillStore(t *testing.T, env *testfw.Env) (*simdisk.Disk, string) {
	t.Helper()
	d := simdisk.NewDisk(env.Rand().Uint64(), 0)
	root := filepath.Join(env.TempDir(), "sim")
	simRoot(t, d, root)
	// The probe store is created by the open itself (bulk.Build through the
	// seams, task 3640).
	probe := openSpill(t, filepath.Join(root, "probe"), d.PageFS(), d.WALFS())
	pool := probe.Paged().SharedMemoryBudget().Pool()
	free := max(pool.Limit()-pool.Used(), 64<<10)
	closeSpill(t, probe)
	strLen := int(3*free/(2*spillNodes)) + 16
	if strLen > btree.MaxKeyBytes-64 {
		t.Fatalf("free sort memory %d bytes needs strings of %d bytes, beyond an index key", free, strLen)
	}
	r := env.Rand()
	values := make([][2]string, spillNodes)
	for i := range values {
		values[i] = [2]string{randString(r.Uint64, strLen), randString(r.Uint64, strLen)}
	}
	dir := filepath.Join(root, "store")
	in := &bulk.Input{Nodes: func(yield func(*bulk.Node, error) bool) {
		for _, v := range values {
			n := &bulk.Node{Labels: []string{"P"}, Props: []bulk.Property{
				{Key: "k", Value: lpg.StringValue(v[0])}, {Key: "q", Value: lpg.StringValue(v[1])},
			}}
			if !yield(n, nil) {
				return
			}
		}
	}}
	if _, err := bulk.Build(t.Context(), dir, in, bulk.BuildOptions{
		Codecs: pagefile.CodecNames{Key: "gograph/varint"},
		Weight: pagefile.WeightEncoding{Kind: pagefile.WeightNone},
		FS:     d.PageFS(), WALFS: d.WALFS(),
	}); err != nil {
		t.Fatalf("bulk.Build on simdisk: %v", err)
	}
	return d, dir
}

// randString returns n printable bytes drawn from next.
func randString(next func() uint64, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = 'a' + byte(next()%26)
	}
	return string(b)
}

// indexSpec is the btree index of P(prop).
func indexSpec(name, prop string) paged.IndexSpec {
	return paged.IndexSpec{Name: name, Token: "P", PropKey: prop, Entity: record.SchemaNodes, Kind: 2}
}

// schemaDef returns the committed definition named name.
func schemaDef(t *testing.T, pg *paged.Graph[int, float64], name string) (record.SchemaDef, bool) {
	t.Helper()
	for def, err := range pg.Components().Schema.All(t.Context()) {
		if err != nil {
			t.Fatalf("read schema: %v", err)
		}
		if def.Name == name {
			return def, true
		}
	}
	return record.SchemaDef{}, false
}

// indexEntries returns the entry count of the tree backing def.
func indexEntries(t *testing.T, pg *paged.Graph[int, float64], def record.SchemaDef) int {
	t.Helper()
	tree, err := pg.Components().Directory.Open(t.Context(), def.TreeID)
	if err != nil {
		t.Fatalf("open index tree %d: %v", def.TreeID, err)
	}
	cur := tree.Seek(t.Context(), nil, nil)
	defer cur.Close()
	n := 0
	for cur.Next() {
		n++
	}
	if err := cur.Err(); err != nil {
		t.Fatalf("scan index tree %d: %v", def.TreeID, err)
	}
	return n
}

// requireOnline requires the index name to be ONLINE with want entries.
func requireOnline(t *testing.T, pg *paged.Graph[int, float64], name string, want int) {
	t.Helper()
	def, ok := schemaDef(t, pg, name)
	if !ok || def.State != record.SchemaOnline {
		t.Fatalf("index %s: present %v, state %v; want ONLINE", name, ok, def.State)
	}
	if got := indexEntries(t, pg, def); got != want {
		t.Fatalf("index %s holds %d entries, want %d", name, got, want)
	}
}

// runDirs lists the run directories of the store in dir on d: they live in
// its data-file directory.
func runDirs(t *testing.T, d *simdisk.Disk, dir string) []string {
	t.Helper()
	pages := filepath.Join(dir, pagefile.PagesDir)
	names, err := d.PageFS().ReadDir(pages)
	if err != nil {
		t.Fatalf("ReadDir %s: %v", pages, err)
	}
	var out []string
	for _, n := range names {
		if strings.HasPrefix(n, ".index-build-") {
			out = append(out, n)
		}
	}
	return out
}

// requireOrder requires pg to hold want nodes.
func requireOrder(t *testing.T, pg *paged.Graph[int, float64], want uint64) {
	t.Helper()
	if n, err := pg.Order(t.Context()); err != nil || n != want {
		t.Fatalf("Order = %d (%v), want %d", n, err, want)
	}
}

// TestIndexSpillThroughFS: an index build on a simdisk store spills its runs
// through the store's filesystem — several runs are opened under
// .index-build-, nothing appears on the operating system, the run directory
// is gone afterwards — and the index holds every node.
func TestIndexSpillThroughFS(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	d, dir := spillStore(t, env)
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	var opens atomic.Int64
	c.FailOn(func(op faultfs.Op) error {
		if op.Kind == faultfs.KindOpen && strings.Contains(op.Path, spillMarker) {
			opens.Add(1)
		}
		return nil
	})
	o := openSpill(t, dir, c.PageFS(d.PageFS()), c.WALFS(d.WALFS()))
	pg := o.Paged()
	if _, err := pg.CreateIndex(t.Context(), indexSpec("p_k", "k")); err != nil {
		t.Fatalf("CreateIndex: %v", err)
	}
	// Each run is opened once to write and once to merge: at least two runs
	// make at least four opens.
	if n := opens.Load(); n < 4 {
		t.Fatalf("%d run-file opens through the store's filesystem, want at least 4 (2 runs)", n)
	}
	requireOnline(t, pg, "p_k", spillNodes)
	if left := runDirs(t, d, dir); len(left) != 0 {
		t.Fatalf("run directories left after the build: %v", left)
	}
	if _, err := os.Stat(filepath.Dir(dir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("os.Stat of the simulated store's parent = %v, want fs.ErrNotExist", err)
	}
	closeSpill(t, o)
	c.CheckClosed(t)
}

// TestIndexSpillTightBudget: a spilling index build succeeds under a shared
// budget that leaves it about 0.7 MiB (task 3727): the merge is sized to the
// memory the build holds, with smaller buffers or more passes, instead of a
// fixed (sortMaxFanIn+1)·sortIOBuffer reservation that the budget refused
// ("paged: index build memory: cypher: memory pool exhausted").
func TestIndexSpillTightBudget(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	d, dir := spillStore(t, env)
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	var opens atomic.Int64
	c.FailOn(func(op faultfs.Op) error {
		if op.Kind == faultfs.KindOpen && strings.Contains(op.Path, spillMarker) {
			opens.Add(1)
		}
		return nil
	})
	o := openSpillBudget(t, dir, c.PageFS(d.PageFS()), c.WALFS(d.WALFS()), spillTightExtra)
	pg := o.Paged()
	if _, err := pg.CreateIndex(t.Context(), indexSpec("p_k", "k")); err != nil {
		t.Fatalf("CreateIndex under a %d-byte headroom: %v", spillTightExtra, err)
	}
	// Non-vacuity: the build spilled (each run opened to write and to merge).
	if n := opens.Load(); n < 4 {
		t.Fatalf("%d run-file opens, want at least 4 (2 runs): the build did not spill", n)
	}
	requireOnline(t, pg, "p_k", spillNodes)
	if left := runDirs(t, d, dir); len(left) != 0 {
		t.Fatalf("run directories left after the build: %v", left)
	}
	closeSpill(t, o)
	c.CheckClosed(t)
}

// TestIndexSpillDiskFull: a disk that is full for the sort's run files fails
// the build with an ENOSPC error; the index is absent from the schema, the data
// unchanged, the store usable, and a later build succeeds.
//
// Only the run files meet the full disk. The WAL stops the store when it cannot
// grow (store.ErrDiskFull), by contract, and the background write-back forces
// it at any time: a quota over the whole store failed the test about once in
// 800 runs (rmp #3958). The WAL grows here in every run while the disk is full.
func TestIndexSpillDiskFull(t *testing.T) {
	env := testfw.Begin(t)
	env.Parallel()
	d, dir := spillStore(t, env)
	c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
	var pg *paged.Graph[int, float64]
	var armed, cleared atomic.Bool
	var refused atomic.Int64
	c.FailOn(func(op faultfs.Op) error {
		if !strings.Contains(op.Path, spillMarker) {
			return nil
		}
		switch {
		case op.Kind == faultfs.KindOpen && armed.CompareAndSwap(false, true):
			// The first run file is being opened: from here on it cannot grow.
			growWAL(t, pg)
		case op.Kind == faultfs.KindWrite && armed.Load() && !cleared.Load():
			refused.Add(1)
			return syscall.ENOSPC
		case op.Kind == faultfs.KindRemove && armed.Load():
			// The failed run is being removed: the fault has fired.
			cleared.Store(true)
		}
		return nil
	})
	o := openSpill(t, dir, c.PageFS(d.PageFS()), c.WALFS(d.WALFS()))
	pg = o.Paged()
	_, err := pg.CreateIndex(t.Context(), indexSpec("p_k", "k"))
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("CreateIndex under a full disk = %v, want an error wrapping syscall.ENOSPC", err)
	}
	if refused.Load() == 0 {
		t.Fatal("no write of a run file met the full disk")
	}
	if !cleared.Load() {
		t.Fatal("the disk stayed full: the failed run was not removed")
	}
	if def, ok := schemaDef(t, pg, "p_k"); ok {
		t.Fatalf("failed index left in the schema: %+v", def)
	}
	requireOrder(t, pg, spillNodes)
	if left := runDirs(t, d, dir); len(left) != 0 {
		t.Fatalf("run directories left after the failed build: %v", left)
	}
	err = pg.Update(t.Context(), func(tx *paged.Tx[int, float64]) error {
		_, err := tx.CreateNode(t.Context(), []string{"P"}, []paged.Property{{Key: "k", Value: lpg.StringValue("after")}})
		return err
	})
	if err != nil {
		t.Fatalf("write after the failed build: %v", err)
	}
	requireOrder(t, pg, spillNodes+1)
	if _, err := pg.CreateIndex(t.Context(), indexSpec("p_k", "k")); err != nil {
		t.Fatalf("CreateIndex after the failed build: %v", err)
	}
	requireOnline(t, pg, "p_k", spillNodes+1)
	closeSpill(t, o)
	c.CheckClosed(t)
}

// growWAL makes the WAL file of pg grow: it logs the write of a node and its
// rollback, and forces the WAL.
func growWAL(t *testing.T, pg *paged.Graph[int, float64]) {
	t.Helper()
	w := pg.Components().WAL
	before := w.DurablePos()
	tx, err := pg.Begin(t.Context())
	if err != nil {
		t.Errorf("begin while the sort's disk is full: %v", err)
		return
	}
	if _, err := tx.CreateNode(t.Context(), nil, nil); err != nil {
		t.Errorf("write while the sort's disk is full: %v", err)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Errorf("rollback while the sort's disk is full: %v", err)
	}
	if err := w.Sync(); err != nil {
		t.Errorf("force the WAL while the sort's disk is full: %v", err)
	}
	if after := w.DurablePos(); after <= before {
		t.Errorf("the WAL did not grow: durable to %d, before %d", after, before)
	}
}

// TestIndexSpillCrash: a crash while the sort creates its second run, of the
// host or of the process, leaves after the reopen no half-built index: the
// definition, committed before the build, is dropped by the reopen (rmp
// #3752), or was completed ONLINE before the crash took effect. A run directory the crash left behind is removed by the next
// spilling build (indexsort.go), which leaves none of its own.
func TestIndexSpillCrash(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, tc := range []struct {
		name  string
		crash func(d *simdisk.Disk)
	}{
		{"host", (*simdisk.Disk).CrashHost},
		{"process", (*simdisk.Disk).CrashProcess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			env.Parallel()
			d, dir := spillStore(t, env)
			c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
			var opens atomic.Int64
			c.FailOn(func(op faultfs.Op) error {
				if op.Kind == faultfs.KindOpen && strings.Contains(op.Path, spillMarker) && opens.Add(1) == 2 {
					tc.crash(d)
				}
				return nil
			})
			o := openSpill(t, dir, c.PageFS(d.PageFS()), c.WALFS(d.WALFS()))
			if _, err := o.Paged().CreateIndex(t.Context(), indexSpec("p_k", "k")); err == nil {
				t.Fatal("CreateIndex across a crash succeeded")
			}
			if opens.Load() < 2 {
				t.Fatalf("the crash never fired: %d run-file opens", opens.Load())
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			_ = o.CloseCtx(ctx) // the store died with the crash; its close reports the dead disk
			cancel()

			left := len(runDirs(t, d, dir))
			if tc.name == "process" && left == 0 {
				t.Fatal("a process crash during the sort left no run directory: the leftover case is not exercised")
			}
			o2 := openSpill(t, dir, d.PageFS(), d.WALFS())
			pg := o2.Paged()
			requireOrder(t, pg, spillNodes)
			awaitSettled(t, pg, "p_k")
			if def, ok := schemaDef(t, pg, "p_k"); ok {
				if def.State != record.SchemaOnline {
					t.Fatalf("index p_k after the reopen: state %v, want ONLINE or absent", def.State)
				}
				requireOnline(t, pg, "p_k", spillNodes)
			}
			if _, err := pg.CreateIndex(t.Context(), indexSpec("p_q", "q")); err != nil {
				t.Fatalf("CreateIndex after the reopen: %v", err)
			}
			requireOnline(t, pg, "p_q", spillNodes)
			if after := runDirs(t, d, dir); len(after) != 0 {
				t.Fatalf("run directories after the next spilling build: %v (%d before it)", after, left)
			}
			closeSpill(t, o2)
		})
	}
}

// awaitSettled waits until the definition name is no longer POPULATING; the
// store open drops it before it returns (rmp #3752), so the first check
// settles.
func awaitSettled(t *testing.T, pg *paged.Graph[int, float64], name string) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		def, ok := schemaDef(t, pg, name)
		if !ok || def.State != record.SchemaPopulating {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("index %s still POPULATING a minute after the reopen", name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
