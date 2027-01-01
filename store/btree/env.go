package btree

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Reclaimer takes over the pages a structure modification unlinked from a
// tree (a merged right sibling, a shrunk root, the pages of a dropped tree or
// sub-tree). The record that unlinked them is already logged and the pages are
// RETIRED (space-map code 3, [pagefile.SpaceRetired]; see retire.go). The implementer
// frees each one — RETIRED → FREE through pagefile.Allocator.Free in a SYS
// PAGE_FREE record — only once no reader that could still hold its page number
// remains (task 3436, §6, §15.6), so an optimistic reader that reached the page
// before the SMO never reads a reused page.
//
// Retire must not block and must not retain pages after it returns. A page
// retired and not yet freed when the process stops stays RETIRED; the
// implementer finds it again by scanning the space maps after recovery
// (DECISION 542). It is never handed out twice.
//
// Implementations are safe for concurrent use by any number of goroutines.
type Reclaimer interface {
	Retire(kind pagefile.FileKind, pages []uint64)
}

// Config configures a [Directory] or a [Forest]: the page cache and the data
// file the trees live in.
//
// A Config is a plain value; the constructors do not retain it, only the
// objects it names, which they use but do not own.
type Config struct {
	// Pager makes pages resident and creates new ones.
	Pager *pagecache.Pager
	// Arena and Frames are the page cache's frame memory and metadata.
	Arena  *pagecache.Arena
	Frames *pagecache.FrameTable
	// Logger appends the SMO records of the trees.
	Logger *pagecache.PageLogger
	// WAL is the paged write-ahead log Logger appends to; SMOs take their
	// WAL credits from it before they latch any page (§15.1, 3390 C8).
	WAL *wal.Writer
	// Alloc is the page allocator of the data file (pagefile.FileKindIndex
	// for a Directory, pagefile.FileKindDense for a Forest).
	Alloc *pagefile.Allocator
	// Reclaim takes over unlinked pages.
	Reclaim Reclaimer
}

// env is the state shared by every tree of one data file. It is immutable
// after construction apart from its pools, which are safe for concurrent use.
type env struct {
	pager   *pagecache.Pager
	arena   *pagecache.Arena
	frames  *pagecache.FrameTable
	logger  *pagecache.PageLogger
	wal     *wal.Writer
	alloc   *pagefile.Allocator
	reclaim Reclaimer
	kind    pagefile.FileKind

	edits sync.Pool // *pageEdit
	smos  sync.Pool // *smo
	scans sync.Pool // *scan
	// bufs recycles the encoded-entry scratch of Insert, Update and
	// InsertUnique. A stack array escapes there (the entry reaches the
	// ValueFiller interface), so without the pool every write allocated a
	// 4 KiB buffer whatever its entry's size (task 3527 FINDING 5636).
	bufs sync.Pool // *editBuf

	// nest admits one two-page allocation at a time to the window in which
	// it holds one allocator slot and waits for a second (newPages).
	nest chan struct{}

	// anchors holds the free bulk-load anchor slots of index.bin
	// (pagefile.MetaSlotBulkAnchorFirst and up; nil for dense.bin): a bulk
	// load of a directory tree takes one for its duration (anchor.go).
	anchors chan int
	// lost lists the slots failed aborts left set (anchor.go), guarded by
	// lostMu; they are neither free nor in use.
	lostMu sync.Mutex
	lost   []lostAnchor

	// handing lists the hand-over walks that an error stopped (retire.go),
	// at most maxHandOvers, guarded by handMu.
	handMu  sync.Mutex
	handing []pageWalk

	// gates exclude the steps of a [Tree.Delete] and the splits of a tree from
	// its release or drop (Tree.excludeRelease), by the tree's owner.
	gates [releaseGates]releaseGate

	// smoDescended, when set, runs in every structure modification that starts
	// with a descent, after it and before the first latch. Test-only seam (rmp
	// #3952).
	smoDescended atomic.Pointer[func()]
}

// newEnv validates cfg for data file kind k.
func newEnv(cfg Config, k pagefile.FileKind) (*env, error) {
	switch {
	case cfg.Pager == nil || cfg.Arena == nil || cfg.Frames == nil || cfg.Logger == nil || cfg.WAL == nil || cfg.Alloc == nil || cfg.Reclaim == nil:
		return nil, errors.New("btree: incomplete configuration")
	case cfg.Arena.PageSize() != PageSize:
		return nil, fmt.Errorf("btree: arena page size %d, want %d", cfg.Arena.PageSize(), PageSize)
	case cfg.Frames.NumFrames() != cfg.Arena.NumFrames():
		return nil, errors.New("btree: frame table does not describe the arena")
	case cfg.Alloc.Kind() != k:
		return nil, fmt.Errorf("btree: allocator serves %s, want %s", cfg.Alloc.Kind(), k)
	}
	e := &env{
		pager: cfg.Pager, arena: cfg.Arena, frames: cfg.Frames, logger: cfg.Logger, wal: cfg.WAL,
		alloc: cfg.Alloc, reclaim: cfg.Reclaim, kind: k,
	}
	e.nest = make(chan struct{}, 1)
	for i := range e.gates {
		e.gates[i] = newReleaseGate()
	}
	if k == pagefile.FileKindIndex {
		e.anchors = make(chan int, pagefile.MetaBulkAnchorSlots)
		for i := range pagefile.MetaBulkAnchorSlots {
			e.anchors <- pagefile.MetaSlotBulkAnchorFirst + i
		}
	}
	e.edits.New = func() any { return new(pageEdit) }
	e.smos.New = func() any { return new(smo) }
	e.scans.New = func() any { return new(scan) }
	return e, nil
}

