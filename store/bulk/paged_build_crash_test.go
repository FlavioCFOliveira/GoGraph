//go:build gograph_crashinject

package bulk_test

// Crash tests of the paged bulk builder (sprint 382 task 3501): a build
// killed (SIGKILL) at each of its crashpoints leaves either a directory every
// open refuses as an uncommitted creation, or — after the commit point — the
// complete store.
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
	"slices"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// crashBuildMode builds the crash graph into os.Args[1] (the child side).
const crashBuildMode = "bulk-build-crash"

func init() {
	subproc.Register(crashBuildMode, func(args []string) int {
		if len(args) != 1 {
			return 2
		}
		if _, err := bulk.Build(context.Background(), args[0], crashInput(), bulk.BuildOptions{Codecs: stringKeys}); err != nil {
			_, _ = os.Stderr.WriteString(err.Error() + "\n") // the exit code reports the failure; the text is diagnostic
			return 1
		}
		return 0
	})
}

// crashGraph is the graph the crash child builds: the oracle example graph,
// weightless.
func crashInput() *bulk.Input {
	return bulkInput(exampleGraph(record.Threshold(record.EntryBytesFor(pagefile.WeightEncoding{})), 200), weightless, false)
}

func TestBuildCrashpoints(t *testing.T) {
	// Not parallel: t.Setenv arms the child's crashpoint.
	for _, point := range []string{
		bulk.CrashpointNodes, bulk.CrashpointRelationships, bulk.CrashpointAdjacency,
		bulk.CrashpointIndexes, bulk.CrashpointPublished,
	} {
		t.Run(point, func(t *testing.T) {
			dir := filepath.Join(ramDir(t), "store")
			t.Setenv(crashpoint.EnvCrashAt, point)
			_, stderr, err := subproc.Run(t, crashBuildMode, dir)
			// Disarm the parent: its own builds below would hit the point.
			if uerr := os.Unsetenv(crashpoint.EnvCrashAt); uerr != nil {
				t.Fatal(uerr)
			}
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("child: %v (stderr %s)", err, stderr)
			}
			ws, ok := ee.Sys().(syscall.WaitStatus)
			if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
				t.Fatalf("child did not die by SIGKILL at %s: %v (stderr %s)", point, err, stderr)
			}

			opts := store.Options[string, float64]{Codec: txn.NewStringCodec()}
			if point != bulk.CrashpointPublished {
				if !slices.Contains(dirEntries(t, dir), pagefile.PagesDir) {
					t.Fatalf("crash at %s left no data files: %v", point, dirEntries(t, dir))
				}
				before := dirEntries(t, dir)
				if _, err := store.OpenPaged(dir, opts, pagedTestOptions()); !errors.Is(err, store.ErrUncommittedStore) {
					t.Fatalf("OpenPaged after a crash at %s = %v, want ErrUncommittedStore", point, err)
				}
				if _, err := store.Open(dir, opts); !errors.Is(err, store.ErrUncommittedStore) {
					t.Fatalf("Open after a crash at %s = %v, want ErrUncommittedStore", point, err)
				}
				if after := dirEntries(t, dir); !slices.Equal(before, after) {
					t.Fatalf("refused opens changed the directory:\n%v\n%v", before, after)
				}
				if _, err := bulk.Build(t.Context(), dir, crashInput(), bulk.BuildOptions{Codecs: stringKeys}); !errors.Is(err, bulk.ErrTargetNotEmpty) {
					t.Fatalf("Build over a crashed build = %v, want ErrTargetNotEmpty", err)
				}
				return
			}
			// Killed after the commit point: the store is complete and equals
			// one built without a crash.
			if slices.Contains(dirEntries(t, dir), ".bulk-build") {
				t.Fatalf("staging directory left after publication: %v", dirEntries(t, dir))
			}
			ref := filepath.Join(ramDir(t), "ref")
			if _, err := bulk.Build(t.Context(), ref, crashInput(), bulk.BuildOptions{Codecs: stringKeys}); err != nil {
				t.Fatalf("reference build: %v", err)
			}
			got := renderStore(t, mustOpen(t, dir, weightless))
			want := renderStore(t, mustOpen(t, ref, weightless))
			diffLines(t, "nodes", want.nodes, got.nodes)
			diffLines(t, "relationships", want.rels, got.rels)
			diffLines(t, "adjacency", want.adjacency, got.adjacency)
			diffLines(t, "schema", want.schema, got.schema)
			diffLines(t, "property index trees", want.propTrees, got.propTrees)
			if len(got.nodes) == 0 || len(got.rels) == 0 {
				t.Fatal("the published store is empty")
			}
		})
	}
}
