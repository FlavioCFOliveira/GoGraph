package parser

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/antlr4-go/antlr/v4"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser/gen"
)

// maxParseErrors is the maximum number of syntax errors collected per parse.
// Once this cap is reached, additional errors are silently dropped. This
// prevents cascading error floods on pathological input while still surfacing
// the first meaningful errors to callers. See [errorListener.SyntaxError].
const maxParseErrors = 5

// errorListener collects ANTLR syntax errors and converts them to [ParseError]
// values with enriched diagnostics: offending token text and the set of tokens
// that were valid at the error position.
type errorListener struct {
	*antlr.DefaultErrorListener
	errs []*ParseError
	// stop ends the parse at the first error, with a [parseAbort], for a caller that
	// reports no other one. Reading on costs time, and the memory of a tree nobody walks
	// with the states of the prediction every error keeps.
	stop bool
}

// SyntaxError implements antlr.ErrorListener. It enriches the raw ANTLR message
// with the offending token text and the expected-token set whenever the
// recognizer is a parser (not a lexer).
func (l *errorListener) SyntaxError(
	recognizer antlr.Recognizer,
	offendingSymbol interface{},
	line, column int,
	msg string,
	e antlr.RecognitionException,
) {
	pe := &ParseError{
		Line:    line,
		Column:  column,
		Message: msg,
	}

	// Extract the offending token text. The offendingSymbol parameter carries
	// an antlr.Token when invoked from a parser rule; fall back to the
	// RecognitionException's token when available.
	if tok, ok := offendingSymbol.(antlr.Token); ok && tok != nil {
		text := tok.GetText()
		if text != "<EOF>" && text != "" {
			pe.OffendingToken = text
		}
	} else if e != nil {
		if tok := e.GetOffendingToken(); tok != nil {
			text := tok.GetText()
			if text != "<EOF>" && text != "" {
				pe.OffendingToken = text
			}
		}
	}

	// Extract the expected-token set. This is only meaningful for parser
	// errors; the Recognizer must implement antlr.Parser.
	if p, ok := recognizer.(antlr.Parser); ok {
		if tok, isTok := offendingSymbol.(antlr.Token); isTok && isCallInTransactions(p.GetTokenStream(), tok) {
			// A dedicated message instead of the generic expected-token list,
			// which never names the construct the user wrote (rmp #2046).
			pe.Message = errCallInTransactionsForm
			if len(l.errs) < maxParseErrors {
				l.errs = append(l.errs, pe)
			}
			return
		}
		// A no-viable-alternative error is raised by adaptive prediction at the
		// DECISION it could not resolve, which may start tokens before the
		// offending one; both its exception's set and the parser's current set
		// are the tokens that may start that decision, not the tokens that may
		// follow at the error position (`MATCH (n RETURN n` reported the
		// clause keywords, though only `)`, `:`, `{`, `$` or a WHERE can follow
		// `(n`). No set is reported for it rather than a wrong one, and the
		// error text carries ANTLR's own "no viable alternative at input …"
		// instead (rmp #3218). A mismatched, missing or extraneous token is
		// reported at the parser's state at that token, so its set is exact.
		var expected *antlr.IntervalSet
		if _, noViable := e.(*antlr.NoViableAltException); !noViable {
			expected = p.GetExpectedTokens()
		}
		if expected != nil {
			litNames := p.GetLiteralNames()
			symNames := p.GetSymbolicNames()
			pe.Expected = tokenSetNames(expected, litNames, symNames)
		}
	}

	// Drop errors beyond the cap to prevent cascading error floods on
	// pathological input. The cap is intentionally low: callers rarely
	// benefit from more than a handful of simultaneous syntax errors.
	if len(l.errs) >= maxParseErrors {
		return
	}
	l.errs = append(l.errs, pe)
	if l.stop {
		panic(parseAbort{err: pe})
	}
}

// errCallInTransactionsForm is the message of the error an `IN TRANSACTIONS`
// suffix outside the supported form raises (rmp #3201): GoGraph supports
// `CALL { … } IN TRANSACTIONS [OF n ROWS]` and none of Neo4j's CONCURRENT,
// ON ERROR or REPORT STATUS options.
const errCallInTransactionsForm = "CALL { … } IN TRANSACTIONS supports only the form IN TRANSACTIONS [OF n ROWS]; CONCURRENT, ON ERROR and REPORT STATUS are not supported"

