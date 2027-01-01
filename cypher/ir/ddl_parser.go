package ir

// ddl_parser.go — lightweight string parser for Cypher DDL statements.
//
// The ANTLR grammar covers DML (MATCH/CREATE/MERGE/…) but not DDL
// (CREATE INDEX / DROP INDEX / CREATE CONSTRAINT / …). This module
// provides a hand-written parser for the DDL subset so that the Engine
// can handle DDL queries without going through the ANTLR pipeline.
//
// The parsers accept the forms that their comments show and nothing else: a form that is not
// understood is a syntax error that names its place, never a schema object that the text does not
// describe (rmp #4083).
//
// IsDDL reports whether a query string is a DDL statement so that the caller
// can bypass the ANTLR parser. The check reads the first two or three words.

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/proptype"
)

// reservedNumericCompanionSuffix is the lowercase name suffix reserved for the
// internal unified-numeric btree companion (see cypher.numericBTreeName /
// procs.numericCompanionSuffix — kept in sync across the three packages; ir must
// not import cypher). A user-supplied CREATE INDEX name may not end with it.
const reservedNumericCompanionSuffix = "_btree_num"

// reservedUniqueBackingPrefix is the name prefix reserved for the internal hash
// index that backs a UNIQUE constraint (see cypher/exec.uniqueIndexName, which
// builds "__uniq__<label>.<prop>" — kept in sync here; ir must not import
// cypher/exec). A user CREATE INDEX / DROP INDEX name may not use it: dropping
// such an index directly would desynchronise the index catalogue from the
// constraint set, and creating one would squat the slot a real constraint needs
// (#1912). Matched case-insensitively so a near-miss cannot squat it either.
const reservedUniqueBackingPrefix = "__uniq__"

// checkReservedIndexName rejects a user index name that claims a reserved
// internal namespace (the numeric-companion suffix or the UNIQUE-backing
// prefix). kind names the statement for an actionable error.
func checkReservedIndexName(kind, name string) error {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, reservedNumericCompanionSuffix) {
		return fmt.Errorf("ir: %s: index name %q uses the reserved %q suffix", kind, name, reservedNumericCompanionSuffix)
	}
	if strings.HasPrefix(lower, reservedUniqueBackingPrefix) {
		return fmt.Errorf("ir: %s: index name %q uses the reserved %q prefix (constraint-backing index)", kind, name, reservedUniqueBackingPrefix)
	}
	return nil
}

// maxSchemaIdentifierLen bounds the byte length of a CREATE/DROP INDEX or
// CREATE/DROP CONSTRAINT identifier (name, label, or property). It is far above
// any legitimate schema identifier yet well below both the uint16 length prefix
// the WAL op-body encoders use (store/txn) and the 64 KiB per-field cap the
// snapshot reader enforces (store/snapshot), so an accepted identifier can
// never truncate in the WAL nor be written wider than the snapshot reader will
// accept (#1903). The DDL parser is a public boundary for untrusted query text,
// so an over-long identifier is rejected here — a fail-stop typed error —
// rather than silently mangled or lost at the durable layer (an ACID
// Consistency/Durability breach) or turned into a snapshot poison-pill.
const maxSchemaIdentifierLen = 4096

// checkSchemaIdentifier returns a typed error when id exceeds
// [maxSchemaIdentifierLen]. kind names the statement (e.g. "CREATE CONSTRAINT")
// and what names the field (e.g. "name") for an actionable message.
func checkSchemaIdentifier(kind, what, id string) error {
	if len(id) > maxSchemaIdentifierLen {
		return fmt.Errorf("ir: %s: %s is too long (%d bytes; maximum %d)",
			kind, what, len(id), maxSchemaIdentifierLen)
	}
	return nil
}

// The schema statements the DDL parser handles, named by the words that open them.
const (
	ddlCreateIndex       = "CREATE INDEX"
	ddlCreateLookupIndex = "CREATE LOOKUP INDEX"
	ddlDropIndex         = "DROP INDEX"
	ddlCreateConstraint  = "CREATE CONSTRAINT"
	ddlDropConstraint    = "DROP CONSTRAINT"
	ddlShow              = "SHOW"
)

// classifyDDL returns the schema statement query opens with, or "", and the text
// after the words that name it (after SHOW for [ddlShow]). The words are told apart
// by any run of whitespace and comments and are read ignoring case, as the grammar
// reads its keywords. It does not allocate: it runs on every statement (rmp #2240).
//
// SHOW is recognised by the first letters of its target, so that [parseShow] can say
// what it expected of a near miss such as SHOW INDEXS.
func classifyDDL(query string) (kind, rest string) {
	query = skipBlank(query)
	if !opensLikeDDL(query) {
		return "", ""
	}
	first, rest := ddlWord(query)
	second, rest2 := ddlWord(rest)
	switch {
	case foldsTo(first, "CREATE"):
		if foldsTo(second, "LOOKUP") {
			if third, rest3 := ddlWord(rest2); foldsTo(third, "INDEX") {
				return ddlCreateLookupIndex, rest3
			}
			return "", ""
		}
		if foldsTo(second, "INDEX") {
			return ddlCreateIndex, rest2
		}
		if foldsTo(second, "CONSTRAINT") {
			return ddlCreateConstraint, rest2
		}
	case foldsTo(first, "DROP"):
		if foldsTo(second, "INDEX") {
			return ddlDropIndex, rest2
		}
		if foldsTo(second, "CONSTRAINT") {
			return ddlDropConstraint, rest2
		}
	case foldsTo(first, "SHOW"):
		for _, target := range [...]string{"INDEX", "CONSTRAINT"} {
			if len(second) >= len(target) && foldsTo(second[:len(target)], target) {
				return ddlShow, rest
			}
		}
	}
	return "", ""
}

// opensLikeDDL reports whether the first letter of s is one of a word that opens a schema
// statement. It answers for most statements without reading their first two words, which
// each request asks for more than once (rmp #4179).
func opensLikeDDL(s string) bool {
	if s == "" {
		return false
	}
	switch s[0] {
	case 'C', 'c', 'D', 'd', 'S', 's':
		return true
	}
	return false
}

