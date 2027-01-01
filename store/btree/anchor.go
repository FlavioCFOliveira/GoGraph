package btree

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Bulk-load anchors (rmp #3744).
//
// A bulk load builds its pages bottom-up, unreachable, one SMO record per page
// (bulk.go): each page is ALLOCATED by the record that initialises it, and the
// tree names none of them until the root-grow record that publishes the load.
// A load that fails retires them in SYS PAGE_RETIRE records; a load cut by a
// crash or by a fail-stop that refuses those records would leave them
// ALLOCATED and named by nothing, for ever.
//
// So a load of an index.bin tree holds one anchor slot of the index.bin meta
// page (pagefile.MetaSlotBulkAnchorFirst, pagefile.MetaBulkAnchorSlots slots),
// written in the records of the load itself:
//
//   - the record that initialises the first page of a level — always the
//     highest level built so far — sets the slot to that page. Every page of
//     the load is then reachable from the slot, the way Release walks a tree:
//     down the leftmost children of each level's first page and along the
//     right-sibling links, each set in the record that initialises the page;
//   - the root-grow record that publishes the load clears the slot, so the
//     pages move from the anchor to the tree atomically;
//   - an aborted load marks its pages RETIRED, clears the slot in a SYS
//     META_SET record, and only then hands the pages to the Reclaimer, so no
//     page a slot still names is ever freed;
//   - after a crash, [Directory.ResumeReleases] retires the pages of every
//     slot still set and clears it (the protocol of an interrupted release,
//     with the anchor in place of the RELEASING entry).
//
// The anchor is the pattern of the statistics chain in progress (props.bin
// meta slot 0 statsPendingChain, §12.8): a meta slot names an unpublished
// structure, and recovery retires whatever the slot still names.

// takeAnchor returns a free anchor slot, or 0 for a file without anchors
// (dense.bin). It first retires the pages of every slot a failed abort lost
// (loseAnchor), freeing each slot whose retirement succeeds. With no slot
// free and every slot lost it returns ErrNoAnchorSlot, wrapping the last
// retirement error; otherwise it waits for a slot, bounded by ctx.
func (e *env) takeAnchor(ctx context.Context) (int, error) {
	if e.anchors == nil {
		return 0, nil
	}
	lostAll, err := e.reclaimLost(ctx)
	select {
	case slot := <-e.anchors:
		return slot, nil
	default:
	}
	if lostAll {
		return 0, fmt.Errorf("%w: %w", ErrNoAnchorSlot, err)
	}
	select {
	case slot := <-e.anchors:
		return slot, nil
	case <-ctx.Done():
		return 0, fmt.Errorf("btree: bulk-load anchor slot: %w", ctx.Err())
	}
}

// putAnchor returns slot, which names no page, to the free slots.
func (e *env) putAnchor(slot int) {
	if slot != 0 {
		e.anchors <- slot
	}
}

// loseAnchor records that slot still names the pages of an aborted load
// whose retirement failed (anchor is the page it names): the slot is neither
// free nor in use until reclaimLost retires the pages.
func (e *env) loseAnchor(slot int, anchor uint64) {
	e.lostMu.Lock()
	e.lost = append(e.lost, lostAnchor{slot: slot, anchor: anchor})
	e.lostMu.Unlock()
}

// lostAnchor is a slot a failed abort left set.
type lostAnchor struct {
	slot   int
	anchor uint64
}

// reclaimLost tries once to retire the pages of each lost slot and returns
// every slot it retired to the free slots. Each slot is taken off the lost
// list while it is retired, so no two goroutines retire one slot; a slot
// whose retirement fails goes back. lostAll reports that every slot is lost,
// so no running load can free one; err is the last retirement error. With
// nothing lost it costs one uncontended lock.
func (e *env) reclaimLost(ctx context.Context) (lostAll bool, err error) {
	e.lostMu.Lock()
	n := len(e.lost)
	e.lostMu.Unlock()
	for range n {
		e.lostMu.Lock()
		if len(e.lost) == 0 {
			e.lostMu.Unlock()
			break
		}
		la := e.lost[0]
		e.lost = e.lost[1:]
		e.lostMu.Unlock()
		if rerr := e.retireAnchored(ctx, la.slot, la.anchor); rerr != nil {
			err = rerr
			e.lostMu.Lock()
			e.lost = append(e.lost, la)
			e.lostMu.Unlock()
			continue
		}
		e.putAnchor(la.slot)
	}
	e.lostMu.Lock()
	lostAll = len(e.lost) == pagefile.MetaBulkAnchorSlots
	e.lostMu.Unlock()
	return lostAll, err
}

// clearAnchor sets anchor slot to 0 in one SYS META_SET record.
func (e *env) clearAnchor(ctx context.Context, slot int) error {
	s, err := e.newSMO(ctx)
	if err != nil {
		return err
	}
	defer e.release(s)
	pe, err := e.lockPage(ctx, s, pagefile.MetaPageNo)
	if err != nil {
		return err
	}
	if err := pe.metaSet(slot, 0); err != nil {
		return err
	}
	return e.commitRecord(s, wal.RecSys, wal.AppendSysMain(s.main[:0], wal.SysMetaSet, nil))
}

// resumeBulkLoads retires the pages of every bulk load a crash interrupted:
// each anchor slot of the meta page that is set names the first page of the
// highest level of a load that was neither published nor fully aborted.
func (dir *Directory) resumeBulkLoads(ctx context.Context) error {
	e := dir.env
	pe, _ := e.edits.Get().(*pageEdit)
	if pe == nil {
		pe = new(pageEdit)
	}
	defer e.done(pe)
	t := Tree{env: e}
	if err := t.copyPage(ctx, pagefile.MetaPageNo, &pe.img); err != nil {
		return err
	}
	var anchors [pagefile.MetaBulkAnchorSlots]uint64
	for i := range anchors {
		w, _ := pagefile.MetaSlotWord(pagefile.MetaSlotBulkAnchorFirst + i)
		anchors[i] = le.Uint64(pe.img[8*w:])
	}
	for i, anchor := range anchors {
		if anchor == 0 {
			continue
		}
		slot := pagefile.MetaSlotBulkAnchorFirst + i
		if err := e.retireAnchored(ctx, slot, anchor); err != nil {
			return fmt.Errorf("btree: resume bulk load of anchor slot %d: %w", slot, err)
		}
	}
	return nil
}

// retireAnchored marks every page reachable from anchor RETIRED, clears
// anchor slot slot and only then hands the pages to the Reclaimer, walking
// them a second time (as Directory.Release does) rather than keeping a list.
// The tree is the anchor page's owner, whose shape follows from its id
// (§12.1). A page already RETIRED (an abort cut after some of its records)
// stays as it is. An anchor equal to the owner's current root is corruption:
// a published root is never an anchor, and retiring it would free a live
// tree. It returns nil once the slot is clear: when the hand-over walk
// fails, [Directory.FinishReleases] goes on with it.
func (e *env) retireAnchored(ctx context.Context, slot int, anchor uint64) error {
	if !e.checkPage(anchor) {
		return corrupt(e.kind, pagefile.MetaPageNo, "bulk-load anchor outside the file or reserved")
	}
	pe, _ := e.edits.Get().(*pageEdit)
	if pe == nil {
		pe = new(pageEdit)
	}
	probe := Tree{env: e}
	err := probe.copyPage(ctx, anchor, &pe.img)
	owner := imgNode(&pe.img).owner
	var root uint64
	if err == nil && owner > 0 && owner < MaxTrees {
		dirPage, w := dirLocation(uint32(owner))
		if err = probe.copyPage(ctx, dirPage, &pe.img); err == nil {
			root = le.Uint64(pe.img[8*w:])
		}
	}
	e.done(pe)
	if err != nil {
		return err
	}
	if owner == 0 || owner >= MaxTrees || (owner > uint64(TreeFreeRelIDs) && owner < uint64(FirstUserTree)) {
		return corrupt(e.kind, anchor, "bulk-load anchor page owner is not a tree id")
	}
	if root == anchor {
		return corrupt(e.kind, anchor, "bulk-load anchor is its tree's current root")
	}
	id := uint32(owner)
	d, system := SystemDescriptor(id)
	if !system {
		d = Descriptor{Layout: LayoutSlotted, KeyFormat: KeyBytes}
	}
	t := Tree{env: e, desc: d, owner: owner, id: id, where: rootInDirectory}
	if err := t.walkPages(ctx, anchor, func(batch []uint64) error { return e.markRetired(ctx, batch) }); err != nil {
		return err
	}
	if err := e.clearAnchor(ctx, slot); err != nil {
		return err
	}
	// The slot names nothing now, and the anchor may be freed and reused at once: the caller must
	// not come back with it. FinishReleases reports the error if it lasts.
	_ = e.handOver(ctx, pageWalk{tree: &t, at: anchor, lvl: -1})
	return nil
}
