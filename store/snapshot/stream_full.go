package snapshot

import (
	"context"
	"io"
)

// This file holds the STREAMED form of the one-shot, present-time full writer
// (rmp #3303), written for the WriteSnapshotFull* entry points and
// store/bulkimport's publish, both deleted with the previous engine. Those callers read the present under their own exclusion, so nothing
// requires the whole image to be held in memory before the first byte is
// written; serialising each component straight into its staging file removes
// that image (438.8 MiB on the 2012-2014 Portal BASE graph, #3301) and lets a
// cancelled context stop the write inside a component walk.
//
// The checkpointer's capture at an MVCC instant (the deleted CaptureGraph with a non-nil
// snapshot, then WriteCapture) is NOT streamed: it publishes lock-free after the
// capture, which is only sound because the image is fixed in memory first.
//
// The bytes are unchanged. Every component is produced by the same writer the
// capture runs, against the same graph state, in the same staging layout, with
// the same manifest; only the destination of the writer differs.

// cancelPoll checks a context from inside a component walk. A nil *cancelPoll
// never reports cancellation, which is what every caller that has no context
// (the checkpointer's capture, the exported component writers) passes.
//
// A cancelPoll is used by one goroutine at a time; it is not safe for
// concurrent use.
type cancelPoll struct {
	err  func() error // the context's Err
	done <-chan struct{}
}

// newCancelPoll returns a poll of ctx, or nil when ctx can never be cancelled,
// so such a context costs the walks nothing.
func newCancelPoll(ctx context.Context) *cancelPoll {
	done := ctx.Done()
	if done == nil {
		return nil
	}
	return &cancelPoll{err: ctx.Err, done: done}
}

// now returns ctx.Err() when the context is done, without blocking.
func (p *cancelPoll) now() error {
	if p == nil {
		return nil
	}
	select {
	case <-p.done:
		return p.err()
	default:
		return nil
	}
}

// pollWriter is an io.Writer that refuses every Write once its context is done.
// Component writers reach their file through a bufio.Writer, so this checks the
// context once per staging-buffer flush.
type pollWriter struct {
	w io.Writer
	p *cancelPoll
}

func (w pollWriter) Write(b []byte) (int, error) {
	if err := w.p.now(); err != nil {
		return 0, err
	}
	return w.w.Write(b)
}

// withPoll returns w checked against p, or w itself when p is nil.
func withPoll(w io.Writer, p *cancelPoll) io.Writer {
	if p == nil {
		return w
	}
	return pollWriter{w: w, p: p}
}

// crc32Combine returns the CRC32C of the concatenation A||B from crcA = CRC32C(A),
// crcB = CRC32C(B) and len2 = len(B), without reading either message.
//
// CRC is linear over GF(2): appending len2 bytes to A multiplies A's CRC
// register by x^(8*len2) modulo the generator, so the combined CRC is
// crcA·x^(8·len2) mod P xor crcB (the pre- and post-conditioning cancel). This
// is the method of zlib's crc32_combine (crc32.c, 1.2.12 and later: multmodp
// and x2nmodp), reimplemented here for the Castagnoli polynomial in the
// reflected bit order hash/crc32 uses; it runs in O(log len2).
func crc32Combine(crcA, crcB uint32, len2 int64) uint32 {
	if len2 <= 0 {
		return crcA
	}
	return crc32MultModP(crc32X8NModP(uint64(len2)), crcA) ^ crcB
}

// crc32CastagnoliReflected is the Castagnoli polynomial in reflected order.
const crc32CastagnoliReflected = 0x82f63b78

// crc32MultModP returns a(x)·b(x) mod P(x), both operands and the result in the
// reflected representation, where x^0 is the most significant bit.
func crc32MultModP(a, b uint32) uint32 {
	m := uint32(1) << 31
	var p uint32
	for {
		if a&m != 0 {
			p ^= b
			if a&(m-1) == 0 {
				break
			}
		}
		m >>= 1
		if b&1 != 0 {
			b = b>>1 ^ crc32CastagnoliReflected
		} else {
			b >>= 1
		}
	}
	return p
}

// crc32X8NModP returns x^(8n) mod P(x) in the reflected representation, by
// square-and-multiply over x^(2^k).
func crc32X8NModP(n uint64) uint32 {
	p := uint32(1) << 31  // x^0
	sq := uint32(1) << 30 // x^1
	// x^(8n) = (x^8)^n: start the squaring chain at x^8.
	for range 3 {
		sq = crc32MultModP(sq, sq)
	}
	for n != 0 {
		if n&1 != 0 {
			p = crc32MultModP(sq, p)
		}
		n >>= 1
		sq = crc32MultModP(sq, sq)
	}
	return p
}