// foldsTo reports whether word is the ASCII keyword kw, ignoring case. The lengths
// must agree, which leaves out the letters beyond ASCII that fold to one within it.
func foldsTo(word, kw string) bool { return len(word) == len(kw) && strings.EqualFold(word, kw) }

// ddlWord returns the first word of s, after any whitespace and comments, and the
// text that follows it. The word is empty when s goes on with punctuation or a quote.
func ddlWord(s string) (word, rest string) {
	s = skipBlank(s)
	for i, r := range s {
		if unicode.IsSpace(r) || strings.ContainsRune("(){}[]:,;`'\"", r) || startsComment(s[i:]) {
			return s[:i], s[i:]
		}
	}
	return s, ""
}

// startsComment reports whether s begins with the opening of a comment.
func startsComment(s string) bool {
	return len(s) > 1 && s[0] == '/' && (s[1] == '/' || s[1] == '*')
}

// skipBlank returns s from its first character that is neither whitespace nor in a
// comment (`//` to the end of the line, `/* … */`). A block comment that does not end
// is left in place, for the caller to refuse.
func skipBlank(s string) string { return skipBlankOf(s, unicode.IsSpace) }

// skipBlankOf is [skipBlank] with isSpace to tell what is whitespace.
func skipBlankOf(s string, isSpace func(rune) bool) string {
	for {
		s = strings.TrimLeftFunc(s, isSpace)
		if !startsComment(s) {
			return s
		}
		if s[1] == '/' {
			i := strings.IndexAny(s, "\r\n")
			if i < 0 {
				return ""
			}
			s = s[i:]
			continue
		}
		i := strings.Index(s[2:], "*/")
		if i < 0 {
			return s
		}
		s = s[2+i+2:]
	}
}

// IsDDL returns true when query opens, after any whitespace and comments, with the
// words of a schema statement the lightweight DDL parser handles. This includes the
// SHOW CONSTRAINTS / SHOW INDEXES read-only schema-introspection statements
// ([IsShow]) so they route through [ParseDDL] and bypass the ANTLR grammar
// exactly as the CREATE/DROP DDL statements do (#1922). SHOW is DDL for
// dispatch purposes but is a pure read, not a schema write; callers that must
// distinguish the two (for example, to permit SHOW on a read-only transaction)
// use [IsShow].
func IsDDL(query string) bool {
	kind, _ := classifyDDL(query)
	return kind != ""
}

// IsShow returns true when query is a SHOW
// CONSTRAINTS / SHOW INDEXES schema-introspection statement (or its singular
// SHOW CONSTRAINT / SHOW INDEX form). SHOW is classified as DDL by [IsDDL] for
// dispatch, but unlike CREATE/DROP it is a pure read that emits a result set and
// mutates nothing, so it is permitted on a read-only transaction where the
// schema-writing DDL statements are rejected (#1922).
func IsShow(query string) bool {
	kind, _ := classifyDDL(query)
	return kind == ddlShow
}

// ParseDDL parses a DDL query string and returns a LogicalPlan (one of
// *CreateIndex, *DropIndex, *CreateConstraint, *DropConstraint, *ShowIndexes,
// *ShowConstraints). With an error, which it returns for a statement it does not
// recognise and for one followed by text that belongs to no clause of it, the plan is
// nil. One ';' may end the statement, as in the query grammar.
func ParseDDL(query string) (LogicalPlan, error) {
	return ParseDDLReserved(context.Background(), query, nil)
}

// ddlTextBytes is more memory than a CREATE or DROP statement takes for each byte of its text. The
// tokens are parts of the text; only a name in backticks, a generated name and a type are copied.
const ddlTextBytes = 64

