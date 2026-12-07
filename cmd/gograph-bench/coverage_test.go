package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

const modulePath = "github.com/FlavioCFOliveira/GoGraph"

// calledPackages parses `go tool covdata percent` output and returns the
// module-relative packages with a non-zero statement coverage.
func calledPackages(out []byte) (map[string]bool, error) {
	got := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		// "<import path> coverage: 12.3% of statements"
		if len(f) < 3 || f[1] != "coverage:" {
			continue
		}
		pct, err := strconv.ParseFloat(strings.TrimSuffix(f[2], "%"), 64)
		if err != nil {
			return nil, fmt.Errorf("covdata line %q: %w", sc.Text(), err)
		}
		if pct > 0 {
			got[strings.TrimPrefix(strings.TrimPrefix(f[0], modulePath), "/")] = true
		}
	}
	return got, sc.Err()
}

// uncalled returns, per task type, the declared packages the type's
// attributed executions never ran, and the types with no attributed execution.
func uncalled(types []perf.TaskType, called map[string]map[string]bool) (missing map[string][]string, unrun []string) {
	missing = map[string][]string{}
	for i := range types {
		tt := &types[i]
		if tt.Report {
			continue
		}
		c, ok := called[tt.Name]
		if !ok {
			unrun = append(unrun, tt.Name)
			continue
		}
		for _, p := range tt.Packages {
			if !c[p] {
				missing[tt.Name] = append(missing[tt.Name], p)
			}
		}
	}
	return missing, unrun
}

// headerVariants are the documented header variants of shipped scripts that
// TestDeclaredPackagesAreCalled runs in addition to every script as shipped:
// the observability scripts select metrics.backend = noop and document the
// prometheus variant in their header comment, and MetricsMark and
// MetricsCheck render the registry (internal/metrics/prometheus) only under
// prometheus.
var headerVariants = []struct{ script, set string }{
	{"../../bench/perf/scripts/observability/emit.bench", "metrics.backend=prometheus"},
}

