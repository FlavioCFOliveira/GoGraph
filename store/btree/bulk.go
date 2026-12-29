package btree

import (
	"context"
	"errors"
	"fmt"
	"iter"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Bulk-load fill factors: leaves 90 %, internal pages 70 % of the body
// (PostgreSQL REL_18_7 BTREE_DEFAULT_FILLFACTOR and BTREE_NONLEAF_FILLFACTOR,
// src/include/access/nbtree.h), leaving room for later inserts without an
// immediate split.
const (
	bulkLeafFill  = bodyBytes * 90 / 100
	bulkInnerFill = bodyBytes * 70 / 100
)

// bulkLevel is the page of one level being filled: exclusively latched,
// unreachable, its INIT already logged.
type bulkLevel struct {
	cur   *pageEdit
	first uint64
}

// bulk is the state of one BulkLoad.
type bulk struct {
	t      *Tree
	levels [MaxTreeHeight]bulkLevel
	last   [maxKeyBuf]byte
	lastN  int
	any    bool
	// slot is the anchor slot the load holds (anchor.go); 0 for a tree of
	// dense.bin, which has none.
	slot int
	// anchor is the page slot names durably: 0 until the first page's
	// record is logged.
	anchor uint64
}

// emptyRoot returns the root page of t when t is empty: 0 for a tree without
// root, or its root leaf when that leaf holds no entry. A non-empty tree
// yields ErrNotEmpty.
func (t *Tree) emptyRoot(ctx context.Context) (uint64, error) {
	e := t.env
	var p path
	var failed waitFrame
	var key [maxKeyBuf]byte
	k := key[:0]
	if t.desc.Layout == LayoutFixed {
		k = key[:t.desc.KeyWidth]
	}
	for attempt := 0; ; attempt++ {
		err := t.descend(ctx, k, 0, modeFor(attempt), &p, &failed)
		var root uint64
		switch {
		case errors.Is(err, errEmpty):
			if e.valid(&p.holder) {
				e.releasePath(&p)
				return 0, nil
			}
			failed, err = p.holder.waitFrame(), errRestart
		case err == nil:
			leaf := p.last()
			empty := p.depth == 1 && leaf.n.count == 0
			root = leaf.r.page
			if e.valid(&leaf.r) {
				e.releasePath(&p)
				if !empty {
					return 0, ErrNotEmpty
				}
				return root, nil
			}
			failed, err = leaf.r.waitFrame(), errRestart
		}
		e.releasePath(&p)
		if !errors.Is(err, errRestart) {
			return 0, err
		}
		if err := e.backoff(ctx, attempt, failed); err != nil {
			return 0, err
		}
	}
}

// BulkLoad builds the tree bottom-up from src, which yields entries in
// strictly ascending key order, then publishes its root in one SMO record
// (root grow). The tree must be empty (no root, or an empty root leaf, which
// is retired). Pages are filled to 90 % (leaves) and 70 % (internal pages);
// each page is built unreachable and logged as SMO records of kind 6
// (sub-tree create) as it is allocated and when it is complete.
//
// A load of an index.bin tree holds one of the pagefile.MetaBulkAnchorSlots
// anchor slots of the meta page for its duration, waiting (bounded by ctx)
// while every slot is taken; the slot names its unpublished pages, so a crash
// or a fail-stop during the load leaves none of them allocated after the next
// open (anchor.go, rmp #3744).
//
// It fails with ErrNotEmpty, ErrUnsorted, ErrEntryTooLarge or ErrInvalidKey
// (the entry's checks), ErrTooTall, src's error, or ctx's error; on failure
// every page built so far is handed to the Reclaimer and the tree is
// unchanged. When retiring them fails too, the pages of an index.bin tree stay
// named by the load's anchor slot, which is lost until a later BulkLoad or
// the next open retires them; with every slot lost and their pages still not
// retirable, BulkLoad fails with ErrNoAnchorSlot. BulkLoad must not run
// concurrently with other writers of the same tree.
func (t *Tree) BulkLoad(ctx context.Context, src iter.Seq2[Entry, error]) error {
	old, err := t.emptyRoot(ctx)
	if err != nil {
		return err
	}
	b := &bulk{t: t}
	if t.where == rootInDirectory {
		if b.slot, err = t.env.takeAnchor(ctx); err != nil {
			return err
		}
	}
	returned := false
	defer func() {
		if !returned {
			// src or a method of ctx panicked: the pages built so far are latched
			// and unreachable. The panic goes on; a failed abort leaves them to the
			// anchor slot.
			_ = b.abort(context.WithoutCancel(ctx))
		}
	}()
	err = t.bulkLoad(ctx, b, old, src)
	returned = true
	if err == nil {
		return nil
	}
	// The abort must run to the end even when ctx ended the load: the pages
	// built so far are ALLOCATED and unreachable, and only the abort (or,
	// for an anchored load, the next open) marks them RETIRED; skipped, the
	// pages of a dense.bin load would leak for good (no space-map audit
	// exists). Its waits are WAL credits and latches of unreachable pages.
	if aerr := b.abort(context.WithoutCancel(ctx)); aerr != nil {
		return errors.Join(err, aerr)
	}
	return err
}

// bulkLoad builds and publishes the tree of [Tree.BulkLoad] with b. After an
// error the caller aborts b.
func (t *Tree) bulkLoad(ctx context.Context, b *bulk, old uint64, src iter.Seq2[Entry, error]) error {
	// Pooled: a stack array captured by the range-over-func loop body moves
	// to the heap, one ~4 KiB allocation per load.
	buf := t.env.getBuf()
	defer t.env.putBuf(buf)
	var err error
	for ent, serr := range src {
		if serr != nil {
			err = serr
			break
		}
		if err = ctx.Err(); err != nil {
			break
		}
		if err = t.checkEntry(ent); err != nil {
			break
		}
		if b.any && t.cmpKeys(ent.Key, b.last[:b.lastN]) <= 0 {
			err = ErrUnsorted
			break
		}
		if err = b.add(ctx, 0, ent.Key, t.encodeLeaf(buf[:0], ent), 0); err != nil {
			break
		}
		b.lastN, b.any = copy(b.last[:], ent.Key), true
	}
	if err == nil {
		var root uint64
		if root, err = b.finish(ctx); err == nil {
			if root == 0 {
				b.putSlot() // nothing was built: the slot was never written
				return nil
			}
			if err = t.publishRoot(ctx, old, root, b.slot); err == nil {
				b.putSlot() // the publish record cleared it
				if old != 0 {
					t.env.retire(old)
				}
				return nil
			}
			if errors.Is(err, errRestart) {
				err = ErrNotEmpty
			}
		}
	}
	return err
}

// fits reports whether an entry of size bytes may still go to level lvl's
// current page under the fill factor; an empty page takes any entry.
func (b *bulk) fits(lvl, size int) bool {
	pe := b.levels[lvl].cur
	n := pe.node()
	if n.count == 0 {
		return true
	}
	fill := bulkInnerFill
	if lvl == 0 {
		fill = bulkLeafFill
	}
	if n.layout == LayoutFixed {
		return (int(n.count)+1)*int(n.entryWidth) <= fill
	}
	used := (PageSize - int(n.upper)) + 2*(int(n.count)+1) + size
	return used <= fill
}

// add appends one entry to level lvl. For a leaf, ent is the encoded leaf
// entry; for an internal level, ent is the encoded separator entry whose child
// is child, which becomes the leftmost child of a new page when the entry
// does not fit the current one.
func (b *bulk) add(ctx context.Context, lvl int, key, ent []byte, child uint64) error {
	if lvl >= MaxTreeHeight {
		return ErrTooTall
	}
	t := b.t
	L := &b.levels[lvl]
	if L.cur == nil {
		var leftmost uint64
		if lvl > 0 {
			leftmost = b.levels[lvl-1].first
		}
		pe, err := b.newPage(ctx, lvl, nil, leftmost)
		if err != nil {
			return err
		}
		L.cur, L.first = pe, pe.r.page
	}
	if !b.fits(lvl, len(ent)) {
		var leftmost uint64
		if lvl > 0 {
			leftmost = child
		}
		pe, err := b.newPage(ctx, lvl, L.cur, leftmost)
		if err != nil {
			return err
		}
		L.cur = pe
		var sepBuf [maxEditStack]byte
		sep := t.encodeInner(sepBuf[:0], key, pe.r.page)
		if err := b.add(ctx, lvl+1, key, sep, pe.r.page); err != nil {
			return err
		}
		if lvl > 0 {
			return nil // the separator's child is the new page's leftmost
		}
	}
	n := L.cur.node()
	return insertAt(L.cur, &n, int(n.count), ent)
}

// newPage allocates the next page of level lvl and logs it (SMO kind 6) with
// INIT. When prev is set, the record also completes prev: its right link is
// set to the new page and its whole image is logged as a rebuild, then prev
// is released. The new page stays exclusively latched for filling.
func (b *bulk) newPage(ctx context.Context, lvl int, prev *pageEdit, leftmost uint64) (*pageEdit, error) {
	t := b.t
	e := t.env
	// The first page of a level is the highest level's first page: an
	// anchored load points its slot at it in the page's own record.
	anchorIt := b.slot != 0 && prev == nil
	var extra []uint64
	if anchorIt {
		extra = []uint64{pagefile.MetaPageNo}
		if err := e.prefaultMaps(ctx, pagefile.MetaPageNo); err != nil {
			return nil, err
		}
	}
	s, err := e.newSMO(ctx)
	if err != nil {
		return nil, err
	}
	defer e.release(s)
	returned := false
	defer func() {
		if !returned && prev != nil && s.find(prev.r.page) == prev {
			b.dropCurrent(prev) // a panic: s, released next, holds prev
		}
	}()
	var out *pageEdit
	err = e.newPages(ctx, t.hint(), 1, func(pages []allocPage) error {
		pe, err := e.take(s, &pages[0])
		if err != nil {
			return err
		}
		var left uint64
		if prev != nil {
			left = prev.r.page
			if err := e.adopt(s, prev); err != nil {
				return err
			}
			if err := prev.putWord(8*wRight, pages[0].al.Page); err != nil {
				return err
			}
			if err := prev.rebuild(); err != nil {
				return err
			}
		}
		if err := pe.initPage(uint8(lvl), t.desc, t.owner, left, 0, leftmost, 0); err != nil { //nolint:gosec // G115: lvl < MaxTreeHeight
			return err
		}
		meta, err := e.addMeta(ctx, s, pages, extra)
		if err != nil {
			return err
		}
		if anchorIt {
			if err := meta[0].metaSet(b.slot, pages[0].al.Page); err != nil {
				return err
			}
		}
		if err := e.commit(s, t.id, wal.SMOSubTreeCreate); err != nil {
			return err
		}
		if anchorIt {
			b.anchor = pages[0].al.Page
		}
		e.detach(s, pe)
		out = pe
		return nil
	})
	returned = true
	if err != nil {
		if prev != nil && s.find(prev.r.page) == nil {
			// prev was never adopted; it stays with its level.
			return nil, err
		}
		if prev != nil {
			// prev was adopted and is released with s: forget it.
			e.detach(s, prev)
			prev.restore()
			e.close(&prev.r)
			e.done(prev)
			b.dropCurrent(prev)
		}
		return nil, err
	}
	return out, nil
}

// dropCurrent forgets pe as the current page of its level (it was released).
func (b *bulk) dropCurrent(pe *pageEdit) {
	for i := range b.levels {
		if b.levels[i].cur == pe {
			b.levels[i].cur = nil
		}
	}
}

// finish completes every level's last page bottom-up, marks the top page
// ROOT, and returns the root page (0 when nothing was loaded).
func (b *bulk) finish(ctx context.Context) (uint64, error) {
	t := b.t
	e := t.env
	for lvl := range MaxTreeHeight {
		L := &b.levels[lvl]
		if L.cur == nil {
			return 0, nil
		}
		top := lvl+1 == MaxTreeHeight || b.levels[lvl+1].cur == nil
		pe := L.cur
		s, err := e.newSMO(ctx)
		if err != nil {
			return 0, err
		}
		if err := e.adopt(s, pe); err != nil {
			e.release(s)
			return 0, err
		}
		L.cur = nil
		page := pe.r.page
		if err := b.finishPage(s, pe, top); err != nil {
			return 0, err
		}
		if top {
			return page, nil
		}
	}
	return 0, ErrTooTall
}

// putSlot returns the load's anchor slot, which names no page, to the free
// slots.
func (b *bulk) putSlot() {
	b.t.env.putAnchor(b.slot)
	b.slot, b.anchor = 0, 0
}

// finishPage logs pe, adopted by s, as the last page of its level — the root when
// top — and releases s.
func (b *bulk) finishPage(s *smo, pe *pageEdit, top bool) error {
	t := b.t
	defer t.env.release(s)
	if top {
		n := pe.node()
		if err := pe.putWord(8*wShape, shapeWord(n.level, t.desc, nodeFlagRoot)); err != nil {
			return err
		}
	}
	if err := pe.rebuild(); err != nil {
		return err
	}
	return t.env.commit(s, t.id, wal.SMOSubTreeCreate)
}

// abort releases the pages still latched and retires every page built: the
// pages are marked RETIRED, the anchor slot is cleared, and only then are the
// pages handed to the Reclaimer, in a second walk of the levels (no page list
// is kept), so no page the slot still names is freed. When marking or
// clearing fails, the pages stay named by the slot (or RETIRED) and the slot
// is lost: the next takeAnchor or the next open retires them (anchor.go).
// When the hand-over walk fails, the pages stay RETIRED and the Reclaimer's
// scan of the space maps finds them at the next open.
func (b *bulk) abort(ctx context.Context) error {
	t := b.t
	e := t.env
	for i := range b.levels {
		if pe := b.levels[i].cur; pe != nil {
			pe.restore()
			e.close(&pe.r)
			e.done(pe)
			b.levels[i].cur = nil
		}
	}
	var errs []error
	for i := range b.levels {
		if first := b.levels[i].first; first != 0 {
			if err := t.retireLevel(ctx, first, i, true); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if len(errs) == 0 && b.anchor != 0 {
		if err := e.clearAnchor(ctx, b.slot); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		if b.anchor != 0 {
			e.loseAnchor(b.slot, b.anchor)
			b.slot, b.anchor = 0, 0
		} else {
			b.putSlot()
		}
		return errors.Join(errs...)
	}
	b.putSlot()
	for i := range b.levels {
		if first := b.levels[i].first; first != 0 {
			if err := t.retireLevel(ctx, first, i, false); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// retireLevel walks the chain of pages of level lvl starting at first: with
// mark set it marks them RETIRED in SYS PAGE_RETIRE records (retire.go);
// otherwise it hands them, already RETIRED, to the Reclaimer.
func (t *Tree) retireLevel(ctx context.Context, first uint64, lvl int, mark bool) error {
	e := t.env
	pe, _ := e.edits.Get().(*pageEdit)
	if pe == nil {
		pe = new(pageEdit)
	}
	defer e.done(pe)
	var batch [128]uint64
	nb := 0
	flush := func() error {
		if nb == 0 {
			return nil
		}
		if mark {
			if err := e.markRetired(ctx, batch[:nb]); err != nil {
				return err
			}
		} else {
			e.retire(batch[:nb]...)
		}
		nb = 0
		return nil
	}
	limit := e.alloc.Extent()
	for p, i := first, uint64(0); p != 0; i++ {
		if i > limit || !e.checkPage(p) {
			return corrupt(e.kind, p, "B+tree level chain invalid")
		}
		if err := t.copyPage(ctx, p, &pe.img); err != nil {
			return err
		}
		n := imgNode(&pe.img)
		if reason, ok := n.conforms(t.desc, t.owner, lvl); !ok {
			return corrupt(e.kind, p, reason)
		}
		batch[nb] = p
		nb++
		if nb == len(batch) {
			if err := flush(); err != nil {
				return err
			}
		}
		p = n.right
	}
	return flush()
}

// publishRoot sets t's root from old to root in one SMO record (root grow).
// The same record clears anchor slot slot (0: none), so the load's pages pass
// from the anchor to the tree atomically. The record's metadata pages are
// latched in one ascending pass (§15.1): the meta page, the space-map page of
// old and the root-directory page.
func (t *Tree) publishRoot(ctx context.Context, old, root uint64, slot int) error {
	e := t.env
	if err := e.prefaultMaps(ctx, t.holderMeta(), old); err != nil {
		return err
	}
	var oldMap uint64
	if old != 0 {
		_, mp, _, ok := pagefile.SpaceMapLocate(e.kind, old)
		if !ok {
			return corrupt(e.kind, old, "replaced root outside the space map")
		}
		oldMap = mp
	}
	if slot != 0 {
		if err := e.prefaultMaps(ctx, pagefile.MetaPageNo); err != nil {
			return err
		}
	}
	s, err := e.newSMO(ctx)
	if err != nil {
		return err
	}
	defer e.release(s)
	var holder *pageEdit
	if t.where == rootInLayer {
		key := nodeKey(t.node)
		lpe, err := t.forest.layer.lockLeafIn(ctx, key[:], false)
		if errors.Is(err, errEmpty) {
			return fmt.Errorf("%w: dense node %d", ErrTreeNotFound, t.node)
		}
		if err != nil {
			return err
		}
		if err := e.adopt(s, lpe); err != nil {
			t.forest.layer.abandon(lpe)
			return err
		}
		holder = lpe
	} else {
		extra := []uint64{t.holderMeta()}
		if slot != 0 {
			extra = append(extra, pagefile.MetaPageNo)
		}
		if old != 0 {
			extra = append(extra, oldMap)
		}
		meta, err := e.addMeta(ctx, s, nil, extra)
		if err != nil {
			return err
		}
		holder = meta[0]
		if slot != 0 {
			if err := meta[1].metaSet(slot, 0); err != nil {
				return err
			}
		}
	}
	if err := t.setRoot(holder, old, root); err != nil {
		return err
	}
	if old != 0 {
		// The replaced empty root leaf is unlinked by this record.
		if err := e.addRetired(ctx, s, old); err != nil {
			return err
		}
	}
	if err := e.commit(s, t.id, wal.SMORootGrow); err != nil {
		return fmt.Errorf("btree: publish bulk-loaded root: %w", err)
	}
	return nil
}
