package btree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Crash and redo tests (storage format §14.3, §14.4, §15.7 step 4).
//
// A workload runs every kind of structure modification on index.bin and
// dense.bin trees. Its WAL is then replayed, record by record, into a shadow
// set of page images that starts all zero (a crash before any page was
// written back: every page's first change since the FPI horizon is an image
// or a WILL_INIT rebuild), applying B+tree ops through ApplyOp exactly as
// store/recovery does. After every record — every point a crash can cut the
// log — every tree of the shadow must be a valid tree holding exactly the
// entries whose leaf records precede the cut. After the last record the
// shadow must equal the live page cache byte for byte (ApplyOp redo parity
// with the live write path). Finally the shadow at each cut inside a tree
// release is installed in a fresh cache and Directory.ResumeReleases must
// complete it.

// shadowKey names one page of the shadow.
type shadowKey struct {
	k    pagefile.FileKind
	page uint64
}

// shadow is a set of page images rebuilt from WAL records.
type shadow struct {
	pages map[shadowKey]*[PageSize]byte
}

func (s *shadow) clone() *shadow {
	c := &shadow{pages: make(map[shadowKey]*[PageSize]byte, len(s.pages))}
	for k, v := range s.pages {
		img := *v
		c.pages[k] = &img
	}
	return c
}

func (s *shadow) source() pageSource {
	return func(k pagefile.FileKind, page uint64) (*[PageSize]byte, error) {
		if img, ok := s.pages[shadowKey{k, page}]; ok {
			return img, nil
		}
		return new([PageSize]byte), nil
	}
}

// apply redoes one record whose end (LSN) is lsn.
func (s *shadow) apply(rv wal.RecordView, lsn uint64) error {
	bc := rv.Blocks()
	for b, ok := bc.Next(); ok; b, ok = bc.Next() {
		k := pagefile.FileKind(b.FileKind)
		if k != pagefile.FileKindIndex && k != pagefile.FileKindDense {
			return fmt.Errorf("block of unexpected file %s", k)
		}
		key := shadowKey{k, b.PageNo}
		img := s.pages[key]
		if img == nil {
			img = new([PageSize]byte)
			s.pages[key] = img
		}
		switch {
		case b.Flags&wal.BlockImage != 0:
			if err := b.RestoreImage(img[:]); err != nil {
				return err
			}
		case b.Flags&wal.BlockWillInit != 0:
			clear(img[:])
			if err := shadowOps(k, b.PageNo, img, b.Ops, 0); err != nil {
				return err
			}
		case b.Flags&wal.BlockOps != 0:
			if pagefile.PageType(img[offType]) == pagefile.PageTypeNone {
				return fmt.Errorf("%s page %d: ops on a page never imaged or initialised", k, b.PageNo)
			}
			var width uint16
			if isBTreeType(pagefile.PageType(img[offType])) && Layout(img[offLayout]) == LayoutFixed {
				width = le.Uint16(img[offEntryWidth:])
			}
			if err := shadowOps(k, b.PageNo, img, b.Ops, width); err != nil {
				return err
			}
		}
		le.PutUint64(img[0:], lsn)
	}
	return nil
}

// shadowOps applies an op stream as store/recovery's applyOps does for the
// page types the B+tree writes.
func shadowOps(k pagefile.FileKind, page uint64, img *[PageSize]byte, ops []byte, width uint16) error {
	c := wal.NewOpCursor(ops, width)
	for {
		op, ok, err := c.Next()
		if err != nil || !ok {
			return err
		}
		typ := pagefile.PageType(img[offType])
		if op.Code == wal.OpInit {
			typ = pagefile.PageType(op.PageType)
		}
		switch {
		case op.Code == wal.OpMapSet && typ == pagefile.PageTypeSpaceMap:
			w, shift, ok := pagefile.SpaceMapField(op.PageInGroup)
			if !ok {
				return fmt.Errorf("MAP_SET field %d", op.PageInGroup)
			}
			le.PutUint64(img[8*w:], pagefile.WithSpaceCode(le.Uint64(img[8*w:]), shift, pagefile.SpaceCode(op.MapCode)))
		case op.Code == wal.OpMetaSet && typ == pagefile.PageTypeMeta:
			w, ok := pagefile.MetaSlotWord(int(op.Slot))
			if !ok {
				return fmt.Errorf("META_SET slot %d", op.Slot)
			}
			le.PutUint64(img[8*w:], op.Value)
		default:
			if err := ApplyOp(k, page, img, op); err != nil {
				return err
			}
		}
	}
}

