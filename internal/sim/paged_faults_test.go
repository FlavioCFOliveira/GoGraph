package sim

// paged_faults_test.go — storage faults under the paged engine (sprint 382
// task 3511; replaces the deleted legacy families on snapshot corruption, WAL
// corruption, checkpoint directory fsync and WAL dirent durability, D561).
//
// Every fault class is one row. A row ends in one of two outcomes, the only
// two the engine may produce:
//
//   - refuse: the open, or the first read of the damaged state, fails with the
//     engine's typed error, and the store accepts no write after it;
//   - recover: after a crash the store reopens to exactly the last
//     acknowledged commit (checkSimGraph against the committed model) and
//     accepts writes.
//
// Not reachable on a SimDisk and therefore not a row: a failed directory fsync
// while the data files are created. Data files are created only by the bulk
// builder (store creation), which has no filesystem seam; its kill -9 points
// are in internal/crashinject (TestPagedCrashBulkBuild), its in-process faults
// in paged_bulk_parity_test.go.

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// faultBase builds the common state of the rows: 12 commits, a checkpoint,
// 8 more commits. tailFrom is the size of the active WAL segment right after
// the checkpoint, so the bytes from tailFrom on hold the 8 commits' frames.
func faultBase(t *testing.T, seed uint64, arm func(d *SimDisk)) (d *SimDisk, w *simWorkload, seg string, tailFrom int64) {
	t.Helper()
	d, w = newSimPagedStore(t, seed, arm)
	w.commit(t, 12)
	checkpointSim(t, w.g)
	seg, tailFrom = simActiveSegment(t, d)
	w.commit(t, 8)
	return d, w, seg, tailFrom
}

// expectRefusedWrite asserts that a write to g fails: a store that refused a
// damaged state must not accept new commits over it.
func expectRefusedWrite(t *testing.T, g *simPGraph, want ...error) {
	t.Helper()
	err := g.Update(t.Context(), func(tx *paged.Tx[string, float64]) error {
		_, _, err := tx.CreateKeyedNode(t.Context(), "after-fault", []string{"A"}, nil)
		return err
	})
	if err == nil {
		t.Fatal("the store accepted a write after the fault")
	}
	for _, w := range want {
		if errors.Is(err, w) {
			t.Logf("write after the fault refused: %v", err)
			return
		}
	}
	t.Fatalf("write after the fault: %v, want one of %v", err, want)
}

// openRefused opens the store on d and requires the open to fail with want.
func openRefused(t *testing.T, d *SimDisk, want error) {
	t.Helper()
	g, err := OpenSimPaged(t.Context(), d, simPagedDir, simPagedCfg(), simPagedBase())
	if err == nil {
		closeClean(t, g)
		t.Fatalf("the store opened over the fault, want %v", want)
	}
	if !errors.Is(err, want) {
		t.Fatalf("open: %v, want %v", err, want)
	}
	t.Logf("open refused: %v", err)
}

