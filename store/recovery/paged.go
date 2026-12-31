package recovery

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/logstart"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// ARIES-lite recovery of the paged engine (sprint 382 task 3447; storage
// format docs/storage-format-v1.md §14, §15.7; decisions D4a, D13a, D1a).
//
// The paged engine's data files are the state: recovery does not rebuild a
// graph in RAM, it repairs the data files from the WAL tail that follows the
// last checkpoint and hands the transactions that did not finish to the
// background rollback pool. It lives beside the current engine's snapshot +
// replay path ([Open] and the rest of this package), which it neither calls
// nor changes (D16a).
//
// [RecoverPaged] runs the Open protocol of §15.7 steps 1 and 3–7a:
//
//  1. P0, the redo start, is the control file's checkpoint redo position.
//  2. One forward pass over the log from P0 redoes every v5 record — commit
//     marker or not, CLRs included (repeating history; the v4 discard rule
//     does not apply) — and analyses it at the same time:
//     - an IMAGE block installs its full-page image through
//     [pagecache.Pager.NewPage] (no read, no checksum check); a WILL_INIT
//     block rebuilds its page the same way; any other block faults the page
//     and applies its ops iff the page LSN is below the record's LSN. Each
//     op stream is validated whole ([wal.ValidateOps]) before its first op
//     touches the page, and is applied in the frame; when an op fails all the
//     same, the Pager fails before the frame is unlatched, so the frame is
//     never written back (paged_redo.go);
//     - the CHECKPOINT record whose redo LSN is P0 supplies the active
//     transaction table, the per-stream txid high-waters and the max commit
//     timestamp; TX_BEGIN, WRITE (and every transactional record appending an
//     undo record), CLR, COMMIT and END update the table for records at or
//     above their shard's capture position;
//     - COMMIT records raise the commit-timestamp floor and keep their count
//     deltas for step 4.
//
//     After the pass, the extent of each page allocator in
//     [PagedConfig.Allocators] is raised over the highest page redo named in
//     its file (pagefile.Allocator.Cover; FINDING 4952 on task 3448). Then
//     the undo streams the losers and the unpurged history occupy are read
//     from the undo directory (paged_streams.go), and the commit-status table
//     and the rollback pool are built over at least that many when
//     [PagedConfig.TxTables] is set (rmp #3740).
//  3. The clock floor and the per-stream txid sequences are restored
//     ([mvcc.CommitStatus.RestoreFloor]).
//  4. Count replay: the count store is opened ([PagedConfig.OpenCounts]) only
//     now, after redo brought the COUNTS tree and the root-directory page that
//     locates it to their pre-crash state; every COMMIT delta of the log tail
//     then goes through [count.Counts.Replay] (which admits it iff its commit ts
//     is above the counter's lastChangeTS). The scan of step 2 keeps the deltas
//     up to a fixed bound; the log is read a second time when there are more
//     (paged_deltas.go).
//  5. Every loser — an entry of the reconstructed table — is recorded ABORTING
//     in the active-transaction table, registered ABORTING in the
//     commit-status table ([mvcc.CommitStatus.RegisterLoser]) and queued to
//     the rollback pool ([undo.RollbackPool.RecoverLoser]). No loser is undone
//     before RecoverPaged returns (DECISION 4303 on task 3394).
//  6. Interrupted tree releases are completed and the pages of every
//     interrupted bulk load are retired ([btree.Directory.ResumeReleases]:
//     RELEASING root-directory entries, then the index.bin bulk-load anchor
//     slots of storage format §5.2), the caller's [PagedConfig.BeforeReclaim]
//     step runs (the statistics cleanup), and the RETIRED pages of the space
//     maps are queued for freeing ([record.PageReclaimer.Recover]).
//
// Pages are read only through the Pager (bounded cache, bounded I/O): open
// reads the pages the WAL tail touches, the COUNTS entries of replayed deltas,
// the root-directory pages, the index.bin meta page and the pages of the
// interrupted releases and bulk loads, and one space-map page per group of
// dense.bin and index.bin, which keeps D29 (< 1 % of the store's pages)
// independent of the store's size and of the losers' size.