// editBuf is the scratch one entry encoding needs (maxEditStack).
type editBuf [maxEditStack]byte

// getBuf returns a pooled entry scratch; putBuf returns it. No caller keeps
// a slice of it past putBuf: the tree copies the entry into the page image,
// and ValueFiller.FillValue may use its value only during the call.
func (e *env) getBuf() *editBuf {
	b, _ := e.bufs.Get().(*editBuf)
	if b == nil {
		b = new(editBuf)
	}
	return b
}

func (e *env) putBuf(b *editBuf) { e.bufs.Put(b) }

// errRestart is the internal signal of an optimistic section or a latched
// operation that observed a concurrent change: the operation restarts from
// its root. It never leaves the package.
var errRestart = errors.New("btree: restart")

// errDone is the internal signal of a structure modification that found its
// work already done by another goroutine. It never leaves the package.
var errDone = errors.New("btree: nothing to do")

// Retry policy of optimistic sections (3390 C4, 3392 R7): optimisticAttempts
// attempts with no wait, then parks on the failing frame's exclusive latch
// between attempts, and from optimisticAttempts+parkCycles on the reader
// descends under shared latches.
const (
	optimisticAttempts = 8
	parkCycles         = 4
)

// readMode is the latch mode of a descent.
type readMode uint8

const (
	modeOptimistic readMode = iota
	modeShared
)

// modeFor returns the descent mode of attempt.
func modeFor(attempt int) readMode {
	if attempt >= optimisticAttempts+parkCycles {
		return modeShared
	}
	return modeOptimistic
}

// waitFrame names a frame a restarted operation may wait on, and the page the
// operation expects in it. The zero value names none.
type waitFrame struct {
	b pagecache.Binding // 0: none; the binding of a page is never 0
	f uint32
}

// backoff waits before attempt+1 after a restart caused at w (the zero value
// when unknown). The wait ends as soon as w's frame no longer holds w's page:
// the caller may hold latches (InsertUnique its leaf, Forest.Create the pages
// of its record), and the goroutine that latched the frame for another page
// may wait for one of them (rmp #3951).
func (e *env) backoff(ctx context.Context, attempt int, w waitFrame) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if attempt+1 >= optimisticAttempts && w.b != 0 {
		return e.frames.WaitUnlockedBound(ctx, w.f, w.b)
	}
	runtime.Gosched()
	return nil
}

// checkPage reports whether page may be a B+tree page of the file: not a
// reserved position and below the allocator's extent (§1.4 rule 5).
func (e *env) checkPage(page uint64) bool {
	return page != 0 && page < e.alloc.Extent() && !pagefile.IsReservedPage(e.kind, page)
}

// fref is an open reference to one resident page: optimistic (a version to
// validate) or latched.
type fref struct {
	w     []uint64
	page  uint64
	b     pagecache.Binding
	v     pagecache.Version
	f     uint32
	latch uint8 // latchNone (optimistic), latchS or latchX
}

const (
	latchNone uint8 = iota
	latchS
	latchX
	// latchBorrowed marks a reference to a page whose exclusive latch the
	// operation already holds through another reference: it reads as latched
	// and is never released through this reference.
	latchBorrowed
)

// waitFrame returns r's frame and page for [env.backoff].
func (r *fref) waitFrame() waitFrame { return waitFrame{b: r.b, f: r.f} }

// load returns word i of the page with an atomic load (§1.3). i is in range by
// construction (callers bound offsets by PageSize).
func (r *fref) load(i int) uint64 { return atomic.LoadUint64(&r.w[i]) }

// header loads words 1–7 and decodes them into n.
func (r *fref) header(n *node) {
	var w [8]uint64
	for i := wTypeWord; i <= wLeftmost; i++ {
		w[i] = r.load(i)
	}
	decodeNode(&w, n)
}

// open makes page resident and opens it in mode: optimistic (version taken) or
// shared (S latch held). A frame that cannot be begun optimistically yields
// errRestart with *failed set to the frame.
func (e *env) open(ctx context.Context, page uint64, mode readMode, failed *waitFrame) (fref, error) {
	f, err := e.pager.Fault(ctx, e.kind, page)
	if err != nil {
		return fref{}, err
	}
	b := pagecache.MakeBinding(uint8(e.kind), page)
	r := fref{w: e.arena.Words(f), page: page, b: b, f: f}
	if mode == modeOptimistic {
		v, ok := e.frames.OptimisticBegin(f, b)
		if !ok {
			*failed = r.waitFrame()
			return fref{}, errRestart
		}
		r.v = v
		return r, nil
	}
	// Binding-checked: in shared mode the parent is S-latched while the child
	// is opened, so the wait must not land on a frame eviction gave to
	// another page (FINDING 4651 on task 3436).
	ok, err := e.frames.SharedAcquireBound(ctx, f, b)
	if err != nil {
		return fref{}, err
	}
	if !ok {
		*failed = waitFrame{}
		return fref{}, errRestart
	}
	r.latch = latchS
	return r, nil
}

