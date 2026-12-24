package recovery

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Undo streams a recovery must serve (rmp #3740; storage format §13.2:
// "Capacity is always 4 096 streams; purge visits every non-empty entry").
//
// The stream count of a store is an open option, not a format constant: a
// store may reopen with fewer streams than it ran with. The transactions on
// the streams above the new count still need the commit-status table (a
// loser is registered ABORTING on its own stream), the rollback pool and
// purge (their unpurged history and undo pages). So once redo has brought
// the undo directory to its pre-crash state, recovery derives the number of
// streams the open must cover — one more than the highest stream that holds
// a loser or work purge has not finished — and the store open builds its
// transaction tables over at least that many streams, handing only its
// configured streams to new transactions ([mvcc.CommitStatusConfig.Serve]).

// pageReader reads page page of undo.bin into img: [pagecache.Pager.ReadPage]
// bound to pagefile.FileKindUndo.
type pageReader func(ctx context.Context, page uint64, img *[pagefile.PageSize / 8]uint64) error

// undoPages returns the pageReader of pager.
func undoPages(pager *pagecache.Pager) pageReader {
	return func(ctx context.Context, page uint64, img *[pagefile.PageSize / 8]uint64) error {
		return pager.ReadPage(ctx, pagefile.FileKindUndo, page, img)
	}
}

// streamsNeeded returns one more than the highest undo stream that holds a
// loser of losers or a directory entry with work left for purge, or 0 when
// none does. It reads the nine UNDO_DIRECTORY pages and, for a used stream
// above the highest loser, its tail page's header, walking down from the last
// stream so the reads stop at the first busy one.
//
// A stream has no work left when its entry is empty, or when its head is the
// append position at the end of its tail page and no page before it remains
// to free (freeFromPage is the tail page); anything else — a head naming an
// unpurged TXHDR, a deferred advance (D646), pages left to free, an entry
// written before freeFromPage existed — counts as work, which errs towards
// covering a stream. Malformed pages and entries are corruption.
func streamsNeeded(ctx context.Context, read pageReader, losers []wal.ATTEntry) (int, error) {
	need := 0
	for _, e := range losers {
		need = max(need, mvcc.TxIDStream(e.TxID)+1)
	}
	var img [pagefile.PageSize / 8]uint64
	dirPage := uint64(0)
	for s := undo.MaxStreams - 1; s >= need; s-- {
		page, off := undo.DirLocation(s)
		if page != dirPage {
			if err := readDirPage(ctx, read, page, &img); err != nil {
				return 0, err
			}
			dirPage = page
		}
		ew := [4]uint64{img[off/8], img[off/8+1], img[off/8+2], img[off/8+3]}
		e, err := undo.DecodeDirEntry(ew, page)
		if err != nil {
			return 0, fmt.Errorf("%w: undo stream %d: %w", ErrPagedCorrupt, s, err)
		}
		if e.TailPage == 0 {
			continue
		}
		busy, err := streamBusy(ctx, read, e)
		if err != nil {
			return 0, fmt.Errorf("undo stream %d: %w", s, err)
		}
		if busy {
			return s + 1, nil
		}
	}
	return need, nil
}

// readDirPage reads UNDO_DIRECTORY page page into img and checks its header:
// an all-zero header (the page was never initialised) must come with an
// all-zero page, any other header must be the directory page's.
func readDirPage(ctx context.Context, read pageReader, page uint64, img *[pagefile.PageSize / 8]uint64) error {
	if err := read(ctx, page, img); err != nil {
		return fmt.Errorf("recovery: read undo directory page %d: %w", page, err)
	}
	hw := [4]uint64{img[0], img[1], img[2], img[3]}
	if hw == ([4]uint64{}) {
		for _, w := range img[4:] {
			if w != 0 {
				return fmt.Errorf("%w: undo directory page %d holds entries without a header", ErrPagedCorrupt, page)
			}
		}
		return nil
	}
	if h := pagefile.HeaderFromWords(hw); h.Type != pagefile.PageTypeUndoDirectory || h.Owner != page-undo.DirFirstPage {
		return fmt.Errorf("%w: undo directory page %d has a wrong type or owner", ErrPagedCorrupt, page)
	}
	return nil
}

// streamBusy reports whether the stream of directory entry e has work left
// for purge (see [streamsNeeded]).
func streamBusy(ctx context.Context, read pageReader, e undo.DirEntry) (bool, error) {
	if e.Head.Page() != e.TailPage || e.FreeFrom != e.TailPage {
		return true, nil
	}
	var img [pagefile.PageSize / 8]uint64
	if err := read(ctx, e.TailPage, &img); err != nil {
		return false, fmt.Errorf("recovery: read undo tail page %d: %w", e.TailPage, err)
	}
	h := pagefile.HeaderFromWords([4]uint64{img[0], img[1], img[2], img[3]})
	if h.Type != pagefile.PageTypeUndo {
		return false, fmt.Errorf("%w: undo tail page %d is not an undo page", ErrPagedCorrupt, e.TailPage)
	}
	return e.Head.Offset() != h.Lower, nil
}

// txTables returns the commit-status table and rollback pool recovery uses
// once it knows that need undo streams hold losers or unpurged history:
// those [PagedConfig.TxTables] builds, or the static [PagedConfig.Status] and
// [PagedConfig.Rollback], refused with [ErrPagedStreams] when the table
// covers fewer than need streams.
func txTables(ctx context.Context, cfg *PagedConfig, need int) (*mvcc.CommitStatus, *undo.RollbackPool, error) {
	status, rollback := cfg.Status, cfg.Rollback
	if cfg.TxTables != nil {
		var err error
		if status, rollback, err = cfg.TxTables(ctx, need); err != nil {
			return nil, nil, fmt.Errorf("recovery: build the transaction tables over %d undo streams: %w", need, err)
		}
		if status == nil || rollback == nil {
			return nil, nil, fmt.Errorf("%w: the transaction-table builder returned no table or pool", ErrPagedConfig)
		}
	}
	if need > status.Streams() {
		return nil, nil, fmt.Errorf("%w: %d undo streams in use, the table covers %d", ErrPagedStreams, need, status.Streams())
	}
	return status, rollback, nil
}
