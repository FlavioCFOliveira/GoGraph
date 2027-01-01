package record

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Dynamic-run space management (docs/storage-format-v1.md §6, §10.1, §10.2,
// §15.1).
//
// Each undo stream has a home page: the dynamic page its writers place new
// runs in. Only the stream that holds a page as its home allocates units in it,
// so a place chosen holding no latch stays free until the writer latches the
// page; other writers only rewrite their own runs in place, and purge and
// rollback only free units. A stream whose home is full adopts an OPEN page
// found in the space map (one SPACE_MAP page is scanned per miss, from a
// rotating cursor), or else allocates a fresh page inside the WRITE record of
// the change ([pagefile.Allocator.Alloc]). A place can still be lost — the page
// retired and reused, or adopted by two streams after a stale scan — and the
// latched writer detects it (page type, bitmap) and retries.
//
// Space classes follow §10.2: a page is OPEN while at least
// [DynOpenMinFreeUnits] units are free, else ALLOCATED; a change that crosses
// the bound sets the class in the same WAL record.
//
// Retiring a dynamic page (returning it to FREE, task 3436) must, under the
// page's exclusive latch, find its bitmap empty and reset its header, so that
// a writer that latches it afterwards sees a page that is not DYNAMIC.

// errSpaceLost reports a run place that another writer or a page retirement
// took after it was chosen; the write releases its latches and retries.
var errSpaceLost = errors.New("record: dynamic run place lost")

// claimShards is the number of shards of the home-page claim table.
const claimShards = 64

// maxAdoptProbes bounds the OPEN pages one reservation probes.
const maxAdoptProbes = 16

// claimShard is one shard of the claim table: page → stream holding it as
// its home.
type claimShard struct {
	pages map[uint64]uint32
	mu    sync.Mutex
}

// DynStoreConfig configures [NewDynStore]. Every field is required.
//
// A DynStoreConfig is a plain value; NewDynStore keeps the pointers.
type DynStoreConfig struct {
	// Pager makes props.bin pages resident.
	Pager *pagecache.Pager
	// Frames is the frame table the pager latches.
	Frames *pagecache.FrameTable
	// Arena is the frame memory.
	Arena *pagecache.Arena
	// Logger dirties changed frames (BeginChange).
	Logger *pagecache.PageLogger
	// Alloc is the page allocator of props.bin.
	Alloc *pagefile.Allocator
}

// DynStore manages the dynamic runs of props.bin (§10.1): it reads runs as
// consistent copies, chooses the place of new runs, and applies run and
// space-class changes to latched frames, returning the WAL ops that redo them.
// It never logs a record itself; the record write that owns the change does.
//
// DynStore is safe for concurrent use by any number of goroutines. Its RAM
// state is bounded: one home page per undo stream (pagefile.MaxUndoStreams
// words) and at most two claims per stream (home and one probe).
type DynStore struct {
	io     frameIO
	logger *pagecache.PageLogger
	alloc  *pagefile.Allocator
	images sync.Pool // *[pageWords]uint64: SPACE_MAP images of the OPEN scan
	// restores pools the scratch of record rollback (restore.go,
	// *restoreScratch).
	restores sync.Pool
	scan     atomic.Uint64
	claims   [claimShards]claimShard
	// onStep is a test seam (rmp #3942, export_test.go): when set, it is
	// called at each [step]. Nil in production: one atomic load.
	onStep atomic.Pointer[func(at step, id uint64)]
	homes  [pagefile.MaxUndoStreams]atomic.Uint64
	// purgeLimits lowers what one purge record frees ([SlotPurger.oneRecord]): chain
	// pages and space-map pages. Set by tests only.
	purgeLimits atomic.Pointer[[2]int]
}

// step names a point of [DynStore.onStep]; the id it is called with is the node
// or relationship concerned.
type step uint8

const (
	// stepRestore: a slot restore of a rollback, after the undo record was
	// copied out and before the first latch.
	stepRestore step = iota
	// stepPurge: a purge record, after purge chose what to free and before
	// the first latch.
	stepPurge
	// stepRelRun: a read of a relationship's body run, before the copy. The last
	// attempt of [RelStore.Read] holds the relationship page's shared latch.
	stepRelRun
	// stepRelRunCopied: the same read, after the copy.
	stepRelRunCopied
	// stepChain: a read of an overflow chain, before its first page or head
	// run; the id is the chain's owner.
	stepChain
	// stepRetire and stepFree: one record of the first and the last step of a large
	// version's purge (recpurge.go), before its latch; the id is 0.
	stepRetire
	stepFree
)

// at calls the test seam onStep, if set.
func (s *DynStore) at(p step, id uint64) {
	if f := s.onStep.Load(); f != nil {
		(*f)(p, id)
	}
}

// NewDynStore returns the dynamic-run store over cfg. It fails with an error
// wrapping [ErrInvalidConfig] when a field is missing or the allocator does
// not serve props.bin.
func NewDynStore(cfg DynStoreConfig) (*DynStore, error) {
	if cfg.Pager == nil || cfg.Frames == nil || cfg.Arena == nil || cfg.Logger == nil || cfg.Alloc == nil {
		return nil, fmt.Errorf("%w: dynamic store needs a pager, frame table, arena, page logger and allocator", ErrInvalidConfig)
	}
	if cfg.Alloc.Kind() != pagefile.FileKindProps {
		return nil, fmt.Errorf("%w: dynamic store allocator serves %s, not props.bin", ErrInvalidConfig, cfg.Alloc.Kind())
	}
	if cfg.Arena.PageSize() != pagefile.PageSize {
		return nil, fmt.Errorf("%w: arena page size %d is not %d", ErrInvalidConfig, cfg.Arena.PageSize(), pagefile.PageSize)
	}
	s := &DynStore{
		io:     frameIO{pager: cfg.Pager, frames: cfg.Frames, arena: cfg.Arena},
		logger: cfg.Logger,
		alloc:  cfg.Alloc,
	}
	for i := range s.claims {
		s.claims[i].pages = make(map[uint64]uint32)
	}
	s.images.New = func() any { return new([pageWords]uint64) }
	return s, nil
}

// checkRunPage checks that page may be read as a run page: inside props.bin's
// extent and not a reserved position (§1.4 rule 5).
func (s *DynStore) checkRunPage(page uint64) error {
	if page >= s.alloc.Extent() || pagefile.IsReservedPage(pagefile.FileKindProps, page) {
		return dynCorrupt(page, "run reference outside the dynamic pages of props.bin")
	}
	return nil
}

// isRunPage reports whether page may hold runs (see checkRunPage).
func (s *DynStore) isRunPage(page uint64) bool {
	return page < s.alloc.Extent() && !pagefile.IsReservedPage(pagefile.FileKindProps, page)
}

// readRun copies, as one consistent image, the run ref owned by owner of kind
// kind with payloadBytes bytes of payload: the page head into head and the run
// (header and payload words) into dst, which must hold
// (DynRunHeaderBytes+payloadBytes+7)/8 words. It validates the page, the run
// header (owner, kind, payload length, unit count) and the bitmap span, and
// returns the run's unit count. A failed check returns an error wrapping
// [ErrCorrupt]. The page is faulted through ring r when r is not nil
// ([frameIO.copyWordsVia]).
func (s *DynStore) readRun(ctx context.Context, r *pagecache.Ring, ref PagePtr, owner uint64, kind OwnerKind, payloadBytes int,
	head *[dynHeadWords]uint64, dst []uint64,
) (int, error) {
	units, _, err := s.readRunPrefix(ctx, r, ref, owner, kind, payloadBytes, payloadBytes, head, dst)
	return units, err
}

// readRunPrefix is [DynStore.readRun] copying only the first prefixBytes
// bytes of the payload (0 <= prefixBytes <= payloadBytes): dst must hold
// (DynRunHeaderBytes+prefixBytes+7)/8 words. The page, the run header — owner,
// kind and the whole payload length — and the bitmap span are validated as
// readRun validates them; the payload beyond the prefix is neither copied nor
// checked. It is the read of a test that needs one leading section of a body,
// such as a node's labels ([Visibility.NodeLabels]). It also returns the
// section the run was copied in, a failed check included, for
// [frameIO.unchangedSince].
func (s *DynStore) readRunPrefix(ctx context.Context, r *pagecache.Ring, ref PagePtr, owner uint64, kind OwnerKind, payloadBytes, prefixBytes int,
	head *[dynHeadWords]uint64, dst []uint64,
) (int, copySection, error) {
	page, unit, ok := runLocation(ref)
	if !ok {
		return 0, copySection{}, corrupt("run reference malformed")
	}
	if payloadBytes > MaxRunPayloadBytes || unit+RunUnits(payloadBytes) > DynUnitsPerPage {
		return 0, copySection{}, dynCorrupt(page, "run does not fit its page")
	}
	if prefixBytes < 0 || prefixBytes > payloadBytes {
		return 0, copySection{}, fmt.Errorf("%w: run prefix of %d bytes for a payload of %d", ErrInvalidConfig, prefixBytes, payloadBytes)
	}
	n := (DynRunHeaderBytes + prefixBytes + 7) / 8
	if len(dst) < n {
		return 0, copySection{}, fmt.Errorf("%w: run buffer of %d words for %d", ErrInvalidConfig, len(dst), n)
	}
	if err := s.checkRunPage(page); err != nil {
		return 0, copySection{}, err
	}
	sc, err := s.io.copyWordsSection(ctx, r, pagefile.FileKindProps, page, head[:], runWord(unit), dst[:n])
	if err != nil {
		return 0, copySection{}, err
	}
	h, err := checkRunHeader(head, page, unit, dst[0], dst[1])
	if err != nil {
		return 0, sc, err
	}
	if h.owner != owner || h.kind != kind || h.payload != payloadBytes {
		return 0, sc, dynCorrupt(page, "run does not belong to the record that references it")
	}
	return h.units, sc, nil
}

// runGuessWords is what [DynStore.readRunUnsized] copies of a run before it knows
// its length: four units.
const runGuessWords = 4 * dynUnitWords

// readRunUnsized is [DynStore.readRun] for a caller that does not know the
// payload length: it copies the page head and the first runGuessWords words of
// the run, whose header gives the length, and the words after them, if any, as
// a further piece of the same section ([frameIO.copyMore]). Only when the page
// has changed in between, or was copied under the shared latch, does it copy the
// run again in a section of its own. dst must hold maxRunWords words. It returns
// the run header, whose payload is the length, and the section the run was copied
// in, a failed check included.
func (s *DynStore) readRunUnsized(ctx context.Context, r *pagecache.Ring, ref PagePtr, owner uint64, kind OwnerKind,
	head *[dynHeadWords]uint64, dst *[maxRunWords]uint64,
) (runHeader, copySection, error) {
	page, unit, ok := runLocation(ref)
	if !ok {
		return runHeader{}, copySection{}, corrupt("run reference malformed")
	}
	if err := s.checkRunPage(page); err != nil {
		return runHeader{}, copySection{}, err
	}
	first := runWord(unit)
	guess := min(runGuessWords, pageWords-first)
	sc, err := s.io.copyWordsSection(ctx, r, pagefile.FileKindProps, page, head[:], first, dst[:guess])
	if err != nil {
		return runHeader{}, copySection{}, err
	}
	h, err := checkRunHeader(head, page, unit, dst[0], dst[1])
	if err != nil {
		return runHeader{}, sc, err
	}
	if h.owner != owner || h.kind != kind {
		return runHeader{}, sc, dynCorrupt(page, "run does not belong to the record that references it")
	}
	// The header check bounds the payload by MaxRunPayloadBytes and by the page.
	if n := (DynRunHeaderBytes + h.payload + 7) / 8; n > guess && !s.io.copyMore(sc, first+guess, dst[guess:n]) {
		h.units, sc, err = s.readRunPrefix(ctx, r, ref, owner, kind, h.payload, h.payload, head, dst[:])
	}
	return h, sc, err
}

// checkRun validates the page head and the run header at unit of page and
// returns both decoded.
func checkRun(head *[dynHeadWords]uint64, page uint64, unit int, w0, w1 uint64) (dynHead, runHeader, error) {
	h, err := checkRunHeader(head, page, unit, w0, w1)
	if err != nil {
		return dynHead{}, runHeader{}, err
	}
	return dynHead{hdr: pagefile.HeaderFromWords([4]uint64(head[:4])), bm: dynBitmap(head[dynBitmapWord:])}, h, nil
}

// checkRunHeader is [checkRun] returning only the run header: the page head
// is validated in place ([checkDynHead]), then the run header, then its unit
// span in the bitmap, in that order. A run read that discards the decoded
// head calls it and copies no head out (task 3604).
func checkRunHeader(head *[dynHeadWords]uint64, page uint64, unit int, w0, w1 uint64) (runHeader, error) {
	if err := checkDynHead(head, page); err != nil {
		return runHeader{}, err
	}
	h, err := decodeRunHeader(w0, w1, unit)
	if err != nil {
		return runHeader{}, err
	}
	if !(*dynBitmap)(head[dynBitmapWord:]).spanIs(unit, h.units, true) {
		return runHeader{}, dynCorrupt(page, "run units not marked used")
	}
	return h, nil
}

// runSpace is the place chosen for a new run, holding no latch: an existing
// page and its first free unit, or a fresh page to allocate in the write.
type runSpace struct {
	page     uint64
	mapPage  uint64
	first    int
	units    int
	stream   uint32
	fresh    bool
	pin      heldPin
	mapPin   heldPin
	reserved bool
}

// reserve chooses the place of a new run of units units for undo stream
// stream (§15.1: before the data latch, holding nothing): the stream's home
// page, an adopted OPEN page, or a fresh page. It makes the page and its
// SPACE_MAP page resident and pins them (best effort).
func (s *DynStore) reserve(ctx context.Context, stream uint32, units int, sp *runSpace) error {
	if stream >= pagefile.MaxUndoStreams {
		return fmt.Errorf("%w: undo stream %d", ErrInvalidConfig, stream)
	}
	if units < 1 || units > DynUnitsPerPage {
		return fmt.Errorf("%w: run of %d units", ErrInvalidNode, units)
	}
	s.unreserve(sp)
	sp.stream, sp.units, sp.reserved = stream, units, true
	if home := s.homes[stream].Load(); home != 0 {
		ok, err := s.probe(ctx, home, sp)
		if err != nil || ok {
			return err
		}
	}
	ok, err := s.adopt(ctx, sp)
	if err != nil || ok {
		return err
	}
	sp.fresh, sp.page, sp.first = true, 0, 0
	return nil
}

// unreserve drops the pins of a reservation.
func (s *DynStore) unreserve(sp *runSpace) {
	sp.pin.release(&s.io)
	sp.mapPin.release(&s.io)
	*sp = runSpace{}
}

// probe checks whether page can take sp.units contiguous free units and, when
// it can, makes it the place of sp. A page that is no longer a dynamic page is
// not an error: it is simply not a candidate.
func (s *DynStore) probe(ctx context.Context, page uint64, sp *runSpace) (bool, error) {
	if !s.isRunPage(page) {
		return false, nil
	}
	var head [dynHeadWords]uint64
	if err := s.io.copyWords(ctx, pagefile.FileKindProps, page, head[:], 0, nil); err != nil {
		return false, err
	}
	dh, err := decodeDynHead(&head, page, false)
	if err != nil {
		return false, nil //nolint:nilerr // a retired or reused page is not a candidate, not corruption
	}
	first, ok := dh.bm.findSpan(sp.units)
	if !ok {
		return false, nil
	}
	_, mapPage, _, ok := pagefile.SpaceMapLocate(pagefile.FileKindProps, page)
	if !ok {
		return false, nil
	}
	f, held, err := s.io.pin(ctx, pagefile.FileKindProps, page)
	if err != nil {
		return false, err
	}
	sp.pin = heldPin{frame: f, held: held}
	mf, mheld, err := s.io.pin(ctx, pagefile.FileKindProps, mapPage)
	if err != nil {
		sp.pin.release(&s.io)
		return false, err
	}
	sp.mapPin = heldPin{frame: mf, held: mheld}
	sp.page, sp.mapPage, sp.first = page, mapPage, first
	return true, nil
}

// adopt scans one SPACE_MAP page, from the rotating cursor, for an OPEN page
// that no other stream holds and that can take sp.units units, and makes it
// sp.stream's home. It reads at most one map page and probes at most
// maxAdoptProbes pages.
func (s *DynStore) adopt(ctx context.Context, sp *runSpace) (bool, error) {
	ext := s.alloc.Extent()
	if ext == 0 {
		return false, nil
	}
	start := s.scan.Load() % ext
	g := start / pagefile.SpaceMapGroupPages
	base := g * pagefile.SpaceMapGroupPages
	next := base + pagefile.SpaceMapGroupPages
	if g >= s.alloc.MapGroups() {
		// The group has no space map yet: nothing to adopt.
		s.scan.Store(next)
		return false, nil
	}
	mapPage := pagefile.SpaceMapPageOf(g)
	img, _ := s.images.Get().(*[pageWords]uint64)
	if img == nil {
		img = new([pageWords]uint64)
	}
	defer s.images.Put(img)
	if err := s.io.pager.ReadPage(ctx, pagefile.FileKindProps, mapPage, img); err != nil {
		return false, err
	}
	if t := pagefile.HeaderFromWords([4]uint64(img[:4])).Type; t != pagefile.PageTypeSpaceMap {
		return false, dynCorrupt(mapPage, "space-map page has another page type")
	}
	limit := min(pagefile.SpaceMapGroupPages, ext-base)
	probes := 0
	for i := uint32(start - base); uint64(i) < limit; { //nolint:gosec // G115: start-base < G
		word, shift, ok := pagefile.SpaceMapField(i)
		if !ok {
			break
		}
		w := img[word] >> shift
		open := (w >> 1) & ^w & 0x5555555555555555 // bit 2j set iff field i+j is OPEN
		if open == 0 {
			i += 32 - uint32(shift/2) //nolint:gosec // G115: shift < 64
			continue
		}
		j := uint32(bits.TrailingZeros64(open) / 2) //nolint:gosec // G115: < 32
		i += j
		page := base + uint64(i)
		i++
		if page >= ext || pagefile.IsReservedPage(pagefile.FileKindProps, page) || !s.claim(page, sp.stream) {
			continue
		}
		ok, err := s.probe(ctx, page, sp)
		if err != nil {
			s.unclaim(page, sp.stream)
			return false, err
		}
		if ok {
			s.setHome(sp.stream, page)
			s.scan.Store(page + 1)
			return true, nil
		}
		s.unclaim(page, sp.stream)
		probes++
		if probes >= maxAdoptProbes {
			s.scan.Store(page + 1)
			return false, nil
		}
	}
	s.scan.Store(next)
	return false, nil
}

// claim records page as stream's home candidate; false when another stream
// holds it.
func (s *DynStore) claim(page uint64, stream uint32) bool {
	sh := &s.claims[page%claimShards]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if owner, ok := sh.pages[page]; ok {
		return owner == stream
	}
	sh.pages[page] = stream
	return true
}

// unclaim drops stream's claim on page, if it holds one.
func (s *DynStore) unclaim(page uint64, stream uint32) {
	sh := &s.claims[page%claimShards]
	sh.mu.Lock()
	if owner, ok := sh.pages[page]; ok && owner == stream {
		delete(sh.pages, page)
	}
	sh.mu.Unlock()
}

// setHome makes page stream's home, releasing the previous home's claim.
func (s *DynStore) setHome(stream uint32, page uint64) {
	if old := s.homes[stream].Swap(page); old != 0 && old != page {
		s.unclaim(old, stream)
	}
}

// adoptFresh makes a freshly allocated page stream's home.
func (s *DynStore) adoptFresh(stream uint32, page uint64) {
	s.claim(page, stream)
	s.setHome(stream, page)
}

// latchPlace takes the exclusive latch of an existing page reserved in sp
// and checks, under it, that the page is still a dynamic page whose reserved
// units are free. It returns the frame and the decoded head; errSpaceLost when
// the place was taken (the latch is then released).
func (s *DynStore) latchPlace(ctx context.Context, sp *runSpace) (uint32, dynHead, error) {
	f, err := s.io.latchX(ctx, pagefile.FileKindProps, sp.page)
	if err != nil {
		return pagecache.UnmappedFrame, dynHead{}, err
	}
	ok := false
	defer func() {
		if !ok {
			s.io.frames.ExclusiveRelease(f)
		}
	}()
	var head [dynHeadWords]uint64
	s.io.arena.CopyWords(f, 0, head[:])
	dh, err := decodeDynHead(&head, sp.page, false)
	if err != nil || !dh.bm.spanIs(sp.first, sp.units, false) {
		return pagecache.UnmappedFrame, dynHead{}, errSpaceLost
	}
	ok = true
	return f, dh, nil
}

// latchRun takes the exclusive latch of the page of run ref, owned by owner
// of kind kind, and checks the run under it. It returns the frame, the page
// head and the run header.
func (s *DynStore) latchRun(ctx context.Context, ref PagePtr, owner uint64, kind OwnerKind) (uint32, dynHead, runHeader, error) {
	page, unit, ok := runLocation(ref)
	if !ok {
		return pagecache.UnmappedFrame, dynHead{}, runHeader{}, corrupt("run reference malformed")
	}
	if err := s.checkRunPage(page); err != nil {
		return pagecache.UnmappedFrame, dynHead{}, runHeader{}, err
	}
	f, err := s.io.latchX(ctx, pagefile.FileKindProps, page)
	if err != nil {
		return pagecache.UnmappedFrame, dynHead{}, runHeader{}, err
	}
	held := false
	defer func() {
		if !held {
			s.io.frames.ExclusiveRelease(f)
		}
	}()
	var head [dynHeadWords]uint64
	var rw [2]uint64
	s.io.arena.CopyWords(f, 0, head[:])
	s.io.arena.CopyWords(f, runWord(unit), rw[:])
	dh, h, err := checkRun(&head, page, unit, rw[0], rw[1])
	if err == nil && (h.owner != owner || h.kind != kind) {
		err = dynCorrupt(page, "run does not belong to the record that references it")
	}
	if err != nil {
		return pagecache.UnmappedFrame, dynHead{}, runHeader{}, err
	}
	held = true
	return f, dh, h, nil
}

// runScratch is the working memory of one run write: the run bytes a PUT op
// carries and their word form.
type runScratch struct {
	bytes []byte
	words [maxRunWords]uint64
}

// storeRun encodes run h with payload at unit of frame f with atomic word
// stores and appends its PUT op.
func (s *DynStore) storeRun(f uint32, unit int, h runHeader, payload []byte, sc *runScratch, ops *wal.OpBuffer) int {
	sc.bytes = appendRunBytes(sc.bytes[:0], h, payload)
	n := len(sc.bytes) / 8
	bytesToWords(sc.words[:n], sc.bytes)
	s.io.arena.StoreWords(f, runWord(unit), sc.words[:n])
	ops.Put(uint16(runWord(unit)*8), sc.bytes) //nolint:gosec // G115: run offset < PageSize
	return len(sc.bytes)
}

// storeChangedRun is storeRun for a run that is there already: it stores and logs only the words that
// differ from those in the frame, one PUT for each stretch of them (rmp #4177). Redo applies a record
// only to a page in the state the record met, as every op of a page needs, so the words left out
// are there already. A PUT has 5 bytes before its data, fewer than a word, so the ops
// are never larger than one PUT of the whole run.
func (s *DynStore) storeChangedRun(f uint32, unit int, h runHeader, payload []byte, sc *runScratch, ops *wal.OpBuffer) int {
	sc.bytes = appendRunBytes(sc.bytes[:0], h, payload)
	n, first := len(sc.bytes)/8, runWord(unit)
	bytesToWords(sc.words[:n], sc.bytes)
	now := s.io.arena.Words(f)[first : first+n]
	for i := 0; i < n; i++ {
		from := i
		for i < n && atomic.LoadUint64(&now[i]) != sc.words[i] {
			i++
		}
		if i > from {
			s.io.arena.StoreWords(f, first+from, sc.words[from:i])
			ops.Put(uint16((first+from)*8), sc.bytes[8*from:8*i]) //nolint:gosec // G115: run offset < PageSize
		}
	}
	return len(sc.bytes)
}

// applyNewRun writes a new run of payload for owner at the reserved units
// of frame f (exclusive latch held; dh is its head as latched), initialising a
// fresh page first, and appends the redo ops: INIT (fresh page), UNITS_SET,
// PUT, HDR. The caller has called BeginChange on f. It returns the run's
// dynRef and the page's free-unit count after the change.
func (s *DynStore) applyNewRun(f uint32, page uint64, dh *dynHead, fresh bool, first int, owner uint64, kind OwnerKind,
	payload []byte, sc *runScratch, ops *wal.OpBuffer,
) (PagePtr, int) {
	units := RunUnits(len(payload))
	if fresh {
		hw := dynHeaderWords()
		s.io.arena.StoreWords(f, 1, hw[1:])
		ops.Init(uint8(pagefile.PageTypeDynamic), 0, nil)
		dh.hdr = pagefile.HeaderFromWords(hw)
		dh.bm = dynBitmap{}
	}
	dh.bm.set(first, units, true)
	s.io.arena.StoreWords(f, dynBitmapWord, dh.bm[:])
	ops.UnitsSet(uint16(first), uint16(units), 1) //nolint:gosec // G115: first, units <= 255
	s.storeRun(f, first, runHeader{owner: owner, units: units, payload: len(payload), kind: kind}, payload, sc, ops)
	dh.hdr.ItemCount++
	s.storeItemCount(f, int(dh.hdr.ItemCount), ops)
	return makeRunRef(page, first), dh.bm.freeUnits()
}

// storeItemCount sets the page's itemCount and appends its HDR op.
func (s *DynStore) storeItemCount(f uint32, n int, ops *wal.OpBuffer) {
	w := s.io.arena.Words(f)
	atomic.StoreUint64(&w[3], withItemCount(atomic.LoadUint64(&w[3]), n))
	ops.Hdr(0, 0, uint16(n)) //nolint:gosec // G115: n <= 255
}

// applyRewrite rewrites run ref (header h, exclusive latch on f held) in
// place with payload, which fits its units (§10.1: a shrinking run keeps its
// units, which its rollback may need), zeroes the stale tail of the old
// payload, and appends the redo ops (PUT, ZERO).
func (s *DynStore) applyRewrite(f uint32, unit int, h runHeader, payload []byte, sc *runScratch, ops *wal.OpBuffer) {
	oldEnd := pad8(DynRunHeaderBytes + h.payload)
	h.payload = len(payload)
	newEnd := s.storeChangedRun(f, unit, h, payload, sc, ops)
	if oldEnd > newEnd {
		zero := sc.words[:(oldEnd-newEnd)/8]
		clear(zero)
		s.io.arena.StoreWords(f, runWord(unit)+newEnd/8, zero)
		ops.Zero(uint16(runWord(unit)*8+newEnd), uint16(oldEnd-newEnd)) //nolint:gosec // G115: inside the page
	}
}

// FreeRun frees the run ref owned by owner of kind kind on the dynamic page
// held exclusively in frame f: it zeroes the run's units, clears their bitmap
// bits and decrements itemCount, and appends the redo ops (ZERO, UNITS_SET,
// HDR) to ops. The caller — rollback of a NEW_RUN write, or purge of a moved
// or deleted body — latched the page after the owning record's page (§15.1),
// called BeginChange on f, and logs ops in its CLR or PURGE record together
// with [DynStore.SetSpaceClass] when the class changes. It returns the page's
// free-unit count after the change; a run that does not match fails with an
// error wrapping [ErrCorrupt] and changes nothing.
func (s *DynStore) FreeRun(f uint32, ref PagePtr, owner uint64, kind OwnerKind, ops *wal.OpBuffer) (int, error) {
	page, unit, ok := runLocation(ref)
	if !ok {
		return 0, corrupt("run reference malformed")
	}
	if s.io.frames.Binding(f) != pagecache.MakeBinding(uint8(pagefile.FileKindProps), page) {
		return 0, fmt.Errorf("%w: frame %d does not hold props.bin page %d", ErrInvalidConfig, f, page)
	}
	var head [dynHeadWords]uint64
	var rw [2]uint64
	s.io.arena.CopyWords(f, 0, head[:])
	s.io.arena.CopyWords(f, runWord(unit), rw[:])
	dh, h, err := checkRun(&head, page, unit, rw[0], rw[1])
	if err != nil {
		return 0, err
	}
	if h.owner != owner || h.kind != kind {
		return 0, dynCorrupt(page, "run does not belong to the record that frees it")
	}
	if dh.hdr.ItemCount == 0 {
		return 0, dynCorrupt(page, "dynamic page itemCount 0 with a run")
	}
	var zero [dynUnitWords]uint64
	for u := unit; u < unit+h.units; u++ {
		s.io.arena.StoreWords(f, runWord(u), zero[:])
	}
	ops.Zero(uint16(runWord(unit)*8), uint16(h.units*DynUnitBytes)) //nolint:gosec // G115: inside the page
	dh.bm.set(unit, h.units, false)
	s.io.arena.StoreWords(f, dynBitmapWord, dh.bm[:])
	ops.UnitsSet(uint16(unit), uint16(h.units), 0) //nolint:gosec // G115: <= 255
	s.storeItemCount(f, int(dh.hdr.ItemCount)-1, ops)
	return dh.bm.freeUnits(), nil
}

// SpaceClass returns the space-map class of a dynamic page with free free
// units (§10.2).
func SpaceClass(free int) pagefile.SpaceCode {
	if free >= DynOpenMinFreeUnits {
		return pagefile.SpaceOpen
	}
	return pagefile.SpaceAllocated
}

// classOf returns the space-map code of page, read with one atomic load from
// its resident SPACE_MAP frame (faulting it when it was evicted), as a hint:
// [DynStore.SetSpaceClass] re-reads it under the map page's latch.
func (s *DynStore) classOf(ctx context.Context, page uint64) (pagefile.SpaceCode, error) {
	_, mapPage, idx, ok := pagefile.SpaceMapLocate(pagefile.FileKindProps, page)
	if !ok {
		return 0, dynCorrupt(page, "page outside the space map")
	}
	word, shift, ok := pagefile.SpaceMapField(idx)
	if !ok {
		return 0, dynCorrupt(page, "space-map field out of range")
	}
	var w [1]uint64
	if err := s.io.copyWords(ctx, pagefile.FileKindProps, mapPage, nil, word, w[:]); err != nil {
		return 0, err
	}
	return pagefile.SpaceCodeAt(w[0], shift), nil
}

// SetSpaceClass sets the space-map class of dynamic page page to want under
// the SPACE_MAP page's exclusive latch, which it takes (latch order §15.1:
// after the data, dynamic and undo pages). fresh states that the page is being
// allocated in this record: its field must then be FREE; otherwise it must be
// OPEN or ALLOCATED, and FREE is corruption. When the field already holds want
// it releases the latch and returns changed = false. Otherwise it calls
// BeginChange on the map frame, stores the code,
// appends MAP_SET to ops, and returns the map frame with its latch held: the
// caller adds it to its WAL record and releases it after logging.
func (s *DynStore) SetSpaceClass(ctx context.Context, page uint64, want pagefile.SpaceCode, fresh bool, ops *wal.OpBuffer) (uint32, bool, error) {
	g, mapPage, idx, ok := pagefile.SpaceMapLocate(pagefile.FileKindProps, page)
	if !ok {
		return pagecache.UnmappedFrame, false, dynCorrupt(page, "page outside the space map")
	}
	word, shift, ok := pagefile.SpaceMapField(idx)
	if !ok {
		return pagecache.UnmappedFrame, false, dynCorrupt(page, "space-map field out of range")
	}
	mf, err := s.io.latchX(ctx, pagefile.FileKindProps, mapPage)
	if err != nil {
		return pagecache.UnmappedFrame, false, err
	}
	held := false
	defer func() {
		if !held {
			s.io.frames.ExclusiveRelease(mf)
		}
	}()
	mw := s.io.arena.Words(mf)
	if err := checkMapPage(mw, pagefile.FileKindProps, mapPage, g); err != nil {
		s.io.frames.ExclusiveRelease(mf)
		return pagecache.UnmappedFrame, false, err
	}
	cur := pagefile.SpaceCodeAt(atomic.LoadUint64(&mw[word]), shift)
	switch {
	case fresh && cur != pagefile.SpaceFree:
		return pagecache.UnmappedFrame, false, dynCorrupt(mapPage, "allocated dynamic page is not FREE in the space map")
	case !fresh && cur == pagefile.SpaceFree:
		return pagecache.UnmappedFrame, false, dynCorrupt(mapPage, "dynamic page with runs is FREE in the space map")
	case cur == want:
		return pagecache.UnmappedFrame, false, nil
	}
	s.logger.BeginChange(mf)
	atomic.StoreUint64(&mw[word], pagefile.WithSpaceCode(atomic.LoadUint64(&mw[word]), shift, want))
	ops.MapSet(idx, uint8(want))
	held = true
	return mf, true, nil
}