// isCallInTransactions reports whether tok, the token a syntax error was raised
// at, lies inside a `CALL { … } IN … TRANSACTIONS …` suffix: an IN that directly
// follows a closing brace and is followed within three tokens by the word
// TRANSACTIONS, with tok either the token right after that IN or one of the
// option words ON, REPORT and CONCURRENT at most six tokens after it. That is
// the shape of every Neo4j option GoGraph does not support (`IN 2 CONCURRENT
// TRANSACTIONS`, `IN TRANSACTIONS ON ERROR CONTINUE`, `… REPORT STATUS AS s`).
func isCallInTransactions(stream antlr.TokenStream, tok antlr.Token) bool {
	if stream == nil || tok == nil {
		return false
	}
	idx := tok.GetTokenIndex()
	significant := func(i int) bool { return stream.Get(i).GetChannel() == antlr.TokenDefaultChannel }
	// The error is inside the suffix when it is raised at the token right after
	// the IN, or at an option keyword the supported form lacks.
	text := tok.GetText()
	option := strings.EqualFold(text, "ON") || strings.EqualFold(text, "REPORT") || strings.EqualFold(text, "CONCURRENT")
	back := 0
	for in := idx - 1; in >= 1 && back < 6; in-- {
		if !significant(in) {
			continue
		}
		back++
		if stream.Get(in).GetTokenType() != gen.CypherParserIN || (back > 1 && !option) {
			continue
		}
		prev := in - 1
		for prev >= 0 && !significant(prev) {
			prev--
		}
		if prev < 0 || stream.Get(prev).GetTokenType() != gen.CypherParserRBRACE {
			continue
		}
		seen := 0
		for i := in + 1; i < stream.Size() && seen < 3; i++ {
			t := stream.Get(i)
			if t.GetChannel() != antlr.TokenDefaultChannel {
				continue
			}
			if t.GetTokenType() == antlr.TokenEOF {
				break
			}
			if strings.EqualFold(t.GetText(), "TRANSACTIONS") {
				return true
			}
			seen++
		}
	}
	return false
}

