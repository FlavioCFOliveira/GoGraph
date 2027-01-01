package bulk

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// build_spool.go — the file of the node spool (rmp #4257). Each group of nodes (build_place.go) is
// a stream of its own, and all streams share one scratch file: a stream is a chain of extents of
// one size, each ending in the file offset of the next one. A stream therefore needs one
// buffer and no table that grows with the input, and it is read back in the order it was written.
// An extent is written and read with one call, so it is as large as the budget lets it be.

const (
	// minSpoolExtentBytes and maxSpoolExtentBytes bound the size of an extent, which is also that
	// of a stream's buffer.
	minSpoolExtentBytes = 16 << 10
	maxSpoolExtentBytes = 128 << 10
	// spoolLinkBytes is the size of the offset of the next extent, at the end of an extent.
	spoolLinkBytes = 8
)

// spoolFile is the spool being written. It is owned by the build goroutine.
type spoolFile struct {
	f      *scratchFile
	extent int   // bytes of an extent
	end    int64 // offset of the next extent
}

// spoolStream is one stream of a spool file.
type spoolStream struct {
	buf   []byte // the extent being written; the reader uses its memory again
	first int64  // offset of the first extent
	off   int64  // offset of buf
	size  int64  // bytes of the stream
}

// next allocates the next extent.
func (s *spoolFile) next() int64 {
	off := s.end
	s.end += int64(s.extent)
	return off
}

// reserve returns the buffer of st, to which the caller may append n bytes and store it back, with
// [spoolStream.appended]; nil when the extent has no room for them.
func (s *spoolFile) reserve(st *spoolStream, n int) []byte {
	if st.buf == nil {
		st.buf = make([]byte, 0, s.extent)
		st.off = s.next()
		st.first = st.off
	}
	if len(st.buf)+n > s.extent-spoolLinkBytes {
		return nil
	}
	return st.buf
}

// appended takes back the buffer of [spoolFile.reserve].
func (st *spoolStream) appended(buf []byte) {
	st.size += int64(len(buf) - len(st.buf))
	st.buf = buf
}

// write appends p to st.
func (s *spoolFile) write(st *spoolStream, p []byte) error {
	if b := s.reserve(st, len(p)); b != nil {
		st.appended(append(b, p...))
		return nil
	}
	payload := s.extent - spoolLinkBytes
	st.size += int64(len(p))
	for len(p) > 0 {
		if len(st.buf) == payload {
			next := s.next()
			st.buf = binary.LittleEndian.AppendUint64(st.buf, uint64(next)) //nolint:gosec // G115: a file offset
			if err := s.flush(st); err != nil {
				return err
			}
			st.buf, st.off = st.buf[:0], next
		}
		n := min(len(p), payload-len(st.buf))
		st.buf = append(st.buf, p[:n]...)
		p = p[n:]
	}
	return nil
}

// flush writes the extent being filled.
func (s *spoolFile) flush(st *spoolStream) error {
	if len(st.buf) == 0 {
		return nil
	}
	if _, err := s.f.f.WriteAt(st.buf, st.off); err != nil {
		return fmt.Errorf("bulk: write node spool: %w", err)
	}
	return nil
}

// streamReader reads one stream from its start. It implements io.Reader.
type streamReader struct {
	f    *scratchFile
	buf  []byte // the memory of an extent, of that capacity
	data []byte // bytes of the extent not read yet
	off  int64  // offset of the next extent
	left int64  // bytes of the stream after data
}

// reader returns a reader of st, whose writer has ended.
func (st *spoolStream) reader(f *scratchFile) streamReader {
	return streamReader{f: f, buf: st.buf, off: st.first, left: st.size}
}

// Read implements io.Reader.
func (r *streamReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.data) == 0 {
		if r.left == 0 {
			return 0, io.EOF
		}
		if err := r.load(); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// window reads the next n bytes without a copy: they lie in the buffer of the extent, where the bytes up
// to most stay valid until more is read than these. It returns nil, and reads nothing, when the extent
// does not hold them.
func (r *streamReader) window(n, most int) []byte {
	if len(r.data) < most || n == 0 {
		return nil
	}
	b := r.data[:n:n]
	r.data = r.data[n:]
	return b
}

// load reads the next extent.
func (r *streamReader) load() error {
	payload := cap(r.buf) - spoolLinkBytes
	n := min(r.left, int64(payload))
	ext := r.buf[:n]
	if r.left > n {
		ext = r.buf[:cap(r.buf)]
	}
	// A read that ends at the end of the file may report io.EOF with all its bytes.
	if got, err := r.f.f.ReadAt(ext, r.off); got < len(ext) {
		if err == nil || errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return err
	}
	if r.left > n {
		r.off = int64(binary.LittleEndian.Uint64(ext[payload:])) //nolint:gosec // G115: written from a file offset
	}
	r.data, r.left = ext[:n], r.left-n
	return nil
}
