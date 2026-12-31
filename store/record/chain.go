package record

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Overflow chain page layout (§10.3).
const (
	// chainNextOff is the offset of nextPage (0 = last page).
	chainNextOff = 32
	// chainTotalOff is the offset of totalBytes (first page only).
	chainTotalOff = 40
	// ChainHeaderBytes is the chain page header: common header, nextPage,
	// totalBytes.
	ChainHeaderBytes = 48
	// ChainPayloadBytes is the payload capacity of one chain page (§2.2).
	ChainPayloadBytes = pagefile.PageSize - ChainHeaderBytes
	// pageWords is the number of 8-byte words of a page.
	pageWords = pagefile.PageSize / 8
	// MaxChainHeadBytes is the longest head of a packed chain (§10.5): a run
	// payload less the 8-byte nextPage that precedes the head bytes.
	MaxChainHeadBytes = MaxRunPayloadBytes - 8
	// MaxPackedChains bounds the packed chains one record version references
	// (§10.5): purge frees their head runs with the record's body runs in one
	// PURGE REMOVE record, whose blocks are bounded by the WAL (255). A writer
	// that reaches the bound writes whole-page chains.
	MaxPackedChains = 16
)

// ChainPages returns the number of pages a whole-page chain of total bytes
// occupies.
func ChainPages(total uint64) uint64 {
	return (total + ChainPayloadBytes - 1) / ChainPayloadBytes
}

// PackedHeadBytes returns the head length of a packed chain of total bytes —
// the bytes that do not fill a whole chain page — and whether total can be
// packed: the head is not empty and fits a run with its nextPage (§10.5).
// The head is the first bytes of the chain; the whole pages hold the rest.
func PackedHeadBytes(total uint64) (int, bool) {
	r := total % ChainPayloadBytes
	return int(r), r > 0 && r <= MaxChainHeadBytes
}

// ChainUndo records, in the writing transaction's undo stream, the allocation
// of each chain page (CHAINALLOC, §13.3), so rollback — at runtime or of a
// crash loser — frees it. The transaction write path implements it over the
// undo store; the record layer does not import that store.
//
// [ChainStore.WriteChain] calls it once per chain page, in this order:
//
//  1. PrepareChainAlloc, holding no latch: ensure the stream's undo tail page
//     can take one CHAINALLOC record (opening a new undo page when needed),
//     honouring ctx (§15.1);
//  2. AppendChainAlloc, holding the chain page's exclusive latch: latch the
//     undo tail page exclusively (latch order §15.1: data page, then undo
//     tail, then space map), call [pagecache.PageLogger.BeginChange] on its
//     frame and append CHAINALLOC{firstPage: PagePtr(page, 0), pageCount: 1}
//     in memory (undo.Tx.PrepareChainAlloc then undo.Tx.ApplyPrepared). On
//     error nothing has changed and no latch is held;
//  3. after the chain store latched the space-map page, exactly one of:
//     LogChainAlloc logs one record of type typ with main data main whose
//     blocks are data (the chain page's INIT and the MAP_SET) followed by the
//     undo tail's APPEND, with the WAL credits c, under the active-transaction
//     table's latch protocol, and releases the tail latch
//     (undo.Tx.LogApplied); AbandonChainAlloc, when the record cannot be
//     logged, fail-stops with cause and releases the tail latch
//     (undo.Tx.Finish).
//
// The head run of a packed chain (§10.5) follows the same protocol with
// AppendRunAlloc, holding the dynamic page's exclusive latch, which appends
// CHAINALLOC{firstPage: the run's dynRef, pageCount: 1}.
//
// An implementation is owned by the transaction that writes the chain; it is
// not required to be safe for concurrent use.
type ChainUndo interface {
	PrepareChainAlloc(ctx context.Context) error
	AppendChainAlloc(ctx context.Context, page uint64) error
	AppendRunAlloc(ctx context.Context, run uint64) error
	LogChainAlloc(c *wal.Credits, typ wal.RecordType, main []byte, data []pagecache.PageChange) error
	AbandonChainAlloc(cause error) error
}

// ChainWrite names the transaction and the record a chain is written for.
//
// ChainWrite is a plain value; it is not safe for concurrent mutation.
type ChainWrite struct {
	// Undo records each page allocation in the transaction's undo stream.
	Undo ChainUndo
	// TxID is the writing transaction's txid (§7.3); never 0.
	TxID uint64
	// Owner is the id of the record the chain belongs to; it is stored in
	// every chain page header and checked by every read.
	Owner uint64
	// Hint selects the space-map group the allocator prefers, normally the
	// transaction's undo stream id (3390 C16). With Pack it must be the
	// writer's undo stream id: the head run goes to that stream's home page
	// (§15.1), which only that stream allocates in.
	Hint uint32
	// Pack asks for a packed chain (§10.5) when the store packs chains and
	// the length leaves a head that fits a run; the caller keeps each record
	// version within [MaxPackedChains] packed chains.
	Pack bool
}

