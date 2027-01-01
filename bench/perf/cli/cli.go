// Package cli implements the gograph-bench command line: run, parse, list,
// sample, compare, micro and publish. cmd/gograph-bench is its thin main;
// bench/perf/perftest runs scripts through Main in-process. sample, compare
// and micro drive child processes through bench/perf/sample; publish turns a
// sample directory of the mixed load-test script into a release section
// through bench/perf/publish.
//
// Responsibility: load a script (with -set overrides), enforce the run rules
// (a mandatory seed; graph data and artefacts in separate directories on
// separate mounts), assemble the registry from every task family, and map
// outcomes to exit codes. It measures nothing itself.
//
// Exit codes: 0 ok; 1 run failure (task error, verification mismatch, a
// failed child process, processes of one side that did different work, a
// sample directory publish cannot report, such as one missing a level); 2
// usage, script or bind error; 3 base and candidate did different work
// (compare, micro); 130 interrupted (the context was cancelled: records so
// far are flushed and the stream ends with status "cancelled").
//
// Profiling: run -prof <dir> writes, per emitted record, the CPU profile of
// the slice of the run that record ends, the allocs, mutex and block
// profiles, runtime.MemStats in slices.tsv, and with -trace a runtime/trace
// of every execution of one task invocation (see profile.go). It is off by
// default; an unprofiled run is unchanged.
//
// Concurrency: Main and every exported function are safe for concurrent use;
// they share no state, except that run -prof uses the process-wide CPU,
// block and mutex profilers and tracer: a process profiles one run at a
// time, and a second concurrent profiled run fails.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/sample"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/analytics"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/durability"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/execution"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/frontend"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/indexes"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/interchange"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/lpgmvcc"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/observability"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/observatory"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/paths"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/portalbase"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/quality"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/selftest"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/structure"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/tier2"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/wire"
)

// Exit codes.
const (
	ExitOK          = 0
	ExitFailure     = 1
	ExitUsage       = 2
	ExitMismatch    = 3
	ExitInterrupted = 130
)

// ErrUsage is wrapped by every usage, script and bind error.
var ErrUsage = errors.New("usage")

// NewRegistry assembles the registry from every task family's Register.
func NewRegistry() (*perf.Registry, error) {
	reg := perf.NewRegistry()
	// One set of durability state keys: the execution family's mixed load
	// test reuses the durability StoreDB, Checkpoint and StoreOpen state.
	storeKeys := durability.NewKeys()
	for _, register := range []func(*perf.Registry) error{
		report.Register,
		fixture.Register,
		selftest.Register,
		func(r *perf.Registry) error { return execution.RegisterWith(r, storeKeys) },
		frontend.Register,
		graphcore.Register,
		paths.Register,
		structure.Register,
		analytics.Register,
		tier2.Register,
		lpgmvcc.Register,
		indexes.Register,
		interchange.Register,
		func(r *perf.Registry) error { return durability.RegisterWith(r, storeKeys) },
		observatory.Register,
		observability.Register,
		wire.Register,
		quality.Register,
		portalbase.Register,
	} {
		if err := register(reg); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

const usage = `usage:
  gograph-bench run -data <dir> -out <dir> [-set key=value]...
                   [-prof <dir> [-blockrate ns] [-mutexfrac n] [-trace 'Task(key: value)']] <script.bench>
  gograph-bench parse [-set key=value]... <script.bench>
  gograph-bench list [-markdown]
  gograph-bench sample [-n K] -data <dir> -out <dir> [-set key=value]... [-proc-set i:key=value]...
                       [-gomaxprocs N] [-gogc V] [-gomemlimit V] [-benchstat bin] <script.bench>
  gograph-bench compare -base <bin> -cand <bin> [-n K] -data <dir> -out <dir> [-set key=value]...
                       [-base-set key=value]... [-cand-set key=value]... [-threshold P] <script.bench>
  gograph-bench micro -pkgs <patterns> [-bench re] [-n K] -data <dir> -out <dir> [-benchtime d]
                       [-base-src <dir> -cand-src <dir>] [-threshold P]
  gograph-bench publish -samples <dir> -release vX.Y.Z -out <file.md> [-benchstat bin]
`

// Main runs the command line args (without the program name) and returns the
// exit code. Cancelling ctx interrupts a run.
func Main(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	say := func(format string, args ...any) {
		_, _ = fmt.Fprintf(stderr, format, args...) // nothing more to report to when stderr fails
	}
	if len(args) == 0 {
		say("%s", usage)
		return ExitUsage
	}
	var err error
	switch args[0] {
	case "run":
		err = runCmd(ctx, args[1:], stdout, stderr)
	case "parse":
		err = parseCmd(args[1:], stdout, stderr)
	case "list":
		err = listCmd(args[1:], stdout, stderr)
	case "sample":
		err = sampleCmd(ctx, args[1:], stdout, stderr)
	case "compare":
		err = compareCmd(ctx, args[1:], stdout, stderr)
	case "micro":
		err = microCmd(ctx, args[1:], stdout, stderr)
	case "publish":
		err = publishCmd(ctx, args[1:], stdout, stderr)
	default:
		err = fmt.Errorf("%w: unknown command %q", ErrUsage, args[0])
	}
	switch {
	case err == nil:
		return ExitOK
	case errors.Is(err, ErrUsage):
		say("gograph-bench: %v\n", err)
		if strings.Contains(err.Error(), "see below") {
			say("%s", usage)
		}
		return ExitUsage
	case ctx.Err() != nil:
		say("gograph-bench: interrupted: %v\n", err)
		return ExitInterrupted
	case errors.Is(err, sample.ErrNotComparable):
		say("gograph-bench: %v\n", err)
		return ExitMismatch
	default:
		say("gograph-bench: %v\n", err)
		return ExitFailure
	}
}

// sets collects repeated -set flags.
type sets []string

func (s *sets) String() string     { return strings.Join(*s, " ") }
func (s *sets) Set(v string) error { *s = append(*s, v); return nil }

func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// Load reads and parses the script at path, applies the -set overrides
// ("key=value", plain or sweep(...)), requires a seed, and binds it to reg.
// Every failure wraps ErrUsage.
func Load(reg *perf.Registry, path string, overrides []string) (*script.Script, []byte, *perf.Plan, error) {
	src, err := os.ReadFile(path) //nolint:gosec // G304: the script path is the user's argument
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: %w", ErrUsage, err)
	}
	s, err := script.Parse(path, strings.NewReader(string(src)))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: %w", ErrUsage, err)
	}
	if err := applyOverrides(reg, s, overrides); err != nil {
		return nil, nil, nil, err
	}
	if !slices.ContainsFunc(s.Props, func(p script.Prop) bool { return p.Key == perf.PropSeed }) {
		return nil, nil, nil, fmt.Errorf("%w: %s: the header must set %s = <uint64> (a run never invents its seed)", ErrUsage, path, perf.PropSeed)
	}
	p, err := perf.Bind(s, reg)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: %w", ErrUsage, err)
	}
	return s, src, p, nil
}

