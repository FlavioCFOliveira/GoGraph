package btree

import (
	"context"
	"errors"
	"fmt"
	"iter"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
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
}

// emptyRoot returns the root page of t when t is empty: 0 for a tree without
// root, or its root leaf when that leaf holds no entry. A non-empty tree
// yields ErrNotEmpty.
func (t *Tree) emptyRoot(ctx context.Context) (uint64, error) {
	e := t.env
	var p path
	failed := pagecache.UnmappedFrame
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
			failed, err = p.holder.f, errRestart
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
			failed, err = leaf.r.f, errRestart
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
// It fails with ErrNotEmpty, ErrUnsorted, ErrEntryTooLarge or ErrInvalidKey
// (the entry's checks), ErrTooTall, src's error, or ctx's error; on failure
// every page built so far is handed to the Reclaimer and the tree is unchanged.
// BulkLoad must not run concurrently with other writers of the same tree.
func (t *Tree) BulkLoad(ctx context.Context, src iter.Seq2[Entry, error]) error {
	old, err := t.emptyRoot(ctx)
	if err != nil {
		return err
	}
	b := &bulk{t: t}
	// Pooled: a stack array captured by the range-over-func loop body moves
	// to the heap, one ~4 KiB allocation per load.
	buf := t.env.getBuf()
	defer t.env.putBuf(buf)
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
				return nil
			}
			if err = t.publishRoot(ctx, old, root); err == nil {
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
	// The abort must run to the end even when ctx ended the load: the pages
	// built so far are ALLOCATED and unreachable, and only the abort marks
	// them RETIRED; skipped, they would leak for good (no space-map audit
	// exists). Its waits are WAL credits and latches of unreachable pages.
	if aerr := b.abort(context.WithoutCancel(ctx)); aerr != nil {
		return errors.Join(err, aerr)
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
	s, err := e.newSMO(ctx)
	if err != nil {
		return nil, err
	}
	defer e.release(s)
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
		if _, err := e.addMeta(ctx, s, pages, nil); err != nil {
			return err
		}
		if err := e.commit(s, t.id, wal.SMOSubTreeCreate); err != nil {
			return err
		}
		e.detach(s, pe)
		out = pe
		return nil
	})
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
		n := pe.node()
		if top {
			err = pe.putWord(8*wShape, shapeWord(n.level, t.desc, nodeFlagRoot))
		}
		if err == nil {
			err = pe.rebuild()
		}
		if err == nil {
			err = e.commit(s, t.id, wal.SMOSubTreeCreate)
		}
		page := pe.r.page
		e.release(s)
		if err != nil {
			return 0, err
		}
		if top {
			return page, nil
		}
	}
	return 0, ErrTooTall
}

// abort releases the pages still latched and retires every page built.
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
			if err := t.retireLevel(ctx, first, i); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// retireLevel retires the chain of pages of level lvl starting at first:
// each batch is marked RETIRED in SYS PAGE_RETIRE records, then handed to the
// Reclaimer (retire.go).
func (t *Tree) retireLevel(ctx context.Context, first uint64, lvl int) error {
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
		if err := e.markRetired(ctx, batch[:nb]); err != nil {
			return err
		}
		e.retire(batch[:nb]...)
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
func (t *Tree) publishRoot(ctx context.Context, old, root uint64) error {
	e := t.env
	if err := e.prefaultMaps(ctx, t.holderMeta(), old); err != nil {
		return err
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
		meta, err := e.addMeta(ctx, s, nil, []uint64{t.holderMeta()})
		if err != nil {
			return err
		}
		holder = meta[0]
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