// ChainStoreConfig configures [NewChainStore]. Every field is required except
// Dyn and Pack.
//
// A ChainStoreConfig is a plain value; NewChainStore keeps the pointers, not
// the struct.
type ChainStoreConfig struct {
	// Pager makes props.bin pages resident and reads consistent images.
	Pager *pagecache.Pager
	// Frames is the frame table the pager latches.
	Frames *pagecache.FrameTable
	// Arena is the frame memory.
	Arena *pagecache.Arena
	// Logger appends the WAL record of each chain page.
	Logger *pagecache.PageLogger
	// Alloc is the page allocator of props.bin.
	Alloc *pagefile.Allocator
	// WAL is the paged write-ahead log Logger appends to: each chain page's
	// record takes its credits from it before any latch (§15.1, 3390 C8).
	WAL *wal.Writer
	// Dyn is the dynamic-run store of props.bin; it reads, writes, rolls back
	// and walks the head runs of packed chains (§10.5). Without it a packed
	// chain fails with an error wrapping [ErrInvalidConfig].
	Dyn *DynStore
	// Pack enables packed chains for writes that ask for them
	// ([ChainWrite.Pack]): the store's format is 1.1
	// or later. It requires Dyn.
	Pack bool
}

// ChainStore writes, reads and walks the overflow chains of props.bin
// (§10.3). A chain is written once, last page first, every page initialised
// with its final content in its own WAL record, and never modified; it is
// freed by purge or rollback, which enumerate its pages with WalkChain.
//
// ChainStore is safe for concurrent use by any number of goroutines. It holds
// no lock: each call latches the pages it touches under the protocol of
// docs/storage-format-v1.md §15.1, and its per-call scratch buffers come from
// a sync.Pool.
type ChainStore struct {
	pager  *pagecache.Pager
	frames *pagecache.FrameTable
	arena  *pagecache.Arena
	logger *pagecache.PageLogger
	alloc  *pagefile.Allocator
	wal    *wal.Writer
	dyn    *DynStore // nil: packed chains refused
	pack   bool      // new chains may be packed (format 1.1)
	pool   sync.Pool
}

// chainScratch is the per-call working memory of a ChainStore: one page image
// in byte and word form, one run, and the buffers of one WAL record.
type chainScratch struct {
	credits wal.Credits // the current page record's WAL credits
	log     pagecache.LogBuffer
	main    []byte
	head    []byte // a packed chain's head run payload
	changes [3]pagecache.PageChange
	ops     [2]wal.OpBuffer
	space   runSpace
	run     runScratch
	words   [pageWords]uint64
	page    [pagefile.PageSize]byte
}

// NewChainStore returns the chain store over cfg. It fails with an error
// wrapping [ErrInvalidConfig] when a field is missing or the allocator does
// not serve props.bin.
func NewChainStore(cfg ChainStoreConfig) (*ChainStore, error) {
	if cfg.Pager == nil || cfg.Frames == nil || cfg.Arena == nil || cfg.Logger == nil || cfg.Alloc == nil || cfg.WAL == nil {
		return nil, fmt.Errorf("%w: chain store needs a pager, frame table, arena, page logger, allocator and WAL", ErrInvalidConfig)
	}
	if cfg.Alloc.Kind() != pagefile.FileKindProps {
		return nil, fmt.Errorf("%w: chain store allocator serves %s, not props.bin", ErrInvalidConfig, cfg.Alloc.Kind())
	}
	if cfg.Arena.PageSize() != pagefile.PageSize {
		return nil, fmt.Errorf("%w: arena page size %d is not %d", ErrInvalidConfig, cfg.Arena.PageSize(), pagefile.PageSize)
	}
	if cfg.Pack && cfg.Dyn == nil {
		return nil, fmt.Errorf("%w: packed chains need the dynamic-run store", ErrInvalidConfig)
	}
	s := &ChainStore{pager: cfg.Pager, frames: cfg.Frames, arena: cfg.Arena, logger: cfg.Logger, alloc: cfg.Alloc, wal: cfg.WAL, dyn: cfg.Dyn, pack: cfg.Pack}
	s.pool.New = func() any { return new(chainScratch) }
	return s, nil
}

