// Package admitseam lets the Cypher engine take the write-admission slot of an
// explicit storage transaction before it takes its schema gate, without that
// step being part of the module's public API (rmp #4011).
//
// # Why this package exists
//
// The lock order of a writing statement is write admission, then schema gate. An
// explicit transaction of graph/lpg/paged takes its admission slot at its first
// write, which happens in the middle of a statement, when the engine already
// holds the gate. A statement that waited for a slot there closed a cycle with
// a DDL statement and the writers that hold the slots. The engine therefore asks
// for the slot first, through [Admit].
//
// Exporting the step from graph/lpg/paged would widen the module's public API for
// a rule between two of its packages. It is an unexported method of every
// paged.Tx instantiation; graph/lpg/paged registers it here from an init
// function, and Go's internal-package rule keeps this package importable only
// from inside the module (as internal/edgepropseam does).
//
// # Concurrency
//
// The registration is written once during package initialisation, before any
// goroutine of the program can call [Admit], and is read-only afterwards. Admit
// has the contract of the transaction it is given: one goroutine at a time.
package admitseam

import "context"

// admit is the registered step. Written once by [Register] during package
// initialisation; read-only afterwards.
var admit func(ctx context.Context, tx any) error

// Register installs fn as the admission step. graph/lpg/paged calls it once,
// from an init function. A second registration is a programming error and
// panics.
func Register(fn func(ctx context.Context, tx any) error) {
	if admit != nil {
		panic("admitseam: Register called twice")
	}
	admit = fn
}

// Admit takes the write-admission slot of tx, a *paged.Tx of any instantiation,
// waiting for it as the transaction's first write would. It does nothing when tx
// already holds one. The slot is returned when tx ends. A caller holds no lock
// that a writer may need while it calls Admit.
func Admit(ctx context.Context, tx any) error { return admit(ctx, tx) }
