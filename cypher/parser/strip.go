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
	// AutoInteger is a plain decimal integer literal, with the minus before it if
	// it has one; name letter `i`.
	AutoInteger
	// AutoFloat is a float literal in common notation, `1.5`, with the minus before
	// it if it has one; name letter `f`.
	AutoFloat
)

// autoKindLetters holds the name letter of each [AutoParamKind], in their order.
const autoKindLetters = "sif"

// AutoParam is one literal [StripLiterals] extracted: the parameter name the
// rewritten text refers to and the value it must be bound to. Str holds the
// value of an [AutoString], Int that of an [AutoInteger], Float that of an
// [AutoFloat].
type AutoParam struct {
	Name  string
	Str   string
	Int   int64
	Float float64
	Kind  AutoParamKind
}

// autoNameCache holds the names of the first autoNameCached parameters of each
// kind, so the common statement names its parameters without allocating. It is
// computed once and never written afterwards.
const autoNameCached = 16

var autoNameCache = func() (t [len(autoKindLetters)][autoNameCached]string) {
	for k := range t {
		for i := range t[k] {
			t[k][i] = AutoParamPrefix + autoKindLetters[k:k+1] + strconv.Itoa(i)
		}
	}
	return t
}()

// autoParamName returns the name of the n-th extracted literal of kind k.
func autoParamName(k AutoParamKind, n int) string {
	if n < autoNameCached {
		return autoNameCache[k-1][n]
	}
	return AutoParamPrefix + autoKindLetters[k-1:k] + strconv.Itoa(n)
}

// stripMaxDepth bounds the bracket stack [StripLiterals] keeps to recognise a
// quantifier's `{m,n}`. A statement nested deeper is not rewritten at all.
const stripMaxDepth = 64