// scratch takes a scratch buffer from the pool.
func (s *ChainStore) scratch() *chainScratch {
	sc, ok := s.pool.Get().(*chainScratch)
	if !ok {
		sc = new(chainScratch)
	}
	return sc
}

// WriteChain writes data (1 to [MaxValueBytes] bytes) as a new chain owned by
// w.Owner and returns its reference. Pages are written from the last to the
// first, so each is initialised once with its final nextPage; each page is one
// SYS OVF_WRITE record (§14.5) carrying the page's INIT, the CHAINALLOC undo
// append of w.Undo and the space-map MAP_SET, which makes allocation, content
// and undo atomic.
//
// With w.Pack, in a store that packs chains, a length whose remainder modulo
// [ChainPayloadBytes] is 1 to [MaxChainHeadBytes] bytes is written as a
// packed chain (§10.5): the whole pages of the tail first, then the head run
// in a dynamic page of w.Hint's home, in one SYS OVF_WRITE record with its
// CHAINALLOC (the run's dynRef) and space-class change. The reference then
// names the run.
//
// On error the pages and runs already written stay allocated and are freed by
// the rollback of w.TxID through their CHAINALLOC records. An error returned
// after a change was applied but not logged (a WAL failure, or a space-map
// field that is not FREE) is fail-stop, as [pagecache.PageLogger.Log] states.
func (s *ChainStore) WriteChain(ctx context.Context, w ChainWrite, data []byte) (ChainRef, error) {
	if w.TxID == 0 || w.Undo == nil {
		return ChainRef{}, fmt.Errorf("%w: a chain is written by a transaction with an undo stream", ErrInvalidConfig)
	}
	total := uint64(len(data))
	if total == 0 || total > MaxValueBytes {
		return ChainRef{}, invalid("chain length out of range")
	}
	sc := s.scratch()
	defer s.pool.Put(sc)

	// Once a page's undo append is applied its record must complete, so the
	// waits after it ignore cancellation (they are short: the space-map
	// page's latch is held only for one bit change).
	nc := context.WithoutCancel(ctx)
	head, packed := 0, false
	if w.Pack && s.pack {
		head, packed = PackedHeadBytes(total)
	}
	if !packed {
		first, err := s.writePages(ctx, nc, sc, &w, data)
		if err != nil {
			return ChainRef{}, err
		}
		return s.pageRef(first, total)
	}
	var next uint64
	if int(total) > head {
		var err error
		if next, err = s.writePages(ctx, nc, sc, &w, data[head:]); err != nil {
			return ChainRef{}, err
		}
	}
	sc.head = binary.LittleEndian.AppendUint64(sc.head[:0], next)
	sc.head = append(sc.head, data[:head]...)
	ref, err := s.writeHead(ctx, nc, sc, &w)
	if err != nil {
		return ChainRef{}, err
	}
	return ChainRef{Ptr: ref, Total: total}, nil
}

// pageRef returns the reference of the whole-page chain of total bytes whose
// first page is first.
func (s *ChainStore) pageRef(first, total uint64) (ChainRef, error) {
	ptr, ok := MakePagePtr(first, 0)
	if !ok {
		return ChainRef{}, chainCorrupt(first, "allocated page exceeds the PagePtr range")
	}
	return ChainRef{Ptr: ptr, Total: total}, nil
}

// writePages writes data as a whole-page chain, last page first, and returns
// its first page.
func (s *ChainStore) writePages(ctx, nc context.Context, sc *chainScratch, w *ChainWrite, data []byte) (uint64, error) {
	total := uint64(len(data))
	n := ChainPages(total)
	var next uint64
	for i := n; i > 0; i-- {
		start := (i - 1) * ChainPayloadBytes
		end := min(start+ChainPayloadBytes, total)
		var pageTotal uint64
		if i == 1 {
			pageTotal = total
		}
		payload := data[start:end]
		if err := w.Undo.PrepareChainAlloc(ctx); err != nil {
			return 0, err
		}
		// The page record's WAL credits, taken holding no latch and no
		// other credits, before the allocation (§15.1, 3390 C8; FINDING
		// 4653 on task 3436).
		if err := s.wal.AcquireCredits(ctx, &sc.credits, chainRecordCredits); err != nil {
			return 0, fmt.Errorf("record: chain page record credits: %w", err)
		}
		page, err := s.alloc.Alloc(ctx, w.Hint, func(a pagefile.Allocation) error {
			return s.writePage(ctx, nc, sc, w, a, next, pageTotal, payload)
		})
		s.wal.ReleaseCredits(&sc.credits)
		if err != nil {
			return 0, err
		}
		next = page
	}
	return next, nil
}

