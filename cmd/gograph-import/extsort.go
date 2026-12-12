package main

import (
	"bufio"
	"container/heap"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
)

// extsort.go — the bounded-memory external sorter of the import pipeline.
//
// Records are opaque byte strings ordered by a caller comparator. They are
// accumulated in one buffer of at most sortChunkBytes (records plus their
// index); a full buffer is sorted and written as a run file (uvarint length +
// bytes per record), mode 0600, under the import's scratch directory. Finishing
// merges the runs k-way with a binary heap; when there are more runs than
// maxFanIn, intermediate passes merge them into fewer, longer runs first
// (multi-pass external merge sort, Knuth TAOCP vol. 3 §5.4.1). A sort that
// never filled its buffer is served from memory without any file. The pattern
// is the one of store/bulk/build_sort.go, kept local because that sorter is
// unexported.

const (
	// sortChunkBytes bounds one sorter's buffer: record bytes plus
	// recSpanBytes per record.
	sortChunkBytes = 64 << 20
	// recSpanBytes is the index cost charged per buffered record.
	recSpanBytes = 16
	// maxFanIn bounds the runs merged at once, and so the run files open at
	// once and the merge's read buffers (maxFanIn × runBufBytes).
	maxFanIn = 64
	// runBufBytes is the read and write buffer of one run file.
	runBufBytes = 64 << 10
)

// span locates one buffered record in extSorter.buf.
type span struct{ off, n int }

// extSorter is one external sort. It is owned by one goroutine and is not
// safe for concurrent use.
type extSorter struct {
	cmp   func(a, b []byte) int
	dir   string
	buf   []byte
	recs  []span
	runs  []string
	count uint64
}

// newExtSorter returns a sorter of records ordered by cmp whose run files are
// created under dir.
func newExtSorter(dir string, cmp func(a, b []byte) int) *extSorter {
	return &extSorter{cmp: cmp, dir: dir}
}

// add appends a copy of rec. A record that cannot share the buffer with
// another is written as a run of its own, so no record size is refused: its
// bytes are already in memory at the caller.
func (s *extSorter) add(rec []byte) error {
	s.count++
	if len(rec)+recSpanBytes > sortChunkBytes {
		if err := s.spill(); err != nil {
			return err
		}
		return s.appendRun(func(w *bufio.Writer) error { return writeRecord(w, rec) })
	}
	if len(s.buf)+len(rec)+(len(s.recs)+1)*recSpanBytes > sortChunkBytes {
		if err := s.spill(); err != nil {
			return err
		}
	}
	s.recs = append(s.recs, span{off: len(s.buf), n: len(rec)})
	s.buf = append(s.buf, rec...)
	return nil
}

// sortBuffer orders the buffered records.
func (s *extSorter) sortBuffer() {
	slices.SortFunc(s.recs, func(a, b span) int {
		return s.cmp(s.buf[a.off:a.off+a.n], s.buf[b.off:b.off+b.n])
	})
}

// spill sorts the buffer and writes it as a run; an empty buffer writes
// nothing. The buffer's memory is kept for the next records.
func (s *extSorter) spill() error {
	if len(s.recs) == 0 {
		return nil
	}
	s.sortBuffer()
	err := s.appendRun(func(w *bufio.Writer) error {
		for _, r := range s.recs {
			if err := writeRecord(w, s.buf[r.off:r.off+r.n]); err != nil {
				return err
			}
		}
		return nil
	})
	s.buf, s.recs = s.buf[:0], s.recs[:0]
	return err
}

// appendRun writes a run file and appends it to s.runs.
func (s *extSorter) appendRun(fill func(w *bufio.Writer) error) error {
	path, err := s.writeRun(fill)
	if err != nil {
		return err
	}
	s.runs = append(s.runs, path)
	return nil
}