// TestDeclaredPackagesAreCalled (rmp #3279 R3) proves TaskType.Packages: it
// builds cmd/gograph-bench/internal/covattr with coverage of every declared
// package, runs every shipped script with it at scale tiny and one worker, and
// each headerVariants entry once more, and fails unless every package a task
// type declares has non-zero coverage in that task type's own attributed Do
// executions (see covattr). It is the soak
// layer's companion of TestEveryComponentCovered, which checks the declared
// names only: running every shipped script under coverage takes minutes.
func TestDeclaredPackagesAreCalled(t *testing.T) {
	testlayers.RequireSoak(t)
	reg, err := cli.NewRegistry()
	if err != nil {
		t.Fatal(err)
	}
	types := reg.Types()
	declared := map[string]bool{}
	for i := range types {
		for _, p := range types[i].Packages {
			declared[modulePath+"/"+p] = true
		}
	}
	// The main package must be instrumented too: its init registers the
	// coverage meta-data that runtime/coverage writes (internal/coverage/cfile,
	// emitMetaData), so without it covattr's windows fail.
	declared[modulePath+"/cmd/gograph-bench/internal/covattr"] = true
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	work := testbin.TempDir(t)
	bin := filepath.Join(work, "covattr")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
	defer cancel()
	if _, stderr, err := testbin.Go(ctx, root, "build", "-cover", "-covermode=atomic",
		"-coverpkg="+strings.Join(slices.Sorted(maps.Keys(declared)), ","), "-o", bin, "./cmd/gograph-bench/internal/covattr"); err != nil {
		t.Fatalf("build covattr: %v\n%s", err, stderr)
	}

	var scripts []string
	err = filepath.WalkDir("../../bench/perf/scripts", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Ext(p) == ".bench" {
			scripts = append(scripts, p)
		}
		return err
	})
	if err != nil || len(scripts) == 0 {
		t.Fatalf("scripts: %v (%d)", err, len(scripts))
	}
	cov := filepath.Join(work, "cov")
	runScript := func(i int, s string, extra ...string) {
		t.Helper()
		args := append([]string{"-data", t.TempDir(), "-out", filepath.Join(work, "out", strconv.Itoa(i)), "-cov", cov,
			"-set", "scale=tiny", "-set", "workers=1"}, extra...)
		cmd := exec.CommandContext(ctx, bin, append(args, s)...) //nolint:gosec // G204: the test's own binary and shipped scripts
		cmd.Env = append(os.Environ(), "GOCOVERDIR="+filepath.Join(work, "gocoverdir"))
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v\n%s", s, extra, err, b)
		}
	}
	for i, s := range scripts {
		runScript(i, s)
	}
	// Documented header variants: some task types run their declared
	// packages only under a header value the shipped script leaves at its
	// default (see headerVariants).
	for j, v := range headerVariants {
		runScript(2*len(scripts)+j, v.script, "-set", v.set)
	}
	// Second pass: a type whose every Do overlapped another type's window
	// gets windows of its own, with every other type unattributed.
	for i, s := range scripts {
		var only []string
		for name := range scriptTaskNames(t, s) {
			if _, err := os.Stat(filepath.Join(cov, name)); errors.Is(err, fs.ErrNotExist) {
				if tt, ok := reg.Lookup(name); ok && !tt.Report {
					only = append(only, name)
				}
			}
		}
		if len(only) > 0 {
			slices.Sort(only)
			runScript(len(scripts)+i, s, "-only", strings.Join(only, ","))
		}
	}

	called := map[string]map[string]bool{}
	dirs, err := os.ReadDir(cov)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		stdout, stderr, err := testbin.Go(ctx, root, "tool", "covdata", "percent", "-i="+filepath.Join(cov, d.Name()))
		if err != nil {
			t.Fatalf("covdata %s: %v\n%s", d.Name(), err, stderr)
		}
		if called[d.Name()], err = calledPackages(stdout); err != nil {
			t.Fatal(err)
		}
	}
	missing, unrun := uncalled(types, called)
	if len(unrun) > 0 {
		t.Errorf("no attributed execution of: %s", strings.Join(unrun, ", "))
	}
	for _, name := range slices.Sorted(maps.Keys(missing)) {
		t.Errorf("%s declares packages its Do never runs: %s", name, strings.Join(missing[name], ", "))
	}
}

// scriptTaskNames returns the task names the script at path invokes.
func scriptTaskNames(t *testing.T, path string) map[string]bool {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: a shipped script
	if err != nil {
		t.Fatal(err)
	}
	sc, err := script.Parse(path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	scriptTasks(sc.Body, names)
	return names
}

// TestUncalledDetectsAFalseDeclaration: the comparison of
// TestDeclaredPackagesAreCalled fails a task type that declares a package its
// attributed executions did not run, and one that never ran.
func TestUncalledDetectsAFalseDeclaration(t *testing.T) {
	t.Parallel()
	out := []byte("\t" + modulePath + "/search\t\tcoverage: 12.5% of statements\n\t" + modulePath + "/graph/csr\t\tcoverage: 0.0% of statements\n")
	got, err := calledPackages(out)
	if err != nil || !got["search"] || got["graph/csr"] {
		t.Fatalf("calledPackages = %v, %v", got, err)
	}
	types := []perf.TaskType{{Name: "A", Packages: []string{"search", "graph/csr"}}, {Name: "B", Packages: []string{"search"}}, {Name: "V", Report: true}}
	missing, unrun := uncalled(types, map[string]map[string]bool{"A": got})
	if !slices.Equal(missing["A"], []string{"graph/csr"}) || !slices.Equal(unrun, []string{"B"}) || len(missing) != 1 {
		t.Fatalf("missing %v, unrun %v", missing, unrun)
	}
}