// writeHead writes sc.head — nextPage and the head bytes — as the head run of
// a packed chain owned by w.Owner (§10.5) and returns its dynRef. The run goes
// to the home page of undo stream w.Hint, an adopted OPEN page, or a fresh
// page, chosen holding no latch as a record body's run is
// ([DynStore.reserve]); a place lost before the latch is chosen again.
func (s *ChainStore) writeHead(ctx, nc context.Context, sc *chainScratch, w *ChainWrite) (PagePtr, error) {
	if err := w.Undo.PrepareChainAlloc(ctx); err != nil {
		return 0, err
	}
	if err := s.wal.AcquireCredits(ctx, &sc.credits, chainRecordCredits); err != nil {
		return 0, fmt.Errorf("record: chain head record credits: %w", err)
	}
	defer s.wal.ReleaseCredits(&sc.credits)
	sp := &sc.space
	defer s.dyn.unreserve(sp)
	stream := w.Hint
	for {
		if err := s.dyn.reserve(ctx, stream, RunUnits(len(sc.head)), sp); err != nil {
			return 0, err
		}
		var ref PagePtr
		var err error
		if sp.fresh {
			var page uint64
			page, err = s.alloc.Alloc(ctx, stream, func(a pagefile.Allocation) error {
				pin, err := s.pinMap(ctx, a.MapPage)
				if err != nil {
					return err
				}
				defer s.unpinMap(pin)
				sp.page, sp.mapPage, sp.first = a.Page, a.MapPage, 0
				var lerr error
				ref, lerr = s.writeHeadLatched(ctx, nc, sc, w, true)
				return lerr
			})
			if err == nil {
				s.dyn.adoptFresh(stream, page)
			}
		} else {
			ref, err = s.writeHeadLatched(ctx, nc, sc, w, false)
		}
		if errors.Is(err, errSpaceLost) {
			continue
		}
		return ref, err
	}
}

// writeHeadLatched writes the head run at the place reserved in sc.space:
// it latches the dynamic page (binding a fresh one), appends the CHAINALLOC
// of the run under that latch, sets the page's space class when it changes,
// stores the run and logs one SYS OVF_WRITE record (§15.1 order: dynamic
// page, undo tail, space map).
func (s *ChainStore) writeHeadLatched(ctx, nc context.Context, sc *chainScratch, w *ChainWrite, fresh bool) (PagePtr, error) {
	sp := &sc.space
	var df uint32
	var dh dynHead
	var err error
	if fresh {
		df, err = s.pager.NewPage(ctx, pagefile.FileKindProps, sp.page)
	} else {
		df, dh, err = s.dyn.latchPlace(ctx, sp)
	}
	if err != nil {
		return 0, err
	}
	defer s.frames.ExclusiveRelease(df)
	units := RunUnits(len(sc.head))
	free := DynUnitsPerPage - units
	needMap := true
	if !fresh {
		free = dh.bm.freeUnits() - units
		c, err := s.dyn.classOf(ctx, sp.page)
		if err != nil {
			return 0, err
		}
		needMap = c != SpaceClass(free)
	}
	ref := makeRunRef(sp.page, sp.first)
	if err := w.Undo.AppendRunAlloc(ctx, uint64(ref)); err != nil {
		return 0, err
	}
	// The undo tail is changed: the record must now complete, or the
	// transaction's undo side fail-stops.
	abandon := func(cause error) error {
		if aerr := w.Undo.AbandonChainAlloc(cause); aerr != nil {
			return aerr
		}
		return cause
	}
	ops := &sc.ops
	s.logger.ResetOps(&ops[0])
	s.logger.ResetOps(&ops[1])
	mf := pagecache.UnmappedFrame
	if needMap {
		var changed bool
		mf, changed, err = s.dyn.SetSpaceClass(nc, sp.page, SpaceClass(free), fresh, &ops[1])
		if err != nil {
			return 0, abandon(err)
		}
		if !changed {
			mf = pagecache.UnmappedFrame
		} else {
			defer s.frames.ExclusiveRelease(mf)
		}
	}
	s.logger.BeginChange(df)
	s.dyn.applyNewRun(df, sp.page, &dh, fresh, sp.first, w.Owner, OwnerChain, sc.head, &sc.run, &ops[0])
	dynOps, oerr := ops[0].Bytes()
	sc.changes = [3]pagecache.PageChange{{Frame: df, Ops: dynOps, WillInit: fresh}}
	n := 1
	if mf != pagecache.UnmappedFrame {
		mapOps, err := ops[1].Bytes()
		oerr = errors.Join(oerr, err)
		sc.changes[1] = pagecache.PageChange{Frame: mf, Ops: mapOps}
		n = 2
	}
	if oerr != nil {
		return 0, abandon(oerr)
	}
	sc.main = wal.AppendSysMain(sc.main[:0], wal.SysOvfWrite, nil)
	err = w.Undo.LogChainAlloc(&sc.credits, wal.RecSys, sc.main, sc.changes[:n])
	sc.changes = [3]pagecache.PageChange{}
	if err != nil {
		return 0, err
	}
	return ref, nil
}

