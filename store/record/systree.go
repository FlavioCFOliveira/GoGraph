package record

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// This file holds the page-cache plumbing shared by the token store
// (tokens.go), the schema store (schema.go) and the statistics store
// (statsgen.go): opening their system trees of index.bin and reading and
// changing the slots of a data file's meta page (docs/storage-format-v1.md
// §5.2, §12.1, §14.4).

// sysRecordCredits is the WAL credit a token or schema store takes, holding no
// latch, before each record it logs (§15.1, 3390 C8). Every such record has at
// most three blocks (two B+tree leaves and the meta page, or a chain page and
// its space-map page), so it is bounded by MaxWriteRecordBytes (§14.7: three
// full-page images and their block references fit it), plus the frame header.
const sysRecordCredits = wal.MaxWriteRecordBytes + wal.PagedHeaderSize

// sysEnv is the page cache, logger and WAL of index.bin as the token and
// schema stores use them. It holds no mutable state.
type sysEnv struct {
	pager  *pagecache.Pager
	frames *pagecache.FrameTable
	arena  *pagecache.Arena
	logger *pagecache.PageLogger
	wal    *wal.Writer
}

// validate reports a missing component or an arena of the wrong page size.
func (e *sysEnv) validate(what string) error {
	if e.pager == nil || e.frames == nil || e.arena == nil || e.logger == nil || e.wal == nil {
		return fmt.Errorf("%w: %s needs a pager, frame table, arena, page logger and WAL", ErrInvalidConfig, what)
	}
	if e.arena.PageSize() != pagefile.PageSize {
		return fmt.Errorf("%w: arena page size %d is not %d", ErrInvalidConfig, e.arena.PageSize(), pagefile.PageSize)
	}
	return nil
}

// sysOpenTree returns system tree id of dir, creating it (one SMO record,
// §12.1) the first time a store opens it. A concurrent creation is tolerated.
func sysOpenTree(ctx context.Context, dir *btree.Directory, id uint32) (*btree.Tree, error) {
	t, err := dir.Open(ctx, id)
	if err == nil {
		return t, nil
	}
	if !errors.Is(err, btree.ErrTreeNotFound) {
		return nil, err
	}
	d, ok := btree.SystemDescriptor(id)
	if !ok {
		return nil, fmt.Errorf("%w: tree %d is not a system tree", ErrInvalidConfig, id)
	}
	if err := dir.Create(ctx, id, d); err != nil && !errors.Is(err, btree.ErrTreeExists) {
		return nil, err
	}
	return dir.Open(ctx, id)
}

// sysMetaCorrupt returns the corruption error of index.bin's meta page.
func sysMetaCorrupt(reason string) error {
	return metaCorruptOf(pagefile.FileKindIndex, reason)
}

// metaCorruptOf returns the corruption error of the meta page of data file k.
func metaCorruptOf(k pagefile.FileKind, reason string) error {
	return &pagefile.CorruptError{File: k, Page: pagefile.MetaPageNo, Reason: reason}
}

// readMetaSlots copies a consistent image of index.bin's meta page and returns
// the values of slots, in order, into dst. The page must be an initialised
// meta page (§5.2); anything else is corruption.
func (e *sysEnv) readMetaSlots(ctx context.Context, slots []int, dst []uint64) error {
	return e.readMetaSlotsOf(ctx, pagefile.FileKindIndex, slots, dst)
}

// readMetaSlotsOf is readMetaSlots for the meta page of data file k.
func (e *sysEnv) readMetaSlotsOf(ctx context.Context, k pagefile.FileKind, slots []int, dst []uint64) error {
	var words [pagefile.PageSize / 8]uint64
	if err := e.pager.ReadPage(ctx, k, pagefile.MetaPageNo, &words); err != nil {
		return err
	}
	h := pagefile.HeaderFromWords([4]uint64{words[0], words[1], words[2], words[3]})
	if h.Type != pagefile.PageTypeMeta || h.FormatVersion != pagefile.PageFormatVersion {
		return metaCorruptOf(k, "page 1 is not a meta page")
	}
	for i, slot := range slots {
		w, ok := pagefile.MetaSlotWord(slot)
		if !ok {
			return fmt.Errorf("%w: meta slot %d", ErrInvalidConfig, slot)
		}
		dst[i] = words[w]
	}
	return nil
}

// latchX makes page of file k resident and returns its frame with the
// exclusive latch held and the binding checked
// ([pagecache.Pager.LatchExclusive], FINDING 4651).
func (e *sysEnv) latchX(ctx context.Context, k pagefile.FileKind, page uint64) (uint32, error) {
	return e.pager.LatchExclusive(ctx, k, page)
}

// sysMetaEdit is one META_SET applied to index.bin's meta page under its
// exclusive latch, not yet logged.
type sysMetaEdit struct {
	env   *sysEnv
	words []uint64
	frame uint32
	word  int
	old   uint64
}