// event is one logged leaf change of the workload and the model update it
// makes once its record (ending at lsn) is durable.
type event struct {
	lsn  uint64
	tree string // "T<id>" or "N<node>"
	key  []byte
	val  []byte // nil: delete
}

// crashWorkload records the workload's events.
type crashWorkload struct {
	h      *harness
	ctx    context.Context //nolint:containedctx // the workload helper is scoped to one test and its context
	events []event
	bulk   map[string][]kv // bulk-loaded trees: empty or complete
}

func (w *crashWorkload) log(tree string, key, val []byte, lg *RecordLogger) {
	w.events = append(w.events, event{lsn: uint64(lg.LSN), tree: tree, key: bytes.Clone(key), val: bytes.Clone(val)})
}

func (w *crashWorkload) insert(t testing.TB, tree string, tr *Tree, key, val []byte) {
	t.Helper()
	lg := w.h.leafLogger()
	if err := tr.Insert(w.ctx, Entry{Key: key, Value: val}, lg); err != nil {
		t.Fatalf("%s insert: %v", tree, err)
	}
	w.log(tree, key, val, lg)
}

func (w *crashWorkload) update(t testing.TB, tree string, tr *Tree, key, val []byte) {
	t.Helper()
	lg := w.h.leafLogger()
	if err := tr.Update(w.ctx, Entry{Key: key, Value: val}, lg); err != nil {
		t.Fatalf("%s update: %v", tree, err)
	}
	w.log(tree, key, val, lg)
}

func (w *crashWorkload) delete(t testing.TB, tree string, tr *Tree, key []byte) {
	t.Helper()
	lg := w.h.leafLogger()
	if found, err := tr.Delete(w.ctx, key, lg); err != nil || !found {
		t.Fatalf("%s delete: %v, %v", tree, found, err)
	}
	w.log(tree, key, nil, lg)
}

// modelAt returns each tree's entries after the events durable at lsn.
func (w *crashWorkload) modelAt(lsn uint64, cmp func(tree string) func(a, b []byte) int) map[string][]kv {
	m := map[string]map[string][]byte{}
	for _, e := range w.events {
		if e.lsn > lsn {
			break
		}
		if m[e.tree] == nil {
			m[e.tree] = map[string][]byte{}
		}
		if e.val == nil {
			delete(m[e.tree], string(e.key))
		} else {
			m[e.tree][string(e.key)] = e.val
		}
	}
	out := map[string][]kv{}
	for tree, kvs := range m {
		var es []kv
		for k, v := range kvs {
			es = append(es, kv{k: []byte(k), v: v})
		}
		c := cmp(tree)
		slices.SortFunc(es, func(a, b kv) int { return c(a.k, b.k) })
		out[tree] = es
	}
	return out
}