// openX makes page resident and takes its exclusive latch, checking the
// binding ([pagecache.Pager.LatchExclusive]: the wait gives up when eviction
// hands the frame to another page, FINDING 4651 on task 3436). It is used only
// before any latch of a higher latch-order position is held, or along the
// latch order (§15.1).
func (e *env) openX(ctx context.Context, page uint64) (fref, error) {
	f, err := e.pager.LatchExclusive(ctx, e.kind, page)
	if err != nil {
		return fref{}, err
	}
	b := pagecache.MakeBinding(uint8(e.kind), page)
	return fref{w: e.arena.Words(f), page: page, b: b, f: f, latch: latchX}, nil
}

// versionOf returns the frame version r's content corresponds to: the
// optimistic version, or, for a latched reference, the current version, which
// the latch keeps stable.
func (e *env) versionOf(r *fref) pagecache.Version {
	if r.latch == latchNone {
		return r.v
	}
	return pagecache.Version(e.frames.State(r.f).Version())
}

// valid reports whether r is still consistent: an optimistic reference
// validates its version; a latched one is always valid.
func (e *env) valid(r *fref) bool {
	if r.latch != latchNone {
		return true
	}
	return e.frames.Validate(r.f, r.v)
}

// close releases r's latch, if any. An optimistic reference needs nothing.
func (e *env) close(r *fref) {
	switch r.latch {
	case latchS:
		e.frames.SharedRelease(r.f)
	case latchX:
		e.frames.ExclusiveRelease(r.f)
	}
	r.latch = latchNone
}

// upgrade turns an optimistic reference into an exclusive one: it takes the X
// latch and checks that the frame still holds the page at the version r saw.
// On failure nothing is held and errRestart is returned.
func (e *env) upgrade(ctx context.Context, r *fref) error {
	if r.latch == latchX {
		return nil
	}
	if r.latch == latchS {
		// S is not upgraded in place (two upgraders would deadlock): note the
		// version seen under S, release, then take X and re-check it.
		r.v = pagecache.Version(e.frames.State(r.f).Version())
		e.close(r)
	}
	// Binding-checked: the frame came from an optimistic descent, and the
	// caller may hold other latches (FINDING 4651 on task 3436).
	ok, err := e.frames.ExclusiveAcquireBound(ctx, r.f, r.b)
	if err != nil {
		return err
	}
	if !ok {
		return errRestart
	}
	if e.frames.State(r.f).Version() != uint64(r.v) {
		e.frames.ExclusiveRelease(r.f)
		return errRestart
	}
	r.latch = latchX
	return nil
}

// failOrRestart resolves a failed check on an optimistic reference: if r no
// longer validates the check saw a concurrent change (restart); otherwise the
// page is corrupt (§1.4 rule 7).
func (e *env) failOrRestart(r *fref, failed *waitFrame, reason string) error {
	if !e.valid(r) {
		*failed = r.waitFrame()
		return errRestart
	}
	return corrupt(e.kind, r.page, reason)
}

// ---- page edits ----

// pageEdit is the private image of one exclusively latched page being changed:
// the writer applies each op to img with the functions of image.go, records it
// in ops, then publishes the changed words to the frame with atomic stores.
// orig keeps the image before the edit so a failed log restores the frame.
//
// # The whole page, or the parts of one change
//
// An edit of a structure modification holds the whole page in img and orig: it reads and
// changes most of it. An edit of one leaf entry (partial, from [env.editLeaf]) copies
// nothing at first. It reads the page through view, the latched frame itself, and its one
// op copies only the ranges that the op changes (parts) into img and orig. The rest of img
// is then what an earlier edit left there and is never read. An op that needs the whole
// page, one that compacts it above all, turns the edit into a whole one first ([pageEdit.load]).
//
// A pageEdit is owned by one goroutine.
type pageEdit struct {
	img   [PageSize]byte
	orig  [PageSize]byte
	ops   wal.OpBuffer
	dirty span
	r     fref
	// view is the page as the edit reads it: img, or the frame for a partial edit, which
	// shows the change only once it is published. Nobody writes through it.
	view *[PageSize]byte
	// parts[:nparts] are the ranges that the op of a partial edit changes, of whole words
	// and without overlap.
	parts   [maxParts]span
	nparts  int
	partial bool
	loaded  bool // img and orig hold the whole page
	// frame is the frame of r as bytes on a little-endian host (nil
	// otherwise): the exclusive-latch holder's plain view of its page, read by
	// edit and storeFrom ([pagecache.Arena.Frame]'s rule).
	frame    []byte
	willInit bool
	isNew    bool
}

// maxParts bounds the ranges one op changes: the header, the slots, the entry.
const maxParts = 3

// newEdit returns an edit of r without an image.
func (e *env) newEdit(r fref) *pageEdit {
	pe, _ := e.edits.Get().(*pageEdit)
	if pe == nil {
		pe = new(pageEdit)
	}
	pe.r, pe.dirty, pe.willInit, pe.isNew = r, span{}, false, false
	pe.ops.ResetFor(e.wal)
	pe.view, pe.nparts, pe.partial, pe.loaded = &pe.img, 0, false, false
	pe.frame = nil
	if hostLittleEndian {
		pe.frame = e.arena.Frame(r.f)
	}
	return pe
}

