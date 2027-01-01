package packstream

import (
	"bytes"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestReadString_LongStringIsAllocatedOnce reads strings around and above the
// buffer of the decoder: each is read whole, a cut one is an error, and a long
// one takes its size from the heap once.
func TestReadString_LongStringIsAllocatedOnce(t *testing.T) {
	r := testfw.Begin(t).Rand()
	for _, n := range []int{4095, 4096, 4097, 8192, 8193, 1 << 20, 70_000 + r.IntN(1<<20)} {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte('a' + r.IntN(26))
		}
		want := string(b)
		var wire bytes.Buffer
		enc := NewEncoder(&wire)
		if err := errors.Join(enc.WriteString(want), enc.WriteInt(7), enc.Flush()); err != nil {
			t.Fatal(err)
		}
		dec := NewDecoder(bytes.NewReader(wire.Bytes()))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		got, err := dec.ReadString()
		runtime.ReadMemStats(&after)
		if err != nil || got != want {
			t.Fatalf("%d bytes: read %d, %v", n, len(got), err)
		}
		if v, err := dec.ReadInt(); err != nil || v != 7 {
			t.Errorf("%d bytes: the value after it is %d, %v", n, v, err)
		}
		if used := after.TotalAlloc - before.TotalAlloc; n >= 1<<20 && used > uint64(n+n/4) {
			t.Errorf("%d bytes: %d allocated", n, used)
		}
		// A source of unknown length cannot refuse the length up front.
		cut := NewDecoder(io.MultiReader(strings.NewReader(wire.String()[:wire.Len()-2-r.IntN(4000)])))
		if _, err := cut.ReadString(); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%d bytes, cut: %v, want io.ErrUnexpectedEOF", n, err)
		}
	}
}