// ErrPagedCorrupt reports a paged store that recovery cannot repair: a WAL
// record, op stream or main data that does not decode or apply, a page that
// fails validation after redo, a checkpoint record missing at the redo
// position, or an active-transaction history that contradicts itself. It
// wraps [pagefile.ErrCorrupt], so errors.Is(err, pagefile.ErrCorrupt) holds
// for every corruption RecoverPaged reports. The store must not open
// (fail-stop, storage format §17).
var ErrPagedCorrupt = fmt.Errorf("recovery: paged store corrupt: %w", pagefile.ErrCorrupt)

// ErrPagedConfig reports a [PagedConfig] that lacks a required component.
var ErrPagedConfig = errors.New("recovery: invalid paged recovery configuration")

// ErrPagedStreams reports a [PagedConfig.Status] that covers fewer undo
// streams than the store's losers and unpurged history occupy (rmp #3740).
// Nothing but redo has run: the open may retry with a table built over the
// stream count the error names, or pass [PagedConfig.TxTables].
var ErrPagedStreams = errors.New("recovery: commit-status table covers fewer undo streams than the store uses")

// PagedConfig carries the components [RecoverPaged] repairs and restores. The
// caller (the store open, task 3448) builds them over the opened data files
// and the paged WAL before the call, and starts the background services —
// rollback pool, purge, page reclaimer, checkpointer — only after it returns.
//
// Every field except LogFS and Acct is required. The Pager's WAL gate must be
// the paged [wal.Writer] opened on the same log (or any gate under which every
// position up to the log's end is durable), because frames dirtied by redo
// may be written back by eviction while recovery runs.
//
// A PagedConfig is a plain value; RecoverPaged does not retain it.
type PagedConfig struct {
	// WALPath is the paged write-ahead log's base path.
	WALPath string
	// LogFS, when non-nil, is the filesystem the log is read through;
	// nil reads the operating-system filesystem.
	LogFS wal.LogFS
	// Pager, Frames and Arena are the page cache: redo faults, latches and
	// rewrites pages through them.
	Pager  *pagecache.Pager
	Frames *pagecache.FrameTable
	Arena  *pagecache.Arena
	// Status is the commit-status table; Clock the MVCC clock it floors.
	// Status must cover every undo stream that holds a loser or unpurged
	// history (paged_streams.go): a smaller table fails RecoverPaged with an
	// error wrapping [ErrPagedStreams]. Leave Status and Rollback nil and set
	// TxTables to have the tables built once that stream count is known.
	Status *mvcc.CommitStatus
	Clock  *mvcc.Clock
	// TxTables, when non-nil, builds the commit-status table and the rollback
	// pool after redo, when the undo directory is current: RecoverPaged calls
	// it once with the number of undo streams the tables must cover at least
	// (0 when no stream holds a loser or unpurged history), and uses the
	// returned table and pool as Status and Rollback (rmp #3740). An error
	// fails RecoverPaged.
	TxTables func(ctx context.Context, streams int) (*mvcc.CommitStatus, *undo.RollbackPool, error)
	// ATT is the live active-transaction table (*checkpoint.ATT); losers are
	// recorded in it as ABORTING.
	ATT undo.ActiveTxTable
	// Rollback is the background rollback pool losers are queued to; it is
	// started by the caller after RecoverPaged returns.
	Rollback *undo.RollbackPool
	// OpenCounts returns the count store the COMMIT deltas are replayed
	// into. RecoverPaged calls it once, at the count-replay step, after redo:
	// the store reaches the COUNTS tree through the root-directory page, which
	// a torn write may have left unreadable until redo installs its full-page
	// image. An error fails RecoverPaged.
	OpenCounts func(ctx context.Context) (*count.Counts, error)
	// Directory is index.bin's root directory; Reclaimer the page reclaimer
	// of dense.bin and index.bin.
	Directory *btree.Directory
	Reclaimer *record.PageReclaimer
	// BeforeReclaim, when non-nil, runs after the interrupted tree releases
	// are completed and before the RETIRED pages are queued (§15.7 step 7a):
	// the store open passes the statistics cleanup
	// (record.StatsStore.Recover), whose retirements must precede
	// [record.PageReclaimer.Recover] so that no page is queued twice. An
	// error fails RecoverPaged.
	BeforeReclaim func(ctx context.Context) error
	// Allocators, when set, are the page allocators of the data files with a
	// space map (nil entries are skipped). Right after redo, each one's
	// extent is raised to cover the highest page redo named in its file
	// (pagefile.Allocator.Cover): the allocators read the file sizes before
	// redo, and a page redo rebuilt past the durable end of a file must be
	// inside the extent before loser rollback, the tree releases and the
	// reclaimer free pages or check page numbers against it. The store open
	// passes every allocator it built.
	Allocators []*pagefile.Allocator
	// Acct, when non-nil, is charged for the recovery-time tables (stream
	// tracking) and the COMMIT deltas kept for the count replay, and released when
	// RecoverPaged returns.
	Acct *memtrack.Account
}