// editLeaf returns a partial edit of the X-latched leaf r, for one change of one entry. Where
// the bytes of a frame are not the page image it is a whole edit.
func (e *env) editLeaf(r fref) *pageEdit {
	pe := e.newEdit(r)
	if pe.frame == nil {
		pe.load()
		return pe
	}
	pe.view, pe.partial = (*[PageSize]byte)(pe.frame), true
	return pe
}

// load gives pe the whole image of its page, before its first op. It does nothing for an
// edit that has it.
func (pe *pageEdit) load() {
	if pe.loaded {
		return
	}
	pe.view, pe.partial, pe.loaded = &pe.img, false, true
	if pe.frame != nil {
		copy(pe.img[:], pe.frame)
	} else {
		for i := range pageWords {
			le.PutUint64(pe.img[8*i:], pe.r.load(i))
		}
	}
	pe.orig = pe.img
}

// stage prepares an op of pe that changes the ranges parts and nothing else: a partial edit
// copies them, and the header the op checks, into img and orig. With ok false the op needs
// the whole page, or its operands do not fit the page and the op will refuse them.
func (pe *pageEdit) stage(ok bool, parts ...span) error {
	if !pe.partial {
		return nil
	}
	if pe.nparts > 0 {
		return opErr("a second change in the edit of one entry")
	}
	if !ok {
		pe.load()
		return nil
	}
	copy(pe.img[:HeaderBytes], pe.view[:HeaderBytes])
	copy(pe.orig[:HeaderBytes], pe.view[:HeaderBytes])
	for _, p := range parts {
		p = span{p.lo &^ 7, pad8(p.hi)}
		copy(pe.img[p.lo:p.hi], pe.view[p.lo:p.hi])
		copy(pe.orig[p.lo:p.hi], pe.view[p.lo:p.hi])
		pe.parts[pe.nparts] = p
		pe.nparts++
	}
	return nil
}

// holeSpan returns the range of lower, upper and itemCount in the page header.
func holeSpan() span { return span{offLower, offCount + 2} }

// edit returns a pageEdit of the X-latched reference r, its image loaded.
//
// The image is loaded with plain reads ([pagecache.Arena.Frame]'s rule): the
// holder of the exclusive latch of a BOUND frame is its only writer, shared
// holders are excluded, and optimistic readers only load, so a plain read
// cannot race. On a little-endian host the frame bytes are the little-endian
// encoding of its words, so one copy yields exactly the image the per-word
// atomic loads produced; it is a single range access for the race detector
// instead of 2,048 atomic calls and 2,048 instrumented stores (rmp #3597).
func (e *env) edit(r fref) *pageEdit {
	pe := e.newEdit(r)
	pe.load()
	return pe
}

// hostLittleEndian reports whether the host stores a uint64 as its
// little-endian bytes, so that a frame's bytes are the page image. It is set
// once at package initialisation and never written again.
var hostLittleEndian = binary.NativeEndian.Uint16([]byte{1, 0}) == 1

// editNew returns a pageEdit of a frame NewPage just zeroed and latched.
func (e *env) editNew(r fref) *pageEdit {
	pe := e.newEdit(r)
	pe.isNew, pe.loaded = true, true
	clear(pe.img[:])
	clear(pe.orig[:])
	return pe
}

// done returns pe to the pool. It does not release the latch.
func (e *env) done(pe *pageEdit) {
	// Drop the frame references: a pooled edit outlives the store (rmp #3620).
	pe.r, pe.frame, pe.view = fref{}, nil, nil
	e.edits.Put(pe)
}

// note records a changed range or returns the op's error.
func (pe *pageEdit) note(s span, err error) error {
	if err != nil {
		return err
	}
	pe.dirty.add(s.lo, s.hi)
	return nil
}

// publish stores the changed words of the image into the frame with atomic
// stores (§1.3). The LSN word is never in the range: no op writes below 12.
func (pe *pageEdit) publish() { pe.storeFrom(&pe.img) }

// restore stores the original words of the changed range back.
func (pe *pageEdit) restore() { pe.storeFrom(&pe.orig) }

// storeFrom makes the changed ranges of the frame equal to img, with atomic
// stores (§1.3): the parts of a partial edit, the dirty range of a whole one.
func (pe *pageEdit) storeFrom(img *[PageSize]byte) {
	if !pe.partial {
		pe.storeRange(img, pe.dirty)
		return
	}
	for _, p := range pe.parts[:pe.nparts] {
		pe.storeRange(img, p)
	}
}

// storeRange makes the words of s in the frame equal to img.
//
// With a plain frame view (pe.frame, little-endian host) it stores only the
// blocks of storeBlockWords words in which the frame differs from img: a
// word already equal needs no store, and a dirty range mostly covers bytes no
// op changed (an insert of a structure modification spans the free gap between the
// slot array and the entries: measured 631 dirty words per call against 11.5
// changed, rmp #3597). Comparing against the frame, not orig, keeps it exact
// whatever was stored before. Without the view it stores every dirty word.
func (pe *pageEdit) storeRange(img *[PageSize]byte, s span) {
	if s.lo >= s.hi {
		return
	}
	lo, hi := s.lo/8, min((s.hi+7)/8, pageWords)
	if pe.frame == nil {
		for i := lo; i < hi; i++ {
			atomic.StoreUint64(&pe.r.w[i], le.Uint64(img[8*i:]))
		}
		return
	}
	for b := lo; b < hi; b += storeBlockWords {
		end := min(b+storeBlockWords, hi)
		if bytes.Equal(img[8*b:8*end], pe.frame[8*b:8*end]) {
			continue
		}
		for i := b; i < end; i++ {
			atomic.StoreUint64(&pe.r.w[i], le.Uint64(img[8*i:]))
		}
	}
}

