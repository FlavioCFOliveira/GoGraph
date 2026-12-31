package btree

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Logger logs the leaf change of a tree write (Insert, Update, Delete,
// InsertUnique). The tree calls LogLeaf while it holds the leaf's exclusive
// latch, after it called pagecache.PageLogger.BeginChange on the leaf frame
// and applied the change, so the frame holds the page after the change. LogLeaf
// appends one WAL record that contains change as one of its blocks — a WRITE
// record with the transaction's undo tail, a SYS or PURGE record, …— through
// pagecache.PageLogger (which stamps the page LSN of every block), latching
// any further page it needs after the leaf in the order of §15.1. The WAL
// credits of the record are taken before the tree call, while no latch is held
// (3390 C8).
//
// LogLeaf returns an error only when nothing was logged; the tree then
// restores the leaf to its state before the change. A record that names a
// second tree's leaf is built by calling that tree's write method from inside
// LogLeaf, with the outer change passed down; trees nested this way are
// entered in ascending tree id order, so nested writers never wait on each
// other in a cycle.
//
// A Logger is used by one goroutine at a time.
type Logger interface {
	LogLeaf(change pagecache.PageChange) error
}

// ValueFiller is an optional capability of a [Logger] (sprint 382 DECISION
// 543, tasks 3418 and 3422): it lets the caller complete the entry's value
// while the tree holds the target leaf's exclusive latch, so a versioned
// record whose header carries its undo pointer is written in the latch order
// of format §15.1 — the leaf (the data page) first, the transaction's undo
// tail after it.
//
// When the Logger passed to Insert, Update or InsertUnique implements
// ValueFiller, the tree calls FillValue exactly once per write that reaches
// its leaf change: holding the leaf's exclusive latch, after every check that
// could still abandon the write (key present or absent, room in the leaf,
// unique check) and before the change is applied. value is the entry's value
// bytes inside the encoded leaf entry, valid only during the call (the tree
// recycles the buffer; FillValue must not retain value); FillValue may
// overwrite them in place (it cannot change their length) — typically by preparing the UPDATE undo
// record, which latches the undo tail, and storing the record header that
// names it. An error abandons the write, the leaf unchanged, and is returned
// by the tree call. When the write is abandoned after a successful FillValue
// (an op the leaf refuses), the tree calls AbandonFill before releasing the
// leaf; otherwise LogLeaf follows. A write that restarts (a split) before its
// leaf change calls neither. AbandonFill may also be called when FillValue
// was not (a write that ends with no leaf change); it must then do nothing.
//
// FillValue must not wait for any B+tree page. It is called on the writing
// goroutine; implementations need not be safe for concurrent use.
type ValueFiller interface {
	FillValue(ctx context.Context, value []byte) error
	AbandonFill()
}

// CreditHolder is an optional capability of a [Logger] whose caller took its
// record's WAL credits before the tree call (3390 C8). When the write must run
// a structure modification first — a split before an insert or a growing
// update, a merge after a delete — the tree returns those credits to the WAL
// before the modification takes its own, and takes the same amount back
// afterwards, holding no latch at either point. No goroutine then asks the
// WAL for credits while it holds credits: with every holder of the bounded
// credit pool waiting for a second grant, nobody would release (sprint 382
// task 3436, FINDING 4652).
//
// HeldCredits returns the credits to yield, or nil when there are none or
// when the write is nested inside another tree's LogLeaf (the outer leaf is
// latched, so the credits must not be re-acquired there).
type CreditHolder interface {
	HeldCredits() *wal.Credits
}

// yieldCredits returns the record credits lg's caller holds to the WAL before
// a structure modification and reports them with the amount to take back.
func (t *Tree) yieldCredits(lg Logger) (*wal.Credits, int64) {
	ch, ok := lg.(CreditHolder)
	if !ok {
		return nil, 0
	}
	c := ch.HeldCredits()
	if c == nil {
		return nil, 0
	}
	n := c.Bytes()
	if n <= 0 {
		return nil, 0
	}
	t.env.wal.ReleaseCredits(c)
	return c, n
}

// retakeCredits takes back the n bytes of credits yieldCredits returned,
// holding no latch.
func (t *Tree) retakeCredits(ctx context.Context, c *wal.Credits, n int64) error {
	if c == nil {
		return nil
	}
	if err := t.env.wal.AcquireCredits(ctx, c, n); err != nil {
		return fmt.Errorf("btree: WAL credits: %w", err)
	}
	return nil
}

// splitYielding runs t.split with lg's caller credits yielded (see
// [CreditHolder]), excluding the release of the tree (retire.go).
func (t *Tree) splitYielding(ctx context.Context, lg Logger, key []byte, need int) error {
	c, n := t.yieldCredits(lg)
	if err := t.splitExcluded(ctx, key, need); err != nil {
		return err
	}
	return t.retakeCredits(ctx, c, n)
}

// splitExcluded is [Tree.split] from the leaf level, excluding the release of
// the tree.
func (t *Tree) splitExcluded(ctx context.Context, key []byte, need int) error {
	gate, err := t.excludeRelease(ctx, nil)
	if err != nil {
		return err
	}
	if gate != nil {
		defer gate.leave()
	}
	return t.split(ctx, key, 0, need)
}

// fillValue calls lg's FillValue on the value of the encoded leaf entry ent
// with key length keyLen, when lg implements [ValueFiller].
func (t *Tree) fillValue(ctx context.Context, lg Logger, ent []byte, keyLen int) error {
	vf, ok := lg.(ValueFiller)
	if !ok {
		return nil
	}
	return vf.FillValue(ctx, t.leafValue(ent, keyLen))
}

// abandonFill tells lg that a filled write was abandoned.
func abandonFill(lg Logger) {
	if vf, ok := lg.(ValueFiller); ok {
		vf.AbandonFill()
	}
}

// leafValue returns the value bytes of the encoded leaf entry ent whose key
// is keyLen bytes long (encodeLeaf's layout).
func (t *Tree) leafValue(ent []byte, keyLen int) []byte {
	if t.desc.Layout == LayoutFixed {
		return ent[keyLen:]
	}
	vlen := int(le.Uint64(ent) >> 16 & 0xFFFF)
	off := 8 + pad8(keyLen)
	return ent[off : off+vlen]
}

// RecordLogger is the [Logger] of a record whose only block is the leaf
// change: a redo-only SYS or PURGE record, for example. LSN holds the record's
// LSN after a successful LogLeaf. It implements [CreditHolder] with Credits.
//
// A RecordLogger is owned by one goroutine; it is not safe for concurrent use.
type RecordLogger struct {
	// Logger appends the record.
	Logger *pagecache.PageLogger
	// Credits, when non-nil, holds the record's WAL credits, taken while the
	// caller held no latch; the record is appended with them
	// (pagecache.PageLogger.LogWith). Nil appends without credits.
	Credits *wal.Credits
	// Main is the record's main data.
	Main []byte
	// Buf is the reusable record buffer.
	Buf     pagecache.LogBuffer
	TxID    uint64
	LSN     int64
	Type    wal.RecordType
	changes [1]pagecache.PageChange
}

// HeldCredits implements [CreditHolder].
func (l *RecordLogger) HeldCredits() *wal.Credits { return l.Credits }

// LogLeaf implements [Logger].
func (l *RecordLogger) LogLeaf(change pagecache.PageChange) error {
	l.changes[0] = change
	rec := pagecache.PageRecord{Main: l.Main, Changes: l.changes[:], TxID: l.TxID, Type: l.Type}
	var lsn int64
	var err error
	if l.Credits != nil {
		lsn, err = l.Logger.LogWith(l.Credits, &l.Buf, &rec)
	} else {
		lsn, err = l.Logger.Log(&l.Buf, &rec)
	}
	l.changes[0] = pagecache.PageChange{}
	if err != nil {
		return err
	}
	l.LSN = lsn
	return nil
}

// UniqueVerdict is a [UniqueCheck]'s ruling on one existing entry. It is a
// plain value, safe for concurrent use.
type UniqueVerdict uint8

// Unique verdicts.
const (
	// UniqueOK: the entry does not conflict (for example a version no
	// snapshot can see any more).
	UniqueOK UniqueVerdict = iota
	// UniqueConflict: the entry is a live duplicate; the insert fails with
	// ErrUniqueViolation.
	UniqueConflict
	// UniqueWait: the entry's owner is still in flight; the insert fails with
	// ErrUniqueWait, holding nothing, and the caller waits and retries.
	UniqueWait
)

// UniqueCheck rules on an existing entry whose key shares the unique prefix
// of the entry being inserted. It runs while leaf latches are held, so it
// must not block, latch pages or call into any tree; its Entry is valid only
// during the call (PostgreSQL REL_18_7 _bt_check_unique: wait after release,
// then retry, nbtinsert.c:102).
type UniqueCheck func(existing Entry) UniqueVerdict

// maxEditStack bounds the scratch an entry encoding needs: a SLOTTED entry is
// at most MaxEntryBytes, a FIXED leaf entry at most bodyBytes/4 (Validate).
const maxEditStack = bodyBytes / 4

// maxKeyBuf bounds the keys of every valid shape: a SLOTTED key is at most
// MaxKeyBytes, a FIXED key at most bodyBytes/4 − childBytes (Validate), which
// is larger. Key buffers are sized by it, not by MaxKeyBytes.
const maxKeyBuf = bodyBytes/4 - childBytes

// lockLeaf returns the exclusively latched leaf covering key, as an edit of one entry
// ([env.editLeaf]), creating the root leaf of an empty tree first.
func (t *Tree) lockLeaf(ctx context.Context, key []byte) (*pageEdit, error) {
	return t.lockLeafIn(ctx, key, true)
}

// lockLeafIn is lockLeaf; with grow false an empty tree returns errEmpty,
// holding nothing, instead of growing a root. Callers inside a structure
// modification use it: a root grow there would take a second SMO's WAL
// credits and a second allocator slot while the first are held (FINDINGS
// 4652, 4656 on task 3436).
func (t *Tree) lockLeafIn(ctx context.Context, key []byte, grow bool) (*pageEdit, error) {
	e := t.env
	var p path
	var failed waitFrame
	for attempt := 0; ; attempt++ {
		err := t.descend(ctx, key, 0, modeFor(attempt), &p, &failed)
		switch {
		case errors.Is(err, errEmpty):
			ok := e.valid(&p.holder)
			e.releasePath(&p)
			if !ok {
				failed, err = p.holder.waitFrame(), errRestart
				break
			}
			if !grow {
				return nil, errEmpty
			}
			if err = t.growRoot(ctx, 0); err == nil || errors.Is(err, errDone) {
				continue
			}
			return nil, err
		case err == nil:
			leaf := p.last()
			r := leaf.r
			leaf.r.latch = latchNone
			e.releasePath(&p)
			if err = e.upgrade(ctx, &r); err == nil {
				pe := e.editLeaf(r)
				n := pe.node()
				if reason, ok := n.conforms(t.desc, t.owner, 0); !ok {
					e.close(&pe.r)
					e.done(pe)
					return nil, corrupt(e.kind, r.page, reason)
				}
				return pe, nil
			}
			failed = r.waitFrame()
		default:
			e.releasePath(&p)
		}
		if !errors.Is(err, errRestart) {
			return nil, err
		}
		if err := e.backoff(ctx, attempt, failed); err != nil {
			return nil, err
		}
	}
}

// commitLeaf logs the ops recorded in pe through lg, then releases the leaf.
// A failed log restores the leaf.
func (t *Tree) commitLeaf(pe *pageEdit, lg Logger) error {
	e := t.env
	defer func() {
		e.close(&pe.r)
		e.done(pe)
	}()
	if pe.ops.Len() == 0 {
		abandonFill(lg)
		return nil
	}
	ch, err := pe.change()
	if err != nil {
		abandonFill(lg)
		return err
	}
	return e.logLeaf(pe, ch, lg)
}

// logLeaf publishes the change ch of the latched leaf pe and logs it through
// lg. When the record was not logged — lg failed, or panicked before it — the
// leaf gets its old content back, so the frame holds what the log describes. The
// page LSN tells after a panic: the record's append is what changes it.
func (e *env) logLeaf(pe *pageEdit, ch pagecache.PageChange, lg Logger) error {
	e.logger.BeginChange(pe.r.f)
	pe.publish()
	returned := false
	defer func() {
		if !returned && pe.r.load(wLSN) == le.Uint64(pe.orig[8*wLSN:]) {
			pe.restore()
		}
	}()
	err := lg.LogLeaf(ch)
	returned = true
	if err != nil {
		pe.restore()
	}
	return err
}

// abandon releases a leaf without logging.
func (t *Tree) abandon(pe *pageEdit) {
	t.env.close(&pe.r)
	t.env.done(pe)
}

// fitsInsert reports whether a leaf or internal image has room for one more
// entry of size bytes (FIXED: one more entry).
func fitsInsert(pe *pageEdit, n *node, size int) (bool, error) {
	count := int(n.count)
	if n.layout == LayoutFixed {
		return count < bodyBytes/int(n.entryWidth), nil
	}
	newLower := pad8(HeaderBytes + 2*(count+1))
	if newLower <= int(n.upper)-size {
		return true, nil
	}
	live, err := slottedLive(pe.view, count, int(n.upper))
	if err != nil {
		return false, err
	}
	return newLower <= PageSize-live-size, nil
}

// used returns the bytes of the page body in use: FIXED entries, or SLOTTED
// live entries plus the slot array.
func used(pe *pageEdit, n *node) (int, error) {
	if n.layout == LayoutFixed {
		return int(n.count) * int(n.entryWidth), nil
	}
	live, err := slottedLive(pe.view, int(n.count), int(n.upper))
	if err != nil {
		return 0, err
	}
	return live + 2*int(n.count), nil
}

// entryUse returns the bytes of the page body that entry i uses, as [used] counts them.
func entryUse(pe *pageEdit, n *node, i int) (int, error) {
	if n.layout == LayoutFixed {
		return int(n.entryWidth), nil
	}
	size, err := imgEntrySize(pe.view, slotAt(pe.view, i), int(n.upper))
	return size + 2, err
}

// underfull reports whether a page uses at most a quarter of its body
// (vmcache BTreeNodeHeader::underFullSize insight).
func underfull(u int) bool { return 4*u <= bodyBytes }

// insertAt applies the insert of the encoded entry ent at index i.
func insertAt(pe *pageEdit, n *node, i int, ent []byte) error {
	if n.layout == LayoutFixed {
		return pe.fixedInsert(i, ent)
	}
	return pe.slotInsert(i, ent)
}

// Insert adds e to the tree. It fails with ErrKeyExists, changing nothing,
// when the key is present, and with ErrEntryTooLarge or ErrInvalidKey for an
// entry the tree's shape does not accept. The leaf change is logged through
// lg; a split the insert needs is logged first, as its own SMO record.
func (t *Tree) Insert(ctx context.Context, e Entry, lg Logger) error {
	return t.write(ctx, e, false, lg)
}

// Update replaces the value and flags of the entry with e's key. It fails with
// ErrKeyNotFound, changing nothing, when the key is absent. A SLOTTED entry
// that grows may split the leaf first (own SMO record).
func (t *Tree) Update(ctx context.Context, e Entry, lg Logger) error {
	return t.write(ctx, e, true, lg)
}

// write is [Tree.Insert], or with replace [Tree.Update].
func (t *Tree) write(ctx context.Context, e Entry, replace bool, lg Logger) error {
	if err := t.checkEntry(e); err != nil {
		return err
	}
	buf := t.env.getBuf()
	defer t.env.putBuf(buf)
	ent := t.encodeLeaf(buf[:0], e)
	// The leaf held between two steps: released on every return, and when a
	// method of ctx or a hook of lg panics.
	var pe *pageEdit
	defer func() {
		if pe != nil {
			t.abandon(pe)
		}
	}()
	for {
		leaf, err := t.lockLeaf(ctx, e.Key)
		if err != nil {
			return err
		}
		pe = leaf
		n := pe.node()
		idx, found, ok := t.imgSearch(pe.view, &n, e.Key, false)
		switch {
		case !ok:
			return corrupt(t.env.kind, pe.r.page, "B+tree leaf entry invalid")
		case found && !replace:
			return ErrKeyExists
		case !found && replace:
			return ErrKeyNotFound
		}
		done, err := t.putEntry(ctx, &pe, &n, idx, found, ent, len(e.Key), lg)
		if done || err != nil {
			return err
		}
		if err := t.splitYielding(ctx, lg, e.Key, len(ent)); err != nil {
			return err
		}
	}
}

// putEntry stores the encoded entry ent, whose key has keyLen bytes, in the exclusively latched
// leaf *held with header n, and logs the change through lg: over entry idx when found is set, else as
// a new entry before it. It reports false, and has released the leaf, when the leaf has no room: the
// caller splits it and searches again. *held is nil once the leaf is released; an error before
// that leaves it to the caller.
func (t *Tree) putEntry(ctx context.Context, held **pageEdit, n *node, idx int, found bool, ent []byte, keyLen int, lg Logger) (done bool, err error) {
	pe := *held
	fits, err := t.fitsPut(pe, n, idx, found, len(ent))
	if err != nil {
		return false, err
	}
	if !fits {
		*held = nil
		t.abandon(pe)
		return false, nil
	}
	if err := t.fillValue(ctx, lg, ent, keyLen); err != nil {
		return false, err
	}
	switch {
	case !found:
		err = insertAt(pe, n, idx, ent)
	case n.layout == LayoutFixed:
		err = pe.fixedPut(idx, int(t.desc.KeyWidth), ent[t.desc.KeyWidth:])
	default:
		err = pe.slotReplace(idx, ent)
	}
	if err != nil {
		abandonFill(lg)
		return false, err
	}
	*held = nil // commitLeaf releases it
	return true, t.commitLeaf(pe, lg)
}

// fitsPut reports whether the leaf pe with header n has room for an entry of size bytes, new or
// (found) in the place of entry idx.
func (t *Tree) fitsPut(pe *pageEdit, n *node, idx int, found bool, size int) (bool, error) {
	if !found {
		fits, err := fitsInsert(pe, n, size)
		if err != nil {
			return false, corrupt(t.env.kind, pe.r.page, err.Error())
		}
		return fits, nil
	}
	if n.layout == LayoutFixed {
		return true, nil
	}
	_, klen, vlen, _, ok := imgSlotted(pe.view, n, idx)
	if !ok {
		return false, corrupt(t.env.kind, pe.r.page, "B+tree leaf entry invalid")
	}
	old := slottedEntrySize(klen, vlen)
	if size == old {
		return true, nil
	}
	live, err := slottedLive(pe.view, int(n.count), int(n.upper))
	if err != nil {
		return false, corrupt(t.env.kind, pe.r.page, err.Error())
	}
	return pad8(HeaderBytes+2*int(n.count)) <= PageSize-(live-old)-size, nil
}

// Delete removes the entry with key and reports whether it was present. The
// leaf change is logged through lg. A leaf left at most a quarter full is then
// merged with its right sibling when both fit one page (own SMO record); an
// error of that merge is returned with found = true, the delete itself being
// logged.
//
// The leaf change and the merge each exclude the release of the tree
// ([Directory.Release], [Forest.Drop], [Forest.DropEmpty]), so a caller needs
// no registration in the reader horizon: a rollback on the background pool has
// none. A release may run between the two; the merge then finds no tree.
func (t *Tree) Delete(ctx context.Context, key []byte, lg Logger) (bool, error) {
	if err := t.checkKey(key); err != nil {
		return false, err
	}
	found, under, err := t.deleteEntry(ctx, key, lg)
	if err != nil || !under {
		return found, err
	}
	c, cn := t.yieldCredits(lg)
	if err := t.mergeExcluded(ctx, key); err != nil && !errors.Is(err, pagecache.ErrWouldBlock) {
		return true, err
	}
	// A try-only caller (purge, format §15.1) that found a latch busy
	// leaves the merge, an optimisation, to a later delete.
	return true, t.retakeCredits(ctx, c, cn)
}

// deleteEntry is the leaf change of [Tree.Delete]. under reports a leaf left
// underfull.
func (t *Tree) deleteEntry(ctx context.Context, key []byte, lg Logger) (found, under bool, err error) {
	gate, err := t.excludeRelease(ctx, lg)
	if err != nil {
		return false, false, err
	}
	if gate != nil {
		defer gate.leave()
	}
	leaf, err := t.lockLeaf(ctx, key)
	if err != nil {
		return false, false, err
	}
	pe := leaf
	defer func() {
		if pe != nil {
			t.abandon(pe)
		}
	}()
	n := pe.node()
	idx, found, ok := t.imgSearch(pe.view, &n, key, false)
	if !ok {
		return false, false, corrupt(t.env.kind, pe.r.page, "B+tree leaf entry invalid")
	}
	if !found {
		return false, false, nil
	}
	// What the page holds after the delete, computed before it: the edit shows the change
	// only once it is published.
	u, uerr := used(pe, &n)
	if uerr == nil {
		var gone int
		if gone, uerr = entryUse(pe, &n, idx); uerr == nil {
			u -= gone
		}
	}
	if n.layout == LayoutFixed {
		err = pe.fixedDelete(idx)
	} else {
		err = pe.slotDelete(idx)
	}
	if err != nil {
		return false, false, err
	}
	root := n.isRoot()
	pe = nil // commitLeaf releases it
	if err := t.commitLeaf(leaf, lg); err != nil {
		return false, false, err
	}
	return true, uerr == nil && !root && underfull(u), nil
}

// mergeExcluded is [Tree.merge] from the leaf level, excluding the release of
// the tree.
func (t *Tree) mergeExcluded(ctx context.Context, key []byte) error {
	gate, err := t.excludeRelease(ctx, nil)
	if err != nil {
		return err
	}
	if gate != nil {
		defer gate.leave()
	}
	return t.merge(ctx, key, 0)
}

// InsertUnique adds e unless an existing entry whose key shares e's first
// prefixLen bytes conflicts. While it holds the exclusive latch of the leaf
// where that prefix starts — the point every unique inserter of the prefix
// serialises on (PostgreSQL REL_18_7 _bt_doinsert, nbtinsert.c:102) — it runs
// check on every entry of the prefix run, reading the leaves to the right as
// needed, then inserts into the leaf e's key belongs to. ErrUniqueViolation
// (a conflict), ErrUniqueWait (check asked to wait) and ErrKeyExists change
// nothing and hold nothing. prefixLen must be in [1, len(e.Key)] and, for a
// FIXED tree, a multiple of 8.
func (t *Tree) InsertUnique(ctx context.Context, e Entry, prefixLen int, check UniqueCheck, lg Logger) error {
	if err := t.checkEntry(e); err != nil {
		return err
	}
	if prefixLen < 1 || prefixLen > len(e.Key) || (t.desc.Layout == LayoutFixed && prefixLen%8 != 0) || check == nil {
		return fmt.Errorf("%w: unique prefix of %d bytes", ErrInvalidKey, prefixLen)
	}
	buf, lowBuf := t.env.getBuf(), t.env.getBuf()
	defer t.env.putBuf(lowBuf)
	defer t.env.putBuf(buf)
	ent := t.encodeLeaf(buf[:0], e)
	prefix := e.Key[:prefixLen]
	low := lowBuf[:0]
	low = append(low, prefix...)
	if t.desc.Layout == LayoutFixed {
		low = append(low, make([]byte, len(e.Key)-prefixLen)...)
	}
	for attempt := 0; ; attempt++ {
		need, err := t.insertUniqueOnce(ctx, e, ent, prefix, low, check, lg)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, errRestart):
			if err := t.env.backoff(ctx, attempt, waitFrame{}); err != nil {
				return err
			}
		case need > 0:
			if err := t.splitYielding(ctx, lg, e.Key, need); err != nil {
				return err
			}
		default:
			return err
		}
	}
}

