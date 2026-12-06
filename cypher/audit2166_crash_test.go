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
//   - mid-backfill: a watcher SIGKILLs the child once backfillRelIndex is on a
//     goroutine stack (the index is not yet registered, nothing is durable);
//   - wal.appendrun.frame-emitted: the DDL frame is in the WAL writer's user
//     buffer (internal/crashpoint, -tags gograph_crashinject);
//   - wal.sync.pre-datasync: the frame is flushed to the OS, not fsynced; a
//     process kill keeps it (page cache survives a process crash);
//   - post-ack: the DDL returned success.
//
// Run with: go test -tags gograph_crashinject -run TestAudit2166_Crash ./cypher/

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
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
	{"create/frame-emitted", "create", "wal.appendrun.frame-emitted", "point", "either"},
	{"create/pre-datasync", "create", "wal.sync.pre-datasync", "point", "either"},
	{"create/post-ack", "create", "", "ack", "present"},
	{"drop/frame-emitted", "drop", "wal.appendrun.frame-emitted", "point", "either"},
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
	eng, _, _ := riOpen(t, dir)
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
				if strings.Contains(auditAllStacks(), "backfillRelIndex") {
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

// audLookupTruth lists every "handle:start>end:type" the LOOKUP index must hold.
func audLookupTruth(t *testing.T, eng *Engine) []string {
	t.Helper()
	rows := riRows(t, eng, "MATCH (a)-[r]->(b) RETURN id(r), id(a), id(b), type(r)")
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		f := strings.Split(row, "|")
		out = append(out, fmt.Sprintf("%s:%s>%s:%s", f[0], f[1], f[2], strings.Trim(f[3], `"`)))
	}
	sort.Strings(out)
	return out
}

func audLookupDump(t *testing.T, eng *Engine) []string {
	t.Helper()
	idx := relIndexOf(t, eng.g, "lk")
	var out []string
	for _, typ := range []string{"T", "U"} {
		for _, h := range idx.SeekType(typ, nil) {
			out = append(out, fmt.Sprintf("%d:%d>%d:%s", h.Handle, h.Start, h.End, typ))
		}
	}
	sort.Strings(out)
	return out
}

func TestAudit2166_CrashDuringRelIndexDDL(t *testing.T) {
	for _, which := range []string{"tw", "lk"} {
		for _, sc := range audScenarios {
			t.Run(sc.name+"/"+which, func(t *testing.T) {
				dir := t.TempDir()
				eng, _, w := riOpen(t, dir)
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
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}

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

				eng2, g2, w2 := riOpen(t, dir)
				defer func() { _ = w2.Close() }()
				_, gerr := g2.IndexManager().GetIndex(which)
				present := gerr == nil
				t.Logf("%s/%s: index present after reopen = %v", sc.name, which, present)
				switch {
				case sc.want == "absent" && present:
					t.Fatal("index present after reopen; want absent")
				case sc.want == "present" && !present:
					t.Fatal("index absent after reopen; want present")
				}
				shows := riRows(t, eng2, "SHOW INDEXES YIELD name")
				if present != slices.Contains(shows, fmt.Sprintf("%q|", which)) {
					t.Fatalf("SHOW INDEXES %v disagrees with the manager (present=%v)", shows, present)
				}
				if !present {
					return
				}
				if which == "tw" {
					if got, want := dumpRelIndex(relIndexOf(t, g2, "tw")), truthDump(t, eng2); !slices.Equal(got, want) {
						t.Fatalf("recovered property index is not exact: %d entries, graph %d", len(got), len(want))
					}
					if relIndexOf(t, g2, "tw").Unresolved() != 0 {
						t.Fatal("recovered index holds unresolved instances")
					}
				} else if got, want := audLookupDump(t, eng2), audLookupTruth(t, eng2); !slices.Equal(got, want) {
					t.Fatalf("recovered LOOKUP index is not exact: %d entries, graph %d", len(got), len(want))
				}
				// The recovered index is still maintained.
				riMust(t, eng2, "MATCH (a:N {n: 1})-[r:T]->() WHERE r.w = 1 SET r.w = 100")
				if which == "tw" {
					if got, want := dumpRelIndex(relIndexOf(t, g2, "tw")), truthDump(t, eng2); !slices.Equal(got, want) {
						t.Fatal("recovered index not maintained after a write")
					}
				}
			})
		}
	}
}
