package record

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// maxInitPages bounds the pages one record initialises: a record has at most 255 blocks.
const maxInitPages = 200

// initBlockBytes bounds the WAL space of one page initialised with a header only: its
// block reference and its INIT op.
const initBlockBytes = wal.BlockRefBytes + 32

// PageInitConfig configures [NewPageInit]. Every field is required.
//
// A PageInitConfig is a plain value; NewPageInit keeps the pointers.
type PageInitConfig struct {
	Pager  *pagecache.Pager
	Frames *pagecache.FrameTable
	Arena  *pagecache.Arena
	Logger *pagecache.PageLogger
	WAL    *wal.Writer
}

// PageInit raises the meta slots that say which pages of a file have been written, and
// initialises those pages in the same record (docs/storage-format-v1.md §1.8): so no
// crash leaves one of them without its header.
//
// PageInit is safe for concurrent use: raises of one file serialise on its meta page.
type PageInit struct {
	io     frameIO
	logger *pagecache.PageLogger
	wal    *wal.Writer
	pool   sync.Pool // *initScratch
}

// initScratch is the per-call memory of one record.
type initScratch struct {
	log     pagecache.LogBuffer
	meta    wal.OpBuffer
	init    wal.OpBuffer
	main    []byte
	credits wal.Credits
	changes []pagecache.PageChange
}

// NewPageInit returns a PageInit over cfg.
func NewPageInit(cfg PageInitConfig) (*PageInit, error) {
	if cfg.Pager == nil || cfg.Frames == nil || cfg.Arena == nil || cfg.Logger == nil || cfg.WAL == nil {
		return nil, fmt.Errorf("%w: page initialiser needs a pager, frames, arena, logger and WAL", ErrInvalidConfig)
	}
	p := &PageInit{
		io:     frameIO{pager: cfg.Pager, frames: cfg.Frames, arena: cfg.Arena},
		logger: cfg.Logger,
		wal:    cfg.WAL,
	}
	p.pool.New = func() any { return new(initScratch) }
	return p, nil
}

// initStep is one record of a raise: the new value of the slot, and the pages
// [first, end) that it covers for the first time.
type initStep struct {
	header     pagefile.PageHeader
	slot       uint64
	first, end uint64
}

// RaiseHighWater raises the id high-water of kind to at least hw, and writes the header of
// every record page that then holds an id below it. It logs nothing when the slot is
// there already.
func (p *PageInit) RaiseHighWater(ctx context.Context, kind pagefile.IDKind, hw uint64) error {
	k := kind.FileKind()
	h := pagefile.PageHeader{Type: pagefile.PageTypeNodeRecords, FormatVersion: pagefile.PageFormatVersion}
	if k == pagefile.FileKindRels {
		h.Type = pagefile.PageTypeRelRecords
	}
	end := pagefile.RecordPagesEnd(k, hw)
	return p.raise(ctx, k, wal.SysMetaSet, hw, func(cur uint64) initStep {
		st := initStep{header: h, slot: hw, first: pagefile.RecordPagesEnd(k, cur), end: end}
		if st.end-st.first > maxInitPages {
			// Part of the way: up to the first id of the page after the last one.
			st.end = st.first + maxInitPages
			st.slot = (st.end - pagefile.RecordPagesEnd(k, 0)) * kind.ExtentIDs()
		}
		return st
	})
}

// InitGroup writes the SPACE_MAP page of every group of file k up to group g that has
// none. It is [pagefile.AllocatorConfig.InitGroup].
func (p *PageInit) InitGroup(ctx context.Context, k pagefile.FileKind, g uint64) error {
	return p.raise(ctx, k, wal.SysMapInit, g+1, func(cur uint64) initStep {
		page := pagefile.SpaceMapPageOf(cur)
		return initStep{header: pagefile.SpaceMapHeader(cur), slot: cur + 1, first: page, end: page + 1}
	})
}

// raise logs steps until the bound slot of file k is at least want.
func (p *PageInit) raise(ctx context.Context, k pagefile.FileKind, kind wal.SysKind, want uint64, next func(cur uint64) initStep) error {
	sc, _ := p.pool.Get().(*initScratch)
	if sc == nil {
		sc = new(initScratch)
	}
	defer p.pool.Put(sc)
	for {
		done, err := p.step(ctx, sc, k, kind, want, next)
		if err != nil || done {
			return err
		}
	}
}

