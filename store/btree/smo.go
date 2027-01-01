package btree

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Structure modifications (docs/storage-format-v1.md §11.5, §14.5). Each one
// changes one level of one tree and is logged as one redo-only SMO record that
// covers every page it touches; no transaction rollback undoes it (ARIES
// nested top action). Latch order (3390 C5, §15.1): new pages (unreachable, so
// they never wait on anyone), then tree pages top-down and left to right, then
// the root-layer leaf holding a sub-tree's root, then metadata pages (space
// map, root directory, meta) in ascending page order. Every page that is not
// new is faulted before any latch is taken and re-validated after its
// exclusive latch: a version change restarts the modification and cancels its
// page allocations. WAL credits are taken first, holding nothing.

// parentFull reports that the parent of a node to split has no room for the
// separator: the parent is split first (vmcache BTree::ensureSpace insight).
type parentFull struct{ need int }

func (p *parentFull) Error() string { return "btree: parent needs a split" }

// hint returns the allocation hint that spreads trees over space-map groups.
func (t *Tree) hint() uint32 { return uint32(t.owner) ^ t.id } //nolint:gosec // G115: a hint, truncation intended

// lockAt takes the exclusive latch of the page st was read from (a validated
// optimistic read) and adds it to s, restarting when the page changed since.
//
// A changed frame version alone does not prove a change: every exclusive
// latch release advances it, including the releases of other modifications
// that latched the page, found it changed and gave up. Comparing versions
// only made concurrent splitters of one page invalidate each other forever:
// with root splits serialised by the env's nest token between their descent
// and this latch, each one found the version moved by the previous one
// (livelock found by TestConcurrentStress). Every change of a B+tree page is
// published and logged under its exclusive latch, and the log stamps a new
// page LSN (a change whose log fails is restored); so with the same frame, an
// unchanged page LSN means unchanged content.
func (e *env) lockAt(ctx context.Context, s *smo, st *step) (*pageEdit, error) {
	ref := st.r
	r, err := e.openX(ctx, ref.page)
	if err != nil {
		return nil, err
	}
	if r.f != ref.f || (e.frames.State(r.f).Version() != uint64(ref.v) && r.load(wLSN) != st.lsn) {
		e.close(&r)
		return nil, errRestart
	}
	return e.add(s, r, false)
}

// lockPage takes the exclusive latch of page and adds it to s.
func (e *env) lockPage(ctx context.Context, s *smo, page uint64) (*pageEdit, error) {
	r, err := e.openX(ctx, page)
	if err != nil {
		return nil, err
	}
	return e.add(s, r, false)
}

// holderMeta returns the metadata holder page of t's root (root directory or
// meta page), or 0 for a sub-tree, whose holder is a root-layer leaf.
func (t *Tree) holderMeta() uint64 {
	switch t.where {
	case rootInDirectory:
		p, _ := dirLocation(t.id)
		return p
	case rootInMeta:
		return pagefile.MetaPageNo
	}
	return 0
}

// setRoot changes t's root page number in the holder image he from old to
// root. A holder that no longer names old restarts the modification.
func (t *Tree) setRoot(he *pageEdit, old, root uint64) error {
	switch t.where {
	case rootInDirectory:
		_, w := dirLocation(t.id)
		w1 := le.Uint64(he.img[8*(w+1):])
		if w1>>48&treeDropped != 0 {
			return ErrTreeDropped
		}
		if w1>>48&treeInUse == 0 || w1&(1<<48-1) != dirShapeWord(t.desc) {
			return ErrTreeNotFound
		}
		if le.Uint64(he.img[8*w:]) != old {
			return errRestart
		}
		return he.putWord(8*w, root)
	case rootInMeta:
		w := metaRootWord()
		if le.Uint64(he.img[8*w:]) != old {
			return errRestart
		}
		return he.metaSet(pagefile.MetaSlotDenseRootLayer, root)
	case rootInLayer:
		layer := &t.forest.layer
		n := he.node()
		if _, ok := n.conforms(layer.desc, layer.owner, 0); !ok {
			return errRestart
		}
		var key [8]byte
		le.PutUint64(key[:], t.node)
		idx, found, ok := layer.imgSearch(&he.img, &n, key[:], false)
		if !ok || !found {
			return errRestart
		}
		_, v, _, _ := layer.imgEntry(&he.img, &n, idx)
		if le.Uint64(v) != old {
			return errRestart
		}
		var b [8]byte
		le.PutUint64(b[:], root)
		return he.fixedPut(idx, int(layer.desc.KeyWidth), b[:])
	}
	return errors.New("btree: tree has no root location")
}

