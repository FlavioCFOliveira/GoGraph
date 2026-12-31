package btree

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Where a tree's root page number lives (§12.1, §12.10).
const (
	rootInDirectory uint8 = iota + 1 // index.bin root-directory entry
	rootInMeta                       // dense.bin meta slot 0 (root layer)
	rootInLayer                      // dense.bin root-layer entry (sub-tree)
)

// Root-directory entry flags (§12.1 treeFlags).
const (
	treeInUse   = 1 << 0
	treeDropped = 1 << 1
)

// Entry is one key/value pair of a tree. For a FIXED tree Key is exactly
// KeyWidth bytes (WORDS: little-endian u64 words) and Value exactly EntryWidth
// − KeyWidth bytes, with no flags; for a SLOTTED tree Key is 1 to MaxKeyBytes
// bytes and the whole entry at most MaxEntryBytes. A lookup key or cursor
// bound may be empty; a stored key may not (§11.4).
//
// An Entry is a plain value whose slices are borrowed; it is not safe for
// concurrent mutation.
type Entry struct {
	Key   []byte
	Value []byte
	Flags EntryFlags
}

// Tree is one B+tree: a system or user tree of index.bin ([Directory.Open]),
// the root layer of dense.bin, or one dense node's sub-tree
// ([Forest.Subtree]). It holds no page and no latch; every method reaches the
// tree through its root location, so a Tree value stays valid across root
// changes.
//
// Tree is safe for concurrent use by any number of goroutines. Readers never
// block writers (optimistic lock coupling); writers latch one leaf, and a
// structure modification latches only the pages it changes.
type Tree struct {
	env    *env
	forest *Forest
	desc   Descriptor
	owner  uint64
	node   uint64
	id     uint32
	where  uint8
}

// Descriptor returns the shape of t.
func (t *Tree) Descriptor() Descriptor { return t.desc }

// checkKey validates a lookup key against t's shape.
func (t *Tree) checkKey(key []byte) error {
	if t.desc.Layout == LayoutFixed {
		if len(key) != int(t.desc.KeyWidth) {
			return fmt.Errorf("%w: key of %d bytes, tree keys are %d", ErrInvalidKey, len(key), t.desc.KeyWidth)
		}
		return nil
	}
	if len(key) > MaxKeyBytes {
		return fmt.Errorf("%w: key of %d bytes, limit %d", ErrEntryTooLarge, len(key), MaxKeyBytes)
	}
	return nil
}

// checkEntry validates an entry to store against t's shape.
func (t *Tree) checkEntry(e Entry) error {
	if err := t.checkKey(e.Key); err != nil {
		return err
	}
	if t.desc.Layout == LayoutFixed {
		if len(e.Value) != int(t.desc.EntryWidth-t.desc.KeyWidth) || e.Flags != 0 {
			return fmt.Errorf("%w: value of %d bytes, tree values are %d", ErrInvalidKey, len(e.Value), t.desc.EntryWidth-t.desc.KeyWidth)
		}
		return nil
	}
	if len(e.Key) == 0 {
		// §11.4: a stored BYTES key has at least one byte (rmp #3741).
		return fmt.Errorf("%w: empty key", ErrInvalidKey)
	}
	if e.Flags&^entryFlagsMask != 0 {
		return fmt.Errorf("%w: entry flags %#x", ErrInvalidKey, uint16(e.Flags))
	}
	if n := slottedEntrySize(len(e.Key), len(e.Value)); n > MaxEntryBytes {
		return fmt.Errorf("%w: entry of %d bytes, limit %d", ErrEntryTooLarge, n, MaxEntryBytes)
	}
	return nil
}

// encodeLeaf writes the leaf entry bytes of e into dst and returns them.
func (t *Tree) encodeLeaf(dst []byte, e Entry) []byte {
	if t.desc.Layout == LayoutFixed {
		dst = append(dst[:0], e.Key...)
		return append(dst, e.Value...)
	}
	return appendSlotted(dst[:0], e.Key, e.Value, e.Flags)
}

