//go:build gograph_invariants

package kernel

// invariantsEnabled reports whether the cursor state machine of invariants.go
// is checked: true under the gograph_invariants build tag.
const invariantsEnabled = true

// poisonByte overwrites lent bytes when a cursor moves under the tag; the
// value of internal/testfw/randgen.PoisonByte, repeated here because store
// code must not import the test framework.
const poisonByte = 0xA5

// cursorInv is the invariant state of a cursor under the gograph_invariants
// tag.
type cursorInv struct {
	st cursorState
}

// set records state s.
func (v *cursorInv) set(s cursorState) { v.st = s }

// state returns the recorded state.
func (v *cursorInv) state() cursorState { return v.st }

// exhausted reports whether the iteration has ended, so Next must not read
// storage again.
func (v *cursorInv) exhausted() bool { return v.st == stateExhausted }

// access panics unless the cursor is positioned: what names the accessor
// ("NodeCursor.ID").
func (v *cursorInv) access(what string) {
	if v.st != statePositioned {
		panic("kernel: " + what + " in state " + v.st.String())
	}
}

// live panics when the cursor is closed: what names the call.
func (v *cursorInv) live(what string) {
	if v.st == stateClosed {
		panic("kernel: " + what + " in state " + v.st.String())
	}
}

// close panics on a second Close and records the cursor closed.
func (v *cursorInv) close(what string) {
	v.live(what)
	v.st = stateClosed
}

// poison overwrites b, bytes a cursor lent its caller, with poisonByte.
func poison(b []byte) {
	for i := range b {
		b[i] = poisonByte
	}
}
