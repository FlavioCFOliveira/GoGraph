package kernel

// invariants.go — the cursor state machine checked under the gograph_invariants
// build tag (rmp #3654), the Go form of the Apache Lucene test framework's
// AssertingLeafReader: a consumer that calls an accessor of an unpositioned,
// exhausted or closed cursor, or closes a cursor twice, fails at the call site
// instead of reading stale or recycled state far away. The kernel cursors are
// concrete structs, so no wrapper can be interposed: the checks are compiled
// into the cursors and cost nothing in a default build, where cursorInv is an
// empty struct whose methods are empty and inlined (invariants_off.go).
//
// Under the tag:
//
//   - an accessor without an error result (ID, LabelCount, Type, Key, …)
//     called in state Initial, Exhausted or Closed panics with
//     "kernel: <Cursor>.<Method> in state <State>";
//   - an accessor with an error result keeps its documented ErrNoPosition
//     answer when the cursor is unpositioned, and panics only when it is
//     Closed (use after Close has no defined answer);
//   - Next after exhaustion returns false without reading storage;
//   - a second Close panics, and a closed cursor is not returned to its pool,
//     so a stale handle stays Closed instead of aliasing the next owner;
//   - bytes the cursor lent the caller (RelCursor.Weight, PropertyCursor.Text)
//     are overwritten with poisonByte when the cursor moves, so a caller that
//     retains them past their documented validity reads 0xA5 garbage.

// cursorState is the state of a kernel cursor in the invariant state machine.
type cursorState uint8

// The cursor states. The zero value is Initial: a cursor taken from its pool,
// or re-initialised and not yet advanced.
const (
	stateInitial    cursorState = iota // initialised or fresh, not positioned
	statePositioned                    // positioned on a record
	stateExhausted                     // iteration ended (end, error or a Single that found nothing)
	stateClosed                        // closed: no call is defined
)

// String names the state as the invariant panic messages print it.
func (s cursorState) String() string {
	switch s {
	case stateInitial:
		return "Initial"
	case statePositioned:
		return "Positioned"
	case stateExhausted:
		return "Exhausted"
	case stateClosed:
		return "Closed"
	}
	return "Unknown"
}

// stepState returns the state after an advance that reported ok.
func stepState(ok bool) cursorState {
	if ok {
		return statePositioned
	}
	return stateExhausted
}
