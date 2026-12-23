package btree

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Directory is the set of trees of index.bin, addressed by tree id through
// the root directory (pages 3–7, docs/storage-format-v1.md §12.1): ids 1–11
// are the system trees, 16–4 095 user index trees. Creating, dropping and
// releasing a tree are SMO records (kinds 6 and 7) on its root-directory
// entry.
//
// Directory is safe for concurrent use by any number of goroutines.
type Directory struct {
	env *env
}

// NewDirectory returns the directory of the index.bin trees served by cfg.
// A process must build exactly one Directory per index.bin file: the
// Directory owns the in-memory pool of the file's bulk-load anchor slots
// (anchor.go), and two Directories over one file would hand out the same slot
// to two loads.
func NewDirectory(cfg Config) (*Directory, error) {
	e, err := newEnv(cfg, pagefile.FileKindIndex)
	if err != nil {
		return nil, err
	}
	return &Directory{env: e}, nil
}

// checkID validates a tree id and the descriptor it must have: a system id
// its §12.1 shape, a user id (FirstUserTree and up) a SLOTTED BYTES shape.
func checkID(id uint32, d Descriptor) error {
	if id == 0 || id >= MaxTrees || (id > TreeFreeRelIDs && id < FirstUserTree) {
		return fmt.Errorf("%w: tree id %d", ErrTreeNotFound, id)
	}
	want, system := SystemDescriptor(id)
	if !system {
		want = Descriptor{Layout: LayoutSlotted, KeyFormat: KeyBytes}
	}
	if d != want {
		return fmt.Errorf("%w: tree %d has shape %+v", ErrInvalidDescriptor, id, want)
	}
	return nil
}

// treeFor returns the handle of directory tree id with shape d.
func (dir *Directory) treeFor(id uint32, d Descriptor) *Tree {
	return &Tree{env: dir.env, desc: d, owner: uint64(id), id: id, where: rootInDirectory}
}

// entryEdit latches the root-directory page of id inside s and returns its
// edit and the entry's word index. A page never written gets its header
// (INIT ROOT_DIRECTORY) when init is set.
func (dir *Directory) entryEdit(ctx context.Context, s *smo, id uint32, init bool) (*pageEdit, int, error) {
	e := dir.env
	page, w := dirLocation(id)
	meta, err := e.addMeta(ctx, s, nil, []uint64{page})
	if err != nil {
		return nil, 0, err
	}
	pe := meta[0]
	switch pagefile.PageType(pe.img[offType]) {
	case pagefile.PageTypeRootDirectory:
	case pagefile.PageTypeNone:
		if !allZero(pe.img[:]) {
			return nil, 0, corrupt(e.kind, page, "root-directory page without a header is not all zero")
		}
		if init {
			owner := page - rootDirFirstPage
			if err := pe.note(applyInit(&pe.img, pagefile.PageTypeRootDirectory, owner, nil)); err != nil {
				return nil, 0, err
			}
			pe.ops.Init(uint8(pagefile.PageTypeRootDirectory), owner, nil)
			pe.willInit = true
		}
	default:
		return nil, 0, corrupt(e.kind, page, "root-directory page has another type")
	}
	return pe, w, nil
}

// Create creates tree id with shape d: an empty tree (no root page) whose
// root-directory entry is IN_USE. It fails with ErrTreeExists when the id is in
// use or dropped and not yet released, and with ErrInvalidDescriptor when d is
// not the id's shape (see [SystemDescriptor]).
func (dir *Directory) Create(ctx context.Context, id uint32, d Descriptor) error {
	if err := checkID(id, d); err != nil {
		return err
	}
	e := dir.env
	s, err := e.newSMO(ctx)
	if err != nil {
		return err
	}
	defer e.release(s)
	pe, w, err := dir.entryEdit(ctx, s, id, true)
	if err != nil {
		return err
	}
	if le.Uint64(pe.img[8*w:]) != 0 || le.Uint64(pe.img[8*(w+1):]) != 0 {
		return fmt.Errorf("%w: tree %d", ErrTreeExists, id)
	}
	var ent [rootDirEntryBytes]byte
	le.PutUint64(ent[8:], dirShapeWord(d)|uint64(treeInUse)<<48)
	if err := pe.put(8*w, ent[:]); err != nil {
		return err
	}
	return e.commit(s, id, wal.SMOSubTreeCreate)
}