// storeBlockWords is the granularity at which storeFrom compares the image
// with the frame: one 64-byte cache line.
const storeBlockWords = 8

// change returns the PageChange of pe for a record.
func (pe *pageEdit) change() (pagecache.PageChange, error) {
	ops, err := pe.ops.Bytes()
	if err != nil {
		return pagecache.PageChange{}, err
	}
	return pagecache.PageChange{Ops: ops, Frame: pe.r.f, WillInit: pe.willInit}, nil
}

// node decodes the B+tree header of the page as pe reads it.
func (pe *pageEdit) node() (n node) {
	var w [8]uint64
	for i := wTypeWord; i <= wLeftmost; i++ {
		w[i] = le.Uint64(pe.view[8*i:])
	}
	decodeNode(&w, &n)
	return n
}

// Op helpers: each applies the op to the image and records it. The ops of one entry work on
// a partial edit too: they name the ranges that the op of image.go reads or changes beside
// the header. The others need the whole page.

func (pe *pageEdit) put(off int, data []byte) error {
	if err := pe.note(applyPut(&pe.img, off, data)); err != nil {
		return err
	}
	pe.ops.Put(uint16(off), data) //nolint:gosec // G115: off < PageSize checked by applyPut
	return nil
}

func (pe *pageEdit) putWord(off int, v uint64) error {
	var b [8]byte
	le.PutUint64(b[:], v)
	return pe.put(off, b[:])
}

func (pe *pageEdit) slotInsert(i int, entry []byte) error {
	_, upper, count := holeOf(pe.view)
	lower, at := pad8(HeaderBytes+2*(count+1)), upper-len(entry)
	// Without room in the hole the op compacts the page.
	ok := i <= count && count < maxSlotted && upper <= PageSize && lower <= at
	if err := pe.stage(ok, holeSpan(), span{HeaderBytes + 2*i, lower}, span{at, upper}); err != nil {
		return err
	}
	if err := pe.note(applySlotInsert(&pe.img, i, entry)); err != nil {
		return err
	}
	pe.ops.SlotInsert(uint16(i), entry) //nolint:gosec // G115: i <= maxSlotted checked by applySlotInsert
	return nil
}

func (pe *pageEdit) slotDelete(i int) error {
	lower, _, count := holeOf(pe.view)
	ok := i < count && count <= maxSlotted && lower == pad8(HeaderBytes+2*count)
	if err := pe.stage(ok, holeSpan(), span{HeaderBytes + 2*i, lower}); err != nil {
		return err
	}
	if err := pe.note(applySlotDelete(&pe.img, i)); err != nil {
		return err
	}
	pe.ops.SlotDelete(uint16(i)) //nolint:gosec // G115: i < count checked
	return nil
}

func (pe *pageEdit) slotReplace(i int, entry []byte) error {
	if err := pe.replaceEntry(i, entry); err != nil {
		return err
	}
	pe.ops.SlotReplace(uint16(i), entry) //nolint:gosec // G115: i < count checked
	return nil
}

// replaceEntry applies SLOT_REPLACE. In a partial edit an entry of another size is replaced by
// the two steps of [applySlotReplace], which reads every entry of the page to know that the new
// one will fit; here the hole has room for it.
func (pe *pageEdit) replaceEntry(i int, entry []byte) error {
	lower, upper, count := holeOf(pe.view)
	if pe.partial && i < count && count <= maxSlotted && lower == pad8(HeaderBytes+2*count) {
		slot := HeaderBytes + 2*i
		off := slotAt(pe.view, i)
		size, err := imgEntrySize(pe.view, off, upper)
		switch at := upper - len(entry); {
		case err != nil:
		case size == len(entry):
			if err := pe.stage(true, span{off, off + size}); err != nil {
				return err
			}
			copy(pe.img[slot:slot+2], pe.view[slot:slot+2]) // the op reads it
		case lower <= at && upper <= PageSize && checkEntry(entry) == nil:
			if err := pe.stage(true, holeSpan(), span{slot, lower}, span{at, upper}); err != nil {
				return err
			}
			if err := pe.note(applySlotDelete(&pe.img, i)); err != nil {
				return err
			}
			return pe.note(applySlotInsert(&pe.img, i, entry))
		}
	}
	if pe.nparts == 0 {
		if err := pe.stage(false); err != nil {
			return err
		}
	}
	return pe.note(applySlotReplace(&pe.img, i, entry))
}

func (pe *pageEdit) slotTruncate(from int) error {
	if err := pe.note(applySlotTruncate(&pe.img, from)); err != nil {
		return err
	}
	pe.ops.SlotTruncate(uint16(from)) //nolint:gosec // G115: from <= count checked
	return nil
}

