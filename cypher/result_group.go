package cypher

// result_group.go — detecting materialised results that nobody closed (rmp #4204).
//
// A finalizer of its own for each result took a lock of the whole process twice for each
// statement. A materialised result holds no snapshot and no operators: its tree is closed before
// it is returned. It holds its share of the memory that all results of the engine may take
// ([globalMemBudget]), and it must be counted when its caller drops it. Both can be done for many
// results at once: up to [resultGroupSize] small ones share a [resultGroup], which has the one
// finalizer. A group that takes no more results is unreachable once all its results are, and then
// gives back what those not closed still held.
//
// So the share of a dropped result comes back only when the others of its group are gone too.
// That is bounded: a result with a larger share than [resultGroupShare] keeps a finalizer of its
// own, and so does one with more than 1/[resultGroupPart] of the budget, and a streamed one,
// which holds a snapshot.

import (
	"runtime"
	"sync"
	"sync/atomic"

	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

const (
	resultGroupSize  = 64
	resultGroupShare = 64 << 10
	// resultGroupPart is the part of the budget that a share in a group takes at most: one open
	// result then holds back less than a sixteenth of it for the others of its group.
	resultGroupPart = 1024
)

// resultGroup is what the results of a group that are not closed hold together. It is safe for
// concurrent use: its results belong to different callers.
type resultGroup struct {
	budget *globalMemBudget // nil for no limit
	open   atomic.Int64     // results not closed
	bytes  atomic.Int64     // their shares
}

// resultGroups gives an engine the groups for its results. The zero value is ready, and it is
// safe for concurrent use.
type resultGroups struct{ pool sync.Pool }

// openGroup is a group that takes more results. The pool keeps it from being collected until it is
// full, or until the pool drops it, which two garbage collections without a use do. A weak pointer
// would not keep it, but to follow one waits for the end of a running collection: every statement
// of the engine stood still for as long as the marking took.
type openGroup struct {
	group *resultGroup
	used  int
}

// join puts a result with a share of bytes, charged to budget already, into a group.
func (gs *resultGroups) join(budget *globalMemBudget, bytes int64) *resultGroup {
	o, _ := gs.pool.Get().(*openGroup) // the caller's alone until Put
	if o == nil {
		o = new(openGroup)
	}
	if o.group == nil {
		o.group, o.used = &resultGroup{budget: budget}, 0
		runtime.SetFinalizer(o.group, (*resultGroup).dropped)
	}
	g := o.group
	g.open.Add(1)
	g.bytes.Add(bytes)
	o.used++
	if o.used == resultGroupSize {
		o.group = nil // only its results keep it now
	}
	gs.pool.Put(o)
	return g
}

// leave takes a closed result with a share of bytes out of g.
func (g *resultGroup) leave(bytes int64) {
	g.open.Add(-1)
	g.bytes.Add(-bytes)
	g.budget.release(bytes)
	runtime.KeepAlive(g) // the finalizer must not see the counts before these lines
}

// dropped is the finalizer of g: the results still open were dropped by their callers.
func (g *resultGroup) dropped() {
	if n := g.open.Load(); n > 0 {
		cmetrics.IncCounter("cypher.result.leaked", uint64(n))
	}
	g.budget.release(g.bytes.Load())
}

// groupShare returns the largest share of budget that a result in a group may have.
func groupShare(budget *globalMemBudget) int64 {
	if budget == nil || budget.limit <= 0 {
		return resultGroupShare
	}
	return min(resultGroupShare, budget.limit/resultGroupPart)
}

// guard arranges that r is counted and gives back what it holds when its caller drops it. It
// comes last in the making of r: what r holds does not grow afterwards.
func (r *Result) guard(e *Engine) {
	if r.life == nil && e != nil && r.globalCharged <= groupShare(r.globalMem) {
		r.group = e.results.join(r.globalMem, r.globalCharged)
		return
	}
	r.finalized = true
	runtime.SetFinalizer(r, finalizeResult)
}

// endRun closes the operator tree of a materialised result, whose rows are all read. The error
// is that of [Result.Close].
func (r *Result) endRun() { r.treeErr = r.rs.Close() }