// Open returns the tree id. It fails with ErrTreeNotFound when the id is not
// in use and ErrTreeDropped when it was dropped. The returned Tree may be
// kept and shared; it fails the same way once the tree is dropped.
func (dir *Directory) Open(ctx context.Context, id uint32) (*Tree, error) {
	if id == 0 || id >= MaxTrees {
		return nil, fmt.Errorf("%w: tree id %d", ErrTreeNotFound, id)
	}
	e := dir.env
	page, w := dirLocation(id)
	var failed waitFrame
	for attempt := 0; ; attempt++ {
		r, err := e.open(ctx, page, modeFor(attempt), &failed)
		if err == nil {
			w1 := r.load(w + 1)
			ok := e.valid(&r)
			e.close(&r)
			if ok {
				flags := w1 >> 48
				switch {
				case flags&treeDropped != 0:
					return nil, fmt.Errorf("%w: tree %d", ErrTreeDropped, id)
				case flags&treeInUse == 0:
					return nil, fmt.Errorf("%w: tree %d", ErrTreeNotFound, id)
				}
				d := Descriptor{
					Layout: Layout(lo8(w1)), KeyFormat: KeyFormat(lo8(w1 >> 8)),
					KeyWidth: lo16(w1 >> 16), EntryWidth: lo16(w1 >> 32),
				}
				if checkID(id, d) != nil {
					return nil, corrupt(e.kind, page, "root-directory entry shape invalid")
				}
				return dir.treeFor(id, d), nil
			}
			failed, err = r.waitFrame(), errRestart
		}
		if !errors.Is(err, errRestart) {
			return nil, err
		}
		if err := e.backoff(ctx, attempt, failed); err != nil {
			return nil, err
		}
	}
}

// Drop marks tree id DROPPED: every later operation on it fails with
// ErrTreeDropped. Its pages stay until [Directory.Release].
func (dir *Directory) Drop(ctx context.Context, id uint32) error {
	if id == 0 || id >= MaxTrees {
		return fmt.Errorf("%w: tree id %d", ErrTreeNotFound, id)
	}
	e := dir.env
	s, err := e.newSMO(ctx)
	if err != nil {
		return err
	}
	defer e.release(s)
	pe, w, err := dir.entryEdit(ctx, s, id, false)
	if err != nil {
		return err
	}
	w1 := le.Uint64(pe.img[8*(w+1):])
	switch flags := w1 >> 48; {
	case flags&treeDropped != 0:
		return fmt.Errorf("%w: tree %d", ErrTreeDropped, id)
	case flags&treeInUse == 0:
		return fmt.Errorf("%w: tree %d", ErrTreeNotFound, id)
	}
	if err := pe.putWord(8*(w+1), w1|uint64(treeDropped)<<48); err != nil {
		return err
	}
	return e.commit(s, id, wal.SMOSubTreeDrop)
}

