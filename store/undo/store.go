package undo

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// optimisticRetries is the number of optimistic attempts a read makes before it
// copies under the shared latch (3390 C4), as pagecache.Pager.ReadPage does.
const optimisticRetries = 4

// streamStateBytes is the RAM of one stream's state (one cache line).
const streamStateBytes = 64

// undoFile is the file index of undo.bin in page-table bindings.
const undoFile = uint8(pagefile.FileKindUndo)

// Config configures [New]. The store uses, but does not own, every component
// it names: their owner closes them after [Store.Close].
//
// A Config is a plain value; New does not retain it.
type Config struct {
	// Arena is the page cache's frame memory.
	Arena *pagecache.Arena
	// Frames is the frame metadata (latches, dirty table) of Arena.
	Frames *pagecache.FrameTable
	// Pager faults and creates undo.bin pages.
	Pager *pagecache.Pager
	// Logger logs undo page changes into the paged WAL.
	Logger *pagecache.PageLogger
	// WAL is the paged write-ahead log Logger appends to; the store takes
	// WAL credits from it before latching pages for its own records.
	WAL *wal.Writer
	// Alloc is the page allocator of undo.bin.
	Alloc *pagefile.Allocator
	// Acct, when non-nil, is charged for the per-stream state.
	Acct *memtrack.Account
	// Streams is the number of undo streams; it must equal the
	// commit-status table's stream count (mvcc.CommitStatus.Streams) and lie
	// in [1, MaxStreams].
	Streams int
	// MaxTxUndoBytes bounds one transaction's undo bytes; 0 selects
	// DefaultMaxTxUndoBytes.
	MaxTxUndoBytes int64
	// UndoSpaceLimit bounds the live undo space, counted exactly as live
	// undo pages × PageSize (undo design §7); 0 selects
	// DefaultUndoSpaceLimit. It must be at least MaxTxUndoBytes. See
	// space.go for the enforcement ladder.
	UndoSpaceLimit int64
	// ATT is the active-transaction table the fuzzy checkpoint captures
	// (*checkpoint.ATT). Required: every record that changes a
	// transaction's undo chain head — TX_BEGIN, WRITE, the end of the
	// transaction — updates it under its shard latch (see ActiveTxTable).
	ATT ActiveTxTable
}

// ActiveTxTable is the active-transaction table of the paged engine as the
// undo store maintains it (format §14.6, §15.3 step 4, §15.7 step 3; 3390
// C6). *checkpoint.ATT implements it; the interface keeps store/undo free of
// the checkpoint package.
//
// Latch protocol: the undo store calls LockTx(txid) after every page latch of
// the record (data pages, undo tail, space maps) and before the WAL
// reservation of the append, holds it across the append, then records the
// transaction's new chain head with SetLocked — or removes it with
// ClearLocked when the record ends the transaction (COMMIT, END) — and calls
// UnlockTx. The section under the lock does no I/O, except for a COMMIT record
// above half of the WAL buffer ([Tx.LogCommit]).
//
// Implementations are safe for concurrent use by any number of goroutines.
type ActiveTxTable interface {
	LockTx(txid uint64)
	UnlockTx(txid uint64)
	SetLocked(e wal.ATTEntry) error
	ClearLocked(txid uint64)
}

// stream is the RAM state of one undo stream. Its owner and its notes are shared;
// the other fields are read and written only by the transaction that holds the
// stream, and the owner CAS orders successive holders (happens-before).
type stream struct {
	owner     atomic.Uint64 // txid holding the stream; 0 = free
	tailPage  uint64        // 0 = the stream has no page yet
	tailSeq   uint64
	lastTxHdr Ptr // newest TXHDR of the stream; 0 = none
	lower     uint16
	loaded    bool
	hasTxHdr  bool // the tail page's firstTxHdrOff is set
	// unnoted reports that the stream has no notes for purge, notes is the ring of them, noted the
	// number written so far, and passed the number that a purge had taken when it was closed
	// (note.go). Purge reads the first three; a purge alone uses the last.
	unnoted atomic.Bool
	notes   *txNotes
	noted   atomic.Uint64
	passed  uint64
}

