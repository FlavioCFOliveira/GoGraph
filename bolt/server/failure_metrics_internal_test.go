package server

import "testing"

// TestFailureClassOf pins the closed classification set, including every shape
// that must fall into "other" rather than mint a series.
func TestFailureClassOf(t *testing.T) {
	for code, want := range map[string]failureClass{
		"Neo.ClientError.Statement.SyntaxError":           failureClientError,
		"Neo.ClientNotification.Statement.Deprecated":     failureClientNotification,
		"Neo.TransientError.Transaction.DeadlockDetected": failureTransientError,
		"Neo.DatabaseError.General.UnknownError":          failureDatabaseError,
		"Neo.ClientError":                                 failureOther, // no category segment
		"Neo.Whatever.X.Y":                                failureOther,
		"ClientError.Statement.SyntaxError":               failureOther,
		"":                                                failureOther,
		"Neo.":                                            failureOther,
	} {
		if got := failureClassOf(code); got != want {
			t.Errorf("failureClassOf(%q) = %d, want %d", code, got, want)
		}
	}
	if n := testing.AllocsPerRun(100, func() { _ = failureClassOf("Neo.ClientError.Statement.SyntaxError") }); n != 0 {
		t.Errorf("failureClassOf allocates %.1f, want 0", n)
	}
}