// lockHolder latches t's root holder in s: a sub-tree's root-layer leaf now
// (tree-page order), a metadata holder through addMeta later. It returns the
// layer leaf edit, or nil for a metadata holder.
func (t *Tree) lockLayerHolder(ctx context.Context, s *smo, layerLeaf uint64) (*pageEdit, error) {
	if t.where != rootInLayer {
		return nil, nil
	}
	return t.env.lockPage(ctx, s, layerLeaf)
}

// growRoot gives an empty tree its root leaf (SMO root grow).
func (t *Tree) growRoot(ctx context.Context, _ uint64) error {
	e := t.env
	if t.where == rootInLayer {
		return corrupt(e.kind, 0, "dense sub-tree without a root page")
	}
	if err := e.prefaultMaps(ctx, t.holderMeta()); err != nil {
		return err
	}
	s, err := e.newSMO(ctx)
	if err != nil {
		return err
	}
	defer e.release(s)
	return e.newPages(ctx, t.hint(), 1, func(pages []allocPage) error {
		pe, err := e.take(s, &pages[0])
		if err != nil {
			return err
		}
		if err := pe.initPage(0, t.desc, t.owner, 0, 0, 0, nodeFlagRoot); err != nil {
			return err
		}
		meta, err := e.addMeta(ctx, s, pages, []uint64{t.holderMeta()})
		if err != nil {
			return err
		}
		if err := t.setRoot(meta[0], 0, pages[0].al.Page); err != nil {
			if errors.Is(err, errRestart) {
				return errDone // another goroutine created the root
			}
			return err
		}
		return e.commit(s, t.id, wal.SMORootGrow)
	})
}

// split makes room for an entry of need bytes in the page of level lvl
// covering key, splitting parents first as needed.
func (t *Tree) split(ctx context.Context, key []byte, lvl, need int) error {
	if lvl >= MaxTreeHeight {
		return ErrTooTall
	}
	for attempt := 0; ; attempt++ {
		err := t.splitOnce(ctx, key, lvl, need)
		var pf *parentFull
		switch {
		case err == nil || errors.Is(err, errDone):
			return nil
		case errors.Is(err, errRestart):
			if err := t.env.backoff(ctx, attempt, waitFrame{}); err != nil {
				return err
			}
		case errors.As(err, &pf):
			if err := t.split(ctx, key, lvl+1, pf.need); err != nil {
				return err
			}
		default:
			return err
		}
	}
}

// splitPoint returns the index of the first entry that moves right, in
// [1, count-1], for a split made to insert key, an entry of need bytes. A leaf
// split for an absent key tries, in order, the dense-id range split
// (rangeSplitPoint, KEY_BY_ID only), the append split of the rightmost leaf
// (appendSplitPoint) and the run-tail split (runSplitPoint, ID_BY_KEY only);
// every other split keeps half the entries (FIXED) or half the live bytes
// (SLOTTED). The two tree-specific rules are applied only where their gain was
// measured (task 3528).
func (t *Tree) splitPoint(pe *pageEdit, n *node, key []byte, need int) (int, error) {
	count := int(n.count)
	if count < 2 {
		return 0, corrupt(t.env.kind, pe.r.page, "B+tree page to split holds fewer than two entries")
	}
	if n.isLeaf() {
		idx, found, ok := t.imgSearch(&pe.img, n, key, false)
		if !ok {
			return 0, corrupt(t.env.kind, pe.r.page, "B+tree entry invalid")
		}
		// need within the 10 % of the body bulkLeafFill leaves free keeps the
		// side the key goes to able to take it (see each rule).
		shaped := !found && need <= bodyBytes-bulkLeafFill
		if shaped && t.where == rootInDirectory && t.id == TreeKeyByID {
			if at, ok, err := t.rangeSplitPoint(pe, n, need); err != nil || ok {
				return at, err
			}
		}
		if idx == count && n.right == 0 {
			return t.appendSplitPoint(pe, n)
		}
		if shaped && idx > 0 && t.where == rootInDirectory && t.id == TreeIDByKey {
			if at, ok, err := t.runSplitPoint(pe, n, key, idx); err != nil || ok {
				return at, err
			}
		}
	}
	if n.layout == LayoutFixed {
		return count / 2, nil
	}
	live, err := slottedLive(&pe.img, count, int(n.upper))
	if err != nil {
		return 0, corrupt(t.env.kind, pe.r.page, err.Error())
	}
	acc := 0
	for i := range count {
		_, klen, vlen, _, ok := imgSlotted(&pe.img, n, i)
		if !ok {
			return 0, corrupt(t.env.kind, pe.r.page, "B+tree entry invalid")
		}
		acc += slottedEntrySize(klen, vlen)
		if 2*acc >= live {
			return min(max(i, 1), count-1), nil
		}
	}
	return count - 1, nil
}

