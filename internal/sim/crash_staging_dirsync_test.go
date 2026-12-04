package sim

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"testing"
	"time"
)

// This file pins [SimDisk.CrashHost]'s DIRECTORY-revocation pass on its own
// (rmp #3064, the gap rmp #1827 recorded).
//
// The mid-publish scenario in crash_midpublish_dirent_test.go crashes while the
// publish is parked inside a STAGED FILE's fsync. At that instant the staged
// files' own dirents are not durable yet, so CrashHost's FILE pass revokes them
// whether or not its directory pass runs: disabling only the directory pass
// (mutant M2) left that scenario and the #1819 tests green.
//
// This scenario crashes one step later — AFTER the staging directory fsync
// (store/snapshot/full.go, DirSync(tmp)) and BEFORE the archive and publish
// renames — through [SimDisk.ArmDirSyncGateForPath]. At that instant every
// staged file has durable data AND a durable dirent, so the file pass keeps
// them all; the only thing that is not durable is the staging directory's own
// name in its parent, because nothing fsyncs <dir> before the publish rename.
// The directory pass is therefore the ONLY thing standing between the crash and
// a surviving half-published "<dir>/snapshot.tmp", and the assertions below
// read exactly that.

// stagingDirSyncSeeds are the seeds the scenario runs over. The gate is keyed
// on a path, not on an ordinal, so the seed varies only the workload behind
// the prior snapshot and the WAL suffix.
var stagingDirSyncSeeds = []uint64{0x3064, 0x3065}

// direntDurableForTest reports whether the file at path exists and its dirent
// is durable. It reads the model directly: the property it checks is the
// precondition that makes the scenario discriminating, and the disk exposes no
// observable for it.
func direntDurableForTest(d *SimDisk, path string) (exists, durable bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, ok := d.files[path]
	if !ok {
		return false, false
	}
	return true, f.direntDurable
}

// dirDurableForTest reports whether the directory at path is tracked and
// whether its own dirent is durable.
func dirDurableForTest(d *SimDisk, path string) (tracked, durable bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	durable, tracked = d.dirs[path]
	return tracked, durable
}

