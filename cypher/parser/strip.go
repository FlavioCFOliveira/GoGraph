package parser

import (
	"strconv"
	"strings"
)

// AutoParamPrefix is the reserved name prefix [StripLiterals] gives the
// parameters it extracts. It contains spaces, and the rewritten text always
// quotes the name in backticks. An unquoted openCypher parameter name cannot
// contain a space, but a backtick-quoted one can (openCypher 677cbafa,
// grammar/openCypher.bnf: <parameter name> ::= <separated identifier>, which
// admits a <delimited identifier>). [StripLiterals] therefore refuses to rewrite
// any query whose text already contains the prefix, so a name it produces can
// never coincide with one the caller wrote.
const AutoParamPrefix = "  auto_"

// IsAutoParam reports whether name was produced by [StripLiterals].
//
// It exists because an auto-parameter must behave like the LITERAL it replaced,
// not like a parameter the caller supplied. The engine deliberately surfaces a
// type-incompatible user parameter as a typed error rather than silently
// matching nothing, while openCypher says a type-incompatible literal simply
// compares false and yields zero rows. Hoisting must not convert the second
// behaviour into the first, so the parameter type check skips these names.
func IsAutoParam(name string) bool { return strings.HasPrefix(name, AutoParamPrefix) }

// AutoParamKind is the kind of literal an [AutoParam] replaced. It is also
// written into the parameter's name (the letter after [AutoParamPrefix]), so
// the rewritten text — the plan-cache key — carries every extracted literal's
// kind: `{id: 1}` and `{id: '1'}` never share a key.
type AutoParamKind uint8

const (
	// AutoString is a single- or double-quoted string literal; name letter `s`.
	AutoString AutoParamKind = iota + 1
	// AutoInteger is a plain decimal integer literal; name letter `i`.
	AutoInteger
)

// AutoParam is one literal [StripLiterals] extracted: the parameter name the
// rewritten text refers to and the value it must be bound to. Str holds the
// value of an [AutoString], Int that of an [AutoInteger].
type AutoParam struct {
	Name string
	Str  string
	Int  int64
	Kind AutoParamKind
}

// autoNameCache holds the names of the first autoNameCached parameters of each
// kind, so the common statement names its parameters without allocating. It is
// computed once and never written afterwards.
const autoNameCached = 16

var autoNameCache = func() (t [2][autoNameCached]string) {
	for i := range autoNameCached {
		t[0][i] = AutoParamPrefix + "s" + strconv.Itoa(i)
		t[1][i] = AutoParamPrefix + "i" + strconv.Itoa(i)
	}
	return t
}()

// autoParamName returns the name of the n-th extracted literal of kind k.
func autoParamName(k AutoParamKind, n int) string {
	if n < autoNameCached {
		return autoNameCache[k-1][n]
	}
	letter := "s"
	if k == AutoInteger {
		letter = "i"
	}
	return AutoParamPrefix + letter + strconv.Itoa(n)
}

// stripMaxDepth bounds the bracket stack [StripLiterals] keeps to recognise a
// quantifier's `{m,n}`. A statement nested deeper is not rewritten at all.
const stripMaxDepth = 64

// braceWithColon marks, on the [StripLiterals] bracket stack, a brace in which a
// colon was seen at its own level: a map, whose values may be hoisted.
const braceWithColon = 'M'

