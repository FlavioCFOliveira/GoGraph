package storecheck

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Bulk-load anchors (docs/storage-format-v1.md §5.2, rmp #3744, #3756).
//
// index.bin meta slots pagefile.MetaSlotBulkAnchorFirst to
// MetaSlotBulkAnchorFirst+MetaBulkAnchorSlots-1 each name the anchor page of
// one unpublished bulk load: the first page of the highest level built so
// far. A cleanly closed store keeps a slot set when the load's abort could
// not retire its pages without stopping the store; the next open retires
// them (store/btree anchor.go). The checker claims the pages a slot reaches
// as that pending load's, the way it walks a RELEASING tree: every level from
// the anchor's down, through the first page's leftmost child and the
// right-sibling links, each page a B+tree page of the anchor page's owner,
// with the shape its tree id implies (§12.1), ALLOCATED or RETIRED. Entries
// are not checked: the load's last page of each level holds whatever was
// logged when the load stopped.

// isAnchorSlot reports whether index.bin meta slot i is a bulk-load anchor.
func isAnchorSlot(i int) bool {
	return i >= pagefile.MetaSlotBulkAnchorFirst && i < pagefile.MetaSlotBulkAnchorFirst+pagefile.MetaBulkAnchorSlots
}

// checkAnchors walks the pages of every set bulk-load anchor slot.
func (c *checker) checkAnchors() error {
	s := c.s2
	const k = pagefile.FileKindIndex
	if !s.metaOK[k] {
		return nil
	}
	for i := range pagefile.MetaBulkAnchorSlots {
		slot := pagefile.MetaSlotBulkAnchorFirst + i
		anchor := s.meta[k].Slots[slot]
		if anchor == 0 {
			continue
		}
		if err := c.tick(); err != nil {
			return err
		}
		c.walkAnchor(slot, anchor)
	}
	return nil
}

// walkAnchor claims and checks the pages reachable from anchor slot slot,
// which names page anchor.
func (c *checker) walkAnchor(slot int, anchor uint64) {
	const k = pagefile.FileKindIndex
	off := int64(64 + 8*slot)
	if anchor >= c.pages[k] || pagefile.IsReservedPage(k, anchor) {
		c.addPage(KindMeta, k, pagefile.MetaPageNo, off, "bulk-load anchor slot %d names page %d, outside the file (%d pages) or reserved", slot, anchor, c.pages[k])
		return
	}
	if !c.usable(k, anchor) {
		return // level 1 reported the page
	}
	var p page
	if err := c.readPage(k, anchor, &p); err != nil {
		c.addPage(KindMeta, k, pagefile.MetaPageNo, off, "bulk-load anchor slot %d: read page %d: %v", slot, anchor, err)
		return
	}
	h := decodeNodeHdr(&p)
	if h.typ != pagefile.PageTypeBTreeLeaf && h.typ != pagefile.PageTypeBTreeInternal {
		c.addPage(KindMeta, k, pagefile.MetaPageNo, off, "bulk-load anchor slot %d names page %d of type %d, not a B+tree page", slot, anchor, h.typ)
		return
	}
	id := h.owner
	if id == 0 || id >= btree.MaxTrees || (id > uint64(btree.TreeFreeRelIDs) && id < uint64(btree.FirstUserTree)) {
		c.addPage(KindMeta, k, pagefile.MetaPageNo, off, "bulk-load anchor slot %d names page %d owned by %d, not a tree id", slot, anchor, id)
		return
	}
	d, system := btree.SystemDescriptor(uint32(id))
	if !system {
		d = btree.Descriptor{Layout: btree.LayoutSlotted, KeyFormat: btree.KeyBytes}
	}
	spec := treeSpec{k: k, owner: id, desc: d, name: fmt.Sprintf("bulk-load anchor slot %d (tree %d)", slot, id), retiredOK: true}
	w := &treeWalk{c: c, spec: spec}
	first, lvl := anchor, int(h.level)
	for ; lvl >= 0; lvl-- {
		next, ok := w.walkLevel(first, lvl)
		if !ok {
			return
		}
		if lvl > 0 {
			first = next
		}
	}
}

// walkLevel claims and checks the chain of level lvl starting at first, and
// returns first's leftmost child (the next level's first page). ok is false
// when the walk cannot go on.
func (w *treeWalk) walkLevel(first uint64, lvl int) (uint64, bool) {
	c, s := w.c, w.spec
	var leftmost, prev uint64
	for pg, n := first, uint64(0); pg != 0; n++ {
		if pg >= c.pages[s.k] || pagefile.IsReservedPage(s.k, pg) || n >= c.pages[s.k] {
			c.addPage(KindBTree, s.k, prev, btOffRight, "%s: level %d page %d outside the file (%d pages) or reserved", s.name, lvl, pg, c.pages[s.k])
			return 0, false
		}
		if !c.claim(s.k, pg, s.name) {
			return 0, false // a cycle, or a page a tree also reaches
		}
		c.checkReachedCode(s.k, pg, s.name, s.retiredOK)
		if !c.usable(s.k, pg) {
			return 0, false // level 1 reported the page
		}
		buf := &w.bufs[0]
		if err := c.readPage(s.k, pg, buf); err != nil {
			c.addPage(KindBTree, s.k, pg, -1, "%s: read: %v", s.name, err)
			return 0, false
		}
		c.rep.Stats.TreePages++
		h := decodeNodeHdr(buf)
		if reason := w.conforms(&h, lvl); reason != "" {
			c.addPage(KindBTree, s.k, pg, 32, "%s: %s", s.name, reason)
			return 0, false
		}
		if h.left != prev {
			c.addPage(KindBTreeSibling, s.k, pg, btOffLeft, "%s: left sibling %d, want %d", s.name, h.left, prev)
		}
		if pg == first {
			leftmost = h.leftmost
		}
		prev, pg = pg, h.right
	}
	return leftmost, true
}