// applyOverrides replaces or appends header properties. Each value is parsed
// by the script grammar, so "-set k=sweep(c: 1, 2)" works; an unknown key
// fails like an unknown property.
func applyOverrides(reg *perf.Registry, s *script.Script, overrides []string) error {
	known := reg.PropertyNames()
	for _, o := range overrides {
		k, v, ok := strings.Cut(o, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return fmt.Errorf("%w: -set %q is not key=value", ErrUsage, o)
		}
		if !slices.Contains(known, k) {
			return fmt.Errorf("%w: -set: %w: %q; known: %s", ErrUsage, perf.ErrUnknownProperty, k, strings.Join(known, ", "))
		}
		h, err := script.Parse("-set "+k, strings.NewReader(k+" = "+v+"\n---\n"))
		if err != nil {
			return fmt.Errorf("%w: %w", ErrUsage, err)
		}
		prop := h.Props[0]
		if i := slices.IndexFunc(s.Props, func(p script.Prop) bool { return p.Key == k }); i >= 0 {
			prop.Pos = s.Props[i].Pos
			s.Props[i] = prop
		} else {
			s.Props = append(s.Props, prop)
		}
	}
	return nil
}

// within reports whether path is dir or inside it.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))))
}

// resolved returns the absolute path that path leads to once the symbolic links of its existing
// part are followed. The rest need not exist, so a refused directory is refused before it is made.
func resolved(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	for dir, rest := path, ""; ; dir, rest = filepath.Dir(dir), filepath.Join(filepath.Base(dir), rest) {
		target, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(target, rest), nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(dir) == dir {
			return "", err
		}
	}
}

