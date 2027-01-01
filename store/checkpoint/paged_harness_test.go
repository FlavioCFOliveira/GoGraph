package checkpoint_test

// Harness of the fuzzy-checkpointer tests (sprint 382 task 3499): a real paged
// store (graph/lpg/paged) assembled over a data-file filesystem whose page
// writes and fsyncs can be observed, delayed or failed, and readers of the
// WAL's CHECKPOINT records and control file. The store's files live under
// t.TempDir(), which the test command points at the RAM drive.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// testGraph is the store-backed graph every test drives.
type testGraph = paged.Graph[string, struct{}]

// ioHooks observes the data-file I/O of a [hookFS]. A nil field is a no-op.
// onWrite runs before the write of a page after page 0 reaches the file, onStamp before that of a
// checkpoint stamp; onSync runs before an fsync and its error replaces the fsync's.
type ioHooks struct {
	onStamp func()
	onWrite func(path string, off int64)
	onSync  func(path string) error
}

// hookFS is a pagefile.FS that runs the installed [ioHooks] around the page
// writes and fsyncs of the data files it opens. Safe for concurrent use.
type hookFS struct {
	inner pagefile.FS
	hooks atomic.Pointer[ioHooks]
}

func (f *hookFS) set(h *ioHooks) { f.hooks.Store(h) }

func (f *hookFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	file, err := f.inner.OpenFile(path, flag, mode)
	if err != nil {
		return nil, err
	}
	return &hookFile{File: file, fs: f, path: path}, nil
}

func (f *hookFS) Remove(path string) error             { return f.inner.Remove(path) }
func (f *hookFS) Rename(oldPath, newPath string) error { return f.inner.Rename(oldPath, newPath) }
func (f *hookFS) SyncDir(dir string) error             { return f.inner.SyncDir(dir) }
func (f *hookFS) MkdirAll(dir string) error            { return f.inner.MkdirAll(dir) }

// hookFile is a data file of a [hookFS].
type hookFile struct {
	pagefile.File
	fs   *hookFS
	path string
}

func (h *hookFile) WriteAt(p []byte, off int64) (int, error) {
	// A checkpoint stamp goes into page 0, and is no page write.
	if hk := h.fs.hooks.Load(); hk != nil && hk.onWrite != nil && off >= pagefile.PageSize {
		hk.onWrite(h.path, off)
	} else if hk != nil && hk.onStamp != nil && off < pagefile.PageSize {
		hk.onStamp()
	}
	return h.File.WriteAt(p, off)
}

func (h *hookFile) Sync() error {
	if hk := h.fs.hooks.Load(); hk != nil && hk.onSync != nil {
		if err := hk.onSync(h.path); err != nil {
			return err
		}
	}
	return h.File.Sync()
}

// store is one open test store.
type store struct {
	dir string
	fs  *hookFS
	c   *paged.Components
	g   *testGraph
}

// walPath is the store's WAL base path.
func (s *store) walPath() string { return filepath.Join(s.dir, paged.WALFileName) }

// storeOptions returns the paged options of a test store: a small page cache
// (the tests dirty at most a few hundred pages), the seeded fsync latency of
// the RAM drive, and the built-in checkpointer's triggers out of reach, so
// that only the checkpoints a test runs happen.
func storeOptions(t testing.TB) *paged.Options {
	return &paged.Options{
		PageCacheBytes:     8 << 20,
		CheckpointInterval: 1 << 40,
		CheckpointWALBytes: 1 << 40,
		SyncLatency:        synclatency.ForTest(t),
	}
}

// weightless is the weight encoding of every test store.
func weightless(t testing.TB) pagefile.WeightEncoding {
	t.Helper()
	w, err := record.DetectWeightEncoding[struct{}](nil, record.WeightCopyDefault)
	if err != nil {
		t.Fatalf("weight encoding: %v", err)
	}
	return w
}

// createStore creates an empty paged store in dir: the WAL control file
// (version 3, the creation commit point) and the six data files, with real
// fsyncs.
func createStore(t testing.TB, dir string) {
	t.Helper()
	w, err := wal.OpenWithOptions(filepath.Join(dir, paged.WALFileName), wal.Options{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatalf("create WAL: %v", err)
	}
	id, lineage := w.StoreID(), w.Control().Lineage
	if err := w.Close(); err != nil {
		t.Fatalf("close WAL: %v", err)
	}
	if err := pagefile.Create(dir, pagefile.CreateOptions{StoreID: id, Lineage: lineage, Weight: weightless(t)}); err != nil {
		t.Fatalf("create data files: %v", err)
	}
}

// openStore assembles, starts and wraps the store in dir (recovering it), with
// the data files behind a fresh [hookFS]. The caller closes it with
// [store.close].
func openStore(t testing.TB, dir string, opts *paged.Options) (*store, error) {
	t.Helper()
	ctx := context.Background()
	hfs := &hookFS{inner: pagefile.NewOSFS(nil)}
	o := *opts
	w := weightless(t)
	o.FS, o.Weight = hfs, &w
	c, err := paged.Assemble(ctx, dir, &o)
	if err != nil {
		return nil, fmt.Errorf("assemble: %w", err)
	}
	if err := c.Start(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("start: %w", err), c.Close(ctx))
	}
	g, err := paged.New[string, struct{}](c, paged.Config[string, struct{}]{Codec: txn.NewStringCodec(), Weightless: true})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("graph: %w", err), c.Close(ctx))
	}
	return &store{dir: dir, fs: hfs, c: c, g: g}, nil
}

