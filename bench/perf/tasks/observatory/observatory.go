// Package observatory runs the bench/contention workloads as benchmark tasks,
// so the framework measures the same fixtures the contention observatory
// profiles, without copying them.
//
// Responsibility: the adapter only. ContentionFixture calls a workload's
// Setup once under data.dir and keeps its Op and teardown as a run state;
// ContentionOp calls that Op with the framework's stable worker index and
// per-worker iteration. Every Op error fails the run: the observatory counts
// errors, the framework does not tolerate them. The workloads, their
// profiled windows and their sweep stay in bench/contention, unchanged.
//
// The two instrument self-test workloads (selftest-no-shared-state, the
// negative control, and selftest-shared-mutex, the positive control) are
// defined in bench/contention's test files only, so this package carries
// identical copies; every other name resolves through contention.ByName.
//
// The task contract follows Lucene's PerfTask (Lucene 10.6.0,
// lucene/benchmark/src/java/org/apache/lucene/benchmark/byTask/tasks/
// PerfTask.java; study /Volumes/DataAUX/refs/lucene-benchmark-study.md §11 #1,
// #2): unmeasured setup, a measured operation that reports its own count.
//
// Concurrency: the Fixture state is safe for concurrent use exactly as far as
// its workload's Op is (contention.Op: safe for concurrent use by every
// worker); Close runs the teardown once and must not overlap ContentionOp.
package observatory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/bench/contention"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
)

// ErrUnknownWorkload is returned for a workload name neither the self-tests
// nor contention.ByName know; the message lists every known name.
var ErrUnknownWorkload = errors.New("observatory: unknown workload")

// errNever is never returned; it keeps the negative control's loop live.
var errNever = errors.New("observatory: unreachable")

// selftests returns the instrument controls of bench/contention's
// observatory_test.go, with identical operations.
func selftests() []contention.Workload {
	return []contention.Workload{
		{
			Name:    "selftest-shared-mutex",
			Surface: "none (instrument self-test)",
			Ops:     100000,
			Setup: func(string) (contention.Op, func() error, error) {
				var mu sync.Mutex
				counter := 0
				op := func(context.Context, int, int) error {
					mu.Lock()
					counter++
					for i := range 200 {
						counter ^= i
					}
					mu.Unlock()
					return nil
				}
				return op, func() error { return nil }, nil
			},
		},
		{
			Name:    "selftest-no-shared-state",
			Surface: "none (instrument self-test)",
			Ops:     100000,
			Setup: func(string) (contention.Op, func() error, error) {
				op := func(_ context.Context, _, iter int) error {
					x := iter
					for i := range 200 {
						x ^= i
					}
					if x == -1 {
						return errNever
					}
					return nil
				}
				return op, func() error { return nil }, nil
			},
		},
	}
}

// Lookup resolves a workload name: the self-tests first, then
// contention.ByName.
func Lookup(name string) (contention.Workload, error) {
	for _, w := range selftests() {
		if w.Name == name {
			return w, nil
		}
	}
	if w, ok := contention.ByName(name); ok {
		return w, nil
	}
	return contention.Workload{}, fmt.Errorf("%w %q; known: %s", ErrUnknownWorkload, name, strings.Join(Names(), ", "))
}

// Names returns every resolvable workload name of All, sorted.
func Names() []string {
	all := All()
	out := make([]string, 0, len(all))
	for _, w := range all {
		out = append(out, w.Name)
	}
	slices.Sort(out)
	return out
}

// All returns the self-tests followed by contention.All().
func All() []contention.Workload { return append(selftests(), contention.All()...) }

// modulePrefixes are the module's top-level package directories; a Surface
// token is a package path only when it starts with one of them.
var modulePrefixes = []string{"bench", "bolt", "cypher", "graph", "internal", "search", "store"}

var pkgRe = regexp.MustCompile(`^[a-z][a-z0-9]*(/[a-z0-9]+)*$`)

// SurfacePackages returns the sorted union of the module package paths named
// in the Surface fields of ws: the first word of every comma-separated part,
// cut at its first '.', kept when it is a path under a top-level module
// directory.
func SurfacePackages(ws []contention.Workload) []string {
	var out []string
	for _, w := range ws {
		for part := range strings.SplitSeq(w.Surface, ",") {
			f := strings.Fields(strings.Trim(strings.TrimSpace(part), "[]()"))
			if len(f) == 0 {
				continue
			}
			tok, _, _ := strings.Cut(f[0], ".")
			if !pkgRe.MatchString(tok) {
				continue
			}
			top, _, _ := strings.Cut(tok, "/")
			if slices.Contains(modulePrefixes, top) && !slices.Contains(out, tok) {
				out = append(out, tok)
			}
		}
	}
	slices.Sort(out)
	return out
}

