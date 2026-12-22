package storecheck

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// B+tree page layout (§11.1–§11.3), decoded here from the format document.
const (
	btHeaderBytes   = btree.HeaderBytes // common 32 + node 32
	btOffRight      = 32
	btOffLeft       = 40
	btOffLevel      = 48
	btOffLayout     = 49
	btOffKeyFormat  = 50
	btOffNodeFlags  = 51
	btOffKeyWidth   = 52
	btOffEntryWidth = 54
	btOffLeftmost   = 56
	btFlagRoot      = 1
	btChildBytes    = 8
	btEntryHdrBytes = 8
	btBodyBytes     = pageSize - btHeaderBytes
	btFlagsKnown    = btree.FlagOversize | btree.FlagValueChain
)

// Root directory geometry (§12.1): pages 3–7 of index.bin, 16-byte entries.
const (
	dirFirstPage  = 3
	dirPages      = 5
	dirEntryBytes = 16
	dirBody       = pageSize - pagefile.PageHeaderBytes
	treeInUse     = 1 << 0
	treeDropped   = 1 << 1
	treeReleasing = 1 << 2
	treeFlagsKnwn = treeInUse | treeDropped | treeReleasing
)

// entry is one leaf entry of a walked tree, with its location.
type entry struct {
	key, val []byte
	flags    btree.EntryFlags
	page     uint64
	off      int
}

// treeSpec names one tree to walk.
type treeSpec struct {
	k     pagefile.FileKind
	owner uint64
	desc  btree.Descriptor
	name  string
	// retiredOK accepts RETIRED pages (a releasing tree).
	retiredOK bool
}

// nodeHdr is a decoded B+tree page header.
type nodeHdr struct {
	right, left, leftmost uint64
	owner                 uint64
	level                 uint8
	layout                btree.Layout
	keyFormat             btree.KeyFormat
	flags                 uint8
	keyWidth, entryWidth  uint16
	lower, upper, count   uint16
	typ                   pagefile.PageType
}

// decodeNodeHdr decodes the common and node headers of a B+tree page.
func decodeNodeHdr(p *page) nodeHdr {
	le := binary.LittleEndian
	return nodeHdr{
		typ:        pagefile.PageType(p[12]),
		owner:      le.Uint64(p[16:]),
		lower:      le.Uint16(p[24:]),
		upper:      le.Uint16(p[26:]),
		count:      le.Uint16(p[28:]),
		right:      le.Uint64(p[btOffRight:]),
		left:       le.Uint64(p[btOffLeft:]),
		level:      p[btOffLevel],
		layout:     btree.Layout(p[btOffLayout]),
		keyFormat:  btree.KeyFormat(p[btOffKeyFormat]),
		flags:      p[btOffNodeFlags],
		keyWidth:   le.Uint16(p[btOffKeyWidth:]),
		entryWidth: le.Uint16(p[btOffEntryWidth:]),
		leftmost:   le.Uint64(p[btOffLeftmost:]),
	}
}

// compareKeys compares two keys of format f (§11.4).
func compareKeys(f btree.KeyFormat, a, b []byte) int {
	if f != btree.KeyWords {
		return bytes.Compare(a, b)
	}
	for i := 0; i+8 <= len(a) && i+8 <= len(b); i += 8 {
		x, y := binary.LittleEndian.Uint64(a[i:]), binary.LittleEndian.Uint64(b[i:])
		switch {
		case x < y:
			return -1
		case x > y:
			return 1
		}
	}
	return len(a) - len(b)
}

// treeWalk is the state of one tree walk.
type treeWalk struct {
	c      *checker
	spec   treeSpec
	levels [btree.MaxTreeHeight][]uint64
	hdrs   map[uint64]nodeHdr
	out    []entry
	bufs   [btree.MaxTreeHeight + 1]page
	top    int
	failed bool
}