// newStore creates a store under t.TempDir() and opens it; it is closed at
// cleanup (an error there fails the test unless the test poisoned the store).
func newStore(t *testing.T) *store {
	t.Helper()
	dir := t.TempDir()
	createStore(t, dir)
	s, err := openStore(t, dir, storeOptions(t))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { s.close(t, false) })
	return s
}

// close closes the store once; poisoned tolerates the close error of a store
// a test failed on purpose.
func (s *store) close(t testing.TB, poisoned bool) {
	t.Helper()
	if s.g == nil {
		return
	}
	s.fs.set(nil)
	err := s.g.Close(context.Background())
	s.g = nil
	if err != nil && !poisoned {
		t.Errorf("close store: %v", err)
	}
}

// commitNodes commits n nodes, each with a string property of size bytes, in
// one transaction, and returns the commit timestamp.
func commitNodes(t testing.TB, g *testGraph, n, size int) uint64 {
	t.Helper()
	val := strings.Repeat("x", size)
	ts, err := g.UpdateTS(context.Background(), func(tx *paged.Tx[string, struct{}]) error {
		for i := range n {
			if _, err := tx.CreateNode(context.Background(), []string{"N"}, []paged.Property{{Key: "p", Value: lpg.StringValue(fmt.Sprintf("%d-%s", i, val))}}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("commit %d nodes: %v", n, err)
	}
	return ts
}

// ckptRecord is a decoded CHECKPOINT record and its log position.
type ckptRecord struct {
	pos         uint64
	redo        uint64
	maxCommitTS uint64
	hw          []uint64
	capture     []uint64
	att         []wal.ATTEntry
}

// logRecord is one record of the WAL: its position, type and txid.
type logRecord struct {
	pos  uint64
	typ  wal.RecordType
	txid uint64
	main []byte
}

// readLog returns every record of the store's WAL and its CHECKPOINT records
// decoded. It reads the log while the writer is open: every record it needs
// was made durable before the call.
func readLog(t testing.TB, walPath string) ([]logRecord, []ckptRecord) {
	t.Helper()
	l, err := wal.OpenLogWithOptions(walPath, wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	defer func() {
		if err := l.Close(); err != nil {
			t.Errorf("close log: %v", err)
		}
	}()
	var (
		recs  []logRecord
		ckpts []ckptRecord
	)
	for f := range l.Frames() {
		rv, err := wal.DecodeRecord(f.Payload)
		if err != nil {
			t.Fatalf("decode record at %d: %v", f.Pos, err)
		}
		recs = append(recs, logRecord{pos: f.Pos, typ: rv.Type(), txid: rv.TxID(), main: rv.Main()})
		if rv.Type() != wal.RecCheckpoint {
			continue
		}
		v, err := wal.DecodeCheckpointMain(rv.Main())
		if err != nil {
			t.Fatalf("decode CHECKPOINT at %d: %v", f.Pos, err)
		}
		c := ckptRecord{pos: f.Pos, redo: v.RedoLSN(), maxCommitTS: v.MaxCommitTS()}
		c.hw = make([]uint64, pagefile.MaxUndoStreams) // dense: absent streams are 0 (§14.6)
		for i := range v.HighWaterCount() {
			s, hw := v.HighWater(i)
			c.hw[s] = hw
		}
		for i := range v.ShardCount() {
			c.capture = append(c.capture, v.CapturePos(i))
		}
		for i := range v.ATTCount() {
			e, ok := v.ATT(i)
			if !ok {
				t.Fatalf("CHECKPOINT at %d: ATT entry %d missing", f.Pos, i)
			}
			c.att = append(c.att, e)
		}
		ckpts = append(ckpts, c)
	}
	return recs, ckpts
}

// readControl returns the WAL control file of walPath.
func readControl(t testing.TB, walPath string) wal.Control {
	t.Helper()
	ctl, ok, err := wal.ReadControl(walPath)
	if err != nil || !ok {
		t.Fatalf("read control: ok=%v err=%v", ok, err)
	}
	return ctl
}

// ownCheckpointer returns a checkpointer over s's components configured by
// cfg (its component fields are filled in); it is stopped at cleanup.
func ownCheckpointer(t *testing.T, s *store, cfg *checkpoint.PagedConfig) *checkpoint.Paged {
	t.Helper()
	cfg.WAL, cfg.Pager, cfg.Frames = s.c.WAL, s.c.Pager, s.c.Frames
	cfg.Status, cfg.Clock, cfg.ATT = s.c.Status, s.c.Clock, s.c.ATT
	cfg.Stamp = s.c.Files.WriteStamp
	cp, err := checkpoint.NewPaged(cfg)
	if err != nil {
		t.Fatalf("NewPaged: %v", err)
	}
	t.Cleanup(cp.Stop)
	return cp
}

// eventLog is an ordered, concurrency-safe log of named events.
type eventLog struct {
	mu sync.Mutex
	ev []string
}

func (l *eventLog) add(e string) {
	l.mu.Lock()
	l.ev = append(l.ev, e)
	l.mu.Unlock()
}

func (l *eventLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.ev...)
}