// ParseDDLReserved is [ParseDDL] that calls reserve once, when it is not nil, before it
// takes the memory it needs, as [parser.Options] describes. ctx ends the parse of a
// SHOW statement.
func ParseDDLReserved(ctx context.Context, query string, reserve func(ctx context.Context, bytes int64) error) (LogicalPlan, error) {
	kind, rest := classifyDDL(query)
	if kind != ddlShow && reserve != nil {
		if err := reserve(ctx, ddlTextBytes*int64(len(rest))); err != nil {
			return nil, err
		}
	}
	r := newTokenReader(kind, query, rest)
	var plan LogicalPlan
	var err error
	switch kind {
	case ddlShow:
		return parseShow(ctx, rest, reserve)
	case ddlCreateIndex:
		plan, err = parseCreateIndex(r)
	case ddlCreateLookupIndex:
		plan, err = parseCreateLookupIndex(r)
	case ddlDropIndex:
		plan, err = parseDropIndex(r)
	case ddlCreateConstraint:
		plan, err = parseCreateConstraint(r)
	case ddlDropConstraint:
		plan, err = parseDropConstraint(r)
	default:
		return nil, fmt.Errorf("ir: unrecognised DDL statement: %q", query)
	}
	if err == nil {
		err = r.end()
	}
	if err != nil {
		// Not plan: the parsers return typed nil pointers.
		return nil, err
	}
	return plan, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// SHOW CONSTRAINTS / SHOW INDEXES parser (#1922)
// ─────────────────────────────────────────────────────────────────────────────

// parseShow parses the read-only schema-introspection statements:
//
//	SHOW CONSTRAINTS   (and the singular SHOW CONSTRAINT)
//	SHOW INDEXES       (and the singular SHOW INDEX)
//
// optionally followed by a YIELD / WHERE / RETURN projection (#2044):
//
//	SHOW CONSTRAINTS YIELD name, type AS t [WHERE <pred>] [RETURN <items>]
//	SHOW INDEXES     YIELD *
//	SHOW CONSTRAINTS WHERE <pred>            (no YIELD: scope is every column)
//
// query is the text after SHOW. A single optional trailing ";" is tolerated. The legacy Neo4j BRIEF / VERBOSE
// suffixes — and any other unrecognised trailing clause — are rejected with a
// specific error rather than silently ignored. The parser is case-insensitive on
// keywords, matching the rest of the DDL parser.
func parseShow(ctx context.Context, query string, reserve func(context.Context, int64) error) (LogicalPlan, error) {
	target, tail := ddlWord(query)
	isConstraints := foldsTo(target, "CONSTRAINT") || foldsTo(target, "CONSTRAINTS")
	columns := ShowIndexColumns
	if isConstraints {
		columns = ShowConstraintColumns
	} else if !foldsTo(target, "INDEX") && !foldsTo(target, "INDEXES") {
		return nil, fmt.Errorf("ir: SHOW: expected CONSTRAINT(S) or INDEX(ES), got %q", target)
	}

	tail = skipBlank(tail)
	// The query grammar reads the terminator of a longer tail.
	if after, ok := strings.CutPrefix(tail, ";"); ok {
		tail = skipBlank(after)
		if tail != "" {
			return nil, fmt.Errorf("ir: SHOW: unexpected %q after the end of the statement", firstToken(tail))
		}
	}

	var proj *ShowProjection
	if tail != "" {
		var err error
		if proj, err = parseShowProjection(ctx, tail, columns, reserve); err != nil {
			return nil, err
		}
	}

	if isConstraints {
		return &ShowConstraints{Projection: proj}, nil
	}
	return &ShowIndexes{Projection: proj}, nil
}

// parseShowProjection parses the YIELD / WHERE / RETURN tail of a SHOW command
// (#2044) into a [ShowProjection], validating it against columns (the SHOW
// command's default output columns).
//
// The tail is re-parsed with the existing ANTLR expression grammar WITHOUT
// modifying that grammar: it is spliced onto a synthetic "CALL __g.s() …" clause
// — whose "CALL proc() YIELD items [WHERE pred] [RETURN …]" shape the grammar
// already accepts — and parsed with [parser.ParseStatementOptions]. The unknown procedure name
// never fails at parse time (procedure resolution is a later engine step this
// path does not reach), so the parse yields exactly the YIELD items, the WHERE
// predicate, and the RETURN projection. The WHERE-without-YIELD form is
// normalised by injecting an explicit YIELD of every default column, so its
// scope is the full column set and the shared extraction path handles it too.
func parseShowProjection(ctx context.Context, tail string, columns []string, reserve func(context.Context, int64) error) (*ShowProjection, error) {
	clause, _ := ddlWord(tail)
	var synthetic string
	explicitYield := false
	switch {
	case foldsTo(clause, "YIELD"):
		synthetic = "CALL __g.s() " + tail
		explicitYield = true
	case foldsTo(clause, "WHERE"):
		// WHERE with no YIELD: scope is every default column. Inject an explicit
		// YIELD of all columns so the shared extraction path below handles it.
		synthetic = "CALL __g.s() YIELD " + strings.Join(columns, ", ") + " " + tail
	default:
		return nil, fmt.Errorf("ir: SHOW: unsupported clause %q; supported forms are the "+
			"plain SHOW …, SHOW … YIELD …, and SHOW … WHERE … "+
			"(BRIEF and VERBOSE are not supported)", firstToken(tail))
	}

	q, _, perr := parser.ParseStatementOptions(ctx, synthetic, parser.Options{Reserve: reserve})
	if perr != nil {
		return nil, fmt.Errorf("ir: SHOW: unsupported YIELD form: %w", perr)
	}
	return buildShowProjection(q, columns, explicitYield)
}

// buildShowProjection extracts the YIELD projection, WHERE predicate, and RETURN
// clause from the re-parsed synthetic CALL query and validates the SHOW-command
// constraints (known columns, the YIELD scope barrier, RETURN⇒YIELD, and the
// rejected RETURN sub-clauses).
func buildShowProjection(q ast.Query, columns []string, explicitYield bool) (*ShowProjection, error) {
	sq, ok := q.(*ast.SingleQuery)
	if !ok {
		return nil, fmt.Errorf("ir: SHOW: unsupported projection")
	}
	// The synthetic query is exactly one CALL reading clause plus an optional
	// RETURN. Anything else (an injected MATCH/WITH/UNWIND/CREATE) is out of
	// scope for SHOW and rejected.
	if len(sq.ReadingClauses) != 1 || len(sq.UpdatingClauses) != 0 || len(sq.With) != 0 {
		return nil, fmt.Errorf("ir: SHOW: only YIELD, WHERE and RETURN are supported after SHOW")
	}
	call, ok := sq.ReadingClauses[0].(*ast.Call)
	if !ok {
		return nil, fmt.Errorf("ir: SHOW: unsupported projection")
	}

	if sq.Return != nil && !explicitYield {
		return nil, fmt.Errorf("ir: SHOW: RETURN requires an explicit YIELD clause")
	}

	project, err := resolveShowYield(call.Yield, columns, sq.Return != nil)
	if err != nil {
		return nil, err
	}

	inScope := make(map[string]bool, len(project))
	for _, p := range project {
		inScope[p.Output] = true
	}

	proj := &ShowProjection{Project: project}
	if call.Where != nil {
		if err := checkShowScope(call.Where.Predicate, inScope); err != nil {
			return nil, err
		}
		proj.Where = call.Where.Predicate
	}
	if sq.Return != nil {
		if err := checkShowReturn(sq.Return.Projection, inScope); err != nil {
			return nil, err
		}
		proj.Return = sq.Return.Projection
		if !sq.Return.Projection.All {
			cols := make([]string, len(sq.Return.Projection.Items))
			for i, item := range sq.Return.Projection.Items {
				cols[i] = projectionColumnName(item)
			}
			proj.ReturnColumns = cols
		}
	}
	return proj, nil
}

// resolveShowYield turns the parsed YIELD items into the ordered [ShowYield]
// projection, validating each named column against the SHOW command's columns.
// A nil yield is unreachable (the caller only re-parses a YIELD/WHERE tail); an
// empty yield is YIELD *, which expands to every column and is forbidden when a
// RETURN follows (Neo4j: YIELD * cannot be combined with RETURN).
func resolveShowYield(yield []*ast.YieldItem, columns []string, hasReturn bool) ([]ShowYield, error) {
	if len(yield) == 0 {
		if hasReturn {
			return nil, fmt.Errorf("ir: SHOW: YIELD * cannot be combined with RETURN; " +
				"list the yielded columns explicitly")
		}
		project := make([]ShowYield, len(columns))
		for i, c := range columns {
			project[i] = ShowYield{Source: c, Output: c}
		}
		return project, nil
	}
	project := make([]ShowYield, 0, len(yield))
	for _, yi := range yield {
		if !containsString(columns, yi.Name) {
			return nil, fmt.Errorf("ir: SHOW: YIELD refers to unknown column %q (available: %s)",
				yi.Name, strings.Join(columns, ", "))
		}
		out := yi.Name
		if yi.Alias != nil {
			out = *yi.Alias
		}
		project = append(project, ShowYield{Source: yi.Name, Output: out})
	}
	return project, nil
}

// checkShowReturn validates a RETURN projection on a SHOW command: it rejects the
// pipeline sub-clauses the executor does not implement (DISTINCT, ORDER BY, SKIP,
// LIMIT, aggregation) and enforces the YIELD scope barrier on every returned
// expression. RETURN * (Projection.All) returns the yielded columns and needs no
// per-item checking.
func checkShowReturn(p *ast.Projection, inScope map[string]bool) error {
	if p.Distinct {
		return fmt.Errorf("ir: SHOW: RETURN DISTINCT is not supported")
	}
	if len(p.OrderBy) != 0 || p.Skip != nil || p.Limit != nil {
		return fmt.Errorf("ir: SHOW: ORDER BY / SKIP / LIMIT are not supported")
	}
	if p.All {
		if len(p.Items) > 0 {
			return fmt.Errorf("ir: SHOW: RETURN * with further items is not supported")
		}
		return nil
	}
	for _, item := range p.Items {
		if containsAggregate(item.Expr) {
			return fmt.Errorf("ir: SHOW: aggregation in RETURN is not supported")
		}
		if err := checkShowScope(item.Expr, inScope); err != nil {
			return err
		}
	}
	return nil
}

// checkShowScope walks e and returns an error if it references a variable that is
// not in scope (the YIELD scope barrier) or uses an expression construct that is
// not meaningful over SHOW rows (a subquery or graph pattern). List
// comprehensions and reduce introduce their own bound variable, which is added to
// the scope for the descent into their sub-expressions.
func checkShowScope(e ast.Expression, inScope map[string]bool) error { // per-AST-node dispatch; each branch is a simple recursion
	switch n := e.(type) {
	case nil:
		return nil
	case *ast.Variable:
		if !inScope[n.Name] {
			return fmt.Errorf("ir: SHOW: variable %q is not defined; only yielded columns are in scope", n.Name)
		}
	case *ast.Parameter, *ast.NullLiteral, *ast.BoolLiteral, *ast.IntLiteral,
		*ast.FloatLiteral, *ast.StringLiteral, *ast.StarLiteral:
		// Leaves that reference no variable.
	case *ast.Property:
		return checkShowScope(n.Receiver, inScope)
	case *ast.BinaryOp:
		if err := checkShowScope(n.Left, inScope); err != nil {
			return err
		}
		return checkShowScope(n.Right, inScope)
	case *ast.UnaryOp:
		return checkShowScope(n.Operand, inScope)
	case *ast.SubscriptExpr:
		if err := checkShowScope(n.Expr, inScope); err != nil {
			return err
		}
		return checkShowScope(n.Index, inScope)
	case *ast.SliceExpr:
		return checkShowScopeAll(inScope, n.Expr, n.From, n.To)
	case *ast.ListLiteral:
		return checkShowScopeAll(inScope, n.Elements...)
	case *ast.MapLiteral:
		return checkShowScopeAll(inScope, n.Values...)
	case *ast.FunctionInvocation:
		return checkShowScopeAll(inScope, n.Args...)
	case *ast.CaseExpression:
		if err := checkShowScopeAll(inScope, n.Subject, n.ElseExpr); err != nil {
			return err
		}
		for _, alt := range n.Alternatives {
			if err := checkShowScopeAll(inScope, alt.Condition, alt.Consequent); err != nil {
				return err
			}
		}
	case *ast.ListComprehension:
		return checkShowComprehension(n.Variable, inScope, n.Source, n.Predicate, n.Projection)
	case *ast.ReduceExpr:
		if err := checkShowScope(n.Init, inScope); err != nil {
			return err
		}
		// Both the accumulator and the per-element variable are in scope inside
		// the reduce projection.
		return checkShowComprehension(n.ElemVar, addScope(inScope, n.AccVar), n.Source, n.Projection)
	default:
		return fmt.Errorf("ir: SHOW: unsupported expression %T in WHERE/RETURN", e)
	}
	return nil
}

// checkShowScopeAll runs [checkShowScope] over every non-nil expression in exprs.
func checkShowScopeAll(inScope map[string]bool, exprs ...ast.Expression) error {
	for _, e := range exprs {
		if e == nil {
			continue
		}
		if err := checkShowScope(e, inScope); err != nil {
			return err
		}
	}
	return nil
}

// checkShowComprehension checks the sub-expressions of a comprehension/reduce
// with bound (the comprehension's element variable) added to the in-scope set
// for the descent. The Source expression sits in the outer scope; the
// predicate/projection run with the bound variable visible.
func checkShowComprehension(bound string, inScope map[string]bool, source ast.Expression, inner ...ast.Expression) error {
	if err := checkShowScope(source, inScope); err != nil {
		return err
	}
	return checkShowScopeAll(addScope(inScope, bound), inner...)
}

// addScope returns a copy of inScope with name added, leaving the original
// untouched so a comprehension's bound variable does not leak into a sibling
// sub-expression.
func addScope(inScope map[string]bool, name string) map[string]bool {
	out := make(map[string]bool, len(inScope)+1)
	for k := range inScope {
		out[k] = true
	}
	out[name] = true
	return out
}

// firstToken returns the first whitespace-delimited token of s, for an error
// message that names the unsupported clause.
func firstToken(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return s
}

// containsString reports whether s is an element of list.
func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ─────────────────────────────────────────────────────────────────────────────
// Tokens of the CREATE and DROP statements
// ─────────────────────────────────────────────────────────────────────────────

// ddlTokenKind tells what a [ddlToken] is.
type ddlTokenKind uint8

const (
	ddlEnd    ddlTokenKind = iota // the end of the statement text
	ddlName                       // a name or keyword, as written
	ddlQuoted                     // a name in backticks
	ddlString                     // a string in ' or "
	ddlOther                      // any other character, alone
)

// ddlToken is one token of a schema statement. text is the source text, quotes included.
type ddlToken struct {
	kind ddlTokenKind
	text string
	off  int // byte offset in the statement
}

// is reports whether t is the single character c.
func (t ddlToken) is(c string) bool { return t.kind == ddlOther && t.text == c }

// word reports whether t is the keyword kw. A name in backticks is no keyword.
func (t ddlToken) word(kw string) bool { return t.kind == ddlName && foldsTo(t.text, kw) }

func (t ddlToken) String() string {
	if t.kind == ddlEnd {
		return "end of input"
	}
	return strconv.Quote(t.text)
}

// tokenReader reads the tokens of a schema statement, one ahead. It takes no memory of its own,
// and a copy of it is a second reader at the same place.
type tokenReader struct {
	kind string // the statement, for error messages
	src  string // the whole text
	pos  int    // where the text after tok begins
	tok  ddlToken
	err  error // the first text that is no token; every parser fails on the token beside it
}

// newTokenReader returns the reader of rest, the text of query after the words that name kind.
func newTokenReader(kind, query, rest string) *tokenReader {
	r := &tokenReader{kind: kind, src: query, pos: len(query) - len(rest)}
	r.advance()
	return r
}

// advance reads the next token into r.tok.
//
// A name is what the lexer of the queries reads as ID (letters, digits, '_' and every character
// beyond ASCII) or as ESC_LITERAL, so a statement can name only what a query names with the same
// text (rmp #4083). Whitespace beyond ASCII is refused outside quotes: it would be part of a name
// there. So is text that is not UTF-8, which a query would store as another text.
func (r *tokenReader) advance() {
	s := skipBlankOf(r.src[r.pos:], func(c rune) bool { return strings.ContainsRune(" \t\r\n\f", c) })
	off := len(r.src) - len(s)
	t := ddlToken{off: off}
	if s != "" {
		c, size := utf8.DecodeRuneInString(s)
		switch {
		case c == '`':
			t.kind, size = ddlQuoted, quotedNameLen(s)
			if size == 0 {
				size = len(s)
				r.fail(off, "a backtick-quoted name that does not end")
			}
		case c == '\'' || c == '"':
			t.kind, size = ddlString, stringLen(s)
			if size == 0 {
				size = len(s)
				r.fail(off, "a string that does not end")
			}
		case unicode.IsSpace(c):
			t.kind = ddlOther
			r.fail(off, "whitespace that Cypher does not know")
		case isNameRune(c):
			t.kind, size = ddlName, len(s)
			if i := strings.IndexFunc(s, func(c rune) bool { return !isNameRune(c) || unicode.IsSpace(c) }); i > 0 {
				size = i
			}
		default:
			t.kind = ddlOther
			if startsComment(s) {
				r.fail(off, "a comment that does not end")
			}
		}
		t.text = s[:size]
		if !utf8.ValidString(t.text) {
			r.fail(off, "text that is not UTF-8")
		}
	}
	r.tok, r.pos = t, off+len(t.text)
}

// isNameRune reports whether c belongs to an unquoted name.
func isNameRune(c rune) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= utf8.RuneSelf && c != utf8.RuneError
}