// walkTree verifies the tree rooted at root and returns its leaf entries in
// key order (nil when root is 0). Every page it reaches is claimed in the
// structure's reached set under spec.name.
func (c *checker) walkTree(spec treeSpec, root uint64) []entry {
	if root == 0 {
		return nil
	}
	w := &treeWalk{c: c, spec: spec, hdrs: map[uint64]nodeHdr{}, top: -1}
	w.walk(root, -1, true, nil, nil, 0)
	if w.failed {
		return w.out
	}
	for lvl := 0; lvl <= w.top; lvl++ {
		chain := w.levels[lvl]
		if len(chain) == 0 {
			c.addPage(KindBTree, spec.k, root, -1, "%s: level %d of %d has no page", spec.name, lvl, w.top)
			continue
		}
		for i, pg := range chain {
			h := w.hdrs[pg]
			var wantLeft, wantRight uint64
			if i > 0 {
				wantLeft = chain[i-1]
			}
			if i+1 < len(chain) {
				wantRight = chain[i+1]
			}
			if h.left != wantLeft {
				c.addPage(KindBTreeSibling, spec.k, pg, btOffLeft, "%s: left sibling %d, want %d", spec.name, h.left, wantLeft)
			}
			if h.right != wantRight {
				c.addPage(KindBTreeSibling, spec.k, pg, btOffRight, "%s: right sibling %d, want %d", spec.name, h.right, wantRight)
			}
		}
	}
	return w.out
}

// walk verifies page pg and its sub-tree, whose keys lie in [lo, hi) (nil:
// open), at depth depth; lvl is the level its parent expects (-1: any).
func (w *treeWalk) walk(pg uint64, lvl int, isRoot bool, lo, hi []byte, depth int) {
	c, s := w.c, w.spec
	if depth > btree.MaxTreeHeight {
		c.addPage(KindBTree, s.k, pg, -1, "%s: deeper than the height limit %d", s.name, btree.MaxTreeHeight)
		w.failed = true
		return
	}
	if pg == 0 || pg >= c.pages[s.k] || pagefile.IsReservedPage(s.k, pg) {
		c.addPage(KindBTree, s.k, pg, -1, "%s: child page %d outside the file (%d pages) or reserved", s.name, pg, c.pages[s.k])
		w.failed = true
		return
	}
	if !c.claim(s.k, pg, s.name) {
		w.failed = true
		return
	}
	c.checkReachedCode(s.k, pg, s.name, s.retiredOK)
	if !c.usable(s.k, pg) {
		w.failed = true // level 1 reported the page
		return
	}
	buf := &w.bufs[depth]
	if err := c.readPage(s.k, pg, buf); err != nil {
		c.addPage(KindBTree, s.k, pg, -1, "%s: read: %v", s.name, err)
		w.failed = true
		return
	}
	c.rep.Stats.TreePages++
	h := decodeNodeHdr(buf)
	if reason := w.conforms(&h, lvl); reason != "" {
		c.addPage(KindBTree, s.k, pg, 32, "%s: %s", s.name, reason)
		w.failed = true
		return
	}
	if (h.flags&btFlagRoot != 0) != isRoot {
		c.addPage(KindBTree, s.k, pg, btOffNodeFlags, "%s: ROOT flag %v, want %v", s.name, h.flags&btFlagRoot != 0, isRoot)
	}
	w.hdrs[pg] = h
	if int(h.level) > w.top {
		w.top = int(h.level)
	}
	w.levels[h.level] = append(w.levels[h.level], pg)
	n := int(h.count)
	keys := make([][]byte, 0, n)
	children := make([]uint64, 0, n+1)
	if h.level > 0 {
		children = append(children, h.leftmost)
	}
	for i := range n {
		key, val, f, off, reason := w.entryAt(buf, &h, i)
		if reason != "" {
			c.addPage(KindBTree, s.k, pg, int64(off), "%s: entry %d: %s", s.name, i, reason)
			w.failed = true
			return
		}
		if i > 0 && compareKeys(s.desc.KeyFormat, keys[i-1], key) >= 0 {
			c.addPage(KindBTreeOrder, s.k, pg, int64(off), "%s: entry %d key %x not above key %x", s.name, i, key, keys[i-1])
		}
		if (lo != nil && compareKeys(s.desc.KeyFormat, key, lo) < 0) || (hi != nil && compareKeys(s.desc.KeyFormat, key, hi) >= 0) {
			c.addPage(KindBTreeOrder, s.k, pg, int64(off), "%s: entry %d key %x outside the parent range [%x, %x)", s.name, i, key, lo, hi)
		}
		keys = append(keys, key)
		if h.level == 0 {
			w.out = append(w.out, entry{key: bytes.Clone(key), val: bytes.Clone(val), flags: f, page: pg, off: off})
			continue
		}
		if len(val) != btChildBytes || f != 0 {
			c.addPage(KindBTree, s.k, pg, int64(off), "%s: internal entry %d child of %d bytes, flags %d", s.name, i, len(val), f)
			w.failed = true
			return
		}
		children = append(children, binary.LittleEndian.Uint64(val))
	}
	if h.level == 0 {
		return
	}
	// The children are copied out: buf is reused by the next walk at this
	// depth only after this loop, as each child walks at depth+1.
	for i, child := range children {
		clo, chi := lo, hi
		if i > 0 {
			clo = keys[i-1]
		}
		if i < len(keys) {
			chi = keys[i]
		}
		w.walk(child, int(h.level)-1, false, clo, chi, depth+1)
	}
}

