package wal

// framebuf_4229_test.go — the two readers of an open read all frames into the same memory (rmp #4229).
// Layer: short.

import (
	"bytes"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestFrameMemoryIsUsedAgain_4229: a frame read into a buffer is the frame that a reader with memory of its own gets, after
// longer and shorter ones, and a damaged one is refused as there. The buffer keeps no more than its bound, and a
// frame without a buffer keeps its payload while others are read.
func TestFrameMemoryIsUsedAgain_4229(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	var file bytes.Buffer
	more := testfw.AtLeast(r, 60)
	sizes := make([]int, 0, 8+more)
	sizes = append(sizes, 1, 150, 9, 5000, framePayloadEagerCap, 3, framePayloadEagerCap+1, 77)
	for range more {
		sizes = append(sizes, 1+r.IntN(3000))
	}
	want := make([][]byte, 0, len(sizes))
	for _, n := range sizes {
		p := make([]byte, n)
		for i := range p {
			p[i] = byte(r.Uint32())
		}
		file.Write(framed(t, p))
		want = append(want, p)
	}
	in, own := bytes.NewReader(file.Bytes()), bytes.NewReader(file.Bytes())
	var buf frameBuf
	frames := make([]Frame, 0, len(want))
	for i, p := range want {
		f, err := decodePagedFrame(in, &buf)
		if err != nil || !bytes.Equal(f.Payload, p) {
			t.Fatalf("frame %d of %d bytes with a buffer: %v", i, len(p), err)
		}
		if cap(buf.payload) > framePayloadEagerCap {
			t.Fatalf("the buffer keeps %d bytes", cap(buf.payload))
		}
		if f, err = decodePagedFrame(own, nil); err != nil {
			t.Fatal(err)
		}
		frames = append(frames, f)
	}
	for i, f := range frames {
		if !bytes.Equal(f.Payload, want[i]) {
			t.Fatalf("frame %d, read into memory of its own, changed", i)
		}
	}
	bad := framed(t, want[1])
	bad[len(bad)-1] ^= 1
	if _, err := decodePagedFrame(bytes.NewReader(bad), &buf); err != ErrCRCMismatch { //nolint:errorlint // the very value is returned
		t.Errorf("a damaged frame: %v", err)
	}
	if _, err := decodePagedFrame(bytes.NewReader(bad[:len(bad)-1]), &buf); err != ErrTornFrame { //nolint:errorlint // as above
		t.Errorf("a frame that is cut: %v", err)
	}
	if n := testing.AllocsPerRun(20, func() {
		in.Reset(file.Bytes())
		if _, err := decodePagedFrame(in, &buf); err != nil {
			t.Error(err)
		}
	}); n != 0 {
		t.Errorf("%v allocations for a frame that fits the buffer", n)
	}
}