// quotedNameLen returns the length of the backtick-quoted name s begins with, in which a doubled
// backtick stands for one, or 0 when it does not end.
func quotedNameLen(s string) int {
	for i := 1; i < len(s); i++ {
		if s[i] == '`' {
			if i+1 == len(s) || s[i+1] != '`' {
				return i + 1
			}
			i++
		}
	}
	return 0
}

// stringLen returns the length of the string literal s begins with, or 0 when it does not end. A
// backslash escapes the next character.
func stringLen(s string) int {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case s[0]:
			return i + 1
		}
	}
	return 0
}

// fail records the first text that is no token.
func (r *tokenReader) fail(off int, what string) {
	if r.err == nil {
		r.err = fmt.Errorf("ir: %s: %s at %s", r.kind, what, r.at(off))
	}
}

// at returns the place of byte offset off as line:column, as the query parser counts them: lines
// from 1, and characters from 0.
func (r *tokenReader) at(off int) string {
	before := r.src[:off]
	line := strings.Count(before, "\n")
	return fmt.Sprintf("%d:%d", line+1, utf8.RuneCountInString(before[strings.LastIndexByte(before, '\n')+1:]))
}

// unexpected is the syntax error at the current token, where want was expected.
func (r *tokenReader) unexpected(want string) error {
	if r.err != nil {
		return r.err
	}
	return fmt.Errorf("ir: %s: expected %s, got %v at %s", r.kind, want, r.tok, r.at(r.tok.off))
}