// rangeSplitPoint is the split point of a KEY_BY_ID leaf (8-byte big-endian
// node ids, task 3528): the separator is the largest key k with
// k - first <= the ids a leaf holds at bulkLeafFill (by the page's average
// entry size), so the left leaf's key range holds about 90 % of a leaf once
// its holes fill. Node ids are dense — creators take them from per-stream
// extents of 127 ids, and an aborted creation returns its id to
// FREE_NODE_IDS for reuse — so every hole fills. Splitting by entry bytes
// instead leaves ranges larger than a leaf wherever other streams' runs are
// still open, and those leaves later split into a full leaf and a remainder
// that never grows (measured, CREATE load: KEY_BY_ID middle leaves 54-57 %
// full at one writer and 65 % at eight; with this rule 87-89 % and 80-81 %,
// 85-86 % on leaves without unfilled ids). ok is false, and the
// caller falls back, when a key is not 8 bytes or a side could not take the
// new entry of need bytes.
func (t *Tree) rangeSplitPoint(pe *pageEdit, n *node, need int) (at int, ok bool, err error) {
	if n.layout != LayoutSlotted {
		return 0, false, nil
	}
	count := int(n.count)
	live, err := slottedLive(&pe.img, count, int(n.upper))
	if err != nil {
		return 0, false, corrupt(t.env.kind, pe.r.page, err.Error())
	}
	total := live + 2*count
	ids := uint64(bulkLeafFill / max(total/count, 1))
	var v0 uint64
	left, acc := 0, 0
	for i := range count {
		_, klen, vlen, _, eok := imgSlotted(&pe.img, n, i)
		k, _, _, kok := t.imgEntry(&pe.img, n, i)
		if !eok || !kok {
			return 0, false, corrupt(t.env.kind, pe.r.page, "B+tree entry invalid")
		}
		if len(k) != 8 {
			return 0, false, nil
		}
		v := binary.BigEndian.Uint64(k)
		if i == 0 {
			v0 = v
		} else {
			if v-v0 > ids {
				break
			}
			at, left = i, acc
		}
		acc += slottedEntrySize(klen, vlen) + 2
	}
	if at < 1 || at > count-1 || left+need > bodyBytes || total-left+need > bodyBytes {
		return 0, false, nil
	}
	return at, true, nil
}

// maxRunKeyBytes bounds the keys runSplitPoint considers: two 64-bit words,
// the widest ordinal key PostgreSQL's "split after new item" rule
// (nbtsplitloc.c _bt_afternewitemoff, REL_18_1) applies to.
const maxRunKeyBytes = 16

