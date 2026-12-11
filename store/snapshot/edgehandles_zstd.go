package snapshot

// edgehandles_zstd.go — the zstd stream of edgehandles.bin format versions 2
// and 3 (rmp #3138, #3153): the pooled encoder the writer compresses the payload
// with, and the bounded payload reader both loaders decode it through.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// edgeHandlesZstdWindow is the zstd window of the version-2 stream: the
// writer's window (the SpeedFastest default, stated explicitly so the reader's
// bound and the writer cannot drift apart) and the reader's cap on the window
// and on the decoder memory a frame may demand. A frame that declares a larger
// window, or a single-segment frame whose content size exceeds it, is refused
// before any history is allocated.
const edgeHandlesZstdWindow = 4 << 20

// edgeHandlesMaxPayload bounds the decompressed payload length a version-2
// header may declare. The payload is decoded as a stream, so the bound limits
// decode work, not memory; memory is bounded by the window and the per-value
// caps of the record reader.
const edgeHandlesMaxPayload uint64 = 1 << 40

// edgeHandlesMinRecordLen is the smallest encoded record: src, dst and handle
// (24 bytes), a label count and a property count (4 bytes each).
const edgeHandlesMinRecordLen = 32

// edgeHandlesEncoders pools zstd encoders for [WriteEdgeHandles]. An encoder
// is used by one goroutine between a get and a put; the pool itself is safe for
// concurrent use. Encoder concurrency 1 disables asynchronous compression, so a
// pooled encoder owns no goroutine and dropping it from the pool leaks nothing.
var edgeHandlesEncoders sync.Pool

// getEdgeHandlesEncoder returns a pooled encoder reset to write to w with the
// given frame content size, or a new one.
func getEdgeHandlesEncoder(w io.Writer, contentSize int64) (*zstd.Encoder, error) {
	metrics.IncCounter("store.pool.edge_handles_encoders.get", 1)
	if enc, ok := edgeHandlesEncoders.Get().(*zstd.Encoder); ok {
		enc.ResetContentSize(w, contentSize)
		return enc, nil
	}
	metrics.IncCounter("store.pool.edge_handles_encoders.new", 1)
	enc, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.SpeedFastest),
		zstd.WithEncoderConcurrency(1),
		zstd.WithWindowSize(edgeHandlesZstdWindow),
	)
	if err != nil {
		return nil, fmt.Errorf("snapshot: edgehandles zstd encoder: %w", err)
	}
	enc.ResetContentSize(w, contentSize)
	return enc, nil
}

// putEdgeHandlesEncoder drops enc's reference to its writer and returns it to
// the pool.
func putEdgeHandlesEncoder(enc *zstd.Encoder) {
	enc.Reset(nil)
	metrics.IncCounter("store.pool.edge_handles_encoders.put", 1)
	edgeHandlesEncoders.Put(enc)
}

// edgeHandlesDecoder is a pooled version-2 payload reader: a synchronous zstd
// decoder, the limit that holds the decoded stream to the declared payload
// length, and the buffered reader the record reader consumes. It is used by one
// goroutine between [getEdgeHandlesDecoder] and [edgeHandlesPayload.release].
type edgeHandlesDecoder struct {
	dec    *zstd.Decoder
	br     *bufio.Reader
	lim    io.LimitedReader
	groups ehGroupReader // the row-group reader of a version-3 payload
}

// edgeHandlesDecoders pools [edgeHandlesDecoder] values. The pool is safe for
// concurrent use. Decoder concurrency 1 decodes synchronously, so a pooled
// decoder owns no goroutine and dropping it from the pool leaks nothing.
var edgeHandlesDecoders sync.Pool

// getEdgeHandlesDecoder returns a pooled decoder reset to decode src, its
// output limited to payloadLen bytes, or a new one.
func getEdgeHandlesDecoder(src io.Reader, payloadLen uint64) (*edgeHandlesDecoder, error) {
	metrics.IncCounter("store.pool.edge_handles_decoders.get", 1)
	d, ok := edgeHandlesDecoders.Get().(*edgeHandlesDecoder)
	if !ok {
		metrics.IncCounter("store.pool.edge_handles_decoders.new", 1)
		dec, err := zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxWindow(edgeHandlesZstdWindow),
			zstd.WithDecoderMaxMemory(edgeHandlesZstdWindow),
		)
		if err != nil {
			return nil, fmt.Errorf("zstd decoder: %w", err)
		}
		d = &edgeHandlesDecoder{dec: dec}
	}
	if err := d.dec.Reset(src); err != nil {
		putEdgeHandlesDecoder(d)
		return nil, fmt.Errorf("zstd decoder: %w", err)
	}
	//nolint:gosec // G115: payloadLen <= edgeHandlesMaxPayload (1 TiB), checked by the caller
	d.lim = io.LimitedReader{R: d.dec, N: int64(payloadLen)}
	// A pooled reader is reused when its buffer is at least what this payload
	// can use; a smaller one is replaced, so a decoder first pooled by a small
	// file never throttles a large one.
	//nolint:gosec // G115: payloadLen <= edgeHandlesMaxPayload (1 TiB), checked by the caller
	if size := restoreBufferSize(int64(payloadLen)); d.br == nil || d.br.Size() < size {
		d.br = bufio.NewReaderSize(&d.lim, size)
	} else {
		d.br.Reset(&d.lim)
	}
	return d, nil
}