// appendSlotted appends a SLOTTED entry: header, key, padding, value, padding.
func appendSlotted(dst, key, val []byte, f EntryFlags) []byte {
	dst = le.AppendUint64(dst, entryHeaderWord(len(key), len(val), f))
	dst = append(dst, key...)
	dst = append(dst, make([]byte, pad8(len(key))-len(key))...)
	dst = append(dst, val...)
	return append(dst, make([]byte, pad8(len(val))-len(val))...)
}

// encodeInner writes the internal entry (sep, child) into dst.
func (t *Tree) encodeInner(dst, sep []byte, child uint64) []byte {
	var c [8]byte
	le.PutUint64(c[:], child)
	if t.desc.Layout == LayoutFixed {
		dst = append(dst[:0], sep...)
		return append(dst, c[:]...)
	}
	return appendSlotted(dst[:0], sep, c[:], 0)
}

// ---- root location ----

// dirLocation returns the root-directory page and word index of tree id.
func dirLocation(id uint32) (page uint64, word int) {
	off := uint64(rootDirEntryBytes) * uint64(id)
	return rootDirFirstPage + off/rootDirBody, (pagefile.PageHeaderBytes + int(off%rootDirBody)) / 8
}

// dirShapeWord encodes word 1 of a root-directory entry without its flags.
func dirShapeWord(d Descriptor) uint64 {
	return uint64(d.Layout) | uint64(d.KeyFormat)<<8 | uint64(d.KeyWidth)<<16 | uint64(d.EntryWidth)<<32
}

// metaRootWord is the word index of dense.bin meta slot 0 (§5.2).
func metaRootWord() int {
	w, _ := pagefile.MetaSlotWord(pagefile.MetaSlotDenseRootLayer)
	return w
}

// path is the result of a descent: the root holder and one step per level
// visited, from the root down.
type path struct {
	holder fref
	steps  [MaxTreeHeight]step
	// holderAt locates the root word in holder: a word index (directory,
	// meta) or the root-layer entry index (sub-tree).
	holderAt int
	root     uint64
	depth    int
	// own, when set, is a leaf the caller already holds exclusively; the
	// descent reads it through a borrowed reference instead of opening it.
	own *fref
}

// step is one visited page: its reference, decoded header, and the entry
// index followed to the next level (-1: the leftmost child).
type step struct {
	r    fref
	n    node
	slot int
	// lsn is the page LSN read with n: structure modifications use it to
	// tell a page that changed from one that was only latched since the
	// descent (lockAt).
	lsn uint64
}

// last returns the deepest step.
func (p *path) last() *step { return &p.steps[p.depth-1] }

// release closes every latch the path still holds.
func (e *env) releasePath(p *path) {
	e.close(&p.holder)
	for i := range p.depth {
		e.close(&p.steps[i].r)
	}
	p.depth = 0
}

// errEmpty is the internal signal of a descent into a tree with no root page.
var errEmpty = errors.New("btree: empty tree")

// testPointMetaOpened is the test point between the opening of the meta page and the
// load of the root layer's root page number (rmp #4015).
const testPointMetaOpened = "btree.root-layer.meta-opened"