// StripLiterals rewrites query so that the literals it can safely hoist become
// parameter references, and returns the rewritten text together with the
// values those parameters must be bound to, in text order. ok reports whether
// anything was hoisted; when it is false the caller must use query unchanged.
//
// # Why
//
// The plan cache is keyed on query text, so `{id: 1}` and `{id: 2}` are two
// different queries: each distinct literal re-parses and re-plans. A miss
// measured 1.61× the latency and 4.53× the allocations of a hit
// (docs/benchmarks/plan-cache-literal-miss-2026-08-10.md). Hoisting the literal
// collapses every spelling onto one cache entry. It pays only because scanning
// is far cheaper than parsing (~15 µs on the point lookup).
//
// # Why a hand-written scanner
//
// The generated ANTLR lexer cannot be used for this. Its tokenisation is
// context-dependent in exactly the places that matter: `'p42'` arrives as
// ERRCHAR, ID, ERRCHAR rather than as a string token, a bare `40` is sometimes
// ID and sometimes DIGIT, and DIGIT swallows a leading `-`. Memgraph reached
// the same conclusion and hand-wrote its stripper.
//
// # What it hoists
//
// Only inside a MATCH pattern or a WHERE predicate (a clause state machine; every
// other clause keyword ends the region), and only:
//
//   - string literals;
//   - plain decimal integers — `0`, or a digit run starting 1-9 that fits int64
//     — not adjacent to an identifier byte, `.`, `$` or a non-ASCII byte.
//
// A digit run is left in the text when it follows `-` (the sign belongs to the
// literal in some lexer contexts and not in others), `*` or `..`
// (variable-length bounds are <unsigned decimal integer> syntax, not value
// expressions), `{` or a `,` inside a brace that has no `:` (quantifier
// bounds), or `$` (a numeric parameter name). Hexadecimal, octal, exponent,
// separated, suffixed, fractional and overflowing forms are never hoisted: the
// parser reinterprets them and owns their errors.
//
// # What makes a rewrite safe
//
// The scanner is deliberately not the last word. The engine parses the
// rewritten text once per distinct shape and admits it only when
// [AutoParamsAdmitted] proves every placeholder landed in a position where the
// value alone determines the meaning; any other shape is keyed on its raw text.
// The scanner's own rules only keep the common shapes admissible.
// docs/design-plan-cache-literal-extraction.md records every position and its
// grounding.
func StripLiterals(query string) (stripped string, params []AutoParam, ok bool) {
	// Fast reject. Nothing can be hoisted from a query with no quote and no
	// digit, so the scan below would walk the whole text to conclude that.
	if !strings.ContainsAny(query, "'\"0123456789") {
		return query, nil, false
	}
	// A query that already names the reserved prefix could reference a
	// parameter this rewrite would produce; it is keyed on its raw text.
	if strings.Contains(query, AutoParamPrefix) {
		return query, nil, false
	}
	s := stripScanner{q: query}
	if !s.scan() || len(s.spans) == 0 {
		return query, nil, false
	}

	var b strings.Builder
	b.Grow(len(query) + len(s.spans)*(len(AutoParamPrefix)+6))
	prev := 0
	for k, r := range s.spans {
		b.WriteString(query[prev:r[0]])
		b.WriteString("$`")
		b.WriteString(s.params[k].Name)
		b.WriteString("`")
		prev = r[1]
	}
	b.WriteString(query[prev:])
	return b.String(), s.params, true
}

// stripScanner is the state of one [StripLiterals] scan. It is created per
// call and never shared.
type stripScanner struct {
	q      string
	i      int
	spans  [][2]int // replaced byte ranges, end exclusive
	params []AutoParam
	// hoistable is true only while the scan is inside a MATCH pattern or a
	// WHERE predicate. It is a clause state machine over the byte stream, not a
	// parse, so it can only make the scanner more conservative.
	hoistable bool
	// stack holds the open brackets: '(' '[' '{', with a brace rewritten to
	// braceWithColon once a ':' is seen at its own level (a map).
	stack [stripMaxDepth]byte
	depth int
}

