package btree

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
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
//     marked in SYS PAGE_RETIRE records, and a load of an index.bin tree then
//     clears its anchor slot, before they are handed over. After a crash,
//     [Directory.ResumeReleases] retires the pages of every anchored load
//     (anchor.go).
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
	if err := e.lockMaps(ctx, s, pages); err != nil {
		return err
	}
	for _, p := range pages {
		_, mp, _, _ := pagefile.SpaceMapLocate(e.kind, p)
		if _, err := s.find(mp).mapRetire(e.kind, p, false); err != nil {
			return err
		}
	}
	return nil
}

// addRetiredLive is addRetired for the one page a merge unlinks, which may
// belong to a sub-tree a concurrent Forest.DropEmpty already retired whole:
// the merge's descent and latches can predate that drop, whose record leaves
// the sub-tree's non-root pages unchanged. A page already RETIRED therefore
// means the tree is gone and the merge has nothing to do (errDone), not that
// the space map is corrupt.
func (e *env) addRetiredLive(ctx context.Context, s *smo, page uint64) error {
	if err := e.lockMaps(ctx, s, []uint64{page}); err != nil {
		return err
	}
	_, mp, _, _ := pagefile.SpaceMapLocate(e.kind, page)
	changed, err := s.find(mp).mapRetire(e.kind, page, true)
	if err == nil && !changed {
		return errDone
	}
	return err
}

