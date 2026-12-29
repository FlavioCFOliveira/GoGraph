// Package readfail ends a Cypher statement at its first failed page read.
//
// A read behind a value whose reader has no error to return is recorded on the statement's
// view, and the reader goes on with a stand-in. Such a statement can only fail, so nothing it
// does afterwards is of use: on a full disk each further read may wait for a page frame, and a
// scan that goes on holds its snapshot for as long (rmp #4065).
//
// The operators and the expressions of a statement already look at its context for each row or
// piece of work. The context made here therefore reports the recorded failure as its error.
package readfail

import "context"

// Source reports the first read failure recorded on a view, or nil. It is safe for concurrent use.
type Source interface{ Err() error }

// Statement is the context of a statement that reads through a [Source]. [Statement.Bind] makes
// it, so that it can be part of an object the statement allocates anyway.
//
// Its Err may report an error while Done is still open, because nobody closes Done when a read
// fails: code that only waits on Done is not woken. It must not leave the statement.
type Statement struct {
	context.Context //nolint:containedctx // it is a context
	src             Source
}

// Bind returns ctx with the read failures of src as its error, held in s. A nil src returns ctx.
// It is called once, before s is used.
func (s *Statement) Bind(ctx context.Context, src Source) context.Context {
	if src == nil {
		return ctx
	}
	s.Context, s.src = ctx, src
	return s
}

// Err returns the recorded read failure, or else the error of the context.
func (s *Statement) Err() error {
	if err := s.src.Err(); err != nil {
		return err
	}
	return s.Context.Err()
}

// key asks a context for the Source behind it.
type key struct{}

// Value implements context.Context.
func (s *Statement) Value(k any) any {
	if k == (key{}) {
		return s.src
	}
	return s.Context.Value(k)
}

// WithCancel is context.WithCancel for the workers of a statement. A context derived in the
// usual way has an error of its own and would not see the read failures that ctx reports.
func WithCancel(ctx context.Context) (context.Context, context.CancelFunc) {
	child, cancel := context.WithCancel(ctx)
	src, _ := ctx.Value(key{}).(Source)
	return new(Statement).Bind(child, src), cancel
}

// ended is a context that has ended with err.
type ended struct {
	context.Context //nolint:containedctx // it is a context
	err             error
}

func (e ended) Err() error { return e.err }

// Ended returns a context that has ended with err, which is not nil: whatever a further read
// reports under it is still the first failure.
func Ended(err error) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ended{ctx, err}
}
