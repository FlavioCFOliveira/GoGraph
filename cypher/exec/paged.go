package exec

// paged.go — the paged-engine read seam of the Cypher operators (sprint 382,
// tasks 3451 node scans, 3452 entity materialisation, 3453 cursor-based expand,
// 3455 index seeks).
//
// # Responsibility
//
// The operators of this package read the old in-memory engine through small
// interfaces (nodeWalker, labelResolver, CSRAdjacency, HashLookup, …). The
// paged engine (D16a: built beside the old one) is read instead through the
// store/kernel cursors, opened at the reader's mvcc.Snapshot. [PagedSource] is
// the one seam through which an operator reaches that engine: the store-backed
// read view implements it (task 3434), and every paged operator of this package
// takes one. A read view that does not implement it keeps the old code path,
// unchanged.
//
// # Boundaries
//
// This file owns the seam and the token resolution every paged operator shares.
// It owns no storage structure: records, versions, indexes and counters belong
// to store/kernel and the packages behind it. The decision to build a paged
// operator belongs to the planner (package cypher), which asserts the seam once
// per statement build.

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// PagedSource is the paged-engine read seam: what a read view of the
// store-backed graph exposes so that Cypher operators read the paged store
// through store/kernel cursors instead of the old engine's in-memory
// structures.
//
// Implementations must be safe for concurrent use by any number of goroutines:
// a statement's morsel-parallel workers share one source.
type PagedSource interface {
	// PagedKernel returns the kernel of the paged store the view reads.
	PagedKernel() *kernel.Kernel
	// PagedSnapshot returns the reader's snapshot as of the call: its start
	// timestamp, its own transaction id and its CURRENT statement write
	// sequence (cid). An operator calls it in Init and reads at the returned
	// snapshot until its next Init, which is the statement stability rule of
	// gap analysis §13.7: an own write is visible iff its cid is below the
	// captured cid.
	PagedSnapshot() mvcc.Snapshot
	// PagedTokens returns the token store that names labels, relationship
	// types and property keys.
	PagedTokens() *record.TokenStore
	// PagedCountDeltas returns the reader transaction's uncommitted count
	// deltas, or nil when it has written none.
	PagedCountDeltas() *count.TxDeltas
	// PagedReadFailed records err, a read failure (I/O, corruption,
	// cancellation) met by a materialisation helper whose signature cannot
	// return an error. The view must fail its statement with the first error it
	// recorded, and a transaction that recorded one must not commit.
	PagedReadFailed(err error)
}

// ErrPagedIndexUnavailable reports a property index that the planner's
// catalogue names but the paged store cannot serve at the reader's snapshot:
// not registered, still populating, or made ONLINE after the snapshot started
// (store/kernel Kernel.FindIndex). [PagedPropIndex.Resolve] returns it; the
// seeks of [PagedPropIndex] then answer by a rechecked token-index scan and its
// counts report themselves inexact, so no operator fails on it.
var ErrPagedIndexUnavailable = errors.New("exec: property index is not registered in the paged store")

// pagedTokens resolves names of one token kind to token ids, appending them to
// dst. all is false when at least one name has never been created: no entity
// can carry a token that does not exist, so a conjunction over it is empty.
func pagedTokens(ctx context.Context, ts *record.TokenStore, kind record.TokenKind, names []string, dst []uint32) (ids []uint32, all bool, err error) {
	ids = dst[:0]
	for _, n := range names {
		id, ok, lerr := ts.Lookup(ctx, kind, n)
		if lerr != nil {
			return ids, false, fmt.Errorf("exec: resolve %s token %q: %w", kind, n, lerr)
		}
		if !ok {
			return ids, false, nil
		}
		ids = append(ids, id)
	}
	return ids, true, nil
}

// pagedToken resolves one name of one token kind; ok is false when the name
// has never been created.
func pagedToken(ctx context.Context, ts *record.TokenStore, kind record.TokenKind, name string) (uint32, bool, error) {
	id, ok, err := ts.Lookup(ctx, kind, name)
	if err != nil {
		return 0, false, fmt.Errorf("exec: resolve %s token %q: %w", kind, name, err)
	}
	return id, ok, nil
}

// pagedDirection maps an expansion direction to the kernel traversal
// direction. DirOut reads OUT then LOOP, DirIn LOOP then IN, DirBoth OUT, LOOP,
// IN with each self-loop once — the multiplicities [Expand] emits.
func pagedDirection(d Direction) record.Direction {
	switch d {
	case DirIn:
		return record.Incoming
	case DirBoth:
		return record.Both
	default:
		return record.Outgoing
	}
}
