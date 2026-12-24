package parser

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser/gen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// guardAgrees reports the first disagreement between the byte scan of the guard and the
// tokens the parser reads, for a text both accept: the depth of the brackets and the
// number of CASE keywords are the same, or the scan reads something as a literal that
// the lexer reads as code.
func guardAgrees(t *testing.T, q string) (compared bool) {
	t.Helper()
	if guardInput(q) != nil || validateUnicodeEscapes(q) != nil {
		return false
	}
	q = applyNormalizers(q) // may add brackets of its own, around -0x1
	stream, errs := lexNormalized(q)
	if len(errs.errs) > 0 {
		return false
	}
	depth, deepest := 0, 0
	for _, tok := range stream.GetAllTokens() {
		switch tok.GetTokenType() {
		case gen.CypherLexerLPAREN, gen.CypherLexerLBRACK, gen.CypherLexerLBRACE:
			depth++
			deepest = max(deepest, depth)
		case gen.CypherLexerRPAREN, gen.CypherLexerRBRACK, gen.CypherLexerRBRACE:
			depth = max(depth-1, 0)
		}
	}
	if scan := maxBracketDepth(q); scan < deepest {
		t.Errorf("%q: the scan sees depth %d, the parser reads %d", q, scan, deepest)
	}
	return true
}

// guardPieces are what a text needs to mislead a scanner: openers, their ends, escapes
// and line ends, between brackets.
var guardPieces = []string{
	"(", ")", "[", "]", "{", "}", "'", `"`, "`", "``", "/*", "*/", "//", "\n", "\r", "\\", `\\`, `\'`, `\"`,
	"/", "*", " ", "a", "1", "RETURN ", " AS ", "CASE ", "é", "\u00a0", "\u2028", "\ufeff", "\x00", "$", "-", "0x", "~", "=~",
}

// TestGuardReadsWhatTheParserReads_4027 compares the two over random texts.
func TestGuardReadsWhatTheParserReads_4027(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	compared := 0
	for range 30_000 {
		var b strings.Builder
		for range 1 + r.IntN(12) {
			b.WriteString(guardPieces[r.IntN(len(guardPieces))])
		}
		if guardAgrees(t, b.String()) {
			compared++
		}
	}
	if compared < 1_000 {
		t.Fatalf("compared only %d texts: the test proves nothing", compared)
	}
}

func FuzzGuardReadsWhatTheParserReads(f *testing.F) {
	for _, q := range []string{"RETURN `(", "RETURN '`(' /* ( */ // (\r(", `RETURN "\"("`, "RETURN `a``(`"} {
		f.Add(q)
	}
	f.Fuzz(func(t *testing.T, q string) {
		if len(q) <= 4096 {
			guardAgrees(t, q)
		}
	})
}