// runSplitPoint is the split point of a leaf when key extends an ascending
// run inside it (task 3528): key is the immediate successor of its left
// neighbour (entry idx-1, the run's last key) and its right neighbour is not
// key's own successor, so the run's next keys follow key. Concurrent creators
// insert several such runs (ids from per-stream extents, synthetic keys from
// per-writer blocks), and a 50/50 split freezes leaves about half full. The
// split cuts at idx-1: the run's last key, key and the run's future keys go
// right, and the left leaf's range closes with what it holds. When that left
// part exceeds bulkLeafFill the bulk-load fill split is used instead (key
// still goes right); when it is under half the body the rule does not apply
// (ok false). Measured on ID_BY_KEY middle leaves, whose synthetic keys come
// in per-stream blocks of record.SynthKeyBlock (1024): 55-57 % -> 70-74 %.
// It is not applied to other trees: with many short runs per leaf it lowers
// fill (KEY_BY_ID without the range rule, eight writers: 67-69 % -> 58-62 %;
// interleaved 127-key runs: 70.6 % -> 65.1 %, BenchmarkInsertDenseTrees). The
// side key goes to always fits it: the right part holds at most half the body
// plus need, or under 10 % plus one entry plus need after a fill split.
// PostgreSQL's rule (split after the new item, keeping the run on the left)
// was measured and rejected: it closes a leaf at the end of every 127-id
// extent and grew KEY_BY_ID by 25 % at eight writers (task 3520).
func (t *Tree) runSplitPoint(pe *pageEdit, n *node, key []byte, idx int) (at int, ok bool, err error) {
	count := int(n.count)
	prev, _, _, eok := t.imgEntry(&pe.img, n, idx-1)
	if !eok {
		return 0, false, corrupt(t.env.kind, pe.r.page, "B+tree entry invalid")
	}
	if !t.isSuccessor(prev, key) {
		return 0, false, nil
	}
	if idx < count {
		next, _, _, nok := t.imgEntry(&pe.img, n, idx)
		if !nok {
			return 0, false, corrupt(t.env.kind, pe.r.page, "B+tree entry invalid")
		}
		if t.isSuccessor(key, next) {
			return 0, false, nil
		}
	}
	cut := idx - 1
	left := cut * int(n.entryWidth)
	if n.layout != LayoutFixed {
		left = 0
		for i := range cut {
			_, klen, vlen, _, sok := imgSlotted(&pe.img, n, i)
			if !sok {
				return 0, false, corrupt(t.env.kind, pe.r.page, "B+tree entry invalid")
			}
			left += slottedEntrySize(klen, vlen) + 2
		}
	}
	if left > bulkLeafFill {
		at, err = t.appendSplitPoint(pe, n)
		return at, err == nil, err
	}
	if cut < 1 || 2*left < bodyBytes {
		return 0, false, nil
	}
	return cut, true, nil
}

// isSuccessor reports whether key is the immediate successor of prev in t's
// key order among keys of the same width (at most maxRunKeyBytes): prev plus
// one as a big-endian integer (KeyBytes) or with the last little-endian word
// incremented, carrying into the previous words (KeyWords).
func (t *Tree) isSuccessor(prev, key []byte) bool {
	if len(prev) != len(key) || len(key) == 0 || len(key) > maxRunKeyBytes {
		return false
	}
	var buf [maxRunKeyBytes]byte
	s := buf[:copy(buf[:], prev)]
	if t.desc.KeyFormat == KeyBytes {
		for i := len(s) - 1; i >= 0; i-- {
			s[i]++
			if s[i] != 0 {
				return bytes.Equal(s, key)
			}
		}
		return false
	}
	if len(s)%8 != 0 {
		return false
	}
	for j := len(s) - 8; j >= 0; j -= 8 {
		w := le.Uint64(s[j:]) + 1
		le.PutUint64(s[j:], w)
		if w != 0 {
			return bytes.Equal(s, key)
		}
	}
	return false
}

// appendSplitPoint is the split point of the rightmost leaf when the key to
// insert sorts after all its keys (ascending ids, commit timestamps): the
// left page keeps the longest prefix that fits the bulk-load leaf fill
// (bulkLeafFill, 90 % of the body), the right page takes the rest and the new
// entry. A 50/50 split would freeze every left page of an append-only tree at
// half full (PostgreSQL REL_18_1 nbtsplitloc.c _bt_findsplitloc, rightmost
// page: "we will end up with a tree whose pages are about fillfactor% full";
// task 3518). The 10 % left free absorbs later SLOTTED updates that grow an
// entry and inserts of reused keys without an immediate split. The right page
// always fits the new entry: it holds under 10 % of the body plus one entry
// that crossed the fill, and MaxEntryBytes is under a quarter of the body.
// The result is in [1, count-1].
func (t *Tree) appendSplitPoint(pe *pageEdit, n *node) (int, error) {
	count := int(n.count)
	if n.layout == LayoutFixed {
		return min(max(bulkLeafFill/int(n.entryWidth), 1), count-1), nil
	}
	acc := 0
	for i := range count {
		_, klen, vlen, _, ok := imgSlotted(&pe.img, n, i)
		if !ok {
			return 0, corrupt(t.env.kind, pe.r.page, "B+tree entry invalid")
		}
		acc += slottedEntrySize(klen, vlen) + 2
		if acc > bulkLeafFill {
			return min(max(i, 1), count-1), nil
		}
	}
	return count - 1, nil
}

