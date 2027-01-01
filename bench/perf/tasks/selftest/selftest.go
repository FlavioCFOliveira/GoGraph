// Package selftest is the mock task family that exercises the benchmark
// framework itself: deterministic CPU work with failure injection, a feed
// drawn by parallel workers, and a store fixture. bench/perf/scripts/
// selftest.bench runs it through every engine construct, and the gate that
// two runs do identical work (bench/perf/perftest) runs that script.
//
// Responsibility: test doubles for the framework; it measures no GoGraph
// component. Later families under bench/perf/tasks follow its shape: one
// Register function, state keys created by Register, no package-level state.
//
// Concurrency: task instances are per worker (perf.Task); the feed and the
// fixture are run states shared through the RunContext and are safe for the
// accesses made here (feed.Next on distinct workers; read-only graph).
package selftest

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/feed"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
)

// ErrInjected is the failure SelfWork injects.
var ErrInjected = errors.New("selftest: injected failure")

// Failure-injection properties.
const (
	// PropFailRound makes SelfWork fail in that round (-1: never).
	PropFailRound = "selftest.fail.round"
	// PropFailWorker restricts the failure to one worker index (-1: any).
	PropFailWorker = "selftest.fail.worker"
)

// task adapts closures to perf.Task, perf.WorkerSetup and perf.Verifier; nil
// setup, setupWorker and verify do nothing (verify keeps Do's digest).
// setupWorker, when non-nil, replaces setup and receives the execution's
// Worker.
type task struct {
	setup       func(context.Context, *perf.RunContext) error
	setupWorker func(context.Context, *perf.RunContext, perf.Worker) error
	do          func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error)
	verify      func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error)
}

var (
	_ perf.WorkerSetup = (*task)(nil)
	_ perf.Verifier    = (*task)(nil)
)

func (t *task) Setup(ctx context.Context, rc *perf.RunContext) error {
	return t.SetupWorker(ctx, rc, perf.Worker{Width: 1})
}

func (t *task) SetupWorker(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
	switch {
	case t.setupWorker != nil:
		return t.setupWorker(ctx, rc, w)
	case t.setup != nil:
		return t.setup(ctx, rc)
	}
	return nil
}

func (t *task) Verify(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (uint64, error) {
	if t.verify == nil {
		return res.Digest, nil
	}
	return t.verify(ctx, rc, w, res)
}

func (t *task) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	return t.do(ctx, rc, w)
}

func (t *task) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

// mix is the splitmix64 finaliser.
func mix(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	return x ^ x>>31
}

