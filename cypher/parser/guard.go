package parser

import (
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/antlr4-go/antlr/v4"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser/gen"
)

// This file implements the pre-parse input guard. A Cypher query is parsed by
// building an ANTLR parse tree and walking it with a recursive visitor (see
// visitor.go). Each level of bracket/paren/brace nesting consumes one Go stack
// frame both in ANTLR's recursive-descent parser and in the visitor. A query
// with sufficiently deep nesting — e.g. RETURN ((((( … ))))) or RETURN [[[ … ]]]
// — therefore drives unbounded recursion and triggers a Go `fatal error: stack
// overflow`. A stack overflow is fatal and CANNOT be caught by recover(), so it
// kills the host process. This is reachable from any untrusted query text
// (Engine.Run, and remotely via the Bolt server), making it a denial-of-service
// vector.
//
// The guard runs once, before lexing/parsing begins, because once recursion has
// overflowed the stack there is no way to recover. It performs a single O(n)
// linear pass over the raw query bytes with no heap allocation.

const (
	// maxQueryBytes is the maximum accepted length, in bytes, of a query string.
	// Queries longer than this are rejected outright with a [*ParseError]. The
	// limit is a sanity ceiling, not a functional constraint: 1 MiB is far above
	// any legitimate Cypher query — including the largest scenario in the
	// openCypher TCK — yet bounds the work a single untrusted request can force.
	maxQueryBytes = 1 << 20 // 1 MiB

	// maxNestingDepth is the maximum accepted depth of bracket nesting — the
	// combined nesting of '(', '[' and '{'. Queries that nest deeper are
	// rejected with a [*ParseError] before any recursion begins, which is the
	// actual fix for the stack-overflow DoS (the byte-length cap alone is
	// insufficient, as even a small query can nest tens of thousands of levels).
	//
	// The bound is generous: legitimate Cypher — and every openCypher TCK
	// scenario — nests only a handful of levels. 256 leaves ample head-room for
	// any real query while keeping the worst-case parse recursion well within
	// the goroutine stack.
	maxNestingDepth = 256

	// maxCASEKeywords is the maximum number of CASE keywords accepted in a single
	// query. Each CASE creates a recursive call in checkExpr so deep nesting —
	// possible without any brackets — can overflow the Go stack. 256 is far above
	// any legitimate Cypher query's needs.
	maxCASEKeywords = maxNestingDepth // 256

	// maxBinaryOpTokens is the maximum number of binary infix operator tokens
	// accepted in a single query. The counted set is:
	//
	//   - Arithmetic / boolean: AND, OR, XOR, NOT, +, /, %, ^, and
	//     arithmetic-context - and *.
	//   - Comparison: =, <, >, <=, >=, <>, and the regex operator =~.
	//   - String / list / null predicates: IN, CONTAINS, STARTS WITH, ENDS WITH,
	//     and IS (the operator word of IS NULL / IS NOT NULL).
	//
	// Long left-recursive chains create a left-deep AST whose checkExpr recursion
	// depth (or, for a flat comparison chain, its node count) equals the operator
	// count. Without a pre-parse bound a maximal 1 MiB chain of ~500k operators
	// forces the ANTLR parser + visitor to build the whole AST (measured
	// ~0.9 s CPU + ~1.2 GB transient allocation) before the sema depth-1000
	// backstop can fire, and Parse takes no context so no deadline can interrupt
	// it — a CPU/GC amplification DoS under a concurrent burst. This was first
	// closed for the arithmetic operators (#1831) and is extended here to the
	// comparison and string/list/null predicate class, which a byte-tight chain
	// (e.g. RETURN 1=1=1…, ~2 bytes/op) exploited identically. 512 is generous
	// for any real query yet rejects such a chain in O(n) before any AST is built.
	//
	// '-' and '*' USED to be excluded because they appear structurally in
	// relationship arrows '(a)-[r]->(b)' and variable-length path patterns
	// '[:REL*1..n]'. They are now counted, but ONLY in unambiguous arithmetic
	// context (see [countBinaryOpNormal]): a '-'/'*' is counted only when both
	// immediate neighbours are operand bytes (identifier char or '.'), and '*'
	// additionally only outside '[...]' brackets unless its left neighbour is a
	// digit. The comparison operators '<'/'>' are counted with the analogous
	// arrow-exclusion rule (a '<' is not counted when it opens an incoming arrow
	// '<-', a '>' is not counted when it closes an outgoing arrow '->'), and '='
	// only in operand-adjacent context so a path assignment 'p=(…)' or a
	// 'SET n={…}' is never counted. The two-byte forms '<=', '>=', '<>', '=~'
	// are unambiguous (no relationship/VLE form produces those adjacent bytes),
	// so they are counted unconditionally, exactly as '+', '/', '%', '^' are.
	// Every relationship/VLE form places a non-operand byte ('[', ']', '>', '<',
	// '(', ')', ':', another '-', or a bracket) immediately beside the symbol, so
	// no legitimate pattern token is ever counted — the count is TCK-neutral (no
	// TCK scenario contains hundreds of operators in one expression), verified by
	// the full 3897-scenario suite.
	maxBinaryOpTokens = 512
)

