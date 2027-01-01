package storecheck

// Shared helpers of the storecheck tests: stores on the simulated disk and on
// the operating system (the RAM drive through TMPDIR), workloads applied
// through the model driver, page edits with the checksum recomputed, and
// report assertions.

import (
	"context"
	"encoding/binary"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// closeTimeout bounds the Close of a test store.
const closeTimeout = time.Minute

// backend is a store directory and the filesystems it is reached through.
type backend struct {
	name string
	dir  string
	// disk is the simulated disk; nil for the operating system.
	disk *simdisk.Disk
	fs   pagefile.FS
	wal  faultfs.WALBackend
}

// refresh rebinds a simulated backend to the disk's current incarnation
// (after a crash every earlier adapter fails).
func (b *backend) refresh() {
	if b.disk != nil {
		b.fs, b.wal = b.disk.PageFS(), b.disk.WALFS()
	}
}

// input is the checker input of b.
func (b *backend) input() Input { return Input{FS: b.fs, WALFS: b.wal, Dir: b.dir} }

// simBackend returns a store directory on a fresh simulated disk, whose
// parent directories exist durably.
func simBackend(t *testing.T, env *testfw.Env) *backend {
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
	b := &backend{name: "sim", dir: filepath.Join(root, "store"), disk: d}
	b.refresh()
	return b
}

// osBackend returns a store directory on the operating system, under the
// test's temporary directory (the RAM drive when TMPDIR points there).
func osBackend(t *testing.T, env *testfw.Env) *backend {
	t.Helper()
	return &backend{name: "os", dir: filepath.Join(env.TempDir(), "store"), fs: pagefile.NewOSFS(nil), wal: faultfs.OSWALFS{}}
}

// backends returns one backend of each kind.
func backends(t *testing.T, env *testfw.Env) []*backend {
	t.Helper()
	return []*backend{simBackend(t, env), osBackend(t, env)}
}

// storeOptions are the store options of the tests: string keys, int64
// weights (a fixed 8-byte encoding).
func storeOptions() store.Options[string, int64] {
	return store.Options[string, int64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec()}
}

// openStore opens (creating when absent) the store of b with engine options
// drawn from env, then adjusted by each tune. A cleanup closes it if the
// test has not.
func openStore(t *testing.T, env *testfw.Env, b *backend, tune ...func(*paged.Options)) *store.Opened[string, int64] {
	t.Helper()
	popts, _ := engcfg.New(t, env).Paged()
	popts.FS, popts.WALFS = b.fs, b.wal
	popts.NoSync = false
	for _, fn := range tune {
		fn(&popts)
	}
	o, err := store.OpenPagedCtx(t.Context(), b.dir, storeOptions(), &popts)
	if err != nil {
		t.Fatalf("open %s store %s: %v", b.name, b.dir, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		defer cancel()
		_ = o.CloseCtx(ctx) // idempotent; a test that closes earlier reports its own error
	})
	return o
}

// closeStore closes o and fails the test on an error.
func closeStore(t *testing.T, o *store.Opened[string, int64]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatalf("close store: %v", err)
	}
}

// closeCrashed closes a store whose disk crashed under it: its I/O is dead,
// so an error is the expected outcome; only a hang fails.
func closeCrashed(t *testing.T, o *store.Opened[string, int64]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	_ = o.CloseCtx(ctx) // the crashed store's I/O fails: an error is expected
	if ctx.Err() != nil {
		t.Fatal("Close of a crashed store did not return before its deadline")
	}
}

// workload returns a random workload of at least ops operations with
// deletes, label changes, rollbacks and schema changes (randgen.Workload).
func workload(r *rand.Rand, ops int) []randgen.Tx {
	spec := randgen.WorkloadSpec{Txs: max(ops/2, 1), RollbackProb: 0.1, DDLProb: 0.05, MaxValueBytes: 2000}
	for {
		w := randgen.Workload(r, spec)
		n := 0
		for i := range w {
			n += len(w[i].Ops)
			if n >= ops {
				return w[:i+1]
			}
		}
		spec.Txs *= 2
	}
}

// applyWorkload applies w to the graph of o through the model driver, which
// also checks the engine against the model step by step.
func applyWorkload(t *testing.T, o *store.Opened[string, int64], w []randgen.Tx) {
	t.Helper()
	d := model.NewDriver(model.New[string, int64](), o.Paged())
	if err := d.Run(t.Context(), w); err != nil {
		t.Fatalf("workload: %v", err)
	}
}

// check runs Check at level and fails the test on an error.
func check(t *testing.T, in Input, level Level) *Report {
	t.Helper()
	rep, err := Check(t.Context(), in, level)
	if err != nil {
		t.Fatalf("Check level %d: %v", level, err)
	}
	return rep
}

// requireOK fails the test when rep holds a finding other than a benign one.
func requireOK(t *testing.T, rep *Report) {
	t.Helper()
	if !rep.OK() {
		t.Fatalf("healthy store reported corrupt:\n%s", rep)
	}
}

// requireFinding fails the test unless rep holds a finding of kind in file
// (empty: any file) at page (NoPage: any page).
func requireFinding(t *testing.T, rep *Report, kind Kind, file string, pg uint64) {
	t.Helper()
	for _, f := range rep.Findings {
		if f.Kind == kind && (file == "" || f.File == file) && (pg == NoPage || f.Page == pg) {
			return
		}
	}
	t.Fatalf("no %s finding in %q page %d:\n%s", kind, file, int64(pg), rep)
}

