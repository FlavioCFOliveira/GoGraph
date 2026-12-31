package paged

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/storeerr"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// scanCheckEvery is how many records a counting scan reads between two checks
// of its ctx and of the view's revocation.
const scanCheckEvery = 1024

// errTxViewEnded is the error of a read through the view of an ended transaction.
var errTxViewEnded = fmt.Errorf("%w: %w", ErrTxDone, graph.ErrViewClosed)

// ReadView is a read view of the store-backed graph at one snapshot: a reader
// pinned in the horizon ([Graph.BeginRead], [Graph.View]) or a write
// transaction's current statement ([Tx.View]). It is the Cypher paged read
// seam (PagedKernel, PagedSnapshot, PagedTokens, PagedCountDeltas,
// PagedReadFailed) and implements graph.View.
//
// A reader's view opened by [Graph.BeginRead] is ONE per snapshot: every
// [Graph.PagedView] of that snapshot returns it, so a read failure recorded
// through any of them (one statement's operators, another statement of the
// same read transaction) is seen by all, and every one detects the
// snapshot's revocation.
//
// A ReadView is safe for concurrent use by any number of goroutines (a
// statement's morsel workers share one), except Close, which must not run
// concurrently with any other method.
type ReadView[N comparable, W any] struct {
	g    *Graph[N, W]
	tx   *Tx[N, W]
	snap mvcc.Snapshot
	// slot is the horizon slot of the view's reader, checked for revocation;
	// -1 when the view has none (a transaction's view, an unregistered
	// view). owns reports that Close releases it (graph.View); a snapshot's
	// shared view leaves it to [Graph.EndRead].
	slot   int
	owns   bool
	err    atomic.Pointer[error]
	closed atomic.Bool
}

// graph.View contract.
var _ graph.View[string, float64] = (*ReadView[string, float64])(nil)

// PagedKernel returns the store's kernel.
func (v *ReadView[N, W]) PagedKernel() *kernel.Kernel { return v.g.c.Kernel }

// PagedSnapshot returns the snapshot the view reads at: for a transaction's
// view its start, its txid and its CURRENT statement cid, so a later call in
// the same statement sees the writes of earlier statements only; for a
// reader's view its start. A revoked revocable reader records
// mvcc.ErrSnapshotTooOld as its read failure, and the view of an ended transaction
// [ErrTxDone].
func (v *ReadView[N, W]) PagedSnapshot() mvcc.Snapshot {
	if v.tx != nil {
		if v.tx.done.Load() {
			v.PagedReadFailed(errTxViewEnded)
		}
		return v.tx.statementSnapshot()
	}
	if v.slot >= 0 && !v.closed.Load() && v.g.c.Horizon.Revoked(v.slot) {
		v.PagedReadFailed(mvcc.ErrSnapshotTooOld)
	}
	return v.snap
}

// PagedTokens returns the store's token store.
func (v *ReadView[N, W]) PagedTokens() *record.TokenStore { return v.g.c.Tokens }

// PagedCountDeltas returns the transaction's uncommitted count deltas, or nil
// for a reader's view and a transaction that changed no counter or has ended.
func (v *ReadView[N, W]) PagedCountDeltas() *count.TxDeltas {
	if v.tx == nil {
		return nil
	}
	return v.tx.CountDeltas()
}

// PagedReadFailed records err, the first read failure of the view; a
// transaction's view also records it on the transaction, which then refuses
// to commit ([ErrReadFailed]). [ReadView.Err] returns it. A failure of a
// revoked reader is recorded as mvcc.ErrSnapshotTooOld ([ReadView.readErr]).
func (v *ReadView[N, W]) PagedReadFailed(err error) {
	if err == nil {
		return
	}
	err = v.readErr(err)
	v.err.CompareAndSwap(nil, &err)
	if v.tx != nil {
		v.tx.recordReadFailure(err)
	}
}

// Err returns the first read failure recorded by the view, including a
// failed or cancelled iterator, or nil.
func (v *ReadView[N, W]) Err() error {
	if p := v.err.Load(); p != nil {
		return *p
	}
	return nil
}

// Snapshot returns the snapshot of the view's reads (PagedSnapshot without
// side effects).
func (v *ReadView[N, W]) Snapshot() mvcc.Snapshot {
	if v.tx != nil {
		return v.tx.statementSnapshot()
	}
	return v.snap
}

// MarkRevocable makes a reader's view revocable: when live undo exceeds the
// retention budget, purge may revoke it, and its reads then fail with
// mvcc.ErrSnapshotTooOld instead of holding the undo back. It must be called
// by the snapshot's owner before the view is shared; it does nothing on a
// transaction's view or a view with no horizon slot.
func (v *ReadView[N, W]) MarkRevocable() {
	if v.tx == nil && v.slot >= 0 {
		v.g.c.Horizon.MarkRevocable(v.slot)
	}
}

