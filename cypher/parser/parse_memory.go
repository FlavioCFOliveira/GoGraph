package parser

import (
	"context"

	"github.com/antlr4-go/antlr/v4"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser/gen"
)

// This file estimates the memory of a parse before the parse takes it (rmp #4031). The
// token stream, the parse tree and the AST are all alive when the tree has been walked,
// and they take some 1,300 bytes for each byte of a list of numbers.
//
// Each stage of the parse stops at the first error, so a text no rule accepts holds no
// more than its part before the error, and the tree of the first stage is garbage when
// the second one starts.
//
// The contexts of the tree may be those of an earlier parse ([gen.Contexts]). The estimate
// counts them as new, as it bounds what the parse holds. What an idle one keeps, some
// 128 KiB at most, is not reserved.
//
// The tokens are read twice: first one at a time, keeping none, for the estimate, and
// then into the stream the parser needs. The caller so reserves the whole amount at once
// and never waits for memory while it holds some.

// What a parse holds, in bytes. The costs are upper bounds, measured by
// TestParseMemoryEstimate over every rule of the grammar that repeats.
const (
	// meterBase is what a parse holds without its tokens.
	meterBase = 16 << 10
	// meterToken is a token and its slots in the stream, which grows by copying.
	meterToken = 136
	// meterLight is a leaf of the tree: a separator, a bracket that ends, an operator. It
	// is margin: the other costs cover the leaves of every shape measured so far.
	meterLight = 96
	// meterName is a token that opens a few rules: a name after a dot or a colon, a
	// bracket or a keyword after an operand.
	meterName = 640
	// meterOperand is a token that can begin an expression, which opens the 15 rules
	// between an expression and its atom.
	meterOperand = 2560

	// meterText is what the copies of the text take for each byte of it: characters of
	// four bytes for the lexer and for the names of the columns, and the literals.
	meterText = 16
)

// openBracket is a bracket that has not ended.
type openBracket struct {
	kind  int   // its token type
	chain int32 // the levels of the chain it is a subscript of, itself included, or 0
}

// tokenMeter reads the tokens of a statement in order. It adds up the memory of their
// parse, and what would let the parser or its tree go too deep. The zero value is ready.
type tokenMeter struct {
	bytes int64

	depth, deepest int // brackets
	cases          int // CASE keywords
	longest        int // levels of the longest chain, such as a.b[0].c, which has 3, or of minus signs

	signs   int  // minus signs in a row that end at the last token, as in - - 1, which has 2
	chain   int  // levels of the chain that ends at the last token
	dotted  bool // the chain has only names: it is a namespace when "(" follows
	called  bool // the chain began after CALL: with only names, it is that of a procedure
	prev    int  // type of the last token the parser reads
	operand bool // the last token ends an operand
	key     bool // the last token is charged as an operand, and is a key when ":" follows

	open [maxNestingDepth + 1]openBracket // by depth; deeper ones are not kept
}

// endChain records the chain that ends at the last token.
func (m *tokenMeter) endChain() {
	if !m.dotted || !m.called {
		m.longest = max(m.longest, m.chain)
	}
	m.chain = 0
}

// inBrace reports whether the last bracket still open is "{", where ":" separates a key
// from an expression. Elsewhere a label or a type follows it.
func (m *tokenMeter) inBrace() bool {
	return m.depth > 0 && m.depth <= maxNestingDepth && m.open[m.depth].kind == gen.CypherLexerLBRACE
}

