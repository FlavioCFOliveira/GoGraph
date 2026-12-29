package expr

// work.go — work an evaluation does on values of unbounded size, counted so that a
// context which ends is noticed soon whatever shape the work has (rmp #3987).
//
// A loop that looks at its context each n iterations is late when an iteration is long:
// `[x IN range(1, 4095) WHERE x IN list]` never completed the 4,096 iterations between
// two looks. The unit here is one element visited, or 16 bytes of a string read, by any
// loop, nested ones included.

import (
	"context"
	"errors"
	"sort"
)

// workPerCheck is the work between two looks at the context: well below a millisecond.
const workPerCheck = 1 << 14

// Work counts what an operation does for a statement and ends it when the context of the
// statement does. Its functions are written for loops and comparators that have no error
// to return: once the context is done, every call says so, and the caller asks
// [Work.Err] at the end. A nil *Work never ends.
//
// A Work is not safe for concurrent use.
type Work struct {
	ctx  context.Context //nolint:containedctx // the statement's, for one operation of it
	done int
	err  error
}

// NewWork returns the counter of an operation under ctx.
func NewWork(ctx context.Context) *Work { return &Work{ctx: ctx} }

// Stopped records n units of work and reports whether the context has ended.
func (w *Work) Stopped(n int) bool {
	if w == nil {
		return false
	}
	w.done += n
	if w.done >= workPerCheck {
		w.done = 0
		if w.err == nil && w.ctx != nil {
			w.err = w.ctx.Err()
		}
	}
	return w.err != nil
}

// Err returns the error of the context, once [Work.Stopped] has seen it.
func (w *Work) Err() error {
	if w == nil {
		return nil
	}
	return w.err
}

// spend records n units of work and returns the error of the context once it is done.
func (st *evalCallState) spend(n int) error {
	if st == nil || !st.work.Stopped(n) {
		return nil
	}
	return st.work.err
}

// worker returns the counter of the evaluation, nil on the bare [Eval] path.
func (st *evalCallState) worker() *Work {
	if st == nil {
		return nil
	}
	return &st.work
}

// stringWork is the work of reading n bytes of strings.
func stringWork(n int) int { return n / 16 }

// IsNested reports whether v is a list or a map with something in it: a value an operator
// cannot read in a fixed time.
func IsNested(v Value) bool {
	switch x := v.(type) {
	case ListValue:
		return len(x) > 0
	case MapValue:
		return len(x) > 0
	}
	return false
}

// equal is a.Equal(b), ended by the context of the statement.
func (st *evalCallState) equal(a, b Value) (Value, error) {
	switch x := a.(type) {
	case ListValue, MapValue:
		w := st.worker()
		v := equalValues(w, a, b)
		return v, w.Err()
	case StringValue:
		if len(x) >= evalLargeString {
			if err := st.spend(stringWork(len(x))); err != nil {
				return nil, err
			}
		}
	}
	return a.Equal(b), nil
}

// equalValues is a.Equal(b). The result means nothing once w has stopped.
func equalValues(w *Work, a, b Value) Value {
	switch x := a.(type) {
	case ListValue:
		return equalLists(w, x, b)
	case MapValue:
		return equalMaps(w, x, b)
	}
	return a.Equal(b)
}

// CompareWork is [Compare], ended by w. The result means nothing once w has stopped.
func CompareWork(w *Work, a, b Value) int {
	switch x := a.(type) {
	case ListValue:
		if y, ok := b.(ListValue); ok {
			return compareList(w, x, y)
		}
	case MapValue:
		if y, ok := b.(MapValue); ok {
			return compareMap(w, x, y)
		}
	}
	return Compare(a, b)
}

// errTooManyNodes ends the count of [admit].
var errTooManyNodes = errors.New("too many nodes")

// NestedElements counts the elements inside the values of a list that is being
// collected, for operators that collect one value for each row. The same list collected
// from a million rows is one list in memory and a million for whatever reads the result.
// The zero value has counted nothing.
type NestedElements int

// nestedPerItem is how many elements, on average, the values of a collected list may
// hold when it has as many as it may have.
const nestedPerItem = 10

// Exceed counts the elements of v and reports whether there are more than ten times
// maxItems, the most values the list may have; 0 is no limit.
func (n *NestedElements) Exceed(v Value, maxItems int) bool {
	if maxItems <= 0 || !IsNested(v) {
		return false
	}
	limit := nestedPerItem*maxItems - int(*n)
	nodes, _ := countNodes(nil, v, limit, 0)
	*n += NestedElements(min(nodes, limit+1))
	return nodes > limit
}

// countNodes adds the values v holds to n, and returns an error above limit nodes or
// [MaxValueDepth] levels, or when w stops.
func countNodes(w *Work, v Value, limit, depth int) (int, error) {
	n := 1
	if !IsNested(v) {
		return n, nil
	}
	if depth > MaxValueDepth {
		return limit + 1, errTooManyNodes
	}
	add := func(e Value) error {
		if !IsNested(e) {
			n++
		} else {
			m, err := countNodes(w, e, limit-n, depth+1)
			n += m
			if err != nil {
				return err
			}
		}
		if n > limit {
			return errTooManyNodes
		}
		return nil
	}
	switch x := v.(type) {
	case ListValue:
		if w.Stopped(len(x)) {
			return n, w.err
		}
		for _, e := range x {
			if err := add(e); err != nil {
				return n, err
			}
		}
	case MapValue:
		if w.Stopped(len(x)) {
			return n, w.err
		}
		for _, e := range x {
			if err := add(e); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}

// admit checks v, which is about to become an element of a new list or map. A value that
// is not itself a list or map costs nothing.
//
// Clauses can nest a list in itself, `WITH [a, a] AS a`, which doubles what a reader of
// the value visits for a few bytes of memory, so the size of a value is checked where it
// is put together: the work of any function over it is then bounded, and in proportion
// to the work of building it.
func (st *evalCallState) admit(v Value) error {
	if !IsNested(v) {
		return nil
	}
	_, err := countNodes(st.worker(), v, maxDepthProbeVisits, 1)
	if errors.Is(err, errTooManyNodes) {
		return errValueTooDeep()
	}
	return err
}

// admitAll is [evalCallState.admit] for every element of l.
func (st *evalCallState) admitAll(l ListValue) error {
	for _, v := range l {
		if err := st.admit(v); err != nil {
			return err
		}
	}
	return nil
}

// sortList is the function sort() over l, ended by the context of the statement.
func (st *evalCallState) sortList(l ListValue) (Value, error) {
	result := make(ListValue, len(l))
	copy(result, l)
	// A counter of its own: a closure would move that of every evaluation to the heap.
	w := NewWork(st.work.ctx)
	sort.SliceStable(result, func(i, j int) bool {
		// A comparison and the move it causes.
		return !w.Stopped(2) && CompareWork(w, result[i], result[j]) < 0
	})
	if err := w.Err(); err != nil {
		return nil, err
	}
	return result, nil
}
