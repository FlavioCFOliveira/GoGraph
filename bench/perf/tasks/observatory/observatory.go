// Package observatory runs the bench/contention workloads as benchmark tasks,
// so the framework measures the same fixtures the contention observatory
// profiles, without copying them.
//
// Responsibility: the adapter only. ContentionFixture calls a workload's
// Setup once under data.dir and keeps its contention.Fixture as a run state;
// ContentionOp calls the fixture's Op with the framework's stable worker index
// and per-worker iteration; its untimed SetupWorker (perf.WorkerSetup) first
// runs the fixture's Prepare, if any, for that operation, and its untimed
// Verify (perf.Verifier) passes the operation's contention.Out to the
// fixture's Check, whose digest becomes the record's digest. Every Op error and every Check error fails the run: the
// observatory counts errors, the framework does not tolerate them. Closing the
// fixture runs its Final end-state check, if any, before its teardown. The
// workloads, their profiled windows and their sweep stay in bench/contention.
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
// its workload's Op and Check are (both safe for concurrent use by every
// worker); Close runs Final and the teardown once and must not overlap
// ContentionOp.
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
			Setup: func(string) (contention.Fixture, error) {
				var mu sync.Mutex
				counter := 0
				op := func(context.Context, int, int) (contention.Out, error) {
					mu.Lock()
					counter++
					for i := range 200 {
						counter ^= i
					}
					v := counter
					mu.Unlock()
					return contention.Out{Val: uint64(v)}, nil //nolint:gosec // G115: the counter is positive
				}
				return contention.Fixture{Op: op, Check: checkSharedMutex, Teardown: noTeardown}, nil
			},
		},
		{
			Name:    "selftest-no-shared-state",
			Surface: "none (instrument self-test)",
			Ops:     100000,
			Setup: func(string) (contention.Fixture, error) {
				op := func(_ context.Context, _, iter int) (contention.Out, error) {
					x := iter
					for i := range 200 {
						x ^= i
					}
					if x == -1 {
						return contention.Out{}, errNever
					}
					return contention.Out{Val: uint64(x)}, nil //nolint:gosec // G115: x == iter >= 0
				}
				return contention.Fixture{Op: op, Check: checkNoSharedState, Teardown: noTeardown}, nil
			},
		},
	}
}

func noTeardown() error { return nil }

// checkSharedMutex verifies a shared-mutex control operation. The XOR of
// 0..199 is 0, so the counter after an operation is the number of operations
// so far: at least 1, and scheduling-dependent beyond that, so only the
// operation kind is digested.
func checkSharedMutex(worker, iter int, out contention.Out) (uint64, error) {
	if out.Val < 1 {
		return 0, fmt.Errorf("%w (worker %d, iter %d): counter %d after an increment", contention.ErrOutput, worker, iter, out.Val)
	}
	return contention.Digest(1), nil
}

// checkNoSharedState verifies a no-shared-state control operation: the XOR of
// 0..199 is 0, so the local value ends equal to iter.
func checkNoSharedState(worker, iter int, out contention.Out) (uint64, error) {
	if out.Val != uint64(iter) { //nolint:gosec // G115: iter >= 0
		return 0, fmt.Errorf("%w (worker %d, iter %d): value %d, want %d", contention.ErrOutput, worker, iter, out.Val, iter)
	}
	return contention.Digest(out.Val), nil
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
	name string
	fx   contention.Fixture
	dir  string
	once sync.Once
	err  error
}

// Name returns the workload's name.
func (f *Fixture) Name() string { return f.name }

// Close runs the workload's Final end-state check, when it has one, and then
// its teardown, once; both errors are reported.
func (f *Fixture) Close() error {
	f.once.Do(func() {
		var final error
		if f.fx.Final != nil {
			if err := f.fx.Final(); err != nil {
				final = fmt.Errorf("observatory: %s final check: %w", f.name, err)
			}
		}
		f.err = errors.Join(final, f.fx.Teardown())
	})
	return f.err
}

// Erase deletes the workload's private directory; call it after Close.
func (f *Fixture) Erase() error { return os.RemoveAll(f.dir) }

// task adapts closures to perf.Task and perf.Verifier; nil setup and verify
// do nothing (verify keeps Do's digest).
type task struct {
	setup  func(context.Context, *perf.RunContext) error
	do     func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error)
	verify func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error)
}

var _ perf.Verifier = (*task)(nil)

func (t *task) Setup(ctx context.Context, rc *perf.RunContext) error {
	if t.setup == nil {
		return nil
	}
	return t.setup(ctx, rc)
}

func (t *task) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	return t.do(ctx, rc, w)
}

