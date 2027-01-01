// Package logstart lets the recovery of a store ask the reader of its log to begin at the redo
// point of the control file, below which recovery uses nothing.
//
// # Responsibility
//
// It carries that one request, in a context, from store/recovery to store/wal. A caller outside the
// module cannot make it: for everybody else, the checker and the repair among them, a log is read
// from its oldest retained segment, so that damage below the redo point is found.
//
// The request also says that the caller uses the payload of a frame only until it takes the next one:
// the reader puts every frame into the same memory.
//
// # Concurrency
//
// The functions are pure: safe for concurrent use.
package logstart

import "context"

type key struct{}

// AtRedoPoint returns a context for the open of a log whose frames below the redo point nobody needs.
// The payload of a frame that this log yields is valid until the next frame is taken.
func AtRedoPoint(ctx context.Context) context.Context { return context.WithValue(ctx, key{}, true) }

// IsAtRedoPoint reports whether ctx comes from [AtRedoPoint].
func IsAtRedoPoint(ctx context.Context) bool {
	on, _ := ctx.Value(key{}).(bool)
	return on
}