// validate reports the first missing required component.
func (c *PagedConfig) validate() error {
	switch {
	case c == nil:
		return fmt.Errorf("%w: nil configuration", ErrPagedConfig)
	case c.WALPath == "":
		return fmt.Errorf("%w: empty WAL path", ErrPagedConfig)
	case c.Pager == nil || c.Frames == nil || c.Arena == nil:
		return fmt.Errorf("%w: page cache (Pager, Frames, Arena) required", ErrPagedConfig)
	case c.Arena.PageSize() != pagefile.PageSize || c.Arena.NumFrames() != c.Frames.NumFrames():
		return fmt.Errorf("%w: arena does not match the page size or the frame table", ErrPagedConfig)
	case c.Clock == nil || c.ATT == nil:
		return fmt.Errorf("%w: clock and active-transaction table required", ErrPagedConfig)
	case c.TxTables == nil && (c.Status == nil || c.Rollback == nil):
		return fmt.Errorf("%w: commit-status table and rollback pool, or their builder, required", ErrPagedConfig)
	case c.TxTables != nil && (c.Status != nil || c.Rollback != nil):
		return fmt.Errorf("%w: commit-status table and rollback pool given with their builder", ErrPagedConfig)
	case c.OpenCounts == nil:
		return fmt.Errorf("%w: count store opener required", ErrPagedConfig)
	case c.Directory == nil || c.Reclaimer == nil:
		return fmt.Errorf("%w: root directory and page reclaimer required", ErrPagedConfig)
	}
	return nil
}

// PagedStats counts the work of one [RecoverPaged] run. It is a plain value,
// safe for concurrent reads.
type PagedStats struct {
	// Records is the number of v5 records scanned from the redo position.
	Records uint64
	// Images and Inits are the blocks installed from a full-page image and
	// rebuilt from a WILL_INIT op stream.
	Images uint64
	Inits  uint64
	// Applied and Skipped are the op blocks applied and the op blocks skipped
	// by the page-LSN guard.
	Applied uint64
	Skipped uint64
	// Commits is the number of COMMIT records scanned; CountReplays the number
	// of them whose deltas were replayed.
	Commits      uint64
	CountReplays uint64
	// ReclaimQueued is the number of RETIRED pages queued for freeing.
	ReclaimQueued int
}