// Fixture is the run state of one set-up workload.
//
// Concurrency: see the package documentation.
type Fixture struct {
	name     string
	op       contention.Op
	teardown func() error
	dir      string
	once     sync.Once
	err      error
}

// Name returns the workload's name.
func (f *Fixture) Name() string { return f.name }

// Close runs the workload's teardown once.
func (f *Fixture) Close() error {
	f.once.Do(func() { f.err = f.teardown() })
	return f.err
}

// Erase deletes the workload's private directory; call it after Close.
func (f *Fixture) Erase() error { return os.RemoveAll(f.dir) }

// task adapts closures to perf.Task.
type task struct {
	setup func(context.Context, *perf.RunContext) error
	do    func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error)
}

func (t *task) Setup(ctx context.Context, rc *perf.RunContext) error {
	if t.setup == nil {
		return nil
	}
	return t.setup(ctx, rc)
}

func (t *task) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	return t.do(ctx, rc, w)
}

func (t *task) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

// NewKey returns a fresh state key for the contention fixture.
func NewKey() perf.StateKey[*Fixture] { return perf.NewStateKey[*Fixture]("observatory.fixture") }

// Register declares ContentionFixture and ContentionOp with a fresh state
// key.
func Register(reg *perf.Registry) error { return RegisterWith(reg, NewKey()) }

// RegisterWith declares ContentionFixture(workload) and ContentionOp over
// key, so that a family registered with the same key can reuse the fixture.
func RegisterWith(reg *perf.Registry, key perf.StateKey[*Fixture]) error {
	pkgs := SurfacePackages(All())
	return errors.Join(
		reg.Register(&perf.TaskType{
			Name: "ContentionFixture", Unit: "fixture", Packages: pkgs,
			Params: []perf.ParamSpec{{Name: "workload", Kind: perf.KindString, Required: true, Doc: "bench/contention workload name"}},
			Check: func(p perf.Params) error {
				name, err := p.Str("workload")
				if err != nil {
					return err
				}
				_, err = Lookup(name)
				return err
			},
			New: func(p perf.Params) (perf.Task, error) {
				name, err := p.Str("workload")
				if err != nil {
					return nil, err
				}
				w, err := Lookup(name)
				if err != nil {
					return nil, err
				}
				return &task{do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					dataDir, err := rc.PropStr(fixture.PropDataDir)
					if err != nil {
						return perf.Result{}, err
					}
					if dataDir == "" {
						return perf.Result{}, fixture.ErrNoDataDir
					}
					proc := fixture.ProcDir(dataDir)
					if err := os.MkdirAll(proc, 0o750); err != nil {
						return perf.Result{}, err
					}
					dir, err := os.MkdirTemp(proc, "contention-"+w.Name+"-")
					if err != nil {
						return perf.Result{}, err
					}
					op, teardown, err := w.Setup(dir)
					if err != nil {
						return perf.Result{}, errors.Join(fmt.Errorf("observatory: %s setup: %w", w.Name, err), os.RemoveAll(dir))
					}
					f := &Fixture{name: w.Name, op: op, teardown: teardown, dir: dir}
					if err := key.Put(rc, f); err != nil {
						return perf.Result{}, errors.Join(err, f.Close(), f.Erase())
					}
					return perf.Result{Count: 1}, rc.Annotate("observatory.surface."+w.Name, w.Surface)
				}}, nil
			},
		}),
		reg.Register(&perf.TaskType{
			Name: "ContentionOp", Unit: "ops", Packages: pkgs,
			New: func(perf.Params) (perf.Task, error) {
				var f *Fixture
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) error {
						var ok bool
						if f, ok = key.Get(rc); !ok {
							return errors.New("observatory: ContentionOp before ContentionFixture")
						}
						return nil
					},
					do: func(ctx context.Context, _ *perf.RunContext, w perf.Worker) (perf.Result, error) {
						if err := f.op(ctx, w.Index, int(w.Iter)); err != nil {
							return perf.Result{}, fmt.Errorf("observatory: %s op (worker %d, iter %d): %w", f.name, w.Index, w.Iter, err)
						}
						return perf.Result{Count: 1}, nil
					},
				}, nil
			},
		}),
	)
}
