// Package execution is the Cypher execution task family of the benchmark
// framework: read queries over LDBC-shaped fixtures (rmp #3240), and writes,
// explicit transactions, EXPLAIN, PROFILE, built-in functions and procedures,
// and the fluent graph/query API (rmp #3251), and the mixed read-write load
// test over a durable store (rmp #3256).
//
// Responsibility: drive cypher.Engine (and graph/query.Engine) through
// perf.Task implementations whose every measured execution is verified: read
// rows and digests against a golden file, write effects against the graph's
// own counts, fluent results against their Cypher equivalents. It does not
// parse scripts, build fixtures or render reports; it uses bench/perf,
// bench/perf/feed and bench/perf/fixture for that. The Cypher front end alone
// (parse, semantic analysis, planning) is bench/perf/tasks/frontend.
//
// State, as in Lucene's PerfRunData: CypherEngine opens a fixture and an
// engine once per run (unmeasured setup); CypherQueries opens the query and
// parameter feeds. The engine's caches are declared, not disabled
// (docs/design-benchmark-framework.md §6): CypherEngine records the plan-cache
// and CSR-pair-cache state in the run header.
//
// Concurrency: task instances are per worker (perf.Task). The shared states
// are safe for the accesses made here: cypher.Engine is safe for concurrent
// use; feeds are read by distinct workers; write tallies are atomics; the
// fluent engine is built once under a sync.Once and read only while no write
// runs (graph/query's quiescence contract), which the shipped scripts respect
// by never mixing FluentQuery with writes. The mixed load test's state is
// shared by every worker of its parallel block: its engine is safe for
// concurrent use and its write ledger is atomic.
package execution

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/feed"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/durability"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/query"
)

// Property names registered by Register.
const (
	// PropKeys selects the write key scheme: disjoint (every execution writes
	// its own key, so a run's effects are deterministic) or hot (every
	// execution writes key 0, so concurrent writers conflict).
	PropKeys = "cypher.keys"
)

// Scale names: the engine property perf.PropScale ("scale") selects the
// fixture size.
const (
	ScaleTiny  = perf.ScaleTiny
	ScaleSmall = perf.ScaleSmall
	ScaleLarge = perf.ScaleLarge
)

// Key schemes.
const (
	KeysDisjoint = "disjoint"
	KeysHot      = "hot"
)

// modulePath identifies the repository root when resolving relative paths.
const modulePath = "module github.com/FlavioCFOliveira/GoGraph"

// ErrNoEngine is returned by a task run before CypherEngine.
var ErrNoEngine = errors.New("execution: no CypherEngine state; run CypherEngine first")

// ErrMismatch wraps every verification failure.
var ErrMismatch = errors.New("execution: verification failed")

// scaleSpec returns the ldbc fixture size of a scale: Person count and KNOWS
// per Person.
func scaleSpec(scale string) (nodes, degree int, err error) {
	switch scale {
	case ScaleTiny:
		return 300, 4, nil
	case ScaleSmall:
		return 5000, 8, nil
	case ScaleLarge:
		return 50000, 16, nil
	}
	return 0, 0, fmt.Errorf("%w: %s = %q; known: %s, %s, %s", perf.ErrInvalidValue, perf.PropScale, scale, ScaleTiny, ScaleSmall, ScaleLarge)
}

// resolve returns path itself when absolute, else path joined to the module
// root found by walking up from the working directory, so the CLI run from the
// repository root and a test run from its package directory read the same
// file.
func resolve(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		b, err := os.ReadFile(filepath.Join(dir, "go.mod")) //nolint:gosec // G304: walking up to the module root
		if err == nil && strings.HasPrefix(string(b), modulePath+"\n") {
			return filepath.Join(dir, path), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("execution: %s: no %s above the working directory", path, modulePath)
		}
		dir = parent
	}
}

// loadQueries reads the named query files (comma-separated names, without
// extension) from dir, in the given order.
func loadQueries(dir, names string) ([]feed.Query, error) {
	root, err := resolve(dir)
	if err != nil {
		return nil, err
	}
	all, err := feed.LoadQueryFiles(os.DirFS(root), "*.cypher")
	if err != nil {
		return nil, err
	}
	byName := make(map[string]feed.Query, len(all))
	for _, q := range all {
		byName[q.Name] = q
	}
	var out []feed.Query
	for n := range strings.SplitSeq(names, ",") {
		n = strings.TrimSpace(n)
		q, ok := byName[n]
		if !ok {
			return nil, fmt.Errorf("execution: query %q: %w in %s", n, fs.ErrNotExist, root)
		}
		out = append(out, q)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: no query named", perf.ErrInvalidValue)
	}
	return out, nil
}