// CheckQueryLength returns a [*ParseError] when query exceeds the maximum
// accepted query length (1 MiB), and nil otherwise. It is the byte-length half
// of [guardInput], exported so the DDL parse path — which routes through
// [github.com/FlavioCFOliveira/GoGraph/cypher/ir.ParseDDL] rather than this
// package's [Parse] — enforces the SAME cap with the SAME error message,
// keeping the limit defined in exactly one place ([maxQueryBytes]). The DDL
// tokeniser is iterative, so the nesting half of the guard is not needed there.
//
// The returned error is a non-nil *ParseError when the limit is exceeded; the
// typed nil is deliberately avoided (callers compare the interface against nil).
func CheckQueryLength(query string) *ParseError {
	if len(query) > maxQueryBytes {
		return tooComplex("query too large: " + itoa(len(query)) +
			" bytes exceeds the limit of " + itoa(maxQueryBytes) + " bytes")
	}
	return nil
}

// ErrTooComplex is the condition every limit on the size or the shape of a statement
// reports: length, bracket nesting, operators, CASE, steps and expression depth. The
// error a parse returns is a [*ParseError] that wraps it, so that
// errors.Is(err, ErrTooComplex) tells a statement the parser refuses to handle from one
// that is wrong.
var ErrTooComplex = errors.New("statement too complex")

// The limits a [Limits] field of zero selects.
const (
	// DefaultMaxSteps bounds [ast.Complexity.Steps].
	DefaultMaxSteps = 20_000
	// DefaultMaxExpressionDepth bounds [ast.Complexity.Depth].
	DefaultMaxExpressionDepth = 2_000
)

// The highest values [Limits] can set: they keep every recursion over a statement
// inside the stack Go gives a goroutine. The measurements are in
// docs/design-statement-limits.md.
const (
	// MaxStepsCeiling is the highest effective [Limits.MaxSteps].
	MaxStepsCeiling = 30_000
	// MaxExpressionDepthCeiling is the highest effective [Limits.MaxExpressionDepth].
	MaxExpressionDepthCeiling = 10_000
)

// Limits bounds the shape of a statement a parse accepts. The recursions of a
// compilation, of the plan and of the evaluation follow the length of a statement, not
// only its brackets: one level for each clause, hop, or `.name` of a chain. Go ends the
// process when a stack is full, so the parse refuses what would fill it, once, and
// nothing after it needs a check.
type Limits struct {
	// MaxSteps bounds the [ast.Complexity.Steps] of the statement. Zero or less selects
	// [DefaultMaxSteps]; the effective value is at most [MaxStepsCeiling].
	MaxSteps int
	// MaxExpressionDepth bounds the [ast.Complexity.Depth] of the statement. Zero or
	// less selects [DefaultMaxExpressionDepth]; the effective value is at most
	// [MaxExpressionDepthCeiling]. A chain of infix operators has the lower, fixed
	// limits of [guardInput] and of the semantic analysis.
	MaxExpressionDepth int
}

