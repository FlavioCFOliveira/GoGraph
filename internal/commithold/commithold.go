// Package commithold is a test seam of the paged commit path (task 3488,
// decision D591): a hook the commit runs after its COMMIT record is durable
// and before the commit is published. A test holds the commit there to prove
// durable-not-visible — no snapshot sees the commit before publication, every
// snapshot taken after it does.
//
// The package is internal, so only this module's tests and examples can
// build a [Hooks]; a production store leaves paged.Options.CommitHooks nil,
// and the commit path then pays one nil check.
package commithold

import "github.com/FlavioCFOliveira/GoGraph/store/undo"

// Hooks holds the commit-path hooks of one paged store.
//
// A Hooks value is read by every committing goroutine; its fields must not
// change after the store is opened.
type Hooks struct {
	// AfterDurable runs on the committing goroutine once the COMMIT record of
	// transaction txid, with commit timestamp commitTS, is durable in the WAL,
	// before the commit is published. The commit cannot fail after this
	// point; a hook that blocks holds the commit — and, by the clock's
	// in-order publication, every later commit's visibility — until it
	// returns.
	AfterDurable func(txid, commitTS uint64)

	// AfterPublish runs on the committing goroutine once the commit is
	// published and before the transaction applies the rest of its schema
	// changes to the registries (rmp #3962).
	AfterPublish func(txid, commitTS uint64)

	// BeforeUndo runs before a step of a rollback. Its error fails the step before it has done
	// anything, as a want of page frames does; the rollback then goes on in the pool of the undo
	// store (rmp #4160).
	BeforeUndo func(rec *undo.Record) error
}
