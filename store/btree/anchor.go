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

// takeAnchor waits for a free anchor slot. It returns 0 for a file without
// anchors (dense.bin).
func (e *env) takeAnchor(ctx context.Context) (int, error) {
	if e.anchors == nil {
		return 0, nil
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
// anchor slot slot and hands the pages to the Reclaimer. The tree is the
// anchor page's owner, whose shape follows from its id (§12.1). A page
// already RETIRED (an abort cut after some of its records) stays as it is.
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
	e.done(pe)
	if err != nil {
		return err
	}
	if owner == 0 || owner >= MaxTrees || (owner > uint64(TreeFreeRelIDs) && owner < uint64(FirstUserTree)) {
		return corrupt(e.kind, anchor, "bulk-load anchor page owner is not a tree id")
	}
	id := uint32(owner)
	d, system := SystemDescriptor(id)
	if !system {
		d = Descriptor{Layout: LayoutSlotted, KeyFormat: KeyBytes}
	}
	t := Tree{env: e, desc: d, owner: owner, id: id, where: rootInDirectory}
	var pages []uint64
	if err := t.walkPages(ctx, anchor, func(batch []uint64) error {
		pages = append(pages, batch...)
		return e.markRetired(ctx, batch)
	}); err != nil {
		return err
	}
	if err := e.clearAnchor(ctx, slot); err != nil {
		return err
	}
	e.retire(pages...)
	return nil
}
