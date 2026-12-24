package parser

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/antlr4-go/antlr/v4"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser/gen"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// This file bounds what the parser remembers of the statements it has read (rmp #4042).
//
// A generated parser decides what follows by reading ahead, and keeps every step of that in
// tables: a state for each set of places in the grammar it was in, with the rules open
// around them. All parses of the process share the tables, which make a known shape some
// ten times faster. Statements with ever new nestings make ever new states, some 57 KB for
// a text of 50 bytes, and the runtime never drops one.
//
// The parser here has tables of its own instead of those of the generated package. Once
// they hold maxPredictionStates, new ones take their place. The new ones first read the
// statements of warmStatements, so that ordinary statements find them ready. A parse that
// is running moves to them at its next check, so the old ones are soon garbage. The tables
// only save time: a parse gives the same result with any.

const (
	// predictionStateBytes is what a state counts, with its edges and the contexts it
	// refers to. States of ordinary statements take 5 to 8 KB, and the worst nestings
	// found 11 KB on average (TestPredictionStateBytes).
	predictionStateBytes = 16 << 10
	// maxPredictionBytes bounds the tables.
	maxPredictionBytes = 128 << 20
	// maxPredictionStates is the number of states at which the tables are replaced.
	maxPredictionStates = maxPredictionBytes / predictionStateBytes

	// contextStep is the number of operations on the tokens after which a parse looks at
	// its context, and predictionStep the number after which it looks at the tables too,
	// both powers of two. An operation that makes a new state takes up to a millisecond.
	contextStep    = 8
	predictionStep = 64
	// predictionCount is the number of operations of all parses after which the states are
	// counted, a multiple of predictionStep. An operation adds at most one state, so the
	// tables pass their limit by less than this for each parse that runs.
	predictionCount = 512
)

// Names of the metrics of the tables (docs/metrics.md).
const (
	metricPredictionBytes    = "cypher.parser.prediction_cache.bytes"
	metricPredictionCapacity = "cypher.parser.prediction_cache.capacity_bytes"
	metricPredictionResets   = "cypher.parser.prediction_cache.resets"
)

// predictionTables is one generation of the tables. The runtime guards their content with
// the locks of the grammar's ATN, which all generations share.
type predictionTables struct {
	decisions []*antlr.DFA
	contexts  *antlr.PredictionContextCache
	ops       atomic.Int64 // operations on tokens of the parses that used them
}

// predictions is the process-wide holder of the tables, in place of the one the generated
// package has: the parses of all engines share one grammar. It is safe for concurrent use.
type predictions struct {
	atn     *antlr.ATN
	lock    *antlr.RWMutex // guards the states of every table; nil when it was not found
	max     int            // states
	current atomic.Pointer[predictionTables]
	filling atomic.Bool // one goroutine makes new tables
	resets  atomic.Uint64
}

// sharedPredictions returns the tables of the process.
var sharedPredictions = sync.OnceValue(func() *predictions { return newPredictions(maxPredictionStates) })

func newPredictions(most int) *predictions {
	c := &predictions{atn: gen.NewCypherParser(nil).GetATN(), max: most}
	c.lock = stateLock(c.atn)
	c.current.Store(c.newTables())
	return c
}

func (c *predictions) newTables() *predictionTables {
	t := &predictionTables{
		decisions: make([]*antlr.DFA, len(c.atn.DecisionToState)),
		contexts:  antlr.NewPredictionContextCache(),
	}
	for i, state := range c.atn.DecisionToState {
		t.decisions[i] = antlr.NewDFA(state, i)
	}
	return t
}

// stateLock returns the lock the runtime holds when it adds a state to a table. The runtime
// does not export it, and the states cannot be counted without it. It is found by name and
// type, so a version of the runtime without it gives nil, never the wrong memory.
func stateLock(atn *antlr.ATN) *antlr.RWMutex {
	f := reflect.ValueOf(atn).Elem().FieldByName("stateMu")
	if !f.IsValid() || f.Type() != reflect.TypeFor[antlr.RWMutex]() {
		return nil
	}
	return (*antlr.RWMutex)(f.Addr().UnsafePointer())
}

// states returns the number of states of t. Without the lock of the runtime it is the most
// there can be.
func (c *predictions) states(t *predictionTables) int {
	if c.lock == nil {
		return int(t.ops.Load())
	}
	n := 0
	c.lock.RLock()
	for _, d := range t.decisions {
		n += d.Len()
	}
	c.lock.RUnlock()
	return n
}

