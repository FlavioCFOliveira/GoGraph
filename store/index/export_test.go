package index

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// InsertKeyForTest puts an entry with the key as given in the tree of p.
func InsertKeyForTest(ctx context.Context, p *PropIndex, key []byte) error {
	var credits wal.Credits
	if err := p.x.wal.AcquireCredits(ctx, &credits, recordCredits); err != nil {
		return err
	}
	defer p.x.wal.ReleaseCredits(&credits)
	var lg btree.RecordLogger
	p.x.purgeLog(&lg, &credits, mvcc.MakeTxID(1, 1, 0))
	return p.tree.Insert(ctx, btree.Entry{Key: key}, &lg)
}

// EqualEntriesForTest returns the entities of the entries of p that may hold a value equal
// to v.
func EqualEntriesForTest(ctx context.Context, c *Constraints, p *PropIndex, v value.PropertyValue) ([]uint64, error) {
	sc := newUniqueScratch()
	var err error
	if sc.enc, err = AppendKey(nil, v); err != nil {
		return nil, err
	}
	if sc.ch, err = appendChoices(nil, sc.enc); err != nil {
		return nil, err
	}
	err = c.gather(ctx, p, sc)
	return sc.cands, err
}

// SetRecheckHookForTest installs f as the hook of purge's re-check of no-flip
// records on x (nil removes it): f runs on the purge goroutine as a re-check
// starts, and the function it returns runs as the re-check ends.
func SetRecheckHookForTest(x *Indexes, f func() func()) {
	if f == nil {
		x.seam.hook.Store(nil)
		return
	}
	x.seam.hook.Store(&f)
}

// RecheckStatsForTest returns the number of re-checks of no-flip records that
// walked an entity, and of undo records their walks read, on x.
func RecheckStatsForTest(x *Indexes) (rechecks, reads uint64) {
	return x.seam.rechecks.Load(), x.seam.reads.Load()
}

// SetPurgeMemoryForTest bounds the entries purge of x keeps over all entities to n; 0 restores
// the bound.
func SetPurgeMemoryForTest(x *Indexes, n int) { x.seam.ahead.Store(int64(n)) }

// LookedOverForTest returns the number of versions purge of x has read to note them.
func LookedOverForTest(x *Indexes) uint64 { return x.seam.looked.Load() }

// SetHeadHookForTest installs f as the hook of the walks of purge on x (nil removes it): f runs
// on the purge goroutine, under the stripe of entity id, when a walk has read its newest version.
func SetHeadHookForTest(x *Indexes, f func(id uint64)) {
	if f == nil {
		x.seam.head.Store(nil)
		return
	}
	x.seam.head.Store(&f)
}