// errNeedSplit is the internal signal that the target leaf has no room.
var errNeedSplit = errors.New("btree: leaf needs a split")

func (t *Tree) insertUniqueOnce(ctx context.Context, e Entry, ent, prefix, low []byte, check UniqueCheck, lg Logger) (int, error) {
	env := t.env
	first, err := t.lockLeaf(ctx, low)
	if err != nil {
		return 0, err
	}
	defer t.abandonIfHeld(first)
	n := first.node()
	idx, _, ok := t.imgSearch(first.view, &n, low, false)
	if !ok {
		return 0, corrupt(env.kind, first.r.page, "B+tree leaf entry invalid")
	}
	// Run the check over the prefix run, from the first leaf rightwards.
	verdict, err := t.checkRun(ctx, first, &n, idx, prefix, check)
	if err != nil {
		return 0, err
	}
	switch verdict {
	case UniqueConflict:
		return 0, ErrUniqueViolation
	case UniqueWait:
		return 0, ErrUniqueWait
	}
	// Find and latch the leaf e.Key belongs to: the first leaf, or a leaf to
	// its right (left-to-right latch order), reached optimistically.
	target := first
	p := path{own: &first.r}
	var failed waitFrame
	if err := t.descend(ctx, e.Key, 0, modeOptimistic, &p, &failed); err != nil {
		env.releasePath(&p)
		if errors.Is(err, errEmpty) {
			return 0, errRestart
		}
		return 0, err
	}
	leaf := p.last()
	if leaf.r.page != first.r.page {
		r := leaf.r
		env.releasePath(&p)
		if err := env.upgrade(ctx, &r); err != nil {
			return 0, err
		}
		target = env.editLeaf(r)
		defer t.abandonIfHeld(target)
	} else {
		env.releasePath(&p)
	}
	tn := target.node()
	if reason, ok := tn.conforms(t.desc, t.owner, 0); !ok {
		return 0, corrupt(env.kind, target.r.page, reason)
	}
	ti, found, ok := t.imgSearch(target.view, &tn, e.Key, false)
	if !ok {
		return 0, corrupt(env.kind, target.r.page, "B+tree leaf entry invalid")
	}
	if found {
		return 0, ErrKeyExists
	}
	fits, err := fitsInsert(target, &tn, len(ent))
	if err != nil {
		return 0, corrupt(env.kind, target.r.page, err.Error())
	}
	if !fits {
		return len(ent), errNeedSplit
	}
	if err := t.fillValue(ctx, lg, ent, len(e.Key)); err != nil {
		return 0, err
	}
	if err := insertAt(target, &tn, ti, ent); err != nil {
		abandonFill(lg)
		return 0, err
	}
	ch, err := target.change()
	if err != nil {
		abandonFill(lg)
		return 0, err
	}
	return 0, env.logLeaf(target, ch, lg)
}

