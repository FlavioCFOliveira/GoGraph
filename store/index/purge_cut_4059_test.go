package index_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestIndexPurgeRerunInTheMiddleOfAChain: as TestIndexPurgeRerunAfterRecordPurge, for a version
// that is not the newest one, by a purger that remembers the chain. The record purger can meet a
// busy page after it has cut the chain, and the index purger then gets the record again in the
// same process. What the version named belongs to other records by then.
func TestIndexPurgeRerunInTheMiddleOfAChain(t *testing.T) {
	testfw.Begin(t)
	ctx, g := t.Context(), openGraph(t)
	c := g.Components()
	var id uint64
	grow := func(i int) uint64 {
		ts, err := g.UpdateTS(ctx, func(tx *paged.Tx[int, float64]) error {
			return tx.SetNodeProperty(ctx, id, "p", value.StringValue(strings.Repeat(string(rune('a'+i%26)), 5000+60*i))) // in a chain of its own
		})
		if err != nil {
			t.Fatal(err)
		}
		return ts
	}
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) (err error) {
		id, err = tx.CreateNode(ctx, []string{"L"}, nil)
		return err
	})
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "x", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatal(err)
	}
	const half = 12
	first := g.BeginRead()
	var ts uint64
	for i := range half {
		ts = grow(i)
	}
	second := g.BeginRead() // keeps the versions after this one
	defer g.EndRead(second)
	for i := range half {
		grow(half + i)
	}
	// The record of transaction ts, by the chain.
	var nb record.NodeBuffer
	nr, err := c.Nodes.Read(ctx, id, &nb)
	if err != nil {
		t.Fatal(err)
	}
	var rb undo.ReadBuffer
	var rec undo.Record
	for at, n := nr.Slot.Header.UndoPtr, 0; ; n++ {
		r, err := c.Undo.Read(ctx, at, undo.Expect{Kind: undo.KindUpdate, TargetKind: undo.TargetNode, TargetID: id}, &rb)
		if err != nil {
			t.Fatal(err)
		}
		if n == half {
			rec = r
			rec.Image, rec.Key = slices.Clone(r.Image), slices.Clone(r.Key)
			break
		}
		at = r.BackLink()
	}
	ix, err := index.NewPurger(c.Indexes, nextNoop{})
	if err != nil {
		t.Fatal(err)
	}
	tx := undo.PurgeTx{TxID: rec.TxID, CommitTS: ts, State: undo.TxCommitted}
	if _, err := ix.PurgeRecord(ctx, tx, &rec); err != nil || ix.Stats().Unreachable != 0 {
		t.Fatalf("the first visit: %v, %+v", err, ix.Stats())
	}
	g.EndRead(first)
	awaitPurged(t, g, ts)
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { // takes the freed pages
		for i := range 40 {
			if _, err := tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: value.StringValue(strings.Repeat("z", 5000+30*i))}}); err != nil {
				return err
			}
		}
		return nil
	})
	before := ix.Stats()
	for range 3 {
		if _, err := ix.PurgeRecord(ctx, tx, &rec); err != nil {
			t.Fatalf("a later visit: %v", err)
		}
	}
	st := ix.Stats()
	if st.Unreachable != before.Unreachable+3 || st.Entries != before.Entries || st.Bits != before.Bits {
		t.Errorf("later visits: %+v, before them %+v; want the record unreachable and nothing removed", st, before)
	}
	if n := st.Walked - before.Walked; n > 6 {
		t.Errorf("%d undo records read to see that the chain is cut", n)
	}
}

