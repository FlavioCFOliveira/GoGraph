//go:build !gograph_invariants

package kernel

// invariantsEnabled reports whether the cursor state machine of invariants.go
// is checked: false in a default build.
const invariantsEnabled = false

// cursorInv is the invariant state of a cursor; empty in a default build, so
// it costs no memory as long as it is not a struct's last field, and its
// methods compile to nothing.
type cursorInv struct{}

func (*cursorInv) set(cursorState)    {}
func (*cursorInv) state() cursorState { return stateInitial }
func (*cursorInv) exhausted() bool    { return false }
func (*cursorInv) access(string)      {}
func (*cursorInv) live(string)        {}
func (*cursorInv) close(string)       {}
func poison([]byte)                   {}
