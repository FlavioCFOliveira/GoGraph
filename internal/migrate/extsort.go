package migrate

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

// extsort.go — the external sorter of the migration (task 3465).
//
// Copied from store/bulk/build_sort.go (same module, task 3462) and adapted:
// the buffers are bounded by the chunk given at creation instead of a
// memtrack reservation, because the migration splits one memory budget
// between the builder and its own sorts up front. Records are opaque byte
// strings ordered by a caller comparator. They are accumulated in one buffer;
// a full buffer is sorted and written as a run file (uvarint length + bytes
// per record) under the migration's scratch directory, created 0600 by
// os.CreateTemp. Finishing merges the runs k-way with a binary heap; when
// there are more runs than the buffer can feed readers for, intermediate
// passes merge them into fewer, longer runs first (classic multi-pass external
// merge sort, Knuth TAOCP vol. 3 §5.4.1). A sort that never filled its buffer
// is served from memory without any file.
//
// Memory: the accumulation buffer and its index never exceed the chunk; the
// merge readers use the same bound (one readerBufBytes buffer per run merged
// at once).
//
// A record larger than a quarter of the chunk, which a value of a few MiB makes, goes to a
// file beside the runs as it is; the sort carries its first largeKeyBytes bytes and its
// place there. So a sort holds one large record at a time, in the cursor, whatever their
// number: that one is memory beside the chunk, as it was at the caller of add. The first
// largeKeyBytes bytes of a record decide its order: every record of this package has a
// sequence number, a slot position or both in its first 35 bytes (rmp #4062).

const (
	// readerBufBytes is the read buffer of one run during a merge.
	readerBufBytes = 64 << 10
	// writerBufBytes is the write buffer of a run being written.
	writerBufBytes = 256 << 10
	// recRefBytes is the index cost of one buffered record.
	recRefBytes = 12
	// largeKeyBytes is the part of a large record that the sort compares.
	largeKeyBytes = 64
	// largeRefBytes is the length of what the sort carries for a large record: its key,
	// and its offset and length in the file of the large records.
	largeRefBytes = largeKeyBytes + 16
	// minFanIn is the smallest merge fan-in; a chunk too small for it is
	// refused at creation.
	minFanIn = 2
)

// recRef locates one buffered record. large marks the reference to a large one.
type recRef struct {
	off, n uint32
	large  bool
}

// sorter is one external sort. It is owned by the migration goroutine and is
// not safe for concurrent use.
type sorter struct {
	cmp   func(a, b []byte) int
	dir   string
	name  string
	runs  []string
	buf   []byte
	recs  []recRef
	chunk int
	count uint64
	done  bool

	large     *os.File // the large records, one after the other; nil without any
	largeSize int64
}

// newSorter returns a sorter of records ordered by cmp, writing its runs under
// dir, whose buffers never exceed chunk bytes.
func newSorter(dir, name string, chunk int, cmp func(a, b []byte) int) (*sorter, error) {
	if chunk < minFanIn*readerBufBytes {
		return nil, fmt.Errorf("%w: sort buffer %q of %d bytes is below %d", ErrBudget, name, chunk, minFanIn*readerBufBytes)
	}
	return &sorter{cmp: cmp, dir: dir, name: name, chunk: chunk}, nil
}

// maxRecord returns the largest record the sorter keeps in its buffer.
func (s *sorter) maxRecord() int { return s.chunk / 4 }

// add appends a copy of rec. A full buffer is sorted and written as a run
// first.
func (s *sorter) add(rec []byte) error {
	if s.done {
		return errors.New("migrate: sorter already finished")
	}
	if len(rec) <= s.maxRecord() {
		return s.addBuffered(rec, false)
	}
	if s.large == nil {
		f, err := os.CreateTemp(s.dir, s.name+"-*.large")
		if err != nil {
			return fmt.Errorf("migrate: create %q large records: %w", s.name, err)
		}
		s.large = f
	}
	if _, err := s.large.WriteAt(rec, s.largeSize); err != nil {
		return fmt.Errorf("migrate: write %q large record: %w", s.name, err)
	}
	var ref [largeRefBytes]byte
	copy(ref[:], rec[:largeKeyBytes])
	binary.BigEndian.PutUint64(ref[largeKeyBytes:], uint64(s.largeSize)) //nolint:gosec // G115: a file offset
	binary.BigEndian.PutUint64(ref[largeKeyBytes+8:], uint64(len(rec)))
	s.largeSize += int64(len(rec))
	return s.addBuffered(ref[:], true)
}