func TestSimPagedStorageFaults(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	ctx := t.Context()
	rows := []struct {
		name    string
		outcome string
		run     func(t *testing.T)
	}{
		{"data page checksum outside the redo range", "refuse ErrCorrupt, then fail-stop", func(t *testing.T) {
			d, w, _, _ := faultBase(t, 1, nil)
			closeClean(t, w.g) // the final checkpoint leaves no redo tail
			p := simDataFile(pagefile.FileKindNodes)
			b, err := d.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			damaged := 0
			for pg := 2; (pg+1)*pagefile.PageSize <= len(b); pg++ {
				page := b[pg*pagefile.PageSize : (pg+1)*pagefile.PageSize]
				if allZero(page) {
					continue
				}
				if err := d.CorruptRange(p, int64(pg)*pagefile.PageSize+64, 1); err != nil {
					t.Fatal(err)
				}
				damaged++
			}
			if damaged == 0 {
				t.Fatal("no node record page to damage: the row is vacuous")
			}
			g, err := OpenSimPaged(ctx, d, simPagedDir, simPagedCfg(), simPagedBase())
			if err != nil {
				if !errors.Is(err, pagefile.ErrCorrupt) {
					t.Fatalf("open: %v, want ErrCorrupt", err)
				}
				return
			}
			defer closeCrashed(t, g) // a fail-stopped store: its Close may report the stop
			if err := scanSimStore(ctx, g); !errors.Is(err, pagefile.ErrCorrupt) {
				t.Fatalf("scan over %d damaged pages: %v, want ErrCorrupt", damaged, err)
			}
			expectRefusedWrite(t, g, pagefile.ErrStoreUnavailable)
		}},
		{"data page checksum on a page redo rewrites", "recover", func(t *testing.T) {
			d, w, _, _ := faultBase(t, 2, nil)
			writeBackDirty(t, w.g)
			pending := unsyncedPages(t, d)
			if len(pending) == 0 {
				t.Fatal("no page rewritten after the checkpoint: the row is vacuous")
			}
			for _, p := range pending {
				if err := d.CorruptRange(p.path, int64(p.page)*pagefile.PageSize+64, 1); err != nil {
					t.Fatal(err)
				}
			}
			d.CrashHost()
			bad := 0
			for _, p := range pending {
				if pageCRC(t, d, p) != nil {
					bad++
				}
			}
			if bad == 0 {
				t.Fatal("no damaged page fails its checksum after the crash: the row is vacuous")
			}
			closeCrashed(t, w.g)
			reopenRecovered(t, d, w)
			if w.g.Components().Recovery.Stats.Images == 0 {
				t.Fatal("recovery installed no full-page image over the damaged pages")
			}
			w.commit(t, 2)
			closeClean(t, w.g)
		}},
		{"data-file header checksum", "refuse ErrCorrupt", func(t *testing.T) {
			d, w, _, _ := faultBase(t, 3, nil)
			closeClean(t, w.g)
			if err := d.CorruptRange(simDataFile(pagefile.FileKindRels), 40, 1); err != nil {
				t.Fatal(err)
			}
			openRefused(t, d, pagefile.ErrCorrupt)
		}},
		{"WAL frame checksum inside the tail", "refuse ErrUncleanTail", func(t *testing.T) {
			d, w, seg, from := faultBase(t, 4, nil)
			_, to := simActiveSegment(t, d)
			d.CrashProcess()
			closeCrashed(t, w.g)
			if err := d.CorruptRange(seg, from+(to-from)/2, 1); err != nil {
				t.Fatal(err)
			}
			openRefused(t, d, wal.ErrUncleanTail)
		}},
		{"WAL frame checksum on the last frame", "refuse ErrUncleanTail or recover", func(t *testing.T) {
			d, w, seg, _ := faultBase(t, 5, nil)
			_, to := simActiveSegment(t, d)
			d.CrashProcess()
			closeCrashed(t, w.g)
			if err := d.CorruptRange(seg, to-2, 1); err != nil {
				t.Fatal(err)
			}
			g, err := OpenSimPaged(ctx, d, simPagedDir, simPagedCfg(), simPagedBase())
			if err != nil {
				if !errors.Is(err, wal.ErrUncleanTail) {
					t.Fatalf("open: %v, want ErrUncleanTail", err)
				}
				t.Logf("open refused: %v", err)
				return
			}
			closeClean(t, g)
			reopenRecovered(t, d, w)
			closeClean(t, w.g)
		}},
		{"WAL segment holding the redo point missing", "refuse", func(t *testing.T) {
			d, w, seg, _ := faultBase(t, 6, nil)
			d.CrashProcess()
			closeCrashed(t, w.g)
			if err := d.Remove(seg); err != nil {
				t.Fatal(err)
			}
			openRefused(t, d, wal.ErrSegmentGap)
		}},
		{"WAL control file corrupt", "refuse ErrControlCorrupt", func(t *testing.T) {
			d, w, _, _ := faultBase(t, 7, nil)
			d.CrashProcess()
			closeCrashed(t, w.g)
			if err := d.CorruptRange(wal.ControlPath(simWALBase), 12, 1); err != nil {
				t.Fatal(err)
			}
			openRefused(t, d, wal.ErrControlCorrupt)
		}},
		{"WAL commit fsync fails", "refuse the commit, then recover", func(t *testing.T) {
			d, w, _, _ := faultBase(t, 8, nil)
			d.ArmSyncFaultAt(1)
			err := w.g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
				_, _, err := tx.CreateKeyedNode(ctx, "unacknowledged", []string{"A"}, nil)
				return err
			})
			if err == nil {
				t.Fatal("a commit whose WAL fsync failed was acknowledged")
			}
			t.Logf("commit refused: %v", err)
			expectRefusedWrite(t, w.g, wal.ErrDurabilityFailed, pagefile.ErrStoreUnavailable)
			d.CrashHost()
			closeCrashed(t, w.g)
			reopenRecovered(t, d, w)
			w.commit(t, 2)
			closeClean(t, w.g)
		}},
		{"checkpoint fsync fails, each fsync in turn", "refuse the checkpoint, then recover", func(t *testing.T) {
			// A checkpoint's first fsyncs may be the WAL's (WAL-before-data for
			// pages whose last change is not yet durable); later ones are the
			// data files'. Fail each ordinal on a fresh store until a data-file
			// fsync has failed.
			sawDataFile := false
			for k := int64(1); !sawDataFile; k++ {
				if k > 12 {
					t.Fatal("no data-file fsync failed within the checkpoint's first 12 fsyncs")
				}
				d, w, _, _ := faultBase(t, 9, nil)
				d.ArmSyncFaultAt(k)
				err := w.g.Components().Checkpoint.RunOnce(ctx)
				if err == nil {
					t.Fatalf("fsync %d failed and the checkpoint succeeded", k)
				}
				if !errors.Is(err, pagefile.ErrStoreUnavailable) {
					t.Fatalf("checkpoint over failed fsync %d: %v, want a fail-stop (ErrStoreUnavailable)", k, err)
				}
				sawDataFile = errors.Is(err, pagefile.ErrIOFailure) && !errors.Is(err, wal.ErrDurabilityFailed)
				t.Logf("fsync %d failed: %v", k, err)
				expectRefusedWrite(t, w.g, pagefile.ErrStoreUnavailable)
				d.CrashHost()
				closeCrashed(t, w.g)
				reopenRecovered(t, d, w)
				w.commit(t, 2)
				closeClean(t, w.g)
			}
		}},
		{"checkpoint control-file directory fsync fails", "refuse the checkpoint, then recover", func(t *testing.T) {
			d, w, _, _ := faultBase(t, 10, nil)
			before := d.DirSyncFaultCount()
			d.ArmParentDirSyncFaultForPath(wal.ControlPath(simWALBase))
			if err := w.g.Components().Checkpoint.RunOnce(ctx); err == nil {
				t.Fatal("a checkpoint whose control-file directory fsync failed succeeded")
			} else {
				t.Logf("checkpoint refused: %v", err)
			}
			if d.DirSyncFaultCount() != before+1 {
				t.Fatal("the armed directory fsync fault never fired: the row is vacuous")
			}
			// The data files and the CHECKPOINT record are durable; only the
			// control file's new name is not. Further commits are allowed
			// (they are then part of the acknowledged state) or refused.
			if err := w.tryCommit(t); err != nil {
				t.Logf("commit after the failed checkpoint refused: %v", err)
			}
			d.CrashHost()
			closeCrashed(t, w.g)
			reopenRecovered(t, d, w)
			w.commit(t, 2)
			closeClean(t, w.g)
		}},
		{"WAL segment directory fsync fails at a rollover", "recover", func(t *testing.T) {
			// The segment directory is fsynced when a segment is created: at a
			// rollover (wal.DefaultSegmentSize), or by the spare preparer after
			// one. Large values fill a segment in a bounded number of commits.
			d, w, _, _ := faultBase(t, 11, nil)
			before := d.DirSyncFaultCount()
			d.ArmDirSyncFaultForPath(wal.SegmentDir(simWALBase))
			value := lpg.StringValue(strings.Repeat("r", 16000))
			for i := 0; d.DirSyncFaultCount() == before; i++ {
				if i > 400 {
					t.Fatal("no segment was created within 400 large commits: the row is vacuous")
				}
				next := w.m.clone()
				err := w.g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
					for j := range 8 {
						key := fmt.Sprintf("big%04d-%d", i, j)
						props := map[string]lpg.PropertyValue{"s": value}
						id, _, err := tx.CreateKeyedNode(ctx, key, []string{"A"}, []paged.Property{{Key: "s", Value: value}})
						if err != nil {
							return err
						}
						next.nodes[key] = &simMNode{id: id, labels: map[string]bool{"A": true}, props: props}
					}
					return nil
				})
				if err != nil {
					t.Logf("commit %d refused after the directory fsync fault: %v", i, err)
					break
				}
				w.m = next
			}
			t.Logf("segments after the fault: %v", simWALSegments(d, simWALBase))
			d.CrashHost()
			closeCrashed(t, w.g)
			reopenRecovered(t, d, w)
			w.commit(t, 2)
			closeClean(t, w.g)
		}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			t.Logf("expected outcome: %s", r.outcome)
			r.run(t)
		})
	}
}

