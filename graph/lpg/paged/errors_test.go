package paged_test

// errors_test.go — the failure contract of the store-backed *lpg.Graph
// (sprint 382 task 3482): invalid options and a budget below the engine's
// fixed reservations are refused at open, the schema validator refuses a
// violating write before anything is written, and storage failures reach the
// caller as the typed classes graph/lpg re-exports (paged_errors.go), matched
// with errors.Is: a failed page read through graph.View.Err, a corrupt page as
// a fail-stop, a full device as ErrDiskFull with nothing of the transaction
// visible. Faults are injected below the page cache by a pagefile.FS wrapper;
// nothing on disk is damaged.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/schema"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func intConfig() paged.Config[int, int64] {
	return paged.Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}
}

func intStoreOptions() store.Options[int, int64] {
	return store.Options[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}
}

// invalidOptions lists one out-of-range value per validated field family.
func invalidOptions() []struct {
	name string
	opts paged.Options
} {
	badMode := pagefile.IOMode(250)
	return []struct {
		name string
		opts paged.Options
	}{
		{"PageSize", paged.Options{PageSize: 4096}},
		{"PageCacheBelowMin", paged.Options{PageCacheBytes: paged.MinPageCacheBytes - pagefile.PageSize}},
		{"IOMode", paged.Options{IOMode: &badMode}},
		{"WALBuffer", paged.Options{WALBufferBytes: wal.MinBufferBytes - 1}},
		{"BudgetBelowCachePlusWAL", paged.Options{PageCacheBytes: 4 << 20, MemoryBudgetBytes: 4 << 20}},
		{"NegativeBudget", paged.Options{MemoryBudgetBytes: -1}},
		{"Streams", paged.Options{Streams: -1}},
		{"EvictionReserve", paged.Options{PageCacheBytes: paged.MinPageCacheBytes, EvictionReserve: 33}},
		{"WriteBackWorkers", paged.Options{WriteBackWorkers: pagecache.MaxWriteBackWorkers + 1}},
		{"UndoLimits", paged.Options{UndoSpaceLimit: 1 << 20, MaxTxUndoBytes: 2 << 20}},
		{"NegativePurge", paged.Options{PurgeMaxTxs: -1}},
		{"NegativeCheckpoint", paged.Options{CheckpointWALBytes: -1}},
	}
}

// TestOpenRefusesInvalidOptions proves both constructors refuse every
// out-of-range option with ErrInvalidOptions before creating any file: the
// in-memory mode creates no temporary directory, store.OpenPaged leaves its
// target directory absent.
func TestOpenRefusesInvalidOptions(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp) // OpenInMemory's directory goes here
	for _, c := range invalidOptions() {
		t.Run(c.name, func(t *testing.T) {
			o := c.opts
			if g, err := paged.OpenInMemory(t.Context(), intConfig(), &o); !errors.Is(err, paged.ErrInvalidOptions) {
				if g != nil {
					_ = g.Close(context.Background()) // unexpected success: release the store
				}
				t.Fatalf("OpenInMemory: %v, want ErrInvalidOptions", err)
			}
			if ents, err := os.ReadDir(tmp); err != nil || len(ents) != 0 {
				t.Fatalf("OpenInMemory left %d entries in TMPDIR (%v), want none", len(ents), err)
			}
			dir := filepath.Join(tmp, "db")
			o = c.opts
			if s, err := store.OpenPaged(dir, intStoreOptions(), &o); !errors.Is(err, paged.ErrInvalidOptions) {
				if s != nil {
					_ = s.CloseCtx(context.Background()) // unexpected success: release the store
				}
				t.Fatalf("OpenPaged: %v, want ErrInvalidOptions", err)
			}
			if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("OpenPaged created %s (%v), want nothing", dir, err)
			}
		})
	}
}