// effective returns the limits l selects.
func (l Limits) effective() Limits {
	if l.MaxSteps <= 0 {
		l.MaxSteps = DefaultMaxSteps
	}
	if l.MaxExpressionDepth <= 0 {
		l.MaxExpressionDepth = DefaultMaxExpressionDepth
	}
	return Limits{
		MaxSteps:           min(l.MaxSteps, MaxStepsCeiling),
		MaxExpressionDepth: min(l.MaxExpressionDepth, MaxExpressionDepthCeiling),
	}
}

// check returns the error of a query that exceeds l, and nil for any other.
func (l Limits) check(q ast.Query) error {
	l = l.effective()
	c := ast.Measure(q, l.MaxSteps, l.MaxExpressionDepth)
	switch {
	case c.Depth > l.MaxExpressionDepth:
		return tooComplex("expression too deep: more than " + itoa(l.MaxExpressionDepth) + " levels")
	case c.Steps > l.MaxSteps:
		return tooComplex("statement too long: more than " + itoa(l.MaxSteps) +
			" clauses, pattern parts, relationships and updated items")
	}
	return nil
}

// tooComplex returns the error of a statement over a limit.
func tooComplex(msg string) *ParseError {
	return &ParseError{Line: 1, Message: msg, cause: ErrTooComplex}
}

// guardInput validates a raw query string before lexing and parsing. It returns
// a [*ParseError] when the query exceeds [maxQueryBytes] in length, when its
// bracket nesting exceeds [maxNestingDepth], when its CASE keyword count exceeds
// [maxCASEKeywords], or when its binary operator token count exceeds
// [maxBinaryOpTokens]. It returns nil when the query is within all bounds.
//
// The nesting check is performed by [maxBracketDepth], the CASE check by
// [countCASEKeywords], and the operator check by [countBinaryOpTokens]. All
// three scanners ignore content inside string literals, escaped identifiers, and
// comments so that a legitimate query such as RETURN '(((' AS s is never
// rejected.
//
// It refuses a string, an escaped name or a comment that never ends first: the scanners
// take the rest of the text for its content, while the lexer reads that rest as code. One
// open backtick hid 400,000 parentheses from them, on which the parser overflowed the
// stack (rmp #4027). [guardTokens] repeats the two counts that bound a recursion over the
// tokens the lexer produced, so that no other disagreement can pass them.
//
// guardInput runs in O(n) time over the query bytes and allocates nothing on
// the success path beyond the returned error value on rejection.
func guardInput(query string) *ParseError {
	if err := CheckQueryLength(query); err != nil {
		return err
	}
	if err := checkClosed(query); err != nil {
		return err
	}
	if depth := maxBracketDepth(query); depth > maxNestingDepth {
		return tooComplex("query nesting too deep: bracket depth " + itoa(depth) +
			" exceeds the limit of " + itoa(maxNestingDepth))
	}
	if count := countCASEKeywords(query); count > maxCASEKeywords {
		return tooComplex("query nesting too deep: CASE keyword count " + itoa(count) +
			" exceeds the limit of " + itoa(maxCASEKeywords))
	}
	if count := countBinaryOpTokens(query); count > maxBinaryOpTokens {
		return tooComplex("query expression too complex: binary operator count " + itoa(count) +
			" exceeds the limit of " + itoa(maxBinaryOpTokens))
	}
	return nil
}

// checkClosed returns the error of a query with a string, an escaped name or a block
// comment that never ends, and nil for any other.
func checkClosed(query string) *ParseError {
	state, start := stateNormal, 0
	for i := 0; i < len(query); i++ {
		c := query[i]
		switch state {
		case stateNormal:
			start = i
			switch {
			case c == '\'':
				state = stateSingle
			case c == '"':
				state = stateDouble
			case c == '`':
				state = stateBacktick
			case c == '/' && i+1 < len(query) && query[i+1] == '/':
				state = stateLineComment
				i++
			case c == '/' && i+1 < len(query) && query[i+1] == '*':
				state = stateBlockComment
				i++
			}
		case stateSingle, stateDouble:
			switch c {
			case '\\':
				i++ // skip the escaped byte
			case query[start]:
				state = stateNormal
			}
		case stateBacktick:
			if c == '`' {
				state = stateNormal
			}
		case stateLineComment:
			if c == '\n' || c == '\r' {
				state = stateNormal
			}
		case stateBlockComment:
			if c == '*' && i+1 < len(query) && query[i+1] == '/' {
				state = stateNormal
				i++
			}
		}
	}
	e := &ParseError{OffendingToken: query[start:min(start+1, len(query))]}
	switch state {
	case stateSingle, stateDouble:
		e.Message = "unterminated string literal"
	case stateBacktick:
		e.Message = "unterminated escaped name"
	case stateBlockComment:
		e.OffendingToken, e.Message = "/*", "unterminated comment"
	default:
		return nil
	}
	before := query[:start]
	e.Line = 1 + strings.Count(before, "\n")
	e.Column = utf8.RuneCountInString(before[strings.LastIndexByte(before, '\n')+1:])
	return e
}

