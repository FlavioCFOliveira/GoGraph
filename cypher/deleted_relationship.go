package cypher

// deleted_relationship.go — reading a relationship the statement has deleted
// (rmp #3793).
//
// A row carries a relationship bound by a pattern as its raw id, and a row can
// outlive the relationship: an undirected match binds it on two rows and DELETE
// removes it on the first, and DETACH DELETE removes every relationship of its
// node. openCypher keeps type() of a deleted relationship readable and makes its
// properties an error (TCK Return2 [14], [17]).
//
// The record is still there: the undo chain serves the snapshot the statement
// started from. A relationship the statement itself created is not in that
// snapshot, so its deletion keeps its value aside.
//
// The batches of `CALL { … } IN TRANSACTIONS` and the clauses after the call read at
// snapshots of their own, and a row of the first part of the statement can outlive its
// relationship between two of them: an earlier batch deleted it, or another transaction
// did. The snapshot of the first part still holds it ([firstPart], rmp #4074).

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// deletedRelSource is implemented by the read seam of a writing statement, and of the
// clauses after `CALL { … } IN TRANSACTIONS`.
type deletedRelSource interface {
	// deletedRel returns relationship id, which the caller found absent at the
	// statement's current snapshot, as it was before it was deleted:
	// identity, stored endpoints and type, marked Deleted. ok is false when the
	// statement never saw it.
	deletedRel(ctx context.Context, id uint64) (rv expr.RelationshipValue, ok bool, err error)
}

var (
	_ deletedRelSource      = (*pagedStmtSource)(nil)
	_ deletedRelSource      = (*afterBatchesSource)(nil)
	_ exec.DeletedRelReader = (*pagedMutatorAdapter)(nil)
)

// deletedRel implements [deletedRelSource].
func (s *pagedStmtSource) deletedRel(ctx context.Context, id uint64) (expr.RelationshipValue, bool, error) {
	s.mu.Lock()
	rv, ok := s.ownRels[id]
	s.mu.Unlock()
	if ok {
		return rv, true, nil
	}
	if rv, ok, err := s.relAt(ctx, s.startSnapshot(), id); ok || err != nil {
		return rv, ok, err
	}
	return s.first.rel(ctx, id)
}

// firstPart reads what the clauses before `CALL { … } IN TRANSACTIONS` saw. nil sees nothing.
type firstPart struct{ life *stmtLife }

// rel is [deletedRelSource.deletedRel] at the snapshot of the first part. That snapshot can be
// revoked, so the read counts only once it is known to be exact.
func (f *firstPart) rel(ctx context.Context, id uint64) (expr.RelationshipValue, bool, error) {
	if f == nil {
		return expr.RelationshipValue{}, false, nil
	}
	rv, ok, err := pagedRead{ps: f.life.pv, ctx: ctx}.rel(id, propsNone, nil)
	if err == nil {
		err = f.life.check()
	}
	if err != nil || !ok {
		return expr.RelationshipValue{}, false, err
	}
	rv.Deleted = true
	return rv, true, nil
}

// afterBatchesSource is the read seam of the clauses after `CALL { … } IN TRANSACTIONS`: the
// view after the last batch, and the first part of the statement for what is gone since.
type afterBatchesSource struct {
	exec.PagedSource
	first *firstPart
}

// deletedRel implements [deletedRelSource].
func (s *afterBatchesSource) deletedRel(ctx context.Context, id uint64) (expr.RelationshipValue, bool, error) {
	return s.first.rel(ctx, id)
}

// Err implements [pagedViewErr].
func (s *afterBatchesSource) Err() error {
	if v, ok := s.PagedSource.(pagedViewErr); ok {
		return v.Err()
	}
	return nil
}

// startSnapshot returns the snapshot the statement started from: what the
// transaction saw before the statement's first write.
func (s *pagedStmtSource) startSnapshot() mvcc.Snapshot {
	snap := s.v.PagedSnapshot()
	snap.CID = s.startCID
	return snap
}

// relAt reads relationship id at snap, marked Deleted.
func (s *pagedStmtSource) relAt(ctx context.Context, snap mvcc.Snapshot, id uint64) (expr.RelationshipValue, bool, error) {
	src, dst, typ, ok, err := pagedRelInfo(ctx, s.v.PagedKernel(), snap, id)
	if err != nil || !ok {
		return expr.RelationshipValue{}, false, err
	}
	name, _, err := s.v.PagedTokens().Resolve(ctx, record.TokenRelType, typ)
	if err != nil {
		return expr.RelationshipValue{}, false, fmt.Errorf("cypher: resolve relationship type token %d: %w", typ, err)
	}
	return expr.RelationshipValue{ID: id, StartID: src, EndID: dst, Type: name, Deleted: true}, true, nil
}

// keepOwnRel is called before relationship id is deleted by a statement that
// created relationships: it keeps the value of one the starting snapshot does not
// hold.
func (s *pagedStmtSource) keepOwnRel(ctx context.Context, id uint64) error {
	if _, _, _, ok, err := pagedRelInfo(ctx, s.v.PagedKernel(), s.startSnapshot(), id); ok || err != nil {
		return err
	}
	snap := s.v.PagedSnapshot()
	snap.CID = mvcc.AllOwnWrites
	rv, ok, err := s.relAt(ctx, snap, id)
	if err != nil || !ok {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ownRels == nil {
		s.ownRels = make(map[uint64]expr.RelationshipValue)
	}
	s.ownRels[id] = rv
	return nil
}

// deletedRel returns relationship id, found absent at r's snapshot, as the
// statement saw it before deleting it, or false when it did not: r is not a
// writing statement's, or the id names no relationship the statement saw. A read
// failure is recorded on the view, which fails the statement.
func (r pagedRead) deletedRel(id uint64) (expr.RelationshipValue, bool) {
	d, ok := r.ps.(deletedRelSource)
	if !ok {
		return expr.RelationshipValue{}, false
	}
	rv, ok, err := d.deletedRel(r.ctx, id)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		return expr.RelationshipValue{}, false
	}
	return rv, ok
}

// DeletedRel implements [exec.DeletedRelReader].
func (a *pagedMutatorAdapter) DeletedRel(id uint64) (expr.RelationshipValue, bool) {
	if a.counters.RelationshipsDeleted == 0 {
		return expr.RelationshipValue{}, false
	}
	_, _, _, exists, err := pagedRelInfo(a.ctx, a.kernel(), a.tx.Snapshot(), id)
	if err != nil || exists {
		a.readFail(err)
		return expr.RelationshipValue{}, false
	}
	rv, ok, err := a.src.deletedRel(a.ctx, id)
	a.readFail(err)
	return rv, ok
}