// TestOpenRefusesBudgetBelowReservations proves a memory budget that passes
// validation (it holds the cache and the WAL buffer) but not the engine's other
// fixed reservations is refused at open with memtrack.ErrPoolExhausted, and
// that the half-built store releases everything (goleak in TestMain).
func TestOpenRefusesBudgetBelowReservations(t *testing.T) {
	t.Parallel()
	opts := func() *paged.Options {
		return &paged.Options{
			PageCacheBytes:    paged.MinPageCacheBytes,
			WALBufferBytes:    wal.MinBufferBytes,
			MemoryBudgetBytes: paged.MinPageCacheBytes + wal.MinBufferBytes,
		}
	}
	t.Run("OpenInMemory", func(t *testing.T) {
		g, err := paged.OpenInMemory(t.Context(), intConfig(), opts())
		if !errors.Is(err, memtrack.ErrPoolExhausted) {
			if g != nil {
				_ = g.Close(context.Background()) // unexpected success: release the store
			}
			t.Fatalf("OpenInMemory: %v, want memtrack.ErrPoolExhausted", err)
		}
	})
	t.Run("OpenPaged", func(t *testing.T) {
		s, err := store.OpenPaged(filepath.Join(t.TempDir(), "db"), intStoreOptions(), opts())
		if !errors.Is(err, memtrack.ErrPoolExhausted) {
			if s != nil {
				_ = s.CloseCtx(context.Background()) // unexpected success: release the store
			}
			t.Fatalf("OpenPaged: %v, want memtrack.ErrPoolExhausted", err)
		}
	})
}

// TestSchemaValidatorRejectsWrites proves the validator installed on the
// *lpg.Graph a caller holds refuses a violating property in every write of the
// paged transaction, and that the refused transaction leaves nothing behind.
func TestSchemaValidatorRejectsWrites(t *testing.T) {
	t.Parallel()
	pg, err := paged.OpenInMemory(t.Context(), intConfig(), smallPaged())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeGraph(t, lpgOf(pg)) })
	s := schema.New(lpg.NewLabelRegistry(), lpg.NewPropertyKeyRegistry())
	if _, err := s.RegisterProperty("age", lpg.Int64Value(0).Kind()); err != nil {
		t.Fatal(err)
	}
	s.RequireProperty("Person", "age")
	lpgOf(pg).SetValidator(s)

	ctx := t.Context()
	var a, b uint64
	if err := pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		var err error
		props := []paged.Property{{Key: "age", Value: lpg.Int64Value(1)}}
		if a, _, err = tx.CreateKeyedNode(ctx, 1, []string{"Person"}, props); err != nil {
			return err
		}
		b, _, err = tx.CreateKeyedNode(ctx, 2, []string{"Person"}, props)
		return err
	}); err != nil {
		t.Fatalf("valid write: %v", err)
	}
	bad := lpg.StringValue("one")
	cases := []struct {
		name string
		want error
		fn   func(tx *paged.Tx[int, int64]) error
	}{
		{"CreateNode", schema.ErrTypeMismatch, func(tx *paged.Tx[int, int64]) error {
			_, err := tx.CreateNode(ctx, nil, []paged.Property{{Key: "age", Value: bad}})
			return err
		}},
		{"CreateNodeUnknownKey", schema.ErrUnknownProperty, func(tx *paged.Tx[int, int64]) error {
			_, err := tx.CreateNode(ctx, nil, []paged.Property{{Key: "name", Value: bad}})
			return err
		}},
		{"SetNodeProperty", schema.ErrTypeMismatch, func(tx *paged.Tx[int, int64]) error {
			return tx.SetNodeProperty(ctx, a, "age", bad)
		}},
		{"CreateRel", schema.ErrTypeMismatch, func(tx *paged.Tx[int, int64]) error {
			_, err := tx.CreateRel(ctx, a, b, paged.DefaultRelType, 1, []paged.Property{{Key: "age", Value: bad}})
			return err
		}},
		{"SetRelProperty", schema.ErrTypeMismatch, func(tx *paged.Tx[int, int64]) error {
			r, err := tx.CreateRel(ctx, a, b, paged.DefaultRelType, 1, nil)
			if err != nil {
				return err
			}
			return tx.SetRelProperty(ctx, r, "age", bad)
		}},
		{"ValidateNodeMissingRequired", schema.ErrMissingRequired, func(tx *paged.Tx[int, int64]) error {
			id, err := tx.CreateNode(ctx, []string{"Person"}, nil)
			if err != nil {
				return err
			}
			return tx.ValidateNode(ctx, id)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if err := pg.Update(ctx, c.fn); !errors.Is(err, c.want) {
				t.Fatalf("Update: %v, want %v", err, c.want)
			}
			mustCount(t, lpgOf(pg), 2, 0)
		})
	}
}