// PagedOutcome is the state [RecoverPaged] restored.
//
// A PagedOutcome is read-only once returned: it is safe for concurrent reads.
type PagedOutcome struct {
	// TailErr is why the log scan stopped before a clean end: nil, an end that no
	// fsync had covered ([wal.ErrTornFrame]), or damage of durable bytes
	// ([wal.LogDamageError]) — see [PagedOutcome.IsClean].
	TailErr error
	// DiscardedTail describes the end of the log that no fsync had covered and that the
	// open cut off, or nil. After a stop that was not a power failure or a killed process
	// it can be damage: close the store and check it (docs/persistence.md).
	DiscardedTail *wal.DiscardedRange
	// CopyCheck says why the open took the directory for a copy and read every page
	// before redo (wal.CopyReason), or is empty.
	CopyCheck string
	// Losers are the transactions recovery queued for rollback, as recorded
	// ABORTING in the active-transaction table.
	Losers []wal.ATTEntry
	// StreamHighWater holds, per undo stream, the highest txid sequence known
	// to recovery: the checkpoint's high-water raised by every txid of the
	// scanned log. The commit-status table resumes above it.
	StreamHighWater []uint64
	// RedoLSN is P0, the position the scan started at.
	RedoLSN uint64
	// End is the position just past the last valid frame.
	End uint64
	// MaxCommitTS is the clock floor: the checkpoint's max commit timestamp
	// raised by every COMMIT of the scanned log.
	MaxCommitTS uint64
	// Streams is the number of undo streams the store's losers and unpurged
	// history occupy: one more than the highest such stream, 0 for none. The
	// transaction tables cover at least this many (rmp #3740).
	Streams int
	// Stats counts the work done.
	Stats PagedStats
	// CheckpointFound reports whether a CHECKPOINT record with redo LSN P0 was
	// found; false only for a store never checkpointed (P0 = 0).
	CheckpointFound bool
	// EndsAtCheckpoint reports whether the last valid record of the log is
	// that CHECKPOINT record: everything redone was logged while that
	// checkpoint ran (its count fold, commits concurrent with it), so the
	// redo distance is bounded by one checkpoint. The store open skips its
	// end-of-recovery checkpoint then (rmp #3751); any record after it makes
	// the open checkpoint, so the WAL recovery replays never accumulates
	// across reopens.
	EndsAtCheckpoint bool
}

// IsClean reports whether the log ended cleanly: no tail error, or a benign
// unsynced end (records never acknowledged, which the paged writer discards on
// open). It is false when durable bytes of the log are damaged or missing: records
// after them are lost, and the store open refuses the store.
func (o *PagedOutcome) IsClean() bool {
	return o.TailErr == nil || errors.Is(o.TailErr, wal.ErrTornFrame)
}

