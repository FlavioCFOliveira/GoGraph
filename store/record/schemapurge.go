package record

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Purge of dropped schema definitions (sprint 382 task 3435, the gap of 3434
// NOTE 4861; docs/storage-format-v1.md §12.3, §14.5 PURGE REMOVE, §15.6; 3418
// NOTE 4537).
//
// A committed DROP leaves the definition's DELETED version as the head of its
// SCHEMA entry and an UPDATE undo record (target kind SCHEMA) with FlagDelete
// and FlagPurgeAction. Once the dropping transaction T is at or below the
// horizon, [SchemaPurger] frees what the definition held, under the guard
// "the SCHEMA head is T's delete stamp" ([VersionGuard]):
//
//  1. the backing index tree, when the definition names one and no other
//     SCHEMA entry names it: btree.Directory.Drop (one SMO record; already
//     DROPPED is accepted). Its release, btree.Directory.Release (SMO
//     RELEASING, SYS PAGE_RETIRE of every page, SMO clear; the pages go to the
//     reclaimer), follows at the end of a pass, once no unfinished rollback
//     can name the tree ([SchemaPurger.AfterPass], treerelease.go). Release is
//     resumable on a RELEASING entry, and a cleared entry (ErrTreeNotFound)
//     means an earlier run, or Directory.ResumeReleases at open, completed it;
//  2. the SCHEMA entry and its text chain, in ONE PURGE REMOVE record (txid
//     T): the SCHEMA leaf, then the props.bin SPACE_MAP pages of the chain
//     pages it frees (MAP_SET FREE), in the latch order of §15.1.
//
// Step 2 is last and removes what the guard reads, so a re-run — after a
// crash, a ctx cancellation or a busy latch between the steps — repeats step 1
// idempotently and completes step 2; once step 2 is durable the guard finds no
// entry and the purge changes nothing.
//
// A rolled-back CREATE of a definition that names a backing tree (sprint 382
// DECISION 548, task 3436; §12.3, §15.6): rollback removed the SCHEMA entry
// (and the CHAINALLOC undo freed its text chain), so the tree is named only by
// the INSERTED undo record, whose image is the created value. Purge of the
// rolled-back transaction checks that the entry is gone and drops the tree
// as step 1 does, unless another entry names it. Drop and Release are
// idempotent, so a re-run after a crash repeats them harmlessly.
//
// Tree id reuse: a user tree id is reused only after purge has freed the
// dropped tree (§12.1). The id's directory entry is cleared in step 1 (or in
// the rolled-back release), while a re-run after a crash may still repeat
// that step; it must not meet a new tree under the id that no SCHEMA entry
// names. The tree-id allocator and the DDL (tasks 3444/3458) must therefore
// hand out an id only when its directory entry is clear and no SCHEMA entry
// names it, and write the SCHEMA entry naming a new tree before creating the
// tree; the scan of [SchemaPurger.dropTree] refuses to drop a tree another
// entry names.

// SchemaPurger implements [undo.RecordPurger] for the committed DROP records
// and the rolled-back tree-naming CREATE records of the schema store (target
// kind SCHEMA) and passes every other record to Next. Plug it in as SlotPurgerConfig.Next, at the end of the record purger
// chain.
//
// SchemaPurger is called by one goroutine at a time, as undo.RecordPurger
// requires; its scratch memory is not safe for concurrent use. Stats and Err
// may be read from any goroutine. It serialises with the schema store's
// writers and rollback restores on the store's write semaphore, which it only
// try-acquires (purge is a background path, §15.1): a busy store returns
// pagecache.ErrWouldBlock, which makes purge retry the record at its next
// pass. [SchemaStore.Head], which takes no lock, re-reads the entry when the
// chain of a definition whose drop is being purged fails under it, and then
// reports the definition absent.
type SchemaPurger struct {
	s      *SchemaStore
	dir    *btree.Directory
	status *mvcc.CommitStatus
	next   undo.RecordPurger

	// queue holds the dropped trees not released yet (treerelease.go); waiting is their
	// number, for Stats.
	queue   treeQueue
	waiting atomic.Int64

	// Scratch of the purge goroutine.
	val     []byte
	other   []byte
	pages   []uint64
	maps    []ukMap
	ops     []wal.OpBuffer
	changes []pagecache.PageChange
	frames  []uint32
	main    []byte
	log     pagecache.LogBuffer
	credits wal.Credits

	failed atomic.Pointer[schemaPurgeFailure]

	removed, trees, shared, chainPages, skipped, rolledBack atomic.Uint64
}

// schemaPurgeFailure is the fail-stop cause of a SchemaPurger.
type schemaPurgeFailure struct{ err error }

// SchemaPurgeStats is a point-in-time view of a [SchemaPurger]. It is a plain
// value.
type SchemaPurgeStats struct {
	// Removed counts SCHEMA entries removed; Trees backing trees released;
	// Shared backing trees left in place because another entry names them;
	// ChainPages text chain pages freed; Skipped records whose entry was
	// already gone; RolledBack rolled-back CREATE records whose backing tree
	// purge released (or found released or shared).
	Removed, Trees, Shared, ChainPages, Skipped, RolledBack uint64
	// Waiting is the number of dropped trees that wait for rollbacks to end before their
	// release (treerelease.go).
	Waiting int64
}

// NewSchemaPurger returns the schema purger over s, releasing backing trees
// through dir (the B+tree directory of index.bin); next purges the target
// kinds other than SCHEMA (nil refuses them with ErrPurgeUnsupported). status tells which
// rollbacks are unfinished. The caller plugs [SchemaPurger.AfterPass] into the purge that
// calls p; without it no tree is released.
func NewSchemaPurger(s *SchemaStore, dir *btree.Directory, status *mvcc.CommitStatus, next undo.RecordPurger) (*SchemaPurger, error) {
	if s == nil || dir == nil || status == nil {
		return nil, fmt.Errorf("%w: schema purger needs the schema store, the B+tree directory and the commit-status table", ErrInvalidConfig)
	}
	return &SchemaPurger{s: s, dir: dir, status: status, next: next}, nil
}

// Stats returns the counters of p. It takes no lock.
func (p *SchemaPurger) Stats() SchemaPurgeStats {
	return SchemaPurgeStats{
		Removed: p.removed.Load(), Trees: p.trees.Load(), Shared: p.shared.Load(),
		ChainPages: p.chainPages.Load(), Skipped: p.skipped.Load(), RolledBack: p.rolledBack.Load(),
		Waiting: p.waiting.Load(),
	}
}

// Err returns the fail-stop error of p: a PURGE REMOVE record whose space-map
// changes were applied but could not be logged. Every later call returns it.
func (p *SchemaPurger) Err() error {
	if f := p.failed.Load(); f != nil {
		return f.err
	}
	return nil
}

// fail records cause as p's fail-stop error and returns it.
func (p *SchemaPurger) fail(cause error) error {
	p.failed.CompareAndSwap(nil, &schemaPurgeFailure{err: fmt.Errorf("record: schema purger failed: %w", cause)})
	return p.Err()
}

// PurgeRecord implements [undo.RecordPurger]. It returns no released id.
func (p *SchemaPurger) PurgeRecord(ctx context.Context, tx undo.PurgeTx, rec *undo.Record) (undo.ReleasedID, error) {
	if rec == nil {
		return undo.ReleasedID{}, fmt.Errorf("%w: nil undo record", ErrInvalidConfig)
	}
	if rec.Kind != undo.KindUpdate || rec.TargetKind != undo.TargetSchema {
		if p.next == nil {
			return undo.ReleasedID{}, fmt.Errorf("%w: target kind %d", ErrPurgeUnsupported, rec.TargetKind)
		}
		return p.next.PurgeRecord(ctx, tx, rec)
	}
	if tx.State == undo.TxRolledBack {
		if rec.Flags&undo.FlagInserted == 0 || len(rec.Image) == 0 {
			// Restored by rollback; a CREATE naming no tree holds nothing.
			return undo.ReleasedID{}, nil
		}
		return undo.ReleasedID{}, p.purgeRolledBackCreate(ctx, rec)
	}
	if tx.State != undo.TxCommitted || rec.Flags&undo.FlagPurgeAction == 0 {
		// Only a committed DROP leaves schema work among committed writes:
		// a CREATE or state change frees nothing.
		return undo.ReleasedID{}, nil
	}
	if rec.Flags&undo.FlagDelete == 0 || len(rec.Key) != schemaKeyBytes {
		return undo.ReleasedID{}, corrupt("schema purge action on a record that is not a DROP")
	}
	if err := p.Err(); err != nil {
		return undo.ReleasedID{}, err
	}
	s := p.s
	select {
	case s.sem <- struct{}{}:
	default:
		return undo.ReleasedID{}, pagecache.ErrWouldBlock
	}
	defer s.release()
	if err := ctx.Err(); err != nil {
		return undo.ReleasedID{}, err
	}

	id := binary.BigEndian.Uint32(rec.Key)
	key := schemaKey(id)
	v, flags, found, err := s.tree.Get(ctx, key[:], p.val[:0])
	p.val = v[:0]
	if err != nil {
		return undo.ReleasedID{}, err
	}
	if !found {
		// Removed by an earlier run: the purge is complete.
		p.skipped.Add(1)
		return undo.ReleasedID{}, nil
	}
	if flags != 0 {
		return undo.ReleasedID{}, corrupt("SCHEMA entry carries entry flags")
	}
	h, body, err := splitSchemaValue(v)
	if err != nil {
		return undo.ReleasedID{}, err
	}
	ok, err := VersionGuard(h, tx, rec.Ptr)
	if err != nil {
		return undo.ReleasedID{}, err
	}
	// A dropped definition is never written again and schema ids are never
	// reused, so the head of a present entry is T's delete stamp.
	if !ok || !h.Has(FlagDeleted) {
		return undo.ReleasedID{}, corrupt("SCHEMA head is not the delete stamp of the purged DROP")
	}
	def, ref, err := decodeSchemaBody(id, body)
	if err != nil {
		return undo.ReleasedID{}, err
	}
	if def.TreeID != 0 {
		if err := p.dropTree(ctx, id, def.TreeID); err != nil {
			return undo.ReleasedID{}, err
		}
	}
	p.pages, p.maps = p.pages[:0], p.maps[:0]
	if ref != nil {
		if err := p.collectChain(ctx, *ref, schemaChainOwner(id)); err != nil {
			return undo.ReleasedID{}, err
		}
	}
	return undo.ReleasedID{}, p.remove(ctx, tx, key[:])
}

// purgeRolledBackCreate releases the backing tree of a rolled-back CREATE,
// named by rec's image (the created value from offset 24). Guard: the SCHEMA
// entry of the id is gone — rollback removed it before its END, and schema
// ids are never reused, so a present entry is corruption.
func (p *SchemaPurger) purgeRolledBackCreate(ctx context.Context, rec *undo.Record) error {
	if len(rec.Key) != schemaKeyBytes {
		return corrupt("rolled-back schema CREATE record with a malformed key")
	}
	if err := p.Err(); err != nil {
		return err
	}
	id := binary.BigEndian.Uint32(rec.Key)
	def, _, err := decodeSchemaBody(id, rec.Image)
	if err != nil {
		return err
	}
	if def.TreeID == 0 {
		return corrupt("rolled-back schema CREATE image names no backing tree")
	}
	s := p.s
	select {
	case s.sem <- struct{}{}:
	default:
		return pagecache.ErrWouldBlock
	}
	defer s.release()
	if err := ctx.Err(); err != nil {
		return err
	}
	key := schemaKey(id)
	v, _, found, err := s.tree.Get(ctx, key[:], p.val[:0])
	p.val = v[:0]
	if err != nil {
		return err
	}
	if found {
		return corrupt("rolled-back schema CREATE still holds its SCHEMA entry")
	}
	if err := p.dropTree(ctx, id, def.TreeID); err != nil {
		return err
	}
	p.rolledBack.Add(1)
	return nil
}

// dropTree marks tree, the backing tree of definition id, DROPPED, unless another SCHEMA entry
// names it, and leaves its release to [SchemaPurger.AfterPass]. It is idempotent: a tree
// DROPPED already is queued once, and one without an entry is released.
func (p *SchemaPurger) dropTree(ctx context.Context, id, tree uint32) error {
	shared, err := p.treeNamedByOther(ctx, id, tree)
	if err != nil {
		return err
	}
	if shared {
		p.shared.Add(1)
		return nil
	}
	err = p.dir.Drop(ctx, tree)
	switch {
	case err == nil, errors.Is(err, btree.ErrTreeDropped):
		p.queue.add(tree)
		return nil
	case errors.Is(err, btree.ErrTreeNotFound):
		return nil // released by an earlier run or by ResumeReleases
	default:
		return fmt.Errorf("record: drop backing tree %d of schema %d: %w", tree, id, err)
	}
}

// treeNamedByOther reports whether the head of a SCHEMA entry other than id
// names tree. The caller holds the store's write semaphore, so no entry
// changes during the scan; it decodes no text chain.
func (p *SchemaPurger) treeNamedByOther(ctx context.Context, id, tree uint32) (bool, error) {
	c := p.s.tree.Seek(ctx, nil, nil)
	defer c.Close()
	for c.Next() {
		k := c.Key()
		if len(k) != schemaKeyBytes || c.Flags() != 0 {
			return false, corrupt("SCHEMA key malformed")
		}
		other := binary.BigEndian.Uint32(k)
		if other == id {
			continue
		}
		p.other = append(p.other[:0], c.Value()...)
		_, body, err := splitSchemaValue(p.other)
		if err != nil {
			return false, err
		}
		d, _, err := decodeSchemaBody(other, body)
		if err != nil {
			return false, err
		}
		if d.TreeID == tree {
			return true, nil
		}
	}
	return false, c.Err()
}

// collectChain collects the pages of the text chain ref owned by owner,
// ascending in p.pages, and groups them by props.bin space-map page in
// p.maps.
func (p *SchemaPurger) collectChain(ctx context.Context, ref ChainRef, owner uint64) error {
	// A schema text (name and type text, each at most MaxSchemaTextBytes)
	// spans a few chain pages, so every page fits one PURGE REMOVE record.
	if ChainPages(ref.Total) > ChainPages(2*MaxSchemaTextBytes) {
		return corrupt("schema text chain longer than the longest schema text")
	}
	err := p.s.chains.WalkChain(ctx, ref, owner, func(page uint64) bool {
		p.pages = append(p.pages, page)
		return true
	})
	if err != nil {
		return err
	}
	slices.Sort(p.pages)
	for i, pg := range p.pages {
		if i > 0 && pg == p.pages[i-1] {
			return chainCorrupt(pg, "chain page listed twice")
		}
		g, mp, _, ok := pagefile.SpaceMapLocate(pagefile.FileKindProps, pg)
		if !ok {
			return chainCorrupt(pg, "chain page outside the space-map range")
		}
		if len(p.maps) == 0 || p.maps[len(p.maps)-1].page != mp {
			p.maps = append(p.maps, ukMap{page: mp, group: g, first: i, frame: pagecache.UnmappedFrame})
		}
		p.maps[len(p.maps)-1].n++
	}
	return nil
}

// remove deletes the SCHEMA entry key and frees the collected chain pages in
// one PURGE REMOVE record of tx, taking its WAL credits before the tree
// latches the leaf (§15.1, 3390 C8).
func (p *SchemaPurger) remove(ctx context.Context, tx undo.PurgeTx, key []byte) error {
	w := p.s.env.wal
	n := int64(1+len(p.maps))*ukPurgeBlockCredits + int64(len(p.pages))*8 + wal.RecordHeaderBytes + 16 + wal.PagedHeaderSize
	credited := true
	if err := w.AcquireCredits(ctx, &p.credits, n); err != nil {
		if !errors.Is(err, wal.ErrCreditsTooLarge) {
			return fmt.Errorf("record: schema purge record credits: %w", err)
		}
		credited = false // appended without credits (§15.1 allows the wait)
	}
	defer w.ReleaseCredits(&p.credits)
	lg := schemaPurgeLog{p: p, ctx: ctx, tx: tx, credited: credited}
	found, err := p.s.tree.Delete(ctx, key, &lg)
	if lg.logged {
		p.removed.Add(1)
		p.chainPages.Add(uint64(len(p.pages)))
		// The record is logged; an error is that of the merge after it.
		return err
	}
	if err != nil {
		return err
	}
	if !found {
		return corrupt("SCHEMA entry vanished under the store's write semaphore")
	}
	return corrupt("SCHEMA delete returned without logging its leaf")
}

// schemaPurgeLog is the [btree.Logger] of the SCHEMA leaf change that leads a
// schema PURGE REMOVE record.
type schemaPurgeLog struct {
	p        *SchemaPurger
	ctx      context.Context //nolint:containedctx // scoped to one purge record
	tx       undo.PurgeTx
	credited bool
	logged   bool
}

// HeldCredits implements [btree.CreditHolder]: a merge around the leaf change
// yields the record's credits (FINDING 4652 on task 3436).
func (l *schemaPurgeLog) HeldCredits() *wal.Credits {
	if !l.credited {
		return nil
	}
	return &l.p.credits
}

// LogLeaf implements [btree.Logger]: holding the SCHEMA leaf's exclusive
// latch, it latches the space-map pages of the chain pages ascending
// (try-only, after the B+tree leaf, §15.1), checks every chain page is
// ALLOCATED, frees them and logs one PURGE REMOVE record with the leaf change
// and the map changes. An error before any map change leaves nothing applied,
// so the tree restores its leaf; a failure after is fail-stop.
func (l *schemaPurgeLog) LogLeaf(leaf pagecache.PageChange) error {
	p := l.p
	env := &p.s.env
	alloc := p.s.chains.alloc
	p.frames = p.frames[:0]
	defer func() {
		for i := len(p.frames) - 1; i >= 0; i-- {
			env.frames.ExclusiveRelease(p.frames[i])
		}
		p.frames = p.frames[:0]
	}()
	tctx := l.ctx
	if !pagecache.IsTryOnly(tctx) {
		tctx = pagecache.TryOnly(tctx)
	}
	ext := alloc.Extent()
	for mi := range p.maps {
		m := &p.maps[mi]
		f, err := env.latchX(tctx, pagefile.FileKindProps, m.page)
		if err != nil {
			return err
		}
		p.frames = append(p.frames, f)
		m.frame = f
		w := env.arena.Words(f)
		var hw [4]uint64
		for i := range hw {
			hw[i] = atomic.LoadUint64(&w[i])
		}
		if h := pagefile.HeaderFromWords(hw); h.Type != pagefile.PageTypeSpaceMap || h.Owner != m.group {
			return &pagefile.CorruptError{File: pagefile.FileKindProps, Page: m.page, Reason: "space-map page has a wrong type or owner"}
		}
		for _, cp := range p.pages[m.first : m.first+m.n] {
			if cp >= ext || pagefile.IsReservedPage(pagefile.FileKindProps, cp) {
				return chainCorrupt(cp, "chain page reserved or beyond props.bin")
			}
			_, _, idx, _ := pagefile.SpaceMapLocate(pagefile.FileKindProps, cp)
			fw, shift, ok := pagefile.SpaceMapField(idx)
			if !ok {
				return chainCorrupt(cp, "chain page outside its space-map group")
			}
			if pagefile.SpaceCodeAt(atomic.LoadUint64(&w[fw]), shift) != pagefile.SpaceAllocated {
				return chainCorrupt(cp, "chain page is not ALLOCATED in the space map")
			}
		}
	}

	// Every check passed: from here a failure is fail-stop.
	for len(p.ops) < len(p.maps) {
		p.ops = append(p.ops, wal.OpBuffer{})
	}
	p.changes = append(p.changes[:0], leaf)
	for mi := range p.maps {
		m := &p.maps[mi]
		ops := &p.ops[mi]
		env.logger.ResetOps(ops)
		env.logger.BeginChange(m.frame)
		w := env.arena.Words(m.frame)
		for _, cp := range p.pages[m.first : m.first+m.n] {
			err := alloc.Free(cp, func(al pagefile.Allocation) error {
				if al.MapPage != m.page {
					return chainCorrupt(cp, "space-map location changed")
				}
				fw, shift, ok := pagefile.SpaceMapField(al.PageInGroup)
				if !ok {
					return chainCorrupt(cp, "chain page outside its space-map group")
				}
				atomic.StoreUint64(&w[fw], pagefile.WithSpaceCode(atomic.LoadUint64(&w[fw]), shift, pagefile.SpaceFree))
				ops.MapSet(al.PageInGroup, uint8(pagefile.SpaceFree))
				return nil
			})
			if err != nil {
				return p.fail(err)
			}
		}
		b, err := ops.Bytes()
		if err != nil {
			return p.fail(err)
		}
		p.changes = append(p.changes, pagecache.PageChange{Frame: m.frame, Ops: b})
	}
	p.main = wal.AppendPurgeMain(p.main[:0], wal.PurgeRemove, nil)
	rec := pagecache.PageRecord{Type: wal.RecPurge, TxID: l.tx.TxID, Main: p.main, Changes: p.changes}
	var c *wal.Credits
	if l.credited {
		c = &p.credits
	}
	_, err := env.logger.LogWith(c, &p.log, &rec)
	p.changes = p.changes[:0]
	if err != nil {
		if len(p.maps) == 0 {
			// Only the leaf changed; the tree restores it.
			return err
		}
		return p.fail(fmt.Errorf("log schema PURGE REMOVE of %#x: %w", l.tx.TxID, err))
	}
	l.logged = true
	return nil
}

// Interface checks.
var (
	_ undo.RecordPurger  = (*SchemaPurger)(nil)
	_ btree.Logger       = (*schemaPurgeLog)(nil)
	_ btree.CreditHolder = (*schemaPurgeLog)(nil)
)