// task adapts closures to perf.Task, perf.WorkerSetup and perf.Verifier; nil
// setup, setupWorker, verify and teardown do nothing (verify keeps Do's
// digest). setupWorker, when non-nil, replaces setup and receives the
// execution's Worker, so a per-execution input is drawn before the clock
// starts; verify digests the output after it stops.
type task struct {
	setup       func(context.Context, *perf.RunContext) error
	setupWorker func(context.Context, *perf.RunContext, perf.Worker) error
	do          func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error)
	verify      func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error)
	teardown    func(context.Context, *perf.RunContext, perf.Result) error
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

func (t *task) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	return t.do(ctx, rc, w)
}

func (t *task) Verify(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (uint64, error) {
	if t.verify == nil {
		return res.Digest, nil
	}
	return t.verify(ctx, rc, w, res)
}

func (t *task) Teardown(ctx context.Context, rc *perf.RunContext, res perf.Result) error {
	if t.teardown == nil {
		return nil
	}
	return t.teardown(ctx, rc, res)
}

// counts is a graph's node, relationship and property totals.
type counts struct {
	nodes, rels, props int64
}

// tally accumulates the effects implied by successful writes. Its fields are
// atomics: parallel writers add to it concurrently.
type tally struct {
	nodes, rels, props, writes atomic.Int64
}

func (t *tally) add(c *exec.QueryCounters, props int64) {
	t.nodes.Add(c.NodesCreated - c.NodesDeleted)
	t.rels.Add(c.RelationshipsCreated - c.RelationshipsDeleted)
	t.props.Add(props)
	t.writes.Add(1)
}

// engineState is the CypherEngine run state: the fixture, the engine over it,
// the counts before any write, the write tally, and the lazily built fluent
// engine.
//
// Concurrency: see the package documentation.
type engineState struct {
	fix      *fixture.Fixture
	eng      *cypher.Engine
	cold     bool
	baseline counts
	writes   tally

	fluentOnce sync.Once
	fluent     *query.StoreEngine[string, float64]

	mu       sync.Mutex
	expected map[string]golden      // FluentQuery: Cypher-equivalent results by shape
	goldens  map[string]*goldenFile // golden files read, by path
}

// fluentEngine returns the fluent engine over the fixture's paged store
// (query.StoreEngine: token-index seeds and kernel cursors at one snapshot).
func (s *engineState) fluentEngine() *query.StoreEngine[string, float64] {
	s.fluentOnce.Do(func() {
		s.fluent = query.NewStore(fixture.PagedOf(s.fix.Graph()))
	})
	return s.fluent
}

// Close closes the engine, then the fixture.
func (s *engineState) Close() error {
	return errors.Join(s.eng.Close(), s.fix.Close())
}

// Erase deletes the fixture's private copy (perf.Eraser).
func (s *engineState) Erase() error { return s.fix.Erase() }

// Register declares the execution properties and task types in reg, with
// fresh durability keys: the mixed load test then finds no StoreDB. A
// registry that also holds the durability family uses RegisterWith.
func Register(reg *perf.Registry) error { return RegisterWith(reg, durability.NewKeys()) }

// RegisterWith declares the execution properties and task types in reg. The
// mixed load test (CypherMixedEngine, CypherMixed) reads the StoreDB state
// under store, which must be the keys the durability family was registered
// with (durability.RegisterWith) in the same registry.
func RegisterWith(reg *perf.Registry, store durability.Keys) error {
	k := keys{
		engine:  perf.NewStateKey[*engineState]("execution.engine"),
		queries: perf.NewStateKey[*queryState]("execution.queries"),
		mixed:   perf.NewStateKey[*mixedState]("execution.mixed"),
		store:   store,
	}
	return errors.Join(
		reg.RegisterProperty(perf.ParamSpec{Name: PropKeys, Kind: perf.KindString, Default: KeysDisjoint, Doc: "Cypher write keys: disjoint or hot"}),
		registerRead(reg, k),
		registerWrite(reg, k),
		registerBuiltins(reg, k),
		registerMixed(reg, k),
	)
}

// checkVia makes a constructor a bind-time parameter check: constructors
// validate their parameters and have no side effect.
func checkVia(newTask func(perf.Params) (perf.Task, error)) func(perf.Params) error {
	return func(p perf.Params) error {
		_, err := newTask(p)
		return err
	}
}

// withCheck sets tt.Check to tt's own constructor, so invalid parameter
// values fail at bind time.
func withCheck(tt *perf.TaskType) *perf.TaskType {
	tt.Check = checkVia(tt.New)
	return tt
}

// keys are the run-state keys shared by the family's task types; Register
// creates them, so two registries never share state.
type keys struct {
	engine  perf.StateKey[*engineState]
	queries perf.StateKey[*queryState]
	mixed   perf.StateKey[*mixedState]
	store   durability.Keys // shared with the durability family
}

func (k keys) state(rc *perf.RunContext) (*engineState, error) {
	s, ok := k.engine.Get(rc)
	if !ok {
		return nil, ErrNoEngine
	}
	return s, nil
}