// Verify implements perf.Verifier: verify, else Do's digest unchanged.
func (t *task) Verify(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (uint64, error) {
	if t.verify == nil {
		return res.Digest, nil
	}
	return t.verify(ctx, rc, w, res)
}

func (t *task) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

// opTask is ContentionOp: SetupWorker (perf.WorkerSetup, untimed) runs the
// workload's Prepare for the execution's (worker, iter), Do runs the one
// operation and keeps its output, and Verify (perf.Verifier, untimed) checks
// and digests it.
//
// Concurrency: as for every perf.Task, one instance is called from one
// goroutine at a time, so out needs no synchronisation.
type opTask struct {
	key perf.StateKey[*Fixture]
	f   *Fixture
	out contention.Out
}

var (
	_ perf.WorkerSetup = (*opTask)(nil)
	_ perf.Verifier    = (*opTask)(nil)
)

func (t *opTask) Setup(_ context.Context, rc *perf.RunContext) error {
	var ok bool
	if t.f, ok = t.key.Get(rc); !ok {
		return errors.New("observatory: ContentionOp before ContentionFixture")
	}
	return nil
}

// SetupWorker implements perf.WorkerSetup: Setup, then the workload's
// Prepare, when it has one, for exactly the (worker, iter) the following Do
// runs, so the operation's input binding stays out of the timed Do.
func (t *opTask) SetupWorker(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
	if err := t.Setup(ctx, rc); err != nil {
		return err
	}
	return t.prepare(w)
}

// prepare runs the workload's Prepare, when it has one, for w's operation.
func (t *opTask) prepare(w perf.Worker) error {
	if t.f.fx.Prepare == nil {
		return nil
	}
	if err := t.f.fx.Prepare(w.Index, int(w.Iter)); err != nil {
		return fmt.Errorf("observatory: %s prepare (worker %d, iter %d): %w", t.f.name, w.Index, w.Iter, err)
	}
	return nil
}

func (t *opTask) Do(ctx context.Context, _ *perf.RunContext, w perf.Worker) (perf.Result, error) {
	out, err := t.f.fx.Op(ctx, w.Index, int(w.Iter))
	if err != nil {
		return perf.Result{}, fmt.Errorf("observatory: %s op (worker %d, iter %d): %w", t.f.name, w.Index, w.Iter, err)
	}
	t.out = out
	return perf.Result{Count: 1}, nil
}

// Verify passes Do's output to the workload's Check; the returned digest is
// the record's digest. It drops the output's reference afterwards, so a large
// result (a distance table, a rank vector) is not kept alive past its record.
func (t *opTask) Verify(_ context.Context, _ *perf.RunContext, w perf.Worker, _ perf.Result) (uint64, error) {
	out := t.out
	t.out = contention.Out{}
	d, err := t.f.fx.Check(w.Index, int(w.Iter), out)
	if err != nil {
		return 0, fmt.Errorf("observatory: %s check: %w", t.f.name, err)
	}
	return d, nil
}

func (t *opTask) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

// NewKey returns a fresh state key for the contention fixture.
func NewKey() perf.StateKey[*Fixture] { return perf.NewStateKey[*Fixture]("observatory.fixture") }

// Register declares ContentionFixture and ContentionOp with a fresh state
// key.
func Register(reg *perf.Registry) error { return RegisterWith(reg, NewKey()) }

// opOnlyPackages are Surface packages that only a workload's Op runs, never
// its Setup: every Bolt workload's Setup starts a server and dials nothing, so
// no Bolt message is encoded or decoded before the first Op, and no Setup runs
// a statement.
var opOnlyPackages = []string{"bolt/proto", "cypher/exec"}

// setupOnlyPackages are Surface packages that only a workload's Setup runs,
// never its Op: store-checkpoint-write's Setup creates and starts the
// checkpointer, which then runs on its own goroutine beside the operations.
// graph/adjlist and store/txn serve the opening and the loading of a store.
var setupOnlyPackages = []string{"graph/adjlist", "store/checkpoint", "store/txn"}

// without returns pkgs minus drop, as a new slice.
func without(pkgs, drop []string) []string {
	return slices.DeleteFunc(slices.Clone(pkgs), func(p string) bool { return slices.Contains(drop, p) })
}

// RegisterWith declares ContentionFixture(workload) and ContentionOp over
// key, so that a family registered with the same key can reuse the fixture.
//
// Both declare the Surface packages of every workload (SurfacePackages),
// each without the packages only the other one runs: ContentionFixture's Do
// runs a workload's Setup, ContentionOp's Do its Op (opOnlyPackages,
// setupOnlyPackages). The soak gate TestDeclaredPackagesAreCalled of
// cmd/gograph-bench proves every declared package is run by that task type's
// own Do.
func RegisterWith(reg *perf.Registry, key perf.StateKey[*Fixture]) error {
	surface := SurfacePackages(All())
	return errors.Join(
		reg.Register(&perf.TaskType{
			Name: "ContentionFixture", Unit: "fixture", Fixture: true, Packages: without(surface, opOnlyPackages),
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
				// Setup creates the workload's private directory; Do runs the
				// workload's Setup and registers the fixture; verify annotates
				// the surface after the clock stops.
				var dir string
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) error {
						dataDir, err := rc.PropStr(fixture.PropDataDir)
						if err != nil {
							return err
						}
						if dataDir == "" {
							return fixture.ErrNoDataDir
						}
						proc := fixture.ProcDir(dataDir)
						if err := os.MkdirAll(proc, 0o750); err != nil {
							return err
						}
						dir, err = os.MkdirTemp(proc, "contention-"+w.Name+"-")
						return err
					},
					do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						fx, err := w.Setup(dir)
						if err != nil {
							return perf.Result{}, errors.Join(fmt.Errorf("observatory: %s setup: %w", w.Name, err), os.RemoveAll(dir))
						}
						f := &Fixture{name: w.Name, fx: fx, dir: dir}
						if err := key.Put(rc, f); err != nil {
							return perf.Result{}, errors.Join(err, f.Close(), f.Erase())
						}
						return perf.Result{Count: 1}, nil
					},
					verify: func(_ context.Context, rc *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
						return res.Digest, rc.Annotate("observatory.surface."+w.Name, w.Surface)
					},
				}, nil
			},
		}),
		reg.Register(&perf.TaskType{
			Name: "ContentionOp", Unit: "ops", Packages: without(surface, setupOnlyPackages),
			New: func(perf.Params) (perf.Task, error) { return &opTask{key: key}, nil },
		}),
	)
}