// step logs one record of a raise. done reports that the slot is at least want.
//
// It latches the meta page first and the new pages after it, outside the order of §15.1.
// That is safe: no writer holds a page above the slot, because no id or page of it has
// been handed out, and a reader that fills one waits for no other latch.
func (p *PageInit) step(ctx context.Context, sc *initScratch, k pagefile.FileKind, kind wal.SysKind, want uint64, next func(cur uint64) initStep) (done bool, err error) {
	slot := pagefile.BoundSlot(k)
	word, ok := pagefile.MetaSlotWord(slot)
	if !ok {
		return false, fmt.Errorf("%w: meta slot %d", ErrInvalidConfig, slot)
	}
	if err := p.wal.AcquireCredits(ctx, &sc.credits, freeIDRecordCredits+maxInitPages*initBlockBytes); err != nil {
		return false, fmt.Errorf("record: page initialisation credits: %w", err)
	}
	defer p.wal.ReleaseCredits(&sc.credits)
	mf, err := p.io.latchX(ctx, k, pagefile.MetaPageNo)
	if err != nil {
		return false, err
	}
	sc.changes = append(sc.changes[:0], pagecache.PageChange{Frame: mf})
	defer func() {
		for _, c := range sc.changes {
			p.io.frames.ExclusiveRelease(c.Frame)
		}
	}()
	w := p.io.arena.Words(mf)
	var hw [4]uint64
	for i := range hw {
		hw[i] = atomic.LoadUint64(&w[i])
	}
	if h := pagefile.HeaderFromWords(hw); h.Type != pagefile.PageTypeMeta {
		return false, &pagefile.CorruptError{File: k, Page: pagefile.MetaPageNo, Reason: "meta page has another page type"}
	}
	cur := atomic.LoadUint64(&w[word])
	if cur >= want {
		return true, nil
	}
	st := next(cur)
	p.logger.ResetOps(&sc.init)
	sc.init.Init(uint8(st.header.Type), st.header.Owner, nil)
	initOps, err := sc.init.Bytes()
	if err != nil {
		return false, err
	}
	p.logger.ResetOps(&sc.meta)
	sc.meta.MetaSet(uint8(slot), st.slot) //nolint:gosec // G115: BoundSlot returns a slot below MetaSlots
	metaOps, err := sc.meta.Bytes()
	if err != nil {
		return false, err
	}
	sc.changes[0].Ops = metaOps
	// Everything that can fail comes before the first change: a page of zeros that is
	// released here is as it was.
	for pg := st.first; pg < st.end; pg++ {
		f, err := p.io.pager.NewPage(ctx, k, pg)
		if err != nil {
			return false, err
		}
		sc.changes = append(sc.changes, pagecache.PageChange{Frame: f, Ops: initOps, WillInit: true})
	}
	header := st.header.Words()
	for _, c := range sc.changes[1:] {
		p.logger.BeginChange(c.Frame)
		p.io.arena.StoreWords(c.Frame, 1, header[1:])
	}
	p.logger.BeginChange(mf)
	atomic.StoreUint64(&w[word], st.slot)
	sc.main = wal.AppendSysMain(sc.main[:0], kind, nil)
	rec := pagecache.PageRecord{Type: wal.RecSys, Main: sc.main, Changes: sc.changes}
	if _, err := p.logger.LogWith(&sc.credits, &sc.log, &rec); err != nil {
		// The frames hold a change the log does not: fail-stop, as
		// pagecache.PageLogger.Log requires.
		return false, fmt.Errorf("record: raise meta slot %d of %s to %d: %w", slot, k, st.slot, err)
	}
	p.io.pager.RaiseBound(k, st.slot)
	return st.slot >= want, nil
}

// checkMapPage checks that the latched page with words w is the SPACE_MAP page of group g.
func checkMapPage(w []uint64, k pagefile.FileKind, mapPage, g uint64) error {
	h := pagefile.HeaderFromWords([4]uint64{atomic.LoadUint64(&w[0]), atomic.LoadUint64(&w[1]), atomic.LoadUint64(&w[2]), atomic.LoadUint64(&w[3])})
	if h.Type != pagefile.PageTypeSpaceMap || h.Owner != g {
		return &pagefile.CorruptError{File: k, Page: mapPage, Reason: "space-map page has a wrong type or owner"}
	}
	return nil
}
