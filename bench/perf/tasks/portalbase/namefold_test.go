package portalbase

import "testing"

// TestNameKeyMatchesReference checks nameKey against keys computed by the
// reference normalisation in Python 3 (unicodedata 17.0):
// " ".join(unicodedata.normalize("NFKC", html.unescape(s)).casefold().split()).
// The inputs are synthetic and cover HTML entities (named, numeric, invalid
// code points, Windows-1252 remaps), NFKC compatibility and composition
// (combining marks, canonical reordering, Hangul), full case folding and
// Python's whitespace class.
func TestNameKeyMatchesReference(t *testing.T) {
	t.Parallel()
	cases := [][2]string{
		{"Empresa Sintética, Lda", "empresa sintética, lda"}, {"  ACME   GmbH ", "acme gmbh"},
		{"Barrulas &amp; Associates", "barrulas & associates"}, {"Straße Bau AG", "strasse bau ag"},
		{"Oficina nº 1 Lda", "oficina no 1 lda"}, {"Ｆｕｌｌ Ｗｉｄｔｈ", "full width"},
		{"ﬁnanças ﬂuxo", "finanças fluxo"}, {"é composto", "é composto"},
		{"Cafȩ́", "cafȩ́"}, {"Ω Ohm Ω", "ω ohm ω"}, {"x&#x1F;y", "xy"},
		{"a&#0;b", "a�b"}, {"a&#128;b", "a€b"}, {"a&#xD800;b", "a�b"}, {"a&#1114112;b", "a�b"},
		{"&notit; &amp &ampx &#38;amp;", "¬it; & &x &amp;"}, {"Tab\tNL\nFS\u001cend", "tab nl fs end"},
		{"nbsp here", "nbsp here"}, {"Ⅻ roman", "xii roman"}, {"㈱ corp", "(株) corp"},
		{"각 hangul", "각 hangul"}, {"각 jamo", "각 jamo"},
		{"İstanbul", "i̇stanbul"}, {"ǅemal", "džemal"}, {"ﬀ", "ff"}, {"µ micro", "μ micro"},
		{"a&#xfdd0;b", "ab"}, {"a&#x10FFFF;b", "ab"}, {"q&#9;t", "q t"}, {"&eacute;cole", "école"},
		{"&#X41;BC", "abc"}, {"&#65", "a"}, {"& alone", "& alone"}, {"&#;x", "&#;x"}, {"&#x;y", "&#x;y"},
		{"x́ͅy", "x́ιy"}, {"ΣΑΣ", "σασ"},
		{"ẞ capital sharp", "ss capital sharp"}, {"½ half", "1⁄2 half"}, {"", ""}, {" \t ", ""},
	}
	for _, c := range cases {
		if got := nameKey(c[0]); got != c[1] {
			t.Errorf("nameKey(%q) = %q, want %q", c[0], got, c[1])
		}
	}
}