// guardTokens is the part of [guardInput] that keeps the parser from recursing without
// a bound, counted on the tokens it is about to read. The byte scan refuses the same
// statements before they are lexed; a statement that only this check refuses is one the
// scan read otherwise than the lexer.
func guardTokens(stream *antlr.CommonTokenStream) *ParseError {
	depth, deepest, cases := 0, 0, 0
	for _, tok := range stream.GetAllTokens() {
		switch tok.GetTokenType() {
		case gen.CypherLexerLPAREN, gen.CypherLexerLBRACK, gen.CypherLexerLBRACE:
			depth++
			deepest = max(deepest, depth)
		case gen.CypherLexerRPAREN, gen.CypherLexerRBRACK, gen.CypherLexerRBRACE:
			depth = max(depth-1, 0)
		case gen.CypherLexerCASE:
			cases++
		}
	}
	switch {
	case deepest > maxNestingDepth:
		return tooComplex("query nesting too deep: bracket depth " + itoa(deepest) +
			" exceeds the limit of " + itoa(maxNestingDepth))
	case cases > maxCASEKeywords:
		return tooComplex("query nesting too deep: CASE keyword count " + itoa(cases) +
			" exceeds the limit of " + itoa(maxCASEKeywords))
	}
	return nil
}

// scanState enumerates the lexical contexts the bracket scanner tracks. Brackets
// are only counted in [stateNormal]; in every other state the scanner is
// skipping content where '(', '[' and '{' carry no structural meaning.
type scanState uint8

const (
	stateNormal       scanState = iota // outside any string or comment
	stateSingle                        // inside a '...' single-quoted string
	stateDouble                        // inside a "..." double-quoted string
	stateBacktick                      // inside a `...` escaped identifier
	stateLineComment                   // inside a // ... line comment
	stateBlockComment                  // inside a /* ... */ block comment
)

// maxBracketDepth returns the maximum simultaneous nesting depth of '(', '[' and
// '{' in the query, counting opens and closes but ignoring any that appear
// inside Cypher string literals, escaped identifiers, or comments.
//
// String, identifier, and comment syntax follow the Cypher lexer grammar:
//
//   - '...'  single-quoted string; '\' escapes the next byte (CHAR_LITERAL).
//   - "..."  double-quoted string; '\' escapes the next byte (STRING_LITERAL).
//   - `...`  escaped identifier; the next backtick closes it (ESC_LITERAL).
//     A doubled backtick, its one escape (rmp #3150), is two back-to-back
//     runs, so scanning each run on its own covers the same bytes.
//   - // ... line comment, terminated by a newline (LINE_COMMENT).
//   - /* ... */ block comment (COMMENT).
//
// The function iterates over raw bytes. All delimiter and bracket characters are
// ASCII (single-byte in UTF-8); multi-byte runes only ever contribute
// continuation bytes >= 0x80, which never collide with the ASCII bytes inspected
// here, so a byte-level scan is correct without decoding runes. The scan runs in
// O(n) time and allocates nothing.
func maxBracketDepth(query string) int {
	state := stateNormal
	depth := 0
	maxDepth := 0

	for i := 0; i < len(query); i++ {
		c := query[i]
		switch state {
		case stateNormal:
			switch c {
			case '(', '[', '{':
				depth++
				if depth > maxDepth {
					maxDepth = depth
				}
			case ')', ']', '}':
				if depth > 0 {
					depth--
				}
			case '\'':
				state = stateSingle
			case '"':
				state = stateDouble
			case '`':
				state = stateBacktick
			case '/':
				if i+1 < len(query) {
					switch query[i+1] {
					case '/':
						state = stateLineComment
						i++ // consume the second '/'
					case '*':
						state = stateBlockComment
						i++ // consume the '*'
					}
				}
			}
		case stateSingle:
			switch c {
			case '\\':
				i++ // skip the escaped byte (incl. an escaped closing quote)
			case '\'':
				state = stateNormal
			}
		case stateDouble:
			switch c {
			case '\\':
				i++ // skip the escaped byte (incl. an escaped closing quote)
			case '"':
				state = stateNormal
			}
		case stateBacktick:
			// The next backtick closes the run; a doubled backtick reopens the
			// next run at once, which spans the same bytes as ESC_LITERAL.
			if c == '`' {
				state = stateNormal
			}
		case stateLineComment:
			if c == '\n' || c == '\r' {
				state = stateNormal
			}
		case stateBlockComment:
			if c == '*' && i+1 < len(query) && query[i+1] == '/' {
				state = stateNormal
				i++ // consume the '/'
			}
		}
	}
	return maxDepth
}

