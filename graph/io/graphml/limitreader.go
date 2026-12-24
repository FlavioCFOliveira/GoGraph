package graphml

import "io"

// limitReader wraps an [io.Reader] and fails with [ErrInputTooLarge]
// once total consumption would exceed maxBytes. Unlike [io.LimitReader],
// which reports a clean EOF at the limit (silently truncating the input),
// limitReader permits exactly maxBytes bytes and returns the error on the
// byte that crosses the ceiling.
//
// The cap bounds bytes drawn from the source, not the decoder's working
// set: [encoding/xml] may buffer a single unterminated token up to
// maxBytes before the limit trips, so peak transient RAM is a multiple of
// maxBytes (see [DefaultMaxBytes]). The cap's role is to stop a hostile
// stream from being read without end, not to make per-token allocation
// equal to the cap.
//
// maxBytes must be greater than zero; callers gate the wrap on that condition.
type limitReader struct {
	r         io.Reader
	remaining int64 // bytes still permitted before the cap is exceeded
	exceeded  bool  // the cap was exceeded: every later Read fails without reading
}

// newLimitReader returns a [limitReader] permitting up to maxBytes bytes from r.
func newLimitReader(r io.Reader, maxBytes int64) *limitReader {
	return &limitReader{r: r, remaining: maxBytes}
}

// Read implements [io.Reader]. It reads from the wrapped reader and
// returns [ErrInputTooLarge] as soon as the cumulative byte count would
// exceed the configured ceiling, surfacing any bytes read up to that
// point alongside the error.
//
// When the final Read call arrives after the budget is exactly consumed,
// the underlying reader is probed: a clean EOF, or a failure, passes through
// with no bytes, while any remaining data returns (0, ErrInputTooLarge).
func (l *limitReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		// Budget exhausted: probe one byte to distinguish "fits exactly"
		// (io.EOF → pass through) from "exceeds cap" (ErrInputTooLarge).
		if l.exceeded {
			// Sticky: a caller that reads again after the refusal (bufio
			// after a Peek) must not draw another byte (rmp #3656).
			return 0, ErrInputTooLarge
		}
		var probe [1]byte
		n, err := l.r.Read(probe[:])
		if n == 0 {
			// The end of the input, or a failure of the source, which says
			// nothing of its size.
			return 0, err
		}
		l.exceeded = true
		return 0, ErrInputTooLarge
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}
