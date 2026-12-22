package graph

import (
	"context"
	"errors"
	"iter"
)

// ErrViewClosed is returned by every read of a [View] after [View.Close], and
// recorded in [View.Err] by an iterator started after it.
var ErrViewClosed = errors.New("graph: view closed")

// GraphV2 is the fallible directed-graph contract (sprint 382 decision D2b):
// the [Graph] contract for a backend whose reads can fail, as a disk-primary
// store's can (I/O error, checksum failure, cache exhaustion).
//
// Point reads return (T, error) and answer as of the newest committed state
// when the call begins. Iteration is not offered here: it needs an error sink
// owned by one reader, so it lives on the [View] that [GraphV2.View] opens.
//
// Every read takes a [context.Context]: in a disk-primary store a read may fault
// pages and wait for a page latch or an I/O slot, and it honours ctx's
// cancellation and deadline while it waits, returning ctx's error. The writes
// keep the [Graph] signatures.
//
// Topology is the LIVE topology: a node counts when it exists at the instant
// read, and an edge counts when it is visible at that instant and both of its
// endpoints exist.
//
// N is the user-facing node type (any comparable type). W is the edge weight
// type; use struct{} for unweighted graphs.
//
// Implementations are safe for concurrent use by any number of goroutines and
// document any stronger guarantee on their concrete types.
type GraphV2[N comparable, W any] interface { //nolint:revive // published name: the second version of the Graph contract
	// Order returns the number of nodes that exist at the newest committed
	// state, or an error when the count could not be read.
	Order(ctx context.Context) (uint64, error)

	// Size returns the number of edges at the newest committed state;
	// parallel edges count separately. It returns an error when the count
	// could not be read.
	Size(ctx context.Context) (uint64, error)

	// HasEdge reports whether an edge from src to dst exists at the newest
	// committed state. It returns false and a nil error when either endpoint
	// is unknown, and an error when the answer could not be read.
	HasEdge(ctx context.Context, src, dst N) (bool, error)

	// View opens a read-only view pinned at the newest committed state.
	// The caller must call [View.Close] exactly once when done; the view
	// holds back the reclamation of the versions it can read until then.
	// ctx bounds only the opening; each read through the view takes its own.
	View(ctx context.Context) (View[N, W], error)

	// AddNode inserts n if not already present; see [Graph.AddNode].
	AddNode(n N) error

	// AddEdge inserts a directed edge from src to dst with weight w; see
	// [Graph.AddEdge].
	AddEdge(src, dst N, w W) error

	// RemoveEdge removes the directed edge from src to dst if present; see
	// [Graph.RemoveEdge].
	RemoveEdge(src, dst N) error
}

// View is a read-only view of a [GraphV2] pinned at one instant: every read
// through it answers as of that instant, whatever is committed meanwhile.
//
// Point reads take a [context.Context] and return (T, error). Iterators are
// [iter.Seq2] values; an iterator that cannot complete because a read failed or
// its ctx was cancelled stops early and records the error, which [View.Err]
// then returns. A caller that ranges over an iterator checks Err afterwards to
// distinguish "no more values" from "failed".
//
// A View is owned by one goroutine unless its implementation documents
// otherwise. Close must not run concurrently with any other method of the same
// view.
type View[N comparable, W any] interface {
	// Order returns the number of nodes that exist at the view's instant.
	Order(ctx context.Context) (uint64, error)

	// Size returns the number of edges at the view's instant; parallel edges
	// count separately.
	Size(ctx context.Context) (uint64, error)

	// HasEdge reports whether an edge from src to dst exists at the view's
	// instant. It returns false and a nil error when either endpoint is
	// unknown or absent at that instant.
	HasEdge(ctx context.Context, src, dst N) (bool, error)

	// Neighbours returns an iterator over the out-neighbours of n at the
	// view's instant and the weight of each connecting edge; parallel edges
	// yield once each. It yields nothing when n is unknown or absent at that
	// instant. The order is implementation-defined. A failed read, or the
	// cancellation of ctx, stops the iteration and is reported by [View.Err].
	Neighbours(ctx context.Context, n N) iter.Seq2[N, W]

	// Nodes returns an iterator over every node that exists at the view's
	// instant and carries a user key: its [NodeID] — the identifier the
	// implementation's by-id readers accept — and its key, in ascending
	// NodeID order. A node without a user key is skipped, as [View.Neighbours]
	// skips it. A failed read, or the cancellation of ctx, stops the
	// iteration and is reported by [View.Err].
	Nodes(ctx context.Context) iter.Seq2[NodeID, N]

	// Err returns the first error that stopped an iterator of this view, or
	// nil when none has. Once non-nil it stays non-nil.
	Err() error

	// Close releases the instant the view is pinned at. It is idempotent.
	// Every read after Close returns [ErrViewClosed], and every iterator
	// started after it records [ErrViewClosed] and yields nothing.
	Close()
}