// A stream fills one cache line, so two streams share none.
var _ [streamStateBytes]byte = [unsafe.Sizeof(stream{})]byte{}

// Stats is a point-in-time view of the store's utilisation. It is a plain
// value.
type Stats struct {
	// StreamsHeld is the number of streams held by a transaction.
	StreamsHeld int
	// Streams is the number of streams the store serves.
	Streams int
	// PagesInitialised counts undo pages linked into streams since New.
	PagesInitialised uint64
	// Records counts undo records appended since New (TXHDRs included).
	Records uint64
	// Bytes counts undo bytes appended since New.
	Bytes uint64
	// Transactions counts TXHDRs appended since New.
	Transactions uint64
	// Commits counts TXHDRs marked committed since New.
	Commits uint64
	// Overwrites counts undo-less WRITE records ([Tx.LogOverwrite]) since
	// New: rewrites of a version its transaction wrote in the same statement,
	// which append no undo record (D570).
	Overwrites uint64
}

// Store is the undo store of one paged store: undo.bin's streams, their append
// path and their readers.
//
// Store is safe for concurrent use by any number of goroutines. Appends go
// through the [Tx] of the transaction holding a stream; reads
// ([Store.Read], [Store.Prev], [Store.Next]) take no lock and may run on any
// goroutine. Close must not run concurrently with any other method.
type Store struct {
	arena  *pagecache.Arena
	frames *pagecache.FrameTable
	pager  *pagecache.Pager
	logger *pagecache.PageLogger
	wal    *wal.Writer
	alloc  *pagefile.Allocator
	att    ActiveTxTable

	streams    []stream
	maxTxBytes int64
	spaceLimit int64
	reserve    uint64 // pages of undo.bin kept for rollbacks (space.go)

	// livePages counts the undo pages linked into streams and not yet freed
	// by purge (space.go); floorPages the idle-stream pages among them that
	// hold no unpurged history, set by purge (D652); purger is the store's
	// purge, woken under space pressure, nil until NewPurger.
	livePages  atomic.Int64
	floorPages atomic.Int64
	purger     atomic.Pointer[Purger]
	// ended marks the streams in which a transaction ended (COMMIT or END logged) since purge
	// last took the marks: it reads the history of those only (wake.go).
	ended     streamMarks
	admitWait atomic.Uint64
	admitFail atomic.Uint64
	paceWait  atomic.Uint64

	txPool   sync.Pool // *Tx
	pagePool sync.Pool // *[pagefile.PageSize / 8]uint64, stream loading

	acct      *memtrack.Account
	acctBytes int64
	noteBytes atomic.Int64 // charged for the notes of the streams (note.go)

	failed atomic.Pointer[error]

	// logFault, when set, runs while a TXHDR state change is latched and
	// not yet logged (logTxHdrState). Test-only seam (sprint 382 D653).
	logFault atomic.Pointer[func(typ wal.RecordType)]

	// loadStep, when set, runs before loadStream reads the page before another of
	// stream si. Test-only seam (task 4127).
	loadStep atomic.Pointer[func(si int)]

	counts     txCounters
	pagesInit  atomic.Uint64
	overwrites atomic.Uint64

	// cuts counts the back-links that purge cut, lastCut is the record of the last one
	// ([Purger.takeCuts]).
	cuts    atomic.Uint64
	lastCut atomic.Uint64
}