// scan walks the whole query, recording every hoistable literal. It reports
// false when the query must not be rewritten at all.
func (s *stripScanner) scan() bool {
	q, n := s.q, len(s.q)
	for s.i < n {
		c := q[s.i]
		switch {
		case c == '/' && s.i+1 < n && (q[s.i+1] == '/' || q[s.i+1] == '*'):
			s.skipComment()
		case c == '`':
			s.skipBacktick()
		case c == '\'' || c == '"':
			if !s.stringLiteral() {
				// An unterminated string, or one with a wrong escape: the query
				// will not parse. Refuse, so that the parser reads it as written.
				return false
			}
		case c >= '0' && c <= '9':
			s.digits()
		case isIdentStart(c) || c >= 0x80:
			s.identifier()
		case c == '(' || c == '[' || c == '{':
			if s.depth == stripMaxDepth {
				return false
			}
			s.stack[s.depth] = c
			s.depth++
			s.i++
		case c == ')' || c == ']' || c == '}':
			if s.depth > 0 {
				s.depth--
			}
			s.i++
		case c == ':':
			if open := s.stack[:s.depth]; len(open) > 0 && open[len(open)-1] == '{' {
				open[len(open)-1] = braceWithColon
			}
			s.i++
		default:
			s.i++
		}
	}
	return true
}

// skipComment skips a line or block comment starting at s.i.
func (s *stripScanner) skipComment() {
	q, n := s.q, len(s.q)
	if q[s.i+1] == '/' {
		for s.i < n && q[s.i] != '\n' {
			s.i++
		}
		return
	}
	s.i += 2
	for s.i+1 < n && (q[s.i] != '*' || q[s.i+1] != '/') {
		s.i++
	}
	s.i = min(s.i+2, n)
}

// skipBacktick skips a backtick-quoted identifier. Its contents are not Cypher,
// and a doubled backtick is an escaped one.
func (s *stripScanner) skipBacktick() {
	q, n := s.q, len(s.q)
	s.i++
	for s.i < n {
		if q[s.i] == '`' {
			if s.i+1 < n && q[s.i+1] == '`' {
				s.i += 2
				continue
			}
			s.i++
			return
		}
		s.i++
	}
}

// stringLiteral consumes the quoted string at s.i and records it when the
// region is hoistable. It reports false for an unterminated string, and for one
// to record that has a wrong escape.
func (s *stripScanner) stringLiteral() bool {
	q, n := s.q, len(s.q)
	start, quote := s.i, q[s.i]
	s.i++
	for s.i < n {
		if q[s.i] == '\\' {
			s.i += 2
			continue
		}
		if q[s.i] == quote {
			s.i++
			if s.hoistable {
				text, err := unquoteString(q[start:s.i])
				if err != nil {
					return false // the parser reports the wrong escape, with its place
				}
				s.spans = append(s.spans, [2]int{start, s.i})
				s.params = append(s.params, AutoParam{
					Name: autoParamName(AutoString, len(s.params)),
					Str:  text,
					Kind: AutoString,
				})
			}
			return true
		}
		s.i++
	}
	return false
}

// digits consumes the digit run at s.i and records it when it is a hoistable
// plain decimal integer.
func (s *stripScanner) digits() {
	q, n := s.q, len(s.q)
	start := s.i
	for s.i < n && q[s.i] >= '0' && q[s.i] <= '9' {
		s.i++
	}
	end := s.i
	// A digit run glued to an identifier byte is part of a token the parser
	// reads differently (`1abc`, `1e3`, `1_000`, `0x1F`): consume the whole
	// token and leave it alone.
	if s.i < n && (isIdentChar(q[s.i]) || q[s.i] >= 0x80) {
		for s.i < n && (isIdentChar(q[s.i]) || q[s.i] >= 0x80) {
			s.i++
		}
		return
	}
	if !s.hoistable || !hoistableInteger(q, start, end, s.stack[:s.depth]) {
		return
	}
	v, err := strconv.ParseInt(q[start:end], 10, 64)
	if err != nil {
		return // out of int64 range: the parser owns the IntegerOverflow error
	}
	s.spans = append(s.spans, [2]int{start, end})
	s.params = append(s.params, AutoParam{
		Name: autoParamName(AutoInteger, len(s.params)),
		Int:  v,
		Kind: AutoInteger,
	})
}