// RecoverPaged repairs a paged store from its WAL and restores the state its
// open needs (storage format §15.7; see the file comment for the steps). It
// runs once, on one goroutine, before the store serves any reader or writer,
// and before the caller starts the rollback pool, purge, the page reclaimer
// and the checkpointer.
//
// It returns the outcome, possibly not clean ([PagedOutcome.IsClean]), and a
// nil error when recovery completed. It returns an error wrapping
// [ErrPagedCorrupt] (and [pagefile.ErrCorrupt]) for a corrupt record, page or
// history, the Pager's fail-stop error ([pagecache.ErrFailed]) for a page that
// fails verification, [ErrPagedConfig] for an incomplete configuration,
// [pagefile.ErrFormat] when the log has no control file, and ctx's error or an
// I/O error otherwise. On any error the store must not open: frames redo
// dirtied must not be written back (the caller closes the cache without a
// checkpoint). After an error in the redo of a record the Pager has failed, too.
func RecoverPaged(ctx context.Context, cfg *PagedConfig) (*PagedOutcome, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	var (
		log *wal.Log
		err error
	)
	opts := wal.LogOptions{FrameVersion: wal.PagedVersion}
	logCtx := logstart.AtRedoPoint(ctx) // recovery uses no frame below P0
	openLog := func() (*wal.Log, error) {
		if cfg.LogFS != nil {
			return wal.OpenLogFSCtx(logCtx, cfg.LogFS, cfg.WALPath, opts)
		}
		return wal.OpenLogCtx(logCtx, cfg.WALPath, opts)
	}
	if log, err = openLog(); err != nil {
		if isContainerCorruption(err) {
			return nil, fmt.Errorf("%w: open WAL: %w", ErrPagedCorrupt, err)
		}
		return nil, fmt.Errorf("recovery: open paged WAL %q: %w", cfg.WALPath, err)
	}
	defer func() { _ = log.Close() }() // releases nothing today (wal.Log.Close)
	ctl, ok := log.Control()
	if !ok {
		return nil, fmt.Errorf("%w: paged WAL %q has no control file", pagefile.ErrFormat, cfg.WALPath)
	}

	sc, err := newPagedScan(cfg, ctl.CheckpointRedoPos)
	if err != nil {
		return nil, err
	}
	defer sc.release()
	sc.deltas.limit = keptDeltaLimit(ctx)
	out := &PagedOutcome{RedoLSN: sc.p0}
	if err := sc.run(ctx, log); err != nil {
		return nil, err
	}
	if err := coverRedone(cfg.Allocators, sc.rd); err != nil {
		return nil, err
	}
	if err := raiseBounds(ctx, cfg.Pager, cfg.Allocators); err != nil {
		return nil, err
	}
	out.End = sc.end
	out.TailErr = sc.tailErr
	out.CheckpointFound = sc.ckptFound
	out.EndsAtCheckpoint = sc.lastIsCkpt
	out.MaxCommitTS = sc.maxCommitTS
	out.StreamHighWater = sc.highWaters()

	// The streams the transaction tables must cover (rmp #3740), read from
	// the undo directory as redo left it.
	losers, err := sc.losers()
	if err != nil {
		return nil, err
	}
	need, err := streamsNeeded(ctx, undoPages(cfg.Pager), losers)
	if err != nil {
		return nil, err
	}
	sc.deltas.lend(cfg.Acct) // the tables come first
	status, rollback, err := txTables(ctx, cfg, need)
	if err != nil {
		return nil, err
	}
	out.Streams = need

	// Step 5 of §15.7: clock floor and per-stream txid sequences.
	if err := status.RestoreFloor(cfg.Clock, out.MaxCommitTS, out.StreamHighWater); err != nil {
		return nil, fmt.Errorf("%w: restore floors: %w", ErrPagedCorrupt, err)
	}
	// Step 6: count replay, after redo. The count store is opened only now:
	// its tree is reached through pages redo may just have repaired.
	counts, err := cfg.OpenCounts(ctx)
	if err != nil {
		return nil, fmt.Errorf("recovery: open count store: %w", err)
	}
	if err := sc.replayCounts(ctx, counts, openLog); err != nil {
		return nil, err
	}
	// Step 7: losers.
	for _, e := range losers {
		if err := registerLoser(cfg.ATT, status, rollback, e); err != nil {
			return nil, err
		}
	}
	out.Losers = losers
	// Step 7a: interrupted releases, then the retired pages.
	if err := cfg.Directory.ResumeReleases(ctx); err != nil {
		return nil, fmt.Errorf("recovery: resume tree releases: %w", err)
	}
	if cfg.BeforeReclaim != nil {
		if err := cfg.BeforeReclaim(ctx); err != nil {
			return nil, fmt.Errorf("recovery: before queueing retired pages: %w", err)
		}
	}
	n, err := cfg.Reclaimer.Recover(ctx)
	if err != nil {
		return nil, fmt.Errorf("recovery: queue retired pages: %w", err)
	}
	sc.stats.ReclaimQueued = n
	out.Stats = sc.stats

	metrics.IncCounterContext(ctx, "store.recovery.paged.records", sc.stats.Records)
	metrics.IncCounterContext(ctx, "store.recovery.paged.images", sc.stats.Images)
	metrics.IncCounterContext(ctx, "store.recovery.paged.applied", sc.stats.Applied)
	metrics.IncCounterContext(ctx, "store.recovery.paged.skipped", sc.stats.Skipped)
	metrics.IncCounterContext(ctx, "store.recovery.paged.losers", uint64(len(losers)))
	if !out.IsClean() {
		metrics.IncCounterContext(ctx, "store.recovery.paged.unclean", 1)
	}
	return out, nil
}

// raiseBounds tells the pager and the allocators which pages must have been written, from
// the meta pages as redo left them (storage format §1.8). Until then a page of zeros is
// accepted: the log may still initialise it.
func raiseBounds(ctx context.Context, p *pagecache.Pager, allocs []*pagefile.Allocator) error {
	var page [pagefile.PageSize / 8]uint64
	for _, k := range pagefile.FileKinds() {
		if err := p.ReadPage(ctx, k, pagefile.MetaPageNo, &page); err != nil {
			return fmt.Errorf("recovery: read %s meta page: %w", k, err)
		}
		if h := pagefile.HeaderFromWords([4]uint64(page[:4])); h.Type != pagefile.PageTypeMeta {
			return fmt.Errorf("%w: %w", ErrPagedCorrupt, &pagefile.CorruptError{File: k, Page: pagefile.MetaPageNo, Reason: "page 1 is not a meta page"})
		}
		word, ok := pagefile.MetaSlotWord(pagefile.BoundSlot(k))
		if !ok {
			return fmt.Errorf("recovery: meta slot %d of %s out of range", pagefile.BoundSlot(k), k)
		}
		p.RaiseBound(k, page[word])
		for _, a := range allocs {
			if a != nil && a.Kind() == k {
				a.RaiseMapGroups(page[word])
			}
		}
	}
	return nil
}