// Release frees a dropped tree: it clears the root-directory entry (the id
// becomes reusable) and hands every page of the tree to the Reclaimer. The
// caller runs it once no operation that opened the tree before Drop returned
// can still be running (purge past the horizon, §12.1, §15.6), except a
// [Tree.Delete], such as one of a background rollback, or an insert of a
// transaction younger than the drop: Release waits for the delete step or split
// in progress, honouring ctx, and later ones find the tree dropped (retire.go).
//
// The release is durable in three steps (retire.go): an SMO record marks the
// entry RELEASING (it keeps its root page); SYS PAGE_RETIRE records mark every
// page of the tree RETIRED; an SMO record clears the entry; then the pages are
// handed to the Reclaimer. Release is idempotent on a RELEASING entry, which
// [Directory.ResumeReleases] uses after a crash. A caller that re-runs
// Release after the entry was cleared receives ErrTreeNotFound: the release
// is complete.
func (dir *Directory) Release(ctx context.Context, id uint32) error {
	if id == 0 || id >= MaxTrees {
		return fmt.Errorf("%w: tree id %d", ErrTreeNotFound, id)
	}
	// The gate is open again before the walks, which take as long as the tree
	// is large: other trees share it. A change that enters from here on reads
	// the directory entry inside the gate and finds the tree dropped.
	gate := dir.env.releaseGate(uint64(id))
	if err := gate.lock(ctx); err != nil {
		return err
	}
	root, d, err := dir.markReleasing(ctx, id)
	gate.unlock()
	if err != nil {
		return err
	}
	t := dir.treeFor(id, d)
	e := dir.env
	if root != 0 {
		if err := t.walkPages(ctx, root, func(pages []uint64) error { return e.markRetired(ctx, pages) }); err != nil {
			return err
		}
	}
	if err := dir.clearReleased(ctx, id, root); err != nil {
		return err
	}
	if root == 0 {
		return nil
	}
	return t.retireAll(ctx, root)
}

// markReleasing sets RELEASING on the DROPPED entry of id (one SMO record,
// none when it is already set) and returns the tree's root and shape.
func (dir *Directory) markReleasing(ctx context.Context, id uint32) (uint64, Descriptor, error) {
	e := dir.env
	s, err := e.newSMO(ctx)
	if err != nil {
		return 0, Descriptor{}, err
	}
	defer e.release(s)
	pe, w, err := dir.entryEdit(ctx, s, id, false)
	if err != nil {
		return 0, Descriptor{}, err
	}
	root, w1 := le.Uint64(pe.img[8*w:]), le.Uint64(pe.img[8*(w+1):])
	flags := w1 >> 48
	switch {
	case flags&treeInUse == 0:
		return 0, Descriptor{}, fmt.Errorf("%w: tree %d", ErrTreeNotFound, id)
	case flags&treeDropped == 0:
		return 0, Descriptor{}, fmt.Errorf("%w: tree %d is not dropped", ErrTreeExists, id)
	}
	d := Descriptor{Layout: Layout(lo8(w1)), KeyFormat: KeyFormat(lo8(w1 >> 8)), KeyWidth: lo16(w1 >> 16), EntryWidth: lo16(w1 >> 32)}
	if checkID(id, d) != nil || (root != 0 && !e.checkPage(root)) {
		return 0, Descriptor{}, corrupt(e.kind, pe.r.page, "root-directory entry invalid")
	}
	if flags&treeReleasing == 0 {
		if err := pe.putWord(8*(w+1), w1|uint64(treeReleasing)<<48); err != nil {
			return 0, Descriptor{}, err
		}
		if err := e.commit(s, id, wal.SMOSubTreeDrop); err != nil {
			return 0, Descriptor{}, err
		}
	}
	return root, d, nil
}

// clearReleased clears the RELEASING entry of id whose root is root (one SMO
// record): the id becomes reusable.
func (dir *Directory) clearReleased(ctx context.Context, id uint32, root uint64) error {
	e := dir.env
	s, err := e.newSMO(ctx)
	if err != nil {
		return err
	}
	defer e.release(s)
	pe, w, err := dir.entryEdit(ctx, s, id, false)
	if err != nil {
		return err
	}
	if w1 := le.Uint64(pe.img[8*(w+1):]); w1>>48&treeReleasing == 0 || le.Uint64(pe.img[8*w:]) != root {
		return corrupt(e.kind, pe.r.page, "releasing root-directory entry changed during its release")
	}
	var zero [rootDirEntryBytes]byte
	if err := pe.put(8*w, zero[:]); err != nil {
		return err
	}
	return e.commit(s, id, wal.SMOSubTreeDrop)
}

// retireAll hands every page of the unreachable tree rooted at root to the
// Reclaimer, level by level through the sibling links. Each page is copied
// before it is retired, so the walk never reads a retired page. The pages are
// already RETIRED in the space map (Release).
func (t *Tree) retireAll(ctx context.Context, root uint64) error {
	return t.walkPages(ctx, root, func(pages []uint64) error {
		t.env.retire(pages...)
		return nil
	})
}
