package storecheck

// The corruption corpus (tasks 3643 and 3644): each row damages one clone of
// the fixture in one way — a simulated sector corruption (simdisk
// CorruptRange), a bit flip on read (faultfs FlipOnRead), or a direct byte
// edit with or without the page checksum recomputed — and requires the
// checker to report the expected kind at the expected file and page. Level-3
// rows recompute the checksum and keep every structure valid, so levels 1–2
// pass and only the cross-checks can see the damage.
//
// Layer: short.

import (
	"bytes"
	"encoding/binary"
	"os"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/synthkey"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// keyOff and valOff return the page offsets of the key and the value of
// entry e of tree.
func keyOff(tree uint32, e *entry) int {
	if d, ok := btree.SystemDescriptor(tree); ok && d.Layout == btree.LayoutFixed {
		return e.off
	}
	return e.off + btEntryHdrBytes
}

func valOff(tree uint32, e *entry) int {
	if d, ok := btree.SystemDescriptor(tree); ok && d.Layout == btree.LayoutFixed {
		return e.off + len(e.key)
	}
	return e.off + btEntryHdrBytes + pad8(len(e.key))
}

// leafPages returns the distinct leaf pages of a walked tree in key order.
func leafPages(ents []entry) []uint64 {
	var out []uint64
	for i := range ents {
		if len(out) == 0 || out[len(out)-1] != ents[i].page {
			out = append(out, ents[i].page)
		}
	}
	return out
}

// corruptRow is one row of the corpus.
type corruptRow struct {
	name string
	// level is the level the row is checked at.
	level Level
	// apply damages b and returns the expected finding's file and page
	// (NoPage: any page), and optionally an input to check instead of b's.
	apply func(t *testing.T, env *testfw.Env, c *checker, f *fixture, b *backend) (file string, pg uint64, in *Input)
	kind  Kind
}

// TestCorruptionCorpus runs every row of the corpus on its own clone of the
// fixture.
func TestCorruptionCorpus(t *testing.T) {
	env := testfw.Begin(t)
	f := buildFixture(t, env, simBackend(t, env))
	base := inspect(t, f.b.input())
	requireFixtureCoverage(t, base, f)
	for _, row := range append(structureRows(), crossRefRows()...) {
		t.Run(row.name, func(t *testing.T) {
			env := testfw.Begin(t)
			b := cloneSim(t, f.b, env.Rand().Uint64())
			// The clone is byte-identical to the fixture, so the fixture's
			// inspected state locates its structures.
			file, pg, in := row.apply(t, env, base, f, b)
			b.refresh()
			ci := b.input()
			if in != nil {
				ci = *in
			}
			if row.level == LevelCrossRef {
				if rep := check(t, ci, LevelStructure); !rep.OK() {
					t.Fatalf("level-3 corruption visible at level 2:\n%s", rep)
				}
			}
			rep := check(t, ci, row.level)
			requireFinding(t, rep, row.kind, file, pg)
			t.Logf("%s: %d finding(s), first %s", row.name, len(rep.Findings), rep.Findings[0])
		})
	}
}

// structureRows are the level-1 and level-2 rows (task 3643).
func structureRows() []corruptRow {
	return []corruptRow{
		{name: "data-page-bit-flip-corruptrange", level: LevelChecksum, kind: KindChecksum,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				const pg = 2
				if err := b.disk.CorruptRange(dataPath(b, pagefile.FileKindNodes), pg*pageSize+200, 1); err != nil {
					t.Fatal(err)
				}
				b.disk.CrashHost() // the live image reverts to the corrupted durable one
				return fileName(pagefile.FileKindNodes), pg, nil
			}},
		{name: "read-bit-flip-faultfs", level: LevelChecksum, kind: KindChecksum,
			apply: func(_ *testing.T, env *testfw.Env, _ *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				ctl := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
				in := Input{FS: ctl.PageFS(b.fs), WALFS: b.wal, Dir: b.dir}
				ctl.FlipOnRead(dataPath(b, pagefile.FileKindRels)) // the first read is page 0
				return fileName(pagefile.FileKindRels), 0, &in
			}},
		{name: "data-file-missing", level: LevelChecksum, kind: KindFile,
			apply: func(t *testing.T, _ *testfw.Env, _ *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				if err := b.disk.Remove(dataPath(b, pagefile.FileKindDense)); err != nil {
					t.Fatal(err)
				}
				return fileName(pagefile.FileKindDense), NoPage, nil
			}},
		{name: "page0-store-id-mismatch", level: LevelChecksum, kind: KindStoreID,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				editPage(t, c, b, pagefile.FileKindRels, 0, true, func(p *page) { putU64(p, 48, ^getU64(p, 48)) })
				return fileName(pagefile.FileKindRels), 0, nil
			}},
		{name: "crc-field-mismatch", level: LevelChecksum, kind: KindChecksum,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				pg := c.s2.dir[btree.TreeKeyByID].root
				editPage(t, c, b, pagefile.FileKindIndex, pg, false, func(p *page) { p[9] ^= 0x5A })
				return fileName(pagefile.FileKindIndex), pg, nil
			}},
		{name: "btree-swapped-keys", level: LevelStructure, kind: KindBTreeOrder,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				ents := c.tree(btree.TreeKeyByID)
				pg := ents[0].page
				editPage(t, c, b, pagefile.FileKindIndex, pg, true, func(p *page) {
					s0, s1 := binary.LittleEndian.Uint16(p[64:]), binary.LittleEndian.Uint16(p[66:])
					binary.LittleEndian.PutUint16(p[64:], s1)
					binary.LittleEndian.PutUint16(p[66:], s0)
				})
				return fileName(pagefile.FileKindIndex), pg, nil
			}},
		{name: "btree-broken-sibling", level: LevelStructure, kind: KindBTreeSibling,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				leaves := leafPages(c.tree(btree.TreeKeyByID))
				pg := leaves[0]
				editPage(t, c, b, pagefile.FileKindIndex, pg, true, func(p *page) { putU64(p, btOffRight, leaves[2]) })
				return fileName(pagefile.FileKindIndex), pg, nil
			}},
		{name: "page-in-two-trees", level: LevelStructure, kind: KindPageShared,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				shared := c.s2.dir[btree.TreeKeyByID].root
				e, ok := c.s2.dir[btree.TreeLabelIndex]
				if !ok {
					t.Fatal("fixture has no LABEL_INDEX directory entry")
				}
				editPage(t, c, b, pagefile.FileKindIndex, e.page, true, func(p *page) { putU64(p, e.off, shared) })
				return fileName(pagefile.FileKindIndex), shared, nil
			}},
		{name: "reachable-page-marked-free", level: LevelStructure, kind: KindSpaceMap,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				pg := c.s2.dir[btree.TreeKeyByID].root
				_, mp, idx, ok := pagefile.SpaceMapLocate(pagefile.FileKindIndex, pg)
				w, shift, ok2 := pagefile.SpaceMapField(idx)
				if !ok || !ok2 {
					t.Fatalf("no space-map field for page %d", pg)
				}
				editPage(t, c, b, pagefile.FileKindIndex, mp, true, func(p *page) {
					putU64(p, 8*w, pagefile.WithSpaceCode(getU64(p, 8*w), shift, pagefile.SpaceFree))
				})
				return fileName(pagefile.FileKindIndex), pg, nil
			}},
		{name: "wal-frame-checksum-flip", level: LevelChecksum, kind: KindWALFrame,
			apply: func(t *testing.T, _ *testfw.Env, _ *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				seg := framedSegment(t, b)
				editWAL(t, b, seg, func(data []byte) []byte {
					data[32+wal.PagedHeaderSize+4] ^= 0xFF // a payload byte of the segment's first frame
					return data
				})
				return walFile, NoPage, nil
			}},
		// No open reads a frame below the redo point (store/wal, redostart.go), so only a check can find this.
		{name: "wal-frame-below-the-redo-point", level: LevelChecksum, kind: KindWALFrame,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				seg := framedSegment(t, b)
				editWAL(t, b, seg, func(data []byte) []byte {
					first, err := wal.DecodePaged(bytes.NewReader(data[32:]))
					if err != nil {
						t.Fatal(err)
					}
					off := 32 + wal.PagedHeaderSize + len(first.Payload) // the second frame
					second, err := wal.DecodePaged(bytes.NewReader(data[off:]))
					if err != nil || second.Pos+uint64(wal.PagedHeaderSize+len(second.Payload)) >= c.ctl.CheckpointRedoPos {
						t.Fatalf("the second frame, at %d, is not below the redo point %d (%v)", second.Pos, c.ctl.CheckpointRedoPos, err)
					}
					data[off+wal.PagedHeaderSize+4] ^= 0xFF
					return data
				})
				return walFile, NoPage, nil
			}},
		// The fixture is closed, so its log ends with the checkpoint that the control file
		// names: a cut there is damage, and only bytes behind it can be an unsynced tail.
		{name: "wal-unsynced-tail", level: LevelChecksum, kind: KindTornTail,
			apply: func(t *testing.T, _ *testfw.Env, _ *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				segs := walSegments(t, b)
				editWAL(t, b, segs[len(segs)-1], func(data []byte) []byte { return append(data, "GGWA\x06\x00\x00\x00"...) })
				return walFile, NoPage, nil
			}},
		{name: "wal-segment-truncated-mid-frame", level: LevelChecksum, kind: KindWALFrame,
			apply: func(t *testing.T, _ *testfw.Env, _ *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				segs := walSegments(t, b)
				editWAL(t, b, segs[len(segs)-1], func(data []byte) []byte { return data[:len(data)-5] })
				return walFile, NoPage, nil
			}},
		{name: "undo-directory-pointer-out-of-range", level: LevelStructure, kind: KindUndo,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				sts := make([]int, 0, len(c.s2.streams))
				for st := range c.s2.streams {
					sts = append(sts, st)
				}
				if len(sts) == 0 {
					t.Fatal("fixture has no undo stream")
				}
				slices.Sort(sts)
				info := c.s2.streams[sts[0]]
				editPage(t, c, b, pagefile.FileKindUndo, info.page, true, func(p *page) { putU64(p, info.off+8, 1<<40) })
				return fileName(pagefile.FileKindUndo), info.page, nil
			}},
	}
}

