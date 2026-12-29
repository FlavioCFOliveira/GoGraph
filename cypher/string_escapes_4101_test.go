package cypher_test

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"unicode"
	"unicode/utf16"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// uses4101 are the places of a string literal, written %s, in a statement that returns true
// when the literal is the text $want.
var uses4101 = map[string]string{
	"value":     "RETURN %s = $want",
	"element":   "RETURN [%s, 1][0] = $want",
	"map":       "RETURN {k: %s}.k = $want",
	"property":  "CREATE (n:P {s: %s}) RETURN n.s = $want",
	"set":       "MERGE (n:S) SET n.s = %s RETURN n.s = $want",
	"extracted": "UNWIND [$want] AS x WITH x WHERE x = %s RETURN true",
}

func check4101(t *testing.T, e *cypher.Engine, use, literal, want string) {
	t.Helper()
	q := fmt.Sprintf(uses4101[use], literal)
	res, err := e.RunInTx(t.Context(), q, map[string]expr.Value{"want": expr.StringValue(want)})
	if err != nil {
		t.Errorf("%s: %v", q, err)
		return
	}
	defer func() { _ = res.Close() }()
	if !res.Next() || res.ValueAt(0) != expr.BoolValue(true) || res.Err() != nil {
		t.Errorf("%s with %q is not true (%v)", q, want, res.Err())
	}
}

// TestStringEscapes pins every escape that openCypher's EscapedChar names, and that every
// other one is refused with its place (rmp #4101): a pair of \u units was stored as two
// replacement characters.
func TestStringEscapes(t *testing.T) {
	testfw.Begin(t)
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	for _, tc := range []struct{ in, want string }{
		{`\\ \' \" \b \f \n \r \t`, "\\ ' \" \b \f \n \r \t"},
		{`\u0041\u00e9\uFFFD\u0000`, "Aé\uFFFD\x00"},
		{`\uD83D\uDE00 ok`, "😀 ok"},
		{`\ud83d\ude00\uD83D\uDE00`, "😀😀"},
		{`\U0001F600\U00000042\U0010FFFF`, "😀B\U0010FFFF"},
		{`\u00410`, "A0"},
		{`\\uD83D\\N`, `\uD83D\N`},
	} {
		for use := range uses4101 {
			for _, quote := range []string{"'", `"`} {
				check4101(t, e, use, quote+tc.in+quote, tc.want)
			}
		}
	}

	for _, tc := range []struct{ in, escape, message string }{
		{`\uD83D`, `\uD83D`, "surrogate"},
		{`\uDE00`, `\uDE00`, "surrogate"},
		{`\uDE00\uD83D`, `\uDE00`, "surrogate"},
		{`\uD83D\uD83D\uDE00`, `\uD83D`, "surrogate"},
		{`\uD83D\u0041`, `\uD83D`, "surrogate"},
		{`\uD83Dx`, `\uD83D`, "surrogate"},
		{`\uD83D\uDE0`, `\uD83D`, "surrogate"},
		{`\uD83D\U0000DE00`, `\uD83D`, "surrogate"},
		{`\U0000D83D`, `\U0000D83D`, "surrogate"},
		{`\U00110000`, `\U00110000`, "beyond"},
		{`\UFFFFFFFF`, `\UFFFFFFFF`, "beyond"},
		{`\U0001F60`, `\U0001F60`, "eight"},
		{`\u004`, `\u004`, "four"},
		{`\uu0041`, `\u`, "four"},
		{`\N`, `\N`, "invalid escape"},
		{`\T`, `\T`, "invalid escape"},
		{`\101`, `\1`, "invalid escape"},
		{`\0`, `\0`, "invalid escape"},
		{`\x41`, `\x`, "invalid escape"},
		{`\d+`, `\d`, "invalid escape"},
		{"\\`", "\\`", "invalid escape"},
		{`\é`, `\é`, "invalid escape"},
		{"\\\n", "\\\n", "invalid escape"},
	} {
		for use, text := range uses4101 {
			for _, prefix := range []string{"", "EXPLAIN "} {
				// The first line has what must not move the place or hide the escape.
				q := prefix + "/* ' \\q */ // \" \\q\n" + fmt.Sprintf(text, "'é"+tc.in+"'")
				err := finishShape(e.RunInTx(t.Context(), q, map[string]expr.Value{"want": expr.StringValue("")}))
				var pe *parser.ParseError
				if !errors.As(err, &pe) {
					t.Errorf("%s in %s: %v, want a syntax error", tc.in, use, err)
					continue
				}
				column := strings.IndexByte(text, '%') + 2 // the quote and é
				if pe.OffendingToken != tc.escape || !strings.Contains(pe.Message, tc.message) || pe.Line != 2 || pe.Column != column {
					t.Errorf("%s in %s: %v, want %s at 2:%d: %s", tc.in, use, err, tc.escape, column, tc.message)
				}
			}
		}
	}

	// A parameter is a text already, and a name in backticks has no escape but a doubled one.
	raw := `\uD83D\q\N`
	check4101(t, e, "value", "$want", raw)
	res, err := e.Run(t.Context(), "RETURN 1 AS `"+raw+"`", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Columns()[0]; got != raw {
		t.Errorf("the name is %s, want %s", got, raw)
	}
	if err := res.Close(); err != nil {
		t.Error(err)
	}
}

// writeChar4101 writes c in one of the forms the grammar has for it.
func writeChar4101(r *rand.Rand, c rune) string {
	hex := testfw.Pick(r, []string{"%04x", "%04X"})
	forms := []string{fmt.Sprintf(`\U%08X`, c), fmt.Sprintf(`\U%08x`, c)}
	if hi, lo := utf16.EncodeRune(c); hi != unicode.ReplacementChar {
		forms = append(forms, fmt.Sprintf(`\u`+hex+`\u`+hex, hi, lo))
	} else {
		forms = append(forms, fmt.Sprintf(`\u`+hex, c))
	}
	if i := strings.IndexRune("\\'\"\b\f\n\r\t", c); i >= 0 {
		forms = append(forms, `\`+string(`\'"bfnrt`[i]))
	} else {
		forms = append(forms, string(c), string(c))
	}
	return testfw.Pick(r, forms)
}

// TestStringEscapesOfAnyText writes random texts in random forms and reads them back.
func TestStringEscapesOfAnyText(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	e := cypher.NewEngine(lpgtest.StringFloat64(t))
	for range testfw.AtLeast(r, 200) {
		var in, want strings.Builder
		for range r.IntN(12) {
			c := testfw.Pick(r, []rune{
				rune(r.IntN(0x80)), rune(r.IntN(0xD800)), rune(0xE000 + r.IntN(0x2000)), rune(0x10000 + r.IntN(0x100000)),
				'\\', '\'', '"', 'u', 'U', 'D', '8',
			})
			in.WriteString(writeChar4101(r, c))
			want.WriteRune(c)
		}
		quote := testfw.Pick(r, []string{"'", `"`})
		for _, use := range []string{"value", "extracted"} {
			check4101(t, e, use, quote+in.String()+quote, want.String())
		}
	}
}
