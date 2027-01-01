package record

import "context"

// SetBeforeUndoRead installs f as v's chain-step hook: [Visibility.Resolve]
// calls it with the step's target after it resolved the version's stamp and
// before it reads the undo record. A nil f removes it. Test-only seam (task
// 3560).
func SetBeforeUndoRead(v *Visibility, f func(Target)) {
	if f == nil {
		v.beforeUndoRead.Store(nil)
		return
	}
	v.beforeUndoRead.Store(&f)
}

// SetOnRunCopy installs f as s's run-copy hook: every read of a node body, or
// of its label prefix, from a dynamic run calls f(id, false) before it copies
// the run and f(id, true) after. The calls hold no latch, except in the last
// attempt of [NodeStore.Read], which holds the node page's shared latch. A nil
// f removes it. Test-only seam (rmp #3940).
func SetOnRunCopy(s *NodeStore, f func(id uint64, copied bool)) {
	if f == nil {
		s.onRunCopy.Store(nil)
		return
	}
	s.onRunCopy.Store(&f)
}

// Step is the type of the steps of [SetOnStep].
type Step = step

// The steps of [SetOnStep].
const (
	StepRestore = stepRestore
	StepPurge   = stepPurge
	StepRelRun  = stepRelRun
	StepChain   = stepChain
	StepRetire  = stepRetire
	StepFree    = stepFree

	StepRelRunCopied = stepRelRunCopied
)

// runFill is what [FillRuns] writes in a run buffer: no word of a test body has
// this value.
const runFill = 0xF1F2F3F4F5F6F7F8

// FillRuns overwrites the run buffer that partial node reads through b copy into,
// so that [CopiedWords] tells what a read copied (rmp #4174).
func FillRuns(b *VisBuffer) {
	run := &b.nodeBuf().run
	for i := range run {
		run[i] = runFill
	}
}

// CopiedWords returns the number of body words, the run header left out, that
// were copied into b's run buffer since [FillRuns].
func CopiedWords(b *VisBuffer) (n int) {
	for _, w := range b.nodeBuf().run[DynRunHeaderBytes/8:] {
		if w != runFill {
			n++
		}
	}
	return n
}

// RunPayload is [runPayload].
func RunPayload(run []uint64, n int) []byte { return runPayload(run, n) }

// OrderMarkedEntries is [markedEntries].
const OrderMarkedEntries = markedEntries

// SetPurgeLimits makes the purge over s take steps for a version with more than pages
// chain pages, or chain pages on more than maps space-map pages (rmp #4057).
func SetPurgeLimits(s *DynStore, pages, maps int) { s.purgeLimits.Store(&[2]int{pages, maps}) }

// SetOnStep installs f as s's step hook, called at each step with the id of the
// node or relationship concerned, holding no page latch. A nil f removes it.
// Test-only seam (rmp #3942).
func SetOnStep(s *DynStore, f func(at Step, id uint64)) {
	if f == nil {
		s.onStep.Store(nil)
		return
	}
	s.onStep.Store(&f)
}

// SlotCheck copies the slot of node id from s in an optimistic section and
// returns a check of that copy: same reports whether the slot still holds the
// copied words ([NodeStore.slotUnchanged]), and byVersion whether the
// page's optimistic version answered without a new copy. Test-only seam (task
// 3604).
func SlotCheck(ctx context.Context, s *NodeStore, id uint64) (func() (same, byVersion bool, err error), error) {
	var w, check [NodeSlotWords]uint64
	var sl NodeSlot
	sc, err := s.readSlotSection(ctx, nil, id, &w, &sl)
	if err != nil {
		return nil, err
	}
	return func() (bool, bool, error) {
		byVersion := s.io.unchangedSince(sc)
		same, err := s.slotUnchanged(ctx, nil, id, &w, &check)
		return same, byVersion, err
	}, nil
}

// SetBeforeReclaimScan installs f as r's scan hook: every pass calls it after
// it sampled the reader horizon and before it locks the queue. A nil f removes
// it. Test-only seam (rmp #3949).
func SetBeforeReclaimScan(r *PageReclaimer, f func()) {
	if f == nil {
		r.beforeScan.Store(nil)
		return
	}
	r.beforeScan.Store(&f)
}

// ReclaimPass runs one pass of r on the calling goroutine and returns the
// number of pages it freed. r's worker must not be running. Test-only seam
// (rmp #3949).
func ReclaimPass(ctx context.Context, r *PageReclaimer) (int, error) {
	return r.pass(ctx, reclaimPassPages)
}

// SetOnCreateSubtree installs f as s's hook after the creation of a dense
// sub-tree, whose first entry is not inserted yet: f runs on the goroutine that
// creates it, with the node's id. A nil f removes it. Test-only seam (rmp
// #3967).
func SetOnCreateSubtree(s *DenseStore, f func(node uint64)) {
	if f == nil {
		s.onCreateSubtree.Store(nil)
		return
	}
	s.onCreateSubtree.Store(&f)
}

// SetReclaimPassFault installs f, whose error ends every pass of r. Test-only seam
// (rmp #3948).
func SetReclaimPassFault(r *PageReclaimer, f func() error) { r.passFault.Store(&f) }
