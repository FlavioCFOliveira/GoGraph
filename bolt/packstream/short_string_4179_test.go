package packstream

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestReadString_ShortStringIsAllocatedOnce: a string that fits the buffer of the decoder is
// made once, not read into a slice and copied into a string (rmp #4179). A cut one is the
// error it was. Not parallel: AllocsPerRun counts the whole process.
func TestReadString_ShortStringIsAllocatedOnce(t *testing.T) {
	r := testfw.Begin(t).Rand()
	for _, n := range []int{1, 15, 16, 255, 256, 33 + r.IntN(4000)} {
		want := strings.Repeat("é"[:1]+"a", n)[:n]
		var wire bytes.Buffer
		enc := NewEncoder(&wire)
		if err := errors.Join(enc.WriteString(want), enc.Flush()); err != nil {
			t.Fatal(err)
		}
		src := bytes.NewReader(nil)
		dec := NewDecoder(src)
		var got string
		var err error
		allocs := testing.AllocsPerRun(100, func() {
			src.Reset(wire.Bytes())
			dec.Reset(src)
			got, err = dec.ReadString()
		})
		if err != nil || got != want {
			t.Fatalf("%d bytes: read %q, %v", n, got, err)
		}
		if n > 32 && allocs > 1 { // the runtime keeps a copy up to 32 bytes on the stack
			t.Errorf("%d bytes: %.0f allocations", n, allocs)
		}
		head := wire.Len() - n
		if _, err := NewDecoder(io.MultiReader(bytes.NewReader(wire.Bytes()[:head]))).ReadString(); err != io.EOF { //nolint:errorlint // the bare error of io.ReadFull
			t.Errorf("%d bytes, cut before the first: %v, want io.EOF", n, err)
		}
		if n > 1 {
			if _, err := NewDecoder(io.MultiReader(bytes.NewReader(wire.Bytes()[:head+1]))).ReadString(); err != io.ErrUnexpectedEOF { //nolint:errorlint // as above
				t.Errorf("%d bytes, cut after the first: %v, want io.ErrUnexpectedEOF", n, err)
			}
		}
	}
}
