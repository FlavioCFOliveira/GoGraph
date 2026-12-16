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
	"os"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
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
// the fan-in, each reader's buffer. Run files live in a private directory
// (mode 0700, files 0600) under the store directory and are removed by
// release. Prior art: the external sorter of the paged bulk builder
// (store/bulk/build_sort.go) and PostgreSQL REL_18_7 tuplesort.c (sorted runs,
// k-way merge) — insight only.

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
	// sortRecHeader is the header of one entry: key length u16, flags u16.
	sortRecHeader = 4
)

// errSortCorrupt reports a run file that does not decode: the store's own
// scratch was damaged.
var errSortCorrupt = errors.New("paged: index build run file corrupt")

// keySorter is the external sort of one index build. It is owned by the
// build's goroutine and is not safe for concurrent use.
type keySorter struct {
	parent string // the store directory, parent of the run directory
	dir    string // the run directory, created at the first spill
	mem    *memtrack.Local
	chunk  int
	arena  []byte
	refs   []uint32 // offsets of the chunk's records in arena
	runs   []string
	held   int64 // bytes charged to mem
}

// newKeySorter returns a sorter whose chunk is charged to mem (nil: not
// tracked) and whose runs live under parent.
func newKeySorter(parent string, mem *memtrack.Local, chunk int) *keySorter {
	return &keySorter{parent: parent, mem: mem, chunk: max(chunk, sortMinChunkBytes)}
}

// charge records n more bytes held in the budget.
func (s *keySorter) charge(n int) error {
	if s.mem == nil || n <= 0 {
		return nil
	}
	if err := s.mem.Grow(int64(n)); err != nil {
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

// spill sorts the chunk and writes it as a run file.
func (s *keySorter) spill() error {
	if len(s.refs) == 0 {
		return nil
	}
	s.sortChunk()
	path, err := s.writeRun(func(w *bufio.Writer) error {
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

// writeRun creates a new run file and fills it through fill.
func (s *keySorter) writeRun(fill func(w *bufio.Writer) error) (path string, err error) {
	if s.dir == "" {
		if s.dir, err = os.MkdirTemp(s.parent, ".index-build-*"); err != nil {
			return "", fmt.Errorf("paged: index build scratch directory: %w", err)
		}
	}
	f, err := os.CreateTemp(s.dir, "run-*")
	if err != nil {
		return "", fmt.Errorf("paged: index build run file: %w", err)
	}
	path = f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(path) // best effort: release removes the directory
		}
	}()
	w := bufio.NewWriterSize(f, sortIOBuffer)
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
// run, in several passes when there are more than sortMaxFanIn.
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
	// The chunk is no longer needed: give its memory back before the merge.
	s.arena, s.refs = nil, nil
	s.uncharge()
	// The merge holds one buffer per run read and one for the run written.
	if err := s.charge((sortMaxFanIn + 1) * sortIOBuffer); err != nil {
		return nil, err
	}
	for len(s.runs) > sortMaxFanIn {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		group := s.runs[:sortMaxFanIn]
		path, err := s.writeRun(func(w *bufio.Writer) error {
			return mergeRuns(ctx, group, func(k []byte, f btree.EntryFlags) error {
				return writeRec(w, k, f)
			})
		})
		if err != nil {
			return nil, err
		}
		for _, p := range group {
			_ = os.Remove(p) // merged: release removes what remains
		}
		s.runs = append(s.runs[sortMaxFanIn:], path)
	}
	runs := s.runs
	return func(yield func(btree.Entry, error) bool) {
		stop := errors.New("stop")
		err := mergeRuns(ctx, runs, func(k []byte, f btree.EntryFlags) error {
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
	err := os.RemoveAll(s.dir)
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
	f   *os.File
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

// mergeRuns merges paths (each sorted) and hands every record to emit in
// ascending key order. It honours ctx.
func mergeRuns(ctx context.Context, paths []string, emit func(k []byte, f btree.EntryFlags) error) (err error) {
	h := make(runHeap, 0, len(paths))
	defer func() {
		for _, r := range h {
			if cerr := r.f.Close(); err == nil && cerr != nil {
				err = cerr
			}
		}
	}()
	for _, p := range paths {
		f, err := os.Open(p) //nolint:gosec // G304: a run file this build created in its private directory
		if err != nil {
			return fmt.Errorf("paged: open index build run: %w", err)
		}
		r := &runReader{f: f, r: bufio.NewReaderSize(f, sortIOBuffer)}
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
