package btree

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Durable page retirement (storage format amendment, sprint 382 DECISION 542,
// task 3436, closing 3415 FINDING 4474).
//
// A page a tree unlinks is marked RETIRED — space-map code 3 — in the same
// WAL record that unlinks it, before it is handed to the [Reclaimer]:
//
//   - merge and root shrink: the SMO record that unlinks the page carries the
//     MAP_SET of its space-map page (ALLOCATED → RETIRED);
//   - [Forest.Drop] and [Forest.DropEmpty]: the SMO record that deletes the
//     root-layer entry carries the MAP_SET of every page of the sub-tree;
//   - [Directory.Release]: an SMO record first marks the root-directory entry
//     RELEASING (treeFlags bit 2; the entry keeps its root page), then SYS
//     PAGE_RETIRE records mark every page of the dropped tree RETIRED, then an
//     SMO record clears the entry; only then are the pages handed over. After
//     a crash, [Directory.ResumeReleases] completes every RELEASING entry;
//   - a bulk load's replaced empty root is marked in the root-grow SMO record
//     that publishes the new root; the pages of an aborted bulk load are
//     marked in SYS PAGE_RETIRE records before they are handed over.
//
// The Reclaimer frees a RETIRED page (RETIRED → FREE) once no reader can hold
// its number. After a crash every page still RETIRED is found by scanning the
// space-map pages (one per 1 022 MiB of file), so no retired page leaks.

// treeReleasing is root-directory treeFlags bit 2: a release of the dropped
// tree is in progress (its pages are being marked RETIRED).
const treeReleasing = 1 << 2

// MaxDropPages bounds the pages of a sub-tree [Forest.Drop] removes: all of
// them are marked RETIRED in the drop's SMO record.
const MaxDropPages = 64

// ErrDropTooLarge reports a sub-tree with more than [MaxDropPages] pages, or
// whose pages span more space-map pages than one SMO record holds: nothing is
// changed.
var ErrDropTooLarge = errors.New("btree: sub-tree too large to drop in one record")

// mapRetire marks page RETIRED on the image of its SPACE_MAP page pe (§6
// amendment). The field must be ALLOCATED; with idempotent set, a field
// already RETIRED is left as it is and reported unchanged. Anything else is
// corruption.
func (pe *pageEdit) mapRetire(k pagefile.FileKind, page uint64, idempotent bool) (bool, error) {
	g, mapPage, idx, ok := pagefile.SpaceMapLocate(k, page)
	if !ok || mapPage != pe.r.page {
		return false, corrupt(k, page, "retired page outside its space-map page")
	}
	if pagefile.PageType(pe.img[offType]) != pagefile.PageTypeSpaceMap || le.Uint64(pe.img[offOwner:]) != g {
		return false, corrupt(k, mapPage, "space-map page header mismatch")
	}
	w, shift, ok := pagefile.SpaceMapField(idx)
	if !ok {
		return false, corrupt(k, mapPage, "space-map field out of range")
	}
	word := le.Uint64(pe.img[8*w:])
	switch pagefile.SpaceCodeAt(word, shift) {
	case pagefile.SpaceAllocated:
	case pagefile.SpaceRetired:
		if idempotent {
			return false, nil
		}
		return false, corrupt(k, page, "unlinked page is already RETIRED")
	default:
		return false, corrupt(k, page, "unlinked page is not ALLOCATED in the space map")
	}
	le.PutUint64(pe.img[8*w:], pagefile.WithSpaceCode(word, shift, pagefile.SpaceRetired))
	pe.dirty.add(8*w, 8*w+8)
	pe.ops.MapSet(idx, uint8(pagefile.SpaceRetired))
	return true, nil
}

// addRetired latches the SPACE_MAP pages of pages inside s, ascending and
// after every page s already holds (§15.1: metadata pages last), and marks
// each page RETIRED in them.
func (e *env) addRetired(ctx context.Context, s *smo, pages ...uint64) error {
	var maps [maxSMOBlocks]uint64
	n := 0
	for _, p := range pages {
		_, mp, _, ok := pagefile.SpaceMapLocate(e.kind, p)
		if !ok {
			return corrupt(e.kind, p, "retired page outside the space map")
		}
		if s.find(mp) != nil || slices.Contains(maps[:n], mp) {
			continue
		}
		if n == len(maps) || s.n+n >= maxSMOBlocks {
			return ErrDropTooLarge
		}
		maps[n] = mp
		n++
	}
	slices.Sort(maps[:n])
	for _, mp := range maps[:n] {
		if _, err := e.lockPage(ctx, s, mp); err != nil {
			return err
		}
	}
	for _, p := range pages {
		_, mp, _, _ := pagefile.SpaceMapLocate(e.kind, p)
		if _, err := s.find(mp).mapRetire(e.kind, p, false); err != nil {
			return err
		}
	}
	return nil
}

// markRetired marks pages RETIRED in SYS PAGE_RETIRE records, one per
// space-map page (idempotent: a page already RETIRED is skipped). Each record
// takes its WAL credits before it latches its map page (§15.1, 3390 C8).
func (e *env) markRetired(ctx context.Context, pages []uint64) error {
	sorted := slices.Clone(pages)
	slices.Sort(sorted)
	for i := 0; i < len(sorted); {
		_, mp, _, ok := pagefile.SpaceMapLocate(e.kind, sorted[i])
		if !ok {
			return corrupt(e.kind, sorted[i], "retired page outside the space map")
		}
		j := i + 1
		for j < len(sorted) {
			if _, m, _, _ := pagefile.SpaceMapLocate(e.kind, sorted[j]); m != mp {
				break
			}
			j++
		}
		if err := e.markGroup(ctx, mp, sorted[i:j]); err != nil {
			return err
		}
		i = j
	}
	return nil
}

// markGroup marks pages, all on space-map page mp, RETIRED in one SYS
// PAGE_RETIRE record.
func (e *env) markGroup(ctx context.Context, mp uint64, pages []uint64) error {
	s, err := e.newSMO(ctx)
	if err != nil {
		return err
	}
	defer e.release(s)
	pe, err := e.lockPage(ctx, s, mp)
	if err != nil {
		return err
	}
	for _, p := range pages {
		if _, err := pe.mapRetire(e.kind, p, true); err != nil {
			return err
		}
	}
	return e.commitRecord(s, wal.RecSys, wal.AppendSysMain(s.main[:0], wal.SysPageRetire, nil))
}

// walkPages calls fn with every page of the unreachable tree rooted at root,
// in batches, level by level through the sibling links. Each page is copied
// before fn sees it, so fn may retire it.
func (t *Tree) walkPages(ctx context.Context, root uint64, fn func(pages []uint64) error) error {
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
		err := fn(batch[:nb])
		nb = 0
		return err
	}
	limit := e.alloc.Extent()
	first, lvl := root, -1
	for range MaxTreeHeight {
		next := uint64(0)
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
			if lvl < 0 {
				lvl = int(n.level)
			}
			if p == first {
				next = n.leftmost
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
		if lvl <= 0 {
			return flush()
		}
		first, lvl = next, lvl-1
	}
	return corrupt(e.kind, root, "B+tree deeper than MaxTreeHeight")
}

// ResumeReleases completes every release a crash interrupted: each
// root-directory entry marked RELEASING is released again
// ([Directory.Release] is idempotent on such an entry). The engine calls it
// once after recovery and before the [Reclaimer] scans the space maps for
// RETIRED pages, so no page of a tree still named by a RELEASING entry is
// freed. It reads the five root-directory pages.
func (dir *Directory) ResumeReleases(ctx context.Context) error {
	e := dir.env
	pe, _ := e.edits.Get().(*pageEdit)
	if pe == nil {
		pe = new(pageEdit)
	}
	defer e.done(pe)
	t := Tree{env: e}
	for page := uint64(rootDirFirstPage); page < rootDirFirstPage+rootDirPages; page++ {
		if page >= e.alloc.Extent() {
			break
		}
		if err := t.copyPage(ctx, page, &pe.img); err != nil {
			return err
		}
		if pagefile.PageType(pe.img[offType]) != pagefile.PageTypeRootDirectory {
			continue
		}
		var ids []uint32
		for id := uint32(1); id < MaxTrees; id++ {
			p, w := dirLocation(id)
			if p != page {
				continue
			}
			if flags := le.Uint64(pe.img[8*(w+1):]) >> 48; flags&treeReleasing != 0 {
				ids = append(ids, id)
			}
		}
		for _, id := range ids {
			if err := dir.Release(ctx, id); err != nil {
				return fmt.Errorf("btree: resume release of tree %d: %w", id, err)
			}
		}
	}
	return nil
}

// DropEmpty removes nodeID's sub-tree when it is one empty root leaf, and
// reports whether it did. Under the root page's exclusive latch — the latch
// every inserter of the sub-tree takes — it checks the root is an empty leaf,
// clears its ROOT flag (so an inserter that reached it before the drop fails
// its version check and re-descends) and marks it RETIRED, and deletes the
// root-layer entry, all in one SMO record (kind 7); then it hands the page to
// the Reclaimer. A sub-tree that is absent, not a single leaf or not empty is
// left as it is (false, nil). Purge calls it after removing a dead dense
// entry (format §12.10).
func (f *Forest) DropEmpty(ctx context.Context, nodeID uint64) (bool, error) {
	return f.drop(ctx, nodeID, true)
}

// drop is Forest.Drop (empty = false) and Forest.DropEmpty (empty = true).
func (f *Forest) drop(ctx context.Context, nodeID uint64, empty bool) (bool, error) {
	e := f.env
	key := nodeKey(nodeID)
	sub := f.Subtree(nodeID)
	var vb [8]byte
	v, _, found, err := f.layer.Get(ctx, key[:], vb[:0])
	if err != nil {
		return false, err
	}
	if !found {
		if empty {
			return false, nil
		}
		return false, fmt.Errorf("%w: dense node %d", ErrTreeNotFound, nodeID)
	}
	root := le.Uint64(v)
	if !e.checkPage(root) {
		return false, corrupt(e.kind, root, "root-layer entry names an invalid page")
	}
	// The sub-tree's pages, read holding no latch: the general drop runs
	// once no writer can be inside the sub-tree (its caller's contract);
	// DropEmpty takes only the root and checks it under its latch.
	pages := []uint64{root}
	if !empty {
		pages = pages[:0]
		err := sub.walkPages(ctx, root, func(b []uint64) error {
			if len(pages)+len(b) > MaxDropPages {
				return ErrDropTooLarge
			}
			pages = append(pages, b...)
			return nil
		})
		if err != nil {
			return false, err
		}
	}
	if err := e.prefaultMaps(ctx, 0, pages...); err != nil {
		return false, err
	}
	s, err := e.newSMO(ctx)
	if err != nil {
		return false, err
	}
	// Latch order: the sub-tree root, then the root-layer leaf (the order
	// of a sub-tree root change, Tree.shrinkRoot), then space-map pages.
	rpe, err := e.lockPage(ctx, s, root)
	if err != nil {
		e.release(s)
		return false, err
	}
	rn := rpe.node()
	if reason, ok := rn.conforms(sub.desc, sub.owner, -1); !ok || !rn.isRoot() {
		e.release(s)
		if !ok {
			return false, corrupt(e.kind, root, reason)
		}
		return false, errRestartDrop
	}
	if empty && (!rn.isLeaf() || rn.count != 0) {
		e.release(s)
		return false, nil
	}
	// No root grow inside the SMO (FINDINGS 4652, 4656 on task 3436): an
	// empty layer means the sub-tree's entry went away since the read.
	lpe, err := f.layer.lockLeafIn(ctx, key[:], false)
	if err != nil {
		e.release(s)
		if !errors.Is(err, errEmpty) {
			return false, err
		}
		if empty {
			return false, nil
		}
		return false, fmt.Errorf("%w: dense node %d changed during its drop", ErrTreeNotFound, nodeID)
	}
	if err := e.adopt(s, lpe); err != nil {
		f.layer.abandon(lpe)
		e.release(s)
		return false, err
	}
	ln := lpe.node()
	idx, found, ok := f.layer.imgSearch(&lpe.img, &ln, key[:], false)
	switch {
	case !ok:
		err = corrupt(e.kind, lpe.r.page, "root-layer entry invalid")
	case !found:
		err = errRestartDrop
	default:
		_, cur, _, _ := f.layer.imgEntry(&lpe.img, &ln, idx)
		if le.Uint64(cur) != root {
			err = errRestartDrop
		}
	}
	if err == nil {
		err = lpe.fixedDelete(idx)
	}
	if err == nil {
		err = rpe.putWord(8*wShape, shapeWord(rn.level, sub.desc, 0))
	}
	if err == nil {
		err = e.addRetired(ctx, s, pages...)
	}
	if err == nil {
		err = e.commit(s, 0, wal.SMOSubTreeDrop)
	}
	after := lpe.node()
	u, uerr := used(lpe, &after)
	isRoot := after.isRoot()
	e.release(s)
	if errors.Is(err, errRestartDrop) {
		// The sub-tree changed between the read and the latch.
		if empty {
			return false, nil
		}
		return false, fmt.Errorf("%w: dense node %d changed during its drop", ErrTreeNotFound, nodeID)
	}
	if err != nil {
		return false, err
	}
	e.retire(pages...)
	if uerr == nil && !isRoot && underfull(u) {
		return true, f.layer.merge(ctx, key[:], 0)
	}
	return true, nil
}

// errRestartDrop is the internal signal of a sub-tree that changed between
// the drop's read and its latches.
var errRestartDrop = errors.New("btree: sub-tree changed during its drop")

// commitRecord logs s as one record of type typ with main data main: it marks
// every changed frame dirty, publishes the images, appends the record (which
// stamps the page LSNs) and, on failure, restores every frame. Pages with no
// op are left out of the record.
func (e *env) commitRecord(s *smo, typ wal.RecordType, main []byte) error {
	n := 0
	for i := range s.n {
		pe := s.edits[i]
		if pe.ops.Len() == 0 {
			continue
		}
		ch, err := pe.change()
		if err != nil {
			return err
		}
		s.changes[n] = ch
		n++
	}
	if n == 0 {
		return nil
	}
	for i := range s.n {
		pe := s.edits[i]
		if pe.ops.Len() == 0 {
			continue
		}
		e.logger.BeginChange(pe.r.f)
		pe.publish()
	}
	rec := pagecache.PageRecord{Main: main, Changes: s.changes[:n], Type: typ}
	if _, err := e.logger.LogWith(&s.credits, &s.buf, &rec); err != nil {
		for i := range s.n {
			s.edits[i].restore()
		}
		return fmt.Errorf("btree: log record of type %d: %w", typ, err)
	}
	s.logged = true
	return nil
}
