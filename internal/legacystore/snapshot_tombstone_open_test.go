package legacystore_test

// snapshot_tombstone_open_test.go — rmp #3137: the tombstone count and node
// visibility of a store reopened from a snapshot that holds removed nodes.
//
// Layer: short.
//
// The snapshot load interns every node (mapper, then CSR apply, which calls
// lpg.Graph.AddNode on every mapped node) before it restores the tombstones.
// On a versioned graph a node whose life record is still retained would read as
// alive at the newest committed state although it is tombstoned, which is how
// BenchmarkBulkNodeDelete's preload under-counted (rmp #3137 comment 1654). This
// test pins that a reopened store shows no such window: right after legacystore.Open
// returns, the committed and stored counts agree with the snapshot, and every
// removed node is invisible at a fresh read snapshot.

import (
	"fmt"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/legacystore"
	"github.com/FlavioCFOliveira/GoGraph/internal/waltest"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func TestOpen_SnapshotTombstones_ExactRightAfterOpen_3137(t *testing.T) {
	t.Parallel()
	// Sized above nothing in particular: the restore records no life version,
	// so a retained one would show at any size. 2,000 nodes, half removed, of
	// which every tenth live node carries an edge so the CSR apply runs too.
	const nodes, removed = 2_000, 1_000
	dir := t.TempDir()

	keys := make([]string, nodes)
	for i := range keys {
		keys[i] = fmt.Sprintf("n%04d", i)
	}
	o, err := legacystore.Open[string, float64](dir, openOptions())
	if err != nil {
		t.Fatalf("legacystore.Open: %v", err)
	}
	tx := o.Store().Begin()
	for i, k := range keys {
		if err := tx.AddNode(k); err != nil {
			_ = tx.Rollback()
			t.Fatalf("AddNode(%q): %v", k, err)
		}
		if i >= removed && i%10 == 0 && i+1 < nodes {
			if err := tx.AddEdge(k, keys[i+1], 1); err != nil {
				_ = tx.Rollback()
				t.Fatalf("AddEdge(%q): %v", k, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("create Commit: %v", err)
	}
	tx = o.Store().Begin()
	for _, k := range keys[:removed] {
		if err := tx.RemoveNode(k); err != nil {
			_ = tx.Rollback()
			t.Fatalf("RemoveNode(%q): %v", k, err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("remove Commit: %v", err)
	}

	var unused sync.Mutex
	cp := checkpoint.New(checkpoint.Config{Dir: dir}, o.Graph(), o.WAL(), &unused,
		checkpoint.WithCommitSerialiser[string, float64](o.Store().RunUnderCommitLock),
		checkpoint.WithMapperCodec[string, float64](txn.NewStringCodec()),
		checkpoint.WithWeightCodec[string, float64](txn.NewFloat64WeightCodec()))
	if err := cp.RunCheckpoint(); err != nil {
		t.Fatalf("RunCheckpoint: %v", err)
	}
	if _, ok, err := waltest.CheckpointRecorded(dir); err != nil || !ok {
		t.Fatalf("the checkpoint truncated no WAL prefix (err %v): the reopen would replay "+
			"the removals instead of restoring the snapshot's tombstones", err)
	}
	if err := o.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	r, err := legacystore.Open[string, float64](dir, openOptions())
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() {
		if err := r.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	// Nothing runs between Open and these reads: no write, no ReclaimNow.
	g := r.Graph()
	if rec := r.Recovery(); !rec.SnapshotHit || rec.SnapshotTombstones != removed {
		t.Fatalf("recovery: SnapshotHit=%t SnapshotTombstones=%d, want true and %d: the fixture "+
			"must restore the tombstones from the snapshot", rec.SnapshotHit, rec.SnapshotTombstones, removed)
	}
	if got, stored := g.TombstoneCount(), g.TombstoneCountStored(); got != removed || stored != removed {
		t.Fatalf("TombstoneCount = %d (stored %d), want %d right after Open", got, stored, removed)
	}
	if got := g.LiveOrder(); got != nodes-removed {
		t.Fatalf("LiveOrder = %d, want %d right after Open", got, nodes-removed)
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)
	mapper := g.AdjList().Mapper()
	for i, k := range keys {
		id, ok := mapper.Lookup(k)
		if !ok {
			t.Fatalf("node %q is not interned after reopen", k)
		}
		if want, got := i >= removed, g.NodeExistsAsOf(id, snap); got != want {
			t.Fatalf("node %q exists at a fresh read snapshot = %t, want %t", k, got, want)
		}
	}
}