// readLarge reads the large record that ref names into buf.
func (s *sorter) readLarge(ref, buf []byte) ([]byte, error) {
	if len(ref) != largeRefBytes || s.large == nil {
		return nil, fmt.Errorf("%w: reference of %d bytes to a large %q record", ErrScratchCorrupt, len(ref), s.name)
	}
	off, n := binary.BigEndian.Uint64(ref[largeKeyBytes:]), binary.BigEndian.Uint64(ref[largeKeyBytes+8:])
	if size := uint64(s.largeSize); n > size || off > size-n { //nolint:gosec // G115: never negative
		return nil, fmt.Errorf("%w: large %q record at %d of %d bytes, beyond %d", ErrScratchCorrupt, s.name, off, n, size)
	}
	buf = slices.Grow(buf[:0], int(n))[:n]                     //nolint:gosec // G115: the length of a slice that was in memory
	if _, err := s.large.ReadAt(buf, int64(off)); err != nil { //nolint:gosec // G115: within the file
		return nil, fmt.Errorf("migrate: read %q large record: %w", s.name, err)
	}
	return buf, nil
}

// addBuffered is [sorter.add] for what the buffer holds: a record, or the reference to a
// large one.
func (s *sorter) addBuffered(rec []byte, large bool) error {
	if !s.room(len(rec)) {
		if err := s.spill(); err != nil {
			return err
		}
		if !s.room(len(rec)) {
			// The index capacity grown for small records leaves no room for
			// this one: drop both buffers and grow again from empty.
			s.buf, s.recs = nil, nil
			if !s.room(len(rec)) {
				return fmt.Errorf("%w: record of %d bytes does not fit the %q sort buffer", ErrBudget, len(rec), s.name)
			}
		}
	}
	s.recs = append(s.recs, recRef{off: uint32(len(s.buf)), n: uint32(len(rec)), large: large}) //nolint:gosec // G115: both below the chunk, which is below 2^31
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
	path, err := s.writeRun(func(yield func([]byte, bool) error) error {
		for _, r := range s.recs {
			if err := yield(s.buf[r.off:r.off+r.n], r.large); err != nil {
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

// writeRun creates a run file and writes the records produced by fill. The length before
// each record has a low bit that marks the reference to a large one.
func (s *sorter) writeRun(fill func(yield func(rec []byte, large bool) error) error) (path string, err error) {
	f, err := os.CreateTemp(s.dir, s.name+"-*.run")
	if err != nil {
		return "", fmt.Errorf("migrate: create %q run: %w", s.name, err)
	}
	path = f.Name()
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("migrate: close %q run: %w", s.name, cerr)
		}
		if err != nil {
			_ = os.Remove(path) // best effort: the scratch directory is removed with the migration
		}
	}()
	w := bufio.NewWriterSize(f, writerBufBytes)
	var hdr [binary.MaxVarintLen64]byte
	err = fill(func(rec []byte, large bool) error {
		head := uint64(len(rec)) << 1
		if large {
			head |= 1
		}
		n := binary.PutUvarint(hdr[:], head)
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
		return path, fmt.Errorf("migrate: write %q run: %w", s.name, err)
	}
	return path, nil
}

// finish ends the input and returns the cursor over the sorted records,
// positioned on the first one. Intermediate merge passes run here, honouring
// ctx between runs.
func (s *sorter) finish(ctx context.Context) (*sortCursor, error) {
	if s.done {
		return nil, errors.New("migrate: sorter already finished")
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
	path, werr := s.writeRun(func(yield func([]byte, bool) error) error {
		for {
			rec, large, ok, err := m.next()
			if err != nil || !ok {
				return err
			}
			if err := yield(rec, large); err != nil {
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
	m := &runMerge{cmp: s.cmp, maxRec: s.maxRecord()}
	for _, p := range paths {
		f, err := os.Open(p) //nolint:gosec // G304: a run file this sorter created under the migration's scratch directory
		if err != nil {
			_ = m.close(false) // the open error is the one reported
			return nil, fmt.Errorf("migrate: open %q run: %w", s.name, err)
		}
		r := &runReader{f: f, path: p, br: bufio.NewReaderSize(f, readerBufBytes)}
		m.readers = append(m.readers, r)
		ok, err := r.next(m.maxRec)
		if err != nil {
			_ = m.close(false) // the read error is the one reported
			return nil, fmt.Errorf("migrate: read %q run: %w", s.name, err)
		}
		if ok {
			m.h = append(m.h, r)
		}
	}
	heap.Init(m)
	return m, nil
}

// release drops the sorter's buffers and removes its runs.
func (s *sorter) release() {
	for _, p := range s.runs {
		_ = os.Remove(p) // best effort: the scratch directory is removed with the migration
	}
	s.runs = nil
	s.buf, s.recs = nil, nil
	if s.large != nil {
		_ = s.large.Close() // every byte needed was read; best effort, as above
		_ = os.Remove(s.large.Name())
		s.large = nil
	}
}

// runReader is one run being merged.
type runReader struct {
	f    *os.File
	br   *bufio.Reader
	path string
	rec  []byte
	// large tells that rec is the reference to a large record.
	large bool
}

// next reads the reader's next record; ok is false at the end of the run.
func (r *runReader) next(maxRec int) (bool, error) {
	head, err := binary.ReadUvarint(r.br)
	n := head >> 1
	r.large = head&1 != 0
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if n > uint64(max(maxRec, 0)) {
		return false, fmt.Errorf("migrate: run %s holds a record of %d bytes, above %d", r.path, n, maxRec)
	}
	size := int(n)
	if cap(r.rec) < size {
		r.rec = make([]byte, size)
	}
	r.rec = r.rec[:size]
	if _, err := io.ReadFull(r.br, r.rec); err != nil {
		return false, fmt.Errorf("migrate: run %s truncated: %w", r.path, err)
	}
	return true, nil
}

// runMerge is a k-way merge of runs: a min-heap of the readers holding a
// record, ordered by that record.
type runMerge struct {
	cmp     func(a, b []byte) int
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
// call) and whether it is the reference to a large one; ok is false when every run is
// exhausted.
func (m *runMerge) next() (rec []byte, large, ok bool, err error) {
	if len(m.h) == 0 {
		return nil, false, false, nil
	}
	r := m.h[0]
	m.out = append(m.out[:0], r.rec...)
	large = r.large
	ok, err = r.next(m.maxRec)
	if err != nil {
		return nil, false, false, err
	}
	if ok {
		heap.Fix(m, 0)
	} else {
		heap.Pop(m)
	}
	return m.out, large, true, nil
}

// close closes every run; remove also deletes the files.
func (m *runMerge) close(remove bool) error {
	var errs []error
	for _, r := range m.readers {
		if err := r.f.Close(); err != nil {
			errs = append(errs, err)
		}
		if remove {
			if err := os.Remove(r.path); err != nil && !errors.Is(err, os.ErrNotExist) {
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
// A sortCursor is owned by the migration goroutine; it is not safe for concurrent
// use.
type sortCursor struct {
	s      *sorter
	merge  *runMerge
	err    error
	rec    []byte
	big    []byte // the buffer of the large records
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
		c.set(c.s.buf[r.off:r.off+r.n], r.large)
		return
	}
	rec, large, ok, err := c.merge.next()
	if err != nil || !ok {
		c.rec, c.err, c.valid = nil, err, false
		return
	}
	c.set(rec, large)
}

// set makes rec, or the large record it refers to, the current one.
func (c *sortCursor) set(rec []byte, large bool) {
	if large {
		if c.big, c.err = c.s.readLarge(rec, c.big); c.err != nil {
			c.rec, c.valid = nil, false
			return
		}
		rec = c.big
	}
	c.rec, c.valid = rec, true
}

// close ends the walk, removes the runs and drops the buffers.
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
