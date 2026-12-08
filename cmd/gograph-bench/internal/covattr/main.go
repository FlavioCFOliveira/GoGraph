// Command covattr runs one gograph-bench workload script and attributes
// coverage counters to the measured Do of each task type, so the coverage
// gate of cmd/gograph-bench (TestDeclaredPackagesAreCalled, rmp #3279 R3) can
// prove that every package a task type declares in TaskType.Packages is
// executed by that task type's own Do.
//
// It is built only by that gate, with -cover -covermode=atomic and -coverpkg
// naming every declared package; it is not a user command.
//
// Attribution: a task's first Do of each task instance, up to maxWindows per
// task type, runs in a window: the counters are cleared
// (runtime/coverage.ClearCounters), Do runs, and the counters are written to
// <cov>/<task type>/ (runtime/coverage.WriteCountersDir) with that
// directory's meta-data. Windows exclude each other: a Do that would open a
// window while another is open runs unattributed instead (never blocking, so
// a task waiting on another task's progress cannot deadlock). A goroutine
// running beside a window (a background item, a server goroutine the Do talks
// to) adds its counters to that window; such pollution can only make a
// package look called, never hide a call.
//
// -only names the task types that may open windows (comma-separated; empty:
// every type). The gate reruns a script with -only for the types that had no
// window in the first pass because another type's long Do (a background
// publisher running for the whole block) kept the window taken.
//
// Usage: covattr -data <dir> -out <dir> -cov <dir> [-only T1,T2] [-set key=value]... <script.bench>
//
// Concurrency: the attribution state is mutex-guarded; the wrapped tasks keep
// the engine's per-instance contract.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime/coverage"
	"slices"
	"strings"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
)

// maxWindows bounds the attributed executions of one task type per run.
const maxWindows = 64

type sets []string

func (s *sets) String() string     { return strings.Join(*s, " ") }
func (s *sets) Set(v string) error { *s = append(*s, v); return nil }

// attributor holds the run's attribution state.
type attributor struct {
	root   string
	window sync.Mutex // held while a window is open

	mu      sync.Mutex
	windows map[string]int  // windows opened per task type
	metas   map[string]bool // task types whose directory holds the meta-data
}

// claim reports whether task type name may open one more window and, when it
// may, returns its directory, created with the meta-data on first use.
func (a *attributor) claim(name string) (string, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.windows[name] >= maxWindows {
		return "", false, nil
	}
	dir := filepath.Join(a.root, name)
	if !a.metas[name] {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return "", false, err
		}
		if err := coverage.WriteMetaDir(dir); err != nil {
			return "", false, err
		}
		a.metas[name] = true
	}
	a.windows[name]++
	return dir, true, nil
}

// attributed is a task whose first Do may run in a coverage window.
type attributed struct {
	perftest.Forward
	a    *attributor
	name string
	done bool
}

func (t *attributed) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	if t.done || !t.a.window.TryLock() {
		return t.Inner.Do(ctx, rc, w)
	}
	defer t.a.window.Unlock()
	t.done = true
	dir, ok, err := t.a.claim(t.name)
	if err != nil || !ok {
		res, derr := t.Inner.Do(ctx, rc, w)
		return res, errors.Join(derr, err)
	}
	if err := coverage.ClearCounters(); err != nil {
		return perf.Result{}, fmt.Errorf("covattr: %w (build with -covermode=atomic)", err)
	}
	res, derr := t.Inner.Do(ctx, rc, w)
	return res, errors.Join(derr, coverage.WriteCountersDir(dir))
}

func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("covattr", flag.ContinueOnError)
	data := fs.String("data", "", "graph data directory")
	out := fs.String("out", "", "run outputs directory")
	cov := fs.String("cov", "", "coverage directory: one subdirectory per task type")
	only := fs.String("only", "", "comma-separated task types that may open windows (empty: all)")
	var over sets
	fs.Var(&over, "set", "override a header property: key=value (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *data == "" || *out == "" || *cov == "" {
		return errors.New("usage: covattr -data <dir> -out <dir> -cov <dir> [-only T1,T2] [-set key=value]... <script.bench>")
	}
	base, err := cli.NewRegistry()
	if err != nil {
		return err
	}
	a := &attributor{root: *cov, windows: map[string]int{}, metas: map[string]bool{}}
	reg, err := perftest.Wrap(base, func(tt *perf.TaskType, t perf.Task) perf.Task {
		if tt.Report || (*only != "" && !slices.Contains(strings.Split(*only, ","), tt.Name)) {
			return t
		}
		return &attributed{Forward: perftest.Forward{Inner: t}, a: a, name: tt.Name}
	})
	if err != nil {
		return err
	}
	s, src, plan, err := cli.Load(reg, fs.Arg(0), append(over, fixture.PropDataDir+"="+*data))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*out, 0o750); err != nil {
		return err
	}
	sink, err := report.NewSink(&report.Options{Dir: *out, Script: s, Source: src, Plan: plan, DataDir: *data, Stdout: io.Discard})
	if err != nil {
		return err
	}
	var e perf.Engine
	runErr := e.Run(ctx, plan, sink)
	status := report.StatusOK
	if runErr != nil {
		status = report.StatusFailed
	}
	return errors.Join(runErr, sink.Close(status, runErr), fixture.Cleanup(*data))
}

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "covattr:", err)
		os.Exit(1)
	}
}
