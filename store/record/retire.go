package record

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Chains too large to be freed in the record that drops their last reference: a statistics
// generation (statsgen.go) and a record version with many or long values (recpurge.go) leave
// in three steps, each in records of bounded size (docs/storage-format-v1.md §15.6):
//
//  1. SYS PAGE_RETIRE records mark every page RETIRED (retireProps). The reference still
//     stands, the content stays, and the allocator never hands out a RETIRED page, so the
//     step can be repeated after a crash.
//  2. One record drops the reference.
//  3. SYS PAGE_FREE records free the pages (freeRetiredGroup, reclaim.go).

// retireProps marks pages of props.bin RETIRED in SYS PAGE_RETIRE records,
// one per space-map page and at most reclaimBatch pages each; a page
// already RETIRED is skipped (a retirement a crash interrupted), any state
// but ALLOCATED or RETIRED is corruption. The caller drops the last reference to the
// pages afterwards, and frees them last.
func (e *sysEnv) retireProps(ctx context.Context, pages []uint64) error {
	sorted := slices.Clone(pages)
	slices.Sort(sorted)
	_, err := eachMapGroup(slices.Compact(sorted), func(mp uint64, group []uint64) error {
		return e.retireGroup(ctx, mp, group)
	})
	return err
}

// eachMapGroup calls do with groups of the sorted props.bin pages: each group is on one
// SPACE_MAP page, mapPage, and has at most reclaimBatch pages. It stops at an error and
// returns the pages do has not been called for successfully.
func eachMapGroup(pages []uint64, do func(mapPage uint64, group []uint64) error) (rest []uint64, err error) {
	for len(pages) > 0 {
		_, mp, _, ok := pagefile.SpaceMapLocate(pagefile.FileKindProps, pages[0])
		if !ok {
			return pages, chainCorrupt(pages[0], "chain page outside the space map")
		}
		n := 1
		for n < len(pages) && n < reclaimBatch {
			if _, m, _, _ := pagefile.SpaceMapLocate(pagefile.FileKindProps, pages[n]); m != mp {
				break
			}
			n++
		}
		if err := do(mp, pages[:n]); err != nil {
			return pages, err
		}
		pages = pages[n:]
	}
	return nil, nil
}

// retireGroup marks pages, all on SPACE_MAP page mp, RETIRED in one SYS
// PAGE_RETIRE record: credits first, then the map page's exclusive latch,
// every field checked before any change.
func (e *sysEnv) retireGroup(ctx context.Context, mp uint64, pages []uint64) error {
	var cr wal.Credits
	if err := e.wal.AcquireCredits(ctx, &cr, pageFreeCredits); err != nil {
		return err
	}
	defer e.wal.ReleaseCredits(&cr)
	mf, err := e.latchX(ctx, pagefile.FileKindProps, mp)
	if err != nil {
		return err
	}
	defer e.frames.ExclusiveRelease(mf)
	w := e.arena.Words(mf)
	change := pages[:0:0]
	for i, p := range pages {
		g, _, idx, _ := pagefile.SpaceMapLocate(pagefile.FileKindProps, p)
		if i == 0 {
			if err := checkMapHeader(w, pagefile.FileKindProps, mp, g); err != nil {
				return err
			}
		}
		word, shift, ok := pagefile.SpaceMapField(idx)
		if !ok {
			return chainCorrupt(mp, "space-map field out of range")
		}
		switch pagefile.SpaceCodeAt(atomic.LoadUint64(&w[word]), shift) {
		case pagefile.SpaceAllocated:
			change = append(change, p)
		case pagefile.SpaceRetired:
		default:
			return chainCorrupt(p, "retired chain page is not ALLOCATED in the space map")
		}
	}
	if len(change) == 0 {
		return nil
	}
	var ops wal.OpBuffer
	e.logger.ResetOps(&ops)
	type saved struct {
		word int
		old  uint64
	}
	undo := make([]saved, 0, len(change))
	e.logger.BeginChange(mf)
	for _, p := range change {
		_, _, idx, _ := pagefile.SpaceMapLocate(pagefile.FileKindProps, p)
		word, shift, _ := pagefile.SpaceMapField(idx)
		old := atomic.LoadUint64(&w[word])
		undo = append(undo, saved{word: word, old: old})
		atomic.StoreUint64(&w[word], pagefile.WithSpaceCode(old, shift, pagefile.SpaceRetired))
		ops.MapSet(idx, uint8(pagefile.SpaceRetired))
	}
	restore := func() {
		for i := len(undo) - 1; i >= 0; i-- {
			atomic.StoreUint64(&w[undo[i].word], undo[i].old)
		}
	}
	b, err := ops.Bytes()
	if err != nil {
		restore()
		return err
	}
	changes := [1]pagecache.PageChange{{Frame: mf, Ops: b}}
	rec := pagecache.PageRecord{Type: wal.RecSys, Main: wal.AppendSysMain(nil, wal.SysPageRetire, nil), Changes: changes[:]}
	var buf pagecache.LogBuffer
	if _, err := e.logger.LogWith(&cr, &buf, &rec); err != nil {
		restore()
		return fmt.Errorf("record: log page retirement: %w", err)
	}
	return nil
}