// checkRevoked returns mvcc.ErrSnapshotTooOld, also recorded as the view's
// read failure, when the view's revocable reader has been revoked, and nil
// otherwise. A nil result proves every read made through the view before
// the call was exact. One atomic load.
func (v *ReadView[N, W]) checkRevoked() error {
	if v.tx != nil || v.slot < 0 || v.closed.Load() {
		return nil
	}
	if err := v.g.c.Retention.Check(v.slot); err != nil {
		v.PagedReadFailed(err)
		return err
	}
	return nil
}

// readErr returns the error a read through the view reports for err, the error
// the stores returned: mvcc.ErrSnapshotTooOld when the view's reader has been
// revoked, else err. A revoked reader no longer holds the purge horizon, so
// purge may free and reuse the run, chain or key its version names between the
// resolution of the version and the read of its body, and the read then finds
// a valid page of another record (rmp #3943). It is the rule
// record.Visibility.Resolve applies to the version walk, applied where every
// read of the view ends. The end of a context, a failed undo store and a closed
// view, whose slot may have another reader, are reported as they are.
//
// A read that ends without an error is checked too: a revoked reader does not find what was
// deleted since, and the store reports no error for it (rmp #4078).
func (v *ReadView[N, W]) readErr(err error) error {
	if err == nil {
		return v.checkRevoked()
	}
	if v.tx != nil || v.closed.Load() ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, undo.ErrFailed) ||
		!v.g.c.Horizon.SnapshotRevoked(v.snap) {
		return storeerr.Map(err)
	}
	return mvcc.ErrSnapshotTooOld
}

// check returns the error a read through the view starts with: ctx's, the
// view closed, its transaction ended, or a revoked snapshot.
func (v *ReadView[N, W]) check(ctx context.Context) error {
	if v.closed.Load() {
		return graph.ErrViewClosed
	}
	if v.tx != nil && v.tx.done.Load() {
		return errTxViewEnded
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return v.checkRevoked()
}

// Close implements graph.View: it releases the snapshot the view owns. It is
// idempotent. On a snapshot's shared view it only refuses further reads;
// [Graph.EndRead] releases the snapshot.
func (v *ReadView[N, W]) Close() {
	if !v.closed.CompareAndSwap(false, true) {
		return
	}
	if v.owns && v.slot >= 0 {
		v.g.unpin(v.slot)
	}
}

// Order implements graph.View: the number of nodes at the view's snapshot,
// from the count store when it is exact there (D24), else by a node scan.
func (v *ReadView[N, W]) Order(ctx context.Context) (uint64, error) {
	if err := v.check(ctx); err != nil {
		return 0, err
	}
	s := v.Snapshot()
	n, exact, err := v.g.c.Kernel.Counts(s, v.PagedCountDeltas()).Nodes(ctx, count.AnyLabel)
	if err != nil {
		return 0, v.readErr(err)
	}
	if exact {
		return nonNegative(n), nil
	}
	cur := v.g.c.Kernel.NodeCursor()
	defer cur.Close()
	cur.Scan(ctx, s, 0, 0)
	var c uint64
	for cur.Next() {
		c++
		if c%scanCheckEvery == 0 {
			if err := v.check(ctx); err != nil {
				return 0, err
			}
		}
	}
	return c, v.readErr(cur.Err())
}

// Size implements graph.View: the number of relationships at the view's
// snapshot, from the count store when exact, else by a relationship scan.
func (v *ReadView[N, W]) Size(ctx context.Context) (uint64, error) {
	if err := v.check(ctx); err != nil {
		return 0, err
	}
	s := v.Snapshot()
	n, exact, err := v.g.c.Kernel.Counts(s, v.PagedCountDeltas()).Relationships(ctx, count.AnyLabel, count.AnyType, count.AnyLabel)
	if err != nil {
		return 0, v.readErr(err)
	}
	if exact {
		return nonNegative(n), nil
	}
	cur := v.g.c.Kernel.RelCursor()
	defer cur.Close()
	cur.Scan(ctx, s, 0, 0)
	var c uint64
	for cur.Next() {
		c++
		if c%scanCheckEvery == 0 {
			if err := v.check(ctx); err != nil {
				return 0, err
			}
		}
	}
	return c, v.readErr(cur.Err())
}

// nonNegative converts an exact count, never negative in a consistent store,
// to uint64.
func nonNegative(n int64) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}

// resolve returns the node id of key at the view's snapshot.
func (v *ReadView[N, W]) resolve(ctx context.Context, key N) (uint64, bool, error) {
	id, ok, err := v.g.nodeIDAt(ctx, v.Snapshot(), key)
	return uint64(id), ok, err
}

// HasEdge implements graph.View: whether a relationship from src to dst exists
// at the view's snapshot; false when either key is unknown there.
func (v *ReadView[N, W]) HasEdge(ctx context.Context, src, dst N) (bool, error) {
	if err := v.check(ctx); err != nil {
		return false, err
	}
	s, ok, err := v.resolve(ctx, src)
	if err != nil || !ok {
		return false, v.readErr(err)
	}
	d, ok, err := v.resolve(ctx, dst)
	if err != nil || !ok {
		return false, v.readErr(err)
	}
	cur := v.g.c.Kernel.RelTraversalCursor()
	defer cur.Close()
	cur.InitInto(ctx, v.Snapshot(), s, record.Outgoing, nil, d)
	has := cur.Next()
	return has, v.readErr(cur.Err())
}

