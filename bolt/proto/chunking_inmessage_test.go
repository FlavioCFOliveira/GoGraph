package proto_test

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// stateReader hands out its bytes one at a time and records what InMessage
// reported at each read.
type stateReader struct {
	cr     *proto.ChunkedReader
	data   []byte
	states []bool
}

func (r *stateReader) Read(p []byte) (int, error) {
	r.states = append(r.states, r.cr.InMessage())
	p[0] = r.data[0]
	r.data = r.data[1:]
	return 1, nil
}

// TestChunkedReader_InMessage reads a NOOP and a message of two chunks: a message
// is in progress from the end of its first chunk header to its end marker.
func TestChunkedReader_InMessage(t *testing.T) {
	testfw.Begin(t)
	r := &stateReader{data: []byte{0, 0, 0, 1, 0xAA, 0, 1, 0xBB, 0, 0}}
	r.cr = proto.NewChunkedReader(r)
	msg, err := r.cr.ReadMessage()
	if err != nil || string(msg) != "\xAA\xBB" {
		t.Fatalf("ReadMessage: % x, %v", msg, err)
	}
	want := []bool{false, false, false, false, true, true, true, true, true, true}
	if !slices.Equal(r.states, want) {
		t.Errorf("InMessage at each byte: %v, want %v", r.states, want)
	}
	if r.cr.InMessage() {
		t.Error("InMessage after the message ended")
	}
}
