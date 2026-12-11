package btree

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Forest is the multi-root B+tree of dense.bin (decision D12a,
// docs/storage-format-v1.md §12.10): one sub-tree per dense node, all of one
// shape, located through the root layer — a FIXED WORDS tree keyed by node id
// whose value is the sub-tree's root page, itself rooted in dense.bin meta
// slot 0. Sub-tree pages carry the node id as owner; root-layer pages carry
// RootLayerOwner.
//
// Forest is safe for concurrent use by any number of goroutines.
type Forest struct {
	env   *env
	layer Tree
	sub   Descriptor
}

// NewForest returns the forest of dense.bin served by cfg, whose sub-trees
// have shape sub (normally [DenseDescriptor] of the store's weight option).
func NewForest(cfg Config, sub Descriptor) (*Forest, error) {
	if err := sub.Validate(); err != nil {
		return nil, err
	}
	if sub.Layout != LayoutFixed {
		return nil, fmt.Errorf("%w: dense sub-trees are FIXED", ErrInvalidDescriptor)
	}
	e, err := newEnv(cfg, pagefile.FileKindDense)
	if err != nil {
		return nil, err
	}
	f := &Forest{env: e, sub: sub}
	f.layer = Tree{env: e, desc: RootLayerDescriptor(), owner: RootLayerOwner, where: rootInMeta}
	return f, nil
}

// RootLayer returns the root-layer tree: key node id (one little-endian
// word), value the sub-tree's root page. It serves scans over the dense nodes;
// its entries are changed only by [Forest.Create], [Forest.Drop] and the
// sub-trees' root changes.
func (f *Forest) RootLayer() *Tree { return &f.layer }

// Subtree returns the handle of nodeID's sub-tree. The handle does not check
// that the sub-tree exists; its operations fail with ErrTreeNotFound when it
// does not.
func (f *Forest) Subtree(nodeID uint64) Tree {
	return Tree{env: f.env, forest: f, desc: f.sub, owner: nodeID, node: nodeID, where: rootInLayer}
}

// nodeKey encodes nodeID as a root-layer key.
func nodeKey(nodeID uint64) [8]byte {
	var k [8]byte
	le.PutUint64(k[:], nodeID)
	return k
}

// Create creates nodeID's empty sub-tree: its root leaf and its root-layer
// entry, in one SMO record (kind 6). It fails with ErrTreeExists when the
// sub-tree exists.
func (f *Forest) Create(ctx context.Context, nodeID uint64) error {
	if nodeID == RootLayerOwner {
		return fmt.Errorf("%w: node id %d", ErrInvalidKey, nodeID)
	}
	key := nodeKey(nodeID)
	for {
		err := f.createOnce(ctx, nodeID, key[:])
		if !errors.Is(err, errNeedSplit) {
			return err
		}
		if err := f.layer.split(ctx, key[:], 0, int(f.layer.desc.EntryWidth)); err != nil {
			return err
		}
	}
}

func (f *Forest) createOnce(ctx context.Context, nodeID uint64, key []byte) error {
	e := f.env
	s, err := e.newSMO(ctx)
	if err != nil {
		return err
	}
	defer e.release(s)
	sub := f.Subtree(nodeID)
	return e.newPages(ctx, sub.hint(), 1, func(pages []allocPage) error {
		rpe, err := e.take(s, &pages[0])
		if err != nil {
			return err
		}
		lpe, err := f.layer.lockLeaf(ctx, key)
		if err != nil {
			return err
		}
		if err := e.adopt(s, lpe); err != nil {
			f.layer.abandon(lpe)
			return err
		}
		ln := lpe.node()
		idx, found, ok := f.layer.imgSearch(&lpe.img, &ln, key, false)
		if !ok {
			return corrupt(e.kind, lpe.r.page, "root-layer entry invalid")
		}
		if found {
			return fmt.Errorf("%w: dense node %d", ErrTreeExists, nodeID)
		}
		if int(ln.count) >= bodyBytes/f.layer.desc.leafWidth() {
			return errNeedSplit
		}
		if err := rpe.initPage(0, f.sub, nodeID, 0, 0, 0, nodeFlagRoot); err != nil {
			return err
		}
		var ent [16]byte
		copy(ent[:8], key)
		le.PutUint64(ent[8:], pages[0].al.Page)
		if err := lpe.fixedInsert(idx, ent[:]); err != nil {
			return err
		}
		if _, err := e.addMeta(ctx, s, pages, nil); err != nil {
			return err
		}
		return e.commit(s, 0, wal.SMOSubTreeCreate)
	})
}

// Drop removes nodeID's sub-tree: its root-layer entry in one SMO record
// (kind 7), then every page of the sub-tree goes to the Reclaimer. The caller
// runs it once no reader can still be inside the sub-tree (purge of an empty
// sub-tree past the horizon, §12.10). It fails with ErrTreeNotFound when the
// sub-tree does not exist.
func (f *Forest) Drop(ctx context.Context, nodeID uint64) error {
	e := f.env
	key := nodeKey(nodeID)
	s, err := e.newSMO(ctx)
	if err != nil {
		return err
	}
	lpe, err := f.layer.lockLeaf(ctx, key[:])
	if err != nil {
		e.release(s)
		return err
	}
	if err := e.adopt(s, lpe); err != nil {
		f.layer.abandon(lpe)
		e.release(s)
		return err
	}
	ln := lpe.node()
	idx, found, ok := f.layer.imgSearch(&lpe.img, &ln, key[:], false)
	var root uint64
	switch {
	case !ok:
		err = corrupt(e.kind, lpe.r.page, "root-layer entry invalid")
	case !found:
		err = fmt.Errorf("%w: dense node %d", ErrTreeNotFound, nodeID)
	default:
		_, v, _, _ := f.layer.imgEntry(&lpe.img, &ln, idx)
		root = le.Uint64(v)
		if !e.checkPage(root) {
			err = corrupt(e.kind, lpe.r.page, "root-layer entry names an invalid page")
			break
		}
		if err = lpe.fixedDelete(idx); err == nil {
			err = e.commit(s, 0, wal.SMOSubTreeDrop)
		}
	}
	after := lpe.node()
	u, uerr := used(lpe, &after)
	isRoot := after.isRoot()
	e.release(s)
	if err != nil {
		return err
	}
	sub := f.Subtree(nodeID)
	if err := sub.retireAll(ctx, root); err != nil {
		return err
	}
	if uerr == nil && !isRoot && underfull(u) {
		return f.layer.merge(ctx, key[:], 0)
	}
	return nil
}