// refuse is the error for a form that the statement does not support, at the current token.
func (r *tokenReader) refuse(why string) error {
	if r.err != nil {
		return r.err
	}
	return fmt.Errorf("ir: %s: %s, got %v at %s", r.kind, why, r.tok, r.at(r.tok.off))
}

// end reports an error unless nothing but an optional ';' is left.
func (r *tokenReader) end() error {
	if r.tok.is(";") {
		r.advance()
	}
	if r.err != nil {
		return r.err
	}
	if r.tok.kind != ddlEnd {
		return fmt.Errorf("ir: %s: unexpected %v at %s, after the end of the statement", r.kind, r.tok, r.at(r.tok.off))
	}
	return nil
}

// next returns a second reader that stands at the token after the current one.
func (r *tokenReader) next() *tokenReader {
	n := *r
	n.advance()
	return &n
}

// char reads the character c.
func (r *tokenReader) char(c string) error {
	if !r.tok.is(c) {
		return r.unexpected(strconv.Quote(c))
	}
	r.advance()
	return nil
}

// keywords reads the keywords kws.
func (r *tokenReader) keywords(kws ...string) error {
	for _, kw := range kws {
		if !r.tok.word(kw) {
			return r.unexpected(kw)
		}
		r.advance()
	}
	return nil
}

// name reads a name, and returns it without its quotes; what says what it names.
func (r *tokenReader) name(what string) (string, error) {
	if r.err != nil {
		return "", r.err
	}
	id := r.tok.text
	switch r.tok.kind {
	case ddlName:
	case ddlQuoted:
		if id = strings.ReplaceAll(id[1:len(id)-1], "``", "`"); id == "" {
			return "", r.refuse(what + " must not be empty")
		}
	default:
		return "", r.unexpected(what)
	}
	if err := checkSchemaIdentifier(r.kind, what, id); err != nil {
		return "", err
	}
	r.advance()
	return id, nil
}

