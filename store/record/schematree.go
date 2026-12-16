package record

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// schematree.go — the backing-tree id allocator of the schema store (sprint
// 382 task 3444; docs/storage-format-v1.md §5.2 meta slot 4, §12.1, §12.3,
// §15.6).
//
// A definition that needs a backing index tree (a property index, the index
// of a UNIQUE constraint) gets its tree id here, in the same critical section
// — the store's write semaphore — as the SCHEMA write that names it, so the
// two rules of §15.6 hold by construction:
//
//  1. an id is handed out only when its root-directory entry is clear and no
//     SCHEMA entry names it: a fresh id above the high-water was never handed
//     out; a reused id is checked against the directory and every SCHEMA
//     head, which purge changes only under the same semaphore
//     (SchemaPurger), so no release or removal can interleave;
//  2. the SCHEMA entry naming the tree is written before the tree is created:
//     the caller creates the tree (btree.Directory.Create) only after
//     [SchemaStore.CreateWithTree] returns. A purge of a rolled-back CREATE
//     that named the same id earlier then finds the new entry and leaves the
//     tree alone (SchemaPurger.releaseTree).
//
// Fresh ids come from the user-tree high-water (meta slot 4), advanced by one
// redo-only SYS META_SET record, exactly as schema and token ids are. Once
// the high-water reaches btree.MaxTrees, released ids are reused: one scan of
// the SCHEMA tree (at most a few thousand definitions) and of the
// root-directory entries of the candidates.

// ErrTreeIDSpace reports that every user tree id (btree.FirstUserTree to
// btree.MaxTrees − 1) is in use or not yet released by purge.
var ErrTreeIDSpace = errors.New("record: index tree id space exhausted")

// treeSet is a bitset of tree ids, one bit per id below btree.MaxTrees.
type treeSet [(btree.MaxTrees + 63) / 64]uint64

// add marks id.
func (s *treeSet) add(id uint32) {
	if id < btree.MaxTrees {
		s[id/64] |= 1 << (id % 64)
	}
}

// has reports whether id is marked.
func (s *treeSet) has(id uint32) bool { return id < btree.MaxTrees && s[id/64]&(1<<(id%64)) != 0 }

// CreateWithTree writes def as a new definition of w's transaction, exactly
// as [SchemaStore.Create], after giving it a newly allocated backing tree id,
// which it returns; def.TreeID must be 0 and def.ID comes from
// [SchemaStore.NextID]. dir is the index.bin directory the id's entry is
// checked in. The caller then creates the tree
// (btree.Directory.Create(ctx, id, index.PropertyDescriptor())) — after this
// write, never before (§15.6). When the transaction rolls back, purge of its
// CREATE releases the tree, whether or not it was created.
//
// Errors are those of [SchemaStore.Create], ErrInvalidSchema for a def that
// already names a tree, ErrTreeIDSpace when no id is free, and the directory's
// and WAL's errors. On error no version was written; a fresh id the
// high-water already passed is reused later through the scan.
func (s *SchemaStore) CreateWithTree(ctx context.Context, w *SchemaWrite, def SchemaDef, dir *btree.Directory) (uint32, error) {
	if w == nil || w.Tx == nil {
		return 0, fmt.Errorf("%w: a schema write needs the transaction's undo handle", ErrInvalidConfig)
	}
	if dir == nil {
		return 0, fmt.Errorf("%w: a backing tree allocation needs the index.bin directory", ErrInvalidConfig)
	}
	if def.TreeID != 0 {
		return 0, fmt.Errorf("%w: tree id %d is allocated by the store, not by the caller", ErrInvalidSchema, def.TreeID)
	}
	// Validate with a placeholder id so that an invalid definition costs no
	// tree id.
	probe := def
	probe.TreeID = btree.FirstUserTree
	if err := probe.Validate(); err != nil {
		return 0, err
	}
	if err := s.acquire(ctx); err != nil {
		return 0, err
	}
	defer s.release()
	tree, err := s.allocTreeLocked(ctx, dir)
	if err != nil {
		return 0, err
	}
	def.TreeID = tree
	err = s.writeLocked(ctx, w, def.ID, func(_ *SchemaVersion, found bool) (schemaChange, error) {
		if found {
			return schemaChange{}, fmt.Errorf("%w: schema id %d", ErrSchemaExists, def.ID)
		}
		return schemaChange{def: def, hdrFlags: FlagInUse | FlagInserted, undoFlags: undo.FlagInserted, insert: true}, nil
	})
	if err != nil {
		return 0, err
	}
	return tree, nil
}