// isIdentByte reports whether b is a letter, digit, or underscore — the
// characters that may appear inside a Cypher identifier. It is used by the
// keyword scanners to enforce word boundaries without any Unicode awareness:
// all Cypher ASCII keywords are bounded by non-identifier bytes, and multi-byte
// UTF-8 continuation bytes (>= 0x80) never collide with the ASCII ranges
// tested here.
func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_'
}

// countCASEKeywords returns the number of CASE keywords (case-insensitive) in
// query that appear in normal code context — outside string literals, escaped
// identifiers, and comments. Each CASE creates a recursive call in checkExpr,
// so a query with more than [maxCASEKeywords] CASE tokens can drive unbounded
// recursion without any bracket nesting.
//
// Word-boundary semantics: a four-byte sequence c/C a/A s/S e/E is counted
// only when the byte immediately before the 'C' is not an identifier character
// (or the 'C' is at position 0) and the byte immediately after the 'E' is not
// an identifier character (or 'E' is the last byte).
//
// The scan shares the same lexical-state machine as [maxBracketDepth] and runs
// in O(n) time with no heap allocation.
func countCASEKeywords(query string) int {
	state := stateNormal
	count := 0

	for i := 0; i < len(query); i++ {
		c := query[i]
		switch state {
		case stateNormal:
			switch c {
			case '\'':
				state = stateSingle
			case '"':
				state = stateDouble
			case '`':
				state = stateBacktick
			case '/':
				if i+1 < len(query) {
					switch query[i+1] {
					case '/':
						state = stateLineComment
						i++
					case '*':
						state = stateBlockComment
						i++
					}
				}
			default:
				// Fast path: only inspect when current byte is 'C' or 'c'.
				if c != 'C' && c != 'c' {
					continue
				}
				// Need at least 4 bytes remaining (C A S E).
				if i+3 >= len(query) {
					continue
				}
				// Check 'A'/'a', 'S'/'s', 'E'/'e'.
				c1, c2, c3 := query[i+1], query[i+2], query[i+3]
				if (c1 != 'A' && c1 != 'a') ||
					(c2 != 'S' && c2 != 's') ||
					(c3 != 'E' && c3 != 'e') {
					continue
				}
				// Check left word boundary.
				if i > 0 && isIdentByte(query[i-1]) {
					continue
				}
				// Check right word boundary.
				if i+4 < len(query) && isIdentByte(query[i+4]) {
					continue
				}
				count++
				i += 3 // skip 'A', 'S', 'E'
			}
		case stateSingle:
			switch c {
			case '\\':
				i++
			case '\'':
				state = stateNormal
			}
		case stateDouble:
			switch c {
			case '\\':
				i++
			case '"':
				state = stateNormal
			}
		case stateBacktick:
			if c == '`' {
				state = stateNormal
			}
		case stateLineComment:
			if c == '\n' || c == '\r' {
				state = stateNormal
			}
		case stateBlockComment:
			if c == '*' && i+1 < len(query) && query[i+1] == '/' {
				state = stateNormal
				i++
			}
		}
	}
	return count
}