// used records n operations on tokens with t, and replaces the tables when it finds them
// over the limit. The usual parse pays one addition.
func (c *predictions) used(t *predictionTables, n int64) {
	after := t.ops.Add(n)
	if after/predictionCount == (after-n)/predictionCount || c.current.Load() != t {
		return
	}
	states := c.states(t)
	if states >= c.max && c.filling.CompareAndSwap(false, true) {
		defer c.filling.Store(false)
		if c.current.Load() == t { // not replaced by another parse in the meantime
			t = c.newTables()
			c.warm(t)
			c.current.Store(t)
			c.resets.Add(1)
			metrics.IncCounter(metricPredictionResets, 1)
			states = c.states(t)
		}
	}
	metrics.SetGauge(metricPredictionBytes, float64(states*predictionStateBytes))
	metrics.SetGauge(metricPredictionCapacity, float64(c.max*predictionStateBytes))
}

// warmStatements are read by new tables before they are used.
var warmStatements = []string{
	`MATCH (a:A {k: $p}) WHERE a.b = 1 AND a.c <> 'x' OR NOT a.d IS NULL RETURN a, a.b AS b ORDER BY b DESC SKIP 1 LIMIT 2`,
	`MATCH (a:A)-[r:R]->(b:B)<-[:S|T]-(c) WHERE (a.b > 1 AND b.c <= 2.5) AND a.d IN [1, 2] RETURN DISTINCT a.b, r, b {.c, .d}`,
	`MATCH p = (a)-[:R*1..3]-(b) OPTIONAL MATCH (b)--(c {k: 1, l: 'x'}) WITH a, count(*) AS n, collect(c.d) AS l WHERE n > 1 RETURN a, n, l[0], size(l)`,
	`UNWIND $rows AS row MERGE (a:A {id: row.id}) ON CREATE SET a.b = row.b, a.c = 1 ON MATCH SET a += row.p SET a:B RETURN a`,
	`MATCH (a:A {id: $a}), (b:B {id: $b}) CREATE (a)-[r:R {since: 1, w: -1.5}]->(b) RETURN r`,
	`CREATE (a:A {b: 1, c: 'x', d: [1, 2], e: true, f: null}), (a)-[:R]->(:B)`,
	`MATCH (a) WHERE a.b STARTS WITH 'x' OR a.b CONTAINS $p OR a.b =~ '.*' REMOVE a.b, a:A DETACH DELETE a`,
	`MATCH (a)-[r]->() WHERE EXISTS { (a)-->(:B) } AND (a)-[:R]->() SET a.b = a.b + 1 * 2 - 3 DELETE r`,
	`RETURN CASE WHEN $a THEN 1 ELSE 2 END AS a, [x IN range(1, 3) WHERE x > 1 | x * 2] AS b, all(x IN [1] WHERE x = 1) AS c, {k: [(1)]} AS d`,
	`CALL db.labels() YIELD label RETURN label UNION ALL CALL { MATCH (a) RETURN a.b AS label } RETURN toLower(coalesce(label, '')) AS label`,
}

// warm makes t ready for ordinary statements.
func (c *predictions) warm(t *predictionTables) {
	for _, text := range warmStatements {
		stream, _ := lexNormalized(applyNormalizers(text))
		p := gen.NewCypherParser(stream)
		p.Interpreter = antlr.NewParserATNSimulator(p, c.atn, t.decisions, t.contexts)
		p.Interpreter.SetPredictionMode(antlr.PredictionModeSLL)
		p.RemoveErrorListeners()
		_, _ = recoverParseScript(p) // the tables are the result
	}
}

// A prediction reads ahead to the end of a bracket when only what follows it tells two
// rules apart, as in `[x IN …`, a comprehension or a list with one element. Brackets
// inside one another are read again at each level, and nearly every token read below
// several levels is a new state, of some 60 µs: a statement of 1.7 KB took 6 s (rmp
// #4043). So the parser counts the tokens it reads ahead more than freeAheadLevels
// brackets below where it began, and refuses a statement with too many of them.
//
// The count depends on the text alone, never on the states the tables hold: a prediction
// reads the same tokens whether or not its states are known. A long list or a long pattern
// does not count, however long it is.
const (
	freeAheadLevels = 4
	// maxDeepAhead is more than 30 times what the statements of the TCK, of the documentation
	// and of the benchmarks need at most. A generated one of 1.9 KB needed 773
	// (docs/design-statement-limits.md).
	maxDeepAhead = 1200
	// deepAheadShare gives a long statement one token more for each of these it has, so
	// that many expressions side by side are not refused for their number.
	deepAheadShare = 8
)

// countedTokens returns the number of tokens of stream that raise the limit: those the
// grammar reads, but for an EXPLAIN or PROFILE before the statement and the `$` of a
// parameter. So a statement is accepted or refused alike in every entry of the engine:
// with a plan prefix or without, with its literals or with the parameters
// [StripLiterals] puts in their place, whatever its spaces and comments.
func countedTokens(stream *antlr.CommonTokenStream) int {
	n := 0
	for _, tok := range stream.GetAllTokens() {
		kind := tok.GetTokenType()
		if tok.GetChannel() != antlr.TokenDefaultChannel || kind == gen.CypherLexerDOLLAR ||
			n == 0 && (kind == gen.CypherLexerEXPLAIN || kind == gen.CypherLexerPROFILE) {
			continue
		}
		n++
	}
	return n
}