// TestCrashAtEveryRecordRecoversValidTrees is the crash/redo test described
// at the top of this file.
func TestCrashAtEveryRecordRecoversValidTrees(t *testing.T) {
	ctx := testCtx(t, 5*time.Minute)
	h := newHarness(t, harnessOpts{frames: 2048, sub: deepFixed})
	w := &crashWorkload{h: h, ctx: ctx, bulk: map[string][]kv{}}
	big := func(i int) []byte { return append([]byte{byte(i >> 8), byte(i)}, bytes.Repeat([]byte{'k'}, 900)...) }

	// T16: splits at several levels, growing updates, deletes with merges
	// and root shrink, unique inserts.
	t16 := h.userTree(ctx, FirstUserTree)
	for i := range 120 {
		w.insert(t, "T16", t16, big(i), bytes.Repeat([]byte{'v'}, 300))
	}
	for i := 0; i < 120; i += 7 {
		w.update(t, "T16", t16, big(i), bytes.Repeat([]byte{'u'}, 2500))
	}
	for i := range 100 {
		w.delete(t, "T16", t16, big(i))
	}
	lg := h.leafLogger()
	if err := t16.InsertUnique(ctx, Entry{Key: big(500), Value: []byte("q")}, 2, func(Entry) UniqueVerdict { return UniqueOK }, lg); err != nil {
		t.Fatal(err)
	}
	w.log("T16", big(500), []byte("q"), lg)

	// T17: bulk load.
	t17 := h.userTree(ctx, FirstUserTree+1)
	bulk := make([]kv, 0, 150)
	for i := range 150 {
		bulk = append(bulk, kv{k: big(i), v: []byte{byte(i)}})
	}
	if err := t17.BulkLoad(ctx, entriesOf(bulk, -1, nil)); err != nil {
		t.Fatal(err)
	}
	w.bulk["T17"] = bulk

	// T18: filled, dropped and released (three durable steps).
	t18 := h.userTree(ctx, FirstUserTree+2)
	for i := range 60 {
		w.insert(t, "T18", t18, big(i), []byte("r"))
	}
	if err := h.dirs.Drop(ctx, t18.id); err != nil {
		t.Fatal(err)
	}
	if err := h.dirs.Release(ctx, t18.id); err != nil {
		t.Fatal(err)
	}

	// Dense sub-trees: N1 kept; N2 emptied (merges, shrinks) and dropped
	// empty; N3 dropped whole.
	subs := map[uint64]*Tree{}
	for n := uint64(1); n <= 3; n++ {
		subs[n] = h.subtree(ctx, n)
		for i := range 30 {
			w.insert(t, fmt.Sprintf("N%d", n), subs[n], fixedKey(deepFixed, uint64(i)), make([]byte, 8))
		}
	}
	for i := range 30 {
		w.delete(t, "N2", subs[2], fixedKey(deepFixed, uint64(i)))
	}
	if ok, err := h.forest.DropEmpty(ctx, 2); !ok || err != nil {
		t.Fatalf("DropEmpty: %v, %v", ok, err)
	}
	if err := h.forest.Drop(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if err := h.wal.Sync(); err != nil {
		t.Fatal(err)
	}

	log, err := wal.OpenLogWithOptions(h.walPath, wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmp := func(tree string) func(a, b []byte) int {
		if tree[0] == 'N' {
			st := h.forest.Subtree(1)
			return st.cmpKeys
		}
		return t16.cmpKeys
	}
	sh := &shadow{pages: map[shadowKey]*[PageSize]byte{}}
	var releasing []*shadow // cuts inside T18's release
	records, smos := 0, 0
	for f := range log.Frames() {
		rv, err := wal.DecodeRecord(f.Payload)
		if err != nil {
			t.Fatalf("record at %d: %v", f.Pos, err)
		}
		lsn := f.Pos + wal.PagedHeaderSize + uint64(len(f.Payload))
		if err := sh.apply(rv, lsn); err != nil {
			t.Fatalf("redo of record %d (type %d) at %d: %v", records, rv.Type(), f.Pos, err)
		}
		records++
		if rv.Type() == wal.RecSMO {
			smos++
		}
		state, err := checkCut(sh, h, w, w.modelAt(lsn, cmp), t16, t17, t18, subs)
		if err != nil {
			t.Fatalf("crash after record %d (type %d, LSN %d): %v", records, rv.Type(), lsn, err)
		}
		if state == "releasing" {
			releasing = append(releasing, sh.clone())
		}
	}
	if err := log.TailError(); err != nil && !errors.Is(err, wal.ErrTornFrame) {
		t.Fatalf("WAL tail: %v", err)
	}
	if smos < 50 || len(releasing) < 2 {
		t.Fatalf("workload too small: %d records, %d SMO records, %d cuts inside the release", records, smos, len(releasing))
	}
	t.Logf("%d records (%d SMO), every cut recovered valid trees; %d cuts inside the release", records, smos, len(releasing))

	// Redo parity: the shadow equals the live cache.
	for key, img := range sh.pages {
		live, err := h.readPage(ctx, key.k, key.page)
		if err != nil {
			t.Fatal(err)
		}
		a, b := *img, *live
		// The checksum (low half of word 1) is set on write-back copies only.
		le.PutUint32(a[8:], 0)
		le.PutUint32(b[8:], 0)
		if a != b {
			i := 0
			for a[i] == b[i] {
				i++
			}
			t.Fatalf("%s page %d: redo image differs from the live page at byte %d (%#x vs %#x)", key.k, key.page, i, a[i], b[i])
		}
	}

	// Resume every interrupted release in a fresh cache over the crash state.
	for i, cut := range releasing {
		resumeFromShadow(ctx, t, cut, t16, i)
	}
}

// checkCut verifies the shadow at one cut and reports T18's release state.
func checkCut(sh *shadow, h *harness, w *crashWorkload, model map[string][]kv, t16, t17, t18 *Tree, subs map[uint64]*Tree) (string, error) {
	src := sh.source()
	extIdx, extDense := h.allocs[pagefile.FileKindIndex].Extent(), h.allocs[pagefile.FileKindDense].Extent()
	for _, tr := range []*Tree{t16, t17} {
		root, flags, err := dirEntry(src, tr.id)
		if err != nil {
			return "", err
		}
		if flags == 0 {
			continue // not created yet at this cut
		}
		got, _, err := checkTreeAt(src, pagefile.FileKindIndex, tr, root, extIdx)
		if err != nil {
			return "", fmt.Errorf("T%d: %w", tr.id, err)
		}
		name := fmt.Sprintf("T%d", tr.id)
		if b, ok := w.bulk[name]; ok {
			if len(got) != 0 && sameEntries(got, b) != nil {
				return "", fmt.Errorf("%s: bulk load partially visible (%d entries)", name, len(got))
			}
			continue
		}
		if err := sameEntries(got, model[name]); err != nil {
			return "", fmt.Errorf("%s: %w", name, err)
		}
	}
	state := "absent"
	root, flags, err := dirEntry(src, t18.id)
	if err != nil {
		return "", err
	}
	switch {
	case flags&treeReleasing != 0:
		state = "releasing"
		// Pages may already be RETIRED: verify the structure only.
		if _, err := checkTreeLoose(src, pagefile.FileKindIndex, t18, root, extIdx); err != nil {
			return "", fmt.Errorf("T18 releasing: %w", err)
		}
	case flags&treeInUse != 0:
		state = "live"
		got, _, err := checkTreeAt(src, pagefile.FileKindIndex, t18, root, extIdx)
		if err != nil {
			return "", fmt.Errorf("T18: %w", err)
		}
		if err := sameEntries(got, model["T18"]); err != nil {
			return "", fmt.Errorf("T18: %w", err)
		}
	case flags != 0 || root != 0:
		return "", fmt.Errorf("T18 entry flags %#x root %d", flags, root)
	}
	if r, _ := forestRoot(src); r != 0 {
		all, _, err := checkForest(src, h.forest, extDense)
		if err != nil {
			return "", err
		}
		for node, got := range all {
			if subs[node] == nil {
				return "", fmt.Errorf("unknown sub-tree %d", node)
			}
			if err := sameEntries(got, model[fmt.Sprintf("N%d", node)]); err != nil {
				return "", fmt.Errorf("N%d: %w", node, err)
			}
		}
	}
	return state, nil
}

// checkTreeLoose verifies a tree's structure without its space-map codes.
func checkTreeLoose(src pageSource, k pagefile.FileKind, t *Tree, root, extent uint64) ([]uint64, error) {
	if root == 0 {
		return nil, nil
	}
	c := &treeCheck{src: src, k: k, t: t, extent: extent, seen: map[uint64]node{}, levels: map[int][]uint64{}}
	if _, err := c.walk(root, -1, true, nil, nil); err != nil {
		return nil, err
	}
	pages := make([]uint64, 0, len(c.seen))
	for p := range c.seen {
		pages = append(pages, p)
	}
	return pages, nil
}

// resumeFromShadow installs a crash state into a fresh cache (as redo would
// leave it) and runs Directory.ResumeReleases: the interrupted release of
// T18 completes, its pages end RETIRED and handed over, T16 stays intact and
// writable.
func resumeFromShadow(ctx context.Context, t *testing.T, cut *shadow, t16 *Tree, n int) {
	t.Helper()
	h := installShadow(ctx, t, cut, harnessOpts{frames: 2048, sub: deepFixed})
	src := h.liveSource(ctx)
	root, _, err := dirEntry(src, FirstUserTree+2)
	if err != nil {
		t.Fatal(err)
	}
	t18 := h.dirs.treeFor(FirstUserTree+2, Descriptor{Layout: LayoutSlotted, KeyFormat: KeyBytes})
	pages, err := checkTreeLoose(src, pagefile.FileKindIndex, t18, root, h.allocs[pagefile.FileKindIndex].Extent())
	if err != nil {
		t.Fatalf("cut %d: %v", n, err)
	}
	if err := h.dirs.ResumeReleases(ctx); err != nil {
		t.Fatalf("cut %d: ResumeReleases: %v", n, err)
	}
	if r, flags, err := dirEntry(src, FirstUserTree+2); err != nil || r != 0 || flags != 0 {
		t.Fatalf("cut %d: T18 entry after resume: root %d flags %#x, %v", n, r, flags, err)
	}
	slices.Sort(pages)
	if got := h.reclaim.list(pagefile.FileKindIndex); !slices.Equal(got, pages) {
		t.Fatalf("cut %d: retired %v, want %v", n, got, pages)
	}
	if err := checkAllocated(src, pagefile.FileKindIndex, pages, pagefile.SpaceRetired); err != nil {
		t.Fatalf("cut %d: %v", n, err)
	}
	tr, err := h.dirs.Open(ctx, t16.id)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		k := append([]byte{0xf0, byte(i)}, bytes.Repeat([]byte{'z'}, 900)...)
		if err := tr.Insert(ctx, Entry{Key: k, Value: []byte("after")}, h.leafLogger()); err != nil {
			t.Fatalf("cut %d: insert after resume: %v", n, err)
		}
	}
	if _, _, err := checkDirTree(src, tr, h.allocs[pagefile.FileKindIndex].Extent()); err != nil {
		t.Fatalf("cut %d: T16 after resume: %v", n, err)
	}
}

// installShadow installs a crash state into a fresh harness built with o, as
// redo would leave the page cache, and returns the harness.
func installShadow(ctx context.Context, t *testing.T, cut *shadow, o harnessOpts) *harness {
	t.Helper()
	h := newHarness(t, o)
	maxPage := map[pagefile.FileKind]uint64{}
	for key, img := range cut.pages {
		f, err := h.pager.NewPage(ctx, key.k, key.page)
		if err != nil {
			t.Fatal(err)
		}
		words := make([]uint64, PageSize/8)
		for i := range words {
			words[i] = le.Uint64(img[8*i:])
		}
		words[0] = 0 // page LSNs of the old log mean nothing to the new one
		h.arena.StoreWords(f, 0, words)
		h.frames.MarkDirty(f, uint64(max(h.wal.InsertPos(), 0)))
		h.frames.ExclusiveRelease(f)
		maxPage[key.k] = max(maxPage[key.k], key.page)
	}
	for k, p := range maxPage {
		if err := h.allocs[k].Cover(p); err != nil {
			t.Fatal(err)
		}
	}
	return h
}
