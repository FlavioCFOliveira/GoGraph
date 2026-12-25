//go:build gograph_crashinject

package migrate_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
)

// TestMigrateCrashBetweenItsRenames kills a real migration between its two renames, by SIGKILL.
func TestMigrateCrashBetweenItsRenames(t *testing.T) {
	// Not parallel: t.Setenv arms the child's crashpoint.
	dir := filepath.Join(t.TempDir(), "store")
	m := writeLegacy(t, dir, legacyKind{name: "v4", slug: "v4-tail", frameVersion: 4, snapshot: true, tail: true})
	source := treeDigest(t, dir)
	t.Setenv(crashpoint.EnvCrashAt, migrate.CrashpointRenamed)
	_, stderr, err := subproc.Run(t, crashMigrateMode, dir)
	if uerr := os.Unsetenv(crashpoint.EnvCrashAt); uerr != nil {
		t.Fatal(uerr)
	}
	if _, ok := errors.AsType[*exec.ExitError](err); !ok {
		t.Fatalf("child: %v (stderr %s)", err, stderr)
	}
	assertAbsent(t, dir)
	assertSameTree(t, "backup", dir+migrate.BackupSuffix, source)
	refused4081(t, dir)
	rep, err := migrateDir(t.Context(), dir)
	if err != nil || !rep.Resumed {
		t.Fatalf("rerun = %+v, %v, want a completed publication", rep, err)
	}
	assertMigrated(t, dir, m, false)
}

// TestMigrateCrashThenACopyUnderTheToolsName: a run is killed before it has replayed the end of
// the log. The operator copies the store and calls the copy <dir>.v2-backup. Following the advice
// of the tool gives the whole store (rmp #4081, comment 9191).
func TestMigrateCrashThenACopyUnderTheToolsName(t *testing.T) {
	for _, point := range []string{migrate.CrashpointBuild, migrate.CrashpointReplay} {
		dir := filepath.Join(t.TempDir(), "store")
		m := writeLegacy(t, dir, legacyKind{name: "v4", slug: "v4-tail", frameVersion: 4, snapshot: true, tail: true})
		t.Setenv(crashpoint.EnvCrashAt, point)
		_, stderr, err := subproc.Run(t, crashMigrateMode, dir)
		if uerr := os.Unsetenv(crashpoint.EnvCrashAt); uerr != nil {
			t.Fatal(uerr)
		}
		if _, ok := errors.AsType[*exec.ExitError](err); !ok {
			t.Fatalf("child: %v (stderr %s)", err, stderr)
		}
		copyTree(t, dir, dir+migrate.BackupSuffix)
		if _, err := migrateDir(t.Context(), dir); !errors.Is(err, migrate.ErrBackupExists) {
			t.Fatalf("%s: rerun = %v, want ErrBackupExists", point, err)
		}
		if err := os.Rename(dir+migrate.BackupSuffix, dir+".mine"); err != nil {
			t.Fatal(err)
		}
		if _, err := migrateDir(t.Context(), dir); err != nil {
			t.Fatalf("%s: rerun: %v", point, err)
		}
		assertMigrated(t, dir, m, false)
	}
}