// New returns the undo store over cfg. It validates the configuration
// (wrapping [ErrInvalidConfig]) and charges the per-stream state to cfg.Acct.
// It reads no page: each stream's state is loaded from its directory entry
// and tail page the first time a transaction acquires it.
func New(cfg *Config) (*Store, error) {
	switch {
	case cfg == nil:
		return nil, fmt.Errorf("%w: nil configuration", ErrInvalidConfig)
	case cfg.Arena == nil || cfg.Frames == nil || cfg.Pager == nil || cfg.Logger == nil || cfg.WAL == nil || cfg.Alloc == nil || cfg.ATT == nil:
		return nil, fmt.Errorf("%w: arena, frame table, pager, page logger, WAL, allocator and ATT are required", ErrInvalidConfig)
	case cfg.Alloc.Kind() != pagefile.FileKindUndo:
		return nil, fmt.Errorf("%w: allocator serves %s, want undo.bin", ErrInvalidConfig, cfg.Alloc.Kind())
	case cfg.Arena.PageSize() != pagefile.PageSize || cfg.Frames.NumFrames() != cfg.Arena.NumFrames():
		return nil, fmt.Errorf("%w: arena and frame table do not describe %d-byte frames", ErrInvalidConfig, pagefile.PageSize)
	case cfg.Streams < 1 || cfg.Streams > MaxStreams:
		return nil, fmt.Errorf("%w: %d streams not in [1, %d]", ErrInvalidConfig, cfg.Streams, MaxStreams)
	case cfg.MaxTxUndoBytes < 0:
		return nil, fmt.Errorf("%w: negative MaxTxUndoBytes %d", ErrInvalidConfig, cfg.MaxTxUndoBytes)
	case cfg.UndoSpaceLimit < 0:
		return nil, fmt.Errorf("%w: negative UndoSpaceLimit %d", ErrInvalidConfig, cfg.UndoSpaceLimit)
	}
	maxTx := cfg.MaxTxUndoBytes
	if maxTx == 0 {
		maxTx = DefaultMaxTxUndoBytes
	}
	limit := cfg.UndoSpaceLimit
	if limit == 0 {
		limit = DefaultUndoSpaceLimit
	}
	if limit < maxTx || limit < pagefile.PageSize {
		return nil, fmt.Errorf("%w: UndoSpaceLimit %d below MaxTxUndoBytes %d or one page", ErrInvalidConfig, limit, maxTx)
	}
	s := &Store{
		arena:      cfg.Arena,
		frames:     cfg.Frames,
		pager:      cfg.Pager,
		logger:     cfg.Logger,
		wal:        cfg.WAL,
		alloc:      cfg.Alloc,
		att:        cfg.ATT,
		maxTxBytes: maxTx,
		spaceLimit: limit,
		reserve:    min(uint64(cfg.Streams), maxReservePages),
		acct:       cfg.Acct,
	}
	need := int64(cfg.Streams) * streamStateBytes
	if s.acct != nil {
		if err := s.acct.Reserve(need); err != nil {
			return nil, fmt.Errorf("undo: stream state for %d streams: %w", cfg.Streams, err)
		}
		s.acctBytes = need
	}
	s.streams = make([]stream, cfg.Streams)
	s.txPool.New = func() any { return new(Tx) }
	s.pagePool.New = func() any { return new([pagefile.PageSize / 8]uint64) }
	return s, nil
}

// Close returns the store's reservation to its account. It is idempotent. The
// caller guarantees that no other method runs during or after Close and that
// every [Tx] was released (format §15.8: Close drains transactions first).
func (s *Store) Close() {
	if s.acct != nil && s.acctBytes > 0 {
		s.acct.Release(s.acctBytes + s.noteBytes.Swap(0))
		s.acctBytes = 0
	}
}

// Streams returns the number of streams the store serves.
func (s *Store) Streams() int { return len(s.streams) }

// Stats returns a point-in-time view of the store's utilisation. It takes no
// lock: one atomic load per stream and per counter bank. The totals of Records, Bytes,
// Transactions and Commits are exact while no transaction is running.
func (s *Store) Stats() Stats {
	held := 0
	for i := range s.streams {
		if s.streams[i].owner.Load() != 0 {
			held++
		}
	}
	st := Stats{
		StreamsHeld:      held,
		Streams:          len(s.streams),
		PagesInitialised: s.pagesInit.Load(),
		Overwrites:       s.overwrites.Load(),
	}
	s.counts.addTo(&st)
	return st
}

// Err returns nil while the store is healthy, and the fail-stop error
// (wrapping [ErrFailed] and its cause) once it has failed.
func (s *Store) Err() error {
	if e := s.failed.Load(); e != nil {
		return *e
	}
	return nil
}

// fail records the first fail-stop cause and returns the store's error.
func (s *Store) fail(cause error) error {
	e := fmt.Errorf("%w: %w", ErrFailed, cause)
	s.failed.CompareAndSwap(nil, &e)
	s.wakePurge() // a purge that waits for work would not see the failure
	return s.Err()
}