// appendEntries appends entries [from, to) of src (an image of node sn) to
// dst, a page of the same level.
func (t *Tree) appendEntries(dst *pageEdit, src *[PageSize]byte, sn *node, from, to int) error {
	if from >= to {
		return nil
	}
	if t.desc.Layout == LayoutFixed {
		w := t.desc.widthAt(sn.level)
		return dst.fixedAppend(to-from, src[HeaderBytes+from*w:HeaderBytes+to*w])
	}
	dn := dst.node()
	at := int(dn.count)
	for i := from; i < to; i++ {
		off, klen, vlen, _, ok := imgSlotted(src, sn, i)
		if !ok {
			return corrupt(t.env.kind, dst.r.page, "B+tree entry invalid")
		}
		if err := dst.slotInsert(at, src[off:off+slottedEntrySize(klen, vlen)]); err != nil {
			return err
		}
		at++
	}
	return nil
}

// descendSMO descends optimistically to the page of level lvl covering key
// for a structure modification and returns the path's depth. An optimistic
// descent holds no latch; releasePath resets p.depth, so the depth is
// returned to read the steps, which stay valid as optimistic references. The
// deepest step is validated here (its ancestors were when their child was
// entered), so lockAt compares page LSNs that were read consistently.
func (t *Tree) descendSMO(ctx context.Context, key []byte, lvl int, p *path) (int, error) {
	e := t.env
	var failed waitFrame
	err := t.descend(ctx, key, lvl, modeOptimistic, p, &failed)
	depth := p.depth
	if err == nil && !e.valid(&p.steps[depth-1].r) {
		err = errRestart
	}
	e.releasePath(p)
	if f := e.smoDescended.Load(); f != nil {
		(*f)() // test seam (rmp #3952); nil in production
	}
	return depth, err
}

// splitOnce splits the page of level lvl covering key, once.
func (t *Tree) splitOnce(ctx context.Context, key []byte, lvl, need int) error {
	e := t.env
	var p path
	depth, err := t.descendSMO(ctx, key, lvl, &p)
	if errors.Is(err, errEmpty) {
		return errDone
	}
	if err != nil {
		return err
	}
	ns := p.steps[depth-1]
	if int(ns.n.level) != lvl {
		return errDone
	}
	isRoot := depth == 1
	var ps step
	if !isRoot {
		ps = p.steps[depth-2]
	}
	if isRoot && int(ns.n.level)+1 >= MaxTreeHeight {
		return ErrTooTall
	}
	holderLeaf := p.holder.page
	// Fault every existing page before any latch (§15.1).
	if ns.n.right != 0 {
		if !e.checkPage(ns.n.right) {
			return corrupt(e.kind, ns.r.page, "B+tree right sibling out of range")
		}
		if _, err := e.pager.Fault(ctx, e.kind, ns.n.right); err != nil {
			return err
		}
	}
	npages := 1
	if isRoot {
		npages = 2
		if t.where == rootInLayer {
			if _, err := e.pager.Fault(ctx, e.kind, holderLeaf); err != nil {
				return err
			}
		} else if err := e.prefaultMaps(ctx, t.holderMeta()); err != nil {
			return err
		}
	}
	s, err := e.newSMO(ctx)
	if err != nil {
		return err
	}
	defer e.release(s)
	return e.newPages(ctx, t.hint(), npages, func(pages []allocPage) error {
		rpe, err := e.take(s, &pages[0])
		if err != nil {
			return err
		}
		var rootPE *pageEdit
		if isRoot {
			if rootPE, err = e.take(s, &pages[1]); err != nil {
				return err
			}
		}
		var parent *pageEdit
		if !isRoot {
			if parent, err = e.lockAt(ctx, s, &ps); err != nil {
				return err
			}
		}
		npe, err := e.lockAt(ctx, s, &ns)
		if err != nil {
			return err
		}
		n := npe.node()
		var rspe *pageEdit
		if n.right != 0 {
			if rspe, err = e.lockPage(ctx, s, n.right); err != nil {
				return err
			}
			if rn := rspe.node(); rn.left != npe.r.page || int(rn.level) != lvl {
				return corrupt(e.kind, n.right, "B+tree sibling links inconsistent")
			}
		}
		var holder *pageEdit
		if isRoot {
			if holder, err = t.lockLayerHolder(ctx, s, holderLeaf); err != nil {
				return err
			}
		}
		var extra []uint64
		if isRoot && holder == nil {
			extra = []uint64{t.holderMeta()}
		}
		meta, err := e.addMeta(ctx, s, pages, extra)
		if err != nil {
			return err
		}
		if holder == nil && len(meta) > 0 {
			holder = meta[0]
		}

		if fits, err := fitsInsert(npe, &n, need); err != nil {
			return corrupt(e.kind, npe.r.page, err.Error())
		} else if fits {
			return errDone
		}
		at, err := t.splitPoint(npe, &n, key, need)
		if err != nil {
			return err
		}
		sepKey, sepVal, _, ok := t.imgEntry(&npe.img, &n, at)
		if !ok {
			return corrupt(e.kind, npe.r.page, "B+tree entry invalid")
		}
		newRight := pages[0].al.Page
		var sepBuf [maxEditStack]byte
		sep := t.encodeInner(sepBuf[:0], sepKey, newRight)
		if !isRoot {
			pn := parent.node()
			fits, err := fitsInsert(parent, &pn, len(sep))
			if err != nil {
				return corrupt(e.kind, parent.r.page, err.Error())
			}
			if !fits {
				return &parentFull{need: len(sep)}
			}
		}
		kind, err := t.buildSplit(&splitParts{rpe: rpe, npe: npe, rspe: rspe, rootPE: rootPE, parent: parent, holder: holder},
			&n, at, sepVal, sep, ps.slot, pages)
		if err != nil {
			return err
		}
		return e.commit(s, t.id, kind)
	})
}