// faultFS is a pagefile.FS over the operating-system filesystem whose data
// files fail or corrupt reads, fail extensions, or fail page writes, while
// armed. Safe for concurrent use.
type faultFS struct {
	pagefile.FS
	mu      sync.Mutex
	eio     bool // reads fail with EIO
	corrupt bool // reads succeed with one payload byte flipped
	full    bool // extensions fail with ENOSPC
	wio     bool // page writes fail with EIO (armWrite)
	hits    int  // reads, extensions or writes faulted
}

func (f *faultFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	file, err := f.FS.OpenFile(path, flag, mode)
	if err != nil || !strings.HasSuffix(path, ".bin") {
		return file, err
	}
	return &faultFile{File: file, fs: f}, nil
}

func (f *faultFS) arm(eio, corrupt, full bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.eio, f.corrupt, f.full, f.hits = eio, corrupt, full, 0
}

// armWrite arms or disarms the page-write failure alone.
func (f *faultFS) armWrite(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.wio, f.hits = on, 0
}

func (f *faultFS) faulted() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits
}

type faultFile struct {
	pagefile.File
	fs *faultFS
}

func (ff *faultFile) ReadAt(p []byte, off int64) (int, error) {
	ff.fs.mu.Lock()
	eio, corrupt := ff.fs.eio, ff.fs.corrupt
	if eio || corrupt {
		ff.fs.hits++
	}
	ff.fs.mu.Unlock()
	if eio {
		return 0, &fs.PathError{Op: "pread", Path: "data", Err: syscall.EIO}
	}
	n, err := ff.File.ReadAt(p, off)
	if corrupt && n > 64 {
		p[64] ^= 0xFF // inside the payload: the page checksum no longer matches
	}
	return n, err
}

// WriteAt fails with EIO while page writes are armed (armWrite): the page
// cache writes a page back only through WriteAt.
func (ff *faultFile) WriteAt(p []byte, off int64) (int, error) {
	ff.fs.mu.Lock()
	wio := ff.fs.wio
	if wio {
		ff.fs.hits++
	}
	ff.fs.mu.Unlock()
	if wio {
		return 0, &fs.PathError{Op: "pwrite", Path: "data", Err: syscall.EIO}
	}
	return ff.File.WriteAt(p, off)
}

// Truncate fails with ENOSPC while the device is "full": the allocator grows a
// data file only through Truncate (store/pagefile/alloc.go).
func (ff *faultFile) Truncate(size int64) error {
	ff.fs.mu.Lock()
	full := ff.fs.full
	if full {
		ff.fs.hits++
	}
	ff.fs.mu.Unlock()
	if full {
		return &fs.PathError{Op: "ftruncate", Path: "data", Err: syscall.ENOSPC}
	}
	return ff.File.Truncate(size)
}

// seedStore creates a durable paged store holding the path 0 -> 1 -> ... -> n
// and closes it, so every later open starts with a cold page cache.
func seedStore(t *testing.T, n int) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "db")
	o, err := store.OpenPaged(dir, intStoreOptions(), smallPaged())
	if err != nil {
		t.Fatal(err)
	}
	g := o.Graph()
	for i := range n {
		if err := g.AddEdge(i, i+1, int64(i)); err != nil {
			_ = o.CloseCtx(context.Background()) // failure path: release the engine
			t.Fatal(err)
		}
	}
	if err := o.CloseCtx(context.Background()); err != nil {
		t.Fatal(err)
	}
	return dir
}

