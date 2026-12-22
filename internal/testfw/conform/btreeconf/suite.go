package btreeconf

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Bounds of the suite.
const (
	// maxCacheBytes caps the drawn page cache (256 pages), so every tree of a
	// row outgrows it.
	maxCacheBytes = 256 * pagefile.PageSize
	// userTrees is the number of user trees each row's store creates.
	userTrees = 4
	// closeTimeout bounds the close of a crashed or abandoned store.
	closeTimeout = 2 * time.Minute
)

// Deps are the page-level services of one open paged store from which a
// Factory builds the trees: the configuration of index.bin's Directory, that
// of dense.bin's Forest, and the store's dense sub-tree shape.
type Deps struct {
	// Index configures the Directory: its Alloc is index.bin's allocator.
	Index btree.Config
	// Dense configures the Forest: its Alloc is dense.bin's allocator.
	Dense btree.Config
	// Sub is the store's dense sub-tree shape (btree.DenseDescriptor of its
	// weight-copy option).
	Sub btree.Descriptor
}

// Trees are the trees under test, built by a Factory.
type Trees struct {
	Directory *btree.Directory
	Forest    *btree.Forest
}

// Factory builds the trees under test over deps. It is called once per open
// of a row's store, on the subtest's goroutine.
type Factory func(t *testing.T, deps *Deps) (*Trees, error)

// row is one contract test. A row with awaitsFix is gated by
// testfw.AwaitsFix: it reproduces an open defect.
type row struct {
	name      string
	fn        func(t *testing.T, w *world)
	awaitsFix string
}

// rows lists every contract test, in run order.
func rows() []row {
	rs := make([]row, 0, len(layouts)*(len(shapes)+4)+6)
	for _, l := range layouts {
		for _, sh := range shapes {
			rs = append(rs, row{name: "model/" + l.String() + "/" + sh.String(), fn: func(t *testing.T, w *world) { runModel(t, w, l, sh) }})
		}
	}
	for _, l := range layouts {
		rs = append(rs,
			row{name: "boundaries/" + l.String(), fn: func(t *testing.T, w *world) { runBoundaries(t, w, l) }},
			row{name: "cursor/" + l.String(), fn: func(t *testing.T, w *world) { runCursor(t, w, l) }},
			row{name: "unique/" + l.String(), fn: func(t *testing.T, w *world) { runUnique(t, w, l) }})
	}
	rs = append(rs,
		row{name: "empty-key", fn: runEmptyKey, awaitsFix: "rmp #3741: btree stores a 0-byte SLOTTED key, storecheck level 2 refuses it"},
		row{name: "reclaim", fn: runReclaim},
		row{name: "reopen", fn: runReopen},
		row{name: "crash/host", fn: func(t *testing.T, w *world) { runCrash(t, w, crashHost) }},
		row{name: "crash/host-after-checkpoint", fn: func(t *testing.T, w *world) { runCrash(t, w, crashHostAfterCheckpoint) }},
		row{name: "crash/process", fn: func(t *testing.T, w *world) { runCrash(t, w, crashProcess) }})
	for _, l := range layouts {
		rs = append(rs, row{name: "concurrent/" + l.String(), fn: func(t *testing.T, w *world) { runConcurrent(t, w, l) }})
	}
	return rs
}

// Run runs the B+tree contract rows over the trees newTrees builds. It must
// be called on the test goroutine.
func Run(t *testing.T, newTrees Factory) {
	t.Helper()
	for _, r := range rows() {
		t.Run(r.name, func(t *testing.T) {
			env := testfw.Begin(t)
			if r.awaitsFix != "" {
				testfw.AwaitsFix(t, r.awaitsFix)
			}
			w := newWorld(t, env, newTrees)
			r.fn(t, w)
			w.finish()
		})
	}
}

// world is one row's paged store on a simulated disk, the trees the Factory
// built over it, and the user tree ids the store created.
type world struct {
	t        *testing.T
	env      *testfw.Env
	newTrees Factory
	disk     *simdisk.Disk
	dir      string
	sopts    store.Options[string, int64]
	popts    paged.Options
	o        *store.Opened[string, int64]
	trees    *Trees
	ids      []uint32
	sysMain  []byte
}