// coverRedone raises the extent of every allocator in allocs to cover the
// highest page redo named in its file.
func coverRedone(allocs []*pagefile.Allocator, rd *redoer) error {
	for _, a := range allocs {
		if a == nil {
			continue
		}
		k := a.Kind()
		if !k.Valid() || rd.named[k] == 0 {
			continue
		}
		if err := a.Cover(rd.named[k] - 1); err != nil {
			return fmt.Errorf("recovery: extend %s over the pages redo rebuilt: %w", k, err)
		}
	}
	return nil
}

// registerLoser records loser e ABORTING in the active-transaction table and in
// the commit-status table, then queues its rollback (§15.7 step 7). The order
// is the one undo.RollbackPool.RecoverLoser requires.
func registerLoser(att undo.ActiveTxTable, status *mvcc.CommitStatus, rollback *undo.RollbackPool, e wal.ATTEntry) error {
	e.State = wal.ATTAborting
	e.Shard = 0
	att.LockTx(e.TxID)
	err := att.SetLocked(e)
	att.UnlockTx(e.TxID)
	if err != nil {
		return fmt.Errorf("%w: record loser %#x ABORTING: %w", ErrPagedCorrupt, e.TxID, err)
	}
	if err := status.RegisterLoser(e.TxID); err != nil {
		return fmt.Errorf("%w: register loser %#x: %w", ErrPagedCorrupt, e.TxID, err)
	}
	if err := rollback.RecoverLoser(e); err != nil {
		return fmt.Errorf("recovery: queue rollback of loser %#x: %w", e.TxID, err)
	}
	return nil
}

// isContainerCorruption reports whether err is a WAL container error that is
// corruption wherever it occurs (fail-stop), as opposed to a final frame that
// failed its checksum or decode (an unclean end) or a benign torn tail.
func isContainerCorruption(err error) bool {
	return errors.Is(err, wal.ErrTornFrameMasksData) ||
		errors.Is(err, wal.ErrTornSegment) ||
		errors.Is(err, wal.ErrSegmentGap) ||
		errors.Is(err, wal.ErrSegmentHeader) ||
		errors.Is(err, wal.ErrSegmentLength) ||
		errors.Is(err, wal.ErrFramePosition) ||
		errors.Is(err, wal.ErrPrevLink) ||
		errors.Is(err, wal.ErrForeignStore) ||
		errors.Is(err, wal.ErrMissingControl) ||
		errors.Is(err, wal.ErrControlCorrupt)
}

// isUncleanTail reports whether err is a final frame recovery cannot read —
// a checksum mismatch, a bad magic, an unsupported version or an oversized
// length — which ends the log not cleanly.
func isUncleanTail(err error) bool {
	if _, damaged := errors.AsType[*wal.LogDamageError](err); damaged {
		return true
	}
	return errors.Is(err, wal.ErrCRCMismatch) || errors.Is(err, wal.ErrHeaderCRC) ||
		errors.Is(err, wal.ErrBadMagic) ||
		errors.Is(err, wal.ErrUnsupportedVersion) ||
		errors.Is(err, wal.ErrFrameTooLarge)
}

// pagedCorrupt builds a corruption error for the record at pos.
func pagedCorrupt(pos uint64, reason string, cause error) error {
	if cause == nil {
		return fmt.Errorf("%w: record at %d: %s", ErrPagedCorrupt, pos, reason)
	}
	return fmt.Errorf("%w: record at %d: %s: %w", ErrPagedCorrupt, pos, reason, cause)
}