// identifier consumes the identifier at s.i and updates the clause region.
func (s *stripScanner) identifier() {
	q, n := s.q, len(s.q)
	start := s.i
	for s.i < n && (isIdentChar(q[s.i]) || q[s.i] >= 0x80) {
		s.i++
	}
	// The keyword test folds case DURING the comparison instead of
	// materialising an upper-cased copy of the token. A token that contains a
	// non-ASCII byte cannot equal any of the 23 ASCII keywords under the fold,
	// because clearing the case bit of a byte >= 0x80 never yields an ASCII
	// upper-case letter.
	switch classifyClauseKeyword(q[start:s.i]) {
	case clauseHoistOn:
		s.hoistable = true
	case clauseHoistOff:
		s.hoistable = false
	case clauseOther:
		// Not a clause keyword: the region is unchanged.
	}
}

// hoistableInteger reports whether the plain decimal digit run query[start:end],
// which the caller has already found free of a glued identifier byte after it,
// may be hoisted: it is `0` or starts with 1-9, and the text before it does not
// make it part of a sign, a variable-length bound, a quantifier bound, a
// numeric parameter name or a fractional or property token.
func hoistableInteger(query string, start, end int, open []byte) bool {
	if query[start] == '0' && end-start > 1 {
		return false // a leading zero: the lexer may read an octal form
	}
	if end < len(query) && query[end] == '.' {
		return false // `1.5`, `1..3`: a fraction or a range, never a plain integer
	}
	if start > 0 {
		if p := query[start-1]; isIdentChar(p) || p == '.' || p == '$' || p >= 0x80 {
			return false
		}
	}
	// The nearest significant byte before the run, skipping white space.
	j := start - 1
	for j >= 0 && (query[j] == ' ' || query[j] == '\t' || query[j] == '\r' || query[j] == '\n') {
		j--
	}
	if j < 0 {
		return true
	}
	switch query[j] {
	case '-', '+', '*', '.', '$':
		return false
	case '{':
		return false // `{m}` / `{m,n}`: a quantifier bound, or an invalid map
	case ':':
		// A map value follows a colon inside a brace; anywhere else the colon
		// introduces a label or relationship type, which a digit run can name.
		return len(open) > 0 && open[len(open)-1] == braceWithColon
	case ',':
		// Inside a brace that has seen no ':' this is a quantifier's upper bound.
		return len(open) == 0 || open[len(open)-1] != '{'
	}
	return true
}

// clauseKind classifies an identifier token the [StripLiterals] scanner found,
// against the clause keywords that open and close a hoistable region.
type clauseKind uint8

const (
	// clauseOther is every identifier that is not one of the 23 keywords.
	clauseOther clauseKind = iota
	// clauseHoistOn is MATCH or WHERE: the two clauses whose literals may be
	// hoisted.
	clauseHoistOn
	// clauseHoistOff is every other clause keyword: it ends a hoistable region.
	clauseHoistOff
)

// The 23 classified keywords span 2 bytes (ON) to 8 (OPTIONAL). A token outside
// that range cannot be one of them, so it is rejected before any byte of it is
// read.
const (
	clauseKeywordMinLen = 2
	clauseKeywordMaxLen = 8
)