// What the [StripLiterals] bracket stack holds for a bracket that is more than its byte.
const (
	// braceWithColon is a brace in which a colon was seen at its own level: a map,
	// whose values may be hoisted.
	braceWithColon = 'M'
	// callParen is a parenthesis that follows a name: the arguments of a function.
	callParen = 'C'
	// listAfterIn is a square bracket that follows IN: the list of a membership test.
	listAfterIn = 'L'
)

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
// The generated ANTLR lexer makes an object of every token of a text whose parse
// the plan cache then saves. Memgraph hand-wrote its stripper too.
//
// # What it hoists
//
// Three kinds of literal: strings; plain decimal integers (`0`, or a digit run
// starting 1-9, that fits int64); and floats in common notation (`1.5`). A minus
// before a number is part of it, as it is for the parser, so `-5` is one literal.
// None is adjacent to an identifier byte, `.`, `$` or a non-ASCII byte.
//
// And only in these places, found by a clause state machine:
//
//   - in a MATCH pattern or a WHERE predicate, strings and unsigned integers
//     anywhere, and signed numbers and floats where the text around them shows a
//     whole operand of a comparison, element of an IN list, or value of a
//     pattern's property map ([stripScanner.wholeOperand]);
//   - in CREATE and MERGE, the whole value of an entry of a pattern's property map;
//   - in SET, ON CREATE SET and ON MATCH SET, the whole right side of `n.p = …`.
//
// Every other clause keyword ends the region. A digit run is left in the text when
// it follows `+`, `*` or `..` (variable-length bounds are <unsigned decimal
// integer> syntax, not value expressions), `{` or a `,` inside a brace that has no
// `:` (quantifier bounds), or `$` (a numeric parameter name). Hexadecimal, octal,
// exponent, separated, suffixed and overflowing forms are never hoisted: the
// parser owns their errors.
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
	// region is the clause the scan is in: clauseHoistOn, clausePattern or clauseSet
	// where literals may be hoisted, else clauseHoistOff or clauseOther. It is a state
	// machine over the byte stream, not a parse; what it gets wrong the gate refuses.
	region clauseKind
	// base is depth at the keyword that began region.
	base int
	// projecting reports that the scan is in the items of a RETURN or WITH, whose
	// keyword stood at depth projection.
	projecting bool
	projection int
	// wordEnd is the end of the last name read that is no clause keyword.
	wordEnd int
	// stack holds the open brackets: '(' '[' '{', or one of braceWithColon,
	// callParen and listAfterIn.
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
			s.stack[s.depth] = s.bracket(c)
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
			if s.hoistableString(start) {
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

// digits consumes the number at s.i, a digit run or two with a point between them, and
// records it, with the minus before it, when it is hoistable.
func (s *stripScanner) digits() {
	q, n := s.q, len(s.q)
	start := s.i
	s.digitRun()
	plain := q[start] != '0' || s.i-start == 1 // with a leading zero the lexer may read an octal form
	kind := AutoInteger
	if s.i+1 < n && q[s.i] == '.' && q[s.i+1] >= '0' && q[s.i+1] <= '9' {
		kind = AutoFloat
		s.i++
		s.digitRun()
	}
	end := s.i
	// A number glued to an identifier byte is part of a token the parser reads
	// differently (`1abc`, `1e3`, `1_000`, `0x1F`, `1.5f`): consume the whole token
	// and leave it alone.
	if s.i < n && (isIdentChar(q[s.i]) || q[s.i] >= 0x80) {
		for s.i < n && (isIdentChar(q[s.i]) || q[s.i] >= 0x80) {
			s.i++
		}
		return
	}
	if !plain || end < n && q[end] == '.' { // `1..3`, `1.5.x`: never a plain number
		return
	}
	begin, ok := s.hoistableNumber(start, end, kind)
	if !ok {
		return
	}
	p := AutoParam{Name: autoParamName(kind, len(s.params)), Kind: kind}
	text := q[start:end]
	if begin != start {
		text = "-" + text // what stands between the two makes no difference
	}
	var err error
	if kind == AutoFloat {
		p.Float, err = strconv.ParseFloat(text, 64)
	} else {
		p.Int, err = strconv.ParseInt(text, 10, 64)
	}
	if err != nil {
		return // out of range: the parser owns the overflow error
	}
	s.spans = append(s.spans, [2]int{begin, end})
	s.params = append(s.params, p)
}

// digitRun moves s.i past the decimal digits at it.
func (s *stripScanner) digitRun() {
	for s.i < len(s.q) && s.q[s.i] >= '0' && s.q[s.i] <= '9' {
		s.i++
	}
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
	kind := classifyClauseKeyword(q[start:s.i])
	if kind == clauseOther || s.isName(start) {
		s.wordEnd = s.i
		return
	}
	s.region, s.base = kind, s.depth
	if s.projecting && s.depth > s.projection {
		return // a clause of a subquery, or the WHERE of a quantifier, inside an item
	}
	s.projecting, s.projection = kind == clauseProjection, s.depth
}

// isName reports whether the word at start, which ends at s.i and is spelled as a clause
// keyword, is a label, a relationship type, a property or the key of a map, as in
// `(o:Order {limit: 5})`.
func (s *stripScanner) isName(start int) bool {
	if j := s.before(start); j >= 0 && (s.q[j] == ':' || s.q[j] == '.') {
		return true
	}
	if s.depth == 0 || s.stack[s.depth-1] != '{' && s.stack[s.depth-1] != braceWithColon {
		return false
	}
	j := s.after(s.i)
	return j < len(s.q) && s.q[j] == ':'
}

// bracket returns what the stack holds for the opening bracket c at s.i.
func (s *stripScanner) bracket(c byte) byte {
	switch c {
	case '(':
		if j := s.before(s.i); j >= 0 && j == s.wordEnd-1 {
			return callParen
		}
	case '[':
		if s.wordBefore(s.i, "IN") {
			return listAfterIn
		}
	}
	return c
}

// before returns the index of the nearest byte before i that is no white space, or -1.
func (s *stripScanner) before(i int) int {
	i--
	for i >= 0 && isSpace(s.q[i]) {
		i--
	}
	return i
}

// after returns the index of the nearest byte at or after i that is no white space, or
// the length of the text.
func (s *stripScanner) after(i int) int {
	for i < len(s.q) && isSpace(s.q[i]) {
		i++
	}
	return i
}

// wordBefore reports whether the word before i is one of the upper-case words, as a
// keyword: not the name of a property or of a parameter.
func (s *stripScanner) wordBefore(i int, words ...string) bool {
	end := s.before(i) + 1
	start := end
	for start > 0 && isIdentChar(s.q[start-1]) {
		start--
	}
	if start == end {
		return false
	}
	if j := s.before(start); j >= 0 && (s.q[j] == '.' || s.q[j] == '$' || s.q[start-1] >= 0x80) {
		return false
	}
	for _, w := range words {
		if eqFoldUpperASCII(s.q[start:end], w) {
			return true
		}
	}
	return false
}

// hoistableString reports whether the string between start and s.i may be hoisted.
func (s *stripScanner) hoistableString(start int) bool {
	switch s.region {
	case clauseHoistOn:
		return true
	case clausePattern:
		return s.wholePropertyValue(s.before(start), s.i)
	case clauseSet:
		return s.wholeAssignedValue(s.before(start), s.i)
	}
	return false
}

// hoistableNumber reports whether the number at [start, end), which the caller has found
// free of a glued identifier byte and of a point after it, may be hoisted, and where it
// begins: at the minus before it, if it has one.
func (s *stripScanner) hoistableNumber(start, end int, kind AutoParamKind) (begin int, ok bool) {
	if s.region != clauseHoistOn && s.region != clausePattern && s.region != clauseSet {
		return start, false
	}
	if start > 0 {
		if p := s.q[start-1]; isIdentChar(p) || p == '.' || p == '$' || p >= 0x80 {
			return start, false
		}
	}
	prev := s.before(start)
	if prev >= 0 && s.q[prev] == '-' {
		start, prev = prev, s.before(prev)
	} else if s.region == clauseHoistOn && kind == AutoInteger {
		return start, s.hoistableInteger(prev)
	}
	switch s.region {
	case clausePattern:
		ok = s.wholePropertyValue(prev, end)
	case clauseSet:
		ok = s.wholeAssignedValue(prev, end)
	default:
		ok = s.wholeOperand(prev, end)
	}
	return start, ok
}

// wholePropertyValue reports whether the literal between the byte prev, the nearest
// significant one before it, and end is the whole value of an entry of the property map
// of a node or relationship pattern. In CREATE and MERGE the pattern stands directly in
// the clause, so a map inside a value is not taken for one.
func (s *stripScanner) wholePropertyValue(prev, end int) bool {
	d := s.depth
	if prev < 0 || s.q[prev] != ':' || d < 2 || s.stack[d-1] != braceWithColon ||
		s.stack[d-2] != '(' && s.stack[d-2] != '[' || s.region == clausePattern && d != s.base+2 {
		return false
	}
	next := s.after(end)
	return next < len(s.q) && (s.q[next] == ',' || s.q[next] == '}')
}

// wholeAssignedValue reports whether the literal between the byte prev, the nearest
// significant one before it, and end is the whole right side of a `name = …` of the SET
// clause the scan is in: the next item, clause or closing bracket, or the end of the
// statement, follows it.
func (s *stripScanner) wholeAssignedValue(prev, end int) bool {
	if s.depth != s.base || prev < 0 || s.q[prev] != '=' {
		return false
	}
	// `n['k'] = …` has a computed key, and `n += …` and `<=` are no assignment.
	name := s.before(prev)
	if name < 0 || !isIdentChar(s.q[name]) && s.q[name] != '`' && s.q[name] < 0x80 {
		return false
	}
	next := s.after(end)
	if next == len(s.q) {
		return true
	}
	switch s.q[next] {
	case ',', ';', ')', '}':
		return true
	}
	stop := next
	for stop < len(s.q) && isIdentChar(s.q[stop]) {
		stop++
	}
	return classifyClauseKeyword(s.q[next:stop]) != clauseOther
}

// wholeOperand reports whether the signed number or the float between the byte prev, the
// nearest significant one before it, and end is a whole operand of a comparison, element
// of an IN list or value of a pattern's property map, as far as the text around it shows.
// Elsewhere the gate would refuse it, and with it the whole statement, whose other
// literals are shared as long as this one stays in the text.
func (s *stripScanner) wholeOperand(prev, end int) bool {
	if prev < 0 || s.projecting {
		return false
	}
	switch c := s.q[prev]; {
	case c == ':':
		return s.wholePropertyValue(prev, end)
	case c == '=' || c == '<' || c == '>':
	case c == '[' || c == ',':
		if s.depth == 0 || s.stack[s.depth-1] != listAfterIn {
			return false
		}
	case !s.wordBefore(prev+1, "WHERE", "AND", "OR", "XOR", "NOT"):
		return false
	}
	next := s.after(end)
	return next == len(s.q) || strings.IndexByte("+-*/%^|[.:", s.q[next]) < 0
}

// hoistableInteger reports whether an unsigned integer of a MATCH pattern or a WHERE
// predicate may be hoisted: the byte prev, the nearest significant one before it, does
// not make it part of a sum, a variable-length bound, a quantifier bound, a numeric
// parameter name or a property token.
func (s *stripScanner) hoistableInteger(prev int) bool {
	if prev < 0 {
		return true
	}
	open := s.stack[:s.depth]
	switch s.q[prev] {
	case '+', '*', '.', '$':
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
	// clausePattern is CREATE or MERGE: the property values of its pattern may be
	// hoisted.
	clausePattern
	// clauseSet is SET: the literals it assigns to a property may be hoisted.
	clauseSet
	// clauseProjection is RETURN or WITH: it ends a hoistable region, and the source
	// text of its items can name a column.
	clauseProjection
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
//	case "CREATE", "MERGE": return clausePattern
//	case "SET":             return clauseSet
//	case "RETURN", "WITH":  return clauseProjection
//	case "REMOVE", ...:     return clauseHoistOff
//	}
//
// It is correct only for a pure-ASCII tok; see the reasoning in
// [stripScanner.identifier].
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
			return clausePattern
		}
	case 'W':
		if eqFoldUpperASCII(tok, "WHERE") {
			return clauseHoistOn
		}
		if eqFoldUpperASCII(tok, "WITH") {
			return clauseProjection
		}
	case 'R':
		if eqFoldUpperASCII(tok, "RETURN") {
			return clauseProjection
		}
		if eqFoldUpperASCII(tok, "REMOVE") {
			return clauseHoistOff
		}
	case 'C':
		if eqFoldUpperASCII(tok, "CREATE") {
			return clausePattern
		}
		if eqFoldUpperASCII(tok, "CALL") {
			return clauseHoistOff
		}
	case 'D':
		if eqFoldUpperASCII(tok, "DELETE") || eqFoldUpperASCII(tok, "DETACH") ||
			eqFoldUpperASCII(tok, "DROP") {
			return clauseHoistOff
		}
	case 'S':
		if eqFoldUpperASCII(tok, "SET") {
			return clauseSet
		}
		if eqFoldUpperASCII(tok, "SKIP") {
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
// two-sided fold costs two branches per byte.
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

// isIdentStart and isIdentChar report whether c may begin, or continue, an unquoted name of
// ASCII letters.
func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isIdentChar(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

// isSpace reports whether c is one of the white space bytes that separate tokens in
// nearly every statement. A literal next to another one stays in the text.
func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }
