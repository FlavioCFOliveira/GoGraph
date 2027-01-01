package btree

import (
	"context"
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
)

// EntryEditor decides and logs the change that [Tree.Edit] makes to one entry.
//
// An EntryEditor is used by one goroutine at a time.
type EntryEditor interface {
	Logger

	// EditEntry receives the value and the flags of the entry, or found false when the tree has
	// none with the key, and returns the value and flags the entry shall have; with change false the
	// tree stays as it is. value is what Edit appended to the dst of its caller.
	//
	// It runs while the tree holds no latch, so it may wait. What it returns is stored only when
	// the leaf has not changed since the value was read. Otherwise Edit reads again and calls it
	// again, so a second run must not repeat an effect of the first.
	EditEntry(ctx context.Context, value []byte, flags EntryFlags, found bool) (next []byte, nextFlags EntryFlags, change bool, err error)
}

// Edit reads the entry with key and changes it, or inserts it, as ed decides, in one descent of the
// tree: the leaf that the read found is latched exclusively, and the change is made there when the
// leaf is as it was read (rmp #4224). It reports whether the entry was changed. The value is read
// into dst, as by [Tree.Get]. A tree that ed leaves as it is takes no latch.
//
// The leaf change is logged as that of [Tree.Insert] or [Tree.Update], the [ValueFiller] and
// [CreditHolder] of ed included. Another descent follows only when another goroutine changed or
// latched the leaf meanwhile, when the tree has no root yet, or when the leaf has no room and is
// split first. Errors are those of Get, Insert and Update, and the error of ed unchanged.
func (t *Tree) Edit(ctx context.Context, key, dst []byte, ed EntryEditor) (changed bool, err error) {
	if err := t.checkKey(key); err != nil {
		return false, err
	}
	e := t.env
	buf := e.getBuf()
	defer e.putBuf(buf)
	// The leaf held between two steps, as in [Tree.write].
	var pe *pageEdit
	defer func() {
		if pe != nil {
			t.abandon(pe)
		}
	}()
	for attempt := 0; ; attempt++ {
		leaf, idx, value, flags, found, err := t.readEntry(ctx, key, dst)
		if err != nil {
			return false, err
		}
		next, nextFlags, change, err := ed.EditEntry(ctx, value, flags, found)
		if err != nil || !change {
			return false, err
		}
		entry := Entry{Key: key, Value: next, Flags: nextFlags}
		if err := t.checkEntry(entry); err != nil {
			return false, err
		}
		if leaf.w == nil { // an empty tree
			if err := t.growRoot(ctx, 0); err != nil && !errors.Is(err, errDone) {
				return false, err
			}
			continue
		}
		// The version of the frame is checked under the latch: the leaf is then the page that
		// was read, word for word, and idx and found hold.
		if err := e.upgrade(ctx, &leaf); err != nil {
			if !errors.Is(err, errRestart) {
				return false, err
			}
			if err := e.backoff(ctx, attempt, leaf.waitFrame()); err != nil {
				return false, err
			}
			continue
		}
		pe = e.editLeaf(leaf)
		n := pe.node()
		ent := t.encodeLeaf(buf[:0], entry)
		done, err := t.putEntry(ctx, &pe, &n, idx, found, ent, len(key), ed)
		if done || err != nil {
			return done && err == nil, err
		}
		if err := t.splitYielding(ctx, ed, key, len(ent)); err != nil {
			return false, err
		}
	}
}

// readEntry is [Tree.Get] that also returns an optimistic reference to the leaf, valid for the version
// of the page that was read, and the index of the entry in it. The reference has no words when the tree
// is empty. No latch is held.
func (t *Tree) readEntry(ctx context.Context, key, dst []byte) (leaf fref, idx int, value []byte, flags EntryFlags, found bool, err error) { //nolint:gocritic // tooManyResultsChecker: one caller, which takes the results apart at once
	e := t.env
	var p path
	var failed waitFrame
	for attempt := 0; ; attempt++ {
		value, flags, idx, found, err = t.getOnce(ctx, key, dst, modeFor(attempt), &p, &failed)
		if err == nil && p.depth > 0 {
			leaf = p.last().r
			if leaf.latch != latchNone {
				// Read under the shared latch, which path release gives back: keep the version that
				// it held still, as [env.upgrade] does.
				leaf.v, leaf.latch = pagecache.Version(e.frames.State(leaf.f).Version()), latchNone
			}
		}
		e.releasePath(&p)
		if !errors.Is(err, errRestart) {
			return leaf, idx, value, flags, found, err
		}
		if err := e.backoff(ctx, attempt, failed); err != nil {
			return fref{}, 0, dst, 0, false, err
		}
	}
}
