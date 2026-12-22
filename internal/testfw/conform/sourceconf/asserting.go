package sourceconf

import (
	"context"
	"fmt"
	"iter"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// AssertingSource wraps a search.AdjacencySource: it records protocol misuse,
// counts reads and can cancel a context after a number of arcs. It is itself
// an AdjacencySource and delegates every call, so the wrapped source's answers
// are unchanged.
//
// An AssertingSource is owned by one goroutine and is not safe for concurrent
// use, like the source it wraps.
type AssertingSource[W any] struct {
	src search.AdjacencySource[W]

	outCalls, inCalls, hasCalls int
	arcs                        int
	open                        bool
	gen                         uint64 // generation of the newest Out or In call
	misuse                      []string

	cancelAt int
	cancel   context.CancelFunc
}

// Asserting returns the asserting wrapper of src.
func Asserting[W any](src search.AdjacencySource[W]) *AssertingSource[W] {
	return &AssertingSource[W]{src: src}
}

var _ search.AdjacencySource[int64] = (*AssertingSource[int64])(nil)

// Has delegates to the wrapped source and counts the call.
func (a *AssertingSource[W]) Has(ctx context.Context, node graph.NodeID) (bool, error) {
	a.hasCalls++
	return a.src.Has(ctx, node)
}

// Out delegates to the wrapped source and counts the call; ranging the
// returned sequence counts the arcs it yields.
func (a *AssertingSource[W]) Out(ctx context.Context, node graph.NodeID) iter.Seq[search.Arc[W]] {
	a.outCalls++
	return a.wrap("Out", node, a.src.Out(ctx, node))
}

// In delegates to the wrapped source and counts the call; ranging the
// returned sequence counts the arcs it yields.
func (a *AssertingSource[W]) In(ctx context.Context, node graph.NodeID) iter.Seq[search.Arc[W]] {
	a.inCalls++
	return a.wrap("In", node, a.src.In(ctx, node))
}

// Err delegates to the wrapped source.
func (a *AssertingSource[W]) Err() error { return a.src.Err() }

// wrap returns seq, recording misuse and counting arcs as it is ranged.
func (a *AssertingSource[W]) wrap(op string, node graph.NodeID, seq iter.Seq[search.Arc[W]]) iter.Seq[search.Arc[W]] {
	if a.open {
		a.misuse = append(a.misuse, fmt.Sprintf("%s(%d) started while an iteration is open", op, node))
	}
	a.gen++
	gen := a.gen
	return func(yield func(search.Arc[W]) bool) {
		if gen != a.gen {
			a.misuse = append(a.misuse, fmt.Sprintf("stale %s(%d) sequence ranged after a newer Out or In call", op, node))
		}
		nested := a.open
		a.open = true
		defer func() {
			if !nested {
				a.open = false
			}
		}()
		for arc := range seq {
			a.arcs++
			if a.cancel != nil && a.arcs == a.cancelAt {
				a.cancel()
			}
			if !yield(arc) {
				return
			}
		}
	}
}

// CancelAfter makes the wrapper call cancel once k arcs (counted from the
// wrapper's creation) have been yielded; k must be positive.
func (a *AssertingSource[W]) CancelAfter(k int, cancel context.CancelFunc) {
	a.cancelAt, a.cancel = k, cancel
}

// Counts returns the number of Out, In and Has calls and of arcs yielded.
func (a *AssertingSource[W]) Counts() (out, in, has, arcs int) {
	return a.outCalls, a.inCalls, a.hasCalls, a.arcs
}

// Misuse returns the protocol violations recorded so far, in call order.
func (a *AssertingSource[W]) Misuse() []string { return a.misuse }
