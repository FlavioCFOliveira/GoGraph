package script

import "fmt"

// Error is a positioned error in a script: a syntax error from Parse, or a
// resolution error reported by a later stage (bench/perf Bind) at the node it
// concerns. Err, when set, is a sentinel the caller can match with errors.Is.
//
// An Error is immutable after creation and safe for concurrent reads.
type Error struct {
	Name string
	Line int
	Col  int
	Msg  string
	Err  error
}

// Error returns "name:line:col: msg".
func (e *Error) Error() string { return fmt.Sprintf("%s:%d:%d: %s", e.Name, e.Line, e.Col, e.Msg) }

// Unwrap returns the sentinel, if any.
func (e *Error) Unwrap() error { return e.Err }

// Errorf returns an *Error at pos in the script named name.
func Errorf(name string, pos Pos, sentinel error, format string, args ...any) *Error {
	return &Error{Name: name, Line: pos.Line, Col: pos.Col, Msg: fmt.Sprintf(format, args...), Err: sentinel}
}
