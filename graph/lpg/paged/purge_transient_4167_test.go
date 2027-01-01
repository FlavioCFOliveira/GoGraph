package paged_test

import (
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestPurgeSurvivesFailedDataReads_4167: a read of the data files fails once in the purge of changed and deleted
// nodes and of their index entries, at each read in turn. The purge goes on, and leaves a sound store. It stopped
// the store before: only the reads of the undo pages were tried again.
func TestPurgeSurvivesFailedDataReads_4167(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	reads := func(fail int64) (hit bool) {
		var armed atomic.Bool
		var n atomic.Int64
		c := faultfs.NewController(faultfs.Config{Rand: env.Fork()})
		c.FailOn(func(op faultfs.Op) error {
			if armed.Load() && op.Kind == faultfs.KindRead && !strings.HasSuffix(op.Path, "undo.bin") && n.Add(1) == fail {
				return errors.New("one read fails")
			}
			return nil
		})
		dir := filepath.Join(env.TempDir(), "db")
		o, err := store.OpenPaged(dir, intStoreOptions(), &paged.Options{
			FS: c.PageFS(pagefile.NewOSFS(nil)), PageCacheBytes: paged.MinPageCacheBytes, Streams: 2, NoSync: true, UndoRetentionBytes: -1,
			CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40,
		})
		if err != nil {
			t.Fatal(err)
		}
		g := o.Paged()
		if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "x", Token: "L", PropKey: "n", Entity: record.SchemaNodes, Kind: 2}); err != nil {
			t.Fatal(err)
		}
		ids := fill3948(t, g, 300)
		hold := g.BeginRead()
		for v := range 3 {
			if err := write3948(t, g, ids, v+1); err != nil {
				t.Fatal(err)
			}
		}
		if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			for i, id := range ids {
				var err error
				switch i % 3 {
				case 0:
					err = tx.DeleteNode(ctx, id)
				case 1:
					err = tx.SetNodeProperty(ctx, id, "p", value.StringValue(strings.Repeat("w", 900)))
				}
				if err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		armed.Store(true)
		g.EndRead(hold)
		p := g.Components().Purger
		await3948(t, "the purge ends", func() bool {
			p.Notify()
			return p.Err() != nil || p.Stats().History == 0 && p.Retrying() == nil
		})
		armed.Store(false)
		if err := errors.Join(p.Err(), o.Health()); err != nil {
			t.Errorf("read %d of the purge failed: %v", fail, err)
		}
		if err := closeOpened(t, o); err != nil {
			t.Errorf("read %d of the purge failed: Close: %v", fail, err)
		}
		rep, err := storecheck.Check(ctx, storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}, storecheck.LevelCrossRef)
		if err != nil || !rep.OK() {
			t.Errorf("read %d of the purge failed: the check of the files: %v, %v", fail, rep, err)
		}
		return n.Load() >= fail
	}
	step := int64(7)
	if testfw.Layer() >= testfw.Soak {
		step = 1
	}
	tried := 0
	for at := 1 + env.Rand().Int64N(step); reads(at) && !t.Failed(); at += step {
		tried++
	}
	t.Logf("%d reads failed, one in each run", tried)
	if tried < 5 && !t.Failed() {
		t.Errorf("%d reads failed: the purge reads too little to show anything", tried)
	}
}