// add reads one token.
func (m *tokenMeter) add(kind, channel int) {
	m.bytes += meterToken
	if channel != antlr.TokenDefaultChannel {
		return
	}
	prev, operand, key, signs := m.prev, m.operand, m.key, m.signs
	m.prev, m.operand, m.key, m.signs = kind, false, false, 0
	switch kind {
	case gen.CypherLexerLPAREN, gen.CypherLexerLBRACK, gen.CypherLexerLBRACE:
		m.addOpen(kind, operand)
	case gen.CypherLexerRPAREN, gen.CypherLexerRBRACK, gen.CypherLexerRBRACE:
		m.bytes += meterLight
		m.endChain()
		if m.depth == 0 {
			return
		}
		if m.depth <= maxNestingDepth {
			m.chain = int(m.open[m.depth].chain)
		}
		m.depth--
		m.dotted, m.operand = false, true
	case gen.CypherLexerDOT:
		m.bytes += meterLight
		if operand {
			m.dotted = m.dotted || m.chain == 0
			m.chain++
		} else {
			m.endChain()
		}
	case gen.CypherLexerCOLON:
		m.bytes += meterLight
		if key {
			m.bytes -= meterOperand - meterName
		}
		m.endChain()
	case gen.CypherLexerCOMMA, gen.CypherLexerSEMI, gen.CypherLexerRANGE, gen.CypherLexerSTICK, gen.CypherLexerDOLLAR,
		gen.CypherLexerASSIGN, gen.CypherLexerADD_ASSIGN, gen.CypherLexerLE, gen.CypherLexerGE, gen.CypherLexerGT,
		gen.CypherLexerLT, gen.CypherLexerNOT_EQUAL, gen.CypherLexerDIV,
		gen.CypherLexerMOD, gen.CypherLexerCARET, gen.CypherLexerMULT, gen.CypherLexerDOUBLEBAR, gen.CypherLexerREGEX_MATCH,
		antlr.TokenEOF:
		m.bytes += meterLight
		m.endChain()
	case gen.CypherLexerSUB, gen.CypherLexerPLUS:
		m.bytes += meterLight
		if !operand {
			m.bytes += meterName // a sign
			m.signs = signs
			if kind == gen.CypherLexerSUB { // a plus has no level in the tree
				m.signs++
			}
			m.longest = max(m.longest, m.signs-1) // the last one may be part of a number
		}
		m.endChain()
	default:
		if kind == gen.CypherLexerCASE {
			m.cases++
		}
		if prev == gen.CypherLexerDOT {
			m.bytes += meterName
			m.operand = true
			return
		}
		m.endChain()
		m.dotted, m.called = false, prev == gen.CypherLexerCALL
		if operand || (prev == gen.CypherLexerCOLON && !m.inBrace()) {
			m.bytes += meterName
		} else {
			m.bytes += meterOperand
			m.key = m.inBrace() && (prev == gen.CypherLexerLBRACE || prev == gen.CypherLexerCOMMA)
		}
		switch kind {
		case gen.CypherLexerID, gen.CypherLexerESC_LITERAL, gen.CypherLexerDIGIT, gen.CypherLexerFLOAT,
			gen.CypherLexerSTRING_LITERAL, gen.CypherLexerCHAR_LITERAL,
			gen.CypherLexerTRUE, gen.CypherLexerFALSE, gen.CypherLexerNULL_W, gen.CypherLexerEND:
			m.operand = true
		}
	}
}

// addOpen reads a bracket that opens; operand reports that it follows an operand, as in
// a[0], f(0) and n{.a}.
func (m *tokenMeter) addOpen(kind int, operand bool) {
	b := openBracket{kind: kind}
	switch {
	case operand && kind == gen.CypherLexerLBRACK:
		m.chain++
		b.chain = int32(m.chain) // at most one for each byte of the text
		m.chain = 0
	case operand && kind == gen.CypherLexerLPAREN && m.dotted:
		m.chain = 0 // the names were a namespace
	default:
		m.endChain()
	}
	m.dotted = false
	if operand {
		m.bytes += meterName
	} else {
		m.bytes += meterOperand
	}
	m.depth++
	m.deepest = max(m.deepest, m.depth)
	if m.depth <= maxNestingDepth {
		m.open[m.depth] = b
	}
}

// check returns the error of tokens the parser must not read under l. A chain has a
// level of the syntax tree for each of its links, so it is refused here with the error
// [Limits.check] gives it, before its tree takes the memory.
func (m *tokenMeter) check(l Limits) *ParseError {
	switch most := l.effective().MaxExpressionDepth; {
	case m.deepest > maxNestingDepth:
		return tooComplex("query nesting too deep: bracket depth " + itoa(m.deepest) +
			" exceeds the limit of " + itoa(maxNestingDepth))
	case m.cases > maxCASEKeywords:
		return tooComplex("query nesting too deep: CASE keyword count " + itoa(m.cases) +
			" exceeds the limit of " + itoa(maxCASEKeywords))
	case m.longest > most:
		return tooDeep(most)
	}
	return nil
}

// estimateParse returns the most bytes the parse of text holds at a time. It holds four
// bytes for each character while it runs. It returns the error of [tokenMeter.check], and
// that of ctx when it is done.
func estimateParse(ctx context.Context, text string, l Limits) (int64, error) {
	lexer := gen.NewCypherLexer(antlr.NewInputStream(text))
	lexer.RemoveErrorListeners()
	var m tokenMeter
	for i := 0; ; i++ {
		if i%predictionStep == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		tok := lexer.NextToken()
		m.add(tok.GetTokenType(), tok.GetChannel())
		if tok.GetTokenType() == antlr.TokenEOF {
			break
		}
	}
	if err := m.check(l); err != nil {
		return 0, err
	}
	return meterBase + m.bytes + meterText*int64(len(text)), nil
}
