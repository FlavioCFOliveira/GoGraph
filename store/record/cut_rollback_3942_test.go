package record_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// openDisk3942 opens the store in dir with the checkpointer held off, so that
// a copy of the open store is a crash image. One undo stream places every run
// in one page, first fit: a run freed is the next one reused.
func openDisk3942(t *testing.T, dir string) *store.Opened[int, float64] {
	t.Helper()
	o, err := store.OpenPagedCtx(context.Background(), dir, store.Options[int, float64]{Codec: txn.NewIntCodec()},
		&paged.Options{PageCacheBytes: 8 << 20, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40, Streams: 1})
	must3940(t, err)
	return o
}

// crashImage3942 copies the open store src to dst as a kill -9 leaves it: the
// WAL is synced, then the data files are copied before the WAL.
func crashImage3942(t *testing.T, o *store.Opened[int, float64], src, dst string) {
	t.Helper()
	must3940(t, o.Paged().Components().WAL.Sync())
	pages := filepath.Join(dst, pagefile.PagesDir)
	must3940(t, os.CopyFS(pages, os.DirFS(filepath.Join(src, pagefile.PagesDir))))
	must3940(t, filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if d != nil && d.Name() == pagefile.PagesDir {
				return filepath.SkipDir
			}
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: a file of the test's own store
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dst, rel)), 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o600) //nolint:gosec // G703: rel is relative to the test's own store
	}))
}

// TestBackLinkCutDuringRollback: purge of a committed update P runs while the
// transaction T3 that wrote over it rolls back. Purge frees the run of the
// version P replaced, and P's version, the newest again after the rollback, must
// not name P's undo record any more: purge visits P again after a restart that
// lost only the advance of the stream head, and would read the freed run. When
// the entity itself has reused that run for a body of the same length, purge
// would free the live body. The interleaving is forced on one goroutine, by the
// step hook.
func TestBackLinkCutDuringRollback(t *testing.T) {
	for _, target := range []undo.TargetKind{undo.TargetNode, undo.TargetRel} {
		for _, during := range []bool{true, false} {
			name := map[undo.TargetKind]string{undo.TargetNode: "node", undo.TargetRel: "relationship"}[target]
			if during {
				name += "/purge inside the restore"
			} else {
				name += "/rollback before the cut"
			}
			t.Run(name, func(t *testing.T) { cutDuringRollback3942(t, target, during, false) })
			t.Run(name+", run reused", func(t *testing.T) { cutDuringRollback3942(t, target, during, true) })
		}
	}
}