// openRoot opens the page holding t's root page number and returns it with
// the root page number (0: empty tree).
func (t *Tree) openRoot(ctx context.Context, mode readMode, p *path, failed *waitFrame) error {
	e := t.env
	switch t.where {
	case rootInDirectory:
		page, w := dirLocation(t.id)
		h, err := e.open(ctx, page, mode, failed)
		if err != nil {
			return err
		}
		p.holder, p.holderAt = h, w
		root, w1 := h.load(w), h.load(w+1)
		flags := w1 >> 48
		if flags&treeInUse == 0 || flags&treeDropped != 0 || w1&(1<<48-1) != dirShapeWord(t.desc) {
			if !e.valid(&p.holder) {
				*failed = h.waitFrame()
				return errRestart
			}
			if flags&treeDropped != 0 {
				return fmt.Errorf("%w: tree %d", ErrTreeDropped, t.id)
			}
			return fmt.Errorf("%w: tree %d", ErrTreeNotFound, t.id)
		}
		if root != 0 && !e.checkPage(root) {
			return e.failOrRestart(&p.holder, failed, "root-directory entry names an invalid page")
		}
		p.root = root
		return nil
	case rootInMeta:
		h, err := e.open(ctx, pagefile.MetaPageNo, mode, failed)
		if err != nil {
			return err
		}
		crashpoint.Breakpoint(testPointMetaOpened) // the frame may change from here on
		p.holder, p.holderAt = h, metaRootWord()
		root := h.load(p.holderAt)
		if root != 0 && !e.checkPage(root) {
			return e.failOrRestart(&p.holder, failed, "meta slot names an invalid root page")
		}
		p.root = root
		return nil
	case rootInLayer:
		layer := &t.forest.layer
		var key [8]byte
		le.PutUint64(key[:], t.node)
		var lp path
		err := layer.descend(ctx, key[:], 0, mode, &lp, failed)
		if err != nil {
			e.releasePath(&lp)
			if errors.Is(err, errEmpty) {
				return fmt.Errorf("%w: dense node %d", ErrTreeNotFound, t.node)
			}
			return err
		}
		// Keep the leaf, release everything above it.
		leaf := lp.last().r
		ln := lp.last().n
		lp.steps[lp.depth-1].r.latch = latchNone
		e.releasePath(&lp)
		p.holder = leaf
		idx, found, ok := layer.leafSearch(&p.holder, &ln, key[:])
		if !ok {
			return e.failOrRestart(&p.holder, failed, "root-layer leaf entry invalid")
		}
		if !found {
			if !e.valid(&p.holder) {
				*failed = leaf.waitFrame()
				return errRestart
			}
			return fmt.Errorf("%w: dense node %d", ErrTreeNotFound, t.node)
		}
		w := layer.desc.leafWidth()
		root := p.holder.load((HeaderBytes + idx*w + int(layer.desc.KeyWidth)) / 8)
		if !e.checkPage(root) {
			return e.failOrRestart(&p.holder, failed, "root-layer entry names an invalid page")
		}
		p.holderAt, p.root = idx, root
		return nil
	}
	return errors.New("btree: tree has no root location")
}

// descend walks from the root to the page of level toLevel (0: leaf) whose
// key range covers key. Every visited page is entered before its parent is
// validated (optimistic lock coupling); in shared mode each page below the
// root is S-latched before its parent is released. On success the path's
// deepest step is open (optimistic or S) and every ancestor has been validated
// or released. A tree lower than toLevel stops at its root. errEmpty reports a
// tree without root; the holder is open and was valid when it said so.
//
// In shared mode the root holder is released before the root is latched:
// structure modifications latch the root before its holder (format §15.1,
// shared metadata last), so holding the holder's S latch while waiting for
// the root's would close a cycle with a root split, a root shrink or a forest
// drop (FINDING 4649 on task 3436). The root page number read under the
// holder may then be stale; a latched root that no longer conforms or lost its
// ROOT flag restarts the descent when the holder names another root now, and
// is corruption only when the holder still names it ([Tree.staleRoot]).
//
// A caller releases the path after an error too. A panic of ctx releases it
// here.
func (t *Tree) descend(ctx context.Context, key []byte, toLevel int, mode readMode, p *path, failed *waitFrame) error {
	returned := false
	defer func() {
		if !returned {
			t.env.releasePath(p)
		}
	}()
	err := t.descendPath(ctx, key, toLevel, mode, p, failed)
	returned = true
	return err
}

