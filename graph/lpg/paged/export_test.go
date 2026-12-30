package paged

import (
	"context"
	"fmt"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// PurgeActionsForTest returns the record purger chain c's purge worker runs
// (index → user keys → dense → records → schema). A test calls it only after
// [undo.Purger.Close] stopped that worker: the chain's scratch memory serves
// one goroutine at a time. Test-only seam (sprint decision D558: a re-walk of
// a rolled-back transaction's purge, as a restart runs it).
func PurgeActionsForTest(c *Components) undo.RecordPurger { return c.purgeActions }

// SetCloseQuiesceWaitForTest replaces DefaultCloseQuiesceWait for c, so a test
// can prove Close's bound without waiting the default (task 3488).
func SetCloseQuiesceWaitForTest(c *Components, d time.Duration) { c.quiesceWait = d }

// CountReadCheckForTest copies node id's newest version now and returns a
// function that runs t's commit-time count-read check of id against that
// copy, resolving its stamp when called. Between the two a test ends a
// concurrent writer's rollback: the interleaving where the version
// [Tx.validateCountReads] copied is withdrawn before its stamp is resolved
// (task 3484). t must have recorded a count read of id.
func CountReadCheckForTest[N comparable, W any](ctx context.Context, t *Tx[N, W], id uint64) (func() error, error) {
	r := t.creads.of(id)
	if r == nil {
		return nil, fmt.Errorf("node %d: no count read recorded", id)
	}
	want := r.labels
	buf := new(record.NodeBuffer)
	rec, err := t.g.c.Nodes.Read(ctx, id, buf)
	if err != nil {
		return nil, err
	}
	return func() error { return t.validateCountRead(ctx, id, want, rec) }, nil
}

// SetCountReadForTest installs f, called for each node that a transaction reads to work out its
// count deltas or to check them at commit (rmp #4178). Call it before the first transaction.
func SetCountReadForTest(c *Components, f func(id uint64)) { c.countRead = f }

// AdmissionForTest returns the write-admission limit of g and the slots held now.
func AdmissionForTest[N comparable, W any](g *Graph[N, W]) (limit, held int) {
	return g.admit.limit, g.admit.held()
}

// AdmissionLimitForTest is admissionLimit.
func AdmissionLimitForTest(streams int, shared int64) int { return admissionLimit(streams, shared) }

// WriterMemoryEstimate is writerMemoryEstimate.
const WriterMemoryEstimate = writerMemoryEstimate

// DeleteRelUnendedForTest deletes relationship id as [Tx.DeleteRel] does, but
// without ending the write: what a new kind of write that forgets
// [Tx.endWrite] would do (rmp #3968).
func DeleteRelUnendedForTest[N comparable, W any](ctx context.Context, t *Tx[N, W], id uint64) error {
	return t.deleteRel(ctx, id)
}

// DeleteRelPanickingForTest deletes relationship id as [Tx.DeleteRel] does and
// panics with p before the write ends (rmp #3968).
func DeleteRelPanickingForTest[N comparable, W any](ctx context.Context, t *Tx[N, W], id uint64, p any) (err error) {
	defer t.endWrite(&err)
	if err := t.deleteRel(ctx, id); err != nil {
		return err
	}
	panic(p)
}
