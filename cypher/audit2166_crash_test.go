//go:build gograph_crashinject

package cypher

// audit2166_crash_test.go — storage-engine audit of rmp #2166: kill -9 at every
// point of CREATE INDEX and DROP INDEX for a relationship index, then reopen.
// The invariant: after reopen there is either NO index, or an index whose
// entries equal the graph exactly (property index: handle and endpoints of
// every (T, w) instance; LOOKUP index: every handle of every type).
//
// The child is this test binary re-executed with -test.run on
// TestAudit2166CrashChild. Kill points:
//
//   - mid-backfill: a watcher SIGKILLs the child once the paged engine's
//     populateIndex is on a goroutine stack (the index is not yet ONLINE);
//   - wal.sync.pre-datasync: a WAL record is flushed to the OS, not fsynced; a
//     process kill keeps it (page cache survives a process crash);
//   - post-ack: the DDL returned success.
//
// Exactness of a recovered index is checked through the engine: every probe
// the planner serves from the relationship index returns exactly what the
// same probe returns with relationship-index seeks disabled. (The old
// engine's wal.appendrun.frame-emitted point is not on the paged WAL path,
// and its in-memory index dump went with that engine, rmp #3532.)
//
// Run with: go test -tags gograph_crashinject -run TestAudit2166_Crash ./cypher/

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	audEnvDir      = "AUDIT2166_DIR"
	audEnvScenario = "AUDIT2166_SCENARIO"
	audNodes       = 20000
)

type audScenario struct {
	name    string
	ddl     string // "create" or "drop"
	crashAt string // crashpoint name; "" for the watcher or post-ack kills
	kill    string // "point", "backfill", "ack"
	// want: "absent", "present", or "either" (absent or present-and-exact).
	want string
}

var audScenarios = []audScenario{
	{"create/mid-backfill", "create", "", "backfill", "absent"},
	{"create/pre-datasync", "create", "wal.sync.pre-datasync", "point", "either"},
	{"create/post-ack", "create", "", "ack", "present"},
	{"drop/pre-datasync", "drop", "wal.sync.pre-datasync", "point", "either"},
	{"drop/post-ack", "drop", "", "ack", "absent"},
}

const (
	audCreateProp   = "CREATE INDEX tw FOR ()-[r:T]-() ON (r.w) OPTIONS {indexType: 'btree'}"
	audCreateLookup = "CREATE LOOKUP INDEX lk FOR ()-[r]-() ON EACH type(r)"
)

// TestAudit2166CrashChild is the child body; it does nothing unless the
// parent set the scenario variables.
func TestAudit2166CrashChild(t *testing.T) {
	dir, name := os.Getenv(audEnvDir), os.Getenv(audEnvScenario)
	if dir == "" || name == "" {
		return
	}
	which := audIndexOf(name)
	var sc audScenario
	for _, s := range audScenarios {
		if s.name+"/"+which == name {
			sc = s
		}
	}
	if sc.name == "" {
		t.Fatalf("unknown scenario %q", name)
	}
	eng, _ := riOpenPaged(t, dir)
	q := audCreateProp
	if which == "lk" {
		q = audCreateLookup
	}
	if sc.ddl == "drop" {
		q = "DROP INDEX " + which
	}
	if sc.kill == "backfill" {
		go func() {
			for {
				if strings.Contains(auditAllStacks(), ").populateIndex(") {
					_ = os.WriteFile(filepath.Join(dir, "killed-in-backfill"), nil, 0o600) //nolint:gosec // G703: dir is the t.TempDir the parent test passed to its own child
					_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
				}
				time.Sleep(20 * time.Microsecond)
			}
		}()
	}
	if err := os.WriteFile(filepath.Join(dir, "pre-ddl"), nil, 0o600); err != nil { //nolint:gosec // G703: dir is the t.TempDir the parent test passed to its own child
		t.Fatal(err)
	}
	if err := riRun(t, eng, q); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if sc.kill == "ack" {
		_ = os.WriteFile(filepath.Join(dir, "acked"), nil, 0o600) //nolint:gosec // G703: dir is the t.TempDir the parent test passed to its own child
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	}
	_ = os.WriteFile(filepath.Join(dir, "completed"), nil, 0o600) //nolint:gosec // G703: dir is the t.TempDir the parent test passed to its own child
}

func audIndexOf(name string) string {
	if strings.HasSuffix(name, "/lk") {
		return "lk"
	}
	return "tw"
}