// conforms checks a page header against the tree's shape (§4.4, §11).
func (w *treeWalk) conforms(h *nodeHdr, lvl int) string {
	d := w.spec.desc
	wantType := pagefile.PageTypeBTreeInternal
	if h.level == 0 {
		wantType = pagefile.PageTypeBTreeLeaf
	}
	switch {
	case h.typ != wantType:
		return fmt.Sprintf("page type %d does not match level %d", h.typ, h.level)
	case h.owner != w.spec.owner:
		return fmt.Sprintf("owner %d, want %d", h.owner, w.spec.owner)
	case lvl >= 0 && int(h.level) != lvl:
		return fmt.Sprintf("level %d, parent expects %d", h.level, lvl)
	case int(h.level) >= btree.MaxTreeHeight:
		return fmt.Sprintf("level %d above the height limit", h.level)
	case h.layout != d.Layout || h.keyFormat != d.KeyFormat:
		return fmt.Sprintf("layout %d key format %d, tree has %d %d", h.layout, h.keyFormat, d.Layout, d.KeyFormat)
	case h.flags&^btFlagRoot != 0:
		return "node flags reserved bits set"
	case h.level == 0 && h.leftmost != 0:
		return "leaf carries a leftmost child"
	case h.level > 0 && h.leftmost == 0:
		return "internal page has no leftmost child"
	}
	if d.Layout == btree.LayoutFixed {
		width := int(d.EntryWidth)
		if h.level > 0 {
			width = int(d.KeyWidth) + btChildBytes
		}
		switch {
		case h.keyWidth != d.KeyWidth || int(h.entryWidth) != width:
			return fmt.Sprintf("FIXED widths %d/%d, tree has %d/%d", h.keyWidth, h.entryWidth, d.KeyWidth, width)
		case int(h.count) > btBodyBytes/width:
			return fmt.Sprintf("FIXED item count %d above capacity", h.count)
		case int(h.lower) != btHeaderBytes+int(h.count)*width || int(h.upper) != pageSize:
			return fmt.Sprintf("FIXED hole [%d, %d) does not match %d entries", h.lower, h.upper, h.count)
		}
		return ""
	}
	switch {
	case h.keyWidth != 0 || h.entryWidth != 0:
		return "SLOTTED widths not zero"
	case int(h.count) > btBodyBytes/(btEntryHdrBytes+2):
		return fmt.Sprintf("SLOTTED item count %d above capacity", h.count)
	case int(h.lower) != pad8(btHeaderBytes+2*int(h.count)):
		return fmt.Sprintf("SLOTTED lower %d does not match %d slots", h.lower, h.count)
	case h.upper < h.lower || int(h.upper) > pageSize || h.upper%8 != 0:
		return fmt.Sprintf("SLOTTED upper %d invalid", h.upper)
	}
	return ""
}