// bracketLevels returns the number of brackets, and of CASE, open at each token of stream,
// or nil when there are never more than freeAheadLevels.
func bracketLevels(stream *antlr.CommonTokenStream) []uint16 {
	tokens := stream.GetAllTokens()
	level, deepest := 0, 0
	step := func(kind int) {
		switch kind {
		case gen.CypherLexerLPAREN, gen.CypherLexerLBRACK, gen.CypherLexerLBRACE, gen.CypherLexerCASE:
			level++
		case gen.CypherLexerRPAREN, gen.CypherLexerRBRACK, gen.CypherLexerRBRACE, gen.CypherLexerEND:
			level = max(level-1, 0)
		}
	}
	for _, tok := range tokens {
		step(tok.GetTokenType())
		deepest = max(deepest, level)
	}
	if deepest <= freeAheadLevels {
		return nil
	}
	levels := make([]uint16, len(tokens))
	level = 0
	for i, tok := range tokens {
		step(tok.GetTokenType())
		levels[i] = uint16(level) // at most maxNestingDepth and maxCASEKeywords
	}
	return levels
}

// predictStream is the token stream of a parser. Every token the parser consumes and every
// rewind of a prediction passes through Consume or Seek, the only calls the generated
// parser makes back, so they check the context (rmp #3205) and the prediction tables once
// every predictionStep operations, and count what is read deep ahead. A done context unwinds the parse with a [parseAbort].
type predictStream struct {
	*antlr.CommonTokenStream
	ctx    context.Context //nolint:containedctx // the stream is the only object the generated parser calls back into on every token
	shared *predictions
	tables *predictionTables
	parser *gen.CypherParser
	mode   int // antlr.PredictionModeSLL or antlr.PredictionModeLL
	n      uint32

	levels []uint16 // of brackets, by token; nil when no token counts
	from   int      // the token the last rewind went to, where a prediction began
	ahead  int      // tokens read deep ahead
	most   int      // the limit of ahead
}

// newParser returns a parser over stream, already filled, with the prediction of mode. It
// stops when ctx is done. The caller calls done on its stream when it has parsed.
func newParser(ctx context.Context, stream *antlr.CommonTokenStream, mode int) (*gen.CypherParser, *predictStream) {
	return sharedPredictions().newParser(ctx, stream, mode)
}

func (c *predictions) newParser(ctx context.Context, stream *antlr.CommonTokenStream, mode int) (*gen.CypherParser, *predictStream) {
	s := &predictStream{
		CommonTokenStream: stream, ctx: ctx, shared: c, mode: mode,
		levels: bracketLevels(stream), from: stream.Index(),
		most: maxDeepAhead + countedTokens(stream)/deepAheadShare,
	}
	s.parser = gen.NewCypherParser(s)
	s.adopt(c.current.Load())
	return s.parser, s
}

// adopt makes the parser use t from its next prediction on.
func (s *predictStream) adopt(t *predictionTables) {
	s.tables = t
	s.parser.Interpreter = antlr.NewParserATNSimulator(s.parser, s.shared.atn, t.decisions, t.contexts)
	s.parser.Interpreter.SetPredictionMode(s.mode)
}

func (s *predictStream) check() {
	s.n++
	if s.n%contextStep != 0 {
		return
	}
	if err := s.ctx.Err(); err != nil {
		panic(parseAbort{err: err})
	}
	if s.n%predictionStep != 0 {
		return
	}
	s.shared.used(s.tables, predictionStep)
	if t := s.shared.current.Load(); t != s.tables {
		s.adopt(t)
	}
}

// done counts the operations since the last check.
func (s *predictStream) done() {
	if n := s.n % predictionStep; n > 0 {
		s.shared.used(s.tables, int64(n))
	}
}

// Consume checks the context and the tables, counts a token read deep ahead, then consumes
// the current token.
func (s *predictStream) Consume() {
	s.check()
	if len(s.levels) > 0 && int(s.levels[s.Index()]) > int(s.levels[s.from])+freeAheadLevels &&
		s.LA(1) != gen.CypherLexerDOLLAR { // see countedTokens
		s.ahead++
		if s.ahead > s.most {
			panic(parseAbort{err: tooComplex("nested brackets too complex: more than " + itoa(s.most) +
				" tokens to read ahead below " + itoa(freeAheadLevels) + " levels of them")})
		}
		// Such a token can take most of a millisecond, too long to wait for the next check.
		if err := s.ctx.Err(); err != nil {
			panic(parseAbort{err: err})
		}
	}
	s.CommonTokenStream.Consume()
}

// Seek checks the context and the tables, then moves the cursor to index.
func (s *predictStream) Seek(index int) {
	s.check()
	s.CommonTokenStream.Seek(index)
	s.from = s.Index()
}