// checkDirs enforces the storage rules: -data exists, -out is created, -out
// is not inside -data, and they do not share a mount.
func checkDirs(data, out string) (string, string, error) {
	if data == "" || out == "" {
		return "", "", fmt.Errorf("%w: -data and -out are mandatory; usage: see below", ErrUsage)
	}
	data, err := filepath.EvalSymlinks(data)
	if err != nil {
		return "", "", fmt.Errorf("%w: -data: %w", ErrUsage, err)
	}
	if data, err = filepath.Abs(data); err != nil {
		return "", "", fmt.Errorf("%w: -data: %w", ErrUsage, err)
	}
	if out, err = resolved(out); err != nil {
		return "", "", fmt.Errorf("%w: -out: %w", ErrUsage, err)
	}
	if within(data, out) {
		return "", "", fmt.Errorf("%w: -out %s is inside -data %s: graph data and artefacts are kept apart", ErrUsage, out, data)
	}
	if err := os.MkdirAll(out, 0o750); err != nil {
		return "", "", fmt.Errorf("%w: -out: %w", ErrUsage, err)
	}
	if out, err = filepath.EvalSymlinks(out); err != nil {
		return "", "", fmt.Errorf("%w: -out: %w", ErrUsage, err)
	}
	if within(data, out) {
		return "", "", fmt.Errorf("%w: -out %s is inside -data %s: graph data and artefacts are kept apart", ErrUsage, out, data)
	}
	dm, om := report.StatMount(data), report.StatMount(out)
	if dm.FSID != "" && dm.FSID == om.FSID {
		return "", "", fmt.Errorf("%w: -data and -out share the mount %s: graph data belongs on the RAM drive, artefacts elsewhere", ErrUsage, dm.MountPoint)
	}
	return data, out, nil
}

func runCmd(ctx context.Context, args []string, stdout, stderr io.Writer) (err error) {
	fs := newFlags("run", stderr)
	data := fs.String("data", "", "directory for graph data files (the RAM drive)")
	out := fs.String("out", "", "directory for the run's outputs (not on the data mount)")
	var over sets
	fs.Var(&over, "set", "override a header property: key=value (repeatable)")
	var po profileOptions
	fs.StringVar(&po.dir, "prof", "", "profile every record into this empty directory (not on the data mount)")
	fs.IntVar(&po.blockRate, "blockrate", 0, "with -prof: runtime.SetBlockProfileRate in nanoseconds (0: block profile off)")
	fs.IntVar(&po.mutexFrac, "mutexfrac", 0, "with -prof: runtime.SetMutexProfileFraction (0: mutex profile off)")
	fs.StringVar(&po.trace, "trace", "", "with -prof: runtime/trace every execution of this task invocation, e.g. 'Name(key: value)'")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: run: %w", ErrUsage, err)
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("%w: run takes one script; usage: see below", ErrUsage)
	}
	if po.dir == "" && (po.blockRate != 0 || po.mutexFrac != 0 || po.trace != "") {
		return fmt.Errorf("%w: -blockrate, -mutexfrac and -trace need -prof", ErrUsage)
	}
	if po.blockRate < 0 || po.mutexFrac < 0 {
		return fmt.Errorf("%w: -blockrate and -mutexfrac must not be negative", ErrUsage)
	}
	_, statErr := os.Stat(*out)
	dataDir, outDir, err := checkDirs(*data, *out)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil && errors.Is(err, ErrUsage) && errors.Is(statErr, os.ErrNotExist) {
			_ = os.Remove(outDir) // remove the -out this call created, when still empty; a failure leaves it in place
		}
	}()
	reg, err := NewRegistry()
	if err != nil {
		return err
	}
	if slices.ContainsFunc(over, func(o string) bool { return strings.HasPrefix(strings.TrimSpace(o), fixture.PropDataDir+"=") }) {
		return fmt.Errorf("%w: %s is set by -data", ErrUsage, fixture.PropDataDir)
	}
	var prof *profiler
	var target *traceTarget
	if po.dir != "" {
		dir, err := checkProfileDir(po.dir, dataDir)
		if err != nil {
			return err
		}
		prof = &profiler{dir: dir}
		if po.trace != "" {
			if target, err = parseTraceTarget(reg, po.trace); err != nil {
				return err
			}
			if reg, err = traceRegistry(reg, target, prof); err != nil {
				return err
			}
		}
	}
	s, src, plan, err := Load(reg, fs.Arg(0), append(slices.Clone(over), fixture.PropDataDir+"="+dataDir))
	if err != nil {
		return err
	}
	sink, err := report.NewSink(&report.Options{Dir: outDir, Script: s, Source: src, Plan: plan, DataDir: dataDir, Stdout: stdout})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUsage, err)
	}
	var runSink perf.Sink = sink
	if prof != nil {
		stop, err := startProfiling(prof, &po, target, sink)
		if err != nil {
			return errors.Join(err, sink.Close(report.StatusFailed, err), fixture.Cleanup(dataDir))
		}
		defer stop()
		runSink = profileSink{Sink: sink, p: prof}
	}
	var e perf.Engine
	runErr := e.Run(ctx, plan, runSink)
	if prof != nil {
		runErr = errors.Join(runErr, prof.finish())
		if target != nil && runErr == nil && prof.traces == 0 {
			runErr = fmt.Errorf("-trace: no execution of %s ran", target.text)
		}
		if target != nil {
			runErr = errors.Join(runErr, sink.Annotate("profile/trace", traceAnnotation{Traced: prof.traces, NotTraced: prof.skipped, Max: maxTraces}))
		}
	}
	status := report.StatusOK
	switch {
	case runErr != nil && ctx.Err() != nil:
		status = report.StatusCancelled
	case runErr != nil:
		status = report.StatusFailed
	}
	return errors.Join(runErr, sink.Close(status, runErr), fixture.Cleanup(dataDir))
}

