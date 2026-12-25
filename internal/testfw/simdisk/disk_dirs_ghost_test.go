package simdisk

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// These tests cover directories that are removed, renamed away or emptied, and made again at the
// same path (rmp #2538): what the first one was must not decide what a crash leaves of the second.

// TestSimDisk_RecreatedDirAfterRemoveSurvivesCrash encodes the audit's R1
// controlled experiment (docs/audits/simdisk-crash-model-fidelity-2026-08-18.md,
// finding F4). Both arms build the SAME fully durable file — written, Sync'd, and
// its dirent hardened by a fsync of its parent — and differ only in whether an
// unrelated predecessor directory was once published onto that path by rename
// and then removed. The predecessor left d.dirs["dir/live"] = false behind, and
// on the unfixed disk the crash honoured that stale entry and deleted the
// subtree: the ghost arm lost the file while the control kept it.
func TestSimDisk_RecreatedDirAfterRemoveSurvivesCrash(t *testing.T) {
	env := testfw.Begin(t)
	for _, tc := range []struct {
		name  string
		ghost bool
	}{
		{name: "control_path_never_published", ghost: false},
		{name: "path_published_by_rename_then_removed", ghost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The crash keeps a seed-drawn prefix of the pending rename and
			// removal; only the shorter prefixes reach the rollback path, so
			// several seeds are driven.
			for range 16 {
				d := NewDisk(env.Rand().Uint64(), 0)
				if tc.ghost {
					// A predecessor is published onto dir/live by a directory
					// rename, which registers dir/live with a not-yet-durable
					// dirent, and is then removed outright — exactly what the
					// snapshot writer does to a stale staging or backup tree.
					writeFile(t, d, "dir/stage/old", []byte("predecessor"))
					if err := d.Rename("dir/stage", "dir/live"); err != nil {
						t.Fatalf("Rename: %v", err)
					}
					if err := d.RemoveAll("dir/live"); err != nil {
						t.Fatalf("RemoveAll: %v", err)
					}
				}
				// The subject: created in place, data made durable by Sync, dirent
				// made durable by a fsync of its own parent. Nothing about it is
				// non-durable, so no crash model may lose it.
				writeFile(t, d, "dir/live/x", []byte("payload"))
				if err := d.DirSync("dir/live"); err != nil {
					t.Fatalf("DirSync: %v", err)
				}
				d.Crash()
				if !d.Exists("dir/live/x") {
					t.Fatal("a fully written, Sync'd and dirent-fsync'd file was destroyed by a crash: the disk model manufactured a durability violation")
				}
				b, err := d.ReadFile("dir/live/x")
				if err != nil || string(b) != "payload" {
					t.Fatalf("ReadFile after crash = %q, %v; want \"payload\", nil", b, err)
				}
			}
		})
	}
}

// TestSimDisk_EmptiedPublishedDirectoryKeepsExactlyOneName is what remains
// testable of the fidelity claim #2538 made in the other direction: pruning the
// ghost must not buy fidelity in one direction by losing it in the other, so a
// crash inside the (publish, empty-out) rename pair must never lose the file
// altogether.
// Whichever of the two renames reached stable storage, exactly one name holds the file.
func TestSimDisk_EmptiedPublishedDirectoryKeepsExactlyOneName(t *testing.T) {
	env := testfw.Begin(t)
	// The three names the file can legally be under after the crash, one per
	// durable prefix of the pair: neither rename (db/tmp/f), the publish only
	// (db/live/f), or both (db/elsewhere/f).
	legal := []string{"db/tmp/f", "db/live/f", "db/elsewhere/f"}
	seen := map[string]int{}
	for i := uint64(0); i < 96; i++ {
		seed := env.Rand().Uint64()
		d := NewDisk(seed, 0)
		writeFile(t, d, "db/tmp/f", []byte("data"))
		if err := d.Rename("db/tmp", "db/live"); err != nil {
			t.Fatalf("seed %#x: publish Rename: %v", seed, err)
		}
		// Harden the FILE's own dirent while never fsyncing the parent of
		// db/live, so the name INSIDE the directory is durable and the
		// directory's own name is not. That asymmetry is what makes the
		// directory entry the deciding fact rather than the file's own dirent.
		if err := d.DirSync("db/live"); err != nil {
			t.Fatalf("seed %#x: DirSync: %v", seed, err)
		}
		if err := d.Rename("db/live/f", "db/elsewhere/f"); err != nil {
			t.Fatalf("seed %#x: Rename out: %v", seed, err)
		}
		pending := d.PendingRenameCount()
		d.CrashHost()

		// Verdict, unconditional: exactly one of the three names survives.
		held := make([]string, 0, len(legal))
		for _, name := range legal {
			if d.Exists(name) {
				held = append(held, name)
			}
		}
		if len(held) != 1 {
			t.Fatalf("seed %#x: the file is under %v after the crash (pending=%d); exactly one of %v must hold it",
				seed, held, pending, legal)
		}
		if got := len(d.Snapshot()); got != 1 {
			t.Fatalf("seed %#x: %d file keys survived, want 1: a name outside %v holds the file", seed, got, legal)
		}
		if pending != 2 {
			t.Fatalf("seed %#x: PendingRenameCount = %d, want 2: the crash did not land inside the rename pair, so the verdict above adjudicated nothing",
				seed, pending)
		}
		seen[held[0]]++
	}

	// Shape, separate from the verdict: the sequence really samples all three
	// durable prefixes. A verdict over a set with an unreachable member pins
	// less than it claims.
	for _, name := range legal {
		if seen[name] == 0 {
			t.Errorf("the file never survived under %q across 96 seeds: that durable prefix is not sampled", name)
		}
	}
	t.Logf("surviving name distribution: %v", seen)
}
