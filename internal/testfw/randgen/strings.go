package randgen

import (
	"encoding/binary"
	"math/rand/v2"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// StringKind selects the content of a [String].
type StringKind uint8

// The string kinds.
const (
	// ASCII is any byte in 0x00–0x7F, NUL and control characters included.
	ASCII StringKind = iota + 1
	// UTF8 is valid UTF-8 mixing 1- to 4-byte code points, the boundary code
	// points U+D7FF, U+E000, U+FFFF, U+FFFD, U+FEFF and U+10FFFF, combining
	// marks, right-to-left (Hebrew and Arabic) letters and emoji.
	UTF8
	// InvalidUTF8 is UTF-8 text carrying at least one ill-formed sequence (a
	// byte that never occurs in UTF-8, an overlong form, an encoded surrogate,
	// a code point above U+10FFFF, or a truncated final sequence); every
	// non-empty result fails utf8.ValidString.
	InvalidUTF8
	// RealisticBlock is code points drawn from one randomly chosen Unicode
	// block, as Lucene's randomRealisticUnicodeString draws them.
	RealisticBlock
	// Token is valid UTF-8 no longer than value.MaxTokenLen bytes, so
	// value.CheckToken accepts it as a label, relationship type or property
	// key.
	Token
)

// stringKinds lists every StringKind.
var stringKinds = [...]StringKind{ASCII, UTF8, InvalidUTF8, RealisticBlock, Token}

// boundaryLens are the byte lengths String and the property generators bias
// to: empty, one byte, varint and uint8/uint16 length-prefix edges, and one
// page (pagefile.PageSize) and its neighbours. It is ascending: drawLen
// relies on it.
var boundaryLens = [...]int{
	0, 1, 15, 16, 255, 256,
	pagefile.PageSize - 1, pagefile.PageSize, pagefile.PageSize + 1,
	65535, 65536,
}

// smallLen bounds the short lengths drawn half of the time.
const smallLen = 32

// drawLen returns a length in [0, maxLen]: half of the time at most 32, a
// quarter of the time a boundary length, otherwise uniform.
func drawLen(r *rand.Rand, maxLen int) int {
	switch r.IntN(4) {
	case 0, 1:
		return r.IntN(min(maxLen, smallLen) + 1)
	case 2:
		n := 0
		for _, l := range boundaryLens {
			if l <= maxLen {
				n++
			}
		}
		// boundaryLens is ascending and starts at 0, so its first n
		// entries are exactly those within maxLen.
		return boundaryLens[r.IntN(n)]
	default:
		return testfw.IntBetween(r, 0, maxLen)
	}
}

// String returns a string of the given kind whose byte length is at most
// maxBytes (and at most value.MaxTokenLen for Token). The length is drawn with
// a bias to 0, 1, 15, 16, 255, 256, 65535, 65536 and pagefile.PageSize and its
// neighbours; every kind but RealisticBlock has exactly the drawn length,
// RealisticBlock the longest whole number of its block's code points that
// fits. It panics on an unknown kind or a negative maxBytes.
func String(r *rand.Rand, kind StringKind, maxBytes int) string {
	if maxBytes < 0 {
		panic("randgen: String with a negative maxBytes")
	}
	switch kind {
	case ASCII:
		b := randomBytes(r, drawLen(r, maxBytes))
		for i := range b {
			b[i] &= 0x7F
		}
		return string(b)
	case UTF8:
		return string(appendUTF8(nil, r, drawLen(r, maxBytes)))
	case Token:
		return string(appendUTF8(nil, r, drawLen(r, min(maxBytes, value.MaxTokenLen))))
	case InvalidUTF8:
		return string(invalidUTF8(r, drawLen(r, maxBytes)))
	case RealisticBlock:
		return string(appendBlock(nil, r, drawLen(r, maxBytes)))
	default:
		panic("randgen: String with an unknown StringKind")
	}
}

// utf8Specials are boundary code points: the last before the surrogates, the
// first after them, the replacement character, the byte-order mark, the last
// BMP code point, the last code point, and the first and last of each width.
var utf8Specials = [...]rune{0xD7FF, 0xE000, 0xFFFD, 0xFEFF, 0xFFFF, 0x10FFFF, 0x80, 0x7FF, 0x800, 0x10000}

// utf8Rune draws one code point of the UTF8 kind.
func utf8Rune(r *rand.Rand) rune {
	switch r.IntN(10) {
	case 0, 1, 2:
		return r.Int32N(0x80)
	case 3:
		return 0x80 + r.Int32N(0x800-0x80)
	case 4:
		c := 0x800 + r.Int32N(0x10000-0x800-0x800) // the BMP above U+07FF without the 2048 surrogates
		if c >= 0xD800 {
			c += 0x800
		}
		return c
	case 5:
		return 0x10000 + r.Int32N(0x110000-0x10000)
	case 6:
		return utf8Specials[r.IntN(len(utf8Specials))]
	case 7:
		return 0x0300 + r.Int32N(0x70) // combining diacritical marks
	case 8:
		if Bool(r) {
			return 0x05D0 + r.Int32N(27) // Hebrew letters
		}
		return 0x0627 + r.Int32N(0x064A-0x0627+1) // Arabic letters
	default:
		return 0x1F600 + r.Int32N(0x50) // emoticons
	}
}

// appendUTF8 appends exactly n bytes of valid UTF-8 of the UTF8 kind to b,
// finishing with ASCII when the next code point does not fit.
func appendUTF8(b []byte, r *rand.Rand, n int) []byte {
	end := len(b) + n
	for len(b) < end {
		c := utf8Rune(r)
		if len(b)+utf8.RuneLen(c) > end {
			c = r.Int32N(0x80)
		}
		b = utf8.AppendRune(b, c)
	}
	return b
}

// invalidSeqs are byte sequences ill-formed in UTF-8 wherever they occur: each
// starts with a byte that never occurs in UTF-8 (0xC0, 0xC1, 0xF5–0xFF) or
// with a lead byte whose next byte is out of its allowed range (0xE0 0x80
// overlong, 0xED 0xA0 surrogate, 0xF4 0x90 above U+10FFFF). A lead byte is
// never a continuation byte, so no preceding byte can absorb it.
var invalidSeqs = [...][]byte{
	{0xFF}, {0xFE}, {0xC0, 0xAF}, {0xC1, 0xBF}, {0xF5, 0x80, 0x80, 0x80},
	{0xE0, 0x80, 0xAF}, {0xED, 0xA0, 0x80}, {0xF4, 0x90, 0x80, 0x80},
}

// invalidUTF8 returns n bytes of the InvalidUTF8 kind: UTF-8 text or arbitrary
// bytes with ill-formed sequences written over them. An empty result is the
// only valid one.
func invalidUTF8(r *rand.Rand, n int) []byte {
	if n == 0 {
		return []byte{}
	}
	var b []byte
	if Bool(r) {
		b = appendUTF8(make([]byte, 0, n), r, n)
	} else {
		b = randomBytes(r, n)
	}
	for range 1 + r.IntN(3) {
		if n >= 2 && r.IntN(4) == 0 {
			// A truncated three-byte sequence at the very end.
			b[n-2], b[n-1] = 0xE2, 0x82
			continue
		}
		s := invalidSeqs[r.IntN(len(invalidSeqs))]
		if len(s) > n {
			s = invalidSeqs[0]
		}
		copy(b[r.IntN(n-len(s)+1):], s)
	}
	return b
}

// unicodeBlocks are [first, last] code-point ranges of Unicode blocks
// (Unicode 15 block names), none holding a surrogate.
var unicodeBlocks = [...][2]rune{
	{0x0000, 0x007F},     // Basic Latin
	{0x0080, 0x00FF},     // Latin-1 Supplement
	{0x0100, 0x017F},     // Latin Extended-A
	{0x0370, 0x03FF},     // Greek and Coptic
	{0x0400, 0x04FF},     // Cyrillic
	{0x0530, 0x058F},     // Armenian
	{0x0590, 0x05FF},     // Hebrew
	{0x0600, 0x06FF},     // Arabic
	{0x0900, 0x097F},     // Devanagari
	{0x0E00, 0x0E7F},     // Thai
	{0x1100, 0x11FF},     // Hangul Jamo
	{0x2000, 0x206F},     // General Punctuation
	{0x2200, 0x22FF},     // Mathematical Operators
	{0x3040, 0x309F},     // Hiragana
	{0x30A0, 0x30FF},     // Katakana
	{0x4E00, 0x9FFF},     // CJK Unified Ideographs
	{0xAC00, 0xD7AF},     // Hangul Syllables
	{0xE000, 0xF8FF},     // Private Use Area
	{0xFFF0, 0xFFFF},     // Specials
	{0x10000, 0x1007F},   // Linear B Syllabary
	{0x1D400, 0x1D7FF},   // Mathematical Alphanumeric Symbols
	{0x1F600, 0x1F64F},   // Emoticons
	{0x20000, 0x2A6DF},   // CJK Unified Ideographs Extension B
	{0x10FF80, 0x10FFFF}, // end of Supplementary Private Use Area-B
}

// appendBlock appends to b code points of one random block while they fit in
// n bytes.
func appendBlock(b []byte, r *rand.Rand, n int) []byte {
	blk := unicodeBlocks[r.IntN(len(unicodeBlocks))]
	end := len(b) + n
	for {
		c := blk[0] + r.Int32N(blk[1]-blk[0]+1)
		if len(b)+utf8.RuneLen(c) > end {
			return b
		}
		b = utf8.AppendRune(b, c)
	}
}

// PoisonByte is the byte [Bytes] pads its slices with and [Poison] writes.
const PoisonByte = 0xA5

// maxPad bounds the bytes [Bytes] leaves before and after its slice.
const maxPad = 20

// Bytes returns n random bytes as a sub-slice of a larger array, as Lucene's
// newBytesRef does: the slice starts at an offset in [1, 20] of its backing
// array and has a spare capacity (cap−len) in [1, 20], both filled with
// [PoisonByte]. Code that reads before the slice, past its length, or assumes
// it starts its array, reads poison. It panics when n is negative.
func Bytes(r *rand.Rand, n int) []byte {
	b, _ := bytesBacked(r, n)
	return b
}

// bytesBacked is [Bytes] also returning the backing array.
func bytesBacked(r *rand.Rand, n int) (b, backing []byte) {
	if n < 0 {
		panic("randgen: Bytes with a negative n")
	}
	off, pad := 1+r.IntN(maxPad), 1+r.IntN(maxPad)
	backing = make([]byte, off+n+pad)
	Poison(backing)
	b = backing[off : off+n : off+n+pad]
	copy(b, randomBytes(r, n))
	return b, backing
}

// randomBytes returns n uniformly random bytes, eight per 64-bit draw.
func randomBytes(r *rand.Rand, n int) []byte {
	b := make([]byte, 0, n+7)
	for len(b) < n {
		b = binary.LittleEndian.AppendUint64(b, r.Uint64())
	}
	return b[:n:n]
}

// Poison overwrites every byte of b with [PoisonByte], so a later read of
// memory the caller released is recognisable.
func Poison(b []byte) {
	for i := range b {
		b[i] = PoisonByte
	}
}
