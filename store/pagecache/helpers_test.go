package pagecache

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// testDeadline bounds every blocking step of a test: a hang becomes a failure
// with context.DeadlineExceeded instead of a stuck test binary.
const testDeadline = 5 * time.Second

// memFile is an in-memory pagefile.File with fault hooks. readHook runs before
// every ReadAt and writeHook before every WriteAt, outside the file mutex, so
// a test can park an I/O at a chosen point; a non-nil writeHook result is the
// write's error. syncErr is Sync's result.
type memFile struct {
	mu   sync.Mutex
	data []byte // guarded by mu

	readHook  func(off int64)
	writeHook func(off int64) error
	syncErr   error
	readErr   atomic.Pointer[error]

	reads, writes, syncs atomic.Int64
}

func (m *memFile) ReadAt(p []byte, off int64) (int, error) {
	if m.readHook != nil {
		m.readHook(off)
	}
	if e := m.readErr.Load(); e != nil {
		return 0, *e
	}
	m.reads.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	if off >= int64(len(m.data)) {
		return 0, io.EOF
	}
	n := copy(p, m.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (m *memFile) WriteAt(p []byte, off int64) (int, error) {
	if m.writeHook != nil {
		if err := m.writeHook(off); err != nil {
			return 0, err
		}
	}
	m.writes.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	if end := off + int64(len(p)); end > int64(len(m.data)) {
		m.data = append(m.data, make([]byte, end-int64(len(m.data)))...)
	}
	return copy(m.data[off:], p), nil
}

func (m *memFile) Sync() error {
	m.syncs.Add(1)
	return m.syncErr
}

func (m *memFile) Truncate(size int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if size < int64(len(m.data)) {
		m.data = m.data[:size]
		return nil
	}
	m.data = append(m.data, make([]byte, size-int64(len(m.data)))...)
	return nil
}

func (m *memFile) Stat() (fs.FileInfo, error) { return nil, errors.New("memFile: no stat") }
func (m *memFile) Close() error               { return nil }

// page returns a copy of page no of the file (zero beyond its end).
func (m *memFile) page(no uint64) *[pagefile.PageSize]byte {
	var b [pagefile.PageSize]byte
	m.mu.Lock()
	defer m.mu.Unlock()
	off := int(no) * pagefile.PageSize
	if off < len(m.data) {
		copy(b[:], m.data[off:])
	}
	return &b
}

// putPage stores img as page no.
func (m *memFile) putPage(no uint64, img *[pagefile.PageSize]byte) {
	if _, err := m.WriteAt(img[:], int64(no)*pagefile.PageSize); err != nil {
		panic(err)
	}
}

// fakeWAL is a WALGate that records every EnsureDurable call. hook, when set,
// runs inside EnsureDurable (a write-back has released its latch then); err
// is the gate's result.
type fakeWAL struct {
	mu    sync.Mutex
	calls []uint64 // guarded by mu
	err   error
	hook  func(lsn uint64)
}

func (w *fakeWAL) EnsureDurable(lsn uint64) error {
	if w.hook != nil {
		w.hook(lsn)
	}
	w.mu.Lock()
	w.calls = append(w.calls, lsn)
	w.mu.Unlock()
	return w.err
}

func (w *fakeWAL) lsns() []uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]uint64(nil), w.calls...)
}

// nodePage builds a valid NODE_RECORDS page of the nodes file: header with
// page LSN lsn, body word 4 (bytes 32-39) = tag, checksum set.
func nodePage(no, lsn, tag uint64) *[pagefile.PageSize]byte {
	var img [pagefile.PageSize]byte
	h := pagefile.PageHeader{LSN: lsn, Type: pagefile.PageTypeNodeRecords, FormatVersion: pagefile.PageFormatVersion}
	if err := pagefile.EncodeHeader(h, img[:]); err != nil {
		panic(err)
	}
	binary.LittleEndian.PutUint64(img[32:], tag)
	pagefile.SetCRC(&img, no, pagefile.FileKindNodes, pagefile.SeedOf(0))
	return &img
}

// tagWord is the word index of the tag nodePage writes.
const tagWord = 4

// cacheOpts configures newCache.
type cacheOpts struct {
	frames  uint32
	maxIO   int
	reserve int
	writers int
	start   bool // start the evictor's goroutines
	acct    *memtrack.Account
	label   string // EvictorConfig.Label
}