// writePage is the allocator's apply step for one chain page (Allocator.Alloc
// protocol, §6, §15.1): bind the new page, append its CHAINALLOC, initialise
// it, mark it ALLOCATED in the space map, and log all three in one record.
// nc is ctx without cancellation, used once the undo tail has changed.
func (s *ChainStore) writePage(ctx, nc context.Context, sc *chainScratch, w *ChainWrite, a pagefile.Allocation, next, total uint64, payload []byte) error {
	pin, err := s.pinMap(ctx, a.MapPage)
	if err != nil {
		return err
	}
	defer s.unpinMap(pin)
	f, err := s.pager.NewPage(ctx, pagefile.FileKindProps, a.Page)
	if err != nil {
		return err
	}
	defer s.frames.ExclusiveRelease(f)
	if err := w.Undo.AppendChainAlloc(ctx, a.Page); err != nil {
		return err
	}
	// The undo tail is changed: the record must now complete, or the
	// transaction's undo side fail-stops.
	abandon := func(cause error) error {
		if aerr := w.Undo.AbandonChainAlloc(cause); aerr != nil {
			return aerr
		}
		return cause
	}
	mf, err := s.latchExclusive(nc, pagefile.FileKindProps, a.MapPage)
	if err != nil {
		return abandon(err)
	}
	defer s.frames.ExclusiveRelease(mf)
	word, shift, ok := pagefile.SpaceMapField(a.PageInGroup)
	if !ok {
		return abandon(chainCorrupt(a.MapPage, "space-map field out of range"))
	}
	mwords := s.arena.Words(mf)
	mw := atomic.LoadUint64(&mwords[word])
	if pagefile.SpaceCodeAt(mw, shift) != pagefile.SpaceFree {
		return abandon(chainCorrupt(a.MapPage, "allocated chain page is not FREE in the space map"))
	}

	// Chain page: the whole image, header and payload, stored with atomic
	// word stores (§1.3).
	s.logger.BeginChange(f)
	lower := encodeChainPage(sc, w.Owner, next, total, payload)
	s.arena.StoreWords(f, 0, sc.words[:])

	s.logger.BeginChange(mf)
	atomic.StoreUint64(&mwords[word], pagefile.WithSpaceCode(mw, shift, pagefile.SpaceAllocated))

	ops := &sc.ops
	s.logger.ResetOps(&ops[0])
	ops[0].Init(uint8(pagefile.PageTypeOverflow), w.Owner, sc.page[pagefile.PageHeaderBytes:ChainHeaderBytes+len(payload)])
	ops[0].Hdr(lower, pagefile.PageSize, 0)
	chainOps, err := ops[0].Bytes()
	if err != nil {
		return abandon(err)
	}
	s.logger.ResetOps(&ops[1])
	ops[1].MapSet(a.PageInGroup, uint8(pagefile.SpaceAllocated))
	mapOps, err := ops[1].Bytes()
	if err != nil {
		return abandon(err)
	}
	sc.main = wal.AppendSysMain(sc.main[:0], wal.SysOvfWrite, nil)
	sc.changes = [3]pagecache.PageChange{
		{Frame: f, Ops: chainOps, WillInit: true},
		{Frame: mf, Ops: mapOps},
	}
	// One record: chain page INIT, MAP_SET, then the undo tail's APPEND
	// (appended by the undo side under its ATT latch protocol). With the
	// credits taken before Alloc, the append never waits for WAL I/O while
	// the chain page, the undo tail and the map page are latched.
	return w.Undo.LogChainAlloc(&sc.credits, wal.RecSys, sc.main, sc.changes[:2])
}

// pinMap makes a space-map page resident, while the caller holds nothing (§15.1), and keeps
// it so until [ChainStore.unpinMap]. The page is latched after the undo tail has
// changed, when a failure stops the store: were it only read in, eviction could take it
// before that, and a full disk would then leave no frame to read it again (rmp #4045).
func (s *ChainStore) pinMap(ctx context.Context, page uint64) (heldPin, error) {
	b := pagecache.MakeBinding(uint8(pagefile.FileKindProps), page)
	for {
		f, err := s.pager.Fault(ctx, pagefile.FileKindProps, page)
		if err != nil {
			return heldPin{}, err
		}
		if !s.frames.Pin(f) {
			return heldPin{}, nil // MaxPins others hold it
		}
		if s.frames.Binding(f) == b {
			return heldPin{frame: f, held: true}, nil
		}
		s.frames.Unpin(f) // eviction gave the frame to another page
	}
}

