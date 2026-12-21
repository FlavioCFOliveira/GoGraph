package proto_test

// chunking_truncation_test.go — the end-of-stream contract of
// ChunkedReader.ReadMessage (rmp #3712): io.EOF only when the stream ends at a
// message boundary; a stream that ends inside a chunk header, a chunk payload,
// or an unterminated message is io.ErrUnexpectedEOF.

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestChunkedReaderTruncationIsUnexpected cuts a two-chunk message at every
// kind of point inside it and requires an error wrapping io.ErrUnexpectedEOF
// that does not match io.EOF.
func TestChunkedReaderTruncationIsUnexpected(t *testing.T) {
	testfw.Begin(t)
	var buf bytes.Buffer
	// 70000 bytes frame as a 65535-byte chunk, a 4465-byte chunk, and the
	// end marker.
	if err := proto.NewChunkedWriter(&buf).WriteMessage(make([]byte, 70000)); err != nil {
		t.Fatal(err)
	}
	f := buf.Bytes()
	second := 2 + 65535 // offset of the second chunk header
	noop := []byte{0x00, 0x00}
	for _, tc := range []struct {
		name   string
		stream []byte
	}{
		{"inside first header", f[:1]},
		{"after first header", f[:2]},
		{"inside first payload", f[:3]},
		{"after first chunk", f[:second]},
		{"inside second header", f[:second+1]},
		{"after second header", f[:second+2]},
		{"inside second payload", f[:second+3]},
		{"before end marker", f[:len(f)-2]},
		{"inside end marker", f[:len(f)-1]},
		{"inside header after NOOP", append(append([]byte{}, noop...), f[:1]...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := proto.NewChunkedReader(bytes.NewReader(tc.stream)).ReadMessage()
			if !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
				t.Fatalf("stream cut at %d of %d bytes: err %v, want io.ErrUnexpectedEOF and not io.EOF", len(tc.stream), len(f), err)
			}
		})
	}
}

// TestChunkedReaderCleanEOF pins the boundary cases that stay a clean io.EOF:
// an empty stream, a stream of NOOP keep-alives, and the end of a stream after
// a complete message.
func TestChunkedReaderCleanEOF(t *testing.T) {
	testfw.Begin(t)
	var msg bytes.Buffer
	if err := proto.NewChunkedWriter(&msg).WriteMessage([]byte{0xB0, 0x0F}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		stream []byte
		reads  int // complete messages before the end
	}{
		{"empty", nil, 0},
		{"NOOP only", []byte{0x00, 0x00, 0x00, 0x00}, 0},
		{"after a message", msg.Bytes(), 1},
		{"after a message and a NOOP", append(append([]byte{}, msg.Bytes()...), 0x00, 0x00), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cr := proto.NewChunkedReader(bytes.NewReader(tc.stream))
			for i := range tc.reads {
				if _, err := cr.ReadMessage(); err != nil {
					t.Fatalf("message %d: %v", i, err)
				}
			}
			if _, err := cr.ReadMessage(); err != io.EOF { //nolint:errorlint // the bare sentinel is the documented clean-close value
				t.Fatalf("end of stream: err %v, want the bare io.EOF", err)
			}
		})
	}
}

// TestChunkedReaderTruncatedOversizeDrain cuts the stream while ReadMessage
// drains the payload of a chunk over the message cap: the error reports both
// the cap and the cut, and does not match io.EOF.
func TestChunkedReaderTruncatedOversizeDrain(t *testing.T) {
	testfw.Begin(t)
	stream := []byte{0x00, 0x10} // a 16-byte chunk header, no payload
	_, err := proto.NewChunkedReaderWithLimit(bytes.NewReader(stream), 8).ReadMessage()
	if !errors.Is(err, proto.ErrMessageTooLarge) || !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		t.Fatalf("err %v, want ErrMessageTooLarge and io.ErrUnexpectedEOF, not io.EOF", err)
	}
}
