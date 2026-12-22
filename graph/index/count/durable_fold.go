package count

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// collectLocked returns every cell held in RAM, in c.cellsBuf. The caller
// holds c.maint.
func (c *Counts) collectLocked() []*cell {
	buf := c.cellsBuf[:0]
	for i := range c.shards {
		sh := &c.shards[i]
		slot := sh.mu.rlock()
		for _, cl := range sh.m {
			buf = append(buf, cl)
		}
		sh.mu.runlock(slot)
	}
	c.cellsBuf = buf
	return buf
}

// releaseCells clears the collected cell pointers so that evicted cells are
// not kept alive by the reused buffer.
func (c *Counts) releaseCells(cells []*cell) {
	clear(cells)
	c.cellsBuf = cells[:0]
}

// Fold folds the RAM deltas into the COUNTS tree (§15.3 step 3): for every
// counter whose RAM log holds deltas the disk entry does not include, it
// writes count and lastChangeTS in one redo-only SYS COUNT_FOLD record, even
// when those deltas sum to zero, so that lastChangeTS covers every delta
// folded.
//
// frontier is the visible frontier after the checkpoint's barrier — every
// commit appended before the checkpoint's redo point is at or below it — and
// every commit at or below it must have been applied ([Counts.Apply] runs before
// the commit is published). Each counter is folded at max(frontier, its exact
// floor), a timestamp at or below which every commit is in RAM, so the folded
// value is the counter's value at a consistent instant and lastChangeTS is
// the largest commit ts folded into it. A COMMIT record of a folded delta
// precedes the fold record in the WAL, because Apply follows the COMMIT
// append; a crash in the middle of a fold leaves every counter either folded
// or not, which recovery's per-counter rule handles ([Counts.Replay]).
//
// The fold records are not forced; the checkpoint's SyncGroup makes them
// durable. Fold returns the first error, leaving the counters folded so far
// folded; it is ErrCountInvariant for a negative count, a tree, page-cache or
// WAL error, or ctx's error. Fold and [Counts.Trim] serialise with each other.
func (c *Counts) Fold(ctx context.Context, frontier uint64) error {
	c.maint.Lock()
	defer c.maint.Unlock()
	cells := c.collectLocked()
	defer c.releaseCells(cells)
	for _, cl := range cells {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.foldCell(ctx, cl, frontier); err != nil {
			return err
		}
	}
	return nil
}

// foldCell folds one counter. The caller holds c.maint.
func (c *Counts) foldCell(ctx context.Context, cl *cell, frontier uint64) error {
	cl.loadMu.Lock()
	defer cl.loadMu.Unlock()
	ds, err := c.loadDiskLocked(ctx, cl)
	if errors.Is(err, errEvicted) {
		return nil
	}
	if err != nil {
		return err
	}
	// The views are read without the stripe mutexes: every delta at or below
	// the fold timestamp is already published, and the views loaded are each
	// a consistent state of their stripe. foldSum pins the reclaimer, so
	// their chunks are not reused while they are summed (durable_reclaim.go).
	rel, last := c.foldSum(cl, frontier)
	if rel == cl.folded && last <= ds.last {
		// Nothing published since the entry was written.
		return nil
	}
	// New deltas that cancel out are folded too, to advance lastChangeTS:
	// recovery replays only the COMMIT records after the checkpoint's redo
	// point, so a cancelling pair on both sides of it would otherwise be
	// replayed in part against the old lastChangeTS (rmp #3736).
	count := ds.base + rel
	if count < 0 {
		return fmt.Errorf("%w: counter %x would fold to %d", ErrCountInvariant, cl.key.Bytes(), count)
	}
	last = max(last, ds.last)
	present, err := c.writeEntry(ctx, cl.key, count, last, ds.present)
	if err != nil {
		return err
	}
	cl.disk.Store(&diskState{base: ds.base, floor: ds.floor, count: count, last: last, present: present})
	cl.folded = rel
	c.folds.Add(1)
	return nil
}

// foldSum returns cl's RAM-relative value at max(frontier, every stripe's
// floor) and the largest commit ts folded into it, under a reclaimer pin.
func (c *Counts) foldSum(cl *cell, frontier uint64) (rel int64, last uint64) {
	p := c.rcl.pin()
	defer c.rcl.unpin(p)
	var views [countStripes]*stripeView
	at := frontier
	for i := range cl.stripes {
		if st := cl.stripes[i].Load(); st != nil {
			views[i] = st.view.Load()
			at = max(at, views[i].floor)
		}
	}
	for _, v := range views {
		if v == nil {
			continue
		}
		rel += v.base
		last = max(last, v.floor)
		for _, ch := range v.chunks {
			n := int(ch.n.Load())
			for i := range n {
				if e := &ch.e[i]; e.ts <= at {
					rel += e.delta
					last = max(last, e.ts)
				}
			}
		}
	}
	return rel, last
}

// writeEntry stores (count, last) as k's COUNTS entry in one SYS COUNT_FOLD
// record and reports that the entry now exists. present says whether the
// entry was found when the counter was loaded; the other write is tried when
// the tree disagrees (a bulk load may have built the entry since). The caller
// holds c.maint, which guards the record logger.
func (c *Counts) writeEntry(ctx context.Context, k Key, count int64, last uint64, present bool) (bool, error) {
	var cr wal.Credits
	if err := c.wal.AcquireCredits(ctx, &cr, foldCredits); err != nil {
		return present, fmt.Errorf("count: WAL credits for a fold: %w", err)
	}
	defer c.wal.ReleaseCredits(&cr)
	kb := k.Bytes()
	var val [countValueBytes]byte
	binary.LittleEndian.PutUint64(val[0:8], uint64(count))
	binary.LittleEndian.PutUint64(val[8:16], last)
	e := btree.Entry{Key: kb[:], Value: val[:]}
	c.rec.Credits = &cr
	defer func() { c.rec.Credits = nil }()
	var err error
	if present {
		if err = c.tree.Update(ctx, e, &c.rec); errors.Is(err, btree.ErrKeyNotFound) {
			err = c.tree.Insert(ctx, e, &c.rec)
		}
	} else {
		if err = c.tree.Insert(ctx, e, &c.rec); errors.Is(err, btree.ErrKeyExists) {
			err = c.tree.Update(ctx, e, &c.rec)
		}
	}
	if err != nil {
		return present, fmt.Errorf("count: folding counter %x: %w", kb, err)
	}
	return true, nil
}

// Trim drops, from every counter's RAM log, the deltas no active snapshot
// needs (commit ts at or below the oldest active snapshot, capped at the
// visible frontier) and evicts the counters that hold no delta the disk entry
// lacks, returning their memory to the account. The checkpoint runs it after
// [Counts.Fold]; purge may run it as the horizon advances. It returns ctx's
// error when cancelled. Trim and Fold serialise with each other.
func (c *Counts) Trim(ctx context.Context) error {
	c.maint.Lock()
	defer c.maint.Unlock()
	cells := c.collectLocked()
	defer c.releaseCells(cells)
	limit, frontier := c.trimLimit()
	var freed int64
	for _, cl := range cells {
		if err := ctx.Err(); err != nil {
			c.release(freed)
			return err
		}
		empty := true
		for i := range cl.stripes {
			st := cl.stripes[i].Load()
			if st == nil {
				continue
			}
			st.mu.Lock()
			freed += st.trimLocked(limit, c.rcl)
			if st.live >= stripeMaxEntries && frontier > limit {
				if f := st.trimLocked(frontier, c.rcl); f > 0 {
					freed += f
					c.forcedTrims.Add(1)
				}
			}
			if st.live != 0 {
				empty = false
			}
			st.mu.Unlock()
		}
		if empty {
			freed += c.evict(cl)
		}
	}
	c.release(freed)
	return nil
}

// evict removes cl from RAM when it holds no log entry and the disk entry
// includes every delta it published, and returns the bytes freed. A cell
// evicted this way is answered from the COUNTS entry alone (see
// [Counts.Count]). Lock order: shard, cl.mu, cl.loadMu, stripe mutexes.
func (c *Counts) evict(cl *cell) int64 {
	sh := c.shardOf(cl.key)
	sh.mu.lock()
	defer sh.mu.unlock()
	cl.mu.Lock()
	defer cl.mu.Unlock()
	cl.loadMu.Lock()
	defer cl.loadMu.Unlock()
	if cl.evicted.Load() {
		return 0
	}
	var held [countStripes]*stripe
	n := 0
	for i := range cl.stripes {
		if st := cl.stripes[i].Load(); st != nil {
			st.mu.Lock()
			held[n] = st
			n++
		}
	}
	defer func() {
		for _, st := range held[:n] {
			st.mu.Unlock()
		}
	}()
	var rel int64
	for _, st := range held[:n] {
		if st.live != 0 {
			return 0
		}
		rel += st.view.Load().base
	}
	if rel != cl.folded {
		return 0
	}
	for _, st := range held[:n] {
		st.evicted = true
	}
	cl.evicted.Store(true)
	delete(sh.m, cl.key)
	c.cells.Add(-1)
	c.evictions.Add(1)
	return cellBytes + int64(n)*stripeBytes
}
