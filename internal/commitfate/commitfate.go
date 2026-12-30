// Package commitfate holds the two errors that tell what became of a transaction whose commit did not
// return a plain success, and the means to carry them over to a statement of several transactions.
//
// What such an error says is true of its own transaction. A CREATE CONSTRAINT takes several, and drops its
// definition when a later one fails: then the fate of the first one is not that of the statement, and must
// be taken out ([Without]). Where another error takes the place of one with a fate, the fate must go with it
// ([Keep]).
//
// Concurrency: every function is safe for concurrent use; the package has no state.
package commitfate

import (
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrCommitted is wrapped by an error met after the transaction was committed.
	ErrCommitted = errors.New("the transaction is committed; do not repeat it")
	// ErrUnknown is wrapped by the error of a transaction of which it is not known whether it is
	// committed.
	ErrUnknown = errors.New("it is not known whether the transaction is committed; look before you repeat it")
)

// Of returns the fate that err tells: ErrUnknown, ErrCommitted, or nil for none. An error that tells
// both is not certain.
func Of(err error) error {
	switch {
	case errors.Is(err, ErrUnknown):
		return ErrUnknown
	case errors.Is(err, ErrCommitted):
		return ErrCommitted
	}
	return nil
}

// Keep returns instead, which takes the place of err, with the fate that err tells.
func Keep(err, instead error) error {
	if fate := Of(err); fate != nil && !errors.Is(instead, fate) {
		return fmt.Errorf("%w: %w", fate, instead)
	}
	return instead
}

// Without returns err without the fate it tells. All its other matches stay.
func Without(err error) error {
	if Of(err) == nil {
		return err
	}
	return &fateless{err}
}

// fateless is an error that matches all that err does, except the two fates. It has no Unwrap, which
// would show them.
type fateless struct{ err error }

func (e *fateless) Error() string {
	return strings.NewReplacer(ErrCommitted.Error()+": ", "", ErrUnknown.Error()+": ", "").Replace(e.err.Error())
}

func (e *fateless) Is(target error) bool {
	return target != ErrCommitted && target != ErrUnknown && errors.Is(e.err, target)
}

func (e *fateless) As(target any) bool { return errors.As(e.err, target) }

// Undone returns the error of a statement that failed with err and then took back what it had committed:
// undo is the error of that, nil when it succeeded. The error tells no fate when all is taken back, and
// ErrUnknown when that is not certain and err or undo tells of a commit.
func Undone(err, undo error) error {
	if undo == nil {
		return Without(err)
	}
	all := errors.Join(Without(err), Without(undo))
	if Of(undo) == ErrCommitted { //nolint:errorlint // Of returns one of the two values
		return all
	}
	if Of(err) != nil || Of(undo) != nil {
		return fmt.Errorf("%w: %w", ErrUnknown, all)
	}
	return all
}