// lockMaps latches the SPACE_MAP pages of pages inside s, ascending and after
// every page s already holds (§15.1: metadata pages last).
func (e *env) lockMaps(ctx context.Context, s *smo, pages []uint64) error {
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

// Deletes against releases (rmp #3952). Release and drop unlink every page of a
// tree while they latch few of them or none: a delete that read a parent page
// before still validates it after the child was freed and reused, and then
// reports a valid store as corrupt; a merge that runs during the release takes
// a page out of the level the release walks. Purge waits for the transactions
// older than the one that dropped the tree, not for background rollbacks: these
// hold no horizon slot, and must not, because a store that closes waits for an
// empty horizon before it stops them. They change releasable trees only through
// Delete, whose leaf change and merge each pass a gate.
//
// A release holds the gate until the changes inside have left and the directory
// entry is marked RELEASING. A later change reads the entry again, inside the
// gate, and finds the tree dropped. A drop of a dense sub-tree holds the gate
// until the sub-tree is gone, because nothing marks it before; it has at most
// MaxDropPages pages.
//
// The split of an insert passes the gate too (rmp #3956). An index build and the
// check of a constraint keep a tree's handle across transactions, and one that
// starts after the DROP committed does not hold purge back: its split would add
// a page to the tree that the release has walked past. Its other steps need no
// gate. The transaction is registered in the horizon, so the reclaimer keeps
// the pages it may still read, and a change of a leaf goes with the tree.
//
// Lock order: nothing waits for a gate while it holds a page latch or WAL
// credits, or while it is inside a gate. A change that finds the gate open may
// enter with its caller's credits.

// releaseGates is the number of gates the releasable trees of one file share.
// A change waits for the release or drop of any tree that shares its gate.
const releaseGates = 64

// releaseGate excludes changes of a tree (shared: enter, leave) from its
// release (exclusive: lock, unlock). Every wait honours its context, which a
// sync.RWMutex cannot. turn is passed on in arrival order (the order in which a
// channel serves its blocked senders), so neither side starves the other: a
// waiting release holds the turn and waits only for the changes already inside,
// and the changes that arrived meanwhile enter before the next release.
type releaseGate struct {
	turn   chan struct{} // capacity 1: held to enter, and by a release until it unlocks
	inside atomic.Int64  // changes inside
	empty  chan struct{} // capacity 1: signalled when the last change leaves
}

func newReleaseGate() releaseGate {
	return releaseGate{turn: make(chan struct{}, 1), empty: make(chan struct{}, 1)}
}

// takeTurn waits for g's turn.
func (g *releaseGate) takeTurn(ctx context.Context) error {
	select {
	case g.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// enter admits a change; the caller calls leave.
func (g *releaseGate) enter(ctx context.Context) error {
	if err := g.takeTurn(ctx); err != nil {
		return err
	}
	g.inside.Add(1)
	<-g.turn
	return nil
}

// tryEnter is enter that does not wait.
func (g *releaseGate) tryEnter() bool {
	select {
	case g.turn <- struct{}{}:
		g.inside.Add(1)
		<-g.turn
		return true
	default:
		return false
	}
}

func (g *releaseGate) leave() {
	if g.inside.Add(-1) == 0 {
		select {
		case g.empty <- struct{}{}:
		default: // a signal is pending already
		}
	}
}

// lock admits a release once no change is inside; the caller calls unlock.
func (g *releaseGate) lock(ctx context.Context) error {
	if err := g.takeTurn(ctx); err != nil {
		return err
	}
	// The signal may be of an earlier change: the count decides.
	for g.inside.Load() != 0 {
		select {
		case <-g.empty:
		case <-ctx.Done():
			<-g.turn
			return ctx.Err()
		}
	}
	return nil
}

func (g *releaseGate) unlock() { <-g.turn }

// releaseGate returns the gate of the tree with owner id owner.
func (e *env) releaseGate(owner uint64) *releaseGate { return &e.gates[owner%releaseGates] }

// excludeRelease enters t's gate and returns it for the caller to leave. It
// returns nil for a tree that is never released while the store is open: a
// system tree or the root layer. It waits while a release holds or awaits the
// gate, and gives lg's caller credits back first, which the release may need
// (lg may be nil).
func (t *Tree) excludeRelease(ctx context.Context, lg Logger) (*releaseGate, error) {
	if t.where != rootInLayer && (t.where != rootInDirectory || t.id < FirstUserTree) {
		return nil, nil //nolint:nilnil // documented: no gate is needed
	}
	g := t.env.releaseGate(t.owner)
	if g.tryEnter() {
		return g, nil
	}
	c, n := t.yieldCredits(lg)
	if err := g.enter(ctx); err != nil {
		return nil, err
	}
	if err := t.retakeCredits(ctx, c, n); err != nil {
		g.leave()
		return nil, err
	}
	return g, nil
}

// pageWalk is a position in a walk over the pages of an unreachable tree, level by level
// through the sibling links. It names no page that the walk has passed, so a walk can go on from
// it when those pages have been freed and are in use again. It is a value of fixed size, however
// large the tree is.
type pageWalk struct {
	tree  *Tree
	at    uint64 // the page to read next; 0 at the end of the walk
	below uint64 // first page of the level below, known once the first page of the level is read
	n     uint64 // pages of the level already read
	lvl   int    // level of at; -1 for the root, whose level is not known yet
}

// next reads the page at w into img, moves w past it and returns its number. After an error w is
// where it was.
func (w *pageWalk) next(ctx context.Context, img *[PageSize]byte) (uint64, error) {
	t, p := w.tree, w.at
	e := t.env
	if w.n > e.alloc.Extent() || !e.checkPage(p) {
		return 0, corrupt(e.kind, p, "B+tree level chain invalid")
	}
	if err := t.copyPage(ctx, p, img); err != nil {
		return 0, err
	}
	n := imgNode(img)
	if reason, ok := n.conforms(t.desc, t.owner, w.lvl); !ok {
		return 0, corrupt(e.kind, p, reason)
	}
	if w.lvl < 0 {
		if int(n.level) >= MaxTreeHeight {
			return 0, corrupt(e.kind, p, "B+tree deeper than MaxTreeHeight")
		}
		w.lvl = int(n.level)
	}
	if w.n == 0 {
		w.below = n.leftmost
	}
	w.n++
	w.at = n.right
	if w.at == 0 && w.lvl > 0 {
		*w = pageWalk{tree: t, at: w.below, lvl: w.lvl - 1}
	}
	return p, nil
}

// walkBatch is the number of pages a walk passes on at a time.
const walkBatch = 128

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
	var batch [walkBatch]uint64
	nb := 0
	for w := (pageWalk{tree: t, at: root, lvl: -1}); w.at != 0; {
		p, err := w.next(ctx, &pe.img)
		if err != nil {
			return err
		}
		batch[nb] = p
		nb++
		if nb == len(batch) || w.at == 0 {
			if err := fn(batch[:nb]); err != nil {
				return err
			}
			nb = 0
		}
	}
	return nil
}

// Hand-over of the pages of a tree that nothing names any more (rmp #4168). Its pages are RETIRED
// and its directory entry or anchor slot is clear, so nothing on disk leads to them: a walk that an
// error or the end of ctx stops must go on from where it stood. It must not begin again, by the
// tree id or by the anchor: the pages before the position may be free and in use again by now, and
// the id may name another tree.
//
// The positions of the stopped walks wait in env.handing. Each is taken off while a goroutine walks
// from it, so no page is handed over twice. They are in memory only: after the end of the process
// the scan of the space maps finds the pages ([Directory.ResumeReleases]).

// maxHandOvers bounds the stopped walks that wait. Purge finishes one before it releases another
// tree, so only many failed bulk loads get here. The pages of one more stay RETIRED until the next
// open.
const maxHandOvers = 256

// handOver hands every page from w on to the Reclaimer. Each page is copied before it is handed
// over and never read after. When it fails, it has handed over the pages it read, and the rest
// waits for finishHandOvers.
func (e *env) handOver(ctx context.Context, w pageWalk) error {
	pe, _ := e.edits.Get().(*pageEdit)
	if pe == nil {
		pe = new(pageEdit)
	}
	defer e.done(pe)
	var batch [walkBatch]uint64
	nb := 0
	for w.at != 0 {
		p, err := w.next(ctx, &pe.img)
		if err != nil {
			e.retire(batch[:nb]...)
			e.keepHandOver(w)
			return err
		}
		batch[nb] = p
		nb++
		if nb == len(batch) || w.at == 0 {
			e.retire(batch[:nb]...)
			nb = 0
		}
	}
	return nil
}

// keepHandOver puts the stopped walk w behind those that wait.
func (e *env) keepHandOver(w pageWalk) {
	e.handMu.Lock()
	defer e.handMu.Unlock()
	if len(e.handing) == maxHandOvers {
		metrics.IncCounter("store.btree.handover.dropped", 1)
		return
	}
	e.handing = append(e.handing, w)
}

// finishHandOvers goes on with the walks that wait, up to the first that fails again; that one
// goes behind the others.
func (e *env) finishHandOvers(ctx context.Context) error {
	for {
		e.handMu.Lock()
		if len(e.handing) == 0 {
			e.handMu.Unlock()
			return nil
		}
		w := e.handing[0]
		e.handing = slices.Delete(e.handing, 0, 1)
		e.handMu.Unlock()
		if err := e.handOver(ctx, w); err != nil {
			return err
		}
	}
}

// FinishReleases hands the pages over that an earlier [Directory.Release], or the end of a failed
// bulk load, could not read. It returns nil when none is left but those another goroutine is
// handing over, and the first error otherwise: the caller tries again later. With nothing to do it
// costs one uncontended lock.
func (dir *Directory) FinishReleases(ctx context.Context) error {
	if err := dir.env.finishHandOvers(ctx); err != nil {
		return fmt.Errorf("btree: hand over the pages of a released tree: %w", err)
	}
	return nil
}

// AppendDropped appends to dst the ids of the trees that are DROPPED and whose release has not
// begun, in ascending order. It reads the root-directory pages.
func (dir *Directory) AppendDropped(ctx context.Context, dst []uint32) ([]uint32, error) {
	e := dir.env
	pe, _ := e.edits.Get().(*pageEdit)
	if pe == nil {
		pe = new(pageEdit)
	}
	defer e.done(pe)
	t := Tree{env: e}
	at := uint64(0) // the page in pe.img
	for id := uint32(1); id < MaxTrees; id++ {
		page, w := dirLocation(id)
		if page >= e.alloc.Extent() {
			break
		}
		if page != at {
			if err := t.copyPage(ctx, page, &pe.img); err != nil {
				return dst, err
			}
			at = page
		}
		if pagefile.PageType(pe.img[offType]) != pagefile.PageTypeRootDirectory {
			continue
		}
		if flags := le.Uint64(pe.img[8*(w+1):]) >> 48; flags&treeDropped != 0 && flags&treeReleasing == 0 {
			dst = append(dst, id)
		}
	}
	return dst, nil
}

// ResumeReleases completes every release a crash interrupted: each
// root-directory entry marked RELEASING is released again
// ([Directory.Release] is idempotent on such an entry). It then retires the
// pages of every bulk load the crash interrupted: each bulk-load anchor slot
// of the meta page still set (anchor.go). The engine calls it once after
// recovery and before the [Reclaimer] scans the space maps for RETIRED pages,
// so no page of a tree still named by a RELEASING entry or an anchor is
// freed. It reads the five root-directory pages and the meta page, plus the
// pages of the interrupted releases and loads.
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
	if err := dir.resumeBulkLoads(ctx); err != nil {
		return err
	}
	// The Reclaimer's scan finds every RETIRED page: one that still waits here would be handed
	// over twice.
	return dir.FinishReleases(ctx)
}

// DropEmpty removes nodeID's sub-tree when every one of its leaves is empty
// and it has at most MaxDropPages pages, and reports whether it did (sprint
// 382 coordinator decision on task 3477 NOTE 5073: an emptied tree does not
// always collapse to one leaf, because merges join siblings of one parent and
// redistribution is not implemented). It reads the sub-tree's pages holding
// no latch, then takes the exclusive latch of every page — root first, then
// level by level, left to right (the latch order of structure
// modifications) — and checks that no page changed since it was read (same
// page LSN). Under those latches it clears the root's ROOT flag, marks every
// page RETIRED and deletes the root-layer entry, all in one SMO record (kind
// 7); then it hands the pages to the Reclaimer. Releasing the latches
// advances every page's version, so an inserter that reached a page before
// the drop fails its version check and re-descends, finding no sub-tree. A
// sub-tree that is absent, holds an entry, exceeds MaxDropPages pages or
// changed while it was read is left as it is (false, nil). Purge calls it
// after removing a dead dense entry (format §12.10).
func (f *Forest) DropEmpty(ctx context.Context, nodeID uint64) (bool, error) {
	return f.drop(ctx, nodeID, true)
}

// emptyPage is one page of a sub-tree DropEmpty read: its number and the
// page LSN it was read at.
type emptyPage struct {
	page, lsn uint64
}

// walkEmpty reads the sub-tree rooted at root level by level, left to right,
// holding no latch, and returns its pages with their LSNs. ok is false when
// a leaf holds an entry, the tree has more than MaxDropPages pages, or a page
// does not read as a page of this tree (it changed during the walk: the
// caller retries later).
func (t *Tree) walkEmpty(ctx context.Context, root uint64) ([]emptyPage, bool, error) {
	e := t.env
	pe, _ := e.edits.Get().(*pageEdit)
	if pe == nil {
		pe = new(pageEdit)
	}
	defer e.done(pe)
	var out []emptyPage
	first, lvl := root, -1
	for range MaxTreeHeight {
		next := uint64(0)
		for p := first; p != 0; {
			if len(out) == MaxDropPages || !e.checkPage(p) {
				return nil, false, nil
			}
			if err := t.copyPage(ctx, p, &pe.img); err != nil {
				return nil, false, err
			}
			n := imgNode(&pe.img)
			if _, ok := n.conforms(t.desc, t.owner, lvl); !ok || (n.isLeaf() && n.count != 0) {
				return nil, false, nil
			}
			if lvl < 0 {
				lvl = int(n.level)
			}
			if p == first {
				next = n.leftmost
			}
			out = append(out, emptyPage{page: p, lsn: le.Uint64(pe.img[:])})
			p = n.right
		}
		if lvl <= 0 {
			return out, true, nil
		}
		first, lvl = next, lvl-1
	}
	return nil, false, nil
}

// drop is Forest.Drop (empty = false) and Forest.DropEmpty (empty = true).
func (f *Forest) drop(ctx context.Context, nodeID uint64, empty bool) (bool, error) {
	e := f.env
	key := nodeKey(nodeID)
	sub := f.Subtree(nodeID)
	// No delete is inside the sub-tree from here, before its root is read,
	// until its pages are handed over: a merge may replace the root. The merge
	// of the layer, last, runs after the gate is open again.
	gate := e.releaseGate(nodeID)
	if err := gate.lock(ctx); err != nil {
		return false, err
	}
	unlock := sync.OnceFunc(gate.unlock)
	defer unlock()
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
	// DropEmpty re-checks every page under its latch.
	var pages []uint64
	var seen []emptyPage
	if empty {
		var ok bool
		if seen, ok, err = sub.walkEmpty(ctx, root); err != nil || !ok {
			return false, err
		}
		pages = make([]uint64, len(seen))
		for i := range seen {
			pages[i] = seen[i].page
		}
	} else {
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
	// Latch order: the sub-tree root, then (DropEmpty) its other pages
	// top-down and left to right, then the root-layer leaf (the order of a
	// sub-tree root change, Tree.shrinkRoot), then space-map pages. The
	// non-root pages are held outside the SMO record (it holds at most
	// maxSMOBlocks pages); they are not changed, only kept from changing.
	var held []fref
	defer func() {
		for i := range held {
			e.close(&held[i])
		}
	}()
	release := sync.OnceFunc(func() { e.release(s) })
	defer release()
	rpe, err := e.lockPage(ctx, s, root)
	if err != nil {
		return false, err
	}
	rn := rpe.node()
	if reason, ok := rn.conforms(sub.desc, sub.owner, -1); !ok || !rn.isRoot() {
		if !ok && !empty {
			return false, corrupt(e.kind, root, reason)
		}
		if empty {
			return false, nil
		}
		return false, errRestartDrop
	}
	if empty {
		changed := le.Uint64(rpe.img[:]) != seen[0].lsn
		for _, sp := range seen[1:] {
			if changed {
				break
			}
			r, err := e.openX(ctx, sp.page)
			if err != nil {
				return false, err
			}
			held = append(held, r)
			changed = r.load(wLSN) != sp.lsn
		}
		if changed {
			// A page changed since the walk: an insert or a modification
			// raced the drop. Leave the sub-tree; purge retries later.
			return false, nil
		}
	}
	// No root grow inside the SMO (FINDINGS 4652, 4656 on task 3436): an
	// empty layer means the sub-tree's entry went away since the read.
	lpe, err := f.layer.lockLeafIn(ctx, key[:], false)
	if err != nil {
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
	release()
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
	for i := range held {
		e.close(&held[i])
	}
	held = nil
	e.retire(pages...)
	unlock()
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