// writeRun creates a run file under s.dir, fills it and returns its path; on
// error the file is removed.
func (s *extSorter) writeRun(fill func(w *bufio.Writer) error) (string, error) {
	f, err := os.CreateTemp(s.dir, "run-*")
	if err != nil {
		return "", fmt.Errorf("sort run: %w", err)
	}
	path := f.Name()
	w := bufio.NewWriterSize(f, runBufBytes)
	err = fill(w)
	if err == nil {
		err = w.Flush()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", errors.Join(fmt.Errorf("sort run: %w", err), os.Remove(path)) //nolint:gosec // G703: path is the name os.CreateTemp returned under the private scratch directory
	}
	return path, nil
}

// writeRecord writes one length-prefixed record.
func writeRecord(w *bufio.Writer, rec []byte) error {
	var hdr [binary.MaxVarintLen64]byte
	if _, err := w.Write(hdr[:binary.PutUvarint(hdr[:], uint64(len(rec)))]); err != nil {
		return err
	}
	_, err := w.Write(rec)
	return err
}

// finish ends the input and returns a cursor over the records in order. The
// sorter must not be used afterwards; the cursor owns its files.
func (s *extSorter) finish(ctx context.Context) (*sortCursor, error) {
	if len(s.runs) == 0 {
		s.sortBuffer()
		return &sortCursor{mem: s}, nil
	}
	if err := s.spill(); err != nil {
		return nil, s.abort(err)
	}
	s.buf, s.recs = nil, nil
	for len(s.runs) > maxFanIn {
		if err := ctx.Err(); err != nil {
			return nil, s.abort(err)
		}
		var next []string
		for i := 0; i < len(s.runs); i += maxFanIn {
			group := s.runs[i:min(i+maxFanIn, len(s.runs))]
			path, err := s.mergeGroup(ctx, group)
			if err != nil {
				s.runs = append(next, s.runs[i:]...)
				return nil, s.abort(err)
			}
			next = append(next, path)
		}
		s.runs = next
	}
	m, err := openMerge(s.runs, s.cmp)
	if err != nil {
		return nil, s.abort(err)
	}
	return &sortCursor{merge: m, runs: s.runs}, nil
}

// abort removes every run file and returns err joined with the removal
// errors.
func (s *extSorter) abort(err error) error {
	return errors.Join(err, s.discard())
}

// discard releases the buffer and removes the run files of a sorter that will
// not be finished.
func (s *extSorter) discard() error {
	s.buf, s.recs = nil, nil
	err := removeAll(s.runs)
	s.runs = nil
	return err
}

// mergeGroup merges the runs of group into one new run and removes them.
func (s *extSorter) mergeGroup(ctx context.Context, group []string) (string, error) {
	m, err := openMerge(group, s.cmp)
	if err != nil {
		return "", err
	}
	path, err := s.writeRun(func(w *bufio.Writer) error {
		for n := 0; ; n++ {
			if n%4096 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			rec, ok, err := m.next()
			if err != nil || !ok {
				return err
			}
			if err := writeRecord(w, rec); err != nil {
				return err
			}
		}
	})
	if cerr := m.close(); cerr != nil {
		if err == nil {
			err = errors.Join(cerr, removeAll([]string{path}))
		} else {
			err = errors.Join(err, cerr)
		}
	}
	if err != nil {
		return "", err
	}
	if rerr := removeAll(group); rerr != nil {
		return "", errors.Join(rerr, removeAll([]string{path}))
	}
	return path, nil
}

// removeAll removes the files of paths.
func removeAll(paths []string) error {
	var errs []error
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) { //nolint:gosec // G703: run files are names os.CreateTemp returned under the private scratch directory
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// runReader reads one run file.
type runReader struct {
	f   *os.File
	r   *bufio.Reader
	rec []byte
}

// next reads the next record into rr.rec; ok is false at the end.
func (rr *runReader) next() (bool, error) {
	n, err := binary.ReadUvarint(rr.r)
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("sort run %s: %w", rr.f.Name(), err)
	}
	// A run holds only records this process wrote, each no longer than a
	// record it held in memory; a length beyond int is corruption.
	if n > uint64(maxInt) {
		return false, fmt.Errorf("sort run %s: record length %d out of range", rr.f.Name(), n)
	}
	rr.rec = slices.Grow(rr.rec[:0], int(n))[:n]
	if _, err := io.ReadFull(rr.r, rr.rec); err != nil {
		return false, fmt.Errorf("sort run %s: %w", rr.f.Name(), err)
	}
	return true, nil
}