// inspect runs every level on in and returns the checker's state for the
// corruption tests to locate structures. Its files are closed.
func inspect(t *testing.T, in Input) *checker {
	t.Helper()
	c := newChecker(t.Context(), in, LevelCrossRef)
	defer c.close()
	if err := c.run(); err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if !c.rep.OK() {
		t.Fatalf("fixture store not healthy:\n%s", c.rep)
	}
	return c
}

// dataPath returns the path of data file k of b.
func dataPath(b *backend, k pagefile.FileKind) string {
	return filepath.Join(b.dir, pagefile.PagesDir, k.String())
}

// editPage applies fn to page pg of data file k of b and writes it back,
// recomputing its checksum when recrc is set. c, when not nil, is the
// checker state of b: the edit must not target a page the WAL tail rebuilds,
// which would mask it.
func editPage(t *testing.T, c *checker, b *backend, k pagefile.FileKind, pg uint64, recrc bool, fn func(p *page)) {
	t.Helper()
	if c != nil && c.redo != nil {
		if _, masked := c.redo.pages[pageKey{k, pg}]; masked {
			t.Fatalf("%s page %d is rebuilt by the WAL tail: an edit of its file copy is masked", k, pg)
		}
	}
	f, err := b.fs.OpenFile(dataPath(b, k), os.O_RDWR, pagefile.Buffered)
	if err != nil {
		t.Fatalf("open %s: %v", k, err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("close %s: %v", k, err)
		}
	}()
	var p page
	off := int64(pg) * pageSize
	if _, err := f.ReadAt(p[:], off); err != nil {
		t.Fatalf("read %s page %d: %v", k, pg, err)
	}
	fn(&p)
	var id [8]byte // the store id of page 0
	if _, err := f.ReadAt(id[:], 48); err != nil {
		t.Fatalf("read the store id of %s: %v", k, err)
	}
	if recrc {
		pagefile.SetCRC(&p, pg, k, pagefile.SeedOf(binary.LittleEndian.Uint64(id[:])))
	}
	if _, err := f.WriteAt(p[:], off); err != nil {
		t.Fatalf("write %s page %d: %v", k, pg, err)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("sync %s: %v", k, err)
	}
}

// putU64 and getU64 access a little-endian word of a page.
func putU64(p *page, off int, v uint64) { binary.LittleEndian.PutUint64(p[off:], v) }
func getU64(p *page, off int) uint64    { return binary.LittleEndian.Uint64(p[off:]) }

// cloneSim copies every file under src's store directory onto a fresh
// simulated disk at the same path and returns its backend. The copies are
// live, unsynced images: the checker reads live images.
func cloneSim(t *testing.T, src *backend, seed uint64) *backend {
	t.Helper()
	d := simdisk.NewDisk(seed, 0)
	var walk func(dir string)
	walk = func(dir string) {
		ents, err := src.disk.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir %s: %v", dir, err)
		}
		if err := d.MkdirAll(dir, 0); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		for _, e := range ents {
			p := path.Join(dir, e.Name())
			if e.IsDir() {
				walk(p)
				if err := d.DirSync(p); err != nil {
					t.Fatalf("dir sync %s: %v", p, err)
				}
				continue
			}
			data, err := src.disk.ReadFile(p)
			if err != nil {
				t.Fatalf("read %s: %v", p, err)
			}
			h, err := d.OpenFile(p, os.O_CREATE|os.O_RDWR)
			if err != nil {
				t.Fatalf("create %s: %v", p, err)
			}
			if _, err := h.Write(data); err != nil {
				t.Fatalf("write %s: %v", p, err)
			}
			if err := h.Sync(); err != nil {
				t.Fatalf("sync %s: %v", p, err)
			}
			if err := h.Close(); err != nil {
				t.Fatalf("close %s: %v", p, err)
			}
		}
	}
	walk(src.dir)
	if err := d.DirSync(src.dir); err != nil {
		t.Fatalf("dir sync %s: %v", src.dir, err)
	}
	// Make every name durable, so a host crash keeps the clone's files.
	for p := src.dir; filepath.Dir(p) != p; p = filepath.Dir(p) {
		if err := d.DirSync(filepath.Dir(p)); err != nil {
			t.Fatalf("dir sync %s: %v", filepath.Dir(p), err)
		}
	}
	b := &backend{name: "sim-clone", dir: src.dir, disk: d}
	b.refresh()
	return b
}

// walSegments returns the WAL segment paths of b, in name order.
func walSegments(t *testing.T, b *backend) []string {
	t.Helper()
	dir := filepath.Join(b.dir, walBaseName+".d")
	names, err := b.wal.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var out []string
	for _, n := range names {
		if strings.HasSuffix(n, ".wal") { // store/wal segmentExt
			out = append(out, filepath.Join(dir, n))
		}
	}
	if len(out) == 0 {
		t.Fatalf("no WAL segment in %s (entries %v)", dir, names)
	}
	return out
}

// fileSize returns the size of the file at p on simulated backend b.
func fileSize(t *testing.T, b *backend, p string) int64 {
	t.Helper()
	data, err := b.disk.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return int64(len(data))
}