func cutDuringRollback3942(t *testing.T, target undo.TargetKind, during, reuse bool) {
	env := testfw.Begin(t)
	ctx := t.Context()
	base := env.TempDir()
	dir, crash := filepath.Join(base, "db"), filepath.Join(base, "crash")
	o := openDisk3942(t, dir)
	g := o.Paged()
	c := g.Components()
	held := g.BeginRead() // holds the background purge off: P's undo stays

	// V0, P's version V1 and T3's version are each in a run of their own.
	var id uint64
	commit3940(ctx, t, g, func(tx *tx3940) error {
		props := []paged.Property{{Key: "p", Value: value.StringValue(committed3940)}}
		n, err := tx.CreateNode(ctx, []string{"L"}, props)
		if err != nil || target == undo.TargetNode {
			id = n
			return err
		}
		id, err = tx.CreateRel(ctx, n, n, "T", 1, props)
		return err
	})
	set := func(key, v string) func(*tx3940) error {
		return func(tx *tx3940) error {
			if target == undo.TargetNode {
				return tx.SetNodeProperty(ctx, id, key, value.StringValue(v))
			}
			return tx.SetRelProperty(ctx, id, key, value.StringValue(v))
		}
	}
	header := func(c *paged.Components) record.Header {
		t.Helper()
		if target == undo.TargetNode {
			r, err := c.Nodes.Read(ctx, id, new(record.NodeBuffer))
			must3940(t, err)
			return r.Slot.Header
		}
		r, err := c.Rels.Read(ctx, id, new(record.RelBuffer))
		must3940(t, err)
		return r.Slot.Header
	}
	run := func() record.PagePtr {
		if target == undo.TargetNode {
			return run3940(ctx, t, g, id)
		}
		r, err := c.Rels.Read(ctx, id, new(record.RelBuffer))
		must3940(t, err)
		return r.Slot.DynRef
	}
	freed := run()
	ts := commit3940(ctx, t, g, set("q", strings.Repeat("d", 400)))
	var rb undo.ReadBuffer
	p, err := c.Undo.Read(ctx, header(c).UndoPtr, undo.Expect{Kind: undo.KindUpdate, TargetKind: target, TargetID: id}, &rb)
	must3940(t, err)
	t3 := begin3940(ctx, t, g, set("grow", strings.Repeat("c", 900)))

	rels, err := c.Rels.PurgeTarget(c.Chains, c.Dense)
	must3940(t, err)
	purger, err := record.NewSlotPurger(record.SlotPurgerConfig{
		Nodes: c.Nodes, Chains: c.Chains, Free: c.FreeIDs, Undo: c.Undo, Rels: rels, Status: c.Status,
	})
	must3940(t, err)
	purgeP := func() {
		if _, err := purger.PurgeRecord(ctx, undo.PurgeTx{TxID: p.TxID, CommitTS: ts, State: undo.TxCommitted}, &p); err != nil {
			t.Errorf("purge of P: %v", err)
		}
	}
	rollback := func() { must3940(t, t3.Rollback(ctx)) }

	fired, pause := false, record.StepPurge
	if during {
		pause = record.StepRestore
	}
	record.SetOnStep(c.Dyn, func(at record.Step, got uint64) {
		if got != id || at != pause || fired { // in this order: purge calls the seam for other ids
			return
		}
		fired = true
		if during {
			purgeP()
		} else {
			rollback()
		}
	})
	if during {
		rollback()
	} else {
		purgeP()
	}
	record.SetOnStep(c.Dyn, nil)
	if !fired {
		t.Fatal("the steps did not interleave")
	}
	if st := purger.Stats(); st.Runs != 1 {
		t.Fatalf("purge freed %d runs, want V0's", st.Runs)
	}
	if h := header(c); h.UndoPtr == p.Ptr {
		t.Errorf("the restored version still names the purged undo record %#x", uint64(p.Ptr))
	}
	if reuse {
		commit3940(ctx, t, g, func(tx *tx3940) error {
			for _, key := range []string{"p", "q"} {
				var err error
				if target == undo.TargetNode {
					_, err = tx.RemoveNodeProperty(ctx, id, key)
				} else {
					_, err = tx.RemoveRelProperty(ctx, id, key)
				}
				if err != nil {
					return err
				}
			}
			return nil
		})
		commit3940(ctx, t, g, set("p", committed3940))
		if got := run(); got != freed {
			t.Fatalf("the live body is in run %#x, want the freed run %#x", uint64(got), uint64(freed))
		}
	}
	crashImage3942(t, o, dir, crash)
	g.EndRead(held)
	must3940(t, o.CloseCtx(ctx))

	// The image holds the purge record of P but no advance of its stream.
	r := openDisk3942(t, crash)
	rc := r.Paged().Components()
	deadline := time.Now().Add(20 * time.Second)
	for rc.Purger.PurgedThrough() < ts && rc.Purger.Err() == nil && time.Now().Before(deadline) {
		rc.Purger.Notify()
		time.Sleep(time.Millisecond)
	}
	if err := rc.Purger.Err(); err != nil {
		t.Errorf("purge after the restart: %v", err)
	} else if got := rc.Purger.PurgedThrough(); got < ts {
		t.Errorf("purge after the restart stopped at %d, before P at %d", got, ts)
	}
	v, err := r.Paged().View(ctx)
	must3940(t, err)
	view := v.(*paged.ReadView[int, float64])
	var props map[string]value.PropertyValue
	if target == undo.TargetNode {
		props, err = view.NodePropertiesOf(ctx, graph.NodeID(id))
	} else {
		props, err = view.RelPropertiesOf(ctx, id)
	}
	view.Close()
	if got, _ := props["p"].String(); err != nil || got != committed3940 {
		t.Errorf("the committed value of p after the restart: %d bytes, %v", len(got), err)
	}
	if err := r.CloseCtx(ctx); err != nil && !t.Failed() {
		t.Errorf("close after the restart: %v", err)
	}
}
