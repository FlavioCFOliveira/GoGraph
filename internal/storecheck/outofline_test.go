package storecheck

// Tests of the out-of-line storage accounting (rmp #3769): an orphan run in
// the corruption corpus, and the leak the out-of-order purge of rmp #3755
// left behind.
//
// Layer: short.

import (
	"context"
	"encoding/binary"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// orphanRunRow is the corpus row of a run no version references: one free
// unit of a used dynamic page becomes a well-formed one-unit run of node
// keyed[0] (bitmap bit, itemCount and space class kept consistent), so
// levels 1–2 pass and only the accounting sees it.
func orphanRunRow() corruptRow {
	return corruptRow{name: "orphan-run", level: LevelCrossRef, kind: KindRunLeak,
		apply: func(t *testing.T, _ *testfw.Env, c *checker, f *fixture, b *backend) (string, uint64, *Input) {
			const k = pagefile.FileKindProps
			pages := map[uint64]bool{}
			for _, r := range c.s2.runs {
				pages[r.page] = true
			}
			for _, pg := range slices.Sorted(maps.Keys(pages)) {
				p := readFilePage(t, b, k, pg)
				used := func(u int) bool { return p[dynBitmapOff+u/8]&(1<<(u%8)) != 0 }
				if used(dynRetiredBit) || binary.LittleEndian.Uint16(p[28:]) == 0 {
					continue
				}
				free, unit := 0, -1
				for u := range dynUnits {
					if !used(u) {
						free++
						if unit < 0 {
							unit = u
						}
					}
				}
				if unit < 0 {
					continue
				}
				off := dynUnitsOff + unit*record.DynUnitBytes
				editPage(t, c, b, k, pg, true, func(p *page) {
					clear(p[off : off+record.DynUnitBytes])
					putU64(p, off, f.keyed[0])
					binary.LittleEndian.PutUint16(p[off+8:], 1)
					binary.LittleEndian.PutUint16(p[off+10:], 8)
					p[off+12] = byte(record.OwnerNode)
					p[dynBitmapOff+unit/8] |= 1 << (unit % 8)
					binary.LittleEndian.PutUint16(p[28:], binary.LittleEndian.Uint16(p[28:])+1)
				})
				if was, now := record.SpaceClass(free), record.SpaceClass(free-1); was != now {
					_, mp, idx, ok := pagefile.SpaceMapLocate(k, pg)
					w, shift, ok2 := pagefile.SpaceMapField(idx)
					if !ok || !ok2 {
						t.Fatalf("no space-map field for props.bin page %d", pg)
					}
					editPage(t, c, b, k, mp, true, func(p *page) {
						putU64(p, 8*w, pagefile.WithSpaceCode(getU64(p, 8*w), shift, now))
					})
				}
				return fileName(k), pg, nil
			}
			t.Fatal("no used dynamic page with a free unit")
			return "", 0, nil
		}}
}

// readFilePage reads page pg of data file k of b.
func readFilePage(t *testing.T, b *backend, k pagefile.FileKind, pg uint64) *page {
	t.Helper()
	f, err := b.fs.OpenFile(dataPath(b, k), os.O_RDONLY, pagefile.Buffered)
	if err != nil {
		t.Fatalf("open %s: %v", k, err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("close %s: %v", k, err)
		}
	}()
	var p page
	if _, err := f.ReadAt(p[:], int64(pg)*pageSize); err != nil {
		t.Fatalf("read %s page %d: %v", k, pg, err)
	}
	return &p
}

// TestOutOfOrderPurgeLeavesNoLeak is the measurement of the storage audit's
// finding F3 on rmp #3755. V0 of a node holds a packed and a page-chained
// out-of-line value; T1 (stream s1) replaces them (V1); T2, committed after
// T1 on a lower stream s0, writes the node again with purge work. Both stay
// unpurged under a read view through a host crash. After the reopen purge
// must free what only V0 references. Purged in stream order (the purge
// before rmp #3755), T2's purge ran first and left nothing for T1's
// superseded walk to reach (store/record.SlotPurger.purgeSuperseded:
// errPurgeSkip), so V0's runs and chain pages stayed allocated for ever:
//
//   - delete: T1 writes inline values; T2 deletes the node, and its purge
//     clears the slot;
//   - overwrite: T1 writes another out-of-line value; T2 overwrites it with
//     an inline one, and its purge (which frees V1's value) zeroes the head's
//     undo pointer.
//
// Level 3 must find nothing.
func TestOutOfOrderPurgeLeavesNoLeak(t *testing.T) {
	for _, row := range []struct {
		name string
		t1   func(ctx context.Context, tx *paged.Tx[string, int64], id uint64) error
		t2   func(ctx context.Context, tx *paged.Tx[string, int64], id uint64) error
	}{
		{"delete",
			func(ctx context.Context, tx *paged.Tx[string, int64], id uint64) error {
				if err := tx.SetNodeProperty(ctx, id, "big", value.Int64Value(1)); err != nil {
					return err
				}
				return tx.SetNodeProperty(ctx, id, "huge", value.Int64Value(2))
			},
			func(ctx context.Context, tx *paged.Tx[string, int64], id uint64) error { return tx.DeleteNode(ctx, id) }},
		{"overwrite",
			func(ctx context.Context, tx *paged.Tx[string, int64], id uint64) error {
				if err := tx.SetNodeProperty(ctx, id, "big", value.StringValue(strings.Repeat("c", 3000))); err != nil {
					return err
				}
				return tx.SetNodeProperty(ctx, id, "huge", value.Int64Value(2))
			},
			func(ctx context.Context, tx *paged.Tx[string, int64], id uint64) error {
				return tx.SetNodeProperty(ctx, id, "big", value.Int64Value(3))
			}},
	} {
		t.Run(row.name, func(t *testing.T) {
			env := testfw.Begin(t)
			ctx := t.Context()
			b := simBackend(t, env)
			streams := func(o *paged.Options) {
				o.Streams = 4
				o.MemoryBudgetBytes = 0 // admission limit = streams: the blocker and T1 at once
				quiet(o)
			}
			o := openStore(t, env, b, streams)
			g := o.Paged()
			var id, other uint64
			update(t, g, func(tx *paged.Tx[string, int64]) error {
				var err error
				if id, err = tx.CreateNode(ctx, nil, []paged.Property{
					{Key: "big", Value: value.StringValue(strings.Repeat("b", 3000))},
					{Key: "huge", Value: value.StringValue(strings.Repeat("h", 40000))},
				}); err != nil {
					return err
				}
				other, err = tx.CreateNode(ctx, nil, nil)
				return err
			})
			hold := view(t, g)           // purge stays below T1 and T2 until the crash
			blocker, err := g.Begin(ctx) // holds the lowest free stream while T1 runs
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			t.Cleanup(func() { _ = blocker.Rollback(context.Background()) }) // ended already on the passing path
			if err := blocker.SetNodeProperty(ctx, other, "q", value.Int64Value(1)); err != nil {
				t.Fatalf("blocker write: %v", err)
			}
			var t1, t2 uint64
			update(t, g, func(tx *paged.Tx[string, int64]) error {
				err := row.t1(ctx, tx, id)
				t1 = tx.TxID() // assigned by the first write
				return err
			})
			if err := blocker.Rollback(ctx); err != nil {
				t.Fatalf("blocker rollback: %v", err)
			}
			update(t, g, func(tx *paged.Tx[string, int64]) error {
				err := row.t2(ctx, tx, id)
				t2 = tx.TxID()
				return err
			})
			if s1, s0 := mvcc.TxIDStream(t1), mvcc.TxIDStream(t2); s0 >= s1 {
				t.Fatalf("T2 on stream %d, T1 on stream %d: the shape needs the later commit on the lower stream", s0, s1)
			}
			b.disk.CrashHost()
			hold.Close()
			closeCrashed(t, o)
			b.refresh()

			o = openStore(t, env, b, streams)
			if n := len(o.PagedRecovery().Losers); n != 0 {
				t.Fatalf("%d losers recovered, want none", n)
			}
			awaitPurge(t, o.Paged())
			closeStore(t, o)
			requireOK(t, check(t, b.input(), LevelCrossRef))
		})
	}
}