// Neighbours implements graph.View: the out-neighbours of n at the view's
// snapshot and each connecting relationship's weight, in traversal order
// (type, then neighbour, then relationship id). Neighbours without a user key,
// stored or derived ([Tx.CreateNode]), are skipped: graph.View addresses nodes by key. A failed read or a revoked
// snapshot stops the iteration and is reported by [ReadView.Err]; every value
// is checked before it is handed out, so the caller may stop at any of them.
func (v *ReadView[N, W]) Neighbours(ctx context.Context, n N) iter.Seq2[N, W] {
	return func(yield func(N, W) bool) {
		if err := v.check(ctx); err != nil {
			v.PagedReadFailed(err)
			return
		}
		id, ok, err := v.resolve(ctx, n)
		if err != nil {
			v.PagedReadFailed(err)
			return
		}
		if !ok {
			_ = v.checkRevoked() // recorded for Err: a revoked reader may miss the key (rmp #4078)
			return
		}
		s := v.Snapshot()
		cur := v.g.c.Kernel.RelTraversalCursor()
		defer cur.Close()
		var rc *kernel.RelCursor
		defer func() {
			if rc != nil {
				rc.Close()
			}
		}()
		cur.Init(ctx, s, id, record.Outgoing, nil)
		for i := 0; cur.Next(); i++ {
			if i%scanCheckEvery == scanCheckEvery-1 {
				if err := v.check(ctx); err != nil {
					v.PagedReadFailed(err)
					return
				}
			}
			key, keyed, err := v.g.keys.KeyOf(ctx, cur.Other())
			if err != nil {
				v.PagedReadFailed(err)
				return
			}
			if !keyed {
				continue
			}
			w, err := v.weightOf(ctx, s, cur, &rc)
			if err != nil {
				v.PagedReadFailed(err)
				return
			}
			if v.checkRevoked() != nil || !yield(key, w) {
				return
			}
		}
		// The end is reported only when the reader is not revoked, as in [ReadView.Nodes].
		if err := v.readErr(cur.Err()); err != nil {
			v.PagedReadFailed(err)
		}
	}
}

// Nodes implements graph.View: every node at the view's snapshot that has a
// user key, stored or derived ([Tx.CreateNode]), with its node id, in ascending id order (one node scan). Nodes
// without a user key are skipped, as [ReadView.Neighbours] skips them. A
// failed read, the cancellation of ctx or a revoked snapshot stops the
// iteration and is reported by [ReadView.Err]; every value is checked before it
// is handed out, so the caller may stop at any of them.
func (v *ReadView[N, W]) Nodes(ctx context.Context) iter.Seq2[graph.NodeID, N] {
	return func(yield func(graph.NodeID, N) bool) {
		if err := v.check(ctx); err != nil {
			v.PagedReadFailed(err)
			return
		}
		cur := v.g.c.Kernel.NodeCursor()
		defer cur.Close()
		cur.Scan(ctx, v.Snapshot(), 0, 0)
		for i := 0; cur.Next(); i++ {
			if i%scanCheckEvery == scanCheckEvery-1 {
				if err := v.check(ctx); err != nil {
					v.PagedReadFailed(err)
					return
				}
			}
			id := cur.ID()
			key, keyed, err := v.g.keys.KeyOf(ctx, id)
			if err != nil {
				v.PagedReadFailed(err)
				return
			}
			if !keyed {
				continue
			}
			if v.checkRevoked() != nil || !yield(graph.NodeID(id), key) {
				return
			}
		}
		if err := cur.Err(); err != nil {
			v.PagedReadFailed(err)
			return
		}
		// A revocation after the last read makes what was yielded inexact.
		if err := v.checkRevoked(); err != nil {
			v.PagedReadFailed(err)
		}
	}
}

// weightOf decodes the weight of the traversal cursor's relationship: from
// the D18 copy in the adjacency entry when the store keeps one, else from the
// relationship record (opening *rc on first use).
func (v *ReadView[N, W]) weightOf(ctx context.Context, s mvcc.Snapshot, cur *kernel.RelTraversalCursor, rc **kernel.RelCursor) (W, error) {
	var zero W
	g := v.g
	if g.wcodec == nil {
		return zero, nil
	}
	if word, ok := cur.Weight(); ok {
		var b [8]byte
		binary.LittleEndian.PutUint64(b[:], word)
		w, _, err := g.wcodec.Decode(b[:g.weight.Width])
		return w, err
	}
	if *rc == nil {
		*rc = g.c.Kernel.RelCursor()
	}
	found, err := (*rc).Single(ctx, s, cur.RelID())
	if err != nil {
		return zero, err
	}
	if !found {
		return zero, fmt.Errorf("%w: relationship %d of an adjacency entry", ErrRelNotFound, cur.RelID())
	}
	w, _, err := g.wcodec.Decode((*rc).Weight())
	return w, err
}