// flag reads the clause IF NOT EXISTS, or IF EXISTS, when it is there, and reports whether it is.
func (r *tokenReader) flag(kws ...string) (bool, error) {
	if !r.tok.word("IF") {
		return false, nil
	}
	return true, r.keywords(kws...)
}

func parseIfNotExists(r *tokenReader) (bool, error) { return r.flag("IF", "NOT", "EXISTS") }

func parseIfExists(r *tokenReader) (bool, error) { return r.flag("IF", "EXISTS") }

// property reads `variable.key`, where variable is the one that the pattern declares, and returns
// the key.
func (r *tokenReader) property(variable string) (string, error) {
	start := r.tok
	if err := r.use(variable); err != nil {
		return "", err
	}
	if err := r.char("."); err != nil {
		return "", err
	}
	// The queries read `.5` as a number.
	if r.tok.kind == ddlName && r.tok.text[0] >= '0' && r.tok.text[0] <= '9' {
		return "", r.unexpected("a property key, in backticks when it begins with a digit")
	}
	key, err := r.name("property")
	if err != nil {
		return "", err
	}
	if r.tok.is(".") {
		return "", fmt.Errorf("ir: %s: expected one property of the variable, as in n.prop, got a longer path at %s", r.kind, r.at(start.off))
	}
	return key, nil
}

// use reads the variable that the pattern declares.
func (r *tokenReader) use(variable string) error {
	at := r.tok.off
	got, err := r.name("variable")
	if err != nil {
		return err
	}
	if got != variable {
		return fmt.Errorf("ir: %s: variable %q at %s is not declared; the pattern declares %q", r.kind, got, r.at(at), variable)
	}
	return nil
}

// soleProperty reads `n.prop` or `(n.prop)`; what is what several properties would be.
func (r *tokenReader) soleProperty(variable, what string) (string, error) {
	paren := r.tok.is("(")
	if paren {
		r.advance()
	}
	key, err := r.property(variable)
	if err != nil {
		return "", err
	}
	if r.tok.is(",") {
		return "", r.refuse(what + " (multiple properties) are not supported; name a single property")
	}
	if paren {
		err = r.char(")")
	}
	return key, err
}