// newWorld opens a fresh store with drawn options, builds the trees and
// creates the user trees.
func newWorld(t *testing.T, env *testfw.Env, newTrees Factory) *world {
	t.Helper()
	r := env.Rand()
	w := &world{t: t, env: env, newTrees: newTrees, sysMain: wal.AppendSysMain(nil, wal.SysStatsPut, nil)}
	w.disk = simdisk.NewDisk(r.Uint64(), 0)
	parent := env.TempDir()
	w.dir = filepath.Join(parent, "store")
	if err := w.disk.MkdirAll(parent, 0); err != nil {
		t.Fatalf("simdisk MkdirAll %s: %v", parent, err)
	}
	for p := parent; filepath.Dir(p) != p; p = filepath.Dir(p) {
		if err := w.disk.DirSync(filepath.Dir(p)); err != nil {
			t.Fatalf("simdisk DirSync %s: %v", filepath.Dir(p), err)
		}
	}
	w.popts, _ = engcfg.New(t, env).Paged()
	capCache(r, &w.popts)
	env.AddNote(fmt.Sprintf("btreeconf{pagecache=%d evictreserve=%d}", w.popts.PageCacheBytes, w.popts.EvictionReserve))
	w.sopts = store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()}
	t.Cleanup(w.release)
	w.open()
	w.createUserTrees()
	return w
}

// capCache keeps the drawn page cache within [paged.MinPageCacheBytes,
// maxCacheBytes], drawing a size in that range when the draw lies outside
// it, and keeps the eviction reserve within the smaller cache's bound.
func capCache(r interface{ IntN(int) int }, o *paged.Options) {
	if o.PageCacheBytes < paged.MinPageCacheBytes || o.PageCacheBytes > maxCacheBytes {
		lo, hi := int(paged.MinPageCacheBytes/pagefile.PageSize), int(maxCacheBytes/pagefile.PageSize)
		o.PageCacheBytes = int64(lo+r.IntN(hi-lo+1)) * pagefile.PageSize
	}
	if frames := int(o.PageCacheBytes / pagefile.PageSize); o.EvictionReserve > max(1, frames/2) {
		o.EvictionReserve = max(1, frames/2)
	}
}

// ctx returns the row's context, cancelled when the row ends; the test
// binary's -timeout bounds a hang.
func (w *world) ctx() context.Context { return w.t.Context() }

// open opens the store on the disk's current incarnation and builds the trees.
func (w *world) open() {
	t := w.t
	t.Helper()
	popts := w.popts
	popts.FS, popts.WALFS = w.disk.PageFS(), w.disk.WALFS()
	o, err := store.OpenPagedCtx(w.ctx(), w.dir, w.sopts, &popts)
	if err != nil {
		t.Fatalf("open store %s: %v", w.dir, err)
	}
	w.o = o
	c := o.Paged().Components()
	sub := c.Forest.Subtree(0)
	base := btree.Config{Pager: c.Pager, Arena: c.Arena, Frames: c.Frames, Logger: c.Logger, WAL: c.WAL, Reclaim: c.Reclaimer}
	deps := Deps{Index: base, Dense: base, Sub: sub.Descriptor()}
	deps.Index.Alloc = c.Allocs[pagefile.FileKindIndex]
	deps.Dense.Alloc = c.Allocs[pagefile.FileKindDense]
	trees, err := w.newTrees(t, &deps)
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	if trees == nil || trees.Directory == nil || trees.Forest == nil {
		t.Fatalf("factory returned trees %+v without a Directory or a Forest", trees)
	}
	w.trees = trees
}

// comps returns the open store's components.
func (w *world) comps() *paged.Components { return w.o.Paged().Components() }