// matchKeywordOp reports whether query[i:] begins with the keyword operator kw
// (case-insensitive) at a word boundary on both sides, and returns the number
// of extra bytes to skip (len(kw)-1) so the caller can advance i past the
// keyword. It returns -1 when there is no match.
//
// prevIsIdent must be true when query[i-1] is an identifier byte (i.e. the
// left boundary is NOT clear); the caller passes this to avoid re-computing it.
func matchKeywordOp(query string, i int, prevIsIdent bool, kw string) int {
	n := len(kw)
	if i+n-1 >= len(query) {
		return -1
	}
	// Match kw case-insensitively.
	for j := 0; j < n; j++ {
		b := query[i+j]
		k := kw[j]
		// Lowercase b for comparison.
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if b != k {
			return -1
		}
	}
	// Left boundary.
	if prevIsIdent {
		return -1
	}
	// Right boundary.
	if i+n < len(query) && isIdentByte(query[i+n]) {
		return -1
	}
	return n - 1 // bytes to advance beyond the first char
}

// matchTwoWordKeywordOp reports whether query[i:] begins with the two-word
// keyword operator "w1 w2" (case-insensitive, e.g. "starts with"), with a clear
// word boundary before w1 and after w2 and only ASCII spaces/tabs between the
// two words, and returns the number of extra bytes to skip past the whole
// operator (so the caller advances i to its last byte). It returns -1 when there
// is no match. prevIsIdent must be true when query[i-1] is an identifier byte
// (the left boundary is then NOT clear). Both w1 and w2 must be lowercase.
func matchTwoWordKeywordOp(query string, i int, prevIsIdent bool, w1, w2 string) int {
	if prevIsIdent {
		return -1
	}
	// Match w1 case-insensitively.
	n1 := len(w1)
	if i+n1 > len(query) {
		return -1
	}
	for j := 0; j < n1; j++ {
		b := query[i+j]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if b != w1[j] {
			return -1
		}
	}
	// Require at least one separating space or tab, then skip the run.
	j := i + n1
	if j >= len(query) || (query[j] != ' ' && query[j] != '\t') {
		return -1
	}
	for j < len(query) && (query[j] == ' ' || query[j] == '\t') {
		j++
	}
	// Match w2 case-insensitively.
	n2 := len(w2)
	if j+n2 > len(query) {
		return -1
	}
	for k := 0; k < n2; k++ {
		b := query[j+k]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if b != w2[k] {
			return -1
		}
	}
	// Right word boundary after w2.
	end := j + n2
	if end < len(query) && isIdentByte(query[end]) {
		return -1
	}
	return end - i - 1 // bytes to advance beyond the first char
}

// countBinaryOpTokens returns the number of binary infix operator tokens in
// query that appear in normal code context — outside string literals, escaped
// identifiers, and comments. Counted tokens are:
//
//   - Keyword operators: AND, OR, XOR, NOT (case-insensitive, word-bounded)
//   - Predicate keywords: IN, CONTAINS, STARTS WITH, ENDS WITH, IS
//     (case-insensitive, word-bounded; IS is the operator word of the
//     IS NULL / IS NOT NULL predicates)
//   - Symbol operators:  +  /  %  ^
//   - Comparison operators:  =  <  >  <=  >=  <>  =~
//   - Arithmetic-context '-' and '*' and arrow-disambiguated '<'/'>'/'=' (see
//     [countBinaryOpNormal] for the exact, false-positive-free rules that
//     distinguish them from relationship arrows and variable-length path
//     patterns).
//
// Long left-recursive chains of these operators build left-deep BinaryOp AST
// nodes whose checkExpr recursion depth equals the operator count. A query with
// more than [maxBinaryOpTokens] such tokens can therefore drive an expensive,
// uninterruptible parse+visitor pass with no bracket nesting; the pre-parse
// count rejects it in O(n) before any AST is built.
//
// The scan tracks square-bracket ('[' / ']') nesting depth so the '*' rule can
// exclude variable-length path patterns; it otherwise shares the same
// lexical-state machine as [maxBracketDepth] and runs in O(n) time with no heap
// allocation.
func countBinaryOpTokens(query string) int {
	state := stateNormal
	count := 0
	sqDepth := 0 // '[' nesting depth in stateNormal, for the '*' arithmetic rule

	for i := 0; i < len(query); i++ {
		c := query[i]
		switch state {
		case stateNormal:
			count, i, state, sqDepth = countBinaryOpNormal(query, i, c, count, state, sqDepth)
		case stateSingle:
			switch c {
			case '\\':
				i++
			case '\'':
				state = stateNormal
			}
		case stateDouble:
			switch c {
			case '\\':
				i++
			case '"':
				state = stateNormal
			}
		case stateBacktick:
			if c == '`' {
				state = stateNormal
			}
		case stateLineComment:
			if c == '\n' || c == '\r' {
				state = stateNormal
			}
		case stateBlockComment:
			if c == '*' && i+1 < len(query) && query[i+1] == '/' {
				state = stateNormal
				i++
			}
		}
	}
	return count
}