// parseNodePattern reads `(n:Label)` and returns the variable and the label.
func parseNodePattern(r *tokenReader) (variable, label string, err error) {
	if err := r.char("("); err != nil {
		return "", "", err
	}
	if variable, err = r.name("variable"); err != nil {
		return "", "", err
	}
	if !r.tok.is(":") {
		return "", "", r.unexpected("a label, as in (n:Label)")
	}
	r.advance()
	if label, err = r.name("label"); err != nil {
		return "", "", err
	}
	if !r.tok.is(")") {
		return "", "", r.refuse("expected ')' after the label, for a schema statement is about one label, without an expression or properties")
	}
	r.advance()
	return variable, label, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// CREATE INDEX parser
// ─────────────────────────────────────────────────────────────────────────────

// parseIndexHead reads `[name] [IF NOT EXISTS] FOR`. IF NOT EXISTS may also stand before the name,
// the order of earlier versions of GoGraph (audit 2026-07-13 #1982).
func parseIndexHead(r *tokenReader) (name string, ifNotExists bool, err error) {
	if ifNotExists, err = parseIfNotExists(r); err != nil {
		return "", false, err
	}
	if !r.tok.word("FOR") && !r.tok.word("IF") {
		if name, err = r.name("name"); err != nil {
			return "", false, err
		}
		// A user index name may not carry a reserved internal namespace: the numeric-companion
		// suffix (#F-CY5) — a btree CREATE INDEX registers an internal "<label>_<prop>_btree_num"
		// companion that db.indexes() hides by that suffix — nor the "__uniq__" prefix of an index
		// behind a UNIQUE constraint (#1912). Generated names never do.
		if err := checkReservedIndexName(r.kind, name); err != nil {
			return "", false, err
		}
	}
	if !ifNotExists {
		if ifNotExists, err = parseIfNotExists(r); err != nil {
			return "", false, err
		}
	}
	return name, ifNotExists, r.keywords("FOR")
}

// parseCreateIndex parses:
//
//	CREATE INDEX [name] [IF NOT EXISTS] FOR (n:Label) ON (n.prop) [OPTIONS {indexType:'hash'|'btree'|'bsi'}]
//	CREATE INDEX [name] [IF NOT EXISTS] FOR ()-[r:TYPE]-() ON (r.prop) [OPTIONS {indexType:'hash'|'btree'}]
func parseCreateIndex(r *tokenReader) (*CreateIndex, error) {
	name, ifNotExists, err := parseIndexHead(r)
	if err != nil {
		return nil, err
	}

	// FOR ()-[r:TYPE]-() (rmp #2166) or FOR (n:Label).
	entity := EntityNode
	var variable, label string
	if isRelPatternStart(r) {
		entity = EntityRelationship
		variable, label, err = parseRelPattern(r, true)
	} else {
		variable, label, err = parseNodePattern(r)
	}
	if err != nil {
		return nil, err
	}
	if err := r.keywords("ON"); err != nil {
		return nil, err
	}
	propKey, err := r.soleProperty(variable, "composite indexes")
	if err != nil {
		return nil, err
	}

	idxType := IndexTypeHash
	if r.tok.word("OPTIONS") {
		r.advance()
		if idxType, err = parseIndexOptions(r); err != nil {
			return nil, err
		}
	}
	if idxType == IndexTypeBSI && entity == EntityRelationship {
		return nil, fmt.Errorf("ir: CREATE INDEX %q: indexType 'bsi' is supported for node indexes only", name)
	}

	if name == "" {
		suffix := "hash"
		switch idxType {
		case IndexTypeBTree:
			suffix = "btree"
		case IndexTypeBSI:
			suffix = "bsi"
		}
		if entity == EntityRelationship {
			suffix = "rel_" + suffix
		}
		name = strings.ToLower(label) + "_" + strings.ToLower(propKey) + "_" + suffix
		if err := checkSchemaIdentifier("CREATE INDEX", "name", name); err != nil {
			return nil, err
		}
	}

	ci := NewCreateIndex(name, label, propKey, idxType, ifNotExists)
	ci.Entity = entity
	return ci, nil
}

// isRelPatternStart reports whether the reader is at "()" — the anonymous start
// node of a relationship pattern ()-[r:T]-().
func isRelPatternStart(r *tokenReader) bool { return r.tok.is("(") && r.next().tok.is(")") }

// parseRelPattern parses the relationship pattern of an index DDL, and returns its variable and
// its type:
//
//	()-[r:TYPE]-()   ()-[r:TYPE]->()   ()<-[r:TYPE]-()      (typed)
//	()-[r]-()        ()-[r]->()        ()<-[r]-()           (untyped, lookup)
//
// Direction is accepted and ignored, as Neo4j does.
func parseRelPattern(r *tokenReader, typed bool) (variable, relType string, err error) {
	chars := func(cs string) error {
		for i := range len(cs) {
			if err := r.char(cs[i : i+1]); err != nil {
				return err
			}
		}
		return nil
	}
	if err := chars("()"); err != nil {
		return "", "", err
	}
	left := r.tok.is("<")
	if left {
		r.advance()
	}
	if err := chars("-["); err != nil {
		return "", "", err
	}
	if variable, err = r.name("variable"); err != nil {
		return "", "", err
	}
	switch {
	case typed:
		if !r.tok.is(":") {
			return "", "", r.unexpected("a relationship type, as in ()-[r:TYPE]-()")
		}
		r.advance()
		if relType, err = r.name("relationship type"); err != nil {
			return "", "", err
		}
		if !r.tok.is("]") {
			return "", "", r.refuse("expected ']' after the relationship type, for an index covers one relationship type, without an expression or properties")
		}
	case r.tok.is(":"):
		return "", "", r.refuse("a LOOKUP index covers every relationship type; write ()-[r]-()")
	}
	if err := chars("]-"); err != nil {
		return "", "", err
	}
	if r.tok.is(">") {
		if left {
			return "", "", r.refuse("a relationship pattern cannot point both ways")
		}
		r.advance()
	}
	return variable, relType, chars("()")
}

// parseCreateLookupIndex parses the relationship-type index (rmp #2166):
//
//	CREATE LOOKUP INDEX [name] [IF NOT EXISTS] FOR ()-[r]-() ON [EACH] type(r)
//
// (Neo4j Cypher Manual 5, indexes/syntax). The node form, FOR (n) ON EACH
// labels(n), is rejected: GoGraph's node-label index is built in and always on.
func parseCreateLookupIndex(r *tokenReader) (*CreateIndex, error) {
	name, ifNotExists, err := parseIndexHead(r)
	if err != nil {
		return nil, err
	}
	if !isRelPatternStart(r) {
		return nil, r.refuse("only the relationship form FOR ()-[r]-() ON EACH type(r) is supported; the node-label lookup index is built in")
	}
	variable, _, err := parseRelPattern(r, false)
	if err != nil {
		return nil, err
	}
	if err := r.keywords("ON"); err != nil {
		return nil, err
	}
	if r.tok.word("EACH") {
		r.advance()
	}
	if err := r.keywords("type"); err != nil {
		return nil, err
	}
	if err := r.char("("); err != nil {
		return nil, err
	}
	if err := r.use(variable); err != nil {
		return nil, err
	}
	if err := r.char(")"); err != nil {
		return nil, err
	}
	if name == "" {
		name = "rel_type_lookup"
	}
	ci := NewCreateIndex(name, "", "", IndexTypeLookup, ifNotExists)
	ci.Entity = EntityRelationship
	return ci, nil
}

// parseIndexOptions reads `{indexType: 'hash'|'btree'|'bsi'}`, or an empty map, and returns the
// chosen IndexType. An option it does not know is an error: the index would not be what the
// statement says.
func parseIndexOptions(r *tokenReader) (IndexType, error) {
	if err := r.char("{"); err != nil {
		return 0, err
	}
	idxType := IndexTypeHash
	if r.tok.is("}") {
		r.advance()
		return idxType, nil
	}
	at := r.tok
	key, err := r.name("option")
	if err != nil {
		return 0, err
	}
	if !strings.EqualFold(key, "indexType") {
		return 0, fmt.Errorf("ir: %s: unknown option %q at %s; the only option is indexType", r.kind, key, r.at(at.off))
	}
	if err := r.char(":"); err != nil {
		return 0, err
	}
	if r.tok.kind != ddlString || r.err != nil {
		return 0, r.unexpected("'hash', 'btree' or 'bsi'")
	}
	switch strings.ToLower(r.tok.text[1 : len(r.tok.text)-1]) {
	case "hash":
	case "btree":
		idxType = IndexTypeBTree
	case "bsi":
		idxType = IndexTypeBSI
	default:
		return 0, r.refuse("unknown indexType (want 'hash', 'btree' or 'bsi')")
	}
	r.advance()
	return idxType, r.char("}")
}

// ─────────────────────────────────────────────────────────────────────────────
// DROP INDEX parser
// ─────────────────────────────────────────────────────────────────────────────

// parseDropIndex parses: DROP INDEX name [IF EXISTS]
func parseDropIndex(r *tokenReader) (*DropIndex, error) {
	name, err := r.name("name")
	if err != nil {
		return nil, err
	}
	// A UNIQUE constraint's backing index may only be dropped via DROP
	// CONSTRAINT, never by name here — otherwise the index catalogue and the
	// constraint set desynchronise (#1912).
	if err := checkReservedIndexName("DROP INDEX", name); err != nil {
		return nil, err
	}
	ifExists, err := parseIfExists(r)
	if err != nil {
		return nil, err
	}
	return NewDropIndex(name, ifExists), nil
}

// ─────────────────────────────────────────────────────────────────────────────
// CREATE CONSTRAINT parser
// ─────────────────────────────────────────────────────────────────────────────

// supportedConstraints names the constraints that a statement can create.
const supportedConstraints = "only node property UNIQUE, NOT NULL and property-type constraints are supported"

// parseCreateConstraint parses both the modern and the legacy node-property
// constraint grammars, which map to the same IR:
//
//	CREATE CONSTRAINT [name] [IF NOT EXISTS] FOR (n:Label) REQUIRE n.prop IS UNIQUE
//	CREATE CONSTRAINT [name] [IF NOT EXISTS] FOR (n:Label) REQUIRE n.prop IS NOT NULL
//	CREATE CONSTRAINT [name] ON (n:Label) ASSERT n.prop IS UNIQUE [IF NOT EXISTS]
//	CREATE CONSTRAINT [name] ON (n:Label) ASSERT n.prop IS NOT NULL [IF NOT EXISTS]
//	CREATE CONSTRAINT [name] [IF NOT EXISTS] FOR (n:Label) REQUIRE n.prop {IS :: | :: | IS TYPED} <TYPE>
//	CREATE CONSTRAINT [name] ON (n:Label) ASSERT n.prop IS TYPED <TYPE> [IF NOT EXISTS]
//
// <TYPE> is a property type of the Neo4j 5 set, parsed and normalised by
// internal/proptype (rmp #2202).
//
// FOR … REQUIRE is the current Neo4j form (the ON … ASSERT form was removed in
// Neo4j 5 and is kept here as a legacy alias). Relationship constraints,
// composite (multi-property) constraints, NODE KEY and relationship key are
// refused with a specific error.
func parseCreateConstraint(r *tokenReader) (*CreateConstraint, error) {
	// The name is there unless the next token starts the rest: FOR, ON or IF (#1906).
	name := ""
	var err error
	if !r.tok.word("ON") && !r.tok.word("FOR") && !r.tok.word("IF") {
		if name, err = r.name("name"); err != nil {
			return nil, err
		}
	}
	ifNotExists, err := parseIfNotExists(r)
	if err != nil {
		return nil, err
	}

	// Modern FOR … REQUIRE (Neo4j 4.x+/current) or legacy ON … ASSERT (Neo4j 3.x).
	assertKW := "REQUIRE"
	if r.tok.word("ON") {
		assertKW = "ASSERT"
	} else if !r.tok.word("FOR") {
		return nil, r.unexpected("FOR or ON")
	}
	r.advance()

	if isRelPatternStart(r) {
		return nil, r.refuse("relationship constraints are not supported; " + supportedConstraints)
	}
	variable, label, err := parseNodePattern(r)
	if err != nil {
		return nil, err
	}
	if r.tok.is("-") || r.tok.is("<") {
		return nil, r.refuse("relationship constraints are not supported; " + supportedConstraints)
	}
	if err := r.keywords(assertKW); err != nil {
		return nil, err
	}
	propKey, err := r.soleProperty(variable, "composite constraints")
	if err != nil {
		return nil, err
	}

	// `REQUIRE n.p :: <TYPE>` omits IS (rmp #2202); every other form has it.
	if !r.tok.is(":") {
		if err := r.keywords("IS"); err != nil {
			return nil, err
		}
	}
	var kind ConstraintKind
	var propertyType, suffix string
	switch {
	case r.tok.word("UNIQUE"):
		r.advance()
		kind, suffix = ConstraintUnique, "unique"
	case r.tok.word("NOT"):
		if err := r.keywords("NOT", "NULL"); err != nil {
			return nil, err
		}
		kind, suffix = ConstraintNotNull, "not_null"
	case r.tok.word("NODE"):
		return nil, r.refuse("NODE KEY constraints are not supported; declare IS UNIQUE and IS NOT NULL separately")
	case r.tok.word("RELATIONSHIP"), r.tok.word("REL"), r.tok.word("KEY"):
		return nil, r.refuse("key constraints are not supported; " + supportedConstraints)
	case r.tok.is(":"), r.tok.word("TYPED"):
		if r.tok.is(":") {
			r.advance()
			if err := r.char(":"); err != nil {
				return nil, err
			}
		} else {
			r.advance()
		}
		if propertyType, err = parsePropertyType(r); err != nil {
			return nil, err
		}
		kind, suffix = ConstraintPropertyType, "type"
	default:
		return nil, r.unexpected("UNIQUE, NOT NULL or :: <TYPE>")
	}

	// IF NOT EXISTS may stand here instead.
	if r.tok.word("IF") && ifNotExists {
		return nil, r.refuse("IF NOT EXISTS is given twice")
	}
	if !ifNotExists {
		if ifNotExists, err = parseIfNotExists(r); err != nil {
			return nil, err
		}
	}

	if name == "" {
		name = strings.ToLower(label) + "_" + strings.ToLower(propKey) + "_" + suffix
		if err := checkSchemaIdentifier("CREATE CONSTRAINT", "name", name); err != nil {
			return nil, err
		}
	}
	cc := NewCreateConstraint(name, label, propKey, kind, ifNotExists)
	cc.PropertyType = propertyType
	return cc, nil
}

// parsePropertyType reads the property type of a constraint, which runs to the end of the
// statement or to IF, and returns its canonical name. [proptype.Parse] has the grammar of types.
func parsePropertyType(r *tokenReader) (string, error) {
	start := r.tok.off
	var b strings.Builder // the tokens, one space between: a comment is no part of a type
	for r.tok.kind != ddlEnd && !r.tok.is(";") && !r.tok.word("IF") {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(r.tok.text)
		r.advance()
	}
	if r.err != nil {
		return "", r.err
	}
	t, err := proptype.Parse(b.String())
	if err != nil {
		return "", fmt.Errorf("ir: %s: property type at %s: %w", r.kind, r.at(start), err)
	}
	return t.String(), nil
}

// ─────────────────────────────────────────────────────────────────────────────
// DROP CONSTRAINT parser
// ─────────────────────────────────────────────────────────────────────────────

// parseDropConstraint parses: DROP CONSTRAINT name [IF EXISTS]
func parseDropConstraint(r *tokenReader) (*DropConstraint, error) {
	name, err := r.name("name")
	if err != nil {
		return nil, err
	}
	ifExists, err := parseIfExists(r)
	if err != nil {
		return nil, err
	}
	// Kind is unknown when dropping by name only; default to ConstraintUnique
	// (the executor uses the registry to resolve the actual kind on drop).
	return NewDropConstraint(name, "", "", ConstraintUnique, ifExists), nil
}