// tokenSetNames converts an ANTLR IntervalSet of token types into a
// deduplicated slice of human-readable names. Literal names (e.g. "'RETURN'")
// are preferred; symbolic names (e.g. "RETURN") are used as fallback; token
// types with neither are omitted.
//
// The function is allocation-efficient: it uses the interval structure of the
// set to avoid unnecessary slice growth.
func tokenSetNames(set *antlr.IntervalSet, litNames, symNames []string) []string {
	intervals := set.GetIntervals()
	if len(intervals) == 0 {
		return nil
	}

	// Upper-bound capacity: sum of interval widths (may over-allocate for wide
	// intervals, but is exact for single-token intervals which are the common case).
	// An antlr4-go Interval is half-open: Stop is EXCLUSIVE (interval_set.go,
	// Interval.Contains is `item >= Start && item < Stop`, and addOne(v) adds
	// Interval{v, v+1}). The loop below read it as inclusive and so named one
	// token too many after every interval: the token whose type follows each
	// expected one in the vocabulary, which cannot follow at that position
	// (rmp #3218).
	hint := 0
	for _, iv := range intervals {
		hint += iv.Stop - iv.Start
	}
	names := make([]string, 0, hint)

	for _, iv := range intervals {
		for t := iv.Start; t < iv.Stop; t++ {
			name := tokenName(t, litNames, symNames)
			if name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}

// tokenName returns the display name for a token type integer.
// Literal names are quoted (e.g. "'RETURN'"); symbolic names are unquoted
// (e.g. "RETURN"); unknown tokens produce an empty string.
func tokenName(t int, litNames, symNames []string) string {
	if t > 0 && t < len(litNames) {
		if n := litNames[t]; n != "" && n != "<INVALID>" {
			return n
		}
	}
	if t > 0 && t < len(symNames) {
		if n := symNames[t]; n != "" && n != "<INVALID>" {
			return n
		}
	}
	return ""
}

// applyNormalizers applies the full text-rewriting pipeline to query before
// lexing. Both [Parse] and [ParseStrict] call this helper so that neither
// diverges from the other on valid input.
//
// The pipeline order is load-bearing: each rewrite produces output that
// subsequent rewrites consume. Do not reorder without verifying the TCK suite.
func applyNormalizers(query string) string {
	query = normalizeSingleQuotes(query)
	query = normalizeDoubleNot(query)
	query = normalizeCallNoParen(query)
	query = normalizeNegHexOct(query)
	query = normalizeFloatExpZeroPad(query)
	query = normalizeArithmeticMinus(query)
	// normalizeVarlenDotDot is intentionally NOT applied here: openCypher
	// requires a leading `*` on every variable-length relationship pattern
	// (`-[*]-`, `-[*..n]-`, `-[*n..m]-`), and the TCK Match4 [9] gates
	// against accepting `-[:T..]-` without the star. Keeping the helper
	// defined and unit-tested in this package documents the rewrite that
	// used to run but is no longer in the pipeline.
	query = normalizeVarlenBounds(query)
	query = normalizeZeroDotFloat(query)
	query = normalizeLeadingDotFloat(query)
	return query
}

// collectErrCharErrors appends a [ParseError] to l for every ERRCHAR token in
// stream, honouring the same [maxParseErrors] cap the ANTLR listener applies.
// stream must already be filled.
//
// ERRCHAR is the lexer's catch-all rule (`ERRCHAR : . -> channel(HIDDEN)` at
// CypherLexer.g4:157). It matches any single character no other lexer rule
// accepts and routes it to the hidden channel, where the parser never sees it.
// Left alone, the character is therefore silently deleted and the rest of the
// query parses as though it had never been typed, so the engine answers a
// question the caller did not ask:
//
//   - `MATCH (n) WHERE n.v != 2` becomes `... n.v = 2` — the exact negation of
//     the requested predicate.
//   - `MATCH (n:!A)` becomes `MATCH (n:A)` — the exact complement of the
//     requested label set. `:!A` is valid Neo4j 5 syntax, so a ported query
//     inverts silently.
//   - `WHERE n.name = "unterminated` drops the opening quote, leaving the
//     literal's content to lex as bare identifiers.
//
// None of those raised an error before this check existed, and none is visible
// to the openCypher TCK, which only executes syntactically valid queries.
//
// The character is promoted to a syntax error here rather than by deleting the
// grammar rule, because deleting it would renumber the token vocabulary and
// force a full ATN regeneration, re-applying the hand patches CypherLexer.g4
// documents. Reporting from the token stream is behaviourally equivalent for
// every input — ERRCHAR matches exactly the characters the grammar does not
// know — at no cost to the accepting path.
//
// The single exception is the `~` of the openCypher regex-match operator `=~`,
// which the grammar has no token for and which [comparisonOp] recovers by
// peeking past the ASSIGN token. That `~` is a legitimate part of a valid
// query, so it is exempted here. See [isRegexCombiner].
func collectErrCharErrors(l *errorListener, stream *antlr.CommonTokenStream) {
	toks := stream.GetAllTokens()
	for i, tok := range toks {
		if tok.GetTokenType() != gen.CypherLexerERRCHAR {
			continue
		}
		if isRegexCombiner(toks, i) {
			continue
		}
		if len(l.errs) >= maxParseErrors {
			return
		}
		text := tok.GetText()
		msg := "unrecognised character"
		// A lone quote reaches ERRCHAR only when its literal is never closed,
		// which is a materially different diagnosis worth reporting as such.
		if text == `"` || text == `'` {
			msg = "unterminated string literal"
		}
		l.errs = append(l.errs, &ParseError{
			OffendingToken: text,
			Message:        msg,
			Line:           tok.GetLine(),
			Column:         tok.GetColumn(),
		})
	}
}

// isRegexCombiner reports whether toks[i] is the `~` that completes the
// openCypher regex-match operator `=~`, i.e. an ERRCHAR `~` immediately
// preceded, with no intervening character, by an ASSIGN token.
//
// The vendored grammar has no REGMATCH token, so `=~` lexes as ASSIGN followed
// by a hidden ERRCHAR `~`, and [comparisonOp] reconstructs the operator by
// peeking the character after the `=`. This predicate is the exact mirror of
// that peek, applied from the token side: it exempts precisely the `~` that
// [isRegexMatchAssign] will go on to claim, so a valid `=~` query is accepted
// while a stray `~` anywhere else is reported. Adjacency is checked on
// character offsets, so `= ~` — which is not the operator — is still an error.
//
// Replacing both halves with a real REGMATCH lexer rule remains the clean fix
// and is gated on regenerating the ANTLR ATN.
func isRegexCombiner(toks []antlr.Token, i int) bool {
	if toks[i].GetText() != "~" || i == 0 {
		return false
	}
	prev := toks[i-1]
	return prev.GetTokenType() == gen.CypherLexerASSIGN &&
		prev.GetStop()+1 == toks[i].GetStart()
}

// recoverParseScript calls p.Script() and converts any runtime panic into a
// *ParseError. antlr4-go v4.13.1 asserts, unchecked, that the invoking state
// of every rule context starts with a RuleTransition, both in full-context
// prediction and in DefaultErrorStrategy's recovery. The hand-written rules in
// gen-patches.patch violated it until rmp #2899, so incomplete WITH clauses,
// reduce() and cyclic pattern comprehensions beneath a WITH crashed the
// process. The guard stays so that any remaining runtime panic in the
// generated parser is reported as a *ParseError instead.
//
// A [parseAbort] is the one panic it does not convert: it returns the error in it,
// because the parse stopped on purpose, not on a defect.
func recoverParseScript(p *gen.CypherParser) (tree gen.IScriptContext, err error) {
	defer func() {
		if r := recover(); r != nil {
			if a, ok := r.(parseAbort); ok {
				tree, err = nil, a.err
				return
			}
			err = &ParseError{Message: fmt.Sprintf("parser panic: %v", r)}
		}
	}()
	return p.Script(), nil
}

// parseAbort is the panic value that unwinds a parse nobody needs any more: one whose
// context is done ([predictStream]), or that met its first error ([errorListener],
// [bailErrorStrategy]). The generated parser has no cancellation hook and no
// exception mechanism of its own, so a panic recovered by [recoverParseScript]
// is the only way out of an in-progress rule.
type parseAbort struct{ err error }

// ---------------------------------------------------------------------------
// Two-stage parsing (rmp #2850)
// ---------------------------------------------------------------------------

// bailErrorStrategy is antlr's [antlr.BailErrorStrategy] — the strategy the
// ANTLR runtime documents for the first stage of a two-stage parse — carrying
// its own sentinel and one override.
//
// # Why the first stage bails
//
// [antlr.DefaultErrorStrategy.Sync] runs at every decision point of every rule,
// on the ACCEPTING path as much as on an erroneous one, computing the
// recovery set it would need if the next token were wrong. The bail strategy's
// Sync is empty, so a statement that parses pays none of it. Measured over the
// examples corpus that is the whole of the −6.46% this change buys
// (docs/benchmarks/cypher-parse-lab-2026-09-16-spike2846/sll.benchstat.txt).
//
// The first stage runs with [antlr.PredictionModeSLL], the second with
// [antlr.PredictionModeLL], which also accepts what SLL refuses wrongly. No statement of
// the TCK, of the documentation or of the generators of the tests is such a one. SLL saves
// nothing on an ordinary statement (−0.49%, p=0.529, n=10, in the same spike); on nested
// comprehensions, which are ambiguous, LL took 30 times as long (rmp #4043).
//
// # What "bail" means in antlr4-go v4.13.1, and why bailed is a field
//
// It does not mean the parse stops. Go has no exception to throw, so
// [antlr.BailErrorStrategy.Recover] only records a
// [antlr.ParseCancellationException] with SetError, and the generated rule's
// errorExit clears it on the very next line (`p.SetError(nil)`,
// cypher/parser/gen/cypher_parser.go). Left alone, the first stage would parse on to
// EOF, with no recovery and no further reporting; here it ends with a [parseAbort].
//
// The abort is latched and raised in THREE methods: ReportError, Recover and
// RecoverInline are the only entry points a parse can reach once it has left
// the accepting path. Sync is the fourth such entry point in the default
// strategy — it reports an unwanted token directly, touching none of the other
// three — and it is empty in BailErrorStrategy, which is what makes the set of
// three complete.
//
// Reading the abort from a recovered panic instead would not work either: the
// recovered value's text cannot distinguish an antlr abort from the GENUINE
// antlr4-go panic [recoverParseScript] exists to catch. The flag removes the
// question.
//
// # The override
//
// [antlr.DefaultErrorStrategy.ReportError], which BailErrorStrategy inherits,
// has no case for ParseCancellationException. It therefore falls to its default
// branch, which writes "unknown recognition error type: " to STDOUT and then
// calls the exception's GetMessage — a v4.13.1 stub whose body is
// panic("implement me"). A library must not write to stdout, so ReportError is
// overridden to record the abort and return. Nothing is lost: the first stage's
// diagnostics are discarded in every case, because they are not the ones
// [ParseStatement] reports — the second stage's are.
type bailErrorStrategy struct {
	*antlr.BailErrorStrategy

	// bailed reports that the parse left the accepting path. It is the ONLY
	// signal the caller acts on; the value recovered from a panic is never
	// inspected.
	bailed bool
}

// antlr.ErrorStrategy carries an unexported method, so bailErrorStrategy can
// only satisfy it by promotion from the embedded runtime type. Assert it where
// the embed is written rather than leaving SetErrorHandler to discover it.
var (
	_ antlr.ErrorStrategy = (*bailErrorStrategy)(nil)
	_ gen.EagerKeywords   = (*bailErrorStrategy)(nil)
	_ gen.EagerKeywords   = (*eagerStrategy)(nil)
)

// EagerKeywords makes the first stage read CASE, NOT and `all(x IN` as the grammar uses
// them, not as names (rmp #4007). A statement that uses one as a name fails the first
// stage, and the second one accepts it.
func (b *bailErrorStrategy) EagerKeywords() bool { return true }

// maxPredictedKeywords is the most words among CASE, NOT, ALL, ANY, NONE and SINGLE a
// statement may have for the second stage to predict whether each is a name. The
// prediction of one reads to the end of what it opens, so the time grows with the cube of
// their nesting: some 100 ms for 32.
const maxPredictedKeywords = 32

// eagerStrategy is the default error strategy of a statement with more than
// maxPredictedKeywords: one of these words needs backticks there to be a name.
type eagerStrategy struct{ *antlr.DefaultErrorStrategy }

func (*eagerStrategy) EagerKeywords() bool { return true }

// limitPrediction gives p, a parser over stream with the default error strategy, the
// strategy the keywords of the statement need.
func limitPrediction(p *gen.CypherParser, stream *antlr.CommonTokenStream) {
	n := 0
	for _, tok := range stream.GetAllTokens() {
		switch tok.GetTokenType() {
		case gen.CypherParserCASE, gen.CypherParserNOT, gen.CypherParserALL, gen.CypherParserANY, gen.CypherParserNONE, gen.CypherParserSINGLE:
			n++
		}
	}
	if n > maxPredictedKeywords {
		p.SetErrorHandler(&eagerStrategy{antlr.NewDefaultErrorStrategy()})
	}
}

// ReportError records the abort and reports nothing. See [bailErrorStrategy].
func (b *bailErrorStrategy) ReportError(_ antlr.Parser, _ antlr.RecognitionException) {
	b.bail()
}

// bail records the abort and ends the parse: what follows the first error is of no use,
// and the parser would keep a tree of it.
func (b *bailErrorStrategy) bail() {
	b.bailed = true
	panic(parseAbort{err: errParserBailed})
}

// Recover records the abort and ends the parse.
func (b *bailErrorStrategy) Recover(_ antlr.Parser, _ antlr.RecognitionException) {
	b.bail()
}

// RecoverInline records the abort and ends the parse.
func (b *bailErrorStrategy) RecoverInline(_ antlr.Parser) antlr.Token {
	b.bail()
	return nil // not reached
}

// lexNormalized lexes already-normalized text into a filled token stream and
// returns the lexical diagnostics, ERRCHAR promotions included.
//
// It is the lexing block of [ParseStatement] verbatim, factored out so that the
// two stages below run identical code and differ in exactly one input: the
// parser's error strategy.
func lexNormalized(normalized string) (*antlr.CommonTokenStream, *errorListener) {
	return lexNormalizedContext(context.Background(), normalized)
}

// lexStep is the number of tokens after which the lexer looks at its context.
const lexStep = 4096

// lexNormalizedContext is [lexNormalized] that stops when ctx is done. The stream then
// ends early, and the caller, which looks at ctx, drops it.
func lexNormalizedContext(ctx context.Context, normalized string) (*antlr.CommonTokenStream, *errorListener) {
	lexErrListener := &errorListener{}
	input := antlr.NewInputStream(normalized)
	lexer := gen.NewCypherLexer(input)
	lexer.RemoveErrorListeners()
	lexer.AddErrorListener(lexErrListener)

	stream := antlr.NewCommonTokenStream(lexer, antlr.TokenDefaultChannel)

	// Lex the whole input before parsing so that the catch-all ERRCHAR rule can
	// be promoted to a syntax error instead of silently deleting a character.
	// See [collectErrCharErrors]. `script` is anchored at EOF, so an accepted
	// query consumes every token regardless: this fetches them eagerly rather
	// than adding work. Fill leaves the read index on the first
	// default-channel token, which is exactly where the parser expects it.
	for i := 0; stream.Sync(i); i += lexStep {
		if ctx.Err() != nil {
			return stream, lexErrListener
		}
	}
	stream.Fill() // it is full: this sets the read index
	collectErrCharErrors(lexErrListener, stream)
	return stream, lexErrListener
}

// errParserBailed reports that the first stage did not accept, and nothing
// more. It is never returned to a caller of this package: [ParseStatement]
// answers it by running [parseDiagnostic], whose diagnostic is the one the
// caller sees.
var errParserBailed = errors.New("parser: first stage did not accept")

// parseAccepting is the FIRST stage: it lexes normalized and parses it under
// [bailErrorStrategy].
//
// It returns the parse tree when the statement parsed with no diagnostic at all
// — the fast path, which never constructs the default strategy and never runs
// the second stage. Otherwise it returns either a lexical
// diagnostic, which the bail cannot affect because the whole input is lexed
// before the parser is created, or [errParserBailed], which says only that the
// caller must ask [parseDiagnostic] what went wrong.
//
// A parse that did not accept returns no tree. It leaves one, with exceptions
// stamped on its contexts, and it is never walked.
func parseAccepting(normalized string) (gen.IScriptContext, error) {
	tree, _, err := parseAcceptingStream(normalized)
	return tree, err
}

// parseAcceptingStream is [parseAccepting] that also returns the filled token
// stream, so that [ParseStatement] can hand it to [parseDiagnostic] when the
// first stage bails. The stream is non-nil exactly when err is
// [errParserBailed].
func parseAcceptingStream(normalized string) (gen.IScriptContext, *antlr.CommonTokenStream, error) {
	return parseAcceptingStreamContext(context.Background(), normalized, Limits{})
}

// parseAcceptingStreamContext is [parseAcceptingStream] under ctx and l: a done
// context stops the parse and returns ctx.Err(), with a nil stream.
func parseAcceptingStreamContext(ctx context.Context, normalized string, l Limits) (gen.IScriptContext, *antlr.CommonTokenStream, error) {
	stream, lexErrListener := lexNormalizedContext(ctx, normalized)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if len(lexErrListener.errs) > 0 {
		return nil, nil, lexErrListener.errs[0]
	}
	if err := guardTokens(stream, l); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	tree, err := acceptTokens(ctx, stream)
	if errors.Is(err, errParserBailed) {
		return nil, stream, err
	}
	return tree, nil, err
}

// acceptTokens is the first stage over a filled stream without lexical errors: it returns
// the tree, [errParserBailed], an error that wraps [ErrTooComplex], or ctx.Err().
func acceptTokens(ctx context.Context, stream *antlr.CommonTokenStream) (gen.IScriptContext, error) {
	// Prediction without the rules around a decision (SLL) is what the tables remember. It
	// gives the tree full prediction (LL) gives, or an error, which sends the statement to
	// the second stage and its full prediction.
	p, reads := newParser(ctx, stream, antlr.PredictionModeSLL)
	// No parse-error listener is attached: the first stage's diagnostics are
	// discarded in every case, and RemoveErrorListeners is still required to
	// drop the runtime's own console listener.
	p.RemoveErrorListeners()
	p.BuildParseTrees = true

	handler := &bailErrorStrategy{BailErrorStrategy: antlr.NewBailErrorStrategy()}
	p.SetErrorHandler(handler)

	// The recovered panic VALUE is deliberately discarded, but for the two errors that end
	// the parse for good: its text cannot tell an antlr abort from a genuine antlr4-go
	// v4.13.1 panic (see [bailErrorStrategy]), and the first stage does not need to know.
	// Both mean the same thing and take the same action — [parseDiagnostic] reproduces
	// whichever it was, because it is the unchanged pre-change parse running over
	// the same tokens.
	tree, panicErr := recoverParseScript(p)
	reads.done()
	if ctxErr := ctx.Err(); ctxErr != nil && (panicErr == nil || errors.Is(panicErr, ctxErr)) {
		return nil, ctxErr
	}
	if errors.Is(panicErr, ErrTooComplex) {
		return nil, panicErr
	}
	if panicErr != nil || handler.bailed {
		return nil, errParserBailed
	}
	return tree, nil
}

// parseDiagnostic is the SECOND stage: the parse exactly as it stood before
// two-stage parsing, over the token stream the first stage filled.
//
// The stream is REWOUND, not rebuilt (rmp #2853). The first stage's parser
// consumed from it, and Seek(0) undoes exactly that, as read in antlr4-go
// v4.13.1 (common_token_stream.go):
//
//   - Fill ran lazyInit, whose setup is Sync(0) followed by
//     index = adjustSeekIndex(0), and then fetched every token up to EOF.
//   - Seek(0) runs lazyInit, a no-op because index is no longer -1, then sets
//     index = adjustSeekIndex(0) = NextTokenOnChannel(0, channel). Sync is a
//     no-op over a filled stream, so that is the index setup left.
//   - The stream holds no other cursor state: channel, tokenSource, tokens and
//     fetchedEOF are not written by a parse. The parser writes no token either —
//     the only Token mutator in the runtime, SetTokenIndex, runs in fetch, and
//     an error strategy's conjured token is a new object, never a stream token.
//   - NewCypherParser does NOT rewind: SetTokenStream calls reset while the
//     parser's input is still nil, so the Seek below is required.
//
// The lexer is not re-run, so the first stage's lexical outcome stands: it was
// empty, because a lexical diagnostic returns before the parser is created.
// Every diagnostic [ParseStatement] returns from here — its type, Message,
// Line, Column, OffendingToken and Expected set — is therefore produced by the
// same default-strategy parse over the same token sequence as before, which is
// what TestParseErrorsUnchanged and TestBailStageAgreesWithFullPass pin.
//
// Rewinding saves, per failing statement, one input stream (a []rune copy of
// the whole query), one lexer, one lex pass and one ERRCHAR pass.
func parseDiagnostic(stream *antlr.CommonTokenStream) (gen.IScriptContext, error) {
	return parseDiagnosticContext(context.Background(), stream)
}

// parseDiagnosticContext is [parseDiagnostic] under ctx: a done context stops
// the parse and returns ctx.Err().
func parseDiagnosticContext(ctx context.Context, stream *antlr.CommonTokenStream) (gen.IScriptContext, error) {
	parseErrListener := &errorListener{stop: true}
	tree, panicErr := diagnoseTokens(ctx, stream, parseErrListener)
	if panicErr != nil {
		return nil, panicErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(parseErrListener.errs) > 0 {
		return nil, parseErrListener.errs[0]
	}
	return tree, nil
}

// diagnoseTokens reads the tokens of stream from the first one, with full prediction and
// the error strategy that reports to listener.
//
// Full prediction remembers nothing, so all it reads ahead counts, and a long statement can
// have too much of it for an error at its end. Such a statement is read once more with the
// prediction of the first stage, which finds that error.
func diagnoseTokens(ctx context.Context, stream *antlr.CommonTokenStream, listener *errorListener) (tree gen.IScriptContext, err error) {
	for _, mode := range []int{antlr.PredictionModeLL, antlr.PredictionModeSLL} {
		stream.Seek(0)
		listener.errs = nil
		p, reads := newParser(ctx, stream, mode)
		limitPrediction(p, stream)
		p.RemoveErrorListeners()
		p.AddErrorListener(listener)
		p.BuildParseTrees = true
		tree, err = recoverParseScript(p)
		reads.done()
		if !errors.Is(err, ErrTooComplex) {
			break
		}
	}
	return tree, err
}

// Parse lexes and parses a Cypher query string and converts the resulting
// parse tree into a typed AST node. It returns the first error encountered.
//
// A statement written with an EXPLAIN or PROFILE prefix parses here exactly as
// the same statement without one, and the prefix is discarded. Callers that must
// honour it — the engine does, because EXPLAIN may not execute — call
// [ParseStatement] instead.
//
// Errors:
//   - [*ParseError] — syntax error from the ANTLR lexer/parser.
//   - [*SemaError]  — unsupported grammar rule encountered during tree walking.
func Parse(query string) (ast.Query, error) {
	q, _, err := ParseStatement(query)
	return q, err
}

// ParseStatement is [Parse] with the statement's EXPLAIN / PROFILE prefix
// reported alongside the AST.
//
// The AST is identical either way: the prefix is a statement-level instruction
// to the engine, not a clause, so it changes nothing the scope analyser or the
// IR translator sees. What it changes is whether the engine is allowed to
// execute the statement at all — see [PlanMode] and cypher/plan_prefix.go.
//
// The prefix is recognised by the GRAMMAR (`script` in
// cypher/parser/grammar/CypherParser.g4), so `RETURN explain` — where `explain`
// is an ordinary identifier — still parses as a plain statement with
// [PlanModeNone], which a textual scan for a leading keyword could not
// distinguish reliably.
//
// Errors: as [Parse].
func ParseStatement(query string) (ast.Query, PlanMode, error) {
	return parseStatement(context.Background(), query, Options{})
}

// ParseStatementContext is [ParseStatement] that stops when ctx is done.
//
// The parse checks ctx before it starts, between its stages (input guards and
// normalisation, lexing, each of the two parse passes, the tree walk), and
// inside each parse pass at least once every 64 tokens consumed or rewound. A
// done context makes it return ctx.Err() — [context.Canceled] or
// [context.DeadlineExceeded], unwrapped, so errors.Is applies — and no AST.
// A parse that completes is identical to [ParseStatement]'s for the same text;
// the context changes when a parse may stop, never what it produces.
//
// Concurrency: safe to call concurrently, like [ParseStatement]; each call
// builds its own lexer, parser and listeners. ctx is read, never retained after
// the call returns.
func ParseStatementContext(ctx context.Context, query string) (ast.Query, PlanMode, error) {
	return parseStatement(ctx, query, Options{})
}

// ParseStatementHostExists is [ParseStatementContext] for a registry that replaces the
// openCypher function exists(): a call of it stays an [ast.FunctionInvocation], with any
// arguments, instead of becoming the null test or the subquery the function stands for.
func ParseStatementHostExists(ctx context.Context, query string) (ast.Query, PlanMode, error) {
	return parseStatement(ctx, query, Options{HostExists: true})
}

// Options changes how [ParseStatementOptions] parses. The zero value is
// [ParseStatementContext].
type Options struct {
	// Limits bounds the shape of the statement.
	Limits Limits
	// HostExists keeps a call of exists() a function call: see
	// [ParseStatementHostExists].
	HostExists bool
	// Reserve, when it is set, is called once, before the parse takes the memory it
	// needs, with the most bytes it will hold at a time. The estimate reads the tokens of
	// the text one more time. An error of Reserve ends the parse, which returns it. The
	// memory is free when the parse has returned and its result is not used any more.
	Reserve func(ctx context.Context, bytes int64) error
}

// ParseStatementOptions is [ParseStatementContext] under opts. A statement over a limit
// of opts is a [*ParseError] that wraps [ErrTooComplex].
func ParseStatementOptions(ctx context.Context, query string, opts Options) (ast.Query, PlanMode, error) {
	return parseStatement(ctx, query, opts)
}

// parseStatement is the body of [ParseStatement] and its variants.
func parseStatement(ctx context.Context, query string, opts Options) (ast.Query, PlanMode, error) {
	if err := ctx.Err(); err != nil {
		return nil, PlanModeNone, err
	}
	// Reject over-length or excessively nested input before any lexing or
	// parsing. Deep bracket nesting drives unbounded parser/visitor recursion
	// into a fatal Go stack overflow that recover() cannot catch, so the guard
	// must run first — once the stack has overflowed there is no recovery path.
	// See guard.go.
	if err := guardInput(query); err != nil {
		return nil, PlanModeNone, err
	}

	// Validate string-literal escape sequences before any rewriting so that
	// `normalizeSingleQuotes` does not silently hide a malformed `\u…`
	// escape under a benign-looking double-quoted form.
	if err := validateUnicodeEscapes(query); err != nil {
		return nil, PlanModeNone, err
	}

	// The text as written, before any rewrite below: an unaliased projection
	// item is named by it (see [sourceMap]).
	original := query

	// Strip shortestPath()/allShortestPaths() wrappers from named MATCH path
	// bindings into the plain patterns they wrap, recording each as a marker to
	// stamp back onto the AST after the build (rmp #1690). Runs before the other
	// normalizers so the unwrapped inner pattern's variable-length bounds are
	// normalized as usual. A query with no such wrapper is returned untouched.
	query, spMarkers := rewriteShortestPath(query)

	query = applyNormalizers(query)
	if err := ctx.Err(); err != nil {
		return nil, PlanModeNone, err
	}

	if opts.Reserve != nil {
		bytes, err := estimateParse(ctx, original, query, opts.Limits)
		if err != nil {
			return nil, PlanModeNone, err
		}
		if err := opts.Reserve(ctx, bytes); err != nil {
			return nil, PlanModeNone, err
		}
	}

	// Two-stage parse. The first stage bails at the first sign of trouble and
	// so pays nothing for the recovery machinery a statement that parses never
	// needs; the second reproduces every diagnostic by re-parsing the same,
	// rewound token stream under the default strategy. See [bailErrorStrategy], [parseAccepting] and
	// [parseDiagnostic].
	tree, stream, err := parseAcceptingStreamContext(ctx, query, opts.Limits)
	if errors.Is(err, errParserBailed) {
		// The first stage rejected the statement but says nothing about why.
		// Everything the caller sees from here — including the case where the
		// full pass finds no diagnostic at all and its tree is walked, exactly
		// as the pre-change code walked it — comes from the second stage.
		tree, err = parseDiagnosticContext(ctx, stream)
	}
	if err != nil {
		return nil, PlanModeNone, err
	}

	// Walk the parse tree.
	v := newVisitor(opts.Limits)
	v.ctx = ctx
	v.hostExists = opts.HostExists
	v.src = newSourceMap(original, query)
	result := v.visit(tree)
	if err := ctx.Err(); err != nil {
		return nil, PlanModeNone, err
	}

	if v.tooComplex != nil {
		return nil, PlanModeNone, v.tooComplex
	}
	if se, ok := result.(*SemaError); ok {
		return nil, PlanModeNone, se
	}

	// The arithmetic visitors (VisitAddSubExpression / VisitMultDivExpression
	// / VisitPowerExpression) lift list/string predicates (IN, CONTAINS,
	// STARTS WITH, ENDS WITH) above each arithmetic level as the tree is
	// built, so no post-pass is required here. See cypher/parser/rebalance.go
	// for the rationale.
	if q, ok := result.(ast.Query); ok {
		applyShortestMarkers(q, spMarkers)
		return q, v.planMode, nil
	}
	if sq, ok := result.(*ast.SingleQuery); ok {
		applyShortestMarkers(sq, spMarkers)
		return sq, v.planMode, nil
	}

	return nil, PlanModeNone, &ParseError{Message: "visitor produced no AST node"}
}

// ParseStrict lexes and parses a Cypher query string and returns all syntax
// errors encountered rather than only the first. When the query is
// syntactically valid the AST is walked for semantic errors; a single
// [*SemaError] is returned in that case.
//
// This function is intended for tooling (editors, linters) that need the full
// error set. Application code should use [Parse].
//
// Errors:
//   - One or more [*ParseError] — syntax errors from lexer/parser.
//   - A single [*SemaError] — unsupported grammar rule or structural violation.
func ParseStrict(query string) (ast.Query, []error) {
	// Reject over-length or excessively nested input before any lexing or
	// parsing, for the same stack-overflow reason as [Parse]. See guard.go.
	if err := guardInput(query); err != nil {
		return nil, []error{err}
	}

	if err := validateUnicodeEscapes(query); err != nil {
		return nil, []error{err}
	}

	// As in [ParseStatement]: the text as written names the unaliased items, and a
	// shortestPath() wrapper is read as the pattern it holds.
	original := query
	query, spMarkers := rewriteShortestPath(query)
	query = applyNormalizers(query)

	// Lex.
	lexErrListener := &errorListener{}
	input := antlr.NewInputStream(query)
	lexer := gen.NewCypherLexer(input)
	lexer.RemoveErrorListeners()
	lexer.AddErrorListener(lexErrListener)

	// Parse.
	parseErrListener := &errorListener{}
	stream := antlr.NewCommonTokenStream(lexer, antlr.TokenDefaultChannel)

	// See [Parse] for why the stream is filled before parsing. ParseStrict
	// reports the full error set, so parsing continues after an ERRCHAR has
	// been recorded rather than short-circuiting on the first one.
	stream.Fill()
	collectErrCharErrors(lexErrListener, stream)
	if err := guardTokens(stream, Limits{}); err != nil {
		return nil, []error{err}
	}

	// The first stage is that of [ParseStatement], so that both accept the same
	// statements: full prediction reads more tokens ahead, and would refuse some of them
	// as too complex. What it does not accept is read again for the full set of errors.
	tree, err := gen.IScriptContext(nil), errParserBailed
	if len(lexErrListener.errs) == 0 {
		tree, err = acceptTokens(context.Background(), stream)
	}
	if errors.Is(err, errParserBailed) {
		tree, err = diagnoseTokens(context.Background(), stream, parseErrListener)
	}
	if err != nil {
		return nil, []error{err}
	}

	// Collect all errors: lex errors first, then parse errors. Each listener
	// caps its own slice at maxParseErrors, so the concatenation is capped
	// again here — the documented contract is a maximum per parse, not per
	// phase, and a query can now produce errors in both phases.
	if n := len(lexErrListener.errs) + len(parseErrListener.errs); n > 0 {
		if n > maxParseErrors {
			n = maxParseErrors
		}
		errs := make([]error, 0, n)
		for _, e := range lexErrListener.errs {
			if len(errs) == n {
				break
			}
			errs = append(errs, e)
		}
		for _, e := range parseErrListener.errs {
			if len(errs) == n {
				break
			}
			errs = append(errs, e)
		}
		return nil, errs
	}

	// Walk the parse tree.
	v := newVisitor(Limits{})
	v.src = newSourceMap(original, query)
	result := v.visit(tree)

	if v.tooComplex != nil {
		return nil, []error{v.tooComplex}
	}
	if se, ok := result.(*SemaError); ok {
		return nil, []error{se}
	}

	if q, ok := result.(ast.Query); ok {
		applyShortestMarkers(q, spMarkers)
		return q, nil
	}

	return nil, []error{&ParseError{Message: "visitor produced no AST node"}}
}

// AsParseErrors returns all [*ParseError] values from an error slice produced
// by [ParseStrict]. Non-ParseError values are included as-is.
//
// This is a convenience helper for callers that need to separate parse errors
// from sema errors.
func AsParseErrors(errs []error) ([]*ParseError, []error) {
	var pes []*ParseError
	var other []error
	for _, e := range errs {
		var pe *ParseError
		if errors.As(e, &pe) {
			pes = append(pes, pe)
		} else {
			other = append(other, e)
		}
	}
	return pes, other
}
