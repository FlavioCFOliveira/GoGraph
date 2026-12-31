package btree

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
)

// ---- reading entries from a private image ----

// imgNode decodes the header of an image.
func imgNode(img *[PageSize]byte) (n node) {
	var w [8]uint64
	for i := wTypeWord; i <= wLeftmost; i++ {
		w[i] = le.Uint64(img[8*i:])
	}
	decodeNode(&w, &n)
	return n
}

// imgSlotted decodes and bounds-checks slot i of a SLOTTED image.
func imgSlotted(img *[PageSize]byte, n *node, i int) (off, klen, vlen int, flags EntryFlags, ok bool) {
	if i < 0 || i >= int(n.count) {
		return 0, 0, 0, 0, false
	}
	off = int(le.Uint16(img[HeaderBytes+2*i:]))
	if off%8 != 0 || off < int(n.upper) || off > PageSize-entryHeaderBytes {
		return 0, 0, 0, 0, false
	}
	h := le.Uint64(img[off:])
	klen, vlen, flags = int(lo16(h)), int(lo16(h>>16)), EntryFlags(lo16(h>>32))
	size := slottedEntrySize(klen, vlen)
	if size > MaxEntryBytes || size > PageSize-off || klen > MaxKeyBytes || flags&^entryFlagsMask != 0 {
		return 0, 0, 0, 0, false
	}
	return off, klen, vlen, flags, true
}

// imgEntry returns key, value (or child bytes) and flags of entry i of an
// image of a page of level n.level. The slices alias img.
func (t *Tree) imgEntry(img *[PageSize]byte, n *node, i int) (key, val []byte, flags EntryFlags, ok bool) {
	if t.desc.Layout == LayoutFixed {
		w := t.desc.widthAt(n.level)
		if i < 0 || i >= int(n.count) {
			return nil, nil, 0, false
		}
		at := HeaderBytes + i*w
		kw := int(t.desc.KeyWidth)
		return img[at : at+kw], img[at+kw : at+w], 0, true
	}
	off, klen, vlen, f, ok := imgSlotted(img, n, i)
	if !ok {
		return nil, nil, 0, false
	}
	k := off + entryHeaderBytes
	v := k + pad8(klen)
	return img[k : k+klen], img[v : v+vlen], f, true
}

