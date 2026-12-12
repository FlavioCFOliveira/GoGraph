package btree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// pageSource returns the image of page of file k: the live page cache, or a
// shadow rebuilt from the WAL (redo_test.go). A page never written reads as
// zero.
type pageSource func(k pagefile.FileKind, page uint64) (*[PageSize]byte, error)

// liveSource reads pages through h's page cache.
func (h *harness) liveSource(ctx context.Context) pageSource {
	return func(k pagefile.FileKind, page uint64) (*[PageSize]byte, error) {
		return h.readPage(ctx, k, page)
	}
}

// kv is one entry of a model or of a checked tree.
type kv struct {
	k, v []byte
	f    EntryFlags
}

func (e kv) String() string { return fmt.Sprintf("%x=%x/%d", e.k, e.v, e.f) }

// treeCheck walks one tree from its root and verifies every structural
// invariant of docs/storage-format-v1.md §11 a reader or writer relies on:
// page headers (conforms), ROOT flag on the root only, uniform leaf depth,
// strictly ascending keys, every key of a child inside its separator range,
// complete and consistent sibling chains per level, no page reached twice,
// every page inside the file extent and ALLOCATED in the space map.
type treeCheck struct {
	src    pageSource
	k      pagefile.FileKind
	t      *Tree
	extent uint64
	seen   map[uint64]node
	levels map[int][]uint64
	out    []kv
}

// treeShape is what a check learned about a tree's shape.
type treeShape struct {
	pages  []uint64
	height int
}

// checkTreeAt verifies the tree t whose root page is root (0: empty) and
// returns its entries in key order and its pages.
func checkTreeAt(src pageSource, k pagefile.FileKind, t *Tree, root, extent uint64) ([]kv, []uint64, error) {
	out, sh, err := checkTreeShape(src, k, t, root, extent)
	return out, sh.pages, err
}

// checkTreeShape is checkTreeAt, also returning the tree's height.
func checkTreeShape(src pageSource, k pagefile.FileKind, t *Tree, root, extent uint64) ([]kv, treeShape, error) {
	if root == 0 {
		return nil, treeShape{}, nil
	}
	c := &treeCheck{src: src, k: k, t: t, extent: extent, seen: map[uint64]node{}, levels: map[int][]uint64{}}
	top, err := c.walk(root, -1, true, nil, nil)
	if err != nil {
		return nil, treeShape{}, err
	}
	pages := make([]uint64, 0, len(c.seen))
	for lvl := 0; lvl <= top; lvl++ {
		chain := c.levels[lvl]
		if len(chain) == 0 {
			return nil, treeShape{}, fmt.Errorf("level %d of %d has no page", lvl, top)
		}
		for i, p := range chain {
			n := c.seen[p]
			wantLeft, wantRight := uint64(0), uint64(0)
			if i > 0 {
				wantLeft = chain[i-1]
			}
			if i+1 < len(chain) {
				wantRight = chain[i+1]
			}
			if n.left != wantLeft || n.right != wantRight {
				return nil, treeShape{}, fmt.Errorf("page %d level %d: links left %d right %d, want %d %d", p, lvl, n.left, n.right, wantLeft, wantRight)
			}
			pages = append(pages, p)
		}
	}
	if err := checkAllocated(src, k, pages, pagefile.SpaceAllocated); err != nil {
		return nil, treeShape{}, err
	}
	return c.out, treeShape{pages: pages, height: top + 1}, nil
}