// RecordBound returns a number of undo records that no walk along the records of one
// transaction, or the versions of one entity, exceeds: more than undo.bin has room for. A
// walk beyond it is in a cycle.
func (s *Store) RecordBound() int64 {
	return int64(s.alloc.Extent()) * int64(maxRecordsPerPage) //nolint:gosec // G115: the extent is bounded by the file size
}

// checkPage reports whether page may be followed as an undo page: not a
// reserved position (§5.3) and inside the file's extent (§1.4 rule 5).
func (s *Store) checkPage(page uint64) error {
	if page == 0 || page > maxPageNo || pagefile.IsReservedPage(pagefile.FileKindUndo, page) {
		return corruptPage(page, "undo pointer names a reserved or invalid page")
	}
	if page >= s.alloc.Extent() {
		return corruptPage(page, "undo pointer names a page beyond the file")
	}
	return nil
}

// checkPtr validates the shape and page of p before any page access.
func (s *Store) checkPtr(p Ptr) error {
	if !p.shapeOK() {
		return corruptPtr(p, "undo pointer offset out of range")
	}
	return s.checkPage(p.Page())
}

// latchX makes page resident and takes its exclusive latch with the binding
// checked ([pagecache.Pager.LatchExclusive]): the wait gives up and faults
// again when eviction hands the frame to another page (FINDING 4651 on task
// 3436). It returns the frame; ctx bounds every wait.
func (s *Store) latchX(ctx context.Context, page uint64) (uint32, error) {
	return s.pager.LatchExclusive(ctx, pagefile.FileKindUndo, page)
}

// copyWords copies, as one consistent image, the eight header words of page
// into hdr and len(dst) words starting at word first into dst: optimistic
// sections first, the shared latch after optimisticRetries attempts (§1.3,
// 3390 C4). first+len(dst) must not exceed PageSize/8.
func (s *Store) copyWords(ctx context.Context, page uint64, first int, dst []uint64, hdr *[8]uint64) error {
	b := pagecache.MakeBinding(undoFile, page)
	for attempt := 0; ; attempt++ {
		f, err := s.pager.Fault(ctx, pagefile.FileKindUndo, page)
		if err != nil {
			return err
		}
		if attempt < optimisticRetries {
			if v, ok := s.frames.OptimisticBegin(f, b); ok {
				s.arena.CopyWords(f, 0, hdr[:])
				if len(dst) > 0 {
					s.arena.CopyWords(f, first, dst)
				}
				if s.frames.Validate(f, v) {
					return nil
				}
			}
			if err := s.frames.WaitUnlockedBound(ctx, f, b); err != nil {
				return err
			}
			continue
		}
		ok, err := s.frames.SharedAcquireBound(ctx, f, b)
		if err != nil {
			return err
		}
		if ok {
			s.arena.CopyWords(f, 0, hdr[:])
			if len(dst) > 0 {
				s.arena.CopyWords(f, first, dst)
			}
			s.frames.SharedRelease(f)
			return nil
		}
		attempt = -1 // rebound: fault again, optimistically first
	}
}

// pageInfo decodes and validates the header copy hdr of page.
func pageInfo(hdr *[8]uint64, page uint64) (PageInfo, error) {
	if *hdr == ([8]uint64{}) {
		return PageInfo{}, corruptPage(page, "undo pointer targets a never-written page")
	}
	pi := DecodePageInfo(hdr)
	if err := pi.Validate(page); err != nil {
		return PageInfo{}, err
	}
	return pi, nil
}

// ReadBuffer is the goroutine-local copy an undo record is read into (format
// §1.3: decode from a private copy). Records decoded from it alias it.
//
// A ReadBuffer is owned by one goroutine at a time; it is not safe for
// concurrent use. The zero value is ready to use; it is about 32 KiB, so
// callers keep one per worker or pool it.
type ReadBuffer struct {
	hdr   [8]uint64
	words [MaxRecordBytes / 8]uint64
	bytes [MaxRecordBytes]byte
}