// cmpKeys compares two keys of t's key format.
func (t *Tree) cmpKeys(a, b []byte) int {
	if t.desc.KeyFormat == KeyBytes {
		return bytes.Compare(a, b)
	}
	for j := 0; j+8 <= len(a) && j+8 <= len(b); j += 8 {
		x, y := le.Uint64(a[j:]), le.Uint64(b[j:])
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// imgSearch returns the first index whose key is >= key (leaf) or, with
// route set, the routing slot of key (last separator <= key, -1 for the
// leftmost child).
func (t *Tree) imgSearch(img *[PageSize]byte, n *node, key []byte, route bool) (int, bool, bool) {
	lo, hi := 0, int(n.count)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		k, _, _, ok := t.imgEntry(img, n, mid)
		if !ok {
			return 0, false, false
		}
		c := t.cmpKeys(k, key)
		if c < 0 || (route && c == 0) {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if route {
		return lo - 1, false, true
	}
	if lo == int(n.count) {
		return lo, false, true
	}
	k, _, _, ok := t.imgEntry(img, n, lo)
	return lo, ok && t.cmpKeys(k, key) == 0, ok
}

// imgChild returns the child page of routing slot (-1: leftmost).
func (t *Tree) imgChild(img *[PageSize]byte, n *node, slot int) (uint64, bool) {
	if slot < 0 {
		return n.leftmost, true
	}
	_, v, _, ok := t.imgEntry(img, n, slot)
	if !ok || len(v) != childBytes {
		return 0, false
	}
	return le.Uint64(v), true
}

// copyFrame copies the whole page of r into img with atomic loads.
func copyFrame(r *fref, img *[PageSize]byte) {
	for i := range pageWords {
		le.PutUint64(img[8*i:], r.load(i))
	}
}

// copyWords copies words [from, to) of a frame into img at the same offsets,
// with atomic loads (§1.3); the range is clamped to the page.
func copyWords(w []uint64, img *[PageSize]byte, from, to int) {
	from, to = max(from, 0), min(to, pageWords)
	for i := from; i < to; i++ {
		le.PutUint64(img[8*i:], atomic.LoadUint64(&w[i]))
	}
}

// ---- cursor ----

// Cursor iterates the entries of a tree in ascending key order over a range
// [lo, hi). It reads one leaf at a time into a private copy, validated before
// it is decoded (§1.3), and moves right through sibling links; when a link is
// stale (the next leaf's left link does not name the previous leaf, after a
// concurrent split or merge) it re-descends from the last key returned. Every
// entry it returns was present in the tree when its leaf was copied; entries
// inserted or deleted concurrently may or may not be seen.
//
// The leaf a seek lands on is not copied whole (sprint 382 decision D594): the
// seek searches it in place with atomic loads, as [Tree.Get] does, and Next
// copies one entry at a time into the private image, at its page offset,
// validating the leaf's frame version after each copy. A copy that fails
// validation (the leaf changed or was evicted since the seek) re-seeks from
// the last key returned, and the cursor then copies whole leaves, as it does
// for every leaf it reaches by moving right, so a hot leaf cannot starve it.
//
// A Cursor is owned by one goroutine and is not safe for concurrent use. Key,
// Value and Flags are valid until the next call to Next or Close. Next
// allocates nothing. A closed cursor returns no entry, its Err is not nil, and a
// second Close does nothing: what Close gives back for another cursor is the state, never
// the Cursor the caller holds (rmp #4079).
type Cursor struct{ *scan }

// scan is the state of a [Cursor], pooled by its tree's env.
type scan struct {
	img   [PageSize]byte
	loBuf [maxKeyBuf]byte
	hiBuf [maxKeyBuf]byte
	last  [maxKeyBuf]byte
	ctx   context.Context //nolint:containedctx // a cursor is a scoped iteration bound to its caller's context
	tree  Tree            // the cursor's own copy, which t points to
	t     *Tree
	err   error
	key   []byte
	val   []byte
	n     node
	page  uint64
	// lw is the frame of the current leaf while lazy is set: its entries
	// are copied on demand and validated against v (see loadEntry). eager
	// makes every later seek copy its leaf whole, once a lazy copy failed.
	lw    []uint64
	lazy  bool
	eager bool
	// f and v are the frame and version the current leaf was copied
	// from: a right sibling whose left link does not name the leaf is
	// corruption only if the leaf is still unchanged (see moveRight).
	v     pagecache.Version
	f     uint32
	idx   int
	loN   int
	hiN   int
	lastN int
	flags EntryFlags
	state uint8
	hasLo bool
	hasHi bool
}

const (
	cursorStart uint8 = iota
	cursorOnLeaf
	cursorReseek
	cursorDone
)

// errCursorClosed is the error of a [Cursor] that was closed.
var errCursorClosed = errors.New("btree: cursor is closed")

// closedScan is the state of every closed cursor. Nothing writes to it.
var closedScan = &scan{err: errCursorClosed, state: cursorDone}

// Seek returns a cursor over the entries with lo <= key < hi; a nil lo means
// from the first entry, a nil hi up to the last. Bounds are validated as keys
// (an invalid bound makes the first Next fail with the error). The cursor
// holds no latch between calls; Close returns it to the tree's pool.
func (t *Tree) Seek(ctx context.Context, lo, hi []byte) *Cursor {
	return &Cursor{t.seek(ctx, lo, hi)} // small enough to inline, so a cursor that stays local is not allocated
}

func (t *Tree) seek(ctx context.Context, lo, hi []byte) *scan {
	c, _ := t.env.scans.Get().(*scan)
	if c == nil {
		c = new(scan)
	}
	// A copy, so that a caller's sub-tree handle ([Forest.Subtree]) does not
	// escape: one allocation per seek (rmp #3535). A Tree never changes.
	c.tree = *t
	c.ctx, c.t, c.err, c.key, c.val, c.flags = ctx, &c.tree, nil, nil, nil, 0
	c.state, c.page, c.idx, c.lastN = cursorStart, 0, 0, 0
	c.f, c.v = pagecache.UnmappedFrame, 0
	c.lw, c.lazy, c.eager = nil, false, false
	c.hasLo, c.hasHi = lo != nil, hi != nil
	if lo != nil {
		if err := t.checkKey(lo); err != nil {
			c.err, c.state = err, cursorDone
		}
		c.loN = copy(c.loBuf[:], lo)
	}
	if hi != nil {
		if err := t.checkKey(hi); err != nil {
			c.err, c.state = err, cursorDone
		}
		c.hiN = copy(c.hiBuf[:], hi)
	}
	return c
}

// Next advances to the next entry and reports whether there is one. It
// returns false at the end of the range or on an error (see Err).
func (c *scan) Next() bool {
	if c.state == cursorDone {
		return false
	}
	t := c.t
	for steps := 0; ; steps++ {
		if err := c.ctx.Err(); err != nil {
			return c.fail(err)
		}
		switch c.state {
		case cursorStart:
			var from []byte
			if c.hasLo {
				from = c.loBuf[:c.loN]
			}
			if err := c.seekLeaf(from, false); err != nil {
				return c.fail(err)
			}
		case cursorReseek:
			if err := c.seekLeaf(c.last[:c.lastN], true); err != nil {
				return c.fail(err)
			}
		}
		if c.state == cursorDone {
			return false
		}
		if c.idx < int(c.n.count) {
			if c.lazy && !c.loadEntry(c.idx) {
				// The leaf changed since the seek: re-seek, copying whole
				// leaves from now on.
				c.lazy, c.eager, c.lw = false, true, nil
				if c.hasLastKey() {
					c.state = cursorReseek
				} else {
					c.state = cursorStart
				}
				continue
			}
			k, v, f, ok := t.imgEntry(&c.img, &c.n, c.idx)
			if !ok {
				return c.fail(corrupt(t.env.kind, c.page, "B+tree leaf entry invalid"))
			}
			if c.hasHi && t.cmpKeys(k, c.hiBuf[:c.hiN]) >= 0 {
				c.state = cursorDone
				return false
			}
			c.idx++
			c.key, c.val, c.flags = k, v, f
			c.lastN = copy(c.last[:], k)
			return true
		}
		c.lazy, c.lw = false, nil
		if err := c.moveRight(); err != nil {
			return c.fail(err)
		}
	}
}

// SkipLeaf moves on to the last entry of the current leaf that lies in the range, and
// returns how many entries it passed: 0 before the first Next, or when the leaf changed
// since it was read, and Next then goes on as usual. A caller that only counts entries
// alternates it with Next, and reads a few entries of each leaf instead of all.
//
// It is for the packages of the engine, not for programs that use a store.
func (c *scan) SkipLeaf() int {
	if c.state != cursorOnLeaf || !c.hasLastKey() {
		return 0
	}
	entry := func(i int) (key, val []byte, flags EntryFlags, ok bool) {
		if c.lazy && !c.loadEntry(i) {
			return nil, nil, 0, false
		}
		return c.t.imgEntry(&c.img, &c.n, i)
	}
	from, to := c.idx, int(c.n.count) // the entries before from are in the range, those at to and after are not
	lastKey, lastVal, lastFlags := c.key, c.val, c.flags
	for step := to - 1; from < to; step = int(uint(from+to) >> 1) {
		key, val, flags, ok := entry(step) // the last entry first: most leaves are in the range as a whole
		if !ok {
			return 0
		}
		if c.hasHi && c.t.cmpKeys(key, c.hiBuf[:c.hiN]) >= 0 {
			to = step
			continue
		}
		from = step + 1
		lastKey, lastVal, lastFlags = key, val, flags
	}
	n := from - c.idx
	if n > 0 {
		c.key, c.val, c.flags, c.idx = lastKey, lastVal, lastFlags, from
		c.lastN = copy(c.last[:], lastKey)
	}
	return n
}

// loadEntry copies entry i of the lazily read leaf — its slot word and entry
// (SLOTTED) or its fixed-width entry (FIXED) — into the private image at its
// page offsets, and reports whether the leaf's frame is still at the version
// the seek read: only then is the copy the entry of that leaf version. A torn
// read can only produce offsets the clamps keep inside the page; it then fails
// the validation.
func (c *scan) loadEntry(i int) bool {
	t := c.t
	if t.desc.Layout == LayoutFixed {
		w := t.desc.widthAt(c.n.level)
		at := HeaderBytes + i*w
		copyWords(c.lw, &c.img, at/8, (at+w+7)/8)
	} else {
		sw := (HeaderBytes + 2*i) / 8
		copyWords(c.lw, &c.img, sw, sw+1)
		if HeaderBytes+2*i+2 <= PageSize {
			off := int(le.Uint16(c.img[HeaderBytes+2*i:]))
			if off%8 == 0 && off >= HeaderBytes && off <= PageSize-entryHeaderBytes {
				copyWords(c.lw, &c.img, off/8, off/8+1)
				h := le.Uint64(c.img[off:])
				size := min(slottedEntrySize(int(lo16(h)), int(lo16(h>>16))), PageSize-off)
				copyWords(c.lw, &c.img, off/8, (off+size+7)/8)
			}
		}
	}
	return t.env.frames.Validate(c.f, c.v)
}

// fail records err and ends the cursor.
func (c *scan) fail(err error) bool {
	c.err, c.state = err, cursorDone
	c.key, c.val = nil, nil
	return false
}

// seekLeaf copies the leaf covering key (nil: the first leaf) and positions
// at its first entry >= key, or > key when after is set.
func (c *scan) seekLeaf(key []byte, after bool) error {
	t, e := c.t, c.t.env
	var p path
	var failed waitFrame
	var zero [maxKeyBuf]byte
	if key == nil {
		key = zero[:0]
		if t.desc.Layout == LayoutFixed {
			key = zero[:t.desc.KeyWidth]
		}
	}
	for attempt := 0; ; attempt++ {
		err := t.descend(c.ctx, key, 0, modeFor(attempt), &p, &failed)
		switch {
		case errors.Is(err, errEmpty):
			ok := e.valid(&p.holder)
			e.releasePath(&p)
			if ok {
				c.state = cursorDone
				return nil
			}
			failed = p.holder.waitFrame()
			err = errRestart
		case err == nil && !c.eager:
			// Search the leaf in place; Next copies the entries it returns
			// (D594).
			leaf := p.last()
			idx, found, ok := t.leafSearch(&leaf.r, &leaf.n, key)
			if !ok {
				err = e.failOrRestart(&leaf.r, &failed, "B+tree leaf entry invalid")
				e.releasePath(&p)
				break
			}
			valid := e.valid(&leaf.r)
			page, n := leaf.r.page, leaf.n
			c.f, c.v, c.lw = leaf.r.f, e.versionOf(&leaf.r), leaf.r.w
			e.releasePath(&p)
			if !valid {
				failed, err = leaf.r.waitFrame(), errRestart
				break
			}
			if after && found {
				idx++
			}
			c.page, c.n, c.idx, c.state, c.lazy = page, n, idx, cursorOnLeaf, true
			return nil
		case err == nil:
			leaf := p.last()
			copyFrame(&leaf.r, &c.img)
			ok := e.valid(&leaf.r)
			page := leaf.r.page
			c.f, c.v = leaf.r.f, e.versionOf(&leaf.r)
			e.releasePath(&p)
			if !ok {
				failed, err = leaf.r.waitFrame(), errRestart
				break
			}
			c.page, c.n = page, imgNode(&c.img)
			if reason, ok := c.n.conforms(t.desc, t.owner, 0); !ok {
				return corrupt(e.kind, page, reason)
			}
			idx, found, ok := t.imgSearch(&c.img, &c.n, key, false)
			if !ok {
				return corrupt(e.kind, page, "B+tree leaf entry invalid")
			}
			if after && found {
				idx++
			}
			c.idx, c.state = idx, cursorOnLeaf
			return nil
		default:
			e.releasePath(&p)
		}
		if !errors.Is(err, errRestart) {
			return err
		}
		if err := e.backoff(c.ctx, attempt, failed); err != nil {
			return err
		}
	}
}

// moveRight copies the right sibling of the current leaf, or ends the cursor
// at the last leaf. A sibling whose left link does not name the current leaf,
// or that is no longer a leaf of this tree, makes the cursor re-descend from
// its last key. It is corruption only when the current leaf is still
// unchanged since it was copied: every structure modification that changes a
// leaf's right sibling's left link (a split of the leaf, a merge of either
// page) also changes the leaf, so an unchanged leaf whose right sibling does
// not link back is a broken chain. Two concurrent modifications in a row can
// make the same right page fail twice; that is not corruption.
func (c *scan) moveRight() error {
	t, e := c.t, c.t.env
	right := c.n.right
	if right == 0 {
		c.state = cursorDone
		return nil
	}
	if !e.checkPage(right) {
		return corrupt(e.kind, c.page, "B+tree right sibling out of range")
	}
	from := c.page
	var failed waitFrame
	for attempt := 0; ; attempt++ {
		r, err := e.open(c.ctx, right, modeFor(attempt), &failed)
		if err == nil {
			copyFrame(&r, &c.img)
			ok := e.valid(&r)
			nf, nv := r.f, e.versionOf(&r)
			e.close(&r)
			if ok {
				// The leaf being left must not have changed since its copy
				// for a mismatch below to be corruption.
				unchanged := c.f != pagecache.UnmappedFrame &&
					e.frames.Holds(c.f, pagecache.MakeBinding(uint8(e.kind), from)) && e.frames.Validate(c.f, c.v)
				n := imgNode(&c.img)
				if _, conf := n.conforms(t.desc, t.owner, 0); !conf || n.left != from {
					if unchanged {
						return corrupt(e.kind, from, "B+tree right sibling link inconsistent")
					}
					if c.lastN == 0 && !c.hasLastKey() {
						c.state = cursorStart
					} else {
						c.state = cursorReseek
					}
					return nil
				}
				c.page, c.n, c.idx, c.f, c.v = right, n, 0, nf, nv
				return nil
			}
			failed, err = r.waitFrame(), errRestart
		}
		if !errors.Is(err, errRestart) {
			return err
		}
		if err := e.backoff(c.ctx, attempt, failed); err != nil {
			return err
		}
	}
}

// hasLastKey reports whether the cursor has returned an entry yet.
func (c *scan) hasLastKey() bool { return c.key != nil }

// Key returns the current entry's key; it aliases the cursor's copy.
func (c *scan) Key() []byte { return c.key }

// Value returns the current entry's value; it aliases the cursor's copy.
func (c *scan) Value() []byte { return c.val }

// Flags returns the current entry's flags (0 for FIXED trees).
func (c *scan) Flags() EntryFlags { return c.flags }

// Err returns the error that ended the iteration, or nil.
func (c *scan) Err() error { return c.err }

// Close ends the iteration and returns its state to the tree's pool. Closing a closed or
// zero cursor does nothing.
func (c *Cursor) Close() {
	s := c.scan
	if s == nil || s == closedScan {
		return
	}
	c.scan = closedScan
	e := s.t.env
	s.t, s.ctx, s.key, s.val, s.err, s.lw = nil, nil, nil, nil, nil, nil
	e.scans.Put(s)
}
