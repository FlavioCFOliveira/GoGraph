package portalbase

import (
	"html"
	"sort"
	"strings"
	"unicode/utf8"
)

// The entity name key of docs/benchmarks/portalbase-dataset.md § 3.2 is the
// name after HTML-entity decoding, NFKC, case folding and whitespace
// collapsing, exactly as the reference script computes it:
//
//	" ".join(unicodedata.normalize("NFKC", html.unescape(s)).casefold().split())
//
// The standard library has no Unicode normalisation, and the module takes no
// third-party dependency for it, so NFKC, full case folding and Python's
// whitespace and digit classes are implemented over generated tables
// (namefold_tables.go, Unicode 17.0 as in the reference Python). NFKC follows
// UAX #15: full compatibility decomposition, canonical ordering by combining
// class, then canonical composition with the blocking rule and the Hangul
// algorithm.

type runeString struct {
	r rune
	s string
}

type runeClass struct {
	r   rune
	ccc uint8
}

type runePair struct {
	a, b, c rune
}

type runeRange struct {
	lo, hi rune
}

// Hangul syllable constants (Unicode § 3.12).
const (
	hangulSBase  = 0xAC00
	hangulLBase  = 0x1100
	hangulVBase  = 0x1161
	hangulTBase  = 0x11A7
	hangulLCount = 19
	hangulVCount = 21
	hangulTCount = 28
	hangulNCount = hangulVCount * hangulTCount
	hangulSCount = hangulLCount * hangulNCount
)

func lookupString(t []runeString, r rune) (string, bool) {
	i := sort.Search(len(t), func(i int) bool { return t[i].r >= r })
	if i < len(t) && t[i].r == r {
		return t[i].s, true
	}
	return "", false
}

func inRanges(t []runeRange, r rune) bool {
	i := sort.Search(len(t), func(i int) bool { return t[i].hi >= r })
	return i < len(t) && t[i].lo <= r
}

func combiningClass(r rune) uint8 {
	if r < 0x300 {
		return 0
	}
	i := sort.Search(len(cccTable), func(i int) bool { return cccTable[i].r >= r })
	if i < len(cccTable) && cccTable[i].r == r {
		return cccTable[i].ccc
	}
	return 0
}

func composePair(a, b rune) (rune, bool) {
	// Hangul LV and LVT.
	if a >= hangulLBase && a < hangulLBase+hangulLCount && b >= hangulVBase && b < hangulVBase+hangulVCount {
		return hangulSBase + ((a-hangulLBase)*hangulVCount+(b-hangulVBase))*hangulTCount, true
	}
	if a >= hangulSBase && a < hangulSBase+hangulSCount && (a-hangulSBase)%hangulTCount == 0 && b > hangulTBase && b < hangulTBase+hangulTCount {
		return a + (b - hangulTBase), true
	}
	t := compTable[:]
	i := sort.Search(len(t), func(i int) bool { return t[i].a > a || (t[i].a == a && t[i].b >= b) })
	if i < len(t) && t[i].a == a && t[i].b == b {
		return t[i].c, true
	}
	return 0, false
}

// isPySpace reports whether r is whitespace for Python's str.isspace and
// str.split: the class the reference normalisation splits on.
func isPySpace(r rune) bool {
	if r < utf8.RuneSelf {
		return r == ' ' || (r >= '\t' && r <= '\r') || (r >= 0x1C && r <= 0x1F)
	}
	return inRanges(spaceRanges[:], r)
}

// isPyDigit reports whether r matches Python's re \d for a str pattern: a
// decimal digit, Unicode category Nd.
func isPyDigit(r rune) bool {
	if r < utf8.RuneSelf {
		return r >= '0' && r <= '9'
	}
	return inRanges(digitRanges[:], r)
}