// TestSimPagedTornPageEachRecovers tears one page at a time: for every page
// rewritten in place after a checkpoint, a host crash that keeps only its
// first sector must still reopen to the last acknowledged commit, because the
// page's first change after the checkpoint logged a full-page image. A page
// the open reads before redo installs that image would make a torn write of
// it unrecoverable.
func TestSimPagedTornPageEachRecovers(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	const seed = 2
	prepare := func(t *testing.T) (*SimDisk, *simWorkload) {
		t.Helper()
		d, w, _, _ := faultBase(t, seed, nil)
		writeBackDirty(t, w.g)
		return d, w
	}
	d, w := prepare(t)
	var pages []tornPage
	for _, p := range unsyncedPages(t, d) {
		if p.last >= 1 {
			pages = append(pages, p)
		}
	}
	closeCrashed(t, w.g) // the probe store's disk is discarded
	if len(pages) == 0 {
		t.Fatal("no page rewritten in place after the checkpoint: the test is vacuous")
	}
	for _, p := range pages {
		t.Run(fmt.Sprintf("%s page %d", p.kind, p.page), func(t *testing.T) {
			d, w := prepare(t)
			if err := d.CrashHostTorn(SectorRun{Path: p.path, Off: int64(p.page) * pagefile.PageSize, Sectors: 1}); err != nil {
				t.Fatal(err)
			}
			if d.LastCrashTornSectors() == 0 {
				t.Skip("environment precondition: this run did not rewrite the page") // background maintenance decides some pages
			}
			closeCrashed(t, w.g)
			reopenRecovered(t, d, w)
			closeClean(t, w.g)
		})
	}
}

