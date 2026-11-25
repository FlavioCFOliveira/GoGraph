package recovery_test

// prea_migration_test.go — the migration of a store written before rmp #3138
// (option A of docs/design-edge-property-dedup-2026-11.md, crash/differential
// tests 1 and 2 of its storage section, condition C9).
//
// The prea_* fixtures under testdata are REAL store directories written by the
// build before option A (git archive f5bdcfc2), each with the Cypher-visible
// state that build recovered from it, in <fixture>.expected:
//
//	prea_wal_seed{1,2,3}  WAL-only; 120 seeded queries over 3 nodes (most pairs
//	                      parallel): CREATE with and without properties, SET of
//	                      one key, SET +=, SET =, REMOVE / SET null, MERGE ...
//	                      ON MATCH SET, DELETE, SET r.y = coalesce(r.x, 0) + 1
//	prea_wal_lonedel      WAL-only; the lone per-pair removal the design
//	                      measured (REMOVE of a key a relationship holds only
//	                      through the per-pair lockstep write logs one
//	                      OpDelEdgeProperty and no by-handle frame), and more
//	prea_snap_seed{4,5}   a version-5 snapshot of the first 60 queries of the
//	                      same workload, then a WAL suffix with the other 60
//	prea_snap_mixed       a version-5 snapshot holding a mixed pair (a typed
//	                      Cypher relationship beside an untyped Go-API one
//	                      with a per-pair property), a label-only record, and
//	                      an orphan edgehandles.bin record (handle 999999, no
//	                      slot); then a WAL suffix
//
// Each .expected file is the canonical output of the reads in preaReads, run by
// the pre-A build on a recovered copy of the fixture. The migrated store must
// give exactly the same output (AC: Cypher-visible state after migrating equals
// the pre-A binary's state on the same WAL), be in the current format on disk
// (manifest 6, control 2), and reopen as a plain version-6 store.

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// preaFixtures are the pre-A fixtures, all expected to migrate.
var preaFixtures = []string{
	"prea_wal_seed1", "prea_wal_seed2", "prea_wal_seed3", "prea_wal_lonedel",
	"prea_snap_seed4", "prea_snap_seed5", "prea_snap_mixed",
}

// preaReads are the Cypher reads whose output the .expected files hold: every
// relationship with its endpoints, type and properties, then the forms of a
// relationship's properties a query can observe, by rid.
var preaReads = []struct{ name, query string }{
	{"all", `MATCH (a)-[r]->(b) RETURN a.k AS a, b.k AS b, type(r) AS t, properties(r) AS v`},
	{"properties", `MATCH ()-[r:T]->() RETURN r.rid AS rid, properties(r) AS v`},
	{"keys", `MATCH ()-[r:T]->() RETURN r.rid AS rid, keys(r) AS v`},
	{"key_x", `MATCH ()-[r:T]->() RETURN r.rid AS rid, r.x AS v`},
	{"presence_y", `MATCH ()-[r:T]->() RETURN r.rid AS rid, r.y IS NOT NULL AS v`},
	{"with_rematerialised", `MATCH ()-[r:T]->() WITH r RETURN r.rid AS rid, properties(r) AS v`},
	{"with_key_z", `MATCH ()-[r:T]->() WITH r RETURN r.rid AS rid, r.z AS v`},
}

// preaCanon renders v as the generator did: a map with its keys sorted, a list
// with its elements sorted (keys(r) order is not part of the contract),
// anything else by its own %v form.
func preaCanon(v any) string {
	switch tv := v.(type) {
	case expr.MapValue:
		ks := make([]string, 0, len(tv))
		for k := range tv {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		parts := make([]string, len(ks))
		for i, k := range ks {
			parts[i] = k + ": " + preaCanon(tv[k])
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case expr.ListValue:
		parts := make([]string, len(tv))
		for i, e := range tv {
			parts[i] = preaCanon(e)
		}
		sort.Strings(parts)
		return "[" + strings.Join(parts, ", ") + "]"
	default:
		return fmt.Sprintf("%v", v)
	}
}

// preaDump runs preaReads on eng and renders them as the generator did.
func preaDump(t *testing.T, eng *cypher.Engine) string {
	t.Helper()
	var b strings.Builder
	for _, r := range preaReads {
		res, err := eng.Run(context.Background(), r.query, nil)
		if err != nil {
			t.Fatalf("%s: %v", r.query, err)
		}
		cols := res.Columns()
		var rows []string
		for res.Next() {
			rec := res.Record()
			parts := make([]string, len(cols))
			for i, c := range cols {
				parts[i] = preaCanon(rec[c])
			}
			rows = append(rows, strings.Join(parts, "|"))
		}
		if err := res.Err(); err != nil {
			t.Fatalf("%s: %v", r.query, err)
		}
		_ = res.Close() // drained; an error was reported by Err
		sort.Strings(rows)
		fmt.Fprintf(&b, "read=%s\n%s\n", r.name, strings.Join(rows, "\n"))
	}
	return b.String()
}

// preaOpts are the codecs the fixtures were written with.
func preaOpts() recovery.Options[string, float64] {
	return recovery.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()}
}

// copyPreAFixture copies testdata/name into a fresh directory and returns it
// with the fixture's expected Cypher output.
func copyPreAFixture(t *testing.T, name string) (dir, want string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Join("testdata", name))); err != nil {
		t.Fatalf("copy fixture: %v", err)
	}
	b, err := os.ReadFile(filepath.Join("testdata", name+".expected")) //nolint:gosec // G304: a fixture path
	if err != nil {
		t.Fatal(err)
	}
	return dir, string(b)
}

