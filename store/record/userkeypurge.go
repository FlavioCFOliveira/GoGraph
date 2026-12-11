package record

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Purge of user-key entries (sprint 382 task 3424; docs/storage-format-v1.md
// §12.4, §14.5 PURGE REMOVE, §15.6; undo design §4.2 step 3).
//
// The only user-key UPDATE records with FlagPurgeAction are the delete stamps
// [UserKeyStore.Delete] writes. For such a record R of a committed
// transaction T, naming tree key K and node id X (its before-image), purge
// logs one PURGE REMOVE record (txid T) holding, in latch order (§15.1): the
// KEY_BY_ID leaf (tree 4) without X's entry, the ID_BY_KEY leaf (tree 5)
// without K's entry when that entry's head is still T's delete stamp
// ([VersionGuard]), and the props.bin SPACE_MAP pages that free the KEY_BY_ID
// chain of a long key.
//
// # Guard and idempotency
//
// The work is done while KEY_BY_ID(X) exists and holds the key whose tree
// key, mapped to X, is K. The record removes KEY_BY_ID(X), so a re-run after a
// crash finds the guard false and changes nothing. KEY_BY_ID(X) holding
// another key means X was released by node purge and reused after an earlier
// run: nothing to do. When the ID_BY_KEY head is no longer T's delete — a
// short key re-mapped to a new id by a later transaction — the entry stays
// (it is that transaction's) and only KEY_BY_ID(X) goes.
//
// The node-delete path writes the key's delete stamp before the node's, and
// purge walks T's records forward, so KEY_BY_ID(X) is removed before node
// purge (W13's SlotPurger) releases X: a reused X never meets a stale
// KEY_BY_ID entry.
//
// # Wiring (task 3424 NOTE)
//
// [UserKeyStore] implements [undo.RecordPurger] for target kind user key and
// delegates every other record to its configured Next. The engine places it in
// the chain behind SlotPurger: SlotPurgerConfig.Next = the user-key store
// (whose Next is the dense/schema purger, when one exists).

// ukMap is one props.bin SPACE_MAP page of a user-key PURGE REMOVE record:
// the chain pages it frees.
type ukMap struct {
	page  uint64
	group uint64
	first int // index into the scratch's pages
	n     int
	frame uint32
}

// ukPurgeBlockCredits is the WAL credit of one block of a purge record: a
// full-page image or an op stream of a page, plus its reference.
const ukPurgeBlockCredits = pagefile.PageSize + 64 + wal.BlockRefBytes

// PurgeRecord implements [undo.RecordPurger]: it purges the committed delete
// stamps of user-key entries (see userkeypurge.go) and hands every record of
// another target kind to the configured Next (ErrPurgeUnsupported without
// one). It returns no released id: node purge releases the node id.
func (s *UserKeyStore) PurgeRecord(ctx context.Context, tx undo.PurgeTx, rec *undo.Record) (undo.ReleasedID, error) {
	if rec == nil {
		return undo.ReleasedID{}, fmt.Errorf("%w: nil undo record", ErrInvalidConfig)
	}
	if rec.Kind != undo.KindUpdate || rec.TargetKind != undo.TargetUserKey {
		if s.next == nil {
			return undo.ReleasedID{}, fmt.Errorf("%w: target kind %d", ErrPurgeUnsupported, rec.TargetKind)
		}
		return s.next.PurgeRecord(ctx, tx, rec)
	}
	if tx.State != undo.TxCommitted || rec.Flags&undo.FlagPurgeAction == 0 {
		return undo.ReleasedID{}, nil
	}
	if rec.Flags&undo.FlagDelete == 0 || len(rec.Key) == 0 || len(rec.Key) > MaxUserKeyShortBytes || rec.TargetID != 0 {
		return undo.ReleasedID{}, corrupt("user-key purge action on a record that is not a delete stamp")
	}
	id, err := decodeUserKeyImage(rec.Image)
	if err != nil {
		return undo.ReleasedID{}, err
	}
	if err := s.Err(); err != nil {
		return undo.ReleasedID{}, err
	}
	st := s.stripe(rec.Key)
	if err := ukLock(ctx, st); err != nil {
		return undo.ReleasedID{}, err
	}
	defer func() { <-st }()
	sc := s.scratch()
	defer s.bufs.Put(sc)

	// Guard: KEY_BY_ID(id) still holds the key of rec.Key.
	enc, found, err := s.keyOf(ctx, id, sc.key[:0], sc)
	sc.key = enc[:0]
	if err != nil {
		return undo.ReleasedID{}, err
	}
	if !found {
		s.purgeSkipped.Add(1)
		return undo.ReleasedID{}, nil
	}
	tk, _ := userTreeKey(sc.tkey[:0], enc, id)
	sc.tkey = tk
	if !bytes.Equal(tk, rec.Key) {
		s.purgeSkipped.Add(1)
		return undo.ReleasedID{}, nil
	}

	// The ID_BY_KEY entry goes too while its head is the purged delete.
	v, _, efound, err := s.byKey.Get(ctx, rec.Key, sc.val[:0])
	sc.val = v[:0]
	if err != nil {
		return undo.ReleasedID{}, err
	}
	delEntry := false
	if efound {
		h, eid, err := decodeUserKeyValue(v)
		if err != nil {
			return undo.ReleasedID{}, err
		}
		if delEntry, err = VersionGuard(h, tx, rec.Ptr); err != nil {
			return undo.ReleasedID{}, err
		}
		if delEntry && (eid != id || !h.Has(FlagDeleted)) {
			return undo.ReleasedID{}, corrupt("user-key delete undo record whose head is not that delete stamp")
		}
	}

	// The chain pages of a long key, grouped by space-map page.
	sc.pages = sc.pages[:0]
	sc.maps = sc.maps[:0]
	if len(sc.ref) == ChainRefBytes {
		ref, err := DecodeChainRef(sc.ref)
		if err != nil {
			return undo.ReleasedID{}, err
		}
		if err := s.collectChain(ctx, ref, id, sc); err != nil {
			return undo.ReleasedID{}, err
		}
	}

	blocks := 1 + len(sc.maps)
	if delEntry {
		blocks++
	}
	n := int64(blocks)*ukPurgeBlockCredits + int64(len(sc.pages))*8 + wal.RecordHeaderBytes + 16 + wal.HeaderSizeV2
	credited := true
	if err := s.env.wal.AcquireCredits(ctx, &sc.credits, n); err != nil {
		if !errors.Is(err, wal.ErrCreditsTooLarge) {
			return undo.ReleasedID{}, fmt.Errorf("record: user-key purge record credits: %w", err)
		}
		credited = false // appended without credits (§15.1 allows the wait)
	}
	defer s.env.wal.ReleaseCredits(&sc.credits)

	k := keyByIDKey(id)
	outer := ukPurgeOuter{s: s, ctx: ctx, sc: sc, tx: tx, key: rec.Key, delEntry: delEntry, credited: credited}
	removed, err := s.byID.Delete(ctx, k[:], &outer)
	switch {
	case err == nil && !removed:
		return undo.ReleasedID{}, corrupt("KEY_BY_ID entry vanished under its key stripe")
	case err != nil && !outer.logged:
		return undo.ReleasedID{}, err
	}
	// The record is logged; a merge error of either tree is reported after.
	s.purged.Add(1)
	s.chainFreed.Add(uint64(len(sc.pages)))
	if err != nil {
		return undo.ReleasedID{}, err
	}
	return undo.ReleasedID{}, outer.mergeErr
}

// collectChain walks the KEY_BY_ID chain ref of node id holding no latch,
// collects its pages ascending in sc.pages and groups them by props.bin
// space-map page in sc.maps.
func (s *UserKeyStore) collectChain(ctx context.Context, ref ChainRef, id uint64, sc *ukScratch) error {
	var werr error
	err := s.chains.WalkChain(ctx, ref, userKeyChainOwner(id), func(page uint64) bool {
		if len(sc.pages) == maxUserKeyChainPages {
			werr = corrupt("KEY_BY_ID chain longer than the longest user key")
			return false
		}
		sc.pages = append(sc.pages, page)
		return true
	})
	if err != nil {
		return err
	}
	if werr != nil {
		return werr
	}
	slices.Sort(sc.pages)
	for i, pg := range sc.pages {
		if i > 0 && pg == sc.pages[i-1] {
			return chainCorrupt(pg, "chain page listed twice")
		}
		g, mp, _, ok := pagefile.SpaceMapLocate(pagefile.FileKindProps, pg)
		if !ok {
			return chainCorrupt(pg, "chain page outside the space-map range")
		}
		if len(sc.maps) == 0 || sc.maps[len(sc.maps)-1].page != mp {
			if len(sc.maps) == wal.MaxBlocks-2 {
				return fmt.Errorf("%w: KEY_BY_ID chain spans more space-map pages than one record holds", ErrPurgeTooLarge)
			}
			sc.maps = append(sc.maps, ukMap{page: mp, group: g, first: i, frame: pagecache.UnmappedFrame})
		}
		sc.maps[len(sc.maps)-1].n++
	}
	return nil
}

// ukPurgeOuter is the [btree.Logger] of the KEY_BY_ID leaf change that leads
// a user-key PURGE REMOVE record. With delEntry it removes the ID_BY_KEY
// entry from inside LogLeaf (trees entered in ascending id order), whose own
// logger completes and logs the record.
type ukPurgeOuter struct {
	s        *UserKeyStore
	ctx      context.Context //nolint:containedctx // scoped to one PurgeRecord call
	sc       *ukScratch
	key      []byte
	mergeErr error
	tx       undo.PurgeTx
	delEntry bool
	credited bool
	logged   bool
}

// LogLeaf implements [btree.Logger].
func (l *ukPurgeOuter) LogLeaf(c pagecache.PageChange) error {
	if !l.delEntry {
		if err := l.s.finishPurge(l.ctx, l.sc, l.tx, l.credited, c, nil); err != nil {
			return err
		}
		l.logged = true
		return nil
	}
	inner := ukPurgeInner{outer: l, change: c}
	found, err := l.s.byKey.Delete(l.ctx, l.key, &inner)
	if inner.logged {
		// The record holds this change: report a merge error afterwards.
		l.logged = true
		l.mergeErr = err
		return nil
	}
	if err != nil {
		return err
	}
	if !found {
		return corrupt("ID_BY_KEY entry vanished under its key stripe")
	}
	return corrupt("ID_BY_KEY delete returned without logging its leaf")
}

// ukPurgeInner is the [btree.Logger] of the ID_BY_KEY leaf change of a
// user-key PURGE REMOVE record.
type ukPurgeInner struct {
	outer  *ukPurgeOuter
	change pagecache.PageChange
	logged bool
}

// LogLeaf implements [btree.Logger].
func (l *ukPurgeInner) LogLeaf(c pagecache.PageChange) error {
	o := l.outer
	if err := o.s.finishPurge(o.ctx, o.sc, o.tx, o.credited, l.change, &c); err != nil {
		return err
	}
	l.logged = true
	return nil
}

// finishPurge latches the space-map pages of sc.maps ascending (after the
// B+tree leaves, §15.1), checks every chain page is ALLOCATED, frees them, and
// logs one PURGE REMOVE record of tx with the KEY_BY_ID change, the ID_BY_KEY
// change when non-nil, and the map changes. It releases every latch it takes.
// An error before any map change leaves nothing applied, so the trees restore
// their leaves; a failure after is fail-stop.
func (s *UserKeyStore) finishPurge(ctx context.Context, sc *ukScratch, tx undo.PurgeTx, credited bool, byID pagecache.PageChange, byKey *pagecache.PageChange) error {
	sc.frames = sc.frames[:0]
	defer func() {
		for i := len(sc.frames) - 1; i >= 0; i-- {
			s.env.frames.ExclusiveRelease(sc.frames[i])
		}
		sc.frames = sc.frames[:0]
	}()
	ext := s.props.Extent()
	for mi := range sc.maps {
		m := &sc.maps[mi]
		f, err := s.env.latchX(ctx, pagefile.FileKindProps, m.page)
		if err != nil {
			return err
		}
		sc.frames = append(sc.frames, f)
		m.frame = f
		w := s.env.arena.Words(f)
		var hw [4]uint64
		for i := range hw {
			hw[i] = atomic.LoadUint64(&w[i])
		}
		if h := pagefile.HeaderFromWords(hw); h.Type != pagefile.PageTypeSpaceMap || h.Owner != m.group {
			return &pagefile.CorruptError{File: pagefile.FileKindProps, Page: m.page, Reason: "space-map page has a wrong type or owner"}
		}
		for _, cp := range sc.pages[m.first : m.first+m.n] {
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
	for len(sc.ops) < len(sc.maps) {
		sc.ops = append(sc.ops, wal.OpBuffer{})
	}
	sc.changes = append(sc.changes[:0], byID)
	if byKey != nil {
		sc.changes = append(sc.changes, *byKey)
	}
	for mi := range sc.maps {
		m := &sc.maps[mi]
		ops := &sc.ops[mi]
		ops.Reset()
		s.env.logger.BeginChange(m.frame)
		w := s.env.arena.Words(m.frame)
		for _, cp := range sc.pages[m.first : m.first+m.n] {
			err := s.props.Free(cp, func(al pagefile.Allocation) error {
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
				return s.fail(err)
			}
		}
		b, err := ops.Bytes()
		if err != nil {
			return s.fail(err)
		}
		sc.changes = append(sc.changes, pagecache.PageChange{Frame: m.frame, Ops: b})
	}
	sc.main = wal.AppendPurgeMain(sc.main[:0], wal.PurgeRemove, nil)
	rec := pagecache.PageRecord{Type: wal.RecPurge, TxID: tx.TxID, Main: sc.main, Changes: sc.changes}
	var c *wal.Credits
	if credited {
		c = &sc.credits
	}
	_, err := s.env.logger.LogWith(c, &sc.log, &rec)
	sc.changes = sc.changes[:0]
	if err != nil {
		if len(sc.maps) == 0 {
			// Only the leaves changed; the trees restore them.
			return err
		}
		return s.fail(fmt.Errorf("log user-key PURGE REMOVE of %#x: %w", tx.TxID, err))
	}
	return nil
}

// Interface checks.
var (
	_ undo.RecordPurger = (*UserKeyStore)(nil)
	_ btree.Logger      = (*ukPurgeOuter)(nil)
	_ btree.Logger      = (*ukPurgeInner)(nil)
	_ btree.Logger      = (*ukWriteLog)(nil)
	_ btree.ValueFiller = (*ukWriteLog)(nil)
)