// walk verifies page and its sub-tree, whose keys must lie in [lo, hi) (nil
// bounds are open), and returns the page's level.
func (c *treeCheck) walk(page uint64, lvl int, isRoot bool, lo, hi []byte) (int, error) {
	if page == 0 || page >= c.extent || pagefile.IsReservedPage(c.k, page) {
		return 0, fmt.Errorf("page %d outside the file (extent %d) or reserved", page, c.extent)
	}
	if _, dup := c.seen[page]; dup {
		return 0, fmt.Errorf("page %d reached twice", page)
	}
	img, err := c.src(c.k, page)
	if err != nil {
		return 0, fmt.Errorf("read page %d: %w", page, err)
	}
	n := imgNode(img)
	if reason, ok := n.conforms(c.t.desc, c.t.owner, lvl); !ok {
		return 0, fmt.Errorf("page %d: %s", page, reason)
	}
	if n.isRoot() != isRoot {
		return 0, fmt.Errorf("page %d: ROOT flag %v, want %v", page, n.isRoot(), isRoot)
	}
	c.seen[page] = n
	c.levels[int(n.level)] = append(c.levels[int(n.level)], page)
	keys := make([][]byte, 0, n.count)
	for i := range int(n.count) {
		key, val, f, ok := c.t.imgEntry(img, &n, i)
		if !ok {
			return 0, fmt.Errorf("page %d entry %d does not decode", page, i)
		}
		if i > 0 && c.t.cmpKeys(keys[i-1], key) >= 0 {
			return 0, fmt.Errorf("page %d entry %d key %x not above %x", page, i, key, keys[i-1])
		}
		if (lo != nil && c.t.cmpKeys(key, lo) < 0) || (hi != nil && c.t.cmpKeys(key, hi) >= 0) {
			return 0, fmt.Errorf("page %d entry %d key %x outside [%x, %x)", page, i, key, lo, hi)
		}
		keys = append(keys, bytes.Clone(key))
		if n.isLeaf() {
			c.out = append(c.out, kv{k: bytes.Clone(key), v: bytes.Clone(val), f: f})
		} else if len(val) != childBytes || f != 0 {
			return 0, fmt.Errorf("page %d internal entry %d: child of %d bytes, flags %d", page, i, len(val), f)
		}
	}
	if n.isLeaf() {
		return 0, nil
	}
	for i := -1; i < int(n.count); i++ {
		child, ok := c.t.imgChild(img, &n, i)
		if !ok {
			return 0, fmt.Errorf("page %d child %d does not decode", page, i)
		}
		clo, chi := lo, hi
		if i >= 0 {
			clo = keys[i]
		}
		if i+1 < int(n.count) {
			chi = keys[i+1]
		}
		if _, err := c.walk(child, int(n.level)-1, false, clo, chi); err != nil {
			return 0, err
		}
	}
	return int(n.level), nil
}

// checkAllocated verifies that every page of pages has space-map code want.
func checkAllocated(src pageSource, k pagefile.FileKind, pages []uint64, want pagefile.SpaceCode) error {
	for _, p := range pages {
		code, err := spaceCode(src, k, p)
		if err != nil {
			return err
		}
		if code != want {
			return fmt.Errorf("%s page %d: space-map code %d, want %d", k, p, code, want)
		}
	}
	return nil
}

// spaceCode reads the space-map code of page p of file k.
func spaceCode(src pageSource, k pagefile.FileKind, p uint64) (pagefile.SpaceCode, error) {
	g, mp, idx, ok := pagefile.SpaceMapLocate(k, p)
	if !ok {
		return 0, fmt.Errorf("%s page %d has no space-map field", k, p)
	}
	img, err := src(k, mp)
	if err != nil {
		return 0, err
	}
	if pagefile.PageType(img[offType]) != pagefile.PageTypeSpaceMap || le.Uint64(img[offOwner:]) != g {
		return 0, fmt.Errorf("%s space-map page %d of page %d has no valid header", k, mp, p)
	}
	w, shift, ok := pagefile.SpaceMapField(idx)
	if !ok {
		return 0, fmt.Errorf("%s page %d: space-map field out of range", k, p)
	}
	return pagefile.SpaceCodeAt(le.Uint64(img[8*w:]), shift), nil
}

// dirEntry reads the root-directory entry of tree id: root page and flags.
func dirEntry(src pageSource, id uint32) (root, flags uint64, err error) {
	page, w := dirLocation(id)
	img, err := src(pagefile.FileKindIndex, page)
	if err != nil {
		return 0, 0, err
	}
	return le.Uint64(img[8*w:]), le.Uint64(img[8*(w+1):]) >> 48, nil
}

// checkDirTree verifies directory tree t (IN_USE) and returns its entries.
func checkDirTree(src pageSource, t *Tree, extent uint64) ([]kv, []uint64, error) {
	root, flags, err := dirEntry(src, t.id)
	if err != nil {
		return nil, nil, err
	}
	if flags&treeInUse == 0 {
		return nil, nil, fmt.Errorf("tree %d not in use (flags %#x)", t.id, flags)
	}
	return checkTreeAt(src, pagefile.FileKindIndex, t, root, extent)
}