func (pe *pageEdit) fixedInsert(i int, entry []byte) error {
	count, w, capacity, err := fixedGeom(pe.view)
	ok := err == nil && i <= count && count < capacity
	if err := pe.stage(ok, holeSpan(), span{HeaderBytes + i*w, HeaderBytes + (count+1)*w}); err != nil {
		return err
	}
	if err := pe.note(applyFixedInsert(&pe.img, i, entry)); err != nil {
		return err
	}
	pe.ops.FixedInsert(uint16(i), entry) //nolint:gosec // G115: i <= count checked
	return nil
}

func (pe *pageEdit) fixedDelete(i int) error {
	count, w, _, err := fixedGeom(pe.view)
	if err := pe.stage(err == nil && i < count, holeSpan(), span{HeaderBytes + i*w, HeaderBytes + count*w}); err != nil {
		return err
	}
	if err := pe.note(applyFixedDelete(&pe.img, i)); err != nil {
		return err
	}
	pe.ops.FixedDelete(uint16(i)) //nolint:gosec // G115: i < count checked
	return nil
}

func (pe *pageEdit) fixedPut(i, off int, data []byte) error {
	count, w, _, err := fixedGeom(pe.view)
	at := HeaderBytes + i*w + off
	if err := pe.stage(err == nil && i < count && off+len(data) <= w, span{at, at + len(data)}); err != nil {
		return err
	}
	if err := pe.note(applyFixedPut(&pe.img, i, off, data)); err != nil {
		return err
	}
	pe.ops.FixedPut(uint16(i), uint16(off), data) //nolint:gosec // G115: bounded by the entry width
	return nil
}

func (pe *pageEdit) fixedTruncate(from int) error {
	if err := pe.note(applyFixedTruncate(&pe.img, from)); err != nil {
		return err
	}
	pe.ops.FixedTruncate(uint16(from)) //nolint:gosec // G115: from <= count checked
	return nil
}

func (pe *pageEdit) fixedAppend(n int, entries []byte) error {
	if err := pe.note(applyFixedAppend(&pe.img, n, entries)); err != nil {
		return err
	}
	pe.ops.FixedAppend(uint16(n), entries) //nolint:gosec // G115: n <= capacity checked
	return nil
}

// rebuild logs pe's whole image as a WILL_INIT block: INIT with the header
// bytes [32, 64), PUT of the slot array or FIXED entries [64, lower), PUT of
// the SLOTTED entries [upper, PageSize), HDR. Any ops recorded before are
// discarded: the rebuild reproduces the final image on its own. The image's
// hole [lower, upper) must be zero.
func (pe *pageEdit) rebuild() error {
	lower, upper, count := holeOf(&pe.img)
	typ := pagefile.PageType(pe.img[offType])
	owner := le.Uint64(pe.img[offOwner:])
	if !isBTreeType(typ) || lower < HeaderBytes || lower > upper || upper > PageSize {
		return opErr("rebuild of page type %d hole [%d, %d)", typ, lower, upper)
	}
	pe.ops.Reset()
	pe.ops.Init(uint8(typ), owner, pe.img[pagefile.PageHeaderBytes:HeaderBytes])
	if lower > HeaderBytes {
		pe.ops.Put(HeaderBytes, pe.img[HeaderBytes:lower])
	}
	if upper < PageSize {
		pe.ops.Put(uint16(upper), pe.img[upper:]) //nolint:gosec // G115: upper < PageSize
	}
	pe.ops.Hdr(uint16(lower), uint16(upper), uint16(count)) //nolint:gosec // G115: bounded by PageSize
	pe.willInit = true
	pe.dirty = span{0, PageSize}
	return nil
}

// initPage initialises a new B+tree page image: INIT with the node header,
// recorded as the block's first op (WILL_INIT).
func (pe *pageEdit) initPage(level uint8, d Descriptor, owner, left, right, leftmost uint64, flags uint8) error {
	var hdr [HeaderBytes - pagefile.PageHeaderBytes]byte
	le.PutUint64(hdr[0:], right)
	le.PutUint64(hdr[8:], left)
	le.PutUint64(hdr[16:], shapeWord(level, d, flags))
	le.PutUint64(hdr[24:], leftmost)
	typ := pagefile.PageTypeBTreeLeaf
	if level > 0 {
		typ = pagefile.PageTypeBTreeInternal
	}
	if err := pe.note(applyInit(&pe.img, typ, owner, hdr[:])); err != nil {
		return err
	}
	pe.ops.Init(uint8(typ), owner, hdr[:])
	pe.willInit = true
	return nil
}

// metaSet applies and records META_SET on a meta-page image (§5.2, §14.4).
func (pe *pageEdit) metaSet(slot int, v uint64) error {
	w, ok := pagefile.MetaSlotWord(slot)
	if !ok {
		return opErr("META_SET slot %d", slot)
	}
	le.PutUint64(pe.img[8*w:], v)
	pe.dirty.add(8*w, 8*w+8)
	pe.ops.MetaSet(uint8(slot), v) //nolint:gosec // G115: slot < MetaSlots
	return nil
}