// descendPath is the walk of [Tree.descend].
func (t *Tree) descendPath(ctx context.Context, key []byte, toLevel int, mode readMode, p *path, failed *waitFrame) error {
	countDescent(t.id)
	e := t.env
	p.depth = 0
	if err := t.openRoot(ctx, mode, p, failed); err != nil {
		return err
	}
	if p.root == 0 {
		// The frame may hold another page by now: a 0 read from it says nothing. A
		// caller that took it for an empty tree returned no entries, and no error
		// (rmp #4015).
		if !e.valid(&p.holder) {
			*failed = p.holder.waitFrame()
			return errRestart
		}
		return errEmpty
	}
	page, parent, expect := p.root, &p.holder, -1
	detached := p.holder.latch == latchS
	if detached {
		e.close(&p.holder)
		parent = nil
	}
	for d := range MaxTreeHeight {
		var r fref
		if p.own != nil && page == p.own.page {
			r = *p.own
			r.latch = latchBorrowed
		} else {
			var err error
			if r, err = e.open(ctx, page, mode, failed); err != nil {
				return err
			}
		}
		p.steps[d] = step{r: r, slot: -1}
		p.depth = d + 1
		cur := &p.steps[d]
		if parent != nil {
			if !e.valid(parent) {
				*failed = parent.waitFrame()
				return errRestart
			}
			e.close(parent)
		}
		cur.n = cur.r.header()
		cur.lsn = cur.r.load(wLSN)
		if reason, ok := cur.n.conforms(t.desc, t.owner, expect); !ok {
			if d == 0 && detached {
				return t.staleRoot(ctx, p, failed, reason)
			}
			return e.failOrRestart(&cur.r, failed, reason)
		}
		if cur.n.isRoot() != (d == 0) {
			const reason = "B+tree ROOT flag does not match the page's position"
			if d == 0 && detached {
				return t.staleRoot(ctx, p, failed, reason)
			}
			return e.failOrRestart(&cur.r, failed, reason)
		}
		if int(cur.n.level) <= toLevel {
			return nil
		}
		slot, child, ok := t.childFor(&cur.r, &cur.n, key)
		if !ok {
			return e.failOrRestart(&cur.r, failed, "B+tree internal entry invalid")
		}
		if !e.checkPage(child) {
			return e.failOrRestart(&cur.r, failed, "B+tree child page out of range")
		}
		cur.slot = slot
		page, parent, expect = child, &cur.r, int(cur.n.level)-1
	}
	return e.failOrRestart(&p.steps[p.depth-1].r, failed, "B+tree deeper than MaxTreeHeight")
}

// staleRoot resolves a failed check on the root page of a shared-mode descent
// that released the root holder before latching the root (see
// [Tree.descend]). It releases the path, re-reads the root page number
// optimistically, and returns errRestart when the holder no longer names the
// page — a split, shrink or drop changed the root meanwhile — or cannot be
// read consistently now; it reports corruption only when the holder still
// names the page that failed the check (§1.4 rule 7).
func (t *Tree) staleRoot(ctx context.Context, p *path, failed *waitFrame, reason string) error {
	e := t.env
	page := p.steps[0].r.page
	*failed = p.steps[0].r.waitFrame()
	e.releasePath(p)
	var q path
	var qf waitFrame
	err := t.openRoot(ctx, modeOptimistic, &q, &qf)
	same := err == nil && q.root == page && e.valid(&q.holder)
	e.releasePath(&q)
	if !same {
		return errRestart
	}
	return corrupt(e.kind, page, reason)
}

// ---- reading entries from a frame (atomic loads, §1.3) ----

// u16At loads the u16 at even byte offset off.
func (r *fref) u16At(off int) uint16 {
	return lo16(r.load(off/8) >> (8 * uint(off%8)))
}

// beWord returns the first 8 bytes of key as a big-endian word, zero-padded.
func beWord(key []byte) uint64 {
	if len(key) >= 8 {
		return binary.BigEndian.Uint64(key)
	}
	var v uint64
	for i, c := range key {
		v |= uint64(c) << (56 - 8*uint(i))
	}
	return v
}