// forestRoot reads the root-layer root page from dense.bin meta slot 0.
func forestRoot(src pageSource) (uint64, error) {
	img, err := src(pagefile.FileKindDense, pagefile.MetaPageNo)
	if err != nil {
		return 0, err
	}
	return le.Uint64(img[8*metaRootWord():]), nil
}

// checkForest verifies the root layer and every sub-tree it names, and
// returns the entries and the shape of each sub-tree by node id. No page may
// belong to two trees.
func checkForest(src pageSource, f *Forest, extent uint64) (map[uint64][]kv, map[uint64]treeShape, error) {
	root, err := forestRoot(src)
	if err != nil {
		return nil, nil, err
	}
	layer, layerPages, err := checkTreeAt(src, pagefile.FileKindDense, &f.layer, root, extent)
	if err != nil {
		return nil, nil, fmt.Errorf("root layer: %w", err)
	}
	all := slices.Clone(layerPages)
	out := make(map[uint64][]kv, len(layer))
	shapes := make(map[uint64]treeShape, len(layer))
	for _, e := range layer {
		node, sroot := le.Uint64(e.k), le.Uint64(e.v)
		st := f.Subtree(node)
		ents, sh, err := checkTreeShape(src, pagefile.FileKindDense, &st, sroot, extent)
		if err != nil {
			return nil, nil, fmt.Errorf("sub-tree %d: %w", node, err)
		}
		if len(sh.pages) == 0 {
			return nil, nil, fmt.Errorf("sub-tree %d has a root-layer entry but no root page", node)
		}
		out[node], shapes[node] = ents, sh
		all = append(all, sh.pages...)
	}
	slices.Sort(all)
	for i := 1; i < len(all); i++ {
		if all[i] == all[i-1] {
			return nil, nil, fmt.Errorf("dense page %d belongs to two trees", all[i])
		}
	}
	return out, shapes, nil
}

// checkDirTreeShape verifies directory tree t and returns its entries and
// height.
func checkDirTreeShape(src pageSource, t *Tree, extent uint64) ([]kv, int, error) {
	root, flags, err := dirEntry(src, t.id)
	if err != nil {
		return nil, 0, err
	}
	if flags&treeInUse == 0 {
		return nil, 0, fmt.Errorf("tree %d not in use (flags %#x)", t.id, flags)
	}
	out, sh, err := checkTreeShape(src, pagefile.FileKindIndex, t, root, extent)
	return out, sh.height, err
}

// sameEntries reports the first difference between got and want.
func sameEntries(got, want []kv) error {
	for i := range min(len(got), len(want)) {
		if !bytes.Equal(got[i].k, want[i].k) || !bytes.Equal(got[i].v, want[i].v) || got[i].f != want[i].f {
			return fmt.Errorf("entry %d: got %v, want %v", i, got[i], want[i])
		}
	}
	if len(got) != len(want) {
		return fmt.Errorf("got %d entries, want %d", len(got), len(want))
	}
	return nil
}

// checkSubtree verifies one dense sub-tree, located through the live root
// layer, and returns its entries and height.
func (h *harness) checkSubtree(ctx context.Context, node uint64) ([]kv, int, error) {
	key := nodeKey(node)
	v, _, found, err := h.forest.layer.Get(ctx, key[:], nil)
	if err != nil {
		return nil, 0, err
	}
	if !found {
		return nil, 0, fmt.Errorf("sub-tree %d has no root-layer entry", node)
	}
	st := h.forest.Subtree(node)
	out, sh, err := checkTreeShape(h.liveSource(ctx), pagefile.FileKindDense, &st, le.Uint64(v), h.allocs[pagefile.FileKindDense].Extent())
	return out, sh.height, err
}

// dropSubtree drops a sub-tree a rapid iteration used, so the forest does
// not grow with the number of iterations. A sub-tree above MaxDropPages pages
// is left in place: checks are per sub-tree, so it costs nothing later.
func (h *harness) dropSubtree(ctx context.Context, tr *Tree) error {
	if err := h.forest.Drop(ctx, tr.node); err != nil && !errors.Is(err, ErrDropTooLarge) {
		return err
	}
	return nil
}