func (s *ChainStore) unpinMap(p heldPin) {
	if p.held {
		s.frames.Unpin(p.frame)
	}
}

// chainRecordCredits is the WAL space of one chain page's SYS OVF_WRITE
// record: the chain page's INIT (at most one page), the undo tail's APPEND and
// the map page's MAP_SET (each at most one full-page image) — within
// wal.MaxWriteRecordBytes, three page images plus headers — and its frame
// header.
const chainRecordCredits = wal.MaxWriteRecordBytes + wal.PagedHeaderSize

// encodeChainPage builds the chain page image in sc.page and sc.words: common
// header (LSN 0, CRC 0, set later by the logger and the write-back), nextPage,
// totalBytes, payload, zero hole. It returns the hole's lower bound.
func encodeChainPage(sc *chainScratch, owner, next, total uint64, payload []byte) uint16 {
	used := ChainHeaderBytes + len(payload)
	lower := uint16((used + 7) &^ 7) //nolint:gosec // G115: used <= PageSize (payload <= ChainPayloadBytes)
	h := pagefile.PageHeader{
		Type:          pagefile.PageTypeOverflow,
		FormatVersion: pagefile.PageFormatVersion,
		Owner:         owner,
		Lower:         lower,
		Upper:         pagefile.PageSize,
	}
	hw := h.Words()
	p := sc.page[:]
	for i, v := range hw {
		binary.LittleEndian.PutUint64(p[8*i:], v)
	}
	binary.LittleEndian.PutUint64(p[chainNextOff:], next)
	binary.LittleEndian.PutUint64(p[chainTotalOff:], total)
	copy(p[ChainHeaderBytes:], payload)
	clear(p[used:])
	for i := range sc.words {
		sc.words[i] = binary.LittleEndian.Uint64(p[8*i:])
	}
	return lower
}

// latchExclusive makes page of file k resident and returns its frame with the
// exclusive latch held and the binding checked
// ([pagecache.Pager.LatchExclusive], FINDING 4651).
func (s *ChainStore) latchExclusive(ctx context.Context, k pagefile.FileKind, page uint64) (uint32, error) {
	return s.pager.LatchExclusive(ctx, k, page)
}

// ReadChain appends the bytes of the chain ref, owned by record owner, to dst
// and returns the extended slice. Every page is read as a consistent image
// ([pagecache.Pager.ReadPage]) and validated before its payload is used: page
// type, format version, owner, length fields, hole bounds and the link to the
// next page, which must lie inside the file. The head run of a packed chain
// is read as a consistent copy and validated the same way (owner, owner kind
// CHAIN, payload length, link). dst grows one validated page at a time, never
// by the length the reference announces. A failed check returns an error
// satisfying errors.Is(err, pagefile.ErrCorrupt).
func (s *ChainStore) ReadChain(ctx context.Context, ref ChainRef, owner uint64, dst []byte) ([]byte, error) {
	sc := s.scratch()
	defer s.pool.Put(sc)
	err := s.walkParts(ctx, sc, ref, owner, func(head []byte) bool {
		dst = append(dst, head...)
		return true
	}, func(_ uint64, used int) bool {
		words := sc.words[ChainHeaderBytes/8:]
		full := used / 8
		for _, w := range words[:full] {
			dst = binary.LittleEndian.AppendUint64(dst, w)
		}
		if rem := used % 8; rem > 0 {
			var tail [8]byte
			binary.LittleEndian.PutUint64(tail[:], words[full])
			dst = append(dst, tail[:rem]...)
		}
		return true
	})
	return dst, err
}

// WalkChain calls yield with every chain page of ref owned by record owner,
// first to last, after validating each page as [ChainStore.ReadChain] does;
// it stops early when yield returns false. The head run of a packed chain is
// read and validated first but not yielded: its dynRef is ref.Ptr. Purge and
// rollback use it to free a chain page by page.
func (s *ChainStore) WalkChain(ctx context.Context, ref ChainRef, owner uint64, yield func(page uint64) bool) error {
	sc := s.scratch()
	defer s.pool.Put(sc)
	return s.walkParts(ctx, sc, ref, owner, nil, func(page uint64, _ int) bool { return yield(page) })
}