// cache is a complete page cache over one in-memory nodes file.
type cache struct {
	arena  *Arena
	frames *FrameTable
	pages  *PageTable
	ev     *Evictor
	pager  *Pager
	file   *memFile
	wal    *fakeWAL
}

// newCache builds arena, frame table, page table, evictor and pager, and
// registers their Close in the store's order (§15.8): evictor, pager, frame
// table, page table, arena.
func newCache(t testing.TB, o cacheOpts) *cache {
	t.Helper()
	if o.frames == 0 {
		o.frames = 16
	}
	a, err := NewArena(int64(o.frames)*pagefile.PageSize, pagefile.PageSize)
	if err != nil {
		t.Fatal(err)
	}
	ft, err := NewFrameTable(o.frames, o.acct)
	if err != nil {
		t.Fatal(err)
	}
	pt, err := NewPageTable(int(pagefile.FileKindUndo)+1, o.acct)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := NewEvictor(&EvictorConfig{Frames: ft, Pages: pt, Reserve: o.reserve, WriteBackWorkers: o.writers, Acct: o.acct, Label: o.label})
	if err != nil {
		t.Fatal(err)
	}
	c := &cache{arena: a, frames: ft, pages: pt, ev: ev, file: &memFile{}, wal: &fakeWAL{}}
	c.pager, err = NewPager(&PagerConfig{
		Arena: a, Frames: ft, Pages: pt, Source: ev, WAL: c.wal, MaxConcurrentIO: o.maxIO, Acct: o.acct,
		Files: map[pagefile.FileKind]pagefile.File{pagefile.FileKindNodes: c.file},
	})
	if err != nil {
		t.Fatal(err)
	}
	if o.start {
		if err := ev.Start(c.pager); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		ev.Close()
		if err := c.pager.Close(); err != nil {
			t.Error(err)
		}
		ft.Close()
		pt.Close()
		if err := a.Close(); err != nil {
			t.Error(err)
		}
	})
	return c
}

// word returns word i of frame f, loaded atomically.
func (c *cache) word(f uint32, i int) uint64 {
	var w [1]uint64
	c.arena.CopyWords(f, i, w[:])
	return w[0]
}

// dirty makes the resident page in frame f dirty with recLSN rec and page
// LSN lsn, under its exclusive latch.
func (c *cache) dirty(t *testing.T, f uint32, rec, lsn uint64) {
	t.Helper()
	if err := c.frames.ExclusiveAcquire(ctxT(t), f); err != nil {
		t.Fatal(err)
	}
	c.frames.MarkDirty(f, rec)
	c.arena.StoreWords(f, 0, []uint64{lsn})
	c.frames.ExclusiveRelease(f)
}

// ctxT returns a context that ends at the test deadline.
func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	t.Cleanup(cancel)
	return ctx
}

// waitFor polls cond until it holds or the test deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testDeadline)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(100 * time.Microsecond)
	}
}

// within runs fn in a goroutine and fails the test if it does not return
// before the test deadline.
func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(testDeadline):
		t.Fatalf("%s did not return within %s (hang)", what, testDeadline)
	}
}

// concurrencyLevels are the goroutine counts the module publishes (CLAUDE.md).
var concurrencyLevels = []int{1, 8, 64, 256, 1024}

// smallTable returns an arena of n 512-byte frames and its frame table, for
// latch tests that need no page I/O.
func smallTable(t *testing.T, n uint32) (*Arena, *FrameTable) {
	t.Helper()
	a, err := NewArena(int64(n)*minPageSize, minPageSize)
	if err != nil {
		t.Fatal(err)
	}
	ft, err := NewFrameTable(n, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ft.Close()
		_ = a.Close() // the arena of a latch test holds no data worth checking
	})
	return a, ft
}

// bindFrame makes frame f BOUND to b, as a fill would.
func bindFrame(t *testing.T, ft *FrameTable, f uint32, b Binding) {
	t.Helper()
	if !ft.ExclusiveTryAcquire(f) {
		t.Fatalf("frame %d latched", f)
	}
	ft.Bind(f, b)
	ft.SetFrameState(f, FrameBound)
	ft.ExclusiveRelease(f)
}