// openFaulty opens dir through a fresh faultFS, disarmed.
func openFaulty(t *testing.T, dir string) (*store.Opened[int, int64], *faultFS) {
	t.Helper()
	ffs := &faultFS{FS: pagefile.NewOSFS(nil)}
	opts := smallPaged()
	opts.FS = ffs
	o, err := store.OpenPaged(dir, intStoreOptions(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return o, ffs
}

// closeOpened closes o with a deadline; a fail-stopped store may report its
// cause, which is not this helper's concern, but Close must return.
func closeOpened(t *testing.T, o *store.Opened[int, int64]) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := o.CloseCtx(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CloseCtx did not return before its deadline: %v", err)
	}
	return err
}

// TestTypedErrorsReExported proves each class graph/lpg exports is the lower
// layer's sentinel, so an error raised and wrapped there matches the lpg name
// with errors.Is (the cache-exhaustion path itself is driven by
// store/pagecache's evict tests; the others are driven below).
func TestTypedErrorsReExported(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name      string
		lpg, base error
	}{
		{"CacheExhausted", lpg.ErrCacheExhausted, pagecache.ErrCacheExhausted},
		{"IOFailure", lpg.ErrIOFailure, pagefile.ErrIOFailure},
		{"Corruption", lpg.ErrCorruption, pagefile.ErrCorrupt},
		{"DiskFull", lpg.ErrDiskFull, pagefile.ErrDiskFull},
		{"StoreUnavailable", lpg.ErrStoreUnavailable, pagefile.ErrStoreUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.lpg == nil || !errors.Is(c.lpg, c.base) || !errors.Is(c.base, c.lpg) {
				t.Fatalf("lpg sentinel %v is not %v", c.lpg, c.base)
			}
			wrapped := errors.Join(errors.New("other"), fmtWrap(c.base))
			if !errors.Is(wrapped, c.lpg) {
				t.Fatalf("errors.Is(%v, %v) = false", wrapped, c.lpg)
			}
		})
	}
	if !errors.Is(pagecache.ErrFailed, lpg.ErrStoreUnavailable) {
		t.Fatal("a Pager fail-stop does not match lpg.ErrStoreUnavailable")
	}
}

func fmtWrap(err error) error { return &wrapErr{err} }

type wrapErr struct{ err error }

func (w *wrapErr) Error() string { return "layer: " + w.err.Error() }
func (w *wrapErr) Unwrap() error { return w.err }

// TestReadFailureSurfacesThroughErr proves a failed page read during a view's
// iteration stops it and is reported by View.Err as lpg.ErrIOFailure, that the
// store stays usable (an I/O error is not a fail-stop), and that a later view
// reads the same data once the device recovers.
func TestReadFailureSurfacesThroughErr(t *testing.T) {
	t.Parallel()
	dir := seedStore(t, 8)
	o, ffs := openFaulty(t, dir)
	defer func() {
		if err := closeOpened(t, o); err != nil {
			t.Errorf("CloseCtx: %v", err)
		}
	}()
	g := o.Graph()
	ctx := t.Context()
	v, err := g.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ffs.arm(true, false, false)
	got, err := neighbours(ctx, v, 3)
	ffs.arm(false, false, false)
	v.Close()
	if !errors.Is(err, lpg.ErrIOFailure) || errors.Is(err, lpg.ErrStoreUnavailable) {
		t.Fatalf("Err = %v (%d neighbours); want lpg.ErrIOFailure without a fail-stop", err, len(got))
	}
	if len(got) != 0 {
		t.Fatalf("a failed iteration yielded %v", got)
	}
	v, err = g.View(ctx)
	if err != nil {
		t.Fatalf("View after the I/O error: %v", err)
	}
	defer v.Close()
	got, err = neighbours(ctx, v, 3)
	if err != nil || len(got) != 1 || got[[2]int64{4, 3}] != 1 {
		t.Fatalf("Neighbours(3) after recovery = %v, %v; want {4/3}", got, err)
	}
	if err := g.AddEdge(100, 101, 1); err != nil {
		t.Fatalf("write after the I/O error: %v", err)
	}
}

