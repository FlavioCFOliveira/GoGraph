package storecheck

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Bulk-load anchor tests (rmp #3756): a cleanly closed store whose index.bin
// anchor slot still names the pages of an unpublished bulk load is healthy;
// a malformed anchor is reported.

// anchorPages are the pages a pending-load state is built on: an internal
// page whose leftmost child is the first of two linked leaves.
type anchorPages struct {
	internal, leaf1, leaf2 uint64
}

// freeZeroPages returns n FREE, never-written, non-reserved index.bin pages
// that the WAL tail does not rebuild, from the end of the file down.
func freeZeroPages(t *testing.T, c *checker, n int) []uint64 {
	t.Helper()
	const k = pagefile.FileKindIndex
	var out []uint64
	for pg := c.pages[k] - 1; pg > 0 && len(out) < n; pg-- {
		if pagefile.IsReservedPage(k, pg) || c.code(k, pg) != pagefile.SpaceFree || c.typeOf(k, pg) != pagefile.PageTypeNone {
			continue
		}
		if c.redo != nil {
			if _, masked := c.redo.pages[pageKey{k, pg}]; masked {
				continue
			}
		}
		out = append(out, pg)
	}
	if len(out) < n {
		t.Fatalf("only %d free index.bin pages", len(out))
	}
	return out
}

// setSlot writes anchor into index.bin anchor slot 16 and returns the meta
// page's LSN, which the built pages take (a page LSN the log covers).
func setSlot(t *testing.T, c *checker, b *backend, anchor uint64) uint64 {
	t.Helper()
	var lsn uint64
	editPage(t, c, b, pagefile.FileKindIndex, pagefile.MetaPageNo, true, func(p *page) {
		lsn = getU64(p, 0)
		putU64(p, 64+8*pagefile.MetaSlotBulkAnchorFirst, anchor)
	})
	return lsn
}

// setCode sets the space-map code of index.bin page pg.
func setCode(t *testing.T, c *checker, b *backend, pg uint64, code pagefile.SpaceCode) {
	t.Helper()
	const k = pagefile.FileKindIndex
	_, mp, idx, ok := pagefile.SpaceMapLocate(k, pg)
	w, shift, ok2 := pagefile.SpaceMapField(idx)
	if !ok || !ok2 {
		t.Fatalf("index.bin page %d has no space-map field", pg)
	}
	editPage(t, c, b, k, mp, true, func(p *page) {
		putU64(p, 8*w, pagefile.WithSpaceCode(getU64(p, 8*w), shift, code))
	})
}

// writeNode writes an empty SLOTTED B+tree page of tree owner at level lvl
// with the given links.
func writeNode(t *testing.T, c *checker, b *backend, pg, lsn, owner uint64, lvl uint8, left, right, leftmost uint64) {
	t.Helper()
	editPage(t, c, b, pagefile.FileKindIndex, pg, true, func(p *page) {
		clear(p[:])
		putU64(p, 0, lsn)
		typ := pagefile.PageTypeBTreeLeaf
		if lvl > 0 {
			typ = pagefile.PageTypeBTreeInternal
		}
		p[12] = byte(typ)
		p[13] = pagefile.PageFormatVersion
		putU64(p, 16, owner)
		p[24], p[25] = btHeaderBytes, 0 // lower = 64
		p[26], p[27] = 0, 0x40          // upper = 16384
		putU64(p, btOffRight, right)
		putU64(p, btOffLeft, left)
		p[btOffLevel] = lvl
		p[btOffLayout] = byte(btree.LayoutSlotted)
		p[btOffKeyFormat] = byte(btree.KeyBytes)
		putU64(p, btOffLeftmost, leftmost)
	})
}

// buildPending writes a pending two-level load of tree owner on pp, names
// its internal page in slot 16 and marks the pages with codes.
func buildPending(t *testing.T, c *checker, b *backend, owner uint64, pp anchorPages, leaf2Code pagefile.SpaceCode) {
	t.Helper()
	lsn := setSlot(t, c, b, pp.internal)
	writeNode(t, c, b, pp.internal, lsn, owner, 1, 0, 0, pp.leaf1)
	writeNode(t, c, b, pp.leaf1, lsn, owner, 0, 0, pp.leaf2, 0)
	writeNode(t, c, b, pp.leaf2, lsn, owner, 0, pp.leaf1, 0, 0)
	setCode(t, c, b, pp.internal, pagefile.SpaceAllocated)
	setCode(t, c, b, pp.leaf1, pagefile.SpaceAllocated)
	setCode(t, c, b, pp.leaf2, leaf2Code)
}

// TestBulkLoadAnchors checks pending-load states and malformed anchors on
// clones of the fixture.
func TestBulkLoadAnchors(t *testing.T) {
	env := testfw.Begin(t)
	f := buildFixture(t, env, simBackend(t, env))
	base := inspect(t, f.b.input())
	owner := uint64(indexTree(t, base, "idx_a_i"))
	free := freeZeroPages(t, base, 4)
	pp := anchorPages{internal: free[0], leaf1: free[1], leaf2: free[2]}
	meta := fileName(pagefile.FileKindIndex)
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, b *backend)
		kind  Kind // "" = healthy
		page  uint64
	}{
		{name: "pending-load", build: func(t *testing.T, b *backend) {
			buildPending(t, base, b, owner, pp, pagefile.SpaceAllocated)
		}},
		{name: "pending-load-partly-retired", build: func(t *testing.T, b *backend) {
			buildPending(t, base, b, owner, pp, pagefile.SpaceRetired)
		}},
		{name: "anchor-outside-file", kind: KindMeta, page: pagefile.MetaPageNo, build: func(t *testing.T, b *backend) {
			setSlot(t, base, b, base.pages[pagefile.FileKindIndex]+5)
		}},
		{name: "anchor-reserved-page", kind: KindMeta, page: pagefile.MetaPageNo, build: func(t *testing.T, b *backend) {
			setSlot(t, base, b, 3) // the root directory
		}},
		{name: "anchor-not-btree", kind: KindMeta, page: pagefile.MetaPageNo, build: func(t *testing.T, b *backend) {
			setSlot(t, base, b, free[3]) // never written
		}},
		{name: "anchor-live-root", kind: KindPageShared, page: NoPage, build: func(t *testing.T, b *backend) {
			setSlot(t, base, b, base.s2.dir[uint32(owner)].root)
		}},
		{name: "anchor-broken-chain", kind: KindBTree, page: pp.leaf1, build: func(t *testing.T, b *backend) {
			buildPending(t, base, b, owner, pp, pagefile.SpaceAllocated)
			lsn := setSlot(t, base, b, pp.internal)
			writeNode(t, base, b, pp.leaf1, lsn, owner, 0, 0, base.pages[pagefile.FileKindIndex]+9, 0)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			b := cloneSim(t, f.b, env.Rand().Uint64())
			tc.build(t, b)
			b.refresh()
			rep := check(t, b.input(), LevelCrossRef)
			if tc.kind == "" {
				requireOK(t, rep)
				return
			}
			file := meta
			if tc.kind == KindPageShared {
				file = ""
			}
			requireFinding(t, rep, tc.kind, file, tc.page)
		})
	}
}