// Expect names what the reader of an undo pointer expects to find (format
// §7.2, undo design §2.4). A zero field is not checked.
//
// Expect is a plain value and safe for concurrent use.
type Expect struct {
	// TxID is the transaction the reader resolved from the stamp whose
	// undoPtr it follows. A reader that follows a pointer read from a data
	// record must set it; only stream walkers (purge, recovery) leave it 0.
	TxID uint64
	// TargetID is the expected UPDATE target id (checked when TargetKind is
	// set).
	TargetID uint64
	// Kind is the expected record kind.
	Kind Kind
	// TargetKind is the expected UPDATE target kind.
	TargetKind TargetKind
	// Horizon and Reader identify the reader following the pointer: when
	// Horizon is set and Reader's reader has been revoked
	// ([mvcc.Horizon.SnapshotRevoked]), a failed check is the reader's
	// snapshot age, not corruption (task 3560). Stream walkers leave Horizon
	// nil.
	Horizon *mvcc.Horizon
	Reader  mvcc.Snapshot
}

// Read copies the undo record at p into buf, decodes it and checks it against
// want. Before any page access it checks that p has a record shape, names a
// page that is not a reserved position and lies inside undo.bin (§1.4 rule 5);
// after the copy it checks the page header (type UNDO, stream, bounds), that
// the record lies inside the page's appended bytes, its frame, the
// kind-specific layout, that its owner is a transaction of the page's stream,
// and want. Every failed check is a *[CorruptError] and fail-stops the store:
// a stale or wrong pointer is never answered with a wrong version. The one
// exception is a reader that has been revoked (want.Horizon, want.Reader):
// purge no longer protects its pointers and may have freed and reused the page,
// so Read returns mvcc.ErrSnapshotTooOld and leaves the store healthy (task
// 3560). A corrupt pointer followed by a reader that is not revoked still
// fail-stops the store.
//
// Read takes no lock: it copies with optimistic sections and falls back to the
// shared latch (3390 C4). A reader follows an undo pointer only while the purge
// horizon protects it (undo design §4.3). Errors also include ctx's and the
// page cache's.
func (s *Store) Read(ctx context.Context, p Ptr, want Expect, buf *ReadBuffer) (Record, error) {
	r, bad, err := s.read(ctx, p, want, buf)
	if bad != nil {
		return Record{}, s.failRead(want, bad)
	}
	return r, err
}

// ErrDeadLink reports a link of a version chain that leads to no live undo record
// ([Store.ReadLive]). It comes with the failed check, a [*CorruptError].
var ErrDeadLink = errors.New("undo: link to an undo record that is purged")

// ReadLive is [Store.Read] for a link that may be older than the last purge of what it leads
// to: the walk of a transaction that an earlier process may have purged ([PurgeTx.Earlier]).
// It uses the link only if its page is ALLOCATED and it leads to a record at or after the
// head of its stream that meets want. Otherwise it returns an error that wraps [ErrDeadLink]
// and [ErrCorrupt], and the store stays usable: the caller knows which of the two it is.
// It must run on the purge goroutine, which alone moves the heads and frees the pages.
func (s *Store) ReadLive(ctx context.Context, p Ptr, want Expect, buf *ReadBuffer) (Record, error) {
	dead := func(cause error) error { return fmt.Errorf("%w: %w", ErrDeadLink, cause) }
	if err := s.Err(); err != nil {
		return Record{}, err
	}
	if err := s.checkPtr(p); err != nil {
		return Record{}, dead(err)
	}
	// A freed page is not read: a crash may have left anything in it.
	code, err := s.spaceCode(ctx, p.Page(), &buf.hdr)
	if err != nil {
		return Record{}, err
	}
	if code != pagefile.SpaceAllocated {
		return Record{}, dead(corruptPtr(p, "undo page of the chain link is not ALLOCATED"))
	}
	r, bad, err := s.read(ctx, p, want, buf)
	if err != nil {
		return Record{}, err
	}
	if bad != nil {
		return Record{}, dead(bad)
	}
	// The record's owner is a transaction of the page's stream (decodeRecord).
	e, err := s.readDirEntry(ctx, mvcc.TxIDStream(r.TxID), &buf.hdr)
	if err != nil {
		return Record{}, err
	}
	if r.PageSeq < e.HeadPageSeq || r.PageSeq == e.HeadPageSeq && p.Offset() < e.Head.Offset() {
		return Record{}, dead(corruptPtr(p, "undo record of the chain link lies before the head of its stream"))
	}
	return r, nil
}

