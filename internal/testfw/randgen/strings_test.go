package randgen

import (
	"slices"
	"testing"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestStringKinds checks, per kind and byte cap, the length bound and the
// content contract of String.
func TestStringKinds(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	check := map[StringKind]func(s string) bool{
		ASCII: func(s string) bool {
			for i := range len(s) {
				if s[i] >= 0x80 {
					return false
				}
			}
			return true
		},
		UTF8:           utf8.ValidString,
		RealisticBlock: utf8.ValidString,
		InvalidUTF8:    func(s string) bool { return (s == "") == utf8.ValidString(s) },
		Token: func(s string) bool {
			return utf8.ValidString(s) && value.CheckToken("label", s) == nil && len(s) <= value.MaxTokenLen
		},
	}
	for _, kind := range stringKinds {
		for _, maxBytes := range []int{0, 1, 3, 17, 70_000} {
			for range 400 {
				s := String(r, kind, maxBytes)
				if len(s) > maxBytes {
					t.Fatalf("kind %d max %d: length %d", kind, maxBytes, len(s))
				}
				if !check[kind](s) {
					t.Fatalf("kind %d max %d: content contract broken: %q", kind, maxBytes, s)
				}
			}
		}
	}
}

// TestStringLengthBias checks that every boundary length within the cap is
// produced, for the kinds whose length is exact.
func TestStringLengthBias(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, kind := range []StringKind{ASCII, UTF8, InvalidUTF8} {
		seen := map[int]bool{}
		for range 1200 {
			seen[len(String(r, kind, 70_000))] = true
		}
		for _, l := range boundaryLens {
			if !seen[l] {
				t.Errorf("kind %d: boundary length %d never produced", kind, l)
			}
		}
	}
	seen := map[int]bool{}
	for range 1200 {
		seen[len(String(r, Token, 1<<20))] = true
	}
	for _, l := range []int{value.MaxTokenLen, pagefile.PageSize - 1, pagefile.PageSize, pagefile.PageSize + 1} {
		if !seen[l] {
			t.Errorf("Token: length %d never produced", l)
		}
	}
	// A cap between two boundary lengths keeps exactly those below it.
	seen = map[int]bool{}
	for range 1200 {
		seen[len(String(r, ASCII, 20_000))] = true
	}
	for _, l := range boundaryLens {
		if seen[l] != (l <= 20_000) {
			t.Errorf("cap 20000: boundary length %d produced=%v", l, seen[l])
		}
	}
	if !slices.IsSorted(boundaryLens[:]) {
		t.Error("boundaryLens is not ascending")
	}
}

// TestUTF8Coverage checks that the UTF8 kind produces every code-point width
// and every boundary code point.
func TestUTF8Coverage(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	widths := map[int]bool{}
	specials := map[rune]bool{}
	for range 2000 {
		for _, c := range String(r, UTF8, 64) {
			widths[utf8.RuneLen(c)] = true
			specials[c] = true
		}
	}
	for w := 1; w <= 4; w++ {
		if !widths[w] {
			t.Errorf("no %d-byte code point", w)
		}
	}
	for _, c := range utf8Specials {
		if !specials[c] {
			t.Errorf("boundary code point %U never produced", c)
		}
	}
}

// TestBytesOffsets checks the newBytesRef contract of Bytes: the slice starts
// at offset 1–20 of its backing array, has 1–20 bytes of spare capacity, and
// is surrounded by poison.
func TestBytesOffsets(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	offs, pads := map[int]bool{}, map[int]bool{}
	for range 5000 {
		n := r.IntN(40)
		b, backing := bytesBacked(r, n)
		if len(b) != n {
			t.Fatalf("len %d, want %d", len(b), n)
		}
		pad := cap(b) - len(b)
		full := b[:cap(b)]
		off := -1
		for i := range backing {
			if &backing[i] == &full[0] {
				off = i
				break
			}
		}
		if off < 1 || off > maxPad || pad < 1 || pad > maxPad || off+cap(b) != len(backing) {
			t.Fatalf("offset %d, spare capacity %d, backing %d, len %d", off, pad, len(backing), n)
		}
		offs[off], pads[pad] = true, true
		for i, x := range backing {
			if (i < off || i >= off+n) && x != PoisonByte {
				t.Fatalf("byte %d outside the slice is %#x, not poison", i, x)
			}
		}
		if p := Bytes(r, n); cap(p)-len(p) < 1 || cap(p)-len(p) > maxPad || len(p) != n {
			t.Fatalf("Bytes(%d): len %d cap %d", n, len(p), cap(p))
		}
	}
	if len(offs) != maxPad || len(pads) != maxPad {
		t.Fatalf("offsets %d distinct, spare capacities %d distinct, want %d each", len(offs), len(pads), maxPad)
	}
	b := Bytes(r, 8)
	Poison(b)
	for _, x := range b {
		if x != PoisonByte {
			t.Fatalf("Poison left %#x", x)
		}
	}
}
