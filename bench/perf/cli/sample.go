package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/sample"
)

// defaultSamples is benchstat's minimum sample count for a confidence
// interval at level 0.95.
const defaultSamples = 6

// procSets collects repeated -proc-set flags: "i:key=value".
type procSets map[int][]string

func (p procSets) String() string { return fmt.Sprint(map[int][]string(p)) }

func (p procSets) Set(v string) error {
	n, kv, ok := strings.Cut(v, ":")
	i, err := strconv.Atoi(n)
	if !ok || err != nil || i < 1 || !strings.Contains(kv, "=") {
		return fmt.Errorf("%q is not <process>:key=value with a 1-based process number", v)
	}
	p[i] = append(p[i], kv)
	return nil
}

// configFlags declares the flags every sampling command shares.
func configFlags(fs *flag.FlagSet) func() (sample.Config, error) {
	n := fs.Int("n", defaultSamples, "processes per binary or tree")
	data := fs.String("data", "", "directory for graph data files (the RAM drive)")
	out := fs.String("out", "", "directory for the outputs (not on the data mount)")
	procs := fs.Int("gomaxprocs", runtime.NumCPU(), "GOMAXPROCS of every child")
	gogc := fs.String("gogc", "100", "GOGC of every child")
	memlimit := fs.String("gomemlimit", "off", "GOMEMLIMIT of every child")
	benchstat := fs.String("benchstat", "", "benchstat binary (default: PATH, then $GOPATH/bin, $HOME/go/bin)")
	return func() (sample.Config, error) {
		if *n < 1 {
			return sample.Config{}, fmt.Errorf("%w: -n must be >= 1, got %d", ErrUsage, *n)
		}
		if *procs < 1 {
			return sample.Config{}, fmt.Errorf("%w: -gomaxprocs must be >= 1, got %d", ErrUsage, *procs)
		}
		bs, err := sample.FindBenchstat(*benchstat)
		if err != nil {
			return sample.Config{}, fmt.Errorf("%w: %w", ErrUsage, err)
		}
		d, o, err := checkDirs(*data, *out)
		if err != nil {
			return sample.Config{}, err
		}
		return sample.Config{N: *n, Data: d, Out: o, GOMAXPROCS: *procs, GOGC: *gogc, GOMEMLIMIT: *memlimit, Benchstat: bs}, nil
	}
}

// checkSets refuses -set data.dir: every child gets its own data directory.
func checkSets(lists ...[]string) error {
	for _, l := range lists {
		if slices.ContainsFunc(l, func(o string) bool { return strings.HasPrefix(strings.TrimSpace(o), fixture.PropDataDir+"=") }) {
			return fmt.Errorf("%w: %s is set by -data", ErrUsage, fixture.PropDataDir)
		}
	}
	return nil
}

func sampleCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlags("sample", stderr)
	cfg := configFlags(fs)
	var over sets
	fs.Var(&over, "set", "override a header property in every process: key=value (repeatable)")
	ps := procSets{}
	fs.Var(ps, "proc-set", "override a header property in one process: <i>:key=value, i 1-based (repeatable)")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: sample: %w", ErrUsage, err)
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("%w: sample takes one script; usage: see below", ErrUsage)
	}
	lists := [][]string{over}
	for _, l := range ps {
		lists = append(lists, l)
	}
	if err := checkSets(lists...); err != nil {
		return err
	}
	// Validate the script, overrides and per-process overrides here, so a
	// usage error never starts a child.
	reg, err := NewRegistry()
	if err != nil {
		return err
	}
	if _, _, _, err := Load(reg, fs.Arg(0), append(slices.Clone(over), fixture.PropDataDir+"=/validate")); err != nil {
		return err
	}
	c, err := cfg()
	if err != nil {
		return err
	}
	for i, l := range ps {
		if i > c.N {
			return fmt.Errorf("%w: -proc-set names process %d of %d", ErrUsage, i, c.N)
		}
		if _, _, _, err := Load(reg, fs.Arg(0), append(append(slices.Clone(over), l...), fixture.PropDataDir+"=/validate")); err != nil {
			return err
		}
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	c.Progress = stdout
	return sample.Run(ctx, &sample.Options{Config: c, Binary: self, Script: fs.Arg(0), Sets: over, ProcSets: ps})
}

func compareCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlags("compare", stderr)
	cfg := configFlags(fs)
	base := fs.String("base", "", "baseline gograph-bench binary")
	cand := fs.String("cand", "", "candidate gograph-bench binary")
	threshold := fs.Float64("threshold", 0, "mark rows whose median changed by more than this percentage (0: none); never changes the exit code")
	var over, baseSet, candSet sets
	fs.Var(&over, "set", "override a header property on both sides: key=value (repeatable)")
	fs.Var(&baseSet, "base-set", "override a header property on the base side (repeatable)")
	fs.Var(&candSet, "cand-set", "override a header property on the candidate side (repeatable)")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: compare: %w", ErrUsage, err)
	}
	if fs.NArg() != 1 || *base == "" || *cand == "" {
		return fmt.Errorf("%w: compare takes -base, -cand and one script; usage: see below", ErrUsage)
	}
	if *threshold < 0 {
		return fmt.Errorf("%w: -threshold must be >= 0", ErrUsage)
	}
	if err := checkSets(over, baseSet, candSet); err != nil {
		return err
	}
	if _, err := os.Stat(fs.Arg(0)); err != nil {
		return fmt.Errorf("%w: %w", ErrUsage, err)
	}
	for _, b := range []string{*base, *cand} {
		if fi, err := os.Stat(b); err != nil || fi.IsDir() {
			return fmt.Errorf("%w: binary %q is not a file", ErrUsage, b)
		}
	}
	c, err := cfg()
	if err != nil {
		return err
	}
	if c.N < sample.MinCompareSamples {
		return fmt.Errorf("%w: compare needs -n >= %d: with fewer processes per side benchstat cannot detect any difference at α = 0.05, got %d", ErrUsage, sample.MinCompareSamples, c.N)
	}
	c.Progress = stdout
	return sample.Compare(ctx, &sample.CompareOptions{
		Config: c, Script: fs.Arg(0), Sets: over, Threshold: *threshold,
		Base: sample.Side{Binary: *base, Sets: baseSet}, Cand: sample.Side{Binary: *cand, Sets: candSet},
	})
}

func microCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlags("micro", stderr)
	cfg := configFlags(fs)
	pkgs := fs.String("pkgs", "", "package patterns, separated by spaces or commas")
	bench := fs.String("bench", ".", "benchmark regular expression (-test.bench)")
	benchtime := fs.String("benchtime", "", "benchmark time (-test.benchtime); default: go test's")
	baseSrc := fs.String("base-src", "", "baseline source tree (with -cand-src)")
	candSrc := fs.String("cand-src", "", "candidate source tree (with -base-src)")
	threshold := fs.Float64("threshold", 0, "mark rows whose median changed by more than this percentage (0: none); never changes the exit code")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: micro: %w", ErrUsage, err)
	}
	patterns := strings.FieldsFunc(*pkgs, func(r rune) bool { return r == ',' || r == ' ' })
	if fs.NArg() != 0 || len(patterns) == 0 {
		return fmt.Errorf("%w: micro takes -pkgs and no arguments; usage: see below", ErrUsage)
	}
	if (*baseSrc == "") != (*candSrc == "") {
		return fmt.Errorf("%w: -base-src and -cand-src go together", ErrUsage)
	}
	if *threshold < 0 {
		return fmt.Errorf("%w: -threshold must be >= 0", ErrUsage)
	}
	c, err := cfg()
	if err != nil {
		return err
	}
	if *baseSrc != "" && c.N < sample.MinCompareSamples {
		return fmt.Errorf("%w: a two-tree micro comparison needs -n >= %d: with fewer processes per side benchstat cannot detect any difference at α = 0.05, got %d", ErrUsage, sample.MinCompareSamples, c.N)
	}
	c.Progress = stdout
	return sample.Micro(ctx, &sample.MicroOptions{
		Config: c, Pkgs: patterns, Bench: *bench, Benchtime: *benchtime,
		BaseSrc: *baseSrc, CandSrc: *candSrc, Threshold: *threshold,
	})
}
