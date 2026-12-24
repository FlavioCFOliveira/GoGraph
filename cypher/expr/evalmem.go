package expr

// evalmem.go — the memory one evaluation holds, charged to its statement (rmp #3986).
//
// An expression can build strings and lists far larger than its row before any operator
// sees them: `size(split(s, ','))` keeps nothing, and holds a list of every part while
// it runs. The evaluation counts what it builds and, from evalHoldFree on, draws it from
// the statement ([memtrack]) before it allocates it. A row of small values pays an
// addition for each string or list it builds and reads no shared state.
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
	evalSlotBytes = 24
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

// evalHeld is what an evaluation holds: bytes of strings, and list elements.
type evalHeld struct{ bytes, slots int64 }

func (h evalHeld) total() int64 { return h.bytes + h.slots*evalSlotBytes }

// evalMemory is what one evaluation holds and, once that is worth an account, the
// account. The zero value has drawn nothing.
type evalMemory struct {
	held  evalHeld
	drawn *evalAccount
}

type evalAccount struct {
	local memtrack.Local
	done  func()
}

// hold records that the evaluation is about to build bytes of strings and slots of list
// elements, and returns the error of a statement that may not have them.
func (st *evalCallState) hold(bytes, slots int64) error {
	if st == nil {
		return nil
	}
	st.mem.held.bytes += bytes
	st.mem.held.slots += slots
	if st.mem.held.total() <= evalHoldFree {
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
	return a.local.Grow(st.mem.held.total() - a.local.Used())
}

// release returns what the evaluation drew.
func (st *evalCallState) release() {
	if a := st.mem.drawn; a != nil {
		a.local.Close()
		a.done()
	}
}

// holding returns what the evaluation holds, for a later [evalCallState.settle].
func (st *evalCallState) holding() evalHeld {
	if st == nil {
		return evalHeld{}
	}
	return st.mem.held
}

// settle records that, of all the evaluation built since before, only v remains. The
// strings inside a list are not looked at: they count as if all remained.
func (st *evalCallState) settle(before evalHeld, v Value) {
	if st == nil {
		return
	}
	switch x := v.(type) {
	case StringValue:
		st.mem.held = evalHeld{bytes: before.bytes + int64(len(x)), slots: before.slots}
	case ListValue:
		st.mem.held.slots = min(st.mem.held.slots, before.slots+int64(len(x)))
	case MapValue, NodeValue, RelationshipValue, PathValue:
	default:
		st.mem.held = before
	}
}

// functionBuilds returns what the built-in function name allocates over args, its result
// and its working copy: bytes of strings, and list elements. It is 0 for a function that
// copies nothing, and for arguments too small to matter.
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
		case "tail", "reverse", "sort", "tostringlist", "tointegerlist", "tofloatlist", "tobooleanlist":
			return 0, int64(len(a))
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