// allocTreeLocked returns a tree id that obeys §15.6 rule 1. The caller holds
// the write semaphore.
func (s *SchemaStore) allocTreeLocked(ctx context.Context, dir *btree.Directory) (uint32, error) {
	var hw [1]uint64
	if err := s.env.readMetaSlots(ctx, []int{pagefile.MetaSlotUserTreeHighWater}, hw[:]); err != nil {
		return 0, err
	}
	if hw[0] > uint64(btree.MaxTrees) {
		return 0, sysMetaCorrupt("user tree high-water above the tree id range")
	}
	next := max(hw[0], uint64(btree.FirstUserTree))
	if next < uint64(btree.MaxTrees) {
		id := uint32(next)
		// A fresh id was never handed out, so its entry must be clear: a
		// set entry means the high-water fell behind the directory.
		free, err := treeEntryClear(ctx, dir, id)
		if err != nil {
			return 0, err
		}
		if !free {
			return 0, corrupt("user tree high-water names a tree id whose root-directory entry is in use")
		}
		if err := s.env.logMetaSet(ctx, pagefile.MetaSlotUserTreeHighWater, hw[0], next+1); err != nil {
			return 0, err
		}
		return id, nil
	}
	named, err := s.namedTreesLocked(ctx)
	if err != nil {
		return 0, err
	}
	for id := btree.FirstUserTree; id < btree.MaxTrees; id++ {
		if named.has(id) {
			continue
		}
		free, err := treeEntryClear(ctx, dir, id)
		if err != nil {
			return 0, err
		}
		if free {
			return id, nil
		}
	}
	return 0, ErrTreeIDSpace
}

// treeEntryClear reports whether the root-directory entry of tree id is clear:
// not in use, not dropped, not releasing (btree.Directory.Open reports
// ErrTreeNotFound exactly then).
func treeEntryClear(ctx context.Context, dir *btree.Directory, id uint32) (bool, error) {
	_, err := dir.Open(ctx, id)
	switch {
	case err == nil, errors.Is(err, btree.ErrTreeDropped):
		return false, nil
	case errors.Is(err, btree.ErrTreeNotFound):
		return true, nil
	default:
		return false, err
	}
}

// namedTreesLocked returns the tree ids the head of some SCHEMA entry names —
// committed, in flight or a delete stamp not yet purged. The caller holds the
// write semaphore, so no entry changes during the scan; it decodes no text
// chain.
func (s *SchemaStore) namedTreesLocked(ctx context.Context) (*treeSet, error) {
	named := new(treeSet)
	c := s.tree.Seek(ctx, nil, nil)
	defer c.Close()
	var val []byte
	for c.Next() {
		k := c.Key()
		if len(k) != schemaKeyBytes || c.Flags() != 0 {
			return nil, corrupt("SCHEMA key malformed")
		}
		id := binary.BigEndian.Uint32(k)
		val = append(val[:0], c.Value()...)
		_, body, err := splitSchemaValue(val)
		if err != nil {
			return nil, err
		}
		d, _, err := decodeSchemaBody(id, body)
		if err != nil {
			return nil, err
		}
		if d.TreeID != 0 {
			named.add(d.TreeID)
		}
	}
	if err := c.Err(); err != nil {
		return nil, err
	}
	return named, nil
}
