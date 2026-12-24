package expr

// regexcache.go — bounded, concurrency-safe cache of compiled Cypher `=~`
// patterns (improvement I6).
//
// The Cypher regex operator `=~` previously called regexp.MatchString for
// every evaluated row, recompiling the same pattern once per row. Over a
// large scan with a constant pattern (e.g. WHERE x =~ $p) this wasted CPU on
// redundant compilation. This cache compiles a given pattern at most once and
// reuses the resulting *regexp.Regexp on subsequent rows.
//
// Semantics are identical to compiling fresh on every call: a valid pattern
// matches exactly as regexp.MatchString would, and a pattern that fails to
// compile is recorded with its error, which the caller raises. Compile failures are
// cached as well, so a repeatedly evaluated invalid (possibly hostile) pattern is not
// recompiled either.
//
// # Boundedness
//
// The cache is keyed by the pattern string, which can originate from untrusted
// query parameters. An unbounded cache would therefore be a memory-exhaustion
// vector. The cache enforces fixed upper bounds on its entries (regexCacheCapacity) and
// their memory (regexCacheBytes), and evicts in FIFO order once full. The size of one
// pattern is bounded too ([DefaultMaxRegexSize]), and a match that can take more than
// some milliseconds ends with the context of its statement (rmp #3988).
//
// # Concurrency
//
// The cache is safe for concurrent use by multiple goroutines. All access to
// the underlying map and the eviction queue is guarded by a single sync.Mutex.
// The critical section only performs map and slice operations (no compilation
// or matching), so contention is minimal; compiled regexps are immutable and
// regexp.Regexp.MatchString is itself safe for concurrent use, so matching
// happens outside the lock.

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"regexp/syntax"
	"sync"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// Utilisation gauges of the regex cache (rmp #2201): the number of cached
// patterns and the bound. Published whenever a miss stores a pattern; the shared
// cache is process-wide, so the gauges describe it exactly.
const (
	metricRegexCacheSize     = "cypher.expr.regex_cache.size"
	metricRegexCacheCapacity = "cypher.expr.regex_cache.capacity"
	metricRegexCacheBytes    = "cypher.expr.regex_cache.bytes"
)

// anchorRegexMatch wraps a user-supplied openCypher `=~` pattern so that, once
// compiled and matched with Go's regexp package, it behaves as an anchored
// full-string match equivalent to Java java.util.regex.Matcher.matches() —
// the openCypher contract for `=~` — rather than Go's default unanchored
// substring search.
//
//   - \A / \z anchor the absolute start and end of the subject text. \z is used
//     instead of the line anchor $ so a trailing newline does NOT satisfy the
//     match, matching Java matches() semantics (and unlike $, which can match
//     before a final \n under the multiline flag).
//   - The non-capturing group (?:…) binds any top-level alternation in the user
//     pattern to both anchors: pattern `a|b` becomes `\A(?:a|b)\z`, not the
//     unsafe `\Aa|b\z` (which parses as `(\Aa)|(b\z)` and would match a mere
//     prefix or suffix — a correctness and security hazard for predicates such
//     as `role =~ 'admin'`).
//
// Inline flags at the head of the user pattern (for example (?i) for
// case-insensitivity) remain in scope inside the group.
func anchorRegexMatch(pattern string) string {
	return `\A(?:` + pattern + `)\z`
}

// The size of a pattern is that of its compiled program, in instructions, which a short
// text can multiply: `(a{100}){10}` has 1,000. A step of a match visits every instruction
// that is active, so size times subject bounds the time, and size alone the memory.
const (
	// DefaultMaxRegexSize is the largest pattern an engine accepts by default: about
	// 2,000 words of ten letters in one alternation.
	DefaultMaxRegexSize = 20_000
	// MaxRegexSizeCeiling is the largest limit an engine can set.
	MaxRegexSizeCeiling = 200_000

	// regexTextFactor bounds the text of a pattern, in bytes for each instruction of the
	// limit, so that a text which cannot be within it is not even parsed.
	regexTextFactor = 4
	// regexSizeBytes is the memory of one instruction while the pattern is compiled, and
	// regexKeptBytes what stays in the cache, both measured over literals, alternations
	// and repetitions.
	regexSizeBytes = 700
	regexKeptBytes = 150
	// regexMaxCaptures is the most groups a compiled pattern keeps. The state of a match
	// has a slot for each group in each instruction, so 4,000 groups took 512 MiB.
	regexMaxCaptures = 8
	// regexReaderWork is the work, instructions times bytes of the subject, from which a
	// match looks at the context: some milliseconds.
	regexReaderWork = 1 << 19
)

// ErrRegexTooLarge is the condition of a pattern of `=~` that is over the limit of the
// engine. The error is also an [*EvalError].
var ErrRegexTooLarge = errors.New("regular expression too large")

