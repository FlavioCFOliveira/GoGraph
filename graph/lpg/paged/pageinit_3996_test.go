package paged_test

// The record that raises a file's bound also initialises the pages it covers (rmp #3996,
// storage format §1.8), whatever is on the disk when the process dies.

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

func initOptions(d *simdisk.Disk) *paged.Options {
	return &paged.Options{PageCacheBytes: 8 << 20, Streams: 16, CheckpointInterval: 1 << 50, CheckpointWALBytes: 1 << 40, FS: d.PageFS(), WALFS: d.WALFS()}
}

// TestRaisedPagesSurviveAnyPowerFailure: writers of many streams take id extents while
// the power fails with any part of the unsynced sectors on the disk.
func TestRaisedPagesSurviveAnyPowerFailure(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	raised := false
	for round := range testfw.AtLeast(r, 8) {
		d := simdisk.NewDisk(r.Uint64(), 0)
		dir := "/sim/s"
		if err := d.MkdirAll("/sim", 0); err != nil {
			t.Fatal(err)
		}
		if err := d.DirSync("/"); err != nil {
			t.Fatal(err)
		}
		o, err := store.OpenPagedCtx(t.Context(), dir, intStoreOptions(), initOptions(d))
		if err != nil {
			t.Fatal(err)
		}
		g := o.Paged()
		var wg sync.WaitGroup
		for w := range 8 {
			n := 1 + r.IntN(4)
			ckpt := r.IntN(4) == 0
			wg.Go(func() {
				for i := range n {
					_ = g.Update(t.Context(), func(tx *paged.Tx[int, int64]) error { // the power may be off
						for j := range 200 {
							if _, _, err := tx.CreateKeyedNode(t.Context(), w<<20|i<<10|j, nil, nil); err != nil {
								return err
							}
						}
						return nil
					})
				}
				if ckpt {
					_ = g.Components().Checkpoint.RunOnce(t.Context())
				}
			})
		}
		// In the first round the writers end and the disk keeps all, so that one round has ids
		// beyond the first extent whatever the seed is.
		share := r.IntN(5)
		if round == 0 {
			share = 4
		}
		if round == 0 || r.IntN(2) == 0 {
			wg.Wait()
		}
		d.CrashHostSectors(func(string, int64) bool { return r.IntN(4) < share }, func(string) bool { return r.IntN(2) == 0 })
		wg.Wait()
		_ = o.CloseCtx(context.Background()) // the dead process
		o, err = store.OpenPagedCtx(t.Context(), dir, intStoreOptions(), initOptions(d))
		if err != nil {
			t.Fatalf("open after the power failure: %v", err)
		}
		raised = raised || o.Paged().Components().NodeIDs.HighWater() > 200
		if err := o.CloseCtx(t.Context()); err != nil {
			t.Fatal(err)
		}
		rep, err := storecheck.Check(t.Context(), storecheck.Input{FS: d.PageFS(), WALFS: d.WALFS(), Dir: dir}, storecheck.LevelStructure)
		if err != nil || !rep.OK() {
			t.Fatalf("the store after the power failure: %v\n%v", err, rep)
		}
	}
	if !raised {
		t.Error("no run kept an extent: the test proves nothing")
	}
}

// TestRaiseInSteps: a raise over more pages than one record holds, and the space map of a
// second group, both redone from the log alone.
func TestRaiseInSteps(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	dir := filepath.Join(env.TempDir(), "s")
	opts := func() *paged.Options {
		return &paged.Options{PageCacheBytes: 16 << 20, Streams: 4, CheckpointInterval: 1 << 50, CheckpointWALBytes: 1 << 40}
	}
	o, err := store.OpenPagedCtx(ctx, dir, intStoreOptions(), opts())
	if err != nil {
		t.Fatal(err)
	}
	c := o.Paged().Components()
	const pages = 450
	hw := uint64(pages) * pagefile.IDNode.ExtentIDs()
	before := c.WAL.InsertPos()
	if err := c.IDLog.RaiseHighWater(ctx, pagefile.IDNode, hw); err != nil {
		t.Fatal(err)
	}
	if n := c.WAL.InsertPos() - before; n > 2*pagefile.PageSize+pages*64 {
		t.Errorf("%d pages cost %d bytes of log: they were logged as images", pages, n)
	}
	inits, err := record.NewPageInit(record.PageInitConfig{Pager: c.Pager, Frames: c.Frames, Arena: c.Arena, Logger: c.Logger, WAL: c.WAL})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 { // the losers find the slot raised
		wg.Go(func() {
			if err := inits.InitGroup(ctx, pagefile.FileKindProps, 1); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := c.WAL.Sync(); err != nil {
		t.Fatal(err)
	}
	img := filepath.Join(env.TempDir(), "img")
	copyStoreDir(t, dir, img)
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
	o, err = store.OpenPagedCtx(ctx, img, intStoreOptions(), opts())
	if err != nil {
		t.Fatal(err)
	}
	c = o.Paged().Components()
	if got := c.NodeIDs.HighWater(); got != hw {
		t.Errorf("high-water %d after redo, want %d", got, hw)
	}
	if got := c.Allocs[pagefile.FileKindProps].MapGroups(); got != 2 {
		t.Errorf("%d space-map groups after redo, want 2", got)
	}
	var page [pagefile.PageSize / 8]uint64
	for p := uint64(2); p < 2+pages; p++ {
		if err := c.Pager.ReadPage(ctx, pagefile.FileKindNodes, p, &page); err != nil {
			t.Fatal(err)
		}
		if h := pagefile.HeaderFromWords([4]uint64(page[:4])); h.Type != pagefile.PageTypeNodeRecords {
			t.Fatalf("node page %d has type %d after redo", p, h.Type)
		}
	}
	if err := c.Pager.ReadPage(ctx, pagefile.FileKindProps, pagefile.SpaceMapPageOf(1), &page); err != nil || page[1] == 0 {
		t.Errorf("the second space map after redo: %v", err)
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
}