// entryAt decodes entry i of the page: key, value (an internal entry's value
// is its child page), flags and offset, or a reason it does not decode.
func (w *treeWalk) entryAt(p *page, h *nodeHdr, i int) (key, val []byte, f btree.EntryFlags, off int, reason string) {
	d := w.spec.desc
	if d.Layout == btree.LayoutFixed {
		width := int(d.EntryWidth)
		if h.level > 0 {
			width = int(d.KeyWidth) + btChildBytes
		}
		off = btHeaderBytes + i*width
		kw := int(d.KeyWidth)
		return p[off : off+kw], p[off+kw : off+width], 0, off, ""
	}
	off = int(binary.LittleEndian.Uint16(p[btHeaderBytes+2*i:]))
	if off < int(h.upper) || off%8 != 0 || off > pageSize-btEntryHdrBytes {
		return nil, nil, 0, off, fmt.Sprintf("slot offset %d outside [%d, %d)", off, h.upper, pageSize)
	}
	le := binary.LittleEndian
	kb, vb := int(le.Uint16(p[off:])), int(le.Uint16(p[off+2:]))
	f = btree.EntryFlags(le.Uint16(p[off+4:]))
	size := btEntryHdrBytes + pad8(kb) + pad8(vb)
	switch {
	case le.Uint16(p[off+6:]) != 0:
		return nil, nil, 0, off, "entry header reserved bits set"
	case f&^btFlagsKnown != 0:
		return nil, nil, 0, off, fmt.Sprintf("entry flags %#x unknown", uint16(f))
	case kb == 0 || kb > btree.MaxKeyBytes: // §11.4: a stored key has 1 to MaxKeyBytes bytes (rmp #3741)
		return nil, nil, 0, off, fmt.Sprintf("key of %d bytes", kb)
	case size > btree.MaxEntryBytes || size > pageSize-off:
		return nil, nil, 0, off, fmt.Sprintf("entry of %d bytes beyond its bounds", size)
	}
	ko := off + btEntryHdrBytes
	vo := ko + pad8(kb)
	return p[ko : ko+kb], p[vo : vo+vb], f, off, ""
}

// pad8 rounds x up to a multiple of 8 (§1.1).
func pad8(x int) int { return (x + 7) &^ 7 }

// dirEntry is one root-directory entry (§12.1).
type dirEntry struct {
	root  uint64
	desc  btree.Descriptor
	flags uint16
	page  uint64
	off   int
}

// readDirectory decodes the root directory of index.bin and checks each
// entry's shape.
func (c *checker) readDirectory() map[uint32]dirEntry {
	out := map[uint32]dirEntry{}
	const k = pagefile.FileKindIndex
	for i := range dirPages {
		pg := uint64(dirFirstPage + i)
		if !c.usable(k, pg) {
			continue
		}
		if err := c.readPage(k, pg, &c.scratch); err != nil {
			c.addPage(KindBTree, k, pg, -1, "read root directory: %v", err)
			continue
		}
		for off := pagefile.PageHeaderBytes; off+dirEntryBytes <= pageSize; off += dirEntryBytes {
			id := (i*dirBody + off - pagefile.PageHeaderBytes) / dirEntryBytes
			if id >= btree.MaxTrees {
				break
			}
			b := c.scratch[off : off+dirEntryBytes]
			if allZero(b) {
				continue
			}
			le := binary.LittleEndian
			e := dirEntry{
				root: le.Uint64(b[0:]),
				desc: btree.Descriptor{
					Layout: btree.Layout(b[8]), KeyFormat: btree.KeyFormat(b[9]),
					KeyWidth: le.Uint16(b[10:]), EntryWidth: le.Uint16(b[12:]),
				},
				flags: le.Uint16(b[14:]),
				page:  pg, off: off,
			}
			tid := uint32(id)
			if reason := dirEntryReason(tid, &e); reason != "" {
				c.addPage(KindBTree, k, pg, int64(off), "root directory entry of tree %d: %s", tid, reason)
				continue
			}
			if e.root >= c.pages[k] || (e.root != 0 && pagefile.IsReservedPage(k, e.root)) {
				c.addPage(KindBTree, k, pg, int64(off), "root directory entry of tree %d: root page %d outside the file (%d pages) or reserved", tid, e.root, c.pages[k])
				continue
			}
			out[tid] = e
		}
	}
	return out
}

// dirEntryReason returns why the non-zero entry e of tree id is malformed.
func dirEntryReason(id uint32, e *dirEntry) string {
	switch {
	case id == 0:
		return "tree id 0 is invalid"
	case e.flags&^treeFlagsKnwn != 0 || e.flags == 0:
		return fmt.Sprintf("tree flags %#x", e.flags)
	case id > btree.TreeFreeRelIDs && id < btree.FirstUserTree:
		return "reserved tree id in use"
	}
	if sys, ok := btree.SystemDescriptor(id); ok {
		if e.desc != sys {
			return fmt.Sprintf("descriptor %+v, system tree has %+v", e.desc, sys)
		}
		return ""
	}
	if e.desc != (btree.Descriptor{Layout: btree.LayoutSlotted, KeyFormat: btree.KeyBytes}) {
		return fmt.Sprintf("user tree descriptor %+v is not SLOTTED BYTES", e.desc)
	}
	return ""
}

// allZero reports whether every byte of b is zero.
func allZero(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}