// putEdgeHandlesDecoder drops d's references to its source and returns it to
// the pool.
func putEdgeHandlesDecoder(d *edgeHandlesDecoder) {
	// Reset(nil) only releases the source reader; its error is for a closed
	// decoder, which a pooled decoder never is.
	_ = d.dec.Reset(nil)
	d.lim = io.LimitedReader{}
	d.br.Reset(nil)
	d.groups.release()
	metrics.IncCounter("store.pool.edge_handles_decoders.put", 1)
	edgeHandlesDecoders.Put(d)
}

// edgeHandlesPayload is the record stream of an edgehandles.bin file after its
// header: the file reader itself for version 1, the bounded decoded stream for
// versions 2 and 3. Records are read with next; finish checks the end of the
// stream and release returns pooled state. It is used by one goroutine.
type edgeHandlesPayload struct {
	r   *bufio.Reader
	dec *edgeHandlesDecoder // nil for version 1
	// groups reads the row groups of a version-3 payload; nil for the row
	// layout of versions 1 and 2, which labels and keys index.
	groups       *ehGroupReader
	labels, keys []string
	scratch      []byte
	// count and read are the declared record count of a version 1 to 4 file
	// and the records read so far; a version-5 file, streamed, declares none.
	count, read uint64
	// legacyTags reports a file older than [edgeHandlesFormatVersionTemporal], whose
	// tagged temporal strings are converted on decode (rmp #3186).
	legacyTags bool
	streamed   bool
}

// errEdgeHandlesEnd is returned by [edgeHandlesPayload.next] once every record
// has been read: after the declared count, or at a version-5 end marker.
var errEdgeHandlesEnd = errors.New("snapshot: end of edgehandles records")

// next reads the next record into row, reusing its storage, or returns
// [errEdgeHandlesEnd] after the last one.
func (p *edgeHandlesPayload) next(row *edgeHandleRow) error {
	if p.streamed {
		return p.groups.next(p.r, row)
	}
	if p.read == p.count {
		return errEdgeHandlesEnd
	}
	p.read++
	if p.groups != nil {
		return p.groups.next(p.r, row)
	}
	return readEdgeHandleRow(p.r, p.labels, p.keys, p.legacyTags, row, &p.scratch)
}

// finish verifies, after the last record, that a version-3 payload's last row
// group ended with it, and that a version-2 or version-3 payload held
// exactly the declared bytes and that the zstd stream ends there: no payload
// byte left unread, no decoded byte past the declared length (a decompression
// bomb), and a frame that closes cleanly with a matching content checksum. It
// is a no-op for version 1, whose trailing bytes the manifest checksum covers.
func (p *edgeHandlesPayload) finish() error {
	if p.dec == nil {
		return nil
	}
	if p.groups != nil {
		if err := p.groups.finish(); err != nil {
			return err
		}
	}
	if p.streamed {
		// No declared length: the stream must end right after the count.
		if n := p.r.Buffered(); n != 0 {
			return fmt.Errorf("%d payload bytes past the record count", n)
		}
	} else if left := p.dec.lim.N + int64(p.r.Buffered()); left != 0 {
		return fmt.Errorf("%d declared payload bytes past the last record", left)
	}
	var one [1]byte
	n, err := p.dec.dec.Read(one[:])
	if n > 0 {
		return errors.New("decompressed payload exceeds its declared length")
	}
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		err = io.ErrNoProgress
	}
	return fmt.Errorf("zstd stream end: %w", err)
}

// release returns the payload's pooled decoder, if any. p must not be used
// afterwards.
func (p *edgeHandlesPayload) release() {
	if p.dec != nil {
		putEdgeHandlesDecoder(p.dec)
		p.dec = nil
	}
	p.r, p.groups, p.labels, p.keys, p.scratch = nil, nil, nil, nil, nil
}

// byteCountWriter counts the bytes written through it to w.
type byteCountWriter struct {
	w io.Writer
	n int64
}

// Write writes p to w and counts what w accepted.
func (c *byteCountWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