// childAt returns the child of internal image entry i (-1: leftmost).
func (t *Tree) childAt(img *[PageSize]byte, n *node, i int) (uint64, bool) {
	return t.imgChild(img, n, i)
}

// merge merges the page of level lvl covering key with a sibling when it is
// underfull, then continues upward while the parent is left underfull, and
// shrinks the root when it is an internal page without separator. Merging is
// maintenance: after optimisticAttempts restarts it gives up silently, and a
// tree dropped or released since the caller's change (ErrTreeNotFound,
// ErrTreeDropped: a concurrent Forest.DropEmpty of the sub-tree the caller
// emptied, task 3608) leaves nothing to merge.
func (t *Tree) merge(ctx context.Context, key []byte, lvl int) error {
	for lvl < MaxTreeHeight {
		var up bool
		var err error
		for attempt := 0; ; attempt++ {
			up, err = t.mergeOnce(ctx, key, lvl)
			if !errors.Is(err, errRestart) {
				break
			}
			if attempt+1 >= optimisticAttempts {
				return nil
			}
			if err := t.env.backoff(ctx, attempt, waitFrame{}); err != nil {
				return err
			}
		}
		if err != nil {
			if errors.Is(err, errDone) || errors.Is(err, ErrTreeNotFound) || errors.Is(err, ErrTreeDropped) {
				return nil
			}
			return err
		}
		if !up {
			return nil
		}
		lvl++
	}
	return nil
}

