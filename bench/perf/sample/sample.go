// Package sample measures benchmarks across independent processes: the
// process, not the round, is the sampling unit (Lucene 10.6.0, study
// /Volumes/DataAUX/refs/lucene-benchmark-study.md §10.3, §12 #5: rounds in one
// JVM agree within 1 %, two JVMs differ by about 12 %; JMH answers with
// @Fork in lucene/benchmark-jmh). The same rationale makes bench/contention
// run one measurement window per process.
//
// Responsibility: spawn child processes strictly one after another, merge
// their Go benchmark lines into one sample file (one line per key per
// process), verify that every process did the same work (except the
// records the engine marks variable, which are reported but not compared),
// and hand the
// statistics to the external benchstat binary. Run drives gograph-bench run
// children of one binary (the sample command), Compare drives two binaries or
// two property variants in counterbalanced ABBA order (the compare command),
// and Micro drives go test benchmark binaries (the micro command). It never
// measures a workload itself, builds no gograph-bench binary and creates no
// git state.
//
// Files written under the out directory:
//
//   - samples.txt (Run, single-tree Micro): K lines per key; summary.txt is
//     benchstat over it; warmup.tsv (Run) is the median time per operation
//     of every task and round across processes, with the round-over-round
//     change.
//   - base.txt, cand.txt, compare.txt, compare.md, order.txt (Compare, two-tree
//     Micro): the two sides' samples, benchstat's comparison, a Markdown
//     summary, and the process order.
//   - processes.tsv: one row per child process (exit code, wall time, peak
//     RSS, load average before and after) under the explicit runtime
//     settings.
//
// Concurrency: every function is safe for concurrent use with distinct out
// and data directories; they share no state. Children never run in parallel
// with each other.
package sample

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Errors returned by Run, Compare and Micro. A child's own failure wraps
// ErrChildFailed; a cancelled context is returned as the context's cause.
var (
	// ErrChildFailed reports a child process that exited non-zero.
	ErrChildFailed = errors.New("sample: child process failed")
	// ErrInconsistent reports processes of one binary or tree that did not do
	// the same work (keys, counts, digests, script or fixture differ).
	ErrInconsistent = errors.New("sample: processes did different work")
	// ErrNotComparable reports a base and a candidate that did not do the
	// same work, so their timings cannot be compared.
	ErrNotComparable = errors.New("sample: base and candidate did different work")
	// ErrBenchstat reports a benchstat failure.
	ErrBenchstat = errors.New("sample: benchstat failed")
)

// Config holds the settings every command shares.
//
// A Config is plain data, safe for concurrent reads.
type Config struct {
	// N is the number of processes per binary or tree (>= 1).
	N int
	// Data is the directory for graph data files (the RAM drive); each child
	// gets its own subdirectory, removed when the child ends.
	Data string
	// Out is the directory for every output; it must exist.
	Out string
	// GOMAXPROCS, GOGC and GOMEMLIMIT are passed to every child explicitly
	// and recorded in processes.tsv.
	GOMAXPROCS int
	GOGC       string
	GOMEMLIMIT string
	// Benchstat is the path of the benchstat binary (see FindBenchstat).
	Benchstat string
	// Progress receives one line per finished child; nil discards it.
	Progress io.Writer
}

// Options configures Run.
//
// Options is plain data, safe for concurrent reads.
type Options struct {
	Config
	// Binary is the gograph-bench binary whose run command each child
	// executes.
	Binary string
	// Script is the workload script.
	Script string
	// Sets are the -set overrides of every child.
	Sets []string
	// ProcSets adds overrides to one process only, keyed by its 1-based
	// number: the fault-injection hook of the self-test.
	ProcSets map[int][]string
}

func (c *Config) progress(format string, args ...any) {
	if c.Progress != nil {
		_, _ = fmt.Fprintf(c.Progress, format, args...) // progress is informational; a failing writer must not fail the run
	}
}

// env returns the child environment: the parent's, with the runtime settings
// and temporary directories replaced, plus extra.
func (c *Config) env(tmp string, extra ...string) []string {
	drop := make([]string, 0, 5+len(extra))
	drop = append(drop, "GOMAXPROCS=", "GOGC=", "GOMEMLIMIT=", "TMPDIR=", "GOTMPDIR=")
	for _, e := range extra {
		k, _, _ := strings.Cut(e, "=")
		drop = append(drop, k+"=")
	}
	env := slices.DeleteFunc(os.Environ(), func(e string) bool {
		return slices.ContainsFunc(drop, func(p string) bool { return strings.HasPrefix(e, p) })
	})
	env = append(env,
		"GOMAXPROCS="+strconv.Itoa(c.GOMAXPROCS), "GOGC="+c.GOGC, "GOMEMLIMIT="+c.GOMEMLIMIT,
		"TMPDIR="+tmp, "GOTMPDIR="+tmp)
	return append(env, extra...)
}

func (c *Config) settings() string {
	return fmt.Sprintf("GOMAXPROCS=%d GOGC=%s GOMEMLIMIT=%s", c.GOMAXPROCS, c.GOGC, c.GOMEMLIMIT)
}

// perfArgs is a gograph-bench run invocation.
func perfArgs(data, out, script string, sets ...[]string) []string {
	args := []string{"run", "-data", data, "-out", out}
	for _, ss := range sets {
		for _, s := range ss {
			args = append(args, "-set", s)
		}
	}
	return append(args, script)
}

// Run runs o.N gograph-bench run children of o.Binary one after another,
// verifies that they did identical work, and writes samples.txt,
// summary.txt, warmup.tsv and processes.tsv. A failing child stops the
// sampling with ErrChildFailed; differing work returns ErrInconsistent naming
// the first differing key.
func Run(ctx context.Context, o *Options) (err error) {
	script, err := filepath.Abs(o.Script)
	if err != nil {
		return err
	}
	var results []procResult
	defer func() {
		err = errors.Join(err, writeProcesses(filepath.Join(o.Out, "processes.tsv"), &o.Config, results))
	}()
	outs := make([]*procOut, 0, o.N)
	for i := 1; i <= o.N; i++ {
		label := "p" + strconv.Itoa(i)
		data, out := filepath.Join(o.Data, label), filepath.Join(o.Out, label)
		res, err := runProc(ctx, &procSpec{
			label: label, path: o.Binary, args: perfArgs(data, out, script, o.Sets, o.ProcSets[i]),
			env: o.env(data), tmp: data, stdout: filepath.Join(o.Out, label+".log"), stderr: filepath.Join(o.Out, label+".err"),
		})
		results = append(results, res)
		o.progress("%s\n", res.line())
		if err != nil {
			return err
		}
		po, err := readPerfOut(out, label)
		if err != nil {
			return err
		}
		if len(outs) > 0 {
			if d := diffProcs(outs[0], po, true); d != "" {
				return fmt.Errorf("%w: %s", ErrInconsistent, d)
			}
		}
		outs = append(outs, po)
	}
	if note := variableNote(outs); note != "" {
		o.progress("%s\n", note)
	}
	if err := writeSamples(filepath.Join(o.Out, "samples.txt"), commonConfig(outs), outs); err != nil {
		return err
	}
	if err := writeWarmup(filepath.Join(o.Out, "warmup.tsv"), outs); err != nil {
		return err
	}
	return runBenchstat(ctx, o.Benchstat, o.Out, "summary.txt", "samples.txt")
}