// setMeta latches index.bin's meta page exclusively (the last latch of its
// record, §15.1: shared metadata pages after tree pages), checks that slot
// still holds want — every writer of the slot serialises on its store's
// semaphore, so a different value is corruption — marks the frame dirty,
// stores v with an atomic store (§1.3) and returns the edit and the block's
// change (one META_SET op built in ops). The caller logs the change in its
// record and defers [sysMetaEdit.done], which it tells whether it was logged.
func (e *sysEnv) setMeta(ctx context.Context, slot int, want, v uint64, ops *wal.OpBuffer) (*sysMetaEdit, pagecache.PageChange, error) {
	return e.setMetaOf(ctx, pagefile.FileKindIndex, slot, want, v, ops)
}

// setMetaOf is setMeta for the meta page of data file k.
func (e *sysEnv) setMetaOf(ctx context.Context, k pagefile.FileKind, slot int, want, v uint64, ops *wal.OpBuffer) (*sysMetaEdit, pagecache.PageChange, error) {
	w, ok := pagefile.MetaSlotWord(slot)
	if !ok {
		return nil, pagecache.PageChange{}, fmt.Errorf("%w: meta slot %d", ErrInvalidConfig, slot)
	}
	f, err := e.latchX(ctx, k, pagefile.MetaPageNo)
	if err != nil {
		return nil, pagecache.PageChange{}, err
	}
	held := false
	defer func() {
		if !held {
			e.frames.ExclusiveRelease(f)
		}
	}()
	words := e.arena.Words(f)
	h := pagefile.HeaderFromWords([4]uint64{
		atomic.LoadUint64(&words[0]), atomic.LoadUint64(&words[1]),
		atomic.LoadUint64(&words[2]), atomic.LoadUint64(&words[3]),
	})
	if h.Type != pagefile.PageTypeMeta {
		return nil, pagecache.PageChange{}, metaCorruptOf(k, "page 1 is not a meta page")
	}
	cur := atomic.LoadUint64(&words[w])
	if cur != want {
		return nil, pagecache.PageChange{}, metaCorruptOf(k, "meta slot changed outside its store")
	}
	e.logger.ResetOps(ops)
	ops.MetaSet(uint8(slot), v) //nolint:gosec // G115: slot < pagefile.MetaSlots, checked by MetaSlotWord
	b, err := ops.Bytes()
	if err != nil {
		return nil, pagecache.PageChange{}, err
	}
	e.logger.BeginChange(f)
	atomic.StoreUint64(&words[w], v)
	held = true
	return &sysMetaEdit{env: e, words: words, frame: f, word: w, old: cur}, pagecache.PageChange{Frame: f, Ops: b}, nil
}

// done ends the edit: when its record was not logged (*logged false: an error, or
// a panic before it) the slot gets its old value back, so the frame holds exactly
// the logged state; the latch is released either way. It is deferred.
func (m *sysMetaEdit) done(logged *bool) {
	if !*logged {
		atomic.StoreUint64(&m.words[m.word], m.old)
	}
	m.env.frames.ExclusiveRelease(m.frame)
}

// logMetaSet logs one redo-only SYS META_SET record (§14.5, sysKind 2,
// txid 0) advancing slot from want to v. It takes the record's WAL credits
// before it latches the meta page.
func (e *sysEnv) logMetaSet(ctx context.Context, slot int, want, v uint64) error {
	return e.logMetaSetOf(ctx, pagefile.FileKindIndex, slot, want, v)
}

// logMetaSetOf is logMetaSet for the meta page of data file k.
func (e *sysEnv) logMetaSetOf(ctx context.Context, k pagefile.FileKind, slot int, want, v uint64) error {
	_, err := e.logMetaSetAt(ctx, k, slot, want, v)
	return err
}

// logMetaSetAt is logMetaSetOf returning the record's LSN, for a caller that
// must make the record durable before it acts on the new value.
func (e *sysEnv) logMetaSetAt(ctx context.Context, k pagefile.FileKind, slot int, want, v uint64) (int64, error) {
	var cr wal.Credits
	if err := e.wal.AcquireCredits(ctx, &cr, sysRecordCredits); err != nil {
		return 0, err
	}
	defer e.wal.ReleaseCredits(&cr)
	var ops wal.OpBuffer
	me, change, err := e.setMetaOf(ctx, k, slot, want, v, &ops)
	if err != nil {
		return 0, err
	}
	logged := false
	defer me.done(&logged)
	var buf pagecache.LogBuffer
	changes := [1]pagecache.PageChange{change}
	rec := pagecache.PageRecord{
		Type:    wal.RecSys,
		Main:    wal.AppendSysMain(nil, wal.SysMetaSet, nil),
		Changes: changes[:],
	}
	lsn, err := e.logger.LogWith(&cr, &buf, &rec)
	logged = err == nil
	return lsn, err
}

// sysNextID returns the first id to allocate from a token or schema
// high-water slot: ids start at 1 (0 means "none" in §12.3 and §12.7).
func sysNextID(hw uint64) uint64 {
	return max(hw, 1)
}