// createUserTrees creates userTrees property indexes on labels no node
// carries, and records their tree ids in ascending order.
func (w *world) createUserTrees() {
	t := w.t
	t.Helper()
	ctx := w.ctx()
	g := w.o.Paged()
	for i := range userTrees {
		spec := paged.IndexSpec{Name: fmt.Sprintf("btreeconf%d", i), Token: fmt.Sprintf("BtreeconfL%d", i), PropKey: "p", Entity: record.SchemaNodes, Kind: 2}
		if _, err := g.CreateIndex(ctx, spec); err != nil {
			t.Fatalf("create user tree %d: %v", i, err)
		}
	}
	for def, err := range w.comps().Schema.All(ctx) {
		if err != nil {
			t.Fatalf("read schema: %v", err)
		}
		if strings.HasPrefix(def.Name, "btreeconf") && def.TreeID != 0 {
			w.ids = append(w.ids, def.TreeID)
		}
	}
	slices.Sort(w.ids)
	if len(w.ids) != userTrees {
		t.Fatalf("user tree ids %v, want %d", w.ids, userTrees)
	}
}

// userTree opens user tree i through the Factory's Directory.
func (w *world) userTree(i int) *btree.Tree {
	w.t.Helper()
	tr, err := w.trees.Directory.Open(w.ctx(), w.ids[i])
	if err != nil {
		w.t.Fatalf("open user tree %d: %v", w.ids[i], err)
	}
	return tr
}

// subtree creates node's dense sub-tree through the Factory's Forest and
// returns it.
func (w *world) subtree(node uint64) *btree.Tree {
	w.t.Helper()
	if err := w.trees.Forest.Create(w.ctx(), node); err != nil {
		w.t.Fatalf("create dense sub-tree %d: %v", node, err)
	}
	st := w.trees.Forest.Subtree(node)
	return &st
}

// existingSubtree returns node's dense sub-tree handle without creating it.
func (w *world) existingSubtree(node uint64) *btree.Tree {
	st := w.trees.Forest.Subtree(node)
	return &st
}

// logger returns a Logger of redo-only SYS records, the logger of a system
// tree writer; it is owned by one goroutine.
func (w *world) logger() *btree.RecordLogger {
	return &btree.RecordLogger{Logger: w.comps().Logger, Type: wal.RecSys, Main: w.sysMain}
}

// closeStore closes the open store and fails the row on an error.
func (w *world) closeStore() {
	w.t.Helper()
	o := w.o
	w.o, w.trees = nil, nil
	if err := o.CloseCtx(w.ctx()); err != nil {
		w.t.Fatalf("close store: %v", err)
	}
}

// crash simulates a host crash or a process kill under the open store, then
// closes it (its I/O is dead: only a hang fails the row).
func (w *world) crash(host bool) {
	w.t.Helper()
	o := w.o
	w.o, w.trees = nil, nil
	if host {
		w.disk.CrashHost()
	} else {
		w.disk.CrashProcess()
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	_ = o.CloseCtx(ctx) // the crashed store's I/O fails: an error is expected
	if ctx.Err() != nil {
		w.t.Fatalf("close of the crashed store did not return within %v", closeTimeout)
	}
}

// check runs storecheck at level 2 on the closed store and fails the row
// unless it reports zero findings.
func (w *world) check() {
	w.t.Helper()
	rep, err := storecheck.Check(w.ctx(), storecheck.Input{FS: w.disk.PageFS(), WALFS: w.disk.WALFS(), Dir: w.dir}, storecheck.LevelStructure)
	if err != nil {
		w.t.Fatalf("storecheck: %v", err)
	}
	if len(rep.Findings) != 0 {
		w.t.Fatalf("storecheck level 2 reports %d findings:\n%s", len(rep.Findings), rep)
	}
}

// finish closes the store, if open, and checks it.
func (w *world) finish() {
	w.t.Helper()
	if w.o != nil {
		w.closeStore()
	}
	w.check()
}

// release closes a store a failed row left open, so its goroutines end.
func (w *world) release() {
	if w.o == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	_ = w.o.CloseCtx(ctx) // the row already failed; the close only releases resources
	w.o = nil
}