// cmpBytesFrame compares the BYTES key of klen bytes at 8-aligned page offset
// off with key (§11.4). Page padding is zero, so zero-padded chunk compares
// followed by the length compare give memcmp order.
func cmpBytesFrame(r *fref, off, klen int, key []byte) int {
	at, both := off/8, min(klen, len(key))
	for ; both >= 8 && len(key) >= 8; at, both, key, klen = at+1, both-8, key[8:], klen-8 {
		if a, b := bits.ReverseBytes64(r.load(at)), binary.BigEndian.Uint64(key); a != b {
			if a < b {
				return -1
			}
			return 1
		}
	}
	if both > 0 { // the last word of the shorter key
		if a, b := bits.ReverseBytes64(r.load(at)), beWord(key); a != b {
			if a < b {
				return -1
			}
			return 1
		}
	}
	switch {
	case klen < len(key):
		return -1
	case klen > len(key):
		return 1
	}
	return 0
}

// cmpWordsFrame compares the WORDS key at 8-aligned page offset off with key.
func cmpWordsFrame(r *fref, off int, key []byte) int {
	for j := range len(key) / 8 {
		a, b := r.load(off/8+j), le.Uint64(key[8*j:])
		if a != b {
			if a < b {
				return -1
			}
			return 1
		}
	}
	return 0
}

// slottedAt decodes and bounds-checks slot i of a SLOTTED page.
func slottedAt(r *fref, n *node, i int) (off, klen, vlen int, flags EntryFlags, ok bool) {
	off = int(r.u16At(HeaderBytes + 2*i))
	if off%8 != 0 || off < int(n.upper) || off > PageSize-entryHeaderBytes {
		return 0, 0, 0, 0, false
	}
	h := r.load(off / 8)
	klen, vlen, flags = int(lo16(h)), int(lo16(h>>16)), EntryFlags(lo16(h>>32))
	size := slottedEntrySize(klen, vlen)
	if size > MaxEntryBytes || size > PageSize-off || klen > MaxKeyBytes || flags&^entryFlagsMask != 0 {
		return 0, 0, 0, 0, false
	}
	return off, klen, vlen, flags, true
}

// search returns the index of the first entry of a page whose key is >= key — > key when after is
// set — and whether an entry met on the way equals key: without after that is the entry returned.
// ok is false when an entry read on the way does not decode. The layout and the entry
// width are the same for the whole page, so they are chosen once (rmp #4186).
func (t *Tree) search(r *fref, n *node, key []byte, after bool) (idx int, found, ok bool) {
	if t.desc.Layout == LayoutFixed {
		idx, found = searchFixed(r, int(n.count), t.desc.widthAt(n.level)/8, key, after)
		return idx, found, true
	}
	lo, hi := 0, int(n.count)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		off, klen, _, _, ok := slottedAt(r, n, mid)
		if !ok {
			return 0, false, false
		}
		c := cmpBytesFrame(r, off+entryHeaderBytes, klen, key)
		found = found || c == 0
		if c < 0 || after && c == 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, found, true
}