// maxInt is the largest int.
const maxInt = int(^uint(0) >> 1)

// runMerge is a k-way merge of run files: a min-heap of readers positioned
// on their current record.
type runMerge struct {
	cmp  func(a, b []byte) int
	h    []*runReader
	all  []*runReader
	last *runReader
}

func (m *runMerge) Len() int           { return len(m.h) }
func (m *runMerge) Less(i, j int) bool { return m.cmp(m.h[i].rec, m.h[j].rec) < 0 }
func (m *runMerge) Swap(i, j int)      { m.h[i], m.h[j] = m.h[j], m.h[i] }
func (m *runMerge) Push(x any)         { m.h = append(m.h, x.(*runReader)) } //nolint:forcetypeassert // heap.Interface contract: only *runReader is pushed
func (m *runMerge) Pop() any {
	r := m.h[len(m.h)-1]
	m.h = m.h[:len(m.h)-1]
	return r
}

// openMerge opens paths and positions each on its first record.
func openMerge(paths []string, cmp func(a, b []byte) int) (*runMerge, error) {
	m := &runMerge{cmp: cmp, h: make([]*runReader, 0, len(paths)), all: make([]*runReader, 0, len(paths))}
	for _, p := range paths {
		f, err := os.Open(p) //nolint:gosec // p is a run file this process created under its own 0700 scratch directory
		if err != nil {
			return nil, errors.Join(fmt.Errorf("sort run: %w", err), m.close())
		}
		rr := &runReader{f: f, r: bufio.NewReaderSize(f, runBufBytes)}
		m.all = append(m.all, rr)
		ok, err := rr.next()
		if err != nil {
			return nil, errors.Join(err, m.close())
		}
		if ok {
			m.h = append(m.h, rr)
		}
	}
	heap.Init(m)
	return m, nil
}

// next returns the smallest pending record, valid until the following call.
func (m *runMerge) next() ([]byte, bool, error) {
	if m.last != nil {
		ok, err := m.last.next()
		if err != nil {
			return nil, false, err
		}
		if ok {
			heap.Fix(m, 0)
		} else {
			heap.Pop(m)
		}
		m.last = nil
	}
	if len(m.h) == 0 {
		return nil, false, nil
	}
	m.last = m.h[0]
	return m.last.rec, true, nil
}

// close closes every run file (they are read-only here).
func (m *runMerge) close() error {
	var errs []error
	for _, rr := range m.all {
		if err := rr.f.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	m.all, m.h = nil, nil
	return errors.Join(errs...)
}

// sortCursor iterates a finished sort, from memory or from a merge of runs.
// It is owned by one goroutine and is not safe for concurrent use.
type sortCursor struct {
	mem   *extSorter
	merge *runMerge
	runs  []string
	pos   int
}

// next returns the next record, valid until the following call; ok is false
// at the end.
func (c *sortCursor) next() ([]byte, bool, error) {
	if c.mem != nil {
		if c.pos == len(c.mem.recs) {
			return nil, false, nil
		}
		r := c.mem.recs[c.pos]
		c.pos++
		return c.mem.buf[r.off : r.off+r.n], true, nil
	}
	if c.merge == nil {
		return nil, false, nil
	}
	return c.merge.next()
}

// close releases the cursor's memory and removes its run files. It is
// idempotent.
func (c *sortCursor) close() error {
	c.mem = nil
	var err error
	if c.merge != nil {
		err = c.merge.close()
		c.merge = nil
	}
	err = errors.Join(err, removeAll(c.runs))
	c.runs = nil
	return err
}
