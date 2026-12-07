package observatory_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/observatory"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// familyWorkloads are the two instrument controls and one workload per
// surface family the acceptance criteria name.
var familyWorkloads = []string{
	"selftest-no-shared-state",
	"selftest-shared-mutex",
	"cypher-read-label-small", // cypher
	"bolt-wire-read",          // bolt
	"lpg-neighbours-read",     // lpg
	"index-hash-rw",           // index
	"store-checkpoint-write",  // store
	"search-bfs-csr",          // search
	"metrics-emit",            // metrics
	"dst-disk-wal",            // dst
}

const opsPerWorker = 10

// TestFamiliesAtWidth8 runs every family workload through ContentionFixture
// and ContentionOp at width 8 over two rounds, each on a fresh fixture: the run
// must exit 0 (any Op or Check error fails it), every block must record
// width × ops operations, every block digest must be non-zero, and the two
// rounds must give equal digests, since every Check digests only what equal
// runs produce identically.
func TestFamiliesAtWidth8(t *testing.T) {
	var b strings.Builder
	b.WriteString("seed = 20261207\nworkers = 8\n---\n{ \"Rounds\"\n")
	for _, w := range familyWorkloads {
		fmt.Fprintf(&b, "ResetSystem(erase: true)\nContentionFixture(workload: %q)\n{ %q [ { ContentionOp } : %d ] : ${workers} }\n", w, w, opsPerWorker)
	}
	b.WriteString("ResetSystem(erase: true)\nNewRound\n} : 2\n")
	path := filepath.Join(testbin.TempDir(t), "families.bench")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	recs, err := perftest.ReadRecords(perftest.Run(t, path))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range familyWorkloads {
		digests := map[int]string{}
		for _, r := range recs {
			if r.Path != "Rounds/"+w {
				continue
			}
			if r.Count != 8*opsPerWorker {
				t.Fatalf("%s round %d: count %d, want %d", w, r.Round, r.Count, 8*opsPerWorker)
			}
			if r.Digest == "" || strings.Trim(r.Digest, "0x") == "" {
				t.Fatalf("%s round %d: digest %q, want non-zero", w, r.Round, r.Digest)
			}
			digests[r.Round] = r.Digest
		}
		if len(digests) != 2 {
			t.Fatalf("%s: records for rounds %v, want 2 rounds", w, digests)
		}
		if digests[0] != digests[1] {
			t.Fatalf("%s: round digests differ: %s vs %s", w, digests[0], digests[1])
		}
	}
}

// TestUnknownWorkload: an unknown name is a bind error (TaskType.Check), so
// the run exits 2 before any task runs and the error lists every known name.
func TestUnknownWorkload(t *testing.T) {
	t.Parallel()
	path := filepath.Join(testbin.TempDir(t), "unknown.bench")
	if err := os.WriteFile(path, []byte("seed = 1\n---\nContentionFixture(workload: \"no-such-workload\")\nContentionOp\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := cli.Main(context.Background(), []string{"run", "-data", t.TempDir(), "-out", filepath.Join(testbin.TempDir(t), "out"), path}, &stdout, &stderr)
	if code != cli.ExitUsage {
		t.Fatalf("exit %d, want %d:\n%s", code, cli.ExitUsage, stderr.String())
	}
	for _, n := range observatory.Names() {
		if !strings.Contains(stderr.String(), n) {
			t.Fatalf("error does not list %q:\n%s", n, stderr.String())
		}
	}
	if strings.Contains(stderr.String(), "ContentionOp failed") {
		t.Fatalf("ContentionOp ran:\n%s", stderr.String())
	}
}

// TestAllScriptCoversEveryWorkload: all.bench names every resolvable workload
// exactly once, and each name resolves.
func TestAllScriptCoversEveryWorkload(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile(filepath.Join("..", "..", "scripts", "observatory", "all.bench"))
	if err != nil {
		t.Fatal(err)
	}
	matches := regexp.MustCompile(`ContentionFixture\(workload: "([^"]+)"\)`).FindAllStringSubmatch(string(src), -1)
	got := make([]string, 0, len(matches))
	for _, m := range matches {
		if _, err := observatory.Lookup(m[1]); err != nil {
			t.Fatal(err)
		}
		got = append(got, m[1])
	}
	slices.Sort(got)
	if want := observatory.Names(); !slices.Equal(got, want) {
		t.Fatalf("all.bench workloads:\n%v\nwant:\n%v", got, want)
	}
	if !strings.Contains(string(src), "workers = sweep(w: 1, 8, 64, 256, 1024)") {
		t.Fatal("all.bench does not sweep the published levels")
	}
}

// TestSurfacePackages: the union keeps module package paths and drops prose.
func TestSurfacePackages(t *testing.T) {
	t.Parallel()
	pkgs := observatory.SurfacePackages(observatory.All())
	for _, want := range []string{"cypher", "bolt/server", "graph/lpg", "graph/index/hash", "store/wal", "search", "internal/metrics", "internal/sim"} {
		if !slices.Contains(pkgs, want) {
			t.Fatalf("%v lacks %q", pkgs, want)
		}
	}
	for _, p := range pkgs {
		if p == "none" || strings.ContainsAny(p, " .([") {
			t.Fatalf("%v holds a non-package token %q", pkgs, p)
		}
	}
}