// read is Read; bad is the failed check of a record that is not what want describes, for
// which the caller decides whether the store stops.
func (s *Store) read(ctx context.Context, p Ptr, want Expect, buf *ReadBuffer) (r Record, bad, err error) {
	if err := s.Err(); err != nil {
		return Record{}, nil, err
	}
	if err := s.checkPtr(p); err != nil {
		return Record{}, err, nil
	}
	page, off := p.Page(), int(p.Offset())
	if err := s.copyWords(ctx, page, off/8, buf.words[:1], &buf.hdr); err != nil {
		return Record{}, nil, err
	}
	n := int(buf.words[0] >> 32)
	if n < FrameBytes || n%8 != 0 || n > MaxRecordBytes || n > pagefile.PageSize-off {
		return Record{}, corruptPtr(p, "undo record size out of range"), nil
	}
	if err := s.copyWords(ctx, page, off/8, buf.words[:n/8], &buf.hdr); err != nil {
		return Record{}, nil, err
	}
	pi, err := pageInfo(&buf.hdr, page)
	if err != nil {
		return Record{}, err, nil
	}
	if n > int(pi.Header.Lower)-off {
		return Record{}, corruptPtr(p, "undo record extends past the page's appended bytes"), nil
	}
	b := buf.bytes[:n]
	for i := range n / 8 {
		binary.LittleEndian.PutUint64(b[8*i:], buf.words[i])
	}
	if r, err = decodeRecord(b, p, pi.Stream); err != nil {
		return Record{}, err, nil
	}
	if err := want.check(&r); err != nil {
		return Record{}, err, nil
	}
	r.PageSeq = pi.Seq
	return r, nil, nil
}

// failRead is [Store.fail] for a failed check of [Store.Read]: when the reader
// of want has been revoked it returns mvcc.ErrSnapshotTooOld and records
// nothing, since purge may have freed and reused what a revoked reader follows
// (the revocation mark precedes any such free, so a reader that saw reused
// bytes sees the mark).
func (s *Store) failRead(want Expect, cause error) error {
	if want.Horizon != nil && want.Horizon.SnapshotRevoked(want.Reader) {
		return mvcc.ErrSnapshotTooOld
	}
	return s.fail(cause)
}

// check reports a mismatch between r and the expectation.
func (want Expect) check(r *Record) error {
	switch {
	case want.TxID != 0 && r.TxID != want.TxID:
		return corruptPtr(r.Ptr, "undo record owner does not match the chain link")
	case want.Kind != 0 && r.Kind != want.Kind:
		return corruptPtr(r.Ptr, "undo record kind does not match the chain link")
	case want.TargetKind != 0 && (r.Kind != KindUpdate || r.TargetKind != want.TargetKind || r.TargetID != want.TargetID):
		return corruptPtr(r.Ptr, "undo record target does not match the chain link")
	}
	return nil
}