// wholePages returns the part of the chain ref, owned by record owner, that whole pages
// hold, as a chain of its own: ref itself, or what follows the head run of a packed chain
// (§10.5). ok is false when there is none.
func (s *ChainStore) wholePages(ctx context.Context, ref ChainRef, owner uint64) (pages ChainRef, ok bool, err error) {
	if !ref.Packed() {
		return ref, true, nil
	}
	if err := ref.check(); err != nil {
		return ref, false, err
	}
	sc := s.scratch()
	defer s.pool.Put(sc)
	n, _ := PackedHeadBytes(ref.Total)
	var dh [dynHeadWords]uint64
	if _, err := s.dyn.readRun(ctx, nil, ref.Ptr, owner, OwnerChain, 8+n, &dh, sc.run.words[:]); err != nil {
		return ref, false, err
	}
	next, rest := sc.run.words[DynRunHeaderBytes/8], ref.Total-uint64(n) //nolint:gosec // G115: n < ChainPayloadBytes
	if rest == 0 {
		return ref, false, nil
	}
	pages, err = s.pageRef(next, rest)
	return pages, err == nil, err
}

// AllocOwner returns the owner id stored in the chain page or head run that first,
// the page pointer of a CHAINALLOC undo record, names. ok is false when first names
// neither: [ChainStore.RollbackAlloc] reports that. The id may be that of a node or a
// relationship, or name another kind of chain.
func (s *ChainStore) AllocOwner(ctx context.Context, first PagePtr) (owner uint64, ok bool, err error) {
	page := first.Page()
	if page == 0 || page >= s.alloc.Extent() || pagefile.IsReservedPage(pagefile.FileKindProps, page) {
		return 0, false, nil
	}
	if first.Offset() == 0 {
		sc := s.scratch()
		defer s.pool.Put(sc)
		if err := s.pager.ReadPage(ctx, pagefile.FileKindProps, page, &sc.words); err != nil {
			return 0, false, err
		}
		h := pagefile.HeaderFromWords([4]uint64(sc.words[:4]))
		return h.Owner, h.Type == pagefile.PageTypeOverflow, nil
	}
	_, unit, ok := runLocation(first)
	if !ok || s.dyn == nil {
		return 0, false, nil
	}
	var head [dynHeadWords]uint64
	var w [2]uint64
	if _, err := s.dyn.io.copyWordsSection(ctx, nil, pagefile.FileKindProps, page, head[:], runWord(unit), w[:]); err != nil {
		return 0, false, err
	}
	h, herr := checkRunHeader(&head, page, unit, w[0], w[1])
	return h.owner, herr == nil && h.kind == OwnerChain, nil
}

// walkParts walks the chain ref: for a packed chain (§10.5) it reads and
// validates the head run, calls head with the head bytes (aliasing sc; nil
// head skips it; false stops the walk) and then walks the whole pages that
// follow; for a whole-page chain it is walk.
func (s *ChainStore) walkParts(ctx context.Context, sc *chainScratch, ref ChainRef, owner uint64,
	head func([]byte) bool, visit func(page uint64, used int) bool,
) error {
	if s.dyn != nil {
		s.dyn.at(stepChain, owner)
	}
	if !ref.Packed() {
		return s.walk(ctx, sc, ref, owner, visit)
	}
	if err := ref.check(); err != nil {
		return err
	}
	if s.dyn == nil {
		return fmt.Errorf("%w: packed chain without a dynamic-run store", ErrInvalidConfig)
	}
	n, _ := PackedHeadBytes(ref.Total)
	var dh [dynHeadWords]uint64
	if _, err := s.dyn.readRun(ctx, nil, ref.Ptr, owner, OwnerChain, 8+n, &dh, sc.run.words[:]); err != nil {
		return err
	}
	next := sc.run.words[DynRunHeaderBytes/8]
	rest := ref.Total - uint64(n) //nolint:gosec // G115: n < ChainPayloadBytes
	if (rest == 0) != (next == 0) {
		return chainCorrupt(ref.Page(), "chain head run link does not match its length")
	}
	if head != nil {
		sc.run.bytes = wordsToBytes(sc.run.bytes[:0], sc.run.words[DynRunHeaderBytes/8+1:], n)
		if !head(sc.run.bytes) {
			return nil
		}
	}
	if rest == 0 {
		return nil
	}
	tail, err := s.pageRef(next, rest)
	if err != nil {
		return err
	}
	return s.walk(ctx, sc, tail, owner, visit)
}