func errRegexTooLarge(limit int) error {
	return &EvalError{
		Msg:   fmt.Sprintf("ArgumentError: InvalidArgumentValue: the regular expression is larger than the limit of %d instructions", limit),
		cause: ErrRegexTooLarge,
	}
}

// regexLimiter is the optional [SubqueryEvaluator] capability that gives the size limit
// of the engine's patterns. It is unexported on purpose, as [callSiteHost] is.
type regexLimiter interface{ MaxRegexSize() int }

// maxRegexSize returns the size limit of the patterns of the evaluation.
func (st *evalCallState) maxRegexSize() int {
	if st != nil {
		if l, ok := st.sub.(regexLimiter); ok {
			return l.MaxRegexSize()
		}
	}
	return DefaultMaxRegexSize
}

// regexSize returns the size of the program re compiles to, or limit+1 when it is larger.
func regexSize(re *syntax.Regexp, limit int) int {
	n := 1
	if re.Op == syntax.OpConcat || re.Op == syntax.OpRepeat {
		n = 0 // no instruction of its own
	}
	for _, sub := range re.Sub {
		n += regexSize(sub, limit)
		if n > limit {
			return limit + 1
		}
	}
	switch re.Op {
	case syntax.OpLiteral:
		n = len(re.Rune)
	case syntax.OpCharClass:
		// `\pL` is one instruction of 1,300 runes.
		n += len(re.Rune) / 16
	case syntax.OpRepeat:
		times := max(re.Max, re.Min+1)
		if n > limit/times {
			return limit + 1
		}
		n *= times
	}
	return min(max(n, 1), limit+1)
}

// withoutCaptures replaces every group of re by what is inside it. Which text a group
// matched is never asked.
func withoutCaptures(re *syntax.Regexp) *syntax.Regexp {
	for re.Op == syntax.OpCapture {
		re = re.Sub[0]
	}
	for i, sub := range re.Sub {
		re.Sub[i] = withoutCaptures(sub)
	}
	return re
}

// compilePattern compiles pattern for a match of the whole subject ([anchorRegexMatch])
// and returns its size, unless that is above limit. The pattern is parsed on its own
// first: one that closes the group around it, as `a)|(b` does, is valid only once
// wrapped, and the error of an invalid one names what the user wrote. The memory of the
// compilation is charged to the evaluation st before it is taken.
func compilePattern(st *evalCallState, pattern string, limit int) (*regexp.Regexp, int, error) {
	if len(pattern) > regexTextFactor*limit {
		return nil, 0, errRegexTooLarge(limit)
	}
	if err := st.hold(regexSizeBytes*int64(len(pattern)), 0); err != nil {
		return nil, 0, err
	}
	tree, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil, 0, invalidRegex(err)
	}
	size := regexSize(tree, limit)
	if size > limit {
		return nil, 0, errRegexTooLarge(limit)
	}
	if extra := size - len(pattern); extra > 0 {
		if err := st.hold(regexSizeBytes*int64(extra), 0); err != nil {
			return nil, 0, err
		}
	}
	text := pattern
	if tree.MaxCap() > regexMaxCaptures {
		text = withoutCaptures(tree).String()
	}
	re, err := regexp.Compile(anchorRegexMatch(text))
	if err != nil {
		return nil, 0, invalidRegex(err)
	}
	return re, size, nil
}

func invalidRegex(err error) error {
	return &EvalError{Msg: "ArgumentError: InvalidArgumentValue: invalid regular expression: " + err.Error()}
}

// matchRegex evaluates `subject =~ pattern`.
func matchRegex(st *evalCallState, subject, pattern string) (Value, error) {
	re, size, err := regexCacheShared.compile(st, pattern, st.maxRegexSize())
	if err != nil {
		return nil, err
	}
	if st == nil || len(subject) < regexReaderWork/size {
		return BoolValue(re.MatchString(subject)), nil
	}
	// A counter of its own: regexp would move that of every evaluation to the heap.
	r := &regexReader{w: NewWork(st.work.ctx), text: subject, size: size}
	matched := re.MatchReader(r)
	if err := r.w.Err(); err != nil {
		return nil, err
	}
	return BoolValue(matched), nil
}

// regexReader gives a match the runes of text, and the end of it once w stops: the
// package regexp has no other way to end a match.
type regexReader struct {
	w    *Work
	text string
	pos  int
	size int
}

// ReadRune implements [io.RuneReader].
func (r *regexReader) ReadRune() (char rune, width int, err error) {
	if r.pos >= len(r.text) || r.w.Stopped(r.size) {
		return 0, 0, io.EOF
	}
	char, width = utf8.DecodeRuneInString(r.text[r.pos:])
	r.pos += width
	return char, width, nil
}

