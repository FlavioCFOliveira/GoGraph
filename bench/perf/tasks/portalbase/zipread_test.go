package portalbase

import (
	"archive/zip"
	"bytes"
	"io"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// countingReaderAt counts the reads of an archive.
type countingReaderAt struct {
	r     io.ReaderAt
	reads int
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	c.reads++
	return c.r.ReadAt(p, off)
}

// TestBufferInflateReadsInBlocks: a compressed source is read in blocks of zipReadBytes,
// not of 4 KiB, and gives the same bytes (rmp #3587).
func TestBufferInflateReadsInBlocks(t *testing.T) {
	env := testfw.Begin(t)
	want := make([]byte, 3*zipReadBytes) // of 16 values, which compress to about half
	r := env.Rand()
	for i := range want {
		want[i] = 'a' + byte(r.Uint32()&15)
	}
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	w, err := zw.Create("source")
	if err == nil {
		_, err = w.Write(want)
	}
	if err == nil {
		err = zw.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	read := func(buffered bool) int {
		t.Helper()
		src := &countingReaderAt{r: bytes.NewReader(archive.Bytes())}
		zr, err := zip.NewReader(src, int64(archive.Len()))
		if err != nil {
			t.Fatal(err)
		}
		if buffered {
			bufferInflate(zr)
		}
		rc, err := zr.File[0].Open()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rc.Close() }() // read-only
		src.reads = 0
		got, err := io.ReadAll(rc)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("read %d bytes of %d, or other bytes: %v", len(got), len(want), err)
		}
		return src.reads
	}
	// The content, a rest, the end and the data descriptor.
	if got := read(true); got > 8 {
		t.Errorf("%d reads of the archive, want at most 8", got)
	}
	if got := read(false); got < 200 {
		t.Errorf("%d reads without the buffer: the test measures nothing", got)
	}
}