// isASCIIQuick reports whether s is ASCII, the fast path of nfkcFold.
func isASCIIQuick(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// nfkc returns the NFKC form of s.
func nfkc(s string) string {
	if isASCIIQuick(s) {
		return s
	}
	// Full compatibility decomposition.
	d := make([]rune, 0, len(s))
	for _, r := range s {
		switch {
		case r >= hangulSBase && r < hangulSBase+hangulSCount:
			si := r - hangulSBase
			d = append(d, hangulLBase+si/hangulNCount, hangulVBase+(si%hangulNCount)/hangulTCount)
			if t := si % hangulTCount; t != 0 {
				d = append(d, hangulTBase+t)
			}
		case r < 0xA0:
			d = append(d, r)
		default:
			if m, ok := lookupString(kdTable[:], r); ok {
				for _, x := range m {
					d = append(d, x)
				}
			} else {
				d = append(d, r)
			}
		}
	}
	// Canonical ordering: a stable sort of every run of non-starters by class.
	for i := 0; i < len(d); {
		if combiningClass(d[i]) == 0 {
			i++
			continue
		}
		j := i
		for j < len(d) && combiningClass(d[j]) != 0 {
			j++
		}
		run := d[i:j]
		sort.SliceStable(run, func(a, b int) bool { return combiningClass(run[a]) < combiningClass(run[b]) })
		i = j
	}
	// Canonical composition.
	out := d[:0]
	starter := -1
	for _, c := range d {
		cc := combiningClass(c)
		if starter >= 0 {
			last := len(out) - 1
			blocked := false
			if last != starter {
				lcc := combiningClass(out[last])
				blocked = lcc == 0 || lcc >= cc
			}
			if !blocked {
				if comp, ok := composePair(out[starter], c); ok {
					out[starter] = comp
					continue
				}
			}
		}
		if cc == 0 {
			starter = len(out)
		}
		out = append(out, c)
	}
	return string(out)
}

// caseFold returns the full Unicode case folding of s (Python str.casefold).
func caseFold(s string) string {
	if isASCIIQuick(s) {
		return strings.ToLower(s)
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		case r < 0xB5:
			b.WriteRune(r)
		default:
			if m, ok := lookupString(foldTable[:], r); ok {
				b.WriteString(m)
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// collapseSpace splits s on Python whitespace and joins the fields with one
// space (" ".join(s.split())).
func collapseSpace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	field := false
	for _, r := range s {
		if isPySpace(r) {
			field = false
			continue
		}
		if !field && b.Len() > 0 {
			b.WriteByte(' ')
		}
		field = true
		b.WriteRune(r)
	}
	return b.String()
}

// pyStrip removes leading and trailing Python whitespace (str.strip()).
func pyStrip(s string) string {
	return strings.TrimFunc(s, isPySpace)
}

// nameKey returns the normalised entity name of doc § 3.2: HTML-entity
// decoding, NFKC, full case folding and whitespace collapsing.
func nameKey(raw string) string {
	return collapseSpace(caseFold(nfkc(pyUnescape(raw))))
}

// pyUnescape decodes HTML character references as Python's html.unescape
// does. Named references are resolved by html.UnescapeString, whose
// longest-prefix rule matches Python's; numeric references follow Python's
// HTML 5 table, which differs from the standard library's: a reference to an
// invalid code point (U+0001–U+0008, U+000B, U+000E–U+001F, U+007F–U+009F
// except the Windows-1252 remaps, the noncharacters) decodes to nothing.
func pyUnescape(s string) string {
	if !strings.Contains(s, "&") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for s != "" {
		i := strings.IndexByte(s, '&')
		if i < 0 {
			b.WriteString(s)
			break
		}
		b.WriteString(s[:i])
		s = s[i:]
		end := 1 + strings.IndexByte(s[1:], '&')
		if end == 0 {
			end = len(s)
		}
		piece := s[:end]
		s = s[end:]
		if rep, n, ok := numericCharRef(piece); ok {
			b.WriteString(rep)
			b.WriteString(piece[n:])
			continue
		}
		if strings.HasPrefix(piece, "&#") {
			b.WriteString(piece) // not a reference for Python: kept verbatim
			continue
		}
		b.WriteString(html.UnescapeString(piece))
	}
	return b.String()
}

// pyInvalidCharrefs is Python's html._invalid_charrefs: the Windows-1252
// remaps of HTML 5 and the two fixed replacements.
var pyInvalidCharrefs = map[uint64]string{
	0x00: "\uFFFD", 0x0d: "\r", 0x80: "\u20AC", 0x81: "\u0081", 0x82: "\u201A", 0x83: "\u0192", 0x84: "\u201E",
	0x85: "\u2026", 0x86: "\u2020", 0x87: "\u2021", 0x88: "\u02C6", 0x89: "\u2030", 0x8a: "\u0160", 0x8b: "\u2039",
	0x8c: "\u0152", 0x8d: "\u008D", 0x8e: "\u017D", 0x8f: "\u008F", 0x90: "\u0090", 0x91: "\u2018", 0x92: "\u2019",
	0x93: "\u201C", 0x94: "\u201D", 0x95: "\u2022", 0x96: "\u2013", 0x97: "\u2014", 0x98: "\u02DC", 0x99: "\u2122",
	0x9a: "\u0161", 0x9b: "\u203A", 0x9c: "\u0153", 0x9d: "\u009D", 0x9e: "\u017E", 0x9f: "\u0178",
}

// pyInvalidCodepoint reports Python's html._invalid_codepoints.
func pyInvalidCodepoint(n uint64) bool {
	switch {
	case n >= 0x1 && n <= 0x8, n == 0xb, n >= 0xe && n <= 0x1f, n >= 0x7f && n <= 0x9f, n >= 0xfdd0 && n <= 0xfdef:
		return true
	}
	return n&0xfffe == 0xfffe && n <= 0x10ffff
}

// numericCharRef decodes a leading numeric reference of piece ("&#123;",
// "&#x7B", ...) as Python does; n is the length consumed.
func numericCharRef(piece string) (rep string, n int, ok bool) {
	if len(piece) < 3 || piece[1] != '#' {
		return "", 0, false
	}
	i, base := 2, uint64(10)
	if piece[2] == 'x' || piece[2] == 'X' {
		i, base = 3, 16
	}
	start := i
	var num uint64
	overflow := false
	for ; i < len(piece); i++ {
		c := piece[i]
		var d uint64
		switch {
		case c >= '0' && c <= '9':
			d = uint64(c - '0')
		case base == 16 && c >= 'a' && c <= 'f':
			d = uint64(c-'a') + 10
		case base == 16 && c >= 'A' && c <= 'F':
			d = uint64(c-'A') + 10
		default:
			goto done
		}
		if num > (1<<60)/base {
			overflow = true
		} else {
			num = num*base + d
		}
	}
done:
	if i == start {
		return "", 0, false
	}
	if i < len(piece) && piece[i] == ';' {
		i++
	}
	switch {
	case overflow, num > 0x10ffff, num >= 0xd800 && num <= 0xdfff:
		if r, ok := pyInvalidCharrefs[num]; ok && !overflow {
			return r, i, true
		}
		return "\uFFFD", i, true
	}
	if r, ok := pyInvalidCharrefs[num]; ok {
		return r, i, true
	}
	if pyInvalidCodepoint(num) {
		return "", i, true
	}
	return string(rune(num)), i, true
}