// regexCacheCapacity is the maximum number of distinct compiled patterns the
// shared cache retains. Patterns beyond this bound trigger FIFO eviction. The
// value is a deliberate trade-off: large enough to absorb the realistic set of
// distinct patterns in a workload, small enough to cap memory under adversarial
// pattern churn.
const regexCacheCapacity = 1024

// regexCacheBytes bounds the memory of the cached patterns: 1,024 of the largest would
// hold gigabytes. A pattern larger than this is cached alone.
const regexCacheBytes = 32 << 20

// regexEntry is the cached outcome of compiling one pattern: either a non-nil
// compiled regexp (err == nil) or a nil regexp together with the compile error
// (err != nil). Exactly one of the two states holds.
type regexEntry struct {
	re   *regexp.Regexp
	size int // of re, in instructions
	err  error
}

// bytes estimates the memory of the entry of pattern.
func (e *regexEntry) bytes(pattern string) int64 {
	return int64(len(pattern)) + regexKeptBytes*int64(e.size)
}

// regexCache is a bounded, concurrency-safe FIFO cache mapping pattern strings
// to their compile outcome. The zero value is not usable; construct with
// newRegexCache.
type regexCache struct {
	entries map[string]regexEntry
	// order records insertion order of the keys currently held in entries,
	// used to pick the eviction victim (oldest first).
	order    []string
	bytes    int64 // the sum of [regexEntry.bytes], at most maxBytes but for one entry
	maxBytes int64
	capacity int
	compiles int // the compilations so far, for tests
	mu       sync.Mutex
}

// newRegexCache builds a bounded FIFO regex cache with the given capacity.
// A capacity <= 0 is clamped to 1 so the cache always holds at least one entry.
func newRegexCache(capacity int) *regexCache {
	if capacity <= 0 {
		capacity = 1
	}
	return &regexCache{
		entries:  make(map[string]regexEntry, capacity),
		order:    make([]string, 0, capacity),
		capacity: capacity,
		maxBytes: regexCacheBytes,
	}
}

// compile returns the compiled regexp for pattern and its size, or the error of an invalid
// pattern or one above limit. On a cache hit it returns the stored outcome without
// recompiling; on a miss it compiles once and stores the outcome, evicting the oldest
// entries while the cache is over its count or its bytes. The returned *regexp.Regexp
// (when err == nil) is immutable and safe to use concurrently.
//
// The outcome of a pattern over the limit, or over the memory of the statement, is not
// stored: it depends on the caller, and costs no compilation.
func (c *regexCache) compile(st *evalCallState, pattern string, limit int) (*regexp.Regexp, int, error) {
	c.mu.Lock()
	e, ok := c.entries[pattern]
	c.mu.Unlock()
	if ok {
		if e.size > limit {
			return nil, 0, errRegexTooLarge(limit)
		}
		return e.re, e.size, e.err
	}

	// Compile outside the lock: compilation is comparatively expensive and
	// pure, so we never hold the mutex across it. A concurrent compile of the
	// same pattern is possible but harmless — both produce equal outcomes and
	// the store below is idempotent.
	re, size, err := compilePattern(st, pattern, limit)
	var invalid *EvalError
	if err != nil && (!errors.As(err, &invalid) || errors.Is(err, ErrRegexTooLarge)) {
		return nil, 0, err
	}
	e = regexEntry{re: re, size: size, err: err}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.compiles++
	// Re-check: another goroutine may have stored this pattern meanwhile.
	if e, ok := c.entries[pattern]; ok {
		return e.re, e.size, e.err
	}
	c.bytes += e.bytes(pattern)
	for len(c.order) > 0 && (len(c.order) >= c.capacity || c.bytes > c.maxBytes) {
		victim := c.order[0]
		c.order = c.order[1:]
		old := c.entries[victim]
		c.bytes -= old.bytes(victim)
		delete(c.entries, victim)
	}
	c.entries[pattern] = e
	// Utilisation (rmp #2201), published on the miss path only: a hit never
	// changes the size. The gauge write runs under c.mu, which is a leaf: the
	// metrics backend takes no lock of this package.
	metrics.SetGauge(metricRegexCacheSize, float64(len(c.entries)))
	metrics.SetGauge(metricRegexCacheCapacity, float64(c.capacity))
	metrics.SetGauge(metricRegexCacheBytes, float64(c.bytes))
	c.order = append(c.order, pattern)
	return re, size, err
}

// len reports the number of entries currently held. Intended for tests
// asserting the boundedness invariant; safe for concurrent use.
func (c *regexCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// regexCacheShared is the process-wide cache used by the expression evaluator.
// It is keyed by the pattern the user wrote and holds it anchored. It is safe for
// concurrent use; see the type documentation for the contract.
var regexCacheShared = newRegexCache(regexCacheCapacity)