// abandonIfHeld releases pe if it still holds its latch.
func (t *Tree) abandonIfHeld(pe *pageEdit) {
	if pe.r.latch != latchNone {
		t.abandon(pe)
	}
}

// checkRun calls check on every entry with the given prefix, starting at
// index idx of the latched first leaf and continuing through right siblings
// copied optimistically (or under S after retries). It stops at the first
// non-OK verdict.
func (t *Tree) checkRun(ctx context.Context, first *pageEdit, n *node, idx int, prefix []byte, check UniqueCheck) (UniqueVerdict, error) {
	env := t.env
	img, cur, page := first.view, *n, first.r.page
	var copyBuf *pageEdit
	defer func() {
		if copyBuf != nil {
			env.done(copyBuf)
		}
	}()
	limit := env.alloc.Extent()
	for pages := uint64(0); pages <= limit; pages++ {
		for i := idx; i < int(cur.count); i++ {
			k, v, f, ok := t.imgEntry(img, &cur, i)
			if !ok {
				return UniqueOK, corrupt(env.kind, page, "B+tree leaf entry invalid")
			}
			if !bytes.HasPrefix(k, prefix) {
				return UniqueOK, nil
			}
			if verdict := check(Entry{Key: k, Value: v, Flags: f}); verdict != UniqueOK {
				return verdict, nil
			}
		}
		right := cur.right
		if right == 0 {
			return UniqueOK, nil
		}
		if !env.checkPage(right) {
			return UniqueOK, corrupt(env.kind, page, "B+tree right sibling out of range")
		}
		if copyBuf == nil {
			copyBuf, _ = env.edits.Get().(*pageEdit)
			if copyBuf == nil {
				copyBuf = new(pageEdit)
			}
		}
		if err := t.copyPage(ctx, right, &copyBuf.img); err != nil {
			return UniqueOK, err
		}
		next := imgNode(&copyBuf.img)
		if _, ok := next.conforms(t.desc, t.owner, 0); !ok || next.left != page {
			// The chain changed under us (a split or merge to the right):
			// restart the whole insert.
			return UniqueOK, errRestart
		}
		img, cur, page, idx = &copyBuf.img, next, right, 0
	}
	return UniqueOK, corrupt(env.kind, page, "B+tree sibling chain longer than the file")
}

// copyPage copies a consistent image of page into img: optimistic copies,
// then under the shared latch after retries (3390 C4). It checks ctx first:
// a page-cache hit does not, and the sibling and level walks that call it
// once per page (checkRun, pageWalk.next, retireLevel) observe cancellation here.
func (t *Tree) copyPage(ctx context.Context, page uint64, img *[PageSize]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e := t.env
	var failed waitFrame
	for attempt := 0; ; attempt++ {
		r, err := e.open(ctx, page, modeFor(attempt), &failed)
		if err == nil {
			copyFrame(&r, img)
			ok := e.valid(&r)
			e.close(&r)
			if ok {
				return nil
			}
			failed, err = r.waitFrame(), errRestart
		}
		if !errors.Is(err, errRestart) {
			return err
		}
		if err := e.backoff(ctx, attempt, failed); err != nil {
			return err
		}
	}
}