// framedSegment returns the first WAL segment of b that holds a frame.
func framedSegment(t *testing.T, b *backend) string {
	t.Helper()
	for _, s := range walSegments(t, b) {
		if fileSize(t, b, s) > 32+36+8 {
			return s
		}
	}
	t.Fatal("no WAL segment holds a frame")
	return ""
}

// editWAL rewrites the WAL file p of simulated backend b with fn's result.
func editWAL(t *testing.T, b *backend, p string, fn func([]byte) []byte) {
	t.Helper()
	data, err := b.disk.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	data = fn(bytes.Clone(data))
	f, err := b.wal.OpenFile(p, os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// liveRel returns a live relationship of type name whose body is in its slot
// and that is not a loop.
func liveRel(t *testing.T, c *checker, name string) *relView {
	t.Helper()
	var tok uint32
	for id, ti := range c.s3.tokens[record.TokenRelType] {
		if ti.name == name {
			tok = id
		}
	}
	ids := make([]uint64, 0, len(c.s3.rels))
	for id := range c.s3.rels {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		r := c.s3.rels[id]
		if r.slot.Type == tok && r.slot.Src != r.slot.Dst && !r.slot.Header.Has(record.FlagHasDyn) {
			return r
		}
	}
	t.Fatalf("no inline %s relationship", name)
	return nil
}

// nodePage returns the page of node id in nodes.bin.
func nodePage(c *checker, id uint64) uint64 { return c.s2.nodes[c.s2.nodeIdx[id]].page }

// countEntry returns the COUNTS entry of the first key match accepts.
func countEntry(t *testing.T, c *checker, match func(count.Key) bool) *entry {
	t.Helper()
	ents := c.tree(btree.TreeCounts)
	for i := range ents {
		var kb [count.KeyBytes]byte
		copy(kb[:], ents[i].key)
		if match(count.KeyFromBytes(kb)) {
			return &ents[i]
		}
	}
	t.Fatal("no matching COUNTS entry")
	return nil
}

// crossRefRows are the level-3 rows (task 3644).
func crossRefRows() []corruptRow {
	nodesFile, relsFile, indexFile := fileName(pagefile.FileKindNodes), fileName(pagefile.FileKindRels), fileName(pagefile.FileKindIndex)
	return []corruptRow{
		{name: "dangling-relationship-endpoint", level: LevelCrossRef, kind: KindDanglingEndpoint,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				r := liveRel(t, c, "S")
				ghost := c.s2.meta[pagefile.FileKindNodes].Slots[pagefile.MetaSlotIDHighWater] + 1000
				editPage(t, c, b, pagefile.FileKindRels, r.rec.page, true, func(p *page) { putU64(p, r.rec.off+32, ghost) })
				return relsFile, r.rec.page, nil
			}},
		{name: "adjacency-missing-relationship", level: LevelCrossRef, kind: KindAdjacency,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				r := liveRel(t, c, "S")
				hw := c.s2.meta[pagefile.FileKindRels].Slots[pagefile.MetaSlotIDHighWater]
				free := uint64(0)
				for id := uint64(1); id < hw; id++ {
					if _, used := c.s2.relIdx[id]; !used {
						free = id
						break
					}
				}
				if free == 0 {
					t.Fatalf("no free relationship slot below the high-water %d", hw)
				}
				var img [record.RelSlotBytes]byte
				editPage(t, c, b, pagefile.FileKindRels, r.rec.page, false, func(p *page) { copy(img[:], p[r.rec.off:]) })
				binary.LittleEndian.PutUint64(img[8:], 0) // no undo history
				fpg, fslot, _ := record.RelLocation(free)
				editPage(t, c, b, pagefile.FileKindRels, fpg, true, func(p *page) { copy(p[record.RelSlotOffset(fslot):], img[:]) })
				return nodesFile, nodePage(c, r.slot.Src), nil
			}},
		{name: "adjacency-extra-entry", level: LevelCrossRef, kind: KindAdjacency,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				r := liveRel(t, c, "S")
				editPage(t, c, b, pagefile.FileKindRels, r.rec.page, true, func(p *page) {
					s := p[r.rec.off : r.rec.off+record.RelSlotBytes]
					clear(s[:21]) // keep the epoch (bytes 21–23)
					clear(s[record.RecordHeaderBytes:])
				})
				return nodesFile, nodePage(c, r.slot.Src), nil
			}},
		{name: "dense-degree-mismatch", level: LevelCrossRef, kind: KindDegree,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				e := countEntry(t, c, func(k count.Key) bool { return k.Kind() == count.CounterDegree })
				vo := valOff(btree.TreeCounts, e)
				editPage(t, c, b, pagefile.FileKindIndex, e.page, true, func(p *page) { putU64(p, vo, getU64(p, vo)+1) })
				return indexFile, e.page, nil
			}},
		{name: "label-index-missing-node", level: LevelCrossRef, kind: KindTokenIndex,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, f *fixture, b *backend) (string, uint64, *Input) {
				id := f.keyed[100]
				n := c.s3.nodes[id]
				if n == nil || len(n.labels) == 0 {
					t.Fatalf("keyed node %d not live with a label", id)
				}
				for _, be := range c.bitTree(btree.TreeLabelIndex) {
					if be.w0 == uint64(n.labels[0])<<32 && be.w1 == id>>6 {
						vo := valOff(btree.TreeLabelIndex, be.e)
						editPage(t, c, b, pagefile.FileKindIndex, be.e.page, true, func(p *page) { putU64(p, vo, getU64(p, vo)&^(1<<(id&63))) })
						return nodesFile, n.rec.page, nil
					}
				}
				t.Fatalf("no label-index entry of node %d", id)
				return "", 0, nil
			}},
		{name: "stale-property-index-entry", level: LevelCrossRef, kind: KindPropertyIndex,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				ents := c.tree(indexTree(t, c, "idx_a_i"))
				e := &ents[len(ents)-1]
				end := keyOff(16, e) + len(e.key)
				editPage(t, c, b, pagefile.FileKindIndex, e.page, true, func(p *page) {
					binary.BigEndian.PutUint64(p[end-8:], 0xFFFF_FFF0)
				})
				return indexFile, e.page, nil
			}},
		{name: "malformed-stale-property-index-entry", level: LevelCrossRef, kind: KindPropertyIndex,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, f *fixture, b *backend) (string, uint64, *Input) {
				ents := c.tree(indexTree(t, c, "idx_a_i"))
				e := &ents[len(ents)-1]
				id := f.keyed[0]
				if id == entryID(e.key) {
					id = f.keyed[1]
				}
				ko := keyOff(16, e)
				editPage(t, c, b, pagefile.FileKindIndex, e.page, true, func(p *page) {
					binary.BigEndian.PutUint64(p[ko+len(e.key)-8:], id)
					p[ko-4] |= byte(btree.FlagOversize) // without the length of an oversize key
				})
				return indexFile, e.page, nil
			}},
		{name: "unique-duplicate", level: LevelCrossRef, kind: KindConstraint,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, f *fixture, b *backend) (string, uint64, *Input) {
				a, dup := f.uniq[0], f.uniq[1]
				encOf := func(v int64) []byte { return binary.AppendVarint([]byte{byte(record.KindInt64)}, v) }
				from, to := encOf(1001), encOf(1000)
				r := c.s2.nodes[c.s2.nodeIdx[dup]]
				if r.slot.Header.Has(record.FlagHasDyn) {
					t.Fatalf("node %d body is not inline", dup)
				}
				editPage(t, c, b, pagefile.FileKindNodes, r.page, true, func(p *page) {
					body := p[r.off+32 : r.off+record.NodeSlotBytes]
					i := bytes.Index(body, from)
					if i < 0 {
						t.Fatalf("value 1001 not found in node %d (unique partner %d)", dup, a)
					}
					copy(body[i:], to)
				})
				return nodesFile, NoPage, nil
			}},
		{name: "count-off-by-one", level: LevelCrossRef, kind: KindCount,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				e := countEntry(t, c, func(k count.Key) bool { return k == count.NodesKey() })
				vo := valOff(btree.TreeCounts, e)
				editPage(t, c, b, pagefile.FileKindIndex, e.page, true, func(p *page) { putU64(p, vo, getU64(p, vo)+1) })
				return indexFile, e.page, nil
			}},
		{name: "statistics-bundle-byte-flip", level: LevelCrossRef, kind: KindStats,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				ents := c.tree(btree.TreeStats)
				for i := range ents {
					e := &ents[i]
					if e.flags == 0 {
						vo := valOff(btree.TreeStats, e)
						editPage(t, c, b, pagefile.FileKindIndex, e.page, true, func(p *page) { p[vo] = 0x7F })
						return indexFile, e.page, nil
					}
				}
				t.Fatal("no inline statistics bundle")
				return "", 0, nil
			}},
		{name: "user-key-collision", level: LevelCrossRef, kind: KindUserKey,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, f *fixture, b *backend) (string, uint64, *Input) {
				victim, other := f.keyed[1], f.keyed[2]
				ents := c.tree(btree.TreeIDByKey)
				for i := range ents {
					e := &ents[i]
					if binary.LittleEndian.Uint64(e.val[record.RecordHeaderBytes:]) == victim {
						vo := valOff(btree.TreeIDByKey, e) + record.RecordHeaderBytes
						editPage(t, c, b, pagefile.FileKindIndex, e.page, true, func(p *page) { putU64(p, vo, other) })
						return indexFile, e.page, nil
					}
				}
				t.Fatalf("no ID_BY_KEY entry of node %d", victim)
				return "", 0, nil
			}},
		{name: "stored-key-is-derived-key", level: LevelCrossRef, kind: KindUserKey,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, f *fixture, b *backend) (string, uint64, *Input) {
				epoch := c.s3.nodes[f.uniq[0]].rec.slot.Header.Epoch
				text := synthkey.Derived{Store: c.hdr.StoreID, ID: f.uniq[0], Epoch: epoch}.String()
				byID := uint64(NoPage)
				for i := range c.tree(btree.TreeKeyByID) {
					e := &c.s2.trees[btree.TreeKeyByID][i]
					if binary.BigEndian.Uint64(e.key) == f.short {
						vo := valOff(btree.TreeKeyByID, e) + 4
						editPage(t, c, b, pagefile.FileKindIndex, e.page, true, func(p *page) { copy(p[vo:], text) })
						byID = e.page
					}
				}
				for i := range c.tree(btree.TreeIDByKey) {
					e := &c.s2.trees[btree.TreeIDByKey][i]
					if binary.LittleEndian.Uint64(e.val[record.RecordHeaderBytes:]) == f.short {
						ko := keyOff(btree.TreeIDByKey, e) + 1 + 4 // the marker and the length
						editPage(t, c, b, pagefile.FileKindIndex, e.page, true, func(p *page) { copy(p[ko:], text) })
						return indexFile, byID, nil
					}
				}
				t.Fatalf("no ID_BY_KEY entry of node %d", f.short)
				return "", 0, nil
			}},
		orphanRunRow(),
		{name: "live-chain-page-retired", level: LevelCrossRef, kind: KindProperty,
			apply: func(t *testing.T, _ *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				// Purge retires the chains of dead versions only (§15.6).
				for i := range c.s2.nodes {
					r := &c.s2.nodes[i]
					if _, live := c.s3.nodes[r.id]; !live {
						continue
					}
					for pg, owner := range c.s3.chainPages {
						if owner != r.id {
							continue
						}
						_, mp, idx, _ := pagefile.SpaceMapLocate(pagefile.FileKindProps, pg)
						w, shift, _ := pagefile.SpaceMapField(idx)
						editPage(t, c, b, pagefile.FileKindProps, mp, true, func(p *page) {
							putU64(p, 8*w, pagefile.WithSpaceCode(getU64(p, 8*w), shift, pagefile.SpaceRetired))
						})
						return nodesFile, r.page, nil
					}
				}
				t.Fatal("no live node with a chain")
				return "", 0, nil
			}},
		{name: "node-stamp-never-minted", level: LevelCrossRef, kind: KindMVCC,
			apply: func(t *testing.T, env *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				for i := range c.s2.nodes {
					r := &c.s2.nodes[i]
					if _, _, history, _ := c.olderNode(r.id, nodeVersion{slot: r.slot, body: r.body}); !history {
						stampNeverMinted(t, env, c, b, pagefile.FileKindNodes, r.page, r.off)
						return nodesFile, r.page, nil
					}
				}
				t.Fatal("no node without older versions")
				return "", 0, nil
			}},
		{name: "relationship-stamp-never-minted", level: LevelCrossRef, kind: KindMVCC,
			apply: func(t *testing.T, env *testfw.Env, c *checker, _ *fixture, b *backend) (string, uint64, *Input) {
				for i := range c.s2.rels {
					r := &c.s2.rels[i]
					if _, _, history, _ := c.olderRel(r.id, &relVersion{slot: r.slot, body: r.body}); !history {
						stampNeverMinted(t, env, c, b, pagefile.FileKindRels, r.page, r.off)
						return relsFile, r.page, nil
					}
				}
				t.Fatal("no relationship without older versions")
				return "", 0, nil
			}},
	}
}