// TestCorruptPageFailStops proves a page that fails its checksum is reported
// by View.Err as lpg.ErrCorruption and lpg.ErrStoreUnavailable, and that the
// store refuses the next read with lpg.ErrStoreUnavailable.
func TestCorruptPageFailStops(t *testing.T) {
	t.Parallel()
	dir := seedStore(t, 8)
	o, ffs := openFaulty(t, dir)
	g := o.Graph()
	ctx := t.Context()
	v, err := g.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ffs.arm(false, true, false)
	_, err = neighbours(ctx, v, 3)
	hits := ffs.faulted()
	ffs.arm(false, false, false)
	v.Close()
	if hits == 0 {
		t.Fatal("no page read was corrupted: the iteration read only resident pages")
	}
	if !errors.Is(err, lpg.ErrCorruption) || !errors.Is(err, lpg.ErrStoreUnavailable) {
		t.Fatalf("Err = %v, want lpg.ErrCorruption and lpg.ErrStoreUnavailable", err)
	}
	if v, err := g.View(ctx); err == nil {
		_, err = neighbours(ctx, v, 5)
		v.Close()
		if !errors.Is(err, lpg.ErrStoreUnavailable) {
			t.Fatalf("read after the fail-stop: %v, want lpg.ErrStoreUnavailable", err)
		}
	} else if !errors.Is(err, lpg.ErrStoreUnavailable) {
		t.Fatalf("View after the fail-stop: %v, want lpg.ErrStoreUnavailable", err)
	}
	if err := g.AddEdge(100, 101, 1); !errors.Is(err, lpg.ErrStoreUnavailable) {
		t.Fatalf("write after the fail-stop: %v, want lpg.ErrStoreUnavailable", err)
	}
	_ = closeOpened(t, o) // a fail-stopped store may report its cause at Close
}

// TestDiskFullIsTypedAndAtomic proves a full device met while a transaction
// extends a data file fails it with lpg.ErrDiskFull, leaves nothing of it
// visible, and that the same transaction commits once space is back.
func TestDiskFullIsTypedAndAtomic(t *testing.T) {
	t.Parallel()
	dir := seedStore(t, 1)
	o, ffs := openFaulty(t, dir)
	defer func() {
		if err := closeOpened(t, o); err != nil {
			t.Errorf("CloseCtx: %v", err)
		}
	}()
	pg, g, ctx := o.Paged(), o.Graph(), t.Context()
	// Each out-of-line value takes its own overflow page; more of them than one
	// growth chunk holds forces props.bin to grow.
	nodes := pagefile.FileGrowthBytes/pagefile.PageSize + 16
	big := lpg.StringValue(strings.Repeat("x", 2*pagefile.BigValueBytes))
	write := func(tx *paged.Tx[int, int64]) error {
		for range nodes {
			if _, err := tx.CreateNode(ctx, []string{"Bulk"}, []paged.Property{{Key: "big", Value: big}}); err != nil {
				return err
			}
		}
		return nil
	}
	ffs.arm(false, false, true)
	err := pg.Update(ctx, write)
	hits := ffs.faulted()
	ffs.arm(false, false, false)
	if hits == 0 {
		t.Fatal("no data file was extended: the transaction never met the full device")
	}
	if !errors.Is(err, lpg.ErrDiskFull) || errors.Is(err, lpg.ErrStoreUnavailable) {
		t.Fatalf("Update on a full device: %v, want lpg.ErrDiskFull without a fail-stop", err)
	}
	mustCount(t, g, 2, 1)
	if err := pg.Update(ctx, write); err != nil {
		t.Fatalf("Update with space back: %v", err)
	}
	mustCount(t, g, uint64(2+nodes), 1)
}