// requireCurrentFormat asserts dir holds a version-6 snapshot and a version-2
// WAL control file: the gates that keep a build older than rmp #3138 out.
func requireCurrentFormat(t *testing.T, dir string) {
	t.Helper()
	m, err := snapshot.ReadManifestFile(filepath.Join(dir, "snapshot", "manifest.json"))
	if err != nil {
		t.Fatalf("read migrated manifest: %v", err)
	}
	if m.Version != snapshot.ManifestVersionSlotProps {
		t.Fatalf("migrated manifest version = %d, want %d", m.Version, snapshot.ManifestVersionSlotProps)
	}
	l, err := wal.OpenLog(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatalf("open migrated WAL: %v", err)
	}
	ctl, segmented := l.Control()
	if !segmented || ctl.Version != wal.ControlVersion {
		t.Fatalf("migrated control file: segmented=%v version=%d, want a version-%d control file",
			segmented, ctl.Version, wal.ControlVersion)
	}
}

// TestPreAMigration_CypherStateEqualsPreABuild recovers every pre-A fixture with
// this build and requires the Cypher-visible state the pre-A build recovered
// from the same directory, a store in the current format afterwards, and a
// second open that is a plain version-6 open: nothing replayed, same state.
func TestPreAMigration_CypherStateEqualsPreABuild(t *testing.T) {
	t.Parallel()
	for _, name := range preaFixtures {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, want := copyPreAFixture(t, name)
			res, err := recovery.Open[string, float64](dir, preaOpts())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if !res.IsClean() {
				t.Fatalf("Open: not clean: %v", res.TailErr)
			}
			if got := preaDump(t, cypher.NewEngine(res.Graph)); got != want {
				t.Fatalf("Cypher state after migration differs from the pre-A build's:\n got:\n%s\nwant:\n%s", got, want)
			}
			requireCurrentFormat(t, dir)

			res2, err := recovery.Open[string, float64](dir, preaOpts())
			if err != nil {
				t.Fatalf("second Open: %v", err)
			}
			if res2.WALOps != 0 || res2.SnapshotSchemaVersion != snapshot.ManifestVersionSlotProps {
				t.Fatalf("second Open: WALOps=%d snapshot version %d, want a plain version-%d open replaying nothing",
					res2.WALOps, res2.SnapshotSchemaVersion, snapshot.ManifestVersionSlotProps)
			}
			if got := preaDump(t, cypher.NewEngine(res2.Graph)); got != want {
				t.Fatalf("Cypher state after the second open differs:\n got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

// preaCounter records the counters a migration emits. metrics.SetBackend is
// process-wide, so the test using it is not parallel and reads only its own
// counter names.
type preaCounter struct {
	mu sync.Mutex
	c  map[string]uint64
}

func (p *preaCounter) IncCounter(name string, d uint64) {
	p.mu.Lock()
	p.c[name] += d
	p.mu.Unlock()
}
func (*preaCounter) ObserveLatency(string, time.Duration) {}
func (*preaCounter) SetGauge(string, float64)             {}

func (p *preaCounter) get(name string) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.c[name]
}

// TestPreAMigration_MixedPairsCountedAndLogged pins condition C4: restoring
// prea_snap_mixed, whose snapshot holds one pair mixing a slot with an
// edgehandles.bin record and a slot without (ga -> gb), counts that pair under
// store.recovery.preAMigration.mixedPairs and names the count in one warning;
// its orphan record (handle 999999, no slot) changes nothing and is counted
// under store.snapshot.ApplyEdgeHandles.slotMissing. The second open, a plain
// version-6 open, migrates nothing.
func TestPreAMigration_MixedPairsCountedAndLogged(t *testing.T) {
	cb := &preaCounter{c: map[string]uint64{}}
	metrics.SetBackend(cb)
	defer metrics.SetBackend(nil)
	var logbuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logbuf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	defer slog.SetDefault(prev)

	dir, _ := copyPreAFixture(t, "prea_snap_mixed")
	if _, err := recovery.Open[string, float64](dir, preaOpts()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got := cb.get("store.recovery.preAMigration.mixedPairs"); got != 1 {
		t.Errorf("mixedPairs = %d, want 1 (ga -> gb)", got)
	}
	if got := cb.get("store.snapshot.ApplyEdgeHandles.slotMissing"); got != 1 {
		t.Errorf("slotMissing = %d, want 1 (the orphan record 999999)", got)
	}
	if got := cb.get("store.recovery.preAMigration.migrated"); got != 1 {
		t.Errorf("migrated = %d, want 1", got)
	}
	if !strings.Contains(logbuf.String(), "level=WARN") || !strings.Contains(logbuf.String(), "mixed_pairs=1") {
		t.Errorf("no warning naming mixed_pairs=1 in the log:\n%s", logbuf.String())
	}

	if _, err := recovery.Open[string, float64](dir, preaOpts()); err != nil {
		t.Fatalf("second Open: %v", err)
	}
	if got := cb.get("store.recovery.preAMigration.started"); got != 1 {
		t.Errorf("preAMigration.started = %d after two opens, want 1: the second open must be a plain version-6 open", got)
	}
}
