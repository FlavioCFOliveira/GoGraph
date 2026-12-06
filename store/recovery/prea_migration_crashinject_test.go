//go:build gograph_crashinject

package recovery

import (
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/crashinject"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// preaCrashOpts are the codecs the prea_* fixtures were written with.
func preaCrashOpts() Options[string, float64] {
	return Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()}
}

// preaGraphDump renders every relationship of g (endpoints, handle, types and
// properties) as sorted lines: the oracle the crash runs are compared on. A
// relationship's properties are the cells of its slot, which is what Cypher
// reads since rmp #3137.
func preaGraphDump(g *lpg.Graph[string, float64]) []string {
	var out []string
	m := g.AdjList().Mapper()
	m.Walk(func(id graph.NodeID, src string) bool {
		nbs, _, hs := g.AdjList().LoadEntryH(id)
		for i, nb := range nbs {
			dst, _ := m.Resolve(nb)
			var h uint64
			if i < len(hs) {
				h = hs[i]
			}
			props := g.EdgePropertiesByHandle(src, dst, h)
			keys := make([]string, 0, len(props))
			for k := range props {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			line := fmt.Sprintf("%s->%s h=%d types=%v", src, dst, h, g.EdgeLabelsByHandle(src, dst, h))
			for _, k := range keys {
				line += fmt.Sprintf(" %s=%v", k, props[k])
			}
			out = append(out, line)
		}
		return true
	})
	sort.Strings(out)
	return out
}

// TestPreAMigrationCrash_RepeatsTheMigration is crash test 3 of the storage
// section of docs/design-edge-property-dedup-2026-11.md (rmp #3138): it kills
// the process (SIGKILL, through the crash-injection helper) at every step of
// the migration of a pre-A store and requires the next recovery to finish it,
// with exactly the state a clean migration produces (which
// TestPreAMigration_CypherStateEqualsPreABuild holds to the pre-A build's), the
// store in the current format, and a third open that replays nothing.
//
//   - recovery.legacy-migration.replayed-pre-checkpoint: after the
//     compatibility replay, nothing written.
//   - snapshot.publish.archived-pre-rename: the v5 snapshot moved to
//     snapshot.bak, the v6 one not yet renamed into place.
//   - snapshot.publish.renamed-pre-dirfsync: the v6 snapshot renamed into
//     place, the parent directory not yet fsynced.
//   - checkpoint.control-tmp-pre-rename, checkpoint.control-renamed-pre-dirfsync:
//     the v6 snapshot published, the control file recording its redo position
//     being replaced (before the WAL is truncated).
//   - recovery.legacy-migration.published-pre-reclaim: the redo position
//     recorded, the legacy segments not yet reclaimed.
//   - recovery.prea-migration.reclaimed-pre-control-v2: the WAL truncated, the
//     control file still at version 1.
//   - wal.control-v2.tmp-pre-rename, wal.control-v2.renamed-pre-dirfsync: the
//     control file being rewritten at version 2.
func TestPreAMigrationCrash_RepeatsTheMigration(t *testing.T) {
	points := []string{
		"recovery.legacy-migration.replayed-pre-checkpoint",
		"snapshot.publish.archived-pre-rename",
		"snapshot.publish.renamed-pre-dirfsync",
		"checkpoint.control-tmp-pre-rename",
		"checkpoint.control-renamed-pre-dirfsync",
		"recovery.legacy-migration.published-pre-reclaim",
		"recovery.prea-migration.reclaimed-pre-control-v2",
		"wal.control-v2.tmp-pre-rename",
		"wal.control-v2.renamed-pre-dirfsync",
	}
	for _, fx := range []string{"prea_snap_mixed", "prea_wal_seed1"} {
		clean := copyFixture(t, fx)
		res, err := Open[string, float64](clean, preaCrashOpts())
		if err != nil {
			t.Fatalf("%s: clean migration: %v", fx, err)
		}
		oracle := preaGraphDump(res.Graph)
		for _, point := range points {
			t.Run(fx+"/"+point, func(t *testing.T) {
				dir := copyFixture(t, fx)
				out, err := crashinject.Run(t, point, crashinject.Opts{
					Dir: dir,
					Env: []string{"GOGRAPH_CRASH_WORKLOAD=prea-migration"},
				})
				if err != nil {
					t.Fatalf("crashinject.Run(%s): %v", point, err)
				}
				if !out.Killed {
					t.Fatalf("child not SIGKILL'd at %s (exit %d)\nstdout: %s\nstderr: %s",
						point, out.ExitCode, out.Stdout, out.Stderr)
				}
				res, err := Open[string, float64](dir, preaCrashOpts())
				if err != nil {
					t.Fatalf("recovery after a crash at %s: %v", point, err)
				}
				if got := preaGraphDump(res.Graph); !slices.Equal(got, oracle) {
					t.Fatalf("recovery after a crash at %s differs from a clean migration:\n got  %v\n want %v", point, got, oracle)
				}
				m, err := snapshot.ReadManifestFile(filepath.Join(dir, "snapshot", "manifest.json"))
				if err != nil || m.Version != snapshot.ManifestVersionSlotProps {
					t.Fatalf("after recovery: manifest version %d (err %v), want %d", m.Version, err, snapshot.ManifestVersionSlotProps)
				}
				l, err := wal.OpenLog(filepath.Join(dir, "wal"))
				if err != nil {
					t.Fatal(err)
				}
				if ctl, _ := l.Control(); ctl.Version != wal.ControlVersion {
					t.Fatalf("after recovery: control version %d, want %d", ctl.Version, wal.ControlVersion)
				}
				res2, err := Open[string, float64](dir, preaCrashOpts())
				if err != nil {
					t.Fatalf("second recovery: %v", err)
				}
				if res2.WALOps != 0 {
					t.Fatalf("second recovery replayed %d ops, want 0", res2.WALOps)
				}
				if got := preaGraphDump(res2.Graph); !slices.Equal(got, oracle) {
					t.Fatalf("second recovery differs from a clean migration:\n got  %v\n want %v", got, oracle)
				}
			})
		}
	}
}
