package bulk

import (
	"bufio"
	"container/heap"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// build_sort.go — the external sorter of the paged bulk builder (task 3462).
//
// Records are opaque byte strings ordered by a caller comparator. They are
// accumulated in one budget-charged buffer; a full buffer is sorted and
// written as a run file (uvarint length + bytes per record) under the build's
// scratch directory, created O_EXCL through the build's filesystem
// (build_fs.go). Finishing merges the runs
// k-way with a binary heap; when there are more runs than the buffer can feed
// readers for, intermediate passes merge them into fewer, longer runs first
// (classic multi-pass external merge sort, Knuth TAOCP vol. 3 §5.4.1). A sort
// that never filled its buffer is served from memory without any file.
//
// Memory: the accumulation buffer and its index never exceed the chunk the
// sorter reserved from the build budget at creation; the merge readers use the
// same reservation (one readerBufBytes buffer per run merged at once). A
// record larger than a quarter of the chunk is refused with ErrBuildBudget
// (D11a/D14a): the budget cannot sort it.

const (
	// readerBufBytes is the read buffer of one run during a merge.
	readerBufBytes = 64 << 10
	// writerBufBytes is the write buffer of a run being written.
	writerBufBytes = 256 << 10
	// recRefBytes is the index cost of one buffered record.
	recRefBytes = 8
	// minFanIn is the smallest merge fan-in; a chunk too small for it is
	// refused at creation.
	minFanIn = 2
)

// recRef locates one buffered record.
type recRef struct{ off, n uint32 }

// sorter is one external sort. It is owned by the build goroutine and is not
// safe for concurrent use.
type sorter struct {
	cmp   func(a, b []byte) int
	acct  *memtrack.Account
	sc    *scratchSpace
	name  string
	runs  []string
	buf   []byte
	recs  []recRef
	chunk int
	held  int64
	count uint64
	done  bool
}

// newSorter returns a sorter of records ordered by cmp, writing its runs in
// sc, whose buffers are charged chunk bytes to acct.
func newSorter(acct *memtrack.Account, sc *scratchSpace, name string, chunk int, cmp func(a, b []byte) int) (*sorter, error) {
	if chunk < minFanIn*readerBufBytes {
		return nil, fmt.Errorf("%w: sort buffer %q of %d bytes is below %d", ErrBuildBudget, name, chunk, minFanIn*readerBufBytes)
	}
	if err := acct.Reserve(int64(chunk)); err != nil {
		return nil, fmt.Errorf("%w: sort buffer %q: %w", ErrBuildBudget, name, err)
	}
	return &sorter{cmp: cmp, acct: acct, sc: sc, name: name, chunk: chunk, held: int64(chunk)}, nil
}

// maxRecord returns the largest record the sorter accepts.
func (s *sorter) maxRecord() int { return s.chunk / 4 }

// add appends a copy of rec. A full buffer is sorted and written as a run
// first.
func (s *sorter) add(rec []byte) error {
	if s.done {
		return errors.New("bulk: sorter already finished")
	}
	if len(rec) > s.maxRecord() {
		// The sort buffer is three eighths of what the page cache leaves (resolveOptions).
		return fmt.Errorf("%w: a record of %d bytes exceeds the %q sort buffer: BuildOptions.MemoryBytes less the page cache must be at least %d bytes",
			ErrBuildBudget, len(rec), s.name, 11*int64(len(rec)))
	}
	if !s.room(len(rec)) {
		if err := s.spill(); err != nil {
			return err
		}
		if !s.room(len(rec)) {
			// The index capacity grown for small records leaves no room for
			// this one: drop both buffers and grow again from empty.
			s.buf, s.recs = nil, nil
			if !s.room(len(rec)) {
				return fmt.Errorf("%w: record of %d bytes does not fit the %q sort buffer", ErrBuildBudget, len(rec), s.name)
			}
		}
	}
	s.recs = append(s.recs, recRef{off: uint32(len(s.buf)), n: uint32(len(rec))}) //nolint:gosec // G115: both below the chunk, which is below 2^31
	s.buf = append(s.buf, rec...)
	s.count++
	return nil
}

// room makes room for one more record of n bytes, growing the record buffer
// and the index so that their capacities together never exceed the chunk
// (cap(buf) + recRefBytes·cap(recs) <= chunk). It reports false when the
// chunk has no room left.
func (s *sorter) room(n int) bool {
	if len(s.recs) == cap(s.recs) {
		limit := (s.chunk - cap(s.buf)) / recRefBytes
		next := min(max(2*cap(s.recs), 1024), limit)
		if next <= len(s.recs) {
			return false
		}
		grown := make([]recRef, len(s.recs), next)
		copy(grown, s.recs)
		s.recs = grown
	}
	if need := len(s.buf) + n; need > cap(s.buf) {
		limit := s.chunk - recRefBytes*cap(s.recs)
		next := min(max(2*cap(s.buf), need, 64<<10), limit)
		if next < need {
			return false
		}
		grown := make([]byte, len(s.buf), next)
		copy(grown, s.buf)
		s.buf = grown
	}
	return true
}

// sortBuffer sorts the buffered records.
func (s *sorter) sortBuffer() {
	buf := s.buf
	slices.SortFunc(s.recs, func(x, y recRef) int {
		return s.cmp(buf[x.off:x.off+x.n], buf[y.off:y.off+y.n])
	})
}

// spill sorts the buffer and writes it as one run.
func (s *sorter) spill() error {
	if len(s.recs) == 0 {
		return nil
	}
	s.sortBuffer()
	path, err := s.writeRun(func(yield func([]byte) error) error {
		for _, r := range s.recs {
			if err := yield(s.buf[r.off : r.off+r.n]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.runs = append(s.runs, path)
	s.buf = s.buf[:0]
	s.recs = s.recs[:0]
	return nil
}

// writeRun creates a run file and writes the records produced by fill.
func (s *sorter) writeRun(fill func(yield func([]byte) error) error) (path string, err error) {
	f, err := s.sc.create(s.name, "run")
	if err != nil {
		return "", fmt.Errorf("bulk: create %q run: %w", s.name, err)
	}
	path = f.path
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("bulk: close %q run: %w", s.name, cerr)
		}
		if err != nil {
			_ = s.sc.remove(path) // best effort: the scratch directory is removed with the build
		}
	}()
	w := bufio.NewWriterSize(f, writerBufBytes)
	var hdr [binary.MaxVarintLen64]byte
	err = fill(func(rec []byte) error {
		n := binary.PutUvarint(hdr[:], uint64(len(rec)))
		if _, err := w.Write(hdr[:n]); err != nil {
			return err
		}
		_, err := w.Write(rec)
		return err
	})
	if err == nil {
		err = w.Flush()
	}
	if err != nil {
		return path, fmt.Errorf("bulk: write %q run: %w", s.name, err)
	}
	return path, nil
}

// finish ends the input and returns the cursor over the sorted records,
// positioned on the first one. Intermediate merge passes run here, honouring
// ctx between runs.
func (s *sorter) finish(ctx context.Context) (*sortCursor, error) {
	if s.done {
		return nil, errors.New("bulk: sorter already finished")
	}
	s.done = true
	if len(s.runs) == 0 {
		s.sortBuffer()
		c := &sortCursor{s: s, mem: true, memIdx: -1}
		c.advance()
		return c, c.err
	}
	if err := s.spill(); err != nil {
		return nil, err
	}
	s.buf, s.recs = nil, nil
	fanIn := max(minFanIn, s.chunk/readerBufBytes)
	for len(s.runs) > fanIn {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var next []string
		for i := 0; i < len(s.runs); i += fanIn {
			group := s.runs[i:min(i+fanIn, len(s.runs))]
			if len(group) == 1 {
				next = append(next, group[0])
				continue
			}
			path, err := s.mergeRuns(ctx, group)
			if err != nil {
				return nil, err
			}
			next = append(next, path)
		}
		s.runs = next
	}
	m, err := s.openMerge(s.runs)
	if err != nil {
		return nil, err
	}
	c := &sortCursor{s: s, merge: m}
	c.advance()
	return c, c.err
}

// mergeRuns merges group into one new run and removes the inputs.
func (s *sorter) mergeRuns(ctx context.Context, group []string) (string, error) {
	m, err := s.openMerge(group)
	if err != nil {
		return "", err
	}
	var n uint64
	path, werr := s.writeRun(func(yield func([]byte) error) error {
		for {
			rec, ok, err := m.next()
			if err != nil || !ok {
				return err
			}
			if err := yield(rec); err != nil {
				return err
			}
			n++
			if n%4096 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
		}
	})
	cerr := m.close(true)
	if werr != nil {
		return "", werr
	}
	return path, cerr
}

// openMerge opens a k-way merge over the run files paths.
func (s *sorter) openMerge(paths []string) (*runMerge, error) {
	m := &runMerge{cmp: s.cmp, sc: s.sc, maxRec: s.maxRecord()}
	for _, p := range paths {
		f, err := s.sc.open(p)
		if err != nil {
			_ = m.close(false) // the open error is the one reported
			return nil, fmt.Errorf("bulk: open %q run: %w", s.name, err)
		}
		r := &runReader{f: f, path: p, br: bufio.NewReaderSize(f, readerBufBytes)}
		m.readers = append(m.readers, r)
		ok, err := r.next(m.maxRec)
		if err != nil {
			_ = m.close(false) // the read error is the one reported
			return nil, fmt.Errorf("bulk: read %q run: %w", s.name, err)
		}
		if ok {
			m.h = append(m.h, r)
		}
	}
	heap.Init(m)
	return m, nil
}

// release returns the sorter's budget reservation and removes its runs.
func (s *sorter) release() {
	for _, p := range s.runs {
		_ = s.sc.remove(p) // best effort: the scratch directory is removed with the build
	}
	s.runs = nil
	s.buf, s.recs = nil, nil
	if s.held > 0 {
		s.acct.Release(s.held)
		s.held = 0
	}
}

// runReader is one run being merged.
type runReader struct {
	f    *scratchFile
	br   *bufio.Reader
	path string
	rec  []byte
}

// next reads the reader's next record; ok is false at the end of the run.
func (r *runReader) next(maxRec int) (bool, error) {
	n, err := binary.ReadUvarint(r.br)
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if n > uint64(max(maxRec, 0)) {
		return false, fmt.Errorf("bulk: run %s holds a record of %d bytes, above %d", r.path, n, maxRec)
	}
	size := int(n) //nolint:gosec // G115: n <= maxRec, an int
	if cap(r.rec) < size {
		r.rec = make([]byte, size)
	}
	r.rec = r.rec[:size]
	if _, err := io.ReadFull(r.br, r.rec); err != nil {
		return false, fmt.Errorf("bulk: run %s truncated: %w", r.path, err)
	}
	return true, nil
}

// runMerge is a k-way merge of runs: a min-heap of the readers holding a
// record, ordered by that record.
type runMerge struct {
	cmp     func(a, b []byte) int
	sc      *scratchSpace
	readers []*runReader
	h       []*runReader
	out     []byte
	maxRec  int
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

// next returns the smallest remaining record (a copy valid until the next
// call); ok is false when every run is exhausted.
func (m *runMerge) next() ([]byte, bool, error) {
	if len(m.h) == 0 {
		return nil, false, nil
	}
	r := m.h[0]
	m.out = append(m.out[:0], r.rec...)
	ok, err := r.next(m.maxRec)
	if err != nil {
		return nil, false, err
	}
	if ok {
		heap.Fix(m, 0)
	} else {
		heap.Pop(m)
	}
	return m.out, true, nil
}

// close closes every run; remove also deletes the files.
func (m *runMerge) close(remove bool) error {
	var errs []error
	for _, r := range m.readers {
		if err := r.f.Close(); err != nil {
			errs = append(errs, err)
		}
		if remove {
			if err := m.sc.remove(r.path); err != nil {
				errs = append(errs, err)
			}
		}
	}
	m.readers, m.h = nil, nil
	return errors.Join(errs...)
}

// sortCursor walks the sorted records of a finished sorter: valid reports
// whether rec holds a record; advance moves to the next one. A read error ends
// the walk and is kept in err.
//
// A sortCursor is owned by the build goroutine; it is not safe for concurrent
// use.
type sortCursor struct {
	s      *sorter
	merge  *runMerge
	err    error
	rec    []byte
	memIdx int
	mem    bool
	valid  bool
}

// advance moves to the next record.
func (c *sortCursor) advance() {
	if c.err != nil {
		c.valid = false
		return
	}
	if c.mem {
		c.memIdx++
		if c.memIdx >= len(c.s.recs) {
			c.valid, c.rec = false, nil
			return
		}
		r := c.s.recs[c.memIdx]
		c.rec, c.valid = c.s.buf[r.off:r.off+r.n], true
		return
	}
	rec, ok, err := c.merge.next()
	if err != nil {
		c.err, c.valid = err, false
		return
	}
	c.rec, c.valid = rec, ok
}

// close ends the walk, removes the runs and returns the budget.
func (c *sortCursor) close() error {
	var err error
	if c.merge != nil {
		err = c.merge.close(true)
		c.merge = nil
	}
	c.s.release()
	c.valid = false
	return err
}