// audProbes are the reads the recovered index serves: equality seeks on r.w
// for the property index, type scans for the LOOKUP index.
func audProbes(which string) []string {
	if which == "lk" {
		return []string{
			"MATCH (a)-[r:T]->(b) RETURN id(r), id(a), id(b)",
			"MATCH (a)-[r:U]->(b) RETURN id(r), id(a), id(b)",
		}
	}
	return []string{
		"MATCH (a)-[r:T]->(b) WHERE r.w = 1 RETURN id(r), id(a), id(b)",
		"MATCH (a)-[r:T]->(b) WHERE r.w = 6 RETURN id(r), id(a), id(b)",
		"MATCH (a)-[r:T]->(b) WHERE r.w = 's' RETURN id(r), id(a), id(b)",
		"MATCH (a)-[r:T]->(b) WHERE r.w = true RETURN id(r), id(a), id(b)",
		"MATCH (a)-[r:T]->(b) WHERE r.w = 100 RETURN id(r), id(a), id(b)",
	}
}

// audRequireExact requires every probe of which to return, through eng, what
// it returns with relationship-index seeks disabled.
func audRequireExact(t *testing.T, eng *Engine, which, stage string) {
	t.Helper()
	plain := NewEngineWithOptions(eng.g, EngineOptions{DisableRelationshipIndexSeek: true})
	for _, q := range audProbes(which) {
		if got, want := riRows(t, eng, q), riRows(t, plain, q); !slices.Equal(got, want) {
			t.Fatalf("%s: %s: the recovered index returns %d rows, the scan %d", stage, q, len(got), len(want))
		}
	}
}

func TestAudit2166_CrashDuringRelIndexDDL(t *testing.T) {
	for _, which := range []string{"tw", "lk"} {
		for _, sc := range audScenarios {
			if which == "lk" && sc.kill == "backfill" {
				// No backfill window exists for a LOOKUP index (rmp #3759):
				// paged indexDef creates it ONLINE, so CreateIndex never
				// calls populateIndex and the watcher has nothing to kill.
				// Its one crash window, the commit of the schema record,
				// is the create/pre-datasync row.
				continue
			}
			t.Run(sc.name+"/"+which, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "db")
				eng, o := riOpenPaged(t, dir)
				riMust(t, eng, fmt.Sprintf(
					"UNWIND range(1, %d) AS i CREATE (a:N {n: i})-[:T {w: i %% 7}]->(b:N {n: -i}), (a)-[:T {w: 's'}]->(b), (a)-[:U]->(b), (b)-[:T {w: true}]->(b)",
					audNodes/2))
				if sc.ddl == "drop" {
					if which == "lk" {
						riMust(t, eng, audCreateLookup)
					} else {
						riMust(t, eng, audCreateProp)
					}
				}
				riClosePaged(t, o)

				cmd := exec.Command(os.Args[0], "-test.run=^TestAudit2166CrashChild$", "-test.count=1") //nolint:gosec // G204: re-executes this test binary with a fixed -test.run
				cmd.Env = append(os.Environ(), audEnvDir+"="+dir, audEnvScenario+"="+sc.name+"/"+which)
				if sc.crashAt != "" {
					cmd.Env = append(cmd.Env, "GOGRAPH_CRASH_AT="+sc.crashAt)
				}
				out, err := cmd.CombinedOutput()
				var ee *exec.ExitError
				killed := errors.As(err, &ee) && ee.Sys().(syscall.WaitStatus).Signaled() &&
					ee.Sys().(syscall.WaitStatus).Signal() == syscall.SIGKILL
				if !killed {
					t.Fatalf("child was not SIGKILLed (err %v):\n%s", err, out)
				}
				if _, err := os.Stat(filepath.Join(dir, "pre-ddl")); err != nil {
					t.Fatalf("child died before the DDL:\n%s", out)
				}
				if sc.kill == "backfill" {
					if _, err := os.Stat(filepath.Join(dir, "killed-in-backfill")); err != nil {
						t.Fatalf("child was not killed inside the backfill:\n%s", out)
					}
				}
				if sc.kill == "ack" {
					if _, err := os.Stat(filepath.Join(dir, "acked")); err != nil {
						t.Fatalf("child was killed before the DDL was acknowledged:\n%s", out)
					}
				}

				eng2, o2 := riOpenPaged(t, dir)
				defer riClosePaged(t, o2)
				shows := riRows(t, eng2, "SHOW INDEXES YIELD name")
				present := slices.Contains(shows, fmt.Sprintf("%q|", which))
				t.Logf("%s/%s: index present after reopen = %v", sc.name, which, present)
				switch {
				case sc.want == "absent" && present:
					t.Fatal("index present after reopen; want absent")
				case sc.want == "present" && !present:
					t.Fatal("index absent after reopen; want present")
				}
				if _, gerr := eng2.idxMgr.GetIndex(which); (gerr == nil) != present {
					t.Fatalf("SHOW INDEXES %v disagrees with the catalogue (GetIndex err %v)", shows, gerr)
				}
				if !present {
					return
				}
				audRequireExact(t, eng2, which, "after reopen")
				// The recovered index is still maintained.
				riMust(t, eng2, "MATCH (a:N {n: 1})-[r:T]->() WHERE r.w = 1 SET r.w = 100")
				audRequireExact(t, eng2, which, "after a write")
			})
		}
	}
}