// walk reads and validates the pages of ref into sc.words one at a time and
// calls visit with each page number and its payload length. The loop is
// bounded by the page count the length implies, itself bounded by the file's
// extent (§1.4 rules 4 and 5).
func (s *ChainStore) walk(ctx context.Context, sc *chainScratch, ref ChainRef, owner uint64, visit func(page uint64, used int) bool) error {
	if err := ref.check(); err != nil {
		return err
	}
	extent := s.alloc.Extent()
	n := ChainPages(ref.Total)
	if n > extent {
		return corrupt("chain longer than props.bin")
	}
	page := ref.Page()
	remaining := ref.Total
	for i := range n {
		if page >= extent || pagefile.IsReservedPage(pagefile.FileKindProps, page) {
			return chainCorrupt(page, "chain link outside the chain pages of props.bin")
		}
		if err := s.pager.ReadPage(ctx, pagefile.FileKindProps, page, &sc.words); err != nil {
			return err
		}
		used := min(remaining, ChainPayloadBytes)
		next, err := checkChainPage(&sc.words, page, owner, i == 0, i == n-1, ref.Total, int(used))
		if err != nil {
			return err
		}
		if !visit(page, int(used)) {
			return nil
		}
		remaining -= used
		page = next
	}
	return nil
}

// checkChainPage validates the chain page image words of page against its
// position in the chain and returns its nextPage.
func checkChainPage(words *[pageWords]uint64, page, owner uint64, first, last bool, total uint64, used int) (uint64, error) {
	h := pagefile.HeaderFromWords([4]uint64(words[:4]))
	if h.Type != pagefile.PageTypeOverflow || h.FormatVersion != pagefile.PageFormatVersion {
		return 0, chainCorrupt(page, "chain link to a page that is not an overflow page")
	}
	if h.Owner != owner {
		return 0, chainCorrupt(page, "chain page owned by another record")
	}
	if int(h.Lower) != (ChainHeaderBytes+used+7)&^7 || h.Upper != pagefile.PageSize || h.ItemCount != 0 {
		return 0, chainCorrupt(page, "chain page hole does not match its payload length")
	}
	next := words[chainNextOff/8]
	pageTotal := words[chainTotalOff/8]
	if (first && pageTotal != total) || (!first && pageTotal != 0) {
		return 0, chainCorrupt(page, "chain page totalBytes does not match the reference")
	}
	if last != (next == 0) {
		return 0, chainCorrupt(page, "chain length does not match its links")
	}
	return next, nil
}

// ChainTx is the [Spiller] of one transaction writing one record's properties:
// [EncodeProps] spills each big value to a new chain through Store with W.
// While Packs is above zero a spill asks for a packed chain (§10.5), and each
// packed chain written takes one from it: the caller sets it so that the
// record version stays within [MaxPackedChains]. When Keeps is not nil the
// first spill sets Packs to [PackBudget](Keeps) — the block whose values the
// new version keeps — so a write that spills nothing never parses it.
//
// A ChainTx is owned by the goroutine of its transaction; it is not safe for
// concurrent use (its ChainUndo is not).
type ChainTx struct {
	Store *ChainStore
	Keeps []byte
	W     ChainWrite
	Packs int
}

// SpillValue implements [Spiller].
func (t *ChainTx) SpillValue(ctx context.Context, data []byte) (ChainRef, error) {
	if t.Store == nil {
		return ChainRef{}, ErrNoChainStore
	}
	if t.Keeps != nil {
		t.Packs, t.Keeps = PackBudget(t.Keeps), nil
	}
	w := t.W
	w.Pack = t.Packs > 0
	ref, err := t.Store.WriteChain(ctx, w, data)
	if err == nil && ref.Packed() {
		t.Packs--
	}
	return ref, err
}

// CountPackedChains returns the number of packed chains (§10.5) the
// out-of-line values of the property block block reference. A malformed
// entry returns an error wrapping [ErrCorrupt].
func CountPackedChains(block []byte) (int, error) {
	n := 0
	it := NewPropIter(block)
	for it.Next() {
		if e := it.Entry(); e.OutOfLine && e.Chain.Packed() {
			n++
		}
	}
	return n, it.Err()
}

// PackBudget returns how many more packed chains a record version may take
// when it keeps the out-of-line values of block (§10.5: at most
// [MaxPackedChains]); 0 when block cannot be parsed.
func PackBudget(block []byte) int {
	n, err := CountPackedChains(block)
	if err != nil || n >= MaxPackedChains {
		return 0
	}
	return MaxPackedChains - n
}

var (
	_ Spiller     = (*ChainTx)(nil)
	_ ChainLoader = (*ChainStore)(nil)
)
