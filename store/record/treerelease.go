package record

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
)

// When the tree of a dropped index is released (rmp #4040; docs/storage-format-v1.md §12.1).
//
// The release makes the tree id free for the next index. An undo record of an index entry
// names its tree by that id alone, and rollback removes the entry by tree id and key. A
// transaction that wrote to the index may still have to be rolled back when purge reaches the
// DROP: it holds no snapshot once its rollback is in the pool, and recovery rolls back the
// transactions of a crash after the open. If the id named another index by then, the rollback
// would remove committed entries of that one: a read misses a row, and a UNIQUE constraint
// accepts a duplicate.
//
// So purge of a DROP marks the tree DROPPED, which a rollback finds and leaves alone, and
// removes the definition. The tree then waits until every rollback that was unfinished at some
// time after purge reached the DROP has ended. That covers every transaction whose undo names
// the tree:
//
//   - It took the index from the registry, so it began before the DROP was published, and it
//     held a snapshot older than the DROP until its rollback was handed to the pool. Purge
//     reaches the DROP only when no such snapshot is left, so the transaction has committed,
//     has been rolled back, or is being rolled back.
//   - After a crash each transaction without an outcome is registered as being rolled back
//     before the open returns.
//
// A later transaction cannot name the tree, because the index has left the registry. So no undo
// record that will ever be applied names an id that is free. This holds across a crash too: the
// end of a rollback is in the log before the release.
//
// A DROPPED tree keeps its entry in the root directory, and no id with an entry is given out
// ([SchemaStore.CreateWithTree]). When the process ends while trees wait, no definition names
// them any more; the first pass after the next open finds them by their entries.
//
// Purge does not wait here. It goes on with the undo of all streams, and looks at the waiting
// trees at the end of each pass; the end of a rollback wakes it.

// treeQueue holds the DROPPED trees that wait for their release. It is used by the purge
// goroutine alone. Its size is bounded by the number of tree ids and of undo streams.
type treeQueue struct {
	// first are the trees that wait for the rollbacks in on, and then the trees dropped
	// since on was taken. Two groups are enough: a rollback that a tree of then waits for is
	// still unfinished when on is taken anew, or has ended.
	first []uint32
	on    []uint64
	then  []uint32
	// found reports that the trees of an earlier process are in the queue.
	found bool
}

// add puts tree into the queue, once.
func (q *treeQueue) add(tree uint32) {
	if !slices.Contains(q.first, tree) && !slices.Contains(q.then, tree) {
		q.then = append(q.then, tree)
	}
}

// AfterPass releases the dropped trees that no unfinished rollback can name, and reports
// whether it released one. It is the AfterPass of [undo.PurgeConfig], on the purge goroutine:
// a busy latch returns pagecache.ErrWouldBlock and the next pass goes on.
func (p *SchemaPurger) AfterPass(ctx context.Context) (released bool, err error) {
	q := &p.queue
	defer func() { p.waiting.Store(int64(len(q.first) + len(q.then))) }()
	// Pages that an error kept from the reclaimer after the release of their tree, or after a
	// failed index build.
	if err := p.dir.FinishReleases(ctx); err != nil {
		return false, err
	}
	if !q.found {
		if err := p.findDropped(ctx); err != nil {
			return false, err
		}
		q.found = true
	}
	for {
		q.on = slices.DeleteFunc(q.on, func(txid uint64) bool {
			st, _ := p.status.Resolve(txid)
			return st != mvcc.StatusAborting
		})
		if len(q.on) > 0 {
			return released, nil
		}
		for len(q.first) > 0 {
			if err := p.releaseDropped(ctx, q.first[len(q.first)-1]); err != nil {
				return released, err
			}
			// Off the queue before its last pages are handed over: its id is free (rmp #4168).
			q.first = q.first[:len(q.first)-1]
			released = true
			if err := p.dir.FinishReleases(ctx); err != nil {
				return released, err
			}
		}
		if len(q.then) == 0 {
			return released, nil
		}
		q.first, q.then = q.then, q.first
		q.on = p.status.AppendAborting(q.on)
	}
}

// releaseDropped frees the pages of tree, DROPPED, and its id.
func (p *SchemaPurger) releaseDropped(ctx context.Context, tree uint32) error {
	select {
	case p.s.sem <- struct{}{}:
	default:
		return pagecache.ErrWouldBlock
	}
	defer p.s.release()
	if err := p.dir.Release(ctx, tree); err != nil && !errors.Is(err, btree.ErrTreeNotFound) {
		return fmt.Errorf("record: release dropped tree %d: %w", tree, err)
	}
	p.trees.Add(1)
	return nil
}

// findDropped puts the trees into the queue that an earlier process dropped and did not release.
// One that a definition still names is left to the purge of its DROP.
func (p *SchemaPurger) findDropped(ctx context.Context) error {
	select {
	case p.s.sem <- struct{}{}:
	default:
		return pagecache.ErrWouldBlock
	}
	defer p.s.release()
	trees, err := p.dir.AppendDropped(ctx, nil)
	if err != nil || len(trees) == 0 {
		return err
	}
	named, err := p.s.namedTreesLocked(ctx)
	if err != nil {
		return err
	}
	for _, tree := range trees {
		if !named.has(tree) {
			p.queue.add(tree)
		}
	}
	return nil
}
