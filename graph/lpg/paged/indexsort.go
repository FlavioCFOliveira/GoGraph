package paged

import (
	"bufio"
	"bytes"
	"container/heap"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// indexsort.go — the bounded external sort of an index build (sprint 382 task
// 3444): the (key, flags) entries of one property index, gathered in any
// order, yielded in ascending key order to btree.Tree.BulkLoad.
//
// Entries are appended to one in-memory chunk whose bytes are charged to the
// store's shared memory budget (D17a) through the build's statement
// (memtrack.Pool.Begin); a full chunk is sorted and written as one run file;
// the runs are merged with a k-way heap of at most sortMaxFanIn readers, in
// several passes when there are more. Every resource is bounded: the chunk,
// the fan-in, each reader's buffer. The buffer that writes a spilled run is
// carved out of the chunk the build was admitted ([spillBufferFor]): the
// entries fill the rest, and the buffer is charged to the same statement
// while a run is written, so a spill never needs more than the admitted
// chunk (rmp #3747). The merge's buffers are charged to the
// same statement and sized to fit what the build can hold (task 3727): the
// memory the chunk held plus what the shared pool has free, by smaller
// buffers first and then a smaller fan-in (more passes), so a budget that
// admits the sort also admits its merge. Run files live in a private directory
// (mode 0700, files 0600) under the store directory and are removed by
// release. Prior art: the external sorter of the paged bulk builder
// (store/bulk/build_sort.go) and PostgreSQL REL_18_7 tuplesort.c (sorted runs,
// k-way merge) — insight only.
//
// # Filesystem (sprint 384 task 3641)
//
// Runs are written through the store's data filesystem (Options.FS, default
// pagefile.OSFS) when it implements pagefile.DirFS (spillFS): the directory is
// .index-build-<n> in the data-file directory (<store>/pages, MkdirAll), the
// runs are run-<k> (O_CREATE|O_EXCL),
// both numbered by per-store counters, read back through OpenFile(O_RDONLY)
// and removed through Remove and RemoveAll. A crash leaves the directory of
// the build it interrupted behind: the first spilling build after an open
// removes every .index-build-* entry of the data-file directory before it
// creates its own (once per open), so leftovers never accumulate and no build
// of the same open meets another's directory. A data filesystem without
// pagefile.DirFS (the in-memory mode's, or an external implementation that
// predates it) keeps the operating-system spill (osRuns: os.MkdirTemp,
// os.CreateTemp), which leaves a crashed build's directory in place.

const (
	// sortChunkBytes bounds the in-memory chunk of entries.
	sortChunkBytes = 32 << 20
	// sortMinChunkBytes is the smallest chunk worth sorting: a key and its
	// header always fit (btree.MaxEntryBytes is below it).
	sortMinChunkBytes = 64 << 10
	// sortMaxFanIn bounds the runs one merge pass reads at once.
	sortMaxFanIn = 64
	// sortIOBuffer is the buffer of one run reader or writer.
	sortIOBuffer = 64 << 10
	// sortMinIOBuffer is the smallest merge buffer: one page of I/O. The
	// smallest merge, two readers and one writer, holds three; that is below
	// sortMinChunkBytes, so a build that spilled can always hold its merge.
	sortMinIOBuffer = 4 << 10
	// sortRecHeader is the header of one entry: key length u16, flags u16.
	sortRecHeader = 4
)

// errSortCorrupt reports a run file that does not decode: the store's own
// scratch was damaged.
var errSortCorrupt = errors.New("paged: index build run file corrupt")

// keySorter is the external sort of one index build. It is owned by the
// build's goroutine and is not safe for concurrent use.
type keySorter struct {
	store runStore // where the run directory and runs live
	dir   string   // the run directory, created at the first spill
	mem   *memtrack.Local
	pool  *memtrack.Pool // the shared pool mem draws from; nil when untracked
	chunk int            // the bytes the entries may fill: the admitted chunk less wbuf
	wbuf  int            // the buffer that writes a spilled run
	arena []byte
	refs  []uint32 // offsets of the chunk's records in arena
	runs  []string
	held  int64 // bytes charged to mem
}

// newKeySorter returns a sorter of chunk bytes (at least sortMinChunkBytes)
// charged to mem (nil: not tracked), which draws from pool (nil: not
// tracked), and whose runs live in store. The run writer's buffer is part of
// the chunk ([spillBufferFor]).
func newKeySorter(store runStore, mem *memtrack.Local, pool *memtrack.Pool, chunk int) *keySorter {
	chunk = max(chunk, sortMinChunkBytes)
	wbuf := spillBufferFor(chunk)
	return &keySorter{store: store, mem: mem, pool: pool, chunk: chunk - wbuf, wbuf: wbuf}
}

// spillBufferFor returns the run writer's buffer of a chunk of chunk bytes:
// sortIOBuffer, halved while it exceeds an eighth of the chunk, down to
// sortMinIOBuffer. A sortMinChunkBytes chunk keeps 56 KiB for entries, far
// above one entry (btree.MaxEntryBytes).
func spillBufferFor(chunk int) int {
	buf := sortIOBuffer
	for buf > chunk/8 && buf > sortMinIOBuffer {
		buf /= 2
	}
	return buf
}

// charge records n more bytes held in the budget. A refused charge holds
// nothing: Grow counts the bytes before it asks the statement for them.
func (s *keySorter) charge(n int) error {
	if s.mem == nil || n <= 0 {
		return nil
	}
	if err := s.mem.Grow(int64(n)); err != nil {
		s.mem.Shrink(int64(n))
		return fmt.Errorf("paged: index build memory: %w", err)
	}
	s.held += int64(n)
	return nil
}

// add appends the entry (key, flags). key is copied.
func (s *keySorter) add(key []byte, flags btree.EntryFlags) error {
	n := sortRecHeader + len(key)
	if len(key) > btree.MaxKeyBytes {
		return fmt.Errorf("%w: index key of %d bytes", btree.ErrEntryTooLarge, len(key))
	}
	if len(s.arena)+n > s.chunk {
		if err := s.spill(); err != nil {
			return err
		}
	}
	if len(s.arena)+n > cap(s.arena) {
		grow := min(max(2*cap(s.arena), 1<<20), s.chunk)
		grow = max(grow, len(s.arena)+n)
		if err := s.charge(grow - cap(s.arena)); err != nil {
			return err
		}
		s.arena = slices.Grow(s.arena, grow-len(s.arena))
	}
	off := len(s.arena)
	s.arena = binary.LittleEndian.AppendUint16(s.arena, uint16(len(key)))
	s.arena = binary.LittleEndian.AppendUint16(s.arena, uint16(flags))
	s.arena = append(s.arena, key...)
	s.refs = append(s.refs, uint32(off))
	return nil
}

// rec returns the key and flags of the record at off.
func (s *keySorter) rec(off uint32) ([]byte, btree.EntryFlags) {
	n := int(binary.LittleEndian.Uint16(s.arena[off:]))
	f := btree.EntryFlags(binary.LittleEndian.Uint16(s.arena[off+2:]))
	return s.arena[int(off)+sortRecHeader : int(off)+sortRecHeader+n], f
}

// sortChunk sorts the chunk's records by key.
func (s *keySorter) sortChunk() {
	slices.SortFunc(s.refs, func(a, b uint32) int {
		ka, _ := s.rec(a)
		kb, _ := s.rec(b)
		return bytes.Compare(ka, kb)
	})
}

// spill sorts the chunk and writes it as a run file, through the wbuf-byte
// buffer charged to the budget while the run is written (rmp #3747): with
// the entries' charge it stays within the admitted chunk.
func (s *keySorter) spill() error {
	if len(s.refs) == 0 {
		return nil
	}
	s.sortChunk()
	if err := s.charge(s.wbuf); err != nil {
		return err
	}
	defer s.discharge(s.wbuf)
	path, err := s.writeRun(s.wbuf, func(w *bufio.Writer) error {
		for _, off := range s.refs {
			n := int(binary.LittleEndian.Uint16(s.arena[off:]))
			if _, err := w.Write(s.arena[off : int(off)+sortRecHeader+n]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.runs = append(s.runs, path)
	s.arena, s.refs = s.arena[:0], s.refs[:0]
	return nil
}

// writeRun creates a new run file and fills it through fill, buffered by buf
// bytes.
func (s *keySorter) writeRun(buf int, fill func(w *bufio.Writer) error) (path string, err error) {
	if s.dir == "" {
		if s.dir, err = s.store.mkdir(); err != nil {
			return "", fmt.Errorf("paged: index build scratch directory: %w", err)
		}
	}
	path, f, err := s.store.create(s.dir)
	if err != nil {
		return "", fmt.Errorf("paged: index build run file: %w", err)
	}
	defer func() {
		if err != nil {
			_ = s.store.remove(path) // best effort: release removes the directory
		}
	}()
	w := bufio.NewWriterSize(f, buf)
	err = fill(w)
	if err == nil {
		err = w.Flush()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("paged: write index build run: %w", err)
	}
	return path, nil
}

// sorted returns the entries in ascending key order. With no run spilled it
// iterates the sorted chunk; otherwise it spills the chunk and merges every
// run, in several passes when there are more than the fan-in [mergePlan]
// fits in the memory the build can hold ([keySorter.mergeBudget]).
func (s *keySorter) sorted(ctx context.Context) (iter.Seq2[btree.Entry, error], error) {
	if len(s.runs) == 0 {
		s.sortChunk()
		return func(yield func(btree.Entry, error) bool) {
			for _, off := range s.refs {
				k, f := s.rec(off)
				if !yield(btree.Entry{Key: k, Flags: f}, nil) {
					return
				}
			}
		}, nil
	}
	if err := s.spill(); err != nil {
		return nil, err
	}
	// The chunk is no longer needed: give its memory back before the merge,
	// which is sized to what the chunk held plus what the pool has free.
	avail := s.mergeBudget()
	s.arena, s.refs = nil, nil
	s.uncharge()
	fanIn, buf := mergePlan(len(s.runs), avail)
	if err := s.charge(int(mergeBytes(len(s.runs), fanIn, buf))); err != nil {
		return nil, err
	}
	for len(s.runs) > fanIn {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		group := s.runs[:fanIn]
		path, err := s.writeRun(buf, func(w *bufio.Writer) error {
			return mergeRuns(ctx, s.store, group, buf, func(k []byte, f btree.EntryFlags) error {
				return writeRec(w, k, f)
			})
		})
		if err != nil {
			return nil, err
		}
		for _, p := range group {
			_ = s.store.remove(p) // merged: release removes what remains
		}
		s.runs = append(s.runs[fanIn:], path)
	}
	runs := s.runs
	return func(yield func(btree.Entry, error) bool) {
		stop := errors.New("stop")
		err := mergeRuns(ctx, s.store, runs, buf, func(k []byte, f btree.EntryFlags) error {
			if !yield(btree.Entry{Key: k, Flags: f}, nil) {
				return stop
			}
			return nil
		})
		if err != nil && !errors.Is(err, stop) {
			yield(btree.Entry{}, err)
		}
	}, nil
}

// mergeBudget returns the bytes the merge may hold: those the chunk holds
// now, which stay granted to mem once it gives them back ([memtrack.Local.Shrink]
// keeps the grant), plus what the shared pool has free. It is unbounded when
// the sort is not tracked or the pool only tracks (limit 0). Another statement
// may take the pool's free bytes before the merge charges them; the charge is
// then refused with the pool's typed error.
func (s *keySorter) mergeBudget() int64 {
	if s.mem == nil || s.pool == nil || s.pool.Limit() <= 0 {
		return math.MaxInt64
	}
	return s.held + max(s.pool.Limit()-s.pool.Used(), 0)
}

// mergePlan returns the fan-in and the reader and writer buffer size of the
// merge of runs runs (at least one) whose memory, [mergeBytes], fits avail:
// fan-in min(runs, sortMaxFanIn) with sortIOBuffer buffers when it fits;
// otherwise the buffer halves down to sortMinIOBuffer, then the fan-in drops
// down to 2, each lower fan-in adding merge passes. The floor, three
// sortMinIOBuffer buffers, is returned even when it exceeds avail.
func mergePlan(runs int, avail int64) (fanIn, buf int) {
	fanIn, buf = min(runs, sortMaxFanIn), sortIOBuffer
	for mergeBytes(runs, fanIn, buf) > avail && buf > sortMinIOBuffer {
		buf /= 2
	}
	for mergeBytes(runs, fanIn, buf) > avail && fanIn > 2 {
		fanIn--
	}
	return fanIn, buf
}

// mergeBytes is the memory of a merge of runs runs with fan-in fanIn and
// buffers of buf bytes: one buffer per run read, and one for the run written
// when the runs need more than one pass (the final pass writes no run).
func mergeBytes(runs, fanIn, buf int) int64 {
	n := fanIn
	if runs > fanIn {
		n++
	}
	return int64(n) * int64(buf)
}

// discharge returns n bytes that [keySorter.charge] recorded.
func (s *keySorter) discharge(n int) {
	if s.mem == nil || n <= 0 {
		return
	}
	s.mem.Shrink(int64(n))
	s.held -= int64(n)
}

// uncharge returns every byte charged to the budget.
func (s *keySorter) uncharge() {
	if s.mem != nil && s.held > 0 {
		s.mem.Shrink(s.held)
	}
	s.held = 0
}

// release removes the run files and returns the memory.
func (s *keySorter) release() error {
	s.arena, s.refs, s.runs = nil, nil, nil
	s.uncharge()
	if s.dir == "" {
		return nil
	}
	err := s.store.removeAll(s.dir)
	s.dir = ""
	if err != nil {
		return fmt.Errorf("paged: remove index build scratch: %w", err)
	}
	return nil
}

// writeRec writes one record.
func writeRec(w *bufio.Writer, k []byte, f btree.EntryFlags) error {
	var h [sortRecHeader]byte
	binary.LittleEndian.PutUint16(h[0:], uint16(len(k)))
	binary.LittleEndian.PutUint16(h[2:], uint16(f))
	if _, err := w.Write(h[:]); err != nil {
		return err
	}
	_, err := w.Write(k)
	return err
}

// runReader reads the records of one run file in order.
type runReader struct {
	f   io.ReadCloser
	r   *bufio.Reader
	key []byte
	fl  btree.EntryFlags
}

// next reads the next record; false at the end of the run.
func (r *runReader) next() (bool, error) {
	var h [sortRecHeader]byte
	if _, err := io.ReadFull(r.r, h[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		return false, fmt.Errorf("%w: %w", errSortCorrupt, err)
	}
	n := int(binary.LittleEndian.Uint16(h[0:]))
	if n > btree.MaxKeyBytes {
		return false, fmt.Errorf("%w: key of %d bytes", errSortCorrupt, n)
	}
	r.fl = btree.EntryFlags(binary.LittleEndian.Uint16(h[2:]))
	r.key = slices.Grow(r.key[:0], n)[:n]
	if _, err := io.ReadFull(r.r, r.key); err != nil {
		return false, fmt.Errorf("%w: %w", errSortCorrupt, err)
	}
	return true, nil
}

// runHeap is the k-way merge heap of run readers, by current key.
type runHeap []*runReader

func (h runHeap) Len() int           { return len(h) }
func (h runHeap) Less(i, j int) bool { return bytes.Compare(h[i].key, h[j].key) < 0 }
func (h runHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }

// Push implements heap.Interface; only *runReader is pushed.
func (h *runHeap) Push(x any) {
	r, ok := x.(*runReader)
	if ok {
		*h = append(*h, r)
	}
}

// Pop implements heap.Interface.
func (h *runHeap) Pop() any {
	old := *h
	r := old[len(old)-1]
	*h = old[:len(old)-1]
	return r
}

// mergeRuns merges paths (each sorted, in store), reading each through a
// buffer of buf bytes, and hands every record to emit in ascending key order.
// It honours ctx.
func mergeRuns(ctx context.Context, store runStore, paths []string, buf int, emit func(k []byte, f btree.EntryFlags) error) (err error) {
	h := make(runHeap, 0, len(paths))
	defer func() {
		for _, r := range h {
			if cerr := r.f.Close(); err == nil && cerr != nil {
				err = cerr
			}
		}
	}()
	for _, p := range paths {
		f, err := store.open(p)
		if err != nil {
			return fmt.Errorf("paged: open index build run: %w", err)
		}
		r := &runReader{f: f, r: bufio.NewReaderSize(f, buf)}
		ok, err := r.next()
		if err != nil || !ok {
			cerr := f.Close()
			if err != nil {
				return errors.Join(err, cerr)
			}
			if cerr != nil {
				return cerr
			}
			continue
		}
		h = append(h, r)
	}
	heap.Init(&h)
	for n := 0; len(h) > 0; n++ {
		if n&1023 == 1023 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		r := h[0]
		if err := emit(r.key, r.fl); err != nil {
			return err
		}
		ok, err := r.next()
		if err != nil {
			return err
		}
		if ok {
			heap.Fix(&h, 0)
			continue
		}
		heap.Pop(&h)
		if err := r.f.Close(); err != nil {
			return err
		}
	}
	return nil
}

// indexBuildPrefix starts the name of every run directory an index build
// creates in the store directory.
const indexBuildPrefix = ".index-build-"

// runStore is where the run directory and the run files of an index build
// live: the store's data filesystem ([spillFS]) or the operating system
// ([osRuns]).
type runStore interface {
	// mkdir creates a new, empty run directory and returns its path.
	mkdir() (string, error)
	// create creates a new run file in dir, open for writing.
	create(dir string) (string, io.WriteCloser, error)
	// open opens the run file at path for reading.
	open(path string) (io.ReadCloser, error)
	// remove deletes the run file at path.
	remove(path string) error
	// removeAll deletes the run directory dir and its content.
	removeAll(dir string) error
}

// osRuns is the operating-system [runStore] under a store directory: the
// spill of a data filesystem without pagefile.DirFS. It is stateless and safe
// for concurrent use.
type osRuns struct{ parent string }

func (o osRuns) mkdir() (string, error) { return os.MkdirTemp(o.parent, indexBuildPrefix+"*") }

func (o osRuns) create(dir string) (string, io.WriteCloser, error) {
	f, err := os.CreateTemp(dir, "run-*")
	if err != nil {
		return "", nil, err
	}
	name := f.Name()
	return name, f, nil
}

func (o osRuns) open(path string) (io.ReadCloser, error) {
	return os.Open(path) //nolint:gosec // G304: a run file this build created in its private directory
}

func (o osRuns) remove(path string) error { return os.Remove(path) }

func (o osRuns) removeAll(dir string) error { return os.RemoveAll(dir) }

// spillFS is the [runStore] of one open store over its data filesystem. It
// is shared by every index build of the store and safe for concurrent use:
// names come from atomic counters, and the sweep of leftovers runs once,
// before the first run directory of the open is created.
type spillFS struct {
	fs     pagefile.FS
	dirs   pagefile.DirFS
	parent string
	sweep  func() error
	dirSeq atomic.Uint64
	runSeq atomic.Uint64
}

// newSpillFS returns the spill of the store whose data files are in parent
// over fsys, or nil when fsys does not implement pagefile.DirFS.
func newSpillFS(fsys pagefile.FS, parent string) *spillFS {
	dirs, ok := fsys.(pagefile.DirFS)
	if !ok {
		return nil
	}
	s := &spillFS{fs: fsys, dirs: dirs, parent: parent}
	s.sweep = sync.OnceValue(s.removeLeftovers)
	return s
}

// removeLeftovers removes every run directory a crashed build of an earlier
// open left in the data-file directory.
func (s *spillFS) removeLeftovers() error {
	names, err := s.dirs.ReadDir(s.parent)
	if err != nil {
		return fmt.Errorf("list data-file directory: %w", err)
	}
	for _, name := range names {
		if !strings.HasPrefix(name, indexBuildPrefix) {
			continue
		}
		if err := s.dirs.RemoveAll(filepath.Join(s.parent, name)); err != nil {
			return fmt.Errorf("remove leftover %s: %w", name, err)
		}
	}
	return nil
}

func (s *spillFS) mkdir() (string, error) {
	if err := s.sweep(); err != nil {
		return "", err
	}
	dir := filepath.Join(s.parent, indexBuildPrefix+strconv.FormatUint(s.dirSeq.Add(1), 10))
	if err := s.fs.MkdirAll(dir); err != nil {
		return "", err
	}
	return dir, nil
}

func (s *spillFS) create(dir string) (string, io.WriteCloser, error) {
	path := filepath.Join(dir, "run-"+strconv.FormatUint(s.runSeq.Add(1), 10))
	f, err := s.fs.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, pagefile.Buffered)
	if err != nil {
		return "", nil, err
	}
	return path, &runFile{f: f}, nil
}

func (s *spillFS) open(path string) (io.ReadCloser, error) {
	f, err := s.fs.OpenFile(path, os.O_RDONLY, pagefile.Buffered)
	if err != nil {
		return nil, err
	}
	return &runFile{f: f}, nil
}

func (s *spillFS) remove(path string) error { return s.fs.Remove(path) }

func (s *spillFS) removeAll(dir string) error { return s.dirs.RemoveAll(dir) }

// runFile is sequential I/O over the positional I/O of a pagefile.File: a run
// is written once from its start and read once from its start. It is owned
// by one goroutine.
type runFile struct {
	f   pagefile.File
	off int64
}

func (r *runFile) Write(p []byte) (int, error) {
	n, err := r.f.WriteAt(p, r.off)
	r.off += int64(n)
	return n, err
}

func (r *runFile) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	n, err := r.f.ReadAt(p, r.off)
	r.off += int64(n)
	if n > 0 && errors.Is(err, io.EOF) {
		err = nil
	}
	return n, err
}

func (r *runFile) Close() error { return r.f.Close() }