// countBinaryOpNormal handles one byte in stateNormal for [countBinaryOpTokens].
// It returns updated (count, i, state, sqDepth), where sqDepth is the running
// '[' nesting depth used to disambiguate '*'.
//
// The '-' and '*' rules are deliberately conservative so that no legitimate
// relationship or variable-length-path token is ever counted (that would break
// TCK conformance), while a dense arithmetic chain — the DoS vector — is still
// caught:
//
//   - '-' is counted only when BOTH immediate neighbours are operand bytes
//     (identifier char or '.'), i.e. it sits between two operands as in "1-1" or
//     "a-b" or "n.x-n.y". Every relationship form places a non-operand byte
//     immediately beside the dash — "-[", "]-", "->", "<-", "--", "-(", ")-" —
//     so a pattern dash is never counted. Spaced arithmetic ("1 - 2") is also
//     not counted (a space is not an operand byte); that is acceptable because
//     the guard targets the maximally dense, byte-tight chain a hostile client
//     uses to inflate operator count per byte.
//   - '*' is counted under the same operand-adjacency rule AND only when it is
//     outside '[...]' brackets, unless its left neighbour is a digit. Every
//     variable-length form — "[*", "[:T*", "[r*", "[r:T*" — is inside brackets
//     with a non-digit ('[', ':', or a type-name letter) immediately before the
//     '*', so it is never counted, while arithmetic "2*3" (or "[1*2]" inside a
//     list literal) is.
//
// The comparison and predicate operators are counted with the same discipline:
//
//   - The two-byte comparison tokens '<=', '>=', '<>' and the regex operator
//     '=~' are counted unconditionally (like '+'/'/'): no relationship or VLE
//     form ever places those two bytes adjacent, so they are unambiguous.
//   - A single '<' is counted unless it opens an incoming relationship arrow,
//     i.e. unless its right neighbour is '-' ("<-", "<--", "<-["). A single '>'
//     is counted unless it closes an outgoing arrow, i.e. unless its left
//     neighbour is '-' ("->", "-->", "]->"). Every arrow therefore stays
//     uncounted while a byte-tight comparison chain "a<b<c" / "1>2>3" is caught.
//   - A single '=' is counted only when operand-adjacent on both sides (as for
//     '-'), so a comparison "1=1" is caught while a path assignment "p=(…)" or a
//     "SET n={…}" — whose right neighbour is '(' or '{' — is never counted.
//   - The predicate keywords IN, CONTAINS, STARTS WITH, ENDS WITH and IS are
//     counted word-bounded via [matchKeywordOp] / [matchTwoWordKeywordOp].
func countBinaryOpNormal(query string, i int, c byte, count int, state scanState, sqDepth int) (int, int, scanState, int) {
	prevIsIdent := i > 0 && isIdentByte(query[i-1])
	switch c {
	case '\'':
		state = stateSingle
	case '"':
		state = stateDouble
	case '`':
		state = stateBacktick
	case '[':
		sqDepth++
	case ']':
		if sqDepth > 0 {
			sqDepth--
		}
	case '/':
		if i+1 < len(query) {
			switch query[i+1] {
			case '/':
				state = stateLineComment
				i++
				return count, i, state, sqDepth
			case '*':
				state = stateBlockComment
				i++
				return count, i, state, sqDepth
			}
		}
		// '/' not followed by '/' or '*' — divide operator.
		count++
	case '+', '%', '^':
		count++
	case '-':
		if operandAdjacent(query, i) {
			count++
		}
	case '*':
		if operandAdjacent(query, i) && (sqDepth == 0 || isDigitByte(query[i-1])) {
			count++
		}
	case '=':
		// '=~' regex operator (unambiguous two-byte token); otherwise a bare '='
		// counted only in operand-adjacent comparison context.
		if i+1 < len(query) && query[i+1] == '~' {
			count++
			i++
		} else if operandAdjacent(query, i) {
			count++
		}
	case '<':
		// '<=' / '<>' are unambiguous two-byte comparison operators; a single
		// '<' is a comparison unless it opens an incoming arrow "<-".
		if i+1 < len(query) {
			if b := query[i+1]; b == '=' || b == '>' {
				count++
				i++
			} else if b != '-' {
				count++
			}
		}
	case '>':
		// '>=' is an unambiguous two-byte comparison operator; a single '>' is a
		// comparison unless it closes an outgoing arrow "->".
		if i+1 < len(query) && query[i+1] == '=' {
			count++
			i++
		} else if i > 0 && query[i-1] != '-' {
			count++
		}
	case 'A', 'a':
		if skip := matchKeywordOp(query, i, prevIsIdent, "and"); skip >= 0 {
			count++
			i += skip
		}
	case 'O', 'o':
		if skip := matchKeywordOp(query, i, prevIsIdent, "or"); skip >= 0 {
			count++
			i += skip
		}
	case 'X', 'x':
		if skip := matchKeywordOp(query, i, prevIsIdent, "xor"); skip >= 0 {
			count++
			i += skip
		}
	case 'N', 'n':
		if skip := matchKeywordOp(query, i, prevIsIdent, "not"); skip >= 0 {
			count++
			i += skip
		}
	case 'I', 'i':
		if skip := matchKeywordOp(query, i, prevIsIdent, "in"); skip >= 0 {
			count++
			i += skip
		} else if skip := matchKeywordOp(query, i, prevIsIdent, "is"); skip >= 0 {
			count++
			i += skip
		}
	case 'C', 'c':
		if skip := matchKeywordOp(query, i, prevIsIdent, "contains"); skip >= 0 {
			count++
			i += skip
		}
	case 'S', 's':
		if skip := matchTwoWordKeywordOp(query, i, prevIsIdent, "starts", "with"); skip >= 0 {
			count++
			i += skip
		}
	case 'E', 'e':
		if skip := matchTwoWordKeywordOp(query, i, prevIsIdent, "ends", "with"); skip >= 0 {
			count++
			i += skip
		}
	}
	return count, i, state, sqDepth
}

// operandAdjacent reports whether the byte at query[i] sits directly between two
// operand bytes (identifier char or '.'), with no intervening whitespace. It is
// the false-positive-free test the '-' and '*' arithmetic-operator counters use:
// relationship arrows and variable-length path patterns always place a
// non-operand byte immediately beside the symbol, so they never satisfy it.
func operandAdjacent(query string, i int) bool {
	return i > 0 && i+1 < len(query) && isOperandByte(query[i-1]) && isOperandByte(query[i+1])
}

// isOperandByte reports whether b can be the last byte of a left operand or the
// first byte of a right operand of a binary arithmetic operator: an identifier
// byte (letter, digit, underscore) or '.' (property access / decimal point).
func isOperandByte(b byte) bool { return isIdentByte(b) || b == '.' }

// isDigitByte reports whether b is an ASCII decimal digit.
func isDigitByte(b byte) bool { return b >= '0' && b <= '9' }

// itoa renders a non-negative int as decimal without importing strconv, keeping
// the guard's dependency surface minimal. Negative values are not expected here
// (lengths and depths are always >= 0).
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte // enough for a 64-bit int
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