// startProfiling records the profiled run in the header, sets the block and
// mutex profile rates and opens the first slice. The returned function
// restores the mutex fraction and turns the block profile off (its previous
// rate cannot be read; 0 is the runtime's default).
func startProfiling(p *profiler, po *profileOptions, target *traceTarget, sink *report.Sink) (func(), error) {
	a := profileAnnotation{Dir: p.dir, BlockRate: po.blockRate, MutexFraction: po.mutexFrac, Notice: profileNotice}
	if target != nil {
		a.Trace = target.text
	}
	if err := sink.Annotate("profile", a); err != nil {
		return nil, err
	}
	runtime.SetBlockProfileRate(po.blockRate)
	prevMutex := runtime.SetMutexProfileFraction(po.mutexFrac)
	restore := func() {
		runtime.SetBlockProfileRate(0)
		runtime.SetMutexProfileFraction(prevMutex)
	}
	if err := p.start(); err != nil {
		restore()
		return nil, err
	}
	return restore, nil
}

func parseCmd(args []string, stdout, stderr io.Writer) error {
	fs := newFlags("parse", stderr)
	var over sets
	fs.Var(&over, "set", "override a header property: key=value (repeatable)")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: parse: %w", ErrUsage, err)
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("%w: parse takes one script; usage: see below", ErrUsage)
	}
	reg, err := NewRegistry()
	if err != nil {
		return err
	}
	s, _, plan, err := Load(reg, fs.Arg(0), over)
	if err != nil {
		return err
	}
	for _, p := range plan.Properties() {
		v := strings.Join(p.Values, ", ")
		if p.Column != "" {
			v = "sweep(" + p.Column + ": " + v + ")"
		}
		if !p.Set {
			v += "  # default"
		}
		if _, err := fmt.Fprintf(stdout, "# %s = %s\n", p.Name, v); err != nil {
			return err
		}
	}
	return script.Print(stdout, s)
}

func listCmd(args []string, stdout, stderr io.Writer) error {
	fs := newFlags("list", stderr)
	md := fs.Bool("markdown", false, "print Markdown tables")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: list: %w", ErrUsage, err)
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("%w: list takes no arguments; usage: see below", ErrUsage)
	}
	reg, err := NewRegistry()
	if err != nil {
		return err
	}
	var b strings.Builder
	params := func(ps []perf.ParamSpec) string {
		out := make([]string, 0, len(ps))
		for _, p := range ps {
			s := p.Name + ": " + p.Kind.String()
			switch {
			case p.Required:
				s += " (required)"
			case p.Default != "":
				s += " = " + p.Default
			}
			out = append(out, s)
		}
		return strings.Join(out, ", ")
	}
	types := reg.Types()
	// unit is a task's unit, marked when the task builds a fixture or a
	// long-lived state (perf.TaskType.Fixture): its rate is a build rate.
	unit := func(t *perf.TaskType) string {
		if t.Fixture {
			return t.Unit + " (fixture build)"
		}
		return t.Unit
	}
	if *md {
		b.WriteString("| Task | Unit | Parameters | Packages |\n|---|---|---|---|\n")
		for i := range types {
			t := &types[i]
			fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", t.Name, unit(t), params(t.Params), strings.Join(t.Packages, ", "))
		}
		b.WriteString("\n| Property | Kind | Default | Description |\n|---|---|---|---|\n")
		for _, p := range reg.Properties() {
			fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", p.Name, p.Kind, p.Default, p.Doc)
		}
	} else {
		b.WriteString("Tasks:\n")
		for i := range types {
			t := &types[i]
			fmt.Fprintf(&b, "  %-20s %-8s %s\n", t.Name, unit(t), params(t.Params))
		}
		b.WriteString("Controls:\n  NewRound, ResetInputs, ResetSystem(erase: bool), ClearStats\nProperties:\n")
		for _, p := range reg.Properties() {
			fmt.Fprintf(&b, "  %-22s %-8s %-10s %s\n", p.Name, p.Kind, p.Default, p.Doc)
		}
	}
	_, err = io.WriteString(stdout, b.String())
	return err
}
