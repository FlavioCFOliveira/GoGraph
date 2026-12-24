package simdisk

import (
	"bytes"
	"io"
	"os"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestSimFileHandle_RegrowAfterShrinkReadsZeroes is the rmp #3175 regression
// test for the geometric growth of [FileHandle.Write]. A shrink keeps the
// backing array, so a later growing write reuses capacity that still holds the
// bytes the shrink cut off. Those bytes must read back as zeroes — what a fresh
// make-and-copy leaves and what a real file's hole reads as — and must not leak
// into the durable image, which still holds the pre-truncation content until the
// next fsync.
func TestSimFileHandle_RegrowAfterShrinkReadsZeroes(t *testing.T) {
	env := testfw.Begin(t)
	d := NewDisk(env.Rand().Uint64(), 0)
	h, err := d.OpenFile("f", os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	old := bytes.Repeat([]byte{0xA5}, 100)
	if _, err := h.Write(old); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := h.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := h.Truncate(10); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	// A write past the new end: [10, 50) is a hole, [50, 51) the payload.
	if _, err := h.Seek(50, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	if _, err := h.Write([]byte{'x'}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := d.ReadFile("f")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	want := append(append(bytes.Repeat([]byte{0xA5}, 10), make([]byte, 40)...), 'x')
	if !bytes.Equal(got, want) {
		t.Fatalf("live image after shrink and regrow:\n got %x\nwant %x", got, want)
	}
	durable, err := d.DurableImage("f")
	if err != nil {
		t.Fatalf("DurableImage: %v", err)
	}
	if !bytes.Equal(durable, old) {
		t.Fatalf("durable image changed before any fsync:\n got %x\nwant %x", durable, old)
	}

	// O_TRUNC shrinks to zero the same way; a plain append must then see only
	// its own bytes.
	h2, err := d.OpenFile("f", os.O_RDWR|os.O_TRUNC)
	if err != nil {
		t.Fatalf("OpenFile O_TRUNC: %v", err)
	}
	if _, err := h2.Seek(4, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	if _, err := h2.Write([]byte("yz")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err = d.ReadFile("f")
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if want := []byte{0, 0, 0, 0, 'y', 'z'}; !bytes.Equal(got, want) {
		t.Fatalf("live image after O_TRUNC and regrow: got %x, want %x", got, want)
	}
}