// mapAllocate marks al.Page ALLOCATED on the image of its SPACE_MAP page
// (§6). The field must be FREE: anything else is corruption.
func (pe *pageEdit) mapAllocate(k pagefile.FileKind, al pagefile.Allocation) error {
	if pagefile.PageType(pe.img[offType]) != pagefile.PageTypeSpaceMap || le.Uint64(pe.img[offOwner:]) != al.Group {
		return corrupt(k, al.MapPage, "space-map page header mismatch")
	}
	w, shift, ok := pagefile.SpaceMapField(al.PageInGroup)
	if !ok {
		return corrupt(k, al.MapPage, "space-map field out of range")
	}
	word := le.Uint64(pe.img[8*w:])
	if pagefile.SpaceCodeAt(word, shift) != pagefile.SpaceFree {
		return corrupt(k, al.MapPage, "allocated page is not FREE in the space map")
	}
	le.PutUint64(pe.img[8*w:], pagefile.WithSpaceCode(word, shift, pagefile.SpaceAllocated))
	pe.dirty.add(8*w, 8*w+8)
	pe.ops.MapSet(al.PageInGroup, uint8(pagefile.SpaceAllocated))
	return nil
}

// ---- structure-modification records ----

// maxSMOBlocks bounds the pages of one SMO: new right sibling and new root,
// parent, node, right sibling, root-layer leaf, two space-map pages and the
// root holder page, with margin.
const maxSMOBlocks = 12

// smoCredits is the WAL credit an SMO takes before it latches anything: every
// block is at most a full-page image or an op stream of at most one page
// rebuild or one entry plus header edits (PageSize + 64 bytes), plus its block
// reference, the record header, the SMO main data and the frame header. It is
// far below wal.MaxSMORecordBytes because SMOs here change one level at a
// time and merges log the merged page as a rebuild.
const smoCredits = maxSMOBlocks*(PageSize+64+wal.BlockRefBytes) + wal.RecordHeaderBytes + 16 + wal.PagedHeaderSize

// smo collects the page edits of one structure modification in latch order
// and logs them as one SMO record. It is owned by one goroutine.
type smo struct {
	edits   [maxSMOBlocks]*pageEdit
	changes [maxSMOBlocks]pagecache.PageChange
	buf     pagecache.LogBuffer
	credits wal.Credits
	main    [8]byte
	n       int
	logged  bool
}

// newSMO returns an empty smo from the pool holding the WAL credits of one SMO
// record, taken while the caller holds no latch (§15.1, 3390 C8). The caller
// must hand it to [env.release].
func (e *env) newSMO(ctx context.Context) (*smo, error) {
	s, _ := e.smos.Get().(*smo)
	if s == nil {
		s = new(smo)
	}
	s.n, s.logged = 0, false
	if err := e.wal.AcquireCredits(ctx, &s.credits, smoCredits); err != nil {
		e.smos.Put(s)
		return nil, fmt.Errorf("btree: WAL credits: %w", err)
	}
	return s, nil
}

// add appends an X-latched page to s and returns its edit.
func (e *env) add(s *smo, r fref, isNew bool) (*pageEdit, error) {
	if s.n == maxSMOBlocks {
		e.close(&r)
		return nil, errors.New("btree: structure modification touches too many pages")
	}
	var pe *pageEdit
	if isNew {
		pe = e.editNew(r)
	} else {
		pe = e.edit(r)
	}
	s.edits[s.n] = pe
	s.n++
	return pe, nil
}

// find returns the edit of page in s, or nil.
func (s *smo) find(page uint64) *pageEdit {
	for i := range s.n {
		if s.edits[i].r.page == page {
			return s.edits[i]
		}
	}
	return nil
}

// commit logs s as one SMO record of tree id and kind: it marks every changed
// frame dirty, publishes the images, appends the record (which stamps the
// page LSNs) and, on failure, restores every frame. Pages with no op are left
// out of the record.
func (e *env) commit(s *smo, id uint32, kind wal.SMOKind) error {
	return e.commitRecord(s, wal.RecSMO, wal.AppendSMOMain(s.main[:0], wal.SMOMain{TreeID: id, Kind: kind}))
}

// release releases every latch of s and returns its edits and s to the pools.
func (e *env) release(s *smo) {
	for i := range s.n {
		pe := s.edits[i]
		e.close(&pe.r)
		e.done(pe)
		s.edits[i] = nil
	}
	clear(s.changes[:])
	s.n = 0
	e.wal.ReleaseCredits(&s.credits)
	e.smos.Put(s)
}

// ---- allocation ----

