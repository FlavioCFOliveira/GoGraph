package record

import (
	"context"
	"encoding/binary"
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
)

// ChainPages returns the number of pages a chain of total bytes occupies.
func ChainPages(total uint64) uint64 {
	return (total + ChainPayloadBytes - 1) / ChainPayloadBytes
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
// An implementation is owned by the transaction that writes the chain; it is
// not required to be safe for concurrent use.
type ChainUndo interface {
	PrepareChainAlloc(ctx context.Context) error
	AppendChainAlloc(ctx context.Context, page uint64) error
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
	// transaction's undo stream id (3390 C16).
	Hint uint32
}

// ChainStoreConfig configures [NewChainStore]. Every field is required.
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
	pool   sync.Pool
}

// chainScratch is the per-call working memory of a ChainStore: one page image
// in byte and word form and the buffers of one WAL record.
type chainScratch struct {
	credits wal.Credits // the current page record's WAL credits
	log     pagecache.LogBuffer
	main    []byte
	changes [3]pagecache.PageChange
	ops     [2]wal.OpBuffer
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
	s := &ChainStore{pager: cfg.Pager, frames: cfg.Frames, arena: cfg.Arena, logger: cfg.Logger, alloc: cfg.Alloc, wal: cfg.WAL}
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
// On error the pages already written stay allocated and are freed by the
// rollback of w.TxID through their CHAINALLOC records. An error returned after
// a page's change was applied but not logged (a WAL failure, or a space-map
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
			return ChainRef{}, err
		}
		// The page record's WAL credits, taken holding no latch and no
		// other credits, before the allocation (§15.1, 3390 C8; FINDING
		// 4653 on task 3436).
		if err := s.wal.AcquireCredits(ctx, &sc.credits, chainRecordCredits); err != nil {
			return ChainRef{}, fmt.Errorf("record: chain page record credits: %w", err)
		}
		page, err := s.alloc.Alloc(ctx, w.Hint, func(a pagefile.Allocation) error {
			return s.writePage(ctx, nc, sc, &w, a, next, pageTotal, payload)
		})
		s.wal.ReleaseCredits(&sc.credits)
		if err != nil {
			return ChainRef{}, err
		}
		next = page
	}
	ptr, ok := MakePagePtr(next, 0)
	if !ok {
		return ChainRef{}, chainCorrupt(next, "allocated page exceeds the PagePtr range")
	}
	return ChainRef{Ptr: ptr, Total: total}, nil
}

// writePage is the allocator's apply step for one chain page (Allocator.Alloc
// protocol, §6, §15.1): bind the new page, append its CHAINALLOC, initialise
// it, mark it ALLOCATED in the space map, and log all three in one record.
// nc is ctx without cancellation, used once the undo tail has changed.
func (s *ChainStore) writePage(ctx, nc context.Context, sc *chainScratch, w *ChainWrite, a pagefile.Allocation, next, total uint64, payload []byte) error {
	// Make the space-map page resident while holding nothing (§15.1).
	if _, err := s.pager.Fault(ctx, pagefile.FileKindProps, a.MapPage); err != nil {
		return err
	}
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

	// Space map: the header words first when the page is still all zero
	// (its first change is then logged as a full image, LSN 0 ≤ horizon).
	s.logger.BeginChange(mf)
	var hw [4]uint64
	for i := range hw {
		hw[i] = atomic.LoadUint64(&mwords[i])
	}
	if pagefile.HeaderFromWords(hw).Type == pagefile.PageTypeNone {
		h := pagefile.SpaceMapHeader(a.Group).Words()
		s.arena.StoreWords(mf, 1, h[1:])
	}
	atomic.StoreUint64(&mwords[word], pagefile.WithSpaceCode(mw, shift, pagefile.SpaceAllocated))

	ops := &sc.ops
	ops[0].Reset()
	ops[0].Init(uint8(pagefile.PageTypeOverflow), w.Owner, sc.page[pagefile.PageHeaderBytes:ChainHeaderBytes+len(payload)])
	ops[0].Hdr(lower, pagefile.PageSize, 0)
	chainOps, err := ops[0].Bytes()
	if err != nil {
		return abandon(err)
	}
	ops[1].Reset()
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

// chainRecordCredits is the WAL space of one chain page's SYS OVF_WRITE
// record: the chain page's INIT (at most one page), the undo tail's APPEND and
// the map page's MAP_SET (each at most one full-page image) — within
// wal.MaxWriteRecordBytes, three page images plus headers — and its frame
// header.
const chainRecordCredits = wal.MaxWriteRecordBytes + wal.HeaderSizeV2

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
// next page, which must lie inside the file. dst grows one validated page at a
// time, never by the length the reference announces. A failed check returns
// an error satisfying errors.Is(err, pagefile.ErrCorrupt).
func (s *ChainStore) ReadChain(ctx context.Context, ref ChainRef, owner uint64, dst []byte) ([]byte, error) {
	sc := s.scratch()
	defer s.pool.Put(sc)
	err := s.walk(ctx, sc, ref, owner, func(_ uint64, used int) bool {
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

// WalkChain calls yield with every page of the chain ref owned by record
// owner, first to last, after validating each page as [ChainStore.ReadChain]
// does; it stops early when yield returns false. Purge and rollback use it to
// free a chain page by page.
func (s *ChainStore) WalkChain(ctx context.Context, ref ChainRef, owner uint64, yield func(page uint64) bool) error {
	sc := s.scratch()
	defer s.pool.Put(sc)
	return s.walk(ctx, sc, ref, owner, func(page uint64, _ int) bool { return yield(page) })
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
//
// A ChainTx is owned by the goroutine of its transaction; it is not safe for
// concurrent use (its ChainUndo is not).
type ChainTx struct {
	Store *ChainStore
	W     ChainWrite
}

// SpillValue implements [Spiller].
func (t *ChainTx) SpillValue(ctx context.Context, data []byte) (ChainRef, error) {
	if t.Store == nil {
		return ChainRef{}, ErrNoChainStore
	}
	return t.Store.WriteChain(ctx, t.W, data)
}

var (
	_ Spiller     = (*ChainTx)(nil)
	_ ChainLoader = (*ChainStore)(nil)
)