// runStagingDirSyncCrash crashes the host after the staging DirSync of a real
// checkpoint and before its publish rename, and asserts the staging directory
// is revoked and recovery falls back to the prior snapshot plus WAL.
func runStagingDirSyncCrash(t *testing.T, seed uint64) {
	t.Helper()
	const (
		snapDir = defaultCheckpointDir + "/" + simSnapshotName
		tmpDir  = snapDir + ".tmp"
		bakDir  = snapDir + ".bak"
	)
	s, err := New(Config{
		Seed:       seed,
		MaxTicks:   30,
		CheckEvery: 1,
		Workload:   WriteHeavyWorkload(NewSeed(seed)),
		Checkpoint: CheckpointConfig{Enabled: true, Every: 20},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if report, err := s.Run(context.Background()); err != nil || report != nil {
		t.Fatalf("pre-crash run: err=%v report=%v", err, report)
	}
	if s.CheckpointCount() == 0 {
		t.Fatal("no prior checkpoint was published: there is no durable snapshot to fall back to")
	}
	disk := s.Disk()
	priorManifest, err := disk.ReadFile(snapDir + "/manifest.json")
	if err != nil {
		t.Fatalf("read prior manifest: %v", err)
	}

	gate := disk.ArmDirSyncGateForPath(tmpDir)
	done := make(chan error, 1)
	// Teardown, registered before the checkpoint starts. Order is load-bearing:
	// disarm an unreached gate; close the recovered store; fail the archive
	// rename so the released publish aborts before it touches any live name;
	// release and join.
	started := false
	t.Cleanup(func() {
		disk.ArmDirSyncGateForPath("")
		_ = s.Close()
		disk.ArmRenameFaultForPath(bakDir)
		gate.Release()
		if !started {
			return
		}
		select {
		case cerr := <-done:
			_ = cerr // the archive rename was faulted above: its error is the injected one
		case <-time.After(midPublishJoinBudget):
			t.Errorf("parked checkpoint did not return within %v after release", midPublishJoinBudget)
		}
	})
	started = true
	go func() { done <- s.store.Checkpoint() }()

	select {
	case <-gate.Reached():
	case err := <-done:
		t.Fatalf("checkpoint finished (err=%v) without reaching the staging DirSync(%s)", err, tmpDir)
	case <-time.After(midPublishJoinBudget):
		t.Fatalf("checkpoint did not reach the staging DirSync(%s) within %v", tmpDir, midPublishJoinBudget)
	}

	// Pre-crash: the publish is parked after the staging fsync and before any
	// rename. Every staged file is fully durable — data and dirent — so CrashHost's
	// file pass would keep it; the staging directory's own dirent is not.
	stagedEnts, err := disk.ReadDir(tmpDir)
	if err != nil {
		t.Fatalf("staging dir %s absent at the staging DirSync: %v", tmpDir, err)
	}
	var staged []string
	for _, e := range stagedEnts {
		if e.IsDir() {
			continue
		}
		p := tmpDir + "/" + e.Name()
		staged = append(staged, e.Name())
		if exists, durable := direntDurableForTest(disk, p); !exists || !durable {
			t.Fatalf("staged %s: exists=%t direntDurable=%t after the staging DirSync; the file pass "+
				"alone would revoke it and the scenario would not isolate the directory pass", p, exists, durable)
		}
		img, ierr := disk.DurableImage(p)
		cur, rerr := disk.ReadFile(p)
		if ierr != nil || rerr != nil || !bytes.Equal(img, cur) {
			t.Fatalf("staged %s is not fully durable at the staging DirSync (image err=%v, read err=%v)", p, ierr, rerr)
		}
	}
	if len(staged) == 0 {
		t.Fatalf("staging dir %s holds no file at the staging DirSync", tmpDir)
	}
	if tracked, durable := dirDurableForTest(disk, tmpDir); !tracked || durable {
		t.Fatalf("staging dir %s: tracked=%t durable=%t; the scenario needs a never-fsync'd staging dirent",
			tmpDir, tracked, durable)
	}
	if disk.Exists(bakDir + "/manifest.json") {
		t.Fatal("live snapshot already archived: the gate parked past the staging DirSync")
	}
	if cur, err := disk.ReadFile(snapDir + "/manifest.json"); err != nil || !bytes.Equal(cur, priorManifest) {
		t.Fatalf("live manifest changed before the crash (err=%v)", err)
	}

	// The host crash through the integrated trigger, then recovery.
	s.crash = NewCrashSchedule(NewSeed(seed^crashSeedMix), CrashConfig{Enabled: true, CrashProb: 1.0})
	tmpHitsBefore := disk.RemoveHitCountForPath(tmpDir)
	report, err := s.maybeCrash(context.Background(), int64(s.cfg.MaxTicks)+1)
	if err != nil {
		t.Fatalf("maybeCrash: %v", err)
	}
	if report != nil {
		t.Fatalf("durability violated across the post-staging-fsync crash:\n%s", report)
	}
	if s.CrashCount() != 1 {
		t.Fatalf("CrashCount=%d, want 1", s.CrashCount())
	}

	// Revocation. Recovery unconditionally removes a stale staging dir, so its
	// absence alone proves nothing: the load-bearing observable is that the
	// cleanup found nothing to unlink, because the crash had already revoked it.
	if hits := disk.RemoveHitCountForPath(tmpDir) - tmpHitsBefore; hits != 0 {
		t.Fatalf("staging dir %s survived the host crash: recovery's cleanup unlinked it %d time(s); "+
			"CrashHost must revoke a directory whose own dirent was never fsync'd, even when every file "+
			"in it is durable (staged=%v)", tmpDir, hits, staged)
	}
	if _, err := disk.ReadDir(tmpDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("staging dir %s survived the host crash (ReadDir err=%v); staged=%v", tmpDir, err, staged)
	}
	for _, name := range staged {
		if disk.Exists(tmpDir + "/" + name) {
			t.Fatalf("staged component %s/%s survived the host crash", tmpDir, name)
		}
	}

	// Fallback: the prior durable snapshot is live and untouched, and the WAL
	// suffix past it was replayed.
	cur, err := disk.ReadFile(snapDir + "/manifest.json")
	if err != nil {
		t.Fatalf("live snapshot missing after recovery: %v", err)
	}
	if !bytes.Equal(cur, priorManifest) {
		t.Fatal("live manifest after recovery differs from the prior durable snapshot's")
	}
	if disk.Exists(bakDir + "/manifest.json") {
		t.Fatalf("a backup %s exists after recovery", bakDir)
	}
	if s.store.WALOps() == 0 {
		t.Fatal("recovery replayed no WAL op: the suffix past the prior snapshot was not exercised")
	}
}

// TestSimulator_CrashAfterStagingDirSyncRevokesStagingDir crashes the host
// after the snapshot publish's staging DirSync and before its publish rename,
// and asserts the staging directory is revoked (rmp #3064).
func TestSimulator_CrashAfterStagingDirSyncRevokesStagingDir(t *testing.T) {
	for _, seed := range stagingDirSyncSeeds {
		runStagingDirSyncCrash(t, seed)
	}
}