// Prev returns the record that precedes the record at p in its stream — the
// previous record of the same page, or the last record of the previous page —
// and the null pointer at the start of the stream. Rollback and recovery walk a
// transaction backward with it, from its newest record to its TXHDR (format
// §15.5); buf is scratch. Every value read from a page is validated before use
// (page links, chain consistency, record trailers); a failure is a
// *[CorruptError] and fail-stops the store.
func (s *Store) Prev(ctx context.Context, p Ptr, buf *ReadBuffer) (Ptr, error) {
	if err := s.Err(); err != nil {
		return 0, err
	}
	if err := s.checkPtr(p); err != nil {
		return 0, s.fail(err)
	}
	page, off := p.Page(), int(p.Offset())
	if off > PageHeaderBytes {
		if err := s.copyWords(ctx, page, off/8-1, buf.words[:1], &buf.hdr); err != nil {
			return 0, err
		}
		pi, err := pageInfo(&buf.hdr, page)
		if err != nil {
			return 0, s.fail(err)
		}
		if off >= int(pi.Header.Lower) {
			return 0, s.fail(corruptPtr(p, "undo pointer beyond the page's appended bytes"))
		}
		tr := buf.words[0]
		if tr < FrameBytes || tr%8 != 0 || tr > uint64(p.Offset())-PageHeaderBytes {
			return 0, s.fail(corruptPtr(p, "previous undo record trailer out of range"))
		}
		n := int(tr)                             //nolint:gosec // G115: tr <= off-64 < PageSize, checked above.
		return MakePtr(page, uint16(off-n)), nil //nolint:gosec // G115: off-n >= 64 and < PageSize.
	}
	if err := s.copyWords(ctx, page, 0, nil, &buf.hdr); err != nil {
		return 0, err
	}
	pi, err := pageInfo(&buf.hdr, page)
	if err != nil {
		return 0, s.fail(err)
	}
	if pi.Prev == 0 {
		return 0, nil
	}
	if err := s.checkPage(pi.Prev); err != nil {
		return 0, s.fail(err)
	}
	if err := s.copyWords(ctx, pi.Prev, 0, nil, &buf.hdr); err != nil {
		return 0, err
	}
	pp, err := pageInfo(&buf.hdr, pi.Prev)
	if err != nil {
		return 0, s.fail(err)
	}
	if pp.Stream != pi.Stream || pp.Next != page || pp.Seq+1 != pi.Seq || pp.Header.Lower == PageHeaderBytes {
		return 0, s.fail(corruptPage(pi.Prev, "undo page chain is inconsistent"))
	}
	lower := int(pp.Header.Lower)
	if err := s.copyWords(ctx, pi.Prev, lower/8-1, buf.words[:1], &buf.hdr); err != nil {
		return 0, err
	}
	tr := buf.words[0]
	if tr < FrameBytes || tr%8 != 0 || tr > uint64(pp.Header.Lower)-PageHeaderBytes {
		return 0, s.fail(corruptPage(pi.Prev, "last undo record trailer out of range"))
	}
	n := int(tr)                                  //nolint:gosec // G115: tr <= lower-64 < PageSize, checked above.
	return MakePtr(pi.Prev, uint16(lower-n)), nil //nolint:gosec // G115: lower-n >= 64 and < PageSize.
}

// Next returns the record that follows the record at p in its stream — the
// next record of the same page, or the first record of the next page — and the
// null pointer when p is the stream's last appended record. Purge walks the
// history list forward with it, in commit order (format §15.6); buf is
// scratch. Checks and failures are those of [Store.Prev].
func (s *Store) Next(ctx context.Context, p Ptr, buf *ReadBuffer) (Ptr, error) {
	if err := s.Err(); err != nil {
		return 0, err
	}
	if err := s.checkPtr(p); err != nil {
		return 0, s.fail(err)
	}
	page, off := p.Page(), int(p.Offset())
	if err := s.copyWords(ctx, page, off/8, buf.words[:1], &buf.hdr); err != nil {
		return 0, err
	}
	pi, err := pageInfo(&buf.hdr, page)
	if err != nil {
		return 0, s.fail(err)
	}
	lower := int(pi.Header.Lower)
	n := int(buf.words[0] >> 32)
	if off >= lower || n < FrameBytes || n%8 != 0 || n > lower-off {
		return 0, s.fail(corruptPtr(p, "undo record size out of range"))
	}
	if off+n < lower {
		return MakePtr(page, uint16(off+n)), nil //nolint:gosec // G115: off+n < lower <= PageSize.
	}
	if pi.Next == 0 {
		return 0, nil
	}
	if err := s.checkPage(pi.Next); err != nil {
		return 0, s.fail(err)
	}
	if err := s.copyWords(ctx, pi.Next, 0, nil, &buf.hdr); err != nil {
		return 0, err
	}
	pn, err := pageInfo(&buf.hdr, pi.Next)
	if err != nil {
		return 0, s.fail(err)
	}
	if pn.Stream != pi.Stream || pn.Prev != page || pn.Seq != pi.Seq+1 {
		return 0, s.fail(corruptPage(pi.Next, "undo page chain is inconsistent"))
	}
	if pn.Header.Lower == PageHeaderBytes {
		// A tail page linked for a record not yet appended.
		return 0, nil
	}
	return MakePtr(pi.Next, PageHeaderBytes), nil
}
