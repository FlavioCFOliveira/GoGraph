package cypher

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/planseam"
)

// instants are the two clocks of a statement that stand still (rmp #4274).
type instants struct {
	stmt time.Time // when the statement started
	// tx is when its transaction began: an explicit one at BEGIN, a batch of CALL { … } IN
	// TRANSACTIONS when the batch started, and an autocommit statement with the statement.
	tx time.Time
}

// startOf returns the instants of an autocommit statement that starts now.
func startOf() instants {
	now := time.Now()
	return instants{now, now}
}

// in returns the instants of a statement of a transaction that began at tx, the zero time for a
// statement that is its own transaction.
func (i instants) in(tx time.Time) instants {
	if !tx.IsZero() {
		i.tx = tx
	}
	return i
}

// nowAwareRegistry wraps an [expr.FunctionRegistry] and gives the functions that read the clock
// the instants of one statement, so that all its rows see the same ones, and not the
// process-global statementNow in [funcs]: date(), time(), localtime(), datetime(),
// localdatetime() and timestamp(), with their .statement and .transaction forms, with and
// without a time zone. X.realtime() is left to the underlying registry, as is every function
// that reads no clock.
//
// A nowAwareRegistry is constructed once for each execution of a statement and never shared
// between two, so its instants do not change.
//
// Because it has exactly one statement's lifetime, it also hosts that
// statement's call-site table (rmp #2891): the evaluator memoises, per
// [ast.FunctionInvocation], the resolved function and — for a statement-constant
// call such as date($ref) — its value (see cypher/expr/callsite.go). The table
// is bounded by [maxStatementCallSites].
//
// # Concurrency
//
// Safe for concurrent use by the goroutines evaluating one statement (the
// parallel scan tier shares it): delegate, now and foldsBuiltins are written
// only by the constructor or [nowAwareRegistry.bind], before the statement's
// plan is built, and the call-site table is a [sync.Map] with an atomic bound.
type nowAwareRegistry struct {
	delegate expr.FunctionRegistry
	now      time.Time // of the statement, in UTC
	tx       time.Time // of its transaction, in UTC
	// foldsBuiltins reports that delegate resolves the openCypher built-ins
	// ([funcs.DefaultRegistry], optionally behind the engine's graph-aware
	// overlay), the precondition for folding a call's value.
	foldsBuiltins bool
	sites         sync.Map // *ast.FunctionInvocation -> evaluator-owned memo
	nSites        atomic.Int32
}

// maxStatementCallSites bounds one statement's call-site table. A statement's
// call sites are the FunctionInvocation nodes of its plan, so the bound is
// reached only by a pathological query; past it the remaining sites are
// evaluated unmemoised, exactly as before the table existed.
const maxStatementCallSites = 1024

// LoadCallSite implements the evaluator's call-site host capability.
func (r *nowAwareRegistry) LoadCallSite(key *ast.FunctionInvocation) (any, bool) {
	return r.sites.Load(key)
}

// StoreCallSite implements the evaluator's call-site host capability: it keeps
// the first site stored for key and returns it, or returns nil once the table
// holds [maxStatementCallSites] entries.
func (r *nowAwareRegistry) StoreCallSite(key *ast.FunctionInvocation, site any) any {
	if r.nSites.Add(1) > maxStatementCallSites {
		r.nSites.Add(-1)
		return nil
	}
	actual, loaded := r.sites.LoadOrStore(key, site)
	if loaded {
		r.nSites.Add(-1)
	}
	return actual
}

// FoldsStatementConstants implements the evaluator's call-site host capability.
func (r *nowAwareRegistry) FoldsStatementConstants() bool { return r.foldsBuiltins }

// resolvesBuiltins reports whether reg is [funcs.DefaultRegistry], directly or
// behind the engine's [graphAwareRegistry] overlay, whose overrides (startNode,
// endNode) are not statement-constant functions.
func resolvesBuiltins(reg expr.FunctionRegistry) bool {
	if ga, ok := reg.(*graphAwareRegistry); ok {
		reg = ga.delegate
	}
	fr, ok := reg.(*funcs.Registry)
	return ok && fr == funcs.DefaultRegistry
}

// newNowAwareRegistry wraps delegate for an autocommit statement that started at t.
func newNowAwareRegistry(delegate expr.FunctionRegistry, t time.Time) expr.FunctionRegistry {
	return newClockRegistry(delegate, instants{t, t})
}

// newClockRegistry wraps delegate for the statement of at.
func newClockRegistry(delegate expr.FunctionRegistry, at instants) expr.FunctionRegistry {
	return &nowAwareRegistry{delegate: delegate, now: at.stmt.UTC(), tx: at.tx.UTC(), foldsBuiltins: resolvesBuiltins(delegate)}
}

// bind is [newClockRegistry] for a wrapper that already has storage — the one
// carried inline by each write mutator adapter (rmp #2339), so an autocommit
// write freezes its "now" without a malloc for the two words that hold it.
//
// The returned registry aliases r, so a caller must not bind the same wrapper
// twice while a statement built on it is still running. The write path binds
// once per statement, before the plan is built. bind empties the call-site
// table, so a wrapper re-bound for a later statement never serves the previous
// statement's memo.
func (r *nowAwareRegistry) bind(delegate expr.FunctionRegistry, at instants) expr.FunctionRegistry {
	r.delegate, r.now, r.tx = delegate, at.stmt.UTC(), at.tx.UTC()
	r.foldsBuiltins = resolvesBuiltins(delegate)
	// Guarded so a first bind — the common case, on a freshly allocated adapter —
	// does not initialise the empty map: Clear would allocate its root node.
	if r.nSites.Load() != 0 {
		r.sites.Clear()
		r.nSites.Store(0)
	}
	return r
}

// forget takes everything of the statement out of r, for an owner that keeps r for a later one
// ([readTree.idle]): the call-site table holds values computed from the parameters.
func (r *nowAwareRegistry) forget() {
	r.delegate, r.foldsBuiltins = nil, false
	if r.nSites.Load() != 0 {
		r.sites.Clear()
		r.nSites.Store(0)
	}
}

// ResolveBuiltin implements the evaluator's capability to call a built-in function the
// host replaces.
func (r *nowAwareRegistry) ResolveBuiltin(name string) (expr.BuiltinFn, bool) {
	return funcs.DefaultRegistry.Resolve(name)
}

// clockOf gives a function that reads the clock the instants of a statement (package funcs).
var clockOf = planseam.BindClock[func(name string, statement, transaction time.Time) (expr.BuiltinFn, bool)]()

// Resolve implements [expr.FunctionRegistry]. A function that depends on the current instant
// answers with r.now, and its .transaction form with r.tx. Every other function is that of the
// underlying registry, X.realtime included, which reads the clock at each call.
func (r *nowAwareRegistry) Resolve(name string) (expr.BuiltinFn, bool) {
	fn, ok := r.delegate.Resolve(name)
	if !ok {
		return nil, false
	}
	if !r.foldsBuiltins && replacesBuiltin(name, fn) {
		return fn, true // the host's date is not the current instant (rmp #3883)
	}
	if stopped, ok := clockOf(name, r.now, r.tx); ok {
		return stopped, true
	}
	return fn, true
}
