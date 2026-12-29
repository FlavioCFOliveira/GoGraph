package btree

import (
	"bytes"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestCompareKeyInFrame_4019: the comparison of a key with one in a page frame is that of the bytes,
// for keys that share a prefix of any length and end anywhere in a word.
func TestCompareKeyInFrame_4019(t *testing.T) {
	r := testfw.Begin(t).Rand()
	seen := map[int]int{}
	for range 20000 {
		a := make([]byte, r.IntN(40))
		for i := range a {
			a[i] = byte(r.IntN(3)) * 0x7F // zeros too: they look like padding
		}
		b := bytes.Clone(a[:r.IntN(len(a)+1)])
		for range r.IntN(12) {
			b = append(b, byte(r.IntN(3))*0x7F)
		}
		off := 8 * r.IntN(4)
		words := make([]uint64, 16)
		page := make([]byte, 8*len(words))
		copy(page[off:], a)
		for i := range words {
			words[i] = le.Uint64(page[8*i:])
		}
		want := bytes.Compare(a, b)
		if got := cmpBytesFrame(&fref{w: words}, off, len(a), b); got != want {
			t.Fatalf("compare %x with %x: %d, want %d", a, b, got, want)
		}
		seen[want]++
	}
	if seen[-1] < 1000 || seen[0] < 100 || seen[1] < 1000 {
		t.Errorf("results %v: the test shows little", seen)
	}
}