// newPages allocates n (1 or 2) pages and runs fn with them bound to zeroed,
// exclusively latched frames (pagecache.Pager.NewPage), inside the
// allocations' apply functions: fn's SMO record must set the pages' space-map
// fields (pageEdit.mapAllocate). When fn returns an error every allocation is
// cancelled and the error returned; the zeroed frames are released.
//
// A two-page allocation (root split) holds the first allocation's pending
// slot while the second Alloc waits for one (pagefile.Allocator.Alloc nests).
// If every pending slot were held by such a first allocation, none would be
// released (FINDING 4656 on task 3436). The env's nest token admits one
// goroutine at a time to that window: it is taken before the first Alloc,
// holding no slot, and returned as soon as the second Alloc's apply runs (its
// slot granted), so at most one slot holder ever waits for a slot and the
// bound holds for any MaxPending of at least 2. The window covers the first
// page's reservation and NewPage and the second's reservation; the SMO's
// latches are taken after it.
func (e *env) newPages(ctx context.Context, hint uint32, n int, fn func(pages []allocPage) error) error {
	var pages [2]allocPage
	nested := false
	if n == 2 {
		select {
		case e.nest <- struct{}{}:
			nested = true
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	leave := func() {
		if nested {
			nested = false
			<-e.nest
		}
	}
	defer leave()
	var run func(i int) error
	run = func(i int) error {
		if i == n {
			return fn(pages[:n])
		}
		_, err := e.alloc.Alloc(ctx, hint, func(al pagefile.Allocation) error {
			if i == n-1 {
				leave() // every slot this call needs is held
			}
			// The page's SPACE_MAP page is latched last by the SMO; make
			// it resident now (FINDING 4657 on task 3436).
			if _, err := e.pager.Fault(ctx, e.kind, al.MapPage); err != nil {
				return err
			}
			f, err := e.pager.NewPage(ctx, e.kind, al.Page)
			if err != nil {
				return err
			}
			r := fref{w: e.arena.Words(f), page: al.Page, b: pagecache.MakeBinding(uint8(e.kind), al.Page), f: f, latch: latchX}
			pages[i] = allocPage{al: al, r: r}
			defer func() {
				if pages[i].r.latch == latchX {
					// fn did not take ownership of the latch (an error or a panic).
					e.close(&pages[i].r)
				}
			}()
			return run(i + 1)
		})
		return err
	}
	return run(0)
}

// allocPage is one page of newPages: its allocation and its latched frame.
type allocPage struct {
	al pagefile.Allocation
	r  fref
}

// take hands the latched frame of p to the caller's smo; newPages no longer
// releases it.
func (e *env) take(s *smo, p *allocPage) (*pageEdit, error) {
	r := p.r
	p.r.latch = latchNone
	return e.add(s, r, true)
}

// addMaps adds the SPACE_MAP pages of pages to s in ascending page order with
// every other metadata page in extra (holder pages), latched exclusively, and
// marks each new page ALLOCATED. extra lists page numbers of the same file
// already faulted; their edits are returned in order.
func (e *env) addMeta(ctx context.Context, s *smo, pages []allocPage, extra []uint64) ([]*pageEdit, error) {
	var list [4]uint64
	n := 0
	push := func(p uint64) bool {
		for i := range n {
			if list[i] == p {
				return true
			}
		}
		if n == len(list) {
			return false
		}
		list[n] = p
		n++
		return true
	}
	for i := range pages {
		if !push(pages[i].al.MapPage) {
			return nil, errors.New("btree: structure modification names too many metadata pages")
		}
	}
	for _, p := range extra {
		if !push(p) {
			return nil, errors.New("btree: structure modification names too many metadata pages")
		}
	}
	// Ascending page order (§15.1); n <= 4.
	for i := 1; i < n; i++ {
		for j := i; j > 0 && list[j] < list[j-1]; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
	for i := range n {
		r, err := e.openX(ctx, list[i])
		if err != nil {
			return nil, err
		}
		if _, err := e.add(s, r, false); err != nil {
			return nil, err
		}
	}
	for i := range pages {
		if err := s.find(pages[i].al.MapPage).mapAllocate(e.kind, pages[i].al); err != nil {
			return nil, err
		}
	}
	var out [4]*pageEdit
	if len(extra) > len(out) {
		return nil, errors.New("btree: structure modification names too many metadata pages")
	}
	for i, p := range extra {
		out[i] = s.find(p)
	}
	return out[:len(extra)], nil
}

// prefaultMaps makes resident, holding no latch, the SPACE_MAP pages that
// record pages (pages a structure modification may retire) and the metadata
// pages meta (root directory or meta page, 0 ignored), so that the
// modification's metadata latches, taken last, do not wait for a read while
// its tree pages are latched (§15.1; FINDING 4657 on task 3436). Pages outside
// the space map are left to the modification, which reports them. A page
// evicted again before its latch is faulted under the latch, as before.
func (e *env) prefaultMaps(ctx context.Context, meta uint64, pages ...uint64) error {
	if meta != 0 {
		if _, err := e.pager.Fault(ctx, e.kind, meta); err != nil {
			return err
		}
	}
	var last uint64
	for _, p := range pages {
		if p == 0 || !e.checkPage(p) {
			continue
		}
		_, mp, _, ok := pagefile.SpaceMapLocate(e.kind, p)
		if !ok || mp == last {
			continue
		}
		if _, err := e.pager.Fault(ctx, e.kind, mp); err != nil {
			return err
		}
		last = mp
	}
	return nil
}

// retire hands pages to the reclaimer.
func (e *env) retire(pages ...uint64) {
	if len(pages) > 0 {
		e.reclaim.Retire(e.kind, pages)
	}
}

// adopt appends an edit the caller already holds (latched and loaded) to s,
// which then owns its latch.
func (e *env) adopt(s *smo, pe *pageEdit) error {
	if s.n == maxSMOBlocks {
		return errors.New("btree: structure modification touches too many pages")
	}
	pe.load() // a leaf from lockLeafIn has no image yet
	s.edits[s.n] = pe
	s.n++
	return nil
}

// detach removes pe from s without releasing its latch and makes its current
// image the base of its next edit; the caller owns it again.
func (e *env) detach(s *smo, pe *pageEdit) {
	for i := range s.n {
		if s.edits[i] == pe {
			copy(s.edits[i:s.n], s.edits[i+1:s.n])
			s.n--
			s.edits[s.n] = nil
			break
		}
	}
	pe.ops.Reset()
	pe.dirty, pe.willInit, pe.isNew = span{}, false, false
	pe.orig = pe.img
}