// stampNeverMinted stamps the record at off with the id of a transaction that never was:
// one above the last of its stream, or any of a stream that had none (rmp #4055).
func stampNeverMinted(t *testing.T, env *testfw.Env, c *checker, b *backend, k pagefile.FileKind, pg uint64, off int) {
	t.Helper()
	stream := env.Rand().IntN(mvcc.MaxUndoStreams)
	if env.Rand().IntN(2) == 0 {
		for s := range c.log.minted {
			stream = s
			break
		}
	}
	txid := mvcc.TxIDBase | uint64(stream)<<49 | (c.log.minted[stream] + 1)
	if mvcc.TxIDStream(txid) != stream || mvcc.TxIDSeq(txid) != c.log.minted[stream]+1 {
		t.Fatalf("transaction id %#x is not of stream %d", txid, stream)
	}
	editPage(t, c, b, k, pg, true, func(p *page) { putU64(p, off, txid) })
}

// indexTree returns the tree of the live schema definition named name.
func indexTree(t *testing.T, c *checker, name string) uint32 {
	t.Helper()
	for _, sd := range c.s3.schema {
		if sd.live && sd.def.Name == name {
			return sd.def.TreeID
		}
	}
	t.Fatalf("no schema definition %q", name)
	return 0
}

// requireFixtureCoverage pins what the corpus relies on: several KEY_BY_ID
// leaves, undo history the level-3 justification walks (a live UPDATE
// record), a dense sub-tree, chained and packed values, both statistics
// bundles.
func requireFixtureCoverage(t *testing.T, c *checker, f *fixture) {
	t.Helper()
	if n := len(leafPages(c.tree(btree.TreeKeyByID))); n < 3 {
		t.Fatalf("fixture KEY_BY_ID has %d leaves, the sibling row needs 3", n)
	}
	updates := 0
	for _, r := range c.s3.liveRec {
		if r.kind == undo.KindUpdate {
			updates++
		}
	}
	if updates == 0 {
		t.Fatal("fixture holds no live UPDATE undo record: the stale-entry justification is untested")
	}
	if len(c.s3.denseLive[f.hub]) != fixtureHub {
		t.Fatalf("hub node %d has %d live dense entries, want %d", f.hub, len(c.s3.denseLive[f.hub]), fixtureHub)
	}
	if len(c.s3.chainPages) == 0 {
		t.Fatal("fixture holds no overflow chain page")
	}
	if n := len(c.tree(btree.TreeStats)); n < 2 {
		t.Fatalf("fixture holds %d statistics bundles, want 2", n)
	}
}
