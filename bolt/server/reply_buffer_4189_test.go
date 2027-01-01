package server

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// sentFrom records what a respBuf sends and whether it is sent from the memory it was encoded
// into.
type sentFrom struct {
	rb     *respBuf
	wire   bytes.Buffer
	writes int
	copied bool
}

func (w *sentFrom) Write(p []byte) (int, error) {
	w.writes++
	own := w.rb.buf.Bytes()
	at := uintptr(unsafe.Pointer(&p[0])) - uintptr(unsafe.Pointer(&own[0])) //nolint:gosec // G103: compares two addresses, reads nothing
	w.copied = w.copied || at > uintptr(len(own)-len(p))
	return w.wire.Write(p)
}

// TestReplies_SentFromWhereTheyAreEncoded sends messages of every size around the limits of the
// buffer and of a chunk: the bytes are those of the framing writer of the protocol package, and
// no reply is copied on its way (rmp #4189).
func TestReplies_SentFromWhereTheyAreEncoded(t *testing.T) {
	r := testfw.Begin(t).Rand()
	sizes := []int{0, 1, respFlushAt - 1, respFlushAt, maxChunkBytes - 8, 2 * maxChunkBytes, 3*maxChunkBytes + 7}
	for d := -8; d <= 2; d++ {
		sizes = append(sizes, maxChunkBytes+d, 2*maxChunkBytes+d) // the marker and the length take a few bytes
	}
	for range 60 {
		sizes = append(sizes, r.IntN(1<<r.IntN(19)))
	}
	r.Shuffle(len(sizes), func(i, j int) { sizes[i], sizes[j] = sizes[j], sizes[i] })

	var want bytes.Buffer
	ref := proto.NewChunkedWriter(&want)
	w := &sentFrom{}
	rb := newRespBuf(w)
	w.rb = rb
	for _, n := range sizes {
		msg := &proto.Record{Data: []packstream.Value{int64(n), strings.Repeat("x", n)}}
		var body bytes.Buffer
		enc := packstream.NewEncoder(&body)
		if err := errors.Join(proto.EncodeResponse(enc, msg), enc.Flush(), ref.WriteMessage(body.Bytes()), sendResponse(rb, msg)); err != nil {
			t.Fatal(err)
		}
		if waiting := rb.buf.Len(); waiting >= respFlushAt {
			t.Fatalf("%d bytes wait after a message of %d", waiting, n)
		}
		if r.IntN(4) == 0 {
			if err := rb.flush(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := rb.flush(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(w.wire.Bytes(), want.Bytes()) {
		t.Fatalf("%d bytes sent, want %d of another content", w.wire.Len(), want.Len())
	}
	if w.copied {
		t.Error("a reply was copied between its encoding and its write")
	}
}

type failingWriter struct{ after, wrote int }

func (w *failingWriter) Write(p []byte) (int, error) {
	w.after--
	if w.after < 0 {
		return 0, io.ErrClosedPipe
	}
	w.wrote += len(p)
	return len(p), nil
}

// TestReplies_NothingAfterAFailedWrite: a client may have a part of a message, so no other
// follows it.
func TestReplies_NothingAfterAFailedWrite(t *testing.T) {
	testfw.Begin(t)
	w := &failingWriter{after: 1}
	rb := newRespBuf(w)
	big := &proto.Record{Data: []packstream.Value{strings.Repeat("x", 3*maxChunkBytes)}}
	if err := sendResponse(rb, big); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("%v, want the error of the write", err)
	}
	w.after, w.wrote = 100, 0
	if err := sendResponse(rb, &proto.Success{}); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("a message after the failure: %v", err)
	}
	if err := rb.flush(); !errors.Is(err, io.ErrClosedPipe) || w.wrote != 0 {
		t.Errorf("flush after the failure: %v, %d bytes sent", err, w.wrote)
	}
}

// TestMessageBuffered compares the look into the buffer with a reader that has those bytes and
// no more.
func TestMessageBuffered(t *testing.T) {
	r := testfw.Begin(t).Rand()
	for range 2000 {
		var wire []byte
		for range r.IntN(5) {
			n := r.IntN(12) * r.IntN(2) // also the empty chunks that keep a connection alive
			wire = binary.BigEndian.AppendUint16(wire, uint16(n))
			wire = append(wire, make([]byte, n)...)
		}
		wire = wire[:len(wire)-min(len(wire), r.IntN(4))]
		_, err := proto.NewChunkedReader(bytes.NewReader(wire)).ReadMessage()
		in := bufio.NewReader(bytes.NewReader(wire))
		_, _ = in.Peek(1)
		if got := messageBuffered(in); got != (err == nil) {
			t.Fatalf("%x: %t, and reading it gives %v", wire, got, err)
		}
	}
}
