package cypher

import "fmt"

// commitFailureKind names which commit-time failure a [Result] recorded on
// commitErr (rmp #2364). Its values are ordered by PRECEDENCE: a lower value
// outranks a higher one, and the zero value means no failure.
//
// The order is conflict, then NOT NULL, then WAL:
//
//   - A conflict outranks the NOT NULL verdict because a doomed transaction's own
//     view is a state that will never commit, so a constraint conclusion drawn
//     from it rests on an invalid premise. The conflict is also the RETRIABLE
//     answer and the one the caller can act on (rmp #2354).
//   - A NOT NULL violation outranks a WAL failure because the check runs before
//     the fsync: a transaction that violates a constraint must be rejected for
//     that reason, never written.
type commitFailureKind uint8

const (
	commitFailNone commitFailureKind = iota
	commitFailConflict
	commitFailNotNull
	commitFailWAL
)

// recordCommitFailure records err as the commit-time failure of kind, unless a
// failure of higher precedence is already recorded. commitUnderBarrier records
// at most one, so the guard never fires today; it makes the precedence a
// property of the representation rather than of the order of its branches.
func (r *Result) recordCommitFailure(kind commitFailureKind, err error) {
	if r.commitFail != commitFailNone && r.commitFail <= kind {
		return
	}
	r.commitFail, r.commitErr = kind, err
}

// commitFailureError returns the error RunInTx reports for the recorded
// commit-time failure: a WAL failure is wrapped as "cypher: commit WAL", and a
// conflict or NOT NULL violation is returned as recorded. It returns nil when
// no failure is recorded.
func (r *Result) commitFailureError() error {
	if r.commitFail == commitFailWAL {
		return fmt.Errorf("cypher: commit WAL: %w", r.commitErr)
	}
	return r.commitErr
}
