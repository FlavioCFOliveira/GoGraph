package cypher

import "testing"

// Scope is the testing.TB of a part of a test: what the part registers with Cleanup runs
// at [Scope.End] and not at the end of the test. A test that opens a graph for each of its
// cases needs it, or a subtest for each: a graph keeps some 10 MiB of buffers and its
// files until it is closed, and a test in parallel is not the only one that does.
//
// It is not safe for concurrent use.
type Scope struct {
	testing.TB
	ends []func()
}

// NewScope returns a part of tb, which must end it, as in defer s.End().
func NewScope(tb testing.TB) *Scope { return &Scope{TB: tb} }

// Cleanup registers f to run at [Scope.End], the last one first.
func (s *Scope) Cleanup(f func()) { s.ends = append(s.ends, f) }

// End runs what was registered with [Scope.Cleanup].
func (s *Scope) End() {
	for len(s.ends) > 0 {
		last := len(s.ends) - 1
		f := s.ends[last]
		s.ends[last] = nil
		s.ends = s.ends[:last]
		f()
	}
}