// TestCrashAtAnyRecordOfAPurge cuts the log of a store at records that purge wrote, opens it as
// after a crash at that moment, uses the freed space and ids again and lets purge end. Nothing may
// be left and nothing be missing: purge leaves an entry to the purge of the next version when
// that one holds it too, and here that purge comes after a crash. The versions are made by
// transactions with several statements, rollbacks, deletes and values that return, under an
// ordinary index and a UNIQUE one.
func TestCrashAtAnyRecordOfAPurge(t *testing.T) {
	env := testfw.Begin(t)
	ctx, r, root := t.Context(), env.Rand(), t.TempDir()
	live := filepath.Join(root, "live")
	o := openDisk(t, live)
	g := o.Paged()
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "ix", Token: "A", PropKey: "v", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.CreateConstraint(ctx, paged.ConstraintSpec{Name: "cu", Token: "A", PropKey: "u", Entity: record.SchemaNodes, Kind: index.ConstraintUnique}); err != nil {
		t.Fatal(err)
	}
	const hot = 4
	ids := make([]uint64, hot)
	props := func(i int) []paged.Property {
		return []paged.Property{{Key: "v", Value: value4059(r.Int64N(9))}, {Key: "u", Value: value4059(int64(i + hot*r.IntN(5)))}, {Key: "s", Value: value.StringValue(strings.Repeat("s", r.IntN(9000)))}}
	}
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) (err error) {
		for i := range ids {
			if ids[i], err = tx.CreateNode(ctx, []string{"A"}, props(i)); err != nil {
				return err
			}
		}
		return nil
	})
	hold := g.BeginRead()
	onPurpose := errors.New("rolled back on purpose")
	for range 150 {
		now := slices.Clone(ids)
		err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			copy(now, ids)
			for range 1 + r.IntN(4) {
				tx.NextStatement()
				i := r.IntN(hot)
				if r.IntN(12) == 0 {
					if err := tx.DetachDeleteNode(ctx, now[i]); err != nil {
						return err
					}
					var err error
					if now[i], err = tx.CreateNode(ctx, []string{"A"}, props(i)); err != nil {
						return err
					}
					continue
				}
				p := props(i)[r.IntN(3)]
				if err := tx.SetNodeProperty(ctx, now[i], p.Key, p.Value); err != nil {
					return err
				}
			}
			if r.IntN(4) == 0 {
				return onPurpose
			}
			return nil
		})
		if err == nil {
			ids = now
		} else if !errors.Is(err, onPurpose) {
			t.Fatal(err)
		}
	}
	c := g.Components()
	from := uint64(c.WAL.InsertPos())
	g.EndRead(hold)
	awaitPurged(t, g, c.Clock.ReadTS())
	if err := c.WAL.Sync(); err != nil {
		t.Fatal(err)
	}
	// The cache holds every page and no checkpoint runs, so the log alone has what purge did.
	image := filepath.Join(root, "image")
	if err := os.CopyFS(image, os.DirFS(live)); err != nil {
		t.Fatal(err)
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
	lg, err := wal.OpenLogWithOptions(filepath.Join(image, "wal"), wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	var ends []int64 // of the records of purge, from the end of the log
	total := int64(0)
	for f := range lg.Frames() {
		size := int64(wal.FrameSize(f))
		total += size
		rv, err := wal.DecodeRecord(f.Payload)
		if err != nil {
			t.Fatal(err)
		}
		if f.Pos >= from && rv.Type() == wal.RecPurge {
			ends = append(ends, total)
		}
	}
	after := total
	no, end := lg.TailSegment()
	if err := errors.Join(lg.TailError(), lg.Close()); err != nil {
		t.Fatal(err)
	}
	if len(ends) < 100 {
		t.Fatalf("purge wrote %d records only", len(ends))
	}
	cuts := 10
	if testfw.Layer() >= testfw.Soak {
		cuts = len(ends)
	}
	tested := 0
	defer func() { t.Logf("%d records of purge, %d crashes tested", len(ends), tested) }()
	for range cuts {
		i := r.IntN(len(ends))
		keep := end - (after - ends[i])
		if keep <= 0 {
			continue // in an earlier segment
		}
		dir := filepath.Join(root, fmt.Sprint("crash", i))
		if err := os.CopyFS(dir, os.DirFS(image)); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(wal.SegmentPath(filepath.Join(dir, "wal"), no), keep); err != nil {
			t.Fatal(err)
		}
		o := openDisk(t, dir)
		g := o.Paged()
		tested++
		for n := range 30 { // takes ids, runs and chain pages that are free now
			update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
				p := props(0)
				p[1].Value = value.StringValue(fmt.Sprint("new ", n))
				_, err := tx.CreateNode(ctx, []string{"A"}, p)
				return err
			})
		}
		drainPurge(t, g)
		if err := o.CloseCtx(context.WithoutCancel(ctx)); err != nil {
			t.Fatal(err)
		}
		rep, err := storecheck.Check(ctx, storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}, storecheck.LevelCrossRef)
		if err != nil || !rep.OK() {
			t.Fatalf("cut after record %d of %d of the purge: %v, %v", i, len(ends), rep, err)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	if tested < cuts/2 {
		t.Errorf("%d crashes tested of %d: the records lie in earlier segments", tested, cuts)
	}
}
