package expr

// evalmem.go — the memory one evaluation holds, charged to its statement (rmp #3986).
//
// An expression can build strings, lists and maps far larger than its row before any
// operator sees them: `size(split(s, ','))` keeps nothing, and holds a list of every part
// while it runs. The evaluation counts what it builds ([HeapSize]) and, from evalHoldFree
// on, draws it from the statement ([memtrack]) before it allocates it. A row of small
// values pays an addition for each value it builds and reads no shared state.
//
// What an evaluation holds is an estimate from above: a value it drops still counts until
// the loop that dropped it goes on ([evalCallState.settle]). When the evaluation ends,
// everything is returned: an operator that keeps the result charges it.

import (
	"context"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

const (
	// evalHoldFree is what an evaluation holds without telling the statement, as
	// [memtrack.LocalSlack] is for an operator.
	evalHoldFree = 256 << 10
	// evalSlotBytes is a list element: its slot, and the box of a small value.
	evalSlotBytes = valueSlotBytes + 8
	// evalLargeString is the length from which the result of a function over a string is
	// charged. A shorter one costs less than the check.
	evalLargeString = 4 << 10
)

// memoryOpener is the optional [SubqueryEvaluator] capability that gives an evaluation
// the memory account of its statement. OpenMemory returns the statement to charge, nil
// when nothing bounds it, and a function the evaluation calls when it ends.
//
// The interface is unexported on purpose, as [callSiteHost] is.
type memoryOpener interface {
	OpenMemory(ctx context.Context) (st *memtrack.Stmt, done func(), err error)
}

// evalMemory is what one evaluation holds and, once that is worth an account, the
// account. The zero value has drawn nothing.
type evalMemory struct {
	held  int64 // bytes
	drawn *evalAccount
}

type evalAccount struct {
	local memtrack.Local
	done  func()
}

// hold records that the evaluation is about to build bytes, and slots list elements
// besides, and returns the error of a statement that may not have them.
func (st *evalCallState) hold(bytes, slots int64) error {
	if st == nil {
		return nil
	}
	st.mem.held += bytes + slots*evalSlotBytes
	if st.mem.held <= evalHoldFree {
		return nil
	}
	return st.draw()
}

// draw makes the account cover what the evaluation holds. The account keeps its highest
// value until the evaluation ends.
func (st *evalCallState) draw() error {
	if st.mem.drawn == nil {
		a := &evalAccount{done: func() {}}
		if opener, ok := st.sub.(memoryOpener); ok {
			stmt, done, err := opener.OpenMemory(st.work.ctx)
			if err != nil {
				return err
			}
			a.done = done
			a.local.Bind(stmt)
		}
		st.mem.drawn = a
	}
	a := st.mem.drawn
	return a.local.Grow(st.mem.held - a.local.Used())
}

// release returns what the evaluation drew.
func (st *evalCallState) release() {
	if a := st.mem.drawn; a != nil {
		a.local.Close()
		a.done()
	}
}

// holding returns what the evaluation holds, for a later [evalCallState.settle].
func (st *evalCallState) holding() int64 {
	if st == nil {
		return 0
	}
	return st.mem.held
}

// settle records that, of all the evaluation built since before, only v remains, which a
// loop keeps. It returns the error of a statement that may not have it.
//
// What v holds may be older than before, so it counts for no more than was built since.
// That bounds the walk over v by the work of building it, too. A list or map is not walked
// before the evaluation draws on the statement, as nothing depends on the number yet, nor
// when the values it holds are all that can have been dropped, a quarter of it at most.
func (st *evalCallState) settle(before int64, v Value) error {
	if st == nil {
		return nil
	}
	var own int64 // what v takes without the values it holds
	switch x := v.(type) {
	case IntegerValue:
		own = heapBehind(x, math.MaxInt64)
	case StringValue:
		own = stringBytes(len(x))
	case ListValue:
		return st.settleHolder(before, v, listBytes(cap(x)))
	case MapValue:
		return st.settleHolder(before, v, mapBytes(len(x)))
	case NodeValue, RelationshipValue, PathValue:
		return st.settleHolder(before, v, nodeBytes)
	default:
		own = heapBehind(v, math.MaxInt64)
	}
	st.mem.held = before + own
	if st.mem.held <= evalHoldFree {
		return nil
	}
	return st.draw()
}

// settleHolder is [evalCallState.settle] for a value that holds others and takes own bytes
// without them.
func (st *evalCallState) settleHolder(before int64, v Value, own int64) error {
	built := st.mem.held - before
	if built > own+own/4 && st.mem.held > evalHoldFree {
		st.mem.held = before + min(built, heapBehind(v, built))
	}
	return nil
}

// drop records that nothing remains of what the evaluation built since before.
func (st *evalCallState) drop(before int64) {
	if st != nil {
		st.mem.held = before
	}
}

// settleAccumulator is [evalCallState.settle] for the accumulator v of a reduce, which had
// size when it was last settled; it returns the size for the next call. Each step may add
// little to much, so v is walked only when the steps since have built a quarter of size:
// the walks then cost no more than the building.
func (st *evalCallState) settleAccumulator(before, size int64, v Value) (int64, error) {
	switch v.(type) {
	case IntegerValue, FloatValue:
		st.drop(before)
		return 0, nil
	case ListValue, MapValue:
		if st.holding()-before <= size+size/4 {
			return size, nil
		}
	}
	err := st.settle(before, v)
	return st.holding() - before, err
}

// holdNew records the value v that the evaluation was given for its own, and passes v and
// err on.
func (st *evalCallState) holdNew(v Value, err error) (Value, error) {
	if err != nil || st == nil {
		return v, err
	}
	if err := st.hold(heapBehind(v, math.MaxInt64), 0); err != nil {
		return nil, err
	}
	return v, nil
}

// holdLazy is [evalCallState.hold] for [resolveLazyNodes], which has no error to return: a
// refusal ends the work of the evaluation. A [NodeBuilder] accounts for itself.
func (st *evalCallState) holdLazy(node Value, bytes int64) {
	var err error
	if st != nil && st.nodes != nil {
		err = st.nodes.Hold(node, bytes)
	} else {
		err = st.hold(bytes, 0)
	}
	if err != nil && st.work.err == nil {
		st.work.err = err
	}
}

// holdMap records that the evaluation is about to build a map of n entries.
func (st *evalCallState) holdMap(n int) error {
	return st.hold(mapBytes(n)+(evalSlotBytes-valueSlotBytes)*int64(n), 0)
}

// holdResult records the result v of a built-in function, unless [functionBuilds] or the
// function that made it did. element says that v may be an element of the argument. Maps,
// nodes and relationships are not here: the functions return those they were given.
func (st *evalCallState) holdResult(v Value, element bool) error {
	switch x := v.(type) {
	case IntegerValue, BoolValue, FloatValue, MapValue, RelationshipValue, PathValue:
		return nil
	case StringValue:
		if element || len(x) >= evalLargeString {
			return nil
		}
		return st.hold(stringBytes(len(x)), 0)
	case ListValue:
		return st.hold(listHeaderBytes, 0)
	case NodeValue:
		return st.hold(nodeBehind(&x, math.MaxInt64), 0) // startNode() and endNode() build it
	}
	if element {
		return nil
	}
	return st.hold(heapBehind(v, math.MaxInt64), 0)
}

// functionBuilds returns what the built-in function name allocates over args, its result
// and its working copy: bytes of strings, and list elements. It is 0 for a function that
// copies nothing, and for strings too small to matter.
func functionBuilds(name string, args []Value) (bytes, slots int64) {
	if len(args) == 0 {
		return 0, 0
	}
	switch a := args[0].(type) {
	case StringValue:
		n := int64(len(a))
		if n < evalLargeString {
			if name == "replace" {
				return replaceBuilds(args), 0
			}
			return 0, 0
		}
		switch name {
		case "tolower", "toupper":
			return n, 0
		case "reverse", "substring", "left", "right":
			return 5 * n, 0 // the runes, four bytes each, and the result
		case "replace":
			return replaceBuilds(args), 0
		case "split":
			return 0, 2 * splitParts(args) // the parts, and the list of them
		}
	case ListValue:
		switch name {
		case "tail", "reverse", "sort", "tointegerlist", "tofloatlist", "tobooleanlist":
			return 0, int64(len(a))
		case "tostringlist":
			return 0, 2 * int64(len(a)) // the strings, and the list of them
		}
	case MapValue:
		if name == "keys" {
			return 0, 2 * int64(len(a))
		}
	case NodeValue:
		switch name {
		case "keys":
			return 0, 2 * int64(len(a.Properties))
		case "labels":
			return 0, 2 * int64(len(a.Labels))
		}
	case RelationshipValue:
		if name == "keys" {
			return 0, 2 * int64(len(a.Properties))
		}
	case PathValue:
		switch name { // each element is copied out of the path into a box
		case "nodes":
			return 0, 3 * int64(len(a.Nodes))
		case "relationships":
			return 0, 3 * int64(len(a.Relationships))
		}
	case IntegerValue:
		if name == "range" {
			return 0, rangeLength(args)
		}
	}
	return 0, 0
}

// replaceBuilds returns the length of the result of replace(args…).
func replaceBuilds(args []Value) int64 {
	if len(args) != 3 {
		return 0
	}
	s, _ := args[0].(StringValue)
	search, _ := args[1].(StringValue)
	with, ok := args[2].(StringValue)
	if !ok || len(s)+len(with) < evalLargeString {
		return 0
	}
	n := float64(strings.Count(string(s), string(search)))
	return int64(min(float64(len(s))+n*float64(len(with)), math.MaxInt64/2))
}

// splitParts returns the length of the list split(args…) returns.
func splitParts(args []Value) int64 {
	if len(args) != 2 {
		return 0
	}
	s, _ := args[0].(StringValue)
	delim, ok := args[1].(StringValue)
	switch {
	case !ok:
		return 0
	case delim == "":
		return int64(utf8.RuneCountInString(string(s)))
	}
	return int64(strings.Count(string(s), string(delim))) + 1
}

// rangeLength returns the length of the list range(args…) returns, or 0 when it returns
// none or an error. The function has a limit of its own, far below what float64 rounds.
func rangeLength(args []Value) int64 {
	if len(args) < 2 {
		return 0
	}
	from, _ := args[0].(IntegerValue)
	to, ok := args[1].(IntegerValue)
	step := IntegerValue(1)
	if len(args) == 3 {
		step, ok = args[2].(IntegerValue)
	}
	if !ok || step == 0 {
		return 0
	}
	n := (float64(to)-float64(from))/float64(step) + 1
	if n < 0 || n > DefaultMaxListElements {
		return 0
	}
	return int64(n)
}