// Register declares the selftest properties and task types: SelfWork(n),
// SelfOpenFeed(width, count), SelfDraw and SelfFixture(nodes, degree,
// target).
func Register(reg *perf.Registry) error {
	feedKey := perf.NewStateKey[*feed.Gen[[]int64]]("selftest.feed")
	fixKey := perf.NewStateKey[*fixture.Fixture]("selftest.fixture")
	return errors.Join(
		reg.RegisterProperty(perf.ParamSpec{Name: PropFailRound, Kind: perf.KindInt, Default: "-1", Doc: "round in which SelfWork fails (-1: never)"}),
		reg.RegisterProperty(perf.ParamSpec{Name: PropFailWorker, Kind: perf.KindInt, Default: "-1", Doc: "worker on which SelfWork fails (-1: any)"}),
		reg.Register(&perf.TaskType{
			Name: "SelfWork", Unit: "iter", // its Do is hash work of its own: no package to declare
			Params: []perf.ParamSpec{{Name: "n", Kind: perf.KindInt, Default: "1000", Doc: "hash iterations"}},
			New: func(p perf.Params) (perf.Task, error) {
				n, err := p.Int("n")
				if err != nil {
					return nil, err
				}
				if n < 1 {
					return nil, fmt.Errorf("selftest: n must be >= 1, got %d", n)
				}
				var seed uint64
				var fail bool
				// SetupWorker reads the seed and the failure properties and
				// decides the injection; Do is the hash work alone (and the
				// injected failure, which must come from Do).
				return &task{
					setupWorker: func(_ context.Context, rc *perf.RunContext, w perf.Worker) (err error) {
						if seed, err = rc.Seed(); err != nil {
							return err
						}
						round, _ := rc.PropInt(PropFailRound)   // registered above
						worker, _ := rc.PropInt(PropFailWorker) // registered above
						fail = int64(rc.Round()) == round && (worker < 0 || int64(w.Index) == worker)
						return nil
					},
					do: func(_ context.Context, _ *perf.RunContext, w perf.Worker) (perf.Result, error) {
						if fail {
							return perf.Result{}, ErrInjected
						}
						x := mix(seed ^ uint64(w.Index)<<40 ^ uint64(w.Iter)) //nolint:gosec // G115: bit patterns
						for i := range n {
							x = mix(x + uint64(i))
						}
						return perf.Result{Count: n, Digest: x}, nil
					},
				}, nil
			},
		}),
		reg.Register(&perf.TaskType{
			Name: "SelfOpenFeed", Unit: "feed", Fixture: true, Packages: []string{"bench/perf/feed"},
			Params: []perf.ParamSpec{
				{Name: "width", Kind: perf.KindInt, Required: true, Doc: "width of the parallel block that draws"},
				{Name: "count", Kind: perf.KindInt, Required: true, Doc: "items in the feed"},
			},
			New: func(p perf.Params) (perf.Task, error) {
				width, err1 := p.Int("width")
				count, err2 := p.Int("count")
				if err := errors.Join(err1, err2); err != nil {
					return nil, err
				}
				return &task{do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
					seed, err := rc.Seed()
					if err != nil {
						return perf.Result{}, err
					}
					f, err := feed.NewParams(seed, []int64{1 << 40}, count)
					if err != nil {
						return perf.Result{}, err
					}
					if err := f.Bind(int(width)); err != nil {
						return perf.Result{}, err
					}
					if err := feedKey.Put(rc, f); err != nil {
						return perf.Result{}, err
					}
					rc.RegisterInput(f)
					return perf.Result{Count: 1}, nil
				}}, nil
			},
		}),
		reg.Register(&perf.TaskType{
			Name: "SelfDraw", Unit: "item", Packages: []string{"bench/perf/feed"},
			New: func(perf.Params) (perf.Task, error) {
				// Setup fetches the feed; Do is the draw alone; Verify digests
				// the drawn item.
				var f *feed.Gen[[]int64]
				var item []int64
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) error {
						var ok bool
						if f, ok = feedKey.Get(rc); !ok {
							return errors.New("selftest: SelfDraw before SelfOpenFeed")
						}
						return nil
					},
					do: func(_ context.Context, _ *perf.RunContext, w perf.Worker) (perf.Result, error) {
						var err error
						if item, err = f.Next(w.Index); err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: 1}, nil
					},
					verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
						return mix(uint64(item[0])), nil //nolint:gosec // G115: item >= 0
					},
				}, nil
			},
		}),
		reg.Register(&perf.TaskType{
			Name: "SelfFixture", Unit: "node", Fixture: true, Packages: []string{"bench/perf/fixture", "store", "store/bulk"},
			Params: []perf.ParamSpec{
				{Name: "nodes", Kind: perf.KindInt, Default: "200", Doc: "Person count"},
				{Name: "degree", Kind: perf.KindInt, Default: "4", Doc: "KNOWS per Person"},
				{Name: "target", Kind: perf.KindString, Default: "store", Doc: "store or memory"},
			},
			New: func(p perf.Params) (perf.Task, error) {
				nodes, err1 := p.Int("nodes")
				degree, err2 := p.Int("degree")
				target, err3 := p.Str("target")
				if err := errors.Join(err1, err2, err3); err != nil {
					return nil, err
				}
				spec := fixture.Spec{Generator: fixture.GenLDBC, Nodes: int(nodes), Degree: int(degree), Target: fixture.Store}
				switch target {
				case "store":
				case "memory":
					spec.Target = fixture.Memory
				default:
					return nil, fmt.Errorf("selftest: target %q is neither store nor memory", target)
				}
				// Setup reads the seed and the fixture properties; Do builds or
				// opens the fixture and registers it; verify, after the clock
				// stops, checks its logical content and annotates its
				// fingerprint, the digest.
				var (
					s  fixture.Spec
					op fixture.Opener
					f  *fixture.Fixture
				)
				return &task{
					setup: func(_ context.Context, rc *perf.RunContext) error {
						s = spec
						var err error
						if s.Seed, err = rc.Seed(); err != nil {
							return err
						}
						op, err = fixture.NewOpener(rc)
						return err
					},
					do: func(ctx context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
						var err error
						if f, err = op.Open(ctx, s); err != nil {
							return perf.Result{}, err
						}
						if err := fixKey.Put(rc, f); err != nil {
							return perf.Result{}, errors.Join(err, f.Close(), f.Erase())
						}
						n, err := f.Graph().Order(ctx)
						if err != nil {
							return perf.Result{}, err
						}
						return perf.Result{Count: int64(n)}, nil //nolint:gosec // G115: node count
					},
					verify: func(_ context.Context, rc *perf.RunContext, _ perf.Worker, _ perf.Result) (uint64, error) {
						if err := fixture.VerifyRun(rc, f); err != nil {
							return 0, err
						}
						return f.Fingerprint().Logical, nil
					},
				}, nil
			},
		}),
	)
}
