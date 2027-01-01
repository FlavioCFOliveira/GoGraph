package paged_test

// purge_epoch_d558_test.go — regression test of sprint decision D558 (tasks
// 3436 and 3428; 3436 NOTE 5185, 3474 NOTE 5245): the purge of a rolled-back
// insert releases the id only once, even when a restart re-walks the
// transaction after another writer took the id again.
//
// Before D558 the release was guarded by "slot free and free bit clear". A
// PURGE REMOVE that was durable while the stream head's ADVANCE was not left
// the transaction to be re-walked at the next open; an allocator that had
// taken the id meanwhile (ID_TAKE clears the bit) and not yet written its
// slot made the guard true again, so the re-walk set the bit a second time —
// two holders of one id. D558 bumps the free slot's epoch in the same PURGE
// REMOVE record and guards on the epoch rollback left.

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestD558RolledBackInsertReleasedOnceAfterRewalk: a rolled-back insert is
// purged (bit set, epoch bumped), the WAL is made durable past that PURGE
// REMOVE and the live directory is copied as a crash image; on the image an
// allocator takes the id without writing its slot, then the rolled-back
// transaction's purge record is visited again, as a restart's re-walk visits
// it. The id must stay taken, and the epoch bump must have survived the
// crash.
func TestD558RolledBackInsertReleasedOnceAfterRewalk(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	live := filepath.Join(root, "live")
	o := openDurable(t, live)
	pg := o.Paged()
	c := pg.Components()

	tx, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id, err := tx.CreateNode(ctx, []string{"L"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	txid := tx.TxID()
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// Rollback cleared the slot keeping the inserted version's epoch; purge
	// then releases the id.
	waitFreeBit(ctx, t, c, id, true)
	ep, inUse, err := c.Nodes.Epoch(ctx, id)
	if err != nil || inUse {
		t.Fatalf("slot of %d after purge: %+v in use %v, %v", id, ep, inUse, err)
	}
	// The epoch the insert wrote is NextEpoch of the free slot's (a fresh
	// slot: 0), so rollback left 1 and purge bumped it to 2.
	const left = 1
	if ep.Epoch != record.NextEpoch(left) {
		t.Errorf("epoch after the rolled-back insert's purge = %d, want %d (bumped by its PURGE REMOVE)", ep.Epoch, record.NextEpoch(left))
	}

	// The WAL is forced past the PURGE REMOVE (no write may reuse the id);
	// the copy taken while the store runs is the crash image.
	if err := c.WAL.Sync(); err != nil {
		t.Fatal(err)
	}
	img := filepath.Join(root, "img")
	copyStoreDir(t, live, img)
	mustCloseOpened(t, o)

	r := openDurable(t, img)
	defer mustCloseOpened(t, r)
	rc := r.Paged().Components()
	// The purge worker owns the record purger chain: stop it before the test
	// drives the chain itself.
	rc.Purger.Close()
	if ep, _, err := rc.Nodes.Epoch(ctx, id); err != nil || ep.Epoch != record.NextEpoch(left) {
		t.Errorf("epoch of %d after recovery = %+v, %v; want %d (the bump is durable with its record)", id, ep, err, record.NextEpoch(left))
	}
	// An allocator takes the id: ID_TAKE clears the bit; the slot is not yet
	// written.
	taken, _, _, err := rc.IDLog.TakeFree(ctx, pagefile.IDNode, id>>6, 64, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !containsID(taken, id) {
		t.Fatalf("TakeFree from entry %d = %v, want it to hold %d", id>>6, taken, id)
	}
	// The re-walk visits the rolled-back insert's UPDATE record again.
	rec := undo.Record{
		Kind: undo.KindUpdate, TargetKind: undo.TargetNode, TargetID: id, TxID: txid,
		Flags: undo.FlagInserted, PrevHeader: record.Header{Epoch: left - 1}.Words(),
	}
	rel, err := paged.PurgeActionsForTest(rc).PurgeRecord(ctx, undo.PurgeTx{TxID: txid, State: undo.TxRolledBack}, &rec)
	if err != nil {
		t.Fatalf("re-walk: %v", err)
	}
	if rel.Kind.Valid() {
		t.Errorf("re-walk released %d again (%+v)", id, rel)
	}
	if free, err := rc.FreeIDs.IsFree(ctx, pagefile.IDNode, id); err != nil || free {
		t.Fatalf("free bit of %d after the re-walk = %v, %v; want clear: the allocator holds the id", id, free, err)
	}
}

// waitFreeBit waits until id's free bit in c's node free-id tree is want.
func waitFreeBit(ctx context.Context, t *testing.T, c *paged.Components, id uint64, want bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.Purger.Notify()
		free, err := c.FreeIDs.IsFree(ctx, pagefile.IDNode, id)
		if err != nil {
			t.Fatal(err)
		}
		if free == want {
			return
		}
		if err := c.Purger.Err(); err != nil {
			t.Fatalf("purge failed: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("free bit of %d never became %v: purge %+v", id, want, c.Purger.Stats())
		}
		time.Sleep(time.Millisecond)
	}
}

func containsID(ids []uint64, id uint64) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// copyStoreDir copies the store directory src to dst while it is open: the
// data files first, then the WAL, so the copy is what a crash at that moment
// could leave (every page on disk is at most as new as the durable WAL, which
// the write-ahead rule guarantees).
func copyStoreDir(t *testing.T, src, dst string) {
	t.Helper()
	var data, rest []string
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if strings.HasPrefix(rel, pagefile.PagesDir+string(filepath.Separator)) {
			data = append(data, rel)
		} else {
			rest = append(rest, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range append(data, rest...) {
		if err := copyOneFile(filepath.Join(src, rel), filepath.Join(dst, rel)); err != nil {
			t.Fatalf("copy %s: %v", rel, err)
		}
	}
}

func copyOneFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src) //nolint:gosec // G304: a path under the test's own t.TempDir
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // G304: a path under the test's own t.TempDir
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close() // the copy error is the one reported
		return err
	}
	return out.Close()
}