// TestSimPagedTornRootDirectoryRecovers tears the root directory page
// (index.bin page 3, format §12.1) after a change that spans more than its
// first sector: enough indexes exist that a new one's directory entry lands
// past sector 0. The open reads the directory to find the COUNTS tree; recovery
// must still reach the page's full-page image.
func TestSimPagedTornRootDirectoryRecovers(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	ctx := t.Context()
	d, w := newSimPagedStore(t, 13, nil)
	w.commit(t, 4)
	mk := func(i int) {
		t.Helper()
		if _, err := w.g.CreateIndex(ctx, paged.IndexSpec{Name: fmt.Sprintf("ix%02d", i), Token: "A", PropKey: fmt.Sprintf("p%02d", i), Entity: record.SchemaNodes, Kind: 2}); err != nil {
			t.Fatalf("create index %d: %v", i, err)
		}
	}
	const before = 40
	for i := range before {
		mk(i)
	}
	checkpointSim(t, w.g)
	mk(before)
	w.commit(t, 2)
	writeBackDirty(t, w.g)
	root := tornPage{path: simDataFile(pagefile.FileKindIndex), kind: pagefile.FileKindIndex, page: 3, last: -1}
	for _, p := range unsyncedPages(t, d) {
		if p.path == root.path && p.page == root.page {
			root = p
		}
	}
	if root.last < 1 {
		t.Fatalf("the root directory change spans only sector %d: no torn state exists (raise the index count)", root.last)
	}
	if err := d.CrashHostTorn(SectorRun{Path: root.path, Off: int64(root.page) * pagefile.PageSize, Sectors: 1}); err != nil {
		t.Fatal(err)
	}
	if pageCRC(t, d, root) == nil {
		t.Fatal("the torn root directory still passes its checksum: the test is vacuous")
	}
	closeCrashed(t, w.g)
	reopenRecovered(t, d, w)
	closeClean(t, w.g)
}
