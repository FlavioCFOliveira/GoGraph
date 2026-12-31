package bulk

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// build_spool.go — the file of the node spool (rmp #4257). Each group of nodes (build_place.go) is
// a stream of its own, and all streams share one scratch file: a stream is a chain of extents of
// spoolExtentBytes, each ending in the file offset of the next one. A stream therefore needs one
// buffer and no table that grows with the input, and it is read back in the order it was written.

const (
	// spoolExtentBytes is the size of an extent and of a stream's buffer.
	spoolExtentBytes = 16 << 10
	// spoolPayloadBytes is what an extent holds before the offset of the next one.
	spoolPayloadBytes = spoolExtentBytes - 8
)

// spoolFile is the spool being written. It is owned by the build goroutine.
type spoolFile struct {
	f   *scratchFile
	end int64 // offset of the next extent
}

// spoolStream is one stream of a spool file.
type spoolStream struct {
	buf   []byte // the extent being written; the reader uses its memory again
	first int64  // offset of the first extent
	off   int64  // offset of buf
	size  int64  // bytes of the stream
}

// extent allocates the next extent.
func (s *spoolFile) extent() int64 {
	off := s.end
	s.end += spoolExtentBytes
	return off
}

// write appends p to st.
func (s *spoolFile) write(st *spoolStream, p []byte) error {
	if st.buf == nil {
		st.buf = make([]byte, 0, spoolExtentBytes)
		st.off = s.extent()
		st.first = st.off
	}
	st.size += int64(len(p))
	for len(p) > 0 {
		if len(st.buf) == spoolPayloadBytes {
			next := s.extent()
			st.buf = binary.LittleEndian.AppendUint64(st.buf, uint64(next)) //nolint:gosec // G115: a file offset
			if err := s.flush(st); err != nil {
				return err
			}
			st.buf, st.off = st.buf[:0], next
		}
		n := min(len(p), spoolPayloadBytes-len(st.buf))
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
	buf  []byte // the memory of an extent; nil until the first read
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

// load reads the next extent.
func (r *streamReader) load() error {
	n := min(r.left, spoolPayloadBytes)
	ext := r.buf[:n]
	if r.left > n {
		ext = r.buf[:spoolExtentBytes]
	}
	// A read that ends at the end of the file may report io.EOF with all its bytes.
	if got, err := r.f.f.ReadAt(ext, r.off); got < len(ext) {
		if err == nil || errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return err
	}
	if r.left > n {
		r.off = int64(binary.LittleEndian.Uint64(ext[spoolPayloadBytes:])) //nolint:gosec // G115: written from a file offset
	}
	r.data, r.left = ext[:n], r.left-n
	return nil
}