// mergeOnce merges once at level lvl and reports whether the parent should be
// considered next.
func (t *Tree) mergeOnce(ctx context.Context, key []byte, lvl int) (bool, error) {
	e := t.env
	var p path
	depth, err := t.descendSMO(ctx, key, lvl, &p)
	if errors.Is(err, errEmpty) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ns := p.steps[depth-1]
	if int(ns.n.level) != lvl {
		return false, nil
	}
	if depth == 1 {
		if lvl > 0 && ns.n.count == 0 {
			return false, t.shrinkRoot(ctx, &ns, p.holder.page)
		}
		return false, nil
	}
	ps := p.steps[depth-2]
	pcount := int(ps.n.count)
	// Choose the adjacent pair (L, R) under the parent; j is R's entry.
	j := ps.slot + 1
	if j >= pcount {
		j = ps.slot
	}
	if j < 0 || j >= pcount {
		return pcount == 0, nil
	}
	// R, the page the merge retires, is the node or its right sibling.
	if err := e.prefaultMaps(ctx, 0, ns.r.page, ns.n.right); err != nil {
		return false, err
	}
	s, err := e.newSMO(ctx)
	if err != nil {
		return false, err
	}
	var retired uint64
	defer func() {
		e.release(s)
		if retired != 0 {
			e.retire(retired)
		}
	}()
	parent, err := e.lockAt(ctx, s, &ps)
	if err != nil {
		return false, err
	}
	pn := parent.node()
	lp, ok1 := t.childAt(&parent.img, &pn, j-1)
	rp, ok2 := t.childAt(&parent.img, &pn, j)
	if !ok1 || !ok2 || !e.checkPage(lp) || !e.checkPage(rp) {
		return false, corrupt(e.kind, parent.r.page, "B+tree internal entry invalid")
	}
	lpe, err := e.lockPage(ctx, s, lp)
	if err != nil {
		return false, err
	}
	rpe, err := e.lockPage(ctx, s, rp)
	if err != nil {
		return false, err
	}
	ln, rn := lpe.node(), rpe.node()
	if reason, ok := ln.conforms(t.desc, t.owner, lvl); !ok {
		return false, corrupt(e.kind, lp, reason)
	}
	if reason, ok := rn.conforms(t.desc, t.owner, lvl); !ok {
		return false, corrupt(e.kind, rp, reason)
	}
	if ln.right != rp || rn.left != lp {
		return false, corrupt(e.kind, lp, "B+tree sibling links inconsistent")
	}
	var rrpe *pageEdit
	if rn.right != 0 {
		if !e.checkPage(rn.right) {
			return false, corrupt(e.kind, rp, "B+tree right sibling out of range")
		}
		if rrpe, err = e.lockPage(ctx, s, rn.right); err != nil {
			return false, err
		}
	}
	ul, err1 := used(lpe, &ln)
	ur, err2 := used(rpe, &rn)
	if err1 != nil || err2 != nil {
		return false, corrupt(e.kind, lp, "B+tree entry invalid")
	}
	if !underfull(ul) && !underfull(ur) {
		return false, nil
	}
	sepKey, _, _, ok := t.imgEntry(&parent.img, &pn, j)
	if !ok {
		return false, corrupt(e.kind, parent.r.page, "B+tree internal entry invalid")
	}
	var sepBuf [maxEditStack]byte
	extra := 0
	var sep []byte
	if lvl > 0 {
		sep = t.encodeInner(sepBuf[:0], sepKey, rn.leftmost)
		extra = len(sep)
	}
	total := int(ln.count) + int(rn.count)
	if lvl > 0 {
		total++
	}
	if ln.layout == LayoutFixed {
		if total > bodyBytes/int(ln.entryWidth) {
			return false, nil
		}
	} else if pad8(HeaderBytes+2*total) > PageSize-(ul-2*int(ln.count))-(ur-2*int(rn.count))-extra {
		return false, nil
	}
	// L takes the separator (internal) and every entry of R.
	if lvl > 0 {
		cur := lpe.node()
		if err := insertAt(lpe, &cur, int(cur.count), sep); err != nil {
			return false, err
		}
	}
	if err := t.appendEntries(lpe, &rpe.img, &rn, 0, int(rn.count)); err != nil {
		return false, err
	}
	if err := lpe.putWord(8*wRight, rn.right); err != nil {
		return false, err
	}
	if err := lpe.rebuild(); err != nil {
		return false, err
	}
	if rrpe != nil {
		if err := rrpe.putWord(8*wLeft, lp); err != nil {
			return false, err
		}
	}
	// R is unlinked; zeroed sibling links make a cursor that arrives by a
	// stale link re-descend.
	var zero [16]byte
	if err := rpe.put(8*wRight, zero[:]); err != nil {
		return false, err
	}
	if pn.layout == LayoutFixed {
		err = parent.fixedDelete(j)
	} else {
		err = parent.slotDelete(j)
	}
	if err != nil {
		return false, err
	}
	pn2 := parent.node()
	up, uerr := used(parent, &pn2)
	if err := e.addRetiredLive(ctx, s, rp); err != nil {
		return false, err
	}
	if err := e.commit(s, t.id, wal.SMOMerge); err != nil {
		return false, err
	}
	retired = rp
	return uerr == nil && (underfull(up) || pn2.count == 0), nil
}