// classifyClauseKeyword is the allocation-free equivalent of
//
//	switch strings.ToUpper(tok) {
//	case "MATCH", "WHERE":  return clauseHoistOn
//	case "RETURN", ...:     return clauseHoistOff
//	}
//
// It is correct only for a pure-ASCII tok; see the reasoning at its one call
// site in [StripLiterals], which is the only place a token reaches it.
//
// The order of the tests is length, then first byte, then the whole token:
//
//   - length first, because it rejects most identifiers without reading a byte
//     of them, and because a keyword and a longer word starting with it —
//     `set` and `setting`, `for` and `forall`, `match` and `matches`, `order`
//     and `ordering`, `set` and `sets` — must never be confused. Length is
//     re-checked inside [eqFoldUpperASCII] for the same reason: the comparison
//     is of the WHOLE token, never of a prefix.
//   - first byte next, folded, so the 23 candidates collapse to at most three.
//   - then the whole token, folded byte by byte.
func classifyClauseKeyword(tok string) clauseKind {
	if len(tok) < clauseKeywordMinLen || len(tok) > clauseKeywordMaxLen {
		return clauseOther
	}
	switch tok[0] &^ asciiCaseBit {
	case 'M':
		if eqFoldUpperASCII(tok, "MATCH") {
			return clauseHoistOn
		}
		if eqFoldUpperASCII(tok, "MERGE") {
			return clauseHoistOff
		}
	case 'W':
		if eqFoldUpperASCII(tok, "WHERE") {
			return clauseHoistOn
		}
		if eqFoldUpperASCII(tok, "WITH") {
			return clauseHoistOff
		}
	case 'R':
		if eqFoldUpperASCII(tok, "RETURN") || eqFoldUpperASCII(tok, "REMOVE") {
			return clauseHoistOff
		}
	case 'C':
		if eqFoldUpperASCII(tok, "CREATE") || eqFoldUpperASCII(tok, "CALL") {
			return clauseHoistOff
		}
	case 'D':
		if eqFoldUpperASCII(tok, "DELETE") || eqFoldUpperASCII(tok, "DETACH") ||
			eqFoldUpperASCII(tok, "DROP") {
			return clauseHoistOff
		}
	case 'S':
		if eqFoldUpperASCII(tok, "SET") || eqFoldUpperASCII(tok, "SKIP") {
			return clauseHoistOff
		}
	case 'U':
		if eqFoldUpperASCII(tok, "UNWIND") || eqFoldUpperASCII(tok, "UNION") {
			return clauseHoistOff
		}
	case 'Y':
		if eqFoldUpperASCII(tok, "YIELD") {
			return clauseHoistOff
		}
	case 'F':
		if eqFoldUpperASCII(tok, "FOREACH") || eqFoldUpperASCII(tok, "FOR") {
			return clauseHoistOff
		}
	case 'O':
		if eqFoldUpperASCII(tok, "OPTIONAL") || eqFoldUpperASCII(tok, "ON") ||
			eqFoldUpperASCII(tok, "ORDER") {
			return clauseHoistOff
		}
	case 'L':
		if eqFoldUpperASCII(tok, "LIMIT") {
			return clauseHoistOff
		}
	case 'A':
		if eqFoldUpperASCII(tok, "ADD") {
			return clauseHoistOff
		}
	}
	return clauseOther
}

// asciiCaseBit is the bit that separates an ASCII letter's two cases: clearing
// it upper-cases a letter and leaves an already-upper-case one alone.
const asciiCaseBit = byte(0x20)

// eqFoldUpperASCII reports whether tok equals the ALL-UPPERCASE ASCII literal
// kw, case-insensitively, without allocating.
//
// Only tok is folded, and only by clearing [asciiCaseBit], because kw is known
// upper case at every call site: that is one operation per byte, where a
// two-sided fold such as [eqFold] costs two branches per byte. [eqFold] is kept
// as it is — it serves shortestpath.go, whose literals are lower case.
//
// Clearing the bit is safe for every byte the scanner can put in tok, not only
// for letters:
//
//	'a'-'z' (0x61-0x7A) -> 'A'-'Z' (0x41-0x5A)   the fold itself
//	'A'-'Z'                                       already clear, unchanged
//	'_'     (0x5F)      -> 0x5F                   bit already clear
//	'0'-'9' (0x30-0x39) -> 0x10-0x19              outside 'A'-'Z'
//
// so neither an underscore nor a digit can be folded onto a letter of kw, and
// no identifier containing one can be mistaken for a keyword.
func eqFoldUpperASCII(tok, kw string) bool {
	if len(tok) != len(kw) {
		return false
	}
	for i := 0; i < len(tok); i++ {
		if tok[i]&^asciiCaseBit != kw[i] {
			return false
		}
	}
	return true
}
