//go:build gograph_crashinject

package migrate_test

// Crash tests of the migration (task 3487): a migration killed (SIGKILL) at
// each step leaves the source byte-identical, and a rerun completes it with
// the same result as an uninterrupted run; killed after the publication, the
// store is complete and a rerun reports it migrated.
//
// Compiled only under the gograph_crashinject build tag, which arms
// internal/crashpoint.Breakpoint.
//
// Layer: short.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
)

// crashMigrateMode migrates the store in os.Args[1] (the child side).
const crashMigrateMode = "migrate-crash"

func init() {
	subproc.Register(crashMigrateMode, func(args []string) int {
		if len(args) != 1 {
			return 2
		}
		if _, err := migrateDir(context.Background(), args[0]); err != nil {
			_, _ = os.Stderr.WriteString(err.Error() + "\n") // the exit code reports the failure; the text is diagnostic
			return 1
		}
		return 0
	})
}

func TestMigrateCrashpoints(t *testing.T) {
	// Not parallel: t.Setenv arms the child's crashpoint.
	kind := legacyKind{name: "v4", slug: "v4-tail", frameVersion: 4, snapshot: true, tail: true}
	template := filepath.Join(t.TempDir(), "template")
	m := writeLegacy(t, template, kind)
	source := treeDigest(t, template)
	for _, tc := range []struct {
		point     string
		published bool
	}{
		{point: migrate.CrashpointGate},
		{point: migrate.CrashpointStream},
		{point: migrate.CrashpointSort},
		{point: migrate.CrashpointIdentity},
		{point: bulk.CrashpointRelationships},
		{point: bulk.CrashpointPublished},
		{point: migrate.CrashpointBuild},
		{point: checkpoint.CrashpointPagedSynced},
		{point: migrate.CrashpointReplay},
		{point: migrate.CrashpointPublish, published: true},
	} {
		t.Run(tc.point, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "store")
			copyTree(t, template, dir)
			t.Setenv(crashpoint.EnvCrashAt, tc.point)
			_, stderr, err := subproc.Run(t, crashMigrateMode, dir)
			// Disarm the parent: its own migration below would hit the point.
			if uerr := os.Unsetenv(crashpoint.EnvCrashAt); uerr != nil {
				t.Fatal(uerr)
			}
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("child: %v (stderr %s)", err, stderr)
			}
			ws, ok := ee.Sys().(syscall.WaitStatus)
			if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
				t.Fatalf("child did not die by SIGKILL at %s: %v (stderr %s)", tc.point, err, stderr)
			}

			backup := dir + migrate.BackupSuffix
			if tc.published {
				assertSameTree(t, "backup", backup, source)
				if _, err := migrateDir(context.Background(), dir); !errors.Is(err, migrate.ErrAlreadyMigrated) {
					t.Fatalf("rerun after a crash at %s = %v, want ErrAlreadyMigrated", tc.point, err)
				}
				assertMigrated(t, dir, m, false)
				return
			}
			assertSameTree(t, "source after the crash", dir, source)
			assertAbsent(t, backup)

			rep, err := migrateDir(context.Background(), dir)
			if err != nil {
				t.Fatalf("rerun after a crash at %s: %v", tc.point, err)
			}
			if rep.Resumed {
				t.Fatalf("rerun after a crash at %s resumed a publication that never started", tc.point)
			}
			assertSameTree(t, "backup", backup, source)
			assertAbsent(t, dir+migrate.StagingSuffix)
			assertAbsent(t, dir+migrate.ScratchSuffix)
			assertMigrated(t, dir, m, false)
		})
	}
}