// shrinkRoot replaces a root internal page without separator by its only
// child (SMO root shrink).
func (t *Tree) shrinkRoot(ctx context.Context, rs *step, holderLeaf uint64) error {
	e := t.env
	if err := e.prefaultMaps(ctx, t.holderMeta(), rs.r.page); err != nil {
		return err
	}
	if t.where == rootInLayer {
		if _, err := e.pager.Fault(ctx, e.kind, holderLeaf); err != nil {
			return err
		}
	}
	s, err := e.newSMO(ctx)
	if err != nil {
		return err
	}
	var retired uint64
	defer func() {
		e.release(s)
		if retired != 0 {
			e.retire(retired)
		}
	}()
	rpe, err := e.lockAt(ctx, s, rs)
	if err != nil {
		return err
	}
	rn := rpe.node()
	if !rn.isRoot() || rn.isLeaf() || rn.count != 0 {
		return errDone
	}
	child := rn.leftmost
	if !e.checkPage(child) {
		return corrupt(e.kind, rpe.r.page, "B+tree child page out of range")
	}
	cpe, err := e.lockPage(ctx, s, child)
	if err != nil {
		return err
	}
	cn := cpe.node()
	if reason, ok := cn.conforms(t.desc, t.owner, int(rn.level)-1); !ok {
		return corrupt(e.kind, child, reason)
	}
	holder, err := t.lockLayerHolder(ctx, s, holderLeaf)
	if err != nil {
		return err
	}
	if holder == nil {
		// The holder page and the retired root's space-map page are latched
		// in one ascending pass (§15.1): latching the root-directory page
		// first and the space-map page in addRetired inverted the order of
		// root grow and split, which latch the space map first (rmp #3758).
		_, mp, _, ok := pagefile.SpaceMapLocate(e.kind, rpe.r.page)
		if !ok {
			return corrupt(e.kind, rpe.r.page, "B+tree root outside the space map")
		}
		meta, err := e.addMeta(ctx, s, nil, []uint64{t.holderMeta(), mp})
		if err != nil {
			return err
		}
		holder = meta[0]
	}
	if err := cpe.putWord(8*wShape, shapeWord(cn.level, t.desc, nodeFlagRoot)); err != nil {
		return err
	}
	if err := rpe.putWord(8*wShape, shapeWord(rn.level, t.desc, 0)); err != nil {
		return err
	}
	if err := t.setRoot(holder, rpe.r.page, child); err != nil {
		return err
	}
	if err := e.addRetired(ctx, s, rpe.r.page); err != nil {
		return err
	}
	if err := e.commit(s, t.id, wal.SMORootShrink); err != nil {
		return err
	}
	retired = rpe.r.page
	return nil
}

// splitParts are the latched pages of one split.
type splitParts struct {
	rpe, npe, rspe, rootPE, parent, holder *pageEdit
}

// buildSplit applies a split of node n at entry at to the latched pages of sp:
// the new right sibling takes the upper half, the node keeps the lower half,
// sibling links are relinked, and the separator goes to the parent or to a
// new root. It returns the SMO kind.
func (t *Tree) buildSplit(sp *splitParts, n *node, at int, sepVal, sep []byte, slot int, pages []allocPage) (wal.SMOKind, error) {
	rpe, npe, rspe, rootPE, parent, holder := sp.rpe, sp.npe, sp.rspe, sp.rootPE, sp.parent, sp.holder
	isRoot := rootPE != nil
	var err error
	newRight := pages[0].al.Page
	// New right sibling: the upper half (for an internal page, the
	// separator's child becomes its leftmost child).
	leftmost, first := uint64(0), at
	if n.level > 0 {
		leftmost, first = le.Uint64(sepVal), at+1
	}
	if err := rpe.initPage(n.level, t.desc, t.owner, npe.r.page, n.right, leftmost, 0); err != nil {
		return 0, err
	}
	if err := t.appendEntries(rpe, &npe.img, n, first, int(n.count)); err != nil {
		return 0, err
	}
	if err := rpe.rebuild(); err != nil {
		return 0, err
	}
	// The node keeps the lower half.
	if n.layout == LayoutFixed {
		err = npe.fixedTruncate(at)
	} else {
		err = npe.slotTruncate(at)
	}
	if err != nil {
		return 0, err
	}
	if err := npe.putWord(8*wRight, newRight); err != nil {
		return 0, err
	}
	if rspe != nil {
		if err := rspe.putWord(8*wLeft, newRight); err != nil {
			return 0, err
		}
	}
	kind := wal.SMOSplit
	if isRoot {
		kind = wal.SMORootGrow
		if err := npe.putWord(8*wShape, shapeWord(n.level, t.desc, 0)); err != nil {
			return 0, err
		}
		newRoot := pages[1].al.Page
		if err := rootPE.initPage(n.level+1, t.desc, t.owner, 0, 0, npe.r.page, nodeFlagRoot); err != nil {
			return 0, err
		}
		rn := rootPE.node()
		if err := insertAt(rootPE, &rn, 0, sep); err != nil {
			return 0, err
		}
		if err := rootPE.rebuild(); err != nil {
			return 0, err
		}
		if err := t.setRoot(holder, npe.r.page, newRoot); err != nil {
			return 0, err
		}
	} else {
		pn := parent.node()
		if err := insertAt(parent, &pn, slot+1, sep); err != nil {
			return 0, err
		}
	}
	return kind, nil
}
