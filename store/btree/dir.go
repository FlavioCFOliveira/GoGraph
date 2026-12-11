package btree

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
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
	failed := pagecache.UnmappedFrame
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
			failed, err = r.f, errRestart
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
// can still be running (purge past the horizon, §12.1, §15.6).
func (dir *Directory) Release(ctx context.Context, id uint32) error {
	if id == 0 || id >= MaxTrees {
		return fmt.Errorf("%w: tree id %d", ErrTreeNotFound, id)
	}
	e := dir.env
	s, err := e.newSMO(ctx)
	if err != nil {
		return err
	}
	pe, w, err := dir.entryEdit(ctx, s, id, false)
	if err != nil {
		e.release(s)
		return err
	}
	root, w1 := le.Uint64(pe.img[8*w:]), le.Uint64(pe.img[8*(w+1):])
	if w1>>48&treeDropped == 0 {
		e.release(s)
		return fmt.Errorf("%w: tree %d is not dropped", ErrTreeExists, id)
	}
	d := Descriptor{Layout: Layout(lo8(w1)), KeyFormat: KeyFormat(lo8(w1 >> 8)), KeyWidth: lo16(w1 >> 16), EntryWidth: lo16(w1 >> 32)}
	if checkID(id, d) != nil || (root != 0 && !e.checkPage(root)) {
		e.release(s)
		return corrupt(e.kind, pe.r.page, "root-directory entry invalid")
	}
	var zero [rootDirEntryBytes]byte
	if err := pe.put(8*w, zero[:]); err != nil {
		e.release(s)
		return err
	}
	err = e.commit(s, id, wal.SMOSubTreeDrop)
	e.release(s)
	if err != nil || root == 0 {
		return err
	}
	return dir.treeFor(id, d).retireAll(ctx, root)
}

// retireAll hands every page of the unreachable tree rooted at root to the
// Reclaimer, level by level through the sibling links. Each page is copied
// before it is retired, so the walk never reads a retired page.
func (t *Tree) retireAll(ctx context.Context, root uint64) error {
	e := t.env
	pe, _ := e.edits.Get().(*pageEdit)
	if pe == nil {
		pe = new(pageEdit)
	}
	defer e.done(pe)
	var batch [128]uint64
	nb := 0
	flush := func() {
		if nb > 0 {
			e.retire(batch[:nb]...)
			nb = 0
		}
	}
	defer flush()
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
				flush()
			}
			p = n.right
		}
		if lvl <= 0 {
			return nil
		}
		first, lvl = next, lvl-1
	}
	return corrupt(e.kind, root, "B+tree deeper than MaxTreeHeight")
}