// searchFixed is [Tree.search] on a FIXED page of count entries of width words each. A FIXED key
// has at least one word ([Descriptor.Validate]); the first one mostly decides.
func searchFixed(r *fref, count, width int, key []byte, after bool) (idx int, found bool) {
	first, rest := le.Uint64(key), key[8:]
	lo, hi := 0, count
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		at := HeaderBytes/8 + mid*width
		var less bool
		if w := r.load(at); w != first {
			less = w < first
		} else if c := cmpWordsFrame(r, 8*(at+1), rest); c != 0 {
			less = c < 0
		} else {
			found, less = true, after
		}
		if less {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, found
}

// childFor returns the entry index and child page an internal page routes key
// to: the last entry whose separator is <= key, or -1 and the leftmost child.
func (t *Tree) childFor(r *fref, n *node, key []byte) (int, uint64, bool) {
	next, _, ok := t.search(r, n, key, true)
	if !ok {
		return 0, 0, false
	}
	slot := next - 1
	if slot < 0 {
		return -1, n.leftmost, true
	}
	if t.desc.Layout == LayoutFixed {
		w := t.desc.innerWidth()
		return slot, r.load((HeaderBytes + slot*w + int(t.desc.KeyWidth)) / 8), true
	}
	off, klen, vlen, _, ok := slottedAt(r, n, slot)
	if !ok || vlen != childBytes {
		return 0, 0, false
	}
	return slot, r.load((off + entryHeaderBytes + pad8(klen)) / 8), true
}

// leafSearch returns the index of the first entry whose key is >= key and
// whether it equals key.
func (t *Tree) leafSearch(r *fref, n *node, key []byte) (idx int, found, ok bool) {
	return t.search(r, n, key, false)
}

// copyOut appends n bytes at 8-aligned page offset off to dst.
func copyOut(r *fref, off, n int, dst []byte) []byte {
	for j := 0; j < n; j += 8 {
		w := r.load((off + j) / 8)
		for b := 0; b < 8 && j+b < n; b++ {
			dst = append(dst, lo8(w>>(8*uint(b))))
		}
	}
	return dst
}

// Get looks key up and appends its value to dst. It returns the extended
// slice, the entry's flags and true when key is present; dst unchanged and
// false when it is absent. ctx bounds every wait. Errors: ErrInvalidKey or
// ErrEntryTooLarge for a malformed key, ErrTreeNotFound or ErrTreeDropped,
// a corruption error wrapping pagefile.ErrCorrupt, page-cache errors and
// ctx's error.
//
// A hit allocates nothing when dst has the capacity of the value.
func (t *Tree) Get(ctx context.Context, key, dst []byte) ([]byte, EntryFlags, bool, error) {
	if err := t.checkKey(key); err != nil {
		return dst, 0, false, err
	}
	var p path
	var failed waitFrame
	for attempt := 0; ; attempt++ {
		out, flags, _, found, err := t.getOnce(ctx, key, dst, modeFor(attempt), &p, &failed)
		t.env.releasePath(&p)
		if !errors.Is(err, errRestart) {
			return out, flags, found, err
		}
		if err := t.env.backoff(ctx, attempt, failed); err != nil {
			return dst, 0, false, err
		}
	}
}

// getOnce is one attempt of [Tree.Get]. It also returns the index of the entry in its leaf, or that
// at which the key would be inserted; the leaf is the last step of p, which has no step for an
// empty tree. The caller releases p.
func (t *Tree) getOnce(ctx context.Context, key, dst []byte, mode readMode, p *path, failed *waitFrame) (_ []byte, _ EntryFlags, idx int, found bool, _ error) {
	e := t.env
	err := t.descend(ctx, key, 0, mode, p, failed)
	if errors.Is(err, errEmpty) {
		if !e.valid(&p.holder) {
			*failed = p.holder.waitFrame()
			return dst, 0, 0, false, errRestart
		}
		return dst, 0, 0, false, nil
	}
	if err != nil {
		return dst, 0, 0, false, err
	}
	leaf := p.last()
	idx, found, ok := t.leafSearch(&leaf.r, &leaf.n, key)
	if !ok {
		return dst, 0, 0, false, e.failOrRestart(&leaf.r, failed, "B+tree leaf entry invalid")
	}
	if !found {
		if !e.valid(&leaf.r) {
			*failed = leaf.r.waitFrame()
			return dst, 0, 0, false, errRestart
		}
		return dst, 0, idx, false, nil
	}
	var off, n int
	var flags EntryFlags
	if t.desc.Layout == LayoutFixed {
		off = HeaderBytes + idx*t.desc.leafWidth() + int(t.desc.KeyWidth)
		n = int(t.desc.EntryWidth - t.desc.KeyWidth)
	} else {
		eo, klen, vlen, f, ok := slottedAt(&leaf.r, &leaf.n, idx)
		if !ok {
			return dst, 0, 0, false, e.failOrRestart(&leaf.r, failed, "B+tree leaf entry invalid")
		}
		off, n, flags = eo+entryHeaderBytes+pad8(klen), vlen, f
	}
	out := copyOut(&leaf.r, off, n, dst)
	if !e.valid(&leaf.r) {
		*failed = leaf.r.waitFrame()
		return dst, 0, 0, false, errRestart
	}
	return out, flags, idx, true, nil
}
